# GCP Filestore CSI Driver — VolumePool Overlay

This Kustomize overlay deploys the GCP Filestore CSI Driver configured for Filestore VolumePool provisioning on GKE with Workload Identity.

## Deploying

```bash
kubectl apply -k deploy/kubernetes/overlays/volumepool
```

## Controller Feature Flags

`controller_patch.yaml` configures or supports the following VolumePool flags on `gcp-filestore-driver`:

- **`--feature-volume-pools=true`** — Enables Filestore VolumePool volume provisioning.
- **`--feature-volume-pool-quota=true`** — Creates VolumePool volumes with the requested PVC capacity (100 MiB to 100 GiB, rounded up to a whole MiB) instead of the pool's default volume quota. Remove or set to `false` for projects that are not allowlisted for volume quota updates.
- **`--feature-volume-pool-regional-endpoint`** (opt-in, default `false`) — When set to `true` and the controller uses the default production Filestore endpoint (`https://file.googleapis.com`, whether defaulted or passed via `--primary-filestore-service-endpoint=https://file.googleapis.com`), VolumePool API requests are routed directly to the Filestore regional endpoint for the VolumePool's region (`https://file.<region>.rep.googleapis.com`). Non-production endpoints (staging/test) and custom `--primary-filestore-service-endpoint` overrides are left unchanged (a startup warning is logged if the flag is enabled with a non-production or custom base endpoint).

### Enabling Regional Endpoints (Opt-In)

`controller_patch.yaml` intentionally leaves `--feature-volume-pool-regional-endpoint` disabled (`false`) because `file.<region>.rep.googleapis.com` is not a drop-in replacement across all GKE VPC topologies. Before opting in by adding `--feature-volume-pool-regional-endpoint=true` to the `gcp-filestore-driver` args in `controller_patch.yaml` (requires a driver image that includes this flag; older images exit at startup on an unknown flag), verify your cluster networking meets these prerequisites:

- **Regional endpoint availability & rollback**: Verify that Filestore regional endpoints (`file.<region>.rep.googleapis.com`) are available in every VolumePool region used by the cluster. The flag applies cluster-wide to all regional VolumePool requests with no fallback to `file.googleapis.com`. To roll back, remove `--feature-volume-pool-regional-endpoint` from `controller_patch.yaml` before downgrading to an older driver image that does not recognize the flag.
- **Private GKE nodes (Private Google Access only)**: Private Google Access (PGA) does not support `*.rep.googleapis.com`. Because the controller runs on worker nodes in this overlay, private nodes without external IPs require either Cloud NAT or a Private Service Connect (PSC) regional endpoint and private Cloud DNS record for `file.<region>.rep.googleapis.com`.
- **Wildcard `*.googleapis.com` private DNS zones**: If your VPC maps `*.googleapis.com` to `private.googleapis.com`, `restricted.googleapis.com`, or a global PSC endpoint (`all-apis` / `vpc-sc`), `file.<region>.rep.googleapis.com` resolves to those global VIPs and fails TLS verification unless overridden with a more specific private DNS zone or record for `file.<region>.rep.googleapis.com`.
- **Cloud NAT egress & VPC Service Controls**: On private nodes with Public Cloud NAT and default DNS, `file.googleapis.com` stays on PGA while `file.<region>.rep.googleapis.com` egresses via Cloud NAT unless a PSC regional endpoint is configured. Networks with PGA-only egress firewalls or VPC Service Controls perimeters must configure a PSC regional endpoint and private DNS record for `file.<region>.rep.googleapis.com`.
- **Cross-region VolumePools over PSC**: A PSC regional endpoint requires a subnet in the VolumePool's region and is reachable only from that region by default. Accessing a VolumePool in another region over PSC requires a subnet in the VolumePool's region for the PSC endpoint, creating the regional PSC endpoint with Global Access (`--enable-global-access`, which is immutable after creation — an existing endpoint without it must be recreated), and configuring the matching private DNS record.
