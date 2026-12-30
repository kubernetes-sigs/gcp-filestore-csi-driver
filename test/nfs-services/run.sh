#!/usr/bin/env bash
# Copyright 2026 The Kubernetes Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Tests deploy/kubernetes/nfs_services_start.sh in Docker, under the same
# conditions as the nfs-services container of the node DaemonSet:
#   - hostNetwork: the script container joins the network namespace of a
#     "host" container, which may run its own rpcbind and rpc.statd. The two
#     containers have separate /run directories and PID namespaces.
#   - default container capabilities (no CAP_SYS_PTRACE), plus no-new-privileges
#     (stricter than the manifest, which doesn't set allowPrivilegeEscalation).
#   - the rpc-run-dir hostPath is a host directory bind-mounted at
#     /run/rpcbind.
# The script under test is bind-mounted over /nfs_services_start.sh, so IMAGE
# only provides the rpcbind and nfs-common packages.
#
# Usage: test/nfs-services/run.sh [scenario...]
#   IMAGE   driver image (default: registry.k8s.io/cloud-provider-gcp/gcp-filestore-csi-driver:v1.14.5)
#   SCRIPT  script under test (default: deploy/kubernetes/nfs_services_start.sh)

set -o errexit
set -o nounset
set -o pipefail

readonly REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly IMAGE="${IMAGE:-registry.k8s.io/cloud-provider-gcp/gcp-filestore-csi-driver:v1.14.5}"
readonly SCRIPT="$(cd "$(dirname "${SCRIPT:-${REPO_ROOT}/deploy/kubernetes/nfs_services_start.sh}")" && pwd)/$(basename "${SCRIPT:-nfs_services_start.sh}")"
readonly PREFIX="nfs-services-test-$$"
readonly ALL_SCENARIOS=(rpcbind_dir_kind own_rpcbind no_rpcbind_mount legacy_host_rpcbind_dir legacy_host_run_dir unknown_rpcbind_mount legacy_host_rpcbind_dir_host_rpcbind legacy_statd_fails host_rpcbind host_rpcbind_ipv6_off host_rpcbind_ipv4_only host_statd host_statd_lost host_statd_after)

WORKDIR=""
RPCDIR=""
FAILURES=0

log() { echo "[$(date +%H:%M:%S)] $*"; }
fail() { echo "FAIL: $*" >&2; FAILURES=$((FAILURES + 1)); }

cleanup() {
  docker ps -aq --filter "name=^${PREFIX}-" | xargs -r docker rm -f >/dev/null 2>&1 || true
  docker volume ls -q --filter "name=^${PREFIX}-" | xargs -r docker volume rm >/dev/null 2>&1 || true
  if [[ -n "${WORKDIR}" ]]; then
    # Files in the warm-start directory are owned by the image's _rpc user.
    docker run --rm -v "${WORKDIR}:/w" --entrypoint sh "${IMAGE}" -c 'rm -rf /w/*' >/dev/null 2>&1 || true
    rm -rf "${WORKDIR}"
  fi
}
trap cleanup EXIT

# start_host NAME [ipv6_off] [ipv4_only] [rpcbind] [statd]
# Starts the "host" container that owns the network namespace.
start_host() {
  local name="$1" ipv6_off="$2" ipv4_only="$3" rpcbind="$4" statd="$5"
  local sysctl=() cmd=""
  [[ "${ipv6_off}" == yes ]] && sysctl=(--sysctl net.ipv6.conf.lo.disable_ipv6=1 --sysctl net.ipv6.conf.all.disable_ipv6=1)
  [[ "${ipv4_only}" == yes ]] && cmd+="grep -Ev '^(udp6|tcp6)[[:space:]]' /etc/netconfig >/tmp/nc && cat /tmp/nc >/etc/netconfig; "
  if [[ "${rpcbind}" == yes ]]; then
    cmd+="mkdir -p /run/rpcbind && chown _rpc:root /run/rpcbind && /usr/sbin/rpcbind -w; "
    [[ "${statd}" == yes ]] && cmd+="sleep 1; /usr/sbin/rpc.statd; "
  fi
  cmd+="exec sleep infinity"
  docker run -d --name "${name}" ${sysctl[@]+"${sysctl[@]}"} --entrypoint sh "${IMAGE}" -c "${cmd}" >/dev/null
  # Wait until the host daemons answer, so the script under test sees them.
  if [[ "${rpcbind}" == yes ]]; then
    wait_for "${name}" 'rpcinfo -p 127.0.0.1' || fail "${name}: host rpcbind did not start"
    if [[ "${statd}" == yes ]]; then
      wait_for "${name}" 'rpcinfo -T udp 127.0.0.1 100024' || fail "${name}: host rpc.statd did not start"
    fi
  else
    wait_for "${name}" 'true' || fail "${name}: host container did not start"
  fi
}

# wait_for NAME CMD: runs CMD in container NAME until it succeeds (up to 15s).
wait_for() {
  local i
  for i in $(seq 1 75); do
    docker exec "$1" sh -c "$2" >/dev/null 2>&1 && return 0
    sleep 0.2
  done
  return 1
}

# logged NAME TEXT: container NAME logged TEXT. Reads the whole log first, so
# an early `grep -q` exit can't SIGPIPE `docker logs` under pipefail.
logged() {
  local out
  out="$(docker logs "$1" 2>&1)"
  grep -qF "$2" <<<"${out}"
}

# start_nfs_services NAME HOST [MOUNT [DOCKER_ARG...]]: MOUNT is a docker
# --mount spec for /run/rpcbind (default: bind-mount ${RPCDIR}, like
# rpc-run-dir), or "none" for no mount there.
start_nfs_services() {
  local name="$1" host="$2" mount="${3:-type=bind,src=${RPCDIR},dst=/run/rpcbind}"
  local args=()
  [[ "${mount}" == none ]] || args+=(--mount "${mount}")
  args+=("${@:4}")
  docker run -d --name "${name}" --network "container:${host}" \
    --security-opt no-new-privileges \
    -v "${SCRIPT}:/nfs_services_start.sh:ro" \
    ${args[@]+"${args[@]}"} \
    --entrypoint /bin/sh "${IMAGE}" /nfs_services_start.sh >/dev/null
}

# rpcbind_cmdline NAME: command line of the one rpcbind in container NAME.
rpcbind_cmdline() {
  docker exec "$1" sh -c 'p=$(pidof rpcbind) && case "$p" in "" | *[!0-9]*) exit 1 ;; esac && tr "\0" " " </proc/$p/cmdline'
}

# xdr_has_statd DIR: rpcbind's warm-start files in host directory DIR contain
# an rpc.statd (program 100024 = 0x000186b8) registration. The files are
# owned by the image's _rpc user, so read them from a container.
xdr_has_statd() {
  docker run --rm -v "$1:/w:ro" --entrypoint sh "${IMAGE}" -c \
    'od -An -v -tx1 /w/rpcbind.xdr /w/portmap.xdr | tr -d " \n"' | grep -q 000186b8
}

# statd_registered HOST: rpc.statd answers on the shared port 111 (the liveness probe).
statd_registered() { docker exec "$1" rpcinfo -T udp 127.0.0.1 100024 >/dev/null 2>&1; }

# wait_healthy NAME HOST: waits for the script to report success.
wait_healthy() {
  local i
  for i in $(seq 1 30); do
    if logged "$1" "statd is healthy and registered"; then
      statd_registered "$2" && return 0
    fi
    if [[ "$(docker inspect -f '{{.State.Running}}' "$1")" != true ]]; then
      break
    fi
    sleep 1
  done
  docker logs "$1" 2>&1 | sed 's/^/    | /' >&2
  return 1
}

# stop_and_check NAME: SIGTERM like kubelet; the trap must exit 0 well within
# the default 30s termination grace period.
stop_and_check() {
  local start end code
  start=$(date +%s)
  docker stop -t 30 "$1" >/dev/null
  end=$(date +%s)
  code=$(docker inspect -f '{{.State.ExitCode}}' "$1")
  [[ "${code}" == 0 ]] || fail "$1: exit code ${code} after SIGTERM, want 0"
  (( end - start < 15 )) || fail "$1: took $((end - start))s to stop, want < 15s"
}

# rpc-run-dir. Like the manifest's hostPath (/run/gcp-filestore-csi/rpcbind),
# its path ends in gcp-filestore-csi/rpcbind, which the script requires before
# it keeps warm-start state there.
new_workdir() {
  WORKDIR="$(mktemp -d)"
  RPCDIR="${WORKDIR}/gcp-filestore-csi/rpcbind"
  mkdir -p "${RPCDIR}"
}

# --- scenarios ---------------------------------------------------------------

# No host rpcbind: the container runs its own rpcbind and statd. A graceful
# stop writes rpcbind's warm-start files after rpc.statd has unregistered, and
# the next start loads them.
scenario_own_rpcbind() {
  local host="${PREFIX}-host" ctr="${PREFIX}-ctr"
  start_host "${host}" no no no no
  start_nfs_services "${ctr}" "${host}"
  wait_healthy "${ctr}" "${host}" || { fail "own rpcbind: statd did not register"; return; }
  ! logged "${ctr}" "without warm-start state" || fail "own rpcbind: rpc-run-dir not recognized as the driver's state directory"
  [[ " $(rpcbind_cmdline "${ctr}" 2>/dev/null) " == *" -w "* ]] || fail "own rpcbind: rpcbind does not run with -w"
  stop_and_check "${ctr}"
  if [[ -s "${RPCDIR}/rpcbind.xdr" && -s "${RPCDIR}/portmap.xdr" ]]; then
    # rpc.statd must be stopped (and unregistered) before rpcbind writes its
    # state, or the next start would restore a registration for a dead statd.
    ! xdr_has_statd "${RPCDIR}" \
      || fail "own rpcbind: warm-start files contain an rpc.statd registration (rpcbind stopped before statd)"
  else
    fail "own rpcbind: no warm-start files after SIGTERM: $(ls -A "${RPCDIR}")"
  fi
  docker rm -f "${ctr}" >/dev/null
  start_nfs_services "${ctr}" "${host}"
  wait_healthy "${ctr}" "${host}" || fail "own rpcbind: restart with warm-start state failed"
  [[ ! -e "${RPCDIR}/rpcbind.xdr" && ! -e "${RPCDIR}/portmap.xdr" ]] \
    || fail "own rpcbind: warm-start files were not loaded on restart: $(ls -A "${RPCDIR}")"
}

# No volume at /run/rpcbind (manifests without rpc-run-dir): the directory is
# the container's own, so rpcbind runs with -w.
scenario_no_rpcbind_mount() {
  local host="${PREFIX}-host" ctr="${PREFIX}-ctr"
  start_host "${host}" no no no no
  start_nfs_services "${ctr}" "${host}" none
  wait_healthy "${ctr}" "${host}" || { fail "no mount: statd did not register"; return; }
  ! logged "${ctr}" "without warm-start state" || fail "no mount: the container's own /run/rpcbind not recognized"
  [[ " $(rpcbind_cmdline "${ctr}" 2>/dev/null) " == *" -w "* ]] || fail "no mount: rpcbind does not run with -w"
  stop_and_check "${ctr}"
}

# Older manifests mounted a host directory over /run/rpcbind: the host's own
# /run/rpcbind (v1.14.3 to v1.14.5) or all of the host's /run (v1.14.2). The
# script keeps warm-start state only in the container's own /run/rpcbind or
# the driver's rpc-run-dir, and treats any other mount as a possible host
# directory: it runs rpcbind without warm-start state, so it never reads or
# writes state files there, and leaves the directory's owner and mode as they
# are (the image's _rpc user can be another user on the host). A tmpfs volume
# stands in for the host's /run; the "host" container keeps it mounted at
# /hostrun.

# host_xdr_state HOST: content, inode and mtime of the warm-start files in the
# host container's /hostrun/rpcbind, or nothing (and non-zero) if any of them
# can't be read. A rewrite by the same rpcbind can leave the content
# unchanged, so the inode and mtime show it. XDR_STATE_RE matches a complete
# state (two checksums, two stat lines).
readonly XDR_STATE_RE='^([^;]+;){4}$'
host_xdr_state() {
  docker exec "$1" sh -c 'cd /hostrun/rpcbind && s=$(md5sum rpcbind.xdr portmap.xdr && stat -c "%n %i %y" rpcbind.xdr portmap.xdr) && printf "%s\n" "$s"' 2>/dev/null \
    | tr '\n' ';'
}

# host_dir_common NAME KIND UID:GID MODE HOST_RPCBIND STATD_FAILS
#   KIND rpcbind: the host's /run/rpcbind at /run/rpcbind (volume-subpath gives
#                 mount root "/rpcbind", as for a hostPath of /run/rpcbind)
#        run:     all of the host's /run at /run (mount root "/")
#        root:    a whole filesystem at /run/rpcbind (mount root "/"), a mount
#                 the script doesn't recognize
#   UID:GID MODE: owner and mode of the host's rpcbind directory
#   HOST_RPCBIND=yes: a host rpcbind owns port 111
#   STATD_FAILS: no; exit1 (rpc.statd exits 1, so `service nfs-common start`
#     fails and errexit ends the script); noregister (rpc.statd exits 0
#     without registering, so the script retries and takes its failure exit)
host_dir_common() {
  local name="$1" kind="$2" want="$3 $4" host_rpcbind="$5" statd_fails="$6"
  local host="${PREFIX}-host-$1" ctr="${PREFIX}-ctr-$1" vol="${PREFIX}-run-$1"
  local hostmnt seed mount expect cmd root before after owner cmdline state i
  local extra=()
  case "${kind}" in
    rpcbind)
      hostmnt="${vol}:/hostrun"
      seed="type=volume,src=${vol},dst=/run/rpcbind,volume-subpath=rpcbind"
      mount="${seed}" expect="/run/rpcbind /rpcbind" ;;
    run)
      hostmnt="${vol}:/hostrun"
      seed="type=volume,src=${vol},dst=/run/rpcbind,volume-subpath=rpcbind"
      mount="type=volume,src=${vol},dst=/run" expect="/run /" ;;
    root)
      hostmnt="${vol}:/hostrun/rpcbind"
      seed="type=volume,src=${vol},dst=/run/rpcbind"
      mount="${seed}" expect="/run/rpcbind /" ;;
  esac
  docker volume create --driver local --opt type=tmpfs --opt device=tmpfs --opt o=size=4m "${vol}" >/dev/null
  # The "host" keeps the tmpfs mounted, holds its rpcbind directory and, with
  # HOST_RPCBIND=yes, runs an rpcbind on port 111.
  cmd="mkdir -p /hostrun/rpcbind; "
  if [[ "${host_rpcbind}" == yes ]]; then
    cmd+="mkdir -p /run/rpcbind && chown _rpc:root /run/rpcbind && /usr/sbin/rpcbind -w; "
  fi
  docker run -d --name "${host}" -v "${hostmnt}" --entrypoint sh "${IMAGE}" -c "${cmd}exec sleep infinity" >/dev/null
  wait_for "${host}" 'test -d /hostrun/rpcbind' || { fail "${name}: host container did not start"; return; }
  if [[ "${host_rpcbind}" == yes ]]; then
    wait_for "${host}" 'rpcinfo -p 127.0.0.1' || { fail "${name}: host rpcbind did not start"; return; }
  fi
  # Give the host directory real warm-start files, as a host rpcbind leaves
  # them: run rpcbind -w in its own network namespace and stop it with SIGTERM.
  docker run --rm --mount "${seed}" --entrypoint sh "${IMAGE}" -c \
    'chown _rpc:root /run/rpcbind || exit 1; /usr/sbin/rpcbind -w -f & p=$!; sleep 1; kill -TERM $p; wait $p; true' >/dev/null 2>&1
  before="$(host_xdr_state "${host}")" || before=""
  [[ "${before}" =~ ${XDR_STATE_RE} ]] || { fail "${name}: test setup could not create host warm-start files: [${before}]"; return; }
  docker exec "${host}" chown "$3" /hostrun/rpcbind
  docker exec "${host}" chmod "$4" /hostrun/rpcbind
  owner="$(docker exec "${host}" stat -c '%u:%g %a' /hostrun/rpcbind)"
  [[ "${owner}" == "${want}" ]] || { fail "${name}: test setup gave owner '${owner}', want '${want}'"; return; }
  if [[ "${statd_fails}" != no ]]; then
    printf '#!/bin/sh\necho "test rpc.statd stub ran" >&2\nexit %s\n' "$([[ "${statd_fails}" == exit1 ]] && echo 1 || echo 0)" >"${WORKDIR}/rpc.statd"
    chmod 0755 "${WORKDIR}/rpc.statd"
    extra=(-v "${WORKDIR}/rpc.statd:/usr/sbin/rpc.statd:ro")
  fi
  start_nfs_services "${ctr}" "${host}" "${mount}" ${extra[@]+"${extra[@]}"}
  if [[ "${statd_fails}" != no ]]; then
    for i in $(seq 1 60); do
      [[ "$(docker inspect -f '{{.State.Running}}' "${ctr}")" == true ]] || break
      sleep 0.5
    done
    state="$(docker inspect -f '{{.State.Running}} {{.State.ExitCode}}' "${ctr}")"
    [[ "${state}" =~ ^false\ [1-9] ]] || fail "${name}: want the container to exit non-zero when rpc.statd fails, got '${state}'"
    logged "${ctr}" "test rpc.statd stub ran" || fail "${name}: the rpc.statd stub didn't run"
    logged "${ctr}" "starting rpcbind without warm-start state" \
      || fail "${name}: /run/rpcbind not treated as a possible host directory"
    if [[ "${statd_fails}" == noregister ]]; then
      logged "${ctr}" "DIAGNOSTIC FAILURE" || fail "${name}: the script didn't take its registration-failure exit"
    fi
  else
    root="$(docker exec "${ctr}" awk '$5 == "/run/rpcbind" || $5 == "/run" { m = $5 " " $4 } END { print m }' /proc/self/mountinfo 2>/dev/null || true)"
    [[ "${root}" == "${expect}" ]] || { fail "${name}: test setup gave mount '${root}', want '${expect}'"; return; }
    wait_healthy "${ctr}" "${host}" || { fail "${name}: statd did not register"; return; }
    if [[ "${host_rpcbind}" == yes ]]; then
      logged "${ctr}" "using the host rpcbind" || fail "${name}: host rpcbind not detected"
    else
      logged "${ctr}" "starting rpcbind without warm-start state" \
        || fail "${name}: /run/rpcbind not treated as a possible host directory"
      # rpcbind must not run with -w, which would load (and delete) the host
      # rpcbind's state files at start.
      cmdline="$(rpcbind_cmdline "${ctr}" 2>/dev/null)" || cmdline=""
      [[ -n "${cmdline}" ]] || fail "${name}: could not read rpcbind's command line"
      [[ " ${cmdline} " != *" -w "* ]] || fail "${name}: rpcbind runs with -w: ${cmdline}"
    fi
    stop_and_check "${ctr}"
  fi
  # The host rpcbind's files must be neither read (consumed) nor rewritten.
  after="$(host_xdr_state "${host}")" || after="(unreadable)"
  [[ "${after}" == "${before}" ]] \
    || fail "${name}: the host's warm-start files changed: before [${before}] after [${after}]"
  [[ "$(docker exec "${host}" ls -A /hostrun/rpcbind | sort | tr '\n' ' ')" == "portmap.xdr rpcbind.xdr " ]] \
    || fail "${name}: unexpected files in the host's rpcbind directory: $(docker exec "${host}" ls -A /hostrun/rpcbind)"
  [[ "$(docker exec "${host}" stat -c '%u:%g %a' /hostrun/rpcbind)" == "${owner}" ]] \
    || fail "${name}: the host's rpcbind directory owner or mode changed: before [${owner}] after [$(docker exec "${host}" stat -c '%u:%g %a' /hostrun/rpcbind)]"
}

# The host's /run/rpcbind at /run/rpcbind, with two owners: the host's rpc
# user has the image's _rpc UID (the container's rpcbind could read and write
# the host's state files), or is a user the image doesn't know, with a mode
# the image's _rpc user can't use.
scenario_legacy_host_rpcbind_dir() {
  host_dir_common same-uid rpcbind "100:0" 755 no no
  host_dir_common other-uid rpcbind "4242:4243" 750 no no
}
# All of the host's /run at /run (v1.14.2 manifests).
scenario_legacy_host_run_dir() { host_dir_common run-dir run "4242:4243" 750 no no; }
# A mount at /run/rpcbind that the script doesn't recognize.
scenario_unknown_rpcbind_mount() { host_dir_common fs-root root "4242:4243" 750 no no; }
# The host's /run/rpcbind at /run/rpcbind and a host rpcbind on port 111.
scenario_legacy_host_rpcbind_dir_host_rpcbind() { host_dir_common host-rpcbind rpcbind "4242:4243" 750 yes no; }
# The host's /run/rpcbind at /run/rpcbind and rpc.statd fails, either at start
# or by never registering: both exits leave the host directory as it is too.
scenario_legacy_statd_fails() {
  host_dir_common statd-exit1 rpcbind "100:0" 755 no exit1
  host_dir_common statd-noregister rpcbind "100:0" 755 no noregister
}

# rpcbind_dir_kind on mount tables the Docker scenarios can't build. Each case
# is NAME|WANT|mountinfo lines separated by ";".
scenario_rpcbind_dir_kind() {
  local out
  out="$(docker run --rm -v "${SCRIPT}:/s.sh:ro" --entrypoint bash "${IMAGE}" -c '
    eval "$(sed -n "/^rpcbind_dir_kind()/,/^}/p" /s.sh | sed "s#/proc/self/mountinfo#/tmp/mi#")"
    r="1 0 0:1 / / rw - overlay overlay rw"
    d="2 1 0:2 /gcp-filestore-csi/rpcbind /run/rpcbind rw - tmpfs tmpfs rw"
    while IFS="|" read -r name want lines; do
      [ -n "${name}" ] || continue
      printf "%s\n" "${lines}" | tr ";" "\n" >/tmp/mi
      got="$(rpcbind_dir_kind 2>/dev/null)" || got="(failed)"
      [ "${got}" = "${want}" ] || echo "${name}: got [${got}], want [${want}]"
    done <<EOF
no mount|container|${r}
serviceaccount under /run|container|${r};3 1 0:4 / /run/secrets/kubernetes.io/serviceaccount ro - tmpfs tmpfs ro
driver, host /run is tmpfs|driver /gcp-filestore-csi/rpcbind|${r};${d}
driver, host /run on rootfs|driver /run/gcp-filestore-csi/rpcbind|${r};2 1 8:1 /run/gcp-filestore-csi/rpcbind /run/rpcbind rw - ext4 /dev/sda1 rw
v1.14.3-5 host /run/rpcbind|other /run/rpcbind:/rpcbind|${r};2 1 0:2 /rpcbind /run/rpcbind rw - tmpfs tmpfs rw
host /var/run/rpcbind|other /run/rpcbind:/var/run/rpcbind|${r};2 1 8:1 /var/run/rpcbind /run/rpcbind rw - ext4 /dev/sda1 rw
v1.14.2 host /run|other /run:/|${r};2 1 0:2 / /run rw - tmpfs tmpfs rw
filesystem root at /run/rpcbind|other /run/rpcbind:/|${r};2 1 0:3 / /run/rpcbind rw - tmpfs tmpfs rw
look-alike name|other /run/rpcbind:/x-gcp-filestore-csi/rpcbind|${r};2 1 0:2 /x-gcp-filestore-csi/rpcbind /run/rpcbind rw - tmpfs tmpfs rw
driver subdirectory|other /run/rpcbind:/gcp-filestore-csi/rpcbind/sub|${r};2 1 0:2 /gcp-filestore-csi/rpcbind/sub /run/rpcbind rw - tmpfs tmpfs rw
host dir stacked on driver|other more than one mount at /run or /run/rpcbind|${r};${d};3 2 0:2 /rpcbind /run/rpcbind rw - tmpfs tmpfs rw
driver stacked on host dir|other more than one mount at /run or /run/rpcbind|${r};2 1 0:2 /rpcbind /run/rpcbind rw - tmpfs tmpfs rw;3 2 0:2 /gcp-filestore-csi/rpcbind /run/rpcbind rw - tmpfs tmpfs rw
two mounts at /run|other more than one mount at /run or /run/rpcbind|${r};2 1 0:2 / /run rw - tmpfs tmpfs rw;3 2 0:5 / /run rw - tmpfs tmpfs rw
/run mounted over driver|other /run:/|${r};${d};3 1 0:2 / /run rw - tmpfs tmpfs rw
driver mounted on a /run mount|driver /gcp-filestore-csi/rpcbind|${r};2 1 0:2 / /run rw - tmpfs tmpfs rw;3 2 0:2 /gcp-filestore-csi/rpcbind /run/rpcbind rw - tmpfs tmpfs rw
driver hidden under a /run mount|other /run:/|${r};2 1 0:2 / /run rw - tmpfs tmpfs rw;3 1 0:2 /gcp-filestore-csi/rpcbind /run/rpcbind rw - tmpfs tmpfs rw
driver without a root mount line|driver /gcp-filestore-csi/rpcbind|${d}
empty mountinfo|other no root mount|
EOF
    rm -f /tmp/mi
    got="$(rpcbind_dir_kind 2>/dev/null)" || got="(failed)"
    [ "${got}" = "(failed)" ] || echo "unreadable mountinfo: got [${got}], want a failure"
  ' 2>&1)" || out+=" (docker run failed)"
  [[ -z "${out}" ]] || fail "rpcbind_dir_kind: ${out}"
}

# A host rpcbind owns port 111 and no statd is registered (issue #1499).
host_rpcbind_common() {
  local ipv6_off="$1" ipv4_only="$2" label="$3"
  local host="${PREFIX}-host" ctr="${PREFIX}-ctr" before
  start_host "${host}" "${ipv6_off}" "${ipv4_only}" yes no
  before="$(stat -c '%u:%g %a' "${RPCDIR}")"
  start_nfs_services "${ctr}" "${host}"
  wait_healthy "${ctr}" "${host}" || { fail "${label}: statd did not register with the host rpcbind"; return; }
  logged "${ctr}" "using the host rpcbind" || fail "${label}: host rpcbind not detected"
  stop_and_check "${ctr}"
  # Separate PID namespaces already keep the trap away from the host rpcbind;
  # this also guards against running the pod with hostPID.
  docker exec "${host}" rpcinfo -p 127.0.0.1 >/dev/null 2>&1 || fail "${label}: host rpcbind stopped with the container"
  ! statd_registered "${host}" || fail "${label}: statd still registered after the container stopped"
  [[ -z "$(ls -A "${RPCDIR}")" ]] || fail "${label}: container wrote to rpc-run-dir while using the host rpcbind"
  [[ "$(stat -c '%u:%g %a' "${RPCDIR}")" == "${before}" ]] \
    || fail "${label}: container changed rpc-run-dir ownership or mode while using the host rpcbind"
}
scenario_host_rpcbind() { host_rpcbind_common no no "host rpcbind"; }
scenario_host_rpcbind_ipv6_off() { host_rpcbind_common yes no "host rpcbind, IPv6 off on lo"; }
scenario_host_rpcbind_ipv4_only() { host_rpcbind_common no yes "host rpcbind listening on IPv4 only"; }

# Host rpcbind and host statd: the container reuses the host statd.
scenario_host_statd() {
  local host="${PREFIX}-host" ctr="${PREFIX}-ctr"
  start_host "${host}" no no yes yes
  start_nfs_services "${ctr}" "${host}"
  wait_healthy "${ctr}" "${host}" || { fail "host statd: script failed"; return; }
  logged "${ctr}" "statd already running on host" || fail "host statd: host statd not reused"
  stop_and_check "${ctr}"
  statd_registered "${host}" || fail "host statd: host statd unregistered by the container stop"
}

# The host statd goes away and the container restarts (as after a liveness
# probe failure): the container must start its own statd on the host rpcbind.
scenario_host_statd_lost() {
  local host="${PREFIX}-host" ctr="${PREFIX}-ctr"
  start_host "${host}" no no yes yes
  start_nfs_services "${ctr}" "${host}"
  wait_healthy "${ctr}" "${host}" || { fail "host statd lost: first start failed"; return; }
  docker exec "${host}" sh -c 'kill "$(pidof rpc.statd)"'
  wait_for "${host}" '! rpcinfo -T udp 127.0.0.1 100024' || fail "host statd lost: host statd still registered"
  docker rm -f "${ctr}" >/dev/null
  start_nfs_services "${ctr}" "${host}"
  wait_healthy "${ctr}" "${host}" || fail "host statd lost: restart did not start its own statd"
}

# Known limitation: a host rpc.statd started after the container's statd
# registered with the host rpcbind refuses to start ("Statd service already
# running!"), and NFSv3 locking keeps working through the container's statd.
scenario_host_statd_after() {
  local host="${PREFIX}-host" ctr="${PREFIX}-ctr"
  start_host "${host}" no no yes no
  start_nfs_services "${ctr}" "${host}"
  wait_healthy "${ctr}" "${host}" || { fail "host statd after: container failed"; return; }
  if docker exec "${host}" /usr/sbin/rpc.statd >/dev/null 2>&1; then
    fail "host statd after: a host rpc.statd started next to the container's statd"
  fi
  docker exec "${host}" sh -c '! pidof rpc.statd' >/dev/null 2>&1 \
    || fail "host statd after: a host rpc.statd is running"
  docker exec "${ctr}" pidof rpc.statd >/dev/null 2>&1 \
    || fail "host statd after: the container's rpc.statd is no longer running"
  statd_registered "${host}" || fail "host statd after: no statd registered"
}

# --- main ----------------------------------------------------------------------

command -v docker >/dev/null || { echo "docker is required" >&2; exit 1; }
[[ -f "${SCRIPT}" ]] || { echo "script not found: ${SCRIPT}" >&2; exit 1; }
docker image inspect "${IMAGE}" >/dev/null 2>&1 || docker pull -q "${IMAGE}" >/dev/null

scenarios=("$@")
[[ ${#scenarios[@]} -gt 0 ]] || scenarios=("${ALL_SCENARIOS[@]}")
log "image:  ${IMAGE}"
log "script: ${SCRIPT}"
for s in "${scenarios[@]}"; do
  before=${FAILURES}
  new_workdir
  log "=== ${s}"
  "scenario_${s}"
  cleanup
  WORKDIR=""
  if (( FAILURES == before )); then log "PASS ${s}"; else log "FAIL ${s}"; fi
done
if (( FAILURES > 0 )); then
  echo "${FAILURES} check(s) failed" >&2
  exit 1
fi
log "all scenarios passed"
