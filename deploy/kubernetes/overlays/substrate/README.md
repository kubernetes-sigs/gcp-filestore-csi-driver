# GKE Substrate Integration Overlay for GCP Filestore CSI Driver

This overlay enables the **GCP Filestore CSI Driver** to integrate natively with **GKE Substrate** and **Filestore VolumePool (FiFA Fast Availability)** architecture.

---

## 🏗️ Architecture & Component Overview

| Component | Manifest File | Rationale |
| :--- | :--- | :--- |
| **GKE Workload Identity** | `serviceaccount_patch.yaml` | Annotates `gcp-filestore-csi-controller-sa` with the GCP Service Account (`iam.gke.io/gcp-service-account`), eliminating static JSON key secrets. |
| **Provisioner RBAC Patch** | `rbac_patch.yaml` | Appends `get`, `list`, and `watch` on `storage.k8s.io/volumeattachments` to `ClusterRole/gcp-filestore-csi-provisioner-role` (needed when `--feature-volume-pools=true` advertises `PUBLISH_UNPUBLISH_VOLUME`). |
| **Controller Patch** | `controller_patch.yaml` | 1. Sets `hostNetwork: false` so Workload Identity metadata server requests (`169.254.169.254`) succeed.<br>2. Deploys a privileged `envoy` mTLS proxy bridging TCP port `10000` to Unix domain socket `/csi/csi.sock`, with the image pinned by tag and digest.<br>3. Adds label `role: controller-plugin`.<br>4. Enables `--feature-volume-pools=true`, `--feature-volume-pool-quota=true` and `--feature-volume-pool-warm=true`.<br>5. Sets controller rollout `maxSurge: 0` and `maxUnavailable: 1` to avoid surging a second controller pod. |
| **Node DaemonSet Patch** | `node_patch.yaml` | 1. Adds label `role: node-plugin`.<br>2. Mounts `/var/lib/ateom-gvisor` (Substrate up to release-0.2) and `/var/lib/ate` (Substrate release-0.3 and later) with `mountPropagation: Bidirectional` so NFS mounts are accessible to Substrate actors. |
| **Envoy mTLS Config** | `envoy_configmap.yaml` | Envoy bootstrap plus two file-based SDS secrets: the serving certificate (`/run/servicedns/credential-bundle.pem`, a `podCertificate` projection) and the client CA bundle (`/run/podidentity-ca/trust-bundle.pem`, a `clusterTrustBundle` projection), with the client SAN pinned to `spiffe://cluster.local/ns/ate-system/sa/ate-api-server`. Kubelet rotates both in place, and Envoy reloads them through SDS `watched_directory` without a restart (see [Certificate rotation](#-certificate-rotation)). |
| **gRPC Controller Service** | `service.yaml` | Creates `Service/csi-filestore-controller` (port `10000` -> targetPort `10000` over mTLS) selecting `app=gcp-filestore-csi-driver` and `role=controller-plugin`, guaranteeing traffic reaches only the controller. |
| **Substrate CSI Driver (v1.1+)** | `csi_driver.yaml` | Registers the global-scoped `CsiDriver` resource (`csi-filestore`, Substrate v1.1+) with Substrate via `kubectl ate`, pointing to the internal cluster DNS gRPC endpoint. |
| **Substrate Driver Config (v1.0.x)** | `csi_driver_config.yaml` | Registers the `ate.dev/v1` `CSIDriverConfig` CRD (Substrate v1.0.x) with Substrate pointing to the internal cluster DNS gRPC endpoint. |

---

## 📋 Prerequisites & IAM Setup

1. **Deploy Substrate**: Deploy Substrate on your GKE cluster first. See the [Substrate GKE Quickstart](https://github.com/agent-substrate/substrate/tree/main#gke-quickstart-development) and [Substrate CSI Volumes Guide](https://github.com/agent-substrate/substrate/blob/main/docs/guides/csi-volumes.md).
   - **Substrate v1.1+**: Enable `--preview=ExternalVolumes` on `ate-api-server` and install `kubectl-ate` (v1.1+) on your `PATH` with global permissions to create `CsiDriver` and `ExternalVolumeClass` resources.
   - **Substrate v1.0.x**: Only `kubectl` is required (`deploy.sh` applies `csi_driver_config.yaml` and `storageclass.yaml.tmpl`).
   - **`--feature-volume-pool-warm`**: `controller_patch.yaml` turns it on, and it needs Substrate v1.0.0 or later, which calls `ControllerPublishVolume` and passes its publish context to `NodeStageVolume` (see [WARM Volumes and Unfreezing](#-warm-volumes-and-unfreezing)). On older Substrate releases, remove the flag from `controller_patch.yaml` before you deploy.

   | Substrate Version | Driver Registration | VolumePool Class |
   | :--- | :--- | :--- |
   | **v1.1+** | `kubectl ate --preview create csi-driver -f deploy/kubernetes/overlays/substrate/csi_driver.yaml` | `examples/kubernetes/substrate/externalvolumeclass.yaml.tmpl` via `kubectl ate --preview create external-volume-class -f -` |
   | **v1.0.x** | `kubectl apply -f deploy/kubernetes/overlays/substrate/csi_driver_config.yaml` | `examples/kubernetes/substrate/storageclass.yaml.tmpl` via `kubectl apply -f -` |

   > [!IMPORTANT]
   > **Upgrading from Substrate v1.0.x to v1.1+**: Before upgrading a cluster with `ExternalVolumes` enabled, delete actors that mount external volumes (v1.1 moves CSI handles onto `ExternalVolume` records and hashes node staging paths) and do not create new actors with external volumes until `ate-api-server` finishes rolling out (otherwise a request hitting a v1.0 replica can leave orphaned volumes and `ExternalVolume` records). Upgraded clusters may still have the old `csidriverconfigs.ate.dev` CRD left behind; `deploy.sh` probes the v1.1 `CsiDriver` API first so it registers `CsiDriver` and `ExternalVolumeClass` rather than falling back to the old CRD. After registering them, recreate `ActorTemplate`s with `external.template.externalVolumeClass`.
2. **Disable Existing Driver**: The managed GKE Filestore CSI driver addon must be disabled before installing this driver via the Substrate overlay to prevent deployment conflicts. You can disable it on your cluster using:
   ```bash
   gcloud container clusters update <CLUSTER_NAME> \
       --location=<CLUSTER_LOCATION> \
       --update-addons=GcpFilestoreCsiDriver=DISABLED
   ```
3. **VolumePool Setup**: Ensure your GCP Project is allowlisted for Filestore VolumePools and that you have precreated a VolumePool instance in your target location before continuing. On the backend, a reconciler provisions pre-warmed shares on this VolumePool which are then instantly claimed by the GCP Filestore CSI driver for your Substrate workloads (for volumes of the VolumePool's default volume quota; see [Volume Size](#-volume-size)). You can reach out to the Filestore Control Plane team for allowlisting and creation.

4. **IAM Permissions Requirement**: The user or automation executing the deployment script *must* have the permissions to create Service Accounts and assign IAM bindings in the target GCP Project (e.g. `roles/iam.serviceAccountAdmin` and `roles/resourcemanager.projectIamAdmin`, or broadly `roles/owner`).

5. **Volume IP ACL Updates**: The driver publishes a volume to a node by updating the volume's IP ACLs (see [Publishing Volumes to Nodes](#-publishing-volumes-to-nodes)), so your GCP Project must also be allowlisted for the Volume Freeze and Thaw APIs, which volume IP ACL updates need. Without it, publishing fails with `FailedPrecondition` and the message `Volume Freeze and Thaw APIs are not enabled`.

This integration utilizes **GKE Workload Identity** to securely authenticate against Google Cloud Filestore APIs without storing static JSON credentials in Kubernetes secrets.

> [!NOTE]
> 💡 **Automated IAM Setup via `deploy.sh`**
> The included `deploy.sh` script completely automates the IAM setup. It intelligently checks for the existence of the Service Account, skips creation if explicitly provided (and validates permissions), and automatically enforces both the `roles/file.editor` and `roles/iam.workloadIdentityUser` bindings idempotently. You do not need to run manual `gcloud` IAM commands!

---

## 🚀 Deployment

### Configuration Parameters

You can pass these as command-line flags or environment variables. Command-line flags take precedence.

| Flag | Env Var | Required | Default | Description |
| :--- | :--- | :--- | :--- | :--- |
| `-h`, `--help`| — | No | — | Print the usage menu for deploy.sh. |
| `-p`, `--project-id` | `PROJECT_ID` | **Yes** | — | GCP Project ID hosting GKE and Filestore. |
| `-s`, `--service-account` | `GCP_SERVICE_ACCOUNT` | No | `substrate-filestore-csi@...` | Optional. Provide an existing Google Service Account (GSA) email that already possesses the `roles/file.editor` role to bypass default SA creation. |
| `-l`, `--volumepool-location` | `VOLUMEPOOL_LOCATION` | No | — | Optional. GCE location (e.g. `us-central1`) for automated `ExternalVolumeClass` (v1.1+) or `StorageClass` (v1.0.x) generation. |
| `-v`, `--volumepool-name`| `VOLUMEPOOL_NAME` | No | — | Optional. VolumePool name for automated class generation. |
| `--external-volume-class`| `EXTERNAL_VOLUME_CLASS`| No | `substrate-volumepool` | Optional (Substrate v1.1+). Custom `ExternalVolumeClass` name (DNS-1123 label, no dots). If omitted when VolumePool flags are set, you will be prompted interactively. |
| `-c`, `--storageclass-name`| `STORAGECLASS_NAME`| No | `substrate-volumepool-sc` | Optional (Substrate v1.0.x). Custom `StorageClass` name. If omitted when VolumePool flags are set, you will be prompted interactively. |
| `--replace-storageclass` | `REPLACE_STORAGECLASS` (`true` or `false`; other values are rejected) | No | — | Optional (Substrate v1.0.x). If the StorageClass already exists and only its `parameters.mount-options` differs from the template, delete and re-create it with the template's settings. See [Re-running `deploy.sh`](#re-running-deploysh). Ignored, with a note, on Substrate v1.1+ clusters. |
| — | `NODE_ROLLOUT_TIMEOUT` | No | `30m` | Optional. How long `deploy.sh` waits for the node DaemonSet rollout on a cluster that already runs it, before it updates the controller (a non-zero duration in hours, minutes and seconds, in that order and up to 5 digits each, such as `30m` or `1h30m`; other values are rejected before anything is changed). The DaemonSet updates one node at a time, so raise it on large clusters. See [Upgrade order and rolling back](#upgrade-order-and-rolling-back). |

---

### Option A: Automated Deployment (`deploy.sh`)
The included `deploy.sh` script automates IAM Workload Identity setup, applies the Kustomize overlay, detects whether the cluster serves Substrate v1.1+ (`CsiDriver` API) or v1.0.x (`CSIDriverConfig` CRD), and registers the corresponding driver and optional VolumePool class.

```bash
# Minimal required deployment:
./deploy/kubernetes/overlays/substrate/deploy.sh --project-id "my-gcp-project"

# Full deployment with turnkey ExternalVolumeClass (v1.1+) or StorageClass (v1.0.x) creation:
./deploy/kubernetes/overlays/substrate/deploy.sh \
    --project-id "my-gcp-project" \
    --volumepool-location "us-central1" \
    --volumepool-name "my-fast-pool"
```

*Note: If you provide `--volumepool-location` and `--volumepool-name`, the deployment script prompts for a class name (or uses the version default) and registers it automatically.*

#### Re-running `deploy.sh`

On a cluster that already runs the node DaemonSet, every run of `deploy.sh`, including one that changes nothing, waits until the node DaemonSet's rollout has finished and every node plugin pod is available before it updates the controller (see [Upgrade order and rolling back](#upgrade-order-and-rolling-back)). If any node plugin pod is unavailable, for example on a `NotReady` node or in `CrashLoopBackOff`, `deploy.sh` waits up to `NODE_ROLLOUT_TIMEOUT` (default `30m`), then exits `1` without updating the controller, registering the driver, or creating the VolumePool class. Fix or remove the node, then re-run it. The identity that runs `deploy.sh` needs `get`, `list` and `watch` on DaemonSets in the `gcp-filestore-csi-driver` namespace for this check.

On Substrate v1.1+ clusters, `deploy.sh` keeps an existing `ExternalVolumeClass` whose spec matches the template. `ExternalVolumeClass` resources are immutable, so if one exists with a different spec, `deploy.sh` exits `1` and prints the `kubectl ate delete external-volume-class` command to recreate it.

On Substrate v1.0.x clusters, when `--volumepool-location` and `--volumepool-name` are set and the StorageClass already exists, `deploy.sh` first compares its immutable fields (`provisioner`, `parameters`, `reclaimPolicy` and `volumeBindingMode`) with the template. Unless only `parameters.mount-options` differs, it then validates the apply with `kubectl apply --dry-run=server` before changing anything:

| Existing StorageClass | `deploy.sh` behavior | Exit code |
| :--- | :--- | :--- |
| None | Creates the StorageClass | `0` |
| Same settings, or only mutable fields differ | Applies the template | `0` |
| Only `parameters.mount-options` differs | Leaves the class unchanged, warns and prints the same command with `--replace-storageclass` added (no dry run) | `0` |
| Only `parameters.mount-options` differs, with `--replace-storageclass` | Checks that you can delete and create StorageClasses, warns if it's the cluster's default StorageClass, prints the current class, then deletes and re-creates the class with the template's settings (`kubectl replace --force`) | `0` |
| Only `parameters.mount-options` differs, with `--replace-storageclass`, but `deploy.sh` can't confirm that you can delete and create StorageClasses | Leaves the class unchanged and prints an error | `1` |
| Another immutable field differs (for example `volume-pool`, `reclaimPolicy`, `volumeBindingMode`), alone or with `mount-options` | Leaves the class unchanged and prints the API error, even with `--replace-storageclass` | `1` |
| Another provisioner | Leaves the class unchanged (use another `--storageclass-name`) and prints an error | `1` |
| RBAC, webhook, or API error | Prints the API error | `1` |

The "another immutable field" row assumes the class was created with `kubectl apply`, as `deploy.sh` does. If a class created with `kubectl create` has an extra `parameters` key that the template doesn't have, `kubectl apply` keeps that key, so `deploy.sh` applies the template and exits `0`.

While `--replace-storageclass` replaces a StorageClass, creating Substrate actors that use it fails, and new PVCs that use it stay `Pending` until it's re-created. Before replacing it, `deploy.sh` prints the current class to stderr. To restore it, save that output to a file and run `kubectl create -f <file>`, or `kubectl replace --force -f <file>` if the class still exists. If the delete succeeds but the create fails, for example because an admission webhook rejects it, restore the class that way: re-running `deploy.sh` creates it from the template only if the failure was temporary. Settings that aren't in the template, such as labels, annotations (including `storageclass.kubernetes.io/is-default-class`), `mountOptions` or `allowedTopologies`, are dropped. If the class is the cluster's default StorageClass, `deploy.sh` warns and prints the `kubectl annotate` command that restores `is-default-class`. For zero downtime, re-run with a new `--storageclass-name` instead. Existing PVs and their volumes aren't changed: they keep the options they were created with. Volume Pool NFSv3 volumes created without mount options get the driver's defaults (`vers=3,proto=tcp,mountproto=tcp`) when they're next staged on a node; volumes that are still staged keep their current options until they're unstaged.

### Option B: Manual Deployment via Kustomize
1. Render `serviceaccount_patch.yaml` from template:
   ```bash
   sed "s|\${GCP_SERVICE_ACCOUNT}|substrate-filestore-csi@${PROJECT_ID}.iam.gserviceaccount.com|g" \
       deploy/kubernetes/overlays/substrate/serviceaccount_patch.yaml.tmpl \
       > deploy/kubernetes/overlays/substrate/serviceaccount_patch.yaml
   ```
2. Apply the Kubernetes overlay. On a cluster that already runs the node DaemonSet, update the DaemonSet on every node first, because `controller_patch.yaml` sets `--feature-volume-pool-warm=true` (see [Upgrade order and rolling back](#upgrade-order-and-rolling-back)). Chain the commands so the whole overlay is applied only if the DaemonSet apply and its rollout succeed:
   ```bash
   kubectl apply -k deploy/kubernetes/overlays/substrate/ --selector=role=node-plugin &&
     kubectl -n gcp-filestore-csi-driver rollout status daemonset/gcp-filestore-csi-node --timeout=30m &&
     kubectl apply -k deploy/kubernetes/overlays/substrate/
   ```
   On a new cluster, apply the whole overlay directly:
   ```bash
   kubectl apply -k deploy/kubernetes/overlays/substrate/
   ```
3. Register the driver and VolumePool class for your Substrate version:
   - **Substrate v1.1+**:
     ```bash
     kubectl ate --preview create csi-driver -f deploy/kubernetes/overlays/substrate/csi_driver.yaml
     sed -e "s|<EXTERNAL_VOLUME_CLASS_NAME>|substrate-volumepool|g" \
         -e "s|<PROJECT_ID>|${PROJECT_ID}|g" \
         -e "s|<LOCATION>|${VOLUMEPOOL_LOCATION}|g" \
         -e "s|<VOLUMEPOOL_NAME>|${VOLUMEPOOL_NAME}|g" \
         examples/kubernetes/substrate/externalvolumeclass.yaml.tmpl \
         | kubectl ate --preview create external-volume-class -f -
     ```
   - **Substrate v1.0.x**:
     ```bash
     kubectl apply -f deploy/kubernetes/overlays/substrate/csi_driver_config.yaml
     sed -e "s|<STORAGECLASS_NAME>|substrate-volumepool-sc|g" \
         -e "s|<PROJECT_ID>|${PROJECT_ID}|g" \
         -e "s|<LOCATION>|${VOLUMEPOOL_LOCATION}|g" \
         -e "s|<VOLUMEPOOL_NAME>|${VOLUMEPOOL_NAME}|g" \
         examples/kubernetes/substrate/storageclass.yaml.tmpl \
         | kubectl apply -f -
     ```

---

## 🔐 Publishing Volumes to Nodes

With `--feature-volume-pools=true`, the controller advertises the `PUBLISH_UNPUBLISH_VOLUME` and `PUBLISH_READONLY` capabilities, and Substrate publishes a volume to the node that mounts it:

- `ControllerPublishVolume` restricts the volume's IP ACLs to the node's internal IPv4 address. A new volume gets the IP ACLs of the share it is bound to, by default a rule that exports it to all private IP ranges, and keeps them until it is first published. Anything that mounts the volume without being published loses access when the volume is first published, for example a VM outside the cluster, or a Kubernetes pod: Kubernetes never publishes these volumes, since the CSIDriver has `attachRequired: false`.
- Publishing gives the node's entry fixed options: `READ_WRITE` (or `READ_ONLY` for a read-only publish), `NO_ROOT_SQUASH`, the `AUTH_SYS` security flavor, and no anonymous UID, anonymous GID or network. A single-node publish replaces all of the volume's entries with the node's entry, and a multi-node publish moves the node's address into an entry with these options. This is by design: options set by hand on an entry for the node's address aren't kept.
- `ControllerUnpublishVolume` removes the node's address. Once a volume has been published, unpublishing it from its last node exports it to no client, unless its IP ACLs also list addresses that it wasn't published to, such as an entry added by hand. With `--feature-volume-pool-warm=true`, emptying a volume's IP ACLs also moves it to `WARM` so it can be automatically frozen after the pool's `auto_freeze_delay` (see [WARM Volumes and Unfreezing](#-warm-volumes-and-unfreezing)). A volume that was never published keeps the IP ACLs it was created with, so unpublishing it changes nothing; the controller logs a warning whenever IP ranges wider than one address remain after an unpublish. For a node that is gone, that GKE created again with another address, as when it repairs a node, or whose address changed, it also removes the node's remembered previous address (or the address recorded when this controller published the volume to that node) unless this controller explicitly recorded the volume as published to another node at that address (for example an RWX volume legitimately published to a new node that reused the deleted node's IP).
- With a single-node access mode, such as `SINGLE_NODE_WRITER`, a volume is published to one node at a time. As the CSI spec requires, publishing a volume that is published to another live node fails with `FAILED_PRECONDITION`, naming the live owner (or all live owners if two or more live nodes hold entries) without mutating ACLs: unpublish the volume from those nodes first, as Substrate does when it suspends an actor or reverts a crashed one. To check live ownership of other node IPs without cluster-wide `Nodes().List` calls, the controller waits briefly for the Node informer's initial cache sync (returning `UNAVAILABLE` if it has not synced yet), reads the synced Node informer cache plus the short-lived `recentByIP` single-node API-fallback index, and confirms any absent IP that this controller still tracks in memory as published to another node via a single-node `Nodes().Get` call (failing closed on transient errors). If every other entry is absent from live cluster nodes — or belongs to a live node that reused an IP this controller positively recorded as published to another node that since lost it (and never published to the live node) — the publish sweeps the stale entries, logs a warning with `event=volumepool_publish_stale_acl_evicted`, and increments the `filestorecsi_volume_pool_publish_eviction_total` counter.
- With multi-node access modes (`MULTI_NODE_READER_ONLY`, `MULTI_NODE_SINGLE_WRITER`, `MULTI_NODE_MULTI_WRITER`), publishing checks all other `/32` entries using the same synced Node informer + `recentByIP` + single-node `Nodes().Get` tracked-owner verification and drops entries absent from live cluster nodes (or stale from IP reuse) before checking writer conflicts and before enforcing the 10-entry and 64-range limits. Because multi-node publish drops `/32` entries not owned by any live cluster node, hand-added non-node `/32` entries are not preserved on CSI-managed volumes. Under `MULTI_NODE_SINGLE_WRITER`, a dead writable entry is evicted while live read-only readers are preserved; only a live writable owner causes `FAILED_PRECONDITION`. Under `MULTI_NODE_READER_ONLY`, any live writable owner also causes `FAILED_PRECONDITION`.
- **Observability in Substrate:** Controller warning logs are the active operational signal in the Substrate overlay, using stable greppable keys:
  - `event=volumepool_publish_stale_acl_evicted`: logged when a publish sweeps one or more stale entries left by other gone nodes (1:1 with `filestorecsi_volume_pool_publish_eviction_total`).
  - `event=volumepool_unpublish_acl_not_revoked`: logged with `reason=unknown_node` or `reason=reused_previous_ip` when an unpublish leaves the volume's IP ACLs unchanged because the node's IP or ownership of its previous IP is unknown (1:1 with `filestorecsi_volume_pool_unpublish_unknown_node_total`).
  The controller (`cmd/main.go`) exports Prometheus counters only when **both** `--http-endpoint` (for example `--http-endpoint=:22024`, served at `--metrics-path`, `/metrics` by default) and the `GKE_FILESTORECSI_VERSION` environment variable are set; this overlay sets neither.
- Publishing fails with `FAILED_PRECONDITION` if your project isn't allowlisted for the Volume Freeze and Thaw APIs (prerequisite 5), and with `ABORTED`, which callers can retry, while another operation, such as a backup, holds the volume.
- The controller finds a node's address in the cache of a Node informer, and gets the node from the API server when the cache can't answer: before it has synced, for a node added since, or for a node that the cache has without an address yet. It uses the `get`, `list` and `watch` permissions on nodes that its ClusterRole already grants.
- Because the controller advertises `PUBLISH_UNPUBLISH_VOLUME`, csi-provisioner watches VolumeAttachments, so that it doesn't delete a volume that is still attached. The overlay's `rbac_patch.yaml` appends `get`, `list`, and `watch` on `storage.k8s.io/volumeattachments` to `ClusterRole/gcp-filestore-csi-provisioner-role` (instead of adding them to the base ClusterRole used by non-VolumePool deployments); without them, csi-provisioner never starts, and no PVC is provisioned.
- The CSIDriver object keeps `attachRequired: false`, so Kubernetes itself never calls these RPCs.
- **Run one controller replica.** Publishing reads a volume's IP ACLs and writes them back whole. The API has no etag, and the lock that serializes changes to one volume's IP ACLs is held in the controller process, so two controller pods could lose one of two changes to the same volume. Keep `replicas: 1`, as the base Deployment sets it, and don't add a HorizontalPodAutoscaler. `controller_patch.yaml` sets the rollout to `maxSurge: 0` and `maxUnavailable: 1` so Kubernetes scales the old ReplicaSet down before scaling the new one up rather than surging a second pod (calls fail until the new pod is ready). Note that `RollingUpdate` does not wait for a terminating pod to finish exiting, so brief overlap during shutdown is still possible; if strict zero-overlap is required during an upgrade, drain or scale the Deployment to 0 before applying the new image.

### Upgrading from a driver without publishing

Before upgrading or restarting `ate-api-server`:

1. **Verify Freeze/Thaw allowlisting (Prerequisite 5):** Confirm that your GCP project is allowlisted for volume IP ACL updates (`Volume Freeze and Thaw APIs`) before upgrading or restarting `ate-api-server`. Without it, `ControllerPublishVolume` fails with `FailedPrecondition` (`Volume Freeze and Thaw APIs are not enabled`) as soon as `ate-api-server` starts publishing volumes.
2. **Apply the full overlay (not an image-only bump):** Re-apply the full Kustomize overlay (`deploy.sh`, or after rendering `serviceaccount_patch.yaml`, the node-first `kubectl apply -k` steps in [Option B](#option-b-manual-deployment-via-kustomize)) rather than bumping only the container image tag, so both `rbac_patch.yaml` (required for `csi-provisioner` to watch `VolumeAttachments` and start) and `controller_patch.yaml` (`maxSurge: 0`, `maxUnavailable: 1`) take effect, and every node runs the new node plugin before the controller enables `--feature-volume-pool-warm`.
3. **Check for shared VolumePools across clusters:** Once publishing is active, the first publish of a volume removes its wide private-network CIDR rules; any other cluster or client mounting the same volume without publishing will lose access. With `--feature-volume-pool-warm=true`, mounting the same volume from more than one cluster is unsupported: the controller that last unpublished it can make it `WARM`, it can then be frozen and unfrozen onto another share, and a client that mounts it without publishing uses the old share. Different volumes of one VolumePool can still be used by different clusters, because each controller transitions only the volumes it publishes.

`ate-api-server` reads the driver's controller capabilities when it first connects to the controller and keeps them until it restarts: Substrate v1.0 and v1.1 both cache them per CSI driver connection. After you upgrade to a driver that publishes, wait for the new controller to roll out, then restart `ate-api-server` (and also restart `ate-api-server` if you later toggle `--feature-volume-pools` OFF so it refreshes cached controller capabilities):

```bash
kubectl -n gcp-filestore-csi-driver rollout status deployment/gcp-filestore-csi-controller
kubectl -n ate-system rollout restart deployment/ate-api-server
kubectl -n ate-system rollout status deployment/ate-api-server
```

Until it restarts, `ate-api-server` neither publishes nor unpublishes volumes, so volumes keep the IP ACLs they were created with. Volumes of actors that are running when you upgrade keep them until the actor is next resumed. Suspending such an actor unpublishes a volume that was never published, so the controller logs the warning about IP ranges wider than one address.

To check, resume an actor, then check that the controller published its volume and that the volume's IP ACLs list only the actor's node. The controller logs every publish that changes a volume: `Published Volume Pool volume` for a `HOT` volume (with the IP ACLs before and after), and, with `--feature-volume-pool-warm=true`, `Made WARM Volume Pool volume` or `Unfroze Volume Pool volume` for a volume that was `WARM` or `COLD` (with its new mount point and IP ACLs). A publish that finds the node already in the IP ACLs logs only at `-v=4`.

```bash
kubectl -n gcp-filestore-csi-driver logs deployment/gcp-filestore-csi-controller -c gcp-filestore-driver --since=10m | grep -E '(Published|Made WARM|Unfroze) Volume Pool volume'
```

### Rolling back to a driver without publishing

> [!CAUTION]
> **If `--feature-volume-pool-warm` was ever enabled on a cluster, rolling back *either the controller OR the node plugin* past this release is unsupported — keep both at or above this release and roll forward instead.** Rolling back the controller past this release drops `PublishContext`, forcing even a newer node plugin back to `VolumeContext` (without `/proc/mounts` source verification):
> - Volumes created `WARM` have no `ip` or `volume` in `VolumeContext`, so `NodeStageVolume` fails with `INVALID_ARGUMENT` permanently even if IP ACLs are widened.
> - Volumes that were unfrozen retain their stale pre-unfreeze share in `VolumeContext`, and widening IP ACLs with `rollback_ip_acls.sh` lets that stale share silently mount another tenant's data if the VolumePool reassigned the share.
>
> To stop using `WARM` transitions and unfreezing on a cluster where `--feature-volume-pool-warm` was enabled, **do not roll back the controller or node plugin**; instead, keep both at or above this release, drain/wake existing `WARM`/`COLD` volumes first, and set `--feature-volume-pool-warm=false` in place (see [WARM Volumes and Unfreezing](#-warm-volumes-and-unfreezing)).

This overlay's `controller_patch.yaml` turns `--feature-volume-pool-warm` on, so this procedure applies only to clusters that were deployed without the flag, or with it set to `false`. If `--feature-volume-pool-warm` was **never** enabled on the cluster (and no targeted volume is `WARM` or `COLD`), an older driver doesn't add nodes to a volume's IP ACLs, so after rolling back the controller, a volume that this driver unpublished (exported to no client) or published to one node can't be mounted from any other node. Before you resume actors on an older controller without publishing, restore read-write IP ACLs on mountable `HOT` volumes using [rollback_ip_acls.sh](./rollback_ip_acls.sh). You must explicitly pass `--ranges "<NODE_SUBNET_CIDR>"` (or comma-separated IPv4 CIDRs) to specify which clients receive read-write access; the script defaults to dry-run and applies changes only when `--yes` is passed. Pass `--volumes "<VOL1,VOL2,...>"` to target specific volumes directly via per-volume `GET` instead of scanning the entire VolumePool.

You don't need to restart `ate-api-server` after a rollback: when the older driver answers `ControllerPublishVolume` or `ControllerUnpublishVolume` with `UNIMPLEMENTED`, Substrate v1.0 and v1.1 log a warning, stop calling them and treat the call as done. If you instead keep the newer driver and toggle `--feature-volume-pools=false`, restart `ate-api-server` so it refreshes cached controller capabilities.

> [!WARNING]
> Run `rollback_ip_acls.sh` only when rolling back a cluster where `--feature-volume-pool-warm` was **never** enabled (if `--feature-volume-pool-warm` was ever enabled, rolling back either the controller or the node plugin past this release is unsupported; roll forward instead, or drain `WARM`/`COLD` volumes and set `--feature-volume-pool-warm=false` in place). The script performs a two-phase preflight scan of all targeted volumes before sending any `PATCH`: if **any** targeted volume is `WARM` or `COLD`, it prints the blocking volumes to stderr, sends **zero `PATCH` requests**, and exits `2` in both dry-run and `--yes` modes. Without `--volumes`, it scans and overwrites any custom or read-only IP ACLs on **every** mountable volume in the volume pool — including volumes belonging to other clusters sharing the same VolumePool — with read-write access for `--ranges`. On a shared VolumePool, use `--volumes` to target only this cluster's `HOT` volumes, preview the dry-run output first, and scope `--ranges` to your cluster's node subnet. Non-mountable transitional volumes (such as `CREATING` or missing `mountPoint`) are skipped with a warning on stderr.

```bash
# Preview which volumes will be updated (dry-run is the default; add --volumes "<VOL1,VOL2>" to scope to specific HOT volumes):
./deploy/kubernetes/overlays/substrate/rollback_ip_acls.sh \
    --project "<PROJECT_ID>" \
    --location "<LOCATION>" \
    --pool "<VOLUMEPOOL_NAME>" \
    --ranges "<NODE_SUBNET_CIDR>"

# Apply the rollback (pass --yes; optionally pass --volumes "<VOL1,VOL2>" or --endpoint "<API_URL>"):
./deploy/kubernetes/overlays/substrate/rollback_ip_acls.sh \
    --project "<PROJECT_ID>" \
    --location "<LOCATION>" \
    --pool "<VOLUMEPOOL_NAME>" \
    --ranges "<NODE_SUBNET_CIDR>" \
    --yes
```

`rollback_ip_acls.sh` requires `bash`, `curl`, `gcloud`, and `jq` 1.6 or later. It collects all targeted volumes first — either paginating `LIST` (`pageSize=100`, with cyclic-token detection) or fetching each `--volumes` entry via direct per-volume `GET` (so typos/404 fail loudly before any `PATCH`) — aborts with exit `2` and zero `PATCH`es if any targeted volume is `WARM` or `COLD`, passes the Bearer token to `curl` over standard input (`-K -`) so it does not appear in process arguments, enforces curl connect/total timeouts, prints HTTP error status and response bodies to stderr on API failure without echoing the token, and exits non-zero if `jq`, any read call, or any patch call fails. The account running it needs permission to update the volume pool's volumes, such as `roles/file.editor`.

### Known limitation: entries that outlive their node

An IP ACL entry on Filestore doesn't record which Kubernetes node it belongs to. Within a controller's lifetime, the controller tracks published `(volume -> node -> IP)` ownership in memory and remembers deleted/IP-changed node IPs for 24 hours, so even if a deleted node's IP is reused by another node that was never published to the volume, `ControllerUnpublishVolume` still removes the old node's IP and a subsequent publish evicts it safely. An entry can still outlive its node if:

- the controller restarted (or evicted the volume's in-memory publish record from the LRU tracker) after the node was deleted or changed its address, and another live node reused that IP before the next publish or unpublish (the controller fails closed without a positive publish record); or
- the deleted node's address aged out of the 24-hour cache without an in-memory publish record and another live node reused that IP; or
- Substrate stops tracking an actor's node without unpublishing the actor's volume while the IP is held by a live node.

If the stale IP is absent from live cluster nodes (checked against the synced Node informer cache, `recentByIP`, and single-node `Nodes().Get` for tracked publish records), the next publish (single-node or multi-node) sweeps it automatically. If another live node holds that IP and the controller restarted after the original node was deleted, a single-node publish fails with `FAILED_PRECONDITION` naming that live node; unpublish the volume with an empty node ID to clear it. When an unpublish leaves the volume's IP ACLs unchanged because the node's address (or ownership of its previous address) is unknown, the controller logs a warning with `event=volumepool_unpublish_acl_not_revoked` naming the node and increments `filestorecsi_volume_pool_unpublish_unknown_node_total` (exported only when metrics are enabled with both `--http-endpoint` and `GKE_FILESTORECSI_VERSION`).

The unpublish then returns `OK` although the entry stays, which deviates from the CSI spec: the spec has a plugin return `OK` for a node that it can't find when the volume can safely be regarded as unpublished from that node. The controller does so because it can't tell which entry belonged to the node, and failing the call would keep the orchestrator from finishing the unpublish of a node that no longer exists. Controller warning logs (the active signal in Substrate) and live-verified stale-entry eviction on subsequent publishes mitigate this.

---

## 🧊 WARM Volumes and Unfreezing

An idle `WARM` VolumePool volume is automatically frozen after the pool's `auto_freeze_delay`: it becomes `COLD`, its data moves to cold storage, and its share in the VolumePool is freed for other volumes. Publishing the volume again unfreezes it onto another share. The controller flag `--feature-volume-pool-warm=true`, which takes effect only with `--feature-volume-pools=true`, makes `ControllerUnpublishVolume` move idle volumes to `WARM` when their last IP ACL entry is removed (or when their IP ACLs are already empty), lets `CreateVolume` return volumes without a mount point (`WARM` and `COLD` volumes, below), and makes `ControllerPublishVolume` transition `WARM` volumes to `HOT` and unfreeze `COLD` volumes. When `--feature-volume-pool-warm` is off, publishing a `WARM` or `COLD` volume fails with `FAILED_PRECONDITION` without mutating the volume.

`controller_patch.yaml` sets `--feature-volume-pool-warm=true`. The flag is read only by the controller, but a controller with it needs a node plugin that reads the publish context, `v1.14.5` / `v1.14.5-gke.1` or later, on every node, and Substrate v1.0.0 or later, which passes that publish context to `NodeStageVolume` (see [Upgrade order and rolling back](#upgrade-order-and-rolling-back)): on a cluster that already runs the node DaemonSet, `deploy.sh` rolls the DaemonSet out to every node before it updates the controller; if you apply the overlay with `kubectl apply -k`, update the DaemonSet first yourself. To deploy without `WARM` transitions and unfreezing on a cluster where the flag was never enabled, remove it from `controller_patch.yaml` before you deploy; on a cluster where it was enabled, follow **Turning `--feature-volume-pool-warm` off** below.

- **Moving idle volumes to `WARM`:** with `--feature-volume-pool-warm=true`, when `ControllerUnpublishVolume` removes the last IP ACL entry of a serving-state (`HOT` or unspecified-state) VolumePool volume (or finds one whose IP ACLs are already empty), it updates the volume's state to `WARM` with empty IP ACLs instead of leaving it `HOT` with empty IP ACLs. Once `WARM`, the volume is automatically frozen after the pool's `auto_freeze_delay`.
  - Unpublishing a volume that is already `WARM` or `COLD` returns `OK` without issuing a PATCH to the Filestore API (only a GET to check state), so repeated unpublishes never reset an already-`WARM` volume's idle timer.
  - If another node's IP ACL or a wider IP range (such as the default private-network rule on a volume that was never published) remains after unpublishing a specific node, the volume stays `HOT` (only its IP ACLs are updated if changed). Unpublishing a serving-state volume with an empty node ID removes every entry and moves the volume to `WARM`.
  - A volume deleted out of band or concurrently moved to `WARM`/`COLD` while moving to `WARM` counts as unpublished (`OK`); a volume held by another operation or concurrently moved to a non-serving transitional state gives `ABORTED` so the caller retries. If the API rejects moving a still-serving volume to `WARM` with a non-busy, non-allowlist `FAILED_PRECONDITION`, the controller compares the re-read IP ACLs before falling back: a non-empty volume whose IP ACLs are unchanged falls back to clearing its IP ACLs only, one whose IP ACLs were already emptied out of band logs a warning and returns `OK` without a redundant `PATCH`, and one whose IP ACLs changed out of band returns `ABORTED` without clearing them so the caller retries from a fresh `GET`; a still-serving already-empty volume (whether `HOT` or `STATE_UNSPECIFIED`/unset) logs a warning and returns `OK` (keeping unpublish retries idempotent after a fallback IP ACL clear, matching `INVALID_ARGUMENT`), while returning `ABORTED` without clearing IP ACLs if out-of-band IP ACLs appeared on re-GET. On `INVALID_ARGUMENT`, a non-empty volume falls back to clearing its IP ACLs only, and an already-empty volume logs a warning and returns `OK`. Unspecified-state volumes without a complete mount point are not moved to `WARM`.
- **WARM and COLD volumes on create:** `CreateVolume` always returns a volume ID ending in `?ip=` (empty IP, so the volume ID stays deterministic across `HOT`, `WARM`, and `COLD` states and after unfreezes; legacy `?ip=<ip>` volume IDs remain accepted). In a VolumePool whose shares allow no clients (deny-all shares), a new volume is `WARM` and has no mount point. With `--feature-volume-pool-warm=true`, `CreateVolume` returns such a volume, and an existing `WARM` or `COLD` volume, without a mount point: its volume context omits `ip` and `volume`. Without the flag, `CreateVolume` deletes a volume that it created `WARM` and fails with `ABORTED`, and fails with `FAILED_PRECONDITION` for an existing `WARM` or `COLD` volume.
- **Unfreezing and making `WARM` volumes `HOT`:** with `--feature-volume-pool-warm=true`, `ControllerPublishVolume` makes a `WARM` volume `HOT` and unfreezes a `COLD` volume, exported to the node only. Without the flag, publishing a `WARM` or `COLD` volume fails with `FAILED_PRECONDITION` without mutating the volume. Unfreezing is an asynchronous operation that can take tens of seconds; it waits for the unfreeze operation and restores the volume onto another share of its VolumePool, so its IP address and share name change.
  - The Filestore API reports a frozen volume `COLD` at once, but goes on backing it up for some time, longer for larger volumes. Until that ends, it refuses to unfreeze or delete the volume, and the driver returns `ABORTED`: a resume soon after a freeze waits until the backup ends.
  - If the caller's deadline passes (`DEADLINE_EXCEEDED`) or the caller cancels (`CANCELED`) while the unfreeze runs, the unfreeze goes on. Until the unfreeze request, the wait for it and the final read of the volume end, or until the driver stops waiting early (see the known limitations below), every call for the volume that takes its lock (create, publish, unpublish, delete) fails with `ABORTED`. A publish after that returns the new mount point. If the caller's context has already ended before the unfreeze starts, the driver returns `DEADLINE_EXCEEDED` or `CANCELED` immediately without starting an unfreeze.
  - Moving a volume between `HOT` and `WARM`, and unfreezing a `COLD` volume, need the allowlisting of prerequisite 5; without it, they fail with `FAILED_PRECONDITION` and the message `Volume Freeze and Thaw APIs are not enabled`.
- **Mount point:** every `ControllerPublishVolume` of a VolumePool volume returns the volume's current IP address and share name in the publish context, as `ip` and `volume`, and `NodeStageVolume` mounts them instead of the ones in the volume context, which a volume created `WARM` doesn't have, and which are stale for a volume that was unfrozen. A CSI orchestrator such as Substrate passes the publish context on to the node. A publish context with only one of the two keys fails with `INVALID_ARGUMENT`, and both `PublishContext` and `VolumeContext` now validate that `ip` is a global-unicast IPv4 address and `volume` is a clean share name (otherwise `INVALID_ARGUMENT`). If the staging path is still mounted from another source (including a corrupted stale mount reporting `ESTALE`/`EACCES`), as after an unstage that failed before an unfreeze moved the volume, `NodeStageVolume` fails with `ALREADY_EXISTS`: unstage the volume, then stage it again. If a corrupted staging mount still points at the same source, it fails closed with `INTERNAL`. `NodeStageVolume` skips the `/proc/mounts` source check when mounting from the volume context (as Kubernetes does); with a publish context, a mount table that can't be read, or that doesn't list the path, fails with `INTERNAL`.
- **Deleting a busy volume:** while another operation, such as the backup after a freeze, holds a volume, `DeleteVolume` fails with `ABORTED`, with or without the flag: retry later.
- **Kubernetes:** Kubernetes cannot use `WARM` or `COLD` volumes with the shipped manifests. The `CSIDriver` keeps `attachRequired: false`, so Kubernetes never publishes VolumePool volumes and nothing makes them `HOT`; using `attachRequired: true` in Kubernetes would additionally require deploying `csi-external-attacher` and its RBAC, which are not shipped in the base manifests or any overlay. The `volumepool` overlay, which Kubernetes uses, leaves `--feature-volume-pool-warm` off, so `CreateVolume` and `ControllerUnpublishVolume` behave there as without the flag. `--feature-volume-pool-warm` is for COs that publish volumes, such as Substrate.
- **Turning `--feature-volume-pool-warm` off:** Keep both the controller and node plugin at or above this release (if `--feature-volume-pool-warm` was ever enabled on the cluster, rolling back either past this release is unsupported). Because `--feature-volume-pool-warm=false` refuses `WARM` and `COLD` volumes in `ControllerPublishVolume` without mutating them, drain existing `WARM`/`COLD` volumes while `--feature-volume-pool-warm=true` is still active — **pausing new actor suspends and creates during the drain** so active workloads do not move volumes back to `WARM` or create new `WARM` volumes before the flag is turned off (if you cannot pause suspends/creates during drain, keep `--feature-volume-pool-warm=true` enabled):
  1. Pause new actor suspends and new volume creations, then inspect the VolumePool for `WARM` or `COLD` volumes (for example by listing `v1beta1/projects/<PROJECT>/locations/<LOCATION>/volumePools/<POOL>/volumes`).
  2. Resume actors (or otherwise publish) for any `WARM`/`COLD` volumes you need to keep so the controller transitions/unfreezes them back to `HOT`, and delete any unused `WARM`/`COLD` volumes.
  3. Confirm no `WARM` or `COLD` volumes remain for this cluster, then remove `--feature-volume-pool-warm` (or set it to `false`) without rolling the controller or node plugin back. `CreateVolume` then behaves as without the flag, `ControllerUnpublishVolume` leaves volumes `HOT` with empty IP ACLs instead of moving them to `WARM`, and `ControllerPublishVolume` refuses any remaining `WARM` or `COLD` volumes with `FAILED_PRECONDITION` until `--feature-volume-pool-warm=true` is re-enabled.

### Upgrade order and rolling back

A node plugin without this change ignores the publish context and mounts a VolumePool volume from its volume context. For a volume created `WARM`, that context has no mount point, and the mount fails. For a volume that was unfrozen at least once, it names the share that the volume had before: the mount fails if that share is free or its IP ACLs leave the node out, but it succeeds, and reaches another volume's data, if the VolumePool has since put another volume on that share whose IP ACLs let the node in, such as a new volume, which by default is exported to all private IP ranges until it is first published. This happens whenever a controller with `--feature-volume-pool-warm=true` publishes to a node that runs an older node plugin: during an upgrade, before every node runs the new node plugin, and after a rollback of the node plugin alone. While `--feature-volume-pool-warm` is off, the controller does not create `WARM` volumes, make `WARM` volumes `HOT`, or unfreeze `COLD` volumes. So:

- When you upgrade from a driver without this change, update the node plugin on every node before turning `--feature-volume-pool-warm=true` on (and before upgrading the controller if `--feature-volume-pool-warm=true` is already enabled, as it is in this overlay). This overlay's `images` entry sets the image of both. On a cluster that already runs the node DaemonSet, `deploy.sh` applies the DaemonSet alone (the only object labeled `role=node-plugin`), waits up to `NODE_ROLLOUT_TIMEOUT` (default `30m`) for its rollout to finish on every node, and only then applies the rest of the overlay, which updates the controller; if the rollout doesn't finish, it exits `1` and leaves the controller unchanged. `kubectl apply -k` applies both together, so when you apply the overlay yourself, split the upgrade the same way, after rendering `serviceaccount_patch.yaml` (see [Option B](#option-b-manual-deployment-via-kustomize)):
  If you change the image, set the new digest in `kustomization.yaml` first. Then apply the node DaemonSet alone, wait until its rollout has finished on every node, and only if both succeed, apply the whole overlay, which updates the controller:

  ```bash
  kubectl apply -k deploy/kubernetes/overlays/substrate/ --selector=role=node-plugin &&
    kubectl -n gcp-filestore-csi-driver rollout status daemonset/gcp-filestore-csi-node --timeout=30m &&
    kubectl apply -k deploy/kubernetes/overlays/substrate/
  ```

  The DaemonSet updates one node at a time, so on a large cluster the first rollout can take longer than the default `NODE_ROLLOUT_TIMEOUT` (or the `--timeout` above); raise it with the node count. If `deploy.sh` or `rollout status` times out, re-running it resumes waiting for the same rollout.

  `rollout status` waits for the DaemonSet's latest rollout, whoever started it, so pause anything else that applies this overlay or rolls back the DaemonSet (another `deploy.sh` run, a GitOps sync, `kubectl rollout undo`) until the whole overlay has been applied.

  A GitOps tool that syncs the overlay in one step has the same problem. Sync the DaemonSet together with the objects it needs (`Namespace/gcp-filestore-csi-driver`, `ServiceAccount/gcp-filestore-csi-node-sa` and `PriorityClass/csi-gcp-fs-node`) first, and the controller `Deployment` only after the DaemonSet's rollout has finished. For example, in Argo CD, patch an earlier `argocd.argoproj.io/sync-wave` annotation onto those objects (Argo CD waits for a DaemonSet to be healthy before the next wave). A tool that applies a directory as one unit can't order these objects, so upgrade with `deploy.sh` or the chained commands above instead.

  A joint upgrade with `kubectl apply -k` is safe only while `--feature-volume-pool-warm` is off and no VolumePool volume is already `COLD` or was created `WARM`. This overlay turns the flag on, so whenever you upgrade an existing cluster or turn the flag on, use `deploy.sh` or the chained commands above, even if the DaemonSet itself didn't change: an earlier rollout may not have finished on every node.
- If you keep `--feature-volume-pool-warm` off in your own copy of the overlay, turn it on only after a driver image with this change runs on every node.
- **Rollback rule:** If `--feature-volume-pool-warm` was ever enabled on a cluster, rolling back **either the controller OR the node plugin** past this release is unsupported — keep both at or above this release and roll forward instead (or quiesce suspends/creates, drain `WARM`/`COLD` volumes, and set `--feature-volume-pool-warm=false` in place). Rolling back the controller drops `PublishContext`, forcing even a newer node plugin back to `VolumeContext`, which permanently breaks `WARM`-created volumes and mounts stale pre-unfreeze shares for unfrozen volumes.

### Known limitations

- **The lock that holds other calls off during an unfreeze can go early:** the controller holds that lock in its process, and it goes while the Filestore API still unfreezes the volume when:
  - the controller restarts;
  - the wait for the unfreeze times out after 5 minutes (each individual poll HTTP request is also bounded to 30 seconds and retried), also if polls of the unfreeze operation keep failing until then in a way that the driver polls through, which is any way but the HTTP `4xx` answers of the next two items: for example an HTTP `5xx`, `408`, `429` or `409 ABORTED` answer, a per-poll timeout, a request that fails in transport, including a failure to fetch a token, or an answer that is cut short or can't be read;
  - a poll doesn't find the operation (HTTP `404`);
  - a poll gets an HTTP `4xx` answer other than `404`, `408`, `429` and `409 ABORTED`, such as `400`, `401` or `403`;
  - the unfreeze request or final volume read times out after 30 seconds, or the answer to the unfreeze request is lost in transport, can't be read, names no operation, or is an HTTP `5xx` error, such as a `504` after the backend accepted the request;
  - a panic occurs inside the unfreeze goroutine (the goroutine recovers the panic, logs the stack trace, releases the lock, and returns `INTERNAL`).

  In that window, the API is expected to refuse a second unfreeze while one runs, so a publish gets `ABORTED` until the unfreeze ends, but an unpublish, which is expected to see the volume `COLD`, returns success without a change. When the unfreeze ends, the volume is `HOT` and exported to the node that it was being published to. To clear that export, unpublish the volume again (or unpublish it with an empty node ID).
- A volume that is being unfrozen reads `COLD` in the Filestore API until near completion (switched to `HOT` shortly before the operation finished in pre-production API testing).

---

## 🔄 Certificate rotation

The Envoy sidecar serves the controller pod's `servicedns.podcert.ate.dev/identity` certificate, which kubelet issues through a `podCertificate` projected volume. The certificate lives 24 hours by default (`maxExpirationSeconds` defaults to 86400); the Substrate signer asks kubelet to fetch a new one 30 minutes before it expires, and kubelet swaps it into `/run/servicedns` in place. The client CA bundle in `/run/podidentity-ca` is updated the same way when the cluster trust bundle changes.

Envoy reloads a certificate on a `watched_directory` change only when the certificate is delivered through SDS, so `envoy_configmap.yaml` delivers both through file-based SDS (`sds_servicedns_cert.yaml` and `sds_podidentity_validation.yaml`, mounted at `/etc/envoy`). Don't move them back inline under `tls_certificates` or `validation_context`: Envoy would then read them only at startup and keep serving the old certificate after it expires, and every controller CSI call from `ate-api-server` (such as `CreateVolume` and `DeleteVolume`) would fail until the controller restarts.

Only the certificate files in the projected volumes are reloaded live. `path_config_source` has no `watched_directory` on purpose: Envoy then reloads an SDS file only when something is renamed onto that exact path, and kubelet updates a ConfigMap volume by renaming `..data`, never the `sds_*.yaml` links. Like `envoy.yaml`, an edit to `csi-envoy-config` (including the client SAN pin) therefore takes effect only after `kubectl -n gcp-filestore-csi-driver rollout restart deployment/gcp-filestore-csi-controller`.

### Upgrading an existing installation

Installations deployed before this change keep the old configuration until the overlay is re-applied: re-run `deploy.sh`, or apply it with the chained node-first `kubectl apply -k` commands after rendering `serviceaccount_patch.yaml` (see [Option B](#option-b-manual-deployment-via-kustomize)); a single `kubectl apply -k` can update the controller, which enables `--feature-volume-pool-warm`, before older node plugins are replaced. The controller pod rolls because the Envoy image reference changed, and the new pod starts with the SDS configuration. Applying only the ConfigMap doesn't roll the pod and doesn't fix a running Envoy, which read its configuration at startup. Until the overlay is re-applied, restart the controller before the served certificate's `notAfter` (more often than every 23 hours) to avoid the outage.

To confirm that a running controller has the fix, check the SDS update counter. It is 0 on the old inline configuration and at least 2 (one per SDS secret) on the new one. If it's still 0 after re-applying, run `kubectl -n gcp-filestore-csi-driver rollout restart deployment/gcp-filestore-csi-controller`. With more than one replica, check each pod (`port-forward pod/<name>`).

```bash
kubectl -n gcp-filestore-csi-driver rollout status deployment/gcp-filestore-csi-controller
kubectl -n gcp-filestore-csi-driver port-forward deployment/gcp-filestore-csi-controller 15000:15000 &
PF_PID=$!; sleep 1
curl -s localhost:15000/stats | grep ssl_context_update_by_sds
kill "${PF_PID}"
```

### What to watch

Read these from Envoy's admin API, with a port-forward as above:

```bash
curl -s localhost:15000/stats | grep -E 'ssl_context_update_by_sds|secrets_not_ready|^sds\.'
```

- `listener.0.0.0.0_10000.server_ssl_socket_factory.ssl_context_update_by_sds` goes up by one each time Envoy loads a new certificate or CA bundle: 2 at startup, then one per rotation. Use it, with `/certs`, to confirm rotations. `sds.*.update_success` and `last_updated` in `config_dump` count loads of the SDS files themselves; on v1.34.14 they keep their startup values when a certificate rotates.
- `listener.0.0.0.0_10000.server_ssl_socket_factory.downstream_context_secrets_not_ready` above 0 means Envoy rejected handshakes because an SDS secret wasn't loaded. It only counts handshake attempts, so it stays 0 if no client connected. Envoy fails closed here but still reports itself live and ready, so don't rely on pod status alone.
- `sds.servicedns_cert.update_rejected`, `sds.servicedns_cert.update_failure`, and the same two counters for `sds.podidentity_validation` count SDS file loads that failed (an unreadable or unparsable file, or an invalid secret).
- `sds.servicedns_cert.key_rotation_failed` and `sds.podidentity_validation.key_rotation_failed` count rotations Envoy noticed but couldn't load; it keeps using the previous certificate or bundle.

Known Envoy v1.34.14 behaviour, seen in local testing: if a certificate file is missing when Envoy starts and appears later, Envoy aborts (SIGABRT) and the container restarts. Kubelet writes both projected volumes before the container starts, so this isn't expected in the pod, and a normal start followed by rotations doesn't trigger it.

`envoy_config_test.go` checks this structure, that the SDS secrets name the files the projected volumes provide, the volume mounts, `kustomization.yaml`, and the image pin. With `ENVOY_BINARY` set it also runs two tests against a real Envoy: `TestEnvoyValidate` runs `envoy --mode validate`, which checks the bootstrap only (it doesn't load the SDS secrets or certificate files), and `TestEnvoyReloadsRotatedFiles` starts Envoy on loopback, checks that both SDS secrets load, then rotates the certificate and the CA bundle the way kubelet does and checks that Envoy reloads each one. The binary extracted from the image is a Linux binary for your machine's architecture, so run this on Linux:

```bash
ENVOY_IMAGE=$(sed -n 's/^ *image: \(envoyproxy\/envoy:.*\)$/\1/p' deploy/kubernetes/overlays/substrate/controller_patch.yaml)
docker create --name envoy-bin "${ENVOY_IMAGE}"
docker cp envoy-bin:/usr/local/bin/envoy /tmp/envoy && docker rm envoy-bin
ENVOY_BINARY=/tmp/envoy go test -mod=vendor -v ./deploy/kubernetes/overlays/substrate/
```

### Testing certificate rotation

Run this on a test cluster only. `rotation_test_patch.yaml` sets `maxExpirationSeconds` on the servicedns certificate to 3600, the minimum the API server accepts. The signer then issues 1-hour certificates, and kubelet rotates them about 30 minutes after each is issued.

1. Shorten the certificate lifetime. This rolls out a new controller pod. `POD` is the newest controller pod, so a pod that is still terminating isn't picked; with more than one replica, repeat the checks for each pod:
   ```bash
   kubectl -n gcp-filestore-csi-driver patch deployment gcp-filestore-csi-controller \
       --patch-file deploy/kubernetes/overlays/substrate/rotation_test_patch.yaml
   kubectl -n gcp-filestore-csi-driver rollout status deployment/gcp-filestore-csi-controller
   POD=$(kubectl -n gcp-filestore-csi-driver get pod -l app=gcp-filestore-csi-driver,role=controller-plugin \
       --sort-by=.metadata.creationTimestamp -o jsonpath='{.items[-1:].metadata.name}')
   ```
2. Record the certificate Envoy serves on port `10000`. The Envoy image ships `openssl`, and Envoy sends its certificate before it asks for the client certificate, so no client certificate is needed to see it:
   ```bash
   kubectl -n gcp-filestore-csi-driver exec "${POD}" -c envoy -- sh -c \
       'openssl s_client -connect 127.0.0.1:10000 -alpn h2 </dev/null 2>/dev/null | openssl x509 -noout -serial -dates'
   ```
   It should match the certificate kubelet has written to the volume:
   ```bash
   kubectl -n gcp-filestore-csi-driver exec "${POD}" -c envoy -- \
       openssl x509 -in /run/servicedns/credential-bundle.pem -noout -serial -dates
   ```
3. Check what Envoy has loaded through its admin API. The admin API listens on loopback only and the image has no `curl`, so port-forward. Record the serial in `/certs` and the `ssl_context_update_by_sds` value:
   ```bash
   kubectl -n gcp-filestore-csi-driver port-forward "pod/${POD}" 15000:15000 &
   PF_PID=$!; sleep 1
   curl -s localhost:15000/certs | grep -E '"serial_number"|"expiration_time"'
   curl -s localhost:15000/stats | grep -E 'ssl_context_update_by_sds|secrets_not_ready|^sds\..*(update_rejected|update_failure|key_rotation_failed)'
   kill "${PF_PID}"
   ```
4. Wait at least 1 hour (past the first certificate's `notAfter`) without restarting the pod, then repeat steps 2 and 3. The serial number must have changed, `notAfter` must be in the future, the serial Envoy serves must match the file, `ssl_context_update_by_sds` must have gone up by at least one per rotation, and the failure counters must still be 0. Don't use `last_updated` in `config_dump` for this; on v1.34.14 it doesn't change on rotation. The restart counts must not have changed:
   ```bash
   kubectl -n gcp-filestore-csi-driver get pod "${POD}" \
       -o jsonpath='{range .status.containerStatuses[*]}{.name}={.restartCount}{"\n"}{end}'
   ```
5. Confirm that `ate-api-server` can still reach the driver: create an actor with an external volume that uses your VolumePool `ExternalVolumeClass` (v1.1+) or `StorageClass` (v1.0.x), check that it starts, then delete it. The controller logs should show the matching `CreateVolume` and `DeleteVolume` calls:
   ```bash
   kubectl -n gcp-filestore-csi-driver logs "${POD}" -c gcp-filestore-driver --since=10m | grep -E 'CreateVolume|DeleteVolume'
   ```
6. Restore the default lifetime when done. This patch puts back the production `podCertificate` source from `controller_patch.yaml` (a strategic merge patch replaces the whole `sources` list) and rolls the pod again:
   ```bash
   kubectl -n gcp-filestore-csi-driver patch deployment gcp-filestore-csi-controller --patch \
       '{"spec":{"template":{"spec":{"volumes":[{"name":"servicedns-certs","projected":{"sources":[{"podCertificate":{"signerName":"servicedns.podcert.ate.dev/identity","keyType":"ECDSAP256","credentialBundlePath":"credential-bundle.pem"}}]}}]}}}}'
   ```
   Re-running `deploy.sh`, or the chained node-first `kubectl apply -k` commands in [Option B](#option-b-manual-deployment-via-kustomize) (which need a rendered `serviceaccount_patch.yaml`), should also restore it, because `sources` is replaced as a whole. Either way, check that the field is gone; this prints nothing:
   ```bash
   kubectl -n gcp-filestore-csi-driver get deployment gcp-filestore-csi-controller \
       -o jsonpath='{.spec.template.spec.volumes[?(@.name=="servicedns-certs")].projected.sources[0].podCertificate.maxExpirationSeconds}'
   ```

---

## 📏 Volume Size

By default, the driver keeps its earlier behavior: every volume gets the VolumePool's default volume quota (1024 MiB unless the VolumePool sets another), and its PV shows the capacity that was asked for. With `--feature-volume-pool-quota=true` on the controller, the driver instead creates each volume with the capacity that it is asked for, a PVC's storage request or the capacity in an actor's external volume template, rounded up to a whole MiB. Substrate and Kubernetes always ask for a capacity.

`controller_patch.yaml` enables `--feature-volume-pool-quota=true` by default (requires driver image `v1.14.4` / `v1.14.4-gke.0` or later; older images exit at startup on an unknown flag). To turn per-volume sizing off without rolling back the driver, for example on a project that isn't allowlisted for volume quota updates, remove the flag or set it to `false`.

With `--feature-volume-pool-quota=true`:

- A volume can be from 100 MiB to 100 GiB. Requests under 100 MiB are raised to 100 MiB unless a capacity limit below 100 MiB forbids it (in which case the driver refuses with `OutOfRange`). Requests above 100 GiB are refused with `OutOfRange`.
- Use binary units, such as `1Gi` or `500Mi`. Decimal units are rounded up to a whole MiB: `1G` gets a volume of 954 MiB, and `100M` (95.4 MiB) is raised to 100 MiB.
- A volume whose capacity differs from the VolumePool's default volume quota — including a request raised to 100 MiB on a 1024 MiB pool — takes longer to create, because the pre-warmed share that it claims is resized. It also needs your GCP Project to be allowlisted for volume quota updates: without it, creating the volume fails with the message `Volume Quota Update API is not enabled` (`FailedPrecondition`). Creating the volume fails with `ResourceExhausted` when the VolumePool has no free share, when the share can't grow to the requested capacity, or when the backend is throttling requests.
- To keep volume creation fast, ask for a VolumePool whose default volume quota matches the capacity that your volumes ask for.
- If a volume with the requested name already exists, for example when a request is retried, the driver returns it only if its quota satisfies the requested capacity; otherwise creating it fails with `AlreadyExists`, and the existing volume is left as it is.

---

## 🗂️ StorageClass & NFS Mount Options

On Substrate v1.0.x, Agent Substrate reads only `StorageClass.provisioner` and `StorageClass.parameters`, and ignores the top-level `StorageClass.mountOptions` field, so NFS client options for Substrate volumes go in `parameters.mount-options`. Regular Kubernetes PVCs use `mountOptions`. On Substrate v1.1+, `deploy.sh` registers an `ExternalVolumeClass` from `examples/kubernetes/substrate/externalvolumeclass.yaml.tmpl` instead; that template sets only `volume-pool`, so its volumes get the driver defaults below. In `parameters.mount-options`:

* Write one comma-separated string with no spaces. Don't fold it with a YAML `>` or `|` block scalar.
* Any value replaces all of the driver defaults, so list every option you want.

### Driver defaults

When a VolumePool NFSv3 volume has no mount options (neither `parameters.mount-options` nor `mountOptions`), the CSI driver mounts it with:

```
vers=3,proto=tcp,mountproto=tcp
```

NFSv4.1 volumes get no defaults. The StorageClass template and examples below set more options; they work with any driver release that supports Volume Pools and `parameters.mount-options`, including the image that `kustomization.yaml` pins.

### Recommended options

| File | For | Options |
|---|---|---|
| `examples/kubernetes/substrate/storageclass.yaml.tmpl` (rendered by `deploy.sh` on Substrate v1.0.x) | Dedicated single-actor workspaces, where one node mounts a volume at a time | `vers=3,proto=tcp,mountproto=tcp,port=2049,mountport=2050,nolock,nconnect=8,rsize=524288,wsize=524288,actimeo=60` |
| `examples/kubernetes/substrate/storageclass-shared.yaml.tmpl` | Volumes that several actors share, or when you can't confirm that the runtime unmounts a volume on the old node first | `vers=3,proto=tcp,mountproto=tcp,port=2049,mountport=2050,nconnect=8,rsize=524288,wsize=524288` |
| `examples/kubernetes/volumepool/storageclass.yaml` | Regular Kubernetes PVCs that Pods on several nodes may mount at once (in `mountOptions`) | `vers=3,proto=tcp,mountproto=tcp,port=2049,mountport=2050,nconnect=8,rsize=524288,wsize=524288` |
| `examples/kubernetes/volumepool/storageclass-single-node.yaml` with `examples/kubernetes/volumepool/pvc-single-node.yaml` | A `ReadWriteOncePod` PVC that one Pod uses at a time (in `mountOptions`) | `vers=3,proto=tcp,mountproto=tcp,port=2049,mountport=2050,nolock,nconnect=8,rsize=524288,wsize=524288,actimeo=60` |

The shared template is for Substrate v1.0.x only: on Substrate v1.1+, volumes use the `ExternalVolumeClass` and get the driver defaults. On Substrate v1.0.x, `deploy.sh` renders only `storageclass.yaml.tmpl`, so render and apply the shared template yourself. Set `PROJECT_ID`, `VOLUMEPOOL_LOCATION` and `VOLUMEPOOL_NAME` in your shell first (`deploy.sh`'s flags don't set them; the command stops if one is empty). This example names the class `substrate-volumepool-shared-sc`; don't give it the name of the class that `deploy.sh` manages:

```bash
: "${PROJECT_ID:?}" "${VOLUMEPOOL_LOCATION:?}" "${VOLUMEPOOL_NAME:?}" &&
sed -e "s|<PROJECT_ID>|${PROJECT_ID}|g" \
    -e "s|<LOCATION>|${VOLUMEPOOL_LOCATION}|g" \
    -e "s|<VOLUMEPOOL_NAME>|${VOLUMEPOOL_NAME}|g" \
    -e "s|<STORAGECLASS_NAME>|substrate-volumepool-shared-sc|g" \
    examples/kubernetes/substrate/storageclass-shared.yaml.tmpl | kubectl apply -f -
```

What the options do, and their caveats:

* `port=2049` and `mountport=2050` are fixed, so the client doesn't ask the server's `rpcbind` for the NFS and MOUNT ports. Without `nolock`, the mount still needs `rpc.statd` and `rpcbind` on the node (the driver's `nfs-services` container runs them), and file locking (NLM) still asks the server's `rpcbind` for its port. A VolumePool endpoint or test server whose MOUNT daemon isn't on port 2050 needs other options.
* `rsize` and `wsize` set read and write payloads of up to 512 KiB, and cap the transfer size that the client and server would otherwise negotiate.
* `nconnect` needs a Linux client kernel that supports it (5.3 or later; see `nfs(5)` on the node). On an older kernel the mount fails; set options without `nconnect`.
* Linux shares one NFS client per server IP, so `nconnect=8` takes effect for a server IP only once every earlier mount to that IP on the node is unmounted.
* With `nconnect=8`, a node opens up to 8 TCP connections, each from a privileged source port (`665`–`1023` by default), to every distinct server IP that it mounts.
* `nolock` keeps file locks local to the node, and `actimeo=60` caches file and directory attributes for 60 seconds (`/proc/mounts` shows `acregmin=60,acdirmin=60`). Together they are safe only when one node mounts a volume at a time, and the runtime unmounts it on the old node before mounting it on the new one. Otherwise `nolock` gives no cross-node lock exclusion (corruption risk), and `actimeo=60` can serve up to 60 seconds of stale attributes and negative lookups. So don't use the single-actor template for regular Kubernetes PVCs: the driver's `CSIDriver` sets `attachRequired: false`, so even a `ReadWriteOnce` PVC can be mounted on two nodes during a rolling update. For a PVC that one Pod uses at a time, use the single-node example with a `ReadWriteOncePod` PVC; that still can't prevent overlap if a Pod is force-deleted while its node is unreachable.
* For actors in gVisor, `nolock` doesn't change locking: gVisor keeps application `flock` and `fcntl` locks inside each sandbox, so they never reach the node's NFS client. The single-actor template sets it so that mounting a volume when an actor wakes doesn't depend on `rpc.statd`, and so that runtimes that pass locks to the node keep them local to the one node that mounts the volume. The shared template leaves out both `nolock` and `actimeo=60`, so it uses the same options as `examples/kubernetes/volumepool/storageclass.yaml` and stays safe when several nodes mount a volume. Actors in gVisor that share a volume can't coordinate through file locks: have one actor write each file, or write to a temporary file and rename it.
* Read-ahead: Filestore recommends raising the NFS read-ahead (`read_ahead_kb`) from the Linux default of 128 KB to speed up sequential reads; see [Optimize the NFS read throughput with `read_ahead_kb` parameter](https://cloud.google.com/filestore/docs/performance#read-ahead-kb) for the value and its effect on random reads. It isn't an NFS mount option, so it can't go in `mount-options` (the mount would fail), and the driver doesn't set it yet. Under Substrate the actor can't set it either, because the NFS mount is on the node.

### Existing StorageClasses

A StorageClass's `parameters` can't be changed after it is created, so an existing class keeps its options until you replace it (or delete and re-create it). For what `deploy.sh` does when the class already exists, including how `--replace-storageclass` replaces it, see [Re-running deploy.sh](#re-running-deploysh). Existing volumes keep the `mount-options` value they were created with, and new volumes get the new value. Volumes created without mount options get the driver defaults when they're next staged on a node. While the StorageClass is deleted, creating Substrate actors that use it fails, and new PVCs that use it stay `Pending` until it's re-created.

On Substrate v1.0.x, `deploy.sh` creates and replaces its StorageClass only with the single-actor template. A class that an earlier `deploy.sh` created without mount options uses the driver defaults, which are safe when several nodes mount a volume. If several actors share its volumes, or you aren't sure, don't re-run `deploy.sh` with `--replace-storageclass` (or `REPLACE_STORAGECLASS=true`) when it warns that `parameters.mount-options` differs: the new class would add `nolock` and `actimeo=60`. Keep the class, or create one from the shared template under another name and use that for shared volumes. Don't pass the shared class's name to `deploy.sh --storageclass-name` (or `STORAGECLASS_NAME`).

---

## 🌐 Regional Endpoints

By default (`--feature-volume-pool-regional-endpoint=false`), VolumePool API requests use the configured global Filestore endpoint (`https://file.googleapis.com`). When `--feature-volume-pool-regional-endpoint=true` is set on the controller and the controller uses the default production Filestore endpoint (`https://file.googleapis.com`, whether defaulted or passed via `--primary-filestore-service-endpoint=https://file.googleapis.com`), VolumePool API requests are routed directly to the Filestore regional endpoint for the VolumePool's region (`https://file.<region>.rep.googleapis.com`). Non-production endpoints (staging/test) and custom `--primary-filestore-service-endpoint` overrides are left unchanged (a startup warning is logged if the flag is enabled with a non-production or custom base endpoint).

`controller_patch.yaml` intentionally leaves `--feature-volume-pool-regional-endpoint` disabled (`false`) because `file.<region>.rep.googleapis.com` is not a drop-in replacement across all GKE VPC topologies. Before opting in by adding `--feature-volume-pool-regional-endpoint=true` to the `gcp-filestore-driver` args in `controller_patch.yaml` (requires a driver image that includes this flag; older images exit at startup on an unknown flag), verify your cluster networking meets these prerequisites:

- **Regional endpoint availability & rollback**: Verify that Filestore regional endpoints (`file.<region>.rep.googleapis.com`) are available in every VolumePool region used by the cluster. The flag applies cluster-wide to all regional VolumePool requests with no fallback to `file.googleapis.com`. To roll back, remove `--feature-volume-pool-regional-endpoint` from `controller_patch.yaml` before downgrading to an older driver image that does not recognize the flag.
- **Private GKE nodes (Private Google Access only)**: Private Google Access (PGA) does not support `*.rep.googleapis.com`. Because the controller runs on worker nodes in this overlay, private nodes without external IPs require either Cloud NAT or a Private Service Connect (PSC) regional endpoint and private Cloud DNS record for `file.<region>.rep.googleapis.com`.
- **Wildcard `*.googleapis.com` private DNS zones**: If your VPC maps `*.googleapis.com` to `private.googleapis.com`, `restricted.googleapis.com`, or a global PSC endpoint (`all-apis` / `vpc-sc`), `file.<region>.rep.googleapis.com` resolves to those global VIPs and fails TLS verification unless overridden with a more specific private DNS zone or record for `file.<region>.rep.googleapis.com`.
- **Cloud NAT egress & VPC Service Controls**: On private nodes with Public Cloud NAT and default DNS, `file.googleapis.com` stays on PGA while `file.<region>.rep.googleapis.com` egresses via Cloud NAT unless a PSC regional endpoint is configured. Networks with PGA-only egress firewalls or VPC Service Controls perimeters must configure a PSC regional endpoint and private DNS record for `file.<region>.rep.googleapis.com`.
- **Cross-region VolumePools over PSC**: A PSC regional endpoint requires a subnet in the VolumePool's region and is reachable only from that region by default. Accessing a VolumePool in another region over PSC requires a subnet in the VolumePool's region for the PSC endpoint, creating the regional PSC endpoint with Global Access (`--enable-global-access`, which is immutable after creation — an existing endpoint without it must be recreated), and configuring the matching private DNS record.
