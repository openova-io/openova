#!/usr/bin/env bash
# Every Pod of this chart that runs the private first-party image sovereign-ops names the pull
# secret ghcr-pull, through the ServiceAccount it runs as (values imagePullSecrets): without it
# the Pod pulls anonymously and stays in ImagePullBackOff once the nodes pull from the
# Sovereign's own registry (tools/guards/cmd/pull-credentials found the day-two reconciler
# Deployment without one).
#
# Evidence, each part able to fail:
#   (a) the three ServiceAccounts of the render (the chart's, upstream-flip's and
#       ownership-pivot's) name ghcr-pull;
#   (b) the day-two reconciler Deployment, the step 03 and step 08 PodSpecs and the
#       upstream-flip and ownership-pivot PodSpecs run as one of them;
#   (c) with imagePullSecrets unset the render names no pull secret on either ServiceAccount, so
#       (a) reads the value and not a constant of the templates.
#
# Usage: bash tests/pull-secret.sh. Needs helm and yq.
set -uo pipefail

CHART_DIR="$(cd "$(dirname "${BASH_SOURCE[0]:-$0}")/.." && pwd)"
FQDN="hw300.omani.works"
NS="catalyst"
TMP="$(mktemp -d)"
trap 'rm -rf "${TMP}"' EXIT
FAILURES=0
fail() { echo "  FAIL — $*"; FAILURES=$((FAILURES + 1)); }
pass() { echo "  ok   — $*"; }

render() { # $1=outfile, rest=extra helm args
  local out="$1"; shift
  helm template ssc "${CHART_DIR}" --namespace "${NS}" --set sovereign.fqdn="${FQDN}" "$@" >"${out}" 2>"${TMP}/render.err" || {
    echo "helm template failed:"; cat "${TMP}/render.err"; exit 1
  }
}
render "${TMP}/on.yaml"
render "${TMP}/off.yaml" --set imagePullSecrets=null

echo "[pull-secret] (a) the three ServiceAccounts name ghcr-pull"
sas="$(yq 'select(.kind == "ServiceAccount") | .metadata.name' "${TMP}/on.yaml" | grep -v '^---$')"
[ "$(grep -c . <<<"${sas}")" = 3 ] || fail "the render holds $(grep -c . <<<"${sas}") ServiceAccounts, want 3: ${sas}"
for sa in ${sas}; do
  got="$(yq "select(.kind == \"ServiceAccount\" and .metadata.name == \"${sa}\") | .imagePullSecrets[].name" "${TMP}/on.yaml")"
  if [ "${got}" = "ghcr-pull" ]; then pass "ServiceAccount ${sa} names ghcr-pull"; else fail "ServiceAccount ${sa} names '${got}', want ghcr-pull"; fi
done

echo "[pull-secret] (b) the Pods that run sovereign-ops run as one of them"
check_sa() { # $1=what, $2=service account
  if grep -qxF -- "$2" <<<"${sas}"; then pass "$1 runs as ${2}"; else fail "$1 runs as '${2}', which is not a ServiceAccount of the render"; fi
}
check_sa "the Deployment cutover-daytwo-harbor-reconciler" \
  "$(yq 'select(.kind == "Deployment" and .metadata.name == "cutover-daytwo-harbor-reconciler") | .spec.template.spec.serviceAccountName' "${TMP}/on.yaml")"
for cm in cutover-step-03-harbor-prewarm cutover-step-05-upstream-flip cutover-step-03x-ownership-pivot cutover-step-08-egress-block-test; do
  spec="$(yq "select(.kind == \"ConfigMap\" and .metadata.name == \"${cm}\") | .data.podSpec" "${TMP}/on.yaml")"
  if [ -z "${spec}" ] || [ "${spec}" = "null" ]; then fail "no ConfigMap ${cm} with a podSpec"; continue; fi
  check_sa "the PodSpec of ${cm}" "$(yq '.serviceAccountName' <<<"${spec}")"
done

echo "[pull-secret] (c) with imagePullSecrets unset no ServiceAccount names a pull secret"
n="$(yq 'select(.kind == "ServiceAccount") | .imagePullSecrets // [] | length' "${TMP}/off.yaml" | grep -v '^---$' | sort -u)"
if [ "${n}" = "0" ]; then pass "the ServiceAccounts follow the value"; else fail "with imagePullSecrets unset a ServiceAccount still names a pull secret (${n})"; fi

echo
if [ "${FAILURES}" -eq 0 ]; then
  echo "[pull-secret] all assertions passed"
  exit 0
fi
echo "[pull-secret] ${FAILURES} assertion(s) FAILED"
exit 1
