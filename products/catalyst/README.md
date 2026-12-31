# OpenOva Catalyst (composite Blueprint)

The umbrella Blueprint `bp-catalyst-platform` — composes the Catalyst control plane.

**Status:** Deployed. **Updated:** 2026-04-28.

This product directory contains:

- `chart/` — the Helm chart that deploys Catalyst-Zero on a Kubernetes cluster (and every franchised Sovereign).
- `chart/templates/{ui,api}-deployment.yaml` + service + ingress — the catalyst-ui (React SPA wizard scaffold) and catalyst-api (Go bootstrap API) workloads.
- `chart/templates/org-services/` — 11 manifests for the legacy Organization backend services + the consolidated `console`, `admin`, `marketplace` UI workloads (sourced from `core/{console,admin,marketplace}/`).
- `chart/templates/marketplace-api/` — manifests for the Go marketplace-api backend (sourced from `core/marketplace-api/`).
- `bootstrap/{ui,api}/` — the source code for catalyst-ui and catalyst-api (deployed via the catalyst-build CI workflow).

For the unified architecture and the wizard's target shape, see [`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md) and the provisioning runbook in [`docs/RUNBOOKS.md`](../../docs/RUNBOOKS.md). (The legacy `docs/PROVISIONING-PLAN.md` and `docs/SOVEREIGN-PROVISIONING.md` were consolidated into these under the lean-docs strategy.)

---

## How Catalyst-Zero is deployed today

A Flux Kustomization on the Catalyst-Zero cluster (substrate re-derived live from the deployments API — the 2026-05 "Contabo k3s" claim is superseded, per [`docs/STATUS.md`](../../docs/STATUS.md)) reconciles `products/catalyst/chart/templates/` from this public repo. CI workflows (`.github/workflows/{catalyst,console,admin,marketplace,marketplace-api}-build.yaml`) build and push images on every push to `main`, then the deploy step pins the image SHA into the corresponding manifest in this directory and commits back. Flux picks up the commit and rolls the deployment.

Image registry: `ghcr.io/openova-io/openova/{catalyst-ui,catalyst-api,console,admin,marketplace,marketplace-api}:<sha>`.

## Before the first upgrade that carries SOV-662

Since SOV-662 the chart renders the Secret `catalyst-gitea-token` (the platform's Git token) without reflection annotations. On an installation from before it, the live Secret still has them, and they name its own namespace. The upgrade deletes this hook Secret and makes it again, and the reflector then deletes the new one. Run this once on each region's cluster, right before the upgrade (an upgrade from an older chart in between makes the Secret again with the old annotations):

```bash
kubectl -n catalyst-system annotate secret catalyst-gitea-token --overwrite reflector.v1.k8s.emberstack.com/reflects=catalyst-system/catalyst-gitea-token
```

The Secret then counts as a copy, and the reflector deletes nothing when it goes. The upgrade makes it again without any reflection annotation, so nothing remains to be cleaned up.

**Do not take the four `reflection-*` annotations off by hand.** The reflector answers that with the deletion of the live Secret. Both are shown by test L4 of `platform/reflector/chart/tests/copier-live`.

What one sees if the command was not run: after the upgrade `kubectl -n catalyst-system get secret catalyst-gitea-token` answers `NotFound`. A Pod that starts then has no Git token, because its reference to the Secret is optional: the Blueprint pages of the console answer 503 "Gitea client unconfigured", and the controllers cannot write to Git. The next upgrade of the chart makes the Secret and mints a new token; restart the Pods that started without it.

## Migration status (per `docs/ARCHITECTURE.md`)

| Component | Source location | Image | Status |
|---|---|---|---|
| catalyst-ui | `products/catalyst/bootstrap/ui/` | `ghcr.io/openova-io/openova/catalyst-ui` | ✅ public repo |
| catalyst-api | `products/catalyst/bootstrap/api/` | `ghcr.io/openova-io/openova/catalyst-api` | ✅ public repo |
| console | `core/console/` | `ghcr.io/openova-io/openova/console` | ✅ public repo (Phase 1) |
| admin | `core/admin/` | `ghcr.io/openova-io/openova/admin` | ✅ public repo (Phase 1) |
| marketplace | `core/marketplace/` | `ghcr.io/openova-io/openova/marketplace` | ✅ public repo (Phase 1) |
| marketplace-api | `core/marketplace-api/` | `ghcr.io/openova-io/openova/marketplace-api` | ✅ public repo (Phase 1) |
| sme-{auth,billing,catalog,domain,gateway,notification,provisioning,tenant} | (still in openova-private/services/) | `ghcr.io/openova-io/openova-private/sme-*` | ⏳ follow-up phase — source not yet moved |

