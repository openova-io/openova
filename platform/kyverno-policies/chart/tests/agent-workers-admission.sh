#!/usr/bin/env bash
# agent-workers-admission.sh - the policy agent-workers-only is judged by the
# API server itself, for every object of a worker's namespace (SEC-636).
#
#   A1 the chart renders one object pair named agent-workers-only: a native
#      ValidatingAdmissionPolicy and its binding, and no policy of the engine;
#   A2 the policy refuses when it cannot be evaluated (failurePolicy Fail) and
#      the binding's one action is Deny;
#   A3 neither narrows what is judged: the policy has the one match condition
#      workers-namespace, and no selector, excluded resource or parameter stands
#      in the policy or in the binding.
#
# Usage: bash agent-workers-admission.sh [<chart>]
#
# Exit code: 0 pass. 1 a check failed.
set -euo pipefail
export LC_ALL=C

CHART="${1:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}"
NAME=agent-workers-only
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: agent-workers-admission: $1" >&2; exit 1; }
# want <what> <value wanted> <yq expression>: reads the pair.
want() {
  local got
  got="$(yq ea "$3" "$TMP/pair.yaml" | paste -s -d ' ' -)"
  [ "$got" = "$2" ] || fail "$1: ${got:-none}, want $2"
}

helm template kyverno-policies "$CHART" > "$TMP/render.yaml"
yq "select(.metadata.name == \"$NAME\")" "$TMP/render.yaml" > "$TMP/pair.yaml"
P='select(.kind == "ValidatingAdmissionPolicy")'
B='select(.kind == "ValidatingAdmissionPolicyBinding")'

want "A1 the kinds named $NAME" "admissionregistration.k8s.io/v1/ValidatingAdmissionPolicy admissionregistration.k8s.io/v1/ValidatingAdmissionPolicyBinding" \
  '[.apiVersion + "/" + .kind] | .[]'
want "A2 failurePolicy" Fail "$P | .spec.failurePolicy"
want "A2 the binding's policy" "$NAME" "$B | .spec.policyName"
want "A2 the binding's actions" Deny "$B | .spec.validationActions | join(\",\")"
want "A3 the match conditions" workers-namespace "$P | .spec.matchConditions[].name"
want "A3 the fields of matchConstraints" resourceRules "$P | .spec.matchConstraints | keys | join(\",\")"
want "A3 the fields of the binding" "policyName,validationActions" "$B | .spec | keys | sort | join(\",\")"
want "A3 a parameter kind" false "$P | .spec | has(\"paramKind\")"
echo "PASS: agent-workers-admission"
