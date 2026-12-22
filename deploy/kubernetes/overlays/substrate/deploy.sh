#!/usr/bin/env bash

# Deploy GKE Substrate integration overlay for GCP Filestore CSI Driver.
#
# Supports both Substrate v1.0.x (CSIDriverConfig CRD + StorageClass) and
# Substrate v1.1+ (CsiDriver + ExternalVolumeClass via `kubectl ate`),
# auto-detecting what the target cluster serves.
#
# Usage: ./deploy.sh [OPTIONS]
#
# Note: All options can alternatively be provided as environment variables
#       (PROJECT_ID, GCP_SERVICE_ACCOUNT, VOLUMEPOOL_LOCATION, VOLUMEPOOL_NAME,
#       STORAGECLASS_NAME, EXTERNAL_VOLUME_CLASS, REPLACE_STORAGECLASS=true).
#       Command-line arguments will always take precedence over environment variables.
#
# Node-first rollout: on a cluster that already runs the node DaemonSet, deploy.sh
#       rolls out the DaemonSet to every node before it updates the controller, and
#       waits up to NODE_ROLLOUT_TIMEOUT (a non-zero duration such as 30m or 1h30m, default 30m).
#
# Required Options:
#   -p, --project-id             GCP project ID where Filestore and GKE are hosted.
#
# Optional IAM Overrides:
#   -s, --service-account        An existing Google Service Account (GSA) email that already
#                                possesses the 'roles/file.editor' role. Use this to bypass
#                                default Service Account creation if you manage IAM externally.
#                                Otherwise, the script will automatically create a default GSA
#                                and bind the proper IAM roles for you.
# Optional VolumePool Class Automation:
#   Provide both volumepool-location and volumepool-name to automatically generate and register a
#   ready-to-use ExternalVolumeClass (Substrate v1.1+) or StorageClass (Substrate v1.0.x).
#   -l, --volumepool-location    GCP region or zone (e.g., 'us-central1') where your VolumePool resides.
#   -v, --volumepool-name        The actual name of the FiFA VolumePool to bind the class to.
#   --external-volume-class      Custom ExternalVolumeClass name (Substrate v1.1+, DNS-1123 label, no dots).
#                                Defaults to 'substrate-volumepool' (or prompts interactively).
#   -c, --storageclass-name      Custom StorageClass name (Substrate v1.0.x).
#                                Defaults to 'substrate-volumepool-sc' (or prompts interactively).
#   --replace-storageclass       Substrate v1.0.x: if the StorageClass already exists and only its
#                                parameters.mount-options differs from the template, delete and
#                                re-create it with the template's settings. Without this flag,
#                                deploy.sh leaves it unchanged and warns.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../../../.." && pwd)"

CSI_DRIVER_NAME="csi-filestore"
CSI_DRIVER_ID="filestore.csi.storage.gke.io"
CSI_CONTROLLER_HOST="csi-filestore-controller.gcp-filestore-csi-driver.svc.cluster.local"
CSI_CONTROLLER_PORT=10000
CSI_TLS_SERVER_NAME="csi-filestore-controller.gcp-filestore-csi-driver.svc"

print_usage() {
  cat << 'EOF'
Usage: ./deploy.sh [OPTIONS]

Note: All options can alternatively be provided as environment variables
      (PROJECT_ID, GCP_SERVICE_ACCOUNT, VOLUMEPOOL_LOCATION, VOLUMEPOOL_NAME,
      STORAGECLASS_NAME, EXTERNAL_VOLUME_CLASS, REPLACE_STORAGECLASS=true).
      Command-line arguments will always take precedence over environment variables.

Node-first rollout: on a cluster that already runs the node DaemonSet, deploy.sh
      rolls out the DaemonSet to every node before it updates the controller, and
      waits up to NODE_ROLLOUT_TIMEOUT (a non-zero duration such as 30m or 1h30m, default 30m).

Required Options:
  -p, --project-id             GCP project ID where Filestore and GKE are hosted.

Optional IAM Overrides:
  -s, --service-account        An existing Google Service Account (GSA) email that already
                               possesses the 'roles/file.editor' role. Use this to bypass
                               default Service Account creation if you manage IAM externally.
                               Otherwise, the script will automatically create a default GSA
                               and bind the proper IAM roles for you.

Optional VolumePool Class Automation:
  Provide both volumepool-location and volumepool-name to automatically generate and register a
  ready-to-use ExternalVolumeClass (Substrate v1.1+) or StorageClass (Substrate v1.0.x).
  -l, --volumepool-location    GCP region or zone (e.g., 'us-central1') where your VolumePool resides.
  -v, --volumepool-name        The actual name of the FiFA VolumePool to bind the class to.
  --external-volume-class      Custom ExternalVolumeClass name (Substrate v1.1+, DNS-1123 label, no dots).
                               Defaults to 'substrate-volumepool' (or prompts interactively).
  -c, --storageclass-name      Custom StorageClass name (Substrate v1.0.x).
                               Defaults to 'substrate-volumepool-sc' (or prompts interactively).
  --replace-storageclass       Substrate v1.0.x: if the StorageClass already exists and only its
                               parameters.mount-options differs from the template, delete and
                               re-create it with the template's settings. Without this flag,
                               deploy.sh leaves it unchanged and warns.
EOF
}

# Initialize variables
PROJ=""
SA=""
LOC=""
VP=""
SC=""
EVC=""
REPL=""

# Parse arguments
while [[ $# -gt 0 ]]; do
  case $1 in
    -h|--help)                   print_usage; exit 0 ;;
    -p|--project-id)             PROJ="$2"; shift 2 ;;
    -s|--service-account)        SA="$2"; shift 2 ;;
    -l|--volumepool-location)    LOC="$2"; shift 2 ;;
    -v|--volumepool-name)        VP="$2"; shift 2 ;;
    -c|--storageclass-name)      SC="$2"; shift 2 ;;
    --external-volume-class)     EVC="$2"; shift 2 ;;
    --replace-storageclass)      REPL="true"; shift ;;
    *) echo "Unknown option: $1"; echo "Run ./deploy.sh --help for usage details."; exit 1 ;;
  esac
done

# Fallback to Environment Variables
PROJECT_ID="${PROJ:-${PROJECT_ID:-}}"
GCP_SERVICE_ACCOUNT="${SA:-${GCP_SERVICE_ACCOUNT:-}}"
VOLUMEPOOL_LOCATION="${LOC:-${VOLUMEPOOL_LOCATION:-}}"
VOLUMEPOOL_NAME="${VP:-${VOLUMEPOOL_NAME:-}}"
STORAGECLASS_NAME="${SC:-${STORAGECLASS_NAME:-}}"
EXTERNAL_VOLUME_CLASS="${EVC:-${EXTERNAL_VOLUME_CLASS:-}}"
REPLACE_STORAGECLASS="${REPL:-${REPLACE_STORAGECLASS:-false}}"
if [[ "${REPLACE_STORAGECLASS}" != "true" && "${REPLACE_STORAGECLASS}" != "false" ]]; then
  echo "❌ [ERROR] REPLACE_STORAGECLASS must be true or false, not '${REPLACE_STORAGECLASS}'." >&2
  exit 1
fi
# Hours, minutes and seconds, in that order and up to 5 digits each, such as 30m
# or 1h30m. Reject 0, which makes kubectl wait forever; sub-second units, which
# time out at once; and values that overflow kubectl's duration, which kubectl
# would reject only after the node DaemonSet was applied.
NODE_ROLLOUT_TIMEOUT="${NODE_ROLLOUT_TIMEOUT:-30m}"
if [[ ! "${NODE_ROLLOUT_TIMEOUT}" =~ ^([0-9]{1,5}h)?([0-9]{1,5}m)?([0-9]{1,5}s)?$ || ! "${NODE_ROLLOUT_TIMEOUT}" =~ [1-9] ]]; then
  echo "❌ [ERROR] NODE_ROLLOUT_TIMEOUT must be a non-zero duration in hours, minutes and seconds (in that order, up to 5 digits each), such as 30m or 1h30m, not '${NODE_ROLLOUT_TIMEOUT}'." >&2
  exit 1
fi

echo "================================================================="
echo "  🚀 GKE Substrate Filestore CSI Driver Overlay Deployment"
echo "================================================================="

# 1. Validate Required Environment Variables
if [[ -z "${PROJECT_ID:-}" ]]; then
  echo "" >&2
  echo "❌ [ERROR] PROJECT_ID is required but not set." >&2
  echo "   Use flag --project-id or set PROJECT_ID environment variable." >&2
  echo "" >&2
  exit 1
fi

CUSTOM_GSA_PROVIDED=false
if [[ -n "${GCP_SERVICE_ACCOUNT:-}" ]]; then
  CUSTOM_GSA_PROVIDED=true
fi
GCP_SERVICE_ACCOUNT="${GCP_SERVICE_ACCOUNT:-substrate-filestore-csi@${PROJECT_ID}.iam.gserviceaccount.com}"

echo "📋 Configuration:"
echo "   - GCP Project ID       : ${PROJECT_ID}"
echo "   - GCP Service Account  : ${GCP_SERVICE_ACCOUNT}"
[[ -n "$VOLUMEPOOL_LOCATION" ]] && echo "   - VolumePool Location  : ${VOLUMEPOOL_LOCATION}"
[[ -n "$VOLUMEPOOL_NAME" ]] && echo "   - VolumePool Name      : ${VOLUMEPOOL_NAME}"
[[ -n "$EXTERNAL_VOLUME_CLASS" ]] && echo "   - ExternalVolumeClass  : ${EXTERNAL_VOLUME_CLASS}"
[[ -n "$STORAGECLASS_NAME" ]] && echo "   - StorageClass Name    : ${STORAGECLASS_NAME}"
echo "================================================================="

# 2. Detect Substrate CSI Registration API (read-only, before mutating IAM or the cluster)
HAS_CRD=false
if kubectl get crd csidriverconfigs.ate.dev >/dev/null 2>&1; then
  HAS_CRD=true
fi

HAS_ATE_API=false
MISSING_KUBECTL_ATE=false
OLD_KUBECTL_ATE=false

if command -v kubectl-ate >/dev/null 2>&1; then
  probe_err_file="$(mktemp)"
  probe_rc=0
  probe_out="$(kubectl ate get csi-drivers -o json 2>"${probe_err_file}")" || probe_rc=$?
  probe_err="$(cat "${probe_err_file}")"
  rm -f "${probe_err_file}"

  if [[ "${probe_rc}" -eq 0 ]]; then
    trimmed_out="${probe_out#"${probe_out%%[![:space:]]*}"}"
    if [[ "${trimmed_out}" == "{"* ]]; then
      HAS_ATE_API=true
    else
      # Older kubectl-ate binaries without requireSubcommand print help with exit 0.
      OLD_KUBECTL_ATE=true
    fi
  elif [[ "${probe_err}" == *"unknown subcommand"* ]]; then
    # Substrate v1.0.x kubectl-ate rejects unknown subcommands with exit 1.
    OLD_KUBECTL_ATE=true
  elif [[ "${probe_err}" == *"code = Unimplemented"* ]]; then
    # Substrate v1.0.x ate-api-server does not implement ListCsiDrivers.
    HAS_ATE_API=false
  else
    echo "" >&2
    echo "❌ [ERROR] Failed to probe Substrate CsiDriver API via 'kubectl ate get csi-drivers -o json':" >&2
    printf '%s\n' "${probe_err}" >&2
    exit 1
  fi
else
  MISSING_KUBECTL_ATE=true
fi

if [[ "${HAS_ATE_API}" == "true" ]]; then
  SUBSTRATE_MODE="v1.1"
  if [[ "${HAS_CRD}" == "true" ]]; then
    echo "ℹ️  Detected Substrate v1.1+ CsiDriver API (ignoring leftover csidriverconfigs.ate.dev CRD)."
  fi
elif [[ "${HAS_CRD}" == "true" ]]; then
  SUBSTRATE_MODE="v1.0"
  if [[ "${OLD_KUBECTL_ATE}" == "true" ]]; then
    echo "⚠️  Warning: kubectl-ate does not support 'csi-drivers'. Using CSIDriverConfig CRD (Substrate v1.0.x)." >&2
    echo "   If this cluster was upgraded to Substrate v1.1+, upgrade kubectl-ate and re-run this script." >&2
  elif [[ "${MISSING_KUBECTL_ATE}" == "true" ]]; then
    echo "ℹ️  kubectl-ate not found; using CSIDriverConfig CRD (Substrate v1.0.x)."
    echo "   If this cluster was upgraded to Substrate v1.1+, install kubectl-ate and re-run this script."
  fi
else
  echo "" >&2
  echo "❌ [ERROR] Neither the Substrate v1.1+ CsiDriver API nor the v1.0.x csidriverconfigs.ate.dev CRD is available." >&2
  if [[ "${MISSING_KUBECTL_ATE}" == "true" ]]; then
    echo "   Install kubectl-ate (v1.1+) from https://github.com/agent-substrate/substrate and ensure it is on your PATH," >&2
    echo "   or verify that Substrate is deployed on this cluster." >&2
  elif [[ "${OLD_KUBECTL_ATE}" == "true" ]]; then
    echo "   Your kubectl-ate binary does not support 'csi-drivers'. Upgrade kubectl-ate to v1.1+ and re-run." >&2
  else
    echo "   Deploy Substrate on this cluster before running this script." >&2
  fi
  exit 1
fi

if [[ "${SUBSTRATE_MODE}" == "v1.1" && -n "${STORAGECLASS_NAME:-}" && -z "${EXTERNAL_VOLUME_CLASS:-}" ]]; then
  echo "" >&2
  echo "❌ [ERROR] --storageclass-name / STORAGECLASS_NAME is only for Substrate v1.0.x." >&2
  echo "   This cluster serves Substrate v1.1+; use --external-volume-class / EXTERNAL_VOLUME_CLASS instead." >&2
  exit 1
fi
if [[ "${SUBSTRATE_MODE}" == "v1.0" && -n "${EXTERNAL_VOLUME_CLASS:-}" && -z "${STORAGECLASS_NAME:-}" ]]; then
  echo "" >&2
  echo "❌ [ERROR] --external-volume-class / EXTERNAL_VOLUME_CLASS requires Substrate v1.1+." >&2
  echo "   This cluster serves Substrate v1.0.x (CSIDriverConfig CRD); use --storageclass-name / STORAGECLASS_NAME instead." >&2
  exit 1
fi
if [[ "${SUBSTRATE_MODE}" == "v1.1" && "${REPLACE_STORAGECLASS}" == "true" ]]; then
  echo "ℹ️  --replace-storageclass / REPLACE_STORAGECLASS applies only to Substrate v1.0.x StorageClasses; ignoring it on this Substrate v1.1+ cluster."
fi

# 3. Configure Service Account & IAM Bindings
echo "🔐 Configuring Service Account & IAM Bindings..."

if [[ "${CUSTOM_GSA_PROVIDED}" == "false" ]]; then
  echo "   - Verifying default Service Account existence..."
  if ! gcloud iam service-accounts describe "${GCP_SERVICE_ACCOUNT}" --project="${PROJECT_ID}" >/dev/null 2>&1; then
    echo "   - Service Account not found. Creating 'substrate-filestore-csi'..."
    gcloud iam service-accounts create "substrate-filestore-csi" \
      --project="${PROJECT_ID}" \
      --display-name="GCP Filestore CSI Driver Substrate Service Account"
  else
    echo "   - Service Account already exists (Skipping creation)."
  fi

  echo "   - Granting 'roles/file.editor' to the default Service Account on project ${PROJECT_ID}..."
  gcloud projects add-iam-policy-binding "${PROJECT_ID}" \
      --member="serviceAccount:${GCP_SERVICE_ACCOUNT}" \
      --role="roles/file.editor" \
      --condition=None >/dev/null 2>&1 || true
else
  echo "   - Custom GSA explicitly provided. Verifying 'roles/file.editor' permission..."
  if ! gcloud projects get-iam-policy "${PROJECT_ID}" \
      --flatten="bindings[].members" \
      --format="value(bindings.role)" \
      --filter="bindings.members:serviceAccount:${GCP_SERVICE_ACCOUNT}" | grep -q 'roles/file.editor'; then
    echo "" >&2
    echo "❌ [ERROR] The provided custom Service Account lacks 'roles/file.editor' on project ${PROJECT_ID}." >&2
    echo "   Please grant it to the Custom SA before running this script," >&2
    echo "   OR do not pass the --service-account (or GCP_SERVICE_ACCOUNT env var)" >&2
    echo "   to let this script automatically create and bind a default Service Account for you." >&2
    echo "" >&2
    exit 1
  fi
  echo "   - Custom GSA has required permissions. Proceeding..."
fi

echo "   - Binding Workload Identity User role to the Kubernetes ServiceAccount..."
gcloud iam service-accounts add-iam-policy-binding "${GCP_SERVICE_ACCOUNT}" \
    --project="${PROJECT_ID}" \
    --role="roles/iam.workloadIdentityUser" \
    --member="serviceAccount:${PROJECT_ID}.svc.id.goog[gcp-filestore-csi-driver/gcp-filestore-csi-controller-sa]" \
    --condition=None >/dev/null 2>&1 || true

# 4. Render serviceaccount_patch.yaml from template
echo "⚙️  Generating serviceaccount_patch.yaml with service account '${GCP_SERVICE_ACCOUNT}'..."
sed -e "s|\${GCP_SERVICE_ACCOUNT}|${GCP_SERVICE_ACCOUNT}|g" \
    "${SCRIPT_DIR}/serviceaccount_patch.yaml.tmpl" > "${SCRIPT_DIR}/serviceaccount_patch.yaml"

# 5. Apply Kustomize Overlay, updating the node plugin first on existing clusters.
#    controller_patch.yaml sets --feature-volume-pool-warm=true. A controller with
#    that flag that publishes a volume to a node running an older node plugin can
#    make the node mount a volume without a mount point or a stale share (see
#    README.md "Upgrade order and rolling back"). So on a cluster that already runs
#    the node DaemonSet, roll out the overlay's DaemonSet, the only object labeled
#    role=node-plugin, to every node before applying the rest of the overlay, which
#    updates the controller. A new cluster has no node plugin to wait for.
CSI_NAMESPACE="gcp-filestore-csi-driver"
NODE_DAEMONSET="gcp-filestore-csi-node"
# node_patch.yaml labels the DaemonSet with it; controller_rollout_test.go checks
# that no other rendered object has it. The node-first pass applies only objects
# with this label, so anything the DaemonSet newly depends on (a ServiceAccount,
# ConfigMap, PriorityClass or RBAC) must carry it too, or the rollout can't finish.
NODE_SELECTOR="role=node-plugin"
# Only NotFound counts as a new cluster; any other error stops the script.
if ! NODE_DAEMONSET_FOUND="$(kubectl -n "${CSI_NAMESPACE}" get daemonset "${NODE_DAEMONSET}" --ignore-not-found -o name)"; then
  echo "" >&2
  echo "❌ [ERROR] Couldn't check for DaemonSet ${CSI_NAMESPACE}/${NODE_DAEMONSET}, so the overlay was not applied." >&2
  echo "" >&2
  exit 1
fi
if [[ -n "${NODE_DAEMONSET_FOUND}" ]]; then
  echo "📦 Updating the node DaemonSet on every node before the controller..."
  if ! kubectl apply -k "${SCRIPT_DIR}" --selector="${NODE_SELECTOR}"; then
    echo "" >&2
    echo "❌ [ERROR] Couldn't apply the node DaemonSet, so the controller was left unchanged." >&2
    echo "" >&2
    exit 1
  fi
  echo "   - Waiting up to ${NODE_ROLLOUT_TIMEOUT} for the node DaemonSet rollout (set NODE_ROLLOUT_TIMEOUT to change it)..."
  if ! kubectl -n "${CSI_NAMESPACE}" rollout status "daemonset/${NODE_DAEMONSET}" --timeout="${NODE_ROLLOUT_TIMEOUT}"; then
    echo "" >&2
    echo "❌ [ERROR] The node DaemonSet rollout didn't finish, so the controller was left unchanged." >&2
    echo "   Check the node pods: kubectl -n ${CSI_NAMESPACE} get pods -l ${NODE_SELECTOR} -o wide" >&2
    echo "   Fix them, then re-run deploy.sh (with a larger NODE_ROLLOUT_TIMEOUT on large clusters)." >&2
    echo "" >&2
    exit 1
  fi
fi
echo "📦 Applying Substrate Filestore CSI Driver Overlay via Kustomize..."
kubectl apply -k "${SCRIPT_DIR}"

# 6. Register CSI Driver and Optional VolumePool Class
if [[ "${SUBSTRATE_MODE}" == "v1.1" ]]; then
  echo "🔌 Registering Substrate CsiDriver '${CSI_DRIVER_NAME}'..."
  if create_out="$(kubectl ate --preview create csi-driver -f "${SCRIPT_DIR}/csi_driver.yaml" 2>&1)"; then
    printf '%s\n' "${create_out}"
  elif [[ "${create_out}" == *"code = AlreadyExists"* ]]; then
    if ! command -v jq >/dev/null 2>&1; then
      echo "" >&2
      echo "❌ [ERROR] CsiDriver '${CSI_DRIVER_NAME}' already exists, and jq is required to verify or reconcile its spec." >&2
      echo "   Install jq and re-run this script." >&2
      exit 1
    fi
    existing_driver="$(kubectl ate get csi-driver "${CSI_DRIVER_NAME}" -o json)"
    existing_driver_id="$(printf '%s\n' "${existing_driver}" | jq -r '.driverName // ""')"
    if [[ "${existing_driver_id}" != "${CSI_DRIVER_ID}" ]]; then
      echo "" >&2
      echo "❌ [ERROR] CsiDriver '${CSI_DRIVER_NAME}' already exists with immutable driverName '${existing_driver_id}' (expected '${CSI_DRIVER_ID}')." >&2
      echo "   Delete and recreate it: kubectl ate delete csi-driver ${CSI_DRIVER_NAME}" >&2
      exit 1
    fi
    if printf '%s\n' "${existing_driver}" | jq -e \
        --arg host "${CSI_CONTROLLER_HOST}" \
        --argjson port "${CSI_CONTROLLER_PORT}" \
        --arg sni "${CSI_TLS_SERVER_NAME}" '
        .controllerEndpoint.host == $host and
        .controllerEndpoint.port == $port and
        (.tls.serverName // "") == $sni
      ' >/dev/null; then
      echo "   - CsiDriver '${CSI_DRIVER_NAME}' already exists with matching spec; keeping it."
    else
      echo "   - CsiDriver '${CSI_DRIVER_NAME}' exists with different endpoint or TLS config; updating..."
      printf '%s\n' "${existing_driver}" | jq \
        --arg driver "${CSI_DRIVER_ID}" \
        --arg host "${CSI_CONTROLLER_HOST}" \
        --argjson port "${CSI_CONTROLLER_PORT}" \
        --arg sni "${CSI_TLS_SERVER_NAME}" '{
          metadata: {name: .metadata.name, uid: .metadata.uid, version: .metadata.version},
          driverName: $driver,
          controllerEndpoint: {host: $host, port: $port},
          tls: {serverName: $sni}
        }' | kubectl ate --preview update csi-driver -f -
    fi
  elif [[ "${create_out}" == *"code = FailedPrecondition"* && "${create_out}" == *"requires the ExternalVolumes preview gate"* ]]; then
    echo "" >&2
    echo "❌ [ERROR] ate-api-server does not have the ExternalVolumes preview gate enabled." >&2
    echo "   Deploy Substrate with --preview=ExternalVolumes and re-run this script." >&2
    printf '%s\n' "${create_out}" >&2
    exit 1
  elif [[ "${create_out}" == *"code = FailedPrecondition"* && "${create_out}" == *"driver_name"* && "${create_out}" == *"already exists"* ]]; then
    echo "" >&2
    echo "❌ [ERROR] Another CsiDriver already registers '${CSI_DRIVER_ID}'." >&2
    echo "   Inspect existing drivers with 'kubectl ate get csi-drivers' and delete or update the conflicting resource." >&2
    printf '%s\n' "${create_out}" >&2
    exit 1
  else
    printf '%s\n' "${create_out}" >&2
    exit 1
  fi

  if [[ -n "${VOLUMEPOOL_LOCATION:-}" && -n "${VOLUMEPOOL_NAME:-}" ]]; then
    if [[ -z "${EXTERNAL_VOLUME_CLASS:-}" ]]; then
      if [ -t 0 ]; then
        read -r -p "💬 No ExternalVolumeClass name provided. Enter custom name or press Enter for default [substrate-volumepool]: " USER_EVC_NAME || USER_EVC_NAME=""
      else
        USER_EVC_NAME=""
      fi
      EXTERNAL_VOLUME_CLASS="${USER_EVC_NAME:-substrate-volumepool}"
    fi
    EXPECTED_VOLUME_POOL="projects/${PROJECT_ID}/locations/${VOLUMEPOOL_LOCATION}/volumePools/${VOLUMEPOOL_NAME}"
    echo "📦 Creating ExternalVolumeClass '${EXTERNAL_VOLUME_CLASS}'..."
    if evc_out="$(sed -e "s|<PROJECT_ID>|${PROJECT_ID}|g" \
        -e "s|<LOCATION>|${VOLUMEPOOL_LOCATION}|g" \
        -e "s|<VOLUMEPOOL_NAME>|${VOLUMEPOOL_NAME}|g" \
        -e "s|<EXTERNAL_VOLUME_CLASS_NAME>|${EXTERNAL_VOLUME_CLASS}|g" \
        "${REPO_ROOT}/examples/kubernetes/substrate/externalvolumeclass.yaml.tmpl" | kubectl ate --preview create external-volume-class -f - 2>&1)"; then
      printf '%s\n' "${evc_out}"
    elif [[ "${evc_out}" == *"code = AlreadyExists"* ]]; then
      if ! command -v jq >/dev/null 2>&1; then
        echo "" >&2
        echo "❌ [ERROR] ExternalVolumeClass '${EXTERNAL_VOLUME_CLASS}' already exists, and jq is required to verify it matches the requested VolumePool." >&2
        echo "   Install jq and re-run this script." >&2
        exit 1
      fi
      existing_json="$(kubectl ate get external-volume-class "${EXTERNAL_VOLUME_CLASS}" -o json)"
      if ! printf '%s\n' "${existing_json}" | jq -e --arg vp "${EXPECTED_VOLUME_POOL}" --arg drv "${CSI_DRIVER_NAME}" '
        .csi.csiDriver.name == $drv and
        (.csi.parameters // {}) == {"volume-pool": $vp} and
        (.csi.mountOptions // []) == []
      ' >/dev/null; then
        echo "" >&2
        echo "❌ [ERROR] ExternalVolumeClass '${EXTERNAL_VOLUME_CLASS}' already exists with a different spec." >&2
        echo "   ExternalVolumeClass resources are immutable. Delete and recreate it:" >&2
        echo "     kubectl ate delete external-volume-class ${EXTERNAL_VOLUME_CLASS}" >&2
        exit 1
      fi
      echo "   - ExternalVolumeClass '${EXTERNAL_VOLUME_CLASS}' already exists with matching spec; keeping it."
    elif [[ "${evc_out}" == *"code = FailedPrecondition"* && "${evc_out}" == *"requires the ExternalVolumes preview gate"* ]]; then
      echo "" >&2
      echo "❌ [ERROR] ate-api-server does not have the ExternalVolumes preview gate enabled." >&2
      echo "   Deploy Substrate with --preview=ExternalVolumes and re-run this script." >&2
      printf '%s\n' "${evc_out}" >&2
      exit 1
    else
      printf '%s\n' "${evc_out}" >&2
      exit 1
    fi
  fi
else
  echo "🔌 Applying Substrate CSIDriverConfig CRD (Substrate v1.0.x)..."
  kubectl apply -f "${SCRIPT_DIR}/csi_driver_config.yaml"

  if [[ -n "${VOLUMEPOOL_LOCATION:-}" && -n "${VOLUMEPOOL_NAME:-}" ]]; then
    if [[ -z "${STORAGECLASS_NAME:-}" ]]; then
      if [ -t 0 ]; then
        read -r -p "💬 No StorageClass name provided. Enter custom name or press Enter for default [substrate-volumepool-sc]: " USER_SC_NAME || USER_SC_NAME=""
      else
        USER_SC_NAME=""
      fi
      STORAGECLASS_NAME="${USER_SC_NAME:-substrate-volumepool-sc}"
    fi
    SC_MANIFEST="$(sed -e "s|<PROJECT_ID>|${PROJECT_ID}|g" \
        -e "s|<LOCATION>|${VOLUMEPOOL_LOCATION}|g" \
        -e "s|<VOLUMEPOOL_NAME>|${VOLUMEPOOL_NAME}|g" \
        -e "s|<STORAGECLASS_NAME>|${STORAGECLASS_NAME}|g" \
        "${REPO_ROOT}/examples/kubernetes/substrate/storageclass.yaml.tmpl")"

    # a. Fail immediately if an existing StorageClass belongs to another driver.
    #    Only NotFound counts as missing; any other error stops the script.
    HAVE_PROVISIONER="$(kubectl get storageclass --ignore-not-found -o go-template='{{.provisioner}}' -- "${STORAGECLASS_NAME}")"
    if [[ -n "${HAVE_PROVISIONER}" ]]; then
      WANT_PROVISIONER="$(printf '%s\n' "${SC_MANIFEST}" | kubectl patch --local -f - --type=merge -p '{}' -o go-template='{{.provisioner}}')"
      if [[ "${WANT_PROVISIONER}" != "${HAVE_PROVISIONER}" ]]; then
        echo "" >&2
        echo "❌ [ERROR] StorageClass '${STORAGECLASS_NAME}' already exists with provisioner '${HAVE_PROVISIONER}', not '${WANT_PROVISIONER}'." >&2
        echo "   It may belong to another driver, so it was left unchanged. Re-run deploy.sh with another --storageclass-name." >&2
        echo "" >&2
        exit 1
      fi
    fi

    # b. If the class exists, compare its immutable fields with the template.
    #    Kubernetes treats provisioner, parameters, reclaimPolicy and
    #    volumeBindingMode as immutable; the provisioner was checked above.
    #    MOUNT_OPTIONS_ONLY is true when parameters.mount-options is the only
    #    immutable difference.
    SC_IMMUTABLE_TEMPLATE='reclaimPolicy={{.reclaimPolicy}}{{"\n"}}volumeBindingMode={{.volumeBindingMode}}{{"\n"}}{{range $k, $v := .parameters}}parameters.{{$k}}={{$v}}{{"\n"}}{{end}}'
    MOUNT_OPTIONS_ONLY=false
    if [[ -n "${HAVE_PROVISIONER}" ]]; then
      HAVE_IMMUTABLE_FIELDS="$(kubectl get storageclass -o go-template="${SC_IMMUTABLE_TEMPLATE}" -- "${STORAGECLASS_NAME}")"
      WANT_IMMUTABLE_FIELDS="$(printf '%s\n' "${SC_MANIFEST}" | kubectl patch --local -f - --type=merge -p '{}' -o go-template="${SC_IMMUTABLE_TEMPLATE}")"
      # Use sed rather than grep -v so an empty match under set -e doesn't fail.
      HAVE_OTHER_FIELDS="$(printf '%s\n' "${HAVE_IMMUTABLE_FIELDS}" | sed '/^parameters\.mount-options=/d')"
      WANT_OTHER_FIELDS="$(printf '%s\n' "${WANT_IMMUTABLE_FIELDS}" | sed '/^parameters\.mount-options=/d')"
      if [[ "${HAVE_IMMUTABLE_FIELDS}" != "${WANT_IMMUTABLE_FIELDS}" && "${HAVE_OTHER_FIELDS}" == "${WANT_OTHER_FIELDS}" ]]; then
        MOUNT_OPTIONS_ONLY=true
      fi
    fi

    if [[ "${MOUNT_OPTIONS_ONLY}" == "true" && "${REPLACE_STORAGECLASS}" == "true" ]]; then
      # c. Only mount-options differs and --replace-storageclass is set: delete
      #    and re-create the class with the template's settings. --save-config
      #    keeps later kubectl apply runs from warning about a missing
      #    last-applied-configuration annotation.
      #    Check permissions first, so a denied delete or create can't leave
      #    the class deleted. StorageClasses aren't namespaced, so check with
      #    --all-namespaces: otherwise kubectl sends the kubeconfig's namespace,
      #    and a grant in that namespace alone could answer yes. Admission
      #    webhooks can still reject the create.
      if [[ "$(kubectl auth can-i delete "storageclass/${STORAGECLASS_NAME}" --all-namespaces 2>/dev/null || true)" != "yes" ||
            "$(kubectl auth can-i create storageclass --all-namespaces 2>/dev/null || true)" != "yes" ]]; then
        echo "" >&2
        echo "❌ [ERROR] Couldn't confirm that you can delete and create StorageClasses, so '${STORAGECLASS_NAME}' was left unchanged." >&2
        printf '   Check with: kubectl auth can-i delete storageclass/%q --all-namespaces && kubectl auth can-i create storageclass --all-namespaces\n' "${STORAGECLASS_NAME}" >&2
        echo "" >&2
        exit 1
      fi
      SC_DEFAULT_CLASS_TEMPLATE='{{with .metadata.annotations}}{{index . "storageclass.kubernetes.io/is-default-class"}}/{{index . "storageclass.beta.kubernetes.io/is-default-class"}}{{end}}'
      SC_DEFAULT_CLASS="$(kubectl get storageclass -o go-template="${SC_DEFAULT_CLASS_TEMPLATE}" -- "${STORAGECLASS_NAME}")"
      if [[ "${SC_DEFAULT_CLASS}" == true/* || "${SC_DEFAULT_CLASS}" == */true ]]; then
        echo "" >&2
        echo "⚠️  [WARNING] StorageClass '${STORAGECLASS_NAME}' is the cluster's default StorageClass. Replacing it removes the" >&2
        echo "   is-default-class annotation, so PVCs that don't name a StorageClass get another default class, or none," >&2
        echo "   until you restore it:" >&2
        printf '     kubectl annotate storageclass %q storageclass.kubernetes.io/is-default-class=true\n' "${STORAGECLASS_NAME}" >&2
      fi
      echo "" >&2
      echo "   Current StorageClass '${STORAGECLASS_NAME}'. To restore it, save this to a file and run kubectl create -f <file>," >&2
      echo "   or kubectl replace --force -f <file> if the class still exists:" >&2
      kubectl get storageclass -o yaml -- "${STORAGECLASS_NAME}" | sed -e '/^  creationTimestamp:/d' -e '/^  resourceVersion:/d' -e '/^  uid:/d' >&2
      echo "" >&2
      echo "🔁 Replacing StorageClass '${STORAGECLASS_NAME}' to apply the template's parameters.mount-options..."
      if ! printf '%s\n' "${SC_MANIFEST}" | kubectl replace --force --save-config -f -; then
        echo "" >&2
        echo "❌ [ERROR] Failed to replace StorageClass '${STORAGECLASS_NAME}'." >&2
        echo "   If it was deleted but not re-created, restore it from the YAML printed above with kubectl create -f <file>," >&2
        echo "   or fix the error and re-run deploy.sh to create it from the template." >&2
        echo "" >&2
        exit 1
      fi
    elif [[ "${MOUNT_OPTIONS_ONLY}" == "true" ]]; then
      # d. Only mount-options differs: leave the class unchanged and warn.
      RERUN_CMD="$(printf '%q --project-id %q --volumepool-location %q --volumepool-name %q --storageclass-name %q' \
        "$0" "${PROJECT_ID}" "${VOLUMEPOOL_LOCATION}" "${VOLUMEPOOL_NAME}" "${STORAGECLASS_NAME}")"
      # Keep a custom Google service account: without it, the re-run would
      # create or bind the default one and re-annotate the controller's
      # Kubernetes service account.
      if [[ "${CUSTOM_GSA_PROVIDED}" == "true" ]]; then
        RERUN_CMD="${RERUN_CMD}$(printf ' --service-account %q' "${GCP_SERVICE_ACCOUNT}")"
      fi
      echo "" >&2
      echo "⚠️  [WARNING] StorageClass '${STORAGECLASS_NAME}' already exists with different parameters.mount-options, so it was left unchanged." >&2
      echo "   Current:" >&2
      printf '%s\n' "${HAVE_IMMUTABLE_FIELDS}" | sed 's/^/     /' >&2
      echo "   Template:" >&2
      printf '%s\n' "${WANT_IMMUTABLE_FIELDS}" | sed 's/^/     /' >&2
      echo "   The template's mount-options (with nolock and actimeo=60) are for dedicated single-actor workspaces." >&2
      echo "   Don't replace a class whose volumes several actors share: keep it, or create a class from" >&2
      echo "   examples/kubernetes/substrate/storageclass-shared.yaml.tmpl under another name. See" >&2
      echo "   \"StorageClass & NFS Mount Options\" in deploy/kubernetes/overlays/substrate/README.md." >&2
      echo "   StorageClass parameters can't be changed in place. To replace it with the template's settings, re-run with --replace-storageclass:" >&2
      printf '     %s --replace-storageclass\n' "${RERUN_CMD}" >&2
      echo "   Replacing deletes and re-creates the StorageClass. It drops settings that aren't in the template:" >&2
      echo "   labels, annotations (including storageclass.kubernetes.io/is-default-class), mountOptions and" >&2
      echo "   allowedTopologies. While it's replaced, creating Substrate actors that use it fails, and new PVCs" >&2
      echo "   that use it stay Pending until it's re-created. For zero downtime, re-run with a new" >&2
      echo "   --storageclass-name instead." >&2
      echo "   Existing volumes keep the mount-options value they were created with. Volume Pool NFSv3 volumes" >&2
      echo "   created without mount options get the driver's defaults (vers=3,proto=tcp,mountproto=tcp)" >&2
      echo "   when they're next staged on a node; volumes still staged keep their current options." >&2
      echo "" >&2
    else
      # e. Everything else: validate on the API server, then apply. New classes,
      #    identical classes and mutable-only changes pass; any other immutable
      #    difference, RBAC, webhook or API error prints the API error.
      DRY_RUN_OUT=""
      if DRY_RUN_OUT="$(printf '%s\n' "${SC_MANIFEST}" | kubectl apply --dry-run=server -f - 2>&1)"; then
        if [[ -n "${HAVE_PROVISIONER}" ]]; then
          echo "📦 Applying StorageClass '${STORAGECLASS_NAME}'..."
        else
          echo "📦 Creating StorageClass '${STORAGECLASS_NAME}'..."
        fi
        printf '%s\n' "${SC_MANIFEST}" | kubectl apply -f -
      else
        echo "" >&2
        echo "❌ [ERROR] Failed to apply StorageClass '${STORAGECLASS_NAME}':" >&2
        printf '%s\n' "${DRY_RUN_OUT}" >&2
        echo "" >&2
        exit 1
      fi
    fi
  fi
fi

echo ""
echo "================================================================="
echo "✅ Deployment complete!"
if [[ "${SUBSTRATE_MODE}" == "v1.1" ]]; then
  echo "   - CSI Driver overlay applied and Substrate CsiDriver registered."
  echo "   - Check controller status : kubectl get pods -n gcp-filestore-csi-driver"
  echo "   - Check Substrate driver  : kubectl ate get csi-driver ${CSI_DRIVER_NAME}"
else
  echo "   - CSI Driver overlay and Substrate CSIDriverConfig applied."
  echo "   - Check controller status : kubectl get pods -n gcp-filestore-csi-driver"
  echo "   - Check Substrate driver  : kubectl get csidriverconfig"
fi
echo "================================================================="
echo ""
