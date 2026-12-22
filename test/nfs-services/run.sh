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
readonly ALL_SCENARIOS=(own_rpcbind host_rpcbind host_rpcbind_ipv6_off host_rpcbind_ipv4_only host_statd host_statd_lost host_statd_after)

WORKDIR=""
FAILURES=0

log() { echo "[$(date +%H:%M:%S)] $*"; }
fail() { echo "FAIL: $*" >&2; FAILURES=$((FAILURES + 1)); }

cleanup() {
  docker ps -aq --filter "name=^${PREFIX}-" | xargs -r docker rm -f >/dev/null 2>&1 || true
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

# start_nfs_services NAME HOST
start_nfs_services() {
  docker run -d --name "$1" --network "container:$2" \
    --security-opt no-new-privileges \
    -v "${SCRIPT}:/nfs_services_start.sh:ro" \
    -v "${WORKDIR}/rpcbind:/run/rpcbind" \
    --entrypoint /bin/sh "${IMAGE}" /nfs_services_start.sh >/dev/null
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
# stop writes rpcbind's warm-start files, and the next start loads them.
scenario_own_rpcbind() {
  local host="${PREFIX}-host" ctr="${PREFIX}-ctr"
  start_host "${host}" no no no no
  start_nfs_services "${ctr}" "${host}"
  wait_healthy "${ctr}" "${host}" || { fail "own rpcbind: statd did not register"; return; }
  stop_and_check "${ctr}"
  [[ -s "${WORKDIR}/rpcbind/rpcbind.xdr" && -s "${WORKDIR}/rpcbind/portmap.xdr" ]] \
    || fail "own rpcbind: no warm-start files after SIGTERM: $(ls -A "${WORKDIR}/rpcbind")"
  docker rm -f "${ctr}" >/dev/null
  start_nfs_services "${ctr}" "${host}"
  wait_healthy "${ctr}" "${host}" || fail "own rpcbind: restart with warm-start state failed"
  [[ ! -e "${WORKDIR}/rpcbind/rpcbind.xdr" && ! -e "${WORKDIR}/rpcbind/portmap.xdr" ]] \
    || fail "own rpcbind: warm-start files were not loaded on restart: $(ls -A "${WORKDIR}/rpcbind")"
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
# registered with the host rpcbind refuses to start. NFSv3 locking keeps
# working through the container's statd. This documents the behavior.
scenario_host_statd_after() {
  local host="${PREFIX}-host" ctr="${PREFIX}-ctr"
  start_host "${host}" no no yes no
  start_nfs_services "${ctr}" "${host}"
  wait_healthy "${ctr}" "${host}" || { fail "host statd after: container failed"; return; }
  if docker exec "${host}" /usr/sbin/rpc.statd >/dev/null 2>&1; then
    log "note: host rpc.statd started after the container's statd (known limitation not hit)"
  fi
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
