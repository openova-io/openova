# bp-site-tunnel

The site tunnel: one WireGuard link between the gateway node of a region and
the gateway node of its paired region on another cloud, run by the agent
`core/cmd/site-tunnel` as a DaemonSet on the control-plane nodes.

## Role in Catalyst

Control-plane plumbing, installed on every region by bootstrap-kit slot 26c
(`clusters/_template/bootstrap-kit/26c-bp-site-tunnel.yaml`) as HelmRelease
`bp-site-tunnel` in namespace `kube-system`. Never a catalog item
(`visibility: unlisted`). The slot depends on `bp-cilium` only: the link and
its routes sit on the node beside the CNI. See
[`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md) for the bootstrap kit.

A region of one provider renders **nothing**: the slot's values default to
`enabled: ${SITE_TUNNEL_ENABLED:=false}` and `tunnel: ${SITE_TUNNEL_JSON:=[]}`,
and the parent writes neither variable. In a paired region the parent writes
`SITE_TUNNEL_ENABLED=true` and `SITE_TUNNEL_JSON`, a one-element JSON list
with the tunnel of this region and its peer.

Enabled, the chart renders exactly five objects: ServiceAccount, Role,
RoleBinding, ConfigMap `site-tunnel-config` and DaemonSet `site-tunnel`. It
renders no Service of any type and no Secret.

## Configuration

| Value | Default | Why |
|---|---|---|
| `enabled` | `false` | Off for one provider; the slot sets it from `SITE_TUNNEL_ENABLED`. |
| `tunnel` | `[]` | Zero or one tunnel object in the ONE shape with named fields that the parent writes and the agent reads: `nodeAddress`, `tunnelAddress` (/32), `listenPort`, `mtu`, `routeMTU`, `peers[]`, each peer with `name`, `publicKey`, `endpoint`, `nodeCIDR`, `podCIDR`, `tunnelAddress`, `gatewayAddress`, `keepalive`; two fail the render. The slot sets it from `SITE_TUNNEL_JSON`. The chart passes it into the agent's configuration file unchanged and translates nothing; a missing field fails the render by its name. The golden fixture of the shape is `products/catalyst/bootstrap/api/internal/sitetunnel/testdata/two-region-pair.json`. The chart sets no MTU of the mesh; Cilium takes `CILIUM_MTU` from the parent. The port the agent probes on the peer's gateway is the agent's flag `-probe-port` (default 6443). |
| `image.repository`, `image.digest` | `ghcr.io/openova-io/openova/site-tunnel`, pinned in `chart/values.yaml` | The DaemonSet runs `repository@digest`, never a tag. The build of the agent (`.github/workflows/build-site-tunnel.yaml`, step "Record the image digest") writes `image.digest` in this values file on `release/pending` after it pushed and signed the image for main, the way `services-build.yaml` writes the digests of `platform/mimir/chart/values.yaml`; the next cut of a release candidate applies it to main. A digest that is not `sha256:<64 hex>` fails the enabled render. |
| `imagePullSecrets` | `[{name: ghcr-pull}]` | The pull Secret of the image, which `bp-reflector` copies into every namespace; a node may hold no login for the registry. |
| `keyDir` | `/var/lib/site-tunnel` | Node folder of the private key (`private.key`, mode 0600, written by the agent). |
| `statusName` | `site-tunnel-status` | The one ConfigMap the agent writes (public key, listen port, ready, peers); the Role grants nothing else. |
| `linkName` | `wg-site` | Name of the WireGuard link on the node. |
| `readiness.periodSeconds` | `10` | The kubelet runs `site-tunnel probe` every 10 s. |
| `readiness.timeoutSeconds` | `10` | Above the probe's dial timeout of 5 s per peer (a pair has one), with room for the status read and write. |
| `readiness.failureThreshold` | `3` | One slow or failed run does not make the pod not ready; three in a row (about 30 s) do. |

## Privileges

| Setting | Why |
|---|---|
| `hostNetwork: true` | The link, its routes and the UDP socket belong to the node, not to a Pod network. |
| `capabilities.add: [NET_ADMIN]`, `drop: [ALL]` | The only capability. It lets the agent create the WireGuard link, set its address, peers and MTU, and add the routes to the peer's node and Pod ranges. |
| no `privileged`, `allowPrivilegeEscalation: false` | The node already forwards IPv4, because k3s requires `net.ipv4.ip_forward=1`. The agent only reads that setting, and `/proc/sys` stays read-only. |
| `readOnlyRootFilesystem: true` | The image is never written. It has no USER, so the agent runs as root, which owns the key folder on the node. |
| hostPath `/var/lib/site-tunnel` (`DirectoryOrCreate`) | The private key stays on the node across restarts; no Secret holds it. |

## Operations

- The render test is `chart/tests/site-tunnel-render.sh`: default values
  render zero objects, enabled renders the five objects one by one, no
  Service, no port, and the readiness probe exactly. It uses the golden
  fixture file as the tunnel's value and shows the agent's file equals it
  field for field, and that each of the 14 required fields, when missing,
  fails the render by its name.
- `chart/ci/nodeport-render-values.yaml` switches the chart on for
  `scripts/check-no-nodeports.sh`, since the default render is empty.
- Readiness: the kubelet runs `/site-tunnel probe` with the agent's own flags
  (an exec probe, no listener, no port). Exit 0: the tunnel answers, or this
  node is not the gateway; 1: it does not (the reason is in the status); 2:
  the probe could not measure. The probe writes the status ConfigMap when it
  changed, so the pod's readiness and the status come from the same runs; the
  agent itself never polls, it only tries a failed reconcile again (after 1 s,
  doubled up to 1 min). There is no liveness probe: a peer that is down
  must not restart the agent.
- The agent writes its public key, listen port, readiness and peers to
  ConfigMap `kube-system/site-tunnel-status`.
- The private key lives only on the node. When the file is absent the agent
  generates a new key and writes the new public key to the status
  ConfigMap; the peer's tunnel object must then carry it.
- No backup: the only state is the key on the node and the status
  ConfigMap the agent rewrites.
