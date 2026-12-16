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

# Restore read-write IP ACLs on mountable volumes in a Filestore VolumePool
# when rolling back to a CSI driver version without ControllerPublishVolume.
#
# If --feature-volume-pool-warm was ever enabled on a cluster, rolling back
# either the controller or the node plugin past this release is unsupported.
# This script scans all targeted volumes first and aborts (exit 2, 0 PATCHes)
# in both dry-run and --yes modes if any targeted volume is WARM or COLD.
# Defaults to dry-run; pass --yes to apply changes.

set -euo pipefail

DEFAULT_ENDPOINT="https://file.googleapis.com"

print_usage() {
  cat << 'EOF'
Usage: ./rollback_ip_acls.sh --project <PROJECT> --location <LOCATION> --pool <POOL> --ranges <CIDRS> [OPTIONS]

Restores read-write IP ACLs on mountable volumes (HOT or unspecified state with
a mount point) when rolling back to a driver without ControllerPublishVolume.
Defaults to dry-run; pass --yes to send PATCH requests.

UNSUPPORTED FOR WARM/COLD CLUSTERS: If --feature-volume-pool-warm was ever
enabled on a cluster, rolling back either the controller or the node plugin
past this release is unsupported. Before sending any PATCH, this script scans
all targeted volumes and exits 2 (zero PATCHes) if any volume is WARM or COLD.

WARNING: Without --volumes, this scans and overwrites IP ACLs on EVERY
mountable volume in the VolumePool (including volumes owned by other clusters
sharing the pool). Use --volumes to target specific HOT volumes in a shared pool.

Required Options:
  -p, --project <PROJECT_ID>     GCP project ID hosting the VolumePool.
  -l, --location <LOCATION>      GCP region or zone of the VolumePool (e.g., us-central1).
  -v, --pool <VOLUMEPOOL_NAME>   Name of the Filestore VolumePool.
  --ranges <CIDR1,CIDR2,...>     Comma-separated IPv4 addresses or CIDRs (1..64) to grant READ_WRITE access.

Optional Options:
  --volumes <VOL1,VOL2,...>      Comma-separated volume IDs to target directly (skips pool LIST).
  --endpoint <URL>               Filestore API endpoint (default: https://file.googleapis.com).
  --yes                          Apply PATCH requests (without --yes, runs in dry-run mode).
  --dry-run                      Explicit dry-run (default; cannot be combined with --yes).
  -h, --help                     Show this help message and exit.
EOF
}

PROJECT=""
LOCATION=""
POOL_NAME=""
ENDPOINT="${DEFAULT_ENDPOINT}"
RANGES=""
VOLUMES=""
APPLY="false"
DRY_RUN_FLAG="false"

require_value() {
  if [[ $# -lt 2 || -z "$2" ]]; then
    echo "Error: option $1 requires a non-empty value" >&2
    exit 1
  fi
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    -h|--help)
      print_usage
      exit 0
      ;;
    -p|--project)
      require_value "$@"
      PROJECT="$2"
      shift 2
      ;;
    -l|--location)
      require_value "$@"
      LOCATION="$2"
      shift 2
      ;;
    -v|--pool)
      require_value "$@"
      POOL_NAME="$2"
      shift 2
      ;;
    --endpoint)
      require_value "$@"
      ENDPOINT="$2"
      shift 2
      ;;
    --ranges)
      require_value "$@"
      RANGES="$2"
      shift 2
      ;;
    --volumes)
      require_value "$@"
      VOLUMES="$2"
      shift 2
      ;;
    --yes)
      APPLY="true"
      shift
      ;;
    --dry-run)
      DRY_RUN_FLAG="true"
      shift
      ;;
    *)
      echo "Unknown option: $1" >&2
      echo "Run $0 --help for usage details." >&2
      exit 1
      ;;
  esac
done

if [[ "${APPLY}" == "true" && "${DRY_RUN_FLAG}" == "true" ]]; then
  echo "Error: --yes and --dry-run cannot be used together" >&2
  exit 1
fi

if [[ -z "${PROJECT}" || -z "${LOCATION}" || -z "${POOL_NAME}" || -z "${RANGES}" ]]; then
  echo "Error: --project, --location, --pool, and --ranges are required." >&2
  print_usage >&2
  exit 1
fi

validate_segment() {
  local label="$1" value="$2" pattern="$3"
  if [[ ! "${value}" =~ ${pattern} ]]; then
    echo "Error: invalid ${label}: ${value}" >&2
    exit 1
  fi
}

validate_segment "project" "${PROJECT}" '^[a-zA-Z0-9][a-zA-Z0-9._:-]*$'
validate_segment "location" "${LOCATION}" '^[a-z0-9][a-z0-9-]*$'
validate_segment "pool" "${POOL_NAME}" '^[a-z0-9][a-z0-9-]*$'

if [[ "${ENDPOINT}" == *"@"* || "${ENDPOINT}" == *"?"* || "${ENDPOINT}" == *"#"* || "${ENDPOINT}" == *[[:space:]]* ]]; then
  echo "Error: --endpoint must not contain userinfo (@), query, fragment, or whitespace (got ${ENDPOINT})" >&2
  exit 1
fi
RE_HTTPS_ENDPOINT='^https://[^/@]+(/.*)?$'
RE_LOOPBACK_HTTP_ENDPOINT='^http://(127\.0\.0\.1|localhost|\[::1\])(:[0-9]+)?(/.*)?$'
if [[ ! "${ENDPOINT}" =~ ${RE_HTTPS_ENDPOINT} && ! "${ENDPOINT}" =~ ${RE_LOOPBACK_HTTP_ENDPOINT} ]]; then
  echo "Error: --endpoint must use https:// (http:// is allowed only for loopback 127.0.0.1, localhost, or [::1]; got ${ENDPOINT})" >&2
  exit 1
fi

validate_ipv4_range() {
  local entry="$1"
  local re='^([0-9]{1,3})\.([0-9]{1,3})\.([0-9]{1,3})\.([0-9]{1,3})(/([0-9]{1,2}))?$'
  if [[ ! "${entry}" =~ ${re} ]]; then
    return 1
  fi
  local o1="${BASH_REMATCH[1]}" o2="${BASH_REMATCH[2]}" o3="${BASH_REMATCH[3]}" o4="${BASH_REMATCH[4]}"
  local prefix="${BASH_REMATCH[6]:-}"
  local o
  for o in "${o1}" "${o2}" "${o3}" "${o4}"; do
    if [[ "${#o}" -gt 1 && "${o}" == 0* ]] || (( 10#${o} > 255 )); then
      return 1
    fi
  done
  if [[ -n "${prefix}" ]]; then
    if [[ "${#prefix}" -gt 1 && "${prefix}" == 0* ]] || (( 10#${prefix} > 32 )); then
      return 1
    fi
  fi
  return 0
}

if [[ "${RANGES}" == *$'\n'* || "${RANGES}" == *$'\r'* ]]; then
  echo "Error: --ranges must not contain newlines" >&2
  exit 1
fi
if [[ "${RANGES}" == ,* || "${RANGES}" == *, || "${RANGES}" == *,,* ]]; then
  echo "Error: --ranges contains an empty entry: ${RANGES}" >&2
  exit 1
fi
PARSED_RANGES=()
IFS=',' read -r -a RAW_RANGES <<< "${RANGES}"
for raw_entry in "${RAW_RANGES[@]}"; do
  trimmed="${raw_entry#"${raw_entry%%[![:space:]]*}"}"
  trimmed="${trimmed%"${trimmed##*[![:space:]]}"}"
  if [[ -z "${trimmed}" ]]; then
    echo "Error: --ranges contains an empty entry: ${RANGES}" >&2
    exit 1
  fi
  if ! validate_ipv4_range "${trimmed}"; then
    echo "Error: invalid IPv4 address or CIDR in --ranges: ${trimmed}" >&2
    exit 1
  fi
  PARSED_RANGES+=("${trimmed}")
done
if [[ "${#PARSED_RANGES[@]}" -eq 0 ]]; then
  echo "Error: --ranges must contain at least one IPv4 address or CIDR" >&2
  exit 1
fi
MAX_IP_RANGES=64
if [[ "${#PARSED_RANGES[@]}" -gt "${MAX_IP_RANGES}" ]]; then
  echo "Error: --ranges contains ${#PARSED_RANGES[@]} entries, but Filestore allows at most ${MAX_IP_RANGES}" >&2
  exit 1
fi

PARSED_VOLUMES=()
if [[ -n "${VOLUMES}" ]]; then
  if [[ "${VOLUMES}" == *$'\n'* || "${VOLUMES}" == *$'\r'* ]]; then
    echo "Error: --volumes must not contain newlines" >&2
    exit 1
  fi
  if [[ "${VOLUMES}" == ,* || "${VOLUMES}" == *, || "${VOLUMES}" == *,,* ]]; then
    echo "Error: --volumes contains an empty entry: ${VOLUMES}" >&2
    exit 1
  fi
  VOL_ID_RE='^[a-z]([-a-z0-9]{0,61}[a-z0-9])?$'
  SEEN_VOL_IDS=$'\n'
  IFS=',' read -r -a RAW_VOLUMES <<< "${VOLUMES}"
  for raw_vol in "${RAW_VOLUMES[@]}"; do
    trimmed="${raw_vol#"${raw_vol%%[![:space:]]*}"}"
    trimmed="${trimmed%"${trimmed##*[![:space:]]}"}"
    if [[ -z "${trimmed}" ]]; then
      echo "Error: --volumes contains an empty entry: ${VOLUMES}" >&2
      exit 1
    fi
    if [[ ! "${trimmed}" =~ ${VOL_ID_RE} ]]; then
      echo "Error: invalid volume ID in --volumes: ${trimmed}" >&2
      exit 1
    fi
    if [[ "${SEEN_VOL_IDS}" != *$'\n'"${trimmed}"$'\n'* ]]; then
      SEEN_VOL_IDS+="${trimmed}"$'\n'
      PARSED_VOLUMES+=("${trimmed}")
    fi
  done
fi

for cmd in jq curl gcloud; do
  if ! command -v "${cmd}" >/dev/null 2>&1; then
    echo "Error: ${cmd} is required" >&2
    exit 1
  fi
done

BODY="$(printf '%s\n' "${PARSED_RANGES[@]}" | jq -R . | jq -sc '{ipAcls: [{ipRanges: ., accessMode: "READ_WRITE", squashMode: "NO_ROOT_SQUASH", securityFlavors: ["AUTH_SYS"]}]}')"

API="${ENDPOINT%/}/v1beta1"
POOL="projects/${PROJECT}/locations/${LOCATION}/volumePools/${POOL_NAME}"
PROJECT_RE="${PROJECT//./[.]}"
VOL_PATTERN="^projects/(${PROJECT_RE}|[0-9]+)/locations/${LOCATION}/volumePools/${POOL_NAME}/volumes/[a-z0-9][a-z0-9-]*$"
MAX_PAGES=1000

validate_token() {
  local token="$1"
  if [[ -z "${token}" || "${token}" == *'"'* || "${token}" == *'\'* || "${token}" == *[[:space:]]* || "${token}" == *$'\n'* || "${token}" == *$'\r'* ]]; then
    echo "Error: gcloud auth print-access-token returned an empty or malformed token" >&2
    exit 1
  fi
}

refresh_token() {
  TOKEN="$(gcloud auth print-access-token)"
  validate_token "${TOKEN}"
}

api_curl() {
  local raw status body curl_rc=0
  raw="$(printf 'header = "Authorization: Bearer %s"\n' "${TOKEN}" | curl -K - -sS -g --connect-timeout 15 --max-time 60 -w '\n%{http_code}' "$@")" || curl_rc=$?
  if [[ "${curl_rc}" -ne 0 ]]; then
    if [[ "${raw}" == *$'\n'* ]]; then
      body="${raw%$'\n'*}"
      [[ -n "${body}" ]] && printf '%s\n' "${body}" >&2
    elif [[ -n "${raw}" ]]; then
      printf '%s\n' "${raw}" >&2
    fi
    return "${curl_rc}"
  fi
  if [[ "${raw}" == *$'\n'* ]]; then
    status="${raw##*$'\n'}"
    body="${raw%$'\n'*}"
  else
    status="${raw}"
    body=""
  fi
  if [[ ! "${status}" =~ ^[0-9]{3}$ ]]; then
    echo "Error: unexpected HTTP status from curl: ${status}" >&2
    return 1
  fi
  if (( 10#${status} < 200 || 10#${status} >= 300 )); then
    echo "Error: API request failed with HTTP ${status}:" >&2
    [[ -n "${body}" ]] && printf '%s\n' "${body}" >&2
    return 1
  fi
  printf '%s' "${body}"
}

WARM_COLD_VOLS=()
TARGET_VOLS=()
SKIPPED_VOLS=()
INVALID_VOLS=()

classify_volume_record() {
  local vol_state="$1" has_mp="$2" vol_name="$3" fallback_name="${4:-}"
  local display="${vol_name:-${fallback_name}}"
  if [[ "${vol_state}" == "WARM" || "${vol_state}" == "COLD" ]]; then
    WARM_COLD_VOLS+=("${display} (${vol_state})")
  elif [[ ("${vol_state}" == "HOT" || "${vol_state}" == "STATE_UNSPECIFIED") && "${has_mp}" == "true" ]]; then
    if [[ ! "${vol_name}" =~ ${VOL_PATTERN} ]]; then
      INVALID_VOLS+=("${vol_name}")
      return 0
    fi
    TARGET_VOLS+=("${vol_name}")
  else
    SKIPPED_VOLS+=("${display} (state=${vol_state})")
  fi
}

VOL_RECORD_JQ='[((.state // "") | if . == "" then "STATE_UNSPECIFIED" else . end), (((.mountPoint.ipAddress // "") != "" and (.mountPoint.mountName // "") != "") | tostring), (.name // "")] | map(tostring | if (explode | any(. == 0 or . == 10 or . == 13 or . == 31)) then error("unexpected control character in API volume field") else . end) | join("\u001f")'

# Phase 1: Collect and validate all targeted volumes before sending any PATCH.
if [[ "${#PARSED_VOLUMES[@]}" -gt 0 ]]; then
  IDX=0
  for vol_id in "${PARSED_VOLUMES[@]}"; do
    if (( IDX % 100 == 0 )); then
      refresh_token
    fi
    IDX=$((IDX + 1))
    RESP="$(api_curl -- "${API}/${POOL}/volumes/${vol_id}")"
    RECORD="$(printf '%s' "${RESP}" | jq -r "${VOL_RECORD_JQ}")"
    if [[ -z "${RECORD}" ]]; then
      echo "Error: empty API response for volume ${POOL}/volumes/${vol_id}" >&2
      exit 1
    fi
    IFS=$'\x1f' read -r vol_state has_mp vol_name <<< "${RECORD}"
    classify_volume_record "${vol_state}" "${has_mp}" "${vol_name}" "${POOL}/volumes/${vol_id}"
  done
else
  PAGE=0
  PAGE_TOKEN=""
  SEEN_PAGE_TOKENS=$'\n'
  while :; do
    PAGE=$((PAGE + 1))
    if [[ "${PAGE}" -gt "${MAX_PAGES}" ]]; then
      echo "Error: exceeded maximum of ${MAX_PAGES} volume list pages" >&2
      exit 1
    fi
    refresh_token
    CURL_ARGS=(-G --data-urlencode "pageSize=100")
    if [[ -n "${PAGE_TOKEN}" ]]; then
      CURL_ARGS+=(--data-urlencode "pageToken=${PAGE_TOKEN}")
    fi
    RESP="$(api_curl "${CURL_ARGS[@]}" -- "${API}/${POOL}/volumes")"
    RECORDS="$(printf '%s' "${RESP}" | jq -r ".volumes[]? | ${VOL_RECORD_JQ}")"
    if [[ -n "${RECORDS}" ]]; then
      while IFS=$'\x1f' read -r vol_state has_mp vol_name; do
        [[ -z "${vol_state}" && -z "${has_mp}" && -z "${vol_name}" ]] && continue
        classify_volume_record "${vol_state}" "${has_mp}" "${vol_name}"
      done <<< "${RECORDS}"
    fi
    NEXT_PAGE_TOKEN="$(printf '%s' "${RESP}" | jq -r '.nextPageToken // empty')"
    [[ -z "${NEXT_PAGE_TOKEN}" ]] && break
    if [[ "${SEEN_PAGE_TOKENS}" == *$'\n'"${NEXT_PAGE_TOKEN}"$'\n'* ]]; then
      echo "Error: list volumes returned repeated nextPageToken: ${NEXT_PAGE_TOKEN}" >&2
      exit 1
    fi
    SEEN_PAGE_TOKENS+="${NEXT_PAGE_TOKEN}"$'\n'
    PAGE_TOKEN="${NEXT_PAGE_TOKEN}"
  done
fi

# Preflight: abort before any PATCH if any targeted volume is WARM or COLD.
if [[ "${#WARM_COLD_VOLS[@]}" -gt 0 ]]; then
  echo "Error: found ${#WARM_COLD_VOLS[@]} WARM/COLD volume(s); rolling back either the controller or the node plugin past this release is unsupported if --feature-volume-pool-warm was ever enabled:" >&2
  for v in "${WARM_COLD_VOLS[@]}"; do
    echo "  - ${v}" >&2
  done
  echo "Zero volumes were patched. If multiple clusters share this VolumePool and only other clusters have WARM/COLD volumes, re-run with --volumes <vol1,vol2,...> to target only this cluster's HOT volumes." >&2
  exit 2
fi

if [[ "${#INVALID_VOLS[@]}" -gt 0 ]]; then
  for bad_vol in "${INVALID_VOLS[@]}"; do
    echo "Error: refusing unexpected volume resource name from API: ${bad_vol}" >&2
  done
  exit 1
fi

# Phase 2: Warn on non-mountable transitional volumes and preview/patch HOT volumes.
if [[ "${#SKIPPED_VOLS[@]}" -gt 0 ]]; then
  for skipped in "${SKIPPED_VOLS[@]}"; do
    echo "Warning: skipping non-mountable volume ${skipped}" >&2
  done
fi

FAILED=0
IDX=0
if [[ "${#TARGET_VOLS[@]}" -gt 0 ]]; then
  for vol in "${TARGET_VOLS[@]}"; do
    if [[ ! "${vol}" =~ ${VOL_PATTERN} ]]; then
      echo "Error: refusing unexpected volume resource name from API: ${vol}" >&2
      FAILED=1
      continue
    fi
    if [[ "${APPLY}" != "true" ]]; then
      echo "[DRY-RUN] Would restore the IP ACLs of ${vol} with ${BODY}"
      continue
    fi
    if (( IDX % 100 == 0 )); then
      refresh_token
    fi
    IDX=$((IDX + 1))
    if api_curl -X PATCH -H "Content-Type: application/json" -d "${BODY}" -- "${API}/${vol}?updateMask=ipAcls" >/dev/null; then
      echo "Restored the IP ACLs of ${vol}"
    else
      echo "FAILED to restore the IP ACLs of ${vol}" >&2
      FAILED=1
    fi
  done
fi

if [[ "${APPLY}" != "true" && "${FAILED}" -eq 0 ]]; then
  echo "Dry-run complete (no changes applied). Re-run with --yes to apply."
fi

exit "${FAILED}"
