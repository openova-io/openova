# self-sovereign-cutover chart: design notes of the templates

Everything the chart packages is stored in every Helm release Secret, whose data
Kubernetes caps at 1048576 bytes (scripts/check-helm-release-payload-size.py,
#6004), and the lines of `templates/` may only shrink
(scripts/check-lifecycle-ratchets.sh). A long header comment of a template is paid
for in both. The notes below were those header comments, moved here word for word;
each template keeps one comment line that names its section. `.helmignore` keeps
this file out of the package, as it does README.md and tests/.

## templates/05-upstream-flip-job.yaml

Two choices of the step (SOV-240) that its header states without the reason:

- source-controller is restarted by the step itself, through a pod-template
  annotation that carries the hash of the chain, and the step waits for the new
  pod Ready before it commits. The reloader (slot 28) is not used: its own chart
  is pulled by source-controller, it acts on a change of a Secret but not on its
  creation (reloadOnCreate is false in reloader 2.2.11 and the platform's values
  leave it so), and the step must know the new pod trusts the chain before any
  source moves. The hash makes a repeat run restart nothing.
- The chain is written also when the registry's certificate is publicly
  trusted. An added anchor changes no chain the system roots already verify,
  and the certificate renewed next may come from a staging issuer.

## templates/11-mirror-resync-cronjob.yaml

```text
Post-cutover continuous mirror re-sync (TBD-A37, issue #1899).

Why this exists
───────────────
Step 01 (gitea-mirror) runs EXACTLY ONCE at cutover time. It does a
bare-clone of the upstream openova-io/openova GitHub repo and a single
force-push to local Gitea. The local repo is then a STANDALONE,
non-mirror repo (PR #1029 — pull-mirror semantics block Step-06's
HelmRepository URL rewrite push, so the cutover migrated off Gitea's
built-in pull-mirror feature).

But standalone means: after cutover, the local repo never re-fetches
upstream. Any chart bump or controller-image bump that lands on
upstream main AFTER cutover never reaches the Sovereign. Live failure
on t31 2026-05-19 (A145 verifier): sandbox-controller still at image
:8017700 from 2026-05-16 even though PR #1862 had merged 2 days
earlier — the upstream values.yaml bump never crossed the mirror seam.

This CronJob closes that loop by re-running the same idempotent bare-
clone + force-push every 5 minutes. The script is INTENTIONALLY
identical to 01-gitea-mirror-job.yaml in semantics (defensive HTTP
probe → API auth → git clone --bare → git push --mirror --force) so
operators can reason about both as one mechanism.

Design notes
────────────
- Interval defaults to 5 minutes ("*\/5 * * * *"). Short enough that
  chart-bump → upstream-merge → Sovereign-reconcile stays under ~10
  minutes end-to-end (5 min for this CronJob to fire + ~5 min for the
  bp-* HelmRepository's `interval: 15m` Flux refresh — see notes in
  10-gitea.yaml). Long enough that GitHub anonymous-clone rate limits
  aren't a concern even with hundreds of Sovereigns (300 req/hr per
  IP for anonymous clone; one Sovereign clones once per 5 min = 12
  clones/hr).

- IDEMPOTENT-FIRST. The CronJob is created at chart-install time
  (before Step-01 runs). On every fire pre-cutover, the script
  detects the local repo is missing or empty and exits 0 (no-op).
  This avoids fighting with the in-flight Step-01.

- Force-push is SAFE in this architecture: the local Gitea
  openova/openova repo is the SAME content as upstream openova-io/
  openova by construction (Step 06 patches HelmRepository URLs but
  not the repo contents). Any local divergence is a bug we WANT to
  overwrite.

- Suspend knob (`.Values.mirrorResync.suspended`) ships at default
  `false` for canonical fresh-prov behaviour; an operator running a
  sandboxed soak Sovereign that intentionally stays N days behind
  upstream can suspend this CronJob via per-Sovereign overlay.

- G75 #2622 (2026-05-31): MASTER SEVERANCE GATE
  (`.Values.mirrorResync.enabled`) ships at default `true`. Cutover
  Step 01 flips it to `false` via HR patch on bp-self-sovereign-
  cutover, then DELETEs the live CronJob. The combination of (a)
  IaC flag false + (b) live delete means Flux won't recreate the
  resource on the next reconcile. This is the architectural
  severance of the GIT-source upstream tether per ADR-0002
  §Pillar 5 (one of the 8 tethers cutover is contractually
  required to sever). Previously cutover Step 06 (HelmRepository
  URL pivot) + Step 07 (Phase 2.5 sed) pushed changes that
  SURVIVED ~5min and then got CLOBBERED by this CronJob's next
  `git push --mirror --force` — verified live hw86
  afc8800bc03751c6 2026-05-31. Suspend is NOT equivalent
  (Principle 14): a suspended cronjob is a future drift trap;
  severance must be irreversible at the IaC layer.

- Image: same `images.git` as Step-01 (alpine/git). MUST use the
  cutoverPhase: "pre" image because pre-cutover the local Harbor
  proxy-cache isn't routable yet and the CronJob is created
  alongside Step-01.

- TTL on completed Pods: 1 hour. Operators get a small audit window
  to read logs but completed Pods don't pile up.

- SA: re-uses the cutover runner SA (`bp-self-sovereign-cutover-
  runner`). Doesn't require any new RBAC — the CronJob only talks to
  GitHub (anonymous) + local Gitea HTTP (BasicAuth from mounted
  Secret). It needs ZERO Kubernetes API verbs at runtime.

Acceptance contract (issue #1899)
─────────────────────────────────
On a fresh prov post-cutover:
  - kubectl get cronjob -n catalyst gitea-mirror-resync → Active
  - Wait 5 min, kubectl get jobs -n catalyst -l app.kubernetes.io/
    component=mirror-resync → at least one Job with Succeeded=True
  - kubectl logs <pod> → "pushed all refs successfully"
  - Re-push a values.yaml bump to upstream openova-io/openova:main,
    wait 10 min, observe sandbox-controller Deployment image SHA
    matches the new upstream tag.

Image phase: pre — uses upstream-public image like Step-01.
```

## templates/09-gitea-token-mint-job.yaml

```text
Step 09 — gitea-token-mint.

Why this step exists (TBD-C18, journey step 16 unblock)
───────────────────────────────────────────────────────
The catalyst-platform chart's
templates/org-services/provisioning-github-token.yaml mirrors the Gitea
admin Secret's `password` byte into Secret `org-services/provisioning-github-token`
under key `GITHUB_TOKEN`. The Organization provisioning service then sends

    Authorization: token <X>

against the local Gitea API. Gitea resolves the Bearer/token credential
as an API access token (sha1 lookup against `users` table) — the admin
PASSWORD is NOT an access token, so the lookup fails and Gitea returns

    HTTP/1.1 401 Unauthorized
    {"message":"user does not exist [uid: 0, name: ]"}

End result on t22: voucher checkout returns 200, customer is redirected
to /jobs, the provisioning service tries to materialise the tenant repo
in Gitea, every API call 401s, NO Organization CR is ever created and
the customer's screen sits indefinitely.

Verified on t22 (2026-05-18):
  - Secret org-services/provisioning-github-token.GITHUB_TOKEN == gitea/gitea-admin-secret.password
  - curl -H "Authorization: token <pwd>" → 401 user does not exist
  - curl -u gitea_admin:<pwd> → 200 OK (BasicAuth works, token does not)

Fix (Approach A — mint admin API token at cutover)
──────────────────────────────────────────────────
This step runs at cutover (the same lifecycle moment that runs step 01
gitea-mirror) and:

  1. Uses Gitea admin BasicAuth to POST /api/v1/users/{user}/tokens with
     scope `all`, creating a new API token bound to the gitea_admin user.
  2. Reads the returned `.sha1` (Gitea returns the raw token bytes
     exactly once on creation — there is no way to retrieve them later).
  3. Patches Secret `org-services/provisioning-github-token`'s `.data.GITHUB_TOKEN`
     to the new token (base64-encoded), overwriting the admin password
     placeholder the chart's `provisioning-github-token.yaml` template
     wrote.
  4. Validates by calling GET /api/v1/user with `Authorization: token <new>`
     and asserting HTTP 200 + non-empty `login` field.

Idempotency: Gitea rejects POST /tokens with a name that already exists
(HTTP 422 "name has already been used"). On re-run we delete the
catalyst-platform-bootstrap token first (DELETE /api/v1/users/{user}/tokens/{name})
and then re-mint. This keeps the Secret in sync with whatever Gitea
holds even if the operator manually rotated state between runs.

Image phase: pre — runs alongside step 01 against in-cluster Gitea via
the cluster-local Service URL (no public DNS dependency). Image is
alpine/k8s because we need both kubectl (to PATCH the Secret) AND
wget/sh (to call Gitea's REST API).

Order rationale: 9 (after step 08 egress-block-test) — the token mint
does NOT need to land before any of the existing cutover steps (none of
steps 02-08 read the provisioning-github-token Secret; they touch
Harbor, Flux, kubectl, CiliumNetworkPolicy). The Organization provisioning
service first consumes the token at TENANT CHECKOUT TIME, which always
postdates cutover by minutes-to-hours. Sliding into slot 9 (vs 1b) lets
us ship without renumbering the existing 01..08 chain (which would
invalidate every operator's historical cutover-status ConfigMap audit
trail).

Per docs/INVIOLABLE-PRINCIPLES.md #4 (never hardcode): every Gitea
coordinate flows through .Values.gitea.*; per #10 (no plaintext
credentials in this template): the admin password is read from the
existing gitea-admin-secret at Pod runtime, never embedded.
```

## templates/03c-catalog-chart-set.yaml

```text
#5443 (Refs #3627 #5237 #5442) — the CATALOG CHART-SET extractor.

WHY THIS EXISTS. Step-06 pivots the marketplace's chart resolver — the
`openova-catalog` HelmRepository every per-Org Application HelmRelease
resolves through — from oci://ghcr.io/openova-io to the local Harbor. Step-03
harbor-prewarm stocks that Harbor from TWO enumerations, and BOTH derive from
what is INSTALLED:

  • Phase A2      — chart:version off every live HelmRelease in the pivot set.
  • Phase A2-pins — the frozen bootstrap-kit pins in the local Gitea mirror.

The marketplace does not offer what is installed; it offers what the CATALOG
lists. Those two sets differ by definition and the catalog set is strictly
larger. Measured on hw290 2026-07-27: of 29 `visibility: listed` catalog
entries, 14 resolved 200 against the pivoted registry and 15 returned 404 —
and Harbor's `openova-io` project carries `registry_id: None`, i.e. it is a
HOSTED project, not a proxy-cache, so the 404 is final. A cut-over Sovereign
therefore advertised 29 installable Blueprints and could install 14. The 14
that worked were exactly the ones that double as platform components with a
bootstrap-kit HelmRelease — i.e. the ones the two installed-derived
enumerations already happened to cover.

WHAT THE AUTHORITATIVE SET IS. The install path resolves a Blueprint to an OCI
coordinate through exactly two fields of the LIVE Blueprint CR:

    chart   = spec.manifests.chart            (application_controller.go
                                               blueprintChart(), L3496-3504)
    version = spec.version                    (surfaced as the catalog item's
                                               version by parseBlueprintCRToCatalog
                                               L277-279, carried into
                                               Application.spec.blueprintRef.version,
                                               then HR ChartVersion L1087/L1338)

`spec.source.version` is NOT read by any controller — it is a declarative
mirror of the same pin that CAN drift from `spec.version` (the console's
catalog IaC editor writes whole-CR edits: catalog_iac_edit.go, exercised by
TestCatalogIaCEdit_RoundTrip_VersionPersistsInFluxLeg_BareName, which bumps
alloy 1.0.2 -> 1.0.3 through the UI). So the LIVE CRs — not the chart-shipped
catalog-seed — are the truth: an operator-curated or console-edited Blueprint
is in the marketplace and must be in local Harbor, and the seed cannot know
about it. `spec.source.version` is still unioned into the MIRROR set (cheap,
strict superset, covers a stale-spec.version/fresh-source.version drift) but
never into the HARD set, because nothing installs from it.

WHY A SHARED LIBRARY. Same single-source discipline as the #4975 offline-mirror
resolver (03a) and the #5237 bootstrap-kit pin extractor (03b): step-03 uses
`catalog_chart_set` to build the mirror set AND `catalog_guard_missing` to
assert the result, so the set that is mirrored and the set that is judged can
never fork. `chart_declared_images` closes #5442 and #5443's layer-down leg: prewarm's
image enumeration walks the LIVE cluster's Pods, which by construction cannot
know the images of a chart nobody has installed — so the images for a catalog
chart must come from the CHART. `helm template` is a faithful (not heuristic)
enumerator here because .github/workflows/blueprint-release.yaml gates EVERY
published bp-* chart on a default-values `helm template` render of the packaged
tgz, with a <5-line empty-render block — a chart that cannot render at defaults
cannot be published, so it cannot be in the catalog.

Every function is PURE (file in, stdout out, no cluster/registry calls) so
tests/catalog-chart-set.sh exercises all three against fixtures at PR time.

NOT a cutover-step ConfigMap: no bp.openova.io/cutover-order label, so it does
not count toward the 11-step contract (tests/cutover-contract.sh Case 2/4).
```

## templates/00-gitea-admin-secret-bridge-job.yaml

```text
RUNTIME bridge of `gitea-admin-secret` into the cutover RELEASE namespace
(#4660, Refs #4557 #3811 #3379 #3642).

WHY THIS FILE EXISTS (the durable fix for the render-time-fragile lookup)
=========================================================================
The companion 00-gitea-admin-secret-bridge.yaml Helm-`lookup`s the source
secret (`gitea/gitea-admin-secret`) at RENDER time and re-emits a copy into
this chart's release namespace (`catalyst`). But bp-self-sovereign-cutover
installs DORMANT at bootstrap-kit slot 06a, which renders BEFORE bp-gitea
(slot ~14) exists → the render-time lookup returns nil → the bridge Secret is
never emitted. Once the cutover HR reaches Ready (no drift) helm-controller
does NOT re-render, so the bridge stays absent indefinitely. The first cutover
step Job that references `gitea-admin-secret` (06-helmrepository-patches and
09-gitea-token-mint read it via a Kubernetes `secretKeyRef`, which resolves
ONLY in the Pod's OWN namespace — there is no cross-namespace secretKeyRef)
then fails `CreateContainerConfigError: secret "gitea-admin-secret" not found`
→ the cutover wedges at step-06 (live on prov 17c2e8b2, kom4dc).

THE FIX (runtime copy — event-driven, not render-time-bound)
============================================================
This Job ships with the chart and runs at install. It WAITS at RUNTIME (a
poll loop, ~30 min default budget, values-overridable) for the source secret
`gitea/gitea-admin-secret` to exist, then copies it into the release namespace
as `destSecretName`. Because the wait happens at runtime — not at template
render — a late-arriving secret is materialised regardless of when bp-gitea
converges relative to slot 06a. The render-time lookup Secret is KEPT as the
zero-cost fast path for re-installs/upgrades where gitea already exists; this
Job is the GUARANTEE of eventual materialisation.

NOT A HELM HOOK
===============
A `post-install` hook with a 30-min poll would BLOCK the cutover HR's
install/upgrade (Helm waits on hook completion), and on a fresh prov gitea is
not up at slot-06a time so the hook would burn its whole budget every install.
This is a REGULAR Job; the 06a HelmRelease sets `disableWait: true`, so the HR
reaches Ready immediately and the Job converges asynchronously in the
background (exactly like the dormant registry-pivot DaemonSet that also ships
as a regular workload in this chart).

NO cutover-step labels
======================
This Job carries `catalyst.openova.io/component: gitea-admin-secret-bridge`
(matching the lookup Secret), NEITHER the ConfigMap kind NOR the
`app.kubernetes.io/component: cutover-step` label — so catalyst-api's step
discovery (it selects step ConfigMaps by that label) and the contract test's
exact-step-count assertion (11 steps / 10 job-mode) are unaffected.

CREDENTIAL HYGIENE (docs/INVIOLABLE-PRINCIPLES.md #10)
=====================================================
The admin-password bytes are streamed kubectl→kubectl IN-POD (a `kubectl get
secret -o json` of the source piped straight into a `kubectl apply` of the
destination) and are NEVER echoed/printed. Per #4 (never hardcode): the
source/destination namespace + secret name + poll budget all flow through
.Values.giteaAdminSecretBridge.* with the observed defaults.

RBAC SCOPING (feedback_rbac_create_no_resourcenames.md)
=======================================================
A dedicated ServiceAccount with TWO Roles:
  - a same-namespace Role granting create (NO resourceNames) + get/patch
    (resourceNames-scoped to the destination secret) on Secrets, so the copy
    can land in the release namespace;
  - a Role in the SOURCE namespace (`gitea`) granting get on Secrets scoped via
    resourceNames to ONLY `gitea-admin-secret` — the Job cannot read any other
    Secret in `gitea` or anywhere else on the cluster.
`create` is in its OWN rule WITHOUT resourceNames (the apiserver authz layer
403s a create rule that carries resourceNames — the bp-openbao 6+ loop root).
```
