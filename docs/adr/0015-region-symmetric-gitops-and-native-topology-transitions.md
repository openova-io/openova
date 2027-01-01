# ADR-0015 — Region-symmetric GitOps delivery, one topology contract, native topology transitions

> Status: **Accepted** (2026-11-08)
>
> Refines ADR-0001 (control plane), ADR-0004 (CNPG sync replication — kept), ADR-0009 (per-Org IaC repo — extended to per-region paths). Supersedes the imperative switchover sequencer of `products/continuum/DESIGN.md` K-Cont-2 §4.

## Context

On 2026-11-08 the founder tried to install WordPress on hw307 (two regions, A and B) and to move it between regions. Every step failed. Four audits traced the failures to structural causes, each verified live on hw307:

1. **Region B is not delivered from Git for applications.** Region A's Flux has `catalog-sovereign` and the per-Org `catalyst-tenant-<org>-*` Kustomizations; region B's Flux has only `bootstrap-kit`, `bootstrap-kit-crs`, `sovereign-tls`. The organization-controller creates the per-Org Flux objects by API call in region A only (`core/controllers/organization/internal/controller/per_org_flux.go`). Region B runs no Catalyst controller at all.
2. **Cross-region placement is improvised five ways.** Bootstrap-kit per-region `${SOVEREIGN_REGION_ROLE}` substitution (the only working path); application-controller kubeconfig fan-out whose region-B leg silently applies in A (`RemoteRegionSecrets` never populated); a `_openova_standby` value no chart reads; catalyst-api `org-tenants` writes read by A only; catalyst-api imperatively copying HelmReleases/HTTPRoutes/Services into B (`org_app_standby_regions.go`, `org_app_surface_mesh.go`). Charts use seven different role vocabularies; `bp-wordpress-tenant` renders both CNPG halves into one cluster and separates them by node affinity, so its replica has been unschedulable for 58 days and — with ADR-0004 `dataDurability: required` — every write blocks.
3. **Placement/primary state has six writers and region identity six spellings** (`A`/`B`, `primary`, `me-east-215-a`, `hw-me-east-215-a-rtz-prod`, `meea`, `platform-bootstrap-owned-host`), bridged by string parsing in three normalisers.
4. **The API fabricates references.** `organizationRef: sovereign` (a UI routing constant), `environmentRef: <org>-prod`, `regions: [primary]`, namespaces created on demand, HTTP 201 for objects that can never reconcile. Blueprint `bp-wordpress` is a hand-copied alias of `bp-wordpress-tenant` whose placement schema has drifted.
5. **Two install paths.** The signup funnel writes bare HelmReleases; the console writes Application CRs. Funnel installs have no Application, so no placement, status rollup or transitions.
6. **Status is derived 13 ways**, unknown rounds up to Healthy/Ready, no signal measures whether an app serves or can write, and only HelmReleases and the cutover reach Jobs.
7. **Region-local file state (PVCs) is unmodelled** for multi-region apps.
8. **Verification asserts presence, not function.** No test installs an app, writes and reads data, or moves it between regions on a live Sovereign; most green UAT rows on hw307 were stamped on other environments.
9. **The writer move (Continuum) is an imperative 7-step goroutine** that patches CNPG, HTTPRoutes and PowerDNS directly instead of declaring their native fields, is invisible in Jobs, and runs in region A only.

## Decision

### D1 — Every region reconciles its own desired state from Git (region symmetry)
- Each region's Flux applies `clusters/<sovereign-fqdn>/regions/<region-id>/` from its **own** Gitea. Region B's Gitea pull-mirrors every repo Region A writes (native Gitea mirroring).
- Per-Org Flux objects (GitRepository + Kustomizations) are **committed to Git** under that region path by the organization-controller, never created by API call. Every region therefore gets every Org's Flux objects.
- Each per-Org repo holds one folder per region: `regions/<region-id>/apps/<app>.yaml` — that region's HelmRelease with its role stated explicitly.
- Deleted: application-controller cross-region kubeconfig fan-out and `RemoteRegionSecrets`; catalyst-api `org_app_standby_regions.go`, `org_app_surface_mesh.go`; the legacy `org-tenants` overlay writer.

### D2 — One topology values contract, rendered per region
- Every multi-region chart consumes exactly `openova.topology: {mode, self, primary, peers[]}` (region ids) through one shared helper library chart, and renders **only the `self` half**.
- The database tier declares CNPG's native distributed topology (`spec.replica.primary`, `self`, `source`, `externalClusters` over ClusterMesh). Traffic uses Gateway API weights; DNS uses PowerDNS native health-checked records — all rendered from the same contract.
- ADR-0004 stays: `dataDurability: required` for a delivered pair. A chart renders the synchronous standby name only for a peer that is declared in `peers[]`.
- CI renders every chart once per region and fails on any resource pinned (affinity/label/selector) to a region other than `self`.

### D3 — One writer, one region vocabulary
- The Application's `spec.placement` is the only writer of placement and primary. The application-controller translates it into the per-region files of D1 (Git commits). Nothing patches CNPG/HTTPRoute/DNS at runtime.
- Region identity is the cluster region id (`hw-me-east-215-a-rtz-prod`), read from one registry: the Sovereign's region list. A lint rejects the other spellings outside the registry.

### D4 — References, never fabrication
- Organization, Environment, Region and Blueprint in any API request must name an existing object; the API returns **422** otherwise and never creates a namespace for an unknown Organization. Console option lists are read from those objects.
- Deleted: every `"sovereign"` identity fallback, every `+ "-prod"` derivation, the `primary` region default, the `bp-wordpress` alias Blueprint.

### D5 — One install path
- The signup funnel creates Application CRs exactly like the console. No bare HelmRelease installs.

### D6 — Region-local files are declared and replicated
- A Blueprint declares its region-local volumes. `active-hot-standby` is admitted only if each declared volume has a replication mechanism (object storage replicated across regions, or a volume replication operator). WordPress media move to the replicated store.

### D7 — The object is the status
- Every reconciled kind publishes `Ready{status, reason, message}`; Applications add a per-region `Serving` condition from a functional probe (endpoint answers; database accepts a write). Unknown stays Unknown.
- catalyst-api exposes one `statusOf(object)`; the console renders state + reason verbatim. Bespoke derivations and the Topology "Disaster recovery" panel are deleted.
- Every reconciling object (Application, HelmRelease per region, topology transition) feeds Jobs through the existing `jobs.ActivityBridge`.

### D8 — Topology transitions are native and observable
- Changing the Primary is a **topology transition**: a sequence of Git commits (traffic off → data primary moved → traffic on, ordered by declared dependencies), each applied by Flux and carried out by the native operator, each waited on via native Ready conditions.
- Continuum is reduced to: the cross-region lease (fencing during partition), region-loss detection, and committing the next phase. It runs in **every** region. Its runs appear in Jobs as type `topology-transition` with one row per phase and member.
- The Topology tab shows declared vs actual role per region and links the running Job; a central Continuum dashboard lists every protected group.

### D9 — Function is the acceptance criterion
- A live acceptance suite runs after every delivery to hw307 through the same API the console uses: install WordPress active-hot-standby across A and B; write a post and upload media; read both back; change Primary to B; verify both in B, DNS moved, a complete Jobs record; move back.
- It gates the next deploy-bot bump. A UAT row about function can be ✅ only with this suite's run id on the environment named in the ledger header.

## Consequences
- Region B becomes a full peer: it holds every desired state locally and keeps reconciling if A is lost.
- Large deletions (imperative cross-region writers, status overlays, sequencer steps) — net code shrinks.
- Migration: existing Orgs/apps on hw307 are re-expressed in the per-region layout; bootstrap-kit already follows the per-region pattern and is the template.

## Implementation note — D8 (2026-11-08, additive)

- **Single source of the desired primary.** `Application.spec.placement`. The application-controller renders the Application's Continuum into **every region file** (`spec.desiredPrimaryRegion`, `spec.regions`, `spec.transition.{repo,app,stateful,dependsOn,…}`), so region B — which has no Application CR and no API path to region A — reads the same desired state from Git. The API create/patch path for these Continuums is deleted.
- **Field ownership in one file.** Once a governed Application's file exists, Continuum owns `openova.topology.primary` and `database.topology.promotionToken` of its HelmReleases; the application-controller keeps them on re-render and writes with Gitea compare-and-swap (`PutFileIfMatch`), so neither writer can revert the other. `core/controllers/pkg/regionfile` is the one definition of the file and of these two fields.
- **Phases** (`core/controllers/continuum/internal/transition`, pure): `traffic-off` (old primary's file → wait CNPG `status.demotionToken`; dependents first), `data-primary` (new primary's file with the token → wait `status.lastPromotionToken` + Ready primary + HelmRelease applied; backing services first), `peers`, `traffic-on` (HelmRelease Ready, DB primary, Application `Serving` not False). One commit per evaluation; every wait has a deadline after which the phase reports `failed` (no partial success). DNS / traffic move by the chart's own rendering; Continuum calls no DNS, CNPG or route API.
- **Lease: a file in Git, not a Kubernetes Lease.** A `coordination.k8s.io` Lease lives in one cluster's etcd; regions share no API server, so it cannot fence region A against region B and disappears with region A. The writer Gitea is the one store every region reaches (`gitea-<writer-id>` over ClusterMesh) and the one whose order decides what Flux applies; the lease (`continuum/transitions/<group>.yaml` in the Org repo, outside `regions/`) is compare-and-swapped on its blob SHA and also carries the transition record, so any region resumes a transition from Git. Held only while a transition runs — no heartbeat commits.
- **Region-loss detection.** Each region serves its own native observations read-only on `continuum-<region-id>` (ClusterMesh, ClusterIP). A region that stops answering beyond `spec.transition.regionLossSeconds` is lost; with `autoPromoteOnRegionLoss: true` (default false) the survivor commits the move without a demotion token. Limit: if the lost region hosts the Git **writer**, no region can commit (the follower Gitea is a pull replica of a shared DB) — the group reports Blocked; writer failover is outside D8.
- **Deleted:** the 7-step sequencer and its packages (switchover, dns/PowerDNS lua-records, pdm, cnpg patching, pod exec/delete, raft peers.json, NATS audit, k8s-lease / cloudflare-kv / dns-quorum witnesses, dry-run API), catalyst-api `failback`, `failback/approve`, `PUT continuum`, `PUT …/settings`, `switchover/preview`. `scripts/check-continuum-no-workload-mutation.sh` keeps workload writes out of the Go source and the chart RBAC.
- **Not covered:** platform-scope Continuums not delivered from Git (bp-cnpg-pair, bp-openbao, bootstrap spine adoption) are reported `NotGitDelivered` and never acted on until they are re-expressed in the per-region layout.

## Implementation note — D8 platform pairs (2026-11-08, additive)

Supersedes the "Not covered" line above for the platform's own database pairs: bp-cnpg-pair `cnpg/cnpg-pair` and bp-postgres `shared-data/shared-pg-b` and `shared-pg-c`. `shared-pg` is excluded (see below).

- **Layout.** The Sovereign region repo `openova/sovereign-regions`, which every region's `sovereign-region` Flux Kustomization already reconciles from its own Gitea: `clusters/<fqdn>/regions/<region-id>/platform/<app>.yaml`. The lease is `clusters/<fqdn>/continuum/transitions/<group>.yaml`, outside every applied path. `regionfile.Layout` is the one definition of both layouts. The Continuum names its layout in `spec.transition.repo.{path,folder}`.
- **The slot stays the only install path.** shared-pg backs the Gitea that serves these files, so the HelmRelease cannot live in a Git-delivered file. The file carries only the per-region delta: ConfigMap `flux-system/<slot-hr>-topology`, labelled `catalyst.openova.io/topology-values`. Its `values.yaml` holds `openova.topology` and `database.topology.promotionToken`. The slot's HelmRelease merges it through `valuesFrom` (optional; labelled `reconcile.fluxcd.io/watch`). The file also carries the Continuum. `spec.transition.helmRelease` names the slot HelmRelease Continuum observes.
- **Applied primary.** The contract arrives through `valuesFrom`, so the slot HelmRelease's `spec.values` do not show it. The chart stamps what Helm applied on the CNPG Cluster as `openova.io/topology-primary`, and Continuum reads it from there.
- **One contract.** Both charts map `openova.topology` onto their CNPG distributed topology. The two region pins are cloud-init's primary/replica region substitutes, which keep the existing member names (`<x>-primary`/`<x>-replica` for the pair, `<instance>`/`<instance>-replica` for shared-pg). Adoption therefore renames nothing. Under the contract the imperative seams are off: the dr-promoter/dr-failback actors, the demoted/promoted reshapes, and the chart-rendered Continuum. The consumer aliases (`-mesh`, `-mesh-rw`) follow the contract primary.
- **shared-pg itself is excluded.** It holds Gitea's own database. After traffic-off demotes it, no Gitea can write, and the data-primary commit is itself a Gitea write. The application-controller therefore never Git-delivers a pair that hosts the Gitea database, and slot 16a declares no carrier. Moving shared-pg means moving the Git writer first, which this note does not cover: it is the same limit as losing the writer's region. shared-pg-b and shared-pg-c are delivered.
- **Opt-in and adoption.** A bootstrap-owned DR Application is Git-delivered only when its slot declares the carrier in `valuesFrom`. The spine gitea/harbor/keycloak/openbao slots do not consume the contract, so they get no Continuum, and the pre-D8 API-created one is retired. The API creation path is deleted. A first file takes the LIVE writer, read from this region's own CNPG Cluster, so adoption never moves the writer. The placement primary is only the Continuum's desired state; any difference is moved by the normal 3-commit transition.

## Shipped via
Tracked in #7067; each decision lands as its own PR and is proven by D9 on hw307.

## Implementation note — D8 the lease has a branch of its own (2026-12-30, additive)

The lease stays what the D8 note above decided: a file in Git, in the repository of the region files, compare-and-swapped through the writer Gitea, carrying the transition record. It now lives on the branch `continuum-leases` of that repository, at the same path. The Flux sources follow `main`.

- **Why.** The holder renews the lease every third of its TTL (20 seconds) while a transition runs, and also while one stands Failed; the sentence "no heartbeat commits" above is true for an idle group only. A Flux source has one revision per commit of its branch, whatever file the commit changes. A Kustomization with a `dependsOn` on another Kustomization of the same source runs only when that one has applied the newest revision, and looks again after 30 seconds. With a new revision every 20 seconds the intent of an Organization, which depends on its vcluster Kustomization, was not applied while a Primary moved.
- **Pattern.** Coordination state is kept apart from desired state: a lease with a TTL, fenced by compare-and-swap, in a place no reconciler follows. The dependency, its order and the limits are unchanged.
- **Mirrors.** The push mirrors carry every branch, so a surviving region resumes a transition from its own Git server as before.
- **Upgrade: a one-time hand-over on `main`.** The regions are not upgraded at one moment, and two regions that read two leases would both act. So the lease file on `main` stays authoritative for a group until it is replaced, once, by a mark: a lease of the holder `moved-to-continuum-leases` with a TTL of a hundred years. A region writes the mark when it has a move to make, by compare-and-swap, and only over a lease that is released or expired and whose last transition has converged; a transition in flight is finished on `main`. Only when it has read the mark back does a region use the lease branch for that group, and from then on it takes no lease from `main`. A Continuum of the earlier version obeys the TTL in the file, so it starts nothing. That is one commit per group on `main`, once. The mark carries no record of the last move: the earlier version would report that move's outcome for one it does not start.
- **What counts on the lease branch.** A lease there names the time of the mark it was written under. A file that does not (the branch starts as a copy of `main`; it can be lost, made again or put back) is no lease. The region files then decide: when they agree on the primary, a move starts from there with its demotion token, but not towards a region that does not answer; when they disagree, the group is Blocked and nothing is committed until a person has corrected the files.
- **A finished record explains nothing.** When region files disagree and the last recorded transition has converged, the group is Blocked. Before, the old primary of that finished transition was taken for the place of the writer, which could commit a promotion without a token.
- **An outdated record is not followed.** The first step of a move names the new primary in the old primary's file, and finished steps are not looked at again. When a file names its own region after that step, the record is of an earlier state: the lease was put back, or the Application was deleted during the move and installed again under its name. To follow it would make two regions name themselves primary. Continuum starts from the region files instead, with a new demotion token, or is Blocked when they disagree. For the same reason the record of an earlier region loss is no answer to a new one, of the same region or of the region that was promoted then. A recorded move whose target already runs as the primary without that move's token is closed: its token is not written over the one in the file. While another region runs a primary too, or does not answer, it is not closed: the group is Blocked.
- **Rollback.** An earlier version stands still for every group that carries the mark. The sovereign-admin gives the group back to it by deleting the lease file on `main`, when no transition runs (`docs/RUNBOOKS.md` 6.2).

## Implementation note — D8 a lost region that answers again (2026-12-31, additive)

The D8 note above says that after a region loss the survivor commits the promotion without a demotion token. That holds only while the lost region does not answer. The question is asked again before every promotion commit, not once when the move begins.

- **Why.** A move promotes its members one after another, and a lost region can answer again between any two of its steps. Its database still runs as the primary then, until its Flux has applied the files. A promotion without a token beside it makes two writers, and the last writes of the returned region are lost. A planned move that replaced the loss move did the same, because it did not know that a member had no writer yet.
- **What Continuum does.** The transition record names, for each member that a move has not promoted yet, the region that wrote it last (`lastWriters`). Before a promotion without a token Continuum looks at that region. If it does not answer, and is lost by the group's policy at that moment, the promotion is committed without a token. "Lost" is not remembered: a region that answered once is silent for the whole of `regionLossSeconds` again before it counts as lost, so one missed answer after its return promotes nothing. If it answers, the move goes on as a planned one (`lossMode` becomes false): its database is demoted first, and the promotion carries the token of that demotion. A demotion that gives no token is issued again, as in any planned move.
- **A replaced move hands this on.** The next move takes over the token where one is known, and the last writer where none is. A region that was named the primary and was lost before it promoted may or may not have used its token: when it answers and shows that it did not, that token is used for the next promotion; when it did promote, it is demoted first.
- **No second primary.** No promotion is committed while another region that answers runs a primary of that member. A region that still runs its old primary is given a token only once its Flux made it a standby.
- **Pattern.** A fencing token orders the writers; a promotion without it is allowed only on the silence of the last writer.
- **The price.** The time of the last answer is kept in memory. A Continuum that restarts during a loss move counts from its start, and the next promotion without a token comes at most `regionLossSeconds` later. A delay costs time and an early promotion costs written data, so the delay is the right side to err on.
- **No write between the demotion and its token.** Read in the source of CloudNativePG 1.29.0, the version of `platform/cnpg/chart`: `pkg/reconciler/replicaclusterswitch/reconciler.go` (`startTransition`) fences all instances first. A fenced instance is shut down and not started again (`pkg/management/postgres/instance.go`, `HandleInstanceCommandRequests`; `internal/cmd/manager/instance/run/lifecycle/run.go`). `shutdown_wal.go` (`generateDemotionToken`) makes the token from the control data only when they say "shut down", and archives the last log file before it returns it. The fence is lifted only after the token is in the status, and the instance was made a standby before that (`internal/management/controller/instance_controller.go`, `reconcileDesignatedPrimary`). So a published token covers the last write.
- **What it does not cover.** A promotion that was committed while the region was silent stands, also when the region answers before Flux applies the commit. And a region that returns runs its old primary until its own Flux applies the file that names the new one; nothing fences its database in that time, and what is written there is lost for a member that is promoted elsewhere already.
