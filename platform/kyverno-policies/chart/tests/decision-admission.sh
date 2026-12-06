#!/usr/bin/env bash
# decision-admission.sh - the admission policy catalyst-compliance-decision
# (CMP-081, the remediation request of CMP-085) refuses what it must and
# admits what it must.
#
# It applies templates/decision-admission.yaml, as it is (the file holds no
# template directive), to the decisions of fixtures/decision-admission.yaml
# with `kyverno apply --crd-paths crds/compliancedecision.yaml`: `kyverno test`
# cannot map a custom kind for a ValidatingAdmissionPolicy. The tool sends a
# create only, so each update of fixtures/decision-update.yaml carries the
# object it replaces under old, read as oldObject (oldPolicy). It passes when
# exactly the decisions judge names are refused, and the others admitted.
#
# Usage:
#   bash decision-admission.sh              run the test on the chart above this file
#   bash decision-admission.sh <chart>      run the test on that chart directory
#   bash decision-admission.sh --self-test  prove the test can fail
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

TAG="[decision-admission]"

# oldPolicy <policy file>: the policy with oldObject read from the field old of the object.
oldPolicy() { sed -e 's/oldObject == null/!has(object.old)/g' -e 's/oldObject\./object.old./g' "$1"; }

# run <chart> <policy file> <fixtures file> <wanted refusals> <wanted summary>: prints one line, returns 0 when the outcome is the wanted one.
run() {
  local chart="$1" policy="$2" fixtures="$3" want="$4" SUMMARY="$5" out rc=0 refused summary
  out="$(kyverno apply "$policy" --resource "$chart/tests/fixtures/$fixtures" \
    --crd-paths "$chart/crds/compliancedecision.yaml" 2>&1)" || rc=$?
  refused="$(printf '%s\n' "$out" | sed -n 's|^policy catalyst-compliance-decision -> resource default/ComplianceDecision/\([a-z0-9-]*\) failed:$|\1|p' | sort | paste -s -d ' ' -)"
  summary="$(printf '%s\n' "$out" | grep -E '^pass: [0-9]+, fail: ' | tr -d '\r' | sed 's/ *$//')" || true
  if [ "$rc" -ne 1 ] || [ "$refused" != "$want" ] || [ "$summary" != "$SUMMARY" ]; then
    printf '%s\n' "$out"
    echo "$TAG FAIL $fixtures: exit $rc; refused: ${refused:-none} (want $want); summary: ${summary:-none} (want $SUMMARY)"
    return 1
  fi
  echo "$TAG PASS $fixtures: refused $refused; $summary"
}

# judge <chart> <policy file>: the creates, then the updates.
judge() {
  local dir rc=0
  dir="$(mktemp -d)"
  oldPolicy "$2" >"$dir/policy.yaml"
  run "$1" "$2" decision-admission.yaml "cd-expired-at-request cd-no-expiry cd-remediation-approved cd-remediation-due-at-request cd-remediation-no-due cd-remediation-with-expiry cd-self-approved cd-waiver-with-due" \
    "pass: 3, fail: 8, warn: 0, error: 0, skip: 0" &&
    run "$1" "$dir/policy.yaml" decision-update.yaml "cd-approval-rewritten cd-due-moved cd-expiry-moved cd-remediation-approval-appended cd-revocation-removed" \
      "pass: 3, fail: 5, warn: 0, error: 0, skip: 0" || rc=$?
  rm -rf "$dir"
  return "$rc"
}

self_test() {
  local chart="$1" dir case
  dir="$(mktemp -d)"
  trap 'rm -rf "$dir"' RETURN
  # Each mutation takes one rule or one clause of rule 1 away, or makes a create read the old object.
  for case in self-approval expiry create-read-as-update expiry-kept revocation-kept append-only due due-kept request-bare waiver-undue; do
    case "$case" in
      self-approval) sed '/^    - expression: "!object.spec.approvals.exists/,/^      reason: Forbidden$/d' ;;
      expiry) sed '/^        object.spec.decision != .waive. ||$/,/^      reason: Invalid$/d' ;;
      create-read-as-update) sed 's/^        oldObject == null || (object.spec.decision == /        oldObject != null || (object.spec.decision == /' ;;
      expiry-kept) sed 's/object.spec.expiresAt == oldObject.spec.expiresAt/true/' ;;
      revocation-kept) sed 's/(!has(oldObject.spec.revoked) || /(true || /' ;;
      append-only) sed 's/^        oldObject == null || (size(object.spec.approvals)/        true || (size(object.spec.approvals)/' ;;
      due) sed 's/^        object.spec.decision != .remediate. ||$/        true ||/' ;;
      due-kept) sed 's/object.spec.dueAt == oldObject.spec.dueAt/true/' ;;
      request-bare) sed 's/^        (!has(object.spec.expiresAt) && size(object.spec.approvals) == 0) :$/        true :/' ;;
      waiver-undue) sed 's/^        !has(object.spec.dueAt)$/        true/' ;;
    esac <"$chart/templates/decision-admission.yaml" >"$dir/$case.yaml"
    if cmp -s "$dir/$case.yaml" "$chart/templates/decision-admission.yaml"; then
      echo "self-test FAIL: the mutation $case changed nothing"
      return 1
    fi
    if judge "$chart" "$dir/$case.yaml" >"$dir/out" 2>&1; then
      cat "$dir/out"
      echo "self-test FAIL: the policy without $case passed"
      return 1
    fi
    echo "self-test ok: the policy without $case fails the test"
  done
  judge "$chart" "$chart/templates/decision-admission.yaml" >/dev/null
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
  "") judge "$CHART" "$CHART/templates/decision-admission.yaml" ;;
  -*) echo "usage: bash decision-admission.sh [<chart> | --self-test]"; exit 2 ;;
  *) judge "$1" "$1/templates/decision-admission.yaml" ;;
esac
