# nfs-services start script test

`run.sh` tests [`deploy/kubernetes/nfs_services_start.sh`](../../deploy/kubernetes/nfs_services_start.sh)
in Docker, under the same conditions as the `nfs-services` container of the node
DaemonSet:

- **hostNetwork:** the script container joins the network namespace of a "host"
  container. The two containers have separate `/run` directories and PID
  namespaces, like a node and a hostNetwork pod.
- **Default container capabilities** (no `CAP_SYS_PTRACE`), plus `no-new-privileges`,
  which is stricter than the manifest.
- **`rpc-run-dir`:** a temporary directory is bind-mounted at `/run/rpcbind`.

The script under test is bind-mounted over `/nfs_services_start.sh`, so the image
only provides the `rpcbind` and `nfs-common` packages. The default image is a
released one. To also test Dockerfile or package changes, build the image from the
working tree and pass it with `NFS_SERVICES_TEST_IMAGE` (make) or `IMAGE` (script).
Requires docker and bash 4.4 or later.

```sh
make test-nfs-services
# or a single scenario, with a specific image:
IMAGE=registry.k8s.io/cloud-provider-gcp/gcp-filestore-csi-driver:v1.14.5 \
  test/nfs-services/run.sh host_rpcbind
```

| Scenario | Node state | Expected |
|---|---|---|
| `own_rpcbind` | No host rpcbind | The script starts rpcbind and rpc.statd. SIGTERM exits 0 and rpcbind writes its warm-start files without an rpc.statd entry (statd stops first); the next start loads them |
| `legacy_host_rpcbind_dir` | Older manifest: the host's own `/run/rpcbind` is mounted at `/run/rpcbind` | The script runs rpcbind without warm-start state, writes no state files into the host directory, and leaves its owner and mode unchanged |
| `host_rpcbind` | Host rpcbind owns port 111, no statd | The script starts rpc.statd on the host rpcbind and leaves `rpc-run-dir` alone |
| `host_rpcbind_ipv6_off` | Same, IPv6 disabled on lo | Same |
| `host_rpcbind_ipv4_only` | Same, host rpcbind on IPv4 only | Same |
| `host_statd` | Host rpcbind and rpc.statd | The script reuses the host statd and doesn't unregister it on SIGTERM |
| `host_statd_lost` | Host statd stops, the container restarts | The script starts its own rpc.statd |
| `host_statd_after` | A host rpc.statd starts after the container's | The host rpc.statd fails to start (known limitation), and the container's rpc.statd keeps running and stays registered |
