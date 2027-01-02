#!/usr/bin/env bash
# bp-self-sovereign-cutover — consumer-contract gate.
#
# Verifies that the chart's rendered output complies with the contract
# the catalyst-api cutover endpoint (issue #792, products/catalyst/
# bootstrap/api/internal/handler/cutover.go) depends on:
#
#   1. Chart MUST render with default values (smoke).
#   2. Each step ConfigMap MUST carry labels:
#        app.kubernetes.io/part-of=self-sovereign-cutover
#        app.kubernetes.io/component=cutover-step
#        bp.openova.io/cutover-order=<integer>
#        bp.openova.io/cutover-mode=<job|daemonset-wait>
#   3. Each step ConfigMap MUST carry data keys:
#        stepName  (always)
#        podSpec   (mode=job only)
#   4. EXACTLY 6 step ConfigMaps must render (orders 1..6; the step
#      upstream-flip replaced flux-gitrepository-patch,
#      helmrepository-patches, catalyst-api-env-patch,
#      vcluster-registry-pivot and crossplane-provider-pivot).
#   5. Step 04 must be mode=daemonset-wait.
#   6. The status ConfigMap (default name self-sovereign-cutover-status)
#      MUST render with helm.sh/resource-policy: keep so a chart
#      uninstall doesn't lose mid-cutover state.
#   7. RBAC: the runner ClusterRole MUST split create verbs into a Rule
#      WITHOUT resourceNames (feedback_rbac_create_no_resourcenames.md
#      auto-memory anchor — combining create + resourceNames produces
#      403 every POST).
#
# Usage: bash tests/cutover-contract.sh [CHART_DIR]

set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)" # absolute: the check round passes a relative path, and the cd below moves away from it
# Absolute path to THIS script's own directory (chart/tests), captured BEFORE
# the `cd "$CHART_DIR"` below. Sibling test scripts (image-registry-coverage.sh)
# are resolved via ${SCRIPT_DIR} so the lookup is robust when the CI harness
# invokes this script with a RELATIVE $0 (blueprint-release.yaml runs
# `bash platform/<x>/chart/tests/cutover-contract.sh platform/<x>/chart`) —
# a bare `$(dirname "$0")` breaks after the cd (#4975).
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]:-$0}")" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
SELF_SRC="${SCRIPT_DIR}/$(basename "${BASH_SOURCE[0]:-$0}")"

# ── SIGPIPE-safe pipeline readers (#6235) ─────────────────────────────────────
#
# This script runs under `set -euo pipefail` (line 37). A pipeline whose LAST
# stage stops reading before EOF — `grep -q`, `head -1` — leaves its producer
# writing into a closed pipe, and the producer then fails. Pipefail promotes
# that failure to the PIPELINE status, so the `if` sees NON-ZERO for input that
# DID contain the match.
#
# THE PRODUCER FAILS IN ONE OF TWO WAYS, and which one is a property of the
# RUNNER, not of this script:
#
#   SIGPIPE ignored (SIG_IGN inherited)  →  the write returns EPIPE, the
#       producer prints e.g. `cat: write error: Broken pipe` and exits 1.
#       This is what GitHub Actions does: the runner is Node-based, Node sets
#       SIGPIPE to SIG_IGN, and every step's shell and its children inherit
#       that disposition. Measured on this PR's own CI job (run 31763168689):
#       `cat big | grep -q <present-pattern>` returned rc=1.
#   SIGPIPE default                      →  the producer is killed, status 141.
#       This is what a normal workstation shell does, and it is the rc the
#       #6235 investigation measured.
#
# The 141 case is the FRIENDLIER of the two. 141 is conspicuous; rc=1 is
# byte-identical to an honest "no match", so on the runner that actually gates
# merges this defect is invisible even to someone reading the exit code. Any
# check written against the literal 141 therefore under-detects exactly where it
# matters most — which is why the vacuity check below tests for "the raw form
# did not answer 0", never for a specific status.
#
# Which way the damage lands is then decided by nothing more than how the caller
# phrased the test, and both phrasings are wrong:
#
#   if   producer | grep -q X   →  FAIL-OPEN. A present X reads as absent, so an
#                                  assertion of ABSENCE can never fire. This is
#                                  #6235 on Case 40: all three ranges that DID
#                                  contain the string answered non-zero, and a
#                                  genuine `helm.sh/resource-policy: keep`
#                                  planted on step-05 was reported PASS.
#   if ! producer | grep -q X   →  SPURIOUS FAIL. `exit 1` runs on a satisfied
#                                  contract. That half is not merely noisy: this
#                                  script stops at the FIRST failure, so a Case
#                                  that fires wrongly deletes every Case after it
#                                  from the run, silently. Both blueprint-release
#                                  runs that ever failed this suite prove the
#                                  shape — 31717773092 (0e1d1000b) and
#                                  31734398570 (129f40f33), each printed 42 Case
#                                  headers, stopped at Case 40, and never
#                                  executed Cases 41-95 at all. Those two failed
#                                  for the #6262 yq reason rather than SIGPIPE,
#                                  but the amputation is identical whatever trips
#                                  the first `exit 1`.
#
# Whether a given site fires TODAY is only a function of how much the producer
# still has to write when the reader quits. Measured here: 0/10 runs at 24 KB of
# producer output, 10/10 at 589 KB (`head -1` already 10/10 at 109 KB).
#
# So the honest reading of the audit is NOT "90 live bugs". Every raw-form site
# was replayed against its own bytes on the default render: 94 executed sites,
# largest producer 13 KB, none of them currently mis-reporting. The one site that
# WAS hot — Case 40's `awk` range over a whole ConfigMap document, 1535 lines —
# is exactly the one #6236 had already converted. Latent is not safe: 13 KB is
# one step-script away from 64 KB, the render only ever grows, and the failure
# mode when it crosses is a gate that reports PASS on the defect it exists to
# catch. So the conversion is total rather than targeted: 78 `| grep -q` and
# 13 `| head -1` sites, plus the two readers below and the drift guard that
# keeps them.
#
# Both readers below drain stdin to EOF before deciding, so no consumer in this
# file can SIGPIPE a producer again. `grep_q` forwards its arguments unchanged,
# so `grep_q -E …` / `-x` / `-F` behave exactly as the `grep -qE` / `-qx` / `-qF`
# they replaced; a here-string is a FILE, not a pipe, so there is no second
# process for pipefail to observe. Case 0 proves both readers report the truth,
# proves the raw forms still do NOT, and refuses to run if it cannot reproduce
# the hazard.
grep_q() { local _in; _in="$(cat)"; grep -q "$@" <<<"$_in"; }
head1()  { awk 'NR==1'; }

echo "[cutover-contract] Case 0: the pipeline readers cannot SIGPIPE their producer (#6235 self-test)"
# ~1.3 MB, matching on the FIRST line — far above the 64 KB pipe buffer, so the
# producer is guaranteed to still be writing when an early-exiting reader quits.
{ echo "C0-MATCH-FIRST-LINE"; seq 1 200000; } > "$TMP/c0-stream.txt"

# VACUITY CHECK, and it runs FIRST. The pattern IS on line 1, so a reader that
# tells the truth answers 0. If the raw forms answer 0 here, this runner does not
# have the hazard and everything below would pass for a reason unrelated to the
# defect — a guard that cannot fail, the exact shape #6235 was.
#
# Asserted as "not 0", never as "141". The status is 141 only where SIGPIPE runs
# at its default disposition; under the SIG_IGN that GitHub Actions hands every
# step it is 1 instead, and an `-ne 141` test would have declared the CI runner
# hazard-free while that same runner was gating every merge. `2>/dev/null` mutes
# the producer's own `write error: Broken pipe` — it is expected here.
set +e
cat "$TMP/c0-stream.txt" 2>/dev/null | grep -q 'C0-MATCH-FIRST-LINE'; c0_raw_grep=$?   # c0-raw-control
cat "$TMP/c0-stream.txt" 2>/dev/null | head -1 >/dev/null;            c0_raw_head=$?   # c0-raw-control
set -e
if [ "$c0_raw_grep" -eq 0 ] || [ "$c0_raw_head" -eq 0 ]; then
  echo "FAIL: Case 0 is vacuous — a raw early-exiting pipeline reader answered 0 on this runner (grep -q rc=${c0_raw_grep}, head -1 rc=${c0_raw_head}; both expected NON-ZERO on a 1.3 MB stream). The producer is evidently surviving the closed pipe intact here, so nothing below proves anything about #6235 and the drift guard is policing a hazard this runner does not have. Re-measure before weakening it: raise the stream size first, and if the producer genuinely no longer fails on a closed pipe here, say so in the PR rather than deleting the check." >&2
  exit 1
fi
case "$c0_raw_grep" in
  141) c0_mech="SIGPIPE kills the producer (rc=141)" ;;
  *)   c0_mech="SIGPIPE is ignored, so the producer fails its write with EPIPE and exits ${c0_raw_grep} — a status indistinguishable from an honest 'no match'" ;;
esac

set +e
cat "$TMP/c0-stream.txt" | grep_q 'C0-MATCH-FIRST-LINE'; c0_hit=$?
cat "$TMP/c0-stream.txt" | grep_q 'C0-NO-SUCH-STRING';   c0_miss=$?
cat "$TMP/c0-stream.txt" | head1 >/dev/null;             c0_head=$?
printf '' | grep_q .;                                    c0_empty=$?
printf 'true\n' | grep_q -x true;                        c0_flag=$?
# Captured INSIDE the `set +e` region on purpose: if head1 ever regains an early
# exit, this very substitution is the pipeline that dies of SIGPIPE, and under
# `set -e` the script would vanish with rc=141 and print no reason at all —
# a silent death where a named FAIL belongs. Measured: a `head1() { head -1; }`
# mutant exits 141 with no message when this line sits after `set -e`.
c0_head_line="$(cat "$TMP/c0-stream.txt" | head1)"
set -e

if [ "$c0_hit" -ne 0 ]; then
  echo "FAIL: grep_q returned ${c0_hit} for a stream that DOES contain the pattern — the same fail-open verdict the raw form gives (#6235). Every assertion of ABSENCE in this file is dead while this is true." >&2
  exit 1
fi
if [ "$c0_miss" -ne 1 ]; then
  echo "FAIL: grep_q returned ${c0_miss} (want 1) for a stream that does NOT contain the pattern — it would report a match that is not there, and every assertion of PRESENCE in this file becomes decorative." >&2
  exit 1
fi
if [ "$c0_head" -ne 0 ] || [ "$c0_head_line" != "C0-MATCH-FIRST-LINE" ]; then
  echo "FAIL: head1 returned rc=${c0_head} / first line '${c0_head_line}' (want rc=0 and 'C0-MATCH-FIRST-LINE') — it is not a drop-in for \`head -1\`, so the line-number probes that feed the ordering Cases are wrong." >&2
  exit 1
fi
if [ "$c0_empty" -ne 1 ]; then
  echo "FAIL: grep_q . returned ${c0_empty} (want 1) on EMPTY input — the drained here-string is being read as one blank line, which turns 'no output' into a match." >&2
  exit 1
fi
if [ "$c0_flag" -ne 0 ]; then
  echo "FAIL: grep_q -x true returned ${c0_flag} (want 0) — argument forwarding is broken, so every converted \`grep -qE\` / \`-qx\` / \`-qF\` site now asserts something other than what it says." >&2
  exit 1
fi

# DRIFT GUARD — no executable line in THIS file may go back to the raw forms.
# Deliberate uses above are tagged `c0-raw-control`; comment lines are exempt
# because several of them quote the forbidden form on purpose.
c0_raw_sites="$(grep -nE '\|[[:space:]]*(grep[[:space:]]+-q|head[[:space:]]+-1)' "$SELF_SRC" | grep -v 'c0-raw-control' | grep -vE '^[0-9]+:[[:space:]]*#' || true)"   # c0-raw-control
if [ -n "$c0_raw_sites" ]; then
  echo "FAIL: an executable line re-introduced a SIGPIPE-exposed pipeline reader (#6235). Use grep_q / head1 — they drain stdin, so the producer is never killed and a found match can never read as not-found. Offenders:" >&2
  printf '%s\n' "$c0_raw_sites" >&2
  exit 1
fi
echo "  PASS (hazard reproduced on this runner — ${c0_mech}; raw \`grep -q\` rc=${c0_raw_grep} and raw \`head -1\` rc=${c0_raw_head} on a 1.3 MB stream whose pattern is on line 1; grep_q reports hit/miss/empty correctly and forwards -x; head1 is a drop-in for head -1; no executable line in this file still uses the raw forms)"

cd "$CHART_DIR"

echo "[cutover-contract] Case 1: chart renders with default values"
helm template smoke . > "$TMP/render.yaml"
echo "  PASS ($(wc -l < "$TMP/render.yaml") lines)"

echo "[cutover-contract] Case 2 + 4: exactly 6 step ConfigMaps render with required labels"
# Use yq if present (the CI runner installs it for the blueprint-release
# guards); fall back to grep counting on workstations without yq.
# Steps flux-gitrepository-patch, helmrepository-patches,
# catalyst-api-env-patch, vcluster-registry-pivot and
# crossplane-provider-pivot gave way to the one step upstream-flip:
# eleven steps became seven. Then gitea-mirror, harbor-projects and
# gitea-token-mint were deleted (the kit seeds Gitea and creates the Harbor
# projects; step 03's closure copy carries the release): seven became four.
if command -v yq >/dev/null 2>&1; then
  # yq emits `---` separators between matched docs; filter those out
  # before counting names. `grep -E '^cutover-step-'` matches only the
  # actual ConfigMap names emitted by the projection.
  step_count=$(yq 'select(.kind == "ConfigMap" and .metadata.labels."app.kubernetes.io/component" == "cutover-step") | .metadata.name' "$TMP/render.yaml" | grep -cE '^cutover-step-')
else
  # Each step has labels block including `bp.openova.io/cutover-order: "N"`
  # — count distinct order values, which equals step count.
  step_count=$(grep -c 'bp.openova.io/cutover-order:' "$TMP/render.yaml")
fi
if [ "${step_count}" -ne 6 ]; then
  echo "FAIL: expected 6 step ConfigMaps, got ${step_count}" >&2
  exit 1
fi
echo "  PASS (6 step ConfigMaps)"

echo "[cutover-contract] Case 3: required data keys present"
# stepName key must exist on every step ConfigMap (6 total).
# podSpec key must exist on every job-mode step (5 of 6 — step 04 is daemonset-wait).
mode_job_count=$(grep -c 'bp.openova.io/cutover-mode: "job"' "$TMP/render.yaml")
if [ "${mode_job_count}" -ne 5 ]; then
  echo "FAIL: expected 5 job-mode step ConfigMaps, got ${mode_job_count}" >&2
  exit 1
fi
podspec_keys=$(grep -c '^  podSpec: |' "$TMP/render.yaml")
if [ "${podspec_keys}" -lt 5 ]; then
  echo "FAIL: expected at least 5 podSpec keys (one per job-mode step), got ${podspec_keys}" >&2
  exit 1
fi
stepname_keys=$(grep -c '^  stepName:' "$TMP/render.yaml")
if [ "${stepname_keys}" -lt 6 ]; then
  echo "FAIL: expected at least 6 stepName keys, got ${stepname_keys}" >&2
  exit 1
fi
echo "  PASS (data keys present on every step)"

echo "[cutover-contract] Case 5: step 04 (order 2) is mode=daemonset-wait"
if ! grep -B5 'bp.openova.io/cutover-order: "2"' "$TMP/render.yaml" | grep_q 'cutover-mode: "daemonset-wait"'; then
  # `grep -B5 cutover-order:"2"` finds the metadata block that has the order
  # label; the mode label appears below order, not above. Switch to a forward
  # search.
  if ! grep -A3 'bp.openova.io/cutover-order: "2"' "$TMP/render.yaml" | grep_q 'cutover-mode: "daemonset-wait"'; then
    echo "FAIL: step 04 must have bp.openova.io/cutover-mode=daemonset-wait" >&2
    exit 1
  fi
fi
echo "  PASS (step 04 daemonset-wait)"

echo "[cutover-contract] Case 6: status ConfigMap has helm.sh/resource-policy: keep"
if ! awk '/kind: ConfigMap/,/^---$/' "$TMP/render.yaml" | grep -B2 'name: self-sovereign-cutover-status' | grep_q 'self-sovereign-cutover-status' ; then
  echo "FAIL: self-sovereign-cutover-status ConfigMap not found" >&2
  exit 1
fi
if ! grep -B5 'name: self-sovereign-cutover-status' "$TMP/render.yaml" | grep_q 'helm.sh/resource-policy: keep'; then
  # Resource-policy annotation may render after the metadata block; do a
  # post-block sweep.
  if ! awk '/name: self-sovereign-cutover-status/,/^---$/' "$TMP/render.yaml" | grep_q 'helm.sh/resource-policy: keep' ; then
    echo "FAIL: status ConfigMap missing helm.sh/resource-policy: keep" >&2
    exit 1
  fi
fi
echo "  PASS (status ConfigMap retained on uninstall)"

echo "[cutover-contract] Case 7: RBAC splits create verbs into a Rule WITHOUT resourceNames"
# Extract the ClusterRole block and confirm no rule has both verbs:[create]
# and resourceNames. The chart's templates/rbac.yaml structures the rules
# so create lives in its own Rule; this gate guards against future edits
# that accidentally combine them and reproduce the bp-openbao 403 loop.
clusterrole_block=$(awk '/^kind: ClusterRole$/,/^---$/' "$TMP/render.yaml")
# Crude but reliable: check that no rule has 'create' immediately followed
# (within 5 lines) by 'resourceNames'.
if awk '
  /verbs:/ { in_verbs=1; verbs_line=NR; line=$0; verb_block=line; next }
  in_verbs && (NR <= verbs_line + 1) { verb_block=verb_block"\n"$0 }
  in_verbs && (NR > verbs_line + 1) { in_verbs=0 }
  /resourceNames:/ && (NR <= verbs_line + 6) {
    if (verb_block ~ /create/) {
      print "FAIL: create + resourceNames in same rule (line " NR ")"
      exit 1
    }
  }
' <<<"${clusterrole_block}"; then
  echo "  PASS (create verbs split out)"
else
  echo "FAIL: RBAC has create verbs combined with resourceNames" >&2
  exit 1
fi

echo "[cutover-contract] Case 8: the chart ships NO Helm hook and starts the cutover from nowhere (#7900; replaces Cases 8-11, 13, 14 and 36)"
# The chart used to ship a post-install/post-upgrade hook Job (auto-trigger)
# that POSTed /api/v1/internal/cutover/trigger and retried on HTTP 425 until
# the hand-over was sealed. Helm waits for a hook even with disableWait, the
# hand-over is sealed only after the installation is ready, and ready needs
# this release Ready: on a fresh installation the hook held the first phase for
# its whole wait (900 s, 05:57 to 06:15 on the run of 15 November) and started
# nothing. The catalyst-api starts the cutover itself, at the hand-over seal and
# from its level-triggered reconciler. So, in every variant of the old switches:
#   (a) no rendered object carries a helm.sh/hook annotation: nothing in this
#       chart can make Helm wait;
#   (b) nothing POSTs the internal trigger and no auto-trigger object is left.
for c8_set in "" "--set trigger.fireCutoverOnHandover=true" "--set trigger.fireCutoverOnHandover=false" "--set trigger.auto=false" "--set secondaryRegions.replicaRegion=r-b"; do
  # shellcheck disable=SC2086
  helm template smoke-hook . ${c8_set} > "$TMP/render-hook.yaml"
  if grep -Eq '^[[:space:]]*"?helm\.sh/hook[-a-z]*"?:' "$TMP/render-hook.yaml"; then
    echo "FAIL: the render (${c8_set:-defaults}) carries a helm.sh/hook annotation — Helm waits for hooks even with disableWait, so a hook that waits for the hand-over holds the first phase (#7900)" >&2
    grep -En '^[[:space:]]*"?helm\.sh/hook[-a-z]*"?:' "$TMP/render-hook.yaml" >&2
    exit 1
  fi
  if grep -q -e 'cutover-auto-trigger' -e '/api/v1/internal/cutover/trigger' -e 'HANDOVER_WAIT_SECONDS' "$TMP/render-hook.yaml"; then
    echo "FAIL: the render (${c8_set:-defaults}) still carries the auto-trigger (#7900)" >&2
    exit 1
  fi
done
echo "  PASS (no Helm hook and no auto-trigger in any variant)"

echo "[cutover-contract] Case 12: harbor.adminSecretRef.name is harbor-admin (#935 Bug 1)"
# Chart 0.1.16 referenced `harbor-core` for Step 02 (harbor-projects);
# the upstream Harbor `harbor-core` Secret only exists in `harbor` ns
# and K8s forbids cross-namespace secretKeyRef, so Step 02 hit
# `secret "harbor-core" not found` indefinitely on otech113. 0.1.17
# uses the Catalyst-curated `harbor-admin` Secret which bp-harbor 1.2.14
# emits with Reflector annotations into the `catalyst` namespace. Step 02 is
# deleted; step 03 (harbor-prewarm) carries HARBOR_PASSWORD now.
if ! grep -A3 'name: HARBOR_PASSWORD' "$TMP/render.yaml" | grep_q 'name: harbor-admin'; then
  echo "FAIL: Step 03 PodSpec does NOT reference the Reflector-mirrored harbor-admin Secret" >&2
  exit 1
fi
if grep -A3 'name: HARBOR_PASSWORD' "$TMP/render.yaml" | grep_q 'name: harbor-core$'; then
  echo "FAIL: Step 03 PodSpec still references harbor-core (the broken cross-ns Secret)" >&2
  exit 1
fi
echo "  PASS (Step 03 references harbor-admin)"

echo "[cutover-contract] Case 25: slot-06a overlay enables the REAL deny-egress hold (#3379)"
# The chart default (values.yaml egressTest.enforceCIDRBlock: false) ships
# the passive assertion-only Step-08 — which verifies the post-cutover
# architectural state but does NOT actually deny egress. ADR-0002 + the
# founder rule require cutoverComplete=true to be earned through a REAL
# 10-minute deny-egress hold against github.com/ghcr.io/harbor.openova.io.
# The per-Sovereign overlay
# (clusters/_template/bootstrap-kit/06a-bp-self-sovereign-cutover.yaml)
# is the lockstep half: it MUST set egressTest.enforceCIDRBlock: true so the
# real CiliumClusterwideNetworkPolicy egressDeny is applied on every prov.
# Guard against a silent revert to assertion-only. Located relative to the
# repo root ($CHART_DIR/../../..); skipped only if the overlay is absent
# (chart consumed standalone outside the monorepo).
OVERLAY_06A="${CHART_DIR}/../../../clusters/_template/bootstrap-kit/06a-bp-self-sovereign-cutover.yaml"
if [ -f "$OVERLAY_06A" ]; then
  if ! grep -Eq '^[[:space:]]*enforceCIDRBlock:[[:space:]]*true' "$OVERLAY_06A"; then
    echo "FAIL: slot-06a overlay does not set egressTest.enforceCIDRBlock: true — the deny-egress hold would silently degrade to assertion-only (#3379)" >&2
    exit 1
  fi
  echo "  PASS (slot-06a overlay enables the real deny-egress hold)"
else
  echo "  SKIP (slot-06a overlay not present — chart consumed standalone)"
fi

echo "[cutover-contract] Case 29: plane-isolation carve-out opens catalyst -> {gitea,harbor,openbao} host namespaces, NOT a dead catalyst -> mgmt (#4325 de-vcluster fallout, Refs #3379 #4291 #4293)"
# After #4325 the platform planes are native HOST namespaces (gitea/harbor/
# openbao), each behind a per-component bp-plane-isolation default-deny CNP that
# admits catalyst-system/flux-system but NOT `catalyst` (the cutover Job ns). The
# pre-#4325 carve-out only opened `catalyst -> mgmt`; mgmt no longer exists, so
# that policy went INERT and the cutover wedges at step 03 reaching
# gitea-http.gitea.svc / harbor-core.harbor.svc. The default render MUST emit one
# allow-ingress policy per plane ns the cutover Jobs dial.
for plane_ns in gitea harbor openbao; do
  if ! grep -q "name: bp-self-sovereign-cutover-allow-cutover-to-${plane_ns}$" "$TMP/render.yaml"; then
    echo "FAIL: default render is missing the plane-isolation carve-out policy for the '${plane_ns}' host namespace — the cutover Jobs in 'catalyst' cannot reach it post-de-vcluster (#4325)" >&2
    exit 1
  fi
  # …and the policy MUST land IN the plane namespace (not catalyst).
  if ! grep -A1 "name: bp-self-sovereign-cutover-allow-cutover-to-${plane_ns}$" "$TMP/render.yaml" | grep_q "namespace: \"${plane_ns}\""; then
    echo "FAIL: the '${plane_ns}' carve-out policy is not emitted into the '${plane_ns}' namespace (#4325)" >&2
    exit 1
  fi
done
# The default render MUST NOT emit a dead `catalyst -> mgmt` policy (mgmtNamespace
# defaults empty post-de-vcluster). A legacy overlay that sets mgmtNamespace=mgmt
# still gets it (backward compat), proven separately below.
if grep -q "name: bp-self-sovereign-cutover-allow-cutover-to-mgmt$" "$TMP/render.yaml"; then
  echo "FAIL: the default render still emits the dead 'catalyst -> mgmt' carve-out — mgmtNamespace must default empty post-de-vcluster (#4325)" >&2
  exit 1
fi
# Backward compat: a pre-#4325 overlay (mgmtNamespace=mgmt) still opens the mgmt path.
helm template smoke-legacy . --set 'mgmtIsolationCarveOut.targetNamespaces=null' --set 'mgmtIsolationCarveOut.mgmtNamespace=mgmt' > "$TMP/render-legacy.yaml"
if ! grep -q "name: bp-self-sovereign-cutover-allow-cutover-to-mgmt$" "$TMP/render-legacy.yaml"; then
  echo "FAIL: legacy mgmtNamespace=mgmt overlay no longer opens the 'catalyst -> mgmt' path — backward compat broken (#3821)" >&2
  exit 1
fi
# The carve-out ONLY ADDS. A policy that selects a pod for ingress isolates it:
# as a Kubernetes NetworkPolicy (podSelector {}, policyType Ingress) admitting
# only the release namespace, it dropped every other ingress to the plane's pods
# wherever no other chart's rules were installed (the hermetic hand-over run:
# harbor-core could not reach its own Redis and restarted 15 times). Each
# carve-out is a CiliumNetworkPolicy that puts no pod under default deny
# (enableDefaultDeny false both ways), selects every pod of its namespace and
# admits every pod of the release namespace (`catalyst`, slot 06a's
# targetNamespace) and nothing else: no port, no egress rule, no other peer.
helm template smoke-c29 . --namespace catalyst --show-only templates/00-mgmt-isolation-carveout.yaml > "$TMP/render-c29.yaml"
helm template smoke-c29 . --namespace catalyst --show-only templates/00-mgmt-isolation-carveout.yaml --set 'mgmtIsolationCarveOut.targetNamespaces=null' --set 'mgmtIsolationCarveOut.mgmtNamespace=mgmt' > "$TMP/render-c29-legacy.yaml"
c29_spec='{"endpointSelector":{},"enableDefaultDeny":{"ingress":false,"egress":false},"ingress":[{"fromEndpoints":[{"matchLabels":{"io.kubernetes.pod.namespace":"catalyst"}}]}]}'
for c29_case in render-c29.yaml:gitea render-c29.yaml:harbor render-c29.yaml:openbao render-c29-legacy.yaml:mgmt; do
  c29_file="${c29_case%%:*}"
  c29_ns="${c29_case##*:}"
  c29_got="$(yq ea --output-format json --indent 0 "[select(.metadata.name == \"bp-self-sovereign-cutover-allow-cutover-to-${c29_ns}\")] | [length, .[0].apiVersion, .[0].kind, .[0].metadata.namespace, .[0].spec]" "$TMP/${c29_file}")"
  c29_want="[1,\"cilium.io/v2\",\"CiliumNetworkPolicy\",\"${c29_ns}\",${c29_spec}]"
  if [ "${c29_got}" != "${c29_want}" ]; then
    echo "FAIL: the '${c29_ns}' carve-out is not the one CiliumNetworkPolicy that only adds (all pods of '${c29_ns}', from namespace catalyst, enableDefaultDeny false both ways, nothing else)" >&2
    echo "  want: ${c29_want}" >&2
    echo "  got:  ${c29_got}" >&2
    exit 1
  fi
done
# No Kubernetes NetworkPolicy is left in the chart: it would isolate what it selects.
for c29_file in render.yaml render-legacy.yaml; do
  c29_np="$(yq ea '[select(.apiVersion == "networking.k8s.io/v1" and .kind == "NetworkPolicy")] | length' "$TMP/${c29_file}")"
  if [ "${c29_np}" != 0 ]; then
    echo "FAIL: ${c29_file} holds ${c29_np} Kubernetes NetworkPolicy object(s); each isolates the pods it selects for ingress" >&2
    exit 1
  fi
done
# The values live under platformIsolationCarveOut; the former name
# mgmtIsolationCarveOut has no default and, when an overlay sets a field under
# it, that field wins (an alias kept for one release). Each case: overlay ->
# the carve-out namespaces it must render, in order ("-" = none).
if [ "$(yq '.mgmtIsolationCarveOut' values.yaml)" != "null" ]; then
  echo "FAIL: values.yaml still carries a default under the former name mgmtIsolationCarveOut; only an overlay may set the alias" >&2
  exit 1
fi
for c29_case in \
  "platformIsolationCarveOut.enabled=false|-" \
  "platformIsolationCarveOut.targetNamespaces={gitea}|gitea" \
  "mgmtIsolationCarveOut.enabled=false|-" \
  "mgmtIsolationCarveOut.targetNamespaces={harbor}|harbor" \
  "platformIsolationCarveOut.enabled=false,mgmtIsolationCarveOut.enabled=true|gitea,harbor,openbao" \
  "mgmtIsolationCarveOut.targetNamespaces=null,mgmtIsolationCarveOut.mgmtNamespace=mgmt|mgmt" \
  "mgmtIsolationCarveOut.mgmtNamespace=gitea|gitea,harbor,openbao"; do
  c29_set="${c29_case%%|*}"
  c29_want="${c29_case##*|}"
  c29_got="$(helm template smoke-c29-key . --namespace catalyst --set "${c29_set}" | sed -n 's/^  name: bp-self-sovereign-cutover-allow-cutover-to-//p' | paste -sd, -)"
  if [ "${c29_got:--}" != "${c29_want}" ]; then
    echo "FAIL: --set ${c29_set} renders the carve-out for [${c29_got:--}], want [${c29_want}] (platformIsolationCarveOut is the value name; mgmtIsolationCarveOut is its alias and wins per field)" >&2
    exit 1
  fi
done
# An overlay that nulls the whole block must fail the render, never drop the carve-out without a word.
if c29_err="$(helm template smoke-c29-null . --namespace catalyst --set 'platformIsolationCarveOut=null' 2>&1 >/dev/null)"; then
  echo "FAIL: --set platformIsolationCarveOut=null rendered; it must fail the render (enabled=false is the way to turn the carve-out off)" >&2
  exit 1
fi
case "${c29_err}" in
  *"platformIsolationCarveOut is required"*) ;;
  *) echo "FAIL: --set platformIsolationCarveOut=null failed without the required-value message: ${c29_err}" >&2; exit 1 ;;
esac
echo "  PASS (carve-out opens catalyst -> {gitea,harbor,openbao} host namespaces by default; legacy mgmtNamespace=mgmt still works, alone when the overlay nulls targetNamespaces, and never twice; no dead mgmt policy by default; each carve-out only adds: CiliumNetworkPolicy, enableDefaultDeny false, same pods and peer; no Kubernetes NetworkPolicy left; platformIsolationCarveOut drives it, a null block fails the render, and the former name is an alias that wins per field)"

echo "[cutover-contract] Case 31: step-04 registry-pivot writes the node's registries file from the variables document and flips no Dragonfly upstream (SOV-250, #4682)"
# SOV-250: the node keeps one endpoint per name, the Sovereign's registry. The
# k3s registries.yaml is rendered by sovereign-ops (node-registries) in an init
# container and installed by the pivot; the Dragonfly upstream is set to the
# local registry by the bootstrap-kit slot, so the pivot patches no dfdaemon.
# The contract:
#   (a) the pivot's node-registries helpers drive sovereign-ops on the node's
#       file and the init container's output, and pass its exit code on;
#   (b) no dfdaemon registryMirror flip and no local_upstream remain;
#   (c) NO hostAlias / GATEWAY_SERVICE_NAME / GATEWAY_HTTPS_PORT / CoreDNS-rewrite
#       machinery remains (the #4682 external-host kill);
#   (d) the legacy registries.yaml v1/v2 mirror machinery is GONE.
pivot_block="$(awk '/name: registry-pivot-script/{c=1} c{print} c&&/^---/{if(seen)exit; seen=1}' "$TMP/render.yaml")"
# (a) behaviour, not names: the five node-registries helpers of the RENDERED
#     pivot.sh are run against a stub sovereign-ops. Each call must name the
#     node's file under the hostPath mount of /etc/rancher/k3s and the file the
#     ONE init container wrote (--to=), the binary must be the one it placed
#     (--self-to=) on the shared /render volume, and the helper must hand back
#     the stub's exit code (0 done, 1 failed, 75 not known yet).
c31="$TMP/c31"
mkdir -p "$c31"
c31_ds='select(.kind == "DaemonSet" and .metadata.name == "registry-pivot") | .spec.template.spec'
yq ea -r 'select(.kind == "ConfigMap" and .metadata.name == "registry-pivot-script") | .data["pivot.sh"]' "$TMP/render.yaml" > "$c31/pivot.sh"
c31_inits="$(yq ea -r "${c31_ds} | .initContainers | length" "$TMP/render.yaml")"
c31_to="" c31_self="" c31_sub=""
while IFS= read -r arg; do
  case "$arg" in
    --to=*) c31_to="${arg#--to=}" ;;
    --self-to=*) c31_self="${arg#--self-to=}" ;;
    node-registries) c31_sub="$arg" ;;
  esac
done < <(yq ea -r "${c31_ds} | .initContainers[0].args[]" "$TMP/render.yaml")
c31_init_render="$(yq ea -r "${c31_ds} | .initContainers[0].volumeMounts[] | select(.name == \"render\") | .mountPath" "$TMP/render.yaml")"
c31_pivot_render="$(yq ea -r "${c31_ds} | .containers[] | select(.name == \"pivot\") | .volumeMounts[] | select(.name == \"render\") | .mountPath" "$TMP/render.yaml")"
c31_k3s_mount="$(yq ea -r "${c31_ds} | .containers[] | select(.name == \"pivot\") | .volumeMounts[] | select(.name == \"node-k3s-config\") | .mountPath" "$TMP/render.yaml")"
c31_k3s_host="$(yq ea -r "${c31_ds} | .volumes[] | select(.name == \"node-k3s-config\") | .hostPath.path" "$TMP/render.yaml")"
c31_ops="$(sed -n 's/^ *sovereign_ops=//p' "$c31/pivot.sh")"
if [ "$c31_inits" != "1" ] || [ "$c31_sub" != "node-registries" ] || [ -z "$c31_to" ] || [ -z "$c31_self" ] \
   || [ "$c31_init_render" != "$c31_pivot_render" ] || [ "${c31_to%/*}" != "$c31_pivot_render" ] \
   || [ "${c31_self%/*}" != "$c31_pivot_render" ] || [ "$c31_ops" != "$c31_self" ] \
   || [ "$c31_k3s_host" != "/etc/rancher/k3s" ] || [ -z "$c31_k3s_mount" ]; then
  echo "FAIL: the registry-pivot DaemonSet does not run ONE sovereign-ops node-registries init container whose file (${c31_to}) and binary (${c31_self}) reach the pivot on the shared /render volume (pivot uses '${c31_ops}'), with /etc/rancher/k3s mounted (host '${c31_k3s_host}', inits ${c31_inits}) (SOV-250)" >&2
  exit 1
fi
{
  grep -E '^ *(node_registries|rendered_registries)=' "$c31/pivot.sh"
  echo "sovereign_ops='$c31/stub'"
  awk '/^ *keep_node_registries\(\) \{/{c=1} c{print} c&&/^ *own_node_registries\(\) \{/{o=1} o&&/^ *}$/{exit}' "$c31/pivot.sh"
} > "$c31/helpers.sh"
{
  echo '#!/bin/sh'
  echo "echo \"\$*\" >> '$c31/calls'"
  echo "exit \"\${STUB_RC:-0}\""
} > "$c31/stub"
chmod +x "$c31/stub"
c31_node="${c31_k3s_mount}/registries.yaml"
for fn in keep install compare restore own; do
  case "$fn" in
    keep|restore|own) want="node-registries ${fn} --node=${c31_node}" ;;
    *) want="node-registries ${fn} --from=${c31_to} --node=${c31_node}" ;;
  esac
  for rc in 0 1 75; do
    : > "$c31/calls"
    got_rc=0
    STUB_RC="$rc" sh -c ". '$c31/helpers.sh' && ${fn}_node_registries" || got_rc=$?
    if [ "$got_rc" != "$rc" ] || [ "$(cat "$c31/calls")" != "$want" ]; then
      echo "FAIL: step-04 ${fn}_node_registries ran '$(cat "$c31/calls")' and returned ${got_rc}; want '${want}' returning ${rc} — the node's registries file is not handled through sovereign-ops node-registries (SOV-250)" >&2
      exit 1
    fi
  done
done
# (b) no Dragonfly upstream flip is left in the pivot.
if grep -Eq 'registryMirror|local_upstream=' <<<"$pivot_block"; then
  echo "FAIL: step-04 pivot script still flips the dfdaemon registryMirror upstream; the bootstrap-kit slot sets it to the local registry (SOV-250)" >&2
  exit 1
fi
# (c) #4682: the hostAlias→ClusterIP hairpin, the gateway-HTTPS-port append, and
#     the CoreDNS registry-local.server rewrite MUST all be GONE.
if grep -q 'GATEWAY_HTTPS_PORT' <<<"$pivot_block"; then
  echo "FAIL: step-04 pivot script still carries GATEWAY_HTTPS_PORT — the dfdaemon must reach the registry via the bare external host on :443, not a :30443 append (#4682)" >&2
  exit 1
fi
if grep -q 'hostAliases' <<<"$pivot_block"; then
  echo "FAIL: step-04 pivot script still patches a registry.<fqdn> hostAlias onto the dfdaemon pod template — the external-host :443 path needs no ClusterIP hairpin (#4682)" >&2
  exit 1
fi
if grep -q 'GATEWAY_SERVICE_NAME' <<<"$pivot_block"; then
  echo "FAIL: step-04 pivot script still resolves the cilium-gateway Service ClusterIP — the external-host :443 path needs no ClusterIP resolution (#4682)" >&2
  exit 1
fi
if grep -Eq 'registry-local\.server|coredns_override' <<<"$pivot_block"; then
  echo "FAIL: step-04 pivot script still carries the CoreDNS registry-local.server rewrite — the external-host :443 path needs no in-cluster DNS override (#4682)" >&2
  exit 1
fi
# (d) the legacy per-upstream registries.yaml mirror machinery is GONE.
# Fixed-string match on the distinctive data-key / placeholder tokens the
# removed ConfigMap carried (so a passing-comment analogy like
# "registries.yaml v1's insecure_skip_verify" in another step never false-trips).
# The k3s registries.yaml itself is written again since SOV-250, rendered.
if grep -qF -e 'registries.yaml.v1:' -e 'registries.yaml.v2:' \
   -e 'registry-pivot-registries-yaml' \
   -e '__HARBOR_ROBOT_TOKEN__' "$TMP/render.yaml"; then
  echo "FAIL: the legacy registries.yaml hairpin machinery (v1/v2 mirror ConfigMap, robot-token placeholder) still renders" >&2
  exit 1
fi
# step-04 MUST stay daemonset-wait with the per-node ack convention intact.
if ! grep -q 'node.${NODE_NAME}.registriesYaml' <<<"$pivot_block"; then
  echo "FAIL: step-04 pivot script no longer writes the per-node node.<NODE>.registriesYaml ack the daemonset-wait counts (#3671)" >&2
  exit 1
fi
echo "  PASS (step-04 installs the rendered node registries file and restores the node's own; no dfdaemon flip; no hostAlias/GATEWAY_SERVICE_NAME/GATEWAY_HTTPS_PORT/CoreDNS-rewrite; legacy registries.yaml hairpin machinery removed; per-node acks preserved)"

echo "[cutover-contract] Case 34: bootstrap-kit slot 19-harbor disables the blob-redirect on the s3 store so in-cluster TLS-pinned clients never x509 on the OBS host (#4573 F2, Refs #3379)"
# #4573 F2: with the upstream-default redirect ENABLED, a registry blob GET 302s
# to a presigned obs.<region>.<sov>.nationalcloud.om URL whose cert is a
# DIFFERENT host from registry.<sov-fqdn>; containerd's host-scoped skip_verify
# (#4557), skopeo's dest/src-tls-verify, and a HelmRepo certSecretRef all trust
# ONLY the registry host -> x509 wedges the step-08 fresh-pull proof + any
# in-cluster blob fetch under the deny-egress hold. The Sovereign overlay MUST
# set harbor.persistence.imageChartStorage.disableredirect: true — ALL-LOWERCASE
# per #5302: upstream Harbor's registry-cm template reads only the lowercase
# key ({{ $storage.disableredirect }}); the camelCase spelling is silently
# dropped by Helm and left the guard INERT (#5323).
# Resolve 19-harbor.yaml robustly: the CI harness invokes this script from the
# repo ROOT as `bash <script> <chart_dir>` ($1=platform/self-sovereign-cutover/
# chart), so derive the slot path from $CHART_DIR (4 levels up to repo root)
# AND try a cwd-relative fallback for a local `cd chart && bash tests/...` run.
HARBOR_SLOT=""
for cand in \
  "${HARBOR_SLOT_OVERRIDE:-}" \
  "${CHART_DIR}/../../../clusters/_template/bootstrap-kit/19-harbor.yaml" \
  "clusters/_template/bootstrap-kit/19-harbor.yaml" \
  "../../../clusters/_template/bootstrap-kit/19-harbor.yaml" \
  "../../../../clusters/_template/bootstrap-kit/19-harbor.yaml"; do
  [ -n "$cand" ] && [ -f "$cand" ] && { HARBOR_SLOT="$cand"; break; }
done
if [ -n "$HARBOR_SLOT" ]; then
  if ! grep -Eq 'disableredirect:[[:space:]]*true' "$HARBOR_SLOT"; then
    echo "FAIL: 19-harbor.yaml does not set imageChartStorage.disableredirect: true (ALL-LOWERCASE per #5302 — camelCase is Helm-dropped/inert) — blob GETs 302 to the OBS host and x509 the in-cluster TLS-pinned cutover clients (#4573 F2)" >&2
    exit 1
  fi
  echo "  PASS (19-harbor.yaml sets imageChartStorage.disableredirect: true — registry streams blobs directly from registry.<fqdn>, no OBS 302)"
else
  echo "  SKIP (19-harbor.yaml not reachable from test cwd — chart consumed standalone)"
fi

# ── Case 30 (#4975 Refs #3379 #3695): OFFLINE-MIRROR coverage-map wiring ──────
# The systemic end of the step-08 whack-a-mole: ONE coverage map
# (offlineMirror.hostProjects) consumed by step-04 (containerd rewrite) AND
# step-08 (pre-hold checks). Step 03 no longer reads the map: its closure copy
# takes the whole signed release, so the shared image resolver ConfigMap and the
# public push-mode mirror projects went with the per-image copies. Lock in the
# wiring so a future edit can't silently drift a consumer back to a hand-list.
echo "[cutover-contract] Case 37: offline-mirror coverage map wired into steps 04/08; the image resolver is gone"
# (a) the shared resolver ConfigMap is NOT rendered: nothing reads it any more.
if grep -q 'name: cutover-offline-mirror-resolver' "$TMP/render.yaml"; then
  echo "FAIL: the deleted offline-mirror resolver ConfigMap (cutover-offline-mirror-resolver) renders again; step 03 copies the signed release by closure-copy (#4975)" >&2
  exit 1
fi
# (b) the map env is rendered in BOTH consuming steps (04/08). Count the
#     HOST_PROJECT_MAP env occurrences — must be >=2 (one per consuming step).
hpm_count=$(grep -c 'name: HOST_PROJECT_MAP' "$TMP/render.yaml")
if [ "${hpm_count}" -lt 2 ]; then
  echo "FAIL: HOST_PROJECT_MAP env present ${hpm_count}x, expected >=2 (steps 04/08 must both consume the SAME coverage map) (#4975)" >&2
  exit 1
fi
# (c) the map value carries the mothership host-swap entry (empty project) AND a
#     real upstream mapping — proving both shapes render.
if ! grep -q 'harbor.openova.io:' "$TMP/render.yaml"; then
  echo "FAIL: coverage map missing the mothership host-swap entry harbor.openova.io: (empty project) (#4975)" >&2
  exit 1
fi
if ! grep -q 'ghcr.io:proxy-ghcr' "$TMP/render.yaml"; then
  echo "FAIL: coverage map missing the ghcr.io:proxy-ghcr mapping (#4975)" >&2
  exit 1
fi
# (e) step-04 writes PER-UPSTREAM-HOST certs.d entries (NOT the _default dfdaemon
#     catch-all) and removes the legacy _default.
if ! grep -q 'write_offline_mirror_hosts' "$TMP/render.yaml"; then
  echo "FAIL: step-04 registry-pivot does not write per-upstream-host certs.d entries (write_offline_mirror_hosts) (#4975)" >&2
  exit 1
fi
# (f) step-08 runs the PRE-HOLD closure check of the release in the local Harbor.
if ! grep -q 'closure_verify' "$TMP/render.yaml"; then
  echo "FAIL: step-08 missing the pre-hold closure check (closure_verify) (#4975)" >&2
  exit 1
fi
# (g) step-08 LOCAL_REGISTRY_SUBSTR is DERIVED from the local Harbor host, NOT
#     the old literal "harbor." (which excluded the mothership tether).
if grep -A1 'name: LOCAL_REGISTRY_SUBSTR' "$TMP/render.yaml" | grep_q 'value: "harbor."'; then
  echo "FAIL: LOCAL_REGISTRY_SUBSTR still defaults to the buggy \"harbor.\" (excludes the mothership tether from the roll-set) (#4975)" >&2
  exit 1
fi
if ! grep -A1 'name: LOCAL_REGISTRY_SUBSTR' "$TMP/render.yaml" | grep_q 'value: "registry\.'; then
  echo "FAIL: LOCAL_REGISTRY_SUBSTR is not derived from the local Harbor host (registry.<fqdn>) (#4975)" >&2
  exit 1
fi
echo "  PASS (coverage map wired into steps 04/08; no image resolver; pre-hold closure check; LOCAL_REGISTRY_SUBSTR derived)"

# ── Case 31 (#4975): image-registry coverage GUARDRAIL + negative test ───────
# Every bootstrap-kit workload image host MUST be in the coverage map (or
# excluded). The guardrail's --self-test proves an un-mapped host FAILS; the
# real scan proves the current repo is 100% covered.
echo "[cutover-contract] Case 38: image-registry coverage guardrail (+ negative test)"
COVERAGE="${SCRIPT_DIR}/image-registry-coverage.sh"
if [ ! -x "${COVERAGE}" ] && [ ! -f "${COVERAGE}" ]; then
  echo "FAIL: image-registry-coverage.sh guardrail missing (#4975)" >&2
  exit 1
fi
if ! bash "${COVERAGE}" --self-test >/dev/null 2>&1; then
  echo "FAIL: coverage guardrail --self-test did not catch an un-mapped registry host (guardrail is inert) (#4975)" >&2
  exit 1
fi
if ! bash "${COVERAGE}" >/dev/null 2>&1; then
  echo "FAIL: coverage guardrail found a bootstrap-kit image host NOT in the offline-mirror map — run tests/image-registry-coverage.sh for the offender (#4975)" >&2
  exit 1
fi
echo "  PASS (guardrail negative test green; every scanned bootstrap-kit image host is covered)"

echo "[cutover-contract] Case 40: cutover step ConfigMaps re-render on helm upgrade (NO resource-policy: keep); only the status ConfigMap keeps (#4982 Finding A, Refs #3379)"
# #4982 Finding A: a cutover-step / resolver ConfigMap that carries
# helm.sh/resource-policy: keep is EXCLUDED from the helm-upgrade UPDATE set
# (catalog_blueprint_resource_policy_keep_makes_bumps_inert / #4417) — so a cutover
# that STARTED on an older chart keeps its STALE step-CMs even after the HelmRelease
# upgrades, making mid-cutover chart fixes (mirror.gcr.io mapping, --multi-arch)
# INERT (live hw239: cutover-step-08-egress-block-test label stuck at 0.1.114; the
# resolver had no mirror.gcr.io mapping despite the newer chart adding it). The
# resolver + every per-step script CM are PURE chart-derived config and MUST
# re-render on upgrade → they must NOT carry keep. ONLY the status CM
# (self-sovereign-cutover-status) keeps, to preserve mid-cutover progress across a
# chart uninstall (Case 6). This gate locks that invariant so a future edit cannot
# re-introduce the inert-mid-cutover bug (the #3668/#3710 shape that seeded #4417).
#
# #6235 — THIS GATE COULD NOT DETECT WHAT IT ASSERTS. Two defects, one line:
#
#   if awk "/^  name: ${cm}\$/,/^---\$/" render.yaml | grep -q 'helm.sh/...: keep'
#
# (1) FAIL-OPEN, and this is the dominant behaviour. The script runs under
#     `set -euo pipefail` (line 37). `grep -q` exits the instant it matches, awk
#     is then killed by SIGPIPE (141), and pipefail promotes 141 to the pipeline
#     status — so a FOUND match returns non-zero and the `if` reads it as "no
#     match". Measured on the default render: the three ranges that contain the
#     string all return rc=141. Proof by mutant — a genuine
#     `helm.sh/resource-policy: keep` added to step-05's metadata.annotations
#     renders cleanly and the pre-fix gate reports PASS on it.
#
# (2) FALSE POSITIVE when the race lands the other way. The range was the WHOLE
#     document including `data:`, and every step CM carries its shell script
#     there. #5216 (2026-07-18) added to _helpers.tpl:222 the literal line
#         # helm.sh/resource-policy: keep so nothing prunes the applied copy.
#     — a COMMENT ABOUT the annotation. When awk finishes before grep exits (a
#     short range, or scheduling), the pipeline returns 0 and Case 40 fires on
#     that comment. Observed exactly once here, on cutover-step-09, which
#     `exit 1`s the script and takes Cases 41-91 with it — including the #6198
#     and #6214 gates added the same day. Re-runs of the identical tree pass, so
#     it is a flake, not a standing red; blueprint-release.yaml has stayed green.
#
# The repair removes the pipeline entirely: `yq` reads the field, and the awk
# fallback captures into a variable before matching, so no consumer can ever
# SIGPIPE a producer again. The predicate lives in ONE function used by the real
# check, the positive half AND the control, so the control cannot drift from
# what the gate actually runs.
#
# #6262 — AND THEN THE REPAIR ITSELF WAS VERSION-DEPENDENT, which cost a
# published chart. The #6235 form was
#
#   yq 'select(.kind == "ConfigMap" and .metadata.name == "<n>")
#       | .metadata.annotations."helm.sh/resource-policy" // "none"' render.yaml
#
# run against a MULTI-DOCUMENT render. In plain (non-`ea`) mode yq evaluates the
# expression once per document, and on yq v4.44.3 — the version
# blueprint-release.yaml pins and installs on the runner — the `// "none"`
# alternative is ALSO applied to every document `select` filtered out. The status
# CM therefore answers
#
#   none\nnone\n…(18x)…\n---\nkeep
#
# not `keep`, so `[ "$(c40_keep_policy …)" != keep ]` fired and Case 40 failed the
# release build for platform/self-sovereign-cutover on merge commit 129f40f33
# (run 31734398570). 0.1.183 was never pushed; the umbrella in the SAME run
# published carrying the 0.1.183 seed pin; hw296 repinned to it and parked on
# `Ready=False SourceNotReady`, which the Phase A0 gate then read as an offender.
# Cutover dead at step 3 of 11, fourth attempt. On yq v4.53.2 the identical
# command prints one line, `keep` — so the defect is invisible on a current
# workstation and fatal on the release runner.
#
# The loop half degraded the other way and that is the worse half: for a step CM
# the same call returns `none…---…none`, which never equals `keep`, so the 12-CM
# scan Case 40 exists to run was FAIL-OPEN on the release runner.
#
# `ea` (eval-all) is the fix: it loads the whole stream as one sequence, so
# `select` REMOVES the non-matching documents rather than leaving a per-document
# result for `//` to fill in. Collect the survivors and read `[0]`. Verified
# byte-identical on yq v4.44.3 and v4.53.2 for all three cases (annotated CM →
# `keep`; CM present without the annotation → `none`; name absent → `none`).
#
# c40_keep_policy <configmap-name> <rendered-yaml> — echoes "keep" or "none".
c40_keep_policy() {
  local _name="$1" _file="$2" _meta
  if command -v yq >/dev/null 2>&1; then
    yq ea "[select(.kind == \"ConfigMap\" and .metadata.name == \"${_name}\") | .metadata.annotations.\"helm.sh/resource-policy\"] | .[0] // \"none\"" "$_file"
    return 0
  fi
  # No yq: slice ONLY the metadata block (name -> the `data:` key at column 0,
  # which always follows it) and match on the captured text, never through a
  # pipe into an early-exiting reader.
  _meta="$(awk "/^  name: ${_name}\$/,/^data:\$/" "$_file")"
  case "$_meta" in
    *"helm.sh/resource-policy: keep"*) echo keep ;;
    *) echo none ;;
  esac
}

for cm in cutover-step-03-harbor-prewarm cutover-step-04-registry-pivot \
          cutover-step-05-upstream-flip cutover-step-08-egress-block-test; do
  if ! grep -q "^  name: ${cm}$" "$TMP/render.yaml"; then
    echo "FAIL: expected ConfigMap ${cm} not found in render (Case 40 list drifted from the chart)" >&2
    exit 1
  fi
  if [ "$(c40_keep_policy "$cm" "$TMP/render.yaml")" = keep ]; then
    echo "FAIL: ConfigMap ${cm} carries helm.sh/resource-policy: keep — it will NOT re-render on a helm upgrade, so a mid-cutover chart fix is INERT (#4982 Finding A). Drop keep from step/resolver CMs; only self-sovereign-cutover-status keeps." >&2
    exit 1
  fi
done
# Positive half of the invariant: the status CM MUST keep (mirror of Case 6, kept
# here so Case 40 fully specifies the keep policy across ALL cutover ConfigMaps).
# Presence first, so "the CM vanished from the render" can never be reported as a
# keep-policy verdict — c40_keep_policy answers "none" for an absent name.
if ! grep -q '^  name: self-sovereign-cutover-status$' "$TMP/render.yaml"; then
  echo "FAIL: the self-sovereign-cutover-status ConfigMap is not in the render at all — mid-cutover progress would not survive a chart uninstall (#4982 Finding A / Case 6)" >&2
  exit 1
fi
if [ "$(c40_keep_policy self-sovereign-cutover-status "$TMP/render.yaml")" != keep ]; then
  echo "FAIL: self-sovereign-cutover-status ConfigMap must carry helm.sh/resource-policy: keep to preserve mid-cutover progress (#4982 Finding A / Case 6)" >&2
  exit 1
fi
# CONTROL — this is the assertion the pre-#6235 gate silently failed, so it is
# the one that must be executed rather than reasoned about. A step-shaped CM
# carrying a REAL metadata.annotations keep, run through the SAME function the
# loop above calls, must come back "keep". Without it the repair could have
# swapped a flaky false positive for a permanently dead gate and looked greener.
#
# #6262 — THE CONTROL FIXTURE IS MULTI-DOCUMENT, and that is the whole point of
# it. The #6235 control was a SINGLE-document file, and every yq-version defect
# in this predicate lives in multi-document streaming: with one document there is
# nothing for `select` to filter out, so `// "none"` has no spurious document to
# fire on and v4.44.3 and v4.53.2 agree. The control therefore passed on the exact
# runner where the real check was both false-failing (status CM) and fail-open
# (the 12-CM loop). A control that cannot reproduce the shape the real check runs
# against proves nothing — keep decoy documents on BOTH sides of the annotated one.
cat > "$TMP/c40-control.yaml" <<'C40CTL'
apiVersion: v1
kind: ConfigMap
metadata:
  name: cutover-step-97-decoy-before
data:
  stepName: decoy
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: cutover-step-99-control
  annotations:
    helm.sh/resource-policy: keep
data:
  stepName: control
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: cutover-step-98-decoy-after
data:
  stepName: decoy
C40CTL
if [ "$(c40_keep_policy cutover-step-99-control "$TMP/c40-control.yaml")" != keep ]; then
  echo "FAIL: CONTROL — the annotation-anchored keep check did NOT detect a genuine metadata.annotations keep on a step CM inside a MULTI-DOCUMENT stream; Case 40's positive half is dead again (#6262, #6235, #4982 Finding A)" >&2
  exit 1
fi
# CONTROL 1b — the fail-open half. A CM with NO keep annotation, sitting in the
# SAME multi-document stream as one that has it, must read "none". On yq v4.44.3
# the pre-#6262 predicate answered `none…---…none` here: never equal to "keep",
# so the loop above could not have caught a real keep on any step CM.
for _decoy in cutover-step-97-decoy-before cutover-step-98-decoy-after; do
  if [ "$(c40_keep_policy "$_decoy" "$TMP/c40-control.yaml")" != none ]; then
    echo "FAIL: CONTROL — an UNannotated CM in a multi-document stream did not read \"none\" (got \"$(c40_keep_policy "$_decoy" "$TMP/c40-control.yaml")\"); the step-CM loop above cannot detect a real keep and Case 40 is fail-open (#6262)" >&2
    exit 1
  fi
done
# CONTROL 2 — a COMMENT about the annotation inside a step's script body (the
# _helpers.tpl comment that caused the #6235 false positive; that helper left the
# chart with the deleted steps) must NOT read as a keep. The fixture keeps the
# shape that tripped the gate: the phrase in a data body, a sibling document after.
printf '%s\n' 'apiVersion: v1' 'kind: ConfigMap' 'metadata:' '  name: cutover-step-96-body' 'data:' \
  '  stepName: body' '  run.sh: |' '    # helm.sh/resource-policy: keep so nothing prunes the applied copy.' '---' \
  'apiVersion: v1' 'kind: ConfigMap' 'metadata:' '  name: cutover-step-95-after' 'data:' '  stepName: after' \
  > "$TMP/c40-control2.yaml"
if [ "$(c40_keep_policy cutover-step-96-body "$TMP/c40-control2.yaml")" != none ]; then
  echo "FAIL: CONTROL 2 — a step CM whose SCRIPT BODY mentions helm.sh/resource-policy: keep was read as carrying the annotation; the #6235 body/metadata confusion is back" >&2
  exit 1
fi
echo "  PASS (4 step CMs re-render on upgrade; only the status CM keeps; CONTROL proves a real metadata keep is caught AND an unannotated sibling reads none inside a multi-document stream, CONTROL 2 proves a script-body comment is not read as the annotation)"

echo "[cutover-contract] Case 41: Step-03 harbor-prewarm has a settled-roll pre-flight (Phase A0) that fail-closes on a mid-roll env BEFORE the closure copy (#4982 Finding B, Refs #3379)"
# #4982 Finding B: harbor-prewarm mirrors the RUNNING / declared-template image
# tags; if a HelmRelease or Deployment/StatefulSet is mid-roll (a bootstrap-kit pin
# bumped but not yet reconciled) the cutover later rolls those workloads to the
# DESIRED chart-pinned tags that were NEVER mirrored → step-06 readiness sample +
# step-08 pre-hold completeness HEAD 404 (live hw239: umbrella running 1.4.1086 vs
# pin 1.4.1088; catalyst-api/ui running :3412183 vs desired :00b6cfe). Phase A0
# REFUSES to build the mirror while the host cluster is unsettled, naming every
# offender (env still PRE-PIVOT / intact). Slice step-03's CM (up to step-04's
# cutover-order:"5").
awk '/cutover-step-03-harbor-prewarm/{c=1} c{print} c&&/cutover-order: "5"/{exit}' "$TMP/render.yaml" > "$TMP/prewarm_a0_block.txt"
[ -s "$TMP/prewarm_a0_block.txt" ] || cp "$TMP/render.yaml" "$TMP/prewarm_a0_block.txt"
if ! grep -q 'Phase A0: settled-roll pre-flight' "$TMP/prewarm_a0_block.txt"; then
  echo "FAIL: Step-03 is missing the Phase A0 settled-roll pre-flight — harbor-prewarm would mirror running tags the cutover then rolls away from (#4982 Finding B)" >&2
  exit 1
fi
# The gate MUST enumerate pending HelmReleases (the pin-bump drift source).
# #5391: the reads go through srp_kubectl_json — a bounded-retry reader that
# FAIL-CLOSES when the inventory cannot be read (the pre-#5391 bare
# `kubectl ... || true` silently PASSED the gate on a read failure).
if ! grep -q 'srp_kubectl_json helmreleases -A' "$TMP/prewarm_a0_block.txt"; then
  echo "FAIL: Phase A0 does not inspect HelmReleases for a pending roll (observedGeneration/Ready) via the fail-closed srp_kubectl_json reader — the pin-bump drift (running != desired) would slip through (#4982/#5391)" >&2
  exit 1
fi
# ...AND pending Deployments/StatefulSets.
if ! grep -q 'srp_kubectl_json deployments,statefulsets -A' "$TMP/prewarm_a0_block.txt"; then
  echo "FAIL: Phase A0 does not inspect Deployments/StatefulSets for a pending rollout via the fail-closed srp_kubectl_json reader (#4982/#5391)" >&2
  exit 1
fi
# The reader itself must refuse to fail open — a gate that cannot read the
# roll state must not certify the env settled.
if ! grep -q 'refusing to fail open' "$TMP/prewarm_a0_block.txt"; then
  echo "FAIL: Phase A0 no longer fail-closes when the HR/workload inventory is unreadable (#5391)" >&2
  exit 1
fi
# It MUST fail-CLOSED (exit 1) on an unsettled env, gated behind the
# SETTLED_ROLL_PREFLIGHT toggle so an operator can override on a confirmed env.
if ! grep -q 'name: SETTLED_ROLL_PREFLIGHT' "$TMP/prewarm_a0_block.txt"; then
  echo "FAIL: Phase A0 is not gated behind the SETTLED_ROLL_PREFLIGHT toggle env (#4982)" >&2
  exit 1
fi
# The pre-flight MUST run BEFORE the closure copy so a fail leaves the
# env pre-pivot (nothing mirrored/pivoted yet).
a0_line=$(grep -n 'Phase A0: settled-roll pre-flight' "$TMP/prewarm_a0_block.txt" | head1 | cut -d: -f1)
enum_line=$(grep -n 'closure-copy of release' "$TMP/prewarm_a0_block.txt" | head1 | cut -d: -f1)
if [ -z "${a0_line}" ] || [ -z "${enum_line}" ] || [ "${a0_line}" -ge "${enum_line}" ]; then
  echo "FAIL: Phase A0 settled-roll pre-flight must run BEFORE the closure copy (fail-closed while still pre-pivot) (#4982)" >&2
  exit 1
fi
# Default posture is ENABLED (fail-closed): the rendered toggle env is "true".
if ! grep -A1 'name: SETTLED_ROLL_PREFLIGHT' "$TMP/prewarm_a0_block.txt" | grep_q 'value: "true"'; then
  echo "FAIL: settled-roll pre-flight must DEFAULT to enabled (SETTLED_ROLL_PREFLIGHT rendered value != \"true\") (#4982)" >&2
  exit 1
fi
echo "  PASS (Step-03 Phase A0 settled-roll pre-flight fail-closes on a mid-roll env before the mirror is built; default enabled)"

echo "[cutover-contract] Case 44: step-04 registry-pivot pins registry.<fqdn> on the NODE /etc/hosts to the gateway VIP so the local-registry pull never depends on public DNS (#5007, Refs #4682 #3379)"
# hw241 live: post-pivot a fresh catalyst-api pull dialed the DEAD *.omantel.biz
# wildcard IP (49.12.16.160) because the NODE resolver returned the wildcard for
# registry.<fqdn>. The pivot now maintains a node /etc/hosts pin
# `<gateway-VIP> registry.<fqdn>` (VIP derived at runtime from the cilium-gateway
# LB Service ingress IP, HOST_IP fallback for the hostNetwork model) so containerd
# resolves the local registry DIRECTLY — no public DNS wildcard-vs-specific race.
pin_block="$(awk '/name: registry-pivot-script/{c=1} c{print} c&&/^---/{if(seen)exit; seen=1}' "$TMP/render.yaml")"
# (1) the DaemonSet mounts the node /etc/hosts (hostPath File).
if ! grep -q 'path: /etc/hosts' "$TMP/render.yaml"; then
  echo "FAIL: step-04 registry-pivot does not mount the node /etc/hosts — can't pin registry.<fqdn> (#5007)" >&2
  exit 1
fi
# (2) the pivot script derives the gateway VIP from the LB Service ingress IP (DNS-free).
if ! grep -q 'resolve_gateway_vip()' <<<"$pin_block"; then
  echo "FAIL: step-04 pivot script missing resolve_gateway_vip() — the DNS-free gateway VIP derivation (#5007)" >&2
  exit 1
fi
if ! grep -qF 'loadBalancer.ingress[0].ip' <<<"$pin_block"; then
  echo "FAIL: step-04 pivot script does not read the cilium-gateway LB Service ingress IP for the pin (#5007)" >&2
  exit 1
fi
# (3) the pin is written to (and removed from, on rollback) the node /etc/hosts.
if ! grep -q 'write_local_registry_pin' <<<"$pin_block"; then
  echo "FAIL: step-04 pivot script missing write_local_registry_pin — the node /etc/hosts pin (#5007)" >&2
  exit 1
fi
if ! grep -q 'remove_local_registry_pin' <<<"$pin_block"; then
  echo "FAIL: step-04 pivot script does not remove the /etc/hosts pin on rollback (v1) (#5007)" >&2
  exit 1
fi
# (4) the pin must NOT depend on DNS: no getent/nslookup/dig of registry.<fqdn> in
# the VIP derivation. (The derivation is K8s-API + HOST_IP only.)
if grep -Eq 'resolve_gateway_vip[^}]*(getent|nslookup|dig )' <<<"$pin_block"; then
  echo "FAIL: step-04 gateway VIP derivation must be DNS-free (K8s-API + HOST_IP only) (#5007)" >&2
  exit 1
fi
# (5) hostNetwork-gateway fallback to the node's own IP (status.hostIP → HOST_IP).
if ! grep -q 'name: HOST_IP' "$TMP/render.yaml"; then
  echo "FAIL: step-04 DaemonSet does not expose HOST_IP (status.hostIP) — the hostNetwork pin fallback (#5007)" >&2
  exit 1
fi
# (6) default enabled (fail-safe robustness posture).
if ! grep -A1 'name: LOCAL_REGISTRY_PIN_ENABLED' "$TMP/render.yaml" | grep_q 'value: "true"'; then
  echo "FAIL: LOCAL_REGISTRY_PIN_ENABLED must DEFAULT to enabled (rendered value != \"true\") (#5007)" >&2
  exit 1
fi
echo "  PASS (step-04 pins registry.<fqdn> to the gateway VIP on the node /etc/hosts; LB-ingress VIP with HOST_IP hostNetwork fallback; DNS-free; removed on rollback; default enabled)"

echo "[cutover-contract] Case 47: Step-08 deny-egress hold leaves open each region's own cloud, read from that region's variables (SOV-679, was #5017)"
# The chart carries no cloud's address: a value or an env of the Job would be the
# first region's for every region. tests/egress-hold-own-cloud.sh runs the blocks.
if grep_q 'PROVIDER_API_CIDRS$\|allowProviderCIDRs' "$TMP/render.yaml"; then
  echo "FAIL: the Step-08 Job is given one cloud's API ranges for every region (SOV-679)" >&2
  exit 1
fi
if ! grep_q '/ops/sovereign-ops cloud-opening --out /work/cloud-opening --variables-namespace "flux-system" --variables-name "sovereign-variables"' "$TMP/render.yaml"; then
  echo "FAIL: Step-08 does not read each region's own cloud opening from its variables (SOV-679)" >&2
  exit 1
fi
echo "  PASS (no cloud's address in the chart; the openings come from each region's variables)"

echo "[cutover-contract] Case 48: Step-08 fresh-pull budget — 600s default + per-node DaemonSet scaling (#5022, hw242 run 3)"
# A 6-node DaemonSet rolls per-node SEQUENTIALLY under RollingUpdate
# (maxUnavailable:1); the flat 240s budget FAILed registry-pivot + falco
# spuriously. Locks: (1) values default timeoutSeconds=600 reaches the Job
# env; (2) the DS per-node budget env renders (default 120); (3) the script
# computes a daemonset-scaled roll_timeout from desiredNumberScheduled and
# uses it for `kubectl rollout status`.
if ! grep -A1 'name: FRESH_PULL_TIMEOUT' "$TMP/render.yaml" | grep_q 'value: "600"'; then
  echo "FAIL: freshPullProof.timeoutSeconds default must be 600 (multi-node DS sequential pulls blew 240s live) (#5022)" >&2
  exit 1
fi
if ! grep -A1 'name: FRESH_PULL_DS_PER_NODE' "$TMP/render.yaml" | grep_q 'value: "120"'; then
  echo "FAIL: FRESH_PULL_DS_PER_NODE env missing or default != 120 (#5022)" >&2
  exit 1
fi
step08_all="$(awk '/cutover-order: "6"/{c=1} c{print}' "$TMP/render.yaml")"
if ! grep -q 'desiredNumberScheduled' <<<"$step08_all"; then
  echo "FAIL: roll_and_check_workload does not scale the DaemonSet budget from desiredNumberScheduled (#5022)" >&2
  exit 1
fi
if ! grep -q -- '--timeout="${roll_timeout}s"' <<<"$step08_all"; then
  echo "FAIL: rollout status must use the computed \${roll_timeout} budget, not the flat FRESH_PULL_TIMEOUT (#5022)" >&2
  exit 1
fi
echo "  PASS (600s default; DS budget = max(default, nodes x 120s); rollout status uses the computed budget)"

echo "[cutover-contract] Case 49: Step-08 roll-set NEVER includes the registry-pivot DaemonSet — the pivot mechanism itself is excluded by name (#5022, hw242 run 3)"
# Rolling catalyst/registry-pivot mid-hold is recursive: a mid-roll node
# briefly loses the certs.d/hosts pivot exactly while other workloads'
# fresh pulls are being proven on that node, and its readiness gate
# (first-reconcile-pass) was already asserted by the step-04
# daemonset-wait + per-node v2 ACKs.
if ! grep -A1 'name: FRESH_PULL_EXCLUDE_WORKLOADS' "$TMP/render.yaml" | grep_q -E 'value: "[^"]*catalyst/registry-pivot'; then
  echo "FAIL: FRESH_PULL_EXCLUDE_WORKLOADS default must carry catalyst/registry-pivot (#5022)" >&2
  exit 1
fi
if ! grep -q 'for _w in ${FRESH_PULL_EXCLUDE_WORKLOADS}' <<<"$step08_all"; then
  echo "FAIL: run_fresh_pull_all has no name-scoped workload-exclusion loop (#5022)" >&2
  exit 1
fi
echo "  PASS (registry-pivot excluded from the roll-set by ns/name; values-overridable)"

echo "[cutover-contract] Case 50: the rendered HOST_PROJECT_MAP carries the MOTHERSHIP Harbor host harbor.openova.io (host-swap) (#5026, hw243)"
# awk slicer: dedents a `    <name>() { ... }` shell fn from a rendered template.
_slice_fn() { awk -v fn="$2" '
  !st && $0 ~ "^[[:space:]]*"fn"\\(\\) \\{" { match($0,/^[[:space:]]*/); ind=substr($0,1,RLENGTH); st=1 }
  st { l=$0; sub("^"ind,"",l); print l; if (l=="}") exit }
' "$1"; }
# The rendered HOST_PROJECT_MAP env MUST carry harbor.openova.io so
# the guarantee (helpers.tpl) is regression-proof against a values-overlay drop.
if ! grep -A1 'name: HOST_PROJECT_MAP' "$TMP/render.yaml" | grep_q 'harbor.openova.io:'; then
  echo "FAIL: rendered HOST_PROJECT_MAP does not carry the mothership host harbor.openova.io: (host-swap) (#5026)" >&2
  exit 1
fi
echo "  PASS (the coverage map guarantees the mothership host)"

echo "[cutover-contract] Case 51: step 08 checks the image hosts of every region before the hold, as a hard gate, with the redirect map of step 04 (#5026 #5036 SOV-680)"
# What passes and what is an offender (a redirected host, the local registry, a
# ref without a host, an exception, a node that did not acknowledge its redirects,
# a region that cannot be read) is tested in Go:
# core/cmd/sovereign-ops/internal/imagehosts/imagehosts_test.go. Here: the step runs
# it, gives it the map, and a red result ends the step before the hold.
helm template smoke . --show-only templates/08-egress-block-test-job.yaml > "$TMP/r08.yaml"
_c51="$TMP/lint51"; mkdir -p "$_c51/work"
yq -r '.data.podSpec' "$TMP/r08.yaml" | yq -r '.containers[] | select(.name == "egress-block-test") | .args[0]' > "$_c51/step.sh"
awk '/^# image-hosts BEGIN$/ {f=1} f {print} /^# image-hosts END$/ {exit}' "$_c51/step.sh" | sed -e "s#/work/#$_c51/work/#g" -e "s#/ops/sovereign-ops#$_c51/sovereign-ops#g" > "$_c51/block.sh"
_l51=$(grep -n '^# image-hosts BEGIN$' "$_c51/step.sh" | cut -d: -f1)
_h51=$(grep -n -m1 'kubectl apply -f /work/egress-deny.yaml' "$_c51/step.sh" | cut -d: -f1)
if [ -z "$_l51" ] || [ -z "$_h51" ] || [ "$_l51" -ge "$_h51" ]; then
  echo "FAIL: step 08 does not check the image hosts before the hold (#5026)" >&2; exit 1
fi
for _e in HOST_PROJECT_MAP EXCLUDED_HOSTS EXCLUDED_SUBSTRINGS LOCAL_REGISTRY_HOST CUTOVER_NAMESPACE STATUS_CONFIGMAP; do
  grep -q -- "- name: $_e\$" "$TMP/r08.yaml" || { echo "FAIL: step 08 has no $_e, which image-hosts reads (#5036)" >&2; exit 1; }
done
cat > "$_c51/sovereign-ops" <<'MOCK'
#!/bin/sh
[ "$*" = image-hosts ] || { echo "unexpected: $*" >&2; exit 1; }
cat "$ANSWER"
! grep -q '"result":"failed"' "$ANSWER"
MOCK
chmod +x "$_c51/sovereign-ops"
_run51() {
  ( set +e
    ANSWER="$1" sh -c 'set -eu; PODSPEC_REFHOST_LINT=true; RUN_ID=7
      step_fail() { echo "STEP_FAIL: $1"; exit 1; }
      status_record() { echo "RECORD $1=$2"; }
      . "$0"; echo WENT-ON' "$_c51/block.sh" 2>&1; true )
}
printf '%s\n' '{"command":"image-hosts","result":"success","evidence":["region primary: 4 image references read, 2 nodes pull from the Sovereign'"'"'s registry alone","region primary: on the host network, not selected by the hold: kube-system/a kube-system/b","region second: 1 image references read, 1 nodes pull from the Sovereign'"'"'s registry alone","region second: on the host network, not selected by the hold: "],"error":""}' > "$_c51/good"
printf '%s\n' '{"command":"image-hosts","result":"failed","evidence":["region primary: 4 image references read, 2 nodes pull from the Sovereign'"'"'s registry alone"],"error":"region second: UNCOVERED bad/app [c] origin.example/x:1 (host:origin.example)\nregion second: UNCOVERED bad/b [c] origin.example/y:1 (host:origin.example)"}' > "$_c51/bad"
_o=$(_run51 "$_c51/good")
if ! grep -qx 'WENT-ON' <<<"$_o" || ! grep -qxF 'RECORD step.egress-block-test.region.primary.hostNetwork=7:kube-system/a kube-system/b' <<<"$_o" || ! grep -qxF 'RECORD step.egress-block-test.region.second.hostNetwork=7:' <<<"$_o"; then
  printf 'FAIL: clean image hosts do not pass, or the Pods on the host network are not recorded; output:\n%s\n' "$_o" >&2; exit 1
fi
_o=$(_run51 "$_c51/bad")
if grep -q 'WENT-ON' <<<"$_o" || ! grep -q '^STEP_FAIL: ref-host lint FAILED before the hold' <<<"$_o" || [ "$(grep -c 'image hosts: region second: UNCOVERED bad/' <<<"$_o")" != 2 ]; then
  printf 'FAIL: an image host of the second region does not end the step with every offender named; output:\n%s\n' "$_o" >&2; exit 1
fi
echo "  PASS (every region's image hosts are a hard gate before the hold; the Pods on the host network are recorded)"

echo "[cutover-contract] Case 52: the PRE-pivot step-03 closure-copy PUSH DEST uses HARBOR_PUBLIC_URL behind a readiness probe — Harbor's bearer realm is hard-https on the echoed host (#5036, #5051)"
# hw246 (dep c38c437f, omani.works): step 03 (harbor-prewarm) runs PRE-pivot,
# BEFORE step-04 pins registry.<fqdn> in the node /etc/hosts (#5007). Harbor
# advertises its bearer-token realm as https://<request-host>/service/token and
# nothing in-cluster terminates TLS, so the push dest MUST be the public host,
# behind a bounded readiness probe that waits out a pre-pivot DNS flake instead
# of failing blind. (The Harbor REST API dials of the deleted harbor-projects
# step are gone with it: the kit's registry-projects Job creates the projects.)
# Slice the step's ConfigMap block from its name to the next step's name (render
# order is filename order: 03 < 04).
awk '/name: cutover-step-03-harbor-prewarm/{c=1} /name: cutover-step-04-registry-pivot/{c=0} c' "$TMP/render.yaml" > "$TMP/s03.yaml"
if [ ! -s "$TMP/s03.yaml" ]; then
  echo "FAIL: could not slice the step-03 ConfigMap block from the render (#5036)" >&2
  exit 1
fi
if grep -q 'name: cutover-step-02-harbor-projects' "$TMP/render.yaml"; then
  echo "FAIL: the deleted step-02 harbor-projects renders again; the kit's registry-projects Job creates the projects" >&2
  exit 1
fi
# (c) Step-03 harbor-prewarm: the closure-copy PUSH host derives from the public URL,
#     behind the bounded readiness probe.
if ! grep -qF 'HARBOR_HOST=$(printf '"'"'%s'"'"' "${HARBOR_PUBLIC_URL}"' "$TMP/s03.yaml"; then
  echo "FAIL: step-03 harbor-prewarm push HARBOR_HOST is not derived from HARBOR_PUBLIC_URL — Harbor advertises its bearer-token realm as https://<request-host>/service/token and nothing in-cluster terminates TLS, so an in-cluster push dest can NEVER complete (#5051)" >&2
  exit 1
fi
if ! grep -qF 'public-dest readiness probe' "$TMP/s03.yaml"; then
  echo "FAIL: step-03 lacks the bounded public-dest readiness probe — without it a pre-pivot DNS flake (hw246 #5037) fails copies blind instead of waiting/failing loud (#5051)" >&2
  exit 1
fi
if ! grep -qF -- '--to "${HARBOR_HOST}"' "$TMP/s03.yaml"; then
  echo "FAIL: step-03 closure copy does not push to HARBOR_HOST, the probed public dest (#5051)" >&2
  exit 1
fi
echo "  PASS (the step-03 closure-copy dest is HARBOR_PUBLIC_URL behind a readiness probe per the #5051 realm invariant; no step-02 renders)"

# ── Case 54 (#5051 round 2): step-03 push dest = PUBLIC host + fail-loud probe ─
# Harbor builds its bearer-token realm as https://<request-host>/service/token
# (host echoed, scheme HARD-https — probed live on hw250 across harbor-core:80,
# nginx harbor:80, and the public URL) and NO in-cluster harbor Service
# terminates TLS. An in-cluster skopeo dest therefore can NEVER complete the
# token flow (0/136 twice on hw250: bare host → :443 black-hole; :80 host →
# https-on-plaintext). The dest MUST be the public host; the pre-pivot DNS
# flake (#5037/hw246) is covered by a bounded readiness probe that fails LOUD.
echo "[cutover-contract] Case 54: step-03 push dest is PUBLIC + probe fails loud (#5051)"
if grep -qF 'HARBOR_HOST=$(printf '"'"'%s'"'"' "${HARBOR_INTERNAL_URL}"' "$TMP/s03.yaml"; then
  echo "FAIL: step-03 derives the closure-copy push HARBOR_HOST from HARBOR_INTERNAL_URL — the in-cluster token flow is structurally broken (#5051)" >&2
  exit 1
fi
if ! grep -qF 'never became ready after 40 probes' "$TMP/s03.yaml"; then
  echo "FAIL: step-03 public-dest probe does not fail loud after its bounded window (#5051)" >&2
  exit 1
fi
echo "  PASS (#5051 contract: closure-copy dest is the public host; readiness probe bounded + fail-loud; in-cluster dest derivation gone)"

# ── Case 55 (#5007 round 2): step-04 pin derivation handles ClusterIP gateway ─
# The §854 ELB-direct model keeps the gateway Service present as type=ClusterIP
# (cilium assigns NO VIP ever) while hostNetwork envoy serves node:443. The
# resolve_gateway_vip 200-branch must split on .spec.type and pin HOST_IP for
# non-LoadBalancer Services — else the /etc/hosts registry pin defers forever
# (hw250 live: 'LB VIP pending / API miss' on every sweep) and nodes stay
# exposed to the #5007 stale-wildcard defect.
echo "[cutover-contract] Case 55: step-04 pin derivation splits on Service type (#5007)"
awk '/name: cutover-step-04-registry-pivot/{c=1} /name: cutover-step-05/{c=0} c' "$TMP/render.yaml" > "$TMP/s04.yaml" || true
[ -s "$TMP/s04.yaml" ] || cp "$TMP/render.yaml" "$TMP/s04.yaml"
if ! grep -qF 'svc_type=$(printf' "$TMP/s04.yaml"; then
  echo "FAIL: step-04 resolve_gateway_vip does not inspect Service .spec.type — ClusterIP gateway (ELB-direct §854) defers the registry pin forever (#5007)" >&2
  exit 1
fi
if ! grep -qF '"${svc_type}" = "LoadBalancer"' "$TMP/s04.yaml"; then
  echo "FAIL: step-04 pin derivation lacks the LoadBalancer/ClusterIP split (#5007)" >&2
  exit 1
fi
echo "  PASS (#5007 contract: 200-branch splits on .spec.type — LB uses VIP-or-defer, non-LB pins HOST_IP like the hostNetwork branch)"

# ── Case 56 (#5074 #5065 #5059): step-08 roll-set minimization ─────────────
# The per-workload excludeWorkloads list was whack-a-mole (oauth2-proxy #5059
# → falco #5065 → CSI drivers #5074). rollSetMode=minimal (NEW DEFAULT) must
# exclude infra by RULE: (a) infra namespaces (kube-system/huawei-evs-csi/
# catalyst) skip unless allowlisted, (b) DaemonSets in infra namespaces are
# NEVER rolled — even when NOT in the name-based exclude list. It rolls a
# representative sample (representativeNamespaces + Deployment top-up to the
# per-region floor). rollSetMode=full must keep the LEGACY sweep unchanged:
# every non-local-registry workload rolls, including infra DaemonSets.
echo "[cutover-contract] Case 56: step-08 roll-set mode — minimal excludes infra-ns DaemonSets by RULE + rolls the representative sample; full mode legacy-unchanged (#5074 #5065 #5059)"
# Static: the mode + rule knobs must reach the Job env with the new defaults.
if ! grep -A1 'name: FRESH_PULL_ROLL_SET_MODE' "$TMP/render.yaml" | grep_q 'value: "minimal"'; then
  echo "FAIL: freshPullProof.rollSetMode default must be \"minimal\" (#5074 #5065 #5059)" >&2
  exit 1
fi
_infra_env=$(grep -A1 'name: FRESH_PULL_INFRA_NAMESPACES' "$TMP/render.yaml" | tail -1)
for _ns in kube-system huawei-evs-csi catalyst; do
  if ! grep -q "$_ns" <<<"$_infra_env"; then
    echo "FAIL: FRESH_PULL_INFRA_NAMESPACES default must carry $_ns (#5074)" >&2
    exit 1
  fi
done
if ! grep -A1 'name: FRESH_PULL_MIN_REPS_PER_REGION' "$TMP/render.yaml" | grep_q 'value: "12"'; then
  echo "FAIL: freshPullProof.minRepresentativesPerRegion default must be 12 (#5065)" >&2
  exit 1
fi
_reps_env=$(grep -A1 'name: FRESH_PULL_REPRESENTATIVE_NAMESPACES' "$TMP/render.yaml" | tail -1)
for _ns in flux-system gitea harbor keycloak grafana model-serving; do
  if ! grep -q "$_ns" <<<"$_reps_env"; then
    echo "FAIL: FRESH_PULL_REPRESENTATIVE_NAMESPACES default must span $_ns (#5065)" >&2
    exit 1
  fi
done
# The public model site is closed like the other outside sites: the hold names
# it, and the active call-home check dials it.
for _env in UPSTREAM_HOSTS CALL_HOME_HOSTS; do
  if ! grep -A1 "name: $_env\$" "$TMP/render.yaml" | grep_q 'huggingface.co'; then
    echo "FAIL: step 08's $_env must name the public model site huggingface.co" >&2
    exit 1
  fi
done
# Behavioral: slice run_fresh_pull_all, stub roll_and_check_workload, mock
# kubectl enumeration. Fixture (all classes): local-ref ordinary apps in the
# representative namespaces (gitea/flux-system/harbor/keycloak) + a non-rep
# local-ref Deployment (orgapp/web, the top-up) + infra-namespace workloads
# that are NOT name-excluded (the whole point: the RULE must catch them) —
# huawei-evs-csi/csi-evs-node DS, kube-system/hcloud-csi-node DS,
# kube-system/hubble-ui-oauth2-proxy Deploy, catalyst/some-operator Deploy —
# + a non-infra DaemonSet (falco/falco) that minimal's Deployment-only top-up
# must not add.
_c56="$TMP/rollset56"; mkdir -p "$_c56/bin" "$_c56/work"
helm template smoke . --show-only templates/08-egress-block-test-job.yaml > "$TMP/r08c56.yaml"
_slice_fn "$TMP/r08c56.yaml" run_fresh_pull_all | sed 's#/work/#'"$_c56"'/work/#g' > "$_c56/sweep.sh"
# run_fresh_pull_all now calls the #5091 rule-c detector — slice + source it too
# so the real (both-functions-present) environment is reproduced. The Case-56
# mock kubectl returns no PVCs for these fixtures, so rule c finds nothing to
# skip and the roll-set behaviour asserted below is unchanged (Case 57 exercises
# rule c's skip path against RWO-EVS fixtures).
_slice_fn "$TMP/r08c56.yaml" workload_rwo_evs_reason > "$_c56/rwo.sh"
if ! grep -q 'run_fresh_pull_all() {' "$_c56/sweep.sh"; then
  echo "FAIL: could not slice run_fresh_pull_all from step-08 (#5074)" >&2; exit 1
fi
if ! grep -q 'workload_rwo_evs_reason() {' "$_c56/rwo.sh"; then
  echo "FAIL: could not slice workload_rwo_evs_reason from step-08 (#5074 / #5091)" >&2; exit 1
fi
cat > "$_c56/bin/kubectl" <<'MOCK'
#!/bin/sh
if [ "$2" = "nodes" ]; then printf 'af-north-1\naf-north-1\n'; exit 0; fi
if [ "$3" = "-A" ]; then
  case "$2" in
    deployments)
      printf 'deployment gitea gitea=registry.t99.omani.works/proxy-ghcr/go-gitea/gitea:1.22 \n'
      printf 'deployment flux-system source-controller=registry.t99.omani.works/proxy-ghcr/fluxcd/source-controller:v1.3 \n'
      printf 'deployment harbor harbor-core=registry.t99.omani.works/proxy-dockerhub/goharbor/harbor-core:v2.11 \n'
      printf 'deployment kube-system hubble-ui-oauth2-proxy=quay.io/oauth2_proxy/oauth2-proxy:v7.6 \n'
      printf 'deployment catalyst some-operator=registry.t99.omani.works/openova-io/op:1.0 \n'
      printf 'deployment orgapp web=registry.t99.omani.works/proxy-dockerhub/library/nginx:1.27 \n'
      printf 'deployment model-serving bge=registry.t99.omani.works/proxy-dockerhub/michaelf34/infinity:0.0.78-cpu \n'
      printf 'deployment model-serving speech=registry.t99.omani.works/proxy-ghcr/speaches-ai/speaches:0.8.3-cpu \n'
      ;;
    daemonsets)
      printf 'daemonset huawei-evs-csi csi-evs-node=harbor.openova.io/proxy-swr/csi-evs:v2.1 \n'
      printf 'daemonset kube-system hcloud-csi-node=registry.k8s.io/sig-storage/csi-node-driver-registrar:v2.9 \n'
      printf 'daemonset falco falco=registry.t99.omani.works/proxy-dockerhub/falcosecurity/falco:0.38 \n'
      ;;
    statefulsets)
      printf 'statefulset keycloak keycloak=registry.t99.omani.works/proxy-quay/keycloak/keycloak:26.0 \n'
      ;;
  esac
  exit 0
fi
exit 0
MOCK
chmod +x "$_c56/bin/kubectl"
_run56() { # $1 = FRESH_PULL_ROLL_SET_MODE
  ( set +e; set -u
    export PATH="$_c56/bin:$PATH"
    export FRESH_PULL_ROLL_SET_MODE="$1"
    export LOCAL_REGISTRY_SUBSTR="registry.t99.omani.works"
    export FRESH_PULL_EXCLUDE="catalyst-api"
    export EXCLUDED_HOSTS="xpkg.upbound.io"
    export EXCLUDED_SUBSTRINGS="rancher/k3s loft-sh/vcluster"
    # Deliberately ONLY the historic default — the infra CSI/oauth2-proxy
    # fixtures are NOT name-excluded, so only the minimal-mode RULE can skip
    # them (the whole Case).
    export FRESH_PULL_EXCLUDE_WORKLOADS="catalyst/registry-pivot"
    export FRESH_PULL_INFRA_NAMESPACES="kube-system huawei-evs-csi catalyst"
    export FRESH_PULL_INFRA_ALLOWLIST=""
    export FRESH_PULL_MIN_REPS_PER_REGION="12"
    export FRESH_PULL_REPRESENTATIVE_NAMESPACES="flux-system gitea harbor keycloak grafana model-serving"
    . "$_c56/rwo.sh"
    . "$_c56/sweep.sh"
    roll_and_check_workload() { echo "ROLLED $1 $2/$3"; return 0; }
    : > "$_c56/work/roll_failures.txt"
    run_fresh_pull_all; echo "RC=$?" )
}
# (i) minimal mode — infra excluded by RULE, representative sample rolled.
_min_out=$(_run56 minimal)
grep -q 'RC=0' <<<"$_min_out" || { printf 'FAIL: minimal-mode sweep did not PASS; output:\n%s\n' "$_min_out" >&2; exit 1; }
for _want in 'ROLLED deployment gitea/gitea' 'ROLLED deployment flux-system/source-controller' 'ROLLED deployment harbor/harbor-core' 'ROLLED statefulset keycloak/keycloak' 'ROLLED deployment orgapp/web' 'ROLLED deployment model-serving/bge' 'ROLLED deployment model-serving/speech'; do
  grep -qF "$_want" <<<"$_min_out" || { printf 'FAIL: minimal mode did not roll the representative workload (%s); output:\n%s\n' "$_want" "$_min_out" >&2; exit 1; }
done
for _never in 'ROLLED daemonset huawei-evs-csi/csi-evs-node' 'ROLLED daemonset kube-system/hcloud-csi-node' 'ROLLED deployment kube-system/hubble-ui-oauth2-proxy' 'ROLLED deployment catalyst/some-operator' 'ROLLED daemonset falco/falco'; do
  grep -qF "$_never" <<<"$_min_out" && { printf 'FAIL: minimal mode rolled an infra/non-representative workload it must exclude by RULE (%s) (#5074 #5065 #5059); output:\n%s\n' "$_never" "$_min_out" >&2; exit 1; }
done
grep -q 'skip (rule b: DaemonSet in infra namespace) daemonset huawei-evs-csi/csi-evs-node' <<<"$_min_out" \
  || { printf 'FAIL: minimal mode did not name the rule-b skip for the infra-ns CSI DaemonSet; output:\n%s\n' "$_min_out" >&2; exit 1; }
# (ii) full mode — LEGACY unchanged: every non-local-registry workload rolls
# (including the infra DaemonSets the minimal rule excludes); local-registry
# refs are NOT rolled.
_full_out=$(_run56 full)
grep -q 'RC=0' <<<"$_full_out" || { printf 'FAIL: full-mode sweep did not PASS; output:\n%s\n' "$_full_out" >&2; exit 1; }
for _want in 'ROLLED daemonset huawei-evs-csi/csi-evs-node' 'ROLLED daemonset kube-system/hcloud-csi-node' 'ROLLED deployment kube-system/hubble-ui-oauth2-proxy'; do
  grep -qF "$_want" <<<"$_full_out" || { printf 'FAIL: full (legacy) mode no longer rolls every external-registry workload (%s missing — legacy behaviour changed); output:\n%s\n' "$_want" "$_full_out" >&2; exit 1; }
done
grep -qF 'ROLLED deployment flux-system/source-controller' <<<"$_full_out" \
  && { printf 'FAIL: full (legacy) mode rolled a LOCAL-registry-ref workload — legacy external-only selection changed; output:\n%s\n' "$_full_out" >&2; exit 1; }
echo "  PASS (minimal: infra-ns DaemonSets + non-allowlisted infra workloads excluded by rule, representative sample rolled incl. Deployment top-up; full: legacy external-registry sweep byte-identical)"

# ── Case 59 (#5091 Refs #5081 #4975): step-08 roll-set RULE C ───────────────
# The #5081 minimal roll-set (rule a/b) still selected deployment/gitea — a
# REPRESENTATIVE-namespace stateful RWO-EVS singleton — and force-rolled it under
# the deny-egress hold, tripping the unrecoverable CSI NodeStage/VolumeAttachment
# desync (globalmount missing) → ROLL_FAIL → step-08 fails forever (live hw253).
# rule c must SKIP any Deployment/StatefulSet mounting an RWO PVC backed by EVS
# (storageClass in rwoEvsExclusion.storageClasses OR bound-PV CSI driver in
# rwoEvsExclusion.csiDrivers) while STILL rolling stateless representatives. The
# ≥minRepresentativesPerRegion floor stays met from the stateless pool (rule c
# filters candidates BEFORE the representative selection AND the Deployment
# top-up, so the top-up draws only stateless workloads).
echo "[cutover-contract] Case 59: step-08 rule c — a stateful RWO-EVS singleton (gitea evs-ssd / keycloak-postgresql evs.csi driver) is SKIPPED; stateless representatives still roll; floor met from the stateless pool (#5091 Refs #5081 #4975)"
# Static: the rule-c knobs must reach the Job env with the new defaults.
if ! grep -A1 'name: FRESH_PULL_RWO_EVS_EXCLUDE' "$TMP/render.yaml" | grep_q 'value: "true"'; then
  echo "FAIL: freshPullProof.rwoEvsExclusion.enabled default must be true (#5091)" >&2
  exit 1
fi
if ! grep -A1 'name: FRESH_PULL_RWO_EVS_STORAGECLASSES' "$TMP/render.yaml" | grep_q 'evs-ssd'; then
  echo "FAIL: FRESH_PULL_RWO_EVS_STORAGECLASSES default must carry evs-ssd (#5091)" >&2
  exit 1
fi
if ! grep -A1 'name: FRESH_PULL_RWO_EVS_CSIDRIVERS' "$TMP/render.yaml" | grep_q 'evs.csi.huaweicloud.com'; then
  echo "FAIL: FRESH_PULL_RWO_EVS_CSIDRIVERS default must carry evs.csi.huaweicloud.com (#5091)" >&2
  exit 1
fi
# RBAC: rule c reads PVCs (accessModes/storageClass) + bound PVs (csi.driver).
if ! grep -q 'resources: \["persistentvolumes"\]' "$TMP/render.yaml"; then
  echo "FAIL: rule c needs persistentvolumes get/list in the runner ClusterRole (#5091)" >&2
  exit 1
fi
# Behavioral: slice run_fresh_pull_all + the rule-c detector, stub
# roll_and_check_workload, mock kubectl (enumeration + per-candidate PVC/PV
# lookups). Fixture: representative-ns workloads gitea (RWO evs-ssd → skip via
# storageClass leg) + keycloak-postgresql (RWO, empty SC, bound-PV driver
# evs.csi.huaweicloud.com → skip via driver leg); stateless source-controller /
# harbor-core (representative ns, no PVC → roll) + orgapp/web (top-up → roll).
_c59="$TMP/rollset59"; mkdir -p "$_c59/bin" "$_c59/work"
helm template smoke . --show-only templates/08-egress-block-test-job.yaml > "$TMP/r08c59.yaml"
_slice_fn "$TMP/r08c59.yaml" run_fresh_pull_all | sed 's#/work/#'"$_c59"'/work/#g' > "$_c59/sweep.sh"
_slice_fn "$TMP/r08c59.yaml" workload_rwo_evs_reason > "$_c59/rwo.sh"
if ! grep -q 'run_fresh_pull_all() {' "$_c59/sweep.sh"; then
  echo "FAIL: could not slice run_fresh_pull_all from step-08 (#5091)" >&2; exit 1
fi
if ! grep -q 'workload_rwo_evs_reason() {' "$_c59/rwo.sh"; then
  echo "FAIL: could not slice workload_rwo_evs_reason from step-08 (#5091)" >&2; exit 1
fi
cat > "$_c59/bin/kubectl" <<'MOCK'
#!/bin/sh
# $1 is always "get".
case "$2" in nodes) printf 'af-north-1\n'; exit 0 ;; esac
if [ "$3" = "-A" ]; then
  case "$2" in
    deployments)
      printf 'deployment gitea gitea=registry.t99.omani.works/proxy-ghcr/go-gitea/gitea:1.22 \n'
      printf 'deployment flux-system source-controller=registry.t99.omani.works/proxy-ghcr/fluxcd/source-controller:v1.3 \n'
      printf 'deployment harbor harbor-core=registry.t99.omani.works/proxy-dockerhub/goharbor/harbor-core:v2.11 \n'
      printf 'deployment orgapp web=registry.t99.omani.works/proxy-dockerhub/library/nginx:1.27 \n'
      ;;
    statefulsets)
      printf 'statefulset keycloak keycloak-postgresql=registry.t99.omani.works/proxy-dockerhub/bitnami/postgresql:16 \n'
      ;;
    daemonsets) : ;;
  esac
  exit 0
fi
# rule-c per-candidate lookups.
case "$2" in
  deployment|statefulset)
    # get <kind> <name> -n <ns> -o jsonpath=...volumes... → claimName lines.
    _name="$3"; _ns="$5"
    case "${_ns}/${_name}" in
      gitea/gitea)                     printf 'gitea-shared-storage\n' ;;
      keycloak/keycloak-postgresql)    printf 'data-keycloak-postgresql\n' ;;
      *) : ;;  # stateless — no PVC-backed volumes
    esac
    exit 0 ;;
  pvc)
    _name="$3"
    case "${_name}" in
      gitea-shared-storage)            printf '{"spec":{"accessModes":["ReadWriteOnce"],"storageClassName":"evs-ssd","volumeName":"pv-gitea"}}\n' ;;
      data-keycloak-postgresql)        printf '{"spec":{"accessModes":["ReadWriteOnce"],"storageClassName":"","volumeName":"pv-kc-pg"}}\n' ;;
      *) : ;;
    esac
    exit 0 ;;
  pv)
    _name="$3"
    case "${_name}" in
      pv-gitea|pv-kc-pg)               printf 'evs.csi.huaweicloud.com' ;;
      *) : ;;
    esac
    exit 0 ;;
esac
exit 0
MOCK
chmod +x "$_c59/bin/kubectl"
_run59() { # $1 = FRESH_PULL_RWO_EVS_EXCLUDE
  ( set +e; set -u
    export PATH="$_c59/bin:$PATH"
    export FRESH_PULL_ROLL_SET_MODE="minimal"
    export FRESH_PULL_RWO_EVS_EXCLUDE="$1"
    export FRESH_PULL_RWO_EVS_STORAGECLASSES="evs-ssd"
    export FRESH_PULL_RWO_EVS_CSIDRIVERS="evs.csi.huaweicloud.com"
    export LOCAL_REGISTRY_SUBSTR="registry.t99.omani.works"
    export FRESH_PULL_EXCLUDE="catalyst-api"
    export EXCLUDED_HOSTS="xpkg.upbound.io"
    export EXCLUDED_SUBSTRINGS="rancher/k3s loft-sh/vcluster"
    export FRESH_PULL_EXCLUDE_WORKLOADS="catalyst/registry-pivot"
    export FRESH_PULL_INFRA_NAMESPACES="kube-system huawei-evs-csi catalyst"
    export FRESH_PULL_INFRA_ALLOWLIST=""
    export FRESH_PULL_MIN_REPS_PER_REGION="12"
    export FRESH_PULL_REPRESENTATIVE_NAMESPACES="flux-system gitea harbor keycloak grafana"
    . "$_c59/rwo.sh"
    . "$_c59/sweep.sh"
    roll_and_check_workload() { echo "ROLLED $1 $2/$3"; return 0; }
    : > "$_c59/work/roll_failures.txt"
    run_fresh_pull_all; echo "RC=$?" )
}
# (i) exclusion ON (the fix) — RWO-EVS singletons skipped, stateless rolled.
_on_out=$(_run59 true)
grep -q 'RC=0' <<<"$_on_out" || { printf 'FAIL: rule-c sweep did not PASS; output:\n%s\n' "$_on_out" >&2; exit 1; }
# gitea (storageClass leg) + keycloak-postgresql (bound-PV driver leg) SKIPPED by rule c.
grep 'skip (rule c: RWO-EVS stateful singleton' <<<"$_on_out" | grep_q 'deployment gitea/gitea' \
  || { printf 'FAIL: rule c did not skip the RWO-EVS gitea Deployment (storageClass leg); output:\n%s\n' "$_on_out" >&2; exit 1; }
grep 'skip (rule c: RWO-EVS stateful singleton' <<<"$_on_out" | grep_q 'statefulset keycloak/keycloak-postgresql' \
  || { printf 'FAIL: rule c did not skip the RWO-EVS keycloak-postgresql StatefulSet (bound-PV driver leg); output:\n%s\n' "$_on_out" >&2; exit 1; }
grep -q 'gitea-shared-storage sc=evs-ssd' <<<"$_on_out" \
  || { printf 'FAIL: rule-c skip line did not name the offending claim/storageClass; output:\n%s\n' "$_on_out" >&2; exit 1; }
grep -q 'data-keycloak-postgresql sc=<none> driver=evs.csi.huaweicloud.com' <<<"$_on_out" \
  || { printf 'FAIL: rule-c skip line did not name the bound-PV CSI driver; output:\n%s\n' "$_on_out" >&2; exit 1; }
# The RWO-EVS singletons must NEVER be rolled.
for _never in 'ROLLED deployment gitea/gitea' 'ROLLED statefulset keycloak/keycloak-postgresql'; do
  grep -qF "$_never" <<<"$_on_out" && { printf 'FAIL: rule c let an RWO-EVS stateful singleton roll (%s) — the #5091 desync would re-fire; output:\n%s\n' "$_never" "$_on_out" >&2; exit 1; }
done
# Stateless representatives + the Deployment top-up STILL roll (floor met from the
# stateless pool — the RWO-EVS singletons were removed from the candidate universe
# BEFORE selection/top-up, never re-added).
for _want in 'ROLLED deployment flux-system/source-controller' 'ROLLED deployment harbor/harbor-core' 'ROLLED deployment orgapp/web'; do
  grep -qF "$_want" <<<"$_on_out" || { printf 'FAIL: rule c dropped a STATELESS representative that must still roll (%s); output:\n%s\n' "$_want" "$_on_out" >&2; exit 1; }
done
# (ii) exclusion OFF — the toggle reverts to the pre-#5091 behaviour: the RWO-EVS
# gitea is force-rolled again (proves rule c is exactly what skips it).
_off_out=$(_run59 false)
grep -qF 'ROLLED deployment gitea/gitea' <<<"$_off_out" \
  || { printf 'FAIL: with rwoEvsExclusion off, gitea should roll (pre-#5091 behaviour) — the toggle is inert; output:\n%s\n' "$_off_out" >&2; exit 1; }
grep -q 'skip (rule c' <<<"$_off_out" \
  && { printf 'FAIL: rule c fired while FRESH_PULL_RWO_EVS_EXCLUDE=false — the switch does not gate it; output:\n%s\n' "$_off_out" >&2; exit 1; }
echo "  PASS (rule c skips gitea [evs-ssd] + keycloak-postgresql [evs.csi driver], names the offending claim; stateless source-controller/harbor-core/web still roll; toggle-off reverts to force-roll)"

# ── Case 57 (#5007 round 3): step-03 pins registry.<fqdn> to the gateway's load balancer
# via a coredns-custom override (the hardened non-root pod can't write /etc/hosts) ─
# #5051 round 2 (Case 54) correctly forced the step-03 skopeo push DEST back to the
# PUBLIC host registry.<fqdn> (only the TLS-terminating gateway serves Harbor's
# hard-https bearer realm), but left it resolving via PUBLIC DNS — still broken by a
# stale `*.<pool>` wildcard shadow (hw241 dead 49.12.16.160) or a mid-push NXDOMAIN
# flap (hw252: push_ok=131 push_fail=7). harbor-prewarm runs runAsNonRoot + readOnly-
# RootFilesystem + drop-ALL, so it can't write its own /etc/hosts; it instead installs
# a kube-system coredns-custom `.server` override (registry.<fqdn> -> the gateway
# Service's load balancer address; its ClusterIP answers only on a gateway node, ADR-0048)
# BEFORE the readiness probe, and FAILS LOUD (never silently push over the flaky
# public path) if the gateway publishes no address. Request host / SNI stay
# registry.<fqdn> (bearer realm + HTTPRoute + wildcard cert still match) — only
# resolution is pinned. A `.server` block (NOT `.override`, which would put two
# `hosts` plugins in `.:53` and crash CoreDNS — the #3804 trap).
echo "[cutover-contract] Case 57: step-03 pins registry.<fqdn> to the gateway's load balancer via coredns-custom before pushing — DNS-independent + fail-loud (#5007)"
awk '/name: cutover-step-03-harbor-prewarm/{c=1} /name: cutover-step-04-registry-pivot/{c=0} c' "$TMP/render.yaml" > "$TMP/s03pin.yaml" || true
[ -s "$TMP/s03pin.yaml" ] || cp "$TMP/render.yaml" "$TMP/s03pin.yaml"
# (a) the pin toggle + gateway-Service envs are wired from the SAME values PR #5008
#     added for the step-04 node pin.
if ! grep -qF 'name: LOCAL_REGISTRY_PIN_ENABLED' "$TMP/s03pin.yaml"; then
  echo "FAIL: step-03 does not carry LOCAL_REGISTRY_PIN_ENABLED — the local-registry CoreDNS pin is not wired (#5007)" >&2
  exit 1
fi
if ! grep -qF 'name: GATEWAY_LB_SVC_NAME' "$TMP/s03pin.yaml"; then
  echo "FAIL: step-03 does not carry GATEWAY_LB_SVC_NAME — the pin cannot resolve the gateway Service (#5007)" >&2
  exit 1
fi
# (b) the pin stands for the gateway Service's LOAD BALANCER addresses. Its ClusterIP
#     (one backend, 127.0.0.1, in host-network mode) answers only a pod on a gateway node,
#     so neither leg may read it, and both legs go through the one function (ADR-0048).
if ! grep -qF "jsonpath='{.status.loadBalancer.ingress[*].ip}'" "$TMP/s03pin.yaml"; then
  echo "FAIL: step-03 pin does not read the gateway Service's load balancer addresses (ADR-0048)" >&2
  exit 1
fi
if grep -qF 'spec.clusterIP' "$TMP/s03pin.yaml"; then
  echo "FAIL: step-03 reads a ClusterIP: that address answers only on a node that carries the gateway (ADR-0048)" >&2
  exit 1
fi
if [ "$(grep -cF 'k8s_external gateway.internal' "$TMP/s03pin.yaml")" != 1 ]; then
  echo "FAIL: step-03 does not write the registry pin in exactly one place (the primary and the secondary leg share one function, ADR-0048)" >&2
  exit 1
fi
# (c) the pin installs a kube-system coredns-custom `.server` override (NOT .override,
#     which crashes CoreDNS) and MERGE-patches so a co-resident github-ipv4 key survives.
if ! grep -qF 'configmap coredns-custom -n kube-system --type merge' "$TMP/s03pin.yaml"; then
  echo "FAIL: step-03 pin does not MERGE-patch kube-system/coredns-custom — registry.<fqdn> is not pinned in-cluster (or a replace would clobber the github-ipv4 override) (#5007)" >&2
  exit 1
fi
if ! grep -qF 'cutover-registry-pin.server' "$TMP/s03pin.yaml"; then
  echo "FAIL: step-03 pin does not use a dedicated .server key — a .override merges into .:53 (two hosts plugins) and crashes CoreDNS (#3804 trap) (#5007)" >&2
  exit 1
fi
if grep -qF 'cutover-registry-pin.override' "$TMP/s03pin.yaml"; then
  echo "FAIL: step-03 pin uses a .override key — it would add a second hosts plugin to .:53 and crash CoreDNS cluster-wide (#3804) (#5007)" >&2
  exit 1
fi
# (c2) the pin is invoked BEFORE the public-dest readiness probe (the probe is the
#      CoreDNS-reload sync-confirm; a push must never race an unpinned registry.<fqdn>).
# #5593: indent-agnostic — the script moved from inline args (12-space) to the
# run.sh CM key (4-space); match the bare invocation line at any indentation.
_pin_ln=$(grep -nE '^[[:space:]]+install_coredns_registry_pin$' "$TMP/s03pin.yaml" | tail -1 | cut -d: -f1)
_probe_ln=$(grep -n 'public-dest readiness probe' "$TMP/s03pin.yaml" | head1 | cut -d: -f1)
if [ -z "$_pin_ln" ] || [ -z "$_probe_ln" ] || [ "$_pin_ln" -ge "$_probe_ln" ]; then
  echo "FAIL: step-03 install_coredns_registry_pin is not invoked BEFORE the public-dest readiness probe (pin@${_pin_ln:-none} probe@${_probe_ln:-none}) — a push could race an unpinned registry.<fqdn> (#5007)" >&2
  exit 1
fi
# (d) a gateway may get its address late: 60 reads, 10 seconds apart, before it is given up.
if ! grep -qF 'while [ "${_pin_attempt}" -le 60 ]; do' "$TMP/s03pin.yaml" || ! grep -qF 'has no load balancer address yet (attempt ${_pin_attempt}/60); retry in 10s' "$TMP/s03pin.yaml"; then
  echo "FAIL: step-03 pin does not wait ten minutes for the gateway Service's address (ADR-0048)" >&2
  exit 1
fi
# (e) FAIL-LOUD: an enabled pin whose gateway publishes no address exits
#     non-zero instead of silently pushing over the flaky public path.
if ! grep -qF 'Refusing to push over the flaky public DNS path' "$TMP/s03pin.yaml"; then
  echo "FAIL: step-03 pin does not fail loud when the gateway publishes no address — it could silently fall back to public DNS (#5007)" >&2
  exit 1
fi
echo "  PASS (#5007 contract: step-03 installs a coredns-custom .server pin registry.<fqdn> -> gateway load balancer before the readiness probe; merge-patch preserves github-ipv4; fail-loud; closure-copy dest host unchanged so the bearer realm still matches)"

# ── Case 61 (#5191): step-04 registry-pivot toolchain (curl+jq) fail-loud ──
# curl+jq are load-bearing in the pivot (Harbor CA extraction, dragonfly-CA/
# dfdaemon patch, LB-IP discovery, per-node registriesYaml acks). The former
# `apk add --no-cache curl jq >/dev/null 2>&1 || true` SILENTLY proceeded
# tool-less on an egress miss, so every ack failed (`jq: not found`), the node
# never acked v2, and the step-04 daemonset-wait wedged the WHOLE cutover with
# NO failed-step flag (hw268: 2 rebooted nodes lost the toolchain, no egress to
# reinstall). Assert the silent form is GONE and a verify-then-exit-1 fail-loud
# guard replaced it (a visible CrashLoop that self-heals, never a silent wedge).
echo "[cutover-contract] Case 61: step-04 registry-pivot verifies curl+jq and fails loud, never 'apk add ... || true' (#5191)"
if grep -qE 'apk add --no-cache curl jq >/dev/null 2>&1 \|\| true' "$TMP/render.yaml"; then
  echo "FAIL: step-04 still acquires curl+jq via a silent 'apk add ... || true' — an egress miss would run the pivot tool-less and wedge the step-04 ack-wait (#5191)" >&2
  exit 1
fi
if ! grep -q 'command -v jq' "$TMP/render.yaml" || ! grep -q 'refusing to proceed tool-less' "$TMP/render.yaml"; then
  echo "FAIL: step-04 lost the fail-loud toolchain guard (retry apk, verify command -v jq/curl, then exit 1) — a missing tool must crash the Pod visibly, never silently proceed (#5191)" >&2
  exit 1
fi
echo "  PASS (#5191 contract: step-04 retries apk, verifies jq+curl present, and exits 1 fail-loud when absent — a visible self-healing CrashLoop replaces the silent tool-less wedge)"

echo "[cutover-contract] Case 71: #5359 secondary-region legs — steps upstream-flip and egress-block-test mount the optional cutover-secondary-kubeconfigs Secret and wait/hold in region B; single-region renders inert; step count stays 7"
# hw288 (dep 027f07559af1f9f7): cc=true with region-B still on github/ghcr/quay
# — the cutover pivoted + deny-egress-proved ONLY the control-plane region.
# 0.1.151 adds per-secondary-region legs driven by the kubeconfigs catalyst-api
# materialises into the cutover-secondary-kubeconfigs Secret at run start.
# SIGPIPE discipline (Case 16c): every assertion below is a FILE-fed grep.
c71_fail=0
S05="$TMP/c71-step05.yaml"
S08="$TMP/c71-step08.yaml"
awk 'BEGIN{RS="\n---\n"} /name: cutover-step-05-upstream-flip/{print; exit}' "$TMP/render.yaml" > "$S05"
awk 'BEGIN{RS="\n---\n"} /name: cutover-step-08-egress-block-test/{print; exit}' "$TMP/render.yaml" > "$S08"
# (a) Every leg-bearing step mounts the Secret OPTIONAL (single-region = no
# Secret = the Pod still schedules and the leg no-ops — pre-#5359 behavior).
for s in "$S05" "$S08"; do
  if ! grep -q 'secretName: cutover-secondary-kubeconfigs' "$s"; then
    echo "FAIL: $(basename "$s"): missing the cutover-secondary-kubeconfigs Secret volume (#5359)" >&2
    c71_fail=1
  fi
  if ! grep -q 'optional: true' "$s"; then
    echo "FAIL: $(basename "$s"): secondary-kubeconfigs volume is not optional:true — a single-region Sovereign (no Secret) would wedge at Pod scheduling (#5359)" >&2
    c71_fail=1
  fi
  if ! grep -q 'mountPath: /secondary-kubeconfigs' "$s"; then
    echo "FAIL: $(basename "$s"): /secondary-kubeconfigs mount absent (#5359)" >&2
    c71_fail=1
  fi
done
# (b) Step upstream-flip waits in every follower region itself: it reads the
# kubeconfigs of the mounted Secret. Its wait predicate (every Flux source
# Ready at its generation, none naming the origin) is tested in
# core/cmd/sovereign-ops/internal/flip.
if ! grep -qF -- '--kubeconfig-dir=/secondary-kubeconfigs' "$S05"; then
  echo "FAIL: step upstream-flip does not pass --kubeconfig-dir=/secondary-kubeconfigs — the follower regions would never be waited on (#5359)" >&2
  c71_fail=1
fi
# (c) Step-08 leg: the secondary hold manifest is a COPY of the region-A
# manifest before region-A's own cloud opening goes in (so ALLOW_CIDRS is
# inherited verbatim; SOV-679: the cloud opening is each region's own), plus the mesh toEndpoints allow (toCIDR never matches a
# ClusterMesh remote identity), the release of every region at the start and on
# every path, and per-region verdicts.
if ! grep -q 'cp /work/egress-deny-common.yaml /work/egress-deny-secondary.yaml' "$S08"; then
  echo "FAIL: step-08 secondary manifest is not derived from the manifest all regions share — the Sovereign's own ranges would not be inherited (#5359)" >&2
  c71_fail=1
fi
# #7900: the allow must select the endpoints of EVERY cluster of the mesh. An
# empty selector (`- {}`) selects the local cluster only under
# policy-default-local-cluster, which denied the follower's Envoy every backend
# in the primary. It sits in the region-A manifest, which the secondary copies.
if ! grep -A2 'toEndpoints:' "$S08" | grep_q 'key: io.cilium.k8s.policy.cluster, operator: Exists'; then
  echo "FAIL: step-08 hold manifest lacks the mesh-wide toEndpoints allow (io.cilium.k8s.policy.cluster Exists) — cross-cluster dials carry a ClusterMesh identity that toCIDR and an empty selector never match (#5359 #7900)" >&2
  c71_fail=1
fi
if grep -A1 'toEndpoints:' "$S08" | grep_q -e '- {}'; then
  echo "FAIL: step-08 hold manifest allows toEndpoints [{}] — that is the LOCAL cluster only (#7900)" >&2
  c71_fail=1
fi
if ! grep -q "trap 'hold_release || exit 1; wait' EXIT" "$S08" || ! grep -q 'egress-ways --phase release' "$S08"; then
  echo "FAIL: step-08 does not release the hold of every region on its way out — a leaked region-B default-deny would freeze its CSI attaches (#5359)" >&2
  c71_fail=1
fi
if ! grep -q 'SECONDARY_EXTRA_ALLOW_CIDRS' "$S08"; then
  echo "FAIL: step-08 lost the secondaryRegions.extraEgressAllowCIDRs knob (#5359)" >&2
  c71_fail=1
fi
if ! grep -q 'step.egress-block-test.region.' "$S08"; then
  echo "FAIL: step-08 leg does not record per-region verdicts on the status ConfigMap (#5359)" >&2
  c71_fail=1
fi
# (d) The step count MUST stay 6 — the legs live INSIDE existing steps.
c71_steps=$(grep -c 'bp.openova.io/cutover-order:' "$TMP/render.yaml")
if [ "${c71_steps}" -ne 6 ]; then
  echo "FAIL: #5359 legs changed the step count to ${c71_steps} (must stay 6)" >&2
  c71_fail=1
fi
if [ "$c71_fail" -ne 0 ]; then exit 1; fi
echo "  PASS (#5359: steps upstream-flip and egress-block-test mount cutover-secondary-kubeconfigs optional:true [single-region inert]; upstream-flip waits in every follower region; step-08 extends the deny-egress hold to every region [region-A manifest inherited + mesh toEndpoints + own-gateway IPs] with teardown + per-region verdicts; step count unchanged at 7)"

# ── Case 76 (#5359): the Flux source lint is PER-REGION and fail-closed, and
#    the wiring it needs ─────────────────────────────────────────────────────
#
# hw292 (dep 1c56518035a83e03) set cutoverComplete=true, progressPercent=100,
# failedStep empty, with region-b holding 64/64 HelmRepositories on ghcr.io and
# 0 on the local Harbor. The #5379 per-secondary-region legs WERE in the
# deployed chart (0.1.159) and reported region.me-east-215-b-1.result=success
# for steps 05, 06 and 08. What actually happened:
#
#   step-05 patched region-b's GitRepository url -> the in-cluster Gitea Service
#   name, which in a secondary region resolves to that region's OWN bp-gitea
#   (empty, never mirrored) because both Services are headless and Cilium
#   global-services cannot span a headless Service. Every fetch then failed
#   ("pkt-line 3: EOF"), observedGeneration froze at 1 against generation 2, and
#   source-controller kept serving the artifact it had cached from PUBLIC
#   github.com minutes earlier. The readiness wait had already passed, because
#   it accepted the Ready=True left over from that github.com fetch. region-b's
#   kustomize-controller re-applied the pre-cutover content every 5m, reverting
#   all 64 HelmRepositories step-06 had just pivoted and read-back-asserted.
#
# The behavioural proof of the two lints lives in tests/flux-source-host-lint.sh
# (verdicts in both directions against stubbed inventories, plus mutation
# coverage). THIS case pins the wiring those functions need in order to be
# reached at all: the per-region driver and the fail-closed enumeration. The
# convergence wait of the step upstream-flip is tested in its Go package.
echo "[cutover-contract] Case 76: #5359 per-region Flux source lint (host + health, fail-closed)"
c76_fail=0
C76_08="$TMP/c76-08.yaml"
awk '/stepName: egress-block-test/,/^---/' "$TMP/render.yaml" >"$C76_08"

# (a) VACUITY CONTROL FIRST. Every assertion below is a grep for a string; if
#     the capture is empty the negative ones pass on nothing.
c76_l08=$(wc -l < "$C76_08")
if [ "${c76_l08}" -lt 200 ]; then
  echo "FAIL: vacuity control — captured step-08 is ${c76_l08} lines; Case 76 would be asserting over nothing (#5359)" >&2
  c76_fail=1
fi

# (b) Both lint functions exist and take a region + kubeconfig.
for c76_fn in 'run_flux_source_host_lint() {' 'run_flux_source_health_lint() {'; do
  if ! grep -qF "$c76_fn" "$C76_08"; then
    echo "FAIL: step-08 does not define ${c76_fn%% *} — the #5359 gate is absent" >&2
    c76_fail=1
  fi
done
if ! grep -qF '_FS_KUBECONFIG="${2:-}"' "$C76_08"; then
  echo "FAIL: the source lints do not accept a kubeconfig argument, so they can only ever measure the primary region — the exact shape of #5359" >&2
  c76_fail=1
fi
if ! grep -qF 'kubectl --kubeconfig="${_FS_KUBECONFIG}"' "$C76_08"; then
  echo "FAIL: the lints never pass --kubeconfig to kubectl; a per-region verdict would be a second measurement of the primary (#5359)" >&2
  c76_fail=1
fi

# (c) The driver fans out over EVERY region and ANDs the verdict. A short-circuit
#     would stop at the first offender and hide the rest of the fleet.
if ! grep -qF 'for _k in /secondary-kubeconfigs/*.yaml' "$C76_08"; then
  echo "FAIL: the source-lint driver does not iterate the secondary kubeconfigs — the gate stays single-region (#5359)" >&2
  c76_fail=1
fi
if ! grep -qF '_fs_verdict=1' "$C76_08"; then
  echo "FAIL: the driver has no across-region verdict accumulator; one region's failure would not fail the step (#5359)" >&2
  c76_fail=1
fi
# The exit must be INSIDE the verdict branch: a lint whose failure does not
# stop the step leaves cutoverComplete free to be set anyway.
if ! grep -A3 'if \[ "${_fs_verdict}" != "0" \]; then' "$C76_08" | grep_q -F 'exit 1'; then
  echo "FAIL: a failing per-region source lint does not exit non-zero — cutoverComplete could still be set over a tethered region (#5359)" >&2
  c76_fail=1
fi

# (d) FAIL-CLOSED enumeration. The pre-#5359 code piped `kubectl … 2>/dev/null`
#     into the reader, so an unreadable secondary produced zero rows, zero
#     offenders and a PASS for a region that was never measured.
# Anchored on a leading space, NOT a bare substring: `_fs_kubectl get …`
# CONTAINS `kubectl get …`, so a plain -F match here reports the pre-#5359 form
# for the fixed code and this assertion would fail forever on a correct chart.
if grep -qE '(^|[[:space:]])kubectl get "\$\{_fk\}" -A' "$C76_08"; then
  echo "FAIL: step-08 still enumerates sources without a kubeconfig shim (pre-#5359 single-cluster form)" >&2
  c76_fail=1
fi
# ... and the shim must actually be the thing doing the enumerating.
if ! grep -qF '_fs_kubectl get "${_fk}" -A' "$C76_08"; then
  echo "FAIL: the host lint does not enumerate through the kubeconfig shim — it cannot reach a secondary region (#5359)" >&2
  c76_fail=1
fi
if ! grep -qF 'Refusing to report PASS for a region that could not be measured' "$C76_08"; then
  echo "FAIL: enumeration failure is not fail-closed — an unreadable secondary kubeconfig would read as a clean region (#5359)" >&2
  c76_fail=1
fi
# ... but a kind that is merely NOT INSTALLED is zero rows, not a tether.
if ! grep -qF "server doesn't have a resource type" "$C76_08"; then
  echo "FAIL: no carve-out for an uninstalled source kind — a Sovereign without the OCIRepository CRD would be wedged (#5359)" >&2
  c76_fail=1
fi

# (e) The HEALTH lint's scope was measured, not guessed: `type: oci`
#     HelmRepositories carry no status at all (70/70 in hw292 region-a), so
#     including them would fail every region of every Sovereign.
if grep -qE 'for _hk in [a-z ]*helmrepositories' "$C76_08"; then
  echo "FAIL: the health lint includes HelmRepositories, which carry no observedGeneration for type:oci — it would fail every region of every Sovereign (#5359, #5505 blast-radius shape)" >&2
  c76_fail=1
fi
if ! grep -qF 'for _hk in gitrepositories ocirepositories; do' "$C76_08"; then
  echo "FAIL: the health lint does not cover the reconciled source kinds (#5359)" >&2
  c76_fail=1
fi
# The `|` separator is load-bearing: observedGeneration is ABSENT on an
# unreconciled object and a space separator would collapse the field, shifting
# every later value left so the reader compares the wrong two and passes.
if ! grep -qF '{"|"}{.status.observedGeneration}{"|"}' "$C76_08"; then
  echo "FAIL: the health lint's jsonpath is not pipe-separated — an absent observedGeneration would collapse the row and the comparison would silently read the wrong fields (#5359)" >&2
  c76_fail=1
fi

if [ "$c76_fail" -ne 0 ]; then exit 1; fi
echo "  PASS (#5359: both source lints take a region+kubeconfig and dial it, the driver fans out across every secondary and ANDs the verdict with an unreadable region counted as FAIL, the health lint is scoped to reconciled kinds only and reads pipe-separated fields; vacuity control: step-08 ${c76_l08} lines)"

echo "[cutover-contract] Case 77: Step-03 Phase A0 named settled-roll override (#5391) — EXECUTED, not grepped: the gate still blocks a stuck HR with no override, passes WITH a valid named override AND records it, and fail-closes on malformed/over-broad overrides"
# #5391: a Stalled=True/RetriesExceeded HR never becomes Ready (Flux stops
# retrying permanently), so the pre-#5391 gate held the whole Sovereign's
# cutover closed forever (hw290/hw291, #5393 quota-wedged customer apps).
# The recovery seam is a NAMED, validated, audited override annotation on
# the specific stuck HelmRelease. This case extracts the gate block from
# the RENDERED run.sh between its extraction anchors and EXECUTES it with
# a stubbed kubectl in seven directions — a real behavioural gate, not a
# token-passing grep (feedback_test_theater_vs_real_testing.md).
if ! command -v jq >/dev/null 2>&1; then
  echo "FAIL: Case 77 requires jq on the test runner (ubuntu-latest ships it; install jq locally) — refusing to skip, a skipped gate is a fail-open gate (#5391)" >&2
  exit 1
fi
mkdir -p "$TMP/c77/bin"
# Slice the step-03 CM document, then the run.sh script block, strip the
# 4-space YAML literal indent, then cut the anchored gate block.
sed -n '/^  name: cutover-step-03-harbor-prewarm$/,/^---$/p' "$TMP/render.yaml" > "$TMP/c77/step03.yaml"
awk '/^  run\.sh: \|$/{f=1;next} f && /^  [^ ]/{f=0} f{print}' "$TMP/c77/step03.yaml" | sed -e 's/^    //' > "$TMP/c77/runsh.txt"
{
  echo 'set -eu'
  sed -n '/settled-roll-preflight BEGIN/,/settled-roll-preflight END/p' "$TMP/c77/runsh.txt"
} > "$TMP/c77/gate.sh"
if ! grep -q 'settled_roll_preflight()' "$TMP/c77/gate.sh"; then
  echo "FAIL: could not extract the settled-roll gate block from the rendered run.sh (extraction anchors moved?) (#5391)" >&2
  exit 1
fi
# Vacuity control on the extraction itself: the block must be non-trivially
# sized AND end at the END anchor, or the harness would execute the whole
# prewarm script (or nothing).
c77_lines=$(wc -l < "$TMP/c77/gate.sh")
if [ "${c77_lines}" -lt 40 ] || ! tail -1 "$TMP/c77/gate.sh" | grep_q 'settled-roll-preflight END'; then
  echo "FAIL: extracted gate block is malformed (${c77_lines} lines; END anchor not last) — Case 77 would not be executing what production executes (#5391)" >&2
  exit 1
fi
# The annotation key is a FIXED audit contract — assert the literal.
if ! grep -q 'SETTLED_ROLL_OVERRIDE_ANNOTATION="catalyst.openova.io/cutover-settled-roll-override"' "$TMP/c77/gate.sh"; then
  echo "FAIL: the override annotation key drifted from the documented contract catalyst.openova.io/cutover-settled-roll-override (#5391)" >&2
  exit 1
fi
# The audit-record env must be wired on the step-03 podSpec.
if ! grep -q 'name: STATUS_CONFIGMAP_NAME' "$TMP/c77/step03.yaml"; then
  echo "FAIL: step-03 podSpec is missing STATUS_CONFIGMAP_NAME — the override audit record has no target (#5391)" >&2
  exit 1
fi
cat > "$TMP/c77/bin/kubectl" <<'C77STUB'
#!/bin/sh
# Case 77 stub kubectl — dispatches on argv; fixtures + patch log via env.
case "$*" in
  # #6273 ownership read. The stub REFUSES a namespace listing that does not
  # carry the label selector: if the gate ever listed namespaces unfiltered,
  # every namespace would classify as an Organization namespace and the whole
  # gate would fail OPEN — a leak no output assertion below would notice.
  # C77_NS_FIXTURE unset => no Organization namespaces, so every pre-#6273
  # direction in this case keeps its exact fail-closed semantics (the
  # delta-corp / flux-system fixtures classify as platform).
  *"get namespaces"*)
      case "$*" in
        *"-l openova.io/organization"*) ;;
        *) echo "c77-stub-kubectl: namespace listing without the openova.io/organization selector: $*" >&2; exit 9 ;;
      esac
      if [ -n "${C77_NS_FIXTURE:-}" ]; then cat "${C77_NS_FIXTURE}"; else printf '{"items":[]}'; fi ;;
  *"get helmreleases"*) cat "${C77_HR_FIXTURE:?}" ;;
  *"get deployments,statefulsets"*) printf '{"items":[]}' ;;
  *"patch configmap"*) printf '%s\n' "$*" >> "${C77_PATCH_LOG:?}"; exit "${C77_PATCH_RC:-0}" ;;
  *) echo "c77-stub-kubectl: unhandled args: $*" >&2; exit 9 ;;
esac
C77STUB
chmod +x "$TMP/c77/bin/kubectl"
c77_run() {
  # $1 = HR fixture; $2 = patch rc (default 0). Gate output → $TMP/c77/out.txt.
  : > "$TMP/c77/patch.log"
  C77_HR_FIXTURE="$1" C77_PATCH_LOG="$TMP/c77/patch.log" C77_PATCH_RC="${2:-0}" \
  PATH="$TMP/c77/bin:$PATH" \
  STATUS_CONFIGMAP_NAME=self-sovereign-cutover-status \
  STATUS_CONFIGMAP_NAMESPACE=cutover-test \
  SETTLED_ROLL_PREFLIGHT=true \
  sh "$TMP/c77/gate.sh" > "$TMP/c77/out.txt" 2>&1
}
# Fixture: the live hw290 shape — Stalled=True/RetriesExceeded, gen settled.
cat > "$TMP/c77/stuck.json" <<'C77F'
{"items":[{"metadata":{"name":"bp-keycloak","namespace":"delta-corp","generation":5},"spec":{},"status":{"observedGeneration":5,"conditions":[{"type":"Ready","status":"False","reason":"UpgradeFailed","message":"Helm upgrade failed for release delta-corp/bp-keycloak: context deadline exceeded"},{"type":"Stalled","status":"True","reason":"RetriesExceeded","message":"Failed to upgrade after 1 attempt(s)"}]}}]}
C77F
jq '.items[0].metadata.annotations = {"catalyst.openova.io/cutover-settled-roll-override":"quota-wedged plan-quota #5393"}' \
  "$TMP/c77/stuck.json" > "$TMP/c77/override.json"
jq '.items[0].metadata.annotations = {"catalyst.openova.io/cutover-settled-roll-override":"   "}' \
  "$TMP/c77/stuck.json" > "$TMP/c77/empty-reason.json"
jq '.items[0].metadata.annotations = {"catalyst.openova.io/cutover-settled-roll-override":"stale override"} | .items[0].status = {"observedGeneration":5,"conditions":[{"type":"Ready","status":"True","reason":"ReconciliationSucceeded","message":"Release reconciliation succeeded"}]}' \
  "$TMP/c77/stuck.json" > "$TMP/c77/healthy-annotated.json"
jq '.items[0].metadata.annotations = {"catalyst.openova.io/cutover-settled-roll-override":"impatient"} | .items[0].status = {"observedGeneration":5,"conditions":[{"type":"Ready","status":"False","reason":"Progressing","message":"Running upgrade"}]}' \
  "$TMP/c77/stuck.json" > "$TMP/c77/midroll-annotated.json"
jq '.items[0].status = {"observedGeneration":5,"conditions":[{"type":"Ready","status":"True","reason":"ReconciliationSucceeded","message":"Release reconciliation succeeded"}]}' \
  "$TMP/c77/stuck.json" > "$TMP/c77/clean.json"
jq '.items[0].metadata.annotations = {"catalyst.openova.io/cutover-settled-roll-override":"quota-wedged plan-quota #5393"} | .items += [{"metadata":{"name":"bp-wordpress-tenant","namespace":"delta-corp","generation":4,"annotations":{"catalyst.openova.io/cutover-settled-roll-override":"dependency of quota-wedged bp-keycloak #5393"}},"spec":{},"status":{"observedGeneration":4,"conditions":[{"type":"Ready","status":"False","reason":"DependencyNotReady","message":"dependency delta-corp/bp-keycloak is not ready"}]}}]' \
  "$TMP/c77/stuck.json" > "$TMP/c77/cascade.json"
# (1) Direction 1 — pre-#5391 behaviour preserved: stuck HR, no override → BLOCK.
if c77_run "$TMP/c77/stuck.json"; then
  echo "FAIL: gate PASSED on a Stalled HR with no override — the default weakened (#5391)" >&2
  cat "$TMP/c77/out.txt" >&2
  exit 1
fi
if ! grep -q 'env NOT settled' "$TMP/c77/out.txt" || ! grep -q 'TERMINAL' "$TMP/c77/out.txt"; then
  echo "FAIL: blocked run does not name the offender as TERMINAL (#5391/#5392 diagnostics regressed)" >&2
  cat "$TMP/c77/out.txt" >&2
  exit 1
fi
if ! grep -q 'kubectl annotate helmrelease' "$TMP/c77/out.txt"; then
  echo "FAIL: blocked run does not print the named-override remedy command (#5391)" >&2
  exit 1
fi
if [ -s "$TMP/c77/patch.log" ]; then
  echo "FAIL: a BLOCKED run wrote to the status ConfigMap — the audit record must only reflect an override actually used (#5391)" >&2
  exit 1
fi
# (2) Direction 2 — valid named override: gate passes AND records.
if ! c77_run "$TMP/c77/override.json"; then
  echo "FAIL: gate BLOCKED a Stalled HR carrying a valid named override (#5391)" >&2
  cat "$TMP/c77/out.txt" >&2
  exit 1
fi
if ! grep -q 'env settled WITH 1 named operator override' "$TMP/c77/out.txt"; then
  echo "FAIL: override pass does not announce the override in the step log (#5391)" >&2
  cat "$TMP/c77/out.txt" >&2
  exit 1
fi
if ! grep -q 'settledRollOverrides' "$TMP/c77/patch.log" || ! grep -q 'delta-corp/bp-keycloak=quota-wedged plan-quota #5393' "$TMP/c77/patch.log"; then
  echo "FAIL: override pass did not durably record <ns>/<name>=<reason> into the status ConfigMap patch (#5391); patch log was:" >&2
  cat "$TMP/c77/patch.log" >&2
  exit 1
fi
# (3) Direction 3a — override without a reason is REJECTED.
if c77_run "$TMP/c77/empty-reason.json"; then
  echo "FAIL: gate honored an override with an EMPTY reason (#5391 fail-closed violated)" >&2
  exit 1
fi
grep -q 'reason is EMPTY' "$TMP/c77/out.txt" || { echo "FAIL: empty-reason rejection does not tell the operator what to fix (#5391)" >&2; exit 1; }
# (3b) Override naming a HEALTHY release is REJECTED (stale/over-broad).
if c77_run "$TMP/c77/healthy-annotated.json"; then
  echo "FAIL: gate honored an override naming a HEALTHY HelmRelease (#5391 fail-closed violated)" >&2
  exit 1
fi
grep -q 'names a HEALTHY HelmRelease' "$TMP/c77/out.txt" || { echo "FAIL: healthy-HR rejection does not name the class (#5391)" >&2; exit 1; }
# (3c) Override on a genuinely MID-ROLL release is REJECTED (it will settle).
if c77_run "$TMP/c77/midroll-annotated.json"; then
  echo "FAIL: gate honored an override on a genuinely mid-roll release (#5391 fail-closed violated)" >&2
  exit 1
fi
grep -q 'genuinely mid-roll' "$TMP/c77/out.txt" || { echo "FAIL: mid-roll rejection does not name the class (#5391)" >&2; exit 1; }
# (4) An override that cannot be RECORDED is refused — no unaudited carve-outs.
if c77_run "$TMP/c77/override.json" 1; then
  echo "FAIL: gate passed with an override whose audit-record patch FAILED (#5391 unaudited carve-out)" >&2
  exit 1
fi
grep -q 'MUST be recorded to be used' "$TMP/c77/out.txt" || { echo "FAIL: record-failure rejection does not explain itself (#5391)" >&2; exit 1; }
# (5) Vacuity control — an all-healthy env still passes, and the pass CLEARS
#     any previous run's record (empty settledRollOverrides write).
if ! c77_run "$TMP/c77/clean.json"; then
  echo "FAIL: gate blocked a fully-healthy env — Case 77 harness or gate broken (#5391)" >&2
  cat "$TMP/c77/out.txt" >&2
  exit 1
fi
grep -q 'settledRollOverrides' "$TMP/c77/patch.log" || { echo "FAIL: clean pass did not clear the settledRollOverrides record — a previous override would linger as a phantom audit entry (#5391)" >&2; exit 1; }
# (6) DependencyNotReady cascade — the hw290 shape: the stalled root AND its
#     permanently-DependencyNotReady dependent are both overridable by name.
if ! c77_run "$TMP/c77/cascade.json"; then
  echo "FAIL: gate blocked the stalled-root + DependencyNotReady-dependent pair despite both carrying named overrides (#5391 hw290 cascade shape)" >&2
  cat "$TMP/c77/out.txt" >&2
  exit 1
fi
grep -q 'env settled WITH 2 named operator override' "$TMP/c77/out.txt" || { echo "FAIL: cascade pass does not announce both overrides (#5391)" >&2; exit 1; }
# ── #6253 — the HOLLOW-PIN terminal shape (live hw296, dep e689e3b34a75fdec).
# A pin whose chart version was never published parks the HR on
# Ready=False/SourceNotReady with NO Stalled condition at all, so the
# Stalled-only classifier called it "genuinely mid-roll": the gate told the
# operator to wait for something that can never arrive, AND the #5391 named
# override was rejected on it, leaving only the whole-gate kill switch.
cat > "$TMP/c77/hollow.json" <<'C77H'
{"items":[{"metadata":{"name":"bp-guacamole","namespace":"flux-system","generation":3},"spec":{"chart":{"spec":{"version":"0.2.40"}}},"status":{"observedGeneration":2,"conditions":[{"type":"Reconciling","status":"True","reason":"Progressing","message":"Fulfilling prerequisites"},{"type":"Ready","status":"False","reason":"SourceNotReady","message":"HelmChart 'flux-system/flux-system-bp-guacamole' is not ready: chart pull error: failed to download chart for remote reference: failed to get 'oci://ghcr.io/openova-io/bp-guacamole:0.2.40': ghcr.io/openova-io/bp-guacamole:0.2.40: not found"},{"type":"Released","status":"True","reason":"UpgradeSucceeded","message":"Helm upgrade succeeded for release guacamole/guacamole.v2 with chart bp-guacamole@0.2.39"}]}}]}
C77H
jq '.items[0].metadata.annotations = {"catalyst.openova.io/cutover-settled-roll-override":"bp-guacamole 0.2.40 unpublished, publish job aborted on #6247 markers"}' \
  "$TMP/c77/hollow.json" > "$TMP/c77/hollow-override.json"
# NARROWNESS CONTROL A — same Ready=False + SourceNotReady, but a TRANSIENT
# pull failure rather than an absent artifact. It must stay classified
# mid-roll (waiting genuinely can clear it), and an override on it must stay
# REJECTED. Without this control the new classifier could be a blanket
# "SourceNotReady is terminal" and still pass every assertion above.
jq '.items[0].status.conditions[1].message = "HelmChart '"'"'flux-system/flux-system-bp-guacamole'"'"' is not ready: chart pull error: failed to download chart for remote reference: context deadline exceeded"' \
  "$TMP/c77/hollow.json" > "$TMP/c77/transient-source.json"
jq '.items[0].metadata.annotations = {"catalyst.openova.io/cutover-settled-roll-override":"impatient about a transient pull"}' \
  "$TMP/c77/transient-source.json" > "$TMP/c77/transient-source-annotated.json"
# NARROWNESS CONTROL B — the shape a bare `not found` test gets WRONG, taken
# verbatim off live hw296 while it reconciled: bp-sso-bridge and bp-trivy on
# `ArtifactFailed` / "Source not ready: artifact not found. Retrying in 30s".
# That is Flux's own artifact store rebuilding after a source-controller
# restart. The charts exist, the state clears itself in ~30s, and calling it
# a hollow pin would tell the operator to publish a version that is already
# published. It carries BOTH suspect properties — a reason in the terminal
# set AND the literal words "not found" — so it is the control that actually
# constrains the predicate.
jq '.items[0].status.conditions[1].reason = "ArtifactFailed" | .items[0].status.conditions[1].message = "Source not ready: artifact not found. Retrying in 30s"' \
  "$TMP/c77/hollow.json" > "$TMP/c77/artifact-rebuild.json"
jq '.items[0].metadata.annotations = {"catalyst.openova.io/cutover-settled-roll-override":"impatient about an artifact rebuild"}' \
  "$TMP/c77/artifact-rebuild.json" > "$TMP/c77/artifact-rebuild-annotated.json"
# (7) Hollow pin, no override → BLOCKS, named TERMINAL, with the PUBLISH/RE-PIN
#     remedy and explicitly NOT the `flux reconcile --reset` remedy (which
#     cannot create an artifact that was never pushed).
if c77_run "$TMP/c77/hollow.json"; then
  echo "FAIL: gate PASSED on a hollow pin (chart version absent from the registry) (#6253)" >&2
  cat "$TMP/c77/out.txt" >&2
  exit 1
fi
if ! grep -q 'does not exist in the registry' "$TMP/c77/out.txt"; then
  echo "FAIL: hollow pin is not tagged TERMINAL — the gate still calls an unpublished chart version 'genuinely mid-roll' and tells the operator to wait forever (#6253)" >&2
  cat "$TMP/c77/out.txt" >&2
  exit 1
fi
if ! grep -q 'publish the pinned chart version' "$TMP/c77/out.txt"; then
  echo "FAIL: hollow-pin diagnosis does not name the actual remedy (publish / re-pin) (#6253)" >&2
  cat "$TMP/c77/out.txt" >&2
  exit 1
fi
if grep -q 'flux reconcile helmrelease' "$TMP/c77/out.txt"; then
  echo "FAIL: hollow pin was offered the Stalled remedy 'flux reconcile --reset' — retrying cannot create an unpublished artifact, so this sends the operator to a command that provably cannot work (#6253)" >&2
  cat "$TMP/c77/out.txt" >&2
  exit 1
fi
if grep -q 'genuinely mid-roll' "$TMP/c77/out.txt"; then
  echo "FAIL: gate still printed the 'wait for them to settle' advice for an env whose ONLY offender is terminal (#6253)" >&2
  cat "$TMP/c77/out.txt" >&2
  exit 1
fi
# (8) Hollow pin WITH a valid named override → the #5391 recovery seam is
#     REACHABLE for this shape (it was rejected as MID-ROLL before #6253).
if ! c77_run "$TMP/c77/hollow-override.json"; then
  echo "FAIL: gate REJECTED a named override on a hollow pin — the #5391 recovery seam is unreachable for the shape that most needs it (#6253)" >&2
  cat "$TMP/c77/out.txt" >&2
  exit 1
fi
if ! grep -q 'flux-system/bp-guacamole=bp-guacamole 0.2.40 unpublished' "$TMP/c77/patch.log"; then
  echo "FAIL: hollow-pin override was honored but not durably recorded (#6253/#5391)" >&2
  cat "$TMP/c77/patch.log" >&2
  exit 1
fi
# (9) Narrowness control — a TRANSIENT source failure must NOT be terminal.
if c77_run "$TMP/c77/transient-source.json"; then
  echo "FAIL: gate PASSED on a transiently-unreadable source — the settle check weakened (#6253)" >&2
  exit 1
fi
if grep -q 'does not exist in the registry' "$TMP/c77/out.txt"; then
  echo "FAIL: a TRANSIENT chart-pull failure (context deadline exceeded) was classified as a hollow pin — the #6253 predicate is a blanket SourceNotReady test, not an absent-artifact test" >&2
  cat "$TMP/c77/out.txt" >&2
  exit 1
fi
if ! grep -q 'genuinely mid-roll' "$TMP/c77/out.txt"; then
  echo "FAIL: a transient source failure lost its 'wait for it to settle' advice — waiting DOES clear this one (#6253)" >&2
  cat "$TMP/c77/out.txt" >&2
  exit 1
fi
if c77_run "$TMP/c77/transient-source-annotated.json"; then
  echo "FAIL: gate honored an override on a transiently-unreadable source — fail-closed override validation weakened by #6253" >&2
  cat "$TMP/c77/out.txt" >&2
  exit 1
fi
grep -q 'genuinely mid-roll' "$TMP/c77/out.txt" || { echo "FAIL: transient-source override rejection does not name the class (#6253)" >&2; exit 1; }
# (10) Narrowness control B — the LIVE hw296 artifact-rebuild shape. This one
#      carries BOTH suspect properties: a reason in the terminal set
#      (ArtifactFailed) AND the literal words "not found". A bare `not found`
#      predicate calls it a hollow pin and tells the operator to publish a
#      chart that is already published. It must stay mid-roll and stay
#      non-overridable — waiting genuinely clears it in ~30s.
if c77_run "$TMP/c77/artifact-rebuild.json"; then
  echo "FAIL: gate PASSED on a Flux artifact rebuild — the settle check weakened (#6253)" >&2
  exit 1
fi
if grep -q 'does not exist in the registry' "$TMP/c77/out.txt"; then
  echo "FAIL: 'Source not ready: artifact not found. Retrying in 30s' (ArtifactFailed) was classified as a hollow pin — the #6253 predicate reads the words 'not found' without requiring a REMOTE-resolution context, so it would tell the operator to publish an already-published chart (measured live on hw296: bp-sso-bridge, bp-trivy)" >&2
  cat "$TMP/c77/out.txt" >&2
  exit 1
fi
if ! grep -q 'genuinely mid-roll' "$TMP/c77/out.txt"; then
  echo "FAIL: a Flux artifact rebuild lost its 'wait for it to settle' advice — waiting DOES clear this one in ~30s (#6253)" >&2
  cat "$TMP/c77/out.txt" >&2
  exit 1
fi
if c77_run "$TMP/c77/artifact-rebuild-annotated.json"; then
  echo "FAIL: gate honored an override on a Flux artifact rebuild — fail-closed override validation weakened by #6253" >&2
  cat "$TMP/c77/out.txt" >&2
  exit 1
fi
grep -q 'genuinely mid-roll' "$TMP/c77/out.txt" || { echo "FAIL: artifact-rebuild override rejection does not name the class (#6253)" >&2; exit 1; }
# ── SOV-231 — the override does not hold on a release a Flux Kustomization
# applies: kustomize-controller removed the hand-set annotation from
# bp-powerdns, bp-external-dns and bp-powerdns-admin in both regions of a
# standing Sovereign within two minutes (25 Nov 2026). The measured shape:
# flux-system/bp-powerdns, label kustomize.toolkit.fluxcd.io/name=bootstrap-kit,
# Stalled after a refused upgrade.
c77_ks='.metadata.labels = {"kustomize.toolkit.fluxcd.io/name":"bootstrap-kit","kustomize.toolkit.fluxcd.io/namespace":"flux-system"}'
jq ".items[0].metadata.name = \"bp-powerdns\" | .items[0].metadata.namespace = \"flux-system\" | .items[0]${c77_ks}" \
  "$TMP/c77/stuck.json" > "$TMP/c77/kit-stuck.json"
jq --slurpfile k "$TMP/c77/kit-stuck.json" '.items += $k[0].items' "$TMP/c77/stuck.json" > "$TMP/c77/kit-mixed.json"
jq '.items[0].status = {"observedGeneration":5,"conditions":[{"type":"Ready","status":"False","reason":"Progressing","message":"Running upgrade"}]}' \
  "$TMP/c77/kit-stuck.json" > "$TMP/c77/kit-midroll.json"
jq '.items[0].metadata.annotations = {"catalyst.openova.io/cutover-settled-roll-override":"refused upgrade, ticket 5391"}' \
  "$TMP/c77/kit-stuck.json" > "$TMP/c77/kit-override.json"
c77_remedy_kit='[harbor-prewarm]     - a release of the kit (flux-system, Kustomization bootstrap-kit): deliver a candidate whose kit pins another version of its chart; a delivery does not gate a stalled or failing release its candidate repairs'
c77_remedy_reset='[harbor-prewarm]     - repair the release (the fix named above for its shape), then: flux reconcile helmrelease <name> -n <namespace> --reset'
c77_remedy_off='[harbor-prewarm]     - or, on an env confirmed settled by hand, the whole-gate switch prewarm.settledRollPreflight.enabled=false'
# (11) A Kustomization-applied terminal offender alone: BLOCKS, never offers
#      the annotation (not the command, not the key), names the release with
#      its Kustomization, and prints the three remedies that work.
if c77_run "$TMP/c77/kit-stuck.json"; then
  echo "FAIL: gate PASSED on a Stalled kit release with no override (SOV-231)" >&2
  cat "$TMP/c77/out.txt" >&2
  exit 1
fi
if grep -q -E 'catalyst\.openova\.io/cutover-settled-roll-override|kubectl annotate' "$TMP/c77/out.txt"; then
  echo "FAIL: the remedy for a release a Flux Kustomization applies still offers the override annotation, which kustomize-controller removes within minutes (SOV-231):" >&2
  cat "$TMP/c77/out.txt" >&2
  exit 1
fi
c77_n=$(grep -c -x -F '  applied by Kustomization bootstrap-kit: HelmRelease/flux-system/bp-powerdns' "$TMP/c77/out.txt" || true)
[ "${c77_n}" = 1 ] || { echo "FAIL: the kit release is not named once with its Kustomization (found ${c77_n}) (SOV-231)" >&2; cat "$TMP/c77/out.txt" >&2; exit 1; }
for c77_l in "${c77_remedy_kit}" "${c77_remedy_reset}" "${c77_remedy_off}"; do
  c77_n=$(grep -c -x -F "${c77_l}" "$TMP/c77/out.txt" || true)
  [ "${c77_n}" = 1 ] || { echo "FAIL: the remedy line is not printed once (found ${c77_n}): ${c77_l} (SOV-231)" >&2; cat "$TMP/c77/out.txt" >&2; exit 1; }
done
# (12) Mixed: the unlabelled stalled release keeps the override offer; only the
#      kit release is listed as Kustomization-applied.
if c77_run "$TMP/c77/kit-mixed.json"; then
  echo "FAIL: gate PASSED on two Stalled releases with no override (SOV-231)" >&2
  exit 1
fi
grep -q 'kubectl annotate helmrelease' "$TMP/c77/out.txt" || { echo "FAIL: the unlabelled stalled release lost the named-override offer (SOV-231 narrowed too far)" >&2; cat "$TMP/c77/out.txt" >&2; exit 1; }
c77_n=$(grep -c '^  applied by Kustomization ' "$TMP/c77/out.txt" || true)
[ "${c77_n}" = 1 ] || { echo "FAIL: ${c77_n} releases listed as Kustomization-applied, expected only flux-system/bp-powerdns (SOV-231)" >&2; cat "$TMP/c77/out.txt" >&2; exit 1; }
grep -q -x -F '[harbor-prewarm] 1 of the terminal releases are applied by a Flux Kustomization (label kustomize.toolkit.fluxcd.io/name). It removes a hand-set annotation within minutes, so no per-release override holds on them and none is offered:' "$TMP/c77/out.txt" \
  || { echo "FAIL: the mixed run does not count 1 Kustomization-applied terminal release (SOV-231)" >&2; cat "$TMP/c77/out.txt" >&2; exit 1; }
# (13) A Kustomization-applied release that is only mid-roll: the summary line
#      no longer names the annotation; direction (1)'s unlabelled release does.
if c77_run "$TMP/c77/kit-midroll.json"; then
  echo "FAIL: gate PASSED on a mid-roll kit release (SOV-231)" >&2
  exit 1
fi
if grep -q -F 'catalyst.openova.io/cutover-settled-roll-override' "$TMP/c77/out.txt"; then
  echo "FAIL: the summary for a mid-roll kit release still names the override annotation (SOV-231)" >&2
  cat "$TMP/c77/out.txt" >&2
  exit 1
fi
c77_run "$TMP/c77/stuck.json" || true
grep -q -F '(settled-roll pre-flight #4982/#5391; named per-release override, on a HelmRelease no Flux Kustomization applies: the catalyst.openova.io/cutover-settled-roll-override annotation; whole-gate emergency kill' "$TMP/c77/out.txt" \
  || { echo "FAIL: the summary for an unlabelled offender lost the override and where it holds (SOV-231)" >&2; cat "$TMP/c77/out.txt" >&2; exit 1; }
# (14) Validation and record unchanged: an annotation still present on a kit
#      release is honored and recorded as before.
if ! c77_run "$TMP/c77/kit-override.json"; then
  echo "FAIL: a valid override still present on a kit release was refused — SOV-231 must not change the validation" >&2
  cat "$TMP/c77/out.txt" >&2
  exit 1
fi
grep -q -F 'flux-system/bp-powerdns=refused upgrade, ticket 5391' "$TMP/c77/patch.log" || { echo "FAIL: the honored kit-release override was not recorded (SOV-231)" >&2; cat "$TMP/c77/patch.log" >&2; exit 1; }
echo "  PASS (SOV-231: a Stalled release a Flux Kustomization applies is refused without offering the annotation and with the three remedies that work; a mixed run keeps the offer for the unlabelled one; a mid-roll kit release's summary drops it; an annotation still present is honored and recorded as before)"
echo "  PASS (#5391/#6253: gate executed in 13 directions — stuck+no-override blocks with TERMINAL diagnosis and remedy, valid named override passes AND records <ns>/<name>=<reason> durably, empty-reason/healthy/mid-roll overrides all fail-closed, unrecordable override refused, clean pass clears the record, hw290 DependencyNotReady cascade overridable, hw296 hollow pin tagged TERMINAL with the publish/re-pin remedy and NOT the reconcile-reset one and is overridable, two narrowness CONTROLS stay mid-roll and stay non-overridable — a transient chart-pull failure and the live hw296 ArtifactFailed "artifact not found. Retrying in 30s" rebuild that carries both suspect properties; extracted gate ${c77_lines} lines)"

echo "[cutover-contract] Case 91: the isolation proof runs LAST — every pivot precedes the deny-egress hold (#6214)"
# #6214. Step-08's PRE-HOLD lints assert that every Flux source, every workload
# image ref and every Crossplane Provider package already resolves to a
# Sovereign-local host. Three steps that PRODUCE exactly that state used to run
# AFTER it: vcluster-registry-pivot and crossplane-provider-pivot (both since
# deleted: step 03's closure copy carries their images and packages).
#
# Measured on hw295 (2026-08-13): the cutover reached 7/11 and failed step-08 on
#   EXTERNAL-PROVIDER-PACKAGE [primary] provider-opentofu
#     xpkg.upbound.io/upbound/provider-opentofu:v1.1.3
# whose remedy is "re-run step-11's crossplane-provider-pivot" — a step the gate
# had made unreachable. Step-08 fails, 9/10/11 never run, the provider is never
# pivoted, and the next attempt fails identically. cutoverComplete was
# structurally unreachable on any Sovereign carrying an external Provider.
#
# The invariant, pinned so a future renumber cannot quietly reintroduce it:
# the egress-block-test's order MUST be strictly greater than every other
# step's. This asserts the RELATION, not a literal order — renumbering stays
# free, inverting the relation does not.
egress_order="$(awk '/cutover-step-08-egress-block-test/{c=1} c&&/bp.openova.io\/cutover-order:/{gsub(/[^0-9]/,"",$2); print $2; exit}' "$TMP/render.yaml")"
if [ -z "$egress_order" ]; then
  echo "FAIL: could not read the egress-block-test cutover-order label (#6214)" >&2
  exit 1
fi
max_other=0; offenders=""
while read -r ord name; do
  [ -z "$ord" ] && continue
  case "$name" in *egress-block-test*) continue ;; esac
  [ "$ord" -gt "$max_other" ] && max_other="$ord"
  [ "$ord" -gt "$egress_order" ] && offenders="$offenders $name(order=$ord)"
done <<EOF2
$(awk '/bp.openova.io\/cutover-order:/{ord=$2; gsub(/[^0-9]/,"",ord); print ord" "prev} {if ($0 ~ /name: cutover-step-/) prev=$2}' "$TMP/render.yaml")
EOF2
if [ -n "$offenders" ]; then
  echo "FAIL: these steps run AFTER the deny-egress hold, so the hold cannot prove what they establish (#6214):$offenders" >&2
  exit 1
fi
if [ "$egress_order" -le "$max_other" ]; then
  echo "FAIL: egress-block-test order=$egress_order is not strictly last (max other=$max_other) (#6214)" >&2
  exit 1
fi
echo "  PASS (#6214: egress-block-test order=$egress_order runs strictly after every pivot, max other=$max_other)"

echo "[cutover-contract] Case 90: Step-03 Phase A0 must NOT gate on the cutover chart's OWN workloads (#6198) — EXECUTED, with a control proving the exclusion does not leak"
# WHY: the gate's premise is "running != desired" — a workload mid-roll would be
# mirrored at its RUNNING tag, then rolled by step-04/07 to a DESIRED tag that was
# never mirrored. That premise cannot hold for the cutover's own components: the
# cutover does not roll itself. Left in scope, one of them DEADLOCKS the cutover.
# Measured live on hw295: Deployment/catalyst/cutover-daytwo-harbor-reconciler sits
# 0/1 Running because its readiness probe withholds READY until the local Harbor is
# populated — which is exactly what THIS step does. Step-03 waited on it; it waited
# on step-03; cutover died at 9%, step 3 of 11.
c90_run() {
  # $1 = deployments fixture. Reuses the Case 77 extracted gate + stub layout.
  : > "$TMP/c77/patch.log"
  C77_HR_FIXTURE="$TMP/c90/empty-hr.json" C90_WL_FIXTURE="$1" \
  C77_PATCH_LOG="$TMP/c77/patch.log" C77_PATCH_RC=0 \
  PATH="$TMP/c90/bin:$PATH" \
  STATUS_CONFIGMAP_NAME=self-sovereign-cutover-status \
  STATUS_CONFIGMAP_NAMESPACE=cutover-test \
  SETTLED_ROLL_PREFLIGHT=true \
  sh "$TMP/c77/gate.sh" > "$TMP/c90/out.txt" 2>&1
}
mkdir -p "$TMP/c90/bin"
printf '{"items":[]}' > "$TMP/c90/empty-hr.json"
cat > "$TMP/c90/bin/kubectl" <<'C90STUB'
#!/bin/sh
case "$*" in
  # See the Case 77 stub for why the selector is REQUIRED here (#6273).
  *"get namespaces"*)
      case "$*" in
        *"-l openova.io/organization"*) ;;
        *) echo "c90-stub-kubectl: namespace listing without the openova.io/organization selector: $*" >&2; exit 9 ;;
      esac
      if [ -n "${C77_NS_FIXTURE:-}" ]; then cat "${C77_NS_FIXTURE}"; else printf '{"items":[]}'; fi ;;
  *"get helmreleases"*) cat "${C77_HR_FIXTURE:?}" ;;
  *"get deployments,statefulsets"*) cat "${C90_WL_FIXTURE:?}" ;;
  *"patch configmap"*) printf '%s\n' "$*" >> "${C77_PATCH_LOG:?}"; exit "${C77_PATCH_RC:-0}" ;;
  *) echo "c90-stub-kubectl: unhandled args: $*" >&2; exit 9 ;;
esac
C90STUB
chmod +x "$TMP/c90/bin/kubectl"
# The live hw295 offender: the chart's OWN day-two reconciler, never Ready.
cat > "$TMP/c90/own.json" <<'C90F'
{"items":[{"kind":"Deployment","metadata":{"name":"cutover-daytwo-harbor-reconciler","namespace":"catalyst","generation":1,"labels":{"app.kubernetes.io/name":"bp-self-sovereign-cutover","app.kubernetes.io/component":"daytwo-harbor-reconciler"}},"spec":{"replicas":1},"status":{"observedGeneration":1,"updatedReplicas":1,"readyReplicas":0}}]}
C90F
# CONTROL: byte-identical shape, foreign chart label. MUST still be caught.
jq '.items[0].metadata.name = "some-tenant-app"
    | .items[0].metadata.namespace = "acme"
    | .items[0].metadata.labels["app.kubernetes.io/name"] = "bp-wordpress"' \
  "$TMP/c90/own.json" > "$TMP/c90/foreign.json"

if ! c90_run "$TMP/c90/own.json"; then
  echo "FAIL: the gate REFUSED an env whose only unsettled workload is the cutover's OWN day-two reconciler — that is the #6198 deadlock (step-03 waits for the mirror-checker, the mirror-checker waits for step-03)" >&2
  sed -n '1,20p' "$TMP/c90/out.txt" >&2
  exit 1
fi
if grep -q 'cutover-daytwo-harbor-reconciler' "$TMP/c90/out.txt"; then
  echo "FAIL: the gate named the chart's own day-two reconciler as an offender (#6198)" >&2
  exit 1
fi
# CONTROL — without this the exclusion could match everything and still "pass".
if c90_run "$TMP/c90/foreign.json"; then
  echo "FAIL: CONTROL — a FOREIGN unsettled Deployment (identical shape, app.kubernetes.io/name=bp-wordpress) was NOT caught; the #6198 exclusion leaked and the settled-roll gate is now fail-open" >&2
  exit 1
fi
if ! grep -q 'acme/some-tenant-app' "$TMP/c90/out.txt"; then
  echo "FAIL: CONTROL — the foreign Deployment was refused but never NAMED; the operator cannot act on an unnamed offender" >&2
  exit 1
fi
echo "  PASS (#6198: the chart's own workloads are excluded from its own settled-roll gate, and the CONTROL proves a foreign unsettled Deployment is still caught and named)"

echo "[cutover-contract] Case 94: Step-03 Phase A0 must NOT gate on the cutover chart's OWN HelmRelease (#6262) — EXECUTED, with controls proving the exclusion does not leak and is not name-only"
# WHY: #6198 removed the chart's own WORKLOADS from this gate for circularity and
# stopped there. The HelmRelease selection kept filtering only on spec.suspend and
# the #5391 override annotation — so the release that IS RUNNING THE GATE was
# judged by the gate. The script executing Phase A0 was rendered from the
# INSTALLED revision, so it is self-consistent by construction and the cutover
# never rolls itself mid-run; a pending upgrade of it cannot invalidate the mirror
# this step builds. Left in scope it is a dead end with no in-chart remedy: the
# only vehicle for a fix is a new version of the chart that cannot install.
#
# Live hw296 (dep e689e3b34a75fdec), fourth attempt, step 3 of 11: 67
# HelmReleases, exactly ONE not Ready — flux-system/bp-self-sovereign-cutover,
# 404 on its own pinned 0.1.183 — and zero pending workloads. The env was
# settled and the gate blocked on its own hollow pin.
c93_run() {
  # $1 = HR fixture. Reuses the Case 77 extracted gate + stub layout, whose
  # kubectl stub already answers deployments,statefulsets with an empty set.
  c77_run "$1"
}
mkdir -p "$TMP/c93"
# The live hw296 shape: own release, own chart, 404 on the pinned version.
cat > "$TMP/c93/own-chart.json" <<'C93F'
{"items":[{"metadata":{"name":"bp-self-sovereign-cutover","namespace":"flux-system","generation":7},"spec":{"chart":{"spec":{"chart":"bp-self-sovereign-cutover","version":"0.1.183"}}},"status":{"observedGeneration":7,"conditions":[{"type":"Ready","status":"False","reason":"SourceNotReady","message":"HelmChart 'flux-system/flux-system-bp-self-sovereign-cutover' is not ready: chart pull error: failed to download chart for remote reference: failed to get 'oci://ghcr.io/openova-io/bp-self-sovereign-cutover:0.1.183': ghcr.io/openova-io/bp-self-sovereign-cutover:0.1.183: not found"}]}}]}
C93F
# Same release expressed the OTHER supported way — .spec.chartRef (an
# OCIRepository), where .spec.chart.spec.chart does not exist at all. Without the
# metadata.name leg of _is_own_release this fixture would sail straight back into
# the deadlock, and nothing else in this file would notice.
jq 'del(.items[0].spec.chart) | .items[0].spec.chartRef = {"kind":"OCIRepository","name":"bp-self-sovereign-cutover"}' \
  "$TMP/c93/own-chart.json" > "$TMP/c93/own-chartref.json"
# CONTROL: byte-identical failure shape, FOREIGN chart and name. Must still block.
jq '.items[0].metadata.name = "bp-guacamole"
    | .items[0].spec.chart.spec.chart = "bp-guacamole"
    | .items[0].status.conditions[0].message = "HelmChart '\''flux-system/flux-system-bp-guacamole'\'' is not ready: chart pull error: failed to download chart for remote reference: failed to get '\''oci://ghcr.io/openova-io/bp-guacamole:0.2.40'\'': ghcr.io/openova-io/bp-guacamole:0.2.40: not found"' \
  "$TMP/c93/own-chart.json" > "$TMP/c93/foreign.json"

for _fx in own-chart own-chartref; do
  if ! c93_run "$TMP/c93/${_fx}.json"; then
    echo "FAIL: the gate REFUSED an env whose only unsettled HelmRelease is the cutover's OWN (${_fx}) — that is the #6262 deadlock: the fix can only ship as a new version of the chart that cannot install" >&2
    sed -n '1,20p' "$TMP/c77/out.txt" >&2
    exit 1
  fi
  if grep -q 'mid-roll: HelmRelease/flux-system/bp-self-sovereign-cutover' "$TMP/c77/out.txt"; then
    echo "FAIL: the gate named its OWN HelmRelease as a blocking offender (${_fx}) (#6262)" >&2
    exit 1
  fi
  # The exclusion must not be SILENT — an unsettled own release still means no
  # newer cutover chart is reaching this Sovereign, and only this line says so.
  if ! grep -q 'own (not gated): HelmRelease/flux-system/bp-self-sovereign-cutover' "$TMP/c77/out.txt"; then
    echo "FAIL: the gate skipped its own unsettled HelmRelease (${_fx}) WITHOUT reporting it — a silent exclusion hides that future cutover chart fixes cannot land on this Sovereign (#6262)" >&2
    exit 1
  fi
done
# CONTROL — without this the exclusion could match every HelmRelease and still "pass".
if c93_run "$TMP/c93/foreign.json"; then
  echo "FAIL: CONTROL — a FOREIGN HelmRelease with a byte-identical hollow-pin failure (bp-guacamole) was NOT caught; the #6262 exclusion leaked and the settled-roll gate is now fail-open" >&2
  exit 1
fi
if ! grep -q 'HelmRelease/flux-system/bp-guacamole' "$TMP/c77/out.txt"; then
  echo "FAIL: CONTROL — the foreign HelmRelease was refused but never NAMED; the operator cannot act on an unnamed offender" >&2
  exit 1
fi
# ...and it must still carry the #6253 hollow-pin remedy, not the stalled one.
if ! grep -q 'does not exist in the registry' "$TMP/c77/out.txt"; then
  echo "FAIL: CONTROL — the foreign hollow pin lost its TERMINAL hollow-pin classification; #6253's remedy split regressed" >&2
  exit 1
fi
echo "  PASS (#6262: the chart's own HelmRelease is excluded from its own settled-roll gate under BOTH the .spec.chart and .spec.chartRef shapes and is still reported as a non-blocking NOTE; the CONTROL proves a foreign hollow pin is still caught, named, and classified TERMINAL)"

echo "[cutover-contract] Case 92: the cutover-order labels are a CONTIGUOUS 1..N permutation — no duplicate, no gap (#6235, UAT row 166)"
# UAT row 166 asks the `cutover` group on /jobs to read all green. The order
# the group renders in is not the filename order — catalyst-api's
# listCutoverSteps (api/internal/handler/cutover.go:513) sorts on the integer
# `bp.openova.io/cutover-order` label and, ON A TIE, falls back to the ConfigMap
# NAME. That tiebreak is alphabetical, which is exactly the #6093 defect the
# order labels exist to prevent: two steps sharing an order silently restore
# lexicographic sequencing for that pair.
#
# Nothing else in this file can see that. Case 2 counts the step CMs (4) — a
# count is satisfied by any permutation and by any duplicate. Case 91 pins the
# egress-block-test as strictly last — a relation between one step and the max,
# blind to a collision or a hole among the other three. #6214 renumbered four
# labels by hand; a fifth hand-edit that lands two steps on the same integer
# would pass both existing gates.
#
# Assert the whole map at once: the sorted order values must equal 1..N exactly.
# That is one predicate for three defects — duplicate, gap, and off-by-one base.
yq 'select(.kind == "ConfigMap" and .metadata.labels."app.kubernetes.io/component" == "cutover-step")
    | .metadata.labels."bp.openova.io/cutover-order" + " " + .data.stepName' \
  "$TMP/render.yaml" | grep -vx -- --- | sort -n > "$TMP/c92-orders.txt"
c92_n="$(wc -l < "$TMP/c92-orders.txt")"
if [ "$c92_n" -ne 6 ]; then
  echo "FAIL: expected 6 order-bearing step ConfigMaps, read $c92_n (#6235)" >&2
  cat "$TMP/c92-orders.txt" >&2
  exit 1
fi
c92_got="$(cut -d' ' -f1 "$TMP/c92-orders.txt" | paste -sd, -)"
c92_want="$(seq 1 "$c92_n" | paste -sd, -)"
if [ "$c92_got" != "$c92_want" ]; then
  # Name the actual shape so the operator sees WHICH kind of break it is.
  c92_dupes="$(cut -d' ' -f1 "$TMP/c92-orders.txt" | sort -n | uniq -d | paste -sd' ' -)"
  echo "FAIL: the cutover-order labels are not a contiguous 1..$c92_n permutation (#6235, UAT row 166)." >&2
  echo "       got:  $c92_got" >&2
  echo "       want: $c92_want" >&2
  [ -n "$c92_dupes" ] && echo "       DUPLICATE order value(s): $c92_dupes — listCutoverSteps ties break on ConfigMap NAME, so those steps sequence alphabetically (the #6093 defect)" >&2
  echo "       full map:" >&2
  sed 's/^/         /' "$TMP/c92-orders.txt" >&2
  exit 1
fi
# CONTROL — the predicate must REJECT a duplicate, or it is only counting rows.
# Same six steps, orders 2 and 3 collapsed onto 2: a shape that renders
# perfectly and that Case 2 (count) and Case 91 (egress strictly last) both pass.
printf '1\n2\n2\n4\n5\n6\n' > "$TMP/c92-dupe.txt"
c92_ctl_got="$(sort -n "$TMP/c92-dupe.txt" | paste -sd, -)"
if [ "$c92_ctl_got" = "$c92_want" ]; then
  echo "FAIL: CONTROL — a duplicated order value compared EQUAL to the contiguous 1..$c92_n sequence; Case 92's predicate cannot detect a collision (#6235)" >&2
  exit 1
fi
# The chain itself, by name in order: the step-3 closure copy, the node registry
# pivot, the upstream flip, the ownership pivot, and the deny-egress hold
# strictly last.
c92_chain="$(cut -d' ' -f2 "$TMP/c92-orders.txt" | paste -sd' ' -)"
if [ "$c92_chain" != "harbor-prewarm registry-pivot upstream-flip ownership-pivot parent-release egress-block-test" ]; then
  echo "FAIL: the chain is '$c92_chain', not 'harbor-prewarm registry-pivot upstream-flip ownership-pivot parent-release egress-block-test'" >&2
  exit 1
fi
echo "  PASS (#6235: cutover-order is a contiguous 1..$c92_n permutation — $c92_got; chain $c92_chain; CONTROL proves a duplicate order is rejected)"

echo "[cutover-contract] Case 93: the pre-seeded status ConfigMap's step slugs EQUAL the step ConfigMaps' stepNames (#6235, UAT row 166)"
# The /jobs cutover group is seeded by chrootSeedCutoverActivity
# (api/internal/handler/jobs.go:503-509), which UNIONs two sources:
#   ordered  — listCutoverSteps, from the step ConfigMaps' order labels
#   durable  — listStepNamesFromStatus, the `step.<slug>.result` keys pre-seeded
#              into self-sovereign-cutover-status by 09-cutover-status-configmap.yaml
# The union is deliberate (#3646: a completed cutover whose step CMs were reaped
# must still render). Its cost is that the SEED is authoritative for existence:
# a slug that appears ONLY in the status ConfigMap becomes a row on the cutover
# group that has no step ConfigMap behind it, so the engine never runs it, and it
# can never leave `pending`. The group could then never read all green — UAT
# row 166 would fail forever on a chain that is otherwise perfectly healthy, and
# the failure would look like a stuck step rather than a typo in a template.
#
# One transposed character in either file produces it, and every other gate is
# blind: the seed keys carry no order label (Cases 2/92 skip them), no podSpec
# (Case 3 skips them), and the count `totalSteps` is a hand-written literal.
c93_steps="$(yq 'select(.kind == "ConfigMap" and .metadata.labels."app.kubernetes.io/component" == "cutover-step") | .data.stepName' "$TMP/render.yaml" | grep -vx -- --- | sort)"
c93_seed="$(yq 'select(.kind == "ConfigMap" and .metadata.name == "self-sovereign-cutover-status") | .data | keys | .[]' "$TMP/render.yaml" \
  | sed -n 's/^step\.\(.*\)\.result$/\1/p' | sort)"
if [ "$c93_steps" != "$c93_seed" ]; then
  echo "FAIL: the status ConfigMap's pre-seeded step slugs do not match the step ConfigMaps' stepNames (#6235, UAT row 166)." >&2
  echo "       only in the step ConfigMaps (seeded nowhere — absent from the durable record):" >&2
  comm -23 <(printf '%s\n' "$c93_steps") <(printf '%s\n' "$c93_seed") | sed 's/^/         /' >&2
  echo "       only in the status seed (a /jobs row with no step behind it — can never go green):" >&2
  comm -13 <(printf '%s\n' "$c93_steps") <(printf '%s\n' "$c93_seed") | sed 's/^/         /' >&2
  exit 1
fi
# totalSteps is what the wizard renders as the denominator ("3 of 7"). A drift
# here does not strand a row, but it misreports the chain length on every screen
# that shows progress, including the one UAT row 166 is read off.
c93_total="$(yq 'select(.kind == "ConfigMap" and .metadata.name == "self-sovereign-cutover-status") | .data.totalSteps' "$TMP/render.yaml")"
c93_count="$(printf '%s\n' "$c93_steps" | wc -l)"
if [ "$c93_total" != "$c93_count" ]; then
  echo "FAIL: status ConfigMap totalSteps=\"$c93_total\" but the chart renders $c93_count steps (#6235, UAT row 166)" >&2
  exit 1
fi
# CONTROL — the comparison must REJECT a one-character slug drift. Without this,
# an assertion that both lists are merely non-empty would look identical here.
c93_typo="$(printf '%s\n' "$c93_seed" | sed 's/^registry-pivot$/registry-pivots/' | sort)"
if [ "$c93_steps" = "$c93_typo" ]; then
  echo "FAIL: CONTROL — a seed slug typo'd to 'registry-pivots' still compared EQUAL to the step stepNames; Case 93 cannot detect a stranded row (#6235)" >&2
  exit 1
fi
echo "  PASS (#6235: $c93_count step slugs seeded, exactly matching the step ConfigMaps; totalSteps=$c93_total; CONTROL proves a one-character slug drift is rejected)"

echo "[cutover-contract] Case 95: Step-03 Phase A0 partitions offenders by OWNERSHIP — an Organization-namespace offender WARNS and the cutover proceeds, a platform-namespace offender is still FATAL (#6273) — EXECUTED, both passes, with controls"
# WHY. Phase A0's premise is "running != desired", and it lists `helmreleases -A`
# plus `deployments,statefulsets -A` — so a customer's failed app install lands
# in the same fail-closed bucket as a broken platform component and holds the
# Sovereign's independence closed. Measured twice, independently:
#   hw290 — "7 offenders, ALL per-Org customer apps" (the template records it).
#   hw296, 2026-08-13 — the walk created Organization namespace `walkthree`;
#     HelmRelease/walkthree/{bp-agenity,bp-newapi,bp-wordpress-tenant} all
#     Ready=False Stalled=True RetriesExceeded (TERMINAL by this gate's own
#     classifier — Flux has permanently stopped retrying), plus
#     Deployment/walkthree/{bp-newapi,bp-wordpress-tenant} and
#     StatefulSet/walkthree/{bp-agenity,bp-stalwart-tenant} at 0/1. ZERO
#     platform offenders: all 68 flux-system HelmReleases Ready=True.
# A fully healthy Sovereign could not become independent because a customer app
# failed to install. #6198 already carved out the cutover's OWN workloads for
# circularity; this is the same shape one scope wider, argued on OWNERSHIP —
# the sovereign-admin cannot be required to repair an Organization's Application to
# earn sovereignty.
#
# BOTH passes must carry the partition or it fixes nothing: the #5391 named
# override is HelmRelease-ONLY (`wl_pending` has no override check at all), so
# four of those seven hw296 offenders had no escape except the whole-gate kill
# switch. Directions (1) and (2) below exercise the HR pass and the workload
# pass SEPARATELY, each with its own leak control.
#
# No yq here: this case executes the RENDERED gate against kubectl JSON
# fixtures consumed by jq, so the v4.44.3 multi-document `//` trap (#6262)
# has no surface in it.
mkdir -p "$TMP/c95"
c95_run() {
  # $1 = HR fixture; $2 = workload fixture; $3 = namespaces fixture.
  # Reuses the Case 77 extracted gate + the Case 90 stub (which reads BOTH
  # object fixtures), so what runs here is what production runs.
  : > "$TMP/c77/patch.log"
  C77_HR_FIXTURE="$1" C90_WL_FIXTURE="$2" C77_NS_FIXTURE="$3" \
  C77_PATCH_LOG="$TMP/c77/patch.log" C77_PATCH_RC=0 \
  PATH="$TMP/c90/bin:$PATH" \
  STATUS_CONFIGMAP_NAME=self-sovereign-cutover-status \
  STATUS_CONFIGMAP_NAMESPACE=cutover-test \
  SETTLED_ROLL_PREFLIGHT=true \
  sh "$TMP/c77/gate.sh" > "$TMP/c95/out.txt" 2>&1
}
# The ownership label is a FIXED contract with the org-controller
# (core/controllers/organization/internal/gitops/manifests.go stamps
# openova.io/organization=<slug> on every Organization namespace; pinned by
# org_namespace_invariant_4292_test.go). Assert the literal, exactly as this
# file already does for the #5391 override annotation key.
if ! grep -q 'ORG_NAMESPACE_LABEL="openova.io/organization"' "$TMP/c77/gate.sh"; then
  echo "FAIL: the Organization-namespace label drifted from the org-controller's contract openova.io/organization — the partition would classify every customer namespace as platform (#6273)" >&2
  exit 1
fi
# Fixtures: the live hw296 label-selected namespace list, and the live offenders.
cat > "$TMP/c95/ns-org.json" <<'C95NS'
{"items":[
{"metadata":{"name":"hw296-omani-works","labels":{"openova.io/organization":"hw296-omani-works","openova.io/tier":"org"}}},
{"metadata":{"name":"walkone","labels":{"openova.io/organization":"walkone","openova.io/tier":"org"}}},
{"metadata":{"name":"walktwo","labels":{"openova.io/organization":"walktwo","openova.io/tier":"org"}}},
{"metadata":{"name":"walkthree","labels":{"openova.io/organization":"walkthree","openova.io/tier":"org"}}}
]}
C95NS
printf '{"items":[]}' > "$TMP/c95/ns-none.json"
printf '{"items":[]}' > "$TMP/c95/empty.json"
cat > "$TMP/c95/hr-org.json" <<'C95HR'
{"items":[
{"metadata":{"name":"bp-agenity","namespace":"walkthree","generation":1},"spec":{"chart":{"spec":{"chart":"bp-agenity"}}},"status":{"observedGeneration":1,"conditions":[{"type":"Ready","status":"False","reason":"InstallFailed","message":"Helm install failed for release walkthree/bp-agenity: timed out waiting for the condition"},{"type":"Stalled","status":"True","reason":"RetriesExceeded","message":"Failed to install after 1 attempt(s)"}]}},
{"metadata":{"name":"bp-newapi","namespace":"walkthree","generation":1},"spec":{"chart":{"spec":{"chart":"bp-newapi"}}},"status":{"observedGeneration":1,"conditions":[{"type":"Ready","status":"False","reason":"InstallFailed","message":"Helm install failed for release walkthree/bp-newapi: timed out waiting for the condition"},{"type":"Stalled","status":"True","reason":"RetriesExceeded","message":"Failed to install after 1 attempt(s)"}]}},
{"metadata":{"name":"bp-wordpress-tenant","namespace":"walkthree","generation":1},"spec":{"chart":{"spec":{"chart":"bp-wordpress-tenant"}}},"status":{"observedGeneration":1,"conditions":[{"type":"Ready","status":"False","reason":"InstallFailed","message":"Helm install failed for release walkthree/bp-wordpress-tenant: timed out waiting for the condition"},{"type":"Stalled","status":"True","reason":"RetriesExceeded","message":"Failed to install after 1 attempt(s)"}]}}
]}
C95HR
cat > "$TMP/c95/wl-org.json" <<'C95WL'
{"items":[
{"kind":"Deployment","metadata":{"name":"bp-newapi","namespace":"walkthree","generation":1},"spec":{"replicas":1},"status":{"observedGeneration":1,"updatedReplicas":1,"readyReplicas":0}},
{"kind":"Deployment","metadata":{"name":"bp-wordpress-tenant","namespace":"walkthree","generation":1},"spec":{"replicas":1},"status":{"observedGeneration":1,"updatedReplicas":1,"readyReplicas":0}},
{"kind":"StatefulSet","metadata":{"name":"bp-agenity","namespace":"walkthree","generation":1},"spec":{"replicas":1},"status":{"observedGeneration":1,"updatedReplicas":1,"readyReplicas":0}},
{"kind":"StatefulSet","metadata":{"name":"bp-stalwart-tenant","namespace":"walkthree","generation":1},"spec":{"replicas":1},"status":{"observedGeneration":1,"updatedReplicas":1,"readyReplicas":0}}
]}
C95WL
# Workload CONTROL — byte-identical shapes moved into a PLATFORM namespace.
jq '[.items[] | .metadata.namespace = "harbor"] as $i | {items: $i}' \
  "$TMP/c95/wl-org.json" > "$TMP/c95/wl-plt.json"
# Platform HelmRelease offender: the live hw296 hollow pin, in flux-system.
cat > "$TMP/c95/hr-plt.json" <<'C95P'
{"items":[{"metadata":{"name":"bp-guacamole","namespace":"flux-system","generation":3},"spec":{"chart":{"spec":{"chart":"bp-guacamole","version":"0.2.40"}}},"status":{"observedGeneration":2,"conditions":[{"type":"Ready","status":"False","reason":"SourceNotReady","message":"HelmChart 'flux-system/flux-system-bp-guacamole' is not ready: chart pull error: failed to download chart for remote reference: failed to get 'oci://ghcr.io/openova-io/bp-guacamole:0.2.40': ghcr.io/openova-io/bp-guacamole:0.2.40: not found"}]}}]}
C95P
# VACUITY CONTROL fixture for the platform-FATAL direction: the SAME offender,
# with the ONE discriminating input flipped — flux-system listed as an
# Organization namespace. Synthetic (the org-controller never labels
# flux-system), and that is the point: it isolates the predicate.
jq '.items += [{"metadata":{"name":"flux-system","labels":{"openova.io/organization":"flux-system"}}}]' \
  "$TMP/c95/ns-org.json" > "$TMP/c95/ns-plus-fluxsystem.json"
# Stale-override fixtures: a HEALTHY release still carrying a #5391 annotation.
cat > "$TMP/c95/hr-org-healthy-annotated.json" <<'C95OA'
{"items":[{"metadata":{"name":"bp-agenity","namespace":"walkthree","generation":2,"annotations":{"catalyst.openova.io/cutover-settled-roll-override":"was stalled during the 2026-08-13 walk"}},"spec":{"chart":{"spec":{"chart":"bp-agenity"}}},"status":{"observedGeneration":2,"conditions":[{"type":"Ready","status":"True","reason":"ReconciliationSucceeded","message":"Release reconciliation succeeded"}]}}]}
C95OA
jq '.items[0].metadata.namespace = "flux-system"' \
  "$TMP/c95/hr-org-healthy-annotated.json" > "$TMP/c95/hr-plt-healthy-annotated.json"

# (1) HELMRELEASE PASS — the three live walkthree releases WARN and the gate
#     proceeds, naming every one with the same evidence the FATAL path prints.
if ! c95_run "$TMP/c95/hr-org.json" "$TMP/c95/empty.json" "$TMP/c95/ns-org.json"; then
  echo "FAIL: the gate REFUSED a Sovereign whose only unsettled HelmReleases are customer apps in an Organization namespace — a failed customer install still fail-closes Pillar 5 (#6273)" >&2
  sed -n '1,25p' "$TMP/c95/out.txt" >&2
  exit 1
fi
for _r in bp-agenity bp-newapi bp-wordpress-tenant; do
  if ! grep -q "not gated (Organization namespace): HelmRelease/walkthree/${_r}" "$TMP/c95/out.txt"; then
    echo "FAIL: the gate skipped Organization-namespace release ${_r} WITHOUT naming it — a silent narrowing of a fail-closed gate is indistinguishable from the gate not working (#6273)" >&2
    cat "$TMP/c95/out.txt" >&2
    exit 1
  fi
done
if ! grep -q 'not gated (Organization namespace): HelmRelease/walkthree/bp-agenity  \[TERMINAL' "$TMP/c95/out.txt"; then
  echo "FAIL: the warning rows dropped the #6253 TERMINAL classification — the skipped releases must be reported with exactly the evidence the FATAL path formats (#6273)" >&2
  exit 1
fi
if ! grep -q 'may need a re-install' "$TMP/c95/out.txt"; then
  echo "FAIL: the warning never states what the skip COSTS (a genuinely mid-roll app may be mirrored at a tag the post-cutover roll moves away from, and then fail to pull) — hiding the cost makes this a silent narrowing (#6273)" >&2
  exit 1
fi
if grep -q 'env NOT settled' "$TMP/c95/out.txt"; then
  echo "FAIL: the gate warned about the Organization offenders AND still declared the env not settled (#6273)" >&2
  exit 1
fi
# (2) WORKLOAD PASS — the half with no override seam at all. Same verdict.
if ! c95_run "$TMP/c95/empty.json" "$TMP/c95/wl-org.json" "$TMP/c95/ns-org.json"; then
  echo "FAIL: the gate REFUSED a Sovereign whose only unsettled workloads are customer apps in an Organization namespace — wl_pending has NO override check, so this shape's only escape was the whole-gate kill switch (#6273)" >&2
  sed -n '1,25p' "$TMP/c95/out.txt" >&2
  exit 1
fi
for _w in "Deployment/walkthree/bp-newapi" "Deployment/walkthree/bp-wordpress-tenant" "StatefulSet/walkthree/bp-agenity" "StatefulSet/walkthree/bp-stalwart-tenant"; do
  if ! grep -q "not gated (Organization namespace): ${_w}" "$TMP/c95/out.txt"; then
    echo "FAIL: Organization-namespace workload ${_w} was skipped without being named (#6273)" >&2
    cat "$TMP/c95/out.txt" >&2
    exit 1
  fi
done
# (3) CONTROL for (2) — the same four workloads in a PLATFORM namespace must
#     still be FATAL and named. Without this the workload partition could match
#     everything and every assertion above would still pass.
if c95_run "$TMP/c95/empty.json" "$TMP/c95/wl-plt.json" "$TMP/c95/ns-org.json"; then
  echo "FAIL: CONTROL — byte-identical unsettled workloads in the PLATFORM namespace harbor were NOT caught; the #6273 workload partition leaked and the settled-roll gate is fail-open" >&2
  cat "$TMP/c95/out.txt" >&2
  exit 1
fi
if ! grep -q 'mid-roll: Deployment/harbor/bp-newapi' "$TMP/c95/out.txt"; then
  echo "FAIL: CONTROL — the platform-namespace workload was refused but never NAMED (#6273)" >&2
  exit 1
fi
# (4) PLATFORM HELMRELEASE OFFENDER — still FATAL, still named, still carrying
#     the #6253 hollow-pin remedy, with Organizations present on the cluster.
if c95_run "$TMP/c95/hr-plt.json" "$TMP/c95/empty.json" "$TMP/c95/ns-org.json"; then
  echo "FAIL: a PLATFORM-namespace HelmRelease offender (flux-system/bp-guacamole) passed the gate — #6273 must not weaken the platform half in any way" >&2
  cat "$TMP/c95/out.txt" >&2
  exit 1
fi
if ! grep -q 'mid-roll: HelmRelease/flux-system/bp-guacamole' "$TMP/c95/out.txt"; then
  echo "FAIL: the platform offender was refused but never NAMED (#6273)" >&2
  exit 1
fi
if ! grep -q 'does not exist in the registry' "$TMP/c95/out.txt"; then
  echo "FAIL: the platform offender lost its #6253 hollow-pin classification under the #6273 partition" >&2
  exit 1
fi
if grep -q 'not gated (Organization namespace)' "$TMP/c95/out.txt"; then
  echo "FAIL: a flux-system release was reported as an Organization-namespace skip — the partition is matching namespaces it must not (#6273)" >&2
  exit 1
fi
# (5) VACUITY CONTROL for (4) — the platform-FATAL direction must be ABLE to go
#     the other way. Same offender, same fixtures, ONE input flipped:
#     flux-system now appears in the label-selected namespace list. If this run
#     also FATALs, direction (4) proves nothing about the predicate (it would be
#     passing because everything fails, not because ownership decided).
if ! c95_run "$TMP/c95/hr-plt.json" "$TMP/c95/empty.json" "$TMP/c95/ns-plus-fluxsystem.json"; then
  echo "FAIL: VACUITY CONTROL — flipping the ONLY discriminating input (flux-system present in the org-labelled namespace list) did NOT flip the verdict, so direction (4)'s FATAL is not evidence that the ownership predicate decides anything (#6273)" >&2
  cat "$TMP/c95/out.txt" >&2
  exit 1
fi
if ! grep -q 'not gated (Organization namespace): HelmRelease/flux-system/bp-guacamole' "$TMP/c95/out.txt"; then
  echo "FAIL: VACUITY CONTROL — the run passed but the release was never reported as a skip; the pass came from somewhere other than the partition (#6273)" >&2
  exit 1
fi
# (6) MIXED — a platform offender alongside Organization offenders: FATAL on the
#     platform one ONLY, the Organization rows still named, and the count in the
#     FATAL headline must exclude them (a count that included them would send the
#     operator hunting for offenders the gate is not blocking on).
if c95_run "$TMP/c95/hr-plt.json" "$TMP/c95/wl-org.json" "$TMP/c95/ns-org.json"; then
  echo "FAIL: a platform offender was swallowed by the Organization warning path (#6273)" >&2
  exit 1
fi
if ! grep -q 'FATAL: env NOT settled — 1 PLATFORM-namespace' "$TMP/c95/out.txt"; then
  echo "FAIL: the FATAL headline count includes Organization-namespace offenders the gate is NOT blocking on (#6273)" >&2
  grep 'env NOT settled' "$TMP/c95/out.txt" >&2
  exit 1
fi
if ! grep -q 'not gated (Organization namespace): StatefulSet/walkthree/bp-agenity' "$TMP/c95/out.txt"; then
  echo "FAIL: on a FAILING run the Organization skips are not reported — the operator sees only half the picture (#6273)" >&2
  exit 1
fi
# (7) FAIL-CLOSED DEFAULT — the very same customer offenders on a Sovereign with
#     NO org-labelled namespaces stay FATAL. An unlabelled namespace is platform;
#     the partition can never widen by accident.
if c95_run "$TMP/c95/hr-org.json" "$TMP/c95/wl-org.json" "$TMP/c95/ns-none.json"; then
  echo "FAIL: offenders in namespaces carrying NO openova.io/organization label passed the gate — the partition is not label-driven and defaults open (#6273)" >&2
  cat "$TMP/c95/out.txt" >&2
  exit 1
fi
# (8) A STALE #5391 OVERRIDE on a now-HEALTHY Organization release must not
#     fail the gate closed. Organization releases are not gated, so an override
#     there is never needed — but the fail-closed validator would reject it as
#     "names a HEALTHY HelmRelease" and take the whole cutover down with it, the
#     exact dead end #6262 removed for this chart's own release.
if ! c95_run "$TMP/c95/hr-org-healthy-annotated.json" "$TMP/c95/empty.json" "$TMP/c95/ns-org.json"; then
  echo "FAIL: a stale override annotation on a HEALTHY Organization-namespace release fail-closed the whole gate (#6273)" >&2
  cat "$TMP/c95/out.txt" >&2
  exit 1
fi
# CONTROL — the SAME stale annotation on a PLATFORM release is still rejected.
if c95_run "$TMP/c95/hr-plt-healthy-annotated.json" "$TMP/c95/empty.json" "$TMP/c95/ns-org.json"; then
  echo "FAIL: CONTROL — a stale override on a HEALTHY flux-system release was honored; #6273 weakened the #5391 fail-closed override validation" >&2
  exit 1
fi
grep -q 'names a HEALTHY HelmRelease' "$TMP/c95/out.txt" || { echo "FAIL: CONTROL — the platform stale-override rejection lost its class name (#5391/#6273)" >&2; exit 1; }
echo "  PASS (#6273: BOTH Phase A0 passes partition by ownership — the HelmRelease pass and the override-free wl_pending pass each WARN-and-proceed on Organization namespaces with every offender named, its TERMINAL tag intact and the re-install cost stated; platform offenders stay FATAL, named and classified, are counted alone in the headline, and the VACUITY CONTROL proves that FATAL flips to a warning when the one discriminating input flips; leak controls: identical workloads in harbor still fatal, unlabelled namespaces still fatal, stale override on a platform release still rejected)"

echo "[cutover-contract] Case 96: the ownership-pivot step mounts no Secret but the peer regions' kubeconfigs and the registry's pull login — it reads the two flux-system credential Secrets through the API server, under a Role that names exactly them (SOV-420)"
# The step's Pod runs in the release namespace. The bucket key pair
# (object-storage) and the bootstrap cloud key (cloud-credentials) exist only in
# flux-system, and a Pod cannot mount a Secret of another namespace: a secret
# volume here leaves the Pod in FailedMount and the cutover stops at this step.
# A mounted subset of keys also ties the step to one cloud's key names (the
# Hetzner hcloud-token was never mounted). So: no secret volume but the peer
# regions' kubeconfigs, which are in the release namespace (Case 97), and the pull
# secret every namespace holds, the login of the provider mirror (Case 98), the two
# namespace/name flags the program reads through the API server, and a Role in
# flux-system that grants get on exactly those two names to the step's account.
c96_spec="$(yq 'select(.kind == "ConfigMap" and .metadata.name == "cutover-step-03x-ownership-pivot") | .data.podSpec' "$TMP/render.yaml" | grep -vx -- --- || true)"
if [ -z "$c96_spec" ] || [ "$c96_spec" = "null" ]; then
  echo "FAIL: no ConfigMap cutover-step-03x-ownership-pivot with a podSpec (SOV-420)" >&2
  exit 1
fi
c96_secret_volumes() { # $1 = a podSpec; prints every volume that carries a Secret, mounted or projected
  yq '.volumes[] | select(has("secret")) | .name' <<<"$1"
  yq '.volumes[] | select(has("projected")) | .projected.sources[] | select(has("secret")) | .secret.name' <<<"$1"
}
c96_found="$(c96_secret_volumes "$c96_spec")"
if [ "$(paste -sd' ' - <<<"$c96_found")" != "tofu-oci-login secondary-kubeconfigs" ]; then
  echo "FAIL: the ownership-pivot podSpec mounts the Secrets '$(printf '%s' "$c96_found" | paste -sd' ' -)', want tofu-oci-login and secondary-kubeconfigs alone; the Pod runs outside flux-system and would sit in FailedMount (SOV-420)" >&2
  exit 1
fi
# CONTROL — the same podSpec with one secret volume added must be caught, or the
# predicate above passes because it reads nothing.
c96_ctl_spec="$(yq '.volumes += [{"name": "c96-control", "secret": {"secretName": "object-storage"}}]' <<<"$c96_spec")"
if [ "$(c96_secret_volumes "$c96_ctl_spec" | paste -sd' ' -)" != "tofu-oci-login secondary-kubeconfigs c96-control" ]; then
  echo "FAIL: CONTROL — a podSpec with a secret volume added was not caught; Case 96's predicate cannot see a mount (SOV-420)" >&2
  exit 1
fi
c96_args="$(yq '.containers[0].args[]' <<<"$c96_spec")"
for c96_want in \
  "--bucket-credentials-secret=flux-system/object-storage" \
  "--bootstrap-credentials-secret=flux-system/cloud-credentials"; do
  if ! grep -qxF -- "$c96_want" <<<"$c96_args"; then
    echo "FAIL: the ownership-pivot container does not pass '$c96_want'; the program would read a folder nothing mounts (SOV-420)" >&2
    printf '%s\n' "$c96_args" >&2
    exit 1
  fi
done
c96_sa="$(yq '.serviceAccountName' <<<"$c96_spec")"
c96_sa_ns="$(yq "select(.kind == \"ServiceAccount\" and .metadata.name == \"${c96_sa}\") | .metadata.namespace" "$TMP/render.yaml" | grep -vx -- --- || true)"
c96_rules="$(yq 'select(.kind == "Role" and .metadata.name == "sovereign-ops-credentials" and .metadata.namespace == "flux-system") | .rules[] | (.apiGroups | join(",")) + "|" + (.resources | join(",")) + "|" + (.resourceNames | join(",")) + "|" + (.verbs | join(","))' "$TMP/render.yaml" | grep -vx -- --- || true)"
# The writes: update on the bootstrap key's Secret cloud-credentials and on the
# seed bootstrap-seed, from which Flux renders object-storage, by name, with
# which the hand-over and each rotation move the bring-up drivers and the object
# storage to the own key before the old key is revoked. One verb on two names.
c96_want="$(printf '%s\n' '|secrets|object-storage|get' '|secrets|cloud-credentials,bootstrap-seed|get,update')"
if [ "$c96_rules" != "$c96_want" ]; then
  echo "FAIL: Role flux-system/sovereign-ops-credentials grants '$c96_rules', want exactly get on the Secret object-storage and get and update on the Secrets cloud-credentials and bootstrap-seed (SOV-420, the bring-up drivers' key at the hand-over)" >&2
  exit 1
fi
c96_writes="$(yq 'select((.kind == "Role" or .kind == "ClusterRole") and (.metadata.name | test("^sovereign-ops"))) | .rules[] | select(.verbs[] | test("^(create|update|patch|delete|deletecollection)$")) | (.resources | join(",")) + "|" + ((.resourceNames // []) | join(",")) + "|" + (.verbs | join(","))' "$TMP/render.yaml" | grep -vx -- --- | sort -u || true)"
c96_writes_want="$(printf '%s\n' 'clusterrolebindings|parent-bootstrap|get,delete' 'configmaps|self-sovereign-cutover-status|get,patch' 'daemonsets|kured|get,patch' 'deployments|openova-mcp-bp-openova-mcp|get,patch' 'nodes||get,patch' 'pods/eviction||create' 'secrets|cloud-credentials,bootstrap-seed|get,update' 'secrets|parent-bootstrap-token|get,delete' 'serviceaccounts|parent-bootstrap|get,delete' | sort -u)"
if [ "$c96_writes" != "$c96_writes_want" ]; then
  echo "FAIL: the sovereign-ops Roles write '$c96_writes', want only the status ConfigMap, the parent's bootstrap access, the restart of the tool server, update on cloud-credentials and bootstrap-seed, and what roll-storage-nodes writes: nodes, evictions and the DaemonSet kured" >&2
  exit 1
fi
# roll-storage-nodes (ADR-0060): exactly these rights, bound to the same account.
c96_roll="$(yq 'select((.kind == "Role" or .kind == "ClusterRole") and .metadata.name == "sovereign-ops-storage-roll") | (.kind + "|" + (.metadata.namespace // "")) as $o | .rules[] | $o + "|" + (.apiGroups | join(",")) + "|" + (.resources | join(",")) + "|" + ((.resourceNames // []) | join(",")) + "|" + (.verbs | join(","))' "$TMP/render.yaml" | grep -vx -- --- | sort || true)"
c96_roll_want="$(printf '%s\n' 'ClusterRole|||nodes||get,patch' 'ClusterRole|||persistentvolumeclaims||list' 'ClusterRole|||pods/eviction||create' 'ClusterRole||storage.k8s.io|volumeattachments||list' 'Role|kube-system|apps|daemonsets|kured|get,patch' | sort)"
if [ "$c96_roll" != "$c96_roll_want" ]; then
  echo "FAIL: roll-storage-nodes has the rights '$c96_roll', want exactly '$c96_roll_want'" >&2
  exit 1
fi
c96_roll_bound="$(yq 'select((.kind == "RoleBinding" or .kind == "ClusterRoleBinding") and .metadata.name == "sovereign-ops-storage-roll") | .kind + "|" + (.metadata.namespace // "") + "|" + .roleRef.kind + "|" + .roleRef.name + "|" + (.subjects | map(.kind + "/" + .namespace + "/" + .name) | join(","))' "$TMP/render.yaml" | grep -vx -- --- | sort || true)"
c96_roll_bound_want="$(printf '%s\n' "ClusterRoleBinding||ClusterRole|sovereign-ops-storage-roll|ServiceAccount/${c96_sa_ns}/${c96_sa}" "RoleBinding|kube-system|Role|sovereign-ops-storage-roll|ServiceAccount/${c96_sa_ns}/${c96_sa}" | sort)"
if [ "$c96_roll_bound" != "$c96_roll_bound_want" ]; then
  echo "FAIL: the rights of roll-storage-nodes are bound as '$c96_roll_bound', want '$c96_roll_bound_want'" >&2
  exit 1
fi
c96_reads="$(yq 'select(.kind == "ClusterRole" and .metadata.name == "sovereign-ops-parent-release") | .rules[] | (.apiGroups | join(",")) + "|" + (.resources | join(",")) + "|" + (.verbs | join(","))' "$TMP/render.yaml" | grep -vx -- --- || true)"
# The wait of parent-release for the bring-up drivers ends inside the step's
# Job: the Job's deadline (which catalyst-api's watch also reads) is the wait's
# bound plus the step's other work, so the step names the drivers still on the
# old key itself instead of being killed by DeadlineExceeded.
c96_pr_spec="$(yq 'select(.kind == "ConfigMap" and .metadata.name == "cutover-step-07-parent-release") | .data.podSpec' "$TMP/render.yaml" | grep -vx -- --- || true)"
c96_job_deadline="$(yq '.activeDeadlineSeconds' <<<"$c96_pr_spec")"
c96_wait="$(yq '.containers[0].args[]' <<<"$c96_pr_spec" | sed -n 's/^--propagate-deadline=\([0-9]*\)s$/\1/p')"
c96_work="$(yq '.stepTimeouts.parentReleaseSeconds' "$CHART_DIR/values.yaml" 2>/dev/null || true)"
if ! [[ "$c96_job_deadline" =~ ^[0-9]+$ && "$c96_wait" =~ ^[0-9]+$ ]] || [ "$c96_job_deadline" -le "$c96_wait" ] || \
   { [[ "$c96_work" =~ ^[0-9]+$ ]] && [ "$c96_job_deadline" -ne $((c96_wait + c96_work)) ]; }; then
  echo "FAIL: parent-release's Job deadline '$c96_job_deadline' must exceed its --propagate-deadline '$c96_wait' by the step's other work '$c96_work' (the wait must end inside the Job)" >&2
  exit 1
fi
for c96_read in "|secrets,pods|list" "|nodes|list" "apps|deployments,daemonsets|list"; do
  if ! grep -qxF -- "$c96_read" <<<"$c96_reads"; then
    echo "FAIL: ClusterRole sovereign-ops-parent-release lacks '$c96_read', which the wait for the bring-up drivers or the warning of the etcd snapshots reads" >&2
    exit 1
  fi
done
c96_binding="$(yq 'select(.kind == "RoleBinding" and .metadata.name == "sovereign-ops-credentials" and .metadata.namespace == "flux-system") | .roleRef.name + "|" + .subjects[0].kind + "|" + .subjects[0].name + "|" + .subjects[0].namespace' "$TMP/render.yaml" | grep -vx -- --- || true)"
if [ -z "$c96_sa_ns" ] || [ "$c96_binding" != "sovereign-ops-credentials|ServiceAccount|${c96_sa}|${c96_sa_ns}" ]; then
  echo "FAIL: RoleBinding flux-system/sovereign-ops-credentials is '$c96_binding', want the Role bound to ServiceAccount ${c96_sa_ns:-<none>}/${c96_sa} that runs the step (SOV-420)" >&2
  exit 1
fi
echo "  PASS (SOV-420: the ownership-pivot podSpec mounts no Secret but the peer regions' kubeconfigs and the pull login, CONTROL proves an added secret volume is caught; it passes both flux-system Secrets by namespace/name; Role flux-system/sovereign-ops-credentials grants get on object-storage and get and update on cloud-credentials and bootstrap-seed, the Secret writes of sovereign-ops, bound to ${c96_sa_ns}/${c96_sa}; the bring-up wait reads by list only; roll-storage-nodes may get and patch nodes, create evictions, list volumeattachments and get and patch the DaemonSet kured, and no more)"

echo "[cutover-contract] Case 97: every step that runs a sovereign-ops command which reaches the peer regions' APIs carries their kubeconfigs"
# A command reaches the peers' APIs when it reads the folder of the flag
# --kubeconfig-dir (core/cmd/sovereign-ops: ownership-pivot, upstream-flip and
# parent-release; rotate-credential is not a step of this chart). Without the
# mount it stops at the first peer region, "the kubeconfig of region <id> cannot
# be read", and a Sovereign of several regions never passes the step. The Secret
# is optional: a Sovereign of one region has none.
c97_gap() { # $1 = a podSpec, $2 = its command; prints what the step lacks
  local dir=/secondary-kubeconfigs vol
  yq ".containers[] | select(.args[0] == \"$2\") | .args[]" <<<"$1" | grep_q -xF -- "--kubeconfig-dir=$dir" || echo "the argument --kubeconfig-dir=$dir"
  vol="$(yq ".containers[] | select(.args[0] == \"$2\") | .volumeMounts[] | select(.mountPath == \"$dir\" and .readOnly == true) | .name" <<<"$1")"
  [ -n "$vol" ] || { echo "a read-only mount at $dir"; return 0; }
  [ "$(yq ".volumes[] | select(.name == \"$vol\") | .secret.secretName + \"|\" + (.secret.optional | tostring)" <<<"$1")" = "cutover-secondary-kubeconfigs|true" ] \
    || echo "the optional Secret cutover-secondary-kubeconfigs behind $dir"
}
c97_seen=""
for c97_step in $(yq 'select(.kind == "ConfigMap" and .data.podSpec != null) | .metadata.name' "$TMP/render.yaml" | grep -vx -- ---); do
  c97_spec="$(yq "select(.kind == \"ConfigMap\" and .metadata.name == \"$c97_step\") | .data.podSpec" "$TMP/render.yaml" | grep -vx -- ---)"
  for c97_cmd in $(yq '.containers[] | select(.image | test("/sovereign-ops[:@]")) | .args[0] // ""' <<<"$c97_spec" | grep -xE 'ownership-pivot|upstream-flip|parent-release' || true); do
    c97_seen="$c97_seen $c97_cmd"
    c97_lacks="$(c97_gap "$c97_spec" "$c97_cmd")"
    if [ -n "$c97_lacks" ]; then
      echo "FAIL: $c97_step runs sovereign-ops $c97_cmd, which reaches the peer regions' APIs, and lacks $(printf '%s' "$c97_lacks" | paste -sd, -)" >&2
      exit 1
    fi
    # CONTROL — the same podSpec without the volume's mount is caught.
    c97_ctl="$(yq 'del(.containers[].volumeMounts[] | select(.mountPath == "/secondary-kubeconfigs"))' <<<"$c97_spec")"
    [ -n "$(c97_gap "$c97_ctl" "$c97_cmd")" ] || { echo "FAIL: CONTROL — $c97_step without the mount was not caught" >&2; exit 1; }
  done
done
if [ "$(printf '%s\n' $c97_seen | sort | paste -sd' ' -)" != "ownership-pivot parent-release upstream-flip" ]; then
  echo "FAIL: the steps that reach the peer regions' APIs are '$c97_seen', want ownership-pivot, parent-release and upstream-flip, once each" >&2
  exit 1
fi
echo "  PASS (ownership-pivot, upstream-flip and parent-release each pass --kubeconfig-dir and mount the optional Secret cutover-secondary-kubeconfigs read-only; CONTROL proves a missing mount is caught)"

echo "[cutover-contract] Case 98: ownership-pivot, the rotation of the cloud key and parent-release's read of the states have room for the providers and take them from the Sovereign's mirror alone"
# The plan installs the pack's providers: 814 MiB unpacked for the largest pack
# (DESIGN.md, step 4). In the work volume, in memory, they do not fit, and
# without a CLI configuration OpenTofu asks the public provider registry. So
# both flags are passed, the tree is a volume on the disk with room for twice
# the measure, the work folder stays in memory, the memory limit holds that
# volume and the providers, and the configuration is the kit's own.
c98_mib() { case "$1" in *Gi) echo $((${1%Gi} * 1024)) ;; *Mi) echo "${1%Mi}" ;; *) echo 0 ;; esac; }
c98_gap() { # $1 = a file with a podSpec; prints what it lacks
  local dir vol tree_mib work_mib limit_mib
  yq '.containers[0].args[]' "$1" | grep_q -xF -- "--tree-dir=/tree" || echo "the argument --tree-dir=/tree"
  yq '.containers[0].args[]' "$1" | grep_q -xF -- "--tofu-cli-config=/etc/opentofu/cli/.tofurc" || echo "the argument --tofu-cli-config"
  for dir in /tree:tree: /work:work: /etc/opentofu/cli:tofu-cli:true /etc/opentofu/oci:tofu-oci-login:true; do
    vol="$(yq ".containers[0].volumeMounts[] | select(.mountPath == \"${dir%%:*}\") | .mountPath + \":\" + .name + \":\" + ((.readOnly // \"\") | tostring)" "$1")"
    [ "$vol" = "$dir" ] || echo "the mount $dir (it has '$vol')"
  done
  [ "$(yq '.volumes[] | select(.name == "tree") | .emptyDir | (has("sizeLimit") | tostring) + "|" + (.medium // "disk")' "$1")" = "true|disk" ] || echo "a tree volume on the disk with a sizeLimit"
  [ "$(yq '.volumes[] | select(.name == "work") | .emptyDir.medium' "$1")" = "Memory" ] || echo "a work volume in memory"
  [ "$(yq '.volumes[] | select(.name == "tofu-oci-login") | .secret | .secretName + "|" + (.optional | tostring) + "|" + .items[0].key + "|" + .items[0].path' "$1")" = "ghcr-pull|true|.dockerconfigjson|config.json" ] || echo "the pull login as config.json"
  tree_mib="$(c98_mib "$(yq '.volumes[] | select(.name == "tree") | .emptyDir.sizeLimit' "$1")")"
  work_mib="$(c98_mib "$(yq '.volumes[] | select(.name == "work") | .emptyDir.sizeLimit' "$1")")"
  limit_mib="$(c98_mib "$(yq '.containers[0].resources.limits.memory' "$1")")"
  [ "$tree_mib" -ge $((2 * 818)) ] || echo "room for the tree and the providers (818 MiB, twice): it has $tree_mib MiB"
  [ "$limit_mib" -ge $((work_mib + 270 + 4 * 307)) ] || echo "memory for the work volume and a plan (512 + 270 + 4 x 307 MiB): it has $limit_mib MiB"
}
c98_rot="$CHART_DIR/../../../clusters/_template/infrastructure/base/credential-rotation.yaml"
printf '%s\n' "$c96_spec" >"$TMP/c98-step.yaml"
yq 'select(.kind == "CronJob") | .spec.jobTemplate.spec.template.spec' "$c98_rot" | grep -vx -- --- >"$TMP/c98-cronjob.yaml"
yq 'select(.kind == "Job") | .spec.template.spec' "$c98_rot" | grep -vx -- --- >"$TMP/c98-job.yaml"
# The watch of the clouds plans every cloud, each with the providers of its pack.
c98_watch="$CHART_DIR/../../../clusters/_template/infrastructure/base/cloud-watch.yaml"
yq 'select(.kind == "CronJob") | .spec.jobTemplate.spec.template.spec' "$c98_watch" | grep -vx -- --- >"$TMP/c98-watch.yaml"
# parent-release reads every state in the Sovereign's bucket right before it asks
# the parent to erase its copy: OpenTofu installs the providers a state names.
printf '%s\n' "$c96_pr_spec" >"$TMP/c98-release.yaml"
c98_bucket="--bucket-credentials-secret=flux-system/$(yq '.ownershipPivot.objectStorageSecretName' "$CHART_DIR/values.yaml")"
for c98_what in step release; do
  yq '.containers[0].args[]' "$TMP/c98-$c98_what.yaml" | grep_q -xF -- "$c98_bucket" || { echo "FAIL: the $c98_what lacks the argument $c98_bucket: it cannot read the Sovereign's bucket" >&2; exit 1; }
done
for c98_what in step cronjob job watch release; do
  c98_lacks="$(c98_gap "$TMP/c98-$c98_what.yaml")"
  if [ -n "$c98_lacks" ]; then
    echo "FAIL: the OpenTofu run of the $c98_what lacks $(paste -sd';' - <<<"$c98_lacks")" >&2
    exit 1
  fi
done
# CONTROL — the volume back in memory, a small limit and a missing flag are each caught.
for c98_ctl in '(.volumes[] | select(.name == "tree") | .emptyDir.medium) = "Memory"' '.containers[0].resources.limits.memory = "1Gi"' \
  '(.volumes[] | select(.name == "tree") | .emptyDir.sizeLimit) = "512Mi"' 'del(.containers[0].args[] | select(test("tofu-cli-config")))'; do
  yq "$c98_ctl" "$TMP/c98-step.yaml" >"$TMP/c98-ctl.yaml"
  [ -n "$(c98_gap "$TMP/c98-ctl.yaml")" ] || { echo "FAIL: CONTROL — the change $c98_ctl was not caught" >&2; exit 1; }
  yq "$c98_ctl" "$TMP/c98-release.yaml" >"$TMP/c98-ctl.yaml"
  [ -n "$(c98_gap "$TMP/c98-ctl.yaml")" ] || { echo "FAIL: CONTROL — the change $c98_ctl of parent-release was not caught" >&2; exit 1; }
done
# The configurations are the kit's opentofu-cli-config: the rotation's word for
# word, the step's with the host of the Sovereign's registry and the contract's
# path in the place of the kit variables, as Flux substitutes it after upstream-flip.
yq '.data[".tofurc"]' "$CHART_DIR/../../../clusters/_template/infrastructure/providers/base/opentofu-cli-config.yaml" >"$TMP/c98-kit"
yq 'select(.kind == "ConfigMap" and .metadata.name == "credential-rotation-tofu-cli") | .data[".tofurc"]' "$c98_rot" | grep -vx -- --- >"$TMP/c98-rot" || true
yq 'select(.kind == "ConfigMap" and .metadata.name == "cloud-watch-tofu-cli") | .data[".tofurc"]' "$c98_watch" | grep -vx -- --- >"$TMP/c98-watch-cli" || true
helm template ssc "$CHART_DIR" --set sovereign.fqdn=t42.omani.works --set sovereign.harborPublicURL=https://registry.t42.omani.works >"$TMP/c98-render.yaml"
c98_host=registry.t42.omani.works
yq 'select(.kind == "ConfigMap" and .metadata.name == "cutover-step-03x-ownership-pivot") | .data[".tofurc"]' "$TMP/c98-render.yaml" | grep -vx -- --- >"$TMP/c98-tofurc" || true
sed -e "s/\${REGISTRY_HOST:=ghcr\.io}/$c98_host/g" -e 's/\${REGISTRY_PATH_TOFU_PROVIDERS:=\([^}]*\)}/\1/g' -e 's/\$\$/$/g' "$TMP/c98-kit" >"$TMP/c98-want"
grep -qF "\"$c98_host/openova-io/tofu-providers-2/\${namespace}/\${type}\"" "$TMP/c98-want" || { echo "FAIL: the kit's configuration does not follow REGISTRY_HOST" >&2; exit 1; }
if ! diff -B "$TMP/c98-want" "$TMP/c98-tofurc" >&2 || ! diff -B "$TMP/c98-kit" "$TMP/c98-rot" >&2 || ! diff -B "$TMP/c98-kit" "$TMP/c98-watch-cli" >&2; then
  echo "FAIL: the CLI configuration of the step (first), of the rotation (second) or of the watch (third) is not the kit's opentofu-cli-config" >&2
  exit 1
fi
echo "  PASS (the step, parent-release, the watch, the CronJob and the Job of the rotation keep the tree on a disk with room for the providers and the secrets in memory; their OpenTofu CLI configuration is the kit's, with the Sovereign's registry alone; CONTROLs prove each part)"

echo "[cutover-contract] Case 99: parent-release reaches the console API that renews the key of the sessions, and restarts the reader of the published keys alone"
c99_gap() { # $1 = a render; prints what the step lacks
  local api sa mcp
  mcp="$(yq 'select(.kind == "Deployment") | .metadata.name' "$TMP/c99-tools.yaml" | grep -vx -- --- || true)"
  api="$(yq '.egressTest.independenceProof.apiURL' "$CHART_DIR/values.yaml")"
  sa="$(yq 'select(.kind == "ConfigMap" and .metadata.name == "cutover-step-07-parent-release") | .data.podSpec' "$1" | grep -vx -- --- | yq '.serviceAccountName')"
  yq 'select(.kind == "ConfigMap" and .metadata.name == "cutover-step-07-parent-release") | .data.podSpec' "$1" | grep -vx -- --- | yq '.containers[0].args[]' |
    grep_q -xF -- "--catalyst-api-url=$api" || echo "the argument --catalyst-api-url=$api"
  yq 'select(.kind == "Role" and .metadata.name == "sovereign-ops-session-key" and .metadata.namespace == "'"$(c99_of targetNamespace)"'") | .rules[] | (.apiGroups | join(",")) + "|" + (.resources | join(",")) + "|" + (.resourceNames | join(",")) + "|" + (.verbs | join(","))' "$1" |
    grep_q -xF -- "apps|deployments|$mcp|get,patch" || echo "get and patch on the tool server's Deployment $mcp"
  yq 'select(.kind == "RoleBinding" and .metadata.name == "sovereign-ops-session-key" and .metadata.namespace == "catalyst-system") | .roleRef.name + "|" + .subjects[0].kind + "|" + .subjects[0].name' "$1" |
    grep_q -xF -- "sovereign-ops-session-key|ServiceAccount|$sa" || echo "the binding of that Role to $sa"
}
# The tool server as the kit installs it: the name the Role holds is the name
# this render gives, never a name written down here.
c99_slot="$CHART_DIR/../../../clusters/_template/bootstrap-kit/13d-bp-openova-mcp.yaml"
c99_of() { yq "select(.kind == \"HelmRelease\") | .spec.$1" "$c99_slot" | grep -vx -- ---; }
helm template "$(c99_of releaseName)" "$CHART_DIR/../../../products/openova-mcp/chart" --namespace "$(c99_of targetNamespace)" --set sovereignFqdn=t42.omani.works >"$TMP/c99-tools.yaml"
c99_lacks="$(c99_gap "$TMP/render.yaml")"
if [ -n "$c99_lacks" ]; then
  echo "FAIL: parent-release lacks $(paste -sd';' - <<<"$c99_lacks")" >&2
  exit 1
fi
# CONTROL — a render without the Role, without its binding, with another workload or with another argument is each caught.
for c99_ctl in 'select((.kind == "Role" and .metadata.name == "sovereign-ops-session-key") | not)' 'select((.kind == "RoleBinding" and .metadata.name == "sovereign-ops-session-key") | not)' \
  '(select(.kind == "Role" and .metadata.name == "sovereign-ops-session-key") | .rules[0].resourceNames[0]) = "openova-mcp"' \
  '(select(.kind == "ConfigMap" and .metadata.name == "cutover-step-07-parent-release") | .data.podSpec) |= sub("--catalyst-api-url=", "--other-url=")'; do
  yq "$c99_ctl" "$TMP/render.yaml" >"$TMP/c99-ctl.yaml"
  [ -n "$(c99_gap "$TMP/c99-ctl.yaml")" ] || { echo "FAIL: CONTROL — the change $c99_ctl was not caught" >&2; exit 1; }
done
echo "  PASS (parent-release is told the address of the console API and may get and patch the Deployment the tool server's chart renders, no other; CONTROLs prove each part)"

echo "[cutover-contract] Case 100: parent-release may read back the one Secret of the further regions' kubeconfigs, and is told its name"
c100_gap() { # $1 = a render; prints what the step lacks
  local step sa name
  step="$(yq 'select(.kind == "ConfigMap" and .metadata.name == "cutover-step-07-parent-release") | .data.podSpec' "$1" | grep -vx -- ---)"
  sa="$(yq '.serviceAccountName' <<<"$step")"
  name="$(yq '.volumes[] | select(.name == "secondary-kubeconfigs") | .secret.secretName' <<<"$step")"
  yq '.containers[0].args[]' <<<"$step" | grep_q -xF -- "--peer-kubeconfigs-secret=$name" || echo "the argument --peer-kubeconfigs-secret=$name"
  yq 'select(.kind == "Role" and .metadata.name == "sovereign-ops-region-logins") | .rules[] | (.apiGroups | join(",")) + "|" + (.resources | join(",")) + "|" + (.resourceNames | join(",")) + "|" + (.verbs | join(","))' "$1" |
    grep_q -xF -- "|secrets|$name|get" || echo "get on the Secret $name"
  yq 'select(.kind == "RoleBinding" and .metadata.name == "sovereign-ops-region-logins") | .roleRef.name + "|" + .subjects[0].kind + "|" + .subjects[0].name' "$1" |
    grep_q -xF -- "sovereign-ops-region-logins|ServiceAccount|$sa" || echo "the binding of that Role to $sa"
}
c100_lacks="$(c100_gap "$TMP/render.yaml")"
if [ -n "$c100_lacks" ]; then
  echo "FAIL: parent-release lacks $(paste -sd';' - <<<"$c100_lacks")" >&2
  exit 1
fi
# CONTROL — a render without the Role, without its binding, with a wider verb or without the argument is each caught.
for c100_ctl in 'select((.kind == "Role" and .metadata.name == "sovereign-ops-region-logins") | not)' 'select((.kind == "RoleBinding" and .metadata.name == "sovereign-ops-region-logins") | not)' \
  '(select(.kind == "Role" and .metadata.name == "sovereign-ops-region-logins") | .rules[0].verbs) = ["get","list"]' \
  '(select(.kind == "ConfigMap" and .metadata.name == "cutover-step-07-parent-release") | .data.podSpec) |= sub("--peer-kubeconfigs-secret=", "--other-secret=")'; do
  yq "$c100_ctl" "$TMP/render.yaml" >"$TMP/c100-ctl.yaml"
  [ -n "$(c100_gap "$TMP/c100-ctl.yaml")" ] || { echo "FAIL: CONTROL — the change $c100_ctl was not caught" >&2; exit 1; }
done
echo "  PASS (parent-release is told the Secret it mounts and may get it and no other through this Role; CONTROLs prove each part)"

echo "[cutover-contract] All gates green."
