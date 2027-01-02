# Runbooks

> **What this is:** operator how-tos for OpenOva. Provisioning, chart bumps, Blueprint authoring, failover recovery, troubleshooting.
> **Authority:** PERMANENT canon. Reviewed PRs only.
> **Updated:** 2026-07-14 — added §0 (Huawei kom4dc canonical provisioning chapter: protect-list, quota gates, pre-fire sequence, cutover re-fire, debug-before-wipe, fire-cadence cap); Hetzner sections explicitly demoted to the alternate-provider path.
> **Pointers:** see [`DOD.md`](DOD.md) for fresh-prov verification, [`ARCHITECTURE.md`](ARCHITECTURE.md) for system shape, [`PRINCIPLES.md`](PRINCIPLES.md) for what NOT to do.

This file consolidates five prior runbook documents (`BLUEPRINT-AUTHORING.md`, `CHART-AUTHORING.md`, `DEMO-RUNBOOK.md`, `RUNBOOK-OPERATIONS.md`, `RUNBOOK-PROVISIONING.md`) per the lean-doc strategy. Section anchors are stable; older docs are deleted by the orchestrator after this lands.

---

## Table of contents

- [§0 — Provisioning on Huawei kom4dc (CANONICAL substrate)](#0--provisioning-on-huawei-kom4dc-canonical-substrate)
- [§1 — Fresh provisioning](#1--fresh-provisioning) — *Hetzner, alternate-provider path*
- [§2 — Day-2 operations](#2--day-2-operations) — *§2.1–2.3 Hetzner-specific*
- [§3 — Blueprint authoring](#3--blueprint-authoring)
- [§4 — Chart-level conventions](#4--chart-level-conventions)
- [§5 — Demo / operator walks](#5--demo--operator-walks)
- [§6 — Failover recovery](#6--failover-recovery)
- [§7 — Troubleshooting matrix](#7--troubleshooting-matrix)
- [§8 — Doc-integrity audit cadence](#8--doc-integrity-audit-cadence)
- [§9 — Bring up a Sovereign (canonical phase walkthrough)](#9--bring-up-a-sovereign-canonical-phase-walkthrough)
- [§10 — UI regression test catalog](#10--ui-regression-test-catalog)
- [§11 — Phase-by-phase provisioning plan (Catalyst-Zero waterfall)](#11--phase-by-phase-provisioning-plan-catalyst-zero-waterfall)
- [§12 — Debugging cookbook — hard-won lessons](#12--debugging-cookbook--hard-won-lessons)
- [§13 — Rules of engagement for light testing](#13--rules-of-engagement-for-light-testing)
- [§14 — Trust-root migration of an existing cluster](#14--trust-root-migration-of-an-existing-cluster)
- [§15 — Virtual-machine migration](#15--virtual-machine-migration)
- [§16 — The web application firewall in front of the public Gateways](#16--the-web-application-firewall-in-front-of-the-public-gateways)
- [§17 — An image for a bare-metal server](#17--an-image-for-a-bare-metal-server)
- [§18 — One server that exists already](#18--one-server-that-exists-already)

---

## §0 — Provisioning on Huawei kom4dc (CANONICAL substrate)

> **This is the production provisioning path.** Every fresh Sovereign prov today fires on **Huawei kom4dc** (region `me-east-215`; a "2-region" prov is mimicked as **2 VPCs in the one physical region**). The Hetzner mechanics in §1 / §2.1–2.3 / §5.1 / §9 are an **alternate-provider path** — their quota model, wipe behavior, orphan sweeps, and pre-fire gates DO NOT apply here. A session that executes Hetzner mechanics against the Huawei estate is running the wrong runbook.
>
> Companion GO/NO-GO checklist (promoted into the canonical read path by this chapter): [`docs/runbooks/preflight-sovereign-provision.md`](runbooks/preflight-sovereign-provision.md) (#4485).

### 0.1 Never-touch protect-list (read BEFORE any wipe, fire, quota reclaim, or cutover re-fire)

Production was deleted TWICE by automation (#4614 on 2026-06-28; #4675 on 2026-07-01 — a false-empty in-memory deployments store cleared a fire into a project still hosting the live Sovereign, and the in-band VPC-quota reclaim reaped it). This list is the durable, repo-tracked guard — it must never live only in session memory or code constants:

| Resource | Identity | Rule |
|---|---|---|
| Bastion node | `bastion-openova`, EIP `212.72.24.20` | NEVER wipe/scale/modify without explicit founder say-so (the one founder-protected Huawei resource) |
| Current production Sovereign | as of 2026-09-02T15:16:10Z: **hw307** (`hw307.omani.works`, dep `9a1f230f320d7ff9`, ready 2026-09-02T15:16:10Z, stability watch stable=yes; re-verify against live inventory before acting) | NEVER a wipe target, NEVER a converged-env cutover re-fire target (§0.5), NEVER an in-band quota-reclaim victim |
| Any Sovereign serving a real Organization / shared infra the platform did not create | per live cloud inventory | protect-by-default — never infra-delete on CI-green; goal-first, walk incrementally |

**Maintenance rule:** when production is promoted to a new env, **updating this table is part of the promotion checklist** — the promotion is not complete until the production row names the new env (keep the execution protocol's copy, `docs/PROTOCOL.md` §5.0, in lockstep). Code-level protect sets (e.g. the provisioner reclaim hook) seed from THIS table and cross-check **live cloud inventory** (Huawei ECS/VPC API) — never the in-memory deployments store alone (#4675).

### 0.2 kom4dc quota table (the numbers that repeatedly cost hours)

| Resource | Limit | Consumption | Rule |
|---|---|---|---|
| VPC | **5 total** (hard project limit) | **2 per 2-region prov** | ≥2 free before fire; at 3+ used with a live prod present, wipe-first is MANDATORY |
| EVS | **400 volumes** | hw244 wedged at 332 (#5028: `413 VolumeLimitExceeded`) | ≥100 headroom before fire |
| EIP | pool-limited | shared with any coexisting env | wipe the old env BEFORE fire (hw182 lesson). An installation that finds no address free keeps the ones it has and asks for it up to 6 times within 46.5 minutes; its page shows the cloud's answer and the time of the next try. A wipe ends that wait before it removes anything |
| Wipe-release lag | **~15 min** | quota frees AFTER the wipe returns | **poll-until-headroom — never fire on assumed headroom** (hw96/97) |

### 0.3 Pre-fire sequence (mandatory, in order)

The gate below is a hard funnel — every step must pass in order, and a non-zero pre-flight exit or missing quota headroom means **NO fire**:

```mermaid
flowchart TD
  Start(["Intent to fire a fresh Sovereign"]) --> Inc["Increment env number<br/>new hwNNN.tld · pick TLD per LE rotation"]
  Inc --> NoReset["Do NOT reset UAT here<br/>reset-uat runs AFTER env is ready"]
  NoReset --> Gate["Run prov-preflight.sh<br/>incremented FQDN · zero active deployments<br/>EIP-orphan headroom · no-foreign-Sovereign gate<br/>Phase-1 image path through the mothership proxy"]
  Gate --> Quota{"VPC 2+ free<br/>and EVS 100+ free?"}
  Quota -- "No" --> Poll["Poll until the ~15-min<br/>wipe-release lag clears"]
  Poll --> Quota
  Quota -- "Yes" --> Exit{"prov-preflight<br/>exit 0?"}
  Exit -- "Non-zero" --> Stop["NO fire — fix the gate first"]
  Exit -- "Zero" --> Evi["Write PRE-FLIGHT PASS line<br/>into docs/sessions/date/"]
  Evi --> Fire["Fire via canonical endpoint ONLY<br/>POST /sovereign/api/v1/deployments"]
  Fire --> Ready(["Env reaches ready → reset-uat hwNNN → walk-list"])
```

1. **Increment the env number** — a NEW `hw<NNN>.<tld>`, never reuse a failed number. Pick the TLD per LE-rate-limit rotation (`omani.works` ↔ `omantel.biz`).
2. **Do NOT reset UAT evidence here — this step runs AFTER the new env is live.** Its old position, and its old description as a flush, are both stale:
   - `scripts/reset-uat.py` has been **carry-forward, not flush**, since 2026-08-11 (founder: *"that is the whole point not to reset the fucking success results to zero"*). A row proven on a predecessor is re-marked `⏳` and **keeps its evidence verbatim**; failing rows are left untouched, because a wipe does not fix a code gap. `--flush` exists only for a genuinely re-scoped denominator and must be justified where someone will read it.
   - Running it **before** the fire stamps the ledger header with an environment that does not exist yet, so `scripts/uat-drift-guard.py` resolves `current env: NONE/pending` and **every predecessor-cited green becomes stale at once**. Measured 2026-08-14 in the hw296→hw297 gap: `origin/main` PASSED the guard (39 rows carried with the scheduler's consent) while the pre-fire reset FAILED it with **105 greens stranded**. PR #6330 was closed unmerged for exactly this.
   - The guard's own remediation text says it directly: do not run `reset-uat.py` to quiet it — carry-forward re-marks those rows `PENDING`, which parks the work rather than doing it and drops each row out of the headline count. That demotion took 225 greens to 178 in PR #6250.

   **Correct order:** fire → env reaches `ready` → `python3 scripts/reset-uat.py hw<NNN>` → `python3 scripts/uat-confidence.py --due --env hw<NNN>` for the walk-list. The scheduler decides scope; re-walking all 286 is the treadmill (measured on hw297: 172 due, 108 skipped at high confidence).
3. **Run the pre-flight gate** — `scripts/prov-preflight.sh <FQDN> <BUCKET> [<qaTestEnabled>] [<fireCutoverOnHandover>]` with `COOK` (owner-scoped `catalyst_session` cookie) and `HW_TFVARS` (path to a `tofu.auto.tfvars.json` carrying `harbor_robot_token`) exported, and the cloud's key pair as `TF_VAR_huawei_access_key` and `TF_VAR_huawei_secret_key`, because that file holds no key of a cloud (ADR-0080). It checks: incremented FQDN, zero active deployments, the parent's public address read once from outside with its certificate checked (check 2c: the first boot reports there), EIP-orphan headroom, the ground-truth **no-foreign-Sovereign** gate (live Huawei ECS query — the #4675 guard), and the **Phase-1 image path through the mothership proxy** (check 7). When the tree being installed is that of a staged release candidate, also export `PREFLIGHT_RELEASE=<candidate id>`: check 7 then reads the image list signed with that candidate instead of building it (it needs Go, `oras`, `cosign` and a login that may read the release candidates). Confirm §0.2 headroom (VPC ≥2 free, EVS ≥100 free) as part of the same pass. **Non-zero exit = NO fire.** If headroom is missing after a wipe, poll until the ~15-min wipe-release lag clears — never fire on assumed headroom.
   - **Check 7 walks every image a fresh Sovereign pulls, along the path the node actually pulls it** (`scripts/check-mothership-proxy-image-path.sh`, #6778). The image set is built from the repo — every rendered bootstrap-kit chart (`check-freshprov-image-registry.sh --list-images`), the CNPG postgres + cloudnative-pg controller pins, the cloud-init Phase-0 flux/cilium pulls — and each ref is resolved through the `registries.yaml` mirror table parsed out of `infra/providers/huawei/main.tf`, then fetched as the kubelet would: tag -> OCI index -> `linux/amd64` child manifest -> config blob. **Probe the face the node uses:** since SEC-646 that is the parent's public name, `https://harbor.openova.io`, with the check of its certificate, on every cloud and in every project of it. On 2026-09-02 about 30 child manifests answered 404 under that name and 200 at the cache in front of it, so a 404 here is a miss a node meets too: repair the entry in the registry, never point a node at another address. An installation made before keeps the addresses of its own variables document, and the walk with its `HW_TFVARS` reads those. **Since SOV-132 (2026-11) there is no fallback at all** (`--disable-default-registry-endpoint`): every miss FAILS, the walk reads the config and **every layer** by HEAD with the node's own robot login (it refuses to run without it), and the list is what a fresh install applies — every kit release rendered with the kit's values, the raw manifests of `clusters/_template` with their `images:` overrides, k3s's own images, the Phase-0 pulls, each source counted. A proxied blob that is not cached yet is re-read for up to 10 minutes. The cache answers a request for a layer it does not hold only when it has fetched the layer whole, which takes minutes for a large one: the check holds that request for the same 10 minutes (`PROBE_FILL_WAIT`) and passes with `was still filling`; without an answer by then the image is **STILL FILLING**, and the line names a blob that answered 404 or says that nothing is known to be missing: run the check again. (A blob that answered 404 is read again for up to once more that time, so one image can take twice as long.) The login goes only to the parent's addresses, as on a node; an image that keeps its own registry is read without one. `release-fill.yaml` runs the same walk (`--fill`) over a release's signed list, so the cache holds it before anybody creates: start it by hand once `release-train.yaml` has staged and signed the candidate (`sh scripts/ci-runner/run-push.sh -dispatch release-fill.yaml candidate_id=<id> commit=<commit of rc/<id>>`); when it has not run, this check does the same fill before the create, and the create waits for it. It reads with the node's pull-only login and refuses another one; a red run is started again and goes on where the cache stands. A first pull costs the origin two fetches of a layer when the cache runs version 2 of the CNCF `registry` (`ServeBlob` starts one fetch to store the blob and a second one to answer) and one from version 3.0.0 on (the reader gets the copy while it is stored). No setting of version 2 changes that, only the version does, and the version and the configuration of the parent's cache are in no file of this repository: whoever runs the cache raises it; an index served with its child unknown is a **DAMAGED CACHE ENTRY** (registry-side repair, SOV-162); a first-party image absent from the hosted project is **MISSING AT THE ORIGIN** (warm the ref with `warmup-bastion-harbor.yaml`). A missing **child or config behind a 200 index** kills the pull outright. That second shape is the incident: the 2026-09-01 registry blob-store wipe (memory `reference_mothership_harbor_retention_filled_disk_never_wipe_registry`) left the proxy-cache manifest rows intact, so `/api/v2.0/health`, the `:5000`/`:5002` pings and even `GET …/postgresql/manifests/16` all answered 200 while the amd64 child was 404 — and hw306 + hw307 were fired into it (every `shared-pg-*-initdb` Pod ImagePullBackOff, Phase 1 timed out at 2 h 40 min, keycloak never installed — #6778, #6795). **Remediation for a red check 7:** purge the damaged proxy-cache entry as Harbor **admin** (the robot gets 401 on delete) so the next pull re-fetches from upstream, re-run the gate, and fire only on `IMAGE-PATH PASS <n> images resolved through the origin (index+child+config+layers)`. Paste that line into the train manifest next to the `PRE-FLIGHT PASS` line. First live run, 2026-09-02: **115 images in 50 s**, and it caught a real pin — `harbor.openova.io/proxy-dockerhub/alpine:3.20` in bp-openbao served index 200 / child 200 / config **404** (Harbor keeps Docker Hub blobs under the wire path `library/alpine`), fixed in the same change.
4. **Write the evidence line** into the session log under `docs/sessions/<date>/`: `PRE-FLIGHT PASS vpc=X/5 evs=Y/400 eip=Z free`. A fire with no such line in `docs/sessions/` is a protocol violation (grep-auditable).
5. **Fire** via the canonical endpoint only: `POST https://console.openova.io/sovereign/api/v1/deployments`. Never raw cloud CLIs/APIs for lifecycle operations.

### 0.4 Fire-cadence cap — max 2 fires per day

Hard cap: **at most 2 prov fires per day** (2026-07-10's five same-day resets is the named anti-pattern). Batch fixes release-train style — never fire a fresh prov for one passenger; exploit the best converged env first (§0.5). Every live patch made on a running env becomes a merged PR in the same session.

### 0.5 Converged-env cutover re-fire (verify cutover fixes WITHOUT a fresh prov)

Proven path (hw231, 2026-07-09). Use this to prove merged cutover fixes live on an existing converged env before spending a fresh fire.

**RT-10 walk-before-refire gate (mandatory):** a cutover re-fire is potentially destructive to the host env — treat it with wipe-grade discipline. Before the trigger:

- (a) the target env is **NAMED** in a train manifest at `docs/sessions/<date>/train-<env>.md`;
- (b) all walkable UAT evidence on that env is **extracted and committed FIRST** — the manifest carries the line `LANE-B-EXTRACTED: <UAT commit SHA>`; its absence makes the trigger a protocol violation;
- (c) the target is **NOT on the §0.1 protect-list** (the production Sovereign is never a re-fire target).

Then, against the target Sovereign:

```bash
# 1. Mint the runner-SA token (namespace catalyst)
TOK=$(kubectl -n catalyst create token bp-self-sovereign-cutover-runner)

# 2. Fire the internal trigger inside the API's own pod: no public host forwards this path
#    (re-POST resumes a partial chain; 409 = already in flight). The token goes in over standard input.
printf 'Authorization: Bearer %s' "${TOK}" | kubectl -n catalyst-system exec -i deploy/catalyst-api -- \
  curl -s -X POST -H @- http://localhost:8080/api/v1/internal/cutover/trigger

# 3. Poll the step Jobs + status ConfigMap (the Harbor prewarm step takes ~16 min — normal)
kubectl -n catalyst get jobs -l app.kubernetes.io/part-of=self-sovereign-cutover
kubectl -n catalyst get cm self-sovereign-cutover-status -o yaml   # cutoverComplete: "true" = done
```

### 0.6 Debug-before-wipe (founder rule, #3132)

A wipe is the canonical endpoint's job — but only *after* forensics are extracted and the protect-list is cleared:

```mermaid
flowchart TD
  Env["A provisioned env"] --> Q{"Did it FAIL,<br/>or is it converged?"}
  Q -- "FAILED" --> Log["FIRST: GET .../deployments/id/cloudinit-log<br/>(the ONLY Phase-1 forensic on kom4dc)"]
  Log --> L404{"404 from the endpoint?"}
  L404 -- "Yes" --> P0["Treat as a P0 defect — not a shrug"]
  L404 -- "No" --> Extract["Extract the diagnostic value"]
  Extract --> Protect
  Q -- "CONVERGED / has verification value" --> Walk["Walk everything walkable<br/>+ commit UAT evidence FIRST"]
  Walk --> Protect{"On the §0.1<br/>protect-list?"}
  Protect -- "Yes: prod / bastion / foreign" --> Never["NEVER a wipe target — stop"]
  Protect -- "No" --> Wipe["Wipe via canonical endpoint ONLY<br/>POST .../deployments/id/wipe"]
  Wipe --> Lag["tofu destroy + purge + S3 delete<br/>quota frees after the ~15-min lag"]
```

If an env FAILED, **first** fetch its cloud-init log and extract the diagnostic value — only then wipe:

```bash
curl -s -H "Cookie: catalyst_session=${COOK}" \
  "https://console.openova.io/sovereign/api/v1/deployments/{id}/cloudinit-log"
```

On kom4dc the pushed cloud-init log is the **ONLY** Phase-1 forensic (no sshd, no console-output API). Auto-wiping a failed env before reading the log destroys the fire's entire diagnostic value — the exact mistake the founder called out. A 404 from this endpoint on a failed prov is itself a P0 defect, not a shrug.

Wipe via the canonical endpoint only — `POST https://console.openova.io/sovereign/api/v1/deployments/{id}/wipe` — and **never wipe a converged env while it retains verification value**: walk everything walkable and commit the evidence before any wipe (§0.5 gate (b) applies to wipes too).

A restart of the API during a wipe needs no new request: the start takes the wipe up again, and a second request meanwhile is answered 409. The record keeps no credential, so the wipe goes on with the keys that the parent's OpenBao still keeps for it (12.6), and with the parent's own mounted access only for a cloud whose wipe a sovereign-admin started with it. Where the access to a cloud was sent with the request or the create and is kept nowhere, the deployment ends `failed`; its `error` names the cloud and the missing field. The record and the work folders stay: ask for the wipe again and send that field. The same request is taken up at most five times.

Only one program removes an installation at a time. It holds a lock on the file `.<id>.removal` beside the deployment records for as long as it works, and the kernel gives the lock back when the program ends, however it ends: after a restart there is no time to wait. A start that finds the wipe of another program that still runs waits for its end: the deployment's `error` then begins `the wipe waits:` and names what runs, and the history says later that the wipe waited. What the other program left counts then; a wipe that it ended stays ended. A wipe or a delete that meets the removal of another program, or a record that such a removal has changed, is answered 409: read the deployment and ask again. Never delete a `.removal` file by hand: it is what keeps two removals apart. The timed clean-up leaves a `failed` deployment alone once a wipe was ordered for it, whatever `CATALYST_JANITOR_DESTRUCTIVE` says: ask for the wipe again.

### 0.7 Flight checklist — wipe, sweep, fire

A flight is one fresh installation. Every flight runs these three steps in this order, through `scripts/sovereign-lifecycle.sh`. Each step fails closed: a step that cannot measure refuses.

1. **Wipe** the standing environment: `scripts/sovereign-lifecycle.sh wipe <id> [fqdn]`. Its capture step saves the cloud-init log (§0.6; when the mothership neither serves it nor answers that it holds none, nothing is wiped, exit 1) and keeps the deployment's variables document at `/tmp/flight/<id>-vars.json`, readable by you only (set `FLIGHT_DIR` to keep it elsewhere). A wipe that converges deletes the tofu workdir, so this copy is the only one the sweep can read. Before a wipe made any other way, run `scripts/sovereign-lifecycle.sh capture <id>`. When the document cannot be kept, the wipe warns and still goes on (a teardown); its sweep and a fire after it then refuse, so a flight keeps the document first (§0.8).
2. **Sweep** the wiped deployment: `scripts/sovereign-lifecycle.sh sweep <id>`. It runs `scripts/flight-sweep.sh` on the kept document, which only reads and lists what the deployment left in the cloud account. Leftovers are listed again every 60 seconds for up to 30 minutes, because the cloud frees quota about 15 minutes after the wipe returns (§0.2). Exit 0 and the line `SWEEP PASS <id> leftovers=0`: nothing is left. Exit 1: leftovers remain; run the wipe again (a partial wipe keeps its tofu state, and the next wipe destroys against it) and sweep again. Exit 3: not measured; no fire.
3. **Pre-flight and fire**: `PREV_ID=<id> scripts/sovereign-lifecycle.sh fire <subdomain> [pool]`. The fire lists the account once more and refuses when `PREV_ID` is not set or that listing is not clean. Then it runs the pre-flight gate of §0.3 on the kept document of `PREV_ID`, never on another deployment's, and only then creates the deployment. Paste the `SWEEP PASS` line into the train manifest next to the `PRE-FLIGHT PASS` line: it carries the leftover count for the gate record.

**Certificate limit.** The Let's Encrypt limit that binds is five certificates for the same set of names in seven days. Rotate the parent domain (`omani.works` ↔ `omantel.biz`, §0.3 step 1) before a fire would reach it.

### 0.8 The flight workflow — `.github/workflows/release-flight.yaml` (the gate: `release-gate.yaml`)

The workflow makes one flight from GitHub: the checklist of §0.7, the fire of a candidate and one gate run. It runs on GitHub's machines in the environment `gate`, which holds two secrets of its own: `CATALYST_MOTHERSHIP_KEY` (the mothership signing key, PEM) and `ACCEPTANCE_PARENT_KUBECONFIG` (the scoped access of FND-079, through which the flight keeps the variables document of the deployment it wipes). The nodes accept the public key of the repository variable `TRAIN_SSH_PUBLIC_KEY` (`gh variable set TRAIN_SSH_PUBLIC_KEY -R openova-io/openova --body "$(cat <key>.pub)"`), unless `TRAIN_PROVISION_REQUEST` carries an `sshPublicKey`. The tools of a run are the workflow's own commit; the candidate is only what is installed.

**One rule orders a flight: everything that can refuse the fire is checked before the wipe.** After the wipe only the end of the wipe, the leftover sweep and the fire of the body stored before the wipe run.

1. **Start it by hand**: `sh scripts/ci-runner/run-push.sh -dispatch release-flight.yaml wipe_existing=<live deployment id> candidate_id=<id> confirm_wipe=<the same live deployment id>`; the candidate is one `release-train.yaml` cut and staged (a flight never cuts). Only `confirm_wipe` holding exactly the id of the deployment it wipes (compared byte for byte, one trailing newline dropped) makes a real flight; any other dispatch (no `confirm_wipe`, an empty one, another id, another case) is a rehearsal: it runs every read and check up to the wipe, says in one line why it stopped, wipes nothing and ends green. The gate is its own dispatch: `sh scripts/ci-runner/run-push.sh -dispatch release-gate.yaml flight_run=<run> env=<label>`. Before anything is wiped, in this order: the job `stage` builds the candidate's release once and the job `sign` signs and attests it (item 7), and the flight's first check is that the candidate's staged artifacts hold the digests `stage` recorded, verify with the release key and are attested (a flight never tests a candidate that cannot be promoted; it still installs from the branch `rc/<id>`); `wipe_existing` is the one live deployment (or, when none is live, the newest failed install of its FQDN); the maintenance window; the standing deployment is seven days old or older; the candidate is verified and its cloud-init size gate passes; the complete fire body is built and has every field the API requires (the SSH key first); the nodes it requests (check FND-G03); the certificate budget of its FQDN; the tools the later steps call; the variables document of the standing deployment is kept; one listing of `scripts/flight-sweep.sh` with it lists the live deployment (the cloud API and its credentials answer), its report reads as the fire reads it, and it leaves the headroom the fire's check 3 needs once the deployment is wiped; the pre-flight checks that need no wiped state pass (§0.3: 1, 2b, 4, 4b, 5, 6, 7 on the candidate's tree); the candidate is not the one the standing deployment follows (its own variables document), unless `stage_exit`; the cloud-init log of every node of the standing deployment that sent one is stored in the artifact `cloudinit-log-<id>` (item 4), or the mothership answers that it holds none (any other answer, or none, also for one node, refuses); and the flight is stored as the artifact `flight-<id>`: the fire body and the variables document, sealed with a key derived from `CATALYST_MOTHERSHIP_KEY`, and both signed with that key. Then the wipe, inside the maintenance window again; its end; the sweep; the fire of the stored body, with its whole pre-flight gate (checks 2 and 3 need the wiped state). A refusal before the wipe ends with the line "Nothing was wiped".
2. **Two flights of one candidate in a row** are made only at the exit of a stage: start the second with `-f stage_exit=true`. It installs the standing candidate again and is not held to the seven days, only when the records on `main` hold exactly one flight of it in a row (a candidate is its commit) and the standing deployment follows it. A third flight of one candidate in a row is refused, and so is a `stage_exit` flight of another candidate, or one whose standing installation no record names.
3. **A failure after the wipe** (the wipe does not end, leftovers remain, the fire is refused), or a wipe call that was not answered 202 and after which the deployment reads wiping or wiped, ends the run red with one line that names the resume call (a wipe call not answered 202 after which the deployment cannot be read names both ways: read its status first): `sh scripts/ci-runner/run-push.sh -dispatch release-flight.yaml resume=true wipe_existing=<wiped id> candidate_id=<id> confirm_wipe=<wiped id>` (without `confirm_wipe` naming the wiped id a resume is a rehearsal too). A resume checks that no deployment but the wiped one is live, that the wiped one is wiping or wiped and the newest of its FQDN, takes the stored flight (only an artifact that a dispatch of this workflow on `main` of this repository stored, whose signature the key verifies; it expires after 14 days; later, install by hand with §0.7), waits for the end of the wipe, repeats the sweep and fires the stored body. When leftovers remain, wipe again first: `scripts/sovereign-lifecycle.sh wipe <wiped id> <fqdn>`. A resume builds nothing: its release work is in item 8, **A resume**.
4. **After the fire**, the job `ready` waits for the deployment to be ready. When it is not, the job stores its cloud-init logs as the artifact `cloudinit-log-<new id>` before anything can wipe it, and names the next flight, which replaces the failed install. The artifact holds the files of this deployment only: `<id>-cloudinit.log.sealed` (the log of the node that sent last), one `<id>-cloudinit-<node>.log.sealed` for each node that sent a log, and, when a node is known, the record `<id>-cloudinit-nodes.txt`: one line for each node whose log is kept and for each requested node without one (`<region>-cp<N>`: a control plane whose log never arrived, the first place to look; `<region>-w<N>`: a worker, which sends none). A wipe by hand (`scripts/sovereign-lifecycle.sh wipe <id>`) keeps the same files, not sealed, in `docs/sessions/<date>/prov-diagnostics/`. **A cloud-init log artifact is sealed** (a workflow artifact of this public repository can be downloaded by anyone signed in) with the key of the flight's other files and kept 7 days. Open it with the mothership key: `gh run download <run> -R openova-io/openova -n cloudinit-log-<id>`, then `CATALYST_MOTHERSHIP_KEY=<the key, PEM> scripts/sovereign-lifecycle.sh unseal <id>-cloudinit.log.sealed /dev/shm/<id>-cloudinit.log`, and the same for the file of a node. When it is ready, the job fails until the gate's region kubeconfigs name it. They are secrets of the environment `gate`, which win over repository secrets of the same names. Set each in two steps, `a` for `ACCEPTANCE_KUBECONFIG_A`, then `b` for `ACCEPTANCE_KUBECONFIG_B`. First fetch it into memory and check it is not empty: `f=/dev/shm/kc-a; (umask 077; scripts/sovereign-lifecycle.sh kubeconfig <new id> a > "$f") && test -s "$f"`. Only when that exits 0, set the secret from the file and delete it: `base64 -w0 "$f" | gh secret set ACCEPTANCE_KUBECONFIG_A --env gate -R openova-io/openova; shred -u "$f"`. Then re-run the failed jobs of the run: nothing is wiped or fired again, and the gate runs with the deployment, the wiped one, its leftover count and the pre-flight numbers the fire printed.
5. **No schedule**: no workflow fires on a timer. A flight is started by hand (item 1), but for the one of a night, which the runner starts and which wipes nothing (§0.10).
   **Whose installation it is.** The installation of a flight is owned by the gate's own mailbox, never by a person. It is a mailbox that belongs to the gate alone. The runner reads its address from `/dev/shm/ownci-train/owner-mailbox` on the check machine and hands the flight nothing else of the file (§2.32; the file must lie there before the dispatch, beside the mothership key and the parent kubeconfig). The file is the base64 of one JSON object: `address`, `imap` (`host:port`), `password`, `folder` (the folder the sign-in codes are filed in, `INBOX` when no mail rule files them elsewhere) and, when wanted, `user`. Part two refuses a file without `folder` before it asks for a mail. Without the file, or when it names no address, no password of one line or no mail server, the dispatch does not start; nothing was wiped or created. Either part of the gate reads the same file again before its first job and refuses it in the same words: correct the file and dispatch again. A whole run of the gate (no `part`) does not need the file. The address appears in no log, summary or output. The flight's last job shreds the file with the parent kubeconfig, unless the gate of the flight follows (also after a rehearsal: put it there again).
   By hand, `scripts/sovereign-lifecycle.sh` takes the owner from the one variable `SOVEREIGN_OWNER_EMAIL`; not set, it is the script's own default, as before. **What another owner created:**
   - The mothership's list shows every owner's deployments to this session, so `standing`, `target` and the pre-flight still see and count an installation of another owner, and refuse beside it.
   - Its own routes (its state, its cloud-init log, its kubeconfigs, its wipe) answer that owner alone, with 404 to every other. A flight whose `wipe_existing` names it therefore stops before the wipe at the step of the cloud-init log. Nothing is wiped.
   - So the change to the gate's owner is made once by hand with §0.7: `wipe` and `sweep` with the variable of the owner who created the installation (not set for the script's default), then `fire` with `SOVEREIGN_OWNER_EMAIL` set to the gate's address. A resume of a flight that another owner stored is refused by the create call in the same way.
6. The fire resets no ledger: the acceptance of a flight is the record of the job `gate`.
7. **A release is built once, before its flight, and promoted by digest; a release exists only when the job `publish` is green.** Every refusal is `tools/guards/cmd/release-publish`. The version is `1.<yyyymmdd>.<hhmmss>` of the candidate's cut (`20261120T060000Z-4be7a11` is `1.20261120.60000`), so one candidate is one version. A staged candidate and a release carry the same release-key signature, so the signature marks no release: a release is what the release paths (`openova-io/release`, `openova-io/provider-packs`) hold under a version tag, which only a promotion after a passed verdict writes.
   - **`stage`** (after `cut`, before the flight; `packages: write`): when `ghcr.io/openova-io/release-candidates/catalyst-bom:<id>` is not there, it builds the release of the candidate's commit once (`scripts/release-tool release-build`, channel `stable`, the candidate's version; the cut has run the same builder over the same commit before it published anything, `--before-publish`, so a chart, image or package that does not exist refused the cut), refuses a chart or image of it that does not verify with the release key (`release-key-resign list` and `verify`: `release-key-resign.yaml` has run green on `main` once after the last rotation, §2.16), and pushes into the candidates repository, apart from the releases, the provider packs, the kit and last the bill of materials under the candidate's own tag: the candidate id `<id>` of `rc/<id>` as it is (`ghcr.io/openova-io/release-candidates/catalyst-kit:20261120T060000Z-4be7a11`; provider packs at `…/release-candidates/provider-packs/<cloud>`). A candidate never gets a version tag and is never pushed into `openova-io/release` before its verdict. A candidate staged before (a `stage_exit` flight, a candidate given again, a resume, a re-run) is never built again. Its image list alone is built again from its commit while the staged one is not signed, and `record` compares the two: a difference stops the job before anything is signed and names the first line that differs. Then the list was changed after it was staged, or the scripts of `main` that write it have changed since: cut a new candidate. It records the digests of everything pushed as outputs of the run and in its summary.
   - **`sign`**: one leg per staged artifact that does not verify with the release key yet or has no attestation, through the shared signing action, which signs and then attests; skipped when all verify and are attested. The train attests every artifact it stages: each provider pack, the kit and the bill of materials. An attestation is the tag `sha256-<hex>.att` beside the artifact (keyless on GitHub's runners, with the release key on the repository's own runner, so `release-publish` holds that it is there and, after a copy, that the release holds the candidate's digest of it; it does not verify who attested). **An artifact without its attestation is not ready at every step**: `record` lists it as not attested (`unattested=`, and its leg of `sign`), and the flight's check and `publish` refuse it with a sentence that names it and the missing tag.
   - **The flight**, before its wipe (on a resume, before its fire): the bill of materials and the kit at the candidate's tag hold the recorded digests, and every staged artifact verifies with the release key and is attested; else no flight, and on a flight nothing was wiped. Its summary lists the digests.
   - **`publish`** runs after `verdict` and **builds nothing**. It refuses unless every `required` check of the verdict of the records on `main` is green and every one proven in the cloud is green on a pair of records of this candidate, and unless the flight's check holds still. Before its first write it refuses a version tag `<path>:<version>` that holds another digest (a published version never changes). Then for the provider packs, the kit and last the bill of materials: it copies the recorded digest from the candidates repository to the release path by digest (`oras cp`, no tag) with its signature and attestation (the tags `sha256-<hex>.sig` and `.att` that cosign 2.4.1 writes beside what it signs; they are no OCI referrers, so `oras cp -r` would not carry them), refuses unless the copy is there, verifies with the release key at `ghcr.io/<path>` and its tag `.att` there holds the candidate's attestation, and only then sets the version tag and reads it back. Last it moves the tag `stable` of `openova-io/release/catalyst-kit` and then of `catalyst-bom`, only when both verify with the release key at the origin and every artifact of `release.yaml` is there by digest; otherwise it names each one missing and the channel stays where it was. A second run for the same candidate copies, signs and moves nothing. Copying the closure into an origin that does not hold it is the closure copy of plan entry SOV-230.
8. **When the release work of a run stops.**
   - **The build or the push of `stage` fails** on a flight: nothing was wiped (the flight did not start). A resume never builds (next item). Read the step that refused. A reference that cannot be resolved or a chart or image that does not verify (run `release-key-resign.yaml`, §2.16) is repaired on `main`, then a new flight is started. A push that failed on the network: re-run the failed jobs; a tag that holds the digest already is left. A push refused because a tag of the candidate holds another digest means an earlier run pushed part of a build that differs from this one: a candidate tag never changes, so start a new flight with a new cut (no `candidate_id`).
   - **A resume** (`-f resume=true`: its flight wiped the environment, and the environment stays wiped until a fire) builds nothing. `stage` reads the candidate that its flight staged and checked before the wipe again, `sign` runs only for what does not verify or has no attestation, and the flight checks the staged digests again before the fire. A resume of a candidate that was never staged is refused by the step `Staged before` of `stage` with one sentence, before anything is built: no check passed on it before the wipe, so it cannot be promoted, and a resume does not spend the build (up to 180 minutes) on it. Then nothing is installed; the person installs by hand with §0.7. When a leg of `sign` fails or the check refuses on a resume, nothing is installed either: repair what the refusal names and run the same resume again (it signs and attests what does not verify or has no attestation), or install by hand with §0.7.
   - **A leg of `sign` fails**: re-run the failed jobs; a new dispatch of the same candidate builds nothing and signs and attests only what does not verify or has no attestation, so a leg that stopped between its signature and its attestation is attested then.
   - **`publish` stops between two steps** (a copy, a signature, a version tag): re-run the job. It reads every version tag back: one that holds its digest, verifies and holds the candidate's attestation is left, the others are copied and tagged again; a version tag is set only after its copy verifies, so it never names an unverified copy. A refusal that a version tag holds another digest wrote nothing in that run: find what wrote that tag before anything else.
   - **The channel stops between its two tags**: the refusal says `the channel stable is apart` and names both; re-run the job: it reads both tags back and moves only the one behind.
   - **A candidate whose verdict failed** keeps its artifacts in `openova-io/release-candidates` under its tag `<id>`, signed and never copied into the release repository; a later flight of it reuses them. **Nothing cleans the candidates repository: no retention rule and no cleaner exist, and one is owed.** Until then a person may delete by hand, in `openova-io/release-candidates`, the versions tagged with a candidate `<id>` and their tags `sha256-<hex>.sig` and `.att`, for a candidate that no release carries and no flight or resume will use again (a failed verdict, a superseded cut). Never delete a candidate whose digests a release carries (a version tag in `openova-io/release` or `openova-io/provider-packs` holds the same digest): a re-run of `publish`, and its repair of a signature or attestation missing at the release, copy from it.
   - **Two builds of one commit** (measured 2026-12-04 on the repository's own runner, two runs of the hand-over scenario at one commit): `release.yaml` and the kit were byte for byte the same; only the bill of materials' digest differed, because the scenario pushes it with `oras push` (`tests/hermetic/handover/handover.sh` line 386), which writes the time of the push into the manifest (`org.opencontainers.image.created`). `release-publish` writes the bill of materials without a time. What can still differ between two builds at two times: the builder resolves every chart, image and Crossplane package to a digest at its registry when it builds (`core/cmd/sovereign-ops/internal/releasebuild/build.go` lines 218, 230 and 231), so a tag that moved in between gives another `release.yaml`. The promotion by digest makes this irrelevant for publishing; it is not repaired.

**The standing rules of a wipe and a fresh install, and where the flight holds each:**

| Rule | Held by |
|---|---|
| Node start-up data at most 32 KiB on each cloud; never compressed. Each control-plane surface is written plain and stays at most its ceiling in `tools/guards/cmd/first-boot-size/ceilings.txt`, at two regions and at six; a ceiling is lowered by whoever makes a surface smaller and raised only by a change whose body names an accepted decision record that unfreezes `first-boot-size` | Checked: the job `cut`, the cloud-init size gate on the candidate (`scripts/cloudinit-size-check.sh both`), before anything is wiped; the guard `first-boot-size` in tree-guards, and its ratchet in the frozen-paths job of every pull request |
| Two certificates per install (one per region, one name set), five per name set in seven days | Checked before the wipe: `sovereign-lifecycle.sh certs` counts the deployments of the FQDN in the last seven days and six hours on the mothership's list. A deployment whose record was deleted there is not counted |
| The standing environment is down only 22:00 to 06:00 Muscat time, and from Friday 00:00 to Sunday 06:00 | Checked: `rules window`, in `cut` and again just before the wipe; a wipe starts only when the next five hours fit. A resume fires into an environment that is down already and is not held to it |
| The bastion is never touched | Checked by construction: the only destructive call is the wipe of the deployment `target` names from the mothership's list (the bastion is no deployment), and the lister never counts the bastion's address as a leftover. The workflow has no cloud credentials of its own |
| Canonical create and wipe endpoints only | Checked: the self-test case `canon` reads every line of the lifecycle script and fails when one makes a write call (a method POST, PUT, PATCH or DELETE in any form, a request body, a changing `kubectl` verb) other than the create and the wipe, or when the workflow makes one itself |
| No NodePort | Documented: the workflow creates no Kubernetes object; the charts it installs are held by `scripts/check-no-nodeports.sh` |
| Debug before wipe: read the cloud-init log of a failed install first | Checked: before every wipe of the flight the log is stored as a sealed artifact, or the mothership answers that it holds none; any other answer (none, 401, 403, 5xx) refuses the wipe. The job `ready` stores the log of an install that is not ready the same way |
| One environment at a time; sweep 0 leftovers; the cooldown after the wipe; quota | Checked: `target`, the sweep, pre-flight checks 2, 3 and 3g in the fire; the headroom projected before the wipe |
| No fire while CI runs or a roll of the parent's engine is pending | Checked: pre-flight checks 4, 4b and 5, before the wipe and again in the fire (a refusal there names the resume) |
| Database dumps verified before the wipe; the marketplace restored and walked in a browser after it | Documented only: the operator does it before the dispatch and after `ready` |
| No retry call; zero hand changes on the new Sovereign; nothing re-pushes the candidate's image tags | Documented only: the workflow calls no retry endpoint and changes nothing on the new Sovereign |


---

### 0.9 How a candidate is judged: two installations, each in two parts, one record each

A candidate is judged on **two different fresh installations** (`scripts/acceptance-gate.py`, pass rule 1). Each gives **one** record in `docs/ledger/acceptance/`, whatever the number of runs it took.

The cutover of an installation ends by deleting the parent's access to it. What only that access can read must be read before; what the cutover is for can be seen only after. So the flight can ask for a pause before that step (`releaseAfterHours` in `TRAIN_PROVISION_REQUEST` of `release-flight.yaml`, the one place of the number), and the gate then judges in two parts. **Today the request does not name it: a flight asks for no pause and the gate judges in one whole run.** The value, 14 hours, goes in together with the values of `part` (the order of the merges, below). From then on:

| | Part one | Part two |
|---|---|---|
| When | inside the pause: the chain's state is `held` | after it: the cutover goes on by itself and ends |
| Where, with what | a Job on the parent, with the access it still has; the outside dials and the zero-change plan on the check machine | the check machine, signed in as the owner; no login to the installation that works |
| Judges | the checks with `part: one` (or no `part`) and `both` in `docs/ledger/gates.yaml` | the checks with `part: two` and `both`, and every check that needs an installation of an age |
| Leaves | a **partial record** `<env>-<run>.partial.json`, sealed in the flight store: never committed, never counted, no verdict | the **one record**, committed PASS or FAIL when the cutover is complete |

1. **Part one.** Dispatch the line the flight prints when its job `ready` ends (it carries `part=one`). It waits up to 180 minutes for `held`, runs, and seals. It must end **three hours before the pause does** (`PART_ONE_MARGIN_MINUTES` of `scripts/gate-parent-job.sh`, the longest life of a session the gate mints). The run's result is `PARTIAL`. The seal is one digest over the finished record and the last step of part one, after every row is in it; part two takes exactly those bytes.
   The parent kubeconfig is gone from the check machine before the gate reads anything: the first job of either part shreds it once the store is accepted. Only a dispatch that is refused, or cancelled before that job ran, leaves the file; send it again, or shred it by hand. A part one that ended before its suite began (a checkout failed) keeps the flight store and the mailbox file: the runner plays it a second time by itself, or lay the parent kubeconfig down again and dispatch it again. Once it has begun, a part one that does not seal ends the store, and another `part=one` is refused at once. The same holds when its run was killed (a restart of the runner, the limit of 12 hours) and the store still stands: the store holds the time it began (`part_one_began`), and the first job refuses. One installation is judged once: shred the two files the refusal names, end the store (`ownci flight end`) and fly again. Part two needs no parent kubeconfig and is not given it.
   In a flight the copies of the logins that the gate writes lie in memory too (`/dev/shm/ownci-train/run/gate`), never on the machine's disk.
2. **Part two.** A night starts it by itself (§0.10). For a flight by hand: dispatch the same line with `part=two`, from 240 minutes before the end of the pause on (earlier is refused and changes nothing) and **within 72 hours of the flight's hand-over**: the logins and the mailbox file lie in the memory of the check machine, and the machine shreds them after those 72 hours and says so (`ownci flight expire`, run by its own timer every 2 minutes, `poll.sh`, and at the start of every workflow). Part two is then refused before any job ("is missing") and the installation is not judged; `ownci flight end` frees the store for the next flight. A restart of the machine loses everything at once. A late part two is dispatched late: the job itself cannot wait longer than its 9 hours. It waits up to 7 hours for the end of the cutover, judges it, joins both parts and commits the record. The flight store, the logins in it and the mailbox file are shredded at its end, whatever its result. Only a part two that ended before it opened the sealed record (a job before it failed or was cancelled) keeps them: dispatch it again. **A part two whose run was killed is dispatched again too**, also after it opened the record: it only reads and judges, so a second one changes nothing in the installation, and refusing it would lose the installation. The record is still one: if the killed run had committed it already, the second run stops before its own commit ("is there already"). Part two runs on the check machine of the flight, where the store lies. Between the parts no other flight can start: the store is this flight's.
3. **A check judged in both parts passes only when it passed twice.** A check that neither part can judge is in the record as not measured with its reason, never as passed. The joined record is refused when part two judged no check, any result of part one got better, a check, step or journey is missing, or any other field of the run differs.
4. **`discovery=true` with `part=one` or `part=two` is refused**: a discovery run never seals and is never committed, and the installation would be lost with it.
5. **The question whether the old logins are refused** needs the API address of the installation to answer the check machine. An installation admits only listed addresses there, and check NET-G02 passes only when the check machine is in no list. So today that question ends as not judged, never as passed.

6. **A check that needs an age is waited for.** CMP-G27 (the workloads older than 25 hours) and INF-G11 (a finished nightly scan) cannot be answered by a fresh installation, and the pause is never long enough for them. Such a check states the age it needs in its own code (`NeedsAge`, 30 hours for both), not in the manifest. Part two judges it, with what the owner reads in the console; the manifest cannot give it to part one. Part one writes the time at which the installation has the greatest of these ages into its record and the flight store (`part_two_from`), counted from the creation of the installation's youngest region, or from its own start when the creation of one was not read. A read that gets no answer is not a finding: part two then reads the check once more, whole, and the step says why (`first_reading`). An answer that is wrong stands at once. A `part=two` before that time is refused with the time and changes nothing: dispatch it again then, inside the 72 hours. The check is never skipped and never passed for its youth. The gate runs it in a whole run too: there it fails on an installation that is too young, and its reason says what was not there yet.

**The order of the merges.** 1. The workflow, the runner and the readers of this section (FND-656), alone: nothing changes for a run without a part. After it the check machines get the new runner release, which knows the marks `unless-part-two`, `unless-whole` and `address-only` (program and list are one release: never copy the list to a machine by hand). 2. The pause itself and part two of the suite, joined: SOV-718, SOV-719, SOV-728, FND-657 and SOV-727. 3. When the parent and the release run that code: the values of `part` in `docs/ledger/gates.yaml` and `"releaseAfterHours": 14` in the request of the flight, together. The self-test of `scripts/gate-parent-job.sh` refuses one without the other. Until step 3 a flight is judged in one whole run, as before.

**What ends without a record, and what then:**

| What the run says | Meaning | Then |
|---|---|---|
| `NOT MEASURED`, part one: the pause is over, ends within three hours, or the cutover is complete | part one came too late | this installation is not judged: the next flight |
| `NOT MEASURED`, part one: the installation recorded no pause | the parent or the release does not know `releaseAfterHours`: the parent lets go at once, and part one did not start | the same; first bring the parent and the release to one that knows it |
| `NOT MEASURED`, part one: the recorded pause is not the hours of the create request, or its record cannot be read | the installation does not do what it was asked; with an unreadable record its cutover fails at the release | read the record `releaseHold.*` in the status ConfigMap; a fault of the product |
| `NOT MEASURED`, part one ended too late | it ran into the three hours before the end of the pause; nothing is kept | the same |
| `NOT MEASURED`, part one: failed or halted at a step, or not ended | the cutover never reached its pause | read the step's log; the installation is a failed one |
| `NOT MEASURED`, part two: `failed`, `halted` or `not-ended` | the cutover did not end complete after the pause | the same |
| `no owner session is made: ...`, part one or a whole run | the ConfigMap `catalyst-system/sovereign-fqdn` could not be read, or its key `orgEmail` names no address; the gate signs in for nobody else, so nothing was judged | read that ConfigMap: its value is the owner address of the create request (§0, "Whose installation it is"); dispatch again when it is there |
| part two is refused: `Too young`, or `part two may start from <time> on` | a check of part two needs an older installation | nothing was judged and nothing changed: dispatch the same line from that time on |
| FAIL without a record, part two | the sealed record is not the one part one wrote, is of another installation or candidate, or the joined record does not carry it on | read the lines that begin `joined:` or `unseal:`; nothing is committed |

A FAIL record of a complete cutover **is** committed and counts, like any other. An installation without a pause (no `releaseAfterHours`, or 0) is judged in one whole run: leave `part` out. A whole run of an installation that pauses is refused by the job `store` of `release-gate.yaml`.

### 0.10 The night: one installation from zero, judged, counted and removed

A check round of a pull request leaves tests out to be short. Once a night the repository's own runner makes one installation from zero with the newest release candidate, takes it through its cutover, runs the whole gate on it, counts by name each red test a round had left out, and removes the installation. `ownci night` (`scripts/ci-runner/ownci/night.go`) keeps one record of the night on the first check machine, `/var/lib/ci/night/current.json`; every poll (`poll.sh`, 2 minutes) reads it and starts the next step: `release-flight.yaml` with the input `night`, then `release-gate.yaml`, then `release-night-end.yaml`. When the request of the flight names a pause before the release (`releaseAfterHours`, §0.9), the gate comes twice: `part=one` inside the pause, and `part=two` by itself once it may start; the night's result is the record of part two. No workflow has a schedule. A night is one of the two fires of a day (§0.4).

**What it may remove.** The flight of a night wipes nothing. It gives the installation the mark `nightly-<id of the night>` as its organization name, 48 random bits of it new each night. `release-night-end.yaml` asks `ownci night may-remove`, which reads the deployment at the mothership and allows its removal only when its id, its whole name and its whole mark are those of the record. A name or a mark that only begins the same is refused, and so is every installation the configuration names as standing. Nothing else is ever removed.

**When no night starts.** As long as the record of a night is there, whatever its state, no other one starts. Should the record be lost: the flight stops before it creates anything when the mothership holds any live deployment the configuration does not name, or a failed one with the mark of a night.

| `ownci night show` says | What stands | What to do |
|---|---|---|
| `started`, `firing`, `installing`, `installed`, `judging`, `removing` | a step runs or waits; `/var/lib/ci/night/log` says for what (a key that is not laid, a release chain) | nothing, or lay the key |
| `paused`, `judging-two` | part one of the gate is sealed; part two starts at `part_two_from`, or runs | nothing. A part two that was killed is started once more. When two end without a record, or none answers within 72 hours of the hand-over (its logins end then), the night is `failed` and says why |
| `judged`, not PASS (`UNKNOWN`: no required test ran) | the installation, until the next night is due and at most 24 hours after its night began (judged in two parts: after its judgment), also when `/etc/ownci/night` was taken away; each poll says until when | repair what is red from it; it is then removed |
| `failed` | the installation, for as long as it takes | read its first-boot log (§0.6; the call `GET /api/v1/deployments/<id>/cloudinit-log`), then `ownci night log-read -night <id> -by <name>`: the next poll starts its removal. Its log is stored sealed in `/var/lib/ci/night/logs/` before that |
| `released` | an installation whose cutover ended: the parent holds no credential of it and cannot wipe it | its owner removes it (§2.17), then `ownci night owner-removed -night <id> -by <name>`: the next poll lists the cloud and closes the night when nothing is left |
| `null` | nothing | the next night starts from its hour on |

A night whose cutover ends well always ends as `released`. Until its owner has removed it, no other night starts.

**Set it up**, once, on the first check machine:

1. Write `/etc/ownci/night`, one `<word> <value>` per line: `hour <0-23>` (UTC, the hour from which the night of a day may start), `domain <parent domain>` (one line for each; the one with the fewest fires in seven days is taken, never one with four), `standing <whole name>` for **each** installation that stands beside the nights, `keep-address <address>` for each public address that belongs to none of them, and, when the mothership knows no numbered name yet, `number-from <n>`. A line it does not know stops the nights and the removal, as the file names what must stay; each poll says so and names the night. **To stop the nights, take the file away**: no new one starts, and the one that is there is still ended by its record: its next steps run, a red installation is removed at the end of its 24 hours, and a `failed` or `released` one waits for the word of the table above and says so in the runner's log at every poll.
2. Name the deployment that was removed last; the sweep before a fire reads its variables document: `ownci night seed -deployment <id> -from <its vars.sealed>`. Later nights do this by themselves.
3. Before each night, lay `mothership-key`, `parent-kubeconfig` and `owner-mailbox` in `/dev/shm/ownci-train`, as for a flight by hand (§0.8). The last step of a night shreds them: `mothership-key`, which can remove an installation, lies there through the gate and the 24 hours of a red one, and at most 72 hours (`ownci flight expire`). Without one of them the step waits and says so; lay it again for the removal too.

**The count.** `ownci night counts` prints a line for each night that was judged: the date, the candidate, the verdict, how many required tests were red, how many of these a round of a pull request had left out, for how many that is not known, how many required tests did not run (`not-run=`), the names of the tests left out, and the names of those that did not run. **A night in which no required test ran is `UNKNOWN`**, whatever the gate's record says (a failed discovery skips every test): its numbers are `-`, it is never a green night, its installation is held like a red one, and the next count starts from the night before it. A test is left out by a round when `docs/ledger/gates.yaml` does not run it on the local pack, or when the last round of one of the pull requests since the night before did not run the local pack. `unknown` means that the ledger of such a round is no longer on the machine, or that the night before did not run the test; it is never counted as left out. `history/<id>.json` holds the pull requests of each name.

**The variables document was not kept.** The flight says so in a warning, and the removal stops before its wipe, because its sweep could not run. Keep it by hand as §0.7 step 1 does, seal it, and hand it over with `ownci night keep-vars -night <id> -from <vars.sealed>`; it is taken while the night is `installing` or `failed`.

### 0.11 The standing installation that follows main

One installation takes each release in place, and the gate's user walks run there. Nothing is wiped or created for it. After a cut, `release-train.yaml` stages and signs the candidate; the next poll of the repository's own runner starts `ownci standing follow` on the machine of the release chains (`scripts/ci-runner/ownci/standing.go`). It dispatches `foundation-gate-standing.yaml` three times, each only after the one before is green:

1. `step=update`: the candidate is verified, the installation's own mirror takes its content, region B is moved and then region A by the upgrade engine, and both regions are checked. A candidate that does not come up is rolled back by the engine.
2. `step=gate`, twice: the gate with its user walks. Each writes one record to `docs/ledger/acceptance/`.

Only the newest staged candidate is taken; the ones between are contained in it.

**The record.** `ownci standing show` prints `/var/lib/ci/standing/STANDING.md`: the candidate and commit the installation stands on, the state, the reason, and what a person does. After a green round it also says how many merged tasks are not yet deployed there and how many not yet validated. `standing.json` is the same for a program, `history.log` has one line per change, `log/` the log of each step.

| State | Meaning | What a person does |
|---|---|---|
| `following` | it takes the next candidate by itself | nothing |
| `updating`, `gating` | a step runs | nothing; `ownci standing stop -reason <why>` lets that step end and starts none after it |
| `held` | the next candidate needs a person first: a commit on the way names a step for a person, the candidate does not contain the commit the installation stands on, or that commit is unknown | do the step, then `ownci standing done -commit <sha> -note <what was done>`; the reason names each commit |
| `stopped` | a step was not green, its run died, or a person stopped it. No later candidate is taken | read the log and the installation, then `ownci standing resume -stands-on <the candidate it runs> -reason <why it may go on>` |

A red gate stops the following as a red update does. The installation then stands on that candidate, and the record says so. So does a set-up step that failed or a disk that was full: other workflows are played again after these, this one never. A record that cannot be written starts nothing (`STOP: the record ... cannot be written` in `follow.log`): make room, then read `show`.

**A change that needs a hand.** A pull request whose change needs a person before or after the upgrade says so in its text, one line per step: `Hand-Step: <what to do>`. In doubt the update is held: the words "hand step" hold it wherever and however they are written (in a list, a checkbox, a table, backticks, a sentence), and so do a text on what to do before or after an upgrade, update, roll-out, release or deployment, manual steps and upgrade notes. A line that says `Hand-Step: none` and nothing else clears such a text, but never a step that is named. A hold costs one look and `ownci standing done`. The text of the pull request and the message of its commit are both read, for every commit between the two candidates. When GitHub does not give the text, nothing starts and the next poll asks again.

**Begin** (once per installation, on the machine of the release chains):

1. The installation has completed its cutover and runs a staged candidate. The parent of the installation runs the Job of the gate (`execution: parent`).
2. Put its three kubeconfigs, base64, into `/dev/shm/ownci-train/standing/` as `kubeconfig-a`, `kubeconfig-b` and `parent-kubeconfig` (folder 0700, files 0600, root). The parent's is the scoped login of the gate (the ServiceAccount `acceptance-gate/gate`), never an administrator's. These three stay as long as the following lasts, and every job of that machine could read them, as it could any file there: when the following ends for good, `shred -u` them. The copies of a run are in memory too and are shredded after each job. The three are in memory: after a restart of the machine put them there again, otherwise the next step does not start ("is missing") and the following stops.
3. `ownci standing begin -env <label> -candidate <the candidate it runs>`.

**Before anybody else changes that installation** (a flight that wipes it, an upgrade by hand): `ownci standing stop -reason <why>`, and wait until `show` says `stopped`. A dispatch of `foundation-gate-standing.yaml` by hand is refused until then, and while another run holds the lock. After a new installation: stop, then `begin` with the candidate it was created from.

## §1 — Fresh provisioning

> **⚠ ALTERNATE-PROVIDER PATH (Hetzner).** The canonical provisioning substrate is **Huawei kom4dc — see [§0](#0--provisioning-on-huawei-kom4dc-canonical-substrate)**, whose protect-list, quota gates, pre-fire sequence, and fire-cadence cap are mandatory for every live fire. This section documents the Hetzner wizard path and is retained for the alternate-provider case only. Do NOT execute these mechanics against the Huawei estate.

Operator-level procedure for provisioning a new Sovereign end-to-end via the wizard at `console.<sovereign-fqdn>/sovereign`. Read with [`ARCHITECTURE.md`](ARCHITECTURE.md) (the architectural contract).

### 1.1 What you get

A new **Sovereign** — a self-sufficient deployed Catalyst — provisioned on Hetzner from Catalyst-Zero. At the end:

- k3s cluster on Hetzner Cloud servers in your chosen region
- Cilium CNI + Gateway API ingress, Flux GitOps reconciler, Crossplane day-2 IaC
- 11-component bootstrap kit reconciling cleanly: cilium → cert-manager → flux → crossplane → sealed-secrets → nats-jetstream → openbao → keycloak → gitea → powerdns → bp-catalyst-platform
  - (bp-spire was removed by founder PR [#665](https://github.com/openova-io/openova/pull/665); canonical workload identity is now Cilium WireGuard + K8s SA TokenReview. `platform/spire/` retained as opt-in; re-introduction roadmap TBD-V29 [#2055](https://github.com/openova-io/openova/issues/2055).)
- Reachable URLs: `console.<sovereign-fqdn>`, `gitea.<sovereign-fqdn>`, `harbor.<sovereign-fqdn>` (TLS via cert-manager + Let's Encrypt)
- Initial sovereign-admin in Keycloak's `catalyst-admin` realm
- catalyst-provisioner has zero ongoing connection to the new Sovereign — Phase 1 hand-off complete

### 1.2 Pre-flight checklist

Walk these top to bottom. The wizard fails fast on missing prerequisites, but most are not visible to the wizard.

**A. Hetzner Cloud project + API token**

| Item | Required | Where |
|---|---|---|
| Hetzner Cloud project | Yes — separate project per Sovereign | https://console.hetzner.cloud → Projects |
| API token | Read **and** Write | Project → Security → API Tokens → New Token |
| Token storage | 1Password vault `OpenOva — Production`, item `Catalyst — Hetzner Cloud token (<sovereign-fqdn>)` | Tag `rotation:per-sovereign` |
| Rotation policy | Rotate on leak, on decommission, or every 12 months | See [`SECURITY.md` §11](SECURITY.md#11-rotation-cadence-and-operator-procedures) |

The token is sent once through the wizard, used by `catalyst-api` for the OpenTofu run, then redacted from the persisted deployment record. It is **not** copied to the Sovereign cluster.

**B. SSH public key**

Generate fresh if you don't already have a sovereign-admin keypair:

```bash
ssh-keygen -t ed25519 -C "sovereign-admin@<your-org>" -f ~/.ssh/sovereign_admin -N ""
```

Paste the **PUBLIC** half (`*.pub`) — a single unbroken line starting `ssh-ed25519 AAAA...`.

**C. Pool subdomain reserved**

The OpenOva pool zones are `omani.works`, `omani.homes`, `omani.rest`, `omani.trade`, `omantel.biz`. Pick one and pick a subdomain (e.g. `t42`). PDM `/v1/reserve` checks availability; on commit it (a) creates the per-Sovereign PowerDNS zone, (b) writes the canonical 6-record set, (c) updates the parent-zone NS delegation via the Dynadot registrar adapter.

**Forbidden test domains** (per [`DOD.md`](DOD.md)): `openova.io`, `omantel.openova.io`, `Nova Cloud`, `eventforge.io`.

**D. DNS pool registered + Dynadot credentials**

| Item | Required | Where |
|---|---|---|
| K8s Secret `dynadot-api-credentials` | Namespace `openova-system`, keys `api-key`, `api-secret`, `domain` | `kubectl -n openova-system get secret dynadot-api-credentials` |
| PDM running | `kubectl -n openova-system get deploy pool-domain-manager` shows `1/1 READY` | — |
| PDM healthy | `kubectl -n openova-system exec deploy/pool-domain-manager -- wget -q -O - http://localhost:8080/healthz` returns `{"status":"ok"}` | — |

**E. GHCR pull token**

Cloud-init creates `flux-system/ghcr-pull` Secret on the Sovereign cluster from the catalyst-api Pod's `CATALYST_GHCR_PULL_TOKEN` env var (sourced from K8s Secret `catalyst-ghcr-pull-token`).

| Item | Required | Where |
|---|---|---|
| Token type | Fine-grained personal access token, scope `packages:read` on org `openova-io` | https://github.com/settings/tokens?type=beta |
| K8s Secret | `catalyst/catalyst-ghcr-pull-token`, key `token` | `kubectl -n catalyst get secret catalyst-ghcr-pull-token` |
| Rotation policy | Yearly | See [`SECURITY.md` §11.1](SECURITY.md#111-ghcr-pull-token-catalyst-ghcr-pull-token) |

**F. PowerDNS pool zones bootstrapped**

```bash
kubectl -n openova-system exec deploy/powerdns -- \
  pdnsutil list-all-zones 2>/dev/null | grep -E '^(omani\.(works|homes|rest|trade)|omantel\.biz)$'
```

If any line is missing, see [`ARCHITECTURE.md`](ARCHITECTURE.md) §8.9 (PowerDNS deployment shape — per-Sovereign zone model).

**G. bp-* charts published at target version**

Confirm the bootstrap-kit OCI artifacts exist before provisioning (target version is published in `clusters/_template/bootstrap-kit/*.yaml`).

**H. subchart-guard CI green**

```bash
gh run list --workflow=blueprint-release.yaml --limit 5 \
  --json conclusion,headBranch,event --repo openova-io/openova
```

Every recent run on `main` must show `"conclusion": "success"`. If any fails, do not provision; fix CI first.

### 1.3 The 7-step wizard

The wizard's canonical step order (from `STEPS` in `products/catalyst/bootstrap/ui/src/pages/wizard/WizardPage.tsx`): **Org → Topology → Provider → Credentials → Components → Domain → Review**.

| Step | What it captures | Notes |
|---|---|---|
| 1. Organisation | Org profile: name, industry, size, HQ, compliance frame | No email or domain here — captured at Step 6 |
| 2. Topology | Regions, building blocks, HA toggle, CP + worker SKU, worker count | Per #176 SKU pickers driven by `PROVIDER_NODE_SIZES[provider]` |
| 3. Provider | Hetzner (today); AWS / GCP / Azure / OCI / Huawei design-only | |
| 4. Credentials | Provider API token + project ID, SSH public key | Validated read-only via `POST /api/v1/credentials/validate`; token redacted from SSE stream |
| 5. Components | Single flat marketplace card grid (#162) with family chips + search + product-family chip filter | Per #175 dependency-aware cascades pull transitive deps automatically (BGE → the whole CORTEX family; Harbor → cnpg/seaweedfs/valkey). The Specter → CORTEX example this row used to give is gone with the card — UAT row W5 / #6183, no `bp-specter` to install; the `familyRequires` mechanism it used is retained for #6318 |
| 6. Domain | Pool subdomain OR BYO (manual NS / registrar API) + sovereign-admin email | Pool = PDM `/v1/reserve`. BYO byo-api = registrar token (Cloudflare/Namecheap/GoDaddy/OVH/Dynadot, #170) |
| 7. Review | Show every captured value, **Provision** button | Click → catalyst-api accepts the request and starts streaming |

**Multi-region topology:** canonical = N regions × 1 cpx52 per region, each node = CP AND worker (untainted), workerCount=0 in body. 3 regions = 3 servers, NOT 9.

### 1.4 Phase timeline

```mermaid
flowchart LR
  subgraph PROV["catalyst-provisioner (mothership)"]
    W["Wizard / SSE\nUI captures input"] --> A["catalyst-api\n/v1/deployments"]
    A --> P0["Phase 0 — OpenTofu\nnetwork+firewall+ssh-key\n+server+LB\n(30–60s plan, 60–120s apply)"]
    P0 --> PDM["PDM /v1/commit\nwrites Sovereign DNS\n(~5s)"]
  end
  subgraph CI["Cloud-init on control-plane (3–5min)"]
    CI1["k3s install\n+ Cilium helm install\n(CNI bootstrap)"] --> CI2["Flux v2.4.0 install"]
    CI2 --> CI3["create flux-system/ghcr-pull\nfrom CATALYST_GHCR_PULL_TOKEN"]
    CI3 --> CI4["apply GitRepository\n+ 2 Kustomizations\n(bootstrap-kit + infra-config)"]
  end
  subgraph SOV["Sovereign cluster (Flux-owned)"]
    F1["bootstrap-kit Kustomization\ninstalls 10 bp-* in dep order\n(10–15min)"] --> F2["bp-catalyst-platform\numbrella reconciles\n(~2min)"]
    F2 --> F3["cert-manager issues wildcard\n+ Cilium Gateway online\n+ console URL responds\n(1–2min)"]
  end
  PDM --> CI1
  CI4 --> F1
```

Total wall-clock: **15–25 minutes** for a solo Sovereign (1 cpx52, 0 workers); 25–45 minutes with HA.

**Ownership boundaries are load-bearing:**

- **catalyst-provisioner** runs in the `catalyst` namespace on Catalyst-Zero (the mothership). It does the OpenTofu run, hands the cloud-init template to the new server, calls PDM, then disconnects.
- **Cloud-init on the new control-plane** is the only one-shot bridge. Installs k3s, Cilium, Flux, GHCR pull secret, then commits the cluster to GitOps mode.
- **Sovereign cluster** owns its outcome from then on. Flux pulls bp-* charts from the public OpenOva monorepo and reconciles steady-state. The provisioner has no privileged access after hand-off.

### 1.5 Phase-by-phase walkthrough

**Phase 0 — OpenTofu (30–60s plan, 60–120s apply)**

What gets created in Hetzner Cloud:

| Resource | Hetzner kind | Name pattern |
|---|---|---|
| Network | `hcloud_network` | `catalyst-${slug}-network` |
| Firewall | `hcloud_firewall` | `catalyst-${slug}-fw` |
| SSH key | `hcloud_ssh_key` | `catalyst-${slug}-ssh` |
| Control-plane | `hcloud_server` | `catalyst-${slug}-cp-1` |
| Workers (`worker_count`) | `hcloud_server` | `catalyst-${slug}-worker-N` |
| Load balancer | `hcloud_load_balancer` | `catalyst-${slug}-lb` |

Where `${slug} = replace(sovereign_fqdn, ".", "-")`. **Names are deterministic** — that is the basis for idempotent re-runs.

**PDM /commit writes Sovereign DNS (~5s)**

PDM (#163, #167, #168, #170):

1. Creates the per-Sovereign authoritative zone `<sovereign-fqdn>.` on bp-powerdns (CNPG-backed `pdns-pg`, DNSSEC-signed ECDSAP256SHA256, lua-records enabled)
2. Writes the canonical 6-record set: `@`, `*`, `console`, `api`, `gitea`, `harbor` — all A records pointing at the LB IP
3. For pool Sovereigns: writes parent-zone NS delegation into Dynadot via the registrar adapter
4. For `byo-api`: flips NS at the customer's registrar
5. For `byo-manual`: emits OpenOva NS list in the wizard

**Cloud-init (3–5 min)** — strict order:

1. `apt-get update` + install curl ca-certificates
2. `curl -sfL https://get.k3s.io | INSTALL_K3S_VERSION=v1.31.4+k3s1 sh -s - server --flannel-backend=none --disable-network-policy --disable=traefik --disable=servicelb --disable=local-storage --tls-san=<sovereign-fqdn>`
3. `helm install cilium ... --set k8sServiceHost=127.0.0.1 ...` — Cilium **before** Flux to break the CNI bootstrap deadlock
4. `flux install` — Flux v2.4.0 core
5. `kubectl create secret generic ghcr-pull -n flux-system --from-literal=token="$CATALYST_GHCR_PULL_TOKEN"` — durable so private bp-* charts pull cleanly
6. Apply the GitRepository pointing at `clusters/<sovereign-fqdn>/` in the public OpenOva monorepo
7. Apply two Kustomizations split for CRD ordering:
   - `bootstrap-kit` — installs the 10 platform charts
   - `infrastructure-config` — applies Crossplane Compositions + ProviderConfigs (depends-on bootstrap-kit)

**Phase 1 — bootstrap-kit (10–15 min)**

Flux pulls 10 bp-* HelmReleases in dependency order:

```
cilium → cert-manager → flux → crossplane → sealed-secrets
                            ↓
nats-jetstream → openbao → keycloak → gitea → powerdns
```

Then `bp-catalyst-platform` (umbrella) reconciles.

**cert-manager + Cilium Gateway + console URL (1–2 min)**

Once `bp-cert-manager` is `Ready=True` and the wildcard `*.<sovereign-fqdn>` DNS has propagated, cert-manager issues a wildcard cert via DNS-01 (against PowerDNS). The Cilium Gateway picks it up; `https://console.<sovereign-fqdn>` returns 200.

### 1.6 Re-runs and idempotency

`tofu apply` on an existing state is idempotent: rerunning the wizard with the **same Sovereign FQDN** updates only what changed. To re-run cloud-init on the control-plane (rare), the cleanest path is via Crossplane Compositions in `clusters/<sovereign-fqdn>/`, NOT direct re-run. Cloud-init runs once per server lifetime by default.

For partial-state recovery, see §2.2 and the `operator-recover-sovereign.sh` script.

### 1.7 Canonical wipe endpoint

**Burned once on t124 (2026-05-16):** `DELETE /api/v1/deployments/{id}` is **record-only** — it does NOT destroy Hetzner resources. Use `POST /api/v1/deployments/{id}/wipe` with hcloud + S3 creds in the body — this is the canonical destructive operation (`tofu destroy` + `hetzner.Purge` + S3 delete).

**While a wipe or a create runs, the parent's API is slow, not dead.** The engine runs inside the API's own container and shares its limits (4 processors, 6Gi). The liveness check allows 5 s for an answer and restarts the container only after 12 misses in a row, about two minutes without one answer. Do not restart the API by hand during that time: a restart breaks the wipe off. To see whether the container restarted, compare its restart count before and after:

```bash
kubectl -n <namespace> get pod -l app.kubernetes.io/name=catalyst-api \
  -o custom-columns='POD:.metadata.name,RESTARTS:.status.containerStatuses[*].restartCount,LAST:.status.containerStatuses[*].lastState.terminated.reason'
```

`OOMKilled` under `LAST` means that the engine and the API together needed more memory than the limit: raise `catalystApi.resources.limits.memory` (in the literal manifest of a parent without Helm: `api-deployment-kustomize.yaml`), never the times of the check.

---

## §2 — Day-2 operations

> **Provider note:** §2.1–§2.3 are **Hetzner-specific (alternate-provider path)**. On the canonical Huawei kom4dc estate, decommissioning follows §0: protect-list check (§0.1), debug-before-wipe (§0.6), the canonical wipe endpoint, and the ~15-min wipe-release-lag poll (§0.2). Hetzner `hcloud_token` wipe bodies and Hetzner orphan sweeps do not apply there.

### 2.1 Decommissioning

```bash
DEPLOYMENT_ID=<the deployment ID from Phase 0>
curl -s -X POST "https://console.<mothership-fqdn>/api/v1/deployments/${DEPLOYMENT_ID}/wipe" \
  -H "Content-Type: application/json" \
  -d '{"hcloud_token":"<token>","s3_credentials":{...}}'
```

After destroy, verify:

```bash
# Hetzner Cloud Console → Servers → empty for the project
# Hetzner Cloud Console → Load balancers → empty for the project
dig +short console.<sovereign-fqdn>
# May resolve until parent-zone NS-delegation TTL expires (~15 min)
```

### 2.2 Recovery script — `scripts/operator-recover-sovereign.sh`

Single-shot return to clean slate. Idempotent.

```bash
# Dry-run (default) — prints what WOULD be done, deletes nothing
./scripts/operator-recover-sovereign.sh <sovereign-fqdn>

# Apply — actually purges Hetzner, releases PDM, cancels deployment record
HETZNER_API_TOKEN=<from-1Password> \
  ./scripts/operator-recover-sovereign.sh <sovereign-fqdn> --apply
```

What it does, in order:

1. **Hetzner Cloud purge.** Lists every resource carrying label `catalyst.openova.io/sovereign=<fqdn>` (servers, LBs, networks, firewalls, volumes, primary IPs, floating IPs) and deletes via Hetzner API. SSH keys are matched by deterministic name slug. After delete, a **verification sweep** re-queries each resource type and re-deletes any that lingered.
2. **PDM allocation release.** Calls `DELETE http://pool-domain-manager.openova-system.svc.cluster.local:8080/api/v1/pool/<pool-zone>/release?sub=<sub>`.
3. **catalyst-api deployment record cancel.** Rewrites `status` to `cancelled` with a recovery event.

**Why safe to re-run:** every Hetzner resource is named `catalyst-${slug}-{role}`. Re-running with the same FQDN recreates exactly the same names → no `uniqueness_error`.

**Hetzner DELETE-but-resource-persists workaround:** the verification sweep at end of Step 1 catches the well-known quirk where `DELETE /v1/<kind>/<id>` returns `204 No Content` but the resource is still present 5–30s later (firewalls right after a server delete are the worst offender). Skipping the sweep caused exactly the `uniqueness_error` this script is meant to prevent.

### 2.3 Hetzner orphan-cleanup discipline

After wipe, enumerate EVERY Hetzner endpoint with full listing, never substring-filter. CCM auto-scaler workers + `primary_ip-<digits>` lack FQDN → name filters miss them. Canonical `hetzner.Purge` also misses them. Always do a full-enumeration verification sweep.

### 2.4 Chart versions are written by CI

Do not edit version lines; CI writes them after the merge. The check `check-release-owned-lines` fails a pull request that changes one of these values in a file that exists before and after it:

- the top-level `version:` of `platform/<name>/chart/Chart.yaml` or `products/<name>/chart/Chart.yaml`, and the `appVersion:` of `products/catalyst/chart/Chart.yaml`;
- `spec.version` of a `blueprint.yaml`;
- the spec and source version of an entry of `products/catalyst/chart/templates/catalog-seed/blueprints.yaml`;
- the chart pin of a slot file in `clusters/_template/bootstrap-kit/`.

When a merge changes files of a chart and leaves its version as it was, the release writer in `.github/workflows/blueprint-release.yaml` writes the next patch version into `Chart.yaml`, publishes the chart, and moves `blueprint.yaml`, the catalog-seed entry, the generated catalog and the slot pin in the same commit. That commit ends its first line with `[skip ci]`, so it starts no build. A run that is dispatched has no push range: nine image builds commit a new image tag into the values of a chart (the umbrella chart `products/catalyst/chart`, `products/continuum/chart`, `platform/openova-flow-server/chart`, `platform/openova-flow-emitter/chart`) and dispatch the release without a version bump. Such a run packages the chart and compares its files with the version the registry holds (`scripts/chart-package-diff.py`; a package is not byte for byte the same twice, so the files are compared, never the digest). When the files differ, a dispatched release bumps the changed chart: it writes the next patch version and moves every site in one commit, as after a merge. When they are the same, it pushes nothing to the registry. When the registry does not hold the version, the version is published as it stands (FND-029). A published version is never published again with other files: the step before `helm push` refuses a version that the registry holds with other files, with one line that names the version and the package. The reason: a Sovereign keeps the copy of a chart version it already holds (Flux source-controller v1.4.1 does not download again a chart whose name and version it has), while a new Sovereign pulls what the registry holds now, so one version would install two contents. When that step is red, dispatch the release of the chart again (`gh workflow run blueprint-release.yaml --ref main -f blueprint=<folder> -f tree=<platform or products>`): the new run finds other files under the published version and bumps past it. A build workflow that bumps a chart and dispatches the release writes no catalog-seed line: the release writes it. Three charts are versioned by their own build workflow instead: `products/catalyst/chart` (`catalyst-build.yaml`), `platform/guacamole/chart` and `platform/k8s-ws-proxy/chart`. A pull request that adds a new chart sets its first version. The `appVersion:` of every other chart is the upstream version of the software it installs: an upgrade changes it in the pull request.

### 2.5 cert-manager + Let's Encrypt rate limit

If the operator re-provisioned the same FQDN >5 times in 7 days (LE "Duplicate Certificate" limit, 5/week):

1. Switch ClusterIssuer to `letsencrypt-staging` (untrusted cert, works without rate limit). `kubectl edit clusterissuer wildcard-issuer` and change `acme.server`.
2. Browser will warn; acceptable for in-window operator testing.
3. When the limit expires, switch back to `letsencrypt-prod`; Certificate renews automatically.

**An Organization's certificate whose issuance failed.** The authority answers some reads from a replica that lags its own writes, so an Order can fail with `404 urn:ietf:params:acme:error:malformed` for a challenge, an order or a certificate it has just made (`No such challenge`, `No order for ID`, `Certificate not found`). cert-manager takes the answer as final and pauses for an hour, then two, four and so on; no release up to v1.22.0 repairs it (cert-manager issue 8939). For the console certificate of an Organization the organization-controller asks again by itself; how often depends on what the failure can have cost. A failure before the last step (the order was not made, or its DNS proof failed) used no certificate: it is asked for again after 1, 15 and 44 minutes, then every hour for a day, then every 6 hours, as long as it fails. Any other failure can have used one of the five certificates of the week: it is asked for again twice, after 1 and 3 minutes, and then cert-manager asks after its own back-off, about 4 hours later at the earliest; the annotation `openova.io/certificate-lost-failures` on the Certificate counts these. Each repeat is a new Order, also where it carries the name of the old one. An Order that stays `pending` although one of its Challenges has failed is ended after 5 minutes and counts as a failure that used no certificate. A refusal under the rate limit is asked for again after 6 hours, but not for a name that has already lost three tries at the last step. Each failing Organization can make 6 orders in 3 hours, so about 50 that fail at once reach the 300 new orders the authority allows one account in 3 hours. `kubectl get organization <slug> -o jsonpath='{.status.conditions}'` shows it: `TLSReady` is `False` with the reason `IssuanceRefused` and the number of the try, or `RateLimited`, and `Ready` is `False` with the reason `ProvisioningIncomplete` until the certificate is issued. Do not delete the Certificate to force a new try: that clears both counts, and then only the authority's own limits bound the tries. Any other certificate is asked for again with `cmctl renew -n <namespace> <certificate>`, after counting the week's tries.

### 2.6 StorageClass missing (legacy)

**Symptom:** fresh Sovereign reaches `flux-bootstrap`, bootstrap-kit Kustomization stuck `Ready=False` 10+ min, every PVC `Pending` with `no persistent volumes available for this claim and no storage class is set`.

**Root cause:** pre-2026-04-29 cloud-init passed `--disable=local-storage` to the k3s installer.

**Resolution (current code):** cloud-init keeps k3s' built-in `local-path-provisioner` and marks `local-path` as the default StorageClass BEFORE applying the Flux bootstrap manifest.

**Recovery for pre-fix Sovereigns:**

```bash
KUBECONFIG=/path/to/sovereign-kubeconfig
kubectl apply -f https://raw.githubusercontent.com/rancher/local-path-provisioner/v0.0.30/deploy/local-path-storage.yaml
kubectl -n local-path-storage wait --for=condition=Ready pod -l app=local-path-provisioner --timeout=60s
kubectl patch storageclass local-path -p '{"metadata":{"annotations":{"storageclass.kubernetes.io/is-default-class":"true"}}}'
```

Local-path is correct for solo-Sovereign target. Multi-node migration to hcloud-csi is a separate, deliberate operation.

### 2.7 bp-flux double-install — version-pin invariant

**Live incident: omantel.omani.works, 2026-04-29.** Flux controllers deleted by the FIRST reconcile of `bp-flux`. Cluster lost its GitOps engine in-place; only recovery is full reprovision.

**Root cause:** cloud-init's `flux2 v<X.Y.Z>/install.yaml` URL pin and the bp-flux umbrella's `flux2` subchart `appVersion` drifted. Helm tried to update the existing Flux CRDs to a new schema, the apiserver rejected (`storedVersions[0]: Invalid value: "v1"`), Helm rolled back, the rollback **deleted** the existing Flux controller Deployments.

**The invariant:** cloud-init's install.yaml URL version and the bp-flux umbrella `flux2` subchart `appVersion` MUST be the same upstream Flux release. Enforced at:

- `infra/providers/_shared/cloudinit-control-plane.tftpl` — install.yaml URL pin
- `platform/flux/chart/Chart.yaml` — `flux2` subchart dep
- `platform/flux/chart/values.yaml` — `catalystBlueprint.upstream.version`, and each controller and CLI `tag:` under `flux2:` (the subchart's own default tags)
- `.github/workflows/test-bootstrap-kit.yaml`, `.github/workflows/preflight-bootstrap-kit.yaml` — `with.version` of every `fluxcd/flux2/action` step (without it the action installs the newest Flux)
- `platform/flux/chart/tests/version-pin-replay.sh` — CI gate; replays the catastrophic precondition, and Cases 5a and 5b compare the tags and the action versions with the cloud-init release
- `docs/ledger/plan/spikes/SVC-210.md` — the Flux the ring switch was tested on; `scripts/tests/test_ring_switch.sh` stops when the pin differs, so a Flux move runs that spike again first (CTL-620 did, for 2.8.8)

To bump Flux safely: pick the target upstream version, find the matching community chart from `https://fluxcd-community.github.io/helm-charts/index.yaml`, update **all four** pin sites in one PR, bump `Chart.yaml` `version`, update every `clusters/<sovereign-fqdn>/bootstrap-kit/03-flux.yaml`, run the replay test locally, push.

The safe-bump procedure, with the replay gate that reproduces the catastrophic precondition before it can ship:

```mermaid
flowchart TD
  Start(["Bump Flux safely"]) --> Pick["Pick target upstream Flux release"]
  Pick --> Match["Find matching community chart<br/>from fluxcd-community helm-charts index"]
  Match --> Update["Update ALL FOUR pin sites in one PR"]
  Update --> P1["cloudinit-control-plane.tftpl<br/>install.yaml URL pin"]
  Update --> P2["platform/flux/chart/Chart.yaml<br/>flux2 subchart dep"]
  Update --> P3["platform/flux/chart/values.yaml<br/>upstream.version"]
  Update --> P4["every clusters/.../bootstrap-kit/03-flux.yaml"]
  P1 & P2 & P3 & P4 --> Replay{"version-pin-replay.sh<br/>passes locally?"}
  Replay -- "No" --> Fix["Fix drift — a mismatch would DELETE<br/>Flux controllers on next reconcile"]
  Fix --> Replay
  Replay -- "Yes" --> Push["Bump Chart.yaml version · push"]
```

#### 2.7.1 Flux 2.4 to 2.8 in place on a running Sovereign (CTL-620)

A fresh install from this tree runs Flux **2.8.8** from the start: cloud-init applies the v2.8.8 `install.yaml` and bp-flux carries the `flux2` chart 2.18.4 (appVersion 2.8.8). Flux 2.8 no longer serves the API versions `v1beta2` and `v2beta2`, so a Sovereign installed on Flux 2.4.0 moves in place **through 2.7, never straight to 2.8** (Flux's upgrade procedure for 2.7 and later). Flux 2.8 needs Kubernetes 1.33 or newer; the 2.10 line needs 1.35 and is not reached from this tree (`docs/ledger/plan/found/CTL-620.md`).

**Move Flux before the Sovereign takes a kit of this tree.** The kit does not move Flux: a Sovereign installed on Flux 2.4.0 keeps that release's HelmRelease definition until a person has done these steps. The definition of Flux 2.4.0 does not declare a field that seven slots of the kit use: `spec.healthCheckExprs` (`16`, `16a`, `16c` and `16d`), `spec.install.strategy` (`27`) and `spec.upgrade.strategy` (`19` and `27`), and `readyExpr` in `spec.dependsOn` (`81`). That definition refuses such an object in the server-side apply, and one refused object holds back the whole kit, so the Sovereign takes no change from it until step 5. No other slot needs a field that the definition of Flux 2.4.0 lacks; `tests/e2e/bootstrap-kit/helmrelease_definition_test.go` checks every HelmRelease of the kit against both definitions.

1. **Check and record.** `kubectl version` shows a server of 1.33 or newer. No manifest in Git uses a removed version: `git grep -l -E 'toolkit\.fluxcd\.io/v(1beta[12]|2beta[12])' -- clusters platform products ':(exclude,glob)**/tests/**' ':(exclude,glob)**/testdata/**'` lists no manifest (CTL-040 moved them; test fixtures are left out). Record the releases: `helm ls -A -a -o json > /dev/shm/flux-before.json`.
2. **Hold bp-flux** so helm-controller does not apply the old chart while the controllers move: `flux suspend helmrelease bp-flux -n flux-system`.
3. **Flux 2.7.5.** `curl -fsSLo /dev/shm/flux-2.7.5.yaml https://github.com/fluxcd/flux2/releases/download/v2.7.5/install.yaml`; `echo "c346a4714b8e3a3bd73bad36d48f3d690df8c7707646633a70851332253d4dbf  /dev/shm/flux-2.7.5.yaml" | sha256sum -c -` (the line `install.yaml` of the release's `flux_2.7.5_checksums.txt`); `kubectl apply -f /dev/shm/flux-2.7.5.yaml`; `kubectl -n flux-system delete networkpolicy allow-egress allow-scraping allow-webhooks --ignore-not-found` (the install file's NetworkPolicies cut source-controller off the internet on Cilium; cloud-init deletes them the same way and bp-flux does not create them); `kubectl -n flux-system wait deploy --all --for=condition=Available --timeout=5m`; `flux check` with the Flux CLI 2.7.5.
4. **`flux migrate`** with the Flux CLI 2.7.5, against the cluster. It rewrites every Flux object in storage at its newest version and leaves one version in `status.storedVersions` of each Flux CRD. Check: `kubectl get crd -o json | jq -r '.items[] | select(.spec.group | endswith("toolkit.fluxcd.io")) | "\(.metadata.name) \(.status.storedVersions | join(","))"'` prints one version per CRD (`v1`, or `v2` for HelmRelease). Do not go on while a CRD lists two.
5. **Flux 2.8.8.** The same as step 3 with `v2.8.8` and sha256 `cc23846dc86bec37c060d860c1188447e896a93fa1d9e1e3aca4e25726c1ae61`, the NetworkPolicies deleted again, and after them `kubectl -n flux-system delete deployment,service,serviceaccount source-watcher --ignore-not-found` (the 2.8.8 install file adds source-watcher, which nothing uses; cloud-init deletes it and bp-flux leaves it off), then `flux check` with the Flux CLI 2.8.8. The controllers report helm-controller v1.5.5, kustomize-controller v1.8.5, notification-controller v1.8.4 and source-controller v1.8.5.
6. **Release bp-flux** once the bp-flux release that carries `flux2` 2.18.4 is in the Sovereign's kit: `flux resume helmrelease bp-flux -n flux-system`. It upgrades onto objects of the same Flux release, so nothing is deleted (§2.7).
7. **Compare.** Every HelmRelease and Kustomization is Ready, and `helm ls -A -a -o json` lists the releases of step 1 at the same revision, apart from bp-flux, which moved one revision: no release was installed again. Any other revision that moved is a finding.

No step goes back: Flux does not support a CRD downgrade, so after step 4 a Sovereign is rolled forward, not back. Until a CI job runs these steps, the train's upgrade proof on a Sovereign is their test.

**From Flux 2.7 on no hand is needed (CTL-833).** The Job `flux-first` in `flux-system` (`clusters/_template/flux-first/`, applied by the Kustomization `flux-first-2-8-0`, in every region) runs before the kit: `bootstrap-kit` depends on `bootstrap-secrets`, and Flux applies no slot of a new release until that Kustomization is Ready at the same catalog revision. Where source-, kustomize- and helm-controller already run Flux 2.8 or newer the Job moves nothing. Where one runs 2.7 it checks that Kubernetes is 1.33 or newer, rewrites the stored Flux objects at their storage version (step 4), applies the release's own `bp-flux` slot and ends once the new controllers run. Flux below 2.7 it refuses without a write: do steps 1 to 5 by hand, and do step 6 once the kit is applied. Not earlier: step 2 suspends `bp-flux`, and on Flux 2.7 the Job refuses a suspended `bp-flux`; after step 5 its next run finds Flux 2.8.8 and ends, and the kit follows. A run that failed is replaced by the next one without a hand, after a pause of at most five minutes; the Pod names the reason of the last one: `kubectl -n flux-system get pods -l app.kubernetes.io/name=flux-first -o jsonpath='{.items[*].status.containerStatuses[*].lastState.terminated.message}'`. Once Flux has the version, the Job sets `spec.components: [moved]` on its Kustomization as its last act, and Flux prunes the Job and its account with all its rights (SEC-656); `kubectl -n flux-system get job,serviceaccount flux-first` then finds nothing. To run the step once more, delete the Kustomization: `kubectl -n flux-system delete kustomizations.kustomize.toolkit.fluxcd.io flux-first-2-8-0`; Flux makes it again with the Job and the account. The guard `tools/guards/cmd/kit-flux-schema` refuses a kit field that the Flux of its stage does not declare; it reads both versions from the program (`core/cmd/sovereign-ops/internal/fluxfirst`).

### 2.8 Phase 1 watch shows 0 HelmReleases

**Symptom:** wizard reaches `flux-bootstrap` cleanly, then admin banner warns `Phase 1 watch saw 0 HelmReleases in 15m0s`.

**What it means:** Phase 0 succeeded (cluster up, Flux installed). Phase-1 watcher never saw a bp-* HelmRelease appear within the first-seen window (`CATALYST_PHASE1_FIRST_SEEN_TIMEOUT`, default 15 min). Means Flux on the new Sovereign isn't materialising the bootstrap-kit Kustomization.

**Operator playbook:**

1. Confirm catalyst-api Pod env vars are sane (`CATALYST_PHASE1_*`).
2. On the new Sovereign: `kubectl get gitrepository -n flux-system -o wide` + `describe gitrepository openova-public`. Look for `Conditions[type=Ready].status=True` + recent `lastAppliedRevision`. Common failures: 401/403 (deploy-key missing/wrong scope), 404 (branch/path mismatch), connection refused (DNS/firewall egress).
3. `kubectl get kustomization -n flux-system` + `describe kustomization -n flux-system <sovereign-fqdn>-bootstrap-kit`. The `Message` field names the cause: missing CRD, `dependsOn` unresolved, etc.
4. Inspect source-controller and kustomize-controller logs (`kubectl -n flux-system logs deploy/source-controller --tail=200`).
5. Re-run reconciliation manually: `flux reconcile source git openova-public -n flux-system` + `flux reconcile kustomization <sovereign-fqdn>-bootstrap-kit -n flux-system`.

If overall `CATALYST_PHASE1_WATCH_TIMEOUT` of 60m elapsed, start a fresh wizard run (Hetzner side is idempotent).

### 2.9 Cilium Gateway hostNetwork — world-ingress policy

A cluster-wide default deny with a "namespace NotIn" selector also selects Cilium's `reserved:ingress` endpoint, which has no namespace label → 403 envoy on all public Sovereign hosts.

**Fix:** a `CiliumClusterwideNetworkPolicy` whose `endpointSelector` has the `matchExpressions` key `reserved:ingress` (operator `Exists`), allowing world / cluster / host / remote-node. PR #1482.

The other symptom, 503 "upstream connect error ... connection timeout" on the public hosts of one namespace: the policy of the backend's namespace does not admit the gateway. Its ingress rule must be `fromEntities: [ingress]`. The label form `reserved.ingress: ""` matches nothing since Cilium 1.20; the guard `tools/guards/cmd/reserved-identity-selector` refuses it.

### 2.10 ClusterMesh `regionKeyFromSpec` off-by-one

`regionKeyFromSpec idx+1` mismatched tofu `secondary_regions` index → empty kc → silent zero peers → `fullyMeshed=0` with NO warn logs.

**Fix:** added "zero peer entries" Warn for future regressions (PR #1525).

### 2.10a Delivering a newly published chart or image to a cut-over Sovereign (#5640)

After cutover the Sovereign's local Harbor and local Gitea are the only sources
it reconciles from. A new release reaches it through release-sync (SOV-520):
the CronJob `flux-system/release-sync` (`clusters/_template/release-sync/cronjob.yaml`,
bootstrap-kit slot `06c-release-sync`) copies the release into the local
registry before it moves the local channel tag, and `PUT /api/v1/sovereign/release`
delivers a release on request (chart README, §Release mechanism). An air-gapped
Sovereign loads an offline bundle (§2.24).

The cutover chart's day-two reconciler (`daytwoReconciler`), the mirror
re-sync CronJob (`mirrorResync`) and `scripts/sovereign-daytwo-bootstrap.sh`
are deleted (SOV-540): a value of either is ignored, and nothing force-pushes
the local Gitea after cutover. The reconciler's request, delivery and missing
ConfigMaps are not Helm objects (a sovereign-admin and the reconciler created
them at run time), so the upgrade does not delete them: they stay on a
Sovereign that ran it, and nothing reads them. Delete them once:

```bash
kubectl -n catalyst delete configmap self-sovereign-cutover-daytwo-request self-sovereign-cutover-daytwo-delivery self-sovereign-cutover-daytwo-missing --ignore-not-found
```

### 2.10b The provider pack repository of the local Gitea

The CronJob `catalyst/pack-push` (`clusters/_template/release-sync/pack-push.yaml`,
bootstrap-kit slot `06c-release-sync`) fills the local repository
`openova/provider-pack`, from which the Workspaces of the cloud take their
module: every ten minutes, in the writer region, before and after the cutover,
it pushes the provider packs of the running release as the tag `v<release>` when
that tag is absent. Each pack lies under `infra/providers/<pack>` in the tag, the
path the module addresses of the Workspaces name. On an environment made from a
candidate of the release train it reads that release, until the cutover, beside
the candidate's kit (`CATALOG_URL`, at the tag `RELEASE_VERSION`), because the
release repository holds no tag of the version before the promotion.
The cutover's step 3 copies the release the environment runs
(`RELEASE_RUNNING_VERSION`) from the same place, and writes it into the local
registry at the release's own paths and version tag; after the cutover every
reader finds it there. The images of a capability that is switched off
(`capabilities` in the release's image list) stay out of the copy; when the
capability is switched on after the cutover, the release `capability-images`
(slot 06d) copies them and checks the release's signature before the
capability's own release starts. A candidate that is gone from the origin stops the step
before it copies anything: move the environment to a promoted release first.
When a Workspace reports that it cannot find the tag, read
the log of the last Job of that CronJob. On a pack without a module for a
Workspace (given servers) the CronJob is suspended by the pack's constant
`PACK_PUSH_SUSPEND`, and the repository stays empty: nothing there reads it.

### 2.11 Per-instance verification ledger

Every Sovereign instance carries a `docs/ledger/TRUST.md` ledger of claimed-done items in 4 states:

- UNVERIFIED (default)
- VERIFIED-PASS (screenshot evidence)
- VERIFIED-FAIL
- VERIFIED-PARTIAL

A PR invalidates only the rows whose asserted surface it actually touches — not a blanket flip of the whole ledger. Which rows a cycle re-walks is computed by `scripts/uat-confidence.py --due` (Beta-Bernoulli confidence + Leitner boxes), not by flipping every surface back to UNVERIFIED on any PR (that blanket rule was retired 2026-08-11 — see §0.3). Cron-refreshed alongside `docs/ledger/TRACKER.md`.

### 2.12 Operator setup — customer-managed LLM partner endpoint

The default channel `qwenPartner` exposed by `bp-newapi` (issue [#915](https://github.com/openova-io/openova/issues/915)) proxies to a **customer-managed LLM partner endpoint** that the operator wires per Sovereign. Per Inviolable Principle #4 (never hardcode), neither the endpoint URL nor the API key live in this repo; both are supplied via a Kubernetes Secret at install time.

**Secret schema.** Create a Secret in the namespace where `bp-newapi` is installed (per-Organization SME deployments install in the Organization's namespace; non-Organization operator installs are in the `newapi` namespace):

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: newapi-channel-qwen-partner
  namespace: <newapi-install-namespace>
type: Opaque
stringData:
  # Upstream API key (Bearer token for the partner relay).
  API_KEY: "<operator-supplied — never commit>"
  # Optional: BASE_URL — also surface via `defaultChannels.qwenPartner.endpoint`
  # in the per-Sovereign overlay (clusters/<sovereign>/bootstrap-kit/80-newapi.yaml).
  BASE_URL: "https://<partner-supplied-host>/v1"
```

Operators that run OpenBao + external-secrets-operator should keep this Secret as an `ExternalSecret` referencing OpenBao path `sovereign/<sovereign-fqdn>/newapi/channel-qwen-partner` — that lets the secret rotate without redeploying the chart.

**Chart wiring.** The chart references the Secret via `defaultChannels.qwenPartner.existingSecret` + `existingSecretKey` (canonical `API_KEY`). The bootstrap-kit slot `80-newapi.yaml` defaults these correctly; do not override unless you have a custom Secret name.

**Endpoint.** Per Sovereign, set the operator-supplied endpoint via envsubst on the bootstrap-kit overlay's substitute map:

```bash
# clusters/<sovereign>/bootstrap-kit/80-newapi.yaml — postBuild.substitute
LLM_PARTNER_BASE_URL: "https://<partner-supplied-host>"
LLM_PARTNER_ACCOUNT_ID: "<operator-supplied account ID>"
LLM_PARTNER_CONTRACT_REF: "<operator-supplied legal contract reference>"
```

**Attestation gate.** When `attestation.kind=commercial-contract` (default for `qwenPartner`), the chart silently skips composing the channel until **both** `accountId` and `contractRef` are non-empty. Operators that have not yet signed a commercial contract see a `bp-newapi` install with zero default channels; once the overlay supplies those fields, the next Flux reconcile composes the channel.

**Privacy posture.** The partner identity is intentionally NOT stored in any tracked file in this public repo. All references to the partner (endpoint URL, account ID, contract ref) live in operator-supplied Secrets + per-Sovereign overlays that are not part of the public catalog. A CI guard (`.github/workflows/redact-guard.yml`) fails any PR that reintroduces partner-identifying names into tracked files.

### 2.14 GitHub PAT rotation (`ghcr-pull` Secret)

Founder-physical action. **Required when** Flux on the mothership OR any Sovereign reports `HelmChart ... is not ready: ... failed to login to OCI registry: ... 401 Unauthorized` — the GitHub PAT that authenticates `oci://ghcr.io/openova-io/bp-*` pulls has expired or been revoked.

**Diagnostic** (read-only, safe to run anytime):

```bash
# Token currently in the mothership Secret
TOKEN=$(kubectl get secret -n flux-system ghcr-pull -o jsonpath='{.data.\.dockerconfigjson}' \
  | base64 -d | jq -r '.auths["ghcr.io"].password')

# Live check against ghcr.io
curl -s -u "emrahbaysal:${TOKEN}" -o /dev/null -w "ghcr.io/v2/ HTTP %{http_code}\n" https://ghcr.io/v2/
# 200 = alive, 401 = expired/revoked
```

**Rotation** (founder-only — per `~/.claude/projects/.../memory/feedback_never_touch_emrah_baysal_email.md`, agents must NEVER rotate `emrah.baysal@openova.io` / `emrahbaysal` credentials autonomously):

1. Generate a fresh PAT at `https://github.com/settings/tokens/new` with scope `read:packages` (write-required only on the build runner; pull-only is enough for ghcr OCI consumers).

2. Update the mothership Secret:
   ```bash
   PAT=ghp_...new-pat...
   AUTH=$(echo -n "emrahbaysal:${PAT}" | base64 -w0)
   B64=$(echo -n "{\"auths\":{\"ghcr.io\":{\"username\":\"emrahbaysal\",\"password\":\"${PAT}\",\"auth\":\"${AUTH}\"}}}" | base64 -w0)
   kubectl patch secret -n flux-system ghcr-pull --type=merge -p "{\"data\":{\".dockerconfigjson\":\"${B64}\"}}"
   ```

3. Update every Sovereign's `tofu.auto.tfvars.json` on the catalyst-api-deployments PVC:
   ```bash
   # Spin up debug Pod with PVC mount, then:
   for f in /deps/tofu/*/tofu.auto.tfvars.json; do
     jq --arg t "${PAT}" '.ghcr_pull_token = $t' "$f" > /tmp/x && mv /tmp/x "$f"
   done
   ```

4. Force-reconcile every Sovereign's `flux-system/bp-cilium` HelmChart (cascades through bp-mgmt-vcluster → bp-keycloak → bp-sso-bridge):
   ```bash
   kubectl annotate helmrepository -n flux-system bp-cilium \
     reconcile.fluxcd.io/requestedAt=$(date +%s) --overwrite
   ```

5. Verify: every HR `kubectl get hr -A | grep -v True` should drain back to ≤ founder-physical / known-blocked sets within 2 min.

**Why this is sensitive**: a leaked `read:packages` PAT is a low-severity disclosure (no write, no repo access), but the same `emrahbaysal` account holds `repo` scope tokens elsewhere — rotating the wrong one breaks CI. Agents reading this runbook must NEVER execute step 1 or 2; only diagnose + report. The G106 #2701 incident was caught when the mothership PAT silently expired and cascaded into 8 HRs Ready=False on hw86 — fix lands when the founder rotates per this runbook.

**Reference**: G106 issue #2701, live caught 2026-06-01.

### 2.13 SSO operations — 3-hop Tier-3 silent chain (per-Org realm → sovereign realm → catalyst-pin)

Every Organization has a Keycloak realm of its own, named after its slug. The organization-controller makes it, puts every piece back that differs, removes it with the Organization, and reports it in `status.perOrgRealm` and in the condition `PerOrgRealmProvisioned` ([ADR-0069](adr/0069-every-organization-has-a-realm-of-its-own-kept-by-the-organization-controller.md)). The realm federates to the central `sovereign` realm via a `sovereign-broker` `keycloak-oidc` IdP, and the sovereign realm itself federates to `catalyst-pin` per G113 #2725. Result: a person of the Organization (its `spec.owners`) with a PIN-verified Catalyst session lands silently in every application of that Organization, with no username/password form anywhere in the chain. Anybody else gets an error page: a realm makes no account at sign-in.

#### Architecture

| Hop | URL pattern | Mechanism |
|---|---|---|
| 0 (app start) | `https://<app>.<org>.<sov-fqdn>/<sso-login-path>` | App's OIDC-redirect; configured per-app at chart level |
| 1 (into Org realm) | `https://auth.<sov-fqdn>/realms/<org>/protocol/openid-connect/auth?client_id=<app>&…` | App's OIDC discovery URL specifies `iss=https://auth.<sov>/realms/<org>` |
| 2 (Org IDR → broker) | `https://auth.<sov-fqdn>/realms/<org>/broker/sovereign-broker/login?session_code=…&client_id=…&tab_id=…` | Org realm's IDR auto-303s here because `defaultProvider=sovereign-broker` (the flow `organization sign-in`, set by the organization-controller) |
| 3 (broker → sovereign realm) | `https://auth.<sov-fqdn>/realms/sovereign/protocol/openid-connect/auth?…` | `sovereign-broker` IdP federates to sovereign realm |
| 4 (sovereign IDR → catalyst-pin) | `https://auth.<sov-fqdn>/realms/sovereign/broker/catalyst-pin/login?session_code=…` | Sovereign realm's IDR auto-303s here because `defaultProvider=catalyst-pin` (PR #2730) |
| 5 (catalyst-pin → catalyst-api) | `https://api.<sov-fqdn>/oidc/auth?…` | KC's broker call to catalyst-api `/oidc/auth` |
| 6 (catalyst-api → console login OR back to KC with code) | depends on PIN cookie | The session cookie belongs to the console host, so `api.<sov>` answers 302 to the same path on `console.<sov>`. There: valid `catalyst_session` cookie → 302 back to KC with `code`; otherwise 302 to `console.<sov>/login` |

Five distinct token exchanges; six 303/302 redirects. Total wall-clock for a logged-in user with valid PIN session: < 1 s.

Each IDR auto-303 is what makes the chain *silent* — no username/password form appears at any hop:

```mermaid
sequenceDiagram
  participant U as User with valid PIN
  participant App as Tier-3 App
  participant OrgR as Org realm
  participant SovR as sovereign realm
  participant Pin as catalyst-pin IdP
  participant API as catalyst-api
  U->>App: open app, OIDC redirect
  App->>OrgR: hop 1 authorize, iss = realms/org
  OrgR->>SovR: hop 2 Org IDR auto-303 to sovereign-broker
  SovR->>Pin: hop 3-4 sovereign IDR auto-303 to catalyst-pin
  Pin->>API: hop 5 /oidc/auth
  API-->>U: hop 6 valid session, 302 back with code
  Note over U,API: 5 token exchanges, 6 redirects, under 1 s, no login form
```

#### Curl probes per hop (no-cookie, copy-paste)

```bash
SOV=hw86.omani.works
ORG=acme
# Hops 3 and 4 read the admin API: ADMIN_TOKEN is the access token of an administrator of the Keycloak.

# Hop 0: what the controller reports of the realm; not True = read the message, it names the piece
kubectl get organization ${ORG} -o json \
  | jq '{realm: .status.perOrgRealm, condition: (.status.conditions[] | select(.type=="PerOrgRealmProvisioned"))}'

# Hop 1: confirm Org realm discovery doc is live and issuer points back to itself
curl -sf "https://auth.${SOV}/realms/${ORG}/.well-known/openid-configuration" | jq .issuer
# Must be: "https://auth.${SOV}/realms/${ORG}"

# Hop 2: confirm Org realm IDR delegates to sovereign-broker (no login form)
curl -sk -I "https://auth.${SOV}/realms/${ORG}/protocol/openid-connect/auth?client_id=${ORG}-broker&response_type=code&scope=openid&redirect_uri=https%3A%2F%2Fexample.invalid%2Fcb&state=x"
# Expect: HTTP 302/303 with `Location` containing `/broker/sovereign-broker/`
# FAILURE MODE: HTTP 200 with HTML body = the sign-in flow is not the controller's. Nothing is repaired by
# hand: the condition of hop 0 says why the controller could not write it.

# Hop 3: verify sovereign-broker IdP exists in the Org realm
curl -sf -H "Authorization: Bearer ${ADMIN_TOKEN}" \
  "https://auth.${SOV}/admin/realms/${ORG}/identity-provider/instances/sovereign-broker" \
  | jq '{alias, providerId, config: {clientId: .config.clientId, authorizationUrl: .config.authorizationUrl}}'
# Must show: alias="sovereign-broker", providerId="keycloak-oidc",
#            clientId="<org>-broker", authorizationUrl pointing at /realms/sovereign

# Hop 4: verify <org>-broker Client exists in sovereign realm
curl -sf -H "Authorization: Bearer ${ADMIN_TOKEN}" \
  "https://auth.${SOV}/admin/realms/sovereign/clients?clientId=${ORG}-broker" \
  | jq '.[0] | {clientId, redirectUris}'
# Must show: clientId="<org>-broker", redirectUris=["https://auth.${SOV}/realms/${ORG}/broker/sovereign-broker/endpoint"]

# Hops 4-6: full headed Playwright probe (driven from bastion or laptop)
SOV_FQDN=${SOV} ORG_A=acme ORG_B=beta-org \
  npx playwright test tests/g117-2hop-sso-cross-org-isolation.spec.ts --reporter=list
```

#### Cross-Org isolation invariant

Each Org realm issues id_tokens with `iss=https://auth.<sov>/realms/<slug>`. Any consumer app whose OIDC discovery URL points at Org-B's realm (`iss=…/realms/<slug-B>`) rejects Org-A id_tokens at the OIDC Core §3.1.3.7 issuer-check step. Verifier curl:

```bash
ISS_A=$(curl -sf "https://auth.${SOV}/realms/acme/.well-known/openid-configuration" | jq -r .issuer)
ISS_B=$(curl -sf "https://auth.${SOV}/realms/beta-org/.well-known/openid-configuration" | jq -r .issuer)
JWKS_A=$(curl -sf "https://auth.${SOV}/realms/acme/.well-known/openid-configuration" | jq -r .jwks_uri)
JWKS_B=$(curl -sf "https://auth.${SOV}/realms/beta-org/.well-known/openid-configuration" | jq -r .jwks_uri)
[ "${ISS_A}" != "${ISS_B}" ] && [ "${JWKS_A}" != "${JWKS_B}" ] && echo OK || { echo "FAIL: realms collapsed"; exit 1; }
```

#### When the chain breaks

The controller reads every piece of the realm once an hour and at every change of the Organization, and writes back what differs. So a piece changed by hand comes back by itself, and a fault that stays is named in the condition.

Where it is read: a sovereign-admin sees the sentence on the Organization's page in the sovereign-admin console, in the line "Not ready: ...", and in `kubectl describe organization <slug>`. The Organization's owner sees in the Organization console that the sign-in could not be set up and that the provider can read the reason; the reason itself is not shown there, because it may name another person's address.

| Symptom | Likely root cause | Fix |
|---|---|---|
| An application answers "closed" (503) and its Application has `IdentityValues=False` | The realm of the Organization is not Ready, so the application was given no sign-in address | Read `PerOrgRealmProvisioned` of the Organization: `RealmFailed` names the piece and the answer of Keycloak, `RealmDisabled` says the switch `perOrgRealmEnabled` is off |
| The Organization is not Ready, `PerOrgRealmProvisioned` is `RealmFailed`, and `status.perOrgRealm.state` is still `Ready` | The realm was read back before and the last look at it failed, for example because Keycloak did not answer. The applications keep their sign-in values | The condition and `status.perOrgRealm.lastError` name the error. The controller looks again after 30 seconds |
| `RealmFailed` with "is not this Organization's" or "was made by another administrator" | A realm or a `<org>-broker` client of that name exists that the controller did not make | It is left as it is on purpose. Find out whose it is, then remove or rename it |
| Hop 2 returns 200 with an HTML login form | The realm's browser flow is not the controller's | Same condition; the next pass binds the flow again |
| Hop 3 returns `IDENTITY_PROVIDER_LOGIN_ERROR error="invalidRequestMessage"` | The secret of the client `<org>-broker` and the one the identity provider holds differ | The next pass writes the identity provider again from the client |
| After the PIN the person gets Keycloak's error page in the realm of the Organization | The person is not in `spec.owners` of the Organization. An invitation on the console's Team page writes that list; a person invited before it did is only on the page | Invite the person again on the Team page (the row takes the chosen role); the account follows within seconds |
| id_token has no `groups` claim → app authz fails | The application's client was registered without the scope `groups` | Correct the application's registration (`sso.openova.io/app-registration`); the realm has the scope |
| The Organization is not Ready, reason `KeycloakGroupMembersFailed`, "has not proven that it owns the mailbox" with an address | An account of the `sovereign` realm carries the address of an owner, but the address was never verified. It may be another person's account, so it gets no access | A sovereign-admin opens the account in the realm `sovereign` and finds out whose it is. Give the account its own address back, or remove it; the owner then gets a new account and signs in with the code sent to the mailbox. Do not tick "Email verified" without proof that the account is the owner's. Until it is settled this owner has no account in the Organization's realm either; nobody else waits for it: other owners get their access and people who left lose theirs |
| `RealmFailed` with "an account that an application of the Organization made already holds this address" | An application of the Organization registered a customer in the realm under the address of an owner. The controller switches that account off, removes its link to the Sovereign's sign-in (`sovereign-broker`) and ends its sessions, the offline ones too, so that the owner does not land in it and nothing of it opens anything. It does so at every pass, also when somebody else switched the account off. It neither takes the account over nor removes it. Its holder cannot sign in until the Organization acts; a customer who becomes an owner waits for the Organization in the same way | See "An account that holds an owner's address" below. The owner's account follows at the pass after it is settled |
| `PerOrgRealmProvisioned` is True and its message says "switched off still, because an owner's address stood on them" | An owner was entered with the address of a customer's account and taken out again. The account is off since then | "When the address leaves `spec.owners`" below |
| `RealmFailed` with "another account in the Organization's realm has this address as its user name" | An application of the Organization registered a customer whose user name is the address of an owner. The controller neither takes the account over nor removes it, and the owner has no access until it is settled | Whoever runs the application, or a sovereign-admin in that realm, gives that account another user name or removes it. The owner's account follows at the next pass |
| `KeycloakGroupMembersFailed` or `RealmFailed` with "the account of a program" | The account of a client that signs in by itself carries the address of an owner, in the realm `sovereign` or in the realm of the Organization. It is no person's account: it gets no right of the owner, and it is neither switched off nor changed, so the program goes on. Nobody can sign in to it as a person either | In the realm named by the condition (`KeycloakGroupMembersFailed`: `sovereign`; `RealmFailed`: the Organization's) open the client, its tab "Service account roles", the account it names, and take the address away or give it the program's own. The owner's account follows at the next pass |
| A person of a company with its own sign-in service gets an error page at the first company sign-in | The person has no account yet, or the mail with the proof could not be sent. A company's sign-in makes no account by itself | Name the person in `spec.owners`, or let the person sign in once with the code sent by mail. Then the company sign-in links the account after one mail to its address. If the mail does not arrive, look at the mail settings of the realm `sovereign` |
| `RealmFailed` with "this name belongs to a realm of the platform itself" | The Organization is called `sovereign` or `master` and was made before these names were refused | Delete the Organization and create it again under another name. The deletion leaves the platform's realm alone |
| `RealmFailed` with "the Organization names no owner" | `spec.owners` of the Organization is empty, by an edit or a revert. Nobody is removed and nobody is added | Name at least one owner in `spec.owners`. The next pass compares the accounts with the list again |
| `RealmFailed` with "no owner has an account in the Organization's realm yet" | Everybody who had an account left the list, and none of the people now in it can get one. The accounts stay until one owner has an account, so that the Organization is not left without anybody. The people who left keep their access for that time, without a limit | The same message names what holds the new owner back. Settle that, or name another owner; the accounts of the people who left then go by themselves |
| `RealmFailed` with "the realm was not made by this controller and holds N accounts it cannot judge" | The realm does not carry the mark `openova.organization`, so nothing in it says who is a member and who is a customer. None of these accounts is changed | A sovereign-admin settles the realm once: "After an upgrade", case 1 |
| An Organization that is being deleted stays, reason `WaitingForRealm` | Its realm with the people's accounts could not be removed; the message carries Keycloak's answer | A call that failed is tried again by itself. An answer 403 means that the controller did not make the realm: find out whose it is and remove it. Never take the finalizer `orgs.openova.io/per-org-realm` off by hand while the realm exists: the accounts would stay |
| The log of the sso-bridge says "no access to realm ... yet; deferring" | The controller has not stored the secret of the realm's client `application-registrar` in OpenBao | Read the condition: the registrar client is the realm's last piece |

#### Adding a new Organization

Nothing is done by hand and no overlay is changed: the realm is made when the Organization is, and removed with it, together with its accounts. The removal does not depend on the switch `perOrgRealmEnabled`: with the switch off no realm is made, and one that was made before is still removed with its Organization.

#### Members and customers in one realm

The applications of an Organization may keep their own customers in its realm. The controller tells the two apart by the attribute `openova.organization`, which it sets on every account it makes for a person of `spec.owners`; only an administrator of the realm can see or change it. A person is matched to an account by the verified address only, never by a user name. A new account is in no group until a pass has judged it. The controller removes a marked account whose person left the list, but never the last one before another owner has an account, and nobody at all while the list is empty; while somebody on the list has not signed in to an application yet, it sets that account aside instead ("An owner's e-mail address changes" below). An account without the mark is a customer's: it is never removed, never gets the mark, and is taken out of the groups `org-admins`, `org-ops` and `org-viewers` if somebody put it there. One that holds the address of an owner is switched off until the Organization has settled it ("An account that holds an owner's address" below). An application that is for members only must therefore judge by the claim `groups`, not by the sign-in alone.

All this holds in a realm that carries the same mark itself, as every realm does that the controller made. In a realm without it a member group proves nothing: the earlier path put every new account into `org-viewers`. There the controller marks only the accounts it makes, leaves all others as they are and says in the condition how many they are. The realm is not Ready until a sovereign-admin has settled it.

#### An owner's e-mail address changes

Change the address in the realm `sovereign` and in `spec.owners`. The person keeps the account in the Organization's realm, and with it everything the applications keep under it, in either order. Until both sides have the same address, and it is verified at the Sovereign, the person cannot sign in to the applications.

**The Sovereign first is the shorter way.** Change the address in the realm `sovereign`, verified, and `spec.owners` right after it. The change of `spec.owners` starts the pass at once: it writes the new address into the account, and the person goes on.

**`spec.owners` first.** The controller finds nobody under the new address. It makes a second account for it in the realm `sovereign` and another one in the Organization's realm, and sets the person's own account aside. To finish: remove the second account in the realm `sovereign`, which has the new address and no sign-in yet, and give the address to the person's own account there, verified. The next pass gives the account the new address, switches it on and removes the unused one.

**An account set aside** is switched off, without an address, named by its id, with the attribute `openova.set-aside`, and its link to the person stays. A pass sets an account aside while

- the person has another address at the Sovereign than `spec.owners` names, or
- the person's new address is not verified at the Sovereign, or
- the person's address has left `spec.owners` and the list has an address whose account nobody has signed in to yet: the two may be the same person.

Keycloak announces no change of an address, so a pass comes with the next change of the Organization, or after an hour at most, and every ten minutes while an account waits. The condition `PerOrgRealmProvisioned` stays True and says how many accounts are set aside and why. Whoever has the old address by then gets an account of their own. As soon as `spec.owners` names the address the person has, verified, the next pass gives the account that address and switches it on again. That goes by the link, never by the address: also when the old address is listed again it comes back to its own person alone. An account that somebody had switched off by hand before carries the attribute `openova.off-before` too and comes back switched off.

**One person replaced by another in `spec.owners`** looks the same to the controller as a new address of one person. The account of the person who left is set aside then, not removed, and waits for a sovereign-admin; so it is for everybody who leaves while somebody else on the list has not signed in to an application yet. To find such accounts: Keycloak's administration, the realm of the Organization, "Users", the search by attribute, key `openova.set-aside`, value the slug of the Organization. The account's tab "Identity provider links" names the person. If the person left for good, delete the account there; what the applications keep under it has no owner from then on. The controller removes it by itself only when the person's account in the realm `sovereign` is gone. Where everybody else on the list has signed in once, the account of a person who leaves is removed at once, as before.

**A customer of an application has the new address already.** The condition names the address and says what to do; the section below settles it. The person goes on with the account as it was until then.

An account in which nobody has signed in yet has no link that says whose it is. It is made anew under the new address; nothing was kept under it.

#### An account that holds an owner's address

**Before the first pass.** An owner who signs in before the controller's first pass that sees both, the owner and the account, lands in the customer's account and can do there what the customer can. A change of the list of owners starts a pass at once, but while the controller is down, or that owner's address is still refused, the pass does not come, and no time limit holds.

**Reset the credentials before the account is switched on.** Whoever was in the account may have set a password or another credential on it, and the controller does not remove them. So reset the account's password and remove its other credentials before you switch it on, in each of the ways below and also after the address left the list.

**An account whose address has changed since the owner signed in to it** no longer holds the owner's address. The pass ends its sessions and removes its link to the Sovereign's sign-in, but leaves it on and does not report it: it is the customer's, and the customer goes on using it. If an owner says that a sign-in once ended in a customer's account, reset the credentials of that account too.

The Organization decides whose account it is. Look at its user name first, then settle it in one of these ways:

1. **The user name is the address too**, as with every application that lets its customers sign in with their address. Another address is not enough: the owner's account cannot be made while the user name is taken. The Organization gives the account another user name as well and goes on as in 2; only an administrator can change a user name in this realm. Or it removes the account, and its application makes it again under another user name.
2. **The user name is another one.** The Organization gives the account another address, takes its verified mark away until the new address is proven, resets its credentials, and switches it on. In this order: switched on while it still holds the address, it is switched off again at the next pass. Or it removes the account.
3. **The condition says "that account is on still".** The controller could not switch it off and tries again at every pass; Keycloak's own answer stands behind it. With a 400 the account breaks the rules of the realm's user profile, for example because a required attribute is missing, and Keycloak refuses every change until it is corrected. Until then the account works, and the owner's sign-in can end in it. Correct the attributes, or remove the account.
4. **The condition says "its link to the Sovereign's sign-in or its sessions are there still".** The account is off and the next pass tries again. Do not switch it on before that sentence is gone.

**When the address leaves `spec.owners`** without the account having been settled, for example because an owner was entered with a wrong address, the account **stays switched off, and the Organization says so until it is on again or removed**. `PerOrgRealmProvisioned` stays True, since everybody else signs in, and its message (also `status.perOrgRealm.lastError`) says how many accounts wait, without an address. To find them: Keycloak's administration, the realm of the Organization, "Users", the search by attribute, key `openova.switched-off`, value the slug of the Organization. The controller writes that attribute in the request that switches an account off, and only an administrator of the realm can see or change it. It never switches such an account on by itself, because nothing in the realm shows whose its password is. Reset the account's credentials and switch it on by hand; the next pass, ten minutes later at most, takes the attribute off and the sentence goes. An account without the attribute was switched off by somebody else, or by a controller from before this rule: nobody names it, and it is not the controller's to settle. Who runs the application for the Organization does it where the application manages its customers; if it has no such place, a sovereign-admin does it in Keycloak's administration: the realm of the Organization, "Users", the account, "Enabled". The holder then signs in anew. An account that was linked to the Sovereign's sign-in is linked again at the holder's next sign-in through it.

<a id="access-token-lifetime"></a>**How long a token still counts.** A change of `spec.owners` starts the pass itself; no clock is waited for. What the pass takes away holds at the next sign-in and at the next renewal of a session. An access token that an application already holds is not called back, neither by the switch-off nor when a person leaves the list: applications check it without asking the sign-in service. It ends by itself, at the latest after 15 minutes. It cannot be much shorter: the sign-in gates in front of the applications renew their token every 5 minutes, and a token has to outlive that and a renewal that fails once.

#### Before an upgrade: what a sovereign-admin looks at

Applies to a Sovereign that ran before the organization-controller kept the realms (ADR-0069).

- **Organizations without an owner.** `kubectl get organizations -o json | jq -r '.items[] | select((.spec.owners // []) | length == 0) | .metadata.name'` lists them. Name an owner for each one; without one the Organization is not Ready.
- **Organizations with one of the twelve reserved names** (the last twelve of the list `not.enum` of `spec.slug` in `products/catalyst/chart/crds/organization.yaml`). Look at what runs in the namespace of that name before anything is deleted: it may be the platform's own. Only an Organization called `sovereign` or `master` is made again under another name.
- **Sign-in services of a company.** They stand in the realm `sovereign`, which all Organizations share. So as soon as one Organization has one (`spec.identity.federationProvider`), or the realm `sovereign` has an identity provider other than `catalyst-pin`, look through the realm `sovereign` and through the realm of **every** Organization, not only that one's. A pass undoes only a wrong link to or on the account of an owner, only in the Organization's realm, and only if that realm carries the mark; every other wrong link made earlier stays. In Keycloak's administration:
  1. Realm `sovereign`, "Identity providers": every one other than `catalyst-pin` must name `first broker login known account` as its flow for the first sign-in. Set it where another one stands. On each of them "Trust Email" must be off and the sync mode must not be `FORCE`: together they let a company's service change the address of an account and call it proven. Both can be set by hand in Keycloak, and no pass takes them back. Remove a service that nobody recognises.
  2. Realm `sovereign`, "Users": open each account that has a link to such a service under "Identity provider links". Ask the holder of the account's address, by another way than this sign-in, whether the link is theirs. If not, remove the link. Remove an account whose address is not verified and which only that service brought; its person gets a new one as described under "When the chain breaks".
  3. Realm of every Organization, "Users": open each account that has a link to `sovereign-broker`. The link names a user ID; look that account up in the realm `sovereign`. It must exist, its address must be verified and be the same address as here. If one of the three is not so, remove the link. The right person is linked again at the next sign-in.
  4. End the sessions of every account whose link was removed, in both realms ("Sessions", then sign out).
- **Realms made by hand or by the earlier path**, that is every realm other than `master` and `sovereign`. Note who has an account there. Do not give the client `organization-realms` rights on such a realm before it was looked through: case 1 below.

#### After an upgrade: the three cases where a person must act

A Sovereign that ran before the organization-controller kept the realms (ADR-0069) needs a hand in three cases. Everything else comes by itself.

1. **A realm of the Organization's name was made by hand or by the earlier path.** `PerOrgRealmProvisioned` is `RealmFailed` with "the realm exists and was made by another administrator" and stays so; the controller never takes over a realm it did not make.
   - Nobody needs an account or a client in it: remove the realm in Keycloak's administration, and the controller, which tries a failure again every 30 seconds, makes the right one. The accounts of the people come from `spec.owners`; clients of applications are registered again.
   - It holds customers who must stay: a sovereign-admin settles it once, in this order. Take the groups `org-admins`, `org-ops` and `org-viewers` out of the realm's default groups (in a realm with the mark the controller does it). Look through the accounts and remove those of members, former and present: a present owner gets a new account at the next pass. The customers' accounts stay. Set the attribute `openova.organization` of the realm to the slug of the Organization. Only then give the service account of the client `organization-realms` the administration of this realm (in the realm `master`, the roles of the client `<slug>-realm`). From then on only the mark counts: an account without it is a customer's, is taken out of the member groups, and is switched off while it holds the address of an owner.
   - The condition says "holds N accounts it cannot judge": the controller has the rights already and the mark of the realm is missing. The same look through the accounts, and the attribute last.
2. **An application's Helm release gave up before the realm was there.** Its HelmRelease shows `RetriesExceeded`, and Flux does not try again by itself. Once `PerOrgRealmProvisioned` is Ready, ask for a new attempt: `flux reconcile helmrelease <name> -n <namespace> --reset`. WordPress is the known case.
3. **Accounts of the realm `sovereign` whose address is not verified: settle them once.** Before the upgrade a person could change the address of the own account. Such an account stays, unverified, under an address that may be another person's. It gets no access to an Organization, and a handover to it is refused; but when the real owner of the address signs in with the code from the mailbox, the platform finds this same account by its address and opens it for both. So, once, directly after the upgrade:
   - The **sovereign-admin** opens the realm `sovereign` in Keycloak's administration, lists the accounts under Users and notes each one with an address and "Email verified" off. The list also answers at `GET /admin/realms/sovereign/users?emailVerified=false`.
   - For each one the sovereign-admin asks the **holder of the account** and the **owner of the address**, by another way than this mailbox, whose account it is. For an account the platform made, the user name in this realm is the address it was made with: a user name and an address that differ show a changed one.
   - The account belongs to somebody else than the address: the sovereign-admin gives it its own address back, or removes it, and ends its sessions. The owner of the address gets a new account at the next sign-in.
   - Both are the same person: the sovereign-admin ends the account's sessions and turns "Email verified" on, only after the person has shown that the mailbox is theirs.
   - It is done when the list is empty. An account that a company's sign-in service brought is no exception: the company does not prove the address, the person does. The owners concerned get their access at the next pass, 30 seconds later at most.

Reference: ADR-0069; G117.5 W2.C4 #2744.

### 2.15 Leaked Organization database passwords (2026-05)

On 5 and 6 May 2026 the provisioning service committed five database manifests of four Organizations under `clusters/contabo-mkt/tenants/`. Each manifest held its database password in plain text in a `Secret`. The repository is public, so these passwords are leaked. Work package SEC-073 deleted the five files. Git history still holds them, and the same values still stand as literal `value:` entries in the Application manifests beside them (`app-*.yaml`). Deleting a file does not make a leaked password safe: the password is changed, or the database is removed.

There are four distinct values, one per Organization. In each MariaDB manifest the `root` user and the user `app` had the same value. In `bbb` the MariaDB and the PostgreSQL database had the same value.

| Organization namespace | Deleted file | Database server, database |
|---|---|---|
| `tenant-bbb` | `clusters/contabo-mkt/tenants/bbb/apps/db-mysql.yaml` | MariaDB, `db_bookstack` |
| `tenant-bbb` | `clusters/contabo-mkt/tenants/bbb/apps/db-postgres.yaml` | PostgreSQL, `db_cal-com` and `db_gitea` |
| `tenant-e2e-wp-test` | `clusters/contabo-mkt/tenants/e2e-wp-test/apps/db-mysql.yaml` | MariaDB, `db_wordpress` |
| `tenant-test` | `clusters/contabo-mkt/tenants/test/apps/db-mysql.yaml` | MariaDB, `db_bookstack` |
| `tenant-test12-2` | `clusters/contabo-mkt/tenants/test12-2/apps/db-postgres.yaml` | PostgreSQL, `db_nextcloud` |

**What the deletion does on a cluster.** Each `clusters/contabo-mkt/tenants/<org>/apps-sync.yaml` is a Flux `Kustomization` with `prune: true` that applies the folder `apps` into the Organization's virtual cluster. Where a cluster still reconciles it, the merge of SEC-073 removes the database `Deployment`, its `Service`, its `Secret` and its `PersistentVolumeClaim` from that virtual cluster; where the volume's reclaim policy is `Delete`, the data goes with the claim. The Applications stay and can no longer reach a database. `clusters/contabo-mkt/tenants/kustomization.yaml` lists `bbb`, `e2e-wp-test` and `test12-2`, and not `test`.

**What to do, once per Organization namespace.** First find out whether a cluster still reconciles `clusters/contabo-mkt`. Then do one of the two:

1. The Organization is not in use: delete its namespace `tenant-<org>` on that cluster. The virtual cluster, its databases and their volumes go with it.
2. The Organization is in use: in each of its databases set a new password for every user named above (PostgreSQL: `ALTER ROLE app WITH PASSWORD '<new>'`; MariaDB: `ALTER USER 'app'@'%' IDENTIFIED BY '<new>'`, and the same for `'root'@'%'` and `'root'@'localhost'`). Then give each Application of that Organization the new value. Never write the new value into a file in Git.

Fill one line of the table below when it is done. Never write a password here.

| Organization namespace | What was done | By (work package or session) | Date |
|---|---|---|---|
| `tenant-bbb` | not yet | | |
| `tenant-e2e-wp-test` | not yet | | |
| `tenant-test` | not yet | | |
| `tenant-test12-2` | not yet | | |

### 2.15a Rotating the etcd encryption key

Every k3s server of a Sovereign keeps the Kubernetes Secrets in etcd as `secretbox` ciphertext: it starts with `--secrets-encryption --secrets-encryption-provider=secretbox` (`infra/providers/_shared/cloudinit-control-plane.tftpl`). The key rests in `/var/lib/rancher/k3s/server/cred/encryption-config.json` on each server node, and in etcd under the k3s server token ([`SECURITY.md`](SECURITY.md) §3). A rotation makes a new key, makes it the active key and encrypts every Secret again with it.

**When.** Once a year, and at once after any suspected compromise of a node. Each region of a Sovereign is a k3s cluster of its own with a key of its own, so rotate the key in every region.

**How, in one region.** The servers of the region are its nodes with the label `catalyst.openova.io/role=control-plane`. Run `kubectl` with a kubeconfig of that region. Run every `k3s` and `systemctl` command as root in a shell on the server node that the step names.

1. List the servers: `kubectl get nodes -l catalyst.openova.io/role=control-plane`. Choose one of them. It is the first server in the steps below.
2. On the first server, run `k3s secrets-encrypt status`. It must print `Encryption Status: Enabled`. If it prints anything else, do not go on: this procedure is only for a cluster whose encryption is on.
3. On the first server, run `k3s secrets-encrypt rotate-keys`.
4. On the first server, run `k3s secrets-encrypt status` again until it prints `Current Rotation Stage: reencrypt_finished`. Restart no server before it does.
5. Restart the servers one at a time. On a server, run `systemctl restart k3s`. Wait until `kubectl get nodes -l catalyst.openova.io/role=control-plane` shows that node `Ready`. Only then restart the next server. A region with one server restarts that one server.
6. On each server, run `k3s secrets-encrypt status`. It must print `Encryption Status: Enabled`.

The rotation changes the etcd key only. It does not change the k3s server token, under which etcd keeps its copy of the key.

### 2.15b Kubernetes 1.33 to 1.34 in place on a running Sovereign (SOV-723)

Until SOV-724, a fresh install from this tree ran k3s **v1.34.13+k3s1**, the default of `k3s_version` in `infra/providers/*/variables.tf`; a fresh install now runs 1.35 (§2.15c). The default applies to new installs only: nothing in the tree raises the k3s of a running Sovereign. This procedure raises one region from 1.33 to 1.34 by hand. Kubernetes moves one minor at a time: a region below 1.33 first moves to 1.33, and no region moves two minors in one pass. The servers move first, one at a time, then the agents. Each region is a k3s cluster of its own: finish one region before you start the next.

**How, in one region.** The servers of the region are its nodes with the label `catalyst.openova.io/role=control-plane`; the other nodes are its agents. Run `kubectl` with a kubeconfig of that region. Run every `k3s`, `curl`, `install` and `systemctl` command as root in a shell on the node that the step names.

1. **Check.** `kubectl get nodes -o wide` shows every node `Ready` at a `v1.33` version. If a node is not `Ready` or runs another minor, stop.
2. **Images.** The new release starts the images of `infra/providers/_shared/k3s-images/v1.34.13+k3s1.txt`. The server line (`infra/providers/_shared/cloudinit-control-plane.tftpl`) disables traefik, servicelb and local-storage, so four of them run: `grep -E '/(mirrored-pause|mirrored-coredns-coredns|mirrored-metrics-server|klipper-helm):' infra/providers/_shared/k3s-images/v1.34.13+k3s1.txt` prints them. On every node, run `k3s crictl pull <image>` for each of the four. The nodes start with `--disable-default-registry-endpoint`, so each pull goes through the node's registry mirror, the path the new release pulls by. If a pull fails, stop: the node could not start the system Pods of the new release.
3. **Snapshot.** On one server, run `k3s etcd-snapshot save --name pre-v1.34`. It prints the path of the snapshot. Keep the snapshot until the region is done.
4. **Binary.** On every node, fetch the release binary and check it: `curl -fsSLo /root/k3s-v1.34.13 https://github.com/k3s-io/k3s/releases/download/v1.34.13%2Bk3s1/k3s`, then `echo "b9a7c47aab81db66d0253378ddea0d06f8a6dca4dace7a26db3f00fa2f0e3717  /root/k3s-v1.34.13" | sha256sum -c -` (the line `k3s` of the release's `sha256sum-amd64.txt`). An arm64 node takes the asset `k3s-arm64` and the sum `bad32c0c798bce0e883216ed755bbfb3c6a9fbd9b9f1dee32a6be16d256ad033` (`sha256sum-arm64.txt`). If the check fails, stop.
5. **Servers, one at a time.** On a server, keep the old binary with `cp -p /usr/local/bin/k3s /root/k3s-v1.33`, run `install -m 0755 /root/k3s-v1.34.13 /usr/local/bin/k3s`, then `systemctl restart k3s`. Wait until `kubectl get node <server>` shows it `Ready` at `v1.34.13+k3s1` and `kubectl get --raw /readyz` prints `ok`. Only then move the next server. The unit and its flags stay as cloud-init wrote them: only the binary changes.
6. **Agents.** When every server runs `v1.34.13+k3s1`, move the agents one at a time the same way, with `systemctl restart k3s-agent` in place of `systemctl restart k3s`. Wait until the agent is `Ready` at `v1.34.13+k3s1` before the next one.
7. **Compare.** `kubectl get nodes` shows every node at `v1.34.13+k3s1`. `flux get kustomizations -A` and `flux get helmreleases -A` show every object Ready. `kubectl get pods -A` shows no Pod in `CrashLoopBackOff` or `ImagePullBackOff`. Then delete `/root/k3s-v1.34.13` and `/root/k3s-v1.33` on every node.

The key `K3S_VERSION` of the region's variables document (`flux-system/sovereign-variables`) keeps the release of the install; this procedure does not change it. On an independent Sovereign set it to the new release afterwards: new machines install the version it names (§2.52).

No step goes back in place: Kubernetes does not support a downgrade of its minor. Before the first server restarts in step 5, nothing has changed. After it, the way back is the snapshot of step 3 with the 1.33 binary: put `/root/k3s-v1.33` back as `/usr/local/bin/k3s` on every node that moved, stop k3s on every server, run `k3s server --cluster-reset --cluster-reset-restore-path=<snapshot>` on the server that took it, delete `/var/lib/rancher/k3s/server/db` on the other servers and start k3s on each. Every write after the snapshot is lost. Until a CI job runs these steps, the train's upgrade proof on a Sovereign is their test.

### 2.15c Kubernetes 1.34 to 1.35 in place on a running Sovereign (SOV-724)

A fresh install from this tree runs k3s **v1.35.10+k3s1**, the default of `k3s_version` in `infra/providers/*/variables.tf`. From 1.35 on, the boot templates also turn on the feature gates `ClusterTrustBundle`, `ClusterTrustBundleProjection` and `PodCertificateRequest` and serve `certificates.k8s.io/v1beta1`, the two APIs the agent runtime needs (spike AIP-030, `docs/ledger/plan/spikes/AIP-030.md`): five flags on the server line (`infra/providers/_shared/cloudinit-control-plane.tftpl`) and one on the agent line (`infra/providers/hetzner/cloudinit-worker.tftpl`, `infra/providers/huawei/cloudinit-worker.tftpl`). The default applies to new installs only. This procedure raises one region from 1.34 to 1.35 by hand and gives each node the flags a fresh install gives it. The binary and the flags change together: a 1.34 server with the gates does not start (AIP-030), and a 1.35 server without them serves neither API. A region below 1.34 first moves to 1.34 (§2.15b). The rules of §2.15b hold: one minor per pass, the servers one at a time, then the agents, one region at a time. Install nothing that uses the two APIs on the region before step 7 passes: until every server has moved, a request can reach a 1.34 server, which does not serve them.

**How, in one region.** As in §2.15b: the servers are the nodes with the label `catalyst.openova.io/role=control-plane`, the other nodes are the agents; run `kubectl` with a kubeconfig of the region, and every other command as root on the node the step names. The k3s installer wrote the unit of a server, `/etc/systemd/system/k3s.service`, and of an agent, `/etc/systemd/system/k3s-agent.service`, with the flags below `ExecStart=`, one per line, each line ending in ` \`, after a line that reads `    server \` or `    agent \`.

1. **Check.** `kubectl get nodes -o wide` shows every node `Ready` at a `v1.34` version. If a node is not `Ready` or runs another minor, stop.
2. **Images.** As step 2 of §2.15b, with the list `infra/providers/_shared/k3s-images/v1.35.10+k3s1.txt`: `grep -E '/(mirrored-pause|mirrored-coredns-coredns|mirrored-metrics-server|klipper-helm):' infra/providers/_shared/k3s-images/v1.35.10+k3s1.txt` prints the four images; on every node run `k3s crictl pull <image>` for each. If a pull fails, stop.
3. **Snapshot.** On one server, run `k3s etcd-snapshot save --name pre-v1.35`. It prints the path of the snapshot. Keep the snapshot until the region is done.
4. **Binary and flags.** On every node, fetch the release binary and check it: `curl -fsSLo /root/k3s-v1.35.10 https://github.com/k3s-io/k3s/releases/download/v1.35.10%2Bk3s1/k3s`, then `echo "5cd49f0faca5b2ea4355d4761e7b1445b8aa05cd50e612fd9c370551db49e5e2  /root/k3s-v1.35.10" | sha256sum -c -` (the line `k3s` of the release's `sha256sum-amd64.txt`). An arm64 node takes the asset `k3s-arm64` and the sum `0c780ef4b6275bd27c77ed64a647fa1d859b1bd60597ad420f3243c261e5ffb6` (`sha256sum-arm64.txt`). If the check fails, stop. Then write the new flags to `/root/pod-certificates.flags`. On a server, these five lines:

   ```
       '--kube-apiserver-arg=feature-gates=ClusterTrustBundle=true,ClusterTrustBundleProjection=true,PodCertificateRequest=true' \
       '--kube-apiserver-arg=runtime-config=certificates.k8s.io/v1beta1=true' \
       '--kube-controller-manager-arg=feature-gates=ClusterTrustBundle=true,ClusterTrustBundleProjection=true,PodCertificateRequest=true' \
       '--kube-scheduler-arg=feature-gates=ClusterTrustBundle=true,ClusterTrustBundleProjection=true,PodCertificateRequest=true' \
       '--kubelet-arg=feature-gates=ClusterTrustBundle=true,ClusterTrustBundleProjection=true,PodCertificateRequest=true' \
   ```

   On an agent, the last of them only.
5. **Servers, one at a time.** On a server, keep the old binary and unit with `cp -p /usr/local/bin/k3s /root/k3s-v1.34` and `cp -p /etc/systemd/system/k3s.service /root/k3s.service-v1.34`. `grep -c -e feature-gates= -e runtime-config= /etc/systemd/system/k3s.service` prints `0`. Run `sed -i '/^    server \\$/r /root/pod-certificates.flags' /etc/systemd/system/k3s.service` once; the same `grep -c` now prints `5`. If it prints anything else, put `/root/k3s.service-v1.34` back and stop. Then run `install -m 0755 /root/k3s-v1.35.10 /usr/local/bin/k3s`, `systemctl daemon-reload` and `systemctl restart k3s`. Wait until `kubectl get node <server>` shows it `Ready` at `v1.35.10+k3s1`, `kubectl get --raw /readyz` prints `ok`, and the `featureGates` of `kubectl get --raw /api/v1/nodes/<server>/proxy/configz` hold `"ClusterTrustBundle":true`, `"ClusterTrustBundleProjection":true` and `"PodCertificateRequest":true`. Only then move the next server.
6. **Agents.** When every server runs `v1.35.10+k3s1`, move the agents one at a time the same way, with `/etc/systemd/system/k3s-agent.service` (copy kept as `/root/k3s-agent.service-v1.34`), the pattern `'/^    agent \\$/r /root/pod-certificates.flags'`, a `grep -c` of `1` after the edit, and `systemctl restart k3s-agent` in place of `systemctl restart k3s`. Wait until the agent is `Ready` at `v1.35.10+k3s1` and its `configz` holds the three gates before the next one.
7. **Compare.** `kubectl get nodes` shows every node at `v1.35.10+k3s1`. `kubectl get --raw /apis/certificates.k8s.io/v1beta1` lists the resources `clustertrustbundles` and `podcertificaterequests`. `flux get kustomizations -A` and `flux get helmreleases -A` show every object Ready. `kubectl get pods -A` shows no Pod in `CrashLoopBackOff` or `ImagePullBackOff`. Then delete `/root/k3s-v1.35.10`, `/root/k3s-v1.34`, `/root/pod-certificates.flags` and the kept unit on every node.

The key `K3S_VERSION` of the region's variables document (`flux-system/sovereign-variables`) keeps the release of the install, as in §2.15b; this procedure does not change it.

The settings of `MutatingAdmissionPolicy` are not part of this procedure. Where the Gateways listen in the host network, the Plan `api-admission-gate` of `bp-system-upgrade-controller` writes them to `/etc/rancher/k3s/config.yaml.d/admission-policy.yaml` on every control-plane node and restarts `k3s`, one node after another. A region below 1.34 has no such API, so the Plan changes nothing there; it runs again when the pin of its image moves. Before a move to a Kubernetes version that no longer knows the feature gate, take the gate out of the boot template and this file, because an API server does not start with an unknown gate.

No step goes back in place. Before the first server restarts in step 5, nothing has changed. After it, the way back is the snapshot of step 3 with the 1.34 binary and unit: on every node that moved, put `/root/k3s-v1.34` back as `/usr/local/bin/k3s` and the kept unit back in `/etc/systemd/system/`, then run `systemctl daemon-reload`; stop k3s on every server, run `k3s server --cluster-reset --cluster-reset-restore-path=<snapshot>` on the server that took it, delete `/var/lib/rancher/k3s/server/db` on the other servers and start k3s on each. Every write after the snapshot is lost. Until a CI job runs these steps, the train's upgrade proof on a Sovereign is their test.

### 2.16 Rotating the release signing key

A rotation replaces the release key pair of [`SECURITY.md`](SECURITY.md) §11.5 with a new pair that the release-key custodian has made by the procedure of that section. These change together:

- `keys/release-cosign.pub`, the public half;
- `platform/kyverno-policies/chart/files/release-cosign.pub`, the copy of the image-signature policy, once that file exists: a guard keeps it byte-equal to `keys/release-cosign.pub`;
- `infra/providers/aws/node-image/release-cosign.pub`, the copy the node-image capture verifies the signed node content with before it bakes a machine image: its test (`tests/node_image.tftest.hcl`) keeps it byte-equal to `keys/release-cosign.pub`;
- the line `Release key in use:` of [`SECURITY.md`](SECURITY.md) §11.5, which holds the SHA-256 of the public half;
- the repository secrets `RELEASE_COSIGN_KEY` and `RELEASE_COSIGN_PASSWORD`.

**Why the order matters.** On `main` the signing action reads the public half from the commit its run checked out, and the private half from the secrets as they are when its job starts. It signs and verifies at once, so a run is green only when both halves belong to one pair. A run that starts while the secrets hold one pair and its commit holds the other fails. No workflow that signs starts on a push that changes only `keys/` or `docs/`. The copy of the policy is under `platform/*/chart/**`, which starts `.github/workflows/blueprint-release.yaml`, a workflow that signs. So the secrets change first, while no signing run is queued or running, and the merge follows at once: a run that the merge starts reads the new secrets and the new public half.

A rotation is not a work package. Its branch is `release-key-rotation/<YYYY-MM-DD>`, and its body has no line `Work-Package:`. The steps named `release-key | ...` of the job `pull-request-guards` judge it instead.

1. Open the rotation pull request. It changes `keys/release-cosign.pub` to the new `cosign.pub`, the copy of the policy (once it exists) and the node-image copy to the same bytes, and the SHA-256 of the line `Release key in use:` in [`SECURITY.md`](SECURITY.md) §11.5. When the new pair was made by the custody procedure, it also replaces the paragraph after that line: the date, and that the key has two recovery copies. Its body has this line, with the SHA-256 of the new public half:
   ```
   Release-Key-Rotation: sha256:<64 hex>
   ```
   `scripts/check-release-key.py` fails the pull request when the line is missing or names another key, when the record in `SECURITY.md` differs, or when the new key is one that `keys/release-cosign.pub` held before. Wait until every check of the pull request is green.
2. Hold `main`. From now until step 6, add no other pull request to the merge queue (`.github/rulesets/main.json`) and start no workflow by hand. Wait until the merge queue of `main` is empty (`https://github.com/openova-io/openova/queue/main`) and no run of a workflow that signs is queued or running. From a checkout of `main`, the commands below print each workflow that signs and has such a run. Run them again until the last one prints nothing.
   ```sh
   for s in queued in_progress waiting requested pending; do gh api --paginate "repos/openova-io/openova/actions/runs?status=$s&per_page=100" --jq '.workflow_runs[].path'; done | sed 's/@.*//' | sort -u > /tmp/release-key-active.txt
   grep -l 'uses: ./.github/actions/sign-and-attest' .github/workflows/* | sort > /tmp/release-key-signing.txt
   comm -12 /tmp/release-key-active.txt /tmp/release-key-signing.txt
   ```
3. The custodian sets the two secrets, on his own computer, from one recovery copy ([`SECURITY.md`](SECURITY.md) §11.5), with the drive mounted read-only. First he proves that the copy holds the new key: from a checkout of the rotation branch, `cosign public-key --key <drive>/cosign.key | cmp - keys/release-cosign.pub` prints nothing. Then he runs the two commands below. The second asks for the value: he types the password from the envelope.
   ```sh
   gh secret set RELEASE_COSIGN_KEY --repo openova-io/openova < <drive>/cosign.key
   gh secret set RELEASE_COSIGN_PASSWORD --repo openova-io/openova
   ```
4. Merge the rotation pull request through the merge queue. Once the copy of the policy exists, its merge commit starts `blueprint-release.yaml`: wait until that run is green.
5. Sign again with the new key: start `.github/workflows/release-key-resign.yaml` by hand on `main`, the one start by hand the hold allows (`gh workflow run release-key-resign.yaml --ref main -f all=true`; while GitHub Actions is disabled for the organization, on the repository's own runner ci-runner-1: `sh scripts/ci-runner/run-push.sh -dispatch release-key-resign.yaml all=true`, which runs it because `scripts/ci-runner/push-run.txt` lists it, and logs under `/var/lib/ci/push/`). It builds the bill of materials of `main` with the release builder and publishes nothing; with `all=true`, which a rotation uses, it signs every chart and image under `ghcr.io/openova-io` that the bill lists, one leg per digest, through the shared signing action, and its last job, `verify`, checks every listed digest against `keys/release-cosign.pub`. Wait until the run is green and `verify` prints `verified N of N`. Without `all=true` the job `list` leaves out of the signing each digest that already carries a signature of the release key, by the check the release train makes (`cosign verify` with `keys/release-cosign.pub`; the signature, not the attestation), and names each digest it leaves out and each it signs; `verify` still checks every one. Use that default for every run that is not a rotation: the run before a first release (below), a train that refuses a digest without the signature, and a new run after one that was cut (which signs only what is still missing). An answer of the registry that the job cannot read fails it. When a leg fails, run the failed jobs again once (`gh run rerun <run> --failed`); a leg that fails twice the same way is not run again. If its error says the token may not write the package (`denied`, `write_package`), an owner of the organization gives this repository write access to that package (its settings, Manage Actions access), then start a new run. If a chart's leg says `has the digest ..., and the release lists ...`, the chart's tag was pushed again after the job `list` read it, which the hold forbids: stop that push, then start a new run, which lists the digest again. If the run still cannot go green, release the hold (step 6) and open an issue that names the run and the legs that failed: no release train publishes until a run on `main` is green (below).
6. Release the hold.

From step 3 on, never set the old secrets again. If the rotation pull request fails in the merge queue, the hold stays until a corrected rotation pull request has merged. A run of a commit older than the rotation fails at its verify step, because that commit holds the old public half. Do not run it again.

`release-key-resign.yaml` has run green once on `main` after the last rotation and before the first release train that publishes; without a rotation, start it without `all=true`. The images and charts built before the release key existed carry no signature of it, so the first release needs that run even when the key was never rotated. Until step 5 has run green, no cluster may run the image-signature policy `cosign-verified` at Deny, the local pack included (`clusters/_template/providers/local/kit/policy-values.yaml` holds it at Audit until then). A Sovereign that already holds a digest in its own registry keeps the signatures it copied with that digest, because the closure copy (plan entry SOV-230) skips a digest that is present: after a rotation, the new key's signature reaches it only with the digests it copies afterwards.

### 2.17 Offline backup of the state key

The infrastructure state of a Sovereign is encrypted with the transit key `transit/keys/tofu-state` of its OpenBao (`stateKey` in `platform/openbao/chart/values.yaml`). If the store is lost, the state can be read again only with a backup of that key. bp-openbao creates the key exportable and with a plaintext backup allowed, both for good, and only policy `tofu-state-backup` may read `transit/backup/tofu-state`. The group `sovereign-admins` carries that policy, and so do the service accounts listed in `stateKey.backupIdentities`.

The sovereign-admin takes the backup once, after the Sovereign is handed over. Custody is the sovereign-admin's: no copy is kept on the Sovereign or by the provisioning service.

1. Sign in to OpenBao (`BAO_ADDR=https://<gateway.host>`, `bao login -method=oidc`) as a member of `sovereign-admins`, and take the backup as a wrapped response. The answer is a single-use wrapping token that lives one hour, not the key:
   ```sh
   bao read -wrap-ttl=1h -field=wrapping_token transit/backup/tofu-state > tofu-state.wrap
   ```
2. Carry `tofu-state.wrap` to the custody machine outside the Sovereign. There, with `BAO_ADDR` set to the same address, unwrap it. Only this machine ever holds the backup in the clear:
   ```sh
   BAO_TOKEN="$(cat tofu-state.wrap)" bao unwrap -field=backup > tofu-state.backup
   ```

Store `tofu-state.backup` offline under the sovereign-admin's custody and delete `tofu-state.wrap`. If step 2 answers that the wrapping token is not valid although it is less than one hour old, someone else unwrapped it: treat the key as disclosed, report it, and take a new backup once the key has been rotated. A gate environment takes its backup the same way with its own service account, listed in `stateKey.backupIdentities`. Restoring the key is part of the Sovereign lifecycle and is not done by hand.

**Test the backup.** `sovereign-ops restore-drill` proves that the backup opens the state without the Sovereign's OpenBao, whether that OpenBao runs or not. Run it on the custody machine, which needs `bao`, `tofu` and a network path to the state bucket. The drill starts a scratch OpenBao in development mode on the loopback, restores the backup into it as transit key `tofu-state`, and lets OpenTofu read the state from the bucket through it with the encryption settings of the ownership pivot (`tofu init` and `tofu state pull`, without a lock). It only reads the bucket. It stops the scratch OpenBao and removes its folder at the end, and it passes when the state opens and holds the number of resources the cutover recorded when it pushed the state: `pivot.stateResources` of ConfigMap `catalyst/self-sovereign-cutover-status`.

```sh
sovereign-ops restore-drill --key-backup tofu-state.backup --bucket <bucket> --endpoint <https://S3 endpoint> \
  --bucket-credentials <folder with the files access-key and secret-key> --expect-resources <pivot.stateResources> \
  [--region <region>] [--state-key tofu-state/sovereign-base/terraform.tfstate] [--tofu-cli-config <file>]
```

`tofu init` installs the providers the state names. Without internet access, give `--tofu-cli-config` an OpenTofu CLI configuration whose `provider_installation` points at a provider mirror. The drill writes one JSON line with `result` and `evidence` on its standard output, and it exits non-zero when the backup does not open the state, when the bucket holds no state at the key, or when the number of resources differs. Gate SOV-G09 runs the same drill: it reads `pivot.stateResources` in the primary region, takes the inputs from `RESTORE_DRILL_KEY_BACKUP`, `RESTORE_DRILL_BUCKET`, `RESTORE_DRILL_ENDPOINT` and `RESTORE_DRILL_BUCKET_CREDENTIALS` (and, when set, `RESTORE_DRILL_REGION`, `RESTORE_DRILL_STATE_KEY`, `RESTORE_DRILL_TOFU_CLI_CONFIG`, `RESTORE_DRILL_BAO`, `RESTORE_DRILL_TOFU`), and runs the binary `SOVEREIGN_OPS` names or builds one from the checkout.

**Decommission a released Sovereign.** After the release the parent holds no credential of the Sovereign's state, and its wipe answers 409 `released`. The owner destroys the Sovereign with `sovereign-ops decommission`, on the custody machine and outside any cluster: the command refuses to run in a Pod. It needs `bao`, `tofu`, the key backup and a network path to the state bucket and to the cloud's API.

1. While the Sovereign still runs, export the var-files of its Workspaces from namespace `catalyst-infra` into one folder that only you can read. Write the key `inputs.auto.tfvars.json` of ConfigMap `sovereign-base-inputs` as `sovereign-base-inputs.json`. Write the key `secret.auto.tfvars.json` of Secret `sovereign-base-secret-inputs`, decoded, as `sovereign-base-secret-inputs.json`. For each bootstrap unit, write the key `inputs.auto.tfvars.json` of ConfigMap `<unit>-inputs` as `<unit>-inputs.json`. The secret var-file is a credential: keep it with the key backup and delete it when the decommission is done. An export holds the cloud key of its day: when the Sovereign's cloud key was replaced after the export (`cloudKey.replacedAt` in `catalyst/self-sovereign-cutover-status`), export again.

   A Sovereign on more than one cloud has one state and one variables file for each cloud. The bucket holds every state. Its base inputs name the clouds: `jq -r '.regions_total_json | fromjson | to_entries[] | "\(.key) \(.value.provider)"' sovereign-base-inputs.json` prints the position and the provider of every region. The first position of a further provider is the `<n>` of its group. For each group, write the field `variables` of `secret/catalyst/tofu/sovereign-base-r<n>-inputs` of the Sovereign's own OpenBao as `sovereign-base-r<n>-inputs.json`. For each bootstrap unit of that provider's pack, write the same field of `secret/catalyst/tofu/sovereign-base-r<n>-<unit>-inputs` as `sovereign-base-r<n>-<unit>-inputs.json`. These files hold that cloud's key: treat them as the secret var-file. They hold the key of the last plan of ownership-pivot: when that cloud's key was replaced since, put the key of `secret/catalyst/cloud/<provider>/sovereign` (field `credentials`) in its place in each file.

   No person's own sign-in reads these values: the policies of `sovereign-admins` refuse every value of the store, and reading one is an act of the cluster's administrator. As that administrator, with the kubeconfig of the primary region, sign in as the service account of the hand-over, whose role may read them. Then read, and end the token:
   ```sh
   umask 077
   export BAO_ADDR=https://<gateway.host>
   export BAO_TOKEN="$(kubectl -n catalyst create token sovereign-ops --audience=openbao --duration=10m \
     | bao write -field=token auth/kubernetes/login role=sovereign-ops jwt=-)"
   bao kv get -mount=secret -field=variables catalyst/tofu/sovereign-base-r<n>-inputs > sovereign-base-r<n>-inputs.json
   bao kv get -mount=secret -field=variables catalyst/tofu/sovereign-base-r<n>-<unit>-inputs > sovereign-base-r<n>-<unit>-inputs.json
   bao token revoke -self; unset BAO_TOKEN
   ```
   The token lives 15 minutes and may also write below `catalyst/tofu` and `catalyst/cloud`: read only. The namespace is that of the first entry of `stateKey.jobIdentities` of bp-openbao. The same sign-in reads the custody bundle of step 3.
2. Delete every day-2 claim of the Sovereign in its console, and wait until its resources are gone. The command destroys only the base and the bootstrap units of the pack, and it refuses a bucket that holds the state of anything else with resources.
3. Before this step, prove two things, because this step deletes the Sovereign's OpenBao.

   *Every cloud can be destroyed.* Step 5 destroys every cloud of the Sovereign, the further ones first. On a Sovereign on more than one cloud, release what its controllers made in each further cloud, as the commands below do in its own regions. Then run `sovereign-ops decommission-check` with the flags of step 5: it makes every check of the decommission and destroys nothing. Go on only when it ends with `success`; its evidence names every state step 5 will destroy, `sovereign-base-r<n>` for each further cloud included. It refuses while the state of any cloud is missing or cannot be read, while the variables of a state with resources are missing, and for a provider the release does not know.

   A bucket without the state `sovereign-base-r<n>` is that of a Sovereign whose further cloud was never taken over. Run ownership-pivot again (2.28), or, when it can no longer run, destroy that cloud by hand before this step. The only copy of its files is then the custody bundle in the Sovereign's OpenBao, which the Sovereign keeps while a cloud is not taken over and removes with all its parts once every cloud is (`custodyBundleDeletedAt` in the cutover status): `secret/catalyst/tofu-phase0-archive` holds the number of `parts` and the `sha256`; each part is `secret/catalyst/tofu-phase0-archive/<sha256>/<000, 001, ...>` with the field `data`. The parts, decoded from base64 and joined in their order, are one JSON object of file name to base64 content; check its `sha256`. An older parent left the bundle in one entry: `secret/catalyst/tofu-phase0-archive` then has no `parts`, and its field `files` is that JSON object. The files of the group have names that begin with `<deployment id>~r<n>/`. In a copy of `infra/providers` of the release, put `terraform.tfstate` and `tofu.auto.tfvars.json` of the group into the folder of its provider, and run `tofu init` and `tofu destroy`; where the group has files below `tofu-state/<unit>/`, destroy the unit `day2/<unit>` of the pack with its own state first. Put each state file the destroy left into the folder of the var-files, as `sovereign-base-r<n>.tfstate`, and as `sovereign-base-r<n>-<unit>.tfstate` for every bootstrap unit of that provider's pack: `decommission-check` takes such a state as the proof when it has a lineage and holds no resource. It does not compare the file with the bundle, so compare them yourself: the lineage must be that of the state file you took from the bundle and the serial higher, or the proof is of another state.

   *The offline backup opens the state.* Run `sovereign-ops restore-drill` (above) and see it open the state from the offline backup: this step deletes the claim of the Sovereign's OpenBao, which holds the key the state is sealed with. While the Sovereign still runs, release what its own controllers made in the cloud: the storage driver one disk `pvc-<uuid>` per PVC, which holds the Sovereign's data, and the cloud controller one balancer with its EIP per Service of type LoadBalancer. They are in no OpenTofu state, so the command does not destroy them and they stay in the cloud, billed; the parent's wipe drains them before its destroy for the same reason. Delete the VolumeSnapshots before the scale-down and wait until no `volumesnapshotcontents` remain, as the first line does, or the cloud snapshots stay billed. Scale `flux-system` first and the other namespaces after it, as the next two lines do, because in name order Flux restores what was scaled before it. Scale to zero every workload outside `kube-system` (the cloud controller), the storage driver's namespace (`huawei-evs-csi` or `hcloud-csi`) and `kyverno` (its webhooks answer the deletes); this stops Flux and the database and other controllers, so nothing makes a Pod or a claim again. Then set every PV to be deleted with its claim, delete the Pods that still mount a claim and the PVCs, wait until no PV is left (`no matching resources found`), delete the Gateways and the Services of type LoadBalancer, and check that the last line prints `0`:
   ```sh
   kubectl delete volumesnapshots.snapshot.storage.k8s.io --all -A && kubectl wait --for=delete volumesnapshotcontents --all --timeout=30m
   kubectl -n flux-system scale deployment,statefulset --all --replicas=0
   kubectl get ns -o name | cut -d/ -f2 | grep -v -x -e kube-system -e kyverno -e huawei-evs-csi -e hcloud-csi \
     | xargs -I{} kubectl -n {} scale deployment,statefulset --all --replicas=0
   kubectl get pv -o name | xargs -r -I{} kubectl patch {} -p '{"spec":{"persistentVolumeReclaimPolicy":"Delete"}}'
   kubectl get pods -A -o json | jq -r '.items[] | select(any(.spec.volumes[]?; .persistentVolumeClaim))
     | "-n \(.metadata.namespace) pod/\(.metadata.name)"' | xargs -r -L1 kubectl delete
   kubectl delete pvc --all -A && kubectl wait --for=delete pv --all --timeout=30m
   kubectl delete gateways.gateway.networking.k8s.io --all -A
   kubectl get svc -A -o json | jq -r '.items[] | select(.spec.type == "LoadBalancer")
     | "-n \(.metadata.namespace) svc/\(.metadata.name)"' | xargs -r -L1 kubectl delete
   kubectl get svc -A -o json | jq '[.items[] | select(.spec.type == "LoadBalancer")] | length'
   ```
   A PV that stays names a disk the storage driver could not delete: delete that disk at the cloud.
4. Pause the Workspaces, so that none of them applies again while their resources go: `kubectl -n catalyst-infra annotate workspaces.opentofu.m.upbound.io --all crossplane.io/paused=true`.
5. The lifecycle path (`wipe` on a released Sovereign, below) comes after steps 1 to 4 as this step does, and the command destroys only what the states hold. Check out `infra/providers/<provider>` at the release the Sovereign runs, and run:

```sh
sovereign-ops decommission --key-backup tofu-state.backup --bucket <bucket> --endpoint <https://S3 endpoint> \
  --bucket-credentials <folder with the files access-key and secret-key> --module <checkout>/infra/providers/<provider> \
  --inputs <folder of the var-files> --confirm-fqdn <the Sovereign's FQDN> \
  [--region <region>] [--tofu-cli-config <file>] [--bao <bin>] [--tofu <bin>]
```

The command does nothing unless `--confirm-fqdn` is the `sovereign_fqdn` of the base inputs and of the base state. It restores the backup into a scratch OpenBao, as the drill does, and lists the states under `tofu-state/` of the bucket. It refuses before the first destroy in five cases, and `sovereign-ops decommission-check`, with the same flags, makes the same refusals and destroys nothing:

- the bucket holds no state of a further cloud and nothing proves that cloud destroyed (step 3), or the base inputs do not say which clouds the Sovereign has;
- a state of a further cloud holds resources and has no var-file, or the state or the var-file names another Sovereign;
- the bucket holds no state `sovereign-base`, or one that pulls as nothing;
- a state with resources is neither the base nor a bootstrap unit of the pack (`catalyst-infra-<unit>`) nor a state of a further cloud (`sovereign-base-r<n>`, `sovereign-base-r<n>-<unit>`) nor the state `catalyst-infra-state-canary` of the permanent canary Workspace, or the canary's state holds anything but `terraform_data`;
- a unit with resources has no var-file.

It destroys every further cloud first and the first cloud last. In each it destroys the units in the reverse order of `spec.bootstrapUnits` of that pack's `pack.yaml`, then the base, and it prints each `tofu destroy` log on its standard error. It writes one JSON line with `result` and `evidence` on its standard output. It destroys only what the states hold: a disk, balancer or EIP that the Sovereign made at run time stays in the cloud unless step 3 released it. Every resource of the first cloud whose `bucket` is the state bucket (the bucket and its settings) is taken out of the state (`tofu state rm`) and not destroyed. A bucket of the same name in a further cloud is another bucket and is destroyed. The canary's state is not destroyed either: its one `terraform_data` makes nothing in a cloud, and step 2 leaves the canary, which is no day-2 claim. The bucket holds the state of the destroy, and it stays: delete it at the cloud once nothing more is needed from it. The command exits non-zero on a refusal and on a destroy that fails. Run it again after a fix: a destroyed state holds no resources and is skipped.

`scripts/sovereign-lifecycle.sh wipe <deployment id> <fqdn> <decommission flags>` does the same from the lifecycle, and only step 5: do steps 1 to 4 first. It sends the parent's wipe first. On the answer 409 `released`, it reads the parent's record of the deployment and stops with exit 1, before anything is destroyed, when that record is of another Sovereign than `<fqdn>` or cannot be read. Then it runs `sovereign-ops decommission` with the flags that follow the FQDN and `--confirm-fqdn <fqdn>` last; `SOVEREIGN_OPS` names the binary, and the default is the one on the `PATH`. It exits 5 when the decommission destroyed every state and the parent took the report of it, and 6 when it refused or stopped, also when it can neither destroy a further cloud nor see it destroyed. The parent records no wipe of a released Sovereign.

**The report frees the cloud key.** The parent counts the key of a released Sovereign as taken until it is told that the Sovereign is gone; then it takes the key's fingerprint off its record and writes `credentialFreedAt`. The script sends that report itself, only after a decommission that ended well. Exit 7 says that the Sovereign is destroyed but the parent did not take the report. Repeat it alone, and send it by hand also after step 5 without the script, or when the Sovereign was removed in another way:

```sh
scripts/sovereign-lifecycle.sh decommissioned <deployment id> <fqdn>
```

Only the owner of the record and a sovereign-admin of the parent may do it (`POST /api/v1/deployments/{id}/decommissioned`; anybody else gets a 404). Send it only when nothing of that Sovereign runs any more: the parent cannot see that, and the next Sovereign that gets the key may replace and end it. A report cannot be taken back. `<fqdn>` is the Sovereign that is gone, sent as the header `X-Confirm-Sovereign-FQDN`: when it is missing or is not the one of the record, the answer is 412 `confirm-fqdn-required` and nothing is freed. Each call is one audit event, a repeat changes nothing, and a Sovereign that is not released answers 409 `not-released`.

### 2.18 Restore OpenBao

With `backup.enabled`, CronJob `openbao-backup` in namespace `openbao` takes a raft snapshot every six hours (UTC) and puts it at `s3://<backup.bucket>/<backup.prefix><region>/<UTC time>.snap`. It logs in as auth role `openbao-snapshot`, whose policy reads only `sys/storage/raft/snapshot`, reads the object's size back, and then deletes that region's snapshots older than `backup.retentionDays` (30). The bucket's endpoint and key come from Secret `backup.bucketSecretName` in namespace `openbao`. A failed run is a failed Job: `kubectl -n openbao get jobs -l app.kubernetes.io/name=openbao-backup`.

A snapshot is encrypted under the seal key and is of no use without it. With seal kind `static-node-file` the key is the node file `/var/lib/catalyst/seal/openbao-seal-<key id>.key` of every control-plane node, and it is recovered from the Sovereign's encrypted infrastructure state, from which provisioning writes the file again (contract C8, `docs/contracts/c8-seal-provider.md`). With `cloud-key-service` it never leaves the key service, and the nodes' credential must still be allowed to use it.

1. Take the newest object under `<backup.prefix><region>/` from before the loss and copy it to the admin machine.
2. Place the seal key: the node file with the key id that the stanza of ConfigMap `flux-system/sovereign-seal-profile` names.
3. Install the chart into an empty store with `selfInit.enabled: false` (suspend HelmRelease `flux-system/bp-openbao` and set the value), so that the store starts uninitialised. Initialise it once; the root token it prints belongs to the empty store:
   ```sh
   kubectl -n openbao exec -it openbao-0 -- bao operator init -recovery-shares=1 -recovery-threshold=1
   ```
4. Copy the snapshot in and restore it with that root token. `-force` is needed because the snapshot comes from another store:
   ```sh
   kubectl -n openbao exec -i openbao-0 -- sh -c 'cat > /tmp/restore.snap' < <UTC time>.snap
   kubectl -n openbao exec -it openbao-0 -- sh -c 'BAO_TOKEN=<root token> bao operator raft snapshot restore -force /tmp/restore.snap'
   ```
   The restored store replaces the empty one: the root token and recovery key of step 3 are void; delete them.
5. Verify a known key: as a member of `sovereign-admins`, `bao kv metadata get -mount=secret <a path you know>` answers with the version you expect, and the `openbao-config` reconciler logs in again. Then set `selfInit.enabled` back and resume the HelmRelease; the self-initialisation skips an initialised store.
6. If the snapshot is older than `cloudKey.replacedAt` of ConfigMap `catalyst/self-sovereign-cutover-status`, it brings back a cloud key that has ended: enter a new one under Settings, Cloud credentials (§2.28).

**The restore drill (SEC-181).** With `restoreDrill.enabled` (it needs `backup.enabled`; the kit switches both on in slot 08), CronJob `openbao-restore-drill` proves steps 3 to 5 before every backup, `restoreDrill.leadMinutes` (5) ahead of it. As service account `openbao-config` it logs in with role `openbao-config-admin` and mints a token through token role `sec-g10-drill`: policy `sec-g10-drill` only, which reads and writes `secret/data/sec-g10-drill/canary` and nothing else, at most 15 minutes, not renewable. It writes a fresh random canary there, waits at most `restoreDrill.waitSeconds` (540) for this region's first snapshot in the bucket that is newer than the write, restores it into a scratch OpenBao in its own pod (the store's seal stanza and the node's seal file, storage in the pod, listening on `127.0.0.1` only; never the live store), and reads the canary back with the same token, which the restored store knows. It then revokes its login, and with it the token, and writes ConfigMap `openbao/openbao-restore-drill`: the snapshot's key and time, the SHA-256 digests of the value written and of the value read, the token's lifetime and any error. Gate check SEC-G10 reads that record in every region: no record, a snapshot older than 7 hours, digests that differ or a token over 15 minutes fail. A failed drill is a failed Job: `kubectl -n openbao logs job/<name>` and `kubectl -n openbao get configmap openbao-restore-drill -o yaml`. The bucket's key pair reaches namespace `openbao` as the reflector's copy of `flux-system/object-storage`.

### 2.19 A machine reached by SSH with a signed certificate (ACC-131)

An AccessTarget of kind `ssh` (ADR-0033) opens a terminal on a machine outside the cluster's pods. No key or password of the machine is stored: each session gets its own key pair and a user certificate signed by the region's SSH authority of OpenBao (`ssh/`).

1. On the machine, trust the authority for user certificates. Its public key is read without a token from the OpenBao of the region the sessions run in, `GET /v1/ssh/public_key`. Each region has its own authority: a machine that sessions of two regions reach holds one line per region. In `sshd_config`:
   ```
   TrustedUserCAKeys /etc/ssh/openova-ca.pub
   ```
   The machine maps a certificate's principal to the local account of the same name; create the accounts the target offers.
2. Declare the target in the namespace that owns it:
   ```yaml
   apiVersion: access.openova.io/v1alpha1
   kind: AccessTarget
   metadata: {name: db-1, namespace: acme}
   spec:
     kind: ssh
     ssh:
       host: db-1.acme.internal      # a host name or an IPv4 address
       port: 22                      # 22 when absent
       principals: [ops, deploy]     # the accounts a grant may name
       hostKey: "[db-1.acme.internal]:22 ssh-ed25519 AAAA..."   # a known_hosts line; absent, any key is accepted
     policy:
       approval: {required: true, count: 1}
       maxDuration: 1h
   ```
3. A grant names one of the principals in `spec.account`. A grant whose account the target does not offer turns `Invalid` with reason `AccountNotAllowed`; a session request that names another account than its grant is refused, and a break-glass request must name one of the principals.

What the access controller does: while the target is valid it writes OpenBao role `ssh/roles/acc.<namespace>.<target>` on every pass of the target and, after the role's first successful write, puts the finalizer `access.openova.io/ssh-role` on the target. A pass runs on an event of the target (or a retry after a failed one), never on a timer: a role changed or removed in OpenBao by hand is put back at the target's next event, not before. It shows the role's name in `status.openbaoRole` and sets the condition `CredentialRoleReady`. When the target turns invalid the role is removed, `status.openbaoRole` is cleared and the condition names what is wrong; when the target is deleted the role is removed first and the finalizer after it, so no role outlives its target. A target that stays in deletion could not have its role removed: the controller's log names the role and OpenBao's answer (most often OpenBao not answering), and the removal is retried.

What a session gets: a certificate for exactly one principal (the account), valid five minutes, whose key id is the session's UID (sshd logs it as `Accepted certificate ID "<uid>"`), with the extension `permit-pty` only: no port, agent or X11 forwarding. The role allows any critical option (OpenBao has no value that allows none), but the session's request asks for none, so the certificate carries none. The certificate is used at the connection only; the open session does not need it again. The session pod may reach `host:port` and nothing else: the controller's policy allows an IPv4 address as a `/32` and a host name by DNS name. A name-based rule does not match the pods of the cluster itself, so a machine that runs as a pod needs its own network policy that admits the session pods (label `access.openova.io/session: "true"`).

When a session fails to connect: `kubectl -n <namespace> get accesstarget <name> -o yaml` shows whether the role is written; the machine's sshd log shows a refused certificate (wrong authority, a principal it does not know, or a clock more than a few minutes off); a host key mismatch is refused by the session before any login.

### 2.20 A PostgreSQL database reached from psql (ACC-132)

An AccessTarget of kind `database` (ADR-0033) opens psql on one database of a CloudNativePG cluster in the target's own namespace. No password is stored: each session logs in as a user OpenBao makes for it.

1. Bind the database to OpenBao for the service account `access-session`, one dynamic entry per mode the target offers, in the values of its bp-postgres release (the binder of `platform/secrets-lib`):
   ```yaml
   databaseCredentials:
     dynamic:
       - {serviceAccount: access-session, database: app, mode: ro, ttl: 1h}
       - {serviceAccount: access-session, database: app, mode: rw, ttl: 1h}
   ```
   The instance's own policy admits the CloudNativePG operator alone: admit on 5432 the session pods (label `access.openova.io/session: "true"`) and the OpenBao servers, as the fixture of gate check ACC-G08 does (`tests/acceptance/sovereign/fixtures/access/db-target.yaml`). The namespace's tier must let it reach OpenBao (`openova.io/tier: org`).
2. Declare the target in the namespace of the cluster:
   ```yaml
   spec:
     kind: database
     database: {engine: postgresql, cluster: app-pg, database: app, modes: [ro, rw]}
     policy:
       approval: {required: true, count: 1}
       maxDuration: 55m              # set it; for kind database at most 55m
   ```
   The session's login to OpenBao (login role `access-session-db`), which reads the user, lasts at most 55m; the cap keeps a session inside it.
3. A grant names a mode in `spec.account`. A grant for a mode the target does not offer turns `Invalid` with reason `AccountNotAllowed`.

What the access controller does: it makes the service account `access-session` in the target's namespace and writes no OpenBao role and no finalizer (`status.openbaoRole` stays empty).

What a session gets: its pod runs in the target's namespace. The container `db-proxy` (PgBouncer on `127.0.0.1:6432`) holds the user OpenBao makes on the read of `db/creds/<namespace>.access-session.<database>.<mode>` from the CSI mount; the container `tool` runs psql, started by guacd through k8s-ws-proxy, as the fixed user `session` over loopback; it mounts nothing, holds no password and has no shell. The user is a member of the group role `<database>_<mode>` and runs as it. The session's policy reaches the cluster's pods on 5432 and the exec gateway on 8443, nothing else.

When a session fails to connect: `kubectl -n <namespace> logs access-<uid> -c db-proxy` shows PgBouncer's log (it carries no password); `kubectl -n <namespace> get jobs -l secrets.openova.io/db-cluster=<cluster>` shows whether the binder finished; a refused login in the instance's log names the user. A session turns Ready only once PgBouncer accepts on `127.0.0.1:6432` and the tool runs (else it ends with `start-failed`); when db-proxy or the tool ends later, the session ends with `status.endReason` `pooler-ended` or `tool-ended`.

The user ends with the session. The pod reports the accessor of its OpenBao login; the access controller looks it up and keeps it only when OpenBao names it a token of login role `access-session-db`, of the service account `access-session`, in the namespace of the session's pod (else it is refused, logged with the session's name and never revoked: condition `Revoked` False, reason `AccessorRefused`). A session's accessor is set once: a second, different report is refused and logged, the first kept; an accessor another session of the cluster holds, or whose token was created before the session's pod, is refused and logged. OpenBao's login of a session pod is the namespace's service account, not the session's own: a per-session identity in OpenBao is owed by the story that owns the login roles, and until then these checks are the fence. At every close, once the pod is gone, the controller revokes that token and with it the lease of the user: OpenBao ends the user's connections and drops it, and the condition `Revoked` turns True. The end of a session waits for nothing but the cluster: while OpenBao cannot look up or revoke, the session still ends with its reason and its pod is deleted, and it stays Closing, retried, until the accessor is taken and revoked. The bound, with OpenBao up: a pod still there `closeWait` (20 seconds, `core/controllers/access/internal/controller/session_controller.go`) after the session's end is deleted at once, and the pass that finds the pod gone revokes, so the user ends at most 20 seconds after the session's end. The agent's report lives in the controller's memory, and the agent repeats it, unanswered, for as long as its pod lives, so a controller restart while the pod lives loses nothing. A session whose pod is already gone when the controller restarts, its accessor not taken yet, loses its report: the session closes with "nothing to revoke" logged, and the user ends at the login's own end, 55 minutes, as it does when no accessor reached the controller. Recorded, not built: a database user lost before the session's end by an outside cause does not end the session with a reason. DURING a session the person can set the session user's password and so holds a credential for the session's remaining life; what they do through the session is recorded, what they could do with it from another place during that time is not: the session's maximum duration is the bound, and the user's VALID UNTIL stays as the second bound.

Known limits, not yet built:
- One database release per namespace for an access target: the role a session reads, `db/creds/<namespace>.access-session.<database>.<mode>`, holds no cluster name, so two releases binding the same database name in one namespace write the same role and the last writer wins.
- PgBouncer reaches the cluster with `sslmode` `require` (encrypted, server not verified); `verify-full` against the cluster's certificate authority is owed.
- That the tool container mounts nothing is written by the access controller; admission refuses it only the volume `creds`.
- Set each dynamic entry's `ttl` to at least the target's `maxDuration`, or OpenBao drops the user while the session runs; nothing checks the two against each other.
- On a Sovereign of several regions the dynamic user is named `dbe-<mark>-…`, not `v-…`; read the user from the instance's log by either form.

### 2.21 Hand-over of the load-balancer members to the per-region controllers (NET-184)

On a Huawei Sovereign each region has its own gateway and console load balancers. The OpenTofu module (`infra/providers/huawei/main.tf`) creates them with empty pools. The cloud controller of each region writes their members: Deployment `kube-system/cloud-controller` of `bp-huawei-cloud-controller`, installed by kit slot 55c. The pools hold the region's edge nodes, on the host ports 443/80 (gateway) and 8443/8080 (console). Never a node port.

Make before break. The value `cloudController.sweepPeerRegionMembers` of the chart defaults to `false`, and slot 55c does not set it. With `false`, a controller owns only its own region's members:

- It reads its region's node network (`nodeCIDR`) from the ConfigMap `flux-system/sovereign-network-registry`, key `NETWORK_REGISTRY_JSON`. The parent writes that ConfigMap into every region at the hand-over.
- It leaves every member whose address is outside that network.
- It removes a stale member inside it.

Before the hand-over the ConfigMap does not exist. While it is absent, or holds no valid `nodeCIDR` for the region (empty or not a CIDR), the controller cannot tell its own stale member from another region's member. So each pass only adds the region's edge nodes and removes no member.

A fresh Sovereign never has another region's members in a pool, so it needs nothing below. An existing Sovereign whose shared load balancer held every region's edge nodes is handed over in this order:

1. Apply the module and the kit (slot 55c) as they are.
2. Each region's own gateway and console load balancers and their addresses exist.
3. Each region's controller has written its members. The ConfigMap `kube-system/cloud-controller-status`, keys `gateway` and `console`, names this region's edge nodes.
4. DNS holds every region's address.
5. Only then set `cloudController.sweepPeerRegionMembers: true` in Git, in the values of the Sovereign's release of `bp-huawei-cloud-controller`. Each controller then also removes the other regions' members, so each pool holds exactly its own region's edge nodes.

### 2.22 Privileged access: targets, grants, sessions and recordings (ACC-140)

The access plane (ADR-0033) gives a person a session of limited time on a pod, a machine (§2.19) or a database (§2.20) under a grant, records it and replays it to a reviewer. It is `bp-guacamole`. Each region runs one access controller, for the sessions on the targets of its own region. On a Sovereign of two regions the common host `guacamole.<fqdn>` leads, in every region, through one Service (`access-controller-global`) to the controller of the region that writes, and this Service moves with a promotion; the host `guacamole-<region id>.<fqdn>` leads to that region's own controller (Service `access-controller-<region id>`). Each step has a console page under **Access** (tabs Targets, Requests, My access, Sessions) and a catalyst-api route under `/api/v1/sovereigns/{id}/access`; without the Blueprint the routes answer 404 `access-not-installed`. Targets and grants are files in the Sovereign's Git repository: every request, approval, suspension and revocation is a commit, so Git's history is the record of who asked, who decided and when.

1. **Declare a target.** A sovereign-admin of tier admin: Targets → "Add a target", or `PUT /targets/{namespace}/{name}` with `{"spec": {...}}`. The kind is `pod`, `ssh` (§2.19) or `database` (§2.20). The policy and its defaults:
   ```yaml
   policy:
     requesters: {minTier: admin}            # the lowest tier that may request
     approval: {required: true, count: 1, approvers: {minTier: admin}}   # count 1 to 3, each a different person
     maxDuration: 1h                         # 5m to 12h; at most 55m for kind database
     recording: {keystrokes: false, retentionDays: 365, reviewerGroups: [sovereign-admins]}
     controls: {clipboardCopy: false, clipboardPaste: true}
     breakGlass: {allowed: true}
   ```
   A target is removed only while no grant names it (409 `target-in-use`).
2. **Request.** The person who needs access: My access → "Request access", or `POST /grants`:
   ```json
   {"namespace": "acme", "target": "db-1", "reason": "rebuild the index after the failed migration",
    "ticket": "CHG-1042", "notAfter": "2026-12-13T12:00:00Z", "account": "ops"}
   ```
   The reason is 10 to 500 characters, the ticket at most 80. `notBefore` is now when absent, at most 5 minutes back and 30 days ahead; the window is never longer than the target's `maxDuration` (422 `window-too-long`). A requester below `requesters.minTier` gets 403 `tier-too-low`. Within 30 days of a suspension of the requester's grant on the target, the next grant needs approval even when the target asks for none.
3. **Approve or reject.** Another person of tier `approvers.minTier`: Requests → Approve, or `POST /grants/{namespace}/{name}/approvals`. The subject approving their own grant gets 403 `self-approval`; a grant already decided, 409 `not-pending`. Reject is `DELETE /grants/{namespace}/{name}`; the same call from the subject withdraws the request ("Withdraw your request"), and on an approved grant it revokes it.
4. **Connect.** Inside the window: My access → Connect, which opens `https://guacamole.<fqdn>/connect?namespace=<ns>&grant=<grant>`. The person signs on through Keycloak, accepts the recording notice and the session opens. A grant holds at most 2 open sessions (409 `session-limit`; value `access.session.maxConcurrentPerGrant`), and a session idle for 15 minutes ends (`access.session.idleTimeoutMinutes`). 403 `no-active-grant`: the window is not open, or the grant is not approved, is suspended or is revoked. 503 `audit-unavailable`: the event could not be written, and no session opens unrecorded. A target whose `spec.region` names another region is opened only by that region's controller: the page goes on to that region's host by itself, and the session opens there once that region's cluster holds the target and the grant.
5. **Replay.** An ended session: `https://guacamole.<fqdn>/replay/<session uid>`. A session still running: Sessions → Watch, the same page with `?follow=true`. Only a member of the target's `recording.reviewerGroups` plays a recording, never the person whose session it is (403 `own-session`; anyone else 403 `not-reviewer`). 404 `not-sealed`: the recording is still being written; 409 `integrity-failed`: its manifest does not match its chunks, or at the end of the session a chunk was not the one the recorder wrote. Where Sessions says `end of the recording missing`, the recorder never stated the end of that recording: the last part may be missing. What the session's status had counted is unchanged; `unconfirmed` in `status.recording.streams` is the number of last chunks it had not counted (the controller restarted, or an answer was lost), which only their own chain holds together. A session object is deleted 30 days after its end (`access.sessionObjectTTLDays`); its recording stays, and the replay then takes `?prefix=<prefix>`.
6. **Verify a recording.** The prefix is the session's `status.recording.prefix` (`kubectl get accesssession -A`): `org/<slug>/yyyy/mm/dd/<uid>/` or `platform/yyyy/mm/dd/<uid>/`. In the cluster of the region that ran the session:
   ```
   kubectl -n guacamole exec deploy/access-controller -c controller -- /access-controller verify \
     --prefix <prefix> --openbao-address http://openbao.openbao.svc.cluster.local:8200
   ```
   The other flags default to the chart's values; take them from the Deployment's args when those differ. It prints one JSON verdict: `valid` (exit 0), `integrity-failed` (1), `no-longer-kept` (2: the keeping time has ended, and the answer names the date) or `not-checked` (2). An auditor who cannot sign passes `--public-key-file <file>` with the answer of `bao read -format=json transit/keys/access-recordings` and needs no OpenBao login. Gate check ACC-G06 runs this command.
7. **Break-glass.** When no grant can be approved in time, a member of `sovereign-admins` (`access.breakGlass.group`) opens `https://guacamole.<fqdn>/connect?namespace=<ns>&target=<target>&breakGlass=1` and writes a reason of 10 to 500 characters (400 `break-glass-reason`). Not a member, or the target's `breakGlass.allowed` is false: 403 `break-glass-not-allowed`. The session records keystrokes whatever the target's policy says, Sessions shows "break-glass: <reason>", and the event `catalyst.access.break_glass_used.v1` is sent with `session_opened.v1`. Replay every break-glass session (step 5).
8. **Suspend and resume.** A person of tier `approvers.minTier`, the subject included: `POST /grants/{namespace}/{name}/suspend` with `{"reason": "..."}` of 10 to 300 characters (422 `reason-invalid`; 409 `not-suspendable` when already suspended or ended). The open sessions end and the approvals are removed. `POST .../resume` by another person, never the subject, is the grant's one approval (409 `not-suspended`).
9. **Recordings after a move of the Primary.** Recordings stay in the object store of the region that wrote them; nothing moves or copies them. The recordings bucket (kit slot 63, alias `recordings`) is written per region and is not replicated. Each region's controller writes and reads its own region's bucket, and removes the recordings there when their time has ended. After a move the common host leads to the new writer's controller, so replay there answers not-found for sessions that the old region ran. The old region keeps its controller: while it runs, replay such a session at `https://guacamole-<region id>.<fqdn>/replay/<session uid>` with the old region's id, and verify it with step 6 in that region's cluster.
   - Keep the old region's recordings bucket, its binding `mounted/data/guacamole/shared/binding-recordings/e<N>` and its transit key `access-recordings` for as long as any recording in it is inside its retention (`status.recording.retainUntil`). Each object is locked until then and cannot be deleted earlier, except the chunks of a session that was sealed more than a day after it began: their locks end before that date, and until it only the controller keeps them. The access controller removes a recording when its keeping time and its locks have ended and leaves an entry under `removals/` in the bucket ([ADR-0057](adr/0057-a-recording-is-removed-when-its-keeping-time-has-ended.md)). The controller of each region does so in its own region's bucket, whichever region is primary, so the old region's controller goes on removing its own recordings.
   - To verify such a recording outside the old region's cluster (an auditor's machine), while that region runs: read the six keys of that binding from the old region's OpenBao (`endpoint`, `region`, `bucket`, `path-style`, `access-key-id`, `secret-access-key`) and write each as a file of that name in one directory, with `endpoint` set to an address of the old region's S3 gateway that you can reach. Read `bao read -format=json transit/keys/access-recordings` from the same OpenBao into a file, then run `access-controller verify --prefix <prefix> --recording-binding-dir <directory> --public-key-file <file>`. Remove the directory afterwards.
   - While the old region is down its recordings cannot be read; the lock keeps them until it returns.

**Control mapping.** Each row names a control, the references as cited, what the platform does and the gate check that asserts it. A row is met only when its check is green in the gate verdict; the state of each check is in `docs/ledger/gates.yaml`. A row with no check is not counted as met. The references are as cited and are checked against the current texts by the compliance area.

| Control | References as cited | What the platform does | Gate check |
|---|---|---|---|
| Privileged rights by need and time-limited | ISO/IEC 27001:2022 A.8.2, A.5.15, A.5.18; EU 2024/1774 Art. 21 | a grant with a window; no standing account | ACC-G04, ACC-G03, ACC-G13 |
| Approved by another person | PCI DSS v4.0 7.2.3 | self-approval refused; a second identity approves | ACC-G04, ACC-G17 |
| Access reviewed periodically | PCI DSS v4.0 7.2.4 | targets and grants are Git files with their history | none: not met |
| Unique identity per session | PCI DSS v4.0 8.2.1, 8.2.2; ISO A.5.16 | personal sign-on; SSH key id is the session UID; a database user per session | ACC-G07, ACC-G08, ACC-G14 |
| Third-party access | PCI DSS v4.0 8.2.7; ISO A.5.19–A.5.22 | the same grant, approval and recording | ACC-G04, ACC-G02 |
| Authentication information protected | ISO A.5.17; PCI DSS v4.0 8.6.2 | credentials made per session by OpenBao, never stored or shown | ACC-G03, ACC-G08 |
| Privileged actions logged and protected | PCI DSS v4.0 10.2.1.2, 10.3, 10.5.1; ISO A.8.15; EU 2024/1774 Art. 12 | recording under object lock, 365 days by default, signed manifest | ACC-G06, ACC-G02 |
| Segregation of duties | ISO A.5.3 | no replay of one's own session; Organizations isolated | ACC-G02, ACC-G09 |
| Privileged utilities | ISO A.8.18 | tools only in the session image; no shell in the database tool | ACC-G08, ACC-G15 |
| Data leakage | ISO A.8.12 | a session reaches its one target | ACC-G05 |
| Strong authentication | PCI DSS v4.0 8.3, 8.4; ISO A.8.5; EU 2024/1774 Art. 21 | Keycloak sign-on at the broker; the second factor is the realm's setting | none for the second factor: not met |
| Idle sessions end | PCI DSS v4.0 8.2.8 | 15 minutes | none (a unit test only): not met |
| Clipboard copy off | ISO A.8.12 | `clipboardCopy` false by default | none: not met |
| Monitoring and review of sessions | ISO A.8.16; PCI DSS v4.0 10.4.1.1 | review findings | ACC-G10, not built |
| Break-glass reviewed | ADR-0033 | keystrokes forced, event sent | ACC-G18 (disposition), not built |

Known limits, not yet built:
- A break-glass session has no recorded disposition (gate check ACC-G18); its review is the replay of step 5.
- No check asserts the clipboard controls, the idle end or a second factor at the broker.
- Recordings of an earlier Primary are read only through the region that wrote them (step 9): no route of the new Primary reaches the other region's bucket, and the bucket is not replicated.
- The framework model's `checks` field (`platform/kyverno-policies/chart/model/schema/framework.schema.json`) takes only lower-case identifiers, so the mapping above cannot be loaded as gate checks there; it lives in this section.

### 2.23 Rebuild-from-Git drill (CTL-610, gate check CTL-G08)

Git is the system of record ([ADR-0021](adr/0021-git-first-write-path-and-event-backbone.md)) and its bundles are the backup of it ([ADR-0036](adr/0036-backup-and-restore.md)). The drill proves that the live objects can be rebuilt from those bundles alone. It runs as gate check CTL-G08 (`tests/acceptance/sovereign/internal/suite/check_ctl_rebuild_from_git.go`) in the writer region. It needs the bundle CronJob and bucket of FND-G18, so on the local pack, which has neither, it fails as not measured.

What it does:
1. Reads every Flux `GitRepository` and `Kustomization`, the bundle CronJob of FND-G18 and the bucket it writes, and lists every locked kind the API server serves.
2. Creates the scratch namespace `ctl-g08-<run>` with one Pod. The Pod restores the newest bundle of every repository into a bare Git store in the Pod, clones each at the bundle's revision and prints every file each Kustomization path holds. This store stands in for the Git server of a fresh environment.
3. Substitutes the `postBuild` variables, places each object in its target namespace and applies it with a server dry-run as the Kustomization's service account. It then compares the spec digest of each rebuilt object of a locked kind with the live object, and deletes the namespace.

Reading a failure: the evidence field `differences` lists up to 50 of `difference_count` lines, sorted. "live, but not in the restored Git" is a live object no bundle rebuilds; "only in Git, the live region lacks it" is the reverse; "the spec rebuilt from Git differs from the live spec" is a spec digest that does not match; "applied by X, but in Git of Y" is an object two Kustomizations claim. A read that fails stops the check as unknown and is never counted as absent; no object compared at all is a failure too. A Kustomization whose source uses patches, images, components, name prefixes or suffixes, `substituteFrom` a Secret, `.sourceignore` or a semver ref fails closed and is named. Objects made by Helm, derived by a controller or installed from the catalogue are counted, not compared. The check records each Kustomization's `lastAppliedRevision`; a difference there means the bundle is older than the live state, so run the bundle CronJob and repeat.

Limits: the rebuild is a server dry-run in the live cluster, not an apply to a second cluster; only the writer region is compared; Flux's `--default-service-account` is not read.

---

**What the check compares (since the architect's decision of 14 December).** An object without the labels of a Kustomization is compared when a Kustomization from Git rebuilds it; otherwise it is a difference "no Git origin". A namespace on the closed list the cluster makes (`default`, `kube-system`, `kube-public`, `kube-node-lease`) is not a difference; when Git holds it as well, it is compared. Any other namespace without a Git origin is a difference. The digest covers `spec`, the keys of `spec.crossplane` that Git states, and the content outside `spec`. The newest record of a Helm release decides whether the release exists; an uninstalled newest record means it does not. A binding with no resource rules takes the resources of its policy; a binding from which no resource can be determined is the difference "the kinds this binding locks cannot be determined". A GitRepository whose URL host is not the Git server of the bundles is not rebuilt. An applied revision `main@sha1:<sha>` and `<sha>` name the same commit.

**Paths with a kustomization file (the architect's decision of 14 December).** The drill Pod keeps the bundle image as its init container `restore`, which restores into the shared scratch folder and exports the tree of each path that holds a kustomization file. Its container `build` runs `kubectl kustomize` on each such path with the image `harbor.openova.io/proxy-dockerhub/alpine/k8s:1.31.4`, the one the kit pins for its Jobs (`platform/flux/chart/values.yaml`, `clusters/_template/bootstrap-kit/04b-bp-kured.yaml`, `clusters/_template/bootstrap-secrets/seed/job.yaml`; a unit test compares the check's constant with them). The build has no network: the proxy variables point at a closed local port and Git may use only `file`. It tries the default load restrictor first and then `LoadRestrictionsNone`, prints only the objects of locked kinds, and that output replaces the path's file list; the check in Go judges it. A remote base, a Git reference, `helmCharts`, or a path that leaves the restored tree fails the build, and the failure is a difference naming the path and the build's message. Measured on `clusters/_template`: 36 paths hold a kustomization file; 29 build with the default restrictor, 6 need `LoadRestrictionsNone` (`providers/hetzner`, `providers/huawei`, its `cluster-classes/cce-standard-vpc` and `kit-profiles/cce-standard-vpc`, `providers/local/kit`, `sovereign-object`), and `bootstrap-kit-crs`, empty in the template, fails both ways (see `docs/ledger/plan/found/CTL-610.md`).

### 2.24 Air-gapped release: the offline bundle (SOV-530, gate check SOV-G14)

A Sovereign that reaches no origin registry takes a release from a file. `sovereign-ops` (`core/cmd/sovereign-ops`) has two subcommands for it:

1. On a host that reaches the origin registry, `bundle-make --version <v> --from <host> --release-path <path> --output <file>` copies the closure of the release `<v>` (the tag of `catalyst-bom`) into one file: a tar archive of an OCI image layout, readable by any OCI tool before it crosses the air gap. `--from-scheme http`, `--from-ca <file>` and `--auth-file <file>` (repeatable, `{"auths":{host:{auth}}}`) are optional. `--capabilities <NAME>=<value>,...` is needed when `<host>` is a region's registry, see below.
2. In the region, `bundle-load --input <file> --to <host> --release-path <path>` copies the release from the file into the region's registry. `--version <v>` picks a release when the file holds more than one; `--to-scheme`, `--to-ca` and `--auth-file` are optional; `--capabilities` repeats what the file was made with.

Both run the copy of `closure-copy` against a registry the process serves on a loopback address from the file, so a release in a file is checked as a release on a registry is: every digest present, every listed tag at its digest, `catalyst-bom` and `catalyst-kit` signed by the release key of `RELEASE_PUBLIC_KEY_B64`, never by a key the file carries. `bundle-load` verifies the whole file before it writes a byte to the region's registry. Each needs a writable `TMPDIR` with room for twice the closure, besides the room of the bundle file.

`bundle-load` moves no channel tag. The CronJob `flux-system/release-sync` (`clusters/_template/release-sync/cronjob.yaml`) does: with `ORIGIN_REGISTRY_HOST` empty and `SOVEREIGN_CONSUME` local, it reads the releases loaded into `LOCAL_REGISTRY_HOST`, verifies the highest and copies nothing. With `RELEASE_AUTO` true it moves the channel tag to that release; otherwise it logs the release and leaves the tag. A loaded release that cannot be read or fails the check ends the run with an error (exit code 1); a verified release this Sovereign may not take (lower than the running version, or outside its upgrade path) is refused and logged as `release-sync: refused: ...; nothing is copied`.

A bundle made from the origin holds the whole release, also the images of every capability that is switched off. Make the medium of an air-gapped Sovereign there and without `--capabilities`. A region's registry holds no image of a capability that is switched off, so `bundle-make` from it needs `--capabilities` with the value of `RELEASE_CAPABILITIES` of the CronJob `flux-system/release-sync`; such a file lacks those images, and `bundle-load` refuses it unless it gets the same value.

A capability that is switched on after the cutover gets its images before its workload starts: the release `flux-system/capability-images` (slot 06d) copies them from the origin and the capability's own release waits for it. A Sovereign without an origin cannot copy them: that release stays not Ready, the log of its Job says to load the whole offline bundle of the release, and the capability waits. Load the bundle of the running release that was made from the origin with `bundle-load`; the release retries by itself and the capability starts.

Gate check SOV-G14 (`tests/acceptance/sovereign/internal/suite/check_offline_bundle.go`) proves the path in each region without changing it: it creates the Pod `flux-system/sov-g14-offline-bundle` from the job template of `release-sync`, whose init containers run `bundle-make` of the release the region runs (`RELEASE_RUNNING_VERSION` of the ConfigMap `sovereign-release`) from the region's registry and `bundle-load` of that file back into it, both with the CronJob's own `RELEASE_CAPABILITIES`, and whose container runs `release-sync` with `ORIGIN_REGISTRY_HOST` empty and `RELEASE_AUTO` false. It passes only when the log says `nothing to do: the release <v> of the channel <c>, which an offline bundle loaded, is the release this Sovereign runs` for the release `<v>` it bundled, fails on a refusal, an idle run, a line of the origin or another release, and deletes the Pod.

Limits: `bundle-make` and `bundle-load` of the check keep their `TMPDIR` on a 32Gi volume of its own and the bundle file on a 16Gi volume, so the whole closure must fit once in 16Gi; the CronJob keeps the 8Gi `/tmp` of its job template. Before the hand-over `SOVEREIGN_CONSUME` is origin, so release-sync reads no loaded release, and the local pack runs the `sovereign-ops` image main pins: the check fails there until that pin carries these subcommands (`tests/acceptance/sovereign/local-pack-expected-fail.txt`).

### 2.25 Moving the name servers of an installed Sovereign to the edge balancer (NET-186)

On a Huawei Sovereign each region's gateway balancer carries 53/UDP and 53/TCP listeners onto node:53 of the region's edge nodes, and the delegation names the balancer's address (module output `edge_addresses`). The module variable `dns_edge_only` is the switch. The module writes it into the kit as `POWERDNS_DNSDIST_EDGE_ONLY`, which drives `dnsdist.edgeNodesOnly` of slot 11. The parent sets it in the record of a deployment it creates (`dnsEdgeOnly`), and every apply writes the var-file from the record. The record of an installed Sovereign does not hold it, so it stays `false`: the region security group keeps 53 open and dnsdist runs on every node. Never a node port.

Make before break. An installed Sovereign the parent still holds moves in this order:

1. Apply the module and write the delegation again, in one call: `POST /api/v1/deployments/{id}/phases/tofu-apply/retry`. The apply keeps the switch off: the edge listeners, pools and monitors open, the region group keeps its 53 rules, and both paths answer. After the apply the parent writes the delegation again, because a completed delegation is owed again when the name-server addresses differ from the glue of its last write. The glue at the registry then shows the edge addresses.
2. Wait the glue's TTL (300 s).
3. Setting the switch on has no route yet. No route of the API changes a deployment's variables, and a `dns_edge_only` set by hand in the var-file is reverted by the next apply, which writes the var-file from the record. The Sovereign stays on both paths, and both answer.

A handed-over Sovereign refuses the retry, so the move is not available by these steps yet; it is owed in the validation phase, with the proof of the move itself.

### 2.26 A replacement mothership, provisioned and proven (SOV-920, gate check SOV-G15)

The mothership is a mode, not a different kind of cluster ([ADR-0017](adr/0017-sovereign-lifecycle.md) §10): a Sovereign whose variables say `SOVEREIGN_MODE: mothership` serves the provisioning routes and can be a parent. The present mothership is replaced by a new Sovereign, called M here, made by the standard create path and proven by a child walk. The present mothership is never converted in place, and its own configuration does not change: it acts only as M's parent, as for any Sovereign it creates.

1. **Create M from the present mothership.** `POST /sovereign/api/v1/deployments` on the present mothership's console, with two regions on Huawei kom4dc (§0, §9). The parent writes M's variables document from its own (`upstream.Served` in `core/controllers/pkg/upstream/upstream.go`): `SOVEREIGN_MODE` is `sovereign`, and `ORIGIN_REGISTRY_HOST` is the parent's registry. The present mothership has no variables document of its own (§2.27 step 5), so it hands over the values of `legacyOwnVariables` and `childVariables` (`products/catalyst/bootstrap/api/internal/provisioner/provisioner.go`). Read both keys in M's ConfigMap `flux-system/sovereign-variables` once M boots. They must read:
   - `ORIGIN_REGISTRY_HOST`: `ghcr.io`, the public build registry;
   - `ORIGIN_PROXY_ENDPOINTS_JSON`: `https://xpkg.upbound.io` for the proxy name `xpkg.upbound.io` (`legacyOriginByName`), and for each other proxy name of `legacyOwnVariables` the present mothership's registry by its public name, `legacyOriginRegistry` (no adapter names another address in `OriginRegistryByProvider`).

   Both keys name company hosts (`ghcr.io` and the present mothership's registry), and the cutover does not change them: its step `upstream-flip` changes three other keys of the document and leaves these two as they are (`core/cmd/sovereign-ops/internal/flip/flip.go`, and `Flipped` in `upstream.go`: `SOVEREIGN_CONSUME` becomes `local`, `REGISTRY_HOST` M's own `LOCAL_REGISTRY_HOST` and `REGISTRY_SCHEME` `https`). So they read the same after step 2; SOV-940 removes them with the functions that write them (§2.27). Any other value stops the run, an address that is no `https` name above all.
2. **Wait until M is Independent.** The phase key of `catalyst/self-sovereign-cutover-status` (`products/catalyst/bootstrap/api/internal/handler/cutover.go`) in M's first region reads `Independent`, and the cutover is complete: every step passed, the deny-egress hold of `egress-block-test` included.
3. **Set mothership mode on M.** The create request cannot set it: its kit keys refuse a contract key, and `SOVEREIGN_MODE` is one. Commit `SOVEREIGN_MODE: "mothership"` into `platform/root/sovereign-variables.yaml` of the fleet folder of each of M's regions, in M's own Gitea, the source its Flux reads after the cutover. Wait until `flux-system/sovereign-variables` in each region and `GET /api/v1/sovereign/self` on M answer `mothership`. Do this before the walk: when the mode is not set, the walk sets it and afterwards puts the file back as it was, which leaves M a plain Sovereign. The Organization pool domains M gives its children are those of its own `ORG_POOL_DOMAINS` in the same file: the chart has no built-in set, so a mothership whose document lacks the key gives none until the key is committed there.
4. **Run the child walk with M as the parent.** Gate check SOV-G15 (`tests/acceptance/sovereign/internal/suite/check_child_walk.go`) runs against M through the acceptance suite (`tests/acceptance/sovereign/README.md`). The suite runs a gate check only when `ACCEPT_MANIFEST` names a file that holds the gate manifest; without it, it runs the journeys J1 to J5 and no gate check (`tests/acceptance/sovereign/cmd/sovereign-acceptance/main.go`). `ACCEPT_CONSOLE` is M's console, the suite reads M with M's kubeconfig, and `ACCEPT_CHILD_REQUEST`, which `check_child_walk.go` reads and describes, names a file with the JSON body of the create request for the child. The gate's body is `tests/acceptance/sovereign/fixtures/child-request.json`: `sovereignDomainMode` `byo` with the label `t60` and no `sovereignFQDN`, two Huawei regions with their sizes, no `cloudRegion` and no `orgEmail`. A body without `sovereignFQDN` names the child `<label>.<M's FQDN>`, inside M's own zone, as the walk fills it. M's create then asks no pool manager (only a pool request reserves its name there, `CreateDeployment` in `products/catalyst/bootstrap/api/internal/handler/deployments.go`) and needs neither the Dynadot key nor the GHCR pull token, which only a pool request takes, and the delegation finds M's own zone as the one that encloses the child (`ParentZone` in `products/catalyst/bootstrap/api/internal/provisioner/delegation.go`). Not established: that M's catalyst-api has the Secret `powerdns-api-credentials`, without which M writes no delegation, and that the child's `DNS_MODE` is `delegated`. The child lives in M's cloud account, so the walk places each region without a `cloudRegion` in the cloud region of M's region at the same place, read from M's ConfigMap `catalyst-infra/sovereign-base-inputs`. M refuses a request whose `orgEmail` is not the e-mail of the session that sends it, so the walk puts the e-mail of the owner's session into a body that names none. The suite has no option that selects one check: from the whole manifest it runs every check that is `expected-fail` or `required`, lists the run's place in `runs_in` and is implemented in the suite (`SelectChecks` in `tests/acceptance/sovereign/internal/suite/registry.go`), which is many more checks than SOV-G15 against M. So cut the manifest down to SOV-G15, and run from the root of a checkout:
   ```sh
   python3 scripts/acceptance-gate.py export > gates.json
   jq '.checks |= map(select(.id == "SOV-G15"))' gates.json > sov-g15.json
   ACCEPT_MANIFEST=sov-g15.json ACCEPT_MINT=1 ACCEPT_CHILD_REQUEST=tests/acceptance/sovereign/fixtures/child-request.json \
     scripts/acceptance-sovereign.sh <M> --record --journeys ''
   ```
   `--journeys ''` runs no journey. The suite reads the cut-down manifest as it reads the whole one (`LoadManifest` checks only its schema) and selects SOV-G15 alone from it. The walk denies every company host to M's Pods with the policy `gate-sov-g15-egress`, creates the child through M's API and waits until the child is Independent. It checks from M's custody report that the child was born local, that M holds nothing of it and that M stays silent towards it. It then stops M's API while the child installs an Application, and adds a node to one of the child's node pools. It puts back what it changed on M; the child stays, for diagnosis.

   Once the record is read, remove the child. M's wipe route cannot do it: the child is Independent, so its cutover has run step `parent-release`, whose release call ends M's hold on it (`platform/self-sovereign-cutover/chart/templates/07-parent-release-job.yaml`), and `POST /api/v1/deployments/{id}/wipe` answers 409 `released` for it (`refuseReleased` in `products/catalyst/bootstrap/api/internal/handler/wipe.go`). Remove it as a released Sovereign by §2.17, **Decommission a released Sovereign**, with the child's FQDN from the record. Do these while the child still runs: take the offline backup of its state key (§2.17, steps 1 and 2, then the restore drill), then steps 1 to 4 of the decommission (export the var-files, delete the day-2 claims, release the disks and balancers and scale to zero, pause the Workspaces). Each of them reads or changes the running child. Step 5, `sovereign-ops decommission`, comes after them, on the custody machine. Today step 5 refuses the bucket of every Sovereign: the state `catalyst-infra-state-canary` of the permanent canary Workspace `catalyst-infra/state-canary` (`clusters/_template/infrastructure/base/state-canary.yaml`) holds one resource and is neither the base nor a unit of the pack (`plan` in `core/cmd/sovereign-ops/internal/restore/decommission.go`). Until the command accepts that state, the child stays on the cloud account after the walk: report it.

The run writes its record to `docs/ledger/acceptance/`. A run by hand is not a workflow run and names no candidate: its record shows the walk's result and never counts. The records that count come from the gate workflow `.github/workflows/foundation-gate.yaml`, dispatched with M's environment label and a candidate. `python3 scripts/acceptance-gate.py verdict --check SOV-G15` counts a record only if a workflow produced it, it names a candidate whose commit is on main and is the commit of the ref `rc/<candidate id>`, and, SOV-G15 being a `fresh` check, its provision was fresh. SOV-G15 is green on a pair of such records of one candidate from two different deployments: the older one finished before the newer one started, both say PASS for it, and no newer record says otherwise. M is proven when the walk with M as the parent is a record of that pair. The gate workflow's step that runs the suite sets `ACCEPT_CHILD_REQUEST` to the same file when the run is dispatched with `child_walk=true`, and only then: without it SOV-G15 fails before it changes anything on M. A candidate older than that file has none, and its walk stops before it creates a child. Its job `live` may run 1080 minutes, the worst case of the walk included (the workflow names each part), and in parent execution the Job on the parent 1070 (`scripts/gate-parent-job.sh`). A machine hosted by GitHub ends any job after 6 hours. A run cut off inside the walk does not put back what the walk changed on M: the policy `gate-sov-g15-egress` and the mode stay in M's fleet until a commit removes them.

Stop rule: a step that needs a hand change on M, such as a `kubectl` edit, a Secret set by hand or a patch outside Git, stops the run. Report it, fix it in the platform and provision M again; never carry the hand change forward. The commit of step 3 goes through Git, the system of record. Whether the mode should come with the create request instead is recorded in `docs/ledger/plan/found/SOV-920.md`.

Moving the public names to M, importing the records of the existing Sovereigns into M and stopping the old mothership's API come after this section, as a separate step (§2.27).

Status: SOV-G15 is `expected-fail` in `docs/ledger/gates.yaml`. Its green pair, with the walk with M as the parent in it, is owed in the validation phase.

### 2.27 Child records and public names move to the replacement (SOV-930)

Once §2.26 has proven M, the present mothership hands its work to M: the records of the Sovereigns it created, three public names (the console `console.openova.io`, the registry `harbor.openova.io` and the DNS interface `pdns.openova.io`) and the allocations of its pool manager. The company's mail does not move: the mail records of the zone stay as they are. The old mothership is stopped, not removed.

Preconditions: the record of the §2.26 walk with M as the parent is younger than 14 days, the founder has approved a change window, and every Sovereign the present mothership created, M apart, is released by its owner or wiped (step 2). Every step is make before break: M answers for a name before the name points at it.

1. List the children and probe them. Read every record the present mothership holds with `GET /sovereign/api/v1/fleet/sovereigns` on `https://console.openova.io`, signed in, page by page (at most 50 rows a page) until the rows reach its `total`. That route lists every record of the API's store, which the API loads from the volume `catalyst-api-deployments` when it starts, with no filter by owner and with the children already handed over (`collectFleetSovereigns` in `products/catalyst/bootstrap/api/internal/handler/fleet.go`). `GET /sovereign/api/v1/deployments` does not give this list: it leaves out every record marked `AdoptedAt`, the children already handed over, and shows a signed-in caller only the records they own (`ListDeployments` in `products/catalyst/bootstrap/api/internal/handler/deployments.go`). For each record, resolve `console.<sovereign FQDN>` and record the address and the HTTPS status of its console page and of its sign-in page. This before-list goes into the change record.
2. Move the records of the released children to M. Only released children move: a released child keeps a tombstone (its id, names, owner, times and custody fields), with which M answers the wipe with 409 `released`, which leads `scripts/sovereign-lifecycle.sh wipe` to the owner's decommission, and `GET /api/v1/deployments/{id}` with `adoptedAt` and `sovereignFQDN` for the redirect from the public console (`maybeRedirectToCustomerConsole` in `products/catalyst/bootstrap/ui/src/app/router.tsx`). No OpenTofu state, credential, kubeconfig or token moves, and a copy of the store files onto M's volume stays a hand change that is not done. First finish every other child on the present mothership: its owner completes the cutover to its release, or the present mothership wipes it. Then call `POST /sovereign/api/v1/fleet/move-records` with the body `{"replacement":"<M's deployment id>"}` on the present mothership, signed in as its own sovereign-admin (realm role `catalyst-admin` or `catalyst-owner`, or tier `admin` or `owner`, the gate of the release route). The records are about every customer: any other session, the owner of a deployment included, gets the answer of a route that does not exist (`products/catalyst/bootstrap/api/internal/lifecycle/records_move.go`):
   - a child, M apart, that is held or handed over and not wiped refuses the move with 409 `children-in-custody`, which names each such id, and nothing is sent;
   - otherwise the present mothership signs, of each released child, only what M reads of it (its id, status, owner's e-mail, FQDN, `adoptedAt`, `releasedAt` and state serial; `MovedRecord`), M's own record and every wiped child left out, with its hand-over signer, and posts them to `https://api.<M's FQDN>/api/v1/internal/deployments/import-released`, again on a connection error or a 5xx. The caller gets the count and the ids; the bundle is never in the answer nor in a log line;
   - M takes the bundle only in mothership mode and only when it verifies with the key M was born with, its parent's (`/etc/catalyst/handover-jwt-public/public.jwk`, never M's own signer). It refuses the whole bundle for a record that is not a tombstone, a record of its own FQDN, or another content under an id it holds, saves each tombstone and runs nothing for it; the same bundle sent again changes nothing.

   Check with `GET /api/v1/fleet/sovereigns` on M and one `POST /api/v1/deployments/<an imported id>/wipe` on M, which must answer 409 `released`. A child's own copy of its record is never taken. The move needs the route on both sides: M gets it through its own Gitea and registry, the present mothership through its tree, kept outside this repository. Not established: whether the present mothership takes a new image through that tree, how many of its children are still held or handed over (children handed over before the release existed never release by themselves), and whether its hand-over key is still the one M was born with. A key rotated since then makes M refuse every bundle with 401, and only a new M repairs that.
3. Check each name on M before it moves. For each name, `curl --resolve <name>:443:<M's gateway address>` (the address of M's balancer, never a node port) must answer from M with a certificate valid for that name. M serves none of the three names today, and no key of M's variables makes it serve them: every name M serves lies under M's own FQDN, which its create request fixes. M's console route has one host, `ingress.hosts.console.host` (`products/catalyst/chart/templates/httproute.yaml`), which the kit sets to `console.${SOVEREIGN_FQDN}` (`clusters/_template/bootstrap-kit/13-bp-catalyst-platform.yaml`); each listener of M's gateways serves a name under M's FQDN or one of M's zones (`clusters/_template/sovereign-tls/cilium-gateway.yaml`, from `platform/sovereign-tls-vars/chart/templates/configmap.yaml`); M's registry is `registry.${SOVEREIGN_FQDN}` (`clusters/_template/bootstrap-kit/19-harbor.yaml`) and its DNS interface `pdns.${SOVEREIGN_FQDN}` (`clusters/_template/bootstrap-kit/11-powerdns.yaml`). Until a change makes M serve the three names the move stops here. The present mothership serves its console and API under the prefix `/sovereign` (`sovereignAPIPublicURL` in `products/catalyst/chart/values.yaml`) and M serves them at the root: every path that people and children call on the present mothership must answer on M too. Then compare what stands behind the names. The DNS interface: `GET /api/v1/servers/localhost/zones` on both holds the same zones, with the same records. The pool manager, reached inside the cluster (`POOL_DOMAIN_MANAGER_URL`): `GET /api/v1/pool/<domain>/list` answers the same on both; no route takes allocations from another pool manager (`core/pool-domain-manager/internal/handler/handler.go`). The registry: the projects `proxy-ghcr` and `proxy-dockerhub` exist on M's registry. A check that fails stops the move.
4. Move the names. The records of the three names are kept outside this repository. Change them through Git, in one commit that names the old values, and wait for the records' TTL.
5. Check that the console answers from M. `GET /api/v1/sovereign/self` on `https://console.openova.io` answers `mothership` with M's own `sovereignFQDN`. Only a cluster with the ConfigMap `flux-system/sovereign-variables` answers so; the old mothership has none and is a mothership only by the older marker, an API without `SOVEREIGN_FQDN` (`products/catalyst/bootstrap/api/internal/sovself/sovself.go`).
6. Stop the old API for 14 days. Set Deployment `catalyst-api` in namespace `catalyst` to 0 replicas in the old mothership's tree, kept outside this repository, and read 0 back from the cluster. If the cluster does not show 0, that tree is not applied there: stop and report it, never a `kubectl scale` by hand. Nothing on the old mothership is deleted before the 14 days end; the volume `catalyst-api-deployments` keeps its records.
7. Probe the children again. Read every record M now holds as in step 1, with `GET /api/v1/fleet/sovereigns` on M's console, which serves it at the root, every page, and probe each child again. The after-list must equal the before-list: the same children, with the same addresses and answers. Both go into the change record.

Rollback: revert the commits of steps 4 and 6, wait for the records' TTL and probe the children again. After the 14 days SOV-940 removes what only the old mothership needed, `legacyOwnVariables` and `ORIGIN_PROXY_ENDPOINTS_JSON` among them (§2.26 step 1).

Stop rule: as in §2.26, a step that needs a hand change stops the move. The missing import of a child's record and of the pool manager's allocations, and the missing way for M to serve the three names, are recorded in `docs/ledger/plan/found/SOV-930.md`.

Status: the move is not available by these steps yet, because step 2 has no route and M does not serve the three names (step 3). It is owed in the validation phase, with the before-list and the after-list in the change record.

### 2.28 The cloud key during the hand-over (ownership-pivot, credential-revoke)

**No step waits for the owner.** The Sovereign goes on with the cloud key it was created with. No step of the cutover asks for a second key, and in mode supplied none ends a key. `docs/adr/0060-the-cutover-ends-without-an-act-of-the-owner.md` is the decision.

1. *ownership-pivot* writes the first key to `secret/catalyst/cloud/<provider>/sovereign` with `origin: creation`, unless a key is there already. It probes the key and goes on. A key found there that the cloud refuses is set aside at `.../sovereign-set-aside`, the notice `cloudKey.notice` with the reason `new-key-refused` is written, and the first key is taken. When the cloud refuses the first key too, the step fails with the cloud's answer and writes `ownerKeyRequest`: the cutover card then shows the form for a key. The card shows it only while `ownership-pivot` is the step that failed. Enter one that the cloud accepts; that starts the step again. The route answers `not-requested` while no request stands.
2. *credential-revoke* in mode supplied moves nothing and ends nothing. It proves that the cloud accepts the own key, that the plan gate passed with it, and that the bring-up Secret of every region holds the own key or the first one. When the two differ, `cloudKey.state` reads `replacing`. When the cloud no longer accepts the own key, the step fails and writes `ownerKeyRequest` as well. The card shows no form yet: the engine's next run takes ownership-pivot again, and that step plans with a key that works, or fails itself, and then the form is there. The same happens when a key was written after the plan: *parent-release* stops until ownership-pivot has planned with it.
3. *release-call* is made only when the custody bundle holds the state file of every cloud of the Sovereign, and ownership-pivot has moved each of them into the Sovereign's own bucket and planned it there. Right before the call the step reads every state once more from that bucket: each must be there, be of the bundle's lineage and not be older than the bundle's. A cloud that is not taken over stops the step with the name of its group, `r<n>`, a state that is missing or older, or a bundle the parent has sent since, with the name of the state; each sets `pivotOwed` in the status ConfigMap: the engine's next run takes ownership-pivot again by itself, also when it had ended well. When the call is made, `release.clouds` names each cloud the parent let go of. The parent erases nothing and answers 409 `state-not-held` unless the call names each state it has, of every cloud, with the same lineage and a serial that is not lower. A `sovereign-ops` from before this rule names the first cloud's only, so a Sovereign on two clouds needs the newer image first. The parent then compares the key with its own operator credential and with its other deployments, saves the result, and then purges every working directory of the deployment.
4. *custody-proof* asks for an empty custody report. It no longer asks that the cloud refuses the first key.

A Sovereign that an earlier release left waiting (`ownerWait` in the status ConfigMap `catalyst/self-sovereign-cutover-status`) goes on by itself: the next run of the step removes the wait. The engine looks every few minutes. On a Sovereign whose catalyst-api has `CATALYST_FIRE_CUTOVER_ON_HANDOVER=false`, start it with `POST /api/v1/sovereign/cutover/start`.

**A Sovereign on more than one cloud.** ownership-pivot takes over every cloud, each by the same gate. The group of a further cloud is `r<n>`, where `<n>` is the position of its first region. Its states go to `tofu-state/sovereign-base-r<n>` and `tofu-state/sovereign-base-r<n>-<unit>` in the Sovereign's bucket. Its base is planned with its own key; a plan that creates, replaces or destroys something is refused. Then the key goes to `secret/catalyst/cloud/<provider>/sovereign`, unless a key is there already, and the variables go to `secret/catalyst/tofu/sovereign-base-r<n>-inputs`. The status ConfigMap shows the groups in `pivot.cloudGroups` and the plan of each in `pivot.cloud.r<n>.planSummary`.

The key of a further cloud goes the way of the first one. The step asks that cloud whether it accepts the key. A refused key at `secret/catalyst/cloud/<provider>/sovereign` is set aside at `.../sovereign-set-aside` with the same notice, and the key the cloud was created with takes its place once the plan has passed with it. When that cloud refuses both, `ownerKeyRequest` names its provider and the fields of its key, and the form on the cutover card takes a key for it. Enter one there; nobody writes into the secret store. A cloud that does not answer has refused nothing, and the step is repeated.

A Sovereign that an earlier release took over on its first cloud only needs no act either: *parent-release* finds the further cloud missing, sets `pivotOwed`, and the next run takes over the others.

That needs the newer image of the API too, because an older one does not read `pivotOwed`. With an older API nothing is erased at the parent: *parent-release* fails with the name of the group, and after three repetitions the engine halts. Update the API image. The update alone does not start a halted cutover: press **Resume cutover** on the cutover card, or call `POST /api/v1/sovereign/cutover/start` as the sovereign-admin. The steps that ended well are not run again, except ownership-pivot, which takes over the missing cloud.

**What parent-release asks every cloud.** On a Sovereign on more than one cloud it asks each of them two questions before the parent erases anything. The answer comes from the cloud, and no answer holds the release as "no" does. The error names the cloud: `cloud group r<n> (<provider>)`, or `the first cloud (<provider>)`.

| Question | When | How the step ends when the answer is not yes |
|---|---|---|
| Does the cloud accept the Sovereign's key? | *credential-revoke* asks each further cloud before it touches a key; *release-call* asks every cloud right before it calls the parent | "refuses the Sovereign's own key": `ownerKeyRequest` names that provider, and the key goes the way described above. "does not say whether it accepts": the step is repeated. "holds another key than the one the plan of ownership-pivot passed with": `pivotOwed` is set and the next run plans with it |
| Is what the creation opened for the parent closed? | *access-revoke* removes the parent's address ranges (`provisioner_cidrs` without those of `admin_cidrs`) from port 6443 on every cloud and reads each back; *session-key-renew* and *custody-proof* read them again | "is still open for the parent" names each rule that is left: look at that rule in the cloud, for something writes it again. "whether the parent's access is closed is not known": the cloud did not answer, and the step is repeated |

A cloud read as closed gets `pivot.cloud.r<n>.accessClosed: "true"` in the status ConfigMap (the first one `pivot.accessClosed`), and the variables kept at `secret/catalyst/tofu/sovereign-base-r<n>-inputs` list no range of the parent from then on, so a later plan does not open the port again. The evidence of *access-revoke* and *custody-proof* names each cloud with "is read as closed", or "had nothing open" when the creation opened nothing. A Sovereign on one cloud is asked nothing new: its unit `provisioner-access` closes the access through Git.

**What a question about a key needs.** A cloud whose API address belongs to one installation is asked with that address, the region and the TLS setting beside the key. The steps read them where the Sovereign already holds them: *ownership-pivot* and *parent-release* in `tofu.auto.tfvars.json` of the custody bundle (a further cloud's in the folder of its group), *rotate-credential* in the ConfigMap `catalyst-infra/sovereign-base-inputs`. They are no part of the key, and no step stores them with it.

**The variables handed over may hold no cloud key.** The file `tofu.auto.tfvars.json` of the custody bundle may hold the cloud key or none, and *ownership-pivot* gives the same result with both. It puts the Sovereign's own key into each variable that carries a cloud key, by the name of the variable (`<provider>_<field>` or `<field>`, with the credential fields of the pack's `profile.yaml`). It never looks for the key by its value. The first key of the first cloud is the one in the Secret `flux-system/cloud-credentials`. The first key of a further cloud is taken from its variables when they hold one, and otherwise from the same Secret in the first region of that cloud, so the API of that region must answer. A key is whole only when it has every field that the pack's `profile.yaml` requires. When the variables of any run hold one part of a key and not the other, the cutover stops before its first sub-step, and the message names the file and the missing part: hand over again from the parent, with the whole key in that file or with none. A file that holds only a project or a region holds no key. When a unit ran in another project than the installation's own, it gets the own one, and the evidence of the step names the unit and the variable. A module that takes a key pair for its object storage gets the one of `flux-system/object-storage` when the file holds none. When the step says that no place holds a whole cloud key, no one of the three places the message names holds the whole key, and the message ends with the parts that are missing. When it says that the variables hold a bootstrap credential in another variable, a value of the first key stands in a variable that is not named for it, and the step plans nothing.

The step compares each state in the bucket with the one it was handed. Where the bucket holds the same lineage and serial with other resources, the step stops and pushes nothing over it. No normal run makes such a state. Keep the object, find out who wrote it, and compare it with the file of the custody bundle before anything is removed. The bundle is there as long as the cutover is not complete.

**The archive on its way.** The parent sends the archive at the hand-over and again, with growing pauses, until the Sovereign confirms it, also after a restart of the parent. `archiveDelivery` in the parent's answer for the deployment says how it stands: `waiting` holds the Sovereign's last answer, `confirmedAt` the end. `releasedFromParent: true` ends it as well: the Sovereign refuses its parent for good (from *access-revoke* on) and needs no archive any more. A send that is not confirmed replaces no release token, so the one the Sovereign holds stays valid for its *release-call*. Nobody starts the sending by hand. After the cutover the CronJob `cloud-key-replacement` removes the used bundle and writes `custodyBundleDeletedAt` in place of `custodyBundleDeletionOwed`.

**An older parent.** A new Sovereign still sends `cloudCredentialRevoked: true` in the body of the release call, because an older parent refuses the call without it, and adds `credential=adopted` to the address. An older parent ignores the address part and logs the release with that field, which is not true: the key was kept. A parent that knows it writes `credentialAdopted: true` on the record. An older parent also reports no comparison, so the key counts as shared.

**The mark of the key.** `cloudCredentialShared` of the create request says whether something else uses the cloud key. Absent means `true`. Only `false`, together with the fingerprint of the same key, lets a later run end the key, so say `false` only for a key made for this one Sovereign. Every request that creates a test installation says `true`. The parent turns `false` into `true` when it uses the key itself or when another deployment has it. `cloudKey.shared` in the status ConfigMap shows the mark. A key once found shared stays on the list `secret/catalyst/cloud/<provider>/sovereign-shared`; nothing removes an entry. A deleted record whose key the parent could not read counts as a possible user of every key of that cloud: from then on this parent turns each `false` for that cloud into `true`, for good, and no command removes such an entry. That is the safe side; its price is that new Sovereigns of this parent on that cloud keep their first key.

**A create that answers 409 `cloud-key-in-use`.** The key was promised to another Sovereign alone, or that Sovereign's record was deleted without a wipe. Use another key. A wipe that ended well frees the key; deleting the record does not, because the Sovereign may still run, and the parent's own clean-up of a record does not either. The key of a released Sovereign is free once its decommission is reported to the parent (section 2.17): `scripts/sovereign-lifecycle.sh wipe` does it, or `scripts/sovereign-lifecycle.sh decommissioned <deployment id> <fqdn>` by hand.

**Mode minted.** Before parent-release revokes the bootstrap key, credential-revoke takes four steps:

1. It probes the own key.
2. It records the bootstrap key at `secret/catalyst/cloud/<provider>/bootstrap`.
3. It writes the own key into `flux-system/cloud-credentials` in every region, from which the disk drivers and cloud controllers read it.
4. It waits until every reader of the pack (`infra/providers/<pack>/workspaces/bring-up-readers.yaml`) runs on the own key. A pack whose drivers use the role of their machine lists `readers: []`; the step then waits for the Secret of each region alone.

The wait is bounded by `stepTimeouts.parentReleasePropagateSeconds` of the cutover chart. At the bound the step fails as transient. The failure names every reader still on the old key, and the bootstrap key stays valid.

**Take a cutover back.** Until step parent-release begins, an owner can take the cutover back: "Take the cutover back" on the card, or `POST /api/v1/sovereign/cutover/way-back`. A step that runs ends first. Then the Git sources and the node registries of every region follow the parent again, and the step records are empty. The way back does not undo step *ownership-pivot*: the states in the Sovereign's own bucket, the values in its secret store and the Workspaces in its Git stay, and those Workspaces go on managing the cloud objects. After a way back from that step or a later one the parent and the Sovereign therefore both hold a state of the same objects: change them from one of the two only. Do not delete such a Workspace, also not from Git: it has every management policy, so its deletion destroys its cloud objects. What a wipe from the parent does after such a way back has not been walked. The cutover stays off until an owner starts it again. While it is off, a single step cannot be repeated either. After a restart of catalyst-api the way back first waits for the step Job that still runs; if that Job has begun the release, the cutover goes on instead. A way back that fails shows its reason as failed step `way-back`: ask again to try it again, or start the cutover to withdraw it and go forward. It fails, before it changes Git, on a Sovereign whose sources were flipped by a release without this function, because there is no record of the earlier values.

**Two regions.** The cutover starts only when both regions run the same release candidate with the same digest and the second region is settled. Otherwise it stops with failed step `second-region` or `secondary-kubeconfigs` and the reason.

**The node DaemonSet of the first cloud's disk driver.** `csi-evs-node` in namespace `huawei-evs-csi` updates OnDelete. Its chart states that a replaced node Pod drops the stage mount of every volume attached to its node (`platform/huawei-evs-csi/chart/templates/node-daemonset.yaml`, the comment on `updateStrategy`). A step that moves the drivers to another key (credential-revoke in mode minted, rotate-credential) therefore never deletes those Pods; it names the nodes whose Pod still runs on the old key.

`sovereign-ops roll-storage-nodes` replaces them, one node at a time, in every region that `SOVEREIGN_REGIONS_JSON` lists on the own region's cloud; a region of another cloud runs on another key and is left out, and the evidence says so. It runs in a Pod under the ServiceAccount `sovereign-ops` of the cutover chart, with the peer regions' kubeconfigs mounted at `/secondary-kubeconfigs`; a listed region without its kubeconfig, or a kubeconfig of a region that is not listed, ends the run with 1 before anything is written. In a peer region it acts with that kubeconfig's account, whose rights are wider than those of `sovereign-ops`. For each node it takes the lock kured takes before a reboot, sets the annotation `catalyst.openova.io/storage-roll` and the cordon in one write, and evicts, through the eviction API, the Pods that hold a volume of the driver, each one once and only when the API would allow every one of them. All other Pods stay on the node. Then it waits until no volume of the driver is attached and until the driver's node roll (`csi-evs-node-roll`, README "Upgrading the node plugin") has replaced the Pod, reads back that the new Pod is Ready and started on the new key, and uncordons. A pack whose driver takes a changed key by itself has no DaemonSet to roll: the command says so and changes nothing. No step of the cutover starts the command yet.

| Exit code | Meaning | What follows |
|---|---|---|
| 0 | Every node of every region on this cloud runs on the new key | Nothing |
| 75 | Come back: the node the run was on is left, the lock is held by another, a node is not Ready, a node is cordoned by somebody else or a Kubernetes upgrade runs (then no node is taken at all), an API did not answer, or the new key has not reached the driver's Secret or its DaemonSet yet | Run it again; the Pod must be able to land on another node |
| 1 | A node cannot be freed of the driver's volumes, a listed region has no kubeconfig, or a condition needs a look | The error says which. A line `held: region <r> node <n>: <reason>` in the evidence names the node and the Pod or volume that holds it |

A node is cordoned for at most 14 minutes (10 to free it of the volumes, 4 for the Pod's replacement), and the run uncordons it before it ends, also when it is stopped. While the API refuses that, the run tries again for two and a half minutes, 20 seconds when it was stopped; then the error says that the node is LEFT CORDONED. After that, and after a crash, the next run first uncordons each node that carries the annotation, at the latest when the dead run's lock has ended (5 minutes). It never uncordons a node that was cordoned without the annotation. A database move of Continuum waits while the command empties a node, and between two nodes.

The usual reasons of `held` are a database with one instance whose PodDisruptionBudget forbids the eviction, and a Pod that can run on no other node: with one control-plane node that is every Pod bound to the control plane that has a volume of the driver. No Pod was evicted in either case. Remove the cause (give the database a second instance, agree with the owner of the Application on a time and move it, or add a node the Pod can run on), then run the command again. The way by hand stays for a node the command cannot do. For the named node:

1. `kubectl cordon <node>`, then `kubectl drain <node> --ignore-daemonsets --delete-emptydir-data`.
2. Wait for the Event `NodePodReplaced` of the node roll on DaemonSet `csi-evs-node`.
3. `kubectl uncordon <node>`.

Then run the hand-over again: the step goes on from where it stopped and sets `release.bringUpPropagatedAt` in the cutover's status ConfigMap. Delete the old key at the cloud only when the console says so (the notice below).

**The notice of the cloud key (ADR-0060).** The Sovereign goes on with the key it was created with and replaces it by itself after the cutover. Where it cannot, the console asks the owner at a convenient time: on the cutover card, in the notification list and under Settings, Cloud credentials (`/settings#cloud-credentials`). Nothing waits for the answer, and the owner can put the notice aside for seven days. Under Settings it holds:

- what is asked and why, for the `reason` in `cloudKey.notice` of the ConfigMap `catalyst/self-sovereign-cutover-status`, with what the cloud said (`detail`);
- the link to the access key page of the cloud, the numbered steps and the form for the new key, where a new key settles it;
- "You can delete the old key now", with the last four characters of its id, only after every reader runs on the new key (`cloudKey.replacedAt`) and never for a key that is marked as shared, at the moment the page is read. It comes only where the cloud did not let the Sovereign end the key. Delete nothing at the cloud before this line is there;
- "Nothing else uses the old key: end it for me", for the reason `use-unreadable`: the cloud does not tell when the old key was last used, so the Sovereign asks. After the click it goes on by itself: it switches the key off once its other checks are met and deletes it after at least seven days. Nobody goes to the cloud for it;
- for the reason `cloud-not-measured` only the sentence that the old key stays valid for now and that nothing is asked (section 2.37, "A cloud that was not measured");
- "Check now", which starts one run of the CronJob `catalyst/cloud-key-replacement`. It also runs by itself every ten minutes.

*The question.* The create form and the form for a new key ask "Is this key used by anything else?". Only "No" lets the Sovereign replace that key by itself and end it. With "Yes" or "I do not know" it never ends the key. If a key turns out to be used elsewhere, the owner says so under Settings; for that key this cannot be taken back.

*The state `disabled`.* The old key is switched off and is deleted after at least seven days. The page shows both dates. If something stops working in that time, press "Something still uses the old key: switch it on again". A key that the owner enters meanwhile is stored and waits until the old key is deleted.

*The routes*, for the owner of the Sovereign alone: `GET` and `PUT /api/v1/sovereign/cloud-key`, `POST /api/v1/sovereign/cloud-key/check`, and `POST /api/v1/sovereign/cloud-key/shared` with `{"key":"current"}` or `{"key":"old"}`, and `POST /api/v1/sovereign/cloud-key/unused` with `{"key":"old","fingerprint":"<the notice's fingerprint>"}`, which is open only while the notice asks and only for the key that is the old one now. A mark as shared wins over it, before and after. No answer holds a key value. `PUT` takes a key only when it is not in use, not being replaced and was never replaced. A key that was entered once as shared stays so, whatever a later answer says; the answer then holds `staysShared`. On a Sovereign without the CronJob it answers `replacement-not-installed` and stores nothing. The address `PUT /api/v1/sovereign/cutover/own-cloud-key` stays for one release; a key that comes there without an answer counts as shared.

*Copies older than the replacement.* `cloudKey.replacedAt` says when the Sovereign moved to its new key. An export of its variables made before that time holds a key that is being ended: make a new export (§2.17, `sovereign-ops decommission` needs it). An etcd snapshot or an OpenBao snapshot older than that time brings the ended key back: after such a restore, enter a new key under Settings.

*No key works.* The reason `no-key-accepted` says that the cloud accepts neither the key in use nor the new one. Everything that needs the cloud stands until another key is entered; the Sovereign then moves every reader to it by itself.

*A cutover that asked for a key before the upgrade* shows the same form on its card and goes on by itself once the key is stored.

**The etcd snapshots.** Where the object storage signs with the cloud key, each control-plane node uploads its etcd snapshots with the key pair in `/etc/rancher/k3s/config.yaml.d/etcd-s3.yaml`, which first boot wrote. The Plan `etcd-snapshot-key` of `bp-system-upgrade-controller` rewrites that file on one control-plane node after the other when another version of the pair is published in the ConfigMap `catalyst-infra/etcd-snapshot-key`; nothing restarts, and an upload proves each node (`platform/system-upgrade-controller/README.md`). A node whose file still holds a deleted key keeps its snapshots on its own disk and none reaches the bucket. credential-revoke in mode minted and rotate-credential name the nodes in their evidence and in the key `etcdSnapshots.warning` of the cutover's status ConfigMap. In mode supplied rotate-credential goes on, and the message about the old key says the same. In mode minted they do not revoke the old key while a node is named.

Look at the Plan first: `kubectl -n kube-system get plans.upgrade.cattle.io etcd-snapshot-key` and the log of its newest Job, which names the node and the reason. A Node annotated `changing` has a file that no upload has proved. The Job is repeated by itself for six hours, so most reasons need only their cause removed; after that the Plan stands until another version is published or until it is changed: `kubectl -n kube-system annotate plans.upgrade.cattle.io etcd-snapshot-key catalyst.openova.io/look-again="$(date +%s)" --overwrite`. Where the Plan does not exist, or cannot run, restore the upload by hand, on one control-plane node after the other:

1. Put the key pair of `secret/catalyst/cloud/<provider>/sovereign` into `etcd-s3-access-key` and `etcd-s3-secret-key` of the file.
2. Restart k3s on the node.
3. Prove the upload: take a snapshot by hand on the node with `k3s etcd-snapshot save`, and see it arrive in the bucket, in the folder that `etcd-s3-folder` of the file names. If it does not arrive, correct the file and start again at step 2. Do not go on to step 4: the annotation clears the warning, and in mode minted it lets the old key be revoked.
4. Only then record the node with the `kubectl annotate node` command that the warning prints. The annotation `catalyst.openova.io/etcd-snapshot-key` holds a fingerprint of the key pair, never the key.

The next run that finds every node recorded clears the warning.

**Where the etcd snapshots lie.** A control-plane server uploads its snapshots to its own folder `etcd/<region>/<node>/` of the bucket and keeps its newest five there ([ADR-0071](adr/0071-each-server-keeps-its-etcd-snapshots-in-its-own-folder.md)). First boot writes that folder, so an upgrade does not change it on a server that already stands. A server whose file names `etcd/<region>` shares that folder with the others, and together they keep five. To give the servers of a standing region their own folders, on one control-plane node after the other:

1. In `/etc/rancher/k3s/config.yaml.d/etcd-s3.yaml` change `etcd-s3-folder: "etcd/<region>"` to `etcd-s3-folder: "etcd/<region>/<node>"`, with the node's name as `kubectl get nodes` prints it. The file stays readable by root only (mode `0600`).
2. Restart k3s on the node and wait until the node is Ready.
3. Take a snapshot with `k3s etcd-snapshot save` and see it arrive under `etcd/<region>/<node>/`. Only then go on to the next node.

This removes no snapshot: the first scheduled one in the new folder is the only one its count sees. The restore drill FND-G16 reads both places.

*What is removed by itself.* The timer `etcd-snapshot-key.timer` of the first Ready control-plane server of a region, by name, removes twice a day the folder of a server that `kubectl get nodes` no longer lists, and the snapshots directly under `etcd/<region>/`, once the newest of them is 30 days old ([ADR-0071](adr/0071-each-server-keeps-its-etcd-snapshots-in-its-own-folder.md), "Amended 2027-01-01"). Everything stays when the newest snapshot of the region's own servers is older than 24 hours or cannot be read whole. The annotation `catalyst.openova.io/etcd-snapshot-cleanup` of that server says when it looked, what it removed, and what stays and why:

`kubectl get nodes -l node-role.kubernetes.io/control-plane -o jsonpath='{range .items[*]}{.metadata.name}{"  "}{.metadata.annotations.catalyst\.openova\.io/etcd-snapshot-cleanup}{"\n"}{end}'`

The line with the latest time counts. When the status begins with an error, `journalctl -u etcd-snapshot-key.service` on that server holds the same text. A server has the timer from its first boot when its machine image carries the program, and otherwise from the first change of the bucket's key by the system-upgrade-controller. In a region where no line is printed for any server, nothing is removed by itself. The steps below are for such a region, for a folder that the status says stays, and for room that is needed earlier. They cost only room, so keep them when in doubt.

*For a restore*, the snapshots of a lost server are read from that server's own folder: a replacement with another name looks into its own, empty one, so give `k3s etcd-snapshot ls` and `k3s server --cluster-reset --cluster-reset-restore-path=<snapshot>` the option `--etcd-s3-folder=etcd/<region>/<lost node>`, with `<snapshot>` the bare name from the listing.

*When they may be deleted.* The sovereign-admin decides, and only when all three hold:

- Nobody wants a restore from them any more.
- The region was not rebuilt from empty after they were taken. `kubectl get namespace kube-system -o jsonpath='{.metadata.creationTimestamp}{"\n"}'` prints when the region's present state began. It must be earlier than the `Created` time of every snapshot to be deleted. If it is later, they are the only copy of the state before the rebuild, and no number of newer snapshots replaces them: keep them until that state is restored, or until the sovereign-admin has decided in writing to give it up.
- The last run of FND-G16 passed for this region, and the `snapshot` in its evidence lies in the folder of a server that `kubectl get nodes` shows.

*The snapshots of a server that is gone.* Run every command on a control-plane server of the same region. K3s takes the bucket and its key from the server's own file; the option changes only the folder.

1. List that one folder: `k3s etcd-snapshot ls --etcd-s3-folder=etcd/<region>/<gone node>/`. Keep the slash at the end: without it, `cp-1` also lists `cp-10`. The lines whose location begins with `s3://` are the bucket's, and each must lie in `etcd/<region>/<gone node>/`. A line with `file://` is a copy on the disk of the server you are on: leave it out. If the newest `s3://` line is less than 24 hours old, a server still uploads there: stop.
2. Run `kubectl get nodes` and compare the whole name. If `<gone node>` is in the list, also as `NotReady`, stop: the snapshots of a node are never deleted by hand.
3. Delete by name, with the names of the `s3://` lines of step 1: `k3s etcd-snapshot delete --etcd-s3-folder=etcd/<region>/<gone node>/ <snapshot> <snapshot>`. The option stands before the names. K3s deletes each named snapshot and its note under `.metadata/`, and nothing else in the bucket.
4. Run the command of step 1 again. No `s3://` line is left. If one is, read the log of k3s on the server, remove the cause and repeat step 3.

*The snapshots directly under `etcd/<region>/`.*

1. On every control-plane server of the region, run `grep etcd-s3-folder /etc/rancher/k3s/config.yaml.d/etcd-s3.yaml`. If one still names `etcd/<region>` without a node, stop: that server uploads there.
2. For every server that `kubectl get nodes` shows as a control-plane node, run `k3s etcd-snapshot ls --etcd-s3-folder=etcd/<region>/<node>/`. The newest `s3://` line of each must be less than 24 hours old. If one is older, or a server has none, stop: its uploads do not arrive, and the files you are about to delete may be its only copy.
3. List only those that lie directly in the folder: `k3s etcd-snapshot ls --etcd-s3-folder=etcd/<region>/ | grep -E ' s3://[^/]+/etcd/<region>/[^/ ]+ '`. Without the `grep` the list also holds the snapshots of every server's own folder.
4. Delete by name, with the names of step 3 only: `k3s etcd-snapshot delete --etcd-s3-folder=etcd/<region>/ <snapshot> <snapshot>`. A copy of the same name on the disk of the server you are on goes too.
5. Run the command of step 3 again: it prints nothing. Then run the commands of step 2 again: they print the same snapshots as before.

Never delete `etcd/<region>/` or a part of a name as a prefix with a tool of the object store: that folder holds the backups of every live server.

**A refused own key (mode minted).** credential-revoke stops before it writes anything when the cloud rejects the own key. When a reader with a report (the cloud controller's `kube-system/cloud-controller-status`) answers the own key with one of its refusals after the roll, the step does four things:

1. It records `release.bringUpRefused`.
2. It writes the bootstrap key back in every region.
3. It waits until the drivers run on it.
4. It ends with the cloud's answer.

A later run with the same own key stops at once. Replace the own key at `secret/catalyst/cloud/<provider>/sovereign` with one the drivers accept (as the cluster's administrator, by the sign-in of 2.17, decommission step 1), and run again. rotate-credential does the same with its old key: it records the refusal at `secret/catalyst/cloud/<provider>/sovereign-refused`. In mode supplied it refuses that key at `-next`. In mode minted it mints nothing until a person deletes the record.

### 2.29 Moving OpenBao's listener to TLS (SEC-330)

OpenBao listens with TLS on 8202 (`listener-tls.hcl` in the seal-config ConfigMap); the certificate is `openbao/openbao-listener-tls`, issued by ClusterIssuer `openbao-listener-ca`. The leaf names the Service, the per-pod names under `openbao-internal` (the HA api address `https://$(HOSTNAME).openbao-internal:8202`) and `127.0.0.1`. A client finds the CA in its own namespace in one of two places:

- a store client of the libraries (SecretStore, VaultDynamicSecret) trusts `ca.crt` of the ConfigMap `openbao-listener-trust` the library renders in that namespace, a reflector mirror of `openbao/openbao-listener-ca` (the source allows mirrors in any namespace, so the namespace needs no entry in `listenerTLS.reflectTo`). No client namespace holds a certificate of the listener CA: the admission policy `openbao-listener-issuer-scope` of bp-openbao refuses a Certificate or CertificateRequest of ClusterIssuer `openbao-listener-ca` outside namespace `openbao`;
- every other client (the kit's raw manifests, the OpenTofu provider through `VAULT_CACERT`/`BAO_CACERT`, and the Go clients through `--openbao-addr` and `--openbao-ca-file`, default `/etc/openbao-listener-ca/ca.crt`) mounts the ConfigMap `openbao-listener-ca`, key `ca.crt`. The CronJob `openbao-listener-ca` of bp-openbao (`sovereign-ops listener-ca`) writes it from `ca.crt` of `openbao/openbao-listener-tls`, and the reflector copies it to the namespaces listed in `listenerTLS.reflectTo`. With peer regions (`peerTrust`), the same Job writes `openbao-listener-peer-ca` from each peer's issuer at `https://bao-<peer>.<pki.domain>/v1/pki/issuer/openbao-listener/pem`, fetched with the system roots.

The chart issues this certificate itself, in this order (`templates/listener-tls.yaml`): the self-signed Issuer `openbao-listener-selfsigned` in namespace `cert-manager` signs the CA Certificate `openbao-listener-ca` there, the ClusterIssuer `openbao-listener-ca` signs from that CA, and it signs the leaf `openbao/openbao-listener-tls`. So the store needs only cert-manager before it, its CRDs and its controller, which slot 08 takes from `bp-cert-manager` through `dependsOn`; no issuer of `bp-cert-manager-issuers` takes part. The leaf is needed in every stage, the kit's default `both-clients-plain` included, because 8202 always serves TLS: the server pods, the Deployments `openbao-config` and `openbao-sso-configure`, the PKI bootstrap Job and the CronJob `openbao-listener-ca` mount it, not optional, and wait in ContainerCreating until cert-manager has issued it. A cluster without cert-manager refuses the release (no kind `Certificate` in `cert-manager.io/v1`).

One kit variable, `OPENBAO_LISTENER_STAGE`, chooses what the server serves and what the clients dial:

| Value | Server listens | Clients dial |
|---|---|---|
| `both-clients-plain` (the kit's default) | 8202 and plain 8200 | `http://<service>:8200` |
| `both-clients-tls` | 8202 and plain 8200 | `https://<service>:8202` |
| `tls` (a chart's default when its value is unset) | 8202 only | `https://<service>:8202` |

Any other value fails the render. The StatefulSet rolls `OnDelete`: a new listener stanza takes effect only after its pod is deleted. The chart's function test (`helm test bp-openbao`) checks that every server pod serves what the stage's clients dial and names each pod not yet deleted since the stage moved.

No client holds an address of its own. A chart derives it from the stage in its `listenerAddress` helper. The raw manifests of `clusters/_template/infrastructure` have no template, so bp-openbao derives the address for them (`templates/client-vars.yaml`) and writes it to the ConfigMap `flux-system/openbao-client-vars` as `OPENBAO_CLIENT_ADDRESS`. No value of that ConfigMap may be empty at any stage: Flux applies an empty variable as null, and the API server then refuses the whole Kustomization. The Kustomizations `infrastructure-providers` and `infrastructure-config` substitute from it. They read it as not optional: until bp-openbao has written it, they wait and apply nothing. The two stores name the CA through `caProvider`, the credential rotation through `--openbao-ca-file`. The engine pod of provider-opentofu carries `VAULT_ADDR`, `VAULT_CACERT` and `BAO_CACERT`, which the vault provider of the day-2 modules and the key provider of the state read; the modules name no address. The two CA variables name the mounted file `/etc/openbao-listener-ca/ca.crt` at every stage.

The kit installs the chart versions it pins, and those pins are release-owned. A chart published before this listener (bp-openbao up to 1.2.126) needs a plain value in the kit, and the register in `tools/guards/cmd/openbao-plain-address/register.go` holds each such value (slot, value, pinned version, reason, end). The register is empty: the pins moved past that chart. The guard fails an entry whose slot pins a version past the entry's, an entry that matches nothing, and a default stage past `both-clients-plain` while an entry lives. The release moves the walk in this order; steps 1 and 2 are done, steps 3 to 6 are open:

1. done: publish the charts;
2. done: the pins move, bp-openbao first or with the others, because a store of a chart of the tree trusts `openbao-listener-ca` through `caProvider`, which only bp-openbao of the tree publishes; the register empties here, and the raw manifests it named follow the stage. bp-openbao 1.2.128 does not write `openbao-client-vars` yet: the first release cut after this change publishes the chart that does, together with its pin and these manifests. A kit taken from the tree before that cut leaves the two infrastructure Kustomizations waiting for the ConfigMap;
3. default to the second stage (`both-clients-tls`);
4. every client verified (the function test, and the guard's `-render` of the kit at that stage);
5. default to `tls`;
6. the plain values and the plain port leave the kit: the roll stages, their branches in the listener helpers, and the 8200 listener.

A Sovereign installed before SEC-330 walks:

1. Keep `OPENBAO_LISTENER_STAGE` unset or `both-clients-plain`; wait until the kit's releases are Ready. The releases that carry the stage dial 8200. The CSI provider of bp-openbao and the Plan `etcd-snapshot-key` dial 8202 at every stage, so on a Sovereign whose server still serves 8200 alone (the server rolls `OnDelete`), delete the server Pods first and let them come back with both listeners before any client rolls.
2. Delete the server pods one at a time: `kubectl -n openbao delete pod openbao-0`; wait for Ready before the next. Run the function test.
3. Set `both-clients-tls`; wait until the releases are Ready and the client Jobs and pods have rolled. Run the function test.
4. Set `tls`, wait for Ready, then delete the server pods again as in step 2 and run the function test.

Do not leave `both-clients-plain` while a client remains that cannot load the CA: before step 3 check that `openbao-listener-ca` exists in every namespace of `listenerTLS.reflectTo` (`kubectl get configmap -A --field-selector metadata.name=openbao-listener-ca`). The guard `openbao-plain-address` holds the charts, the Go clients and the render of the kit at zero plain addresses outside the register and zero skip-verify settings. The in-pod CLI keeps the subchart's `BAO_ADDR=https://127.0.0.1:8200` and `BAO_CACERT=/openbao/userconfig/openbao-listener-tls/ca.crt`: in stage `tls` a loopback TLS listener serves that address, so `bao <command>` works as given; in the two roll stages 8200 is the plain listener and a shell in the pod passes `-address=https://127.0.0.1:8202`.

With one replica each pod delete is an outage of the store. Its length was not measured; the configured bounds are a 5 s preStop sleep inside a 10 s termination grace, then the pod's start, auto-unseal, and readiness (first probe after 5 s, every 5 s). Do the deletes in the maintenance window.

### 2.30 A database does not archive

Alerts `DatabaseArchiveFailing` and `DatabaseArchiveWaiting`, for the databases of the platform and of every Organization. The database still answers, but it cannot be restored to a point after its last archived segment, and PostgreSQL keeps every segment until the volume is full. Act before that.

The alert `DatabaseWithoutBackup` says that no base backup was completed for two days, or never one. `kubectl -n <namespace> get backups` shows a failed one with its reason: go on with step 1. No backup at all and no `spec.backup` in the Cluster: the database has no order for one, §2.53 step 1.

1. Read the reason in the log of the primary (the condition `ContinuousArchiving` of the Cluster gives only an exit status):
   ```
   kubectl -n <namespace> get cluster <cluster> -o jsonpath='{.status.currentPrimary}{"\n"}{.spec.backup.barmanObjectStore}{"\n"}'
   kubectl -n <namespace> logs <primary> -c postgres --since=15m | grep -i "archive" | tail -20
   ```
   A release that carries the setting for the archive brings it to a database that never archived by itself: the followers restart, then the primary restarts where it is (it is away once, some minutes), and the kept segments go to the archive. Act only where the alert stays after the upgrade.
2. Access refused, unknown host, missing Secret or missing key in it: repair the object store's Secret, its reflection into the namespace, or the network path. Never change the archive name for this.
   - The log says `cache miss`: the login came after the instance had started. The instance reads it again at any change of its Cluster, so after the repair touch the Cluster with an annotation that means nothing to the operator. Nothing restarts, and PostgreSQL tries the segment again by itself:
     ```
     kubectl -n <namespace> annotate cluster <cluster> catalyst.openova.io/archive-login-read=$(date -u +%FT%TZ) --overwrite
     ```
     Never use `kubectl.kubernetes.io/restartedAt` for this: it restarts every instance.
   - Archiving works again, and `kubectl -n <namespace> get backups` still shows a backup in the phase `walArchivingFailing`: the operator holds it for running and starts no other one while the instance runs. Delete that one object, `kubectl -n <namespace> delete backup <backup>`. The schedule makes the next one within some minutes where a scheduled time has passed meanwhile, and otherwise at the next scheduled time. After a restart of the instance the operator ends that backup itself.
   - After an upgrade one instance that is not the primary never gets ready, and its log repeats `while ensuring all WAL files are archived`: it was the primary until a switchover and still runs with the old setting. Wait until `ContinuousArchiving` is `True`, then delete that one Pod, `kubectl -n <namespace> delete pod <pod>`: it comes back with the new setting and follows. The primary is not touched.
   - The database does not start at all, and `kubectl -n <namespace> describe pod <pod>` shows `FailedMount` with the name of the login Secret: the Secret or the key it names is missing. The instance waits for it on purpose and starts by itself when it comes.
3. `Expected empty archive`: the Cluster was made again under the name of an earlier archive, without a render of its release (a rollback, or drift correction). Give this life its own archive, a name later than the present one, then force the release:
   ```
   A=<cluster>-$(date -u +%Y%m%dt%H%M%Sz)
   kubectl -n <namespace> patch cluster <cluster> --type merge -p "{\"spec\":{\"backup\":{\"barmanObjectStore\":{\"serverName\":\"$A\"}}}}"
   T=$(date -u +%s); kubectl -n flux-system annotate helmrelease <release> reconcile.fluxcd.io/forceAt=$T reconcile.fluxcd.io/requestedAt=$T --overwrite
   ```
   The render keeps the name it finds, enters it in the record and makes the ScheduledBackup of the new archive, whose first base backup starts at once. The admission rule `database-archive-name` refuses the patch while the database archives.
4. Never switch the operator's check for an empty archive off: two databases would mix in one archive and neither could be restored.
5. The proof: `ContinuousArchiving` is `True`, the alert ends, and `kubectl -n <namespace> get backups` shows a completed backup of the new life.

**To restore from an earlier life**, take the name of its archive from the record: `kubectl -n <namespace> get configmap <cluster>-archives -o yaml` (one key per archive, its value is the `destinationPath`; the record stays when the Cluster and its release are gone). Without the namespace, the names are the folders below `database/<region>/<namespace>/` in the bucket. The name goes into `externalClusters[].barmanObjectStore.serverName` of the restored Cluster. The retention of 30 days works only on the archive of the life that runs: the archives of earlier lives stay until a person removes them.

**The backup of a product's database** ([ADR-0053](adr/0053-the-backup-key-of-a-products-database-reaches-the-database-operator-alone.md)) lies in a bucket of its own with the same layout. Its login is the Secret `<release>-backup-store` in the Organization's namespace, with the bucket and the endpoint beside it. To restore, make an empty Cluster in the same namespace whose `externalClusters[].barmanObjectStore` names that Secret (`s3-access-key`, `s3-secret-key`, `s3-region`), the destination and the archive from the record above, and read a known row there. A release that waits with `could not find Secret` for that name waits for the bucket: look at `kubectl -n <namespace> describe externalsecret <release>-backup-store`. A backup made before a database had such an order stays in the bucket it was written to, and is restored from there with the login of that bucket. Once the order is removed that login has ended, and the archive stays: §2.38 says how to restore from it.

**To prove the removal of old backups on an object store**, use a database made for the test, with `backup.retentionPolicy: 1d` in its release. The removal runs after each base backup. List the folder `database/<region>/<namespace>/<archive>/base/` in the bucket once there are two backups; more than a day after the second one take a third (`kubectl cnpg backup <cluster> -n <namespace>`, or wait for the schedule) and list it again. Proven is: the folder of the first backup is gone, the second is still there (the time to restore to may lie between it and the third), the Cluster carries no event `RetentionPolicyFailed`, and a Cluster restored from the second backup answers. An object store that refuses the delete request leaves the first folder and that event.

### 2.31 The hours before the parent lets go (`releaseAfterHours`)

A create request may ask that the Sovereign stands complete for some hours before its parent's access ends (`docs/adr/0061-a-sovereign-may-stand-complete-before-its-parent-lets-go.md`). The field is `releaseAfterHours` of `POST /api/v1/deployments`: a whole number from 0 to 24. Absent or 0, the cutover runs without a pause. Anything else is answered 422 and nothing is created. After the create nobody changes the number.

**The release and the parent must know the field.** A release from before it refuses the key `PARENT_RELEASE_AFTER_HOURS` of its variables document only on the running installation, in the registry steps of the cutover. The create therefore reads the kit of the release and answers 400 `release-knows-no-hold` where the kit does not take the hours. An installation that stands with the key and an older release: remove the key from its variables document, and the cutover goes on without a hold. A parent from before the field may ignore it without a word: **whoever relies on the hold reads `releaseHold` back** from `GET /api/v1/sovereign/cutover/status` once *ownership-pivot* has succeeded. Without it there is no hold, and the parent lets go at once.

**What happens.** The cutover starts by itself. When *ownership-pivot* has succeeded, the engine writes three keys once into the status ConfigMap `catalyst/self-sovereign-cutover-status` and ends its run: `releaseHold.startedAt` (the end of ownership-pivot), `releaseHold.until` and `releaseHold.requestedHours`. *parent-release* starts at `releaseHold.until`, at the reconciler's next look (every few minutes), also when `CATALYST_FIRE_CUTOVER_ON_HANDOVER=false`.

**What an operator sees during the hold.**

| Where | What it shows |
|---|---|
| Console, Sovereignty | "This Sovereign stands complete" and the date and hour at which its parent lets go, in the viewer's time zone. No Resume button |
| `GET /api/v1/sovereign/cutover/status` | `releaseHold` with the three values; four steps `success`, two not started; no `failedStep`, no `currentStep` |
| `POST /api/v1/sovereign/cutover/start`, the internal route `POST /api/v1/internal/cutover/trigger`, a re-run of a step in the jobs list | Refused with the hour of the end (409 `release-hold`). Nothing is recorded: it is neither a retry nor a way past the hold |
| A Job of *parent-release* made by hand | The step refuses by itself: "the hold before the parent lets go stands until ...", exit code 75. It also refuses where hours were asked for and it can read no hold. Nothing is written and nothing is released |
| Banner "An operation is in progress" | Not shown: no step runs |
| Jobs list | The group of the cutover stays open, *parent-release* and *egress-block-test* pending |
| Node restarts by kured | Still held: *egress-block-test* releases them, as without a hold |
| Parent | The Sovereign as handed over and not yet released: the parent still has its access, its working directory and the removal of the installation |

**When the hold seems not to end.** Compare `releaseHold.until` with the clock (UTC). Past it, the console says that the release is due and has not begun; that lasts a few minutes. Longer means that the engine does not run: read the log of catalyst-api for `CUTOVER-RECONCILE`. Once *parent-release* has begun it is an ordinary step. A failure of it or of the step after it is repeated three times, after 5, 10 and 20 minutes, also where the reconciler is off or dormant. After the third the cutover stays failed until a person presses **Resume cutover** (`POST /api/v1/sovereign/cutover/start`). No hold with a readable start lasts longer than 24 hours from it, whatever the rest of the record says.

**When the engine cannot tell how long to hold,** `parent-release` fails before it does anything, and the parent keeps its access. `lastError` says why:

| `lastError` | Remedy |
|---|---|
| "the hours before the parent lets go are ..." | Correct `PARENT_RELEASE_AFTER_HOURS` in the variables document (0 to 24), then resume |
| "the record of the hold ... cannot be read" | The start is unreadable or lies ahead of the clock. First check the clock of the node that runs catalyst-api. If the clock is right, write one key of the status ConfigMap, `releaseHold.startedAt`: the completion time of the Job of *ownership-pivot* (`.status.completionTime`), or, where that Job is gone, the present time in UTC, in the form `2031-03-04T05:06:07Z`. Never an earlier time: the hours count from this value where `releaseHold.until` is damaged too, so an earlier one ends the hold early and a later one only holds longer, at most 24 hours. Leave `step.ownership-pivot.finishedAt` as it is: it is not read once `releaseHold.startedAt` can be. Then resume |
| "the status of the cutover holds neither their record nor the end of ownership-pivot" | The status ConfigMap was removed or emptied during the run. Find out by whom. The engine goes on by itself, see below |

**When the status ConfigMap was removed or emptied,** during the hold or during a run, the status route shows a cutover that never began. The engine finds the ended Job of *ownership-pivot*, which stays for 24 hours after its end, and goes on at its next look (every few minutes): it writes the log line "the record of the hold before the parent lets go is gone", goes through the steps again, takes over the Jobs that ended well, and records the hold anew. The new end is never earlier than the lost one; it may be later. At the look after that *ownership-pivot* runs once more, because the facts it had written for *parent-release* are gone; the end of the hold does not move. Where the hold was already over when the status was lost, *parent-release* may first fail once with "the status holds no pivot.bootstrapSecretKeys", before it takes anything from the parent; it is repeated after *ownership-pivot* has run. Nobody needs to act on either, but find out who emptied it. One case waits for a person: the Job of *ownership-pivot* is gone too, because somebody deleted it or catalyst-api did not run until 24 hours after its end. Nothing then tells the cutover from one that never began, and no error is shown. The remedy is `POST /api/v1/sovereign/cutover/start`: the steps run again, and the whole hold counts from the new end of *ownership-pivot*.

**Emptying the status on purpose does not stop a cutover** while the ended Job of *ownership-pivot* is there: the engine goes on by itself. No route stops one either. What does is that catalyst-api does not run: suspend its HelmRelease, so that Flux does not start it again, and scale the Deployment to 0. The console's API is then away too, and a Job of a step that has already begun still runs to its end.

**When the status was emptied after *parent-release* had ended,** the engine writes `custodyHolder: self` again from the ended Job, repeats neither that step nor *ownership-pivot*, and goes on with *egress-block-test*. The console names the Sovereign as the holder of its custody as before. The other facts of the two steps (`pivot.*`, `release.*`) do not come back. One of them is needed later: a rotation of the cloud key stops with "the status holds no pivot.bootstrapSecretKeys". It holds names and no secret: a JSON object from each credential field of the provider pack to its key in the Secret `flux-system/cloud-credentials`, as the pack's `main.tf` writes them. Write it back by hand before the rotation.

**When *egress-block-test* was killed while it held the network closed,** the engine opens every region itself, each with its own attempts, and goes on after a restart until each is read back as open. Two keys of the status ConfigMap, which `GET /api/v1/sovereign/cutover/status` returns under `raw`, say how far it is, at the latest one minute after the step's end:

| Key | What it says |
|---|---|
| `egressHoldRegionsLeft` | The regions that are left; `primary` is the engine's own. Empty once all are open. While the step runs it names every region of the proof |
| `egressHoldRegionsLeftWhy` | For each region that is left, what the last attempt failed with, for example `<region>: ... connection refused`. Empty while the step runs and once all are open |

A region that stays there does not let the engine in: put right what the second key names, the engine goes on by itself. `further-regions-not-measured` in place of a region means that the list of the further regions could not be read. It stands in the Secret `cutover-secondary-kubeconfigs`, from which the step has its access to them too, and the reason says what is wrong with it; once it can be read, the regions in it are opened. A list that cannot be read is never taken for an empty one: no new proof begins then, and in the proof a region whose HelmReleases or Kustomizations cannot be read counts as failed.

**When the Pod of the step was ended and the next one cannot start,** for example because no node has room for it, the engine waits three minutes for that Pod, not for the end of the step's time. Then it removes the step's Job, opens the regions, and the step fails; `lastError` names the Pod and why it did not start. Put that right and start the cutover again (`POST /api/v1/sovereign/cutover/start`).

### 2.32 The gate's own mailbox, and part two of a judgment

Part two of a judgment signs in as the owner with a mailed code (`tests/acceptance/sovereign/README.md`, "Part two"). It needs a mailbox that belongs to the gate alone.

1. Create one mailbox for the gate, no person's and no shared one. Give the gate an application password that can only read, where the mail server offers one. The gate opens the folder with `EXAMINE` and never writes.
2. The create request of the installation carries this address as its owner address. The parent accepts a request only when that address is the one of the session that sends it (§2.26), so the flight signs in at the parent with this mailbox too.
3. The file is one JSON object, unknown fields are refused: `{"address":"<address>","imap":"<host>:993","password":"<password>","folder":"<folder>"}`, with `user` when it differs from the address. `folder` is always there and names the folder the sign-in codes are filed in: `INBOX`, or the folder of the mail rule that files them elsewhere. Part two refuses a file without it and says so.
4. Who reads this mailbox can sign in as the owner, so its file is treated like the parent's kubeconfig: base64-encoded, in memory for one judgment, at the path `scripts/ci-runner/push-secrets.txt` names for `ACCEPTANCE_OWNER_MAILBOX`. Without it neither part of `release-gate.yaml` starts.

| Part two says | Meaning | Do |
|---|---|---|
| exit `3`, `chain` = `failed` or `halted` | The chain stopped | Read the step record on the console's cutover page. No record is written. The gate destroys the logins of part one at the end of part two, so part two runs once: the repair is judged on the next installation |
| exit `3`, `chain` = `not-ended` | The wait was too short, or the chain stands | Compare `releaseHold.until` with the clock before part two is started, or give a longer `ACCEPT_CHAIN_WAIT`: part two runs once |
| `NOT JUDGED` at an old login | The API server did not answer the check machine, or did not prove itself. Port 6443 is open only to the listed addresses (`admin_cidrs`, `provisioner_cidrs` of the cloud) | Never read it as refused. Do not add the check machine to that list for it: check NET-G02 asks that this machine gets no answer there |
| FAIL at an old login | The parent's login still works in that region | A finding of the parent release: `release.*` in the cutover status |
| the owner's sign-in fails | No mail that names this console arrived; the step says how many name another | Check the owner address of the installation against the mailbox, then `folder`. Mails of other installations in the same mailbox do no harm |
| the console answered with the code itself | Anybody who knows the owner's address could sign in as the owner | A finding of the installation, at once: its API runs with `CATALYST_PIN_ECHO` on, which no installation with users may have |
| a region's Node `was last heard at ...` | The console still shows that region's last rows and no longer hears it | Look at the region itself, then at the console's connection to it |
| releases that part one recorded `are gone` | They were there before the parent let go | Find what removed them. A release in an Organization's namespace is not counted |
| `NOT JUDGED` at a clause about the parent's access | The installation's own report did not say it: a region or a fact was not read, or the report is older than five minutes. At the parent's requests also: the cutover's record holds no proof of the silence (`parentSilence.<region>`), because no log ran from before the release to ten minutes after it, for example when the Pod of catalyst-api was replaced in that time; or the present log holds less than ten minutes, because catalyst-api was started anew just before; or a call came while the parent's key could not be read. The reason is in the step | Read the block "The parent's access" on the console's Sovereignty card; it names the region and why. Then the log of catalyst-api. Never read it as out, and never write a key of that record by hand |
| `NOT JUDGED`, or FAIL in a run without `--part`: `call(s) came while the parent's key could not be read` | The log of catalyst-api holds a line `hand-over call refused` with the error `parent-key-unavailable` from after the release. The call was refused with 503. Whose it was is not known: anybody can cause that line. No proof of the silence is written while the log holds it, and it is no recorded call of the parent | Repair the file with the parent's public key: the Secret `catalyst-system/catalyst-handover-jwt-public` and its mount in catalyst-api; `reason` in the line says what failed. Do not restart catalyst-api to lose the line: without a proof the fact then stays not known for this release |
| the requests of a region: `runs no API of its own` | The region has no Deployment `catalyst-system/catalyst-api`. The kit runs the API in the first region alone, and it answers for the others | Nothing to do: that region needs no log and no proof, another region's API must have them. When the Deployment is there and does not run, the region is `not-read` instead: repair the API |
| FAIL at a clause about the parent's access | The installation says that its parent can still get in this way | A finding of the parent release: the card names the region and the way. "Hand-over account" means that the first login of `kube-system/handover-peer`, which the parent had too, is still good in that further region |
| FAIL: `the cutover's record holds ... request(s) that the parent sent after its release` | The installation saw a call with its parent's valid signature after the release (`parentCalled.<region>`): let in, refused, or not served (an answer of 500 and above), also when its log is gone by now | Find what on the parent still calls: the key holds the time. Do not remove the key, it may be the only trace that is left; a wrong one: see below |
| part one: `the report says ... the cluster says ...` | The installation tells its owner something else than its clusters show | A fault of the report, whatever the cutover did. Part two cannot be trusted before it is repaired |

**A wrong `parentCalled.<region>`.** An entry is right when a call with the parent's valid signature reached the API after the release. For each such call the API's log holds one line with the message `signed call of the parent`, its route, status and outcome. Requests of anybody else on the same public routes leave no such line and no entry. The signature is checked with the key that this installation was born with. So SOV-G08 shows "no call with the signature this installation was born with", not "no attempt": a parent that has renewed its signing key, or that comes with an expired token, counts as nobody, is refused, and is on no record. Only the sovereign-admin of the installation may remove an entry; the parent, the gate and whoever runs the gate may not. Two things are shown first, and kept with the judgment:

1. The entry as it stands: the key and its value (`since`, `last`, `count`, `accepted`).
2. The log of catalyst-api of the region, from `since` to past `last` without a gap, from the Pod or from the installation's log store. It holds no line `signed call of the parent` in that time.

Where that log is gone, or holds such a line, the entry stays, and SOV-G08 stays FAIL on this installation. A call that was refused is no reason to remove it. After a removal the API writes the entry anew if its present log still holds such a call. Removing an entry proves no silence: `parentSilence.<region>` is never written by hand.

### 2.33 Every console session ends at the parent's release (session-key-renew)

The cutover step *parent-release* renews the key that signs the console's sessions, in the sub-step `session-key-renew` between *access-revoke* and *release-call*. A session signed by the console's key before that is refused in every region, so **every session of the console ends**, also that of the person who watches the cutover. Who still has a session at the identity server (it ends after 30 minutes without use, at the latest after 8 hours) gets a new console session without a code; everybody else signs in again. The cutover itself goes on without a session.

- One console API, in the region that runs the control plane, signs and checks the sessions of every region. It makes the new key itself and writes it over the present one on its own volume; the key leaves neither.
- The status ConfigMap `catalyst/self-sovereign-cutover-status` then holds `release.session-key-renew: done`, `sessionKey.id` (the thumbprint of the public key in use) and `sessionKey.replaced` (the one before). `GET /api/v1/auth/signers.jwks` serves the key `sessionKey.id` alone.
- **Open connections end with the key.** A Pod shell and a Pod log close with the code 1008 and the words "the console's key was renewed: sign in again"; an event stream ends with the event `session-ended`. An open page of the console then loads again: it comes back by itself where the identity server still has a session, else it shows the sign-in page with the reason. What a shell started inside a Pod goes on as any process of that Pod.
- The step restarts `catalyst-system/openova-mcp-bp-openova-mcp`, which reads the published keys when it starts. The model gateway and the agent workspaces read the published keys again within five minutes; an agent's token signed before is refused by the console API at once and by the model gateway after these five minutes at the latest, until the agent has a new one.
- **The parent's signature opens nothing after the release.** The console's hand-over sign-in and the calls the parent makes to the API answer a token signed by the parent with 401 from *access-revoke* on; a browser that follows such a sign-in link gets a page that says so and leads to the sign-in. The API asks at each such call, and for a call with a body again once the body is read, which must arrive within two minutes. The release is kept in two places, the status ConfigMap and the file `released-from-parent` beside the signing key on the API's volume; either one refuses, and when one cannot be read the API answers 503 and accepts nothing. An installation released by an earlier version is known by `custodyHolder: self` in the same ConfigMap, and the API writes the file when it starts. Never remove the file.
- A region that does not answer, a session signed before that is still accepted, or a tool server that is not found or keeps a Pod from before the renewal, fails the step, and the parent is not asked to release. The next run makes one more key and ends the console sessions once more.
- *custody-proof* fails while the API signs with another key than `sessionKey.id`; until the release is complete, the next run renews the key again.
- The renewal belongs to the release. An installation released before this version keeps its key; its renewal needs a later version. Take a new copy of the API's volume once the cutover is complete, and restore from that one: a copy from before holds the replaced key.

**Each further region gets a login of the installation's own (access-revoke).** The console API and the installation's services and Jobs reach a further region with one kubeconfig each. *access-revoke* makes the ServiceAccount `kube-system/region-peer` in every further region, keeps its login in OpenBao under `catalyst/tofu/region-peer/<region>`, and has the console API put that login into every kubeconfig it keeps and into the Secret `catalyst/cutover-secondary-kubeconfigs`. When every region is reached that way, and only then, it deletes the account `kube-system/handover-peer` of the first boot in each further region and tries its login, which must be refused.

**That first login is replaced once the parent's access has ended.** It was made while the parent could still read the region. The step waits ten and a half minutes, because a read that the parent opened before may go on for up to ten; then it makes a second login of `region-peer` in each further region, proves it, stores it and reads it back, has the console API put it into every kubeconfig, deletes the first one and tries it, which must be refused. The first login is the Secret `kube-system/region-peer-first-token`, the one that stays is `kube-system/region-peer-token`; the record in OpenBao says when it was made (`afterParent`). An installation of one region makes no login and does not wait.

- A region that is not reached with its new login fails the step before any login ends: all regions stay reachable with the present one. Repair what the message names and run the step again; it goes on with the login it has made.
- **A step that is broken off** leaves each region open with a login that is in OpenBao and in the kubeconfigs, or with the one of the first boot. The next run ends with exactly one login in each further region: it finds a login that was made and not stored, moves one that was stored and not moved, and deletes a first one that is left. Broken off before the second logins are stored, it waits the ten and a half minutes again.
- "still accepts the login the parent held": the account was made again or is not gone. `kubectl -n kube-system get serviceaccount,secret | grep handover-peer` in that region shows what is left; the next run deletes it and tries again.
- "still accepts the first login of region-peer": its Secret was made again or is not gone; the next run deletes it and tries again. "was made before the parent's access had ended": the next run makes the second login.
- "does not carry its own login": the installation's kubeconfig of that region was written again with another login. A run of the step puts the region's own one back from OpenBao.
- *custody-proof* asks all of it once more: the account is gone, its login and the first one are refused, the login in use was made after the parent's access had ended, and every kubeconfig carries it. The independence proof of the last step fails with `handover-peer-in-<region>` while a further region keeps the account of the first boot.
- **After the release the step does not run by itself.** The cutover does not start again once it is complete, and a completed one is not proven again. Run the step by hand as the sovereign-admin
  - once, as part of the upgrade to this version, on an installation that completed its cutover with an earlier one: the run gives each further region its own login and ends `handover-peer`;
  - after a restore of the console API's volume from a copy older than the last run of the step. The restored kubeconfigs carry a login that has ended, and the services do not reach the further regions until the run has put the present one back.

  ```
  kubectl -n catalyst get configmap cutover-step-07-parent-release -o jsonpath='{.data.podSpec}' \
    | yq '{"apiVersion": "batch/v1", "kind": "Job", "metadata": {"name": "parent-release-again", "namespace": "catalyst"}, "spec": {"backoffLimit": 1, "template": {"metadata": {"labels": {"cutover.openova.io/step": "parent-release"}}, "spec": .}}}' \
    | kubectl create -f -
  kubectl -n catalyst logs -f job/parent-release-again
  ```

  On a released installation this run judges the access alone: it does not call the parent, renews no session key and touches no cloud key. It ends with "nothing is left to release" when all holds. Else it runs *access-revoke* again and fails when that did not help. Delete the Job afterwards.
- When a further region refuses the login in OpenBao and `handover-peer` is gone, no program of the installation can enter that region, and the step fails with "refuses". With the region's own administrator access make a short-lived token of an administrator there (`kubectl create token`), put it into the document of that region in the Secret `catalyst/cutover-secondary-kubeconfigs`, and run the step at once: it makes the logins of `region-peer` anew with it and writes them over that token.
- `region-peer` has the rights of `cluster-admin`, as its users install and remove whole releases in the region. Its login has no end date and is the one way of the installation into that region: never delete the account or its Secret `kube-system/region-peer-token`.

### 2.34 An audit record waits

The alert `AuditRecordWaiting` says that the control-plane API holds at least one audit record that the message system has not confirmed for 15 minutes. The change that the record stands for was made and stands. The record is not lost: it lies as one file in the folder `audit-outbox` of the API's volume, also over a restart, and the API sends it by itself as soon as the message system confirms it. Until then an auditor who reads the stream does not see it.

1. Read the lines of the API's log that begin with `audit:`. `records wait for the stream` names the error of the last attempt and how many records wait. `a waiting record cannot be read` names a file that holds no whole record. `a record cannot be stored` says that the volume takes no file: the record is then held in memory alone and a restart loses it, so repair the volume first and do not restart the API.
2. For a stream that does not confirm: read whether the NATS pods run, and whether the stream `CATALYST_ORG` exists and has a leader. Repair the message system. The API needs no restart; it tries again at least once a minute.
3. For a file that cannot be read: keep a copy with the incident, find the change it stands for from its text and the time of the file, and note it there. Take the file out of the folder only then; the count follows at the next start of the API.

Never remove a waiting file to end the alert: it is the only record of its change. The proof of the repair is `catalyst_audit_records_waiting` at 0, the log line `waiting records reached the stream`, and the records in the audit listing, each once.

### 2.35 Before an upgrade that brings route-host-ownership or dns-name-ownership

The admission policy `route-host-ownership` (`platform/kyverno-policies`) admits a route of the platform's Gateways only when its namespace owns every host the route names (`docs/SECURITY.md`). A route that stands already keeps serving and nothing deletes it, but every further create or update of it is refused, also one that changes nothing.

**What an owner sees when such a route is still there after the upgrade.** Flux sends every object of a Kustomization as a dry run on each pass. So the Kustomization that holds the route is not `Ready` within one interval, its condition carries the line of the refusal, and none of its other objects is updated until the route is corrected or deleted in Git. A HelmRelease that renders such a route fails at its next upgrade, that release alone. The Kustomizations of an Organization that the platform writes hold no route on the host cluster: an Application's route inside a vCluster is accepted there, only its copy on the host is refused, and the Organization's other Applications go on.

**The upgrade waits for these reads**: it starts when each route and object they find is corrected. All four change nothing; the first, the second and the fourth run in each region.

1. The routes and their hosts:
   ```
   kubectl get httproutes.gateway.networking.k8s.io,grpcroutes.gateway.networking.k8s.io,tlsroutes.gateway.networking.k8s.io -A -o custom-columns=KIND:.kind,NS:.metadata.namespace,NAME:.metadata.name,HOSTS:.spec.hostnames,'KUSTOMIZATION:.metadata.labels.kustomize\.toolkit\.fluxcd\.io/name','HELMRELEASE:.metadata.labels.helm\.toolkit\.fluxcd\.io/name'
   ```
   The last two columns name what applies the route, and so what stops when it is refused.
2. The owner of each zone: a listener `console-https-<label>` carries the zone of one Organization and names its namespace; every other listener carries hosts of the platform.
   ```
   kubectl -n kube-system get gateways.gateway.networking.k8s.io -o jsonpath='{range .items[*].spec.listeners[*]}{.name}{"\t"}{.hostname}{"\t"}{.allowedRoutes.namespaces.selector.matchExpressions[*].values}{"\n"}{end}'
   ```
3. The Organizations, beside the Sovereign's own name:
   ```
   kubectl get organizations.orgs.openova.io -A -o custom-columns=NAME:.metadata.name,PARENT:.spec.tenantPublic.parentDomain
   ```
4. The objects with the label that the policy engine leaves out. The admission rule `webhook-exemption-label` (`platform/kyverno`) keeps it for the network agent's installation:
   ```
   kubectl get $(kubectl api-resources --verbs=list -o name | paste -sd,) -A -l app.kubernetes.io/part-of=cilium -o custom-columns=KIND:.kind,NS:.metadata.namespace,NAME:.metadata.name,'RELEASE:.metadata.annotations.meta\.helm\.sh/release-name'
   ```
   Outside `kube-system` and `kyverno` each one is of the release `cilium` or was made by the agent's operator in `cilium-secrets`. Take the label off any other object: from then on the policies judge it.

A route of a namespace outside `compliancePolicies.routeHostOwnership.platformNamespaces` needs a change before the upgrade when it names no host, a wildcard, a host that begins with `console.`, or a host that read 2 gives to another owner. Set the host in the Application's parameters to `<name>.<zone>` of its Organization, or delete the route when nothing uses it.

An Organization of read 3 whose `NAME.PARENT` is the Sovereign's own name has no zone of its own: every host there is the platform's. The Organization keeps running and can be changed, a new one of that name is refused, and the routes of its Applications under that zone are refused as above. Give those Applications hosts of a domain of its own before the upgrade.

The proof after the upgrade: the check `route-host-ownership` on the compliance page of the console lists no route. Each line it lists names the route, the host and the owner of the host.

**dns-name-ownership.** The policy admits a Service or a route that states names for ExternalDNS only when its namespace owns each name. No object of the kit and no chart of the platform states one. This read finds the others, in each region, and changes nothing:
```
kubectl get services,httproutes.gateway.networking.k8s.io -A -o custom-columns=KIND:.kind,NS:.metadata.namespace,NAME:.metadata.name,'NAMES:.metadata.annotations.external-dns\.alpha\.kubernetes\.io/hostname','INTERNAL:.metadata.annotations.external-dns\.alpha\.kubernetes\.io/internal-hostname' | grep -vE '<none> +<none>$'
```
Compare each name with read 2: outside `compliancePolicies.routeHostOwnership.platformNamespaces` and `compliancePolicies.dnsNameOwnership.furtherPlatformNamespaces` it lies below the zone of the listener that names the namespace, and it is neither `console.<zone>` nor a wildcard; inside these lists it lies below no Organization's zone. No list of names has an empty entry, such as a comma at its end, and no route carries the annotation without a name: the read shows it as a line with an empty column. Correct the annotation, or take it off when nothing uses the name, before the upgrade.

With the same upgrade ExternalDNS reads Services and HTTPRoutes alone and takes back the records it wrote for an Ingress. `kubectl get ingresses.networking.k8s.io -A` lists none on a Sovereign, whose hosts are routes; where it lists one with a host under a parent zone, give that host a route first.

### 2.36 The web application firewall in front of the gateway

A `WebApplicationFirewall` object puts the front listener of the Composition `waf-coraza` on the public ports of its Gateway on the edge nodes. For the shared Gateway these are 443 and 80, and it listens behind the front on 8444 (TLS) and 8081. For the console Gateway they are 8443 and 8080, and it listens on 8445 and 8082 (§16): read the points below with those ports for it. Without an object nothing of this exists.

- **Nothing answers on 443 and 80.** The front did not start. `failureMode` does not help here: it says what happens to a request when the running filter fails on it. When the filter file is missing on the node or its rules do not load, the proxy refuses the whole listener, with `open` as with `closed`. The reason stands in the proxy's log: `kubectl -n kube-system logs -l k8s-app=cilium-envoy --prefix --tail=-1 --since=15m | grep -iE "wasm|coraza|listener"`.
- **The serving probe is green on 8444 or 8081.** That proves that the Gateway behind the front listens and routes. It does not prove the front: not that 443 and 80 are bound, not that the filter loaded, not that the front has the certificates. Only a request to 443 and 80 of an edge node proves that. The hourly proof sends one on many connections to each edge node and writes the answer into `status.nodes` (§16, [each edge node by itself](#each-edge-node-by-itself)).
- **A second object** of `waf-coraza` for the same Gateway is refused when it is made: each of the two Gateways has one name for its object. Where one stands all the same, its listener cannot take the ports the first one holds, and the hourly proof reports it with `ready: false` and reason `PortsInUse`. Delete it: one object carries all hosts of its Gateway, with `hostOverrides`. The objects of the two Gateways hold different ports and do not hinder each other.
- **Uploads get 413**, also in mode `detect`: the body is as large as `requestBodyLimitKb` or larger. For a container registry, git or an object store set `requestBody: pass` in the `hostOverrides` entry of that host. An attack inside a body is then not seen on that host.
- **A request that streams hangs.** The filter holds a body back until it ends. gRPC (content type `application/grpc`) is never held back; any other client that sends and reads at the same time needs `requestBody: pass` for its host.
- **gRPC gets status 7, permission denied, in mode `block`.** Rule 920420 refuses the content type. Give the object an exclusion of rule 920420 for the host with the path of the gRPC service (`/<package>.<Service>/`) as `pathPrefix`. On that path the filter then inspects no body that claims to be gRPC: whoever sends the content type `application/grpc` gets a body of any size through unread, whatever the service behind the path is. So never give this exclusion to a REST API, only to the path of a gRPC service; the address and the headers there, bodies of other content types, and the other paths of the host are judged as before.
- **What the log says about gRPC.** Each request whose body is not inspected because it claims gRPC leaves a line of rule 10033, in both modes. In mode `detect` such a request passes on every host, and nothing is logged about what its body holds: a quiet log there does not say that the body was clean.

### 2.37 The Sovereign replaces its cloud key (cloud-key-replacement)

After the cutover the CronJob `catalyst/cloud-key-replacement` of the first region runs `sovereign-ops rotate-credential --first` every ten minutes. It makes a new key with the key in use, brings every reader in every region to it, and only then ends the old key (`docs/adr/0060-the-cutover-ends-without-an-act-of-the-owner.md`). The monthly CronJob `credential-rotation` starts the same replacement again.

**It ends a key only when it is this Sovereign's alone.** Three conditions hold for every way in: `cutoverComplete` is `true`, `custodyHolder` is `self`, and the mark says that nothing else uses the key. A key that counts as shared, a mark that cannot be read and a key whose id the Sovereign did not record are never touched. On a cloud without the calls for it (the packs with `ownKey.api: none`) no key is made or ended either; the console asks the owner for a new key at a convenient time.

Read its state in the ConfigMap `catalyst/self-sovereign-cutover-status`:

| Key | What it says |
|---|---|
| `cloudKey.step` | The step of the run, 1 to 11 |
| `cloudKey.state` | `replacing`: readers move or the old key waits unused. `disabled`: the old key is switched off. `settled`: it is deleted. `notice`: only the owner can go on |
| `cloudKey.notice` | The reason and what the cloud or the reader said (`detail`) |
| `cloudKey.nextAttemptAt`, `cloudKey.attempts` | When it tries again; the pause doubles from ten minutes to six hours |
| `cloudKey.replacedAt`, `.firstKeyDisabledAt`, `.firstKeyEndedAt` | When every reader was on the new key, and when the old one was switched off and deleted |

**The two waits.** The old key is switched off after `CLOUD_KEY_QUIET_HOURS` (24 or more) without a use that the cloud reports, and after every region has a whole backup made with the new key. It is deleted after `CLOUD_KEY_DISABLED_DAYS` (7 or more) in which it was switched off and every reader ran. Both are settings of the variables document; a lower value is refused. The delay with which the cloud reports a use is added to the first; it stands in the pack's profile.

**A cloud that was not measured.** The old key is switched off only by a record of a measurement of this very cloud: `spec.identity.ownKey.measured` in `infra/providers/<pack>/profile.yaml`. The record counts when it is whole and names

- this pack (`pack`),
- the address of the identity service that this Sovereign's own key works with (`address`),
- the three kinds of call with which the last use was measured (`calls`: `identity`, `machines`, `storage`), and
- the form that the release knows (`version: 2`).

A record of another pack or of another address is refused. So is one without `version`, the older form: it names no cloud, and the cloud is to be measured again. Then every reader still moves to the first new key, the old key stays valid, and `cloudKey.notice` says `cloud-not-measured` with what is missing. A key that was already switched off is switched on again. The monthly change rests: it makes no new key, because the one before could not be ended. The owner has nothing to do and cannot lift it, and nothing promises that such a record will come: a measurement may also find that the cloud does not allow it (`caller: false`).

**Measure a cloud.** This is done once for each identity address, outside any installation. It takes about two days: for each of the three kinds of call it uses a key for 40 minutes and then leaves it alone for at least six hours, twice.

1. In an account that carries no installation make a user that nothing else uses, with two keys, both made now and for this. One signs the calls and is never changed; the other one is used, switched off and deleted. The user needs the rights for its own keys and one read of each kind (for `aws` see `infra/providers/aws/README.md`). Never take the key of an installation, of a person, or one that is shared.
2. Put both keys into a file that only you can read. The mark says what the key is used by and names it by its id; the command refuses a key without a mark, with another use, or with the id of another key, before it calls the cloud:

   ```json
   {"signer":   {"credentials": {}, "mark": {"usedBy": "measurement", "keyId": "<its id>"}},
    "measured": {"credentials": {}, "mark": {"usedBy": "measurement", "keyId": "<its id>"}}}
   ```

   `credentials` holds the pack's credential fields: for `aws` `aws_access_key` and `aws_secret_key`; for `huawei` `access_key`, `secret_key`, `project_id`, `region`, where the installation needs them `cloud_api_domain` and `cloud_api_insecure_tls`, and `cloud_auth_url`, the identity address of the cloud.
3. At the root of the repository build the two programs, `(cd core/cmd/sovereign-ops && go build -o "$OUT/sovereign-ops" .)` and `(cd products/catalyst/bootstrap/api && go build -o "$OUT/provider-identity" ./cmd/provider-identity)`, and run it first with `--dry-run`:

   ```bash
   "$OUT/sovereign-ops" measure-cloud-key --provider <pack> --pack infra/providers/<pack> \
     --provider-identity "$OUT/provider-identity" --dry-run < "$KEY_FILE"
   ```

   It changes nothing and does not use the second key. It reads that the user holds exactly the two keys and that the cloud reports no use of the second one, makes one call of each kind with the first one, and says what a measurement would do. When it ends with exit 0, run the same command without `--dry-run`.
4. Exit 0: the last line begins with `measured:`. Put it as it is into `spec.identity.ownKey` of the pack's profile, in a pull request of its own. `caller: false` means that the cloud's identity address does not publish the calls. For a pack with `ownKey.api: none` whose address does publish them, the output names the two changes that belong into the same pull request. An address that belongs to one installation is not published: such a record goes into the pack in that installation's own Git and not into this repository.
5. Any other exit: nothing is recorded. The key that signs is unchanged. The measured key, where it still exists, is switched on again and stays, and a key that the command made is deleted; the output says which. Stop the command with an interrupt, never harder, so that it can do this. If an error names a key that is left, its last four characters are there; look at that key at the cloud before the next run, which needs a new second key.
6. Delete the user and the file.

**When something stops while the old key is switched off**, start one run with `kubectl -n catalyst create job cloud-key-replacement-manual-$(date -u +%s) --from=cronjob/cloud-key-replacement`. It looks at every reader and switches the old key on again when one misses it, and also when it cannot read what the pack says about this cloud. The runs that follow do the same without a hand.

**A run that waits for one node.** `cloudKey.notice` with the reason `reader-held` names it. Repair what the detail says; the next run goes on. Do not end a key at the cloud by hand while `cloudKey.replacedAt` is empty.

**A key at the cloud that nobody recorded** (`unconfirmed-key`). A create call whose answer was lost leaves a key the Sovereign cannot prove to be its own, and it does not touch it. The notice shows its last four characters and when it was made. If nothing else uses it, delete it at the cloud and start one run as above.

**The same CronJob corrects one input of an older Sovereign.** A hand-over of an earlier release left `SOVEREIGN_CONSUME` at `origin` in `platform/root/sovereign-base-inputs.yaml` of the first region (repository `openova/sovereign-regions`), so a machine made later asked the registry of the parent first. The first run after an upgrade sets that one value to `local` by a commit with the subject `base inputs: new nodes use the Sovereign's own registry`, and only when the cutover is complete and the region's own `SOVEREIGN_CONSUME` is `local`. No running machine changes. A file in which the value cannot be changed alone is left as it is: the run fails, names the file, and carries the key replacement on; set the value by a commit then.

### 2.38 Removing an Application for good

An Application is the file `intent/applications/<name>.yaml` in its Organization's repository; Flux creates the object in the cluster from it. So there is one way to remove one that lasts:

1. In the console open the Application, tab **Settings**, section **Danger zone**, **Uninstall…**. Read what happens to its data, type the name and confirm. The console calls `DELETE /api/v1/sovereigns/{id}/applications/{name}`, which deletes the file; Flux then removes the object, and the application-controller removes the software from every region.
2. The proof: the file is gone from the repository, and `kubectl -n <organization> get applications.apps.openova.io <name>` answers `NotFound`, also after the next reconciles of Flux.

**Do not delete the object by hand** (`kubectl delete`). The intent lock answers such a delete with a sentence that names this way. While `intentLock.stages.applications` is `audit` the sentence is a warning and the delete goes through: the controller uninstalls the software, with what that does to its data, and Flux creates the Application again from its file, usually within a minute. At `deny` the delete is refused. If it has happened, and the Application should go, use the console once it is back.

An Application the platform itself brings (label `apps.openova.io/bootstrap-owned`) has no file in the Organization's repository; the chart or bootstrap that brings it can create it again.

**What stays of a bucket at the cloud.** When an Application with a managed bucket is removed, or its order of a backup, the bucket's key and the user the key belonged to end at the cloud in the same run that deletes the binding: a program that still holds the key is refused. An empty bucket goes with them. A bucket that holds an object stays with all it holds, because the cloud refuses to delete it, and nothing of the platform can open it any more. The bucket belongs to the names of the Application and of its order: an Application installed again in the same Organization under the same name gets no new bucket, and its order waits, until the old one is emptied. Give it another name when the old content is to stay. (A bucket of the in-cluster service is kept too, and its key ends as well.)

1. Find it. The Workspaces that wait are the ones with a time in the second column; the last holds the cloud's own words, `BucketNotEmpty`:
   ```
   kubectl -n catalyst-infra get workspaces.opentofu.m.upbound.io -o custom-columns='NAME:.metadata.name,DELETED:.metadata.deletionTimestamp,SAYS:.status.conditions[?(@.type=="Synced")].message'
   ```
   The name of the Workspace is part of the bucket's name at the cloud, `<prefix of the Sovereign>-<region>-<name of the Workspace>-<8 characters>`, by which the cloud's console finds it; a long name is cut before the last eight characters.
   Other words there, such as a refused delete of an access key, mean that the key has not ended yet. The engine tries again by itself; repair what the words name.
2. To read the content, the sovereign-admin makes **a new key for this purpose** in the cloud's console: a user with programmatic access only, whose one policy allows `GetObject`, `GetObjectVersion`, `ListBucket` and `ListBucketVersions` on this bucket and `<bucket>/*`. Never use the platform's own cloud key for it, and never put the new key into Git, a ticket or a Secret object. Copy what is needed with any S3 program, from a machine of the sovereign-admin; the endpoint is `https://obs.<cloud region>.<API domain of the cloud>`.
3. To restore a database from it, install the Application with its backup under another name, so that a new bucket with a login of its own stands. Give the temporary user `PutObject` and `ListBucket` on that new bucket too, and copy the folder `database/<region>/<namespace>/<archive>/` there under the same name. Then restore as §2.30 says, with the Secret `<release>-backup-store` of the new order and the name of the old archive.
4. Delete the temporary user as soon as the copy is read back; its key goes with it.
5. To let the bucket go, empty it in the cloud's console, every version and every unfinished upload included. This cannot be undone. The Workspace finishes the delete at its next try, and the line of step 1 is gone.

Steps 2 to 5 follow from the rights and the layout of the buckets; they have not been carried out on an installation yet.

### 2.39 A database refuses a login

Alert `DatabaseLoginsRefused`. One role was refused again and again for ten minutes: the part of the platform that signs in with it has no data, although its release may read Ready. The alert names the namespace, the PostgreSQL cluster (`entity_name`), the role and the database. It ends about seven minutes after the last refusal. A single mistyped password does not raise it.

1. **Read why, in the words of the database.** Every instance has its own log; the message never holds the password:
   ```
   kubectl -n <namespace> logs -l cnpg.io/cluster=<cluster> -c postgres --since=15m --tail=-1 | grep '"sql_state_code":"28' | tail -5
   ```
   `connection_from` is the address of the Pod that tries; `kubectl get pods -A -o wide | grep <address>` names the part.
2. **`password authentication failed`, and `detail` says that the role does not exist:** the role was never made, or the database was restored from a time before it. Look at the state of the managed roles (it shows no password): `kubectl -n <namespace> get cluster <cluster> -o jsonpath='{.status.managedRolesStatus}'`. Repair the declaration of the role; do not make it by hand.
3. **`password authentication failed` for a role that exists:** the part and the database hold two passwords.
   - The password changed after the part started: a Pod reads it at its start. Restart the workload, not the database.
   - It is still refused after the restart: the database did not take the present password. `managedRolesStatus` says so under `cannotReconcile`; repair what it names.
   - Never set a password by hand in the database or in a Secret: the next reconcile writes the declared one back. Never print one to compare it.
4. **`is not permitted to log in`:** the role lost its right to log in; `login: true` belongs into its declaration. **`no pg_hba.conf entry`:** the way in is not allowed, by its address, its database or a missing TLS connection; the message names all three.
5. **No part of the platform uses the role:** somebody guesses names or passwords. Find the Pod by `connection_from`, and close its way to the database in the network policy.
6. **The database `replication`** stands for a replica that follows its primary. While it is refused, the cluster has fewer copies than it shows: look at `kubectl -n <namespace> get cluster <cluster>` and at the certificate of `streaming_replica`.

The counts of all databases, in Grafana with the metric store as the source: `sum by (namespace, cluster, database, role) (database_logins_refused_total)`. A total starts again after an hour without a refusal, and when the collector of a node restarts.

**To prove the count on an installation**, let the database refuse one login of a role that does not exist:

```
kubectl -n <namespace> exec <cluster>-1 -c postgres -- env PGPASSWORD=wrong psql -h 127.0.0.1 -U login-check -d postgres -c 'select 1'
```

Within a minute or two the query above shows the role `login-check`, with 1 or 2: a client that prefers TLS tries once more without it. No alert follows.

### 2.40 The loss of a region is not covered

Alert `RegionLossNotCovered`: for 15 minutes the database named in the alert has confirmed its writes without a copy in the peer region. It still answers. If the region of its writer were lost now, the writes since then could be lost.

1. Read since when and why, in the region of the writer. The console shows the same on the Continuum page:
   ```
   kubectl get continuums.dr.openova.io -A -o json | jq -r '.items[] | . as $c | .status.conditions[]? | select(.type=="RegionLossCovered" and .status!="True") | [$c.metadata.namespace, $c.metadata.name, .status, .lastTransitionTime, .message] | @tsv'
   ```
2. Find out which side has more BEFORE anything is done to the copy; the message of step 1 and the condition `RegionLossUnprotected` of the same resource tell.
   - *"the peer region holds writes the local region lacks"*: the peer may hold the only copy of confirmed writes. Do not clone it again, do not delete it and do not touch its volume: it is the source. A sovereign-admin chooses which side is kept: [the PostgreSQL Blueprint](../platform/postgres/README.md), "A peer that does not follow any more".
   - The message does not say it: that alone does not prove that the peer has less, Continuum may not have seen how far the copy came. Mend what keeps the copy from running or from reaching the writer without changing its data (its node, the network path between the regions, room on its volume), then read the message again.
   - The copy runs and reaches the writer, the message does not say it, and the log of the copy says that the WAL it asks for is gone from the writer: the peer has less, and the writer's region is the only copy. Only then is it cloned again from the writer (the same section).

   To read the copy, in the peer region: `kubectl -n <namespace> get cluster` and the log of its instance.
3. The condition `StandbyWaiting` of the same resource says something else: writes in the region of the writer may be waiting now, or the peer keeps the writer's WAL and does not apply it. Its message says which, and why.
4. `Unknown` raises no alert: the controller cannot read the state. Look at the controller's log and at the connection to the peer region.
5. Do not start a planned move of the database while the copy does not follow.
6. The proof: `RegionLossCovered` is `True`, and the alert ends. Once the copy follows again and has caught up, the writer waits for it by itself. Two states do not end by themselves:
   - the peer is ahead: it stands until a sovereign-admin has chosen (step 2);
   - the Git server of the installation runs in the peer region and that region is not promoted automatically: no write waits for the peer, however well it follows, and the message says so. It ends when the writer is back in the region of the Git server; here a planned move of the writer is the remedy, once the copy follows.

### 2.41 An event does not leave the outbox

Alert `EventOutboxStandsStill`. An event that a service wrote with its own change has not reached the event bus for more than five minutes. Events leave in their order, so every later event of that database waits behind the one the alert names. None is lost: they stay in the table `event_outbox`.

1. Read the head of the queue and what the last attempt said. `attempts` is 0 when no relay has tried it:
   ```
   P=$(kubectl -n <namespace> get cluster <cluster> -o jsonpath='{.status.currentPrimary}')
   kubectl -n <namespace> exec $P -c postgres -- psql -d <database> -c "select id, subject, created_at, attempts, last_error from event_outbox where published_at is null order by created_at, id limit 5"
   ```
2. `attempts` stays 0: the relay does not run. Look at the pods of the service that owns the database (billing for `org_billing`, the Organization service for `org_organizations`) and at their log.
3. `attempts` grows: `last_error` is the event bus's own answer. No responders or a timeout: repair the bus or the path to it. A refusal of the subject: the stream does not carry it, or the service may not publish it.
4. Never delete the row and never set `published_at` by hand: the event would be lost, and the systems that wait for it would stay behind without a sign.
5. The proof: the query of step 1 returns no row, and the alert ends by itself.

### 2.42 Upgrading two regions to the login per namespace

From the release that brings it on, the store of a region takes a shared value from another region only with a token that names the namespace it comes from (`docs/SECURITY.md` section 5.5). A region of an earlier release sends a token without that name. So the order decides whether the shared values keep flowing during the upgrade:

| Which region has the release | What happens to a push of the region that writes |
|---|---|
| The writing region alone | It goes on: a store of the earlier release takes the new token |
| The other region alone | It is refused and External Secrets repeats it. The values that are there stay readable, but a value that changes meanwhile does not arrive |
| Both | It goes on, each namespace to its own values |

The region that writes first is the primary region: the one whose `SOVEREIGN_REGION_ROLE` is `primary` and whose shared databases take the writes. While a failover stands, those are two regions: end it first (§6).

1. **Upgrade the region that writes first.** Name it in the request: `"region": "primary"` in the candidate form of `PUT /api/v1/sovereign/release`. Without `region` that form moves the other regions first, which is the wrong order here. The version form moves every region in one commit and has no order: the pushes then wait until both regions have the release and go on by themselves.
2. **Wait until its namespaces have their login.** In that region:
   ```
   kubectl -n flux-system get helmreleases bp-openbao bp-external-secrets-stores
   kubectl get clusterexternalsecrets openbao-peer-push-token -o jsonpath='{.status.conditions}{"\n"}{.status.failedNamespaces}{"\n"}'
   kubectl get externalsecrets -A --field-selector metadata.name=openbao-peer-push-token
   ```
   Both releases are Ready, no namespace is listed as failed, and each line of the last read is Ready.
3. **Upgrade the other region**, with its name as `region`. Its store applies the new rule within some minutes of its release `bp-openbao` being Ready. Until it has the release, the few entries that this region itself writes into the first one (its `db-region-view`) are refused there; they follow by themselves.
4. **Read every shared entry.** In both regions:
   ```
   kubectl get pushsecrets -A -o custom-columns='NS:.metadata.namespace,NAME:.metadata.name,STORES:.spec.secretStoreRefs[*].name,READY:.status.conditions[?(@.type=="Ready")].status,REFRESHED:.status.refreshTime'
   kubectl get externalsecrets -A
   ```
   An entry is shared when `STORES` names a `vault-<other region>`. Each one is `True` **and** its `REFRESHED` is later than the end of step 3: an entry refreshes once an hour, and until then `True` still speaks of the push before the upgrade. Every ExternalSecret of both regions is Ready.

**No failover until both regions have the release and every shared entry is ready.** Do not start a planned move of a primary between step 1 and the end of step 4: the region that takes over would begin to write with the earlier token into a store that refuses it, and a value that has not arrived yet would be missing there. When the writing region is lost in that time, the other one takes over with the values it holds; bring it to the release before the lost region returns.

**An entry that stays not Ready.** `kubectl -n <namespace> describe pushsecret <name>` gives the store's words. `permission denied` in the hour after the upgrade: the region that writes does not have the release yet, or the login there is from before it; it is renewed every 15 minutes. When the Secret `openbao-peer-push-token` is missing in the namespace, the namespace is neither one of an Organization (label `openova.io/organization`) nor listed in `peerStores.pushNamespaces` of `bp-external-secrets-stores`. An empty list there serves the namespaces of the Organizations alone.

### 2.43 The registry does not come up after its upgrade

Pulls and pushes answer 503 long after an upgrade of Harbor, and `harbor-core` does not get ready. The first new core that starts changes the database one way (from schema 171 to 190 for 2.14 to 2.16). **The older version does not start on the changed database:** its log ends with `no migration found for version 190`. So neither a rollback of the release alone nor a restart brings the old registry back. The way back is the copy of the database that the upgrade took before it changed anything ([the Harbor Blueprint](../platform/harbor/README.md), "Upgrade of an installed registry").

**What the engine does by itself.** A failed try is made again after 10 minutes, without a last one; the HelmRelease says `retrying after 10m0s`. It never puts the older version back. When the backup itself failed, each try leaves one failed Backup, and the old registry runs on: repair what its `status.error` names, and take no way back. A HelmRelease that is Ready does not prove the registry: the release does not wait for the new core.

**Look before you go back.** Read why the new core stops. The old copies of the core may still answer; do not restart them, they would not come up again.

```
kubectl -n harbor get pods
kubectl -n harbor logs deployment/harbor-core --tail=50
```

- The database or the session store is not reached: repair that. The core starts again by itself and finishes the change.
- `Dirty database version N. Fix and force version.`, or a fault of the new version that you cannot repair: go back as below. Only when the running database still says `171` and `f` (the query of step 4, in its own Pod), nothing was changed: steps 1, 2, 7, 8, the second block of step 9 and step 10 are enough (`DB` is the NAMESPACE of the record, step 3). Do not leave out that block: the next upgrade within 24 hours would use the old copy again.

**What the way back costs.** All that the registry wrote down after the copy is lost: projects, robots, rules, and the record of each image pushed since. Push those images again. Everyone signs in again. An image that a garbage collection removed since is listed again but cannot be pulled. From step 5 to step 7 the registry answers nobody, and after the cutover it is the only source of images: steps 1 to 4 change nothing and run while the rest of it still answers.

Two regions on one shared database go back together: the change was made for both. Do steps 1, 2, 5, 7 and 10 and the second block of step 9 in each region, and use the earlier of the two records, which may lie in the second region; its copy then belongs to `shared-pg-replica`, and steps 3 and 4 run there. Two regions with a registry each go back one by one.

**Each block can be pasted twice.** `ON_ERROR_STOP=1` ends `psql` at the first statement that fails, and `&&` runs the next command only after one that succeeded. What deletes or renames stands behind the proof of what it relies on. Go to the next step only when the last command ended without an error.

1. Hold the release at once, so that the engine does not go forward again. A `kubectl patch` instead is undone by the kit:
   ```
   flux suspend helmrelease bp-harbor -n flux-system
   ```
2. Find the revision to go back to: the last one with the old APP VERSION. Note its number. Then see that the old images are still on the nodes, because the registry cannot serve its own: on the node of `harbor-redis-0` the old `redis-photon`, and on one node all of `harbor-core`, `harbor-jobservice`, `registry-photon`, `harbor-registryctl`, `harbor-portal` and `nginx-photon` with the old version. Fetch a missing one now, or carry it over (`ctr -n k8s.io images export` and `import`). Cordon the nodes that lack them.
   ```
   helm history harbor -n flux-system
   crictl images | grep goharbor
   ```
3. Read the record and put the copy beside the running database, never over it: the shared database holds other applications too. **Without `recoveryTarget` the restore would repeat the change as well.** `AT` is the time the record was made, after the copy and before the first new core.
   ```
   kubectl -n harbor get configmap -l catalyst.openova.io/before-harbor --sort-by=.metadata.creationTimestamp -o custom-columns=BACKUP:.data.backup,NAMESPACE:.data.namespace,CLUSTER:.data.cluster,AT:.metadata.creationTimestamp,FROM:.data.harborFrom,TO:.data.harborTo
   BACKUP=<backup> DB=<namespace> CLUSTER=<cluster> AT=<at>
   NODE=$(kubectl -n $DB get pod $(kubectl -n $DB get cluster $CLUSTER -o jsonpath='{.status.currentPrimary}') -o jsonpath='{.spec.nodeName}')
   kubectl -n $DB get cluster $CLUSTER -o json | jq --arg backup "$BACKUP" --arg at "$AT" --arg node "$NODE" '
     def given: with_entries(select(.value != null));
     {apiVersion, kind, metadata: {name: "harbor-before", namespace: .metadata.namespace},
      spec: ((.spec | {imageName, imagePullSecrets, env, resources, storage, walStorage, projectedVolumeTemplate, serviceAccountTemplate} | given)
        + {instances: 1, enablePDB: false,
           postgresql: (.spec.postgresql // {} | {parameters, shared_preload_libraries} | given),
           affinity: ({nodeSelector: {"kubernetes.io/hostname": $node}, tolerations: .spec.affinity.tolerations} | given),
           bootstrap: {recovery: {backup: {name: $backup}, recoveryTarget: {targetTime: $at}}}})}' > harbor-before.json
   kubectl create -f harbor-before.json
   kubectl -n $DB wait cluster/harbor-before --for=condition=Ready --timeout=30m
   ```
   - `recovery ended before configured recovery target was reached` in the log of its Pod: the archive does not reach that time yet. Run `select pg_switch_wal()` on the running database, delete `harbor-before` and create it again.
   - The archive has a gap after the copy: put `{"targetImmediate": true, "backupID": "<status.backupId of the Backup>"}` in the place of `targetTime`.
4. See that it is the state of before the change: `171` and `f`. If it says more, the record is of a later try: delete `harbor-before` and do step 3 with the record before it. Then take the registry's database out of it, into a file that only you can read. The file gets its name `registry.dump` only after `pg_restore` has read it to its end:
   ```
   umask 077
   kubectl -n $DB exec harbor-before-1 -c postgres -- psql -d registry -Atc 'select version, dirty from schema_migrations'
   kubectl -n $DB exec harbor-before-1 -c postgres -- pg_dump --format=custom registry > registry.new &&
     kubectl -n $DB exec -i harbor-before-1 -c postgres -- pg_restore -f /dev/null < registry.new &&
     mv registry.new registry.dump && ls -l registry.dump
   ```
   Without the line of `ls` at the end there is no whole copy: do not go on to step 5. `could not read from input file: end of file` is a file that was cut short; `pg_restore --list` does not see that. The running database needs room for twice the size of the registry's database, for the second copy and the log of its load; a full volume stops every application on it (`df -h /var/lib/postgresql/data` in its Pod; the size: `select pg_size_pretty(pg_database_size('registry'))`): enlarge the volume first when it has not.
5. Stop what writes, in every region of the shared database. Note the number of copies that the first line prints; the way out needs it. From here on the registry is down:
   ```
   kubectl -n harbor get deployment harbor-core harbor-jobservice
   kubectl -n harbor scale deployment harbor-core harbor-jobservice --replicas=0
   kubectl -n harbor wait pod -l 'component in (core,jobservice)' --for=delete --timeout=5m
   ```
6. Put the changed database aside under another name and load the file, in the Cluster that takes writes (`W` and `CLUSTER` are in the primary region). Nothing is deleted yet: the database put aside is the way out of a way back that fails.
   ```
   W=$(kubectl -n $DB get cluster $CLUSTER -o jsonpath='{.status.currentPrimary}')
   test -s registry.dump &&
     kubectl -n $DB exec $W -c postgres -- psql -d postgres -v ON_ERROR_STOP=1 -c "select 1 / (1 - count(*)) as nothing_put_aside_yet from pg_database where datname = 'registry_after'" -c 'alter database registry with allow_connections false' -c "select pg_terminate_backend(pid) from pg_stat_activity where datname = 'registry'" -c 'alter database registry rename to registry_after' &&
     kubectl -n $DB exec -i $W -c postgres -- pg_restore --exit-on-error --create -d postgres < registry.dump &&
     kubectl -n $DB exec $W -c postgres -- psql -d registry -Atc 'select version, dirty from schema_migrations'
   ```
   `division by zero`: `registry_after` is there already, an earlier try got this far, and nothing was changed now. Did that try print `171` and `f` at its end? Then go on. Otherwise its load did not end, also when the schema reads 171: run the first command of the way out below, then this step again.
7. Put the old release back, with the revision of step 2. Helm 3 and Helm 4 both do it, and both copies of the core are started again:
   ```
   helm rollback harbor <revision> -n flux-system
   kubectl -n harbor rollout status deployment/harbor-core --timeout=10m
   kubectl -n harbor rollout status deployment/harbor-jobservice --timeout=10m
   ```
8. The proof: an image that was stored before the upgrade can be pulled, by a node that does not have it or with `crane pull` and an ordinary login, and a new one can be pushed. `bash platform/harbor/tests/upgrade-filled-registry.sh back <state dir>` shows more, where `fill` ran before the upgrade (`HARBOR_URL` and `HARBOR_LOGIN_FILE` as its head says).
9. Only after the proof, remove what is left over, and uncordon the nodes. The database put aside goes first. The command looks into the running `registry` before it drops the other one, and `division by zero` says that it does not hold the old schema: remove nothing then.
   ```
   kubectl -n $DB exec $W -c postgres -- psql -d registry -v ON_ERROR_STOP=1 -c 'select 1 / count(*) as old_schema_is_back from schema_migrations where version = 171 and not dirty' -c 'drop database if exists registry_after'
   ```
   When that ended without an error, in every region of the shared database:
   ```
   kubectl -n $DB delete clusters.postgresql.cnpg.io harbor-before --ignore-not-found
   kubectl -n $DB label backups.postgresql.cnpg.io -l catalyst.openova.io/before-harbor catalyst.openova.io/before-harbor-
   kubectl -n harbor delete configmap -l catalyst.openova.io/before-harbor
   rm -f registry.dump registry.new harbor-before.json
   ```
   The label comes off every Backup, not only off the one you used. An upgrade to the same version within 24 hours would otherwise take a labelled one again instead of a new copy, and the copy of a later try holds the new schema. The Backups themselves stay until their retention ends.
10. Keep the release held until the kit brings a version of `bp-harbor` that repairs the fault: resumed earlier, the engine upgrades to the same version again. Until then no other change of the kit reaches the registry, and a HelmRelease that was not Ready when it was held keeps those waiting that depend on it. Then: `flux resume helmrelease bp-harbor -n flux-system`.

**The way out**, when step 6 or 7 fails: the changed database is still there. Scale both Deployments to 0 as in step 5. The first command opens the database put aside, which fails when there is none; only then it drops the `registry` of the load and gives the other its name back. Then resume, in each region: the engine goes forward to the new version again.

```
kubectl -n $DB exec $W -c postgres -- psql -d postgres -v ON_ERROR_STOP=1 -c 'alter database registry_after with allow_connections true' -c 'drop database if exists registry' -c 'alter database registry_after rename to registry'
```
```
flux resume helmrelease bp-harbor -n flux-system
```

`database "registry_after" does not exist`: step 6 stopped before its rename, or the way out is done already. `registry` is the changed database and nothing was dropped; run only `alter database registry with allow_connections true` in the same way, then resume. `is being accessed by other users`: a core still runs; scale it to 0 and run the command again.

After step 7 the release stands on the old version, and resuming it starts a whole upgrade. Before step 7 the release still says the new one: scale the two Deployments back to the copies they had.

**Times.** The copy may take the upgrade up to 10 minutes; one try of the upgrade ends after 15. Steps 4, 6 and 7 and the way out were rehearsed with the published programs of 2.14.6 and 2.16.0 on a PostgreSQL 16, with a database of 138 MB: the dump took 1 second, step 6 took 2, the old core answered 2 seconds after its start. The return of the release (step 7) was tried on an API server with Helm 3.18 and 4.2: every object was as before the upgrade. The steps have not been walked on an installation yet, so the time of the restore in step 3, and how long the registry is down from step 5 to step 7 there, are not measured.

### 2.44 A machine the Sovereign did not create joins as a worker

An owner's machine, a bare-metal server of another processor architecture for example, works in the cluster as a `MachineWorker` (`docs/adr/0076-a-given-machine-joins-as-a-worker-with-a-secret-that-ends.md`). The machine is enrolled first: it is a Machine of class `host` or `virtual-machine`, reached over SSH, with the platform's login on it.

The machine joins with a secret made for it alone by the controller `join-tokens`: good for two hours, and a new one for each try (`docs/adr/0079-each-region-makes-the-tokens-its-machines-join-with.md`). The cluster does not count how often a secret is used. It serves one join because it is taken back: when the Node of this machine is there, when a run breaks off, when the agent registers no Node within 30 minutes, and when the order goes. Until then, two hours at most, another machine could join with it too. While the state says `NodeOfAnotherMachine` it is not taken back before its own end; section 2.47, step 1, ends it at once, with the id in `status.grant.tokenID` of the `MachineWorker`. It never gets the lasting secret of the cluster's own agents, and nobody puts one there by hand.

**Before the order**

- Ubuntu 22.04 or 24.04 with systemd and cgroup v2, `x86_64` or `aarch64`, at least 2 processors, 3500 MiB of memory and 30 GiB free under `/var/lib`, and never a node of another cluster.
- The machine reaches a server of the cluster on port 6443, the Sovereign's registry, which gives it the installer of K3s as it does to every node, and the release of K3s on `github.com`, which has the program; the nodes and the machine reach each other on the ports of the cluster's network, and with the IP protocol 50 (ESP) where the cluster encrypts with IPsec. The platform opens no firewall for it.
- The cluster encrypts the traffic between its machines, and the machine's kernel can do the same way: WireGuard, or IPsec where the cluster uses that (18.6).
- In a Sovereign of two regions the order stands in the folder of both. Each region has its own SSH authority, and the machine trusts the one of the region it shall work in; the other region says that it cannot log in. A machine that trusts both works in the region that claims it first, and the other says `BelongsToAnotherCluster`.

**Order and remove.** In the console, **Machine operations**, tab **Workers**: add a worker with the name its Node gets and the machine in `machineRef`. The file goes into Git and Flux makes the object. **Remove** there takes the machine out again. Do not delete the object or the Node by hand.

**Which workloads run there.** The Node has the taint `machines.openova.io/joined=true:NoSchedule` and the label `machines.openova.io/joined=<name>`. A workload asks for the machine with both:

```yaml
nodeSelector: {kubernetes.io/arch: arm64, machines.openova.io/joined: <name>}
tolerations: [{key: machines.openova.io/joined, operator: Exists, effect: NoSchedule}]
```

**What the state says** (`kubectl -n catalyst-infra get machineworkers`; the sentence is in the condition `Ready`):

| Phase | Reason | What to do |
|---|---|---|
| Refused | `MachineNotFound`, `MachineNotEnrolled`, `MachineNotEligible` | Enrol the machine, or release it from its quarantine. |
| Refused | `AddressNotAccepted` | The platform checks the address of a given machine before it connects to it. Correct the address of the Machine. |
| Refused | `MachineTaken`, `NodeNameTaken` | Another worker has this machine, or a Node has this name. Remove one, or choose another name. |
| Refused | `SystemNotSupported`, `ArchitectureNotSupported`, `ToolsMissing`, `RoomTooSmall`, `BelongsToAnotherCluster`, `ClusterNotReached`, `RegistryNotReached`, `ReleaseNotReached` | The sentence says what was read. Nothing was changed on the machine. It is read again every 30 minutes. |
| Refused | `EncryptionNotSupported` | The cluster encrypts in a way the machine's kernel has no module for; the sentence names it. Install the package with the kernel's further modules, or start a kernel that has them. |
| Refused | `ClusterNotEncrypted` | The cluster is one machine without encryption. Turn it on there first (18.6). |
| Refused, NotReady | `EncryptionNotUniform` | The named nodes do not say that they encrypt as the cluster does. Look at the network agent on them; during a start it passes by itself. |
| Refused | `RegistryNotLocal` | The Sovereign is not ready to take a machine; nothing on the machine helps. |
| Checking, Joining | `JoinSecretNotAvailable` | The join secret is being made, which takes seconds. When it stays: `kubectl -n machine-ops logs deploy/machine-controller-join-tokens` and the events of the `MachineWorker` say why. |
| Refused | `JoinSecretNotAvailable` | The join secret that was made ends too soon, or not within a day; it was taken back. Compare the clocks of the nodes. It is tried again. |
| Checking, Joining | `Running`, `RunFailed`, `MachineBusy` | Wait: a run that broke off is finished by the next one, ten minutes later. |
| Joining, NotReady | `NodeNotRegistered`, `NodeNotReady`, `NodePartsNotReady`, `NodeOfAnotherMachine` | Read the sentence: it names the parts that are missing. On the machine `journalctl -u k3s-agent`. |
| Removing | `WorkloadsMoving` | A disruption budget holds the named Pods. Give their Application another replica elsewhere; the removal goes on by itself. |
| Removing | `RunFailed` | The machine does not answer or a step failed. It is asked again until a run on it says that nothing is left. "A volume is still mounted at" a path, or a path below `/run/cilium` "is still mounted": the agent is stopped and does not start again, no file on that path and no file of K3s was removed; restart the machine, the removal goes on by itself. "A volume is mounted over another one at" a path: the same, and the containers still run until the restart. |
| Removing | `JoinSecretNotAvailable` | The join secret is being taken back before anything else. It ends by itself at the hour in the sentence, and the removal then goes on. |

**What a removal does:** the Node takes no new Pods, its Pods are evicted, the agent and every file of the cluster go off the machine, the Node and the join secret are deleted, and last the login of the platform goes. A Pod without a controller is not made again elsewhere, and data on a volume that lives on the machine's own disk goes with it: move it first. Kernel state that only a restart clears, packet-filter rules for example, stays until the machine restarts. **Where the cluster encrypts with IPsec, give it a new key after the removal** (18.6): the machine knew the present one.

**A machine that never answers again** keeps its `MachineWorker` in Removing; its Node is gone already. When the machine is destroyed, delete its Machine from the source that lists it: the `MachineWorker` then goes, and nothing was read on the machine. When the Machine is deleted while its Node still answers, the Pods move away first, as their disruption budgets allow; then the Node goes, and the files of the cluster and the login of the platform stay on the machine.

### 2.45 The record of an installation that cannot be wiped any more

A wipe works only with an access to the account the installation was made in. When nothing that the parent kept tells that account any more (the work folder is gone, or its state is there and the file with the installation's values is not), no access can be proved to be the right one and the wipe is refused. The answer begins with the one step that is left: close the record alone.

1. Look in the installation's own account for anything of it: machines, disks, networks, load balancers, addresses, buckets. The parent cannot look there. Whatever stands goes first, by hand: after the closing nothing points to it any more.
2. Close the record. In the console: "Delete record only", beside the refused wipe or in the list of deployments; an installation that was handed over is not in that list, its refused wipe under `/decommission/<id>` offers the step. Or:
   ```
   curl -X DELETE -H "X-Confirm-Sovereign-FQDN: <the installation's domain>" <parent>/api/v1/deployments/<id>
   ```
   Only a sovereign-admin closes the record of an installation that was handed over, and only with its domain in that header.
3. The answer says that nothing was removed at the cloud and whether the name can be used again. The name goes back to the pool of domains as after a wipe.

Refused with 422: the parent can still tell the account (wipe it, with an access to that account), the cloud did not answer (ask again), the domain is missing or another one, or the record is that of the installation you are signed in to, which neither closes nor wipes itself.

A wipe that names another region of the account than the recorded one is refused too. Leave the region out: the record has it.

**What a wipe read before it closed the record.** After the destroy every cloud's adapter lists once more each kind of object that its modules make, the storage buckets among them. The record closes only when each list was read to its end and holds nothing of the installation. The report and the record (`lastReading`) say per cloud which kinds were read, which were not, and what still stands by name:

- "not read" names a list that failed: the installation's record stays. Ask for the wipe again; where the reason is a missing right or a missing access to the object storage, give that first.
- An object that stands is named with its kind. It stays in the record until a wipe reads every kind and finds it gone, and the record cannot be closed by hand while it is named.
- A service that the cloud does not publish at all holds nothing and counts as read.

What was read stays with the parent after the record is closed, in the folder `deleted` beside the records. Images and disk snapshots that were made by hand are not the installation's and are left alone.

### 2.46 An answer of the provisioning service stands still

Alert `ProvisioningAnswerStandsStill`. An event of the provisioning service (an Application is ready, an Organization is removed) has not reached the event bus for more than five minutes. The service keeps its events in a store of its own, the collection `outgoing_events` of its document store, so section 2.41 does not show them. Events of one Organization leave in their order: the later ones of that Organization wait behind the one that is refused, the other Organizations go on. None is lost.

After a refusal the service tries again by itself: after 5, 10, 20 and then always 40 seconds, each pause with up to a quarter more, so never later than 50 seconds. The number of tries and the time of the next one are kept in the collection `outgoing_pauses` and survive a restart. When the connection to the event bus or to the store comes back, everything that waits is tried at once.

1. Read what the last try said. The line names the Organization, the event and the next try:
   ```
   kubectl -n org-services logs deploy/provisioning --since=10m | grep -e 'events of an Organization wait' -e 'the outbox cannot be read' -e 'has not left yet'
   ```
2. `publish ...: no responders` or a timeout: repair the event bus or the path to it. A refusal of the subject: the stream does not carry it. `the outbox cannot be read`, or `the age of the oldest waiting event cannot be read`: the document store does not answer; while nobody can read the age, the alert counts from the last answer.
3. Never delete a row of `outgoing_events` and never set `waiting` by hand: the event would be lost, and the systems that wait for it would stay behind without a sign. A row of `outgoing_pauses` may be deleted: that only makes the next try come earlier, after a restart of the service.
4. The proof: the alert ends by itself when the last waiting event has left.

Alert `ProvisioningAnswersUnwatched`. The service told the age within the last day and has not for five minutes: it does not run, or it does not answer. Look at its pods in `org-services` and at their log. It ends after one day also when nothing was repaired, and it comes for one day after the service was removed on purpose.

A line `the event is given up and does not come again` in the log of a service names an event that was delivered as often as it is allowed to be, without an end. In the provisioning service it is the order or the removal that has to be asked for again. It is written also when the program ended during the last delivery: then the program that runs next writes it, half a minute later.

**Before the provisioning service goes back to an older release,** look for waiting events and let them leave first. An older release does not know all that a waiting row carries, and one from before the outbox does not send it at all:
```
kubectl -n org-services port-forward deploy/provisioning 8084:8084 &
curl -s http://127.0.0.1:8084/metrics | grep '^provisioning_outbox'
```
`0.000` says that no event waits. Anything else is the age in seconds of the oldest one: go through the steps above, and go back only when it is 0. The pauses need no care: an older release does not read them, and a pause that stays behind holds nothing up later.

### 2.47 The join token of the node pools with bounds

The machines of a pool with `minReplicas` and `maxReplicas` join with a token that ends (`docs/adr/0079-each-region-makes-the-tokens-its-machines-join-with.md`). Each region makes its own; run these steps in the cluster of the region. Nothing here touches a machine that runs.

**How it stands:** `kubectl -n catalyst-infra get configmap join-tokens -o jsonpath='{.data.pools\.json}'` shows the id and the end of each living token, when the controller last worked (`seenAt`) and, when something is wrong, `problem`. It holds no token. The page of the worker pools shows the same sentence.

| What you see | What to do |
|---|---|
| `problem` is set, or the event `JoinTokenNotRenewed` | The sentence names the step and the answer. The earlier token stays good until its end, so there are up to eleven hours. `403` or `422`: the rights or the admission rule `machine-join-token-scope` of the chart `bp-machine-operations` are not the ones of its release; reconcile the HelmRelease. |
| `seenAt` is older than 30 minutes | The controller does not run: `kubectl -n machine-ops get pods -l app.kubernetes.io/component=join-tokens`. |
| New machines of a pool do not join, and no `problem` is set | The cloud's start data is old. `kubectl -n catalyst-infra get workspaces.opentofu.m.upbound.io <pool>`: its condition `Synced` says why the last change did not go in. |

**End a token before its time**, when somebody may have seen it:

1. One token by its id: `kubectl -n kube-system delete secret bootstrap-token-<id>`. From then on it opens nothing. When it was the newest, the pools get another one within a minute.
2. Every token of the region, in this order:
   1. `kubectl -n kube-system delete secret -l app.kubernetes.io/managed-by=machine-controller-join-tokens`. This ends the tokens themselves, also when the controller does not run, when its record lost one, and when no pool wants one.
   2. `kubectl -n catalyst-infra delete secret k3s-join-pools`. The pools get a new token within a minute, when the controller runs and a pool with bounds exists.
   3. `kubectl -n kube-system get secret -l app.kubernetes.io/managed-by=machine-controller-join-tokens`. None of the earlier tokens is left: whatever is listed is younger than the first command (column `AGE`). If an earlier one is there, do this step again from its first command.

   The label is on the tokens of the pools and on those of single machines (section 2.44). A machine that is joining at that moment fails its join and gets a new token at its next try.
3. The start data in the cloud gets the new one at the next look of the provider, about ten minutes later. A machine that starts before that does not join; remove it from its group, and the group makes another one.
4. A token lets its bearer become a node, and the end of the token does not end the certificates that were fetched with it. Compare `kubectl get nodes` with the machines of the cloud and with the `MachineWorker` objects. For a Node that no machine of yours belongs to: first shut that machine out of the network, so that it no longer reaches port 6443 of the servers, then delete the Node. A Node that is only deleted can register again with those certificates.

Never write one of these Secrets by hand, and never give a pool the token of `k3s-join`.

### 2.48 A second account of the same cloud: its image and its installation document

For the cloud pack `huawei`. Its regions, zones, machine types and machine images differ between installations of that cloud and between the projects of one of them, so each project an installation stands in has an **installation document**: a cloud profile that is merged over the pack's. The document, and every id in it, stays outside this repository. All names and ids below are made up.

You need: a project of the cloud, a user in it with a key for programs, and a checkout of this repository on a machine that reaches the cloud's addresses.

**1. Bring the machine image into the project.** Every node starts from one image, `spec.compute.image`. It is Ubuntu 22.04 or 24.04 with systemd and cloud-init, takes its first-boot file from the cloud's metadata service, fits on a system disk of 40 GB, and is made for the processor of the machine types of step 2. It holds no key, no password and no name of an installation. One of the two ways:

- *Share it.* In the cloud's console of the project that has the image: Image Management Service, the private image, **Share**, with the project id of the new project. In the new project: the same service, **Images Shared with Me**, **Accept**. The id stays the same. The image must not be deleted where it came from while an installation uses it here.
- *Make it.* In the new project: start a machine from a public Ubuntu image of the cloud, run `sudo cloud-init clean --logs --machine-id` on it, stop it, and choose **Create Image** on it. Or upload the `qcow2` file of the Ubuntu cloud image to a bucket of the project and choose **Create Image** from that file, with a system disk of 40 GB. The project gives it an id of its own.

Wait until the state of the image is *Normal*.

**2. Write the installation document.** Read the values in the console of the new project and write them into a file outside any Git checkout, here `site-b.yaml`:

```yaml
apiVersion: catalyst.openova.io/v1alpha1
kind: CloudProfile
metadata: {name: site-b}            # the name of this installation document
spec:
  extends: huawei
  lifecycle: proven
  api:
    domain: example-cloud.test      # an endpoint is https://<service>.<region>.<domain>
    authURL: ""                     # empty: https://iam.<region>.<domain>/v3
    insecureTLS: false
  network:
    apiCIDRs: ["192.0.2.0/24"]      # the addresses at which the cloud's own API answers
  regions:
    - {code: region-1, label: Region 1, location: Example City, zones: [region-1a], defaultZone: region-1a}
  compute:
    image: 00000000-0000-0000-0000-000000000000
    flavors:                        # every machine type an installation may take, with the cloud's own numbers
      - {name: example.xlarge.8, vcpu: 4, memoryGiB: 32, roles: [control-plane]}
      - {name: example.2xlarge.8, vcpu: 8, memoryGiB: 64, roles: [worker]}
    defaults: {controlPlaneFlavor: example.xlarge.8, workerFlavor: example.2xlarge.8}
  quota: {disks: 400, loadBalancers: 10}
```

- **Networks:** the document names none. An installation makes its own network and subnet in each region; the address ranges come from the request.
- **Zones:** the machines of a region stand in its `defaultZone`; the machine types must be on sale there.
- **Machine types:** the smallest ones a request may take are in `spec.compute.minimumFlavor` of `infra/providers/huawei/profile.yaml`.
- **Registry:** leave `spec.registry` out: the nodes then ask the registry of the parent by its public name. It names a registry mirror of this installation, where there is one, by its `https` address.
- **Quota:** `spec.quota` is for a cloud that does not tell the limit of the disks or of the load balancers. Write the number agreed with the cloud for this project, and leave the block out where the check of step 3 reads both. A limit that is not told and not stated refuses the creation.

**3. Let the check read the project.** Put the key into a file that only you can read, `{"access_key": "", "secret_key": "", "project_id": ""}`, and run from the root of the repository:

```bash
(cd products/catalyst/bootstrap/api && go build -o "$OUT/cloud-tenant-check" ./cmd/cloud-tenant-check)
"$OUT/cloud-tenant-check" -providers infra/providers "$DOCUMENT_FOLDER/site-b.yaml" < "$KEY_FILE"
```

With more than one region in the document add `-region <code>` and run it once for each. It reads only. Every line begins with `there`, `missing` or `not read`, and names the thing and its field of the document: the zone, the image, each machine type with its size, the disk type of the machines, and each quota of which nothing is free. Exit 0: all was read and is there. Exit 1: something is missing or was not read; put it right and run the check again. Exit 2: the document or the key was refused before the check began.

Whether the free quota is enough depends on the size of the installation. The creation adds that up for all its regions before it orders anything, and refuses with each number that is short.

**4. Start one test machine and remove it.** That the image is there does not say that it starts.

1. In the console of the new project start one machine from the image, in the zone and with the smallest machine type of the document, with a system disk of 40 GB of the type `SSD`, in a network of its own, without a public address. Give it this user data:
   ```yaml
   #cloud-config
   runcmd:
     - echo "image-test ready $(. /etc/os-release; echo $VERSION_ID) $(uname -m)" > /dev/console
   ```
2. Within five minutes its console (**Remote Login**) shows `image-test ready`, the version and the processor. Without that line cloud-init did not read the user data, and no node starts from this image: make it again from an Ubuntu cloud image.
3. Delete the machine together with its disk, then the network. Run step 3 once more: the free numbers are the ones from before.

**5. Give both to the parent.**

1. The document, as a ConfigMap of the parent's cluster:
   ```bash
   (cd products/catalyst/bootstrap/api && go build -o "$OUT/cloud-installation" ./cmd/cloud-installation)
   "$OUT/cloud-installation" -providers infra/providers "$DOCUMENT_FOLDER/site-b.yaml" > "$DOCUMENT_FOLDER/site-b.configmap.yaml"
   ```
   Commit the result to the parent's own Git, which is not public.
2. The key, as a named account: into the parent's secret store, with one more entry `installation` that holds the name of the document (`site-b`), and the account's name and entries under `catalystApi.cloudCredentials.clouds.huawei.accounts` (`products/catalyst/chart/values.yaml` says how). A creation then names the account in `cloudAccounts` and brings no key.
3. Delete the file with the key.
**A machine whose Machine was deleted joins again** after its owner ran `/usr/local/bin/k3s-agent-uninstall.sh` on it as root, then removed the folder `/etc/catalyst-worker`, and enrolled it again; until then every order says `BelongsToAnotherCluster`. **When `/var/lib/kubelet` or `/var/lib/rancher/k3s` is itself a link** to another folder, a removal takes the link alone: the owner empties the folder it led to by hand, since the files of the cluster, secrets of Pods among them, are still there.

### 2.49 Will the move of the Organizations succeed

The records of the Organizations and of their members move from the document store into a PostgreSQL database of their own ([decision record 0049](adr/0049-organization-records-change-in-one-postgresql-transaction.md)). A sovereign-admin turns that on (2.50). Until then the service rehearses it: after each start, once it is ready, the Organization service copies every record into that database, compares each copy with its document, and takes all of it back in the same transaction. No record changes, no store is switched, and the service does not wait for it. A rehearsal ends after ten minutes at the latest. Which store the service works on is not the rehearsal's affair: see "Which store holds the Organizations" below.

1. Read the result in the log of the service: one line for each finding, and the end as the last line.
   ```
   kubectl -n org-services logs deploy/organizations --tail=-1 | grep "rehearsal of the move"
   ```
   The same report is the answer of `GET /api/tenant/admin/move-rehearsal` on the marketplace's host, for a request with the token of a sovereign-admin, as the back office there sends it. Both hold ids, names of fields and sums, never a mail address or a name.
2. `result` is the answer, and `reason` says more:

   | `result` | It means | Do |
   |---|---|---|
   | `would_succeed` | every record was copied and found again as it was | nothing; `duration_seconds` is about how long the move will take |
   | `would_fail` | at least one finding has `stops_the_move: true`, or the tables hold records that no move put there | step 3, before the move is turned on |
   | `not_finished` | the database or the documents did not answer, another rehearsal was under way, or the time was over; it says nothing about the move | mend what `reason` names, then step 5 |
   | `not_run` | the service has no database to rehearse in, or the marker says the move was made | see step 4 for the first. For the second nothing, unless `store_in_use` is still `documents`: then step 5 |
   | `running` | it has not ended | read again |

   `store_in_use` is the store this process chose at its start. `store_marked` is what the marker in the new database says: `documents` until the move was made, and empty when it could not be read.
3. `findings` names each kind with its full `count` and the first 100 records by their ids. For each table, `read` is `copied` + `left_out` + `merged` + `failed`.

   | `kind` | Stops the move | It means |
   |---|---|---|
   | `second_row_of_a_person` | no | a person is a member of one Organization twice. The move keeps one row, the owner's, otherwise the newest, because the last act of an administrator counts, and counts the other under `merged`. `id` is the row that came second, `other_id` the one that was there first. If that row's role is not the one meant, set the role on the Team page before the move: it is then set on every row of the person |
   | `refused` | yes | the tables do not take the record as it is; `fields` names what is wrong with it, where that is known |
   | `organization_not_copied` | yes | a member of an Organization that is itself among the findings; settle that one |
   | `different`, `lost`, `rows_too_many` | yes | the copy is not the document. This is a fault of the program or of the database, not of the record: report it with the ids |
   | `without_organization` | no | the Organization of this member does not exist; the move leaves the member out |
   | `came_while_it_ran` | no | created while the rehearsal ran |
   | `owner_added` | no | nobody was the owner of this Organization; the move adds the person who created it |
   | `owner_has_another_role` | no | nobody is the owner, and the person who created it has another role; the move leaves it so |
4. No database: the service gets one on the bundled Cluster, and on the platform's own shared instance (`orgPostgres.cluster.enabled: false` with `orgPostgres.externalHost` in namespace `orgPostgres.sharedNamespace`). A server elsewhere gives it no login, so nothing is rehearsed there.
5. To rehearse again, restart the service: `kubectl -n org-services rollout restart deploy/organizations`.
6. Each rehearsal writes the records into the database's log before it takes them back, so they pass through its archive too. They stay there as long as the archive keeps its log.

**Which store holds the Organizations.** The marker of a finished move, the one row of the table `organizations_moved` in the new database, says it. The service reads it once, at each start, before it serves: with the marker it works on PostgreSQL, without it on the documents. Only the move writes the marker (2.50), so without it an installation stays on the documents. Its log says `the store of the organizations is chosen`, with `store_in_use`. A process that began on the documents before the move is refused its next write; it then ends, and its next start works on PostgreSQL.

The service never guesses. Where it has a connection to the new database, it does not start before that database has said which store is true. It asks again with a growing pause for ten minutes in all, not Ready and without a restart, then ends with `the service does not start`, and the pod begins again. The sentence names the cause:

| The log says | Do |
|---|---|
| no connection, no answer, or no login | bring the database of step 4 back; the service then starts by itself |
| `a move of the organizations is under way` | wait for its end, ten minutes at most |
| `is not in the form this release knows` | a later release made this marker. Go back to that release. Never change or delete the table |
| `the tables are not there` | the marker is there and the records are not. Restore the database; never delete the marker to get the service up, because the documents are an old state from the move on |
| `is configured in part only` | the environment of the Deployment is not as the chart renders it: reconcile the release |

### 2.50 Moving the Organizations into their own database

The value `orgPostgres.moveOrganizations: true` of the platform chart makes the move at the next start of the Organization service, in its init container `move-organizations`, before the service serves. It is off unless you set it. **There is no way back to the documents**: from the move on they are an old state, a fault is repaired forward, and turning the value off again undoes nothing.

Before you turn it on, all of this is true:

1. The installation has run the release that knows both stores, the one with the rehearsal, before this upgrade. The kit rolls a failed upgrade back by itself, and it must lead to an image that reads the marker. An older image shows the state at the move and is refused every change.
2. The rehearsal (2.49) says `would_succeed` on this installation, and its `duration_seconds` is far below ten minutes, the limit of the move.
3. A backup of the database cluster that holds both stores was restored once into a new cluster, and the service started on it and found no difference.
4. A fresh backup was completed after the last upgrade and before the move. It is there against damage; restoring it gives up every change since.

Nobody can change an Organization while the move runs: a change is refused with the sentence `are being moved`, and nothing of it is written. The storefront's Organization pages do not answer until the service serves again: about the duration of the rehearsal.

Read the result in the log of the init container:
```
kubectl -n org-services logs deploy/organizations -c move-organizations --tail=-1
```

| The log says | It means | Do |
|---|---|---|
| `the move of the organizations` with `result` `moved` | PostgreSQL is the store | look for `store_in_use` `tables` in the log of the service |
| `result` `not_moved`, then `was taken back whole` | nothing changed, the service runs on the documents; `reason` and `findings` say why, as in 2.49 | settle it, then restart the service: each start tries again |
| `are closed and the move has not come to its end` | it stopped between its two commits. Neither store takes changes, and no record is lost | nothing: the next start goes on and ends it, also with the value off. If it stays, `reason` names what stands in the way |
| `no longer gives the service its connection` | the Organizations have moved, and the connection to their database was taken out of the chart's values | give it back: `orgPostgres.cluster.enabled: true`, or `orgPostgres.externalHost` on a shared instance in the namespace `orgPostgres.sharedNamespace` |
| `the database that this installation names does not hold them` | the move has ended, and the database in the values has no marker of it: it is another one, or it was made again empty. The service does not start, and nothing was copied | name the right database: `orgPostgres.organizationsDatabase`, and the instance under `orgPostgres`. If the values are right, its content is lost: restore it from its backup |
| `gave no answer that can be used`, `does not answer` | a database is not there, or the marker has an unknown form. The start waited ten minutes, or ended at once at such a marker; the Pod begins again | as in 2.49, "Which store holds the Organizations" |

**After the move.** The two old tables refuse every write, of every release, with a sentence that says so. The CronJob `organizations-erase-old-documents` erases every hour the old documents of Organizations that were deleted and of members who were removed, and is the one writer that the refusal lets through. The rest of the old documents goes one release later. The events of the Organizations now leave through the outbox of their database: 2.41 is its alert.

**A restored backup.** A backup holds both databases at one moment, so it also holds the truth about the store. One from before the move brings back the documents as the store and no marker; one from after it brings back marker, tables and refusal. Restore the cluster whole.

**One of the two databases alone.** The old tables keep a sign that the move has ended, and a backup carries it. With the sign there, a start that finds the database of the Organizations without its marker, empty or another one, ends with the sentence in the table, with the value on or off. It never copies the old documents again, because they miss every change since the move. So carry the Organizations over to another instance first, with their marker (the table `organizations_moved`), and change the values afterwards. Old documents that were restored alone get the refusal and the sign back at the next start.

### 2.51 A cloud differs from what the Sovereign declares

After the cutover the Sovereign plans each of its clouds by itself, every three hours, on that cloud's own state with the key in use (CronJob `catalyst/cloud-watch`, command `sovereign-ops watch-clouds`). It applies nothing and writes no state. The console shows what it found under Settings, Cloud credentials, "Changes at your clouds", to a session of tier owner. The same record is the ConfigMap `catalyst/cloud-watch`, one key for each cloud: `first`, then the name of each further cloud group.

```
kubectl -n catalyst get configmap cloud-watch -o json | jq -r '.data[]' | jq .
```

**`CloudDiffers`: something differs from what the Sovereign declares, or changed at the cloud since the first look.** `changes` names each resource and what an apply would do to it, `changed in place` included. `changed at the cloud since the last apply: ingress` names the attributes that somebody changed there. With `left as it now is` in front an apply would not take it back: a port opened in a firewall is one, because the Sovereign declares nothing against it.

**When the watch begins.** With the first plan that would change nothing (`watchedSince`). Without it the watch has not begun: something declared is not applied, and no owner accepted that it waits (step 5). What already stood otherwise at the cloud is taken from the very first plan, also from one that holds such a change, and listed once: `begins[].stood` names the resources and their attributes, and the console shows them as "Already changed at the cloud at the first look". Compare each firewall and route table it names with the cloud itself once: the list shows the same names with and without a port that was open before. Some entries are the Sovereign's own: a firewall whose rules were made after it, a route table whose routes were. After that only what is new or other is a difference. The record holds a print of each value, never the value.

**An apply does not end a difference.** An apply takes a change made by hand into the state: the port stays open and no plan lists it again. So the watch keeps it. It reads `left as it now is, and an apply took the change at the cloud into the state: ingress`, and `CloudDiffers` stays on until an owner accepts it (step 5), also when somebody has closed the port since. This is a latched alarm with an acknowledgement: the cloud alone cannot end it. An attribute that the apply itself put back is not kept. The watch of what comes later begins again with the new state.

**Before a planned change of a cloud** (a release that changes its module, a new input) plan it at once (step 4) and read the answer. A change that somebody made after the last look and that the apply takes into the state is otherwise named nowhere.

1. Compare `revision` with the release that runs. After a release that changes the module of a cloud, the resources that the release changes show here until the change is applied, or until an owner accepts that it waits (step 5). Anything else was done beside the Sovereign.
2. Find in the cloud's own audit log who changed the named resource, and when.
3. Take the change back at the cloud, or declare it. For the first cloud a declared change is applied as a planned change of the base, and the apply ends the difference. A further cloud has no Workspace, so nothing applies a change there: take back at the cloud what was done by hand, and accept with step 5 what a release declares. A change made by hand that may stay is accepted with step 5 too.
4. **Plan at once.** The cloud is planned again within an hour and a half. To plan it now, set `checkedAt` back and start a run. Everything else in the entry stays, so a port that is still open is still named:
   ```
   CLOUD=first
   kubectl -n catalyst get configmap cloud-watch -o json | jq --arg c "$CLOUD" '{data: {($c): (.data[$c] | fromjson | .checkedAt = "2000-01-01T00:00:00Z" | tojson)}}' > entry.json
   kubectl -n catalyst patch configmap cloud-watch --type merge --patch-file entry.json
   JOB=cloud-watch-$(date +%s)
   kubectl -n catalyst create job --from=cronjob/cloud-watch "$JOB"
   kubectl -n catalyst logs -f --pod-running-timeout=5m "job/$JOB"
   kubectl -n catalyst delete job "$JOB"
   ```
   Each run has a name of its own, so a second one is never refused as already existing. Delete the Job after its end, as above.
5. **Accept what the record names.** Only for changes that may stay as they are. Write the name of the owner who accepts them into the entry, and start a run as in step 4:
   ```
   kubectl -n catalyst get configmap cloud-watch -o json | jq --arg c "$CLOUD" --arg by "<name of the owner>" '{data: {($c): (.data[$c] | fromjson | .accept = {by: $by} | tojson)}}' > entry.json
   kubectl -n catalyst patch configmap cloud-watch --type merge --patch-file entry.json
   ```
   The run moves these changes to `accepted`, with the name and the time; the last 20 acceptances stay there. Read `changes` in `entry.json` first: these are the ones it accepts, and nothing newer. Another value of the same attribute is a difference again. Without a name nothing is accepted.

   **The name is typed text and no proof of who accepted.** Nothing checks it, and the platform switches on no audit log of the API server that would tell who wrote it. Who may accept is whoever may write this ConfigMap: with `kubectl`, every identity that may patch ConfigMaps in the namespace `catalyst`, so whoever holds the cluster's administrator login, and by their rights the service accounts of this watch and of the API. The console cannot: the object belongs to a Flux Kustomization, and the resource browser refuses to write it with `managed-by-git`, to an owner too. So write the real name, and keep the reason where you keep your own decisions.

   A change that an apply would make is accepted as one that waits. `CloudDiffers` ends and the watch begins, but the change stays named: in `begins[].waits`, in the run's own line, and in the console as "Declared and not applied, accepted by an owner". It is a difference again when the apply would change something else, when the declaration went away and comes back, and after an apply of that state that left it. When `more` is set, `waiting` in the entry names all of these.

Do not delete the entry of a cloud that is still in the list: that also deletes the begin and the differences, and an open port then reads as "no change".

**`CloudNotKnown`: for four hours the Sovereign could not say whether that cloud differs.** `reason` says why: a key that the cloud refuses, a state that another program wrote during the plan, a state that the Sovereign has not taken over, or a last plan older than nine hours. For the last one read the last Job of the CronJob. `AccessDenied` with the name of a right means that the cloud key in use may not read one of the resources: give the key's identity that right at the cloud (`infra/providers/<cloud>/README.md` lists what it needs), and the next plan ends the state. On AWS `iam:ListAttachedUserPolicies` and `iam:ListUserPolicies` are two that a key made for an earlier release can lack. Not known never counts as no change.

A cloud that leaves the Sovereign's list of clouds keeps its entry: `reason` and `leftAt` say since when nobody watches it, and `lastDifference` what was last seen there. If the list lost it by mistake, put it back; the next run plans it and begins a new watch. If the cloud was given up on purpose, delete its key of the record, and the alert ends: `kubectl -n catalyst patch configmap cloud-watch --type merge -p '{"data":{"<name of the cloud>":null}}'`.

What the watch does not tell:

- A resource the Sovereign did not create is not seen: a new machine, a new firewall, a new bucket beside its own.
- Of a resource the Sovereign created, every attribute is compared that a module could set, also one that its module does not set or is told to ignore. An attribute that only the cloud sets (a time, a status, a counter) is not, because it moves by itself. Each provider's own schema says which is which; the few exceptions stand in `spec.watch` of `infra/providers/<cloud>/pack.yaml`.

  | Changed by hand | AWS | Huawei Cloud | Hetzner |
  |---|---|---|---|
  | A rule added to a firewall of the Sovereign | seen | seen (exception) | seen |
  | A route added to a network of the Sovereign | seen, but not one to a machine for a /24 of the pods' ranges: the cloud controller writes those | seen (exception) for the network's own table, not for a further route table | not seen |
  | A policy attached to a role of the Sovereign | seen | the Sovereign creates no role | no roles |
  | A policy attached to the user of the Sovereign's bucket key, or written into it | seen, once the two lists below are applied | no such user | no such user |
  | A policy on a bucket of the Sovereign | seen | seen | seen |
  | A machine stopped | seen (exception) | seen (exception) | seen (exception) |
  | A tag or label | seen | seen | seen |
  | A volume attached to a machine | not seen, the storage driver does it all the time | not seen | not seen |

  The AWS column was tried with its real provider against a stand-in for the cloud, but for the bucket; the rest follows from the providers' schemas. Nodes that a node pool or an autoscaler made are not among these resources.
- The policies of the bucket key's user on AWS are two resources of the module, `aws_iam_user_policy_attachments_exclusive.obj` and `aws_iam_user_policies_exclusive.obj`. An apply takes a policy that somebody added away again. A cloud that an earlier release made does not have them yet: both are named as `created` and the cloud differs, until an apply makes them (the first cloud) or an owner accepts that they wait (step 5; a further cloud has no other way). **Until they are applied a policy added to that user is not seen**, before the acceptance and after it: look at the user in the cloud's own console. **Look at the user BEFORE the first apply: it takes away whatever was added to that user and names none of it.** Before the hand-over an apply has to come first, because the take-over and the zero-change check refuse a plan that creates something. A second access key that somebody makes for that user is not seen on any installation.
- The order of a list is not compared. A change that stood at the begin, is taken back and comes again with the same value is no difference.
- After a release with another version of a provider an attribute may be read for the first time and show as a difference. Step 5 above accepts it.
- The bootstrap unit of the first cloud is not planned here: its managed Workspace puts a change back by itself.
- A change that is made and taken back between two plans is not seen. One that a plan saw stays in `lastDifference` after it is gone.

### 2.52 A region or a node added after the hand-over

An independent Sovereign grows without its parent. The first machine of a region added after the cutover, and each node that joins a pool, ask the Sovereign's own registry alone: for the k3s program, the charts and manifests of the first boot, and every image. They log in with the account the Sovereign made in that registry for pulling.

**Where the login stands.** In the inputs of the base Workspace: the password in the secret inputs (`harbor_robot_token`, `ghcr_pull_token`), the user as `REGISTRY_PULL_USER` in the `variables` document of `sovereign-base-inputs.yaml`. The user is there only while the password beside it is the own registry's. The cutover writes both and takes every value of the parent out of these inputs.

**A Sovereign that was cut over by an earlier release** gets the same after its upgrade, without a hand: the CronJob `cloud-key-replacement` runs every ten minutes and its step corrects the inputs; the login reaches them within two hours. It also writes the login into the bootstrap Secret of every region. If its line says `NOT confirmed in <region>`, the first region holds no kubeconfig of that region; the other regions have the login, and the job tries that one again at each run. Until then the API refuses a new region.

**Who can add a region:** every independent Sovereign, also one that began with one region. The added region gets a registry of its own, whatever layout the others have ([ADR-0086](adr/0086-the-registry-of-an-added-region-is-filled-from-the-writer-region.md)).

**How its registry is filled.** It begins empty. Until it holds the whole running release, the region's nodes and Pods pull from the registry of the writer region. `release-sync` runs there every ten minutes, copies the release from the writer region, reads every artifact back by its digest and then writes the mark. Only then are the nodes and Pods led to the region's own registry. Nobody starts any of this. With the added region's kubeconfig:

- `kubectl -n flux-system get configmap registry-filled -o yaml`: `filled: true` under `values.yaml` is the mark; `{}` means that the region still pulls from the writer region.
- The log of the newest Job of the CronJob `release-sync` in `flux-system` says why there is no mark yet: the gateway has no address, the own registry does not answer, or the artifact that is not copied. A cut copy goes on at the next run.
- Keep the writer region up until the mark is there.

**What a second region of a Sovereign that began with one does not bring:** the first region's databases and Git server are not replicated to it by adding it, and the two clusters are not connected by a mesh. It is a cluster of its own with the platform on it.

**When the writer region's pull login is made anew, or the writer moves,** the login in an added region whose kubeconfig the first region does not hold stays the old one. What the region already has keeps working; `release-sync` there fails at the next release and names the refused login. Write the new login into the region's pull Secret in `flux-system` (`REGISTRY_PULL_SECRET` of its variables document, `ghcr-pull` unless it says otherwise).

| The API answers 409 | Meaning | What to do |
|---|---|---|
| `login-not-ready` | The base inputs do not hold the own registry's login yet: after an upgrade, or while its account is made anew | Wait up to two hours. Still refused: read the log of the last Job of `cloud-key-replacement` |
| `k3s-not-copied` | The own registry does not hold the k3s the change needs. A new region, a new or larger node pool and a Kubernetes upgrade ask for it; nothing was changed | Upgrade the Sovereign to a release whose k3s is the version the answer names: a release brings its k3s with it. Then ask again |
| `no-secondary` | The Sovereign has more than one region and no variables document says `SOVEREIGN_REGION_ROLE: secondary`. The document of a new region is made from such a one | Put the role right in the Sovereign's repository, then ask again |
| `mesh-name-taken` | The code of the new region gives the ClusterMesh name another region has. On some clouds the name leaves out digits, so two codes that differ only in digits give one name | Choose another code |
| `version-not-ready` | After a Kubernetes upgrade the base inputs still name the version before it | Wait up to two hours: the same CronJob writes the version of `K3S_VERSION` into the inputs |
| `node-content-too-old` | The cloud boots its control planes from a machine image, and the pinned image's first boot still asks addresses outside the Sovereign | Build the image of the named node content in the Sovereign's own account (module `node-image` of the pack), write its digest and version into `node_content_digest` and `node_content_version` of the base inputs |

A node pool is refused by its own plan in the same case (its Workspace is not Synced and names the missing value); its next reconcile after the login is there makes the node. On AWS a pool also needs the fact `pool_files`. A base that an earlier release applied does not give it; one more apply of the base does, as adding a region does.

**What a machine does while the own registry does not answer:** it waits and asks again every 15 seconds. It never asks the parent or a public address. The serial console of the machine, or `/var/log/cloud-init-output.log` on it, says what it waits for:

- a control plane: `oci_fetch: <artifact>:<tag>: the own registry does not serve it yet`; from a machine image: the program's line with the artifact it waits for;
- a worker: `own registry <host> does not give k3s <tag>`.

If the tag is one the own registry never had, waiting does not help: upgrade the Sovereign to a release that brings this k3s. `k3s_version` in the base inputs follows `K3S_VERSION` of the region's variables document; do not change it by hand.

**Which document a machine booted.** A control plane logs one line, `first-boot document: release <version>, consume <origin or local>, sha256 <digest>`. Compare the digest with the machine's user data (on a cloud whose control plane boots from a machine image: with the document that image reads). `consume origin` on a machine made after the cutover means that it was rendered from inputs of an earlier time.

**Machines that stand already** are not changed by any of this: no pack replaces a machine because its inputs changed. They follow the switch of their registry file that the cutover made. A machine that is replaced gets the new first boot.

**Proof on an installation:** add a region and one node to a pool, then read on each new machine `journalctl -u k3s -u k3s-agent | grep -i pull` and `/var/log/cloud-init-output.log`: the own registry or a neighbouring node, no other host.

### 2.53 Bringing an Organization's database back from its backup

Every database of an Organization archives its changes and takes a base backup once a day into a bucket of its own ([ADR-0083](adr/0083-the-platform-orders-the-backup-of-every-database-of-an-organization.md)). This section restores one into a new, empty Cluster beside the running one. Nothing of the running database is changed.

| Database | Release | Cluster | Login |
|---|---|---|---|
| An Application's own | the Application's name | as `kubectl -n <namespace> get cluster` lists it | Secret `<release>-backup-store` |
| The Organization's agent runtime | `bp-kagent` | `bp-kagent-postgres` | Secret `bp-kagent-backup-store` |

1. **Is there a backup?** The Cluster's condition `ContinuousArchiving` is `True` and one backup is completed:
   ```
   kubectl -n <namespace> get cluster <cluster> -o jsonpath='{.status.conditions[?(@.type=="ContinuousArchiving")].status}{"\n"}{.spec.imageName}{"\n"}{.spec.storage.size}{"\n"}'
   kubectl -n <namespace> get backups
   ```
   No `spec.backup` at all: the database has no order. An Application gets one with its next update. Then `kubectl -n <namespace> get application <release> -o yaml` shows the binding `backup` under `spec.parameters.bindings`; its notice says when the bucket lies inside this cluster. Where the Sovereign offers no object storage there is no binding and no backup: the alert `DatabaseWithoutBackup` names the database, an hour after its install and for as long as it has none. The log of the API says it once, at the install or the update (`an Application runs without a binding its Blueprint orders`). Give the Sovereign an object store, then update the Application.
   A website or a workflow engine whose values named a bucket of their own keeps it: `database.backup` and `catalystOverlay.cnpg.backup` are read on, and the platform orders nothing there.
2. **Which archive?** One key per life of the database; the value is the `destinationPath`:
   ```
   kubectl -n <namespace> get configmap <cluster>-archives -o yaml
   kubectl -n <namespace> get secret <release>-backup-store -o jsonpath='{.data.endpoint}' | base64 -d
   ```
3. **Restore into an empty Cluster.** The image and the size are those of step 1; `database` and `owner` are those of the running Cluster (`spec.bootstrap.initdb`). `targetTime` is optional; without it the restore goes to the last archived change. Never give the restored Cluster a `backup` section with the archive it reads from.
   ```yaml
   apiVersion: postgresql.cnpg.io/v1
   kind: Cluster
   metadata: {name: <cluster>-restored, namespace: <namespace>}
   spec:
     instances: 1
     imageName: <image>
     storage: {size: <size>}
     env:
       - {name: AWS_REQUEST_CHECKSUM_CALCULATION, value: when_required}
       - {name: AWS_RESPONSE_CHECKSUM_VALIDATION, value: when_required}
     bootstrap:
       recovery:
         source: archive
         database: <database>
         owner: <owner>
         recoveryTarget: {targetTime: "<YYYY-MM-DD HH:MM:SS+00>"}
     externalClusters:
       - name: archive
         barmanObjectStore:
           destinationPath: <destinationPath>
           serverName: <archive>
           endpointURL: <endpoint>
           s3Credentials:
             accessKeyId: {name: <release>-backup-store, key: s3-access-key}
             secretAccessKey: {name: <release>-backup-store, key: s3-secret-key}
             region: {name: <release>-backup-store, key: s3-region}
   ```
4. **Read a known row** in it, one that you know from before the time you chose: `kubectl -n <namespace> exec <cluster>-restored-1 -c postgres -- psql -d <database> -c "<query>"`. A Cluster that is ready proves nothing about its content.
5. **Use it or remove it.** To bring single rows back, dump them from the restored Cluster into the running one. Delete the restored Cluster afterwards; its volume goes with it, the archive stays.

A Pod of the restore that cannot reach the store: the policy `allow-database-archive` of the namespace opens the way for Pods with the label `cnpg.io/cluster`. An Application that has been removed: §2.38.

### 2.54 The object store runs out of places

Alert `ObjectStorePlacesLow`: more than four of five places for volumes are taken. When none is left, a new bucket accepts no object, a new database has no backup, and a full volume gets no successor. Reading goes on.

What takes a place: each bucket one at its first write, and one more for each 30 GB. A place costs no disk until it is written.

| What | Places |
|---|---|
| The platform's own buckets | about 20 |
| One Application with a database (its archive) | 1 |
| An Organization with the agent runtime, one website and one workflow engine | 3 |
| Shipped: 3 servers with 100 each, or 1 server with 300 on a given machine | 300 |

So the shipped number holds 80 such Organizations and keeps 40 places for their growth. An Organization that installs more databases takes one more for each.

1. **How many are taken?** In Grafana, over the metrics store: `sum(SeaweedFS_volumeServer_volumes{type="volume"})` of `sum(SeaweedFS_volumeServer_max_volumes)`; by bucket: `sum by (collection) (SeaweedFS_volumeServer_volumes)`.
2. **Is it the number or the disk?** A server takes no new volume either when its disk is nearly full, whatever the number says: `kubectl -n seaweedfs exec seaweedfs-volume-0 -- df -h /data`. A full disk needs a larger disk, not more places.
3. **Raise the number** in the Sovereign's own Git repository: `SEAWEEDFS_VOLUMES_PER_SERVER` under `spec.postBuild.substitute` of the Kustomization that applies the bootstrap kit (slot 18 reads it; the default is 100, and a value there wins over the one of the provider pack). It counts for each server; `SEAWEEDFS_VOLUME_SERVERS` says how many there are. 200 for three servers doubles the store. The number is never lowered under the places that are taken.
4. Flux applies it, and the volume servers restart one after another. A bucket whose volume lies on the one that restarts does not answer for that moment; an archive tries again by itself.
5. **Done** when `sum(SeaweedFS_volumeServer_max_volumes)` shows the new number. The alert ends by itself.

The store was full before anybody looked: the Job that makes the bucket of an Application fails with `the object store has no place for volumes left (SEAWEEDFS_VOLUMES_PER_SERVER)`. Raise the number; the Job tries again by itself, within five minutes.

## §3 — Blueprint authoring

How to author a **Blueprint** for Catalyst — the unified unit of installable software (replaces what was previously called "module" + "template"). Defer to [`GLOSSARY.md`](GLOSSARY.md) for terminology and [`ARCHITECTURE.md`](ARCHITECTURE.md) for the broader model.

The end-to-end path from a source folder to a marketplace card that Flux can install:

```mermaid
flowchart LR
  Src["Source folder<br/>platform/name/ or products/name/"] --> BY["blueprint.yaml<br/>CRD: card · configSchema · placement · depends"]
  Src --> CH["chart/ umbrella<br/>Chart.yaml + values + templates"]
  BY --> CI["blueprint-release CI<br/>helm dependency build · guards"]
  CH --> CI
  CI --> Sign["cosign sign + Syft SBOM"]
  Sign --> OCI["Publish OCI<br/>ghcr.io/openova-io/bp-name:semver"]
  OCI --> Mirror["Gitea catalog mirror<br/>per-Sovereign, default daily"]
  Mirror --> Flux["Flux HelmRelease installs<br/>as an Application"]
  Flux --> Card["One marketplace card<br/>when visibility: listed"]
```

### 3.1 What a Blueprint is

A Blueprint is:

- A **source location** (one of three Gitea-Org-scoped places, all using identical Blueprint shape):
  - **Public Blueprints**: `platform/<name>/` or `products/<name>/` in `github.com/openova-io/openova` (this repository). Per-Blueprint isolation is provided by CI fan-out — each folder publishes its own signed OCI artifact. Visible to every Sovereign via the `catalog` Gitea Org mirror.
  - **Sovereign-curated private Blueprints**: a Gitea Repo under the `catalog-sovereign` Gitea Org on a Sovereign. Authored by the Sovereign owner, visible to every Catalyst Organization on that Sovereign without being public upstream.
  - **Org-private Blueprints**: a directory inside `gitea.<location-code>.<sovereign-domain>/<org>/shared-blueprints/bp-<name>/`. Visible only within that Org.
- A **CRD manifest** (`blueprint.yaml`) declaring its identity, configSchema, placementSchema, dependencies, manifest pointers
- A **set of manifests** (Helm chart, Kustomize base + overlays, or raw YAML) applied when the Blueprint is installed as an Application
- A **set of Crossplane Compositions** (optional) for any non-Kubernetes resources
- A **CI pipeline** that signs the artifact (cosign), generates SBOM (Syft), publishes to `ghcr.io/openova-io/bp-<name>:<semver>`

One Blueprint = one card in the marketplace (when `visibility: listed`).

### 3.2 Folder layout

```
platform/<name>/                 ← OR products/<name>/ for composite Blueprints
├── blueprint.yaml               ← the Blueprint CRD manifest
├── README.md
├── chart/                       ← Helm chart (preferred)
│   ├── Chart.yaml
│   ├── values.yaml
│   └── templates/
│   OR
├── manifests/                   ← Kustomize base + overlays
├── compositions/                ← (optional) Crossplane Compositions
├── card/                        ← marketplace presentation
└── tests/                       ← acceptance tests
```

CI workflow lives once at the monorepo root (`.github/workflows/blueprint-release.yaml`) with path-based matrix builds.

### 3.3 Blueprint CRD

Annotated example for `bp-wordpress`:

```yaml
apiVersion: catalyst.openova.io/v1alpha1
kind: Blueprint
metadata:
  name: bp-wordpress
  version: 1.3.0
spec:
  card:
    title: WordPress
    tagline: Self-hosted CMS
    category: cms
    icon: ./card/icon.svg
  visibility: listed                   # listed | unlisted | private
  owner:
    team: apps
    contact: apps@openova.io
  configSchema:                        # JSON Schema; drives console form
    type: object
    required: [domain, adminEmail]
    properties:
      domain: { type: string, format: hostname }
      adminEmail: { type: string, format: email }
      replicas: { type: integer, default: 2, minimum: 1, maximum: 20 }
  placementSchema:
    modes: [single-region, active-active, active-hotstandby]
    minRegions: 1
    maxRegions: 5
  depends:
    - blueprint: bp-postgres
      version: ^1.4
      alias: db
      when: "{{ .config.postgres.mode == 'embedded' }}"
  manifests:
    source:
      kind: HelmChart
      ref: openova-catalog   # the NAME of a HelmRepository; omit for the catalog's own
  upgrades:
    from: [ 1.2.x, 1.1.x ]
    blocks: [ 1.0.x ]
  rotation:
    - kind: oauth-client-secret
      name: wp-keycloak-client
      ttl: 90d
  observability:
    metrics: prometheus
    logs: stdout
    traces: otlp
```

### 3.4 configSchema design

The console form is generated from `configSchema` — never hand-written. JSON Schema features supported: `type`, `format`, `default`, `enum`, `minimum`, `maximum`, `oneOf`/`anyOf`, `dependencies`, and `x-catalyst-ui-hint` for non-trivial widgets (`password`, `domain-picker`, `application-ref`).

The form shows what a customer sets, and nothing else. Give each such setting a `title`, a `default` equal to the chart's value and its limits; the form writes the limits of a number under the field, and a `pattern` needs a `description` that says in words what it allows, because the refusal of the order repeats it. A setting that the platform fills carries `x-catalyst-ui-hint: hidden`: the form leaves it out, and the API still checks it. The API refuses a value beyond a limit with a sentence made of the title, the limit and the value (`core/controllers/pkg/validate`), so the form is a help and never the boundary.

The schema names every setting an installer may use. A setting it does not name is refused by its name, in the console and over Git alike, and a Blueprint without a schema offers none. An object that takes names of the installer's own choice, such as labels, says so and says why; the guard `blueprint-settings` is red for an object that leaves the question open:

```yaml
podLabels:
  type: object
  additionalProperties: {type: string}
  x-catalyst-open-keys: "labels are the installer's own"
```

An agent whose token is limited to a project (`docs/contracts/model-contract.md` section 2.4) sets the number of instances: an integer that this schema declares under `properties` with the name `replicas` or `instances`. Any other parameter, of whatever type, opens to it with the extension key on that very property:

```yaml
properties:
  siteTitle:
    type: string
    x-catalyst-agent-settable: true
```

Set the key only where no template of the chart makes a name, a namespace, a host, a reference, a service account or a manifest of the value, and where the value decides nothing that a person of the Organization decides: the agent writes into it whatever the schema allows. The key counts for an Application once it runs a version whose schema has it. `x-catalyst-agent-settable: false` closes a count of instances to it. A property called `enabled` is closed to it everywhere, whatever the schema says. Each marked parameter is listed with its reason in `products/catalyst/bootstrap/api/internal/agentproject/parameters_test.go`.

Such an agent installs only a Blueprint that opens itself to it, and only while it is listed:

```yaml
spec:
  visibility: listed
  agentInstallable: true
```

Set the field only when every object of the chart lies in the release's own namespace and is called after the Application (its name, or its name and a hyphen first), and when the chart holds no Namespace, no cluster-wide role, no resource definition, no webhook, no Pod with access to its host, no `NodePort` or `LoadBalancer` Service and no route without a host. Flux gives a release every live object of a name it renders, and removes it with the release. The releases of an Application that carries the mark of a project set `disableTakeOwnership` and fail instead; that does not cover the objects of a chart's hooks, so the names stay the first condition. The proof is a test of the chart, `chart/tests/agent-installable.sh`, that runs `scripts/check-agent-installable.sh` with the values catalyst-api sets for an install; without it, with one Application per Organization, or with a public address that is not `{{.AppName}}.`, the tests of catalyst-api refuse the field. Write it into the Blueprint and into the catalog seed. It holds for the version the Blueprint in the cluster carries: the agent installs no other version that the catalog serves.

### 3.4a A chart that renders a CNPG Cluster: `databaseClusters`

The application-controller fences the releases of one Organization from each other. A release reaches only the databases it owns, and CNPG labels a database pod with the Cluster name, not with the release. So the Blueprint states how its chart names its Clusters, in `spec.manifests.databaseClusters`:

```yaml
manifests:
  chart: bp-postgres
  databaseClusters:
    value: instance.name          # the chart value that names the Cluster
    default: postgres             # the name when that value is empty
    suffixes: ["", "-replica"]    # one Cluster per ending
    truncate: 63                  # the chart cuts a name with an ending here
```

A chart that builds the name with its fullname helper states `fullname: { name: <chart name>, overridable: <true when it takes fullnameOverride> }`. A chart that names the Cluster after the Application states `applicationSuffix`; one that names a Cluster per region states `regionNames`, the path of its map region to name. The CRD describes every field. A test fails when a chart of this repository renders a Cluster and its Blueprint has no declaration, or the other way round. A Blueprint without the declaration is fenced by what the cluster shows: its Clusters are read live, so the first start of its pods waits for that read.

### 3.4b A product that works with code: its client at the Git server

This ships switched off, and a declaration then does nothing. It runs only with `controllers.organization.gitClients.enabled` of `bp-catalyst-platform` and `gitClients.enabled` of `bp-openbao` both `true`. Do not switch it on before each workspace has a machine user with write on one repository: [`SECURITY.md`](SECURITY.md) §5.5 says why, and how a consent is revoked.

A product that lets each person connect to the Organization's Git server declares one ConfigMap in its release, in the Organization's namespace, next to the one that declares its sign-in client. The declaration is the same in every region the product runs in:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: workspace-git
  labels: { git.openova.io/app-registration: "true" }
data:
  client.json: |
    {"name": "Workspace",
     "redirectUri": "https://<the product's host>/<its callback path>",
     "scopes": ["openid", "read:user", "write:repository"],
     "serviceAccount": "workspace"}
```

| Field | Rule |
|---|---|
| `name` | What the consent page shows, 1 to 60 letters, digits, spaces, dots and hyphens. The page adds the owner in brackets |
| `redirectUri` | One exact `https` address, without a wildcard, a fragment or user information. The Git server returns to no other address |
| `scopes` | One or more of `openid`, `profile`, `email`, `read:user`, `read:organization`, `read:repository`, `write:repository`, `read:issue`, `write:issue`. A declaration of what the product needs, not a limit: see Consent below |
| `serviceAccount` | The product's own ServiceAccount, never `default`. It alone reads the ids, the secrets and what people allowed the product |

The label alone marks the declaration, whatever its value: `"false"` registers too. To withdraw, remove the label or the ConfigMap.

The organization-controller registers the product at the Git server of every region and keeps the registration equal to the declaration:

- **One client for each person, in each region.** The controller registers the product once for every person of the Organization, because the Git server can end the grants of a registration but not the grant of one person. `<person>` below is the person's id at the sign-in service (the claim `sub`).
- **Id and secret.** The values `client_id`, `client_secret` and `region` lie in the secret store of the same region at `mounted/data/<namespace>/sa/<serviceAccount>/git-client-<ConfigMap name>/<person>`. The product reads them when that person presses "Connect": it signs in to the store as its ServiceAccount (role `workload`, token audience `openbao`). The place is absent until the first pass after the person became a member, and for a person who is none.
- **The grant.** Beside it lies `git-grant-<ConfigMap name>/<person>`, empty until the person connects. It is the one place in the store the product may write, and only by replacing its value: it cannot make such a place, remove one or list them. The product keeps there what the Git server gave it for this person, with the `client_id` it was given to.
- **Consent.** The product runs the authorization code flow with the client of the signed-in person and sends a PKCE challenge (`S256`) and a `state` bound to that person's session with every request; it asks for the scopes it declared and no others. Before it keeps a grant it asks the Git server whose it is, and drops it when that account's sign-in id is not the person's.
- **Renewal.** The product renews a grant by itself with the refresh token, before the access token ends, and writes the new value to the same place. A refusal of the store or of the Git server means that the grant has ended: the product drops what it holds and shows the person "Connect".
- **Disconnect.** The product writes the annotation `end-grant.git.openova.io/<person>` on its own ConfigMap, with the `client_id` of that person as value (several with a space between them). The product names the client of the region it runs in, the only one it can read; the controller ends that person's registrations for this declaration in every region, so that no older consent works again after a change of the region. In each region it removes both places of the person from the store and deletes the registration at the Git server, and with it the grant and every token of it; then it registers a new client for a later "Connect". An id is carried out once; the annotation may stay. The product's release gives its ServiceAccount a Role with `get` and `patch` on this one ConfigMap by name and no other right, and its chart leaves these annotations as they are. A Role cannot be limited to a field: with `patch` the product can also change its own `client.json`, and the controller judges that change like any other. A region whose Git server or store does not answer is ended when it answers again; the others do not wait for it. Until then the Git server of the named client lists an application `Disconnected: <namespace>/<ConfigMap name>/<person>`. It has no usable redirect and only keeps the request; the controller removes it when every region has carried the request out, so leave it there. The controller registers nothing new beside a client it could not end.
- **The end of the membership** does the same for that person, without the product. An Organization whose object is gone has no members: everybody's registrations for its products end. A member list that cannot be read ends nobody.
- **Another region.** Each region's Git server knows only its own clients and grants. After a change of the region the product finds another `region` and `client_id` than it kept, asks the person to connect again and says why: the product now runs in another region, whose Git server does not know the earlier consent.
- **What a consent gives.** The person's whole right at the Git server, writing included, whatever scopes the product declared; for an administrator that is the administrator's right. The Git server the platform ships (Gitea 1.22.3) keeps no scopes with a registration and does not enforce those of a request, so the scopes are only a declaration until a Git server version that enforces them is in use. A product tells the person so before it sends them to the consent, never presents a `read:` scope as a limit, and keeps the token as it would keep that person's password.
- **A changed declaration** changes the registrations and gives each a new secret; the grants stay. The product reads the client from the store before each renewal. Another `serviceAccount` is another owner: the registrations end and people connect again.
- **A removed ConfigMap** takes the secrets, the registrations and the grants people gave away in every region. The controller removes nothing while it cannot read the declarations of every region.
- **A wrong declaration** is refused with an Event `GitClientRefused` on the ConfigMap that names the reason (`kubectl describe configmap <name>`). The earlier correct registration of a member stays; "Disconnect" and the end of a membership are carried out all the same. The regions must declare the same client; while they differ, during an upgrade, the reason says so, and a change in either region starts the next pass. A region that cannot be read is not compared: the declaration of the regions that were read then applies in every region, and a difference is refused once that region answers. The cluster drops an Event after its usual time; the controller's log line `git client refused` keeps the reason.

### 3.4c The people of an Organization at its Git server

Every person of an Organization (`spec.owners`) is a member at the Git server and finds the repository `work` there. The organization-controller keeps both; there is no step by hand. A person needs no account first: the controller makes it, bound to the person's sign-in, so the first sign-in opens it as a member.

| Role | Team | Code, issues, pull requests of `work` | Releases, wiki, projects of `work` |
|---|---|---|---|
| `owner`, `admin` | `administrators` | write | write |
| `developer` | `developers` | write | read |
| `viewer` | `viewers` | read | read |

- **What stays closed.** `catalyst-tenant`, the repository of the desired state: people change it through the platform. Nobody gets the administrator's right on a repository, so the settings of `work` (members, protected branches, webhooks) are the platform's.
- **A changed role** moves the person to the other team. **A person who leaves** the list is out of the Organization at the Git server, and so out of `work`, at the next pass that reaches this step; the change of the list starts one. An owner whose address is not verified, or a fault of the Organization's own realm, does not hold this up. The step otherwise comes after the identity, the desired state and the Flux steps: while the Organization reports another fault in one of them, a person who left still has access. Repair that fault first, or take the person out at the Git server. A person added by hand at the Git server is taken out too. The accounts of the platform itself are never touched. A fork or a clone a person made of `work` stays with that person.
- **A deleted Organization.** Its people leave the Git server and `work` is deleted, in every region, before the name can be used again. **There is no way back: copy what must be kept before the deletion.** When a region does not answer, the Organization stays in deletion and its condition `Deleting` says `GitAccessNotClosed` with the region and the fault; the controller tries again by itself, at growing intervals.
- **An empty list** removes nobody, and so does a list that cannot be read: name at least one owner.
- **Two regions.** People work at the Git server of the region that writes. The repositories are copied to the other region; **issues and pull requests are not** ([ADR-0027](adr/0027-region-loss-contract.md)). When the first region is lost, they are lost with it. The first page of `work` says so.

The condition `GitMembersReady` of the Organization says how it stands (`kubectl describe organization <name>`):

| Reason | Meaning | What to do |
|---|---|---|
| `GitMembersSynced` | The members are the member list, and nobody else | Nothing |
| `GitMembersIncomplete` | The message names each person who is not a member yet, or a region that does not answer | The person verifies the address, or the account that holds it at the Git server is renamed or removed by the administrator (also when the person's identity was made anew and the account is still bound to the old one). The controller looks again within ten minutes |
| `GitMembersFailed` | A call to the Git server or to the identity service failed; the message is its answer | Repair what the message names; the controller tries again by itself |
| `NoMembersNamed` | The member list is empty | Name at least one owner |

A message that says the sign-in source is not there yet, long after the installation: compare the id of the source (Site Administration, Authentication Sources) with the chart value `controllers.organization.giteaSignInSourceId`, 1 by default.

### 3.5 Dependencies

Hard, conditional, and reference dependencies all supported. Catalyst installs hard deps automatically; conditional deps are skipped if the predicate is false; reference deps resolve to a sibling Application in the same Environment.

### 3.6 Placement and multi-region

`placementSchema.modes`: `single-region` (trivial), `active-active` (stateless trivial, stateful declares replication strategy), `active-hotstandby` (CNPG WAL streaming, SeaweedFS bucket replication, Valkey REPLICAOF).

### 3.7 Manifests source types

| `manifests.source.kind` | When to use |
|---|---|
| `HelmChart` | Most third-party apps with existing Helm charts; the release reads a Flux `HelmRepository` |
| `Kustomize` | Small custom apps; full patch control; the release reads a Flux `GitRepository` |
| `OAM` | (Future, not yet supported: the application controller refuses it) |

`manifests.source.ref` is the **name** of that Flux object in the source namespace (`flux-system`), not a chart address: a card with its own chart repository names its `HelmRepository` there, and a card without `ref` uses the catalog's own, `openova-catalog`. The object must exist on the cluster; a card does not create it. The chart's name is `manifests.chart` and its version is `spec.version`. The Flux word `HelmRepository` is not a value of `manifests.source.kind`: the CRD refuses it.

### 3.8 Umbrella shape (HARD contract — CI-enforced)

**Every Blueprint chart at `platform/<name>/chart/` (and `products/<name>/chart/`) MUST be an *umbrella chart*: it MUST declare its upstream chart(s) under `dependencies:` in `Chart.yaml` so `helm dependency build` pulls the upstream payload into the published OCI artifact.**

Hollow charts — wrappers that carry only Catalyst overlay templates without an upstream subchart dependency — are **forbidden**. CI rejects them.

**Why this rule exists:** earlier this cycle, `bp-cert-manager:1.0.0` shipped as a hollow chart — only a `ClusterIssuer` template, no upstream `cert-manager` subchart bytes. Flux installed it on every Sovereign. Phase 1 broke on every Sovereign because cert-manager itself was never deployed. The artifact looked legitimate (right name, right version, signed, SBOM-attested) but the upstream payload was simply not there.

#### Dual-annotation requirement (PR #2087 + #2093)

Two pre-merge guards run on every chart change. **BOTH are mandatory.**

| Guard | Workflow | Rule | Why |
|---|---|---|---|
| **GUARD 1 — no-upstream** (pre-merge, PR [#2087](https://github.com/openova-io/openova/pull/2087)) | `.github/workflows/check-chart-annotations.yaml` → `scripts/check-chart-annotations.sh` | Every chart with a changed file, and every chart that packs a changed library chart, MUST EITHER declare a non-empty `dependencies:` block OR carry annotation `catalyst.openova.io/no-upstream: "true"` | Catches hollow shape **before the chart version is dead-reserved by a failed publish**. Pre-2026-05-20 each recurrence needed a follow-up version-bump PR. |
| **GUARD 2 — smoke-render** (pre-merge, PR [#2093](https://github.com/openova-io/openova/pull/2093)) | Same workflow | `helm template` with default values must produce ≥5 lines OR chart must carry `catalyst.openova.io/smoke-render-mode: "default-off"` | Catches charts that render empty at defaults (`enabled.default: false` master gate) without opt-out annotation. |

**Charts with `enabled.default: false` MUST carry BOTH annotations.**

> **Real incident — bp-network-policies:1.0.1 (2026-05-20):** chart had `no-upstream: true` (GUARD 1 satisfied) but was MISSING `smoke-render-mode: default-off`. Smoke-render check at publish time tripped and **dead-reserved version 1.0.1** — a follow-up PR was needed to bump to 1.0.2 with the second annotation. PR #2093 elevated the smoke-render check to pre-merge so this can never recur silently. PRs #2090 + #2091 added the dual annotations.

The four post-merge guards remain as belt-and-braces structural verification at publish time:

| When | Guard | Failure mode caught |
|---|---|---|
| After `helm dependency build` | Working-tree `chart/charts/<dep>-<ver>.tgz` exists for every `dependencies:` entry | Missing/wrong repo URL, silently-skipped dep |
| After `helm package` | `tar -tzf` listing contains `<chart_name>/charts/<dep>-<ver>.tgz` | `.helmignore` mishap, packaging-time stripping |
| After `helm push` | `helm pull` round-trips the artifact; pulled `.tgz` listing again contains every declared subchart | Registry-side path mangling, OCI manifest rewriting |
| Always | `helm template` smoke render produces non-trivial output OR `smoke-render-mode: default-off`; rendered manifests uploaded as workflow artifact | Render-broken templates, schema violations |

**Any single guard failing fails the whole publish job.** A hollow Blueprint can never reach a Sovereign through the sanctioned CI path.

The full guard gauntlet — two pre-merge gates, then four structural gates at publish:

```mermaid
flowchart TD
  PR(["Chart change in a PR"]) --> G1{"GUARD 1 pre-merge<br/>dependencies: block OR<br/>no-upstream annotation?"}
  G1 -- "No" --> Rej["Reject before merge"]
  G1 -- "Yes" --> G2{"GUARD 2 pre-merge<br/>render 5+ lines OR<br/>smoke-render-mode default-off?"}
  G2 -- "No" --> Rej
  G2 -- "Yes" --> Merge["Merge → publish job runs 4 structural guards"]
  Merge --> P["1 dependency-build tgz present<br/>2 package tarball contains the subchart<br/>3 helm pull round-trips the subchart<br/>4 smoke render non-trivial"]
  P --> Any{"Any of the 4 fail?"}
  Any -- "Yes" --> Fail["Whole publish job FAILS<br/>hollow Blueprint never reaches a Sovereign"]
  Any -- "No" --> Ok(["Signed OCI artifact with real upstream payload"])
```

#### Authoring rule

Every umbrella `Chart.yaml` declares the upstream chart(s) it wraps:

```yaml
# platform/cilium/chart/Chart.yaml
apiVersion: v2
name: bp-cilium
version: 1.1.0
type: application

dependencies:
  - name: cilium
    version: "1.16.5"
    repository: "https://helm.cilium.io"
```

The version pinned in `dependencies:` MUST match the version recorded in `platform/<name>/blueprint.yaml` and the `catalystBlueprint.upstream.version` field in `values.yaml` — all three together via PR + Blueprint release.

#### Verifying an existing artifact

```bash
helm pull oci://ghcr.io/openova-io/bp-cilium --version 1.1.0
tar -tzf bp-cilium-1.1.0.tgz | grep '^bp-cilium/charts/cilium/' | head
```

A non-empty result proves the upstream subchart is inside the OCI artifact.

### 3.9 Observability toggles must default false (HARD contract — CI-enforced)

**Every observability toggle in a Blueprint's `chart/values.yaml` — `serviceMonitor.enabled`, `metrics.enabled`, `prometheusRule.enabled`, `monitoring.enabled`, `tracing.enabled`, `prometheus.enabled` and analogues — MUST default to `false`.**

The CRDs that back `ServiceMonitor` / `PrometheusRule` (`monitoring.coreos.com/v1`) ship with `kube-prometheus-stack`. If `bp-cilium` defaults `cilium.prometheus.serviceMonitor.enabled: true`, Helm renders a ServiceMonitor the apiserver immediately rejects:

```
no matches for kind "ServiceMonitor" in version "monitoring.coreos.com/v1"
— ensure CRDs are installed first
```

Result: bp-cilium's HelmRelease enters InstallFailed, every downstream bp-* HelmRelease (`dependsOn: bp-cilium`) reports `dep is not ready`, the whole Sovereign bootstrap stalls. Verified failure on `omantel.omani.works` 2026-04-29 (issue #182).

**Canonical pattern:**

```yaml
# platform/cilium/chart/values.yaml — DEFAULT OFF
cilium:
  prometheus:
    enabled: false
    serviceMonitor:
      enabled: false
```

```yaml
# clusters/<sovereign>/bootstrap-kit/01-cilium.yaml — OPERATOR OPT-IN
spec:
  values:
    cilium:
      prometheus:
        enabled: true
        serviceMonitor:
          enabled: true
```

CI runs `tests/observability-toggle.sh` (when present under `platform/<name>/chart/tests/`) on every publish. The script asserts default-render produces zero `monitoring.coreos.com/v1` references, opt-in render succeeds AND produces a ServiceMonitor, explicit-off render succeeds AND produces zero references.

### 3.10 Visibility

| Value | Where it appears | Who can install it |
|---|---|---|
| `listed` | Public marketplace card grid | Everyone in the Sovereign |
| `unlisted` | Not on cards; reachable by direct URL or search | Anyone who knows the name |
| `private` | Visible only within the Org that owns the Blueprint repo | Only that Org's users |

### 3.11 Versioning

- Semver (`MAJOR.MINOR.PATCH`).
- Each release publishes a signed OCI artifact at `ghcr.io/openova-io/bp-<name>:<version>` (`bp-` prefix added to make it self-identifying as a Catalyst Blueprint).
- The Blueprint declares which prior versions are upgrade-compatible (`upgrades.from`).
- Customers pin to a version in their Application's `kustomization.yaml`. Upgrades are explicit (one-click console, or `git push` editing the version pin).

### 3.12 Hard rules for Blueprint authors

| Rule | Why |
|---|---|
| All container images cosigned | Supply-chain security; Kyverno admission policy denies unsigned. |
| All artifacts SBOMed | Compliance (EU CRA, NIS2). |
| No plaintext secrets; use ExternalSecret references | See [`SECURITY.md`](SECURITY.md). |
| Workload identity via K8s SA TokenReview + Cilium WireGuard | SPIFFE/SPIRE dropped from bootstrap-kit by PR #665; opt-in for cross-Sovereign federation. See [`SECURITY.md`](SECURITY.md) §2. |
| Health endpoints standardized: `/healthz` (liveness) + `/readyz` (readiness) | Catalyst observability assumes them. |
| Metrics on `/metrics` (Prometheus exposition) | Catalyst Grafana stack scrapes them. |
| Logs to stdout, structured JSON | Loki ingests them. |
| Traces via OTel | Tempo ingests them. |
| `app.kubernetes.io/*` labels set on every resource | Required for Catalyst projector to track. |
| Acceptance tests in `tests/` | CI runs them on every PR. |
| Upgrade tests against previous version | Required to declare upgrade compatibility. |

---

## §4 — Chart-level conventions

Sharp edges in the chart-authoring workflow that have already cost real outages. Read it before declaring "done" on any chart that mutates a long-lived resource.

### 4.1 Strategy flips on existing Deployments

The decision that keeps a chart from parking a Kustomization at `Ready=False` — force-annotate only when the resource is recreate-safe:

```mermaid
flowchart TD
  Chart["Chart flips a field on a long-lived resource<br/>e.g. strategy.type RollingUpdate to Recreate"] --> SSA["Flux SSA submits the new manifest"]
  SSA --> Merge{"apiserver validates<br/>the merged object"}
  Merge -- "Valid" --> Ok(["Applied cleanly"])
  Merge -- "Invalid: residual field<br/>from another field manager" --> Park["Kustomization parks Ready=False<br/>on every reconcile"]
  Park --> Fix{"Resource is recreate-safe?<br/>no live traffic / disposable state"}
  Fix -- "No: PVC / StatefulSet / live RollingUpdate" --> Migrate["DO NOT force-annotate<br/>provision a new name and migrate"]
  Fix -- "Yes" --> Force["Add kustomize.toolkit.fluxcd.io/force: enabled"]
  Force --> Recreate["SSA dry-run fails → Flux delete-and-recreates<br/>the single annotated resource → no residual fields"]
```

**What goes wrong:** chart declares `Deployment.spec.strategy.type: Recreate`. The cluster already runs a Deployment of the same name created earlier with default `RollingUpdate` (so `spec.strategy.rollingUpdate.maxSurge=25%` and `maxUnavailable=25%` exist on the live object). Flux SSA submits the new manifest with the `kustomize-controller` field manager. The API server merges, then validates. Validation rejects:

```
Deployment.apps "<name>" is invalid:
  spec.strategy.rollingUpdate: Forbidden:
    may not be specified when strategy `type` is 'Recreate'
```

The Flux Kustomization parks at `Ready=False` on every reconcile until operator intervention.

**Why SSA does this:** SSA's contract is "set the fields you declare." It does NOT remove fields owned by other field managers. The pre-existing Deployment was created via `kubectl apply` (CSA), so `kubectl-client-side-apply` owns `.spec.strategy.rollingUpdate.*`. When kustomize-controller flips `.spec.strategy.type` to `Recreate`, those rolling-update fields stay on the object.

**Why `$patch: replace` is NOT the answer:**

1. API strict-decoding rejects it on CREATE: `strict decoding error: unknown field "spec.strategy.$patch"` — breaks fresh installs.
2. Flux SSA rejects it: `field not declared in schema`.
3. It is a runtime directive, not a chart field.

**The canonical fix** — annotate the Deployment with the Flux force annotation:

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: catalyst-api
  annotations:
    kustomize.toolkit.fluxcd.io/force: enabled
spec:
  strategy:
    type: Recreate
```

When kustomize-controller's SSA dry-run fails with Invalid, the controller falls back to delete-and-recreate the SINGLE annotated resource. The recreated Deployment has no residual `rollingUpdate.*` fields.

**When you may use this annotation:** only on resources that (a) already declare `strategy.type: Recreate`, OR (b) carry no client traffic, OR (c) are explicitly designed to lose in-process state on every roll. **NEVER add to a `RollingUpdate` resource serving live traffic.**

**Reference incident:** 2026-04-29 — contabo-mkt cluster — `catalyst/catalyst-api`. Kustomization stuck Ready=False for hours. Fix: `kustomize.toolkit.fluxcd.io/force: enabled` on `products/catalyst/chart/templates/api-deployment.yaml`.

### 4.2 Other chart fields that collide on apply

Same fix applies to each — annotate with `kustomize.toolkit.fluxcd.io/force: enabled`, let Flux recover via delete-and-recreate when SSA dry-run fails.

| Resource kind | Field that triggers an Invalid merge | Notes |
|---|---|---|
| `Deployment` | `spec.strategy.type` Recreate ↔ RollingUpdate | §4.1 |
| `Deployment` | `spec.selector.matchLabels` change | Selector is immutable post-create. Must recreate. |
| `Service` | `spec.clusterIP` (None ↔ value) | Immutable. Must recreate. |
| `Service` | `spec.type` ClusterIP ↔ NodePort ↔ LoadBalancer | Some transitions invalid. |
| `PersistentVolumeClaim` | `spec.accessModes` change after binding | Immutable post-bind. Recreate would lose data — **DO NOT add force annotation**; provision a new PVC under a new name and migrate. |
| `StatefulSet` | `spec.serviceName`, `spec.selector` | Immutable. Must recreate (loses pod identity). Plan migrations carefully. |
| `Job` | `spec.template.*` after create | Immutable. Recreation is the only path. |

**For PVCs and StatefulSets:** NEVER add the Flux force annotation as a default. Data loss is the failure mode.

### 4.3 Authoring discipline checklist

Before declaring "done" on any chart that touches a long-lived resource:

1. Run the chart's manifest through `kubectl apply --dry-run=server` against an EMPTY namespace. Must succeed (no `$patch:` in spec).
2. If the resource type appears in §4.2, ALSO run against a namespace where a PRIOR shape exists. Must succeed; if it fails, add the Flux force annotation AND the integration test.
3. Verify `kustomization.yaml` references all template files.
4. If the resource carries client traffic, document the recreate blast radius in the chart's leading comment.
5. A worker restart must always be able to finish (#7922). A PodDisruptionBudget must allow at least one disruption at the size its workload renders: a one-replica Deployment or StatefulSet carries no budget (or `maxUnavailable: 1`), and a one-instance CNPG `Cluster` sets `enablePDB: false` (CNPG's own budget sits on its only Pod; with two or more instances CNPG switches the primary over before a drain). Every budget also states `unhealthyPodEvictionPolicy: AlwaysAllow`: by default the eviction of a running Pod that is not Ready is refused while the budget's healthy count is below what it desires, so a workload that crash-loops would hold the machine for ever. `scripts/check-budgets-allow-drain.py` renders every chart, with its defaults and with each kit release's values, and fails when the size blocks a drain; `tools/guards/cmd/budget-unready` judges the field over the render of the kit and names each budget whose upstream chart offers no value for it.

### 4.4 Service-name-mismatch in env-var defaults

When default URL is `http://svc.ns.svc...` but the real Service is `svc-bp-svc.ns.svc...`:

**Fix:** `helm template` and grep the real Service name. Wire env-var default off the rendered output, not the assumed shape.

### 4.5 Function test of a chart

**Chart contract.** Every chart installed by a kit slot of the foundation ring, and every chart whose Blueprint is to be `supported`, ships exactly one file `chart/templates/tests/function-test.yaml` that renders one Job with:

```yaml
apiVersion: batch/v1
kind: Job
metadata:
  name: {{ .Release.Name }}-function-test
  annotations:
    helm.sh/hook: test
    helm.sh/hook-delete-policy: before-hook-creation
  labels:
    catalyst.openova.io/function-test: "true"
spec:
  backoffLimit: 2100
  activeDeadlineSeconds: 604800
  template:
    metadata:
      labels:
        catalyst.openova.io/function-test: "true"
    spec:
      restartPolicy: OnFailure
```

**Rules.** The test proves the chart's function, not its presence: it performs at least one write-then-read or request-then-response against the thing the chart installs. It exits 0 on pass and non-zero on fail. It prints one last line of the form `FUNCTION-TEST <pass|fail> <blueprint name> <one-line reason>`. It needs no network access outside the cluster. It uses an image the chart already ships or one already mirrored for the kit. It must render nothing when the chart's own master gate renders no resources. One run of it must finish within its bound T: 300 seconds, unless the kit states another (below). It must be safe to run again: the Job repeats it until it passes. It reads a credential only from a file mounted for the test Pod or from the chart's own existing Secret; it never creates a Secret.

**How this repository applies it.**

- The `<blueprint name>` of the last line is the `name` of the chart's `Chart.yaml`, written as `{{ .Chart.Name }}`.
- Besides the Job, the file may render only a ServiceAccount, a Role, a RoleBinding, a ClusterRole, a ClusterRoleBinding, a NetworkPolicy or a CiliumNetworkPolicy for the test, each with the same two hook annotations and each with a name of its own: `<release>-function-test-account`, `-role`, `-rolebinding`, `-egress` or `-ingress`. Flux records the outcome of a test hook by its name alone, so a policy with the Job's name would write `Succeeded` over a Job that is failing (guard `test-hook-names`). A ClusterRole is only for a test that reads an object without a namespace, and its name carries the release namespace. A namespace under the platform's default-deny policy needs such a policy so that the test Pod can reach cluster DNS and the service it tests. Every container of the Pod requests cpu and memory: the policy that enforces requests matches Pods.
- Each such chart has a render test `chart/tests/function-test-render.sh`. It pipes `helm template` into `python3 scripts/check-function-test.py --chart <chart name> --release <release>`, and adds `--absent` for each gate under which the test must render nothing. The checker's rules are listed in its header; `--self-test` shows that each can fail. CI runs the render test with the chart's other `chart/tests/*.sh`.
- `python3 scripts/check-service-model.py` counts the charts that carry such a file (`G6.function-test-charts`). The pull request that adds one raises that count in `scripts/service-model-baseline.yaml` by one.
- `helm test <release>` runs the tests. Flux runs them only for a HelmRelease that sets `spec.test.enable: true`.

**A test that ran too early runs again.** Flux runs a release's tests once after each install or upgrade, and with `spec.test.ignoreFailures` a failed test counts as run: Flux runs it again only at the next upgrade. On a fresh install a component can come up hours after its release. The test is therefore a Job. Flux waits for it at most `spec.test.timeout`. Until the test has passed or that time is over, the release is not Ready, the releases that depend on it wait, and an upgrade of it is held. Then Flux records the hook as `Failed`, the release is Ready, and nothing waits for the test any more. The Job goes on by itself: the same Pod runs the test again, at most five minutes apart, until it passes or seven days have passed. No failed Pod is left behind by a late start.

**What a reader of an installation reads.** `kubectl get jobs -A -l catalyst.openova.io/function-test=true`:

| The Job | Means |
|---|---|
| `Complete` | The test passed, on time or late. |
| Not complete | The test has not passed yet. The last line of its last run is the message of the container's last termination (`kubectl logs job/<release>-function-test --previous`). |
| `Failed`, reason `DeadlineExceeded` | The test did not pass in seven days. |

The HelmRelease does not show a late pass. Its hook phase (`status.history[0].testHooks`) and its condition `TestSuccess` are what Flux saw when it stopped waiting: after a late pass the phase stays `Failed` and `TestSuccess` stays `False` until the next upgrade, while `Ready` is `True`. Only the Job shows the pass, so check SVC-G06 of `tests/acceptance/sovereign` decides by the Job, whatever phase Flux recorded: a Job that is failing, gone, or still not complete past its release's test timeout is not green. The checks that install or change something and then wait for its function test (SVC-G02, SVC-G04, SVC-G05 and the migration fixture) decide by the same Job; for them a Job that still runs is pending until their own wait ends.

**The test Pods of older releases go away by themselves.** Before the test was a Job it was a bare Pod with the same name. Helm deletes a former hook by its kind and name, so the Job never removes that Pod, and one that had failed would stay failed on every installation that was updated. In each region the CronJob `flux-system/old-test-pods` (`clusters/_template/release-sync/old-test-pods.yaml`) looks every ten minutes at the Pod with the name of each function-test Job, and at each test Pod a platform release leaves out by `spec.test.filters`. It deletes the Pod only when it is a Helm test hook, no object owns it and it is no newer than that Job. The Pod of a Job, and the test of a release that still has the older form, stay.

**The bound of a test in the kit.** Most releases do not wait for their workloads (`install.disableWait`), so a test that judges at once would often fail its first run. So:

- A function test proves the function its own release delivers, in its own region. It never judges an object of another region: `bp-external-secrets-stores` reads the store of its own region, never a peer store.
- It waits for its subject itself, then judges as before, and one run fails naming a subject that did not come up. The one bound T of a run is the install timeout of its release in the kit (`spec.install.timeout`). A release whose test needs what another release delivers, and that cannot depend on it without moving behind it, has an install timeout no shorter than that release's: `bp-plane-isolation` judges `bp-keycloak`'s Service, so its install timeout is 30m, as `bp-keycloak`'s.
- The kit states T once, as `spec.values.functionTest.timeoutSeconds` of the HelmRelease. The chart ends the wait of one run 60 seconds before it. Without the value the chart default of 300 seconds holds (the wait ends at second 240).
- `spec.test.timeout` is how long Flux waits for the Job, and what waits for the release waits with it. It is never above the install timeout, and never raised to let a late component pass: the Job does that.
- No `dependsOn` and no end of `install.disableWait` replaces the wait.
- A wait inside a release holds a place. helm-controller works on four releases at once (`--concurrent=4`, `platform/flux/chart/values.yaml`), and a hook, an install that waits for its workloads and a test each hold a place until they end; a release whose `dependsOn` is not Ready holds none. So what a release needs from another release is a `dependsOn`, never a wait: a release that writes a volume depends on `storage-ready`, and `storage-ready` on the release that brings the storage driver of its cloud (`STORAGE_DRIVER_RELEASE` of the provider pack). A test whose subject comes later and that cannot depend on it (`bp-plane-isolation`, `bp-catalyst-secondary-edge`) states `spec.test.timeout: 1m`: Flux gives the place back, and the Job goes on until it passes. More places would only take more waiting releases to fill.
- A test Pod that an upstream chart brings runs once and would stay failed after a late start: the release leaves it out by `spec.test.filters` (slots 07, 08 and 27).
- `tests/e2e/bootstrap-kit/function_test_bound_test.go` holds every HelmRelease of the kit that enables its test to this: T is the install timeout (B1), the test timeout is no longer and a failed test is ignored (B2), a release that judges what another delivers has an install timeout no shorter (B3), T is a whole number of seconds (B4), the chart renders the test as the Job above, with no Pod of its own as a test hook (B5), and a test that judges what comes later holds its place one minute at most (B6). `tests/e2e/bootstrap-kit/storage_places_sov642_test.go` holds the order of the volumes in every provider pack. The releases it still reports are named in its list `owed`, which only shrinks.

What each test asserts:

| Chart | The test passes when |
|---|---|
| `bp-cnpg` | The admission webhooks accept a server-side dry-run create of a minimal `Cluster`. It renders only when the release creates the webhook configurations. |
| `bp-postgres` | Logged in as the owner of the first entry of `databases[]`, it creates a table, inserts a row, reads it back and drops the table. It passes with the reason `no databases declared` when the list is empty. On a replica side, which holds no role Secret, `pg_isready` must report that the region's Cluster accepts connections. A server in recovery passes after the login. |
| `bp-gitea` | `/api/healthz` answers 200 with the database check. In the writer region the Git user `provider-pack-reader`, who is no administrator, also signs in, reads its repository and is refused a new organization with 403. In a follower region the last line says that a person's sign-in was not tried. |
| `bp-valkey` | `SET`, `GET` and `DEL` of a random key on the address consumers dial return the value written. |
| `bp-seaweedfs` | Through the S3 endpoint it creates a scratch bucket, puts, gets and deletes one object, and deletes the bucket. It renders only when the chart renders its S3 Secret with authentication on. |
| `bp-model-gateway` | The meter's `/readyz` answers 200 (it has listed the Organization objects) and the gateway answers a chat request without a credential with 401. It renders only where the gateway runs, the primary region. |
| `bp-axon` | The model port lists every name of `axon.modelMap`, and a small file kept through it comes back byte for byte and is deleted. It asks no model, so it passes before a login is stored. It renders only where Axon runs, the primary region. |
| `bp-nats-jetstream` | On the platform's bus: the stream `FUNCTION_TEST`, which the JetStream controller makes from the chart's object, stores one message and its reader sends it to the inbox of the test's account; a client without an account is refused. In the instance of a product: a scratch stream acknowledges one published message, a pull consumer reads it back, and the stream is deleted. |

---

## §5 — Demo / operator walks

The canonical deterministic 2-phase walk operator follows. Driven by [`DOD.md`](DOD.md). The operator-facing companion to `tests/dod/dod_test.go` (the Go test that drives the same flow non-interactively when `HETZNER_TEST_TOKEN` is populated).

### 5.1 Pre-flight

> **Hetzner-path table (alternate provider).** For any live fire on the canonical Huawei kom4dc substrate, the mandatory pre-fire sequence is §0.3 (`reset-uat.py` → `prov-preflight.sh` gate → `PRE-FLIGHT PASS` evidence line), governed by the §0.1 protect-list and §0.2 quota table — not this table.

| Item | Notes |
|---|---|
| **Hetzner Cloud project** + API token (Read+Write) + project ID | ~€31/mo at hourly billing, ~€0.05/h while up |
| **SSH public key** | Generate fresh if needed: `ssh-keygen -t ed25519 -C "sovereign-admin@<sov>" -f ~/.ssh/<sov>_sovereign_admin` |
| **Pool subdomain reserved** | Pick `t<NN>` under `omani.works` (or `omantel.biz` if LE-rate-limited). PDM checks availability, on commit creates per-Sovereign zone + parent-zone NS delegation |
| **Catalyst-Zero (mothership) login** | Confirm before running. Mothership is the OpenOva-run Catalyst-Zero |
| **kubectl context to mothership** | For pre-flight verification only |

#### 5.1.1 Measurement pre-flight on a multi-region Sovereign — run this BEFORE recording any ❌

```bash
scripts/check-live-route-backends.sh --kubeconfig <region-A>   # expect PASS
scripts/check-live-route-backends.sh --kubeconfig <region-B>   # expect PASS
scripts/check-live-gateway-host-ports.sh --fqdn <sov-fqdn> \
  --node <region-A-node-ip> --node <region-B-node-ip>          # expect PASS
```

On a 2-region Sovereign **both regions' nodes are members of the same
round-robin ELB pool** (`huaweicloud_elb_member.{https,http,console_https,console_http}`,
spanning every region since #5244). A region that cannot serve therefore
absorbs ~half of every fresh TCP connection to **every** hostname and answers
envoy `503 no healthy upstream`. The ELB cannot drain it — its health monitor
is `protocol = "TCP"` against the hostNetwork `cilium-envoy` host port, which
binds regardless of whether envoy has one resolvable upstream, so that check
cannot fail.

Measured on hw293 (dep `a0077ba47e3720e5`) 2026-08-11: region A `PASS` 36/36,
region B `FAIL` with 10 dead backendRefs — `console.` `api.` `auth.`
`marketplace.` `mcp.` `hubble.`. Half of all traffic to those hosts 503'd for
12 hours while the features behind them were healthy in region A.

**A walk that records ❌ while this check is red has measured the ELB, not the
feature.** Re-verify every such row against the passing region before
stamping. Two properties of the failure make it easy to mis-read:

- **Sequential retries cannot resample it.** HTTP/2 pins one socket, so 25
  sequential retries can return 503 twenty-five times while 8 *parallel* fresh
  TCP connections return 200 on the first batch. Sample with concurrency, or
  with `--resolve` pinned per node **plus `--http1.1 --no-keepalive`** — and
  only ever at the host port named in §5.1.2 for that hostname.
- **The signature is `server: envoy` with NO `x-envoy-upstream-service-time`
  header** and a 19-byte `no healthy upstream` body. The absent header is the
  discriminator: envoy never reached an upstream, so this is a fan-out fault,
  not an application fault.
- **A 0-byte 404 is NOT this fault.** It means the gateway you dialled does not
  own that hostname. See §5.1.2 before recording anything against it.

##### 5.1.2 Which gateway owns the hostname — check this BEFORE pinning `--resolve` (#6140)

A Sovereign runs **two** Cilium Gateways with **disjoint** hostname sets, and
under hostNetwork they cannot both bind `node:443`:

| Gateway | Hostnames | Node host port | Public front door |
|---|---|---|---|
| `cilium-gateway-console` (#4053) | `console.` `api.` `marketplace.` | **`8443`** (HTTP `8080`); behind its firewall `8445` and `8082`, and the firewall holds `8443` and `8080` (§16) | the dedicated console ELB/EIP on public `:443` |
| `cilium-gateway` (shared) | `auth.` `gitea.` `harbor.` `grafana.` `openbao.` `powerdns.` `newapi.` … | **`443`** (HTTP `80`) | the wildcard `*.<fqdn>` gateway ELB on public `:443` |

Ports are canon in `infra/providers/_shared/cloudinit-control-plane.tftpl`
(`CONSOLE_GATEWAY_HTTPS_PORT` / `SOVEREIGN_GATEWAY_HTTPS_PORT`), mirrored as
the member ports the region's cloud controller writes into its gateway and
console ELB pools (`products/catalyst/bootstrap/api/cmd/cloud-controller/reconciler.go`,
gateway `443`/`80`, console `8443`/`8080`). Both are durable
hostPorts on the hostNetwork `cilium-envoy` pods — **neither is a NodePort**.

**Both listeners terminate the same `*.<fqdn>` wildcard certificate.** So a
probe pinned at the *wrong* gateway's port still completes the TLS handshake and
only then meets an envoy with no matching vhost. The answer is a **0-byte 404,
`server: envoy`, no `x-envoy-upstream-service-time`** — and it is **structural**:
returned by a fully healthy Sovereign, in **every** region, forever.

Measured on hw293 (dep `a0077ba47e3720e5`) 2026-08-11, region A — the region
that was **serving perfectly** at the time:

```
console.hw293.omantel.biz  node:8443   200  1063 B  ust present   <- the truth
console.hw293.omantel.biz  node:443    404     0 B  ust absent    <- wrong gateway
gitea.hw293.omantel.biz    node:443    303    38 B  ust present   <- the control
gitea.hw293.omantel.biz    node:8443   TLS refused                <- wrong gateway
```

A console `/apps` 404 measured this way was recorded as region-B fan-out residue.
It was neither: the public path (`console.<fqdn>` -> the console ELB -> `:443`)
never returned 404 at any point. **`scripts/check-live-gateway-host-ports.sh`
classifies these automatically** — it fails only when a hostname cannot serve on
the gateway that *owns* it, and reports a reading from the peer gateway's port as
`EXPECTED-ISOLATION`, never as a defect.

### 5.2 The walk — Phase 0 + Phase 1 deterministic test

The three-phase walk, end to end — voucher issuance on the mothership BSS, then customer signup + first Application, then the per-Org Agenity agent:

```mermaid
sequenceDiagram
  participant SA as sovereign-admin
  participant BSS as console /bss
  participant Cust as Customer User
  participant MP as marketplace
  participant Cat as catalyst-api
  Note over SA,Cat: Phase 0 — voucher issuance + redeem preview
  SA->>BSS: Billing → Vouchers → New Voucher
  BSS->>Cat: POST /billing/vouchers/issue
  Cust->>MP: open /redeem/?code=...
  MP->>Cat: POST /vouchers/redeem-preview
  Note over Cust,Cat: Phase 1 — signup + Org + first App
  Cust->>Cat: sign up via magic-link or Google
  Cat-->>Cust: auto-create Organization + Environment
  Cust->>Cat: install first Application (bp-wordpress)
  Cat-->>Cust: credit consumed, App URL reaches HTTP 200
  Note over Cust,Cat: Phase 2 — Agenity + bp-openova-mcp (Pillar 4)
  Cust->>Cat: Agenity agent calls create_application via MCP
```

Per [`DOD.md`](DOD.md), every walk must move at least one of the 5 inseparable pillars:

1. Marketplace + voucher onboarding (Phase 0 + Phase 1 a–c)
2. Multi-region BCP topology choice at signup (Phase 1 b)
3. Two independent CNPG clusters + region-kill failover (Phase 1 b + orthogonal D31)
4. Per-Org **Agenity** workspace (`products/agenity`) + `bp-openova-mcp` with full org knowledge and mutating MCP tools (Phase 2 a–e)
5. Sovereign independence post-`bp-self-sovereign-cutover` (Principle #11 + ADR-0002)

**Phase 0 — voucher issuance + redeem preview (mothership BSS):**

1. **Sovereign-admin issues voucher** — navigate to `https://console.<sovereign-fqdn>/bss` (the BSS menu lives inside the operator console — NOT the legacy `admin.<sovereign-fqdn>` URL which has been dead since the BSS migration). Sign in with sovereign-admin credentials. **Billing → Vouchers → New Voucher**:

   | Field | Value |
   |---|---|
   | Code | e.g. `T42-DEMO-100` |
   | Credit (OMR) | `100` |
   | Description | `DoD demo voucher` |
   | Active | `true` |
   | Max redemptions | `1` |

   Click **Save**. The UI POSTs to `POST /billing/vouchers/issue`.

2. **Redeem preview** — open `https://marketplace.t<NN>.omani.works/redeem/?code=T42-DEMO-100` in a fresh browser session. The unauthenticated page POSTs to `/api/billing/vouchers/redeem-preview` and renders the credit metadata. **Sign up to redeem** routes to `/plans` with the code stashed in localStorage.

**Phase 1 — User signup + Org creation + first App (User-facing):**

1. User signs up via email/magic-link or Google OAuth
2. Catalyst auto-creates an Organization (default slug `<orgslug>.omani.homes` per [`DOD.md`](DOD.md))
3. Voucher applied at first checkout via `POST /billing/checkout` with `promo_code` — atomic insert into `promo_redemptions`, increment of `times_redeemed`, positive entry in `credit_ledger`
4. User lands in marketplace — credit balance shown in top-right wallet
5. User creates an Environment (e.g. `production`)
6. User installs first Application (e.g. `bp-wordpress`). The App install consumes from credit_ledger; remaining balance shown
7. User reaches the App URL (e.g. `https://<orgslug>-production-wordpress.omani.homes`)

**Phase 2 — Agenity + bp-openova-mcp (Pillar 4):**

The per-Org **Agenity** workspace (`products/agenity`) auto-attaches `bp-openova-mcp`. The agent (`claude-code`) has full Org knowledge and calls mutating MCP tools such as `create_application`. Operator verifies via XHR + screenshot.

### 5.3 Verification

Verify voucher consumption:

```bash
TOKEN=<sovereign-admin JWT>
curl -s -H "Authorization: Bearer $TOKEN" \
  "https://api.t<NN>.omani.works/billing/vouchers/list" \
  | jq '.[] | select(.code=="T42-DEMO-100")'
# Expected: { "times_redeemed":1, "max_redemptions":1, ... }
```

Verify App reachable:

```bash
curl -sI "https://<orgslug>-production-wordpress.omani.homes"
# Expected: HTTP/2 200 (or 302 to login), Let's Encrypt subject CN matching FQDN
```

### 5.4 Final step — record the walk in the acceptance ledger

> **Canonical acceptance evidence is now [`docs/ledger/UAT.md`](ledger/UAT.md)** (286 rows) + `docs/ledger/uat-observations.csv`, scheduled by `scripts/uat-confidence.py` (§0.3). The `docs/archive/validation-log.md` Pass-N flow below is retained as an **archive-only** historical record — the walk's authoritative stamp is the UAT row + observation, not a new Pass entry.

```bash
cd /home/openova/repos/openova
git checkout main && git pull origin main

cat >> docs/archive/validation-log.md <<'EOF'

## Pass NNN (YYYY-MM-DD) — DoD MET — t<NN>.omani.works

**Operator:** <name>
**Sovereign FQDN:** t<NN>.omani.works
**Hetzner region:** fsn1
**Total wall-clock:** ~MM minutes
**Voucher exercised:** T<NN>-DEMO-100 (100 OMR, 1/1 redeemed)
**App installed:** bp-wordpress at <orgslug>-production-wordpress.omani.homes

DoD Met:
- [x] Wizard provisioned t<NN>.omani.works in ~12 min
- [x] DNS authoritative on per-Sovereign PowerDNS zone
- [x] TLS auto-issued via cert-manager + Let's Encrypt
- [x] sovereign-admin logged into console.t<NN>.omani.works
- [x] Voucher issued via /bss
- [x] Tenant redeemed at marketplace.t<NN>.omani.works/redeem/?code=...
- [x] Tenant created Org + Env, installed first App, App URL reached HTTP/2 200
EOF

git add docs/archive/validation-log.md
git -c user.name="hatiyildiz" -c user.email="269457768+hatiyildiz@users.noreply.github.com" \
  commit -m "docs(validation-log): DoD MET — t<NN>.omani.works"
git push origin main
```

(Per `~/.claude/CLAUDE.md`: **NEVER close issues** — only the user closes after verification. Use `Refs #N` in PR bodies, not `Closes #N`, except for pure CI-gate / docs-only PRs.)

---

## §6 — Failover recovery

For multi-region active-hotstandby Sovereigns and Applications (Pillar 3).

### 6.1 Region-kill canonical test (Pillar 3)

The two load-bearing traps are the **suspend-latch** (an HR-value patch alone is not durable) and the **per-pair census** (a 2-region Sovereign runs four DR pairs — sampling only `cnpg-pair` reports a false GREEN):

```mermaid
flowchart TD
  Write["Write into primary CNPG (region A), synchronous"] --> Kill["region-kill-drill.sh kill --arm<br/>HARD os-stop region-A ECS (bastion excluded)"]
  Kill --> Detect{"region-B dr-promoter, TWO signals:<br/>local walreceiver ABSENT AND<br/>region-A primary-mesh pg_isready UNREACHABLE"}
  Detect -- "only one signal" --> NoProm["Replication fault — do NOT promote"]
  Detect -- "both, armed + steady-state seen" --> Hold["Wait primaryDownHoldSeconds (120s)"]
  Hold --> Promote["Promote: patch region-B HR replica.promoted=true"]
  Promote --> Latch["LATCH durable: patch spec.suspend=true<br/>(HR-value patch alone is NOT durable)"]
  Latch --> Census{"Census: dr-promoter count in B<br/>equals 4, one per CNPG pair?"}
  Census -- "No" --> Gap["#5623 — a shared-pg pair stayed read-only<br/>Pillar 3 is NOT green"]
  Census -- "Yes, RPO=0" --> Recover["recover --arm os-starts region-A"]
  Recover --> Failback{"Failback census: dr-failback in A<br/>equals dr-promoter in B?"}
  Failback -- "No" --> Split["#6149 — dual-writable divergent timelines"]
  Failback -- "Yes" --> End(["region-B primary, region-A replica, both HRs unsuspended"])
```

The deterministic failover test for two independent CNPG clusters:

1. Place a write into the primary CNPG cluster (synchronous replication, ADR-0054)
2. Kill the primary region (canonical driver: `scripts/region-kill-drill.sh kill --arm` — batch HARD os-stop of the region-a ECS via the HCS action API; bastion hard-excluded)
3. **AUTOMATIC (bp-cnpg-pair ≥ 0.2.14, #5137 + #5178)**: region-B's `<pair>-dr-promoter`
   Deployment (side=replica; a Deployment NOT a CronJob per #5157 — it survives
   the region-kill because it runs in the surviving region) detects loss via TWO
   signals: the LOCAL replica's `pg_stat_wal_receiver` is ABSENT **AND** a direct
   `pg_isready` of the region-A `-primary-mesh` endpoint over the ClusterMesh is
   UNREACHABLE (the #5178 positive-liveness gate — a stalled local stream with
   region-A still reachable is a replication fault, never a region kill, and does
   NOT promote). It waits `autoPromote.primaryDownHoldSeconds` (120s, so an
   intra-region primary restart never triggers), respects a `startupGraceSeconds`
   window (a fresh catching-up replica can never trip it), and — since
   bp-cnpg-pair ≥ 0.2.16 (#5220) — is **ARMED** only after it has OBSERVED the
   pair reach a stable STREAMING steady-state (walreceiver status=streaming held
   continuously for `autoPromote.steadyStateArmSeconds`, 180s); a region-A-down
   signal BEFORE the first stable stream is a convergence-time transient (a
   primary restart-storm on a still-converging pair — hw273 G12) and NEVER
   promotes, so #5219's suspend latch can never cement a false positive. It then
   confirms the failover-readiness probe is Ready (LSN apply==receive, #5133) and
   executes the promote + LATCH below ITSELF — zero operator action, expected
   promotion ~2–4 min after the kill. The controller-side Continuum orchestration cannot do
   this: it lives on region-a and dies with it (#5137). Evidence lands as
   `catalyst.openova.io/dr-auto-promoted-at` + `…/dr-auto-promote-latched-at` on
   the region-B HR + the dr-promoter pod log. The manual command remains the
   fallback (and is exactly what the actor runs). **Promote the replica by
   flipping the region-B HelmRelease DESIRED state, then SUSPEND the HR to latch
   it** — NOT the live Cluster CR:
   ```bash
   # STEP 1 — drive the failed-over DESIRED state (#5125 Defect-1):
   kubectl --kubeconfig <region-b> -n <ns> patch helmrelease bp-cnpg-pair \
     --type merge -p '{"spec":{"values":{"cnpgPair":{"replica":{"promoted":true}}}}}'
   # → chart re-renders the replica Cluster CR with replica.enabled:false → CNPG promotes it writable.
   # STEP 2 — LATCH it durable (#5178 Defect-B): once replica.enabled:false has
   # rendered, suspend the HR so flux can no longer revert it.
   kubectl --kubeconfig <region-b> -n <ns> patch helmrelease bp-cnpg-pair \
     --type merge -p '{"spec":{"suspend":true}}'
   ```
   🛑 The HR-value patch ALONE is NOT durable (hw266 G12, #5178): `spec.values` is
   an ATOMIC RawExtension wholly owned by the flux Kustomization, so its next SSA
   re-apply DROPS the nested `promoted` key and helm re-demotes the survivor →
   promote/demote timeline-divergence flap (TL2→TL25). `spec.suspend` is a field
   the Kustomization does NOT own, so it survives drift-correction and freezes
   helm on the promoted release. (The actor sets both automatically; do STEP 2 by
   hand only when `autoPromote.enabled=false`.)
   🛑 Also do **NOT** `kubectl patch` `spec.replica.enabled=false` on the live
   Cluster CR: a drift-enabled HelmRelease owns it, so helm-controller's "correct
   cluster drift" REVERTS the patch mid-outage and silently re-demotes the
   survivor (hw256 G12, T0+2m07s). (The `Continuum` CR orchestration path is the
   automated equivalent — PR #2072/#2074.)
3b. **SAMPLE EVERY PAIR, NOT JUST `bp-cnpg-pair` (#5623).** A 2-region Sovereign
   runs FOUR CNPG DR pairs, and until 2026-08-04 only one of them could promote.
   On hw292 (2026-08-03) `bp-cnpg-pair` promoted at T0+2m16s with RPO=0 while
   `shared-pg-replica`, `shared-pg-b-replica` and `shared-pg-c-replica` each
   stayed `pg_is_in_recovery() = t` for the WHOLE outage — keycloak is a
   shared-pg consumer, so the auth path could not recover in region-B even in
   principle, behind a gateway that answered a correct-looking 503. A walk that
   samples only the cnpg-pair line reports Pillar 3 GREEN on a Sovereign whose
   platform databases are all read-only. **The falsifiable per-pair assertion:**

   | Pair (region-B object) | Chart | Mechanism | Must promote within | Observe |
   |---|---|---|---|---|
   | `cnpg/cnpg-pair-bp-cnpg-pair-replica` | bp-cnpg-pair ≥0.2.14 | `dr-promoter` | ~2–4 min, zero touch | `dr-auto-promoted-at` on the region-B HR |
   | `shared-data/shared-pg-replica` | bp-postgres ≥0.2.18 | `dr-promoter` | ~2–4 min, zero touch | `dr-auto-promoted-at` on `bp-postgres-shared` |
   | `shared-data/shared-pg-b-replica` | bp-postgres ≥0.2.18 | `dr-promoter` | ~2–4 min, zero touch | `dr-auto-promoted-at` on `bp-postgres-shared-b` |
   | `shared-data/shared-pg-c-replica` | bp-postgres ≥0.2.18 | `dr-promoter` | ~2–4 min, zero touch | `dr-auto-promoted-at` on `bp-postgres-shared-c` |
   | per-Org `wordpress-db-replica` | bp-wordpress-tenant | **`manual`** | never automatically | `catalyst.openova.io/dr-promotion-mechanism` on the standby Cluster CR |

   The count is the assertion. Region-B must hold **four** `*-dr-promoter`
   Deployments during the outage, not one:
   ```bash
   KUBECONFIG=<region-b> kubectl get deploy -A -o name | grep dr-promoter   # want 4
   KUBECONFIG=<region-b> kubectl get cluster.postgresql.cnpg.io -A \
     -o custom-columns=NS:.metadata.namespace,NAME:.metadata.name,PRIMARY:.status.currentPrimary
   # then, per standby, the ground truth — a promoted standby answers `f`:
   #   psql -tAc 'select pg_is_in_recovery()'
   ```
   Sample **both** regions and sample **repeatedly** through the outage window: a
   single post-recovery sample cannot distinguish "promoted at T0+2m" from "never
   promoted and region-A came back". `bp-wordpress-tenant` is the known
   exception, declared not inferred — its standby carries
   `catalyst.openova.io/dr-promotion-mechanism: manual` precisely so a walker
   reads the gap off the live object instead of discovering it by killing a
   region. Making that pair automatic is tracked on #5623; the catalog-wide
   source gate is `scripts/check-dr-pairs-declare-promotion.sh`.

4. Verify the write made it across — zero-tx-loss (RPO=0)
5. Reverse: `scripts/region-kill-drill.sh recover --arm` os-starts region-a.
   **AUTOMATIC (bp-cnpg-pair ≥ 0.2.18, #5245)** — the failback now converges
   with zero operator action, in three coordinated moves:
   - **Durable handoff + latch lift** (region-B dr-promoter): once the
     promotion is latched+rendered, the actor writes it into the SOURCE —
     `SOVEREIGN_CNPG_PAIR_PROMOTED="true"` on the bootstrap-kit
     Kustomization's `postBuild.substitute` (slot 16b renders
     `replica.promoted` from it) — verifies the HR renders promoted=true,
     then **un-suspends** the HR itself. Flux thereafter RE-AFFIRMS the
     failed-over topology; no forever-frozen HR. (Every actor write uses a
     custom `--field-manager` — kustomize's cleanup strips `kubectl*`-managed
     fields on each reconcile, the hw275 mid-recovery re-demote root cause.)
   - **TL-ahead re-promote** (region-B dr-promoter): a standby whose own
     timeline exceeds its REACHABLE source's (`IDENTIFY_SYSTEM` arithmetic —
     the hw275 `timeline 1 of the primary is behind recovery timeline 2`
     wedge, #5220-B) is re-promoted through the substitute seam: that line
     holds every acknowledged commit (the lower-TL side is write-fenced by
     its unsatisfiable `FIRST 1`), so re-promoting it is data-safe.
   - **dr-failback** (region-A, side=primary): on POSITIVE proof — local
     writable on TL n, the pinned sync standby ABSENT, peer WRITABLE on an
     EQUAL-or-higher timeline over the `-replica-mesh` global Service
     (chart 0.2.19 #5245: equality included — on hw277 region-A's os-start
     HA failover matched the survivor's TL and the strict gate deadlocked
     in split-brain; the sync fence is the authority proof, and every
     peer-probe failure reason now logs fail-loud), held 120s —
     region-A demotes via `SOVEREIGN_CNPG_PAIR_DEMOTED="true"` (the primary
     Cluster CR re-renders as a pg_basebackup replica cluster of region-B)
     and the stale Cluster CR is deleted so helm re-creates it and the
     basebackup clones region-B's line. Discarded: only region-A's
     never-acked WAL tail (the RPO=0 contract). Evidence:
     `dr-failback-started-at` / `-recloned-at` / `-converged-at` annotations
     on the region-A HR + both actors' pod logs.
   🛑 **Sample the failback on ALL FOUR pairs, not just `cnpg-pair` (#6149).**
   Until `bp-postgres` 0.2.23 this whole step was true of exactly ONE pair. On
   the hw293 G12 walk (2026-08-11, dep `a0077ba47e3720e5`) the deployment census
   after region-A returned was **4 `dr-promoter`s in region B against 1
   `dr-failback` in region A** — `cnpg-pair`'s. The three `shared-pg` pairs
   promoted correctly and then had nothing to bring them back: `shared-pg` (which
   carries **keycloak**) and `shared-pg-b` were left **DUAL-WRITABLE on divergent
   timelines**, both sides `pg_is_in_recovery()=false` with different row counts
   of the same table. That state does not self-resolve and is invisible to a
   region-B-only sample. `bp-postgres` 0.2.23 ships the same `dr-failback` with
   the same chain, per-instance substitutes
   (`SOVEREIGN_SHARED_PG{,_B,_C}_DEMOTED` — three installs share ONE
   bootstrap-kit Kustomization), and a producer-side invariant that makes a
   promoter without a failback unrenderable
   (`bp-postgres.drPairCapable`). **The walk assertion is the CENSUS, not the
   presence of any one actor**: `dr-promoter` count in region B must equal
   `dr-failback` count in region A. Anything else is the #6149 geometry.
   ```
   kubectl --context <region-b> get deploy -A -l catalyst.openova.io/role=dr-promoter
   kubectl --context <region-a> get deploy -A -l catalyst.openova.io/role=dr-failback
   ```
   🛑 **#6148 — the peer-ahead hold is WRITE-GUARDED; sample the guard, do not
   assume it.** region A comes back a writable primary on a doomed line and would
   otherwise accept writes for the whole ~120s hold, which the re-clone then
   discards. `bp-cnpg-pair` 0.2.24 and `bp-postgres` 0.2.23 close that window: on
   peer-ahead DETECTION the failback actor applies a `CiliumNetworkPolicy` named
   `<pair>-write-guard` that denies `:5432` to everything except the pair's own
   Pods and the failback Pod, and removes it on every path that clears the hold
   clock. Two things to sample, because both failure modes are silent:
   ```
   # during the hold — the guard must EXIST
   kubectl --context <region-a> get ciliumnetworkpolicy -A | grep write-guard
   # after convergence — it must be GONE (a stuck guard leaves :5432 denied)
   kubectl --context <region-a> logs deploy/<instance>-dr-failback -c actor | grep WRITE-GUARD
   ```
   `guard_on` is deliberately non-fatal, so a `WARN: WRITE-GUARD could not be
   applied` line means the failback ran with the window OPEN — the end state will
   still be correct, but a region-A-local client may hold an acknowledged write
   that later vanishes.

   **End state**: region-B primary, region-A streaming replica, both HRs
   unsuspended, topology rendered from source. The **controlled switchback**
   to original roles stays a sovereign-admin action: demote region-B and
   restore region-A by resetting BOTH substitutes
   (`SOVEREIGN_CNPG_PAIR_PROMOTED`/`_DEMOTED` for slot 16b, and
   `SOVEREIGN_SHARED_PG{,_B,_C}_DEMOTED` for slots 16a/16c/16d → `"false"` on
   each region's bootstrap-kit Kustomization) during a maintenance window —
   automate via the CNPG demotion-token handshake is follow-up on #5245.
   🛑 **#6874 D3 — consumers on the DEMOTED side must write through the global
   write alias, never the region-local `-rw`.** After a demotion the local
   `<instance>-rw` is a read-only standby of the promoted region; hw307
   (2026-09-07 07:26–07:55Z) had Gitea, Harbor and Keycloak on region A pinned
   to `shared-pg-rw` and logging `cannot execute … in a read-only transaction`
   (Gitea 45/5 min, Keycloak 28/5 min) until the switchback. `bp-postgres`
   ≥ 0.2.29 renders the hub Secrets' `host`/`uri` as `<instance>-mesh-rw` in
   every shape that publishes the alias (the pre-flip window, the slot shape,
   the demoted primary — not only post-flip active-hot-standby), and cloud-init
   keys the scalar `SOVEREIGN_{GITEA,HARBOR,KEYCLOAK}_PG_HOST` on the same
   multi-region signal so the primary region dials the alias too; the alias is
   CNPG-managed on the steady primary and the primary-demoted stub after a
   demotion, so it follows the writable side with no consumer change. A running
   Pod reads its DB host once at start-up: after upgrading a LIVE Sovereign onto
   this chart the shared consumers (Gitea, Harbor, Keycloak, plus any
   hub-Secret consumer such as Grafana / powerdns-admin) need ONE rollout
   (`kubectl -n <ns> rollout restart statefulset/<app>`) to adopt the rewritten
   host; a fresh prov renders it from the first reconcile.
   🛑 **#6874 D1 — a Cluster the failback actor deletes is NOT re-created by a
   plain reconcile request.** hw307 (2026-09-07 06:10–07:26Z): the divergence
   escalation deleted region A's `shared-pg` for the re-clone and patched only
   `dr-failback-recloned-at`; the HR's stored release already held the demoted
   manifest, so helm-controller answered `release in-sync with desired state`
   and `shared-pg-rw` stayed absent for 75 min (Gitea, Harbor, Keycloak down,
   every umbrella upgrade hung). `bp-postgres` ≥ 0.2.27 / `bp-cnpg-pair` ≥ 0.2.25
   force the render themselves after every delete and re-force every ~120 s
   while the Cluster is absent (`RE-CLONE PENDING` … `RE-CLONE RENDERED` in the
   actor log). The manual recovery, and what the actor now does:
   ```
   T=$(date -u +%s); kubectl --context <region-a> -n flux-system annotate helmrelease bp-postgres-shared \
     reconcile.fluxcd.io/forceAt=$T reconcile.fluxcd.io/requestedAt=$T --overwrite
   ```
   `forceAt` must EQUAL `requestedAt`; helm-controller then runs a forced
   upgrade that re-creates the missing Cluster from the release manifest.

   **Executable switchback — the sequence that worked on hw307 (2026-09-07),
   per pair (`<instance>` = `shared-pg` / `-b` / `-c`, cnpg-pair likewise).**
   `topology.promoted: false` alone CANNOT demote a CNPG primary in place — the
   pair rides the legacy `replica.enabled` API, which has no demotion token — so
   region B is re-cloned from region A:
   1. Fence region B so it stops accepting writes:
      `kubectl --context <region-b> -n shared-data annotate cluster <instance>-replica cnpg.io/fencedInstances='["*"]'`.
   2. Verify region A has replayed everything B ever wrote: A's
      `pg_last_wal_replay_lsn()` ≥ B's last `pg_current_wal_lsn()`.
   3. Set `SOVEREIGN_SHARED_PG{,_B,_C}_DEMOTED=false` (`SOVEREIGN_CNPG_PAIR_DEMOTED`
      for slot 16b) on region A's bootstrap-kit Kustomization
      (`spec.postBuild.substitute`) and wait for `pg_is_in_recovery()=false` on A.
   4. Delete B's Cluster (`<instance>-replica`), set B's HelmRelease
      `spec.suspend=false` and `spec.values.topology.promoted=false`, then force
      it (`forceAt` = `requestedAt`, as above). Delete first, force second: the
      forced render finds no Cluster and gives the new one a new archive. The
      archives of its earlier lives stay in the object store; the ConfigMap
      `<instance>-replica-archives` names them (§2.30).
   5. Confirm B streams from A: `pg_stat_wal_receiver` shows `streaming` and the
      Cluster reports `ConsistentSystemID=True`.

   **PLANNED cross-region switchover WITH a demotion token (`bp-cnpg-pair` ≥
   0.2.29 + `bp-continuum` ≥ 0.1.13, opt-in).** With
   `SOVEREIGN_CNPG_PAIR_DISTRIBUTED=true` on EVERY region's bootstrap-kit
   Kustomization, both halves render CNPG's distributed topology
   (`spec.replica.{self,primary,source}`), and the console "Switch over…"
   runs losslessly across the two API servers with no re-clone: the
   continuum-controller sets `SOVEREIGN_CNPG_PAIR_ACTIVE_PRIMARY=<peer>` on the
   current primary's Kustomization (CNPG demotes in place and publishes
   `status.demotionToken`), then `ACTIVE_PRIMARY=<self>` +
   `SOVEREIGN_CNPG_PAIR_PROMOTION_TOKEN=<token>` on the standby's (CNPG
   promotes only after replaying up to the demotion checkpoint). Region B is
   reached through `catalyst/cutover-secondary-kubeconfigs`; field manager
   `continuum-switchover`. Preflight refuses while either DR seam above is
   latched (`…_PROMOTED` / `…_DEMOTED=true`) — that episode's switchback is
   the re-clone sequence above. Never patch the Cluster CRs by hand.
   🛑 **#6874 D2 — a CNPG local failover is NOT a region kill (`bp-postgres`
   ≥ 0.2.28 / `bp-cnpg-pair` ≥ 0.2.26).** The promoter's original liveness probe
   was a `pg_isready` of `<instance>-mesh`, which selects
   `cnpg.io/instanceRole: primary` ONLY — so it went dark whenever region A had
   no ELECTED primary, not only when region A was gone. hw307 (2026-09-07
   06:02–06:05Z): region A lost one Pod of a 3-instance cluster with all five
   nodes Ready, CNPG's own failover started 98 s later (`Current primary isn't
   healthy, initiating a failover`, then ~30 s of `Wrong target primary`), the
   120 s `primaryDownHoldSeconds` expired first, and a single-Pod outage became
   a cross-region promotion plus the whole demote / re-clone / switchback
   sequence above. The promoter now probes a second, ALL-INSTANCES alias
   `<instance>-mesh-any` (`cnpg.io/cluster` only, no role term; rendered in every
   multi-region shape on both regions) and keeps TWO clocks:
   - primary alias dark + ANY instance answers → actor log
     `region-A ALIVE but PRIMARY-LESS Ns < 600s — local failover expected,
     waiting`; only `topology.autoPromote.primaryMissingHoldSeconds` (default
     600) runs, so CNPG's local failover is left to finish, while a region whose
     standbys answer but never elect a primary still fails over eventually.
   - primary alias dark + NOTHING answers → `region-A UNREACHABLE (no instance
     answers) Ns < hold 120s — waiting`; the fast `primaryDownHoldSeconds` clock,
     unchanged.
   Sample which state held before reading a promotion as a region kill:
   ```
   kubectl --context <region-b> -n shared-data logs deploy/<instance>-dr-promoter -c actor | grep -E 'PRIMARY-LESS|UNREACHABLE|PROMOTING'
   kubectl --context <region-b> -n shared-data get svc <instance>-mesh-any -o jsonpath='{.spec.selector}'   # cluster-only, no instanceRole
   ```
   The WAL-receiver-absent precondition, the steady-state arm, the
   failover-readiness gate and the never-promote-while-the-peer-streams rule are
   unchanged; the `dr-auto-promote-reason` annotation now names which clock
   expired.
   🛑 **#6874 D5 — the promoter's `/shared/diverged` anti-flap marker is
   self-clearing (`bp-postgres` ≥ 0.2.30 / `bp-cnpg-pair` ≥ 0.2.27).** The
   signals container writes the marker when it sees the local cluster out of
   recovery; nothing ever removed it. hw307 (2026-09-07, region B): the marker
   landed at 07:33Z during the failover episode and, after the controlled
   switchback above, B was a healthy streaming replica again
   (`replica.enabled=true`, `ConsistentSystemID=True`, `pg_stat_wal_receiver`
   streaming) yet every un-suspend of its HelmRelease was re-frozen within one
   tick (`LATCHED (self-heal): HR … spec.suspend=true VERIFIED`), which blocked
   B's chart upgrade until the marker was removed by hand (`rm /shared/diverged`
   in the promoter Pod, the `dr-auto-promote*` annotations dropped,
   `suspend=false`). The actor now clears the marker itself the moment it
   observes the local cluster as a consistent streaming replica — all three of
   `replica.enabled=true`, the Cluster condition `ConsistentSystemID=True`, and
   the signals container's fresh per-tick local state `streaming`
   (`/shared/local-state`) — logging `DIVERGENCE CLEARED: local cluster is a
   consistent streaming replica again — self-heal latch released`, and if the HR
   is still suspended by the actor's own latch (`dr-auto-promote-latched-at`
   present, `promoted` not `true`) it un-suspends it and drops the
   `dr-auto-promote*` annotations (`LATCH RELEASED …`). A latch whose HR still
   carries `promoted: true` is legitimate and never touched, and the diverged
   self-heal arm (on `bp-cnpg-pair` also the #5245 handoff arm, which would
   otherwise flip the substitute and re-promote) no longer fires while the
   cluster is a consistent replica. Step 5 of the switchback therefore needs no
   promoter-side manual step; if an HR stays frozen after B streams, read the
   actor log:
   ```
   kubectl --context <region-b> -n shared-data logs deploy/<instance>-dr-promoter -c actor | grep -E 'DIVERGENCE CLEARED|LATCH RELEASED|LATCHED'
   ```
   🛑 **A promotion must not re-key the bootstrap owner, and the promoted
   survivor must be reachable by its OWN consumers (`bp-postgres` ≥ 0.2.31,
   hw307 2026-09-13 → 2026-11-06).** hw307 ran failed over for 52 days and
   region B's consumers never recovered, for two chart reasons. (1) The
   region-B follower's `bootstrap.pg_basebackup` carried `database`/`owner`
   and no `secret`; CNPG keeps that application-database declaration dormant
   while `replica.enabled=true` and activates it on the promotion tick, so the
   operator minted `shared-pg-replica-app` / `shared-pg-b-replica-app` /
   `shared-pg-c-replica-app` with random passwords and ALTERed `harbor`,
   `grafana` and `org` to them — harbor-core, jobservice and Grafana then
   failed `28P01` against the canonical `harbor-database-secret` /
   `grafana-database-env` in BOTH regions, while non-owner roles (gitea,
   keycloak) kept authenticating. The follower and the demoted rejoin shape
   now name the primary's application Secret in `pg_basebackup.secret`
   (absent on the replica side → CNPG mints nothing and the WAL-streamed hash
   survives). (2) `<instance>-allow-replication-to-replica` admitted no local
   consumer: once the global `-mesh-rw` alias re-homed onto the promoted
   replica (#6753), region-B keycloak logged `Trying to connect to PostgreSQL
   server shared-pg-mesh-rw … timeout` and gitea's init never passed, while
   region-A consumers (peer-identity CNP) reached the same Pods. The replica
   side now carries the primary's any-namespace `:5432` consumer rule. Also
   in 0.2.31: the #6148 write-guard's `ingressDeny` selector gains
   `k8s:io.kubernetes.pod.namespace Exists` — without it the deny was limited
   to shared-data Pods by the same implicit same-namespace AND the #4854 allow
   rules document, so it fenced none of the consumers it was built for.
   Sample on a Sovereign that promoted on an older chart:
   ```
   # an owner re-key leaves a CNPG-owned `<instance>-replica-app` Secret on region B …
   kubectl --context <region-b> -n shared-data get secret -o name | grep -- '-replica-app'
   # … and the owner authenticates ONLY with that Secret's password (canonical one 28P01s):
   P=$(kubectl --context <region-b> -n shared-data get secret <instance>-replica-app -o jsonpath='{.data.password}' | base64 -d)
   kubectl --context <region-b> -n shared-data exec <instance>-replica-1 -c postgres -- \
     env PGPASSWORD="$P" psql -h <instance>-replica-rw -U <owner> -d <db> -tAXc 'select 1'
   ```
   The repair is the realign on the WRITABLE side: `ALTER ROLE <owner>
   PASSWORD '<canonical>'` with the value from region A's `<instance>-<owner>`
   Secret, then delete the stray `<instance>-replica-app` Secret so CNPG
   cannot re-assert it (the replica-side chart never names it again).
   🛑 **A failed-over pair reports itself (continuum-controller, same
   change).** The 2-region standby probe runs against the LOCAL `-rw`; after
   a failover that is the demoted follower's designated primary streaming to
   its own in-cluster standbys, so every `dr-shared-pg*` Continuum on hw307
   read `phase=Healthy / primaryRegion=A / StandbyAvailable=True` for 52 days
   while region B held the writer. The controller now reads the local half's
   `spec.replica.enabled` first: a pair-role primary that is itself a replica
   cluster is reported `phase=FailedOver`, `status.primaryRegion=<the
   failover target>`, `StandbyAvailable=False` with reason **`PrimaryDemoted`**
   (`hotStandbyAbsent=true`), `Ready=True` (the service is up, in the other
   region); the lag-breach auto-switchover is suppressed on that pair. The
   console's Switch-over control is then disabled (the "standby" is already
   the writer) and UAT row G3 reads the failover instead of a false green.
   `kubectl --context <region-a> get continuums.dr.openova.io -A -o custom-columns=NAME:.metadata.name,PHASE:.status.phase,PRIMARY:.status.primaryRegion,STANDBY:.status.standbyAvailable`
   is the one-line check; `FailedOver` + the standby region in PRIMARY means
   the controlled switchback above is owed.
   🛑 **Timeline-divergence signal (#5220/#5245)**: the dr-promoter still
   records `catalyst.openova.io/dr-timeline-diverged-at` on the region-B HR
   when a side cannot stream from a REACHABLE peer — on ≥ 0.2.18 the wedge
   then AUTO-RESOLVES via the TL-ahead re-promote + failback above; the
   annotation remains the audit trail (plus `dr-tl-ahead-repromoted-at` when
   the re-promote fired). On < 0.2.18 the re-clone stays this manual step:
   un-suspend the region-B HR, set `replica.promoted:false`, delete the
   diverged Cluster's PVCs + re-basebackup from the live side.

Test harness lives at the D31 acceptance test (PR #2075).

### 6.2 Continuum CR + lease witness

`Continuum` (group `dr.openova.io/v1`) orchestrates switchover with a Cloudflare-KV or DNS-quorum lease witness (anti-split-brain). Schema in `products/continuum/chart/crds/continuum.yaml`. Controller lives in EPIC-6 (#1101).

**Rolling Continuum back to a version before the lease branch.** The lease of a move is a file in Git, `continuum/transitions/<group>.yaml` (in the Sovereign region repository below `clusters/<fqdn>/`), on the branch `continuum-leases` (ADR-0015). On `main` the same path holds a mark, `holder: moved-to-continuum-leases`. An earlier version obeys the mark as a lease of another holder: after a rollback it starts no move of that group, also not when a region is lost, until the mark is removed. The sovereign-admin removes it, per group, with one commit on `main` in the writer's Gitea that deletes the file, when all of this holds:

1. Every region runs the earlier version.
2. No move runs: every region file of the group's Applications names the same primary, and that region's database is the running primary.

This concerns more than the groups that have moved. Every database whose chart declares the standby rule of ADR-0062 is marked within minutes of the upgrade, also an idle one. If the step is forgotten, nothing is seen at first; when a region is lost, the surviving region promotes none of those databases. In a clone of each repository that holds region files, on `main`, first list the marks, then delete them:

```bash
git grep -l 'moved-to-continuum-leases' -- '*continuum/transitions/*.yaml'
git rm -- <each file of a group for which both conditions hold>
git commit -m "continuum: remove the hand-over marks after the rollback" && git push origin main
```

The step is done when the first command prints nothing. A push that is refused because `main` moved: pull, list again, repeat.

In the middle of a move do not delete the mark: the earlier version does not see the record and the demotion token of that move. Install the newer version again, let the move finish, then roll back. A later upgrade hands the lease over again; the lease that the branch still holds from before is ignored.

**A move that is stuck and still renews on `main`.** A move that was already running at the upgrade keeps its lease on `main` until it ends. If it does not end, each renewal (about two a minute, also when the move is Failed) is a commit on `main`, and the other changes of that Organization wait. You see that it is this when all three hold:

1. The Continuum of the group is not Ready with the reason `TransitionFailed` or `Transitioning` for longer than its phase timeout.
2. In the Organization's repository, the history of `continuum/transitions/<group>.yaml` on `main` grows by commits `continuum(<region>): <group> — ...`, and the file's `holder` is a region, not `moved-to-continuum-leases`.
3. The Kustomization of the Organization's intent waits for its dependency.

First read the condition's message: it names the step and what it waits for. To end the move, set the Primary in the placement back to the region that the file names under `transition.from`. Continuum then names that region in every region file again and the lease is released; the next move uses the lease branch. This is for a move whose new region is not promoted yet (its region file does not name itself). After the promotion, setting the Primary back is a move of its own, with its own demotion token.

**A region is lost during the upgrade.** A surviving region that still runs the earlier version does not promote a group that carries the mark, also when the policy allows it. Upgrade Continuum in the surviving region: it then reads the lease branch and acts by the group's policy. Do not delete the mark for this while any region runs the newer version.

**A lost region answers again while the group moves away from it.** Nothing is to be done by hand. An Application whose database is not promoted yet moves on as in a planned move: Continuum demotes the database in the returned region and promotes the new one with that demotion's token. `status.transition.lossMode` is then false. The step waits until Flux in the returned region has applied the region file; the condition's message says "answers again" and names the region. If it waits longer than the phase timeout, read that region's Flux first.

A region counts as lost only when it has been silent for the whole of `regionLossSeconds` without a break, measured again at each promotion. One missed answer after its return is no loss, and a region that answers once and falls silent again is waited for from the start. When Continuum itself restarts during such a move, it counts from its own start: the next promotion without a token comes at most `regionLossSeconds` later. That is on purpose. Waiting costs time; a promotion too early costs what the other region has written.

Some messages of a move are about a region that answers. None of them needs a commit by hand; where Continuum waits, a commit would not be applied there either.

- *"region ... has not applied primary=..."* Flux in that region is late or stands still. Continuum changes the primary in a region's file again only after the change before has arrived there. Read Flux in that region.
- *"does not show whether it runs as a primary"* or *"does not show whether it promoted"*. The region's database cluster reports no instance, or could not be read. Nobody is promoted on that. Bring its Pods back, or read why the region's API refuses the read. If the region falls silent instead, it is judged by `regionLossSeconds` as above.
- *"answers again and is demoted in ..."* the other region was given the right to go on alone and did not use it. Continuum waits until `regionLossSeconds` have passed since then, gives the right back and demotes the last writer.
- *"promote with the token of the newest demotion"* is a commit, no wait: the last writer was demoted once more after the new primary was named, and Continuum replaced the token by itself.
- *"its demotion token is outdated: follow that region again ..."* is a commit, no wait: as above, but that last demotion ended without a token. Continuum takes the name back and demotes the last writer once more.

Three limits remain, and in each of them writes of the returned region can be lost:

1. *The promotion is already committed.* A promotion committed while the region was lost stands, also when the region answers before Flux has applied that commit. The database in the returned region becomes a replica, and writes that region had not sent before the loss are not in the new primary.
2. *The returned region accepts writes until its own Flux applies its region file.* Nothing stops its old primary before that. What users write there in that time is lost for each Application whose database was already promoted in the other region. For an Application that was not promoted yet nothing is lost: its database is demoted first, and the new primary waits for its last write.

3. *The write of the promotion was already sent.* Continuum asks a silent region once more right before it writes a promotion, with a token or without one, and writes nothing when it answers. A request that has left Continuum cannot be called back: where the Git server completes it late, and the region answers meanwhile, the promotion stands as in the first limit.

To keep the time of the second limit short, read Flux in the returned region first: `flux get kustomizations -A` there shows whether it has applied the newest commit.

**Blocked, "region files disagree on the primary".** Continuum promotes nothing, because the files do not say where the writer is; the message names the recorded move that does not explain them. One cause is a lease branch put back to an older state. What ends it is one commit that names the right region. The wrong region is promoted without a demotion token, and writes are lost, so read the databases first, not the files and not the console.

*Read.* In every region of the placement, with that region's own access, for the database of each Application of the group:

```bash
kubectl get clusters.postgresql.cnpg.io -A -o json | jq -r '.items[]
  | [.metadata.namespace, .metadata.name,
     "runs-primary=\(if .status.instancesReportedState then ([.status.instancesReportedState[].isPrimary] | any) else "unknown" end)",
     "demotion-token=\((.status.demotionToken // "") != "")"] | @tsv'
```

A database is the running primary when `status.instancesReportedState.<pod>.isPrimary` is `true` for one of its Pods. Do not go by `status.currentPrimary` or `spec.replica.primary`: a replica Cluster has them too. `unknown`, or a region you cannot read, is not "no": bring that region or its Pods back and read again before you commit anything.

*Then one of three cases.*

1. **Exactly one region runs the primary.** Name that region, in one commit on `main`, in every region file of every Application of the group (`openova.topology.primary` in the values of the `HelmRelease`; leave the other fields). The group is then Ready, or a move that is still wanted starts from there with a new demotion token. An old recorded move to that same region is closed by itself, once every other region answers and runs no primary. Until then the group is Blocked with "two databases may run as the primary", and the message names the region: bring it back if it does not answer; if it runs a primary for longer than Flux needs to apply the commit, go on with case 2. Do not change the files again and do not delete the lease file for this.
2. **Two regions run a primary. Stop: name none.** Both databases may have taken writes, and the one you do not name loses its own. Leave the region files and the lease as they are. Stop the writes: in both regions suspend the Application's `HelmRelease` and the Flux Kustomization that applies it, then scale the Application's own workload (not the database) to zero and check that it stays there. Take a backup of both databases. Let the owner of the data say which one is kept, and take over by hand what only the other one holds. Only then set the Application's Primary to the kept region, so that no move starts, name that region as in case 1, and resume both in both regions. The other database must come back as a replica of the kept one; if its Cluster does not become Ready, it has to be cloned again.
3. **No region runs a primary, and every region was read.** The old primary was demoted and nothing was promoted after it. Two reads must agree on that region. First, its Cluster is the only one that shows a demotion token (`status.demotionToken`). The token alone is not enough: a region demoted in an EARLIER move can still show the token of that move, and it is then the region that is behind. Second, it is also the last one whose own region file named itself, in the history of `main`. In a full clone of the repository with the region files, run this once per region and Application:

   ```bash
   git log -1 --first-parent -m --format='%cI %h %s' -G 'primary: <region>$' origin/main -- regions/<region>/apps/<application>.yaml
   ```

   It prints the last commit in which the region's own file began or ceased to name that region. The region with the newest of these commits is the last one. If both reads give the same region, for every Application of the group, it holds every write: name it as in case 1. If they differ, if no region or more than one shows a token, or if two region files name their own region now, name none, take the backups and treat it as case 2.

If the group is `TransitionFailed` after case 1 and the message still speaks of the recorded move, Continuum could not read the running primary at that moment. Read the databases again. When the named region is still the only one that runs a primary, delete the group's lease file `continuum/transitions/<group>.yaml` on the branch that holds it: `continuum-leases`, or `main` when the file there names no `moved-to-continuum-leases`. Never delete it while the region files disagree.

**Do not leave the upgrade half done.** While one region still runs the earlier version and the lease on `main` is not yet marked, that region follows an outdated record as it always did, and the protection above does not hold. Upgrade Continuum in every region of the Sovereign in one go, and start no move of a Primary in between. The same holds for each later version: no planned move during a rolling upgrade of the controller. An earlier and a newer Continuum that act in turns on one move follow different rules for its tokens, and the earlier one does not keep what the newer one recorded about the last writer.

Required pattern: lease-based failover with cloud-witness. DMZ data plane over public IPs with WireGuard encryption (never RFC1918 tunnels depending on cloud-provider VPC peering).

**A failed version upgrade of such an Application does not return to the old version by itself.** This holds for an `active-hot-standby` or `active-passive` Application that a `Continuum` governs. Which region is the Primary is a value of its release, so a rollback would also undo a move of the Primary. Flux tries the failed upgrade again one minute after each failure, on the state it reached. The way back is a change of the desired state: set `spec.blueprintRef.version` of the `Application` to the old version; Flux then upgrades to that one. While a try runs, up to 15 minutes, the Application reads `Provisioning`; the cause of the failure before stands in the condition `Released` of the `HelmRelease`, in the region where it fails. An Application of another placement keeps Flux's rollback.

**Writes wait and nothing ends it.** The Continuum of a shared database says `StandbyWaiting` for longer than `regionLossSeconds`. Five causes have no bound of their own:

- The message says "does not say whether its standbys follow": the writer's metrics cannot be read. A sovereign-admin takes `peerStandby` out of the region file of the WRITER's region, by one commit in the writer's Gitea. The step, what it costs and when the value returns are in `platform/postgres/README.md`.
- The message says "runs as a primary too": two regions run a primary. Do not take the value out before a person has decided which of the two stays: the writer would confirm alone beside the other.
- The Git server does not answer. No step of the product ends the wait then: bring Git back first.
- The message says "which region holds the writer lease is not known now": the witness does not answer this region, and no region commits without it. Bring the way to the witness back; the release follows at the next evaluation.
- The other region holds the writer lease and is lost or cut off. This region goes on alone only as the holder, because the other one could promote its own copy meanwhile. Promote the Git writer to this region (automatic promotion does it by itself); the release follows at the next evaluation. If the other region has taken over already, leave the wait: this database becomes the standby there.

**A region is lost and no other one is promoted.** The Continuum says "is not promoted, because `<region>` may have confirmed writes that `<other>` does not have". The lost region went on alone before it was lost, so its writes exist only there. Bring it back; the group goes on by itself. Only when it is gone for good, and the writes since it went on alone are given up: name the other region as `primary` under `openova.topology` in the file of every region in Git, and as the Primary in the placement. This cannot be undone, and the lost region must not start again with its old database.

### 6.3 cnpg-pair Blueprint (PR #2071)

`bp-cnpg-pair` ships two independent CNPG clusters across two regions over Cilium ClusterMesh, with synchronous replication ([ADR-0054](adr/0054-paired-database-write-confirmation.md)). Cross-region pairing via `ReplicaCluster` over ClusterMesh. CRD: `cnpgpair.dr.openova.io/v1` in `products/catalyst/chart/crds/cnpgpair.yaml`.

Provisioning generalised beyond WP-only by PR #2073 (`feat(provisioning): generalize bp-cnpg-pair install path`).

### 6.4 Inter-region transport

Inter-region = DMZ WireGuard over **PUBLIC IPs** ALWAYS. Cilium ClusterMesh apiserver via LoadBalancer (NEVER NodePort). Provider-mix canonical (different regions can be different providers).

### 6.5 Existing-Sovereign migration

There is no in-place recovery for a cluster whose Flux controllers have been deleted (see §2.7). For zero-tx-loss claims to hold, validate on the topology you claim: never report multi-region pass against a single-region prov.

**The parent's DNS key (SOV-311).** A Sovereign holds no key to the parent's PowerDNS since SOV-311: on upgrade the seed builder removes `POWERDNS_API_KEY` from `flux-system/bootstrap-seed`. The parent rotates its DNS key once its Sovereigns have taken this change; until then the key a Sovereign held stays valid. A Sovereign provisioned before the delegation story (SOV-310) cannot take this change by upgrade: its wildcard certificate names an issuer the upgrade removes, and it has no delegation. It is installed fresh.

**An older billing Pod (SEC-629).** After the upgrade that gives billing its token for the organizations service, check in every region that no billing Pod without the volume `organizations-token` is left, also one stuck in `Terminating` or `Unknown` on a dead node: `kubectl -n org-services get pods -l app=org-billing -o custom-columns='NAME:.metadata.name,STATUS:.status.phase,VOLUMES:.spec.volumes[*].name'`; as long as one exists, the organizations service admits internal calls without a token, so remove it (on a dead node: once the machine is off, delete its Node object).

### 6.6 OpenBao secrets-layer auto-unseal after region-kill (#5142/#5157)

OpenBao is **region-local** (3-node Raft, no stretched cluster — SECURITY.md §5).
When the primary region is killed and recovered, `openbao-0` restarts **SEALED**
(shamir does not auto-unseal), so the secrets layer degrades until re-unsealed:
SSO seeds, ExternalSecrets, the snapshot cron, and catalyst-api all destabilise.

**Auto-recovery (default, no operator action).** `bp-openbao` ships an
`openbao-unseal-reconciler` — a **Deployment** (bp-openbao ≥ **1.2.63**; it was a
CronJob in 1.2.61/1.2.62, see below) that runs a continuous loop: every
`reconcile.intervalSeconds` (120s) it checks `bao status` and, if sealed, applies
the persisted `openbao-unseal-keys` Secret via `bao operator unseal`. After a
region-kill recovery the Deployment pod resumes its loop the instant its node is
back, and openbao returns `Sealed=false` within ~2–4 min — no operator action.

> **#5157 — why a Deployment, not a CronJob.** The 1.2.62 CronJob was **not
> robust to the very event it guards**: killing the region takes down that
> region's single k3s control-plane (the CronJob scheduler), and on the hw263
> region-kill G12 the CronJob controller did not resume scheduling the reconciler
> for 40+ min (a Kyverno fail-closed `FailedDelete` wedged its loop) — openbao
> stayed SEALED until manual unseal. The Deployment has no such dependency. If a
> Sovereign is on ≤1.2.62, roll it to ≥1.2.63 or use the manual path below.

**Manual recovery (only if auto-unseal has not completed).** Exec into the pod
and apply the persisted key directly (BAO_ADDR pod-local, bypasses the Ready-gated
Service):

```bash
K="kubectl -n openbao"
$K exec openbao-0 -- sh -c 'BAO_ADDR=http://127.0.0.1:8200 bao status | grep Sealed'   # true?
KEY=$($K get secret openbao-unseal-keys -o jsonpath='{.data.unseal-keys-b64}' | base64 -d | head -1)
$K exec openbao-0 -- sh -c "BAO_ADDR=http://127.0.0.1:8200 bao operator unseal $KEY"
$K exec openbao-0 -- sh -c 'BAO_ADDR=http://127.0.0.1:8200 bao status | grep Sealed'   # false ✓
```

Then confirm the reconciler Deployment is healthy so it holds going forward:
`kubectl -n openbao get deploy openbao-unseal-reconciler` (want 1/1). If the
`openbao-unseal-keys` Secret is **missing**, auto-unseal cannot run — that is a
separate init-Job failure; see the init-job persistence path in
`platform/openbao/chart/templates/init-job.yaml`.

---

## §7 — Troubleshooting matrix

Common failure modes + first-look diagnostics, condensed from 18 documented incidents. Decision-tree shape: walk top-to-bottom, the first match wins.

### 7.1 Provisioning failures (Phase 0)

| Symptom | Most likely cause | Recovery |
|---|---|---|
| `tofu plan` fails with `Invalid value for variable | The given value "cpx32" is not valid for variable "control_plane_size"` | catalyst-api image predates fix `c6cbfe68` | Deploy newer catalyst-api image; re-run wizard with same FQDN |
| `tofu apply` fails with `hcloud_ssh_key: public_key field is invalid` | Malformed ed25519 key pasted into wizard | Re-generate (`ssh-keygen -t ed25519 ...`), copy single line verbatim, re-run wizard |
| `tofu apply` fails with `name is already used (uniqueness_error)` | Prior `tofu apply` partial, state file lost on Pod restart — orphan Hetzner resources | Run `scripts/operator-recover-sovereign.sh <fqdn> --apply` (see §2.2), then re-run wizard with same FQDN |
| `tofu apply` fails with `dynadot API returned ...` from a `null_resource.dns_pool` | Old catalyst-api build with stale null_resource | Deploy newer catalyst-api image at or after `330211d2` |
| `tofu plan` `403 Forbidden` from hcloud | Token has Read scope only, or expired | Generate Read+Write token; re-run wizard |
| `tofu plan` `quota exceeded` | Hetzner project default limits (typically 10 servers, 1 LB) | Open Hetzner support ticket; re-run when granted |
| `tofu apply` hangs at `Still creating...` >10 min | Hetzner regional capacity transient | Wait 15 min total; if stuck, cancel + re-run in a different region |
| PDM 409 conflict on subdomain check | Another Sovereign holds that subdomain in PDM | Pick a different name OR run §2.2 if leftover from failed run, then re-run with same name |

### 7.2 Cloud-init failures (Phase 0 → Phase 1 bridge)

| Symptom | Most likely cause | Recovery |
|---|---|---|
| Node up but every pod Pending with `0/1 nodes are available: 1 node(s) had untolerated taint` — Flux Kustomizations never go Ready | CNI bootstrap deadlock: cloud-init installed Flux BEFORE Cilium (pre-fix `e571ec7a`) | Deploy newer catalyst-api at or after `54872009`; run §2.2 + re-provision |
| `cilium-operator` Pending or crashlooping with `failed to dial kube-apiserver` | `k8sServiceHost=<sovereign-fqdn>` cannot yet resolve at install time (pre-fix `54872009`) | Same — image must be at or after `54872009` |

### 7.3 Phase 1 failures (Flux + bp-* HelmReleases)

| Symptom | Most likely cause | Recovery |
|---|---|---|
| Flux event: `existing namespace "kube-system" is conflicting with another resource that has the same name` | Bootstrap-kit kustomize merge had `kube-system` Namespace declared twice (pre-fix `2022e1af`) | Fix is in `main`; Flux picks up on next reconcile interval. If pinned to old SHA, edit GitRepository `spec.ref.branch` |
| Flux event: `no matches for kind "ProviderConfig" in version "hetzner.crossplane.io/v1beta1"` | Single Kustomization tried to apply both Crossplane (CRDs) AND Hetzner Compositions (CRs). Fix `34c8de84` split into two Kustomizations | Confirm cloud-init template post-`34c8de84`; re-provision |
| HelmRelease: `failed to get authentication secret 'flux-system/ghcr-pull': secrets "ghcr-pull" not found` | Pre-fix `dddbab4b` cloud-init didn't create durably | Re-provision against current `main`. On a still-up Sovereign: `kubectl -n flux-system create secret generic ghcr-pull --from-literal=token=...` |
| HelmRelease: `failed to authorize: 401 Unauthorized | ghcr.io/openova-io/bp-cilium` | GHCR token expired or wrong scope | Rotate per [`SECURITY.md` §11.1](SECURITY.md#111-ghcr-pull-token-catalyst-ghcr-pull-token); rotate `flux-system/ghcr-pull` Secret on existing Sovereigns + `flux reconcile source helmrepository` |
| HelmRelease: `error validating ... no matches for kind "ServiceMonitor" in version "monitoring.coreos.com/v1"` | bp-* chart ships `ServiceMonitor` ON by default; CRD not yet registered. See §3.9 | Edit bp-* HelmRelease values: `observability.enabled: false`; `flux reconcile helmrelease`. Long-term: bp-* chart bumps with default-off (already shipped in current bp-*:1.1.1+) |
| HelmRelease `Ready=True` but no upstream pods — namespace empty except Helm release secret | Hollow umbrella chart — `dependencies` declared but upstream subchart not packaged into `charts/`. Pre-fix `43aff202` | Re-run `blueprint-release` workflow on the chart's tag — 4 guards (build/package/push/pull) will fail loudly. Fix the upstream pin + re-tag. See §3.8 |
| Wizard goes blank or "Deployment not found" after catalyst-api Pod restart | Pre-fix `418cead0` catalyst-api wrote deployments to emptyDir — Pod restart wiped them | Confirm catalyst-api image at or after `418cead0`; PVC mount in HelmRelease values. Orphans may exist — purge per §2.2 |
| SSE stream closes within seconds — admin UI shows zero components | catalyst-api helmwatch loop terminated at 0 HelmReleases (first-seen-gate bug) | Refresh page after Phase 1 30+s in; wizard falls back to REST poll. Long-term: deploy catalyst-api with the gate fix |
| Wizard SSE shows `flux-bootstrap` complete but per-component grid stays empty; catalyst-api logs `failed to load Sovereign kubeconfig: connection refused` | Cloud-init POST-back kubeconfig not implemented (issue #183) | Interim: SSH to CP, replace `127.0.0.1` with LB IP in `/etc/rancher/k3s/k3s.yaml`, save as `sovereign-<fqdn>-kubeconfig` Secret in `catalyst` ns |
| Admin UI shows every app card as "INSTALLED" even when underlying HelmReleases reconciling | Admin UI read `deployment.status` instead of live helmwatch SSE — fix `64d7de97` | Confirm `catalyst-ui` image at or after `64d7de97` |
| `Certificate/wildcard` reports `too many certificates already issued for "<sovereign-fqdn>"` | Let's Encrypt rate limit: 5 certificates for the same set of names in 7 days | Switch ClusterIssuer to `letsencrypt-staging`; wait for rate-limit expiry; switch back |
| Phase 1 watch banner: `0 HelmReleases in 15m0s` | Flux on new Sovereign isn't materialising bootstrap-kit | Walk §2.8 playbook (GitRepository, Kustomization, controller logs, manual reconcile) |
| `kubectl get hr` shows N bp-* HRs with **blank READY/STATUS and no conditions** on a Huawei Sovereign (e.g. `bp-hcloud-ccm`, `bp-cluster-autoscaler-hcloud`, `bp-catalyst-secondary-edge`) | Provider/role-gated HRs are `spec.suspend: true`; Flux never writes a Ready condition on a suspended HR — this is BY DESIGN, not a stuck install | **Do not investigate.** Confirm with `kubectl get hr -n flux-system <name> -o jsonpath='{.spec.suspend}'` → `true`. See §7.5 for the full per-provider list + the suspended-vs-stuck distinction |

**Phase 1 timed out but the Sovereign converged on its own (#6795 / #6799).** The record reads `status=failed`, `phase1Outcome=timeout`, yet both clusters are alive, the bootstrap-kit HelmReleases are Ready and `https://console.<sovereign-fqdn>/` answers 200 (hw307, 2026-09-02). When the cloud is intact and only convergence was late, use the re-watch: `POST /api/v1/deployments/{id}/phases/phase1-watch/retry`. It re-attaches only the HelmRelease watcher (no `tofu`, no cloud writes) and, on convergence, flips the record to `ready` and fires the handover exactly as the first-run watch does. Do not re-run `tofu apply` (a Phase-0 retry) on a converged Sovereign: on kom4dc the NAT-EIP rotation leaves region B's SNAT rule + EIP outside tofu state, so the re-apply plans additions and fails `VPC.20xx` while the record stays `failed`. The re-watch answers 409 with the reason when a watch is already attached, the record is adopted, Phase 0 produced no result, or no kubeconfig exists on the PVC.

**`ready` means every region (#7902).** On a deployment with more than one region, the record stays `phase1-watching` (substate `waiting-for-every-region`) after the primary region's releases are installed. The parent starts its cross-region work at that moment (mesh, database Secrets, admin Secrets, database pair), waits for it to land, and then watches every region that reported in, the primary too, with the Phase-1 watcher. The record becomes `ready`, and the hand-over fires, only when one List of every region, taken together, reads every region as having applied its current desired state (the Kustomizations `bootstrap-kit`, `provider-pack` and `provider-compositions`; a region of a release that has no `provider-compositions` yet is not held for it) with every `bp-*` release installed; suspended releases do not count. The wait is `CATALYST_PHASE1_REGION_GATE_BUDGET` (default 90m; a region's watch runs on while its count of installed releases still rises, never past twice the budget). A wait that ends short gives `status=failed`, `phase1Outcome=timeout` and an `error` that names each region and the releases it is short of. Nothing is torn down: the regions keep converging, and the re-watch above re-evaluates. A declared region that never reported in (no kubeconfig) is not part of this wait; the record says `standby-region-absent` for it.

### 7.4 Failure decision tree

```mermaid
flowchart TD
  Start[Provisioning failed] --> Q1{Did wizard reach<br/>tofu-plan?}
  Q1 -- No --> Q2{Step 6 Domain<br/>failed?}
  Q1 -- Yes --> Q3{tofu-apply succeed?}
  Q2 -- PDM 409 --> C18[7.1 — PDM subdomain conflict]
  Q2 -- Other --> Healthcheck[Re-check pre-flight D PDM]
  Q3 -- "Yes" --> Q4{cloud-init<br/>finish 5min?}
  Q3 -- "Validation" --> Q5{What?}
  Q3 -- "Runtime" --> Q6{What?}
  Q5 -- "cpx*" --> C1[7.1 — catalyst-api stale image]
  Q5 -- "ssh key" --> C2[7.1 — invalid public key]
  Q6 -- "uniqueness" --> C3[7.1 — orphans, run §2.2]
  Q6 -- "Dynadot" --> C4[7.1 — null_resource stale image]
  Q4 -- "Flux Pending forever" --> C5[7.2 — CNI bootstrap deadlock]
  Q4 -- "cilium-operator Pending" --> C6[7.2 — k8sServiceHost wrong]
  Q4 -- "Yes" --> Q7{bootstrap-kit<br/>Ready?}
  Q7 -- "kube-system conflict" --> C7[7.3 — kustomize merge]
  Q7 -- "ProviderConfig CRD missing" --> C8[7.3 — Crossplane CRD ordering]
  Q7 -- "Yes" --> Q8{bp-* HelmReleases<br/>Ready?}
  Q8 -- "ghcr-pull missing" --> C9[7.3 — cloud-init missed Secret]
  Q8 -- "401 from GHCR" --> C10[7.3 — token expired]
  Q8 -- "ServiceMonitor kind" --> C11[7.3 — observability toggle]
  Q8 -- "Hollow chart" --> C12[7.3 — umbrella conversion]
  Q8 -- "Yes" --> Q9{Admin UI renders?}
  Q9 -- "Deployment not found" --> C13[7.3 — PVC missing pre-418cead0]
  Q9 -- "SSE terminates 0 comp" --> C14[7.3 — helmwatch gate]
  Q9 -- "kubeconfig refused" --> C15[7.3 — cloud-init POST-back]
  Q9 -- "All INSTALLED falsely" --> C16[7.3 — admin UI fiction]
  Q9 -- "ACME rate limit" --> C17[7.3 — LE 5/week]
  Q9 -- "Yes" --> Done([Sovereign live — Day-1])
```

### 7.5 Expected-suspended bootstrap-kit HRs — blank READY is BY DESIGN, not a failure

`kubectl get hr -n flux-system` on a live Sovereign shows a handful of bp-* HelmReleases
with **empty READY/STATUS columns**. Flux does not reconcile a `spec.suspend: true` HR, so
it never writes a `Ready` condition — the row renders blank, which looks identical to a
genuinely-stuck install in that one column. This is the trap. It has been re-flagged as
"4 stuck HRs" on multiple Huawei walks (#4086, #5600, #6751); the end-state below is
**correct** and needs no action.

Two independent gates put HRs into this state:

- **Provider gate** — `spec.suspend: ${HCLOUD_HR_SUSPEND:=false}` (Hetzner-only components)
  and `${HUAWEI_HR_SUSPEND:=true}` (Huawei-only components). The substitutions are set in
  `infra/providers/_shared/cloudinit-control-plane.tftpl` (Huawei block:
  `HCLOUD_HR_SUSPEND="true"`, `HUAWEI_HR_SUSPEND="false"`; Hetzner block: the inverse) and
  threaded via the bootstrap-kit Kustomization `postBuild.substitute`.
- **Region-role gate** — `${SECONDARY_EDGE_SUSPEND:=true}` / `${SECONDARY_HR_SUSPEND}`,
  keyed on `sovereign_region_role`. The secondary-edge HR un-suspends **only** on the
  secondary CP of a 2-region Sovereign; on the primary CP and on every single-region prov
  it stays suspended.

| HR (slot) | Suspended on | Active counterpart |
|---|---|---|
| `bp-hcloud-ccm` (55) | Huawei (`HCLOUD_HR_SUSPEND=true`) | Huawei's built-in kom4dc CCM |
| `bp-cluster-autoscaler-hcloud` (50) | Huawei | none yet (HCS-native autoscaler is a Wave-6 follow-up) |
| `bp-catalyst-secondary-edge` (13e) | primary CP + all single-region provs | the slot-13 umbrella serves the routes locally on the primary |

**Suspended-vs-stuck, and suspended-from-birth vs manually-suspended** — check the
conditions, not just the READY column:

- `spec.suspend: true` **and zero status conditions** → gated OFF from birth (the table
  above). Benign.
- `spec.suspend: true` **but `Ready=True` present** (e.g. `reason: UpgradeSucceeded`) →
  installed successfully, then **manually** suspended. This is the "suspend the umbrella,
  hand-roll the `catalyst-api` image" workflow — the workload keeps Running because
  suspending an HR does not delete its objects. Operational, not a gating fault.
- `spec.suspend: false` and `Ready=False` for 10+ min → a genuinely stuck install; triage
  via §7.3.

The platform's own health surfaces already special-case suspended HRs (they do **not**
false-flag): `helmwatch.processEvent` coerces a suspended HR to `StateInstalled` so the
Phase-1 watch never blocks on it; `region_health.go` drops the two hcloud components from
the Huawei census (defense-in-depth, #4086/#5600); and the gate check FND-G04 counts a
suspended HR without judging it. Only raw `kubectl get hr` renders them
blank, which is unavoidable native Flux behavior.

---

## §8 — Doc-integrity audit cadence

> Source: previously `docs/AUDIT-PROCEDURE.md` (merged here on 2026-05-20).

This section is the procedure for performing a documentation-integrity validation pass on the canonical Catalyst docs and component READMEs. It is **on-demand only** — there is no scheduled audit loop.

For invocation via Claude Code, see the `audit-catalyst-docs` skill.

### 8.1 When to run

- After any architectural change that touches multiple docs (component additions/removals, terminology shifts, structural model changes).
- Before tagging a public release of the canonical docs.
- Before adding a new Sovereign-curated catalog (`catalog-sovereign` Gitea Org) — to confirm the upstream canon is consistent.
- On request, ad-hoc, when a contributor questions whether a doc claim is current.

**Never run as a scheduled background loop.** Past loops over-anchored on incorrect models (see `docs/archive/validation-log.md` Pass 103); text-shape consistency is not the same as architectural soundness.

### 8.2 What the audit verifies

The audit cross-checks the canonical docs and component READMEs against five categories of anchors:

1. **Banned-term hygiene** — banned terms in [`GLOSSARY.md`](GLOSSARY.md) §"Banned terms" must not appear (in non-exempt contexts) anywhere in the canon.
2. **Naming canonicality** — `env_type` 3-char form, DNS pattern split (control-plane vs Application), API group split (`catalyst.openova.io` vs `compose.openova.io`), JetStream subject prefix.
3. **Structural invariants** — `App = Gitea Repo` (the unified rule from Pass 103), branches `develop`/`staging`/`main` map to envs, 5 Gitea Orgs convention (`catalog`, `catalog-sovereign`, per-Catalyst-Organization, `system`).
4. **Component-count consistency** — number of `platform/<x>/` folders matches the count anchored across `CLAUDE.md`, the technology forecast / roadmap, [`BUSINESS-STRATEGY.md`](BUSINESS-STRATEGY.md), and the implicit table sums.
5. **Defense-in-depth architectural anchors** — load-bearing decisions (OpenBao independent-Raft per region, SeaweedFS as unified S3 encapsulation, Catalyst-as-platform / OpenOva-as-company, Valkey-NOT-control-plane, no-bidirectional-Gitea-mirror) must each appear consistently across at least 4 representational levels.

### 8.3 The 13 acceptance greps

Run from the repo root (`/home/openova/repos/openova`). All should produce zero output unless an exemption explanation is included.

```bash
# 1. Banned terms (excluding contextual exemptions noted in GLOSSARY)
for term in 'tenant' 'Workspace' 'Lifecycle Manager' 'bootstrap wizard' 'Backstage' \
            'Synapse' 'Fuse' 'Module' 'Template' 'Operator' 'Client' 'Instance'; do
  grep -rni "\\b$term\\b" docs/ platform/*/README.md products/*/README.md core/README.md README.md CLAUDE.md \
    | grep -v 'GLOSSARY.md' | grep -v 'validation-log.md'
done

# 2. env_type long-form (must be 0)
grep -rnE 'acme-staging|acme-production|acme-development' docs/ platform/*/README.md products/*/README.md README.md CLAUDE.md \
  | grep -v validation-log

# 3. JetStream subject prefix (must show only NAMING §11.2 occurrence)
grep -rnE 'ws\.\{?(env|org)' docs/ARCHITECTURE.md docs/GLOSSARY.md docs/SECURITY.md

# 4. API group split (count must be >=7 across Catalyst CRDs + Crossplane XRDs)
grep -rnE 'compose\.openova\.io/v1alpha1|catalyst\.openova\.io/v1alpha1' \
  docs/ARCHITECTURE.md docs/SECURITY.md docs/RUNBOOKS.md \
  core/README.md platform/crossplane/README.md | wc -l

# 5. Subsection ordering monotonicity
grep -nE '^### 7\.[0-9]' docs/ARCHITECTURE.md
grep -nE '^### 2\.[0-9]|^### 11\.[0-9]' docs/ARCHITECTURE.md
grep -nE '^### 5\.[0-9]' docs/SECURITY.md
# Manual check: numbers must be strictly increasing.

# 6. Old App-as-folder model (must be 0 outside validation-log)
grep -rnE 'Environment Gitea repo|/{org}/{org}-{env_type}|<org>/<org>-<env_type|per-Environment Gitea repos' \
  docs/*.md README.md CLAUDE.md | grep -v validation-log

# 7. Branches-map-to-envs anchor present in 4+ docs
grep -lE 'develop`/`staging`/`main|develop/staging/main|branches.*map.*env' \
  docs/GLOSSARY.md docs/ARCHITECTURE.md docs/DOD.md

# 8. 5 Gitea Orgs convention (must be in GLOSSARY + ARCHITECTURE + RUNBOOKS)
grep -lE 'catalog-sovereign|`system` Gitea Org|five conventional Gitea Orgs|5 conventional Gitea Orgs' \
  docs/GLOSSARY.md docs/ARCHITECTURE.md docs/RUNBOOKS.md

# 9. Component count consistency across all anchors (no stale "53 components" except validation-log)
grep -rnE '\b53 components\b|\b53 curated\b|\b53-component\b|\ball 53\b|\b53 platform\b|\b53 folders\b' \
  docs/*.md README.md CLAUDE.md | grep -v validation-log
ls -d platform/*/ | wc -l    # must match the anchor

# 10. SeaweedFS encapsulation (no MinIO except intentional explanation in roadmap/forecast doc)
grep -rinE '\bminio\b' docs/*.md README.md CLAUDE.md core/README.md products/*/README.md platform/*/README.md \
  | grep -v validation-log | grep -v 'platform/seaweedfs/'

# 11. OpenBao independent-Raft (must appear in 5+ representational levels)
grep -lE 'INDEPENDENT, NOT STRETCHED|independent Raft cluster|no stretched cluster|Independent OpenBao Raft' \
  docs/SECURITY.md docs/ARCHITECTURE.md docs/GLOSSARY.md docs/BUSINESS-STRATEGY.md

# 12. Catalyst-as-platform anchor (must appear in GLOSSARY + README + BUSINESS-STRATEGY)
grep -lE 'Company vs.*Platform|Catalyst is the open|OpenOva.*the company|Catalyst.*the platform itself' \
  docs/GLOSSARY.md README.md docs/BUSINESS-STRATEGY.md

# 13. DNS pattern split (NAMING + multiple consumers)
grep -nE '\{component\}\.\{location-code\}\.\{sovereign-domain\}|\{app\}\.\{environment\}\.\{sovereign-domain\}' \
  docs/ARCHITECTURE.md
grep -lE '<location-code>\.<sovereign-domain>|<env>\.<sovereign-domain>' \
  docs/RUNBOOKS.md platform/llm-gateway/README.md platform/valkey/README.md
```

### 8.4 Deep-read rotation

After greps, deep-read **one canonical doc + one component README** per pass. Rotate through the canon and the ~105 platform components (89 chart-bearing) + the 13 `products/` dirs (agenity, axon, catalyst, catalyst-migrator, continuum, cortex, dmz-vcluster, fabric, fingate, openova-flow, openova-mcp, relay, sandbox) over time. The next-most-stale entry should be the target. (`specter` was listed here as a product folder until #6114; there is no `products/specter/` — it is a deliverable service, not a Blueprint. See [`ARCHITECTURE.md`](ARCHITECTURE.md) §3.5.)

The deep-read confirms the doc's known anchors are present and consistent with the rest of the canon. For each:

1. Read the doc end-to-end.
2. Check known fix-trajectory anchors (see `docs/archive/validation-log.md` for what was previously fixed in that file).
3. Cross-check at least 2 other docs the deep-read target references, looking for bidirectional consistency.
4. Verify the **5 invariants** (§8.2) hold.

### 8.5 Output

Append a numbered Pass entry to `docs/archive/validation-log.md` (the archive-only historical doc-audit log; DoD acceptance evidence lives in [`docs/ledger/UAT.md`](ledger/UAT.md), see §5.4) describing:

- Date, pass number, target doc + target component
- Acceptance grep results (clean / drift)
- Deep-read findings
- Any architectural anchors verified or flagged
- If drift: what was fixed and the new anchor

If clean: short entry confirming clean. If drift: longer entry documenting the fix and a Lesson if the drift represents a recurring pattern.

Commit message format: `docs(pass-N): <target-doc> <ordinal>-cycle + <component> <ordinal>-cycle <clean|fixed>`. Commit as `hatiyildiz` per the repo's git-identity convention.

### 8.6 What this audit does NOT do

- **Architectural review.** Text-shape consistency does not validate that the architecture is right. Architectural review is a separate, complementary discipline. See Pass 103 and Lesson #21.
- **Code review.** Most code is design-stage per [`STATUS.md`](STATUS.md). Code review is a separate concern.
- **Compliance review.** Mappings to PSD2/DORA/NIS2/SOX live in `bp-specter`'s Compliance Agent's runtime evaluation, not in doc audit.
- **Security review.** Security review is `/security-review` skill's domain.

---

## §9 — Bring up a Sovereign (canonical phase walkthrough)

> Source: previously `docs/SOVEREIGN-PROVISIONING.md` (merged here on 2026-05-20).

How to provision a new **Sovereign** — a self-sufficient deployed instance of Catalyst — from inputs to Day-2 steady state. Defer to [`GLOSSARY.md`](GLOSSARY.md) for terminology and [`ARCHITECTURE.md`](ARCHITECTURE.md) for the model. The canonical Huawei kom4dc provisioning gates (protect-list, quotas, pre-fire sequence, cadence cap) are in §0; the operator wizard procedure for the alternate (Hetzner) path is in §1 above; this section is the **complete provider-agnostic phase narrative** with multi-region, air-gap, migration, and decommission.

The implementation reflects the deployed shape — the Go provisioner, OpenTofu module, 11 G2 wrapper Helm charts (bp-spire removed from the bootstrap kit by PR [#665](https://github.com/openova-io/openova/pull/665), bp-powerdns added at [#167](https://github.com/openova-io/openova/issues/167)), the per-Sovereign PowerDNS zone model ([#167](https://github.com/openova-io/openova/issues/167)/[#168](https://github.com/openova-io/openova/issues/168)), and the pool-domain-manager (PDM) with registrar adapters ([#163](https://github.com/openova-io/openova/issues/163)/[#170](https://github.com/openova-io/openova/issues/170)) all exist in this monorepo today (per [`STATUS.md`](STATUS.md) §7). End-to-end DoD against a real Hetzner project tracks Group M of §11 below. Catalyst-Zero (Contabo k3s, namespace `catalyst`) is the running catalyst-provisioner today.

The provider-agnostic lifecycle — bootstrap, hand-off to a self-sufficient Sovereign, day-1 setup, then autonomous steady state:

```mermaid
stateDiagram-v2
  [*] --> Phase0
  Phase0: Phase 0 — Bootstrap
  Phase0: tofu apply · PDM /commit DNS · k3s + Flux cloud-init · bootstrap-kit (11 charts) · Crossplane adopt
  Phase0 --> Phase1: every Kustomization Ready=True
  Phase1: Phase 1 — Hand-off
  Phase1: Crossplane adopts infra · tofu state archived read-only · provisioner disconnects
  Phase1 --> Phase2: Sovereign self-sufficient
  Phase2: Phase 2 — Day-1 setup
  Phase2: sovereign-admin sets issuers, backups, Harbor, first Organization + Environment
  Phase2 --> Phase3: first Org + Env live
  Phase3: Phase 3 — Steady state
  Phase3: onboard Orgs · add regions · umbrella version bumps via Flux PR
  Phase3 --> [*]
```

### 9.1 Inputs

| Input | Required | Notes |
|---|---|---|
| Cloud provider | One provider pack of [`docs/generated/providers.md`](generated/providers.md) | Huawei kom4dc is the canonical production path (§0). Hetzner is the alternate, most-tested wizard path. |
| Cloud credentials | Provider API token | Used by OpenTofu (one-shot bootstrap) and Crossplane (ongoing). |
| Sovereign name | e.g. `omantel`, `acmebank` | Slug, lowercase, 3–32 chars. |
| Sovereign domain | e.g. `omantel.omani.works`, `acme.bank.com` | Three modes ([#169](https://github.com/openova-io/openova/issues/169)): **pool** (subdomain under a canonical pool zone — `omani.works` / `omani.homes` / `omani.rest` / `omani.trade` / `omantel.biz` — allocated by pool-domain-manager); **byo-manual** (customer pastes OpenOva NS records into their own registrar UI); **byo-api** (customer pastes a registrar API token, OpenOva flips NS via the registrar adapter). Supported registrars for byo-api: Cloudflare, Namecheap, GoDaddy, OVH, Dynadot ([#170](https://github.com/openova-io/openova/issues/170)). |
| Region(s) | 1+ | Single-region simplest for SME; 2+ for regulated/HA. |
| Building blocks per region | typically `mgt` + `rtz` (+ `dmz`) | At minimum `mgt` + `rtz`. |
| Keycloak topology | `per-organization` (SME) / `shared-sovereign` (corporate) | Determines Keycloak deployment shape. |
| Federation IdP (optional) | Azure AD / Okta / Google / etc. | For corporate; SME tier defers to per-Org Org-IdP federation. |
| TLS strategy | Let's Encrypt / cert-manager / corporate CA | cert-manager-managed, Let's Encrypt by default. |
| Object storage | Cloud-provider native | Used as the cold-tier backend behind SeaweedFS (which is the in-cluster S3 encapsulation layer that all consumers — Velero, Harbor, CNPG WAL, OpenSearch snapshots, Loki/Mimir/Tempo, Iceberg — talk to). |

### 9.2 Provisioning runs from `catalyst-provisioner`

The bootstrap is performed by `catalyst-provisioner.openova.io`, an always-on provisioning service operated by OpenOva. It is **not** part of any Sovereign at runtime — once a Sovereign is up, it is fully self-sufficient.

Why a permanent provisioner instead of "boot from your laptop":

- OpenTofu state must be durably stored — keeping it on a single person's laptop is fragile and a security risk.
- Provider credentials are scoped, stored in OpenBao on the provisioner, and never leave it.
- New Sovereigns can be created without a manual installer dance — the same machinery serves the next Sovereign provisioning request, regardless of who initiates it.

A self-host route exists for organizations that want zero OpenOva involvement: `catalyst-provisioner` is itself a Blueprint (`bp-catalyst-provisioner`) and can be deployed in a customer's own infrastructure. From there it bootstraps further Sovereigns. This is the air-gap path.

### 9.3 Phase 0 — Bootstrap

The implementation maps cleanly onto two artifacts in this monorepo:

| Step | Lives in | What runs |
|---|---|---|
| 1. Wizard input → tofu vars | [`products/catalyst/bootstrap/api/internal/provisioner/`](../products/catalyst/bootstrap/api/internal/provisioner/) | Go service writes `tofu.auto.tfvars.json` from validated wizard input, runs `tofu init && tofu plan && tofu apply -auto-approve` against the canonical OpenTofu module, streams stdout/stderr lines to the wizard via SSE. No cloud APIs called from Go (per [`PRINCIPLES.md`](PRINCIPLES.md) #3). |
| 2. Cloud resources | [`infra/hetzner/main.tf`](../infra/hetzner/main.tf) | OpenTofu provisions: hcloud_network (10.0.0.0/16) + subnet (10.0.1.0/24), hcloud_firewall (80/443/6443/ICMP open; 22 closed by default — sovereign-admin adds source-CIDR rule via Crossplane post-bootstrap), hcloud_ssh_key from wizard input, 1 control-plane server (or 3 if `ha_enabled`) on Ubuntu 24.04 with cloud-init, `worker_count` worker servers, hcloud_load_balancer (lb11) targeting the node IPs on `:443`/`:80` — the gateway is served DIRECT via hostPort on the hostNetwork cilium-envoy pods (podIP == node IP), never a nodePort. **DNS is authoritative on PowerDNS ([#167](https://github.com/openova-io/openova/issues/167)/[#168](https://github.com/openova-io/openova/issues/168))** — the per-Sovereign PowerDNS zone is created by pool-domain-manager (PDM) `/v1/commit` once the LB IP is known; for pool sovereigns PDM also writes the parent-zone delegation, and for `byo-api` Sovereigns the matching registrar adapter (Cloudflare / Namecheap / GoDaddy / OVH / Dynadot, [#170](https://github.com/openova-io/openova/issues/170)) flips the NS records at the customer's registrar. `byo-manual` Sovereigns instead show the OpenOva NS list in the wizard and poll until the customer's own registrar propagates the delegation. |
| 3. k3s + Flux bootstrap | [`infra/hetzner/cloudinit-control-plane.tftpl`](../infra/hetzner/cloudinit-control-plane.tftpl) | cloud-init on the control-plane node installs k3s v1.31.4+k3s1 with `--flannel-backend=none --disable-network-policy --disable=traefik --disable=servicelb --disable=local-storage --tls-san=<sovereign-fqdn>`, then installs Flux v2.4.0 core, then applies the Flux GitRepository + Kustomization pointing at `clusters/<sovereign-fqdn>/` in the public OpenOva monorepo. From this point Flux owns the cluster. Workers join via [`cloudinit-worker.tftpl`](../infra/hetzner/cloudinit-worker.tftpl) using the project-derived k3s_token. |
| 4. Bootstrap-kit install | `clusters/<sovereign-fqdn>/` (Flux-reconciled) | Flux installs the 11 G2 wrapper Helm charts (each a `bp-<name>:<semver>` OCI artifact published by [`.github/workflows/blueprint-release.yaml`](../.github/workflows/blueprint-release.yaml)) in dependency order: cilium → cert-manager → flux (host-level reconciler for the cluster's own Kustomizations) → crossplane → sealed-secrets (transient) → nats-jetstream → openbao (3-node Raft) → keycloak (per topology choice) → gitea (with public Blueprint mirror) → bp-powerdns (per-Sovereign authoritative zone, [#167](https://github.com/openova-io/openova/issues/167)) → bp-catalyst-platform (umbrella). bp-spire is opt-in only and is NOT installed by the bootstrap-kit — canonical workload identity is Cilium WireGuard + K8s SA TokenReview (PR [#665](https://github.com/openova-io/openova/pull/665)). |
| 5. Crossplane adoption | Crossplane Compositions in `clusters/<sovereign-fqdn>/` | Crossplane adopts management of all infrastructure created by OpenTofu in step 2; sealed-secrets is decommissioned in favour of ESO + OpenBao for day-2 secret distribution; further DNS records (gitea/admin/api/harbor) are written by `external-dns` against the per-Sovereign PowerDNS zone via the PowerDNS REST API (NOT against the registrar). Phase 1 begins (see §9.4). |

The wizard's progress page polls Flux Kustomizations on the new cluster and renders steady-state to the user when every Kustomization is `Ready=True`.

**DNS records written in Phase 0** — into the per-Sovereign PowerDNS zone (`<sovereign-fqdn>.`), see [`ARCHITECTURE.md`](ARCHITECTURE.md) §8.9.1 (per-Sovereign zone model):

```
@                A → load balancer IP
*                A → load balancer IP
console          A → load balancer IP
api              A → load balancer IP
gitea            A → load balancer IP
harbor           A → load balancer IP
```

The PDM `/v1/commit` endpoint writes the canonical 6-record set into the freshly-created Sovereign zone via the PowerDNS REST API. The wildcard A record covers every additional subdomain a Sovereign might add at runtime (`axon`, `umami`, `langfuse`, etc.) without re-issuing certificates. Per NAMING §5.1 the canonical control-plane DNS pattern is `{component}.{location-code}.{sovereign-domain}` — the wildcard handles per-Application records under per-Environment subdomains.

**OpenTofu state:** kept on the `catalyst-api-deployments` PVC under `/deps/tofu/<deployment-id>/` — pinned via the `CATALYST_TOFU_WORKDIR` env var on the catalyst-api Deployment. Persisting the workdir on the PVC is what lets a deployment survive a catalyst-api Pod restart. It holds no key of a cloud: each command gets the keys by its environment, and the state is encrypted with a key that the parent's OpenBao keeps (ADR-0080); the pre-`418cead0` `/tmp` emptyDir was wiped on every Pod restart — the §7.3 "Deployment not found" bug (§12.6 says where the destroy pass takes its keys from). Re-running with the same FQDN is idempotent (`tofu apply` on existing state).

**Implementation status:** the Go wrapper, OpenTofu module, and 11 G2 wrapper charts (bp-spire removed from the bootstrap-kit by PR [#665](https://github.com/openova-io/openova/pull/665), bp-powerdns added at [#167](https://github.com/openova-io/openova/issues/167)) all exist today (verified at [`STATUS.md`](STATUS.md) §7). The pool-domain-manager (`core/pool-domain-manager/`) and its 5 registrar adapters are deployed and running in `openova-system`. End-to-end DoD against a real Hetzner project is pending Group M of §11.

Total Phase 0 time: 30–60 minutes for a single-region Hetzner Sovereign once DoD lands.

### 9.4 Phase 1 — Hand-off

After Phase 0 completes:

1. Crossplane in the new Sovereign **adopts** management of all infrastructure created by OpenTofu. From this point forward, all infrastructure changes go through Crossplane.
2. The bootstrap k3s nodes are not "thrown away" — they are claimed by Crossplane via the cloud provider's adoption mechanism.
3. OpenTofu state is archived and read-only. It is never touched again.
4. `catalyst-provisioner` no longer has any active connection to the new Sovereign.

The Sovereign is now self-sufficient. It has the full Catalyst control-plane set per [`ARCHITECTURE.md`](ARCHITECTURE.md) §2.3:

- Its own Crossplane managing further infrastructure.
- Its own OpenBao for secrets.
- Its own JetStream as event spine.
- Its own Keycloak for users.
- Its own workload identity (Cilium WireGuard + K8s SA TokenReview; SPIFFE/SPIRE opt-in per [`SECURITY.md`](SECURITY.md) §2).
- Its own Gitea (with mirror of the public Blueprint catalog).
- Its own observability stack (Grafana + Alloy + Loki + Mimir + Tempo) for self-monitoring.
- Its own Catalyst control plane (console, marketplace, admin, projector, catalog-svc, provisioning, environment-controller, blueprint-controller, billing).

### 9.5 Phase 2 — Day-1 setup

The first `sovereign-admin` logs into `console.<location-code>.<sovereign-domain>`:

```
Day-1 actions
──────────────────────────────────────────────────────────────────
1. Configure cert-manager issuers (Let's Encrypt / corporate CA).
2. Configure backup destination (cloud object storage for Velero).
3. Configure Harbor with image-scanning policies.
4. (Optional) Federate Keycloak's catalyst-admin realm to corporate IdP.
5. (Optional) Configure observability exports (SIEM, datadog, etc.).
6. Onboard the first Organization:
     Catalyst console → Admin → Organizations → New
     Provide: name, contact, plan.
   Environment-controller does NOT create vclusters yet.
   They are created when the first Environment is provisioned.
7. Create the first Environment in that Organization:
     Console → switch to Org context → Environments → New
     Environment-controller spins up a vcluster on the chosen host cluster
     and bootstraps Flux inside (watching the env-appropriate branch on
     every Application repo within this Org's Gitea Org). Apps not yet
     installed have no repos yet; repos are created on demand by the
     provisioning-service when each App is installed.
     Ready in ~60 seconds.
```

### 9.6 Phase 3 — Steady-state operation

From here on, the Sovereign runs autonomously. Sovereign-admins use the Catalyst admin UI for:

- Onboarding more Organizations
- Adding host clusters in new regions (Crossplane provisions them, environment-controller adopts them)
- Updating Catalyst itself (umbrella Blueprint version bumps, applied via Flux PR)
- Configuring SecretPolicies and EnvironmentPolicies
- Monitoring the Sovereign's own observability stack
- Reviewing audit logs

Everyday Application installs and configurations are done by `org-admins` and `org-developers` within their Organizations — see [`DOD.md`](DOD.md).

### 9.7 Multi-region topology

#### 9.7.1 Single-region (SME default)

```
Region A
└── Host cluster: hz-fsn-mgt-prod    ← Catalyst control plane + per-Org vclusters
    └── all building blocks collapse onto one cluster (mgt + rtz + dmz workloads
        in separate namespaces, with Cilium NetworkPolicies enforcing isolation)
```

Cheapest topology. Single-region failure = Sovereign down. Acceptable for SME tier where customers also accept SME-tier SLAs.

#### 9.7.2 Multi-region (corporate default)

```
Region A (primary mgt)              Region B                       Region C (DR)
─────────────────                  ─────────────                  ─────────────
hz-nbg-mgt-prod                    hz-fsn-rtz-prod                hz-hel-rtz-prod
  Catalyst control plane             per-Org vclusters              per-Org vclusters
  Gitea, JetStream, OpenBao,         (sibling realizations          (sibling realizations
  Keycloak, projector,               of each Org's Environment)     of each Org's Environment)
  catalog-svc, marketplace,
  console, admin, billing
hz-nbg-dmz-prod                    hz-fsn-dmz-prod                hz-hel-dmz-prod
  ingress, WAF, PowerDNS            ingress, WAF, PowerDNS          ingress, WAF, PowerDNS
```

The `mgt` building block is typically NOT replicated (one Catalyst control plane per Sovereign). The `rtz` and `dmz` blocks ARE replicated for workload HA.

OpenBao runs in BOTH the mgt cluster (primary) and each rtz region (replica) — see [`SECURITY.md`](SECURITY.md) §5 for replication semantics.

### 9.8 Adding a region post-provisioning

```
sovereign-admin in Catalyst admin UI:
  Admin → Infrastructure → Add Region
    Provider: Hetzner
    Region: hel
    Building blocks: rtz, dmz
    Apply
```

Catalyst:

1. Crossplane provisions the new VPC, hosts, k3s cluster, etc.
2. Cluster registered in Catalyst's cluster registry.
3. cert-manager + Cilium + Flux + Crossplane + ESO + OpenBao replica deployed via the cluster's Flux Kustomization (SPIRE opt-in only).
4. New region available as a Placement target for new and existing Environments.

Existing Applications with `placement.mode: single-region` do not migrate automatically. To extend an existing Application to the new region, the user explicitly switches Placement to `active-active` (or `active-hotstandby`) and adds the new region to `placement.regions` — that's a one-line edit in the Application's Gitea repo on the appropriate branch (or a click in the Topology tab).

### 9.9 Air-gap deployment

```
Connected zone (one-time)             Air-gapped Sovereign
──────────────────────────            ───────────────────────────────
1. Mirror public Blueprint OCI       Harbor receives blobs via physical
   artifacts to portable media.      transfer / data diode.
2. Mirror Catalyst control-plane     Sovereign's Gitea adopts blobs as
   container images.                 OCI manifests in local registry.
3. Mirror cert-manager root +        cert-manager configured with
   organization CA bundle.           internal CA only.
4. Configure Keycloak to local LDAP  Keycloak federates to internal AD/LDAP.
   (no external IdPs).
```

Catalyst is air-gap-ready by construction: every artifact (Blueprints, Catalyst code, base images) is OCI-signed. Mirror once, run forever.

A later release crosses the gap as one file: `sovereign-ops bundle-make` writes it, `sovereign-ops bundle-load` loads it into the region's registry, and `release-sync` with no origin registry takes it (§2.24).

### 9.10 Migration and decommission

#### 9.10.1 Migrating an Organization between Sovereigns

Rare but supported. Example: a corporate Organization started life on the openova Sovereign (paid SaaS), now wants to move to its own customer-hosted Sovereign (self-host).

```
1. Provision the customer-hosted Sovereign (Phases 0–2).
2. On openova Sovereign: Admin → Organization → Export
     Catalyst produces an export bundle:
       - Org metadata
       - All Application Gitea repos under this Org (cloned + bundled, including all branches)
       - The Org's `shared-blueprints` repo
       - Keycloak realm export (users, federated identities)
       - OpenBao export (sealed secrets only)
3. On the customer-hosted Sovereign: Admin → Organization → Import
     Environment-controller recreates Environments → vclusters.
     Flux pulls manifests, reconciles.
     Apps come up.
4. Final cutover: DNS swap.
5. Verify, then decommission on openova side.
```

Time depends on data volume; typically minutes to hours per Org.

#### 9.10.2 Decommissioning a Sovereign

Reverse of provisioning:

```
1. Migrate all Organizations off (§9.10.1).
2. Catalyst admin → Sovereign → Decommission
3. Crossplane begins teardown of host clusters.
4. OpenBao final state exported and stored encrypted.
5. DNS records removed.
6. Cloud resources reclaimed.
```

The customer keeps the OpenBao export and Gitea bundles for whatever retention period their compliance demands.

For Hetzner-specific decommissioning (POST `/wipe` endpoint and orphan-cleanup discipline), see §1.7 + §2.2 + §2.3.

---

## §10 — UI regression test catalog

> Source: previously `docs/UI-REGRESSION-GUARDS.md` (merged here on 2026-05-20).

Mapping each Playwright cosmetic + step-flow regression guard to the user's original complaint and the source-of-truth file the guard protects.

- **Test file**: `products/catalyst/bootstrap/ui/e2e/cosmetic-guards.spec.ts`
- **Playwright config**: `products/catalyst/bootstrap/ui/playwright.config.ts`
- **CI workflow**: `.github/workflows/cosmetic-guards.yaml`
- **Annotation**: every test is tagged `@cosmetic-guard` so the CI step can filter via `--grep "@cosmetic-guard"`.
- **Companion suite**: `tests/e2e/playwright/` (issues [#142](https://github.com/openova-io/openova/issues/142)/[#143](https://github.com/openova-io/openova/issues/143)/[#144](https://github.com/openova-io/openova/issues/144) and the broader E2E agent [#184](https://github.com/openova-io/openova/issues/184)). The cosmetic-guards suite is intentionally narrower — only the regressions the user has called out repeatedly.

### 10.1 Running locally

```bash
cd products/catalyst/bootstrap/ui
npm install               # installs @playwright/test
npx playwright install    # one-time browser download
npm run dev               # starts vite on http://localhost:5173/sovereign/
# (in a second terminal)
npx playwright test e2e/cosmetic-guards.spec.ts
```

If something else has already claimed port 5173 (e.g. another vite instance), Vite will auto-bump to 5174/5175/etc. Override the test host accordingly:

```bash
PLAYWRIGHT_HOST=http://localhost:5174 npx playwright test e2e/cosmetic-guards.spec.ts
```

The config reads `PLAYWRIGHT_HOST` (default `http://localhost:5173`) and `PLAYWRIGHT_BASEPATH` (default `/sovereign`) from the environment, per [`PRINCIPLES.md`](PRINCIPLES.md) #4 (never hardcode).

### 10.2 Pass / fail semantics — what "green" means

Regression guards are by design RED while the regression they describe is in the codebase. A test in this suite turns green only when the canonical shape it asserts is the actual shape rendered by the wizard or admin page.

- **Tests 1, 2, 4 (StepComponents card geometry / luminance)**: green on main today — the canonical 108px height + per-brand logoTone + visible-glyph contract is currently honoured. Any future regression in these flips them red.
- **Tests 3, 5, 7, 8, 9 (logo brand surfaces, step order, step gating, recommended SKU, per-provider catalog)**: green on main today.
- **Tests 10, 11 (provision SPA route, no DAG)**: green on main today.
- **Test 6 (no "Choose Your Stack" / "Always Included" tab labels)**: RED on main today and intentionally so — the legacy tab strip is still in `StepComponents.tsx`. Flips green when stepComponentsCopy.ts drops `tabChooseLabel` / `tabAlwaysLabel` and StepComponents.tsx drops the top-level `role="tablist"` div.
- **Tests 12, 13, 14 (sidebar / AppDetail / JobsPage)**: RED on main today — the canonical Sovereign-side `Sidebar.tsx` / `AppDetail.tsx` / `JobsPage.tsx` are in flight on a separate branch (companion agent scope). Flip green when those files land + the data-testids in the table below are present.
- **Test 15 (no Phase 0 banners)**: RED on main today — `PhaseBanners.tsx` is still imported by `AdminPage.tsx`. Flips green when the import + file are removed and per-job cards take over.

A passing local run with all 15 green means every regression class the user has shouted about is currently absent. A failing test names the exact source-of-truth file the implementing agent needs to edit.

### 10.3 The 15 guards

Every row names: the user's complaint (paraphrased), the canonical reference, and the file that must NOT regress.

| # | User complaint | Canonical reference | Source-of-truth file | Restored by commit |
|---|----------------|---------------------|----------------------|--------------------|
| 1 | "Card height grew again — should be 108, not 130" | SME marketplace `.app-card` height | `src/pages/wizard/steps/StepComponents.tsx` `.corp-comp-card { height: 108px }` | `691467b4` |
| 2 | "Description text is squished — there's a 70px column wasted on the right" | SME contract minus the `.app-body { padding-right: 72px }` waste | `src/pages/wizard/steps/StepComponents.tsx` `.corp-comp-body` | (cosmetic refactor #175) |
| 3 | "Logo tiles are all white — Temporal/FerretDB/Alloy disappeared" | Each project's homepage / press kit surface | `src/pages/wizard/steps/logoTone.ts` `LOGO_SURFACE` | (logoTone introduction) |
| 4 | "Temporal logo isn't visible — looks like a blank blue square" | `LOGO_SURFACE` brand surface MUST contrast against the glyph | `src/pages/wizard/steps/StepComponents.tsx` `<ComponentLogo>` | (logoTone introduction) |
| 5 | "Wizard steps were in the wrong order somehow" | `WIZARD_STEPS` array | `src/app/layouts/WizardLayout.tsx` | (wizard step refactor #174) |
| 6 | "Don't show the old Choose-Your-Stack / Always-Included tab labels" | SME marketplace single-grid layout | `src/pages/wizard/steps/stepComponentsCopy.ts` (`tabChooseLabel` / `tabAlwaysLabel` retire) + StepComponents.tsx top-level `role="tablist"` retire | (in flight — companion agent) |
| 7 | "Domain step came before Components — that's backwards" | Step order: Components precedes Domain | `src/app/layouts/WizardLayout.tsx` (`WIZARD_STEPS`, `clickable = done`) | (#174) |
| 8 | "Hetzner CPX32 is what we sell — make it the recommended SKU" | `PROVIDER_NODE_SIZES.hetzner` `recommended:true` exactly on `cpx32` | `src/shared/constants/providerSizes.ts` | (provider catalog refactor) |
| 9 | "Huawei SKUs leaked into the Hetzner dropdown" | Per-provider SKU vocabularies are disjoint | `src/pages/wizard/steps/StepProvider.tsx` `skuOptions(provider)` reads `PROVIDER_NODE_SIZES[provider]` only | (provider refactor) |
| 10 | "Provision page has `.html` in the URL — looks like a static page" | tanstack-router SPA route `/provision/$deploymentId` | `src/app/router.tsx` `provisionRoute` + `vite.config.ts` `base: '/sovereign/'` | (DAG retirement) |
| 11 | "The bubble/edge graph is back — get rid of it" | AdminPage card grid replaces the legacy DAG | `src/pages/provision/ProvisionPage.tsx` re-exports `AdminPage` | (DAG retirement) |
| 12 | "Admin sidebar should look exactly like core/console" | `core/console/src/components/Sidebar.svelte` (`<aside class="...w-56...">` + 7-item nav) | `src/pages/sovereign/Sidebar.tsx` | (in flight — companion agent) |
| 13 | "Per-app page should be sectioned, not tabbed" | `core/console/src/components/AppDetail.svelte` sections (hero / About / Connection / Bundled / Tenant / Configuration / Jobs) | `src/pages/sovereign/AppDetail.tsx` | (in flight — companion agent) |
| 14 | "Jobs are expand-in-place cards, not a separate route" | `core/console/src/components/JobsPage.svelte` (button rows + inline expansion) | `src/pages/sovereign/JobsPage.tsx` + `JobCard.tsx` | (in flight — companion agent) |
| 15 | "Get rid of the Hetzner infra + Cluster bootstrap banners" | Per-job cards on AdminPage replace the Phase 0 banners | `src/pages/sovereign/AdminPage.tsx` (drop `<PhaseBanners>` import + delete `PhaseBanners.tsx`) | (in flight — companion agent) |

### 10.4 Tests that need a `data-testid` PR first

Per [`PRINCIPLES.md`](PRINCIPLES.md) #2 (never compromise quality), no test is tagged `.skip()` even when its target component is mid-refactor. Each test fails LOUD with an explicit error message naming the missing `data-testid` so the implementing agent has a precise target.

The list below is the authoritative set of `data-testid` attributes the companion-agent's UI work MUST add for the guards to flip green:

| `data-testid` | Goes on | Required by test |
|---------------|---------|-------------------|
| `admin-sidebar` | `<aside>` root of `src/pages/sovereign/Sidebar.tsx` | #12 |
| `job-row-<id>` | The `<button>` row in `src/pages/sovereign/JobsPage.tsx` | #14 |
| `job-expansion-<id>` | The inline expansion node sibling to `job-row-<id>` | #14 |

The `data-testid="component-card-<id>"` and `data-testid="logo-<id>"` attributes used by tests #1–#4 already exist in the current `StepComponents.tsx`.

### 10.5 Why this lives in `products/catalyst/bootstrap/ui/e2e/`, not `tests/e2e/playwright/`

The repo-level `tests/e2e/playwright/` is owned by the broader E2E suite (issues [#142](https://github.com/openova-io/openova/issues/142)/[#143](https://github.com/openova-io/openova/issues/143)/[#144](https://github.com/openova-io/openova/issues/144) + [#184](https://github.com/openova-io/openova/issues/184)) and pulls together the wizard, admin voucher UI, and unified Blueprint card grid. Co-locating the narrower cosmetic guards next to the UI source they protect:

- keeps the import path to canonical references (e.g. `LOGO_SURFACE`) trivially short,
- lets a UI engineer run the guards via `npm run dev` + `npx playwright test` from a single working directory,
- and makes the GitHub Actions path filter (`products/catalyst/bootstrap/ui/**`) trigger the exact suite that reasons about that tree.

The companion E2E suite agent ([#184](https://github.com/openova-io/openova/issues/184)) and this suite share the `/sovereign` basepath contract; nothing in either file depends on the other.

---

## §11 — Phase-by-phase provisioning plan (Catalyst-Zero waterfall)

> Source: previously `docs/PROVISIONING-PLAN.md` (merged here on 2026-05-20).
> **Historical (Hetzner-era).** This waterfall predates the Huawei kom4dc pivot; it is retained as history. Current provisioning is §0.

The agreed plan for consolidating the existing nova/console/admin/marketplace code into the public OpenOva Catalyst monorepo, deploying it as **Catalyst-Zero** (the first Catalyst Sovereign — running on Contabo, the chicken in the chicken-and-egg problem), and then provisioning the first **franchised Sovereign** on Hetzner via the wizard at `console.openova.io/sovereign`.

**Parent issue:** [#43](https://github.com/openova-io/openova/issues/43). **Sub-tickets:** A–M groups, [#45–#175](https://github.com/openova-io/openova/issues?q=is%3Aopen+%5B+). Post-Group-M continuation tickets ([#161](https://github.com/openova-io/openova/issues/161), [#162](https://github.com/openova-io/openova/issues/162), [#163](https://github.com/openova-io/openova/issues/163), [#167](https://github.com/openova-io/openova/issues/167), [#168](https://github.com/openova-io/openova/issues/168), [#169](https://github.com/openova-io/openova/issues/169), [#170](https://github.com/openova-io/openova/issues/170), [#171](https://github.com/openova-io/openova/issues/171), [#173](https://github.com/openova-io/openova/issues/173), [#174](https://github.com/openova-io/openova/issues/174), [#175](https://github.com/openova-io/openova/issues/175)) extend the plan with the per-Sovereign PowerDNS zone model, pool-domain-manager + registrar adapters, three-mode StepDomain (pool/byo-manual/byo-api), the wizard StepComponents redesign, and k8gb retirement.

### 11.1 Execution status (live)

| Group | Tickets | Status | Commits |
|---|---|---|---|
| A — Code consolidation | 9 | Done | 3c2f7e4 |
| B — SME backend services | 10 | Source migrated; CI workflow live | 7646840 |
| C — Cutover Catalyst-Zero | 8 | Flux is now reconciling Catalyst-Zero from `github.com/openova-io/openova` (public repo) — confirmed via `kubectl get gitrepository -A` returning `openova-public` source serving the catalyst-platform Kustomization | 9d93912, dc56854, bd967a7, 61de3da, 9fdfe07, 8c40984 (Group C cutover merge) |
| D — Wizard | 10 | In progress — Domain capture + Hetzner project ID added; AppsStep replacement pending | 854a063 |
| E — Provisioner backend | 13 | In progress — Real Hetzner client + bootstrap installer + Dynadot DNS landed; SSH kubeconfig fetch is stub | 915c467, db4f21a, 07b4bcf |
| F — Bootstrap-kit Helm charts | 14 | Done — All 12 G2 wrapper charts (original 11 + bp-powerdns [#167](https://github.com/openova-io/openova/issues/167)) + blueprint-release CI live | 8c0f766, 0190c605 |
| G — DNS multi-domain | 6 | Superseded by PowerDNS authoritative ([#167](https://github.com/openova-io/openova/issues/167)) + pool-domain-manager ([#163](https://github.com/openova-io/openova/issues/163)) + registrar adapters ([#170](https://github.com/openova-io/openova/issues/170)) — Dynadot is now one of five registrar adapters inside PDM, not the authoritative DNS surface | db4f21a, 0190c605 ([#167](https://github.com/openova-io/openova/issues/167)), 2854d652 ([#163](https://github.com/openova-io/openova/issues/163)), 567d7e1f ([#170](https://github.com/openova-io/openova/issues/170)) |
| H — Franchise model | 7 | In progress — `docs/FRANCHISE-MODEL.md` authored from existing admin impl; cross-Sovereign voucher deferred | this commit |
| I — Wizard UX | 6 | Design — SSE event log pane + step indicator pending |  |
| J — Hetzner infra | 6 | In progress — cloud-init in repo; firewall + k3s flags wired into provisioner | 07b4bcf |
| K — Documentation | 8 | In progress — STATUS.md + core/README + products/catalyst/README updated; component-count anchor refreshed 53 → 56 (spire + nats-jetstream + sealed-secrets factored in); reconcile-pass-1 (2026-04-29) refreshed canonical docs against PowerDNS/PDM/registrar-adapter ground truth | 3c2f7e4, 8c0f766, group-k-docs, reconcile-pass-1 |
| L — Testing | 8 | Design — Playwright + integration tests pending |  |
| M — End-to-end DoD | 9 | Design — Awaiting Hetzner credentials from sovereign-admin + first OCI-artifact CI runs to complete |  |

### 11.2 The chicken-and-egg problem and its resolution

Catalyst is a Kubernetes-native control plane that provisions other Sovereigns. Provisioning a Sovereign requires a **provisioner service** (`catalyst-provisioner.openova.io` per §9.2). That provisioner has to **run somewhere**. It cannot run inside the Sovereign it is provisioning (chicken-and-egg).

**Resolution:** the legacy nova/console/admin/marketplace stack currently running on **Contabo k3s** (in namespaces `catalyst`, `sme`, `marketplace`, `website`) is **Catalyst-Zero** — the first Sovereign. It exists today, has running pods today, and is the chicken from which the egg (the first Hetzner-hosted franchised Sovereign) gets provisioned.

The work in this plan **consolidates** that existing code into the public repo, **redeploys** it as a public-repo build (CI from `github.com/openova-io/openova`), and then **uses it** to provision the first franchised Sovereign. There is no greenfield "build Catalyst from scratch" — the Sovereign already exists; we are aligning it to the canonical Catalyst contract.

### 11.3 Current state inventory (verified against live cluster + repos, 2026-04-28)

#### 11.3.1 Code locations (today)

| What | Where today | Where it must end up |
|---|---|---|
| Catalyst console UI (Astro+Svelte) | `openova-private/apps/console/` | `openova/core/console/` |
| Catalyst admin UI (Astro+Svelte) | `openova-private/apps/admin/` | `openova/core/admin/` |
| Catalyst marketplace UI (Astro+Svelte) | `openova-private/apps/marketplace/` | `openova/core/marketplace/` |
| marketplace-api (Go backend) | `openova-private/website/marketplace-api/` | `openova/core/marketplace-api/` |
| Catalyst-zero deployment chart | `openova-private/clusters/contabo-mkt/apps/catalyst/` | `openova/products/catalyst/chart/templates/` |
| Vite scaffold for sovereign-wizard | `openova/products/catalyst/bootstrap/ui/` | merges into `openova/core/console/src/pages/sovereign/` |
| CI workflows (6 of them) | `openova-private/.github/workflows/{catalyst-build,marketplace-api-build,sme-{admin,console,marketplace,services}-build}.yaml` | `openova/.github/workflows/` |
| Voucher / billing / tenants admin surface | `openova-private/apps/admin/src/{components/BillingPage.svelte, lib/api.ts, pages/{billing,catalog,orders,tenants}.astro}` | `openova/core/admin/...` (carry forward unchanged) |

#### 11.3.2 Live deployment on Contabo (verified via `kubectl get all -A`)

| Namespace | Pods running | Notes |
|---|---|---|
| `catalyst` | catalyst-api + catalyst-ui | 39 days uptime |
| `sme` | console + admin + marketplace | 5–6 days uptime |
| `marketplace` | marketplace-api | 13 days uptime |
| `website` | openova-website | live |

These pods are Catalyst-Zero. They stay running through Phases 1–2; Phase 2 is a rolling-update cutover to public-repo image builds.

#### 11.3.3 Existing 5-step wizard (the "Components (5)" page reference)

The "Components (5)" the user referenced is the 5-step marketplace flow at `openova-private/apps/marketplace/src/components/`:

```
PlanStep → AppsStep → AddonsStep → CheckoutStep → ReviewStep
```

`AppsStep` is what gets replaced with the unified marketplace card grid (driven by the same `bp-<x>` Blueprint surface every Catalyst Sovereign uses).

#### 11.3.4 Voucher mechanism (already implemented)

Lives in `openova-private/apps/admin/`:

- `src/components/BillingPage.svelte` — voucher / billing UI
- `src/lib/api.ts` — voucher API client
- `src/pages/{billing,catalog,orders,tenants}.astro` — admin pages

This is the **canonical** voucher implementation. Do not redesign. Read what's there, propagate to franchised Sovereigns, document in [`BUSINESS-STRATEGY.md` §10.8](BUSINESS-STRATEGY.md#108-franchise-model--end-to-end-mechanics) (the franchise model, folded from the former `FRANCHISE-MODEL.md`).

### 11.4 Architectural agreements (from the design conversation, durable)

These agreements survive any context compaction and apply to every phase of the work below.

1. **Catalyst-Zero is the existing Contabo deployment.** Not greenfield. The work is consolidate + cutover + extend, not rebuild.
2. **omani.works is the first Sovereign-provided subdomain pool** (registered to the OpenOva Dynadot account). User dynamically picks `omantel.omani.works` during provisioning. The wizard offers BYO domain (customer's own) or a Sovereign-pool subdomain (default). Multi-region setups land in the multi-region chain once the single-region first run ships.
3. **Existing admin voucher implementation is the source of truth.** Do not propose new CRDs. Read the existing implementation, propagate it to franchised Sovereigns, document it.
4. **G2 quality only.** Catalyst-curated wrapper Helm charts at `platform/<x>/chart/` for every component in the bootstrap kit. No upstream-as-is shortcuts. No corner-cutting. The unified Blueprint contract from §3 is the standard.
5. **No mocks. No partial deliveries.** Waterfall — every phase produces real, deployed, working artifacts in a single ship.
6. **All product code is public.** Per the build-minutes constraint, code moves to `openova/` (the public monorepo) before any further development. CI runs in the public repo from this point onward.
7. **The Vite scaffold at `products/catalyst/bootstrap/ui/`** merges into `core/console/src/pages/sovereign/`. It does not become its own deployable.
8. **Sovereign-provisioning wizard target URL: `console.openova.io/sovereign`.** Captured fields include domain (BYO or pool), Hetzner Cloud API token, Hetzner project ID, Hetzner region (runtime parameter, never hardcoded), plus the marketplace-style App selection.
9. **The Hetzner region is a runtime parameter chosen by the wizard user.** Never hardcoded anywhere in code.
10. **Dynadot is OpenOva's registrar of record for the pool domains.** The `dynadot-api-credentials` K8s secret in `openova-system` is account-scoped and covers `openova.io` plus `omani.works` (and any other domain in the same Dynadot account). Post-[#167](https://github.com/openova-io/openova/issues/167)/[#170](https://github.com/openova-io/openova/issues/170) Dynadot is **not** authoritative DNS for any Sovereign zone — bp-powerdns is. Dynadot is one of five registrar adapters PDM uses to (a) keep the OpenOva pool domains' parent-zone NS records pointing at OpenOva PowerDNS and (b) honour `byo-api` Sovereigns whose customer happens to use Dynadot.

### 11.5 The 8-phase waterfall

Each phase produces one or more commits to `openova/`. Each commit is real working code, not scaffold. No phase is skipped, abbreviated, or deferred.

#### 11.5.1 Phase 1 — Code consolidation (openova-private → openova)

**What:** `git mv` the 4 apps (`console`, `admin`, `marketplace`, `marketplace-api`) from openova-private to `openova/core/`. Move 6 CI workflows to `openova/.github/workflows/`. Move Catalyst-Zero deployment manifests from `openova-private/clusters/contabo-mkt/apps/catalyst/` to `openova/products/catalyst/chart/templates/`.

**Outputs:**

- `openova/core/{console,admin,marketplace,marketplace-api}/` populated
- `openova/.github/workflows/{catalyst-build,marketplace-api-build,sme-*-build}.yaml`
- `openova/products/catalyst/chart/templates/{api-deployment,api-service,ui-deployment,ui-service,ingress}.yaml`
- `openova/products/catalyst/chart/Chart.yaml` (new)
- All import paths, image refs (`ghcr.io/openova-io/openova/{console,admin,marketplace,marketplace-api,catalyst-api,catalyst-ui}:<sha>`) updated
- validation-log entry: Pass 105

**Commit message:** `feat(consolidation): move Catalyst-Zero apps + CI from openova-private to public monorepo`

#### 11.5.2 Phase 2 — Cutover Catalyst-Zero to public-repo build

**What:** Trigger first public-repo CI run, get `:<sha>` images into GHCR, roll the existing Contabo deployment to the new images. Catalyst-Zero is now built from the public repo. Delete legacy paths from `openova-private` (preserved in git history).

**Outputs:**

- GHCR images at `ghcr.io/openova-io/openova/{console,admin,marketplace,marketplace-api,catalyst-api,catalyst-ui}:<sha>`
- Contabo k3s pods rolled to new image SHAs
- `openova-private` cleaned of legacy paths
- validation-log entry: Pass 106

**Commit message:** `infra(cutover): Catalyst-Zero now built from public repo`

**Acceptance:** `kubectl describe pod` on each rolled pod shows `image: ghcr.io/openova-io/openova/...`. Console at `console.openova.io` still loads. Brief rolling-update window (<60s).

#### 11.5.3 Phase 3 — Sovereign-provisioning wizard

**What:** Build the wizard at `core/console/src/pages/sovereign/` using the Vite scaffold. Replace the legacy 5-step marketplace flow's `AppsStep` with a unified marketplace card grid (driven by `bp-<x>` Blueprint surface). Add Sovereign-provisioning-specific fields:

- Domain: BYO (customer's own domain) **or** pool selection (default `omani.works` → user picks subdomain like `omantel`, `acme-bank`, etc.)
- Hetzner Cloud API token (capture, store via ESO into OpenBao, never log)
- Hetzner project ID
- Hetzner region (dropdown of valid Hetzner regions; runtime parameter)
- Sovereign owner email (becomes initial sovereign-admin)
- Initial App selection (the unified marketplace grid)

**Outputs:**

- `openova/core/console/src/pages/sovereign/index.astro` + sub-pages for each wizard step
- `openova/core/console/src/components/sovereign/{DomainStep,HetznerStep,AppsStep-unified,ReviewStep}.svelte`
- The legacy bootstrap Vite scaffold at `openova/products/catalyst/bootstrap/ui/` is merged in and the directory deleted (its content is now part of `core/console/`)
- validation-log entry: Pass 107

**Commit message:** `feat(console): sovereign-provisioning wizard at /sovereign with domain + Hetzner inputs + unified marketplace App selection`

#### 11.5.4 Phase 4 — Provisioner backend

**What:** Build the wizard's backend at [`products/catalyst/bootstrap/api/`](../products/catalyst/bootstrap/api/) (the Go service deployed as `catalyst-api` in the `catalyst` namespace on Catalyst-Zero). Real backend that takes wizard input → calls OpenTofu → returns Sovereign provisioning state via SSE. Per [`PRINCIPLES.md`](PRINCIPLES.md) #3, **no cloud APIs are called from Go directly** — OpenTofu owns Phase 0, Crossplane owns day-2, and Hetzner client code is reserved for read-only credential validation.

**Outputs:**

- [`products/catalyst/bootstrap/api/internal/provisioner/`](../products/catalyst/bootstrap/api/internal/provisioner/) — thin wrapper around `tofu` that writes `tofu.auto.tfvars.json` from validated wizard input, runs `tofu init && tofu plan && tofu apply -auto-approve`, streams stdout/stderr lines to the wizard via SSE
- [`products/catalyst/bootstrap/api/internal/hetzner/`](../products/catalyst/bootstrap/api/internal/hetzner/) — read-only Hetzner client for credential validation (`POST /api/v1/credentials/validate`); never used to mutate cloud state
- [`products/catalyst/bootstrap/api/internal/pdm/`](../products/catalyst/bootstrap/api/internal/pdm/) — PDM client (`/v1/reserve`, `/v1/commit`, `/v1/validate`) for pool-subdomain allocation and registrar-token validation
- [`products/catalyst/bootstrap/api/internal/dynadot/`](../products/catalyst/bootstrap/api/internal/dynadot/) — Dynadot client (used as one registrar adapter inside PDM's adapter set, not for direct DNS writes from this service)
- [`products/catalyst/bootstrap/api/internal/handler/`](../products/catalyst/bootstrap/api/internal/handler/) — REST handlers including `POST /api/v1/deployments`, `GET /api/v1/deployments/{id}/logs` (SSE), `POST /api/v1/deployments/{id}/phases/{phase}/retry`, `POST /api/v1/credentials/validate`, `POST /api/v1/subdomains/check`, `GET /api/v1/registrars`
- [`infra/hetzner/main.tf`](../infra/hetzner/main.tf) — OpenTofu module (network, firewall, ssh-key, control-plane + worker servers, load balancer)
- validation-log entry: Pass 108

**Commit message:** `feat(provisioner): real Hetzner Sovereign provisioning end-to-end`

#### 11.5.5 Phase 5 — Bootstrap kit Helm charts (G2 quality)

**What:** Real Catalyst-curated wrapper Helm charts at `platform/<x>/chart/` for every bootstrap-kit component. Each chart wraps upstream OSS with Catalyst-specific values, includes a `blueprint.yaml` per the unified Blueprint contract from §3, publishes a `bp-<name>:<semver>` OCI artifact via CI fan-out.

**Components (in dependency order):**

1. `platform/cilium/chart/` (CNI must come first)
2. `platform/cert-manager/chart/`
3. `platform/flux/chart/` (host-level)
4. `platform/crossplane/chart/`
5. `platform/sealed-secrets/chart/` (transient bootstrap-only)
6. `platform/spire/chart/` (opt-in — SPIRE deferred from bootstrap-kit by PR #665; the `platform/spire/` folder is retained)
7. `platform/nats-jetstream/chart/`
8. `platform/openbao/chart/`
9. `platform/keycloak/chart/`
10. `platform/gitea/chart/`
11. `products/catalyst/chart/` — the umbrella `bp-catalyst-platform`

**Outputs:**

- 11 directories with `Chart.yaml`, `values.yaml`, `templates/`, `blueprint.yaml`, optional `compositions/`, `policies/`, `overlays/`
- 11 entries in `openova/.github/workflows/blueprint-release.yaml` (path-matrix CI fan-out)
- 11 OCI artifacts published at `ghcr.io/openova-io/bp-<name>:<semver>` after first CI run
- One commit per chart (11 commits) — incremental review possible
- validation-log entries: Pass 109 through Pass 119

**Commit messages:** `feat(bp-<name>): G2 Catalyst-curated chart for <name> per BLUEPRINT-AUTHORING contract`

#### 11.5.6 Phase 6 — DNS architecture: PowerDNS authoritative + PDM + registrar adapters

**What:** The DNS architecture has two layers. **Authoritative DNS** lives on bp-powerdns ([#167](https://github.com/openova-io/openova/issues/167)) — every Sovereign zone (pool: `omantel.omani.works`, BYO: `acme.bank.com`) gets its own PowerDNS zone with DNSSEC + lua-records. **Allocation + registrar control** lives on the pool-domain-manager service ([#163](https://github.com/openova-io/openova/issues/163)), which exposes registrar adapters ([#170](https://github.com/openova-io/openova/issues/170)) for byo-api flow:

- **Pool subdomains** (e.g. `<sub>.omani.works`, `<sub>.omani.homes`): PDM `/v1/reserve` checks availability, `/v1/commit` creates the per-Sovereign PowerDNS zone, writes the canonical 6-record set, and updates the parent zone's NS delegation via the OpenOva Dynadot registrar adapter.
- **BYO with manual NS-flip** (`byo-manual`): wizard surfaces the OpenOva NS list; customer pastes them into their own registrar UI; catalyst-api polls until propagation; PDM `/v1/commit` then writes the canonical record set into the new PowerDNS zone (no parent-zone change from OpenOva).
- **BYO with API NS-flip** (`byo-api`): customer picks their registrar from the supported list (Cloudflare, Namecheap, GoDaddy, OVH, Dynadot — [#170](https://github.com/openova-io/openova/issues/170)), pastes a token; PDM `/v1/validate` confirms scope read-only; on commit, the matching registrar adapter flips the NS records to OpenOva's NS set.

**Outputs:**

- [`core/pool-domain-manager/`](../core/pool-domain-manager/) — Go service deployed at `pool-domain-manager` in `openova-system`, CNPG-backed `pdm-pg`. Modules: `internal/allocator`, `internal/pdns`, `internal/registrar`, `internal/dynadot`, `internal/reserved`, `internal/store`. CI: [`.github/workflows/pool-domain-manager-build.yaml`](../.github/workflows/pool-domain-manager-build.yaml).
- [`platform/crossplane/compositions/composition-pool-allocation.yaml`](../platform/crossplane/compositions/composition-pool-allocation.yaml) + matching XRD — declarative Crossplane wrapper around PDM `/v1/reserve` so Sovereign provisioning runs through the canonical IaC path.
- [`platform/powerdns/`](../platform/powerdns/) — bp-powerdns wrapper chart (Chart.yaml, values.yaml, blueprint.yaml, templates) with DNSSEC + lua-records on by default, dnsdist companion for rate-limiting.
- validation-log entry: Pass 120 (component-count refresh + PDM landing).

**Commit message:** `feat(dns): bp-powerdns + pool-domain-manager + registrar adapters for pool/byo flows`

#### 11.5.7 Phase 7 — Franchise model docs + voucher propagation

**What:** Read existing voucher implementation in admin app. Write [`BUSINESS-STRATEGY.md` §10.8](BUSINESS-STRATEGY.md#108-franchise-model--end-to-end-mechanics) documenting it as canonical. Ensure the new Sovereign at `omantel.omani.works` has its own admin surface (the same admin app, deployed inside the Sovereign) where omantel-admin can issue vouchers to omantel's tenants. Update [`GLOSSARY.md`](GLOSSARY.md) with `Voucher` and `Franchisee` definitions if not already present.

**Outputs:**

- `openova/docs/FRANCHISE-MODEL.md` — canonical doc
- Updates to [`GLOSSARY.md`](GLOSSARY.md) if needed
- Updates to [`BUSINESS-STRATEGY.md`](BUSINESS-STRATEGY.md) revenue model if needed
- validation-log entry: Pass 121

**Commit message:** `docs(franchise): canonical franchise model + voucher propagation, sourced from existing admin impl`

#### 11.5.8 Phase 8 — End-to-end provisioning (live demo / DoD)

**What:** From browser at `console.openova.io/sovereign`:

1. User logs in (Keycloak SSO)
2. Picks "New Sovereign"
3. Pastes Hetzner Cloud API token + project ID, picks region (any — runtime parameter)
4. Picks domain: pool → `omani.works` → user types `omantel` (creates `omantel.omani.works`)
5. Picks initial Apps (unified marketplace selection)
6. Click Provision
7. Watches SSE-driven progress for ~10 minutes
8. Provisioning completes; new Sovereign at `omantel.omani.works` is reachable
9. omantel-admin (initial sovereign-admin) logs into `console.omantel.omani.works`
10. omantel-admin issues 1 voucher
11. A fictional customer redeems the voucher at `omantel.omani.works/redeem?code=...`
12. Customer's Organization + Environment + first App is created on omantel.omani.works
13. Customer reaches their App's URL

**Acceptance:** every step above works without intervention. No mocks, no manual steps beyond the browser clicks.

**Outputs:**

- validation-log entry: Pass 122 — DoD documented with screenshots / kubectl evidence
- Optional: this section in [`RUNBOOKS.md`](RUNBOOKS.md) for repeatability

### 11.6 What this plan does NOT change

- The unified Application = Gitea Repo model (Pass 103) is preserved everywhere. The franchised Sovereign at omantel.omani.works will use the same model — one Gitea Org per Catalyst Organization, one Gitea Repo per Application.
- The 5 conventional Gitea Orgs convention (`catalog`, `catalog-sovereign`, `<org>` per Catalyst Organization, `system`) applies to the new Sovereign exactly as it does to Catalyst-Zero.
- The component-count anchor (Pass 104 set 53; Pass 105 raised it to 56 with spire + nats-jetstream + sealed-secrets) holds. SeaweedFS unified S3 encapsulation, Guacamole in bp-relay, OpenBao independent-Raft per region — all preserved.
- The audit procedure stays on-demand (no scheduled loops). The `audit-catalyst-docs` skill is the only validation entry point.

### 11.7 References

- [`ARCHITECTURE.md`](ARCHITECTURE.md) — target architecture (the design Catalyst-Zero is being aligned to)
- §9.3 above — bootstrap kit dependency order (canonical reference for Phase 5 of this plan)
- §3 above — unified Blueprint shape (the contract Phase 5 charts must satisfy)
- [`STATUS.md`](STATUS.md) — gets updated incrementally as each phase lands
- §8 above — how to validate after each phase
- `docs/archive/validation-log.md` Pass 1–104 — historical record; Pass 105+ tracks this plan's execution

---

## §12 — Debugging cookbook — hard-won lessons

Platform/upstream behaviours that exist regardless of our code, discovered the hard way during live Sovereign bring-up. Where §7 is a fast symptom→recovery table for provisioning, this section captures the deeper *root-cause* lessons (folded in from the former `docs/lessons-learned/` subdir on 2026-06-03). Each is **symptom → root cause → fix**.

### 12.1 Flux helm-controller SA needs `cluster-admin` in `flux-system`

**Symptom**: Every HelmRelease stalls in `pending-install` / `pending-upgrade` / `uninstalling`; user-facing message `Unlocked Helm release ... in pending-install state` with no progress.

**Root cause**: bp-flux's upstream subchart ships a `cluster-reconciler` ClusterRoleBinding that subjects the helm-controller (and kustomize-controller) SA in the **wrong namespace** (`catalyst-system`), but the controllers actually run in `flux-system`. They can't read/update the `sh.helm.release.v1.<name>.<n>` state Secrets they store in `flux-system`.

**Fix**: bp-flux 1.1.3+ ships a Catalyst-managed `catalyst-cluster-reconciler` binding (`platform/flux/chart/templates/catalyst-cluster-reconciler-rbac.yaml`) that subjects helm-controller AND kustomize-controller in `.Values.catalyst.fluxNamespace` (default `flux-system`) to `cluster-admin`, independent of and authoritative over the upstream binding. Diagnostic before chasing chart bugs:
```bash
kubectl get clusterrolebinding -o json | jq '.items[] | select(.subjects[]?.namespace=="flux-system" and .subjects[]?.name=="helm-controller")'
```
If the `roleRef` is weaker than `cluster-admin` (no `secrets/{get,list,update,delete}` in flux-system), the controller can't manage its own state. (Refs #338)

### 12.2 helm-controller parses every template even when `{{- if }}`-gated

**Symptom**: Install fails with `function "X" not defined` (e.g. `fromToml`) even though `.Values.X.enabled` is `false` and would never render the offending template.

**Root cause**: helm-controller's bundled helm SDK **parses** every template file at install time regardless of value gating. A function the bundled SDK doesn't define (e.g. `fromToml` from helm 3.13+ on an older SDK) aborts parse before gating applies. Hit live on bp-seaweedfs (upstream `seaweedfs/seaweedfs` 4.22.0 `templates/shared/security-configmap.yaml`, gated on `enableSecurity: false`; upstream 4.59.0, the vendored version, calls it no more).

**Fix**: A values override NEVER works here. Either (1) vendor the upstream chart into `platform/<name>/chart/charts/<upstream>/`, drop the `dependencies:` decl, physically delete the offending template, and bump the bp major version; or (2) upgrade helm-controller to a release whose bundled helm SDK supports the function (verify the SDK version before bumping). (Refs #340)

### 12.3 `before-hook-creation` deadlocks when the CRD ships from the same chart's subchart

**Symptom**: First install deadlocks with `failed post-install: ... resource mapping not found for name "<crname>" ... no matches for kind "<Kind>" in version "<group>/<version>" ensure CRDs are installed first`.

**Root cause**: A wrapper chart that ships both an upstream subchart registering a CRD AND a Catalyst-side CR of that kind gated with `helm.sh/hook-delete-policy: before-hook-creation`. The `before-hook-creation` lookup runs *before* the subchart's CRDs finish registering, so the apiserver has no mapping for the kind yet. Hit on bp-crossplane@1.1.2 (`CompositeResourceDefinition`) and bp-external-secrets@1.0.0 (`ClusterSecretStore`).

**Fix**: Never put a CR template with `before-hook-creation` in the same release as the subchart that registers its CRD. Split into a controller chart + a CR chart, sequenced via Flux `dependsOn` — the CR chart needs no hook annotations because Flux guarantees the controller is `Ready=True` (and CRDs registered) before it starts. Done in PR #247 (bp-crossplane → bp-crossplane-claims@1.0.0) and PR #334 (bp-external-secrets → bp-external-secrets-stores@1.0.0). (Refs #318 #331 #247)

### 12.4 Flux v2.4 helm-controller logs HelmRelease as nested JSON, not a flat string

**Symptom**: An external log-tailer / observability surface parsing helm-controller stdout renders **empty** — every line silently dropped.

**Root cause**: Older regexes assume a flat tag (`helmrelease="flux-system/bp-cilium"`). Flux v2.4's helm-controller actually emits structured JSON with the release as a **nested object** (`"HelmRelease": {"name": "bp-mimir", "namespace": "flux-system"}`). A flat-string regex matches zero lines.

**Fix**: Any parser must support BOTH shapes (the logger format isn't stable across Flux versions or operator-configured backends). `internal/helmwatch/logtailer.go` uses an alternation regex whose first arm matches the flat-string form and second arm matches the nested-object form; the consumer takes whichever capture group fired. Pin test fixtures to real production log samples so a future Flux upgrade that breaks the parse fails CI instead of going silent. (Refs #305)

### 12.5 chi does NOT decode `%3A` (path-safe specials) before route matching

**Symptom**: A path parameter that legitimately contains `:` (e.g. catalyst-api `jobId = "<deploymentId>:<jobName>"`) returns **404** when the client percent-encodes it; the raw-colon form returns 200.

**Root cause**: go-chi treats the percent-encoded form as part of the literal path — it does NOT decode `%3A` (or other RFC 3986 path-safe specials `@ & = + $ , ;`) before route matching. Most other routers (Express, Gin, ASP.NET) DO decode first, so a frontend that blindly `encodeURIComponent`s every path segment round-trips with them and silently 404s on chi. Invisible in TS unit tests that stub fetch (no real router in the loop).

**Fix**: Insert path params that can contain path-safe specials **raw** into the chi-routed URL; reserve `encodeURIComponent` for true reserved chars (`?`, `#`). For hex IDs / slugs the encode is a no-op anyway. Add a regression test at the integration boundary asserting the request URL carries the raw `:` and rejects `%3A`. (Refs #305)

### 12.6 Where catalyst-api's `tofu destroy` takes the cloud's keys from

**Symptom**: A wipe long after the installation asks for the cloud's keys again, or ends with `the key of the state` in its message.

**Root cause**: No file of the work folder holds a key of a cloud (ADR-0080). A destroy runs with the keys of its request. For 24 hours after a failure the parent's OpenBao still has the given ones; afterwards they are given again, or the parent's own access serves where the installation was made with it. The state is encrypted, and its key is the entry `install-keys-<deployment id>-state` of the parent's OpenBao.

**Fix**: Give the keys in the wipe. When the message says that the secret store does not answer, bring OpenBao back and start the wipe again: OpenTofu was not started and no file was changed. What the wipe removed all the same differs per cloud: on AWS only the machines and the scaling groups of node pools with bounds, on Hetzner, on Huawei and on a local engine what is listed for the deployment there, on a given server the cluster. The result of the wipe names the destroy that did not run. When it says that the store holds no key for an encrypted state, restore that entry from OpenBao's backup; no new key opens the state.

**Before a release with ADR-0080 goes onto a parent**: (1) install the release with SEC-657 on every Sovereign that is still to be handed over; no program checks this. (2) Make a backup of the parent's OpenBao and test that it can be restored. (3) On the hosts that run the flight, pre-flight and drill scripts, export `TF_VAR_huawei_access_key`, `TF_VAR_huawei_secret_key` and `TF_VAR_hcloud_token`. There is no way back: an older release cannot read an encrypted state, so it can neither retry nor destroy an installation that has run with this one. (Refs #318)

### 12.7 Renaming a persisted JSON tag silently drops legacy on-disk data

**Symptom**: After renaming a struct's JSON tag (e.g. `json:"batchId"` → `json:"parentId"`), records written before the rename come back with the new field empty — no error, no log line. UI that depends on the field (e.g. canvas parent relationships) renders blank only on deployments provisioned before the rename. Tests miss it because every fixture uses the new shape.

**Root cause**: `encoding/json.Unmarshal` silently ignores any object key with no matching struct tag.

**Fix**: When renaming a persisted JSON tag, add a read-tolerant sibling field carrying the **legacy** tag, hoist it to the new field in `loadIndex` (or equivalent), and strip it before the next persist so the on-disk record becomes canonical. Add a test that hand-writes the legacy shape and asserts the migration. If the new wire shape promises derived data the old records can't supply, synthesize it at read time too — the migration must be invisible to consumers, not just to the unmarshaller. (Refs #351)

### 12.8 Keycloak `CLIENT.DESCRIPTION` is `varchar(255)`

**Symptom**: keycloak-config-cli realm-import Job fails with `PSQLException: value too long for type character varying(255)`, exhausts `backoffLimit`, Helm rolls back bp-keycloak, and **every** HR with `dependsOn: bp-keycloak` stalls `Ready=False` — cluster-wide blast radius from one wordy comment.

**Root cause**: Keycloak's schema caps `public.CLIENT.DESCRIPTION` at `varchar(255)`; the JDBC batch aborts on the first over-length description.

**Fix**: Every `"description":` in `platform/keycloak/chart/templates/configmap-*-realm.yaml` (sovereign-realm, tenant-realm, per-Org-realm) must be ≤255 chars; push rationale into the YAML comment ABOVE the JSON block (unbounded), not the JSON body. Chart test `tests/g117-e2e-realm-client-description-255-cap.sh` re-asserts the cap at render across `clients[]`, `authenticationFlows[]`, `authenticatorConfig[]` and warns >200 to surface drift early. (Refs #2816 #2802 #2827 #1285)

### 12.9 `helm template --show-only` returns the WHOLE multi-doc file

**Symptom**: A chart test extracting `.data["..."]` from a `--show-only templates/foo.yaml` render gets `null\n---\nnull`; the downstream `jq` aborts `parse error: Invalid numeric literal`, the test silently exits non-zero, and the Blueprint Release stops publishing the chart to GHCR — blocking every Sovereign pinned to that (now non-existent) chart version.

**Root cause**: `--show-only` emits **every** document in the file, not just the requested kind. A sibling Secret/ConfigMap with no matching data key pollutes the extraction.

**Fix**: In chart tests always `select(.kind == "<ExpectedKind>")` before extracting `.data["<key>"]`, even when today only one kind renders. And confirm the data key against the actual template (the sovereign-realm key is `sovereign-realm.json`, NOT `realm.json`) — don't guess from sibling tests. (Refs #2816 #2789 #2806 #2817)

### 12.10 `gitea admin auth list --vertical-bars` pads cells with TABS, not spaces

**Symptom**: A `gitea admin auth update-oauth --id "$AUTH_ID"` call aborts with `invalid value "1\t" for flag -id: parse error`; the bp-gitea SSO-configure Job exhausts backoffLimit and rolls back, blocking bp-catalyst-platform / bp-self-sovereign-cutover / bp-sso-bridge / bp-continuum on `dependency 'flux-system/bp-gitea' is not ready`.

**Root cause**: Despite the `|`-separated framing, Gitea left-pads each field with **tabs** to align columns. An awk strip that removes only spaces (`gsub(/ /, "", $1)`) leaves a trailing `\t` in the ID.

**Fix**: When parsing tab-aligned columnar CLI output, use `gsub(/[[:space:]]+/, "", $field)` (strips spaces, tabs, CR in one pass). Chart test `tests/g117-e2e-a1-auth-id-tab-strip.sh` re-asserts the pattern against a representative `--vertical-bars` sample and the live template. (Refs #2816 #2821 #2826)

### 12.11 `sovereign-fqdn` ConfigMap data key is `fqdn`, not `sovereignFqdn`

**Symptom**: bp-sso-bridge reconciler is a silent no-op for days — each tick logs `WARN: sovereign-fqdn ConfigMap missing; skipping tick`; Tier-1 OpenBao `sso/<app>` writes and per-Org realm reconciliation never run; bp-gitea/bp-grafana post-install hooks wait on ExternalSecrets backed by empty OpenBao paths and time out.

**Root cause**: bp-catalyst-platform emits the ConfigMap with literal data key `fqdn`, but the bp-sso-bridge chart default for the key-name env var was `sovereignFqdn` — a one-character contract drift that produced an SSO-stack-wide outage with no obvious blame.

**Fix**: Whenever a chart consumer reads a ConfigMap data key by name, add a cross-chart contract test that pins the consumer's default to the emitter's literal key (`tests/g117-e2e-a1-sovereign-fqdn-key-contract.sh` compares both sides; either-side drift fails CI). Don't trust reviewer attention to catch one silent log line per 6 minutes — it didn't, for a week. (Refs #2816 #2820 #2683)

---

## §13 — Rules of engagement for light testing

> State: rule. Enforced by: platform/machine-operations/chart/values.yaml, platform/machine-operations/chart/crds/testscopes.yaml, products/catalyst/bootstrap/api/internal/machines/operations/test.go, products/catalyst/bootstrap/api/internal/machines/runner/test.go, INF-G07

A light test is a MachineRun of kind `test` of the machine operations Blueprint (`platform/machine-operations`): one Job per selected machine runs passive checks against that machine's own address, under a TestScope (`machines.openova.io/v1alpha1`). These are its rules of engagement: when testing may be switched on at all, what a scope must contain, who approves, the cloud terms every run keeps, and how a test is stopped. The controller holds every rule that names a field. The rules that name a person or a provider are held by the people who change Git.

### 13.1 Testing stays off on a provider pack until its provider question is answered

The chart value `testing.enabled` (`platform/machine-operations/chart/values.yaml`) is `false`. While it is `false`, the operations controller (flag `--testing-enabled`) refuses every test run with `testing-disabled` and starts no Job, whatever a TestScope says, and the condition `Ready` of every scope has the reason `TestingDisabled`.

- `testing.enabled` stays `false` on every Sovereign of a provider pack ([`docs/generated/providers.md`](generated/providers.md)) until the open decision on providers whose terms restrict scanning is answered. The proposed default of that decision: test runs stay off on that pack until the provider confirms in writing that the tests are allowed. The other option is to allow tests of the Organization's own addresses without that confirmation. Neither is decided.
- No file in this repository sets `testing.enabled` to `true`. A change that sets it on a Sovereign states in its pull request which pack the Sovereign runs on and the answer that allows it.
- Nothing in the platform reads a provider's terms. The default `false` and this rule are the only guard.

### 13.2 What a scope must contain

A TestScope is changed in Git. Nothing is allowed by leaving a field out. The fields `machineSelector`, `profiles`, `windowRef`, `expiresAt` and `approvers` are required.

| Field | Rule |
|---|---|
| `enabled` | Default `false`: every run of the scope fails with `scope-disabled`. |
| `machineSelector` | At least one `matchLabels` or `matchExpressions` entry, and never the class `node` (`machines.openova.io/class: node`). Only Machines of the inventory are targets: no field takes a host name, a URL, an address or a range. |
| `namespaces` | Empty: the scope's own namespace. A list is honoured only for a scope in `catalyst-infra`; elsewhere a list that names another namespace makes the scope invalid (`scope-invalid`). |
| `ports` | Default `80` and `443`, 1 to 20 ports, never `22` and never `8200` (OpenBao). |
| `profiles` | One or both of `web-passive` and `network-passive` (13.4). |
| `windowRef.name` | A MaintenanceWindow in the scope's namespace. A target starts only while it is open. |
| `expiresAt` | After it the scope starts nothing (`scope-expired`). |
| `maxRunDuration` | Default `1h`, at most `4h`. Each Job ends at it, and never after `expiresAt`. |
| `rateLimit.requestsPerSecond` | 1 to 50 requests a second to one machine, default 10. |
| `approvers` | 1 to 50 e-mail addresses of sovereign-admin users (13.3). |
| `rearmAfter` | Set only to re-arm the scope after a kill (13.5). |

The controller tests only a Machine of class virtual machine or host, in phase `Active`, with a primary address, and not quarantined. A Machine whose operating system is not known is refused with the reason `OSUnknown`.

### 13.3 Who approves

- Every test run waits in `AwaitingApproval` until one person on the scope's `approvers` who is not the requester (`spec.requestedBy`) approves it. One approval is enough. The requester's own approval never counts.
- An approval is an entry `{by, at}` in `spec.approvals` of the MachineRun. The controller counts it only when `by` is a listed approver who is not `spec.requestedBy`. The approvals route of the run routes serves patch runs only, so a test run has no approval route yet (13.6).
- The list of approvers changes in Git, by review, like the rest of the scope.

### 13.4 The cloud terms every run keeps

| Term | How a run keeps it |
|---|---|
| No denial of service | Profile `network-passive` is Nuclei with the templates of its image only, signed templates only, the protocols tcp, ssl, dns and http, the tags `tech,detect,ssl,tls,dns` and never `intrusive,dos,fuzz,bruteforce,default-login,vuln`: no code, headless or fuzzing template and no out-of-band server. Profile `web-passive` is the ZAP baseline: a spider capped at one minute and passive rules, with no active scan. No profile runs an exploitation or command-and-control tool. |
| No flooding | `rateLimit.requestsPerSecond` is passed to Nuclei (`-rl`), and each Job ends at `maxRunDuration`. |
| No other customers' addresses | The target list of a Job holds only `<address>:<port>` lines of its machine's primary address and the scope's ports, and the runner refuses a list that holds anything else. Each Job has an egress policy that reaches its machine only at that address and on those ports; besides it, only the evidence store and the cluster DNS. |
| No scanning of foreign addresses from a provider that forbids it | 13.1: testing stays off on that pack. The platform does not prove who holds a Machine's address, so the requester makes sure every Machine the scope selects is the Organization's own. |

### 13.5 Kill and re-arm

- A sovereign-admin of tier admin or owner kills a scope with `POST /api/v1/sovereigns/{id}/test-scopes/{namespace}/{name}/kill`. The route records the request in the audit stream, then writes its time to `status.killedAt` of the scope. The controller deletes the Jobs and egress policies of every unfinished run of the scope, and the runs end `Killed`. A run made while the scope is killed ends `Killed` without a Job.
- The kill holds until a Git commit sets `spec.rearmAfter` to a time later than the kill and that time has passed. `status.killedAt` is the only field the route writes, through the status subresource, and Flux never writes it, so no reconcile takes a kill back. A recorded time later than the request is kept.
- One test run is cancelled by setting `spec.cancelRequested` of the MachineRun. The kill route is the only route that stops test runs: the cancellation route of the run routes serves patch runs only.

### 13.6 Proof and known limits

Gate check INF-G07 (`tests/acceptance/sovereign/internal/suite/check_inf_g07.go`, state `expected-fail` in `docs/ledger/gates.yaml`) runs on a Machine of `catalyst-infra` with the label `acceptance.openova.io/inf-g07=true` and is skipped without one. Under the egress policy of a running test Job, a pod reaches the machine on port 443 and times out on port 22, on another Machine and on the Kubernetes API. A kill through the console ends the run `Killed` with its Job and egress policy gone within 2 minutes. A run made while the scope is killed starts no Job, and after the re-arm a new run waits for its approval.

Known limits, not yet built:

- There is no route to request a test run, no agent tool and no console screen for test runs and approvals (INF-520). Until then a test run is a MachineRun of kind `test` with `spec.policyRef` of kind `TestScope` and `spec.requestedBy`, made directly, and it is approved or cancelled by writing `spec.approvals` or `spec.cancelRequested` directly.
- There is no approval route and no cancellation route for a test run (INF-520): the approvals and cancellation routes of the run routes answer `run-not-found` for every MachineRun that is not a patch run.
- Profile `web-passive` takes no request-rate cap. Only its one-minute spider and passive rules bound it.
- There is no bandwidth cap: the platform's Cilium values do not turn on the bandwidth manager. The request rate of `network-passive` is the only cap.

---

## §14 — Trust-root migration of an existing cluster

A cluster provisioned before the trust-root changes (the mothership, or any kept Sovereign) is moved in place, one region per run, by `tools/guards/cmd/sec-migrate-existing-sovereign`. A fresh install needs none of this.

**What one run does**, each step recorded in the work directory so that a run stopped by a failure goes on from there:

1. backup: an OpenBao raft snapshot and a k3s etcd snapshot, copied to the work directory and read back;
2. the policy `openbao-config-admin`, which the new chart writes only into an empty store;
3. etcd encryption of Secrets (secretbox) and one key rotation;
4. new server and agent join values;
5. the static seal key on the control-plane nodes, OpenBao 2.7 with a seal migration, a new recovery key encrypted to the sovereign-admin's OpenPGP key and proved by OpenBao's verification, the old root token revoked (and the revocation proved) before its Secret goes, and the Secrets of the old trust root deleted;
6. the new values written into the tofu state (`tofu import` with a placeholder id, then `tofu state pull`, the value set in the pulled state, `tofu state push -` from stdin: no value is an argument; `bcrypt_hash` is set to null), then the local copies shredded;
7. the check of `check-live-trust-root`, and every ExternalSecret synced.

**Before the first run**: k3s v1.33.10 or later on every node (SOV-721); the tofu working directory initialised with the new module; a work directory of mode 0700 on the sovereign-admin's machine; the rendered seal-config ConfigMap of the OpenBao chart as `-policy-file`; the sovereign-admin's OpenPGP public key, binary in base64, as `-recovery-pgp-key`.

**The one secret in a process argument**: every value reaches the tools on stdin or in a file, except one. k3s offers no other way to set the new server join value than `k3s token rotate --new-token <value>` on the first server (step 4). A shell there reads the value from stdin and starts that command as root, so for the seconds the rotation runs every local user of the first server can read the new server join value in its process list (`/proc/<pid>/cmdline`), and root alone where `/proc` is mounted with `hidepid=2`. Run step 4 when no one but the sovereign-admin has a login on that server.

**Run**, from `tools/guards`, with `-dry-run` first (it reads and writes nothing):

```sh
go run ./cmd/sec-migrate-existing-sovereign -kubeconfig <file> -context <region context> -region <region> \
  -workdir <dir> -node-exec "ssh -l root" -node-exec-quote -tofu-dir <dir> \
  -policy-file <file> -recovery-pgp-key <file> -dry-run
```

Then the same command without `-dry-run`. Exit status 0 is done, 1 a failure (run again after the cause is repaired; finished steps are skipped), 2 a refused command line, 3 a pause that names what the sovereign-admin does next: deliver the new OpenBao chart; or decrypt the new recovery key (`jq -r '.keys_base64[0]' <region>-recovery-keys.json | base64 -d | gpg -d > <region>-recovery-key`, mode 0600) and run again, which presents it to OpenBao's verification. Run each region in turn; while one region waits for its recovery key, the other regions may be migrated. A second run of a finished region changes nothing. A run lost at any point of the recovery-key rotation is run again: OpenBao keeps the recovery key in force until the verification, so the run either verifies the key in custody, starts the rotation again, or proves that the key in custody is the one in force. SIGINT or SIGTERM releases the lock of the work directory and ends the run with exit status 130. No secret value is printed: every value the run reads or makes is redacted from its output and errors.

**Points of no return**, in step order (each one is final once its step is done):

1. step 3, the etcd encryption: the way back is the etcd snapshot of step 1;
2. step 4, the token rotation on the first server: the old server join value no longer joins a node;
3. step 5, the seal migration: the old unseal keys no longer unseal; the way back is the raft snapshot of step 1;
4. step 5, the recovery-key verification: the old recovery key stops at that moment, and `<region>-recovery-keys.json` holds the only copy of the new one;
5. step 5, the revocation of the old root token: final; a new root token is made from the recovery key through OpenBao's `sys/generate-root`;
6. step 5, the deletion of the Secrets of the old trust root, and step 6, the shred of the local copies: the values exist only in the snapshots of step 1 and in the tofu state.

**Check**, at any time, read only: `go run ./cmd/check-live-trust-root [-node-exec "ssh -l root" -node-exec-quote] <kubeconfig> [context ...]` checks the current context, or each context named, and exits 1 while one is not migrated.

**Rollback**: before step 5, restore nothing (the old trust root still holds). After it, restore the OpenBao raft snapshot and the etcd snapshot of step 1 from the work directory; keep the work directory until both regions pass the check. The etcd snapshot (in the work directory and in the snapshot folder of the first server) holds the old unseal key in plain text, and `<region>-old-server-token` is the value an etcd restore needs: delete both once the cluster is accepted. `<region>-recovery-keys.json` stays in the work directory: it is the only copy of the new recovery key.

---

## §15 — Virtual-machine migration

### What it does and what is not proven

Target, not built. The optional Blueprint `bp-vm-migration` ([ADR-0032](adr/0032-vm-migration-is-a-platform-product.md), code in [`products/vm-migration/`](../products/vm-migration/)) is to move existing virtual machines from a vSphere source to cloud servers of the Sovereign. This section describes the path that the code follows, for the sovereign-admin who runs it. It is not a report of a move that took place.

No migration is proven until the gate checks MIG-G04, MIG-G05 and MIG-G06 are required.

**Read the last part first.** No machine can be copied from vSphere with the worker as it is built today, so a real migration stops at the first copy.

**The six Kinds**, all of the API group `migration.openova.io/v1alpha1`, all in the namespace `vm-migration-system`:

| Kind | What it says | Where the sovereign-admin sets it |
|---|---|---|
| `SourceProvider` | where the machines are now and how to log in | **Migration → Sources** |
| `NetworkMap` | which source network becomes which subnet | API only, no page |
| `StorageMap` | which datastore becomes which storage class | API only, no page |
| `MigrationPlan` | which machines move, to where, cold or warm | **Migration → Plans** |
| `MigrationWave` | a time window and an order for several migrations | API only, no page |
| `Migration` | one run of a plan for some or all of its machines | started by the API only; followed and steered on **Migration → Migrations** |

**How a change is made.** Each change on a page or through the API is a commit in the fleet repository at `clusters/<sovereign-fqdn>/intent/migration/<plural>/<name>.yaml`, and Flux applies it. The API answers `202`: the change is committed, not yet in force. Nobody changes these objects in the cluster by hand. The pages and the API are open to the sovereign-admin only. While the Blueprint is not installed the API answers `404` with `migration-not-installed`. The Blueprint `bp-vm-migration-kinds` of the platform ([`platform/vm-migration-kinds/`](../platform/vm-migration-kinds/)) is installed first: it brings the six Kinds, the controller's rights outside its namespace and the landing rules; the release of `bp-vm-migration` waits for it. The Blueprint `bp-vm-migration` does not put an entry in the left menu by default; the pages are at `/migration/sources`, `/migration/plans` and `/migration/migrations` of the Sovereign console.

### What must be there before

1. **The landing switch.** The chart value `landing.enabled` is `false` by default, and then each plan carries the critical concern `RouteNotOffered`. It is switched on in the provider values of the Sovereign (`provider-values-vm-migration`), which both releases read, not in the chart. A rehearsal also needs `landing.rehearsalSubnetId`.
2. **The disk library of the vendor.** Its licence does not allow it in a public image. The sovereign-admin puts it as a private image in the registry of the Sovereign and names it by digest in `spec.diskLibrary.image`.
3. **The source.** On **Sources**, **New source** creates a `SourceProvider` of type `vsphere`: address of the server (`url`), SHA-1 thumbprint of its certificate (`thumbprint`), the disk library image, and the address ranges of the server **and of each hypervisor host** (`networkCIDRs`; the workers reach nothing else at the source). `limits.connectionsPerHost` (default 2) and `limits.machinesInFlight` (default 4) protect the source from too much load.
4. **The login.** After **Save** the dialog **Login of** the source asks for epoch, user name and password. They go to the secrets area (OpenBao), never into the fleet repository. To replace the login, store it under a higher epoch; an epoch that exists is refused. The source is usable when `Ready` is true; if not, the reason names the cause, for example `LoginFailed`, `ThumbprintMismatch`, `LibraryImageMissing` or `Unreachable`.
5. **The target Environment.** The Organization, its subnet in the writer region and the storage classes exist before the plan. The plan names the Organization (`spec.target.organization`), region and zone; it has no field for the Environment.
6. **The maps.** `PUT /api/v1/migration/network-maps/<name>` gives each source network a destination of type `subnet` with `subnetId` and `cidr`. `PUT /api/v1/migration/storage-maps/<name>` gives each datastore a `storageClass`. Check the `cidr` against the cloud yourself: the controller does not ask the cloud, and a wrong value shows only at the landing, as `PortFailed`.

**A subnet that moves whole, in one window, needs no network extension.** Each machine keeps its address, and the way to the subnet changes once, when the last machine has landed. Plan for this. The extension between two sites is needed only while a subnet is split over both; ADR-0032 names it as an optional capability and it has no code.

### Plan and pre-checks

1. On **Plans**, choose **New plan**: source, the two maps, type, target region, zone and Organization, and the machines found with **Search**. Each machine gets a `flavor`. Machines that must move together get the same `group`.
2. Set `shutdownGraceSeconds` (default 300) to the time the slowest guest needs to shut down.
3. Set the `probes` of each machine to the ports that prove its Application answers. Without them the check uses only 22 for Linux and 3389 for Windows.
4. Add hooks where an Application must be stopped or started in order: `PreCutover` hooks run before the source is touched, `PostCutover` hooks after the landed machine answered. The image of a hook is named by digest.
5. Open the plan and read the concerns of each machine. A plan is `Ready` only without a critical concern.

| Weight | Concerns | What to do |
|---|---|---|
| Critical | `NotFound`, `NameMismatch`, `RegionNotSupported`, `RouteNotOffered`, `HookImageNotLocal`, `UnmappedNetwork`, `UnmappedDatastore`, `AddressUnknown`, `AddressOutsideSubnet` | correct the plan, a map or the installation |
| Critical | `HardwareVersionTooOld`, `FirmwareUnsupported`, `GuestUnsupported`, `PhysicalRawDevice`, `SharedDisk`, `IndependentDisk`, `TooManyDisks`, `MultipleNics` | change the machine at the source, or leave it out of the plan |
| Warning | `SnapshotsPresent`, `ToolsNotRunning`, `EncryptedDiskSuspected`, `MultipleAddresses` | read each one and decide before the start |
| Information | `ChangeTrackingOff`, `HardwareAddressChanges`, `ClusterMemberSuspected`, `DatabaseSuspected` | tell the owner of the Application |

### A wave, cold or warm

**Cold or warm.** `spec.type` of the plan decides. `cold`: the disks are copied once, from the machine that is switched off, so the downtime includes the whole copy. `warm`: the disks are copied while the machine runs, then only the changes, every `warm.precopyIntervalMinutes` (default 60); the downtime includes only the last changes, the conversion and the start.

1. **Rehearse.** Start a `Migration` with `"rehearsal": true`. The machine lands in the rehearsal subnet, the source is left running, and the landed copy is removed again by itself. A rehearsal takes no cutover time and is never accepted.
2. **Make the wave**, if several migrations share a window: `PUT /api/v1/migration/waves/<name>` with `window.notBefore`, `window.notAfter`, `maxInFlight` (machines in cutover at one time, default 5) and `order` (names of migrations; one that is not named goes last). A group larger than `maxInFlight` goes alone.
3. **Start the migration**: `POST /api/v1/migration/plans/<plan>/migrations` with `name`, and if wanted `vms` (some machines of the plan), `cutover` and `wave`. A plan that is not ready is refused with `plan-not-ready`. The plan and the machines of a migration cannot be changed after the start.
4. **Follow it** on **Migrations**. A warm machine goes from `Pending` to `InitialCopy` and `Syncing`; a cold one goes straight to `AwaitingCutover` and is copied in its cutover. The page shows the copy cycles, the newest one and the bytes copied. A machine that stays `Pending` with `MachineBusy` waits for another migration that holds it. The condition `SyncLagging` says that the newest good copy is older than `warm.lagAlarmFactor` intervals: do not cut over before it clears.

**Cancel machines** takes a machine out before its cutover: its copies on the target are removed and the source keeps running. Look for the event that names a snapshot left behind, and remove that snapshot in vSphere.

### The cutover and its check

1. **Set the time** with **Schedule cutover** (UTC). A time in the past starts the cutover as soon as the change is applied. In a wave both must be true: the time of the migration is reached and the window is open. After `notAfter` no new cutover begins and the wave shows `WindowMissed`; a new window lets it begin again.
2. **What then happens**, for the machines of one group together: the `PreCutover` hooks (`onFailure: Abort` stops the group before the source is touched), `Fencing` (the source is shut down and its network cards are disconnected), `FinalSync` (the last changes are read from the machine that is off), `Converting`, `Landing` (the server is made with the address of the source) and `Validating` (the landed address must answer on a probe port). One machine that is still copying, or has failed, holds its whole group.
3. **Check it yourself** when the phase is `Landed`. The page shows the downtime, from the moment the source was switched off to the first answer of the probe. An answer on a port is not proof that the Application works: sign in to it, read and write a record, and look at its connections to other machines. Read the result of the `PostCutover` hooks too; a hook that failed is recorded and does not undo the landing.
4. **For a whole subnet**, change the way to it only when `status.readyForGatewayMove` of the wave is true. No code makes that change, and none refuses it when it comes too early.

From `Landed` until the migration is ended, the console refuses machine actions on the landed server.

### The way back

**By itself.** If a machine fails during its cutover, the machines of its group that are in cutover or `Landed` go back too. **By request.** **Roll back** on the page of the migration, with a reason, is open while the condition `RollbackOpen` is true and ends with **Accept**. Data written on the target since the cutover is lost.

The order is fixed: the target is stopped (`StoppingTarget`), the source gets its network cards back and is started (`UnfencingSource`), it must answer (`Probing`), and only then the target is destroyed (`DestroyDecided`, `Destroying`, `RolledBack`). If the source does not answer, the controller fences it again and starts the target again (`Undoing-RefencingSource`, `Undoing-StartingTarget`), and the rollback ends as `RollbackFailed` with the target in service.

**The states in which a person must act:**

- **`NeedsAPerson`**: the source could not be started or did not answer, and it could not be fenced again either. The controller does not know whether the source is on, so it leaves the target stopped: two machines with one address must never run. It tries to fence the source again every 10 minutes, but do not wait for that.
  1. On the vSphere host itself, look at the power state of the source, at its network cards (a fenced machine has all of them disconnected) and at whether it answers on its address.
  2. Bring it to one clear state: off, or on and answering.
  3. Commit the answer in the file of the `Migration` in the fleet repository, under `spec.resolve.<machine>`: `choice` is `source-is-off` or `source-is-on`, and `ask` is the value of `status.vms[].rollback.ask.id` of that machine. No page and no API route does this.
  4. The controller checks the answer. `source-is-off` is taken only when the source does not answer and vSphere reads it as off; then the target runs again and the rollback ends as `RollbackFailed`. `source-is-on` is taken only when the source answers; then the target is destroyed and the rollback ends as `RolledBack`.
  5. A refused answer stands in `status.vms[].rollback.refused`, with the event `ResolveRefused`. Remove the entry, wait until `refused` is empty, correct the state and answer again.
- **`RollbackFailed`**: the target runs again, and the migration has ended as `Failed`. The source is fenced only when the controller fenced it again. After the answer `source-is-off` it is only switched off, and its network cards may be connected: disconnect them in vSphere before you start it to find out why it did not come back.
- **`Failed`**: read the `error` of the machine. `PortFailed`, `DuplicateAddress` and `AddressNotPreserved` point to the subnet or the network map, `LandingFailed` to the making of the server.

### The end and the clean-up of the source

1. Leave the migration at `Landed` until the owner of the Application agrees and a backup of the landed server exists. Until then the way back is open.
2. Choose **Accept**. It counts only when each machine that was not canceled is `Landed`; the migration then goes to `Accepted`. The server and its disks stay, and the way back is closed.
3. **The source is not deleted.** Accept does nothing to it: it stays in vSphere, switched off, with its network cards disconnected. Keep it as long as the Organization wants, make sure that nobody connects and starts it, then remove it in vSphere by hand.
4. End the account that the migration used in vSphere. The plan, its maps and the `SourceProvider` stay: an object that another one names is refused with `in-use`, and a `Migration` that has run keeps naming its plan.

### What has no code or no measured run

**No code:**

- **The copy from vSphere.** The worker `vmcopy` is built without the reader for vSphere disks. Each copy ends with `LibraryLoadFailed`; for a machine that is running this comes after the snapshot was taken.
- **A source of type `image`.** Its machines are not described, so neither its maps nor its plan become `Ready`.
- **Pages.** None creates a `NetworkMap`, a `StorageMap` or a `MigrationWave`, none starts a `Migration`, and none shows or answers `NeedsAPerson`. The answer has no API route either.
- **The network extension.** A map destination of type `extension` stays at `ExtensionNotReady`.
- **The landing on a cloud.** Only the provider values of the local pack switch it on; no cloud pack ships such values.
- **Other target routes.** `cloud-server` is the only one; a landing on KubeVirt (MIG-G11) is not built.
- **After the end.** The landed server is not taken over into the machines that the Sovereign manages (MIG-G08), nothing removes the source, and no route deletes a `Migration`, so its plan, maps and source object cannot be deleted through the API.

**No measured run**, from [`docs/ledger/gates.yaml`](ledger/gates.yaml): MIG-G01, MIG-G02, MIG-G09 and MIG-G10 have a test and are `expected-fail`; MIG-G03 to MIG-G08 and MIG-G11 are `not-built`. No copy speed, no downtime and no rollback time has been measured, so promise none to an Organization.

---

## §16 — The web application firewall in front of the public Gateways

### What it covers

Off by default ([ADR-0050](adr/0050-a-new-installation-has-a-firewall-in-front-of-its-gateway.md)). Not proven on an installation yet. The statements below come from the code and from runs of the proxy by itself; the first installation that switches it on proves them. This section describes the firewall of the shared Gateway; [the last but one part](#the-console-gateways-own-firewall) says what is different for the console Gateway's.

| Hosts | Switched on |
|---|---|
| `auth.<fqdn>`, the sign-in host | an attack is refused with 403 |
| every other host of the shared Gateway, for example Grafana | an attack is passed on and written to the log. **A request body of 128 KiB or more is refused with 413**, although the host is only watched, unless the host has `requestBody: pass` |
| the registry, Git, OpenBao, Grafana, `models.<fqdn>` and `mcp.<fqdn>` | the same for an attack in the address or a header; a body of any size passes and is not read (`requestBody: pass`) |
| a request whose `Host` is not a well-formed name: letters, digits, dots, hyphens and underscores, then at most one port of digits | refused by the proxy itself on every host and both ports, mostly with 403 (`RBAC: access denied`), whatever state the filter is in. This includes an IPv6 address, for which no route exists |
| on HTTPS, a request whose host is another name than the one in the TLS handshake | refused with 421, on both firewalls. A browser asks again on a new connection and the user sees nothing. A client that keeps one connection for two hosts, or a balancer that sends a TLS name of its own, has to send the name of the host it asks for |
| `console.<fqdn>`, `api.<fqdn>`, `marketplace.<fqdn>` and every host of an Organization | **not covered by this firewall**: they use the console Gateway, which has a firewall of its own with its own switch ([below](#the-console-gateways-own-firewall)). An installation without that second Gateway has them on the shared one: there they are watched like every other host, and the 413 above reaches their uploads |

What the firewall does not judge, on purpose. **Each exception names the one host it was made for and holds nowhere else:**

| Host | What passes | Which limits do not hold |
|---|---|---|
| `auth.<fqdn>` | the secrets listed below | no rule judges these fields; the 128 KiB limit holds |
| `auth.<fqdn>` | `POST /admin/realms`, the import of a whole realm | no rule judges the body, and the 128 KiB limit does not hold for it |
| `auth.<fqdn>` | the addresses of its clients, a local one and a built-in client's own variable included, in the fields listed below | rules 931100, 932130, 933135 and 934110 for these fields, each for those it is named for; rules 10060 to 10065 refuse an attack there |
| `marketplace.<fqdn>` | the tagline and the description of an app or an industry that the back office saves (`POST` and `PUT` on `/api/catalog/admin/apps` and `/api/catalog/admin/industries`, and on one entry below them) | rules 932235, 932370 and 942350 for these two fields. They refuse an ordinary sentence such as "Host your mail; find any message" |
| `marketplace.<fqdn>` | the name, the slug and the first 10 dependencies of an app saved there | rule 932260 for these fields. It refuses the name of a program, and the shipped WordPress depends on the app `mysql` |
| a host with `requestBody: pass`, by its own entry in `hostOverrides` | every body, gRPC included, and the addresses of `git` | no rule judges a body and it has no limit; rules 911100 and 920420 (methods, content types) do not hold, nor 930130 for the addresses of `git` |
| the hosts of the Organizations (`spec.organizationHosts`) | as in the line above | the same |
| the host of an entry in `exclusions` | what the entry names: a path and its rules, until its end date | the rules it names, on that path |

Every other rule, field, path and method of these hosts is judged. An application's own sign-in server on another host has none of these exceptions. Two rules are for every host: `PUT`, `PATCH` and `DELETE` are ordinary methods, and a gRPC body is not read (a host in `block` refuses gRPC, unless an entry of its own lets it pass).

An Organization cannot write an exception. They stand in the Composition, for the functions of the platform itself, and in the object's `exclusions`, which a sovereign-admin commits; an entry without exactly one whole host name is refused.

- These secrets, on `auth.<fqdn>` alone but for the last line, so that none is refused and none is written to the log:
  - on the paths under `/realms/`, in a form sent with `POST`, the fields `password`, `password-new`, `password-confirm`, `otp`, `totp`, `totpSecret`, `recoveryCodeInput`, `generatedRecoveryAuthnCodes`, `client_secret`, `client_assertion`, `token`, `refresh_token` and `subject_token`;
  - on `POST /admin/realms`, the import of a whole realm: the body;
  - on the paths under `/admin/realms/`, in JSON sent with `POST` or `PUT`: a user's password, the secret of an application, of an identity provider and of the mail server, and a directory's credential;
  - on every host with `requestBody: pass`: every body.

  The list is exact: a secret under another name, on another path or on another host is judged, for example in a partial import (`/admin/realms/<realm>/partialImport`).

  An attack placed in one of them is not seen either. **Every other field is judged, a password of another application included.** Where such a value looks like an attack, the log holds the part that matched, and on a host in `block` the request is refused. So is a secret in an address, on every host. The list was measured with a stand-in behind the proxy, not with the real applications.
- The addresses of the sign-in server's clients, **on the sign-in host `auth.<fqdn>` alone**. On every other host these addresses are refused as before, whatever the field is called. A program on a person's own machine gets its answer at an address of that machine. Both forms pass: by name or IPv4, `http://localhost:8000` and `http://127.0.0.1:8000`, and IPv6, `http://[::1]:8000`. `kubectl` and `bao login` sign in that way (`http://localhost:8000`, `http://localhost:8250/oidc/callback`). They pass in these fields:
  - on the paths under `/realms/`: `redirect_uri` and `post_logout_redirect_uri` (the return after a sign-out), in the address and in a form;
  - when a client is created or saved (`/admin/realms/<realm>/clients`), by a person in the admin console or by the platform: `rootUrl`, `baseUrl`, the first 20 entries of `redirectUris` and of `webOrigins`, the list of addresses after a sign-out, and the front-channel logout address.

  A built-in client is saved with the variable it holds: `rootUrl` may be `${authBaseUrl}` or `${authAdminUrl}`, the name `${client_...}`. An attack in one of these fields is still refused, by the rule set or by rules 10060 to 10063, and so is another variable.

  The sign-in server itself calls a client's `adminUrl`, its back-channel logout address and its keys address (`jwks.url`). Each may be an address of digits, for example `https://10.20.0.5/logout`. **Refused with 403** (rules 934110, 932130, 10064 and 10065) is one on the server's own machine, on its network link (`169.254.…`) or in the IPv6 form, and a relative one when `rootUrl` is such an address: give the application's host name.

  Also refused with 403 on the sign-in host: a local address behind the 20th entry of a list (put it among the first 20), an IPv6 address other than `[::1]` (use a host name), an identity provider at an address of digits or a local one (use its host name), and a client that registers itself with a local address (save it in the admin console).
- gRPC on a host that is only watched: its body passes, and the log has a line of rule 10033.

**Before a host goes from `detect` to `block`**, read the matches in the log of `cilium-envoy` on every edge node. The exceptions of the other hosts need no look: none of them holds for this one. A function that needs one gets an entry in `exclusions` with this host, as narrow as its path and its rule numbers. A host with `requestBody: pass` shows no match for its bodies: before that is taken away, know that a body of 128 KiB or more is refused from then on. A line names the path (`uri`), not the host that was asked: its field `hostname` is the server's own address.

**An application that takes uploads on the shared Gateway** needs an entry in `hostOverrides` with `requestBody: pass`; the object takes at most eight entries, and seven are in use at the start. `requestBodyLimitKb` raises the limit for all hosts together.

### Switching it on

1. Read that each edge node holds the filter file: `kubectl -n kube-system get ds coraza-filter`. Desired and ready must be equal.
2. For each region, commit two keys to `platform/root/sovereign-variables.yaml` in the region's fleet folder: `SOVEREIGN_GATEWAY_HTTPS_PORT: "8444"` and `SOVEREIGN_GATEWAY_HTTP_PORT: "8081"`. Both together: the chart refuses one without the other. It also refuses the console Gateway's ports and every port from 30000 on. One region after the other.
3. Follow it: `kubectl -n flux-system get kustomization | grep sovereign-firewall`. The order is `sovereign-firewall-gate` (edge nodes labelled), `sovereign-firewall` (the object), `sovereign-firewall-intent` (what the console has changed, if anything), `sovereign-firewall-front` (the front listens on both public ports of **every** edge node) and `sovereign-firewall-ports` (the Gateway may leave them).
4. `kubectl -n kube-system get webapplicationfirewall cilium-gateway` shows `Ready`.
5. Run the gate check NET-G15. It sends attacks and ordinary requests to the public hosts of the shared Gateway of every region, by their names. A name leads to any edge node behind it, so two steps ask every edge node by itself, through a port-forward to the proxy there. WAF-6 sends an attack and names the node with its state: every one must be `Running` ([below](#each-edge-node-by-itself)). WAF-7 asks for every public host and names the node and the host that fails. A node that is red there and has no label `catalyst.openova.io/coraza-filter` (`kubectl get nodes -L catalyst.openova.io/coraza-filter`) does not hold the filter file yet.

**The hosts of the shared Gateway go on answering during the switch.** The Gateway keeps 443 and 80 until the front was seen beside it on every edge node, and leaves them only then. So an edge node without a front holds the switch back for the whole region: `sovereign-firewall-front` is not Ready, the Gateway stays, and the firewall judges nothing yet. `kubectl -n kube-system get pods -l k8s-app=sovereign-firewall-front -o wide` names the node: its Pod is not ready. Find the reason in the log of `cilium-envoy` there (the table below). Built and tested in a model of the kit; no installation has measured it yet. Measure it with a client that asks the hosts several times a second through both changes.

### Switching it off

Set both keys back to `"443"` and `"80"` (or remove them) in the same file. The Gateway takes the public ports back at once, beside the front. The kit waits until it carries them again and only then removes the firewall, so the ports always have an owner. This also holds when the console has changed the firewall: its file `kube-system.cilium-gateway` in the fleet intent folder stays in Git, is not applied, and holds again when the firewall is switched on again.

The console refuses to delete this firewall (409) while the Gateway is on its inner ports. That is not the way to switch it off; the two keys are. A file deleted from Git by hand while the firewall is on leaves the region's shared hosts dark until the kit has created the firewall again, about a minute.

### What fail-open covers, and what it does not

`failureMode` is `closed` at the start and can be set to `open` per firewall.

| What happens | `closed` | `open` | What a sovereign-admin sees |
|---|---|---|---|
| The filter crashes at a request | 503 for every request on that worker of the proxy | one 503, then requests pass unjudged | the log of `cilium-envoy` on that node names a Wasm `RuntimeError`; the next hourly proof shows the node as `NotRunning` |
| The filter file is missing | the listener is refused | **the same** | the port does not answer on that node, the proof shows it as `NoAnswer`. `cilium-envoy` there logs `Invalid path` |
| The filter file is damaged | the listener is refused | **the same** | as above, with `Failed to parse corrupted Wasm module` |
| The filter does not start in one worker of the proxy | requests on that worker are refused, or pass unjudged | the same | the hourly proof and NET-G15 show the node as `NotRunning`, with `Passed` or `Refused` for its traffic; `cilium-envoy` there logs `proxy_on_configure failed`. Find the cause, then start the `cilium-envoy` Pod of that node again: a worker does not try twice |
| A rule the filter cannot read | the listener is refused | **the same** | as above; the log names the rule |
| The file goes away under a running listener | the listener goes on | the same | nothing, until the proxy restarts or the listener changes |

So `open` is no answer to a dark port 443. That answer is to switch off, above. The table holds for each of the two firewalls by itself: a dark port 443 of the shared Gateway leaves the console, the storefront and the hosts of Organizations up, and a dark port 8443 of the console Gateway leaves the shared hosts up. A damaged or missing file reaches both.

### The console Gateway's own firewall

The console Gateway carries the first pages a customer sees: the storefront, the sign-up, the console, and every host of an Organization. Its firewall is a second object, `cilium-gate-bee0b646` in `kube-system`, off by default, with two keys of its own (ADR-0050, point 12). Either firewall can be on without the other. The packs `aws`, `huawei` and `local` have it; on Hetzner there is none.

| Hosts | Switched on |
|---|---|
| `marketplace.<fqdn>`, the storefront with the sign-up and the voucher page | an attack is refused with 403, a body of 128 KiB or more with 413. What a sovereign-admin saves in the back office is judged as well, but for the texts and names of an app and the texts of an industry, which four rules leave alone (above) |
| `console.<fqdn>` and `api.<fqdn>` | an attack in the address or a header is passed on and written to the log; a body of any size passes and is not read |
| the hosts of the Organizations | the same as the console. The organization controller writes their names into the object (`spec.organizationHosts`) when an Organization comes or goes. Never write that field by hand: the next pass overwrites it |
| an Organization's host whose TLS ends at its own server | passed on unread. The firewall cannot see into it |

**Switching it on.** As above, with these differences:

1. The two keys are `CONSOLE_GATEWAY_HTTPS_PORT: "8445"` and `CONSOLE_GATEWAY_HTTP_PORT: "8082"`, both together, one region after the other. The chart refuses the shared Gateway's ports and every port from 30000 on.
2. The Kustomizations are `sovereign-firewall-gate` (one for both firewalls), `sovereign-console-firewall`, `sovereign-console-firewall-intent`, `sovereign-console-firewall-front` and `sovereign-console-firewall-ports`.
3. `kubectl -n kube-system get webapplicationfirewall cilium-gate-bee0b646` shows `Ready`. Compare the names in its `spec.organizationHosts` with the listeners `console-https-*` of the Gateway: each Organization must be there.
4. The Gateway moves in two steps. First its own listeners (`console-https`, `console-http`), as above. Then the organization controller moves the listeners of all Organizations together, in one write, about half a minute after the front was given their names and certificates. It looks at the console Gateway of every region about once a minute, so another region follows by itself, about a minute later. **The firewall judges the console Gateway's hosts only from that second step on**: Cilium answers for all listeners of a Gateway on all their ports, so one listener left on a public port leaves the way past the front open. Read `kubectl -n kube-system get gateway cilium-gateway-console -o jsonpath='{.spec.listeners[*].port}'`: only 8445 and 8082 may be there. If others stay, read the controller's log for `move the Organizations' listeners` and `name the Organizations on the firewall`: the line names the region that it cannot reach.

The console, the storefront and the hosts of the Organizations go on answering during the switch, for the same reason and with the same limits as above.

**Switching it off.** Set both keys back to `"8443"` and `"8080"`, or remove them. The Gateway takes the ports first, the firewall leaves after it. The file `kube-system.cilium-gateway-console` in the fleet intent folder stays, as above.

What to know when it is on:

- **Before `console.<fqdn>` goes to `block`:** the shell into a Pod, which the console offers to the sovereign-admin, opens with `/bin/sh` in its address. Two rules (932160, 932250) refuse that with 403. In `detect`, as shipped, it works. Give the object this exclusion first; its end date is at most 180 days away and has to be renewed:

  ```yaml
  exclusions:
    - id: pod-shell
      ruleIds: [932160, 932250]
      host: console.<fqdn>
      pathPrefix: /api/v1/sovereigns/
      reason: the console's shell into a Pod names the shell in its address
      approvedBy: "<sovereign-admin>"
      expires: "<YYYY-MM-DD>"
  ```

- **A new Organization ends the open connections of the others.** The proxy takes the changed list of names as a new listener for the Organizations' hosts and lets the old connections run out. A page with a live feed connects again by itself; a long upload or download can break. The console and the storefront are not touched, but for the first Organization that comes and the last that goes: then their connections end once too.
- **A firewall object that was deleted and made again** has no Organization in it until the controller's next look, about a minute later. Their hosts do not answer in that time.
- **A page that holds a connection open** (a live feed, a WebSocket) keeps it through the firewall in both modes; without any byte for an hour it is closed.

### Each edge node by itself

Every worker of the proxy on every edge node starts its own copy of the filter, once. So the filter can be missing on one node, or in one worker, while the public name still answers well. The hourly proof therefore measures each edge node of the first region, and NET-G15 (step WAF-6) each edge node of every region: it sends one attack on so many new connections that every worker gets one in all but one of a thousand runs, and each must be refused with 403.

The console (Cloud, Network, Firewalls) and `kubectl -n kube-system get webapplicationfirewall <name> -o jsonpath='{.status.nodes}'` name each node:

| `state` | `traffic` | What it means |
|---|---|---|
| `Running` | `Judged` | every connection was refused by the filter |
| `NotRunning` | `Passed` | a worker let the attack through: requests that enter there are not judged |
| `NotRunning` | `Refused` | a worker answers 5xx: users who enter there get an error |
| `NoAnswer` | `Refused` | the port does not answer on the node: it starts, or has no filter file, or its proxy refused the listener. `detail` says what the node itself shows |

- One node that is not `Running` makes the object not ready: reason `ProofFailed` for `NotRunning`, `Unreachable` for `NoAnswer`. The Job of the proof writes one line of JSON for each node, with level `ERROR` for such a one.
- **It is the state of that run.** `lastProofAt` says when. The proof reads no log: a line of an earlier start changes nothing, and a changed or lost log hides nothing. NET-G15 reads the log only of a node it found without its filter, to name the cause.
- **A node that scaling adds, and one that started again,** is measured at the next run, at most an hour later. A removed node leaves the list then.
- The attack needs a public host in mode `block`. A firewall with none has no `status.nodes` and is not ready.
- The number of workers is read from the node's processors, because `cilium-envoy` is given no number of its own. If one is ever set, a larger one than the processors would be measured too thinly.
- To measure at once: `kubectl -n catalyst-system create job --from=cronjob/conformance-waf-proof waf-proof-now`.

### Edge nodes

- **A new edge node** takes the listener only after `coraza-filter-node` has seen the file there and set the label `catalyst.openova.io/coraza-filter=placed`. Until then its port 443 does not answer and its load balancer must not send traffic to it. `kubectl get nodes -L catalyst.openova.io/coraza-filter` shows which nodes have it.
- **A node installed again under its old name** keeps the label of the old one, although its disk is empty. Delete the `Node` object before the new machine joins.
- **`catalystOverlay.corazaFilter.enabled: false` while the firewall is switched on** leaves the gate waiting and port 443 dark. Switch the firewall off first.
- **A new version of the filter** is its own ordered change: first the new file on every edge node, then the listener that names it.

---

## §17 — An image for a bare-metal server

For the owner of a cloud account who wants to order a bare-metal server and finds that the cloud has no image that knows the server's storage card. The recipe is [`infra/machine-images`](../infra/machine-images/README.md); its README says what is in the image and why. Nobody publishes an image: you make it, check it and give it to your cloud.

1. **Take the packages of today, if the lock is old.** `infra/machine-images/lock.sh > new.lock`, compare it with `packages.lock` and put it in its place by a pull request. Its check round makes the image and starts it.
2. **Make the image:** `infra/machine-images/build.sh out`. The build ends red when a package has another sum than the lock or no signature of the distribution.
3. **Start it without a cloud:** `infra/machine-images/trial.sh out/image.qcow2`. Each line is `PASS` or `FAIL`; go on only after `TRIALS OK`. The sum in that line is the sum of the image you give away.
4. **Give it to the cloud** as a bare-metal image: arm64, UEFI, `qcow2`. Where the service takes only `raw`, `qemu-img convert -O raw` makes it.
5. **Order the server with a key pair.** Without one nobody can enter: the image has no password, and start-up data cannot switch a login by password on.
6. **Enter:** `ssh openeuler@<address>`, then `sudo -i`. Compare the fingerprint of the host key with the one that cloud-init writes to the server's console.

**The server does not answer.** Read its console first.

| On the console | What it means | What to do |
|---|---|---|
| `THIS MACHINE DID NOT START`, `The root disk ... was NOT FOUND` | the start-up image runs and sees no root disk; the report lists the disks and each storage card with its driver | a card with `NO DRIVER`: the image needs its driver (`steps/storage-driver`). A driver and no disk: the card has no volume, make one in the cloud's RAID settings. A Chelsio card has no driver on purpose: its drivers write the card's firmware by themselves (`steps/no-firmware-writes`) |
| a login prompt, and no answer from outside | the server started | the journal of `machine-start-network` says which cards were set and which entry of the cloud's description was left out; the reason can also be the security group |
| the firmware's own message, no line of Linux | the firmware found no disk to start from; nothing of the image has run | the RAID volume, the order of start in the firmware, or an image that was not written as UEFI |

**Not shown yet:** no bare-metal server has started from this image. The trials run on emulated servers, with other cards than a real one has.

---

## §18 — One server that exists already

A machine its owner has already, for example one strong server, can carry a
whole Sovereign: control plane, worker and every part of the kit. No cloud is
asked for anything. The provider pack `given-server` does it: its module plans the
first-boot document and makes no resource (`infra/providers/given-server`), its
adapter reaches the machine over SSH, and the first-boot program does every
change on it (`core/cmd/sovereign-ops/internal/firstboot/machine.go`, contract
`core/cmd/sovereign-ops/internal/firstboot/given-machine.schema.json`).

**What works today:** the actions on the machine (18.3), and the whole run of the
engine, from the request to the end of the first boot, in tests against a
stand-in machine (`internal/providers/given-server/install_engine_test.go`). No
real server has been installed with it. On an arm64 server the installation ends at the first
look until the node content is built for arm64.

### 18.1 What one machine means

- **When the machine is lost, the installation is lost up to its last backup.**
  The same is true when a data disk without a mirror is lost. There is no second
  machine that takes over. With everything on the machine there is no such backup.
- **An object store outside the machine is asked of nobody.** Without one the
  archives of the databases, the snapshots of the secret store, the images and
  the state of the infrastructure lie in the kit's own store, each with a bucket
  and a key of its own, and the snapshots of the cluster's state lie in K3s's
  folder. All of it is on the machine's disks. That repairs a deleted table or a
  broken cluster state; it does not survive the machine. The backup release
  (`bp-velero`) does not run then: on the same disks its backup is none.
- **A second place, given at the installation,** is an S3 store on another machine:
  make a bucket there and a key that reaches only this bucket, and fill in the
  five fields (18.5). Everything named above then lies there, and the backup
  release runs. An address that is the machine itself is refused.
- **A second place for a running installation** exists for the snapshots of the
  cluster's state only. On the machine, as root, set in
  `/etc/rancher/k3s/config.yaml.d/etcd-s3.yaml` the lines `etcd-s3: true`,
  `etcd-s3-endpoint` (the host, without `https://`), `etcd-s3-region`,
  `etcd-s3-bucket`, `etcd-s3-access-key` and `etcd-s3-secret-key`, and take out a
  line `etcd-s3-insecure`. Leave `etcd-s3-folder` as it is and the file readable by
  root alone. Then `systemctl restart k3s`, and prove it with
  `k3s etcd-snapshot save` and `k3s etcd-snapshot ls`, which names the upload. The
  data of the Applications and of the databases is not in these snapshots: no step
  moves it out of a running installation yet. Who needs that gives the second
  place at the installation.
- Two named disks are not a mirror: the first holds the control plane's store
  and the images, the second the Pods' files and the volumes. Losing either one
  is a loss. For a mirror let the disk controller make one and name its disk.
- The volumes of the Applications are logical volumes in the LVM volume group
  `kube-data`. The storage driver of the pack makes, grows and removes them; it
  does not make the group, and `machine-prepare` does not make it yet either:
  the partition it mounts for the volumes stays empty. Make the group on a disk
  of its own before the first boot
  (`vgcreate kube-data /dev/disk/by-id/<the empty disk>`); without it every claim
  stays Pending. A disk joins it later with `vgextend`, while the volumes are in
  use.
- A restart of the machine is an outage of the whole installation.
- Some kernels have no WireGuard. The installation then uses IPsec, and with
  neither it runs alone without encryption: one machine sends nothing to another
  one. A second machine cannot join while there is none (18.6).
- The machine's own firewall must be off, because it removes the rules of the
  cluster's network. **The network in front of the machine is then the only
  guard:** admit 80 and 443, port 53 (TCP and UDP) only when the installation
  answers for its own DNS zone, and SSH from your own addresses. Close the rest;
  6443 above all.

### 18.2 The plan

The pack writes the plan from the owner's answers (18.5). By hand it is:

```json
{
  "installation": "0123456789abcdef",
  "architecture": "arm64",
  "nodeIP": "192.0.2.10",
  "clusterCIDR": "10.42.0.0/16",
  "serviceCIDR": "10.96.0.0/16",
  "disks": ["/dev/disk/by-id/nvme-EXAMPLE"],
  "nameServers": ["192.0.2.53"],
  "selinuxPermissive": false,
  "minimum": {"cpus": 16, "memoryMiB": 65536, "rootGiB": 60, "disksGiB": 500}
}
```

`installation` is the id of the deployment: a machine that carries another one is
refused, so two installations are never laid over each other. The numbers of
`minimum` are an example. Name each disk as
`ls -l /dev/disk/by-id` shows it: a name like `/dev/sdb` can mean another disk
after a restart and is refused. A name of `/dev/disk/by-path` is taken too, but
it names the slot and not the disk: use it only for a disk without an
identifier. `clusterCIDR` and `serviceCIDR` must not meet each other nor any
network the machine reaches. The plan holds no secret.

### 18.3 Look, prepare, remove

Put only the program on the machine first (`/usr/local/bin/sovereign-ops`), not
the node content: its files would count as an earlier cluster. Run as root:

```bash
sovereign-ops firstboot machine-check --plan plan.json
sovereign-ops firstboot machine-prepare --plan plan.json
sovereign-ops firstboot machine-content --want <version> --layer-sha256 <sum> < layer.tar.gz
sovereign-ops firstboot run --document-file=- < document
sovereign-ops firstboot machine-remove --installation=<id>
sovereign-ops firstboot machine-remove --installation=<id> --erase-data
```

`<id>` is the `installation` of the plan.

**`machine-check` changes nothing.** It names every reason at once, each with
the act that repairs it:

| Looked at | Refused when |
|---|---|
| Earlier cluster | Another cluster, or what is left of one, is on the machine; or a file of yours lies where the installation puts its own, for example your own `helm` |
| Places | `/var`, `/var/lib`, `/opt` or a data folder is a link |
| Architecture | It is not the plan's, or the memory pages are not 4096 bytes |
| Control groups | Version 1, and the boot menu is not understood: the entry that starts by default must start the kernel and the kernel line that run now; a controller is switched off |
| Kernel modules | One the network or the container runtime needs is missing |
| Security module | SELinux enforces, and the plan does not allow `selinuxPermissive` |
| Firewall | `firewalld`, `ufw` or `nftables` runs, or would after a restart |
| Programs, time | A program is missing; no time service keeps the clock |
| Name and address | The host name cannot name a node; the address is not the machine's |
| Networks | A network of the cluster meets an address or a route of the machine, perhaps the one you come in by; the refusal names two that are free |
| Mount table | `/etc/fstab` or the list of mounts cannot be read. Or something of yours is mounted at a data folder or below it (`/var/lib/rancher`, `/var/lib/kubelet`, `/opt/local-path-provisioner`), or would be at the next start: a mount, a line of `/etc/fstab`, a mount or automount unit of systemd. The installation puts its own disks there. Take yours out, or give it another folder |
| Name servers | None is usable, one does not answer, or one lies in the cluster's networks |
| Room, ports | Less than `minimum`; another program listens on a port of the cluster |
| Disks | Not named by a lasting name, not whole, in use, with partitions, not empty, under 100 GiB |
| Record | It is that of another machine; a removal has begun here and has not ended |

"Empty" is read, not assumed: the first and the last 64 MiB and 64 places
between them must all be zero. It is no proof that no byte is anywhere on the
disk. Name only a disk you do not need.

Where NetworkManager runs, the check says under `network-cards` that it will be
told to leave every card alone whose name begins with `cilium` or `lxc`, also one
of yours such as `lxcbr0`. The cards it leaves alone already stay so.

**`machine-prepare` looks again** and changes something only when nothing is
refused. It writes each change into `/var/lib/catalyst/firstboot/machine.json`
before it makes it. When a run breaks off, run it again: it goes on where it
stopped. Two runs at once are not possible, the first boot (`run`) counts as one:
the second one is refused. The last line is one of two:

- `restart-needed`: the machine ran control groups version 1. Restart it once,
  then run the same command again. The new boot menu was taken only because the
  entry that starts by default differs from the running kernel line in the one
  added word. If it differs in another word, the run is refused before anything
  is changed and names the word: write it into `GRUB_CMDLINE_LINUX` in
  `/etc/default/grub`.
- `ready`: the first boot can run. It refuses a machine that is not ready.

**`machine-content`** lays the k3s program, its images and the tools of the node
content onto a prepared machine. The version is marked last and only when the
whole layer had the sum. While the cluster runs it changes nothing, and it
refuses another version. **`run`** is the first boot. Started again it skips the
steps that ended.

**One refusal comes only after the cluster is up**, from the Plan
`node-ssh-trust` and not from `machine-check`: "the node's owner has a setting of
his own for signing in with certificates". The machine's SSH server has a
`TrustedUserCAKeys` or an `AuthorizedPrincipalsFile` of yours, and the platform's
would take its place and could lock out everybody who signs in by it. Nothing of
SSH was changed; the refusal names the file, the line and the value. Give these
people another way in first, for example the authority as a line
`cert-authority <its public key>` in the `authorized_keys` of each login, try it,
and then take the setting out. A setting that stands only on the command line of
the SSH server is not seen.

The old boot menu and the old `/etc/fstab` stay beside the new ones, with the
ending `.before-kube` (`.before-kube-2` when that name was taken). A machine that
does not start is repaired from its console with them. A removal deletes them.

If a data disk is missing at a start, the machine still starts and k3s does not:
it never writes into the empty folder on the system disk instead.

### 18.4 What a removal leaves

`machine-remove` stops the cluster and ends its containers, takes every mount
away before it deletes anything, deletes what the cluster made, puts the owner's
files and settings back and looks once more. It fails and names what is left when
anything is. Run it again after a run that broke off.

- **Name the installation: `--installation=<id>`.** The pack always does. What the
  program answers when the name is missing or wrong, and nothing is removed then:

  | Call | Answer |
  |---|---|
  | `--erase-data` without `--installation` | `the machine carries the installation "<id>" and the call names none, so nothing was removed`. The finding `installation` holds the call that erases it: use it only when that is the installation you mean |
  | `--installation` with nothing in it, for example a variable that is not set | `--installation is empty, so nothing was removed: name the installation that may be removed` |
  | The id of another installation | `the machine carries the installation "<id>", not "<the one you named>", so nothing was removed` |

  Without `--erase-data` the name may be missing: the program then removes the
  installation it finds, says which one, and keeps the data. A record of an older
  program can hold no installation; `machine-remove --erase-data` is then the call.
- **Without `--erase-data`** the volumes of the Applications stay on their disk,
  untouched (file system `kube-volumes`). The record stays too, and names the
  disk and what proves it. **The key of the secret store stays in `/var/lib/catalyst/seal`: save it
  with the data, without it nobody can open that store.** The control plane's store and the images are deleted. A new installation
  is refused while kept data is there.
- **With `--erase-data`** the installation's own disks are written with zeros and
  are empty again, and the key of the secret store is deleted. This cannot be undone and can take hours on a large disk.
  Before the first write the program proves that the disk is the one it prepared:
  the machine's identity, what the disk itself says it is, the identifier of the
  partition table and those of the file systems must be the ones in the record. A
  disk that differs in one of them is not touched, also when it is empty; the
  answer says what differs and what you can do, for example the command with which
  you erase it yourself. The same holds for each partition. It may hold the file
  system the record names, or zeros. Everything else is yours, and nothing on that
  disk is written: another file system, data that has no name (an encrypted volume
  without a header, a raw store), a partition that cannot be read, and a file
  system of this program that was mounted before the record says it is made. A
  large partition is not read whole: the program looks at the first and the last
  64 MiB and at 64 places of 1 MiB between. Once the erase of a disk has begun,
  it looks only at the first 16 MiB of each partition of that disk whose file system
  it had made, also of one the zeros have not reached yet, because the
  installation's own data can still lie behind them.
  **Data that has no name and lies only between these places is not seen, and is
  lost.** A repeated `machine-prepare` looks in the same way before it formats.
  The program can also refuse a state it left itself: after a power cut or a disk
  error inside a step of the erase, or when `machine-prepare` was ended inside a
  format. Nothing is written then. When nothing on the disk is needed, unmount
  its partitions, erase it yourself with `blkdiscard --zeroout <disk>` and do what
  the refusal says next. At a terminal `blkdiscard` refuses a disk that still has a
  partition table (measured on a real disk): add `--force` then; never do that
  when it says that the disk is in use, because `--force` switches that check off too.
  **`--erase-data` erases every disk of the installation, not only the one the
  refusal names.** When another disk holds data you need, run `machine-remove`
  without `--erase-data` after the erase by hand: that keeps the other disk's data.
  A disk without an identity of its own (no serial number, no WWID) cannot be told,
  empty, from another one. When `machine-remove` refuses such a disk while it still
  removes the cluster, an erase by hand does not help: take the disk out of the
  machine and run `machine-remove` again. The program has no other way on there.
  It writes the zeros over the whole of each given disk, which took about 24
  minutes for 500 GB on a test machine. It does so in steps of at most 1 GiB, and
  keeps the disk open for itself alone from the proof to the last step: a disk that
  is mounted, is swap or carries another device (a volume group, an array) is
  refused, and nobody can mount it or a partition of it meanwhile. A program that
  has the raw disk open without claiming it, for example `dd` or a virtual machine
  that was given the disk, is not seen: end it first.
  `machine-prepare` does not hold the disk: `sfdisk` and `mkfs.ext4` open it by its
  name right after the look, so do not change or use the disk while it runs.
  Before each step it proves the disk again: which one it is, its table, what is on
  its partitions, and that nobody uses it in one of these ways. When one of these changed it writes
  nothing more and says how far it came; what was written until then is gone. When the run
  is ended (Ctrl-C, `kill`, or the end of its terminal unless it was started with
  `nohup`), the step that has begun is ended, about three seconds on that machine,
  and nothing is written after it. An SSH command without a terminal is not ended
  with its connection: use `ssh -t`. The next run looks at the disk again and
  starts the zeros from the beginning, on the same disk and on no other. The
  tokens and values of the first boot are deleted before the first zero is written.
  The removal takes the program's own file away too, so a later preparation needs
  the program laid onto the machine again.
- **No removal erases the volume group `kube-data`, also not with `--erase-data`.** You
  made it by hand on a disk that is not in the plan (18.1), so the program neither
  looks at that disk nor names it. The volumes the storage driver made for the
  Applications are still on it. When nothing on it is needed any more, take the group
  away yourself: `vgremove kube-data`, then `pvremove` for each of its disks. That
  does not write zeros over the data.
- The last line says "nothing of the cluster is left" only when that is so. A
  finding `left` names what this program did not take away or put back: your own
  files in root's home and the SSH trust (both below), a disk
  that is gone, a boot menu that could not be written (the machine then starts as
  it runs), or `/etc/apt/apt.conf.d/20auto-upgrades` on a machine that an older
  program prepared. The cluster switches the machine's own updates off in that
  file, and the removal puts back what was there before.
- A removal that has begun has to end: until its last line begins with `removed`
  no preparation and no first boot is accepted.
- Kernel modules, kernel settings and the network's policy routes (`ip rule`)
  stay until the next restart. When the machine has no program `tc`, the
  network's filters on its card stay until then as well. When the kernel line was
  changed, the old one is used again only after a restart.
- The two scripts of k3s (`k3s-killall.sh`, `k3s-uninstall.sh`) are deleted and
  never run, because they also delete what is yours: network namespaces named
  `cni-...`, packet rules named `CNI-...`, the routes a Tailscale client
  announces. Do not run them yourself either.
- **Your files in root's home stay** (`/root/.kube`, helm's folders). Only what the
  first boot is known to have made there is deleted. What stays is named under
  `left`; nothing has to be done about it.
- **The trust for the platform's SSH keys stays**, because it may be the way you
  come in at this moment. A finding `left` names its files, the line in
  `/etc/ssh/sshd_config` and the logins. Make sure of another way in first, then
  take them out as the finding says, run `sshd -t`, and reload the SSH server only
  when it names no fault.
- `/var/log/cloud-init-output.log` stays when the machine had one before, with
  the lines of the first boot in it.
- A machine without a record is left alone: this program changed nothing there.

### 18.5 From the console: what the owner gives

| Field | What to give |
|---|---|
| Address | The IPv4 address the parent reaches; `:port` when SSH does not listen on 22 |
| Host key | On the server's own console: `ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub`, the part `SHA256:...`. Another key ends the run: nothing is accepted at first sight |
| User, key | `root`, or a user with `sudo` without a password. A key made for this only, without a passphrase. Take it off the server after the installation |
| Disks | One or two empty ones, `ls -l /dev/disk/by-id` |
| Object store | Nothing, and everything stays on this server; or all five of a store on **another** machine: address, region, bucket and the two keys (18.1) |

- **The key is written nowhere.** It stays in the memory of the parent's API until
  the installation is handed over or the API restarts, because a retry needs it.
  After that a removal asks for it again. A janitor that was switched to delete
  (`CATALYST_JANITOR_DESTRUCTIVE=true`) can use it meanwhile to take a failed
  installation off the server. The keys of
  an object store outside the server are kept as every pack keeps a cloud's keys: in the variables
  and the state of the deployment at the parent.
- **When the run says that the server needs a restart:** restart it, wait until it
  answers, then `POST /api/v1/deployments/{id}/phases/tofu-apply/retry`. The same
  call finishes a run that broke off. It takes no new key: when the parent's API
  was restarted in between, end the deployment and create it again.
- **A wipe keeps the data.** It takes the cluster off and leaves the volumes and
  the key of the secret store. The last lines name them. To erase them, bring the
  program onto the server and run
  `sovereign-ops firstboot machine-remove --installation=<id> --erase-data` with the
  id of the deployment; the last lines hold the call. Until then the server takes
  no new installation.
- **A wipe that cannot finish forgets nothing.** When the server does not answer,
  the key is missing or something is left, the parent keeps the deployment's
  record, state and name: repair the cause and ask for the wipe again. It needs
  the server's key and nothing else: a store outside the server is its owner's, a
  wipe leaves it as it is and does not ask for its keys. Another address or host
  key than the recorded one is refused.
- **Encryption between nodes** follows the machine's kernel: see 18.6.

### 18.6 Encryption between the machines

The first boot chooses one way for the whole cluster and keeps it: WireGuard when
the kernel has it, else IPsec, else none ([ADR-0084](adr/0084-a-cluster-encrypts-in-one-way-and-ipsec-stands-in-for-wireguard.md)).
`machine-check` says which, under `node-encryption`. On the machine, as root:

```bash
sovereign-ops firstboot machine-encryption               # each node, its way, the number of its key
sovereign-ops firstboot machine-encryption --turn-on     # from none to what the kernel has now
sovereign-ops firstboot machine-encryption --rotate-key  # IPsec only: the next key
```

- **`--turn-on`** is for a cluster of one machine, after its kernel got the modules
  or was replaced. It restarts the network agent: open connections go on, new
  Pods wait for it. A run that broke off is finished by the next one.
- **`--rotate-key`** replaces the shared key of IPsec. Do it after a machine has
  left, and when the key may have been read. Every agent takes the new key within
  minutes and the old one for five minutes more. It changes nothing while a
  machine has not taken the present key yet; it names that machine. A machine that
  is off and has the present key takes the next one when it is back.
- The command never prints a key. There is no copy to keep: when the Secret
  `cilium-ipsec-keys` is lost, run `--rotate-key` before a network agent restarts;
  it makes a new one.
- With IPsec the machines need the IP protocol 50 (ESP) between them. When only
  large or only no answers arrive between Pods of two machines, look there first.
  A join does not show it: where ESP is blocked the machine still becomes Ready with
  "encrypted with ipsec", while its Pods do not reach those of the other machines. Ask a
  Pod on one machine from a Pod on the other, then look at the firewall between them.
- **A kernel update that takes the modules away** leaves the Pods of that machine without
  a network; they are cut off, not in the clear. `machine-encryption` still shows the old
  way, because it reads what the network agent last said, and `--turn-on` says that
  nothing was changed. Start the old kernel again, or install the package with the
  modules for the new one and restart the machine.
- A cluster with IPsec stays with it, also after a kernel update that brings
  WireGuard. It takes no second region.

---

## See also

- [`DOD.md`](DOD.md) — end-user Definition of Done (5 pillars + Phase 0/1/2 deterministic test)
- [`ARCHITECTURE.md`](ARCHITECTURE.md) — Catalyst target architecture
- [`DOD.md`](DOD.md) — Sovereign / tenant-Org FQDN patterns + forbidden test strings
- [`GLOSSARY.md`](GLOSSARY.md) — terminology source of truth (incl. banned terms)
- [`STATUS.md`](STATUS.md) — what's built today vs design
- [`PRINCIPLES.md`](PRINCIPLES.md) — the 15 inviolable engineering principles + theater receipts to watch for in PR review
- [`SECURITY.md`](SECURITY.md) — identity, secrets, rotation
- [`ARCHITECTURE.md`](ARCHITECTURE.md) §8.9 — per-Sovereign authoritative zone model (folded from former `PLATFORM-POWERDNS.md` on 2026-05-20)
- [`SECURITY.md` §11](SECURITY.md#11-rotation-cadence-and-operator-procedures) — GHCR pull token, Dynadot credentials, Hetzner tokens (rotation runbook merged from former `SECRET-ROTATION.md` on 2026-05-20)
- [`ARCHITECTURE.md`](ARCHITECTURE.md) §8.8 — PowerDNS lua-records for GSLB (folded from former `MULTI-REGION-DNS.md` on 2026-05-20)
- [`BUSINESS-STRATEGY.md` §10.8](BUSINESS-STRATEGY.md#108-franchise-model--end-to-end-mechanics) — franchise model + voucher mechanism (folded from `FRANCHISE-MODEL.md` 2026-05-20)
- [`TRUST.md`](ledger/TRUST.md) — verification ledger
- `tests/dod/dod_test.go` — Go test that drives the §5 walk non-interactively
- `scripts/operator-recover-sovereign.sh` — §2.2 idempotent recovery (Hetzner alternate path)
- [`docs/runbooks/preflight-sovereign-provision.md`](runbooks/preflight-sovereign-provision.md) — §0 companion GO/NO-GO checklist (#4485)
- `scripts/prov-preflight.sh` — §0.3 mandatory pre-fire gate (VPC/EIP/foreign-Sovereign checks + check 7, the Phase-1 image path through the mothership proxy)
- `scripts/check-mothership-proxy-image-path.sh` — §0.3 check 7 standalone: walks every image a fresh install applies (kit with its values, raw manifests, k3s, Phase 0) tag → index → amd64 child → config and every layer through the node's mirror path with the node's robot login; `--list-only [--first-party]` prints the list (the warmup and check 5 of `check-train-coherent.sh` use it); `--release <candidate id>` reads the list the release workflow built once and signed with that candidate instead of building it, and refuses one whose signature or release does not fit (the flight does this through `PREFLIGHT_RELEASE`); `--self-test` runs it against a stand-in registry and a fixture kit (#6778)
- `scripts/reset-uat.py` — §0.3 carry-forward UAT re-mark, run AFTER the env reaches `ready` (never pre-fire; carry-forward not flush since 2026-08-11)
