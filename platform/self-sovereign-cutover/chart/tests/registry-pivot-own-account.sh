#!/usr/bin/env bash
# The registry-pivot DaemonSet runs under an account of its own whose rights
# are the calls of its script, no more and no less.
#
#   (1) the DaemonSet names an account that the chart renders and that is not
#       the one of the step Jobs;
#   (2) no ClusterRoleBinding names that account, and every rule bound to it
#       names its object (resourceNames) and holds no wildcard;
#   (3) namespace, object and verb of the bound rules equal the calls that
#       tests/token-not-in-arguments.sh records from the running script.
#
# Usage: bash tests/registry-pivot-own-account.sh [CHART_DIR]. Needs helm, yq and jq.
set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]:-$0}")" && pwd)"
CHART_DIR="$(cd "${1:-${HERE}/..}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "${TMP}"' EXIT
FAILURES=0
check() { if [ "$2" = "$3" ]; then echo "  ok   — $1"; else echo "  FAIL — $1:"; echo "    got:  $2"; echo "    want: $3"; FAILURES=$((FAILURES + 1)); fi; }

helm template ssc "${CHART_DIR}" --namespace catalyst --set sovereign.fqdn=sov.example.test \
  >"${TMP}/render.yaml" 2>"${TMP}/render.err" || { echo "helm template failed:"; cat "${TMP}/render.err"; exit 1; }
CALLS_OUT="${TMP}/calls" bash "${HERE}/token-not-in-arguments.sh" "${CHART_DIR}" >"${TMP}/out" 2>&1 \
  || { echo "FAIL: the script's calls could not be recorded"; tail -n 5 "${TMP}/out"; exit 1; }

# one JSON value per document, then one list: every query reads that list
yq -o=json -I0 '.' "${TMP}/render.yaml" | jq -s 'map(select(. != null))' >"${TMP}/render.json" \
  || { echo "FAIL: the render could not be read as JSON"; exit 1; }
q() { jq -r "$1" "${TMP}/render.json"; }
sa="$(q '.[] | select(.kind == "DaemonSet" and .metadata.name == "registry-pivot") | .spec.template.spec.serviceAccountName')"
runner="$(q '.[] | select(.kind == "ServiceAccount" and (.metadata.name | test("-runner$"))) | .metadata.name')"
echo "[1] the account"
check "the render holds the DaemonSet's account once" "$(q ".[] | select(.kind == \"ServiceAccount\" and .metadata.name == \"${sa}\") | .metadata.namespace")" catalyst
check "it is not the account of the step Jobs" "$([ -n "${runner}" ] && [ "${sa}" != "${runner}" ] && echo own)" own

echo "[2] its bindings"
check "no ClusterRoleBinding names it" "$(q ".[] | select(.kind == \"ClusterRoleBinding\") | select(any(.subjects[]?; .name == \"${sa}\")) | .metadata.name")" ""
q ".[] | select(.kind == \"RoleBinding\") | select(any(.subjects[]?; .name == \"${sa}\")) | .metadata.namespace + \" \" + .roleRef.kind + \" \" + .roleRef.name" >"${TMP}/bindings"
: >"${TMP}/rights"
while read -r ns kind name; do
  jq -r --arg k "${kind}" --arg ns "${ns}" --arg n "${name}" '.[] | select(.kind == $k and .metadata.namespace == $ns and .metadata.name == $n)
    | .rules[] | "\(.verbs[]) \($ns) \(.resources[]) \((.resourceNames // ["ANY"])[])"' "${TMP}/render.json" >>"${TMP}/rights"
done <"${TMP}/bindings"
check "every rule names its object and no rule holds a wildcard" "$(grep -E '\*| ANY$' "${TMP}/rights")" ""

echo "[3] the rights are the calls"
sed -E 's#^([A-Z]+) https://kubernetes.default.svc/api/v1/namespaces/([^/]+)/([^/]+)/([^ ]+) .*#\L\1\E \2 \3 \4#' "${TMP}/calls" | sort -u >"${TMP}/want"
check "four calls were recorded" "$(wc -l <"${TMP}/want" | tr -d ' ')" 4
check "rights and calls are the same list" "$(sort "${TMP}/rights")" "$(cat "${TMP}/want")"

if [ "${FAILURES}" -ne 0 ]; then echo "[registry-pivot-own-account] ${FAILURES} case(s) FAILED"; exit 1; fi
echo "[registry-pivot-own-account] all cases PASS"
