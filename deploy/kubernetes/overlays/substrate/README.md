# GKE Substrate Integration Overlay for GCP Filestore CSI Driver

This overlay enables the **GCP Filestore CSI Driver** to integrate natively with **GKE Substrate** and **Filestore VolumePool (FiFA Fast Availability)** architecture.

---

## 🏗️ Architecture & Component Overview

| Component | Manifest File | Rationale |
| :--- | :--- | :--- |
| **GKE Workload Identity** | `serviceaccount_patch.yaml` | Annotates `gcp-filestore-csi-controller-sa` with the GCP Service Account (`iam.gke.io/gcp-service-account`), eliminating static JSON key secrets. |
| **Provisioner RBAC Patch** | `rbac_patch.yaml` | Appends `get`, `list`, and `watch` on `storage.k8s.io/volumeattachments` to `ClusterRole/gcp-filestore-csi-provisioner-role` (needed when `--feature-volume-pools=true` advertises `PUBLISH_UNPUBLISH_VOLUME`). |
| **Controller Patch** | `controller_patch.yaml` | 1. Sets `hostNetwork: false` so Workload Identity metadata server requests (`169.254.169.254`) succeed.<br>2. Deploys a privileged `envoy` mTLS proxy bridging TCP port `10000` to Unix domain socket `/csi/csi.sock`.<br>3. Adds label `role: controller-plugin`.<br>4. Enables `--feature-volume-pools=true`.<br>5. Sets controller rollout `maxSurge: 0` and `maxUnavailable: 1` to avoid surging a second controller pod. |
| **Node DaemonSet Patch** | `node_patch.yaml` | 1. Adds label `role: node-plugin`.<br>2. Mounts `/var/lib/ateom-gvisor` with `mountPropagation: Bidirectional` so NFS mounts are accessible by Substrate `ateom-gvisor`. |
| **gRPC Controller Service** | `service.yaml` | Creates `Service/csi-filestore-controller` (port `10000` -> targetPort `10000` over mTLS) selecting `app=gcp-filestore-csi-driver` and `role=controller-plugin`, guaranteeing traffic reaches only the controller. |
| **Substrate Driver Config** | `csi_driver_config.yaml` | Registers the driver (`ate.dev/v1alpha1`) with Substrate pointing to the internal cluster DNS gRPC endpoint. |

---

## 📋 Prerequisites & IAM Setup

1. **Deploy Substrate**: The `deploy.sh` script creates a `CSIDriverConfig` custom resource. This requires the Substrate system to be deployed on your GKE cluster first to provide the `CSIDriverConfig` CRD. Please follow the installation steps here: [Substrate GKE Quickstart](https://github.com/agent-substrate/substrate/tree/main#gke-quickstart-development).
2. **Disable Existing Driver**: The managed GKE Filestore CSI driver addon must be disabled before installing this driver via the Substrate overlay to prevent deployment conflicts. You can disable it on your cluster using:
   ```bash
   gcloud container clusters update <CLUSTER_NAME> \
       --location=<CLUSTER_LOCATION> \
       --update-addons=GcpFilestoreCsiDriver=DISABLED
   ```
3. **VolumePool Setup**: Ensure your GCP Project is allowlisted for Filestore VolumePools and that you have precreated a VolumePool instance in your target location before continuing. On the backend, a reconciler provisions pre-warmed shares on this VolumePool which are then instantly claimed by the GCP Filestore CSI driver for your Substrate workloads (for volumes of the VolumePool's default volume quota; see [Volume Size](#-volume-size)). You can reach out to the Filestore Control Plane team for allowlisting and creation.

4. **IAM Permissions Requirement**: The user or automation executing the deployment script *must* have the permissions to create Service Accounts and assign IAM bindings in the target GCP Project (e.g. `roles/iam.serviceAccountAdmin` and `roles/resourcemanager.projectIamAdmin`, or broadly `roles/owner`).

5. **Volume IP ACL Updates**: The driver publishes a volume to a node by updating the volume's IP ACLs (see [Publishing Volumes to Nodes](#-publishing-volumes-to-nodes)), so your GCP Project must also be allowlisted for volume IP ACL updates. Without it, publishing fails with `FailedPrecondition` and the message `Volume Freeze and Thaw APIs are not enabled`.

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
| `-l`, `--volumepool-location` | `VOLUMEPOOL_LOCATION` | No | — | Optional. GCE location (e.g. `us-central1`) for automated StorageClass generation. |
| `-v`, `--volumepool-name`| `VOLUMEPOOL_NAME` | No | — | Optional. VolumePool name for automated StorageClass generation. |
| `-c`, `--storageclass-name`| `STORAGECLASS_NAME`| No | `substrate-volumepool-sc` | Optional. Custom StorageClass name. If omitted but volumepool-location and volumepool-name are provided, you will be prompted interactively. |

---

### Option A: Automated Deployment (`deploy.sh`)
The included `deploy.sh` script completely automates the installation, validates parameters, and configures IAM Workload Identity flawlessly. 

```bash
# Minimal required deployment:
./deploy/kubernetes/overlays/substrate/deploy.sh --project-id "my-gcp-project"

# Full deployment with turnkey StorageClass creation:
./deploy/kubernetes/overlays/substrate/deploy.sh \
    --project-id "my-gcp-project" \
    --volumepool-location "us-central1" \
    --volumepool-name "my-fast-pool"
```

*Note: If you provide `--volumepool-location` and `--volumepool-name`, the deployment script will finish by interactively asking if you want to use the default StorageClass name or a custom name, and then automatically apply it for you!*

### Option B: Manual Deployment via Kustomize
1. Render `serviceaccount_patch.yaml` from template:
   ```bash
   sed "s|\${GCP_SERVICE_ACCOUNT}|substrate-filestore-csi@${PROJECT_ID}.iam.gserviceaccount.com|g" \
       deploy/kubernetes/overlays/substrate/serviceaccount_patch.yaml.tmpl \
       > deploy/kubernetes/overlays/substrate/serviceaccount_patch.yaml
   ```
2. Apply the overlay:
   ```bash
   kubectl apply -k deploy/kubernetes/overlays/substrate/
   ```

*(Note: If you skip `deploy.sh`, you will need to manually render and apply `examples/kubernetes/substrate/storageclass.yaml.tmpl` to provision micro-volumes from a VolumePool).*

---

## 🔐 Publishing Volumes to Nodes

With `--feature-volume-pools=true`, the controller advertises the `PUBLISH_UNPUBLISH_VOLUME` and `PUBLISH_READONLY` capabilities, and Substrate publishes a volume to the node that mounts it:

- `ControllerPublishVolume` restricts the volume's IP ACLs to the node's internal IPv4 address. A new volume gets the IP ACLs of the share it is bound to, by default a rule that exports it to all private IP ranges, and keeps them until it is first published. Anything that mounts the volume without being published loses access when the volume is first published, for example a VM outside the cluster, or a Kubernetes pod: Kubernetes never publishes these volumes, since the CSIDriver has `attachRequired: false`.
- Publishing gives the node's entry fixed options: `READ_WRITE` (or `READ_ONLY` for a read-only publish), `NO_ROOT_SQUASH`, the `AUTH_SYS` security flavor, and no anonymous UID, anonymous GID or network. A single-node publish replaces all of the volume's entries with the node's entry, and a multi-node publish moves the node's address into an entry with these options. This is by design: options set by hand on an entry for the node's address aren't kept.
- `ControllerUnpublishVolume` removes the node's address. Once a volume has been published, unpublishing it from its last node exports it to no client, unless its IP ACLs also list addresses that it wasn't published to, such as an entry added by hand. A volume that was never published keeps the IP ACLs it was created with, so unpublishing it changes nothing; the controller logs a warning whenever IP ranges wider than one address remain after an unpublish. For a node that is gone, that GKE created again with another address, as when it repairs a node, or whose address changed, it also removes the node's remembered previous address (or the address recorded when this controller published the volume to that node) unless this controller explicitly recorded the volume as published to another node at that address (for example an RWX volume legitimately published to a new node that reused the deleted node's IP).
- With a single-node access mode, such as `SINGLE_NODE_WRITER`, a volume is published to one node at a time. As the CSI spec requires, publishing a volume that is published to another live node fails with `FAILED_PRECONDITION`, naming the live owner (or all live owners if two or more live nodes hold entries) without mutating ACLs: unpublish the volume from those nodes first, as Substrate does when it suspends an actor or reverts a crashed one. To check live ownership of other node IPs without cluster-wide `Nodes().List` calls, the controller waits briefly for the Node informer's initial cache sync (returning `UNAVAILABLE` if it has not synced yet), reads the synced Node informer cache plus the short-lived `recentByIP` single-node API-fallback index, and confirms any absent IP that this controller still tracks in memory as published to another node via a single-node `Nodes().Get` call (failing closed on transient errors). If every other entry is absent from live cluster nodes — or belongs to a live node that reused an IP this controller positively recorded as published to another node that since lost it (and never published to the live node) — the publish sweeps the stale entries, logs a warning with `event=volumepool_publish_stale_acl_evicted`, and increments the `filestorecsi_volume_pool_publish_eviction_total` counter.
- With multi-node access modes (`MULTI_NODE_READER_ONLY`, `MULTI_NODE_SINGLE_WRITER`, `MULTI_NODE_MULTI_WRITER`), publishing checks all other `/32` entries using the same synced Node informer + `recentByIP` + single-node `Nodes().Get` tracked-owner verification and drops entries absent from live cluster nodes (or stale from IP reuse) before checking writer conflicts and before enforcing the 10-entry and 64-range limits. Because multi-node publish drops `/32` entries not owned by any live cluster node, hand-added non-node `/32` entries are not preserved on CSI-managed volumes. Under `MULTI_NODE_SINGLE_WRITER`, a dead writable entry is evicted while live read-only readers are preserved; only a live writable owner causes `FAILED_PRECONDITION`. Under `MULTI_NODE_READER_ONLY`, any live writable owner also causes `FAILED_PRECONDITION`.
- **Observability in Substrate:** Controller warning logs are the active operational signal in the Substrate overlay, using stable greppable keys:
  - `event=volumepool_publish_stale_acl_evicted`: logged when a publish sweeps one or more stale entries left by other gone nodes (1:1 with `filestorecsi_volume_pool_publish_eviction_total`).
  - `event=volumepool_unpublish_acl_not_revoked`: logged with `reason=unknown_node` or `reason=reused_previous_ip` when an unpublish leaves the volume's IP ACLs unchanged because the node's IP or ownership of its previous IP is unknown (1:1 with `filestorecsi_volume_pool_unpublish_unknown_node_total`).
  The controller (`cmd/main.go`) exports Prometheus counters only when **both** `--http-endpoint` (for example `--http-endpoint=:22024`, served at `--metrics-path`, `/metrics` by default) and the `GKE_FILESTORECSI_VERSION` environment variable are set; this overlay sets neither.
- Publishing fails with `FAILED_PRECONDITION` if your project isn't allowlisted for volume IP ACL updates (prerequisite 5), and with `ABORTED`, which callers can retry, while another operation, such as a backup, holds the volume.
- The controller finds a node's address in the cache of a Node informer, and gets the node from the API server when the cache can't answer: before it has synced, for a node added since, or for a node that the cache has without an address yet. It uses the `get`, `list` and `watch` permissions on nodes that its ClusterRole already grants.
- Because the controller advertises `PUBLISH_UNPUBLISH_VOLUME`, csi-provisioner watches VolumeAttachments, so that it doesn't delete a volume that is still attached. The overlay's `rbac_patch.yaml` appends `get`, `list`, and `watch` on `storage.k8s.io/volumeattachments` to `ClusterRole/gcp-filestore-csi-provisioner-role` (instead of adding them to the base ClusterRole used by non-VolumePool deployments); without them, csi-provisioner never starts, and no PVC is provisioned.
- The CSIDriver object keeps `attachRequired: false`, so Kubernetes itself never calls these RPCs.
- **Run one controller replica.** Publishing reads a volume's IP ACLs and writes them back whole. The API has no etag, and the lock that serializes changes to one volume's IP ACLs is held in the controller process, so two controller pods could lose one of two changes to the same volume. Keep `replicas: 1`, as the base Deployment sets it, and don't add a HorizontalPodAutoscaler. `controller_patch.yaml` sets the rollout to `maxSurge: 0` and `maxUnavailable: 1` so Kubernetes scales the old ReplicaSet down before scaling the new one up rather than surging a second pod (calls fail until the new pod is ready). Note that `RollingUpdate` does not wait for a terminating pod to finish exiting, so brief overlap during shutdown is still possible; if strict zero-overlap is required during an upgrade, drain or scale the Deployment to 0 before applying the new image.

### Upgrading from a driver without publishing

Before upgrading or restarting `ate-api-server`:

1. **Verify Freeze/Thaw allowlisting (Prerequisite 5):** Confirm that your GCP project is allowlisted for volume IP ACL updates (`Volume Freeze and Thaw APIs`) before upgrading or restarting `ate-api-server`. Without it, `ControllerPublishVolume` fails with `FailedPrecondition` (`Volume Freeze and Thaw APIs are not enabled`) as soon as `ate-api-server` starts publishing volumes.
2. **Apply the full overlay (not an image-only bump):** Re-apply the full Kustomize overlay (`deploy.sh` or `kubectl apply -k deploy/kubernetes/overlays/substrate/` after rendering `serviceaccount_patch.yaml`) rather than bumping only the container image tag, so both `rbac_patch.yaml` (required for `csi-provisioner` to watch `VolumeAttachments` and start) and `controller_patch.yaml` (`maxSurge: 0`, `maxUnavailable: 1`) take effect.
3. **Check for shared VolumePools across clusters:** Once publishing is active, the first publish of a volume removes its wide private-network CIDR rules; any other cluster or client mounting the same volume without publishing will lose access.

`ate-api-server` reads the driver's controller capabilities when it first connects to the controller and keeps them until it restarts: Substrate v1.0 and v1.1 both cache them per CSI driver connection. After you upgrade to a driver that publishes, wait for the new controller to roll out, then restart `ate-api-server` (and also restart `ate-api-server` if you later toggle `--feature-volume-pools` OFF so it refreshes cached controller capabilities):

```bash
kubectl -n gcp-filestore-csi-driver rollout status deployment/gcp-filestore-csi-controller
kubectl -n ate-system rollout restart deployment/ate-api-server
kubectl -n ate-system rollout status deployment/ate-api-server
```

Until it restarts, `ate-api-server` neither publishes nor unpublishes volumes, so volumes keep the IP ACLs they were created with. Volumes of actors that are running when you upgrade keep them until the actor is next resumed. Suspending such an actor unpublishes a volume that was never published, so the controller logs the warning about IP ranges wider than one address.

To check, resume an actor, then check that the controller published its volume and that the volume's IP ACLs list only the actor's node. The controller logs every publish that changes a volume's IP ACLs, with the IP ACLs before and after:

```bash
kubectl -n gcp-filestore-csi-driver logs deployment/gcp-filestore-csi-controller -c gcp-filestore-driver --since=10m | grep 'Published Volume Pool volume'
```

### Rolling back to a driver without publishing

An older driver doesn't add nodes to a volume's IP ACLs, so after a rollback, a volume that this driver unpublished (exported to no client) or published to one node can't be mounted from any other node. Before you resume actors on the older driver, restore read-write IP ACLs on the volume pool's mountable volumes using [rollback_ip_acls.sh](./rollback_ip_acls.sh). You must explicitly pass `--ranges "<NODE_SUBNET_CIDR>"` (or comma-separated IPv4 CIDRs) to specify which clients receive read-write access; the script defaults to dry-run and applies changes only when `--yes` is passed. Pass `--volumes "<VOL1,VOL2,...>"` to target specific volumes directly via per-volume `GET` instead of scanning the entire VolumePool.

You don't need to restart `ate-api-server` after a rollback: when the older driver answers `ControllerPublishVolume` or `ControllerUnpublishVolume` with `UNIMPLEMENTED`, Substrate v1.0 and v1.1 log a warning, stop calling them and treat the call as done. If you instead keep the newer driver and toggle `--feature-volume-pools=false`, restart `ate-api-server` so it refreshes cached controller capabilities.

> [!WARNING]
> Run `rollback_ip_acls.sh` only when rolling back to a driver without publishing. Without `--volumes`, it overwrites any custom or read-only IP ACLs on **every** mountable volume in the volume pool — including volumes belonging to other clusters if multiple clusters share the same VolumePool — with read-write access for `--ranges`. If multiple clusters share a VolumePool, use `--volumes` to target only this cluster's volumes, preview the dry-run output first, and scope `--ranges` to your cluster's node subnet.

```bash
# Preview which volumes will be updated (dry-run is the default; add --volumes "<VOL1,VOL2>" to scope to specific volumes):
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

`rollback_ip_acls.sh` requires `bash`, `curl`, `gcloud`, and `jq` 1.6 or later. Without `--volumes`, it paginates `LIST` with `pageSize=100` and `nextPageToken` across every page (with cyclic-token detection); with `--volumes`, it fetches each volume directly via `GET` (so typos/404 fail loudly before any `PATCH`). It passes the Bearer token to `curl` over standard input (`-K -`) so it does not appear in process arguments, enforces curl connect/total timeouts, prints HTTP error status and response bodies to stderr on API failure without echoing the token, and exits non-zero if `jq`, any read call, or any patch call fails. The account running it needs permission to update the volume pool's volumes, such as `roles/file.editor`.

### Known limitation: entries that outlive their node

An IP ACL entry on Filestore doesn't record which Kubernetes node it belongs to. Within a controller's lifetime, the controller tracks published `(volume -> node -> IP)` ownership in memory and remembers deleted/IP-changed node IPs for 24 hours, so even if a deleted node's IP is reused by another node that was never published to the volume, `ControllerUnpublishVolume` still removes the old node's IP and a subsequent publish evicts it safely. An entry can still outlive its node if:

- the controller restarted (or evicted the volume's in-memory publish record from the LRU tracker) after the node was deleted or changed its address, and another live node reused that IP before the next publish or unpublish (the controller fails closed without a positive publish record); or
- the deleted node's address aged out of the 24-hour cache without an in-memory publish record and another live node reused that IP; or
- Substrate stops tracking an actor's node without unpublishing the actor's volume while the IP is held by a live node.

If the stale IP is absent from live cluster nodes (checked against the synced Node informer cache, `recentByIP`, and single-node `Nodes().Get` for tracked publish records), the next publish (single-node or multi-node) sweeps it automatically. If another live node holds that IP and the controller restarted after the original node was deleted, a single-node publish fails with `FAILED_PRECONDITION` naming that live node; unpublish the volume with an empty node ID to clear it. When an unpublish leaves the volume's IP ACLs unchanged because the node's address (or ownership of its previous address) is unknown, the controller logs a warning with `event=volumepool_unpublish_acl_not_revoked` naming the node and increments `filestorecsi_volume_pool_unpublish_unknown_node_total` (exported only when metrics are enabled with both `--http-endpoint` and `GKE_FILESTORECSI_VERSION`).

The unpublish then returns `OK` although the entry stays, which deviates from the CSI spec: the spec has a plugin return `OK` for a node that it can't find when the volume can safely be regarded as unpublished from that node. The controller does so because it can't tell which entry belonged to the node, and failing the call would keep the orchestrator from finishing the unpublish of a node that no longer exists. Controller warning logs (the active signal in Substrate) and live-verified stale-entry eviction on subsequent publishes mitigate this.

---

## 📏 Volume Size

By default, the driver keeps its earlier behavior: every volume gets the VolumePool's default volume quota (1024 MiB unless the VolumePool sets another), and its PV shows the capacity that was asked for. With `--feature-volume-pool-quota=true` on the controller, the driver instead creates each volume with the capacity that it is asked for, a PVC's storage request or the capacity in an actor's external volume template, rounded up to a whole MiB. Substrate and Kubernetes always ask for a capacity.

`controller_patch.yaml` doesn't set `--feature-volume-pool-quota` yet: the driver image that this overlay pins predates the flag, and the driver exits at startup on a flag that it doesn't know. Once the overlay pins an image that has the flag, add `--feature-volume-pool-quota=true` to the `gcp-filestore-driver` args in `controller_patch.yaml`. To turn per-volume sizing off again without rolling back the driver, for example on a project that isn't allowlisted for volume quota updates, remove the flag or set it to `false`.

With `--feature-volume-pool-quota=true`:

- A volume can be from 100 MiB to 100 GiB. Requests under 100 MiB are raised to 100 MiB unless a capacity limit below 100 MiB forbids it (in which case the driver refuses with `OutOfRange`). Requests above 100 GiB are refused with `OutOfRange`.
- Use binary units, such as `1Gi` or `500Mi`. Decimal units are rounded up to a whole MiB: `1G` gets a volume of 954 MiB, and `100M` (95.4 MiB) is raised to 100 MiB.
- A volume whose capacity differs from the VolumePool's default volume quota — including a request raised to 100 MiB on a 1024 MiB pool — takes longer to create, because the pre-warmed share that it claims is resized. It also needs your GCP Project to be allowlisted for volume quota updates: without it, creating the volume fails with the message `Volume Quota Update API is not enabled` (`FailedPrecondition`). Creating the volume fails with `ResourceExhausted` when the VolumePool has no free share, when the share can't grow to the requested capacity, or when the backend is throttling requests.
- To keep volume creation fast, ask for a VolumePool whose default volume quota matches the capacity that your volumes ask for.
- If a volume with the requested name already exists, for example when a request is retried, the driver returns it only if its quota satisfies the requested capacity; otherwise creating it fails with `AlreadyExists`, and the existing volume is left as it is.
