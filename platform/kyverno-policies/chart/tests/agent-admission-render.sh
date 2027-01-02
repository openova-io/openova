#!/usr/bin/env bash
# agent-admission-render.sh - the admission rules of the agent platform render
# refusing, whatever the chart's values say (AIP-622, AIP-633).
#
#   A1 with the default values, with the bootstrap window closed and with the
#      installation's own registry, each of agent-destinations-own-organization,
#      agent-worker-deployments-bounded and organization-image-path renders once as a native policy with
#      failurePolicy Fail and no selector, and once as its binding in Deny;
#   A2 none is also a policy of the engine: a rule has one source.
#
# What the rules decide is evaluated by
# core/cmd/cert-manager-dynadot-webhook/agentadmission.
#
# Usage: bash agent-admission-render.sh [<chart>]
# Exit code: 0 pass. 1 a check failed.
# HELM_BIN  The helm command. Default: helm.
set -euo pipefail
export LC_ALL=C
CHART="$(cd "${1:-$(dirname "${BASH_SOURCE[0]}")/..}" && pwd)"
HELM="${HELM_BIN:-helm}"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
failed=0

# judge <label> [helm arguments]
judge() {
  local label="$1" name got want
  shift
  "$HELM" template "$CHART" "$@" >"$TMP/all.yaml"
  yq -o=json -I=0 '.' "$TMP/all.yaml" | jq -s '[.[] | select(. != null)]' >"$TMP/all.json"
  for name in agent-destinations-own-organization agent-worker-deployments-bounded organization-image-path; do
    got="$(jq -c --arg n "$name" '[.[] | select(.metadata.name == $n) |
      if .kind == "ValidatingAdmissionPolicy" then
        [.kind, .spec.failurePolicy, (.spec.matchConstraints | keys | join(","))]
      else [.kind, .spec.policyName, (.spec | keys | join(",")), .spec.validationActions] end] | sort' "$TMP/all.json")"
    want="[[\"ValidatingAdmissionPolicy\",\"Fail\",\"resourceRules\"],[\"ValidatingAdmissionPolicyBinding\",\"$name\",\"policyName,validationActions\",[\"Deny\"]]]"
    if [ "$got" = "$want" ]; then
      echo "[agent-admission] PASS $label: $name"
    else
      echo "[agent-admission] FAIL $label: $name renders $got, want $want"
      failed=1
    fi
  done
}

[ -d "$CHART/charts" ] || "$HELM" dependency build "$CHART" >/dev/null
judge "defaults"
judge "bootstrap window closed" --set compliancePolicies.bootstrapMode=false
judge "the installation's own registry" --set compliancePolicies.sovereignConsume=local
exit "$failed"
