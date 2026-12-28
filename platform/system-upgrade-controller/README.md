# bp-system-upgrade-controller

Kubernetes upgrades: the Rancher system-upgrade-controller moves k3s on every
node of a cluster to the version the Sovereign chose, the control-plane nodes
first, one node at a time, and only inside the upgrade window.

## Role in Catalyst

Control-plane plumbing on every cluster of every region, never a catalog item.
Bootstrap-kit slot 04a installs it into `kube-system`; see
[`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md). Node reboots belong to
[`bp-kured`](../kured/README.md); reboots and upgrades take turns by time (see
the window below). The measurements behind the choice are in
[`docs/ledger/plan/spikes/INF-030.md`](../../docs/ledger/plan/spikes/INF-030.md).

## What it ships and how to configure it

- The controller v0.21.0 (Deployment `system-upgrade-controller`, one replica,
  with its ServiceAccount `system-upgrade` and RBAC) and the upstream CRD
  `plans.upgrade.cattle.io` under `crds/`. Every image comes through the Harbor
  proxy (`image.*`).
- Two Plans, rendered only when `k3s.version` is set and a node runs another
  version or a Plan already exists (the chart reads the nodes and the Plans
  when it is applied; `helm template` renders them):
  - `k3s-server`: the control-plane nodes, one at a time, cordoned.
  - `k3s-agent`: every other node, `k3s.agentConcurrency` at a time, drained
    (`k3s.drain`), and only after the control plane is at the version (its
    `prepare` step waits for `k3s-server`).
  The chart refuses a version that is not a k3s release (`v1.31.4+k3s1`), a
  concurrency below one and a window without a day.
- The Plan `etcd-snapshot-key` (`etcdSnapshotKey.enabled`, off by default), for
  a Sovereign whose object storage signs with a credential of the cloud
  (ADR-0060, decision 3). When sovereign-ops publishes another version of that
  key pair, `sovereign-ops etcd-snapshot-key` runs on every control-plane node,
  one after the other: it reads the pair from the region's OpenBao, rewrites
  `/etc/rancher/k3s/config.yaml.d/etcd-s3.yaml`, takes one snapshot, and finds
  that snapshot in the bucket by its name. If it does not arrive, the old file
  is back and the Plan stands at that node; its Job tries again for six hours,
  and after that when another version is published or the Plan itself changes.
  It restarts neither k3s nor the
  node: `k3s etcd-snapshot` reads the file at each call, and a systemd timer on
  the node (`etcd-snapshot-key.timer`, half an hour after the schedule of k3s)
  uploads a snapshot with the new pair for as long as the running k3s still
  holds the old one.
  Two annotations of the Node tell the state. `catalyst.openova.io/etcd-snapshot-key`
  is the fingerprint of the pair in the file, proved by an upload, or `changing`
  while no pair is proved; `catalyst.openova.io/etcd-snapshot-key-loaded` is the
  fingerprint of the pair the running k3s was started with.
  The provider pack's values document
  (`clusters/_template/providers/<pack>/values/provider-values-bp-system-upgrade-controller.yaml`)
  switches it on.
- The version is a setting of the sovereign-admin. Kit slot 04a reads it from
  the key `K3S_VERSION` of the ConfigMap `flux-system/sovereign-variables`;
  `PUT /api/v1/sovereign/kubernetes/version` writes that key for every region
  in one commit, after checking the version is the nodes' own minor or the
  next one, on every node of every region. With no `K3S_VERSION`, or with
  every node already at it (a new Sovereign at its install pin), no Plan
  exists and nothing is drained.
  `K3S_UPGRADE_CONCURRENCY` sets the agent concurrency (default 1).
- The upgrade window: 23:00 to 00:30 on all seven days, in the Sovereign's own
  time zone (`SOVEREIGN_TIME_ZONE`, UTC when absent). It ends before kured's
  default reboot span (01:00 to 05:00) starts, which the acceptance check
  INF-G01 asserts. A window must name days: the controller never opens a
  window whose day list is empty.
- Why `kube-system`: the upgrade Jobs the controller writes carry no resource
  requests and a Plan cannot give them any, so the admission rule
  `resourceRequests` would refuse them in a namespace it covers.

## Operational notes

- No data, no backup. Each cluster runs its own controller and its own Plans.
- The first time a Plan is applied, each of its nodes runs one upgrade Job in
  the next window, even a node already at the version: an agent node is
  drained once for it. That is why no Plan is rendered while every node runs
  the version: the first Plans come with the first version change, and stay.
  The chart reads the cluster only when Flux installs or upgrades it, that
  is when a value changes.
- An upgrade Job Pod is privileged and mounts the host's root; kured does not
  reboot a node while one runs on it.
- `bash platform/system-upgrade-controller/chart/tests/render.sh
  platform/system-upgrade-controller/chart` checks the chart with no cluster.
