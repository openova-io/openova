# EXECUTION PROTOCOL — Road to cutoverComplete=true, Agenity+MCP, and a Green UAT Ledger

> **Status**: canonical execution protocol. Home: `docs/PROTOCOL.md` (this file — linked from `CLAUDE.md` and `docs/ledger/TRACKER.md`).
> **Derived from**: the 2026-07-12 retrospective (`docs/sessions/2026-07-12/completion-matrix-and-retrospective.md`) + 10 adversarially-verified root causes (8 CONFIRMED, 2 PARTIAL-with-corrections). Revised 2026-07-14 after gap review (env contention, founder-rule conflicts, milestone evidence gates, WIP disposition, closure-audit scope, off-repo enforcement, protect-list durability).
> **Authority**: founder mandates in force — release-train, janitor hygiene, root-cause-over-symptom, WBS critical-path, perfect tickets (#3370), NodePorts forbidden, done = operator-walked live evidence.

---

## 1. North star + current durable state

### 1.0 STEP 0 — re-verify the state table before executing ANYTHING (mandatory, every session)

The §1.2 table is a **snapshot**, not live state, and it has already drifted twice since it was written (working checkout moved `fix/4973-4975-4961-comprehensive-registry-pivot` → `uat-hw250` → `fix/5046-nodeport-doc-drift` as of 2026-07-14). A fresh session that executes against stale facts ("hw248 is next", "branch X is the active WIP") repeats the exact amnesia class in `CLAUDE.md` §Session-lessons. Before acting on any row of §1.2, re-derive it:

1. `git branch --show-current` + `git branch -a --sort=-committerdate | head` — actual checkout + latest `uat-hw<NNN>` branch (the highest `uat-hw<NNN>` names the current/most-recent walked env).
2. `gh issue list --state open` + `gh pr list --state open` — issue/PR reality (open counts, #5036/#4752/#5042/#4675 states, any re-opens from the C7 gate).
3. Live cloud inventory + `GET /sovereign/api/v1/deployments` (owner-scoped — mint cookie as `emrah.baysal@openova.io` per memory canon) — which envs actually exist, which is converged, which is production.
4. `docs/ledger/TRACKER.md` + `docs/ledger/UAT.md` heads — current lane state and walk stamps.

Any discrepancy between the re-derived state and §1.2 → update §1.2 in the same session (this file is itself under RT-6 lockstep). **Never fire, wipe, walk, or dispatch based on the unverified snapshot.**

The mandatory Step-0 loop — re-derive, reconcile any drift into §1.2, and only then act:

```mermaid
flowchart TD
  START["New session — the §1.2 table is a SNAPSHOT, not live state"] --> S1["1. git branch --show-current<br/>+ latest uat-hw&lt;NNN&gt; branch"]
  S1 --> S2["2. gh issue list --state open<br/>+ gh pr list --state open"]
  S2 --> S3["3. live cloud inventory<br/>+ GET /sovereign/api/v1/deployments (owner cookie)"]
  S3 --> S4["4. TRACKER.md + UAT.md heads"]
  S4 --> Q{"re-derived state == §1.2 snapshot?"}
  Q -->|"yes"| OK["snapshot verified"]
  Q -->|"no"| UPD["update §1.2 THIS session (RT-6 lockstep)"]
  UPD --> OK
  OK --> GATE(["only now: fire / wipe / walk / dispatch"])
```

### 1.1 North star (unchanged, restated)

1. **Keystone**: `cutoverComplete=true` proven **ZERO-TOUCH** on a **fresh 2-region Huawei kom4dc Sovereign** — full 6-step chain (`platform/self-sovereign-cutover/chart`) including the 10-minute deny-egress hold against `github.com`, `ghcr.io`, `harbor.openova.io`.
2. **Then**: Agenity running on the environment + provisioning applications through Agenity with MCP integration (#4111, #4277).
3. **Then**: the ~286-row UAT ledger (`docs/ledger/UAT.md`) walked green with live evidence.

**Critical reading correction (Cause 9)**: "then" is NOT a hard dependency chain. Only the keystone requires fresh-prov fires. Agenity and the majority of UAT rows are walkable **today on any converged env** — the founder's own release-train principle endorses exactly this. (§2.2 and D2 are written to honor this: the Agenity walk is anchored to *any converged env*, never to the keystone retry loop.)

### 1.2 Durable state as of 2026-07-14 (snapshot — Step 0 re-verifies before use)

| Surface | State |
|---|---|
| Registry-pivot family | #5038 (redirect-aware lint ruling) merged 2026-07-12T18:31Z — **unproven live**. #5036 (design-call issue) OPEN. Branch `fix/4973-4975-4961-comprehensive-registry-pivot` still exists with unmerged commits (behind tracker-refresh noise) — **disposition owned by W7, Lane A** (see §2.3). |
| Working checkout | As of 2026-07-14: `fix/5046-nodeport-doc-drift`. Latest UAT branch: `uat-hw250` (tracker refreshes through 07-13). The retrospective-era assumption "hw248 is next" is stale. |
| Furthest cutover ever | hw246: green through step-7, died solely on the lint-vs-redirect contradiction that #5038 resolves. |
| Bootstrap class | #4752 + #5042 OPEN, **zero fix PRs**. `infra/providers/_shared/cloudinit-control-plane.tftpl:1579` (flux-install curl) and `:1584` (flux wait) still single-shot, un-retried. Forensic path still blind: `cloudinit_log.go:58-62` PUT gate + 40×30s uploader cap in `infra/providers/huawei/main.tf:~977-991`. hw247 wiped with zero forensic value; the next fresh fire will hit the same coin-flip. |
| Substrate safety | #4675 OPEN — production deleted TWICE by in-band quota reclaim (#4614 06-28, #4675 07-01). `provisioner.go:1997-2021` VPCReclaimHook still fires in-band; protect-set derives from the same in-memory store that returns false-empty after a catalyst-api recycle. |
| Hygiene gates | `scripts/prov-preflight.sh` self-declares MANDATORY, has **zero callers** — `scripts/sovereign-lifecycle.sh fire()` (lines 48–71) POSTs after only a UAT reset. EVS fire-side gate absent (hw244 wedged at 332/400, #5028). Wipe-side EVS drain (#4677→PR #4678 `wipe_drain.go`) and backstop (PR #5029 `wipe_evs_backstop.go`) already landed. |
| UAT ledger | Best-ever 67% (hw241, killed by pod-thrash). ~38–40 flush-everything resets; hw240 reset flushed 137 walked cells. 58 ⚠️ rows code-done-awaiting-walk + 19 SSO rows re-stamp-only. |
| Issue hygiene | 38 open; ~54 of 89 (retrospective count) LIKELY-DONE awaiting close evidence. Two mass-close batches (19 + 56 ≈ 75 issues) on merge-evidence, **never systematically audited — W5 one-time sweep owns this**; deferred proof for #4961/#4973/#4975 never landed. |
| Ledger truth | `docs/ledger/TRACKER.md:12` shows "41/41 = 100% DONE" while keystone tasks #950/#951 sit open — the 41-gate denominator is stale and must be rescoped. The rendering script `refresh-dod-dashboard.sh` is **host-local, not repo-tracked** — W6 moves it into `scripts/`. |
| Canonical docs | `docs/STATUS.md` self-dated 2026-05-20 (zero Huawei/kom4dc); `docs/DOD.md` + ADR-0002 + `CLAUDE.md` spec "eight sequential Jobs" vs the shipped 11-step chain; `docs/RUNBOOKS.md` 78× Hetzner vs 3× Huawei. STONE principles live only in `~/.claude/.../memory/`. The never-touch protect-list exists nowhere durable — §5.0 fixes this. |
| Agenity | Mechanism merged+wired; proven live twice (06-28 dep 91dc0591; 07-03 zero-touch hw220). Gaps: (i) no durable per-Sovereign Anthropic credential, (ii) open founder design decision on cloud-init credential propagation, (iii) `bp-agenity` not auto-installed on clean provs. #4111/#4277 blocked-on-founder ≥2 weeks. |

### 1.3 Founder-gated register (the ONLY items requiring founder input — 48h escalation applies to each)

| ID | Item | Consequence while unresolved |
|---|---|---|
| **A1** | Durable per-Sovereign Anthropic credential + cloud-init credential-propagation design call (#4111/#4277) | D2 walk blocked; everything up to the walk (A2 install path, credential seam) proceeds |
| **F2** | OPTIONAL canon change: surface-aware (instead of full) UAT flush on **fire** — would amend the founder's 2026-06-08 RESET-UAT-ON-FIRE rule + `each_new_env_flushes_all_evidence` memory canon | Until granted, **fire-triggered full flush stays in force unmodified** (see §8 C6); C6's surface-aware reset applies to merge-triggered restamps only |

No other item on this plan needs founder signal. Everything else is agent-executable under the standing autonomy mandate.

---

## 2. WBS — dependency chain and CRITICAL PATH

### 2.1 The critical path (serial, in order)

```
CP-0  Bootstrap forensics + retry class fix (#4752 + #5042, ONE PR)
      └─ every subsequent fire is coin-flip-wedged AND forensic-blind without it
CP-1  Offline cutover rehearsal harness (CI)
      └─ converts defect discovery from 1/prov-fire to N/CI-run
CP-2  Converged-env cutover RE-FIRE proving #5038 live — ON THE NAMED ENV,
      ONLY AFTER Lane B evidence extraction on that env is committed (§2.1a)
CP-3  Release-train fresh prov (next hw<NNN> per Step 0): full zero-touch fire →
      cutoverComplete=true with deny-egress-hold evidence   ← THE KEYSTONE
CP-4  Post-keystone UAT completion sweep on the SAME env (task #949 pattern)
```

The same serial chain, with the gating reason on each edge:

```mermaid
graph TD
  CP0["CP-0 Bootstrap forensics + retry-class fix<br/>#4752 + #5042 — ONE PR"]
  CP1["CP-1 Offline cutover rehearsal harness (CI)"]
  CP2["CP-2 Converged-env cutover RE-FIRE proving #5038 live<br/>on the NAMED env"]
  CP3["CP-3 Release-train fresh prov: zero-touch fire →<br/>cutoverComplete=true + deny-egress-hold  ← KEYSTONE"]
  CP4["CP-4 Post-keystone UAT completion sweep — SAME env"]
  CP0 -->|"without it every fire is coin-flip-wedged AND forensic-blind"| CP1
  CP1 -->|"defect discovery: 1 per prov-fire → N per CI-run"| CP2
  CP2 -->|"GATED on Lane B evidence extracted first (§2.1a, RT-10)"| CP3
  CP3 --> CP4
```

**Why CP-0 before any fire**: hw247 (#5042) proved a prov can wedge at flux-install with a 404 log — the fire is wasted AND teaches nothing. One PR: rt-retry-wrap every network-dependent runcmd stage in `cloudinit-control-plane.tftpl` (the `:1332` #4753 pattern generalized to `:1579`/`:1584` and peers) with FAILED sentinels; "flux never installed" named terminal state in phase1-watch; mirror the #3380 GET decoupling into `PutCloudInitLog` (`cloudinit_log.go:58-62`); replace the 40×30s uploader cap with until-loop + cloud-init failure-trap final push; add `scripts/lint-cloudinit.sh` CI rule rejecting new un-retried network-dependent runcmd items.

**Why CP-1 before CP-3**: the treadmill's arithmetic is settled — ~24 provs at ~1 newly-discoverable cutover defect per fire vs. the single cutover-FIRST hw242 fire exposing 5 defects at once (#5011/#5012/#5014/#5017/#5022). The harness: kind/vcluster + the **actual step Jobs** + synthetic deny-egress CCNP + the kyverno policy set, seeded from `platform/self-sovereign-cutover/chart/tests/cutover-contract.sh` (52 cases on main) but extended from render-assertions to **Job-execution assertions**. Every future cutover defect gets a harness case BEFORE its fix PR merges.

**Why CP-2 before CP-3**: #5038 is merged-unproven. Burning a fresh prov to test it violates release-train ("never fire a fresh prov for one passenger"). The converged re-fire path is proven (hw231, 07-09): `kubectl -n catalyst create token bp-self-sovereign-cutover-runner` → POST internal trigger → poll step Jobs + CM `self-sovereign-cutover-status`; re-POST resumes/409; prewarm ~16m.

### 2.1a CP-2 env contract — naming, sequencing vs Lane B, and the no-env contingency

A cutover re-fire is a **potentially destructive event for the host env** (step-08 defect stack, EVS freeze, registry-pivot side-effects have all wedged envs before). Therefore:

1. **Name the env.** CP-2 and Lane B run on **the same, explicitly named env**: under the §5.0 one-environment-at-a-time rule exactly one Sovereign exists, and it is by definition both the production Sovereign and the only possible CP-2 host (as of 2026-07-15 that is **hw255**). The name is written into the CP-2 train manifest (`docs/sessions/<date>/train-<env>.md`) before the trigger, and the destructive-event risk of a re-fire is accepted knowingly — there is no separate protected env to fall back to.
2. **HARD ORDERING — Lane B before CP-2 on a shared env.** "Walk everything before any wipe" (`feedback_canonical_wipe_endpoints.md` +walk_everything_before_any_wipe) applies to cutover fires too: the re-fire may cost the env. The CP-2 trigger is GATED on Lane B having walked and **committed** (UAT stamps + evidence in `docs/sessions/<date>/evidence/`, pushed) every row walkable on that env — the ⚠️ code-done rows + SSO re-stamp rows (the 58 ⚠️ + 19 SSO figures are the 2026-07-14 snapshot; re-derive from the current UAT.md head per §1.0 — live tally per PR #6690 (2026-08-25) is ✅246 ❌12 ⚠️6 ⏳22 on hw305), minus any rows structurally requiring a fresh prov. The CP-2 train manifest must contain the line `LANE-B-EXTRACTED: <UAT commit SHA>`; its absence makes the trigger a protocol violation (grep-auditable, same pattern as the §5.2 pre-fire evidence line). This is codified as **RT-10** in §4.
3. **Contingency — NO converged env survives.** If Step 0 finds no converged env (all wedged/wiped), CP-2 is **impossible, not skippable-silently**: its verification objective (#5038 proven live at the previous hw246 failure point) is **explicitly promoted onto the CP-3 train manifest as a named passenger**, and the manifest records `CP-2-COLLAPSED: no converged env survived <date>`. This is sanctioned by RT-2's existing keystone exception ("OR the fire is the keystone attempt itself with the full batch aboard") and satisfies RT-3 (the enumeration returned empty). What remains forbidden is the *silent* collapse: firing CP-3 without the manifest recording that #5038 rides unproven. In this branch, CP-1 harness coverage of the step-08 lint path becomes MANDATORY before the CP-3 fire (the harness is then the only pre-fire proof surface for #5038).

### 2.2 Onward path after the keystone — Agenity is NOT keystone-gated

```
CP-3 keystone ── CP-4 UAT sweep on the keystone env (never wipe it — STONE)

Agenity lane (runs the moment A1 lands, on ANY converged env — hw250-class,
              pre- or post-keystone, whichever exists first):
   A1 durable credential registered (founder-gated — §1.3, Lane C escalation)
   A2 bp-agenity per-Org install on the chosen converged env
   A3 walk: chat + MCP + provision an application THROUGH Agenity
      (evidence: screenshot + wire capture + resulting app HTTP 200)
   A4 (re-affirmation only, NOT a gate): once the keystone env exists,
      re-stamp A3's walk on it — a walk, not a rebuild; if the keystone
      lags, A3 evidence from the converged env is FULL D2 credit
```

**Explicit anti-serialization rule (Cause 9 applied to itself)**: if A1 lands before CP-3 completes, the A2/A3 walk fires immediately on the best converged env — it does NOT wait for the cutover retry loop. Anchoring Agenity to "the keystone env" was the exact false serialization this plan exists to kill.

The founder-gated items are exactly the §1.3 register (A1 mandatory, F2 optional). Everything else is agent-executable.

### 2.3 WBS items off the critical path (feed it, don't block it)

| ID | Work | Feeds | Files/issues |
|---|---|---|---|
| W1 | Refuse-fire-over-reclaim + ground-truth protect set (seeded from the §5.0 repo-tracked protect-list) | protects every CP fire | `provisioner.go:1997-2021`, #4675, #4614 |
| W2 | Preflight mechanical wiring + EVS/EIP fire-side gates | protects every CP fire | `scripts/sovereign-lifecycle.sh`, `scripts/prov-preflight.sh`, #5028 |
| W3 | ADR-0014 (sovereign-ref canon, amends ADR-0012 — 0013 is now the cross-org-denial-shape decision) + widened `check-kyverno-proxy-images.sh` | prevents registry-family recurrence | #5036, #5038, `docs/adr/` |
| W4 | Surface-aware `scripts/reset-uat.py` restamp path (merge-triggered ONLY — §8 C6) + restamp cron | preserves CP-4 evidence | Cause 6, F2 |
| W5 | Close-evidence GitHub Action + issue re-opens (#4961/#4973/#4975) + **one-time mass-close audit sweep** (below) | ledger truth | Cause 7 |
| W6 | Operating-canon docs commit + `.github/ISSUE_TEMPLATE/` + **repo-track the DoD dashboard** (below) | model continuity (§7) | Cause 8, 10 |
| W7 | **In-flight branch disposition**: `fix/4973-4975-4961-comprehensive-registry-pivot`. Audit `git log main..<branch> --no-merges` (filter tracker auto-refresh noise); for each substantive commit decide: (a) already merged via another PR → note SHA-equivalence, (b) still-needed registry-pivot work → cherry-pick onto a fresh branch and board the CP-2/CP-3 train as a manifest passenger, (c) superseded by #5038's ruling → record in #5036 and drop. Then delete the branch (local + origin). Disposition table committed to `docs/sessions/<date>/wip-disposition.md`. Same audit pattern applies to any other stale WIP branch Step 0 surfaces. Owner: **Lane A** (it is registry-pivot work feeding CP-2). | no orphaned WIP; model-switch test | branch `fix/4973-4975-4961-comprehensive-registry-pivot`, #4961/#4973/#4975, #5036 |

**W5 one-time mass-close audit sweep (closes the rest of Cause 7)**: C7's gate only protects FUTURE closes and its re-opens cover only 3 issues. The two historical mass-close batches (19 + 56 ≈ 75 issues, closed on merge-evidence) get a one-time sweep: for EACH closed issue, classify as (a) **evidence-backed** — a live-walk artifact dated after the deploy-bump exists on the issue → leave closed, link the artifact; (b) **re-open** — no evidence and the surface is load-bearing/unverified → `gh issue reopen` + label `close-theater-audit`; (c) **walk-debt** — code is plausibly deployed but unwalked → leave closed, add the corresponding row to the Lane B walk-debt list with the issue number so the walk stamp closes the loop. Output: classification table committed to `docs/sessions/<date>/close-audit.md` + TRACKER.md summary row (`closed-audited: X evidence-backed / Y re-opened / Z walk-debt`). Lane B's batch-close work consumes ONLY the walk-debt output of this sweep — never the raw "LIKELY-DONE" list (which the sweep supersedes).

---

## 3. Parallel tracks the dependency chain permits TODAY — kill all false serialization

Every lane below is independent; a single orchestrator with 2–3 sub-agents (cap per `feedback_cap_2_3_business_priority_gate.md`) runs them concurrently. **File-editing sub-agents dispatch in `isolation: worktree`.**

The five lanes and the one hard ordering between them (Lane B extracts evidence BEFORE Lane A's CP-2 trigger); the repo/CI lanes carry zero env contention:

```mermaid
graph LR
  subgraph Shared["Shared env — exactly ONE Sovereign (§5.0)"]
    direction TB
    LB["Lane B — converged-env UAT sweep<br/>+ evidence-batched closes — RUNS FIRST"]
    LA["Lane A — keystone CP-0→CP-3 + W7 disposition<br/>ONLY lane that fires provs / cutover"]
    LB -->|"LANE-B-EXTRACTED: &lt;SHA&gt; gates the CP-2 trigger (RT-10)"| LA
  end
  subgraph RepoCI["Pure repo / CI — zero env contention"]
    direction TB
    LD["Lane D — enforcement mechanisms<br/>W1, W2, W5 (incl. mass-close sweep)"]
    LE["Lane E — canon + harness<br/>W3, W4, W6, CP-1 (offline, never waits for a fire)"]
  end
  LC["Lane C — Agenity unblock: needs a converged env + credential,<br/>NOT the keystone (anti-serialization)"]
  LE -.->|"CP-1 harness makes the next fire the last"| LA
  LD -.->|"reclaim + pre-flight guards protect every fire"| LA
```

**Lane A — keystone (CP-0 → CP-3) + W7 branch disposition.** Owner: orchestrator. The only lane that fires provs or cutover triggers. On the shared env, Lane A's CP-2 trigger is HARD-GATED behind Lane B's committed evidence (§2.1a, RT-10).

**Lane B — converged-env UAT sweep + evidence-batched closes — RUNS FIRST on the shared env.** On the named env (§2.1a; hw250 per the 2026-07-14 snapshot), walk the ⚠️ code-done rows + re-affirm the SSO re-stamp rows (58 ⚠️ + 19 SSO were the 2026-07-14 snapshot counts; re-derive the current work-list from the UAT.md head per §1.0 — live tally per PR #6690 (2026-08-25): ✅246 ❌12 ⚠️6 ⏳22 on hw305); commit stamps + evidence, then hand the `LANE-B-EXTRACTED` SHA to Lane A. Batch-close issues **with live evidence per close** (#4913 template), consuming the W5 sweep's walk-debt classification (not the raw ~54 LIKELY-DONE list). Includes #4788's 3 Governance rows (206/207/239) — the fix ALREADY shipped (PR #4789, 2026-07-05; the retrospective's "never shipped" line is the error); they are pure walk-evidence debt.

**Lane C — Agenity unblock.** (a) Standing escalation NOW via `chepherd.alert_human` for the §1.3 register (A1 credential + design decision; F2 flush-canon question rides the same escalation) — founder-gated items may never idle >48h unescalated (encode in TRACKER.md); (b) meanwhile ship the non-gated engineering: `bp-agenity` auto-install path on clean provs + durable per-Sovereign credential registration seam, so the moment the credential lands, A3 is a walk on any converged env (§2.2), not a build.

**Lane D — enforcement mechanisms (W1, W2, W5 incl. the mass-close sweep).** Pure repo work, no env contention.

**Lane E — canon + harness (W3, W4, W6, CP-1).** Pure repo/CI work. CP-1 harness construction runs entirely offline and MUST NOT wait for any fire.

**False serializations explicitly killed**: UAT-behind-cutover (Lane B needs no cutover — and on the shared env it runs BEFORE the cutover re-fire); Agenity-behind-cutover (needs a converged env + credential, both available — §2.2 anti-serialization rule); docs-behind-pillar-work (Lane E is what makes pillar work stop repeating); harness-behind-next-fire (backwards — the harness exists to make the next fire the last).

---

## 4. Release-train protocol (enforceable checklist)

Since ADR-0022 a fresh installation is started in one of two ways: by a ticket of lane GATE that writes the command, or, once FND-141 has merged, by the workflow `.github/workflows/release-train.yaml`. The checklist RT-1 to RT-11 below stays in force for both.

Every prov fire is a **train departure**. Before ANY `POST /sovereign/api/v1/deployments` (RT-10 additionally covers cutover re-fires):

The departure passes through all eleven gates in order; a failed gate HALTS the train (the checklist below is the authoritative text for each):

```mermaid
flowchart TD
  DEP(["A prov fire is a TRAIN DEPARTURE"]) --> RT1["RT-1 Manifest: every PR + merge SHA + deployed-pin proof"]
  RT1 --> RT2{"RT-2 ≥2 independent passengers?<br/>(exception: keystone fire, full batch aboard)"}
  RT2 -->|"no"| HALT(["HALT — single-passenger train forbidden"])
  RT2 -->|"yes"| RT3{"RT-3 What can the current converged env still verify?"}
  RT3 -->|"empty — no converged env"| COLL["manifest records CP-2-COLLAPSED"]
  RT3 -->|"only fresh-bootstrap work remains"| RT4
  COLL --> RT4["RT-4 Harness case merged BEFORE the fire"]
  RT4 --> RT5["RT-5 No mid-prov merges to catalyst-api / bootstrap"]
  RT5 --> RT6["RT-6 Every live patch → merged PR same session"]
  RT6 --> RT7["RT-7 Never wipe a converged env with value left"]
  RT7 --> RT8["RT-8 Cadence cap: ≤2 fires / day"]
  RT8 --> RT9["RT-9 Debug-before-wipe: fetch cloud-init log first"]
  RT9 --> RT10{"RT-10 cutover re-fire only: env NAMED +<br/>LANE-B-EXTRACTED SHA + not on §5.0 protect-list"}
  RT10 -->|"gate unmet"| HALT
  RT10 -->|"met / not a cutover re-fire"| RT11["RT-11 Mid-cutover merge-hold: step-03 → step-08"]
  RT11 --> GO(["Depart: POST /sovereign/api/v1/deployments"])
```

- [ ] **RT-1 Manifest**: written train manifest in `docs/sessions/<date>/train-<env>.md` listing every fix PR aboard, each with merge SHA **and** proof the deployed pins carry it (`gh api /repos/openova-io/openova/packages/...` chart-pin check — merged ≠ deployed, `feedback_post_merge_dod_chain.md`).
- [ ] **RT-2 No single-passenger trains**: ≥2 independent fix-verifications aboard, OR the fire is the keystone attempt itself with the full batch aboard (including any CP-2-collapsed passengers per §2.1a-3, named in the manifest).
- [ ] **RT-3 Converged-env exploitation FIRST**: enumerate what the current best env can still verify (cutover re-fire via runner-SA trigger, UAT rows, Agenity). Fresh fire only for what structurally requires fresh bootstrap. If the enumeration returns empty (no converged env), record `CP-2-COLLAPSED` in the manifest per §2.1a-3.
- [ ] **RT-4 Harness-first**: any cutover-step fix aboard has a CP-1 harness case (or at minimum a `cutover-contract.sh` case) merged BEFORE the fire — authored from the spec, not the post-mortem.
- [ ] **RT-5 No mid-prov merges** to catalyst-api/bootstrap paths while a prov is in flight (`feedback_never_merge_catalyst_api_prs_right_before_firing_a_prov.md`).
- [ ] **RT-6 Live-patch lockstep**: any live patch on a running env becomes a merged PR **within the same session** (`feedback_every_live_patch_must_become_a_merged_pr_immediately.md`). A live patch without a durable twin is a defect.
- [ ] **RT-7 Never wipe a converged env** while it retains verification value (STONE, hw218/hw241 lessons). Wipe gate: UAT evidence extracted + train manifest for the successor exists + no in-flight verification. Never delete pods on RWO-EVS to "force" anything (`feedback_never_restart_sovereign_catalyst_api_rwo_evs_pvc.md`).
- [ ] **RT-8 Cadence cap**: max 2 fires/day (07-10's five same-day resets is the anti-pattern). Encode in `docs/RUNBOOKS.md`.
- [ ] **RT-9 Debug-before-wipe** (founder #3132): a FAILED env's cloud-init log is fetched (`GET /api/v1/deployments/{id}/cloudinit-log`) and its diagnostic value extracted before any wipe. Post-CP-0, a 404 here is itself a P0 defect, not a shrug.
- [ ] **RT-10 Walk-before-cutover-fire (NEW, §2.1a)**: a cutover re-fire on a converged env is treated as potentially env-destroying. It requires (a) the env NAMED in a train manifest, (b) all walkable UAT evidence on that env extracted and committed first (`LANE-B-EXTRACTED: <SHA>` line in the manifest), (c) confirmation the target is not on the §5.0 protect-list. Extends RT-7/RT-9 discipline from wipes to cutover triggers.
- [ ] **RT-11 Mid-cutover merge-hold (hw250 2026-07-14, #5051)**: from the moment step-03 (harbor-prewarm) starts until step-08's deny-egress hold completes, HOLD every merge that publishes a chart or image the Sovereign consumes (Blueprint Release, Build & Deploy Catalyst). A mid-cutover publish advances the HR/pod-spec versions PAST what step-03 mirrored — step-06 Phase-3a and step-07's #4996 image-warmed gate then fail-closed on the version gap (bp-catalyst-platform:1.4.1111 chart + catalyst-api:e960e04 image both hit this live on hw250). Recovery when it happens anyway: `skopeo copy` the exact missing chart/image (ghcr → `registry.<fqdn>/openova-io/...`, `--all` for images per #4975) and let the runner's re-POST retry the step. RT-5's mid-prov rule, generalized to mid-cutover.

**Runner-wedge recovery (hw250 2026-07-14, #5051 — keep next to RT-10/RT-11):** NEVER delete a cutover step Job out-of-band; the runner's in-memory attempt lock survives the deletion (every re-POST returns 409 `cutover-in-progress`, no reset endpoint, no catalyst-api restart allowed on RWO-EVS). If it happens anyway: create a **same-named stub Job** (`backoffLimit: 0`, one container, `exit 1`) — the runner's watch sees the Failed condition, marks `failedStep`, releases the lock, and the next re-POST starts a fresh attempt from the currently-installed chart. Proven live on hw250.

---

## 5. Janitor / hygiene protocol (enforceable pre-flight gate)

### 5.0 Never-touch protect-list (durable, named — commit VERBATIM into `docs/RUNBOOKS.md` janitor chapter and keep here)

Production was deleted TWICE by automation (#4614, #4675). The protect-list therefore lives on the same durable, repo-tracked surface as the quota table — never only in `~/.claude` memory or code constants:

| Resource | Identity | Rule |
|---|---|---|
| Bastion node | `bastion-openova`, EIP `212.72.24.20` | NEVER wipe/scale/modify without explicit founder say-so (the one founder-protected Huawei resource) |
| The single live Sovereign | **exactly ONE deployment may exist at any time** (founder verbatim, 2026-07-15, #5111: *"You are allowed to create 1 environment at a time and that is the exact definition of flight checklist"*); as of 2026-09-02T15:16:10Z: **hw307** (dep `9a1f230f320d7ff9`, ready + stability watch)| It IS production. NEVER an in-band reclaim/janitor victim, NEVER wiped mid-cycle. It is wiped ONLY as the explicit, verified wipe-before-fire step of the next prov cycle — and a fire while it still exists is itself the violation (#4614/#4675 were both dual-env accidents; the hw240+hw255 coexistence of 2026-07-15 was the same class) |
| Any Sovereign serving a real Organization / shared infra the platform did not create | per live inventory | protect-by-default (`feedback_goal_first_reprov_walk_incrementally_never_infra_delete_on_ci.md`) |

Maintenance rule: when the live env changes (wipe→fire cycle completes), updating this table (here + RUNBOOKS.md) is part of the cycle checklist. There is NO standing multi-env protect-list — a second "protected coexisting Sovereign" entry (the former hw240 row) is definitionally a one-env-rule violation. The W1 code protect-set (`provisioner.go`) **seeds from this repo-tracked list** and cross-checks live cloud inventory (Huawei ECS/VPC API) — never the in-memory deployments store alone.

### 5.1 The kom4dc numbers (codify in `docs/RUNBOOKS.md`, sourced from memory + `docs/runbooks/preflight-sovereign-provision.md` #4485 — promote that file into the canonical read path)

| Resource | Limit | Consumption | Rule |
|---|---|---|---|
| VPC | **5 total** | **2 per 2-region prov** | ≥2 free before fire; at 3+ used with a live prod present, wipe-first is MANDATORY |
| EVS | **400 volumes** | hw244 wedged at 332 (#5028: 413 VolumeLimitExceeded) | ≥100 headroom before fire |
| EIP | pool-limited | shared with any coexisting env | wipe old env BEFORE fire (hw182 lesson) |
| Wipe-release lag | **~15 min** | quota frees AFTER wipe returns | poll-until-headroom, never fire on assumed headroom (hw96/97) |

### 5.2 Mechanical enforcement (this closes Cause 4)

The `fire()` pre-flight gate as a decision tree — protect-list first, then refuse-don't-reclaim, then quota headroom with the wipe-release-lag poll, then the grep-auditable evidence line (the wipe endpoint carries its own extra gate, §5.2 item 5):

```mermaid
flowchart TD
  FIRE["fire() called → prov-preflight.sh (hard exit-gate, auto-COOK)"] --> PL{"fire/wipe target on the §5.0 protect-list?<br/>bastion · the single live Sovereign · real-Org / shared infra"}
  PL -->|"yes"| REFUSE1(["REFUSE — protected resource, named error"])
  PL -->|"no"| RECLAIM{"over-quota AND a non-wiped deployment exists?"}
  RECLAIM -->|"yes"| REFUSE2(["REFUSE the fire — reclaim is NEVER in-band at fire time (#4675)"])
  RECLAIM -->|"no"| QUOTA{"VPC ≥2 free · EVS ≥100 headroom · EIP free?"}
  QUOTA -->|"no"| POLL["poll-until-headroom (≤20 min — quota frees ~15 min AFTER wipe returns)"]
  POLL --> QUOTA
  QUOTA -->|"yes"| EVID["write PRE-FLIGHT PASS vpc=X/5 evs=Y/400 eip=Z line to the session log"]
  EVID --> GO(["POST /sovereign/api/v1/deployments"])
```

1. **Wire the gate**: `scripts/sovereign-lifecycle.sh fire()` execs `scripts/prov-preflight.sh` as a hard exit-gate (auto-derive COOK via the existing `_tok()` path — kill the setup-friction excuse). A CI check (`check-no-nodeports.sh` pattern) asserts the wiring never regresses.
2. **Extend the preflight**: VPC-count, EVS-count, EIP-free checks + a 20-min poll-until-headroom loop codifying the wipe-release lag + a protect-list check (refuse if the fire/wipe target matches §5.0).
3. **Server-side twins**: `EVSQuotaHook` + `EIPQuotaHook` beside `VPCQuotaHook` in `provisioner.go` — unskippable even when a session bypasses the script.
4. **Refuse, don't reclaim** (Cause 3): flip `provisioner.go:1997-2021` — when over-quota AND any non-wiped deployment exists, **REFUSE the fire** with a named error; destructive reclaim is never in-band at fire time. Protect-set seeds from the §5.0 repo-tracked list AND cross-checks **live cloud inventory** (Huawei ECS/VPC API), never the in-memory deployments store alone (#4675: false-empty store = production deleted). Close #4675 with this.
5. **Wipe gate**: `POST /deployments/{id}/wipe` additionally requires UAT-evidence-extracted OR another-converged-env-exists proof (beyond the existing `wipeMinLifeProtection`).
6. **Pre-fire evidence line** in the session log: `PRE-FLIGHT PASS vpc=X/5 evs=Y/400 eip=Z free` — its absence in `docs/sessions/` on any fire is a protocol violation (grep-auditable; today's count: zero hits, ~20 fires).
7. **Mothership image-path gate** (check 7, #6778): `prov-preflight.sh` refuses to fire unless every image a fresh Sovereign pulls resolves tag -> index -> `linux/amd64` child -> config blob along the path the NODE uses — the `registries.yaml` mirror table parsed from `infra/providers/huawei/main.tf` (the parent's public name, over `https` and with the check of its certificate, the same on every cloud) — with the image set built from the repo, or, with `PREFLIGHT_RELEASE=<candidate id>`, read from the list signed with that candidate, which is refused when its signature or its release does not fit (`scripts/check-mothership-proxy-image-path.sh`). Quota headroom and health endpoints say nothing about a damaged proxy-cache entry: hw306 and hw307 (2026-09-02) were fired on 13/13 green while the CNPG child manifest was 404. Since SOV-132 a node has no public fallback (`--disable-default-registry-endpoint`), so every miss FAILS, and the walk reads every layer by HEAD with the node's own robot login (2026-11-20: a list built from chart defaults, no layer read and an anonymous read had passed 93 images while 36 were missing from the list, 25 cache entries were damaged and two first-party pins were absent from the origin). The list is what a fresh install applies — every kit release with the kit's values, the raw manifests of `clusters/_template` with their `images:` overrides, k3s's own images, the Phase-0 pulls — and a blob not cached yet is re-read for up to 10 minutes. A DAMAGED CACHE ENTRY is repaired registry-side (SOV-162), a first-party image MISSING AT THE ORIGIN is warmed for the ref (`warmup-bastion-harbor.yaml`, by hand); the cut checks the same first-party list (check 5 of `scripts/check-train-coherent.sh`). Evidence line: `IMAGE-PATH PASS <n> images resolved through the origin (index+child+config+layers)`, written next to `PRE-FLIGHT PASS`; a red result is fixed by purging the cache entry as Harbor admin, never by firing anyway.

---

## 6. Perfect-ticket template (distilled from #3370 — 24/25 gold standard)

The Issue template is `.github/ISSUE_TEMPLATE/dispatch.md`. The ticket of a work package is `docs/ledger/plan/tickets/<ID>.md`: these 11 fields and the fields 12 to 21 of section 11. `scripts/ticket-lint.py` checks every ticket, and `python3 scripts/plan.py validate` runs it on every pull request.

**Mandatory fields for every sub-agent dispatch ticket:**

1. **Supersede banner** — "This body is the complete spec and supersedes all prior comments. Any deviation, invention, or special-casing fails the ticket."
2. **End goal** — one paragraph, the operator-visible outcome.
3. **The model (the law)** — numbered invariants the implementation must satisfy; includes explicit **deletion mandates** for rejected prior art.
4. **Measured current state** — live command outputs with env + date (`kubectl get ... → 0`), naming each violation to fix.
5. **Exact target state** — a table the founder can diff reality against.
6. **Mechanism / code-paths-to-cite** — exact files the implementer must read and cite BEFORE writing (e.g. `core/controllers/application/internal/render/fanout.go`); "decide FROM CODE, not from imagination."
7. **History / MUST-PRESERVE** — prior PRs to build on vs delete; the precise failure class this ticket exists to kill; MUST-PRESERVE constraints (orchestrator owns regressions — `feedback_orchestrator_owns_regressions_convey_no_regress_principle.md`).
8. **Access runbook** — env, kubeconfig path, credential locations (PVC `catalyst-api-deployments` paths), console URLs. A dispatched agent asks for nothing.
9. **Execution constraints** — worktree isolation, commit identity (`-c user.name=hatiyildiz -c user.email=269457768+hatiyildiz@users.noreply.github.com`), `Refs #N` never `Closes`, lockstep gates (chart bump + blueprint.yaml + pin-sync-audit + `go test -race`), merge policy.
10. **DoD — ALL boxes binary and founder-walkable**, each with its evidence artifact (screenshot / kubectl output / HTTP code) and where it commits (`docs/sessions/<date>/evidence/` + `docs/ledger/UAT.md` link).
11. **Explicitly excluded** — scope fence with follow-on pointers.

A dispatch instrument is authored BEFORE work starts; a ticket filed after the fact is a defect-record, not a dispatch instrument, and the labeler refuses `status/in-progress` without a checkable DoD section:

```mermaid
flowchart TD
  Q{"authored BEFORE work starts?"}
  Q -->|"no — filed &lt;60m before its own fix PR"| CHANGELOG["defect-record (#5012 consolidated pattern)<br/>NOT granted dispatch-template authority"]
  Q -->|"yes"| FIELDS["11 mandatory fields:<br/>1 supersede banner · 2 end goal · 3 the model/law · 4 measured state<br/>5 target state · 6 code-paths-to-cite · 7 history/MUST-PRESERVE<br/>8 access runbook · 9 execution constraints · 10 binary DoD · 11 excluded"]
  FIELDS --> GATE{"labeler: has a checkable DoD section?"}
  GATE -->|"no"| REFUSED(["status/in-progress refused"])
  GATE -->|"yes"| DISPATCH["sub-agent dispatched — asks for nothing"]
  DISPATCH --> DOD["each DoD box binary + founder-walkable,<br/>evidence → docs/sessions/&lt;date&gt;/evidence/ + UAT link"]
```

**Anti-changelog rule (Cause 10)**: a ticket filed <60m before its own fix PR is a **defect-record**, not a dispatch instrument — for same-sitting fixes use the consolidated one-issue-per-symptom-wave pattern (#5012), and never grant such records the dispatch template's authority. Dispatch instruments are written BEFORE work starts, by definition.

---

## 7. MODEL-CONTINUITY — which context lives on which durable surface

**Rule zero**: any knowledge load-bearing for more than one session MUST live on a repo-tracked surface. Private auto-memory is a cache, never the system of record — it is invisible to peers, fresh containers, sub-agents, CI, and any non-Fable model (Cause 8: six lesson classes were VIOLATED AGAIN from memory-only storage). **Rule zero applies to enforcement scripts too**: a gate that lives at `/home/openova/bin/` is destroyed with the host and invisible to a fresh container — load-bearing scripts move into `scripts/` with, at most, a thin host-cron wrapper exec'ing the repo copy.

| Surface | What lives there | Enforcement reach |
|---|---|---|
| `CLAUDE.md` (repo) | Repo structure, terminology pointers, platform-specific hard rules (NodePorts, autonomy, domains canon), the read-order list | Every session, every model, every peer |
| `.claude/` (repo-tracked, NEW) | The generic engineering rules currently dangling as §-references (§0/§3/§5/§9/§11/§13) — chepherd's regeneration of `~/.claude/CLAUDE.md` clobbered the user-global anchor; a repo-tracked file cannot be destroyed by respawn | Every session in this repo |
| `docs/PROTOCOL.md` (this doc) | Release-train (incl. RT-10), janitor gates + §5.0 protect-list, Step-0 re-verification rule, dispatch template pointer, parallel-lanes map, founder-gated register | Read-order item; referenced by TRACKER.md |
| `docs/PRINCIPLES.md` | STONE principles verbatim (release-train, never-wipe-converged, merged≠deployed≠verified, live-patch twins) + the repo-wide-enumeration-first rule (Cause 5) | Canonical doc #5 in the mandated read order |
| `docs/RUNBOOKS.md` | Huawei/kom4dc pre-flight chapter with the §5.1 quota table AND the §5.0 named protect-list (promote `docs/runbooks/preflight-sovereign-provision.md` content); cutover-FIRST prov sequence; converged re-fire runbook (incl. RT-10 walk-first gate); 2-fires/day cap | Canonical doc #6 |
| `docs/STATUS.md` / `docs/DOD.md` | Re-stamped to hw24x/hw25x truth: Huawei kom4dc substrate, 11-step cutover, Sandbox-Pillar-4 scope removal | Canonical docs #2/#4 |
| `docs/adr/` | ADR-0014: sovereign-ref canon amending ADR-0012 — "deny-egress hold is the sovereignty proof; containerd redirect is the mechanism; lint rejects only refs outside HOST_PROJECT_MAP" (#5038's ruling; 0013 is now the cross-org-denial-shape decision). The 11-step chain superseding ADR-0002's 8-Job spec is recorded via a Status note on ADR-0002 (body immutable) + STATUS.md §2.2, NOT a new ADR | Immutable, additive |
| `docs/ledger/plan.yaml` | The transition plan as data: every work package with its dependencies, allowed paths, precondition, acceptance commands and size; the lanes, limits and locks. `docs/ledger/TRACKER.md` is rendered from it by `python3 scripts/plan.py render` | `python3 scripts/plan.py validate` on every pull request (`tree-guards.yaml`), which judges the rows made from issues under `docs/ledger/plan/issues/` by the same rules; the three checks of `work-package.yaml` judge each work package by its entry |
| `docs/ledger/gates.yaml` | The gate manifest: every gate check, its state (`not-built`, `expected-fail`, `required`), where it runs and the package that delivers it. A state only moves forward (ADR-0022) | `python3 scripts/acceptance-gate.py validate` on every pull request (`pull-request-guards.yaml`) |
| `docs/ledger/stability.yaml` (added by FND-040) | Every surface with its paths and its class (`stable`, `settling`, `thrashing`, `frozen`) | The frozen-path check of FND-040 |
| `docs/ledger/UAT.md` + `TRUST.md` | Per-row walk stamps with triggering-merge SHA (surface-aware on MERGE-triggered restamps only — §8/C6; fire-triggered full flush per founder canon unless F2 granted); per-fix proof stays attached to ISSUES so it survives env death | Cron + walk agents |
| `.github/` (CI + templates) | The mechanical gates: cutover harness workflow, `lint-cloudinit.sh`, widened `check-kyverno-proxy-images.sh`, close-evidence Action, preflight-wiring regression check, `ISSUE_TEMPLATE/dispatch.md` + labeler | Model-independent — enforces even on a zero-context session |
| `~/.claude/skills/` | Procedures, not facts. The `/close` skill now runs `gh issue close` for verified items (the agent owns the full close cycle) — the only-the-user-closes rule was repealed 2026-06-05 and the skill was updated to match | Session-local; must never contradict repo canon |
| `~/.claude/projects/.../memory/` | Session heuristics, live-env quirks, in-flight investigation state. On writing any rule-shaped memory: same session must open the PR moving it to its repo surface above | Fable-session-local ONLY |

**Continuity test**: a fresh Opus container with ONLY the repo checkout must be able to (a) recite the STONE principles, (b) run the pre-flight gate, (c) produce a #3370-grade ticket from the template, (d) know the 6-step cutover is the spec, (e) re-derive live state via Step 0 (§1.0) instead of trusting the snapshot table, and (f) find the disposition of any in-flight branch in `docs/sessions/*/wip-disposition.md`. If any of those requires auto-memory, the mapping is broken — file it as a canon defect.

---

## 8. Counter-measures — one per confirmed cause, each pinned to an enforcement surface

| # | Cause | Counter-measure | Enforcement surface |
|---|---|---|---|
| C1 | One-defect-per-prov treadmill | Offline Job-execution harness in CI (CP-1), seeded from `cutover-contract.sh`; cutover-FIRST prov sequence; weekly rework% row whose 2-week breach forces a harness/ADR cycle | `.github/workflows/cutover-harness.yaml` + `docs/RUNBOOKS.md` + `docs/ledger/TRACKER.md` |
| C2 | Forensic-blind single-shot bootstrap | ONE class-fix PR closing #4752+#5042: rt-retry all network-dependent runcmd stages (`cloudinit-control-plane.tftpl:1579/:1584` + peers), FAILED sentinels, "flux never installed" terminal state, PUT-gate decoupling (`cloudinit_log.go:58-62`), until-loop uploader (`huawei/main.tf`), `scripts/lint-cloudinit.sh` CI rule | `infra/providers/_shared/cloudinit-control-plane.tftpl` + `.github/` CI |
| C3 | Self-inflicted substrate destruction | Refuse-fire-over-reclaim in `provisioner.go:1997-2021`; protect-set seeds from the §5.0 **repo-tracked named protect-list** and cross-checks **live cloud inventory**, never the in-memory store alone (closes #4675); converged-env wipe gate on the wipe endpoint; protect-by-default regression tests extending `reclaim_protect_4614_test.go` | `docs/RUNBOOKS.md` §protect-list + `products/catalyst/bootstrap/api/internal/provisioner/provisioner.go` + required CI check on janitor/reclaim/wipe paths |
| C4 | Unenforced hygiene gates | `fire()` execs `prov-preflight.sh` as hard exit-gate (auto-COOK); VPC/EVS/EIP checks + 20-min headroom poll + protect-list check; `EVSQuotaHook`/`EIPQuotaHook` server-side twins; CI wiring-regression check | `scripts/sovereign-lifecycle.sh` + `provisioner.go` + `.github/` CI |
| C5 | Registry-pivot whack-a-mole | ADR-0014 sovereign-ref canon (amending ADR-0012); `check-kyverno-proxy-images.sh` widened to render EVERY chart in `platform/`+`products/`, fail-closed at PR time (the curated-4-chart list hid ~11 violators behind `allowExistingViolations:true`); 2-consecutive-fire recurrence of any symptom class mandates repo-wide-enumeration-first (#5010 pattern); W7 disposes of the orphaned registry-pivot WIP branch | `docs/adr/0014-*.md` + `scripts/check-kyverno-proxy-images.sh` (required check) + `docs/PRINCIPLES.md` |
| C6 | Evidence-destruction loop | **Scoped to MERGE-triggered restamps ONLY**: surface-aware `reset-uat.py` restamp path + cron — on a chart/dir merge, flush/flip ONLY rows whose owning surface appears in the merged diff (allowlist map), stamping the triggering merge SHA (kills the SSO-restamp over-flip class, `feedback_dispatch_file_editing_agents_in_worktree_and_sso_restamp_overflips.md`). **FIRE-triggered resets remain FULL FLUSH** per the founder's 2026-06-08 RESET-UAT-ON-FIRE rule + `each_new_env_flushes_all_evidence` — this plan does NOT override that canon; the honest consequence is that C6 only *narrows* (not breaks) the evidence-destruction loop, and the remaining levers are (a) per-fix proof attached to ISSUES surviving env death, (b) the ≤2 fires/day cap, (c) release-train batching reducing fire count, (d) RT-10 extraction-before-refire. If full loop-breakage is wanted, that is **F2 in the founder-gated register (§1.3)** — escalated via Lane C, never self-granted. | `scripts/reset-uat.py` + restamp cron + `docs/RUNBOOKS.md` + §1.3 F2 |
| C7 | Closure theater | GitHub Action on issue-close: re-open + label any close whose final comment lacks live evidence (URL/HTTP code, kubectl output, or UAT row stamp dated AFTER the fix's deploy-bump commit); hard-reject the phrase "Live-proof deferred"; re-open #4961/#4973/#4975 now; **W5 one-time audit sweep over BOTH historical mass-close batches (~75 issues) classifying each as evidence-backed / re-open / walk-debt (§2.3)**; rescope the gate denominator via repo-tracked `docs/ledger/gates.yaml` + `scripts/refresh-dod-dashboard.sh` (moved into the repo — the host-local copy at `/home/openova/bin/` is retired to a thin exec-wrapper) | `.github/workflows/close-evidence-gate.yaml` + `scripts/refresh-dod-dashboard.sh` + `docs/ledger/gates.yaml` + `docs/sessions/<date>/close-audit.md` |
| C8 | Memory-only enforcement | The operating-canon commit (§7 table): STONE→PRINCIPLES.md, quota table + protect-list→RUNBOOKS.md, ADR-0014 sovereign-ref canon + the ADR-0002 supersede Status note, STATUS/DOD re-stamp, repo-tracked `.claude/` rules file, repo-tracked dashboard script + gates.yaml, `/close` skill fix | The 7 canonical docs + `docs/adr/` + `.claude/` + `scripts/` — all in the mandated read order |
| C9 | False serialization | Parallel-lanes block (§3) encoded in `docs/ledger/TRACKER.md`; **Agenity walk anchored to ANY converged env, keystone re-affirmation only (§2.2, D2)**; standing 48h-age escalation for founder-gated items via `chepherd.alert_human`; retire the retrospective's "#4788 never shipped" error (PR #4789 merged 07-05) and move those rows to the walk-debt lane | `docs/ledger/TRACKER.md` (cron-rendered, dashboard-visible) |
| C10 | Ticket-as-changelog | `.github/ISSUE_TEMPLATE/dispatch.md` (§6 anatomy) + labeler rule blocking `status/in-progress` without a binary DoD section; sanctioned #5012-style consolidated defect-records for same-sitting fixes | `.github/ISSUE_TEMPLATE/` + labeler workflow |

---

## 9. Evidence-gated Definition of Done per deliverable

**Universal rule**: done = operator-walked live evidence. PR merge is never done. Agent reports are CLAIMS — the orchestrator re-queries live state before propagating any "done". **This rule binds the intermediate CP milestones exactly as it binds D1–D4** — "CP-N done" without its §9.0 artifact is the merge-as-verification pattern C7 forbids.

The issue lifecycle that enforces it: a merge only reaches `status/uat`, and the C7 gate bounces any close whose final comment lacks live evidence back to `status/in-progress`:

```mermaid
stateDiagram-v2
  state "status/in-progress" as IP
  state "status/uat" as UAT
  state "status/completed" as DONE
  [*] --> IP: gh issue + branch (BEFORE any code)
  IP --> UAT: PR merged — Refs #N, never Closes
  UAT --> DONE: live-evidence close comment lands on the issue
  UAT --> IP: C7 gate — final comment lacks live evidence, re-open + label
  DONE --> [*]: agent runs gh issue close (owns the full cycle)
  note right of DONE
    Evidence = URL/HTTP code, kubectl output,
    or a UAT stamp dated AFTER the deploy-bump commit.
    PR merge is never done; agent reports are CLAIMS.
  end note
```

### 9.0 Milestone evidence gates (CP-0 / CP-1 / CP-2) — NEW

**CP-0 done** requires ONE of:
- [ ] Retry/sentinel machinery observed firing in a **live cloud-init log** from a real prov (log excerpt showing a retried stage or a FAILED sentinel + successful final log push, committed to `docs/sessions/<date>/evidence/`), OR
- [ ] A **harness-injected failure**: CI/kind run that severs the network mid-flux-install and demonstrates (a) the retry loop re-attempting, (b) the "flux never installed" terminal state surfacing in phase1-watch, (c) the failure-trap log push completing — run output committed.
- [ ] Plus: `scripts/lint-cloudinit.sh` CI rule demonstrated red on a synthetic un-retried runcmd item (CI run link).

**CP-1 done** requires:
- [ ] The harness workflow green in CI executing the actual step Jobs (not render-only), AND
- [ ] At least one **historical defect reproduced red-then-green** (e.g. a step-08 deny-egress or lint case from the hw242/hw246 stack) — proving the harness detects the class it exists for. CI run links committed to `docs/sessions/<date>/`.

**CP-2 done** requires:
- [ ] The RT-10 preconditions met and recorded (named env, `LANE-B-EXTRACTED: <SHA>` in the train manifest).
- [ ] The cutover chain progressing **past the previous hw246 failure point**: the step-08 lint Job `Completed` (`kubectl -n catalyst get job <step-08-job> -o yaml` excerpt) + the lint log excerpt showing redirect-aware acceptance under #5038's ruling, committed to `docs/sessions/<date>/evidence/`.
- [ ] CM `self-sovereign-cutover-status` output committed (whatever terminal state is reached — even a NEW later-step defect is CP-2 SUCCESS for #5038's purposes; file the new defect as a harness case + fix PR per RT-4).
- [ ] If CP-2 collapsed per §2.1a-3: the manifest's `CP-2-COLLAPSED` record + the mandatory CP-1 harness case covering the step-08 lint path stand in as the pre-fire proof — and #5038's live proof then rides D1's evidence.

### D1 — Keystone: cutoverComplete=true, zero-touch, fresh 2-region kom4dc
- [ ] Train manifest (§4 RT-1) committed pre-fire; `PRE-FLIGHT PASS vpc/evs/eip` line in the session log.
- [ ] Zero human interventions between `POST /deployments` and `cutoverComplete=true` — the session transcript is the proof of zero-touch.
- [ ] All 11 step Jobs Completed: `kubectl -n catalyst get jobs -l app.kubernetes.io/part-of=self-sovereign-cutover` output committed.
- [ ] Deny-egress hold: CCNP manifest + timestamps proving ≥10 min hold + cluster-green during hold (`kubectl get hr,kustomizations -A` all Ready inside the window).
- [ ] `kubectl -n catalyst get cm self-sovereign-cutover-status -o yaml` showing `cutoverComplete: "true"`, committed to `docs/sessions/<date>/evidence/`.
- [ ] Post-hold: one Flux reconcile served exclusively from local Gitea+Harbor (source-controller logs excerpt).
- [ ] Issues in the fix train closed ONLY with this evidence linked (C7 gate enforces).

### D2 — Agenity on a converged environment + app provisioning through Agenity with MCP
- [ ] Durable per-Sovereign Anthropic credential registered (founder-provided A1; 48h escalation active until landed).
- [ ] `bp-agenity` installed per-Org on **any converged env** (the keystone env if it exists, otherwise the best surviving converged env — §2.2; the walk NEVER waits on the cutover retry loop); HR Ready output committed.
- [ ] Live walk: chat responds (screenshot + wire capture); MCP tool call visibly executes (tool-call payload in evidence).
- [ ] **An application provisioned end-to-end THROUGH Agenity**: the conversation, the resulting Application CR (`kubectl get applications.apps.openova.io -A`), and the app's HTTP 200 at its Application URL (`<orgslug>.omani.homes` canon — never openova.io) — screenshots + wire capture.
- [ ] Evidence from a non-keystone converged env is FULL credit for this deliverable; once the keystone env exists, a re-affirmation walk (A4) re-stamps it there — a walk, not a gate.
- [ ] #4111/#4277 closed with this evidence on the issues themselves.

### D3 — UAT ledger walked green
- [ ] Every ☐/⏳ row stamped from a live walk on the keystone env — or on a surviving converged env for rows whose owning surface has not changed since their last green (the C6 surface-aware rule, which governs **merge-triggered** restamps) — each stamp carrying env + date + evidence link.
- [ ] Count includes ALL row-ID formats (numeric + R#/G# — `feedback_uat_count_all_row_id_formats_not_just_numeric.md`).
- [ ] Zero rows evidenced from a wiped env: fire-triggered resets remain FULL FLUSH per founder canon (§1.3 F2 is the only path to changing that), and `reset-uat.py` runs before every fire. Superseded rows (99–107, 17) per founder verdict.
- [ ] `docs/ledger/TRUST.md` surfaces flipped VERIFIED-PASS by the read-only walk agent, never by the fix author.

### D4 — Protocol adoption itself (this document)
- [ ] All §8 enforcement surfaces merged AND demonstrated firing once (e.g. close-evidence Action re-opens a test close; preflight gate refuses a synthetic over-quota fire in CI; dashboard renders from repo-tracked `scripts/refresh-dod-dashboard.sh` + `gates.yaml`).
- [ ] W5 close-audit table committed with all ~75 historical closes classified; every (b)-class issue re-opened; walk-debt rows visible in Lane B's list.
- [ ] W7 wip-disposition table committed; `fix/4973-4975-4961-comprehensive-registry-pivot` deleted (local + origin) with every substantive commit accounted for.
- [ ] The §7 continuity test (a)–(f) passes on a fresh zero-memory session.
- [ ] `docs/ledger/TRACKER.md` renders the lanes + rework% row + founder-gated-age column (A1, F2); the false "41/41 = 100%" banner is gone; §5.0 protect-list present in RUNBOOKS.md.

---

*Precision notes carried from adversarial verification, to prevent re-deriving errors: #4788's fix shipped as PR #4789 (07-05) — walk-debt, not code-debt. #4675's second victim was production omantel.biz (dep 2c3f7c34), not hw204. Wipe-side EVS drain/backstop already landed (PRs #4678, #5029) — the missing pieces are fire-side. hw242's step-08 death was a mixed netpol+registry stack. The contract script is 52 cases on main. "One defect per fire" is the median, not a law — which is exactly why the harness (C1) beats another fire. The §1.2 snapshot drifts within days (three checkout moves observed 07-12→07-14) — which is why Step 0 (§1.0) is mandatory, not advisory.*

---

## 10. 🗿 STONE — the completion measurement is FROZEN (founder, 2026-08-02)

Founder verbatim: *"You cannot keep chaning measurement!!!! When ever i ask you must usr the 100 same measurement approch. Carve this on stone."*

Every completion-percentage report to the founder computes EXACTLY this, in this order — never a new formula, denominator, or differently-derived headline:

1. **Source**: `origin/main:docs/ledger/UAT.md`, ALL row-ID formats (numeric/R#/G#), verdict read from the STATUS column only (`scripts/uat-tally.py` semantics).
2. **Carry-forward is ALWAYS applied**: every ☐ row inherits its most recent non-☐ verdict from the ledger's git history (walking back through resets and mechanical flips until a real verdict is found). A newer stricter verdict is never overridden by an older greener one; the raw flushed number is never the headline.
3. **THE headline number** = carry-forward ✅ / (total − ⛔ − N/A). One number, one formula.
4. **Format 1**: the fixed per-EPIC family table (Console/UI/Cloud-view · Multi-region/DR · Sovereignty-Cutover · Marketplace+Funnel · Robustness/Ops · Governance · SSO/Auth · Agentic · Overall) with columns tot/✅/⚠️/◑/☐/❌/⛔/pct/what-is-still-wrong.
5. **Format 2**: durable Δ vs the stored baseline (memory `project_completion_matrix_canonical_format.md`), artifact-per-cell — the durable score moves ONLY on walk evidence, never mid-conversation, never in response to pressure in either direction.
6. No other percentage (raw-flushed %, half-credit %, structural %) is ever presented as the completion number.

Why: across July the founder was shown raw-flushed, pct-formula, durable, and carry-forward numbers in different sessions — each defined, but the headline appeared to jump (91→57) without the product changing. One frozen measurement ends that.

---

## 11. Execution by a less capable model

This section is the procedure for every work package of `docs/ledger/plan.yaml`. ADR-0022 records the decision behind it. It extends sections 3, 4, 6 and 7 and does not replace them. Where this section and a ticket differ, the ticket is followed: it is the more exact text.

### 11.1 Roles

- **Architect.** Writes the plan file, the gate manifest, the tickets and their GitHub Issues. Makes every design decision. Starts every executor session, reviews every pull request, merges it and closes its Issue. Amends a ticket that was reported wrong. Never hands out a ticket that `scripts/ticket-lint.py` refuses.
- **Executor.** Does the one ticket that the architect named, literally, in one session, and opens one pull request. Makes no design decision. Never merges. Never reads a repository other than this one.
- **Lane GATE.** The only lane that fires, wipes or runs the release train. It is read-only towards product code: it never ships a change to make its own run pass.

### 11.2 The ticket

The ticket `docs/ledger/plan/tickets/<ID>.md` is the complete instruction for one work package. Its parts, in order:

1. A front matter with the lines `id`, `ticket_rev`, `plan_commit`, `lane`, `type` and `size`, then the title line `# <ID> — <title>`.
2. `## In plain words`: the problem today, what changes, and two to seven sentences that a person can check when the work is done. No code. The GitHub Issue of the package starts with the same text; its form is `.github/ISSUE_TEMPLATE/dispatch.md`.
3. The rules of conduct of section 11.6, word for word.
4. The 21 fields: the 11 fields of section 6, then 12 Precondition, 13 Pre-flight checks, 14 Allowed paths, 15 Forbidden paths, 16 Steps, 17 Stop conditions, 18 Acceptance checks, 19 Rollback, 20 Locks, gate check, budget, 21 Return format.
5. `## If this ticket is wrong`: the procedure of section 11.5.

Field 12 equals the `precondition` of the package in the plan file, field 14 its `touches`, field 18 its `acceptance`, and the ticket's `ticket_rev` the plan's. `scripts/ticket-lint.py` checks the form and these equalities; its rules are printed at its head. `python3 scripts/plan.py validate` runs it over every ticket on every pull request.

### 11.3 One session, one ticket

1. The architect starts one session for one named ticket, in a clean checkout.
2. The executor creates the branch `wp/<ID>` from `origin/main` and pushes it. That push is the claim. `python3 scripts/plan.py claim-check <ID>` must print `keep`.
3. It runs the precondition and every pre-flight command and compares each output with the ticket.
4. It does the work steps of field 16 in order, and changes only the paths of field 14.
5. It runs `python3 scripts/plan.py accept --id <ID>` to find mistakes early. That output is not evidence.
6. It adds the marker file `docs/ledger/plan/done/<ID>.yaml`, makes one commit, runs the scope fence with `python3 scripts/plan.py check-pr`, pushes, and opens one pull request whose body ends with `Work-Package: <ID>`.
7. It waits with `python3 scripts/plan.py checks --pr <pr> --wait`. A pending check is not green. When every check has finished green it says so on the pull request, reports, and stops.
8. The architect reviews the pull request, merges it as one squash commit, closes the Issue and starts the next session.

The checks `work-package / scope`, `work-package / precondition` and `work-package / acceptance` (workflow `work-package.yaml`) judge every work package by its entry in the plan file on `main`. Evidence is a CI record or a gate record. Output in a terminal is not evidence.

### 11.4 Lanes, limits and locks

A lane is a queue of packages. The plan file assigns each package one lane. Where two rows match a file, the longer path wins.

| Lane | Trees | Notes |
|---|---|---|
| GATE | `tests/acceptance/**`, `scripts/acceptance*`, `docs/ledger/acceptance/**`, the gate and train workflows | The only lane that fires, wipes or runs a train. Holds the resource `env`. |
| RAILS | `.github/**`, `scripts/**` (the rest), `docs/ledger/plan/**` | Never ships product code. |
| SUBSTRATE | `infra/**`, `clusters/_template/**` | Serial. Other lanes queue their edits here. |
| CONTROL | `products/catalyst/bootstrap/api/**`, `core/controllers/**`, `core/services/**`, `core/cmd/**`, `products/chargeback/cmd/**`, `products/chargeback/internal/**`, `products/chargeback/docrender/**`, `products/openova-mcp/**`, `products/ops-records/**`, `products/vm-migration/**` without its chart | At most one open package on the billing engine's code (lock `billing-engine`). |
| CHARTS | `platform/**`, `products/*/chart/**`, `products/axon/**`, `products/agents-*/**` | One package per chart. |
| CONSOLE | `products/catalyst/bootstrap/ui/**`, `core/console/**`, `core/marketplace/**`, `products/chargeback/ui/**` | One package per page folder. |
| CONTRACTS | `docs/**` (the rest), custom resource definitions, the `blueprint.yaml` files | Architect-written content. The executor applies codemods and document patches only. |
| SPIKE | Throwaway branches | Merges only a result record under `docs/ledger/plan/spikes/`. |

- **Limits.** The `limits` of the plan file bound the work in progress: executors, open pull requests, packages in progress per lane, and spikes. `python3 scripts/plan.py batch` offers only packages that keep them and that may run together.
- **Size budgets.** XS: 5 files and 150 changed lines. S: 15 files and 600. M: 60 files and 3,000. A deleted file counts as one line. A package may carry its own `budget`. Larger work is an epic that lists its packages in order.
- **Locks.** A lock is a named list of paths in the `locks` of the plan file. A package holds a lock when one of its paths matches. Only one open package holds a lock.
- **Dependencies.** A package of `depends_on` or `after` counts as done when it is merged: its done marker `docs/ledger/plan/done/<ID>.yaml` is on `main` with the `ticket_rev` the plan has now, or it has no ticket and a merge on `main` books it (**Repairs** below). `python3 scripts/plan.py state`, `ready` and `batch` hold a package back, and rule 4 of `check-pr` refuses it, only while one of them is not merged; whether a gate check that the dependency flips is green is not part of that judgement. `after` stays an order on shared files. `parallel` and `claim-check` keep a package apart from its dependencies as before and read no check. The proof is reported as a second fact: `state` prints a merged package that flips a check as `merged and proven` once each check it flips is green (a cloud check on a pair of gate runs), and as `merged (check not yet green: <checks>)` until then, and `render` writes the same into its table. `state <ID>` prints the state alone on standard output, because a precondition compares that output with `merged`, and the second fact on standard error. What this gives up: a defect the pre-merge checks cannot see is found per candidate, after dependants may have merged.
- **Release-owned lines.** No pull request changes a chart `version:`, an `appVersion:`, a slot pin, a catalogue pin or an image tag line. CI writes them.
- **Files with many writers.** In `docs/ledger/gates.yaml` a package changes only the `state` and `implementation` lines of the checks it flips or implements. `docs/ledger/deleted-paths.txt` only gains lines. `docs/ledger/plan.yaml`, the tickets, `docs/ledger/stability.yaml` and `docs/adr/` are changed by the architect, in a pull request whose body carries `Work-Package: PLAN`, or by a package whose ticket lists that exact file. Until FND-013 adds code owners and a ruleset, this rests on rule of conduct 5 and on the architect's review.
- **How a row is added.** A new task begins as an issue with the form "New task" (`.github/ISSUE_TEMPLATE/task.md`): title, size, what it waits for, what it delivers. The program `tools/guards/cmd/plan-issue` makes one file `docs/ledger/plan/issues/<ID>.yaml` from it, commits it to `main` and writes the identifier in front of the title of the issue. It gives each identifier once, from the head of `main`, also when it runs twice at the same time. It makes a row only from an issue of somebody with write access to this repository. An issue it makes no row from gets one answer; when the text is corrected, the next run makes the row. The row goes to `main` without a check round, so the program first judges it by the checks that hold confidential words out of this repository: the names of an installation, the number of a decision and the names of partners (`PARTNER_REDACT_REGEX`, without which it makes no row). The answer is the same sentence whatever is wrong, and so is the line in the log of the run, because a reason would tell a stranger that a confidential word stands in the issue; the hints of the form say what belongs below each heading. `scripts/plan.py` reads these files beside `docs/ledger/plan.yaml`, whose rows stay where they are, and `validate` names an identifier that stands in both; the guard `plan-issue check` judges the name and the issue of each file. `check-pr` refuses a pull request that adds or deletes such a file. A plan change still corrects a row: its size, what it waits for, `dropped: true`, or a ticket.
- **Record files.** Of the files with many writers, `docs/ledger/gates.yaml` keeps two packages apart only when one check is named by both: in `flips` or `implements` of the plan file, or as `delivered_by` or `implemented_by` of the check list. `docs/ledger/deleted-paths.txt` never keeps them apart. The plan file lists further files of this kind in its optional top field `record_files`: files that are written again when a branch is brought up to date, such as the baselines that a `--write-baseline` command writes and the outputs of `scripts/generators`, and lists with one line or entry per chart or object, of which a package changes only its own. `python3 scripts/plan.py parallel`, `ready`, `batch` and `claim-check` follow this rule. Any other file that both packages touch still keeps them apart, and so does a glob or a folder entry that covers a record file. `check-pr` judges a pull request against its merge base alone and never looks at another branch, so it needs no rule for these files.
- **Repairs.** A repair is work, so it is a task of the plan. The session that finds a fault opens its issue when it finds it, and the program makes the row: a package with `ticket_rev: 0`, no ticket file. One fault is one task. The size comes from the change, never from the effort, and is never rounded up: up to 150 added and removed lines XS, up to 600 S, above that M; before the change exists it is estimated, and corrected in the plan by the next plan change. The repair waits for its identifier and for nothing else. Its pull request names the task in a line `Repair-Task: <ID>`, not in a line `Work-Package:`, because a repair has no ticket for the scope fence to judge.
- **A repair without its task is refused.** The guard `tools/guards/cmd/repair-task` (job `work-package / frozen-paths`) refuses a pull request that has no line `Repair-Task: <ID>`, and one whose line names no open task of the plan on `main`: no row, neither in `docs/ledger/plan.yaml` nor under `docs/ledger/plan/issues`, dropped, a standing package, or finished, by its marker or by a merge that books it. For a task with a ticket it says which line to write instead: `Work-Package: <ID>`. In a pull request that joins several tasks, a finished or a ticketed task may stand beside an open one; the job prints a note, the merge books neither, and the ticketed one gets its marker by a plan change. It judges every pull request, whatever its branch is called, but these: a work package, a plan change, a pull request of the dependency bot, a rotation of the release key, and a change of nothing but documents (Markdown and pictures under `docs/`, a `README.md`, the `CLAUDE.md` of the root); when one of the last three, or a plan change without its line `Work-Package: PLAN`, carries a line `Repair-Task:`, that line is judged. A pull request that takes a merge back holds the line `This reverts commit <commit>` and may name the finished tasks of that merge, which it opens again. Only a pull request that was opened after the guard came to `main` is refused; for an older one the job prints what it would refuse and stays green.
- **The merge books the repair.** No second pull request and no file is written for it. The line `Repair-Task: <ID>` stands in the message of the commit on `main`, one line for each task and nothing else on it; a line that stands only in the text of the pull request books nothing unless the merge writes that text into the message. `scripts/plan.py` reads every commit of `main`, so it needs a checkout with the whole history and refuses a shallow one. The oldest merge that names a task and stands books it, and its points count on the UTC day of that commit; `python3 scripts/plan.py booked` prints task, commit and time, and names each task that a merge names and does not book: it is not in the plan, it is dropped, it is kept open, or it has a ticket and therefore brings its marker in its own pull request. It names also each line that only looks like a task line. A merge that is reverted books nothing, until the revert is reverted, and the revert does not book a task of the merge it takes back. A pull request that does not finish its task carries the line `Plan-Booking: none` in the same message; one with several tasks names those it does not finish, `Plan-Booking: none <ID> <ID>`, because without them none of its tasks is booked; for a merge that is already on `main` without that line, a plan change adds the task and the full commit id to `docs/ledger/plan/unbooked.yaml`, which `validate` checks, and the task stays open until another merge names it. A marker that is on `main` stays valid and wins. A marker under the standing package FND-602 is written only as a correction, for a repair whose commit does not name its task: the three lines of every marker and `merged_commit: <40 hexadecimal digits>`, the merge commit of the repair, on whose day the points count; without that field they count on the day of the commit that added the marker.

### 11.5 A ticket that is wrong

A ticket is wrong when the precondition or a pre-flight output differs from the ticket, a step cannot be done as written, the ticket does not say which of two things to do, the work needs a path outside field 14, the budget is exceeded, an acceptance command still fails after one correction, or the same check is red twice.

1. The executor stops the package. Nothing was merged, so nothing is reverted. It leaves the branch `wp/<ID>` as it is.
2. It writes `docs/ledger/plan/wrong/<ID>-rev<N>.yaml` on a new branch `wrong/<ID>-rev<N>` cut from `origin/main`: the stage, the reference in the ticket, the command, the expected output and the actual output. Facts only.
3. It opens a pull request titled `wrong(<ID>)` whose body is `Work-Package: <ID>`, notes it on the Issue, and stops.
4. Once that report is merged, `python3 scripts/plan.py state <ID>` prints `wrong`, and the package is offered to nobody.
5. The architect amends the ticket, raises `ticket_rev` in the plan file and deletes the old branch. The package is `planned` again.

### 11.6 Rules of conduct

Every ticket carries these lines at its head, word for word.

1. Do one work package at a time. Its ticket is the whole specification.
2. Before you change anything, run the precondition and every pre-flight command. If any output differs from the ticket, stop this package and file the wrong report.
3. Change only files under "Allowed paths". If the work needs any other file, stop this package and file the wrong report.
4. Never edit a chart `version:`, an `appVersion:`, a slot pin, a catalogue pin or an image tag line. CI writes them. If your ticket changes a `blueprint.yaml` or a slot file, run `python3 scripts/generate-catalog.py` from the repository root and commit the two files it writes; do not edit them by hand.
5. Never edit `docs/ledger/plan.yaml`, `docs/ledger/stability.yaml` or any file under `docs/adr/`, unless the ticket lists that exact file. In `docs/ledger/gates.yaml` change only the lines the ticket quotes.
6. Make no design decision. If the ticket does not say which of two things to do, stop this package and file the wrong report.
7. Do not rename, move, reformat or "clean up" anything the ticket does not name.
8. Do not delete or weaken a test, a guard or a check to make it pass. Do not add `|| true`, `continue-on-error`, a skip, or a wider allow-list unless the ticket names that exact line.
9. Do not add a feature flag that is off by default. Do not add a fallback value for data the ticket says exists. Do not add a field, a flag or a setting that nothing in your own change reads.
10. Evidence is a CI check or a gate record. Your own terminal output is not evidence. Never paste an output you did not get from the command.
11. A command that prints a result is not a pass. Read the exit code. Zero is pass; anything else is fail.
12. A check that is pending is not green. Never report a pull request as ready while a check has not finished. You never merge a pull request: the architect reviews and merges every one.
13. Never run a command against a live cluster or a cloud account unless the ticket's lane is GATE and the command is written in the ticket.
14. Never create a NodePort, in a chart or on a cluster, for any reason.
15. Never use `git push --force`, `git reset --hard` on a shared branch, `git add -A`, or `git commit --amend` on a pushed commit.
16. Commit with the identity given in the ticket. Write `Refs #N`, never `Closes #N`. End the pull-request body with `Work-Package: <ID>`. A wrong report is the one exception: its commit and its pull request carry no `Refs` line.
17. Put no secret, token, key or password in a commit, a pull request, an issue or a log.
18. Use the terms in `docs/GLOSSARY.md`. Do not use a banned term. In code, commits and documents cite only work-package identifiers, decision-record numbers and the tracking issue as `Refs #N`.
19. If a step fails, do that step again once. If it fails again, stop this package and file the wrong report. Do not try a different approach.
20. One session does one package: the one the architect named. When it is reported or stopped, give your report as your final message and stop. Never take another package by yourself, and do not ask anyone whether to continue.
21. Report only what you did and which checks passed. Do not write "should work", "expected to pass" or "verified" without naming the check run.
22. If you find a defect that is not in your ticket, do not fix it. Add one line to `docs/ledger/plan/found/<ID>.md` with the file, the line and what you saw.
23. Never open, search or quote any repository other than the platform repository.
24. Never wait with `sleep`. The finish step "checks" has the one command that waits. While your pull request waits for its checks, do no other work.
25. Do not open a pull request with the trailer `Work-Package: PLAN`. Only the architect does.

## 12. How a task is delivered: from an issue to a validated installation

### 12.0 The process in one page

The summary for a person is its own page, with diagrams: [`PROTOCOL-SUMMARY.md`](PROTOCOL-SUMMARY.md). It holds the point, the circle the old way was in, the line a change travels now, when a second reader looks, what was stopped and what stays strict, the three numbers the process is judged by, and where each step stands.

Everything below this line is the detail for the sessions that do the work.

Agreed on 30 December 2026 between the session that runs this repository's pipeline and a second session that measured it from outside and read how others build with many agents. The founder ordered both: "this is our factory pipeline". This section is for every repository of the portfolio, not only this one; section 12.7 says what another repository takes from it. Where this section and section 11 differ, this section holds: the marker file of 11.3 step 6 is replaced by 12.2 step 6, and the merge of 11.3 step 8 by 12.2 step 4.

### 12.1 What was measured

Counted over the 48 hours to 30 December 2026, 15:00 (UTC+4), in this repository.

| Fact | Number |
|---|---|
| Pull requests merged | 83, of them 33 that only booked work or changed the plan |
| Opened to merged | median 1.6 hours, 90 % within 6.1 hours |
| Open pull requests | 310 |
| Check jobs of the merged pull requests' last heads | 3,891 jobs, 354 job hours from first pending to end (waiting in line included, earlier rounds not counted), over 81 of the merged pull requests; a round took 46 minutes in the middle |
| The largest single job | the tree guards: 26 minutes, run whole for every change |
| The long install tests before every merge | 45 to 49 minutes and 21 minutes |
| Check machines | one at load 55 on 16 cores while another stood 82 % idle: a round was bound to one machine |
| Tokens of one session and its agents, by kind of work | 3,273 million in all; writing code 693 million; joining finished work with a moved main 602 million; second reads 363 million. All tokens are counted (written, new input and re-read context, which is most of the sum), sorted by the words of each agent's short title |
| Second reads that named a must-fix | 57 of 80 result files, also four of five reads of joined ordinary batches. This row covers a longer time (since 27 December) and is a rough count by the words of the files, made by the session that runs the pipeline |
| Points not validated on an installation | 4,943 of 4,959: nothing was deployed after a merge |

The conclusion both sessions share: work waited, waiting made joining, and joining cost almost as much as writing. Checks were added one by one and the whole path was never measured.

### 12.2 The steps

| # | Step | The rule |
|---|---|---|
| 1 | **A task begins as an issue.** | One issue is one task is one pull request. A program makes the plan row from the issue (identifier, points, order); nobody writes a row by hand or by a pull request. What a public issue may not say stands in an issue of the private repository. The rows that stand are not moved. |
| 2 | **Before a push: two minutes.** | One command, `bash scripts/before-push.sh`: format, lint and tests of the changed module, and the guard against names. It ends at two minutes: a part that is still running is named, and the round finishes it (exit code 3: push). That guard is not optional in a public repository: a pushed branch is published. No longer run before a push: the whole guard set and the long self-tests. The round runs them. |
| 3 | **One round.** | The checks the change affects. Each job gets a runner of its own, started for it and gone after it: a Pod on Kubernetes ([ADR-0064](adr/0064-the-delivery-pipeline-runs-as-gitea-actions-jobs-each-a-pod-on-kubernetes.md)); until that is in force, the earlier runner with one common line. No check runs twice and none is lost. The long install tests are not part of it. |
| 4 | **Merge at the minute of green.** | The runner merges, not a person. A change is tested on the main it lands on, so two changes that are green alone cannot turn main red together. At most two rounds per task; a third means the task is cut smaller. A hold exists only while a second reader is at work. |
| 5 | **A second reader only where a mistake is costly.** | Keys, access, data, money, and what cannot be undone: every change is read by an independent reader who tries to refute it. Ordinary work: one read per joined batch, none per single change. A reader reads at most twice; a third read means the task is cut smaller. Nothing merges with a must-fix open. |
| 6 | **The merge books the task.** | The merge commit carries `Work-Package: <ID>` or `Repair-Task: <ID>`. A program books the row from it. There is no second pull request for the booking. |
| 7 | **After the merge: built and deployed.** | The images of the changed parts are built and signed on the one release machine, per batch of merges, without a hand, and a release is cut from them. The cut reads one fixed commit of main and never holds a merge up: what is merged meanwhile is in the next one. One standing installation takes each release in place through its own mirror, which is the path a customer's installation takes. |
| 8 | **The task closes on the installation.** | The issue closes when the automatic user walk for it passes on the standing installation. "Done" means that, never "merged". |
| 9 | **Every night: from zero.** | One fresh installation, with its cutover, runs every test. A test red there that the pull request's round had left out is counted by name. The long install tests run on main after each batch; a red one names its culprit, the runner reverts it, and no release is cut from a red main. |
| 10 | **The pipeline learns in both directions.** | A mistake seen twice becomes an automatic check with the repair in its error text, and the rule text is cut by as much. A check that was red without a fault twice is repaired or removed the same day. No check goes away unless another catches the same fault. |

### 12.3 What stays in front of the merge, and why

- **The guard against names** (`installation-literals`), before every push: the repository is public under a confidentiality agreement.
- **Release-owned lines** (11.4): no pull request changes a chart `version:`, a pin or an image tag line. A change that raises a product's `appVersion` is the one case a check must allow: the image is built after the merge.
- **The guards that stand where a human reviewer would**: no NodePort, no new polling, no moving tag, no baseline raised, the shape of the API. The authors are agents, many at once, and they write plausible code fast.
- **Agents write; the runner merges.** Pull-request code never runs where the merge right or the signing key is held.

### 12.4 What was dropped on 30 December

| Dropped | Because |
|---|---|
| A pull request that only books merged work | The merge commit already says it (step 6). It was 40 % of all merges, each with a round of its own (about 14 checks, the 26-minute tree guards among them); its cost was the number of merges and the main it moved under every waiting change. |
| The long run before a push for ordinary work | It repeated the round and cost 35 to 50 minutes per push. |
| A fixed limit of check rounds at once | The machines' load decides, not a number. |
| One merge at a time, each after a hand look at a shared machine | Nothing of this repository's main is applied there. |
| A round bound to one machine | It left machines idle beside a full one. |
| The long install tests before every merge | Once per batch on main finds the same fault and names the culprit (step 9). |
| A baseline that must be rewritten exactly by every change that shrinks a count | Two such changes always conflicted in one number. A lower count passes; main lowers the baseline. |
| A second reader for every single ordinary change | See step 5; whether that was right is measured (12.5). |

Taken the same evening by the founder's order, after it was first set aside: the pipeline gets a cluster of its own. Its jobs run as Pods on Kubernetes, Gitea runs the workflow files, and the cluster grows and shrinks by itself ([ADR-0064](adr/0064-the-delivery-pipeline-runs-as-gitea-actions-jobs-each-a-pod-on-kubernetes.md)). Nobody names or balances a place for a job any more.

### 12.5 The measures

The same two scripts that gave 12.1 are run again on 6 January 2027 and after every later change of this section. Both numbers are shown, before and after, also when they are bad. The week before 6 January holds a holiday: the comparison is per merged pull request, never by totals.

| Measure | 30 December | The step has failed if, a week after it is in |
|---|---|---|
| Tokens per merged pull request that carries code | 65 million (3,273 million over 50) | it is still over 50 million |
| Share of the agents' tokens spent on joining with a moved main, always shown with the number of finished, unmerged pull requests of that day (a smaller pile lowers this share by itself) | 18 % (602 of 3,273 million), 310 open | it is still over 10 % |
| Opened to merged, median | 1.6 hours | it is still over one hour |
| Faults found after the merge, per 50 merged pull requests | being counted this week | it is higher than before |
| Tests the selection left out that were red in the nightly run | being counted this week | any such test is not added to the selection the same day |
| A check's wait from ready to started | not yet measured | median over 2 minutes or 90 % over 10 minutes: with idle machines the queue is wrong, with busy machines they must grow |

### 12.6 What is in force and what is being built

| Step | State on 30 December 2026 | Plan row |
|---|---|---|
| 1 issue first, row by a program | in force: `cd tools/guards && go run ./cmd/plan-issue` makes the rows of all open issues; it is started by hand until something starts it by itself | FND-668 |
| 2 two minutes before a push | in force: `scripts/before-push.sh` | FND-667 |
| 3 a runner per job, on Kubernetes | being built; until then the earlier runner with one common line (FND-662) | FND-674 to FND-695 |
| 4 merge at green | the runner's own queue is built (`scripts/ci-runner/README.md`, "The merge"); in force once it is deployed on the check machines, until then a loop that watches one head | FND-666 |
| 5 second reader | in force | |
| 6 the merge books | being built; until then one booking pull request a day | FND-665 |
| 7 built and deployed after the merge | being built; image builds return when the registry's store has moved | FND-669, FND-670 |
| 8 the walk closes the task | being built | FND-670 |
| 9 nightly from zero; long tests on main | in the runner, in force from its next deploy: the mesh and registry tests run on main per batch, a red one names its change, and a cut waits for a green run of its commit (FND-663); the revert is made by hand; the nightly installation is being built | FND-663, FND-671 |
| 10 learning | in force; first cases: FND-664, FND-672, FND-673 | |

### 12.7 For another repository of the portfolio

A product's session takes the steps that do not need this repository's runner, and measures itself the same way:

1. An issue per task; the pull request names it; the issue closes when a user walk passes on what the product's user runs (its running environment, or for an app the installed app on a phone), not at the merge.
2. Two minutes before a push; one round on the product's own pipeline; merge at green without a person in between.
3. A second reader only for keys, access, data, money and what cannot be undone.
4. No pull request whose only content is a record of another pull request.
5. A mistake seen twice becomes a check; a check red without a fault twice is repaired or removed.
6. Count three numbers once a week and show them also when they are bad: opened to merged, tokens per merged pull request that carries code, faults found after the merge. The two measuring scripts take any repository and any session's records; where they lie is named in the sessions' shared notes.

### 12.8 Delivery by area (in force from 1 January 2027)

Measured on 31 December 2026, the first full day of sections 12.2 to 12.6: 61 of 141 changes failed their first reading; 97 of every 100 merged points were repairs of earlier work; a merged point cost about three times what it had cost a week before. Of 109 changes that were finished and cleared for the merge, each of them joining with main alone, 51 did not join with the other 58. The cause is the cut of the work, not a check: the work was cut by task, so many small changes ran side by side on the same files, and each was read, repaired, read again and joined with a moved main again.

The steps of 12.2 stay; where this section and 12.2 differ (the number of readings in step 5), this section holds. Four rules change how the work is cut, proven, read and joined. The founder ordered them: code holds the first time, and nothing is written twice.

| # | Rule | What it means |
|---|---|---|
| A | **The work is cut by the files it touches, not by the task.** | The open tasks are grouped into areas by the part of the code that holds most of their files (`touches` of the plan rows; for written changes, their files). One developer agent takes all open tasks of an area in one go, on one branch, in the order they depend on each other. Nothing starts on files that an open change already holds: before it writes, an agent reads which open pull requests change its files and builds on top of them, never beside them. |
| B | **The developer proves the change before the hand-over.** | Each new rule has a test that turns red when the rule is taken out. Where two calls can meet, a test runs both at once under the race detector. The join with today's main compiles, and the tests of the touched packages pass on the joined tree. Every check the changed files trigger ran on the committed head and is reported with its exit code; what did not run is named. A task is delivered whole: "left for a later task" is not a result. |
| C | **One reading, at the end.** | Where a mistake costs keys, access, data or money, or cannot be undone, an independent reader reads the area's whole result once and tries to refute it. The faults are repaired, the same reader looks at the repair alone, and that closes it. There is no second full reading. A fault in older code beside the change is no must-fix of the change: it becomes a task only when it costs data, money or access or stops a user; anything else goes onto one list without points. |
| D | **One branch for what is written and not merged, one round on the sum.** | A program merges every finished and cleared change into one branch beside main, in dependency order. A merge that conflicts is taken back by the program and goes to the agent of its area; the program settles nothing itself. The sum is compiled before the push, the round runs once on the sum, its reds are repaired once, and the one branch merges. Main never takes a change past a red check, and no check is switched off to get there. The pull request of the sum names every task in a line of its own, so the merge books each of them. A ticketed task still goes alone: the scope check judges its files. A change that is in the one branch merges by that path only: it leaves the single merge list, because a change that reaches main twice (once alone, once in the sum) can leave its added lines there twice without any conflict; the check of the sum is run again whenever main was taken in. |

What follows for the plan and its numbers:

- A repair of a story that is not merged carries no points of its own: the story stays open under its own number until it holds. A repair is sized by the code it changes; its tests do not count.
- The points of new findings are named before they go into the plan, never after.
- **The rework number** is shown with the chart: the share of each day's merged points whose row has the type `fix`. **The first-reading number** is shown beside it: of the changes a second reader read, the share that did not pass the first time.

For another repository (12.7): rules A to D hold as they stand; "area" is whatever part of the product one agent can hold whole.
