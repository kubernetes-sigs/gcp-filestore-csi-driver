#!/bin/sh

set -o errexit
HOST_RPCBIND=no
RPCBIND_KEEP_STATE=yes
# Stop rpcbind by process name, not with `service rpcbind stop`: the init script
# matches /usr/sbin/rpcbind through /proc/<pid>/exe, which root cannot read for
# the _rpc-owned rpcbind without CAP_SYS_PTRACE (not in the default container
# capabilities). It then stops nothing, rpcbind never gets SIGTERM, and its -w
# warm-start state is never written. --retry waits for each daemon to exit:
# statd first, so its unregister reaches rpcbind before rpcbind dumps its
# state (or before PID 1 exits in host-rpcbind mode), then rpcbind, so the
# state files are complete before this script (PID 1) exits.
stop_services() {
  start-stop-daemon --stop --quiet --oknodo --retry=TERM/5/KILL/1 --name rpc.statd 2>/dev/null || true
  service nfs-common stop 2>/dev/null || true
  if [ "$HOST_RPCBIND" != yes ]; then
    if [ "$RPCBIND_KEEP_STATE" = yes ]; then
      start-stop-daemon --stop --quiet --oknodo --retry=TERM/10/KILL/2 --name rpcbind 2>/dev/null || true
    else
      # rpcbind writes its state files whenever it gets SIGTERM (-w only
      # controls reading them at start), so stop it with SIGKILL when they
      # would land in the host rpcbind's directory.
      start-stop-daemon --stop --quiet --oknodo --signal KILL --retry=2 --name rpcbind 2>/dev/null || true
    fi
  fi
}
trap 'stop_services; exit 0' TERM INT

# rpcbind keeps its -w warm-start state in /run/rpcbind. Use that only when
# the directory is the container's own (nothing mounted over it) or the
# driver-owned host directory that the node DaemonSet mounts there
# (/run/gcp-filestore-csi/rpcbind). Older manifests mounted the host's own
# /run/rpcbind, or all of the host's /run; any mount this script doesn't
# recognize may be a host directory too. Prints "container", "driver <root>"
# or "other <mount point>:<root>" from /proc/self/mountinfo (field 1 is the
# mount ID, field 2 its parent's, field 4 the mount's source path within its
# filesystem, field 5 the mount point). Stacked mounts at /run or
# /run/rpcbind count as "other"; with mounts at both, the /run/rpcbind one
# counts only if it is mounted on the /run one, so not hidden by it.
rpcbind_dir_kind() {
  awk '$5 == "/" || $5 == "/run" || $5 == "/run/rpcbind" { n[$5]++; root[$5] = $4; id[$5] = $1; parent[$5] = $2 }
       END {
         suffix = "/gcp-filestore-csi/rpcbind"
         if (n["/run/rpcbind"] > 1 || n["/run"] > 1) {
           print "other more than one mount at /run or /run/rpcbind"
         } else if (("/run/rpcbind" in root) && (!("/run" in root) || parent["/run/rpcbind"] == id["/run"])) {
           r = root["/run/rpcbind"]
           if (length(r) >= length(suffix) && substr(r, length(r) - length(suffix) + 1) == suffix)
             print "driver " r
           else
             print "other /run/rpcbind:" r
         } else if ("/run" in root) {
           print "other /run:" root["/run"]
         } else if ("/" in root) {
           print "container"
         } else {
           print "other no root mount"
         }
       }' /proc/self/mountinfo
}

# 1. Ensure required runtime directories exist
mkdir -p /run/sendsigs.omit.d
mkdir -p /run/rpc_pipefs

# 2. Start our own rpcbind unless one already answers on port 111. With
#    hostNetwork, that can be the host's rpcbind, whose unix socket is in the
#    host's /run, not ours. nfs-common only checks the socket (rpcinfo -p with
#    no host), so detect that case here and start rpc.statd ourselves in step 4.
if rpcinfo -p 127.0.0.1 >/dev/null 2>&1; then
  if ! rpcinfo -p >/dev/null 2>&1; then
    HOST_RPCBIND=yes
    echo "using the host rpcbind on port 111"
  fi
else
  RPCBIND_DIR=$(rpcbind_dir_kind 2>/dev/null) || RPCBIND_DIR="other (cannot read /proc/self/mountinfo)"
  case "$RPCBIND_DIR" in
    container | driver\ *)
      mkdir -p /run/rpcbind
      chown _rpc:root /run/rpcbind 2>/dev/null || true
      chmod 0755 /run/rpcbind 2>/dev/null || true
      service rpcbind start || echo "rpcbind start returned non-zero, continuing..."
      ;;
    *)
      # Possibly a host directory: leave it as it is (the image's _rpc user
      # can be a different user on the host) and keep rpcbind's state out of
      # it. Start rpcbind directly, without -w, since the init script
      # requires /run/rpcbind to be owned by _rpc.
      echo "/run/rpcbind is not the driver's state directory ($RPCBIND_DIR), for example with an older manifest; starting rpcbind without warm-start state and leaving the directory unchanged"
      RPCBIND_KEEP_STATE=no
      start-stop-daemon --start --quiet --oknodo --exec /usr/sbin/rpcbind \
        || echo "rpcbind start returned non-zero, continuing..."
      ;;
  esac
fi

# 3. Check if statd is already registered (existing node mount)
if rpcinfo -T udp 127.0.0.1 100024 >/dev/null 2>&1; then
  echo "statd already running on host"
  sed -i '/NEED_STATD/d' /etc/default/nfs-common 2>/dev/null || true
  echo "NEED_STATD=no" >> /etc/default/nfs-common
else
  echo "no statd found, proceeding with start"
  sed -i '/NEED_STATD/d' /etc/default/nfs-common 2>/dev/null || true
  echo "NEED_STATD=yes" >> /etc/default/nfs-common
fi

# 4. Attempt to start the service normally. With the host rpcbind, start
#    rpc.statd directly. Without a unix socket, statd registers over TCP to the
#    last inet entry in /etc/netconfig (tcp6, [::1]:111). Step 2 showed that
#    127.0.0.1:111 answers, so list the IPv4 entries last to register there;
#    [::1] may be missing (IPv6 disabled on lo) or not served by the host.
if [ "$HOST_RPCBIND" = yes ] && grep -q '^NEED_STATD=yes' /etc/default/nfs-common; then
  # Write next to /etc/netconfig and rename, so a failed write never leaves a
  # partial file. The change is container-local and rebuilt on every start.
  if { grep -Ev '^(udp|tcp)[[:space:]]' /etc/netconfig; grep -E '^(udp|tcp)[[:space:]]' /etc/netconfig; } >/etc/netconfig.ipv4-last; then
    mv -f /etc/netconfig.ipv4-last /etc/netconfig || echo "could not update /etc/netconfig" >&2
  else
    rm -f /etc/netconfig.ipv4-last
    echo "could not prepare /etc/netconfig" >&2
  fi
  start-stop-daemon --start --oknodo --quiet --pidfile /run/rpc.statd.pid --exec /usr/sbin/rpc.statd \
    || echo "rpc.statd failed to start with the host rpcbind" >&2
else
  service nfs-common start
fi

# 5. Verification Loop
MAX_RETRIES=5
COUNT=0
until rpcinfo -T udp 127.0.0.1 100024 >/dev/null 2>&1; do
  COUNT=$((COUNT + 1))
  if [ "$COUNT" -ge "$MAX_RETRIES" ]; then
    echo "--- DIAGNOSTIC FAILURE ---" >&2
    echo "statd failed to register after $MAX_RETRIES attempts." >&2
    echo "Current RPC services registered with portmapper:" >&2
    rpcinfo -p 127.0.0.1 >&2 || true
    service nfs-common status >&2 || true
    # Stop cleanly so rpcbind rewrites its warm-start state (it consumed the
    # files at start); otherwise PID 1 exiting SIGKILLs it and the kernel
    # lockd registration is lost.
    stop_services
    exit 1
  fi
  echo "Waiting for statd registration (attempt $COUNT/$MAX_RETRIES)..."
  sleep 2
done

echo "statd is healthy and registered."
sleep infinity &
wait $!
