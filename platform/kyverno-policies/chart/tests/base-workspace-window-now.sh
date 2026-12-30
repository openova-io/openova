#!/usr/bin/env bash
# base-workspace-window-now.sh - the policy base-workspace-maintenance-window
# (SOV-740) judges a window against the clock: it admits a managed base
# Workspace whose window ends within the next 8 hours, and refuses one whose
# window ended an hour ago or ends 9 hours from now.
#
# The suite tests/base-workspace-maintenance-window holds the cases whose
# verdict does not depend on the day it runs. These cases need an end time
# relative to now, so this file writes them at run time: three windows that
# are open (1 hour ahead in UTC, 1 hour ahead with an offset of +04:00, 7 hours
# ahead with fractional seconds) and two that are not (ended 1 hour ago, ends 9
# hours ahead). It runs `kyverno test` on them with the suite's policy.yaml,
# which tests/suites-current.sh holds to the current render of the template.
#
# Usage:
#   bash base-workspace-window-now.sh              run the test on the chart above this file
#   bash base-workspace-window-now.sh <chart>      run the test on that chart directory
#   bash base-workspace-window-now.sh --self-test  prove the test can fail
#
# The judge is scripts/run-policy-chart-tests.sh (workflow policy-chart-tests),
# which calls this file with no argument and has the engine's CLI: there a
# missing kyverno is exit 2. The workflow Chart tests (PR) calls every
# tests/*.sh of a changed chart with the chart directory and installs helm
# and yq only: there a missing kyverno prints one SKIP line and exits 0.
#
# Exit code: 0 pass (or the SKIP above). 1 the outcome differs. 2 wrong usage,
# or no kyverno when called with no argument.
set -euo pipefail
export LC_ALL=C

TAG="[base-workspace-window-now]"
SUITE="tests/base-workspace-maintenance-window"

# workspace <name> <end of the window>: one managed base Workspace.
workspace() {
  printf '%s\n' "---" \
    "apiVersion: opentofu.m.upbound.io/v1beta1" \
    "kind: Workspace" \
    "metadata:" \
    "  name: $1" \
    "  namespace: catalyst-infra" \
    "  labels:" \
    "    compose.openova.io/workspace-class: base" \
    "  annotations:" \
    "    catalyst.openova.io/maintenance-window-until: \"$2\"" \
    "spec:" \
    "  managementPolicies: [\"Observe\", \"Create\", \"Update\", \"LateInitialize\"]"
}

# result <verdict> <name>...: one expected result of the test.
result() {
  local verdict="$1" name
  shift
  printf '%s\n' "  - policy: base-workspace-maintenance-window" \
    "    isValidatingPolicy: true" \
    "    kind: Workspace" \
    "    resources:"
  for name in "$@"; do
    printf '      - catalyst-infra/%s\n' "$name"
  done
  printf '    result: %s\n' "$verdict"
}

# judge <policy file>: prints the outcome, returns 0 when every case has its wanted verdict.
judge() {
  local dir rc=0 out summary
  dir="$(mktemp -d)"
  cp "$1" "$dir/policy.yaml"
  {
    workspace open-1h "$(date -u -d '+1 hour' +%Y-%m-%dT%H:%M:%SZ)"
    workspace open-offset "$(TZ=UTC-4 date -d '+1 hour' +%Y-%m-%dT%H:%M:%S%:z)"
    workspace open-7h-fraction "$(date -u -d '+7 hours' +%Y-%m-%dT%H:%M:%S.%3NZ)"
    workspace ended-1h "$(date -u -d '-1 hour' +%Y-%m-%dT%H:%M:%SZ)"
    workspace ends-in-9h "$(date -u -d '+9 hours' +%Y-%m-%dT%H:%M:%SZ)"
  } >"$dir/resources.yaml"
  {
    printf '%s\n' "apiVersion: cli.kyverno.io/v1alpha1" "kind: Test" "metadata:" \
      "  name: base-workspace-window-now" "policies:" "  - policy.yaml" \
      "resources:" "  - resources.yaml" "results:"
    result pass open-1h open-offset open-7h-fraction
    result fail ended-1h ends-in-9h
  } >"$dir/kyverno-test.yaml"
  out="$(kyverno test "$dir" 2>&1)" || rc=$?
  summary="$(printf '%s\n' "$out" | grep -E '^Test Summary: ' | tr -d '\r' | sed 's/ *$//')" || true
  rm -rf "$dir"
  if [ "$rc" -ne 0 ] || [ "$summary" != "Test Summary: 5 tests passed and 0 tests failed" ]; then
    printf '%s\n' "$out"
    echo "$TAG FAIL exit $rc; ${summary:-no summary} (want 5 passed and 0 failed)"
    return 1
  fi
  echo "$TAG PASS 3 open windows admitted, an ended one and one past 8 hours refused"
}

self_test() {
  local policy="$1/$SUITE/policy.yaml" dir case
  dir="$(mktemp -d)"
  trap 'rm -rf "$dir"' RETURN
  # Each mutation takes one bound of the window away, or stops the policy reading the clock.
  for case in no-upper-bound no-lower-bound no-offset frozen-clock; do
    case "$case" in
      no-upper-bound) sed "s/<= time.now() + duration('8h'))/<= time.now() + duration('87600h'))/" ;;
      no-lower-bound) sed 's/timestamp(variables.until) > time.now() &&/true \&\&/' ;;
      no-offset) sed 's/(Z|\[+-\]/(Z|[~]/' ;;
      frozen-clock) sed "s/time.now()/timestamp('2020-01-01T00:00:00Z')/g" ;;
    esac <"$policy" >"$dir/$case.yaml"
    if cmp -s "$dir/$case.yaml" "$policy"; then
      echo "self-test FAIL: the mutation $case changed nothing"
      return 1
    fi
    if judge "$dir/$case.yaml" >"$dir/out" 2>&1; then
      cat "$dir/out"
      echo "self-test FAIL: the policy with $case passed"
      return 1
    fi
    echo "self-test ok: the policy with $case fails the test"
  done
  judge "$policy" >/dev/null
  echo "self-test ok: the policy as it is passes"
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
  "") judge "$CHART/$SUITE/policy.yaml" ;;
  -*) echo "usage: bash base-workspace-window-now.sh [<chart> | --self-test]"; exit 2 ;;
  *) judge "$1/$SUITE/policy.yaml" ;;
esac
