#!/usr/bin/env bash
# The step parent-release refuses while the hold before the parent lets go
# stands, whoever started its Job (SOV-718, ADR-0061). It can judge that only
# where the chart gives it the status of the cutover and the rights to read the
# status and the Sovereign's variables, and where the kit reads the variable the
# step reads. A right that is gone would not end the parent's access early (the
# step refuses what it cannot read): it would stop every cutover at this step.
# The keys of the record are one Go package for engine and step (holdkeys).
#
# Proven able to fail: each case cuts what it looks for and requires RED.
# Usage: bash tests/parent-release-reads-the-hold.sh. Needs helm and yq.
set -uo pipefail

CHART_DIR="$(cd "$(dirname "$0")/.." && pwd)"
ROOT="$(cd "${CHART_DIR}/../../.." && pwd)"
NS="catalyst"
TMP="$(mktemp -d)"
trap 'rm -rf "${TMP}"' EXIT
FAILURES=0

# expect <green|red> <what> <command...>
expect() {
  local want="$1" what="$2" got=green; shift 2
  "$@" >/dev/null 2>&1 || got=red
  if [ "${got}" = "${want}" ]; then echo "  ok   — ${what} is ${got}"; else echo "  FAIL — ${what} is ${got}, want ${want}"; FAILURES=$((FAILURES + 1)); fi
}

helm template ssc "${CHART_DIR}" --namespace "${NS}" --set sovereign.fqdn=sovereign.example.com >"${TMP}/render.yaml" 2>"${TMP}/err" || {
  echo "helm template failed:"; cat "${TMP}/err"; exit 1
}

# podspec <render>
podspec() { yq 'select(.kind == "ConfigMap" and .metadata.name == "cutover-step-07-parent-release") | .data.podSpec' "$1"; }

STATUS="$(podspec "${TMP}/render.yaml" | yq '.containers[] | select(.name == "parent-release") | .args[] | select(test("^--status-configmap="))' | cut -d= -f2)"
[ -n "${STATUS}" ] || { echo "the step names no status ConfigMap"; exit 1; }

# may_get <render> <namespace> <ConfigMap>: a Role bound to the step's ServiceAccount allows it.
may_get() {
  local sa role
  sa="$(podspec "$1" | yq '.serviceAccountName')"
  [ -n "${sa}" ] && [ "${sa}" != "null" ] || return 1
  yq -N 'select(.kind == "RoleBinding" and .metadata.namespace == "'"$2"'" and
      ([.subjects[] | select(.kind == "ServiceAccount" and .name == "'"${sa}"'" and .namespace == "'"${NS}"'")] | length) > 0) | .roleRef.name' "$1" >"${TMP}/roles"
  while read -r role; do
    yq -N 'select(.kind == "Role" and .metadata.namespace == "'"$2"'" and .metadata.name == "'"${role}"'") | .rules[] |
      select(.resources[] == "configmaps") | select(.verbs[] == "get") | .resourceNames[]' "$1"
  done <"${TMP}/roles" >"${TMP}/names"
  grep -qxF -- "$3" "${TMP}/names"
}

# kit_reads <kit slot>: the slot hands the engine the variable the step reads; both programs take its name from upstream.go.
HOURS="$(sed -n -E 's/^const ParentReleaseAfterHoursKey = "([^"]+)"$/\1/p' "${ROOT}/core/controllers/pkg/upstream/upstream.go")"
[ -n "${HOURS}" ] || { echo "upstream.go names no ParentReleaseAfterHoursKey"; exit 1; }
kit_reads() { grep -qF "cutoverReleaseAfterHours: \${${HOURS}:=0}" "$1"; }

echo "== SOV-718 the step parent-release can read the hold =="

expect green "the right to get ${NS}/${STATUS}" may_get "${TMP}/render.yaml" "${NS}" "${STATUS}"
expect green "the right to get flux-system/sovereign-variables" may_get "${TMP}/render.yaml" flux-system sovereign-variables
yq 'del(select(.kind == "Role") | .rules[] | select(.resourceNames[] == "sovereign-variables"))' "${TMP}/render.yaml" >"${TMP}/cut.yaml"
expect red "a render without the right to the variables" may_get "${TMP}/cut.yaml" flux-system sovereign-variables
yq 'del(select(.kind == "Role") | .rules[] | select(.resourceNames[] == "'"${STATUS}"'"))' "${TMP}/render.yaml" >"${TMP}/cut2.yaml"
expect red "a render without the right to the status" may_get "${TMP}/cut2.yaml" "${NS}" "${STATUS}"

# own_token <render>: the step shows the console API the token made for its two routes (SEC-639).
own_token() {
  podspec "$1" >"${TMP}/pod.yaml"
  [ "$(yq '.containers[0].env[] | select(.name == "CATALYST_API_TOKEN_FILE") | .value' "${TMP}/pod.yaml")" = /var/run/secrets/catalyst-api/token ] &&
    [ "$(yq '.containers[0].volumeMounts[] | select(.name == "catalyst-api-token") | .mountPath' "${TMP}/pod.yaml")" = /var/run/secrets/catalyst-api ] &&
    [ "$(yq '.volumes[] | select(.name == "catalyst-api-token") | .projected.sources[0].serviceAccountToken.audience' "${TMP}/pod.yaml")" = "${AUDIENCE}" ]
}
AUDIENCE="$(sed -n -E 's/^const CallerAudience = "([^"]+)"$/\1/p' "${ROOT}/products/catalyst/bootstrap/api/internal/released/released.go")"
[ -n "${AUDIENCE}" ] || { echo "released.go names no CallerAudience"; exit 1; }
expect green "the token of the audience ${AUDIENCE}" own_token "${TMP}/render.yaml"
sed "s/audience: ${AUDIENCE}/audience: another/" "${TMP}/render.yaml" >"${TMP}/cut3.yaml"
expect red "a render with a token of another audience" own_token "${TMP}/cut3.yaml"

SLOT="${ROOT}/clusters/_template/bootstrap-kit/13-bp-catalyst-platform.yaml"
expect green "kit slot 13 with ${HOURS}" kit_reads "${SLOT}"
sed "s/${HOURS}/ANOTHER/" "${SLOT}" >"${TMP}/slot.yaml"
expect red "a kit slot with another variable" kit_reads "${TMP}/slot.yaml"

if [ "${FAILURES}" -ne 0 ]; then echo "${FAILURES} test(s) FAILED."; exit 1; fi
echo "All tests of the hold in the step parent-release passed."
