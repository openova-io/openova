# bp-cluster-autoscaler-hcloud

Catalyst Blueprint umbrella chart for the Kubernetes
[cluster-autoscaler](https://github.com/kubernetes/autoscaler) configured
with the Hetzner Cloud cloud-provider. Adds and removes Hetzner workers
in response to `FailedScheduling` events on a Sovereign's k3s cluster.

> **Status (2026-08-26): LEGACY / Hetzner-only.** The current OpenOva substrate is
> **Huawei kom4dc** (regions me-east-215-a / me-east-215-b), which has no Hetzner
> Cloud provider — so this hcloud-bound autoscaler applies **only to legacy Hetzner
> Sovereigns** and is inert on Huawei Sovereigns. kom4dc worker right-sizing is
> handled outside this chart.

## Why

Per issue #767, a freshly-provisioned Sovereign reaches `FailedScheduling`
the moment the bootstrap-kit's RAM aggregate exceeds the static worker
pool the sovereign-admin picked in the wizard. Live evidence (otech92): two
`cpx32` workers couldn't fit the `external-secrets-webhook` Pod because
the bootstrap-kit consumed the full 16 GB. The fix is two-pronged:

1. **Pre-launch**: the wizard's StepReview surfaces an *estimated*
   footprint so the sovereign-admin picks a worker pool that fits.
2. **Runtime**: this blueprint adds `cluster-autoscaler` so the
   Sovereign scales workers up/down on demand, bounded by the
   `min`/`max` the sovereign-admin chose at launch.

## How it wires

- **Helm subchart**: upstream
  [`kubernetes/autoscaler/cluster-autoscaler`](https://github.com/kubernetes/autoscaler/tree/master/charts/cluster-autoscaler)
  vendor-neutral, multi-cloud cluster-autoscaler. The Hetzner cloud
  provider ships in the same upstream container image.
- **Hetzner token**: the variable `HCLOUD_TOKEN` comes from Secret
  `cluster-autoscaler/cloud-credential` (key `token`), which the chart's
  ExternalSecret writes from the namespace's store, path
  `openova/apps/cluster-autoscaler/cloud-credential/e1`, written at
  hand-over (SEC-247). Until the path holds a value the pod waits with
  `CreateContainerConfigError` naming the Secret; the chart never renders
  the token itself.
- **Node bootstrap (issue #921)**: cluster-autoscaler 1.32.x's
  Hetzner provider requires either `HCLOUD_CLUSTER_CONFIG` (per-pool
  JSON, base64) or `HCLOUD_CLOUD_INIT` (cloud-init.yaml, base64) — it
  FATALs at startup without one. This chart wires both via
  `extraEnvSecrets` against the rendered `cluster-autoscaler/hetzner-
  node-config` Secret. Since SOV-153 the chart renders the worker
  cloud-init itself (`templates/_worker-cloudinit.tpl`) from
  `clusterAutoscalerHcloud.workerCloudInit` (slot 50 substitutes it from
  the region's variables document) and the join token of
  `catalyst-infra/k3s-join` — the same bytes the Phase-0 workers booted
  with. The render fails when that Secret or its key is absent. A
  Sovereign installed before SOV-153 keeps its stored
  `cloud-credentials.hcloud-cloud-init` (valuesFrom), which wins.
- **Node group**: a single canonical pool keyed off the Sovereign's
  worker SKU + region + cloud-init template. The pool's `min` is the
  sovereign-admin's chosen worker count; `max` defaults to 10 (overridable
  per-Sovereign).
- **Scale-down**: 10 minutes idle (cost-saving default).

## What this blueprint does NOT do

- **It does not pre-create extra nodes.** Phase 0 (`tofu apply`) only
  provisions the `min` worker count; cluster-autoscaler creates
  additional workers on-demand against the same Hetzner project.
- **It does not provision the OpenTofu node-pool template.** That
  restructuring is tracked separately (see follow-up issue) — the
  MVP shipped in this PR pins the node-group config in chart values
  and assumes the existing single-pool topology.
- **It does not autoscale workloads.** `KEDA` (event-driven workload
  autoscaling) and the kubernetes-builtin `HPA` (horizontal pod
  autoscaler) are layered on top; cluster-autoscaler handles the
  *node* dimension only.

## Upstream pinning

| Knob | Value | Notes |
|------|-------|-------|
| Chart | `cluster-autoscaler` (kubernetes/autoscaler) | `9.46.6` — current stable on 2026-05-04 |
| App | `cluster-autoscaler` | `1.32.0` (matches k3s 1.31.x — within +/-1 minor of the Sovereign apiserver) |
| Cloud provider | `hetzner` | Built into upstream image |

Per `docs/PRINCIPLES.md` #4 (never hardcode), every value is
runtime-configurable; cluster overlays in `clusters/<sovereign>/` MAY
override any of them without rebuilding the OCI artifact.
