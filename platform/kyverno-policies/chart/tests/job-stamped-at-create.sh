#!/usr/bin/env bash
# job-stamped-at-create.sh - the two policies that stamp a label on a Pod
# template, stamp-cilium-enforced-label and app-label-mutate, still stamp a Job
# when it is created (PR 9615).
#
# The rule for jobs of each policy matches CREATE alone: the Pod template of a
# Job is immutable, and a policy that patches it on an UPDATE makes the API
# server refuse the write (suite mutate-on-update). The CREATE side is one row
# of each policy's suite, a Job at CREATE with the result pass: case 8 of
# stamp-cilium-enforced-label (Job apps/bare) and case 12 of app-label-mutate
# (Job apps/migrate). `kyverno test` cannot fail those rows alone: for a
# resource the policy does not match it prints the reason Excluded and passes
# the row whatever result the row wants. With the rule for jobs deleted,
# misspelt or moved to UPDATE the suites stay green while a new Job is no
# longer stamped. This test runs the two suites and passes only when each of
# the two Job rows reads the result Pass with the reason Ok.
#
# Usage:
#   bash job-stamped-at-create.sh              run the test on the chart above this file
#   bash job-stamped-at-create.sh <chart>      run the test on that chart directory
#   bash job-stamped-at-create.sh --self-test  prove the test can fail
#
# The judge is scripts/run-policy-chart-tests.sh (workflow policy-chart-tests),
# which calls this file with no argument and has the engine's CLI: there a
# missing kyverno is exit 2. The workflow Chart tests (PR) calls every
# tests/*.sh of a changed chart with the chart directory and installs helm
# and yq only: there a missing kyverno prints one SKIP line and exits 0.
#
# Exit code: 0 pass (or the SKIP above). 1 a Job row does not read Pass and
# Ok. 2 wrong usage, or no kyverno when called with no argument.
set -euo pipefail
export LC_ALL=C

TAG="[job-stamped-at-create]"
# One Job row per line: <suite> <the resource as kyverno test prints it>.
ROWS=(
  "stamp-cilium-enforced-label batch/v1/Job/apps/bare"
  "app-label-mutate batch/v1/Job/apps/migrate"
)

# judge <tests directory>: one line per row; returns 0 when every row reads Pass and Ok.
judge() {
  local tests="$1" row suite resource out rc got bad=0
  for row in "${ROWS[@]}"; do
    suite="${row%% *}"
    resource="${row#* }"
    rc=0
    out="$(kyverno test "$tests/$suite" --remove-color 2>&1)" || rc=$?
    # RESULT/REASON of every row of the table naming the resource (columns 6 and 7).
    got="$(awk -F'│' -v r="$resource" '{c = $5; gsub(/ /, "", c)} c == r {a = $6; b = $7; gsub(/ /, "", a); gsub(/ /, "", b); print a "/" b}' <<<"$out" | sort -u | paste -s -d ' ' -)"
    if [ "$rc" -ne 0 ] || [ "$got" != "Pass/Ok" ]; then
      printf '%s\n' "$out"
      echo "$TAG FAIL $suite $resource: exit $rc; result/reason: ${got:-no row} (want Pass/Ok)"
      bad=1
      continue
    fi
    echo "$TAG PASS $suite $resource: Pass/Ok"
  done
  return "$bad"
}

# mutate <mutation>: the policy on stdin with its rule for jobs changed.
mutate() {
  case "$1" in
    deleted) awk '{l[NR] = $0} $0 == "        resources: [\"jobs\"]" {for (i = NR - 3; i <= NR; i++) d[i] = 1} END {for (i = 1; i <= NR; i++) if (!(i in d)) print l[i]}' ;;
    misspelt) sed 's/^        resources: \["jobs"\]$/        resources: ["job"]/' ;;
    update-only) sed 's/^        operations: \["CREATE"\]$/        operations: ["UPDATE"]/' ;;
  esac
}

self_test() {
  local chart="$1" dir suite m
  dir="$(mktemp -d)"
  trap 'rm -rf "$dir"' RETURN
  cp -R "$chart/tests/fixtures" "$chart/tests/stamp-cilium-enforced-label" "$chart/tests/app-label-mutate" "$dir/"
  if ! judge "$dir" >"$dir/out" 2>&1; then
    cat "$dir/out"
    echo "self-test FAIL: the suites as they are fail"
    return 1
  fi
  echo "self-test ok: the suites as they are pass"
  for suite in stamp-cilium-enforced-label app-label-mutate; do
    for m in deleted misspelt update-only; do
      mutate "$m" <"$chart/tests/$suite/policy.yaml" >"$dir/$suite/policy.yaml"
      if cmp -s "$dir/$suite/policy.yaml" "$chart/tests/$suite/policy.yaml"; then
        echo "self-test FAIL: the mutation $m of $suite changed nothing"
        return 1
      fi
      if judge "$dir" >"$dir/out" 2>&1; then
        cat "$dir/out"
        echo "self-test FAIL: $suite with the rule for jobs $m passed"
        return 1
      fi
      echo "self-test ok: $suite with the rule for jobs $m fails the test"
    done
    cp "$chart/tests/$suite/policy.yaml" "$dir/$suite/policy.yaml"
  done
  echo "self-test: 7 cases passed"
}

CHART="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
if ! command -v kyverno >/dev/null; then
  if [ -d "${1:-}" ]; then
    echo "$TAG SKIP kyverno is not on the PATH; scripts/run-policy-chart-tests.sh judges this test with the engine's CLI"
    exit 0
  fi
  echo "$TAG kyverno is not on the PATH"
  exit 2
fi
case "${1:-}" in
  --self-test) self_test "$CHART" ;;
  "") judge "$CHART/tests" ;;
  -*) echo "usage: bash job-stamped-at-create.sh [<chart> | --self-test]"; exit 2 ;;
  *) judge "$1/tests" ;;
esac
