# GKE Substrate Integration Overlay for GCP Filestore CSI Driver

This overlay enables the **GCP Filestore CSI Driver** to integrate natively with **GKE Substrate** and **Filestore VolumePool (FiFA Fast Availability)** architecture.

---

## 🏗️ Architecture & Component Overview

| Component | Manifest File | Rationale |
| :--- | :--- | :--- |
| **GKE Workload Identity** | `serviceaccount_patch.yaml` | Annotates `gcp-filestore-csi-controller-sa` with the GCP Service Account (`iam.gke.io/gcp-service-account`), eliminating static JSON key secrets. |
| **Controller Patch** | `controller_patch.yaml` | 1. Sets `hostNetwork: false` so Workload Identity metadata server requests (`169.254.169.254`) succeed.<br>2. Deploys a privileged `envoy` mTLS proxy bridging TCP port `10000` to Unix domain socket `/csi/csi.sock`, with the image pinned by tag and digest.<br>3. Adds label `role: controller-plugin`.<br>4. Enables `--feature-volume-pools=true` and `--feature-volume-pool-quota=true`. |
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
2. Apply the Kubernetes overlay:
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

## 🔄 Certificate rotation

The Envoy sidecar serves the controller pod's `servicedns.podcert.ate.dev/identity` certificate, which kubelet issues through a `podCertificate` projected volume. The certificate lives 24 hours by default (`maxExpirationSeconds` defaults to 86400); the Substrate signer asks kubelet to fetch a new one 30 minutes before it expires, and kubelet swaps it into `/run/servicedns` in place. The client CA bundle in `/run/podidentity-ca` is updated the same way when the cluster trust bundle changes.

Envoy reloads a certificate on a `watched_directory` change only when the certificate is delivered through SDS, so `envoy_configmap.yaml` delivers both through file-based SDS (`sds_servicedns_cert.yaml` and `sds_podidentity_validation.yaml`, mounted at `/etc/envoy`). Don't move them back inline under `tls_certificates` or `validation_context`: Envoy would then read them only at startup and keep serving the old certificate after it expires, and every controller CSI call from `ate-api-server` (such as `CreateVolume` and `DeleteVolume`) would fail until the controller restarts.

Only the certificate files in the projected volumes are reloaded live. `path_config_source` has no `watched_directory` on purpose: Envoy then reloads an SDS file only when something is renamed onto that exact path, and kubelet updates a ConfigMap volume by renaming `..data`, never the `sds_*.yaml` links. Like `envoy.yaml`, an edit to `csi-envoy-config` (including the client SAN pin) therefore takes effect only after `kubectl -n gcp-filestore-csi-driver rollout restart deployment/gcp-filestore-csi-controller`.

### Upgrading an existing installation

Installations deployed before this change keep the old configuration until the overlay is re-applied: re-run `deploy.sh`, or `kubectl apply -k deploy/kubernetes/overlays/substrate/` after rendering `serviceaccount_patch.yaml` (see [Option B](#option-b-manual-deployment-via-kustomize)). The controller pod rolls because the Envoy image reference changed, and the new pod starts with the SDS configuration. Applying only the ConfigMap doesn't roll the pod and doesn't fix a running Envoy, which read its configuration at startup. Until the overlay is re-applied, restart the controller before the served certificate's `notAfter` (more often than every 23 hours) to avoid the outage.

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
   Re-running `deploy.sh` or `kubectl apply -k deploy/kubernetes/overlays/substrate/` (which needs a rendered `serviceaccount_patch.yaml`) should also restore it, because `sources` is replaced as a whole. Either way, check that the field is gone; this prints nothing:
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

NFSv4.1 volumes get no defaults. The StorageClass template and examples below set more options; they work with any driver release that supports `parameters.mount-options`, including the image that `kustomization.yaml` pins.

### Recommended options

| File | For | Options |
|---|---|---|
| `examples/kubernetes/substrate/storageclass.yaml.tmpl` (rendered by `deploy.sh` on Substrate v1.0.x) | Dedicated single-actor workspaces, where one node mounts a volume at a time | `vers=3,proto=tcp,mountproto=tcp,port=2049,mountport=2050,nolock,nconnect=8,rsize=524288,wsize=524288,actimeo=60` |
| `examples/kubernetes/substrate/storageclass-shared.yaml.tmpl` | Volumes that several actors share, or when you can't confirm that the runtime unmounts a volume on the old node first | `vers=3,proto=tcp,mountproto=tcp,port=2049,mountport=2050,nconnect=8,rsize=524288,wsize=524288` |
| `examples/kubernetes/volumepool/storageclass.yaml` | Regular Kubernetes PVCs that Pods on several nodes may mount at once (in `mountOptions`) | `vers=3,proto=tcp,mountproto=tcp,port=2049,mountport=2050,nconnect=8,rsize=524288,wsize=524288` |
| `examples/kubernetes/volumepool/storageclass-single-node.yaml` with `examples/kubernetes/volumepool/pvc-single-node.yaml` | A `ReadWriteOncePod` PVC that one Pod uses at a time (in `mountOptions`) | `vers=3,proto=tcp,mountproto=tcp,port=2049,mountport=2050,nolock,nconnect=8,rsize=524288,wsize=524288,actimeo=60` |

On Substrate v1.0.x, `deploy.sh` renders only `storageclass.yaml.tmpl`. Render and apply the shared template yourself:

```bash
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
* For actors in gVisor, `nolock` doesn't change locking: gVisor keeps application `flock` and `fcntl` locks inside each sandbox, so they never reach the node's NFS client. The single-actor template sets it so that mounting a volume when an actor wakes doesn't depend on `rpc.statd`, and so that runtimes that pass locks to the node keep them local to the one node that mounts the volume. The shared template leaves out both `nolock` and `actimeo=60`, so it uses the same options as `examples/kubernetes/volumepool/storageclass.yaml` and stays safe when several nodes mount a volume. Actors that share a volume can't coordinate through file locks: have one actor write each file, or write to a temporary file and rename it.
* Read-ahead: Filestore recommends raising the NFS read-ahead (`read_ahead_kb`) from the Linux default of 128 KB to speed up sequential reads; see [Optimize the NFS read throughput with `read_ahead_kb` parameter](https://cloud.google.com/filestore/docs/performance#read-ahead-kb) for the value and its effect on random reads. It isn't an NFS mount option, so it can't go in `mount-options` (the mount would fail), and the driver doesn't set it yet. Under Substrate the actor can't set it either, because the NFS mount is on the node.

### Existing StorageClasses

A StorageClass's `parameters` can't be changed after it is created, so an existing class keeps its options until you replace it (or delete and re-create it). For what `deploy.sh` does when the class already exists, including how `--replace-storageclass` replaces it, see [Re-running deploy.sh](#re-running-deploysh). Existing volumes keep the `mount-options` value they were created with, and new volumes get the new value. Volumes created without mount options get the driver defaults when they're next staged on a node. While the StorageClass is deleted, creating Substrate actors that use it fails, and new PVCs that use it stay `Pending` until it's re-created.
