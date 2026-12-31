# ADR-0017 — Sovereign lifecycle: born-local bootstrap, hand-over, upstream contract, release payload and upgrade

Status: Accepted
Supersedes: ADR-0002
Supersedes: ADR-0011 in part: the custody of a Sovereign's base resources, which move whole into the Workspace `sovereign-base` (decision 6)
Amended by: [ADR-0044](0044-notification-service-of-a-parent-sovereign.md) in part: a child without an outgoing mail path may choose its parent's notification service, the one named and revocable exception to "never a running dependency" (decision 1) and to the parent's silence after the hand-over (its points N9 and N10)
Amended by: [ADR-0066](0066-node-pool-bounds-autoscaler-writes-the-count.md) in part: in a pool with bounds the region's node autoscaler is the one writer of the node count, and a commit writes the bounds (decision 9)
Date: 2026-12-18

Written by work package SOV-620. It records the lifecycle of a Sovereign from its first boot to its upgrades after the hand-over, and asks the stability register (`docs/ledger/stability.yaml`) to freeze the paths that carry it once the lifecycle checks have passed twice. It supersedes [ADR-0002](0002-post-handover-sovereignty-cutover.md) and amends [ADR-0011](0011-opentofu-crossplane-adoption-seam.md).

> **Note (2026-12-27) — how the first-boot root lets go (notes only; the body is unchanged):**
> - **What decision 1 left open.** The Kustomization `sovereign-root` of the first boot applies the root from the release and is never ended, because it also carries what the seed does not commit (the seed itself, the bootstrap secrets, the variables). Without a means to let go it kept writing the seeded root Kustomizations back every five minutes, against the ones the Kustomization `sovereign-region` applies from the Sovereign's own Git root.
> - **The means.** In the release, `bootstrap-kit`, `bootstrap-kit-crs`, `sovereign-tls` and `infrastructure-providers` carry `kustomize.toolkit.fluxcd.io/ssa: IfNotPresent` (`clusters/_template/root/base-primary`): the first-boot root creates each of them once and leaves an existing one alone. `seed-repo` commits them without that annotation and without the owner labels of the first-boot root, so the Git root owns them from its first run on. They stay in the inventory of `sovereign-root`, so nothing is pruned.
> - **Where there is no seed.** A root without `sovereign-region-bootstrap` (`clusters/_template/providers/hetzner/root`) has no Git root to hand over to; there the annotation is taken out and the first-boot root stays the one writer.
> - **Before the seed.** Between the first boot and the seed a newer release does not change these four objects themselves; what they apply still follows the release, because each of them reads the release's artifact on its own.
> - **Proven by** `SOV-G01`, which reads the owner only after a run of the first-boot root that began after the last run of the Git root, and says NOT MEASURED until then.

Terms used here:

- **Parent**: the Sovereign that provisions another one. Today that is the mothership; any Sovereign in the mothership mode can be a parent.
- **Child**: the Sovereign the parent provisions.
- **Hand-over**: the steps after which the child depends on nothing of the parent and owns its cloud resources, its state and its release.
- **Lifecycle checks**: the gate checks `SOV-G00` to `SOV-G19` of `docs/ledger/gates.yaml`.

## Context

ADR-0002 described the hand-over as a chain of eight Jobs, later eleven steps. The chain the chart `platform/self-sovereign-cutover/chart` runs today has six steps, and the body of each is a subcommand of the static binary `sovereign-ops` (`core/cmd/sovereign-ops`). The stories of the SOV area built the pieces one by one up to SOV-610, which made the zero-touch hand-over a gate check (`SOV-G02`). What was missing is one record that states the lifecycle as a whole: what is decided, what was turned down, and which paths may no longer change without a new decision record once they are proven.

## Decisions

### 1. A Sovereign is born local

The child boots from its own bootstrap file (`infra/providers/_shared/cloudinit-control-plane.tftpl`) and from its own Git root. The subcommand `seed-repo` commits the root `clusters/<fqdn>/regions/<region>/platform/root/` once: the variables document, the root Kustomizations (`bootstrap-kit`, `bootstrap-kit-crs`, `sovereign-tls`, `infrastructure-providers`) and the catalog source, which is verified with the release signing key. After that, Git wins: the root is never written again by the provisioning code. The parent supplies a release; it is never a running dependency of the child (`SOV-G01`).

### 2. No new hand-over engine

The sequencer of the catalyst-api (`products/catalyst/bootstrap/api/internal/handler/cutover.go`) runs the six steps in ascending order of the label `bp.openova.io/cutover-order`:

| Order | Step | Body |
|---|---|---|
| 1 | `harbor-prewarm` | `sovereign-ops closure-copy` |
| 2 | `registry-pivot` | node script that calls `sovereign-ops node-registries` |
| 3 | `upstream-flip` | `sovereign-ops upstream-flip` |
| 4 | `ownership-pivot` | `sovereign-ops ownership-pivot` |
| 5 | `parent-release` | `sovereign-ops parent-release` |
| 6 | `egress-block-test` | `sovereign-ops independence-begin` and `independence-proof` inside the deny-egress hold |

Each subcommand keeps one contract (`core/cmd/sovereign-ops/internal/ops/ops.go`): exit 0 on success, 1 on a failure, 75 on a transient failure that the sequencer retries, and one JSON result line as the last line of its output. The HTTP process sequences the steps and records them; it never runs a step body itself. Where a step still carries a shell script, a new decision goes into `sovereign-ops`, not into the shell.

Turned down: a typed engine (a controller and a new kind per step), and sequencing the steps with the `dependsOn` field of Flux, which cannot express a retry of a transient failure or a hold.

### 3. The hand-over is proven in the merge group and on the cloud

The job `handover-hermetic` of the workflow `.github/workflows/conformance-local.yaml` runs the whole hand-over on a local pair of clusters (`tests/hermetic/handover/`) in a merge group that changes one of the paths the job's step `decide` lists, and on a start by hand on any branch; it does not run on a pull request event. On the cloud, the bar is two consecutive fresh provisions of one main commit, each handed over with zero manual touch: that is the fresh proof of `SOV-G02`, which needs two different fresh deployments.

### 4. The upstream contract is the variables document

What the child consumes from upstream is the C5 variables document: the ConfigMap `flux-system/sovereign-variables`, one file per region, with the form `docs/contracts/c5-upstream-variables.schema.json` (copied for the reader as `core/controllers/pkg/upstream/contract/c5-upstream-variables.schema.json`). Its keys name the mode, the source (`SOVEREIGN_CONSUME`: `origin` or `local`), the registry, the release channel and version, and the parent. No field is added to the Sovereign kind for it.

Turned down: a typed `spec.upstream` on the Sovereign object, which would put a second writer on the same facts.

### 5. The flip is one commit

The step `upstream-flip` changes three keys of the variables document of each region in one Git commit: `SOVEREIGN_CONSUME` to `local`, `REGISTRY_HOST` to the region's own registry and `REGISTRY_SCHEME` to `https`. Flux applies it like any other commit; no object is patched beside Git.

### 6. Ownership moves whole into one Workspace

The step `ownership-pivot` moves the custody of the child's cloud resources whole into one provider-opentofu Workspace, `sovereign-base`, in the namespace `catalyst-infra`. The Workspace starts observe-only; a plan with zero changes gates the hand-over; it becomes managed only in the maintenance window. This amends ADR-0011 for the Sovereign's base resources; the rest of its adoption seam stands.

Turned down: splitting the parent's state with `state mv` into several Workspaces, and Cluster API for the nodes.

### 7. The state lives with the child, encrypted

The OpenTofu state of the Workspace lives in the child's own object store under the prefix `tofu-state/`, encrypted with data keys of the OpenBao Transit key `tofu-state`, reached through a token read as a file. The key has an offline backup, and a restore drill is a gate check (`SOV-G09`).

Turned down: the state in a Secret object, a passphrase key, and escrow copies held by the parent.

### 8. Custody is proven both ways

The parent proves it holds nothing (`SOV-G05`): its custody report (`products/catalyst/bootstrap/api/internal/lifecycle/custody.go`, whose handler `cmd/api/custody_wire.go` builds and whose route in `cmd/api/routes_deployments.go` serves on the mothership only, behind the gate `MothershipOnly`, as `cmd/api/routes_handover.go` does for the release) lists what it still holds, and its standing loops for the child end when the hand-over completes. The child proves it holds no parent secret (`SOV-G06`) and writes its own side in its status: `custodyHolder` `self`, the cloud account `owner-held` and the digest of the custody report. After the hand-over the parent stays silent (`SOV-G08`).

### 9. One writer per pool and one cloud identity per Sovereign

Each node pool's node count has one writer: a commit (`SOV-G10`). Each Sovereign has one scoped cloud identity of its own, rotated by `sovereign-ops rotate-credential` (`SOV-G13`).

Turned down: an autoscaler on every pool, which would be a second writer of the node count.

### 10. The mothership is a mode

`SOVEREIGN_MODE` `mothership` turns on the provisioning routes, the wizard and the pool-domain manager. The same release runs in both modes. The present mothership is replaced last, by a Sovereign in that mode; it is not converted in place.

### 11. Releases follow a channel in the Sovereign's own registry

A Sovereign follows a release channel (`RELEASE_CHANNEL`: `stable`, `candidate` or `edge`) or a pinned version, and pulls it from its own registry. The catalog source is verified with the release signing key, and a release can be carried in as an offline bundle (`SOV-G14`). Upgrades of Kubernetes and of the platform are commits (`SOV-G11`, `SOV-G12`).

Turned down: following a Git branch of the public catalog.

### 12. Standing tethers are cut by delegation

A tether that stays after the hand-over, such as the child's DNS zone, is cut by delegation to the child (`SOV-G19`), not by a copy that the parent keeps writing. The independence proof runs inside the deny-egress hold of the last step (`SOV-G07`).

### 13. Day-2 work is a Git commit

Scaling, a ring switch (`SOV-G18`), a region add (`SOV-G16`) and upgrades are commits to the child's own Git. No day-2 change goes through an imperative call to the parent.

### 14. The lifecycle record

The lifecycle is recorded in three places that already exist: the phase key of the status ConfigMap `self-sovereign-cutover-status` (`Bootstrapping`, `HandedOver`, `Independent`), the parent's deployment record, and the gate record of the acceptance suite. No new kind is added for it.

### 15. No migration tool

No tool converts a Sovereign born before these decisions. Such a Sovereign is provisioned fresh from main and handed over like any other.

## Supersedes and amends

- ADR-0002 is superseded as a whole: its chain of eight Jobs, later eleven steps, is replaced by the six steps of decision 2 and the proof of decision 3. Its body stays unchanged as history.
- ADR-0011 is amended: the custody of the Sovereign's base resources moves whole into the Workspace `sovereign-base` (decision 6), with its state in the Sovereign's own object store (decision 7). The rest of ADR-0011 stands.

## Frozen items requested

This record asks the stability register for seven frozen items. Each is entered with the policy `open` and a soak that names the lifecycle checks that must pass before it is frozen.

| Entry | Paths | Soak checks |
|---|---|---|
| `sovereign-bootstrap-file` | `infra/providers/_shared/cloudinit-control-plane.tftpl` | `SOV-G01`, `SOV-G02`, `SOV-G03` |
| `sovereign-upstream-variables` | the two copies of `c5-upstream-variables.schema.json` | `SOV-G01`, `SOV-G02`, `SOV-G03` |
| `sovereign-cutover-status` | `cutoverphase.go`, `handler/cutover.go`, `handler/handover.go` (it writes the phase `HandedOver`) and the six step files of the chart | `SOV-G02`, `SOV-G03`, `SOV-G07` |
| `sovereign-repository-files` | `seedrepo/seedrepo.go`, `seedrepo/cluster.go` | `SOV-G01`, `SOV-G02`, `SOV-G03` |
| `sovereign-ops-surface` | `main.go`, `internal/ops/ops.go` and the seventeen files that define the flags of the subcommands | `SOV-G02`, `SOV-G04`, `SOV-G07`, `SOV-G09`, `SOV-G14` |
| `sovereign-custody` | `lifecycle/custody.go`, `cmd/api/custody_wire.go`, `lifecycle/wipe_confirm.go`, the route files `cmd/api/routes_deployments.go` and `cmd/api/routes_handover.go` (the gate `MothershipOnly`), and `internal/release/steps.go` of `sovereign-ops` (the child's custody status) | `SOV-G02`, `SOV-G05`, `SOV-G06`, `SOV-G08` |
| `handover-scenario` | `.github/workflows/conformance-local.yaml`, `tests/hermetic/handover/` | `SOV-G02` |

The frozen scenario item is the hand-over job of the workflow `conformance-local`.

## How an item becomes frozen

The guard `scripts/check-frozen-paths.py` freezes an entry only when a pull request sets its class to `frozen` and its policy to `decision-record` and names two gate records in a body line `Gate-Records: <id>, <id>`. The two records must each show every soak check of the entry as PASS, and a check whose proof is `fresh` must come from two different fresh deployments. Until then the entry stays `open`.

Once frozen, a change to one of its paths needs a body line `Decision: ADR-NNNN` that names an accepted record with a line `Unfreezes: <entry id>`. This record carries no such line for its own entries.

## Limits

- The guard matches whole files. A freeze of the bootstrap section of the bootstrap file, of the hand-over job of `conformance-local.yaml`, of the step order in `handler/cutover.go`, of the phase write in `handler/handover.go`, of the two gated routes in `cmd/api/routes_deployments.go` and `cmd/api/routes_handover.go` or of the custody status write in `internal/release/steps.go` freezes the whole file. A later change to another part of such a file needs a decision record too, or the file is split first under its own record.
- Entries that overlap older ones (`cutover-chain`, `api-handlers`, `cloud-provisioning`, `ci-and-scripts`) keep them; where both match, the stricter policy wins.
- Until the freeze, nothing stops a change to these paths except the review and the checks that read them.

## Proof owed

- `SOV-G02` becomes required with two fresh gate records of one main commit.
- Each soak check of each entry passes in two gate records; the pull request that freezes an entry names them.
