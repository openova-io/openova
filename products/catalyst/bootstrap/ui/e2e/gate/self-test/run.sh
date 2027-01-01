#!/usr/bin/env bash
# e2e/gate/self-test/run.sh — the self-test of the browser harness (FND-161). It runs the harness for real:
# Chromium, the stand-in manifest of this folder and a local server for every host of the stand-in domain.
#
#   bash e2e/gate/self-test/run.sh      (from products/catalyst/bootstrap/ui, after npm ci and the Chromium install)
#
# It proves: the selector lists exactly the checks that are folders of the harness, expected-fail or required, in
# this place; a run writes one result file per check, PASS for the check whose tests all pass and FAIL (with the
# error of the failed test, a skipped test as SKIP) for the other; the run's user, a named identity and a further
# context are signed in; a second host opens without the console session; keys reach a canvas; regionKubectl runs
# kubectl with each region's kubeconfig; in a folder of several checks each test runs once and counts for the checks
# its title names, so that a failing test of one check leaves the check beside it PASS (FND-658); a named check that
# the harness cannot run stops the run; a test that names no check of its folder fails the run, and a check without a
# test reads as not run; a run killed in the middle keeps the results of what ran; a test's own Organization is removed
# also after the test hit its time limit, one that stays is named, and the sweep at the start takes only what an
# earlier run left; the judges of the regression rows (judge.ts of three folders) accept what an installation of today
# has and refuse a broken one (FND-659); no folder of the real manifest has a test without a check, and the late tests
# stand last.
set -euo pipefail
export KUBECONFIG=/dev/null
here="$(cd "$(dirname "$0")" && pwd)"
cd "$here/../../.."
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
fail() { echo "SELF-TEST FAILED: $1"; exit 1; }

listed="$(node --experimental-strip-types e2e/gate/checks.ts e2e/gate/self-test/manifest.json cloud 2>/dev/null | tr '\n' ' ')"
[ "$listed" = "SELF-G01 SELF-G02 SELF-G08 SELF-G09 " ] || fail "checks.ts lists '$listed', not 'SELF-G01 SELF-G02 SELF-G08 SELF-G09 '"
echo "  PASS  the selector lists the four checks the harness runs, and none of those it does not"

for who in run second viewer; do printf 'session-of-%s\n' "$who" > "$work/$who"; done
export GATE_SELF_TEST=1 GATE_FQDN=self-test.invalid GATE_SCHEME=http GATE_PORT="${GATE_PORT:-47961}" GATE_RUN_IN=cloud
export GATE_SESSION_RUN="$work/run" GATE_SESSION_SECOND="$work/second" GATE_SESSION_VIEWER="$work/viewer"
export GATE_KUBECONFIG_A="$here/kubeconfig-a.yaml" GATE_KUBECONFIG_B="$here/kubeconfig-b.yaml"
export GATE_RESULTS="$work/results" GATE_OUTPUT="$work/test-results"

set +e
bash e2e/gate/run.sh > "$work/log" 2>&1
rc=$?
set -e
sed 's/^/    | /' "$work/log"
[ "$rc" = 1 ] || fail "the run exited $rc, not 1 (SELF-G02 and SELF-G09 fail on purpose)"
[ "$(cd "$work/results" && ls | tr '\n' ' ')" = "SELF-G01.json SELF-G02.json SELF-G08.json SELF-G09.json " ] || fail "the results are not exactly those of SELF-G01, SELF-G02, SELF-G08 and SELF-G09"
node -e '
  const fs = require("fs"), dir = process.argv[1];
  const r1 = JSON.parse(fs.readFileSync(dir + "/SELF-G01.json", "utf8"));
  const r2 = JSON.parse(fs.readFileSync(dir + "/SELF-G02.json", "utf8"));
  const bad = (m) => { console.error("SELF-TEST FAILED: " + m); process.exit(1); };
  const keys = (o) => Object.keys(o).sort().join(",");
  if (keys(r1) !== "id,status,steps" || r1.id !== "SELF-G01" || r1.status !== "PASS") bad("SELF-G01 is not {id, status PASS, steps}: " + JSON.stringify(r1));
  if (r1.steps.map((s) => s.id).join(" ") !== "S1 S2 S3 S4 S5 S6") bad("SELF-G01 steps are " + r1.steps.map((s) => s.id).join(" "));
  const time = /^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?Z$/;
  for (const s of r1.steps) {
    if (s.journey !== "SELF-G01" || s.status !== "PASS" || !time.test(s.started_at) || !time.test(s.finished_at) || !Number.isInteger(s.duration_ms)) bad("SELF-G01 step " + JSON.stringify(s));
    if (s.evidence.file !== "products/catalyst/bootstrap/ui/e2e/gate/self-test/pass/harness.spec.ts") bad("SELF-G01 evidence " + JSON.stringify(s.evidence));
  }
  if (r2.id !== "SELF-G02" || r2.status !== "FAIL") bad("SELF-G02 is not FAIL: " + JSON.stringify(r2));
  const s7 = r2.steps.find((s) => s.id === "S7"), s8 = r2.steps.find((s) => s.id === "S8");
  if (!s7 || s7.status !== "FAIL" || !/on purpose/.test(s7.error || "")) bad("S7 is not a FAIL with its error: " + JSON.stringify(s7));
  if (!s8 || s8.status !== "SKIP") bad("S8 is not SKIP: " + JSON.stringify(s8));
' "$work/results"
echo "  PASS  one result file per check: SELF-G01 PASS with its six steps, SELF-G02 FAIL with the error of S7 and S8 as SKIP"

started="$(sed -n 's/^.*shared test started: \([^ ]*\).*$/\1/p' "$work/log" | sort | tr '\n' ' ')"
[ "$started" = "S9 SELF-G08 SELF-G09 " ] || fail "the tests of the shared folder started: '$started', not each once and SELF-G10 never"
node -e '
  const fs = require("fs"), dir = process.argv[1];
  const said = (id) => { const r = JSON.parse(fs.readFileSync(dir + "/" + id + ".json", "utf8")); return r.status + ": " + r.steps.map((s) => s.journey + "/" + s.id + " " + s.status).sort().join(", "); };
  const want = {
    "SELF-G08": "PASS: SELF-G08/S9 PASS, SELF-G08/SELF-G08 PASS",
    "SELF-G09": "FAIL: SELF-G09/S9 PASS, SELF-G09/SELF-G09 FAIL",
  };
  for (const id of Object.keys(want)) if (said(id) !== want[id]) { console.error("SELF-TEST FAILED: " + id + " is " + said(id) + ", not " + want[id]); process.exit(1); }
' "$work/results"
echo "  PASS  in a folder of several checks each test runs once: the failing test of SELF-G09 leaves SELF-G08 PASS, a test of both counts for both"

rm -rf "$work/results"
set +e
bash e2e/gate/run.sh SELF-G01 > "$work/log" 2>&1
rc=$?
set -e
[ "$rc" = 0 ] || { sed 's/^/    | /' "$work/log"; fail "the run of SELF-G01 alone exited $rc, not 0"; }
[ "$(cd "$work/results" && ls | tr '\n' ' ')" = "SELF-G01.json " ] || fail "the run of SELF-G01 alone wrote another result than SELF-G01.json"
echo "  PASS  a check named on the command line runs alone"

rm -rf "$work/results"
bash e2e/gate/run.sh SELF-G08 > "$work/log" 2>&1 || { sed 's/^/    | /' "$work/log"; fail "the run of SELF-G08 alone failed (the failing test beside it is SELF-G09's)"; }
[ "$(cd "$work/results" && ls | tr '\n' ' ')" = "SELF-G08.json " ] || fail "the run of SELF-G08 alone wrote another result than SELF-G08.json"
echo "  PASS  a check of a shared folder named on the command line runs its own tests only"

set +e
bash e2e/gate/run.sh SELF-G03 > "$work/log" 2>&1
rc=$?
set -e
[ "$rc" != 0 ] || fail "a run that names the not-built check SELF-G03 passed"
grep -q 'SELF-G03 is not a check the harness runs' "$work/log" || fail "the run that names SELF-G03 does not say why it stopped"
echo "  PASS  a named check that the harness cannot run stops the run"

# What the result file of a check says: its status, and the error of its last step.
said() { jq -er '.status + (if .status == "PASS" then "" else ": " + (.steps[-1].error // "") end)' "$work/results/$1.json"; }
expect_said() { # $1 check, $2 the words
  [ "$(said "$1")" = "$2" ] || { sed 's/^/    | /' "$work/log"; fail "$1 says '$(said "$1")', not '$2'"; }
}
run_local() { # $@ checks; sets rc
  rm -rf "$work/results"
  set +e
  GATE_RUN_IN=local bash e2e/gate/run.sh "$@" > "$work/log" 2>&1
  rc=$?
  set -e
}
not_run="the tests of the check did not all run"

run_local SELF-G11 SELF-G12
[ "$rc" = 1 ] || fail "a run with a test that names no check exited $rc, not 1"
nameless='the title of the test "S10 a test that names no check of its folder" begins with none of the checks of products/catalyst/bootstrap/ui/e2e/gate/self-test/unnamed: SELF-G11, SELF-G12'
grep -qF "HARNESS SELF-CHECK FAILED: $nameless" "$work/log" || fail "the run does not name the test without a check"
expect_said SELF-G11 "FAIL: $nameless"
expect_said SELF-G12 "FAIL: $not_run: it has none"
echo "  PASS  a test that names no check fails the run and the check beside it; a check without a test is not run, never PASS"

run_local SELF-G13 SELF-G14 SELF-G15 SELF-G16
[ "$rc" = 137 ] || { sed 's/^/    | /' "$work/log"; fail "the harness that was to be killed exited $rc, not 137"; }
expect_said SELF-G13 PASS
expect_said SELF-G14 "FAIL: only 1 of 2 tests of the check ran"
expect_said SELF-G15 "FAIL: $not_run: 1 of 2"
expect_said SELF-G16 "FAIL: $not_run: 0 of 1"
echo "  PASS  a run killed in the middle keeps the PASS and the FAIL it measured, and the other checks read as not run"

node --experimental-strip-types e2e/gate/self-test/names.ts 2> "$work/log" || { cat "$work/log"; fail "the sweep takes an Organization by a wrong name or age"; }
echo "  PASS  the sweep takes the names the checks make, older than a run can last, and no other name"

node --experimental-strip-types e2e/gate/self-test/judges.ts 2> "$work/log" || { cat "$work/log"; fail "a judge of the regression rows answers wrongly"; }
echo "  PASS  the judges of the regression rows accept what an installation of today has and refuse a broken one"

PATH="$here/organization:$PATH" NODE_OPTIONS="--import=file://$here/resolve.mjs" GATE_REMOVAL_SECONDS=3 run_local SELF-G17 SELF-G18 SELF-G19
sed 's/^/    | /' "$work/log"
[ "$rc" = 1 ] || fail "the run of SELF-G17 to SELF-G19 exited $rc, not 1"
[ "$(sed -n 's/^.*test started: \([^ ]*\).*$/\1/p' "$work/log" | tr '\n' ' ')" = "SELF-G19 SELF-G17 SELF-G18 " ] || fail "the late tests did not run last"
expect_said SELF-G19 PASS
created="$(sed -n 's/^.*stand-in: created //p' "$work/log" | tr '\n' ' ')"
read -r timed stays <<< "$created"
[[ "$timed" == acc-g08-* && "$stays" == acc-g09-b-* ]] || fail "the tests created '$created'"
said SELF-G17 | grep -q 'Test timeout of 3000ms exceeded' || fail "SELF-G17 did not hit its time limit: $(said SELF-G17)"
said SELF-G18 | grep -q 'what the check could not delete' || fail "SELF-G18 passed although its Organization is left: $(said SELF-G18)"
grep -q "LEFT BEHIND: the Organization $stays: " "$work/log" || fail "no line names the Organization that is left"
! grep -q "LEFT BEHIND: the Organization $timed: " "$work/log" || fail "the Organization of the test that hit its limit was not waited for"
swept="$(sed -n 's/^sweep: Organizations an earlier gate run left: //p' "$work/log")"
[[ "$swept" =~ ^(acc-g08-[0-9a-z]{8}),\ (acc-g09-a-[0-9a-z]{8})$ ]] || fail "the sweep took '$swept'"
gone="${BASH_REMATCH[1]}" sticks="${BASH_REMATCH[2]}"
grep -q "^sweep: LEFT BEHIND: the Organization $sticks: " "$work/log" || fail "the sweep does not name what it could not remove"
[ "$(sed -n 's/^.*stand-in: removal of //p' "$work/log" | sort -u | tr '\n' ' ')" = "$(printf '%s\n' "$gone" "$sticks" "$timed" "$stays" | sort -u | tr '\n' ' ')" ] \
  || fail "the harness asked for the removal of another Organization than its own"
[ "$(sed -n 's/^.*stand-in: at the end there are //p' "$work/log" | tr ' ' '\n' | grep -cvE "^($sticks|$stays)$")" = 4 ] || fail "not all four Organizations of others are still there"
! grep -qE "stand-in: at the end there are .*(^| )($gone|$timed)( |$)" "$work/log" || fail "an Organization that was to go is still there"
echo "  PASS  an Organization is removed also after its test hit the time limit, one that stays is named, others are not touched"

# The real folders: this needs no Sovereign, the tests are only listed.
python3 "$here/../../../../../../../scripts/acceptance-gate.py" export > "$work/gates.json"
rm -rf "$work/results"
GATE_SELF_TEST=0 GATE_MANIFEST="$work/gates.json" GATE_CHECKS="" npx playwright test -c e2e/gate/playwright.config.ts --list > "$work/log" 2>&1 \
  || { sed 's/^/    | /' "$work/log"; fail "the tests of the real manifest cannot be listed, or one names no check"; }
! grep -q 'HARNESS SELF-CHECK FAILED' "$work/log" || { grep 'HARNESS SELF-CHECK FAILED' "$work/log"; fail "a test of the real manifest names no check"; }
order="$(sed -n 's/^ *\[\([^]]*\)\].*$/\1/p' "$work/log" | sed 's/.*-late$/late/; t; s/.*/early/' | uniq | tr '\n' ' ')"
[ "$order" = "early late " ] || fail "the late tests of the real manifest do not stand last: $order"
echo "  PASS  every test of the real manifest names its check, and the tests with an Organization of their own stand last"
echo "SELF-TEST OK"
