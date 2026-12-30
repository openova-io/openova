#!/usr/bin/env bash
# The step parent-release refuses while the hold before the parent lets go
# stands, whoever started its Job (SOV-718, ADR-0061). It can judge that only
# where the chart gives it the status of the cutover and the rights to read the
# status and the Sovereign's variables, and where it reads the keys the engine
# and the create write. A right or a key that is gone would not end the parent's
# access early (the step refuses what it cannot read): it would stop every
# cutover at this step.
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

# status_is_the_engines <file>: the step's status ConfigMap is the one the engine reads by default.
status_is_the_engines() { grep -qF "\"${STATUS}\"" "$1"; }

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

# same_keys <the step's file>: its keys are those of the engine, the contract and the kit.
same_keys() {
  local step="$1" hold="${ROOT}/products/catalyst/bootstrap/api/internal/cutoverreconcile/hold.go" pair ours theirs hours pivot
  for pair in holdStarted:HoldStartedKey holdUntil:HoldUntilKey holdHours:HoldHoursKey; do
    ours="$(sed -n -E "s/^[[:space:]]*${pair%%:*}[[:space:]]*= \"([^\"]+)\".*/\1/p" "${step}")"
    theirs="$(sed -n -E "s/^[[:space:]]*${pair##*:}[[:space:]]*= \"([^\"]+)\".*/\1/p" "${hold}")"
    [ -n "${ours}" ] && [ "${ours}" = "${theirs}" ] || return 1
  done
  pivot="$(sed -n -E 's/^[[:space:]]*PivotStep[[:space:]]*= "([^"]+)".*/\1/p' "${hold}")"
  [ -n "${pivot}" ] && grep -qF "\"step.${pivot}.finishedAt\"" "${step}" || return 1
  hours="$(sed -n -E 's/^[[:space:]]*hoursVariable[[:space:]]*= "([^"]+)".*/\1/p' "${step}")"
  [ -n "${hours}" ] || return 1
  grep -qF "const ParentReleaseAfterHoursKey = \"${hours}\"" "${ROOT}/core/controllers/pkg/upstream/upstream.go" || return 1
  grep -qF "cutoverReleaseAfterHours: \${${hours}:=0}" "${ROOT}/clusters/_template/bootstrap-kit/13-bp-catalyst-platform.yaml"
}

echo "== SOV-718 the step parent-release can read the hold =="
ENGINE="${ROOT}/products/catalyst/bootstrap/api/internal/handler/cutover.go"
STEP="${ROOT}/core/cmd/sovereign-ops/internal/release/releasehold.go"

expect green "the step reads the engine's status ConfigMap ${STATUS}" status_is_the_engines "${ENGINE}"
sed "s/\"${STATUS}\"/\"another\"/" "${ENGINE}" >"${TMP}/engine.go"
expect red "an engine with another status ConfigMap" status_is_the_engines "${TMP}/engine.go"

expect green "the right to get ${NS}/${STATUS}" may_get "${TMP}/render.yaml" "${NS}" "${STATUS}"
expect green "the right to get flux-system/sovereign-variables" may_get "${TMP}/render.yaml" flux-system sovereign-variables
yq 'del(select(.kind == "Role") | .rules[] | select(.resourceNames[] == "sovereign-variables"))' "${TMP}/render.yaml" >"${TMP}/cut.yaml"
expect red "a render without the right to the variables" may_get "${TMP}/cut.yaml" flux-system sovereign-variables
yq 'del(select(.kind == "Role") | .rules[] | select(.resourceNames[] == "'"${STATUS}"'"))' "${TMP}/render.yaml" >"${TMP}/cut2.yaml"
expect red "a render without the right to the status" may_get "${TMP}/cut2.yaml" "${NS}" "${STATUS}"

expect green "the keys of the step, the engine, contract C5 and kit slot 13 as one set" same_keys "${STEP}"
for key in releaseHold.startedAt releaseHold.until releaseHold.requestedHours step.ownership-pivot.finishedAt PARENT_RELEASE_AFTER_HOURS; do
  sed "s/\"${key}\"/\"another\"/" "${STEP}" >"${TMP}/step.go"
  expect red "a step that reads another key than ${key}" same_keys "${TMP}/step.go"
done

if [ "${FAILURES}" -ne 0 ]; then echo "${FAILURES} test(s) FAILED."; exit 1; fi
echo "All tests of the hold in the step parent-release passed."
