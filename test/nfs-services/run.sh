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
readonly ALL_SCENARIOS=(own_rpcbind legacy_host_rpcbind_dir host_rpcbind host_rpcbind_ipv6_off host_rpcbind_ipv4_only host_statd host_statd_lost host_statd_after)

WORKDIR=""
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

# start_nfs_services NAME HOST [MOUNT]: MOUNT is a docker --mount spec for
# /run/rpcbind (default: bind-mount ${WORKDIR}/rpcbind, like rpc-run-dir).
start_nfs_services() {
  local mount="${3:-type=bind,src=${WORKDIR}/rpcbind,dst=/run/rpcbind}"
  docker run -d --name "$1" --network "container:$2" \
    --security-opt no-new-privileges \
    -v "${SCRIPT}:/nfs_services_start.sh:ro" \
    --mount "${mount}" \
    --entrypoint /bin/sh "${IMAGE}" /nfs_services_start.sh >/dev/null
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

new_workdir() {
  WORKDIR="$(mktemp -d)"
  mkdir -p "${WORKDIR}/rpcbind"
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
  stop_and_check "${ctr}"
  if [[ -s "${WORKDIR}/rpcbind/rpcbind.xdr" && -s "${WORKDIR}/rpcbind/portmap.xdr" ]]; then
    # rpc.statd must be stopped (and unregistered) before rpcbind writes its
    # state, or the next start would restore a registration for a dead statd.
    ! xdr_has_statd "${WORKDIR}/rpcbind" \
      || fail "own rpcbind: warm-start files contain an rpc.statd registration (rpcbind stopped before statd)"
  else
    fail "own rpcbind: no warm-start files after SIGTERM: $(ls -A "${WORKDIR}/rpcbind")"
  fi
  docker rm -f "${ctr}" >/dev/null
  start_nfs_services "${ctr}" "${host}"
  wait_healthy "${ctr}" "${host}" || fail "own rpcbind: restart with warm-start state failed"
  [[ ! -e "${WORKDIR}/rpcbind/rpcbind.xdr" && ! -e "${WORKDIR}/rpcbind/portmap.xdr" ]] \
    || fail "own rpcbind: warm-start files were not loaded on restart: $(ls -A "${WORKDIR}/rpcbind")"
}

# Older manifests mounted the host's own /run/rpcbind at /run/rpcbind. The
# container must then run rpcbind without warm-start state, so it never writes
# (or reads) state files in the host rpcbind's directory, and must not change
# the directory's owner or mode: the image's _rpc user can be another user on
# the host. A tmpfs volume mounted with volume-subpath=rpcbind gives the mount
# the same source path ("/rpcbind" in /proc/self/mountinfo) as a hostPath of
# the host's /run/rpcbind. Two host directory owners:
#   - the host's rpc user has the image's _rpc UID, so the container's rpcbind
#     could read and write the host's state files;
#   - a host user the image doesn't know, with a mode the image's _rpc user
#     can't use.
scenario_legacy_host_rpcbind_dir() {
  legacy_host_rpcbind_dir_common "100:0" 755 same-uid
  legacy_host_rpcbind_dir_common "4242:4243" 750 other-uid
}

# host_xdr_state HOST: content, inode and mtime of the warm-start files in the
# host container's /hostrun/rpcbind. A rewrite by the same rpcbind can leave
# the content unchanged, so the inode and mtime show it.
host_xdr_state() {
  docker exec "$1" sh -c 'cd /hostrun/rpcbind && md5sum rpcbind.xdr portmap.xdr && stat -c "%n %i %y" rpcbind.xdr portmap.xdr' 2>/dev/null \
    | tr '\n' ';' || true
}

# legacy_host_rpcbind_dir_common UID:GID MODE LABEL
legacy_host_rpcbind_dir_common() {
  local want="$1 $2" label="legacy dir ($3)"
  local host="${PREFIX}-host-$3" ctr="${PREFIX}-ctr-$3" vol="${PREFIX}-run-$3" root before after cmdline owner
  docker volume create --driver local --opt type=tmpfs --opt device=tmpfs --opt o=size=4m "${vol}" >/dev/null
  # The "host" keeps the tmpfs mounted and holds its rpcbind directory.
  docker run -d --name "${host}" -v "${vol}:/hostrun" --entrypoint sh "${IMAGE}" \
    -c 'mkdir -p /hostrun/rpcbind && exec sleep infinity' >/dev/null
  wait_for "${host}" 'test -d /hostrun/rpcbind' || { fail "${label}: host container did not start"; return; }
  # Give the host directory real warm-start files, as a host rpcbind leaves
  # them: run rpcbind -w in its own network namespace and stop it with SIGTERM.
  docker run --rm --mount "type=volume,src=${vol},dst=/run/rpcbind,volume-subpath=rpcbind" \
    --entrypoint sh "${IMAGE}" -c \
    'chown _rpc:root /run/rpcbind && /usr/sbin/rpcbind -w -f & p=$!; sleep 1; kill -TERM $p; wait $p; true' >/dev/null 2>&1
  before="$(host_xdr_state "${host}")"
  [[ -n "${before}" ]] || { fail "${label}: test setup could not create host warm-start files"; return; }
  docker exec "${host}" chown "$1" /hostrun/rpcbind
  docker exec "${host}" chmod "$2" /hostrun/rpcbind
  owner="$(docker exec "${host}" stat -c '%u:%g %a' /hostrun/rpcbind)"
  [[ "${owner}" == "${want}" ]] || { fail "${label}: test setup gave owner '${owner}', want '${want}'"; return; }
  start_nfs_services "${ctr}" "${host}" "type=volume,src=${vol},dst=/run/rpcbind,volume-subpath=rpcbind"
  root="$(docker exec "${ctr}" awk '$5 == "/run/rpcbind" { print $4 }' /proc/self/mountinfo 2>/dev/null || true)"
  [[ "${root}" == /rpcbind ]] || { fail "${label}: test setup gave mount root '${root}', want /rpcbind"; return; }
  wait_healthy "${ctr}" "${host}" || { fail "${label}: statd did not register"; return; }
  logged "${ctr}" "starting rpcbind without warm-start state" || fail "${label}: host /run/rpcbind mount not detected"
  # rpcbind must not run with -w, which would load (and delete) the host
  # rpcbind's state files at start.
  cmdline="$(docker exec "${ctr}" sh -c 'tr "\0" " " </proc/$(pidof rpcbind)/cmdline' 2>/dev/null || true)"
  [[ -n "${cmdline}" ]] || fail "${label}: could not read rpcbind's command line"
  [[ " ${cmdline} " != *" -w "* ]] || fail "${label}: rpcbind runs with -w: ${cmdline}"
  stop_and_check "${ctr}"
  # The host rpcbind's files must be neither read (consumed) nor rewritten.
  after="$(host_xdr_state "${host}")"
  [[ "${after}" == "${before}" ]] \
    || fail "${label}: the host's warm-start files changed: before [${before}] after [${after}]"
  [[ "$(docker exec "${host}" ls -A /hostrun/rpcbind | sort | tr '\n' ' ')" == "portmap.xdr rpcbind.xdr " ]] \
    || fail "${label}: unexpected files in the host's /run/rpcbind: $(docker exec "${host}" ls -A /hostrun/rpcbind)"
  [[ "$(docker exec "${host}" stat -c '%u:%g %a' /hostrun/rpcbind)" == "${owner}" ]] \
    || fail "${label}: the host's /run/rpcbind owner or mode changed: before [${owner}] after [$(docker exec "${host}" stat -c '%u:%g %a' /hostrun/rpcbind)]"
}

# A host rpcbind owns port 111 and no statd is registered (issue #1499).
host_rpcbind_common() {
  local ipv6_off="$1" ipv4_only="$2" label="$3"
  local host="${PREFIX}-host" ctr="${PREFIX}-ctr" before
  start_host "${host}" "${ipv6_off}" "${ipv4_only}" yes no
  before="$(stat -c '%u:%g %a' "${WORKDIR}/rpcbind")"
  start_nfs_services "${ctr}" "${host}"
  wait_healthy "${ctr}" "${host}" || { fail "${label}: statd did not register with the host rpcbind"; return; }
  logged "${ctr}" "using the host rpcbind" || fail "${label}: host rpcbind not detected"
  stop_and_check "${ctr}"
  # Separate PID namespaces already keep the trap away from the host rpcbind;
  # this also guards against running the pod with hostPID.
  docker exec "${host}" rpcinfo -p 127.0.0.1 >/dev/null 2>&1 || fail "${label}: host rpcbind stopped with the container"
  ! statd_registered "${host}" || fail "${label}: statd still registered after the container stopped"
  [[ -z "$(ls -A "${WORKDIR}/rpcbind")" ]] || fail "${label}: container wrote to rpc-run-dir while using the host rpcbind"
  [[ "$(stat -c '%u:%g %a' "${WORKDIR}/rpcbind")" == "${before}" ]] \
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
