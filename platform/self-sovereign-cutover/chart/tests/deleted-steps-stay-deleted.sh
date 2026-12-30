#!/usr/bin/env bash
# deleted-steps-stay-deleted.sh — the cutover chain is five steps, in this order, and a value of
# a deleted step brings nothing back.
#
# The steps gitea-mirror, harbor-projects, flux-gitrepository-patch, helmrepository-patches,
# catalyst-api-env-patch, gitea-token-mint, vcluster-registry-pivot and crossplane-provider-pivot
# are deleted: the kit seeds Gitea and creates the Harbor projects, and step 03's closure copy
# carries the release's images, charts and packages. The chart has no values schema, so helm
# accepts any value; a value of a deleted step must therefore be IGNORED, never rendered.
# The day-two reconciler (daytwoReconciler) and the mirror re-sync CronJob (mirrorResync) are
# deleted too: a release reaches a cut-over Sovereign through release-sync. Before SOV-540,
# --set daytwoReconciler.enabled=true rendered the Deployment cutover-daytwo-harbor-reconciler:
# (c) fails there.
#
# Evidence, each part able to fail:
#   (a) the default render has exactly 6 step ConfigMaps (those carrying
#       bp.openova.io/cutover-order), with orders 1..6 and the chain, by order,
#       harbor-prewarm registry-pivot upstream-flip ownership-pivot parent-release
#       egress-block-test;
#   (b) the status ConfigMap's totalSteps is that count;
#   (c) a render with every deleted step's switch turned on renders the same objects (kind,
#       namespace, name) as the default render, and none named for a deleted step;
#   (d) control: the comparison of (c) reports an extra step ConfigMap when one is appended to a
#       copy of the render, so (c) cannot pass vacuously;
#   (e) the ClusterRole grants nothing only a deleted step used (blueprints, nodes/proxy, and of
#       customresourcedefinitions and cronjobs anything but the list step 03 reads), with a
#       control that appends one such grant.
# Before the change the default render had seven step ConfigMaps: (a) fails there.
#
# Usage: bash tests/deleted-steps-stay-deleted.sh [CHART_DIR]
set -uo pipefail

CHART_DIR="${1:-$(cd "$(dirname "${BASH_SOURCE[0]:-$0}")/.." && pwd)}"
CHART_DIR="$(cd "${CHART_DIR}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "${TMP}"' EXIT
FAILURES=0
fail() { echo "  FAIL — $*"; FAILURES=$((FAILURES + 1)); }
pass() { echo "  ok   — $*"; }

DELETED='gitea-mirror|harbor-projects|flux-gitrepository-patch|helmrepository-patches|catalyst-api-env-patch|gitea-token-mint|vcluster-registry-pivot|crossplane-provider-pivot|mirror-resync|offline-mirror-resolver|daytwo'
BASE=(--set sovereign.fqdn=sov.example.test --set secondaryRegions.replicaRegion=region-b)
DEAD=(
  --set giteaTokenMint.enabled=true
  --set crossplaneProviderPivot.enabled=true
  --set vclusterRegistryPivot.enabled=true
  --set mirrorResync.enabled=true
  --set daytwoReconciler.enabled=true
  --set daytwoReconciler.tofuProviders.enabled=true
  --set gitea.enabled=true
  --set giteaAdminSecretBridge.enabled=true
  --set secondaryRegions.mirrorToSecondaryGitea=true
  --set offlineMirror.enabled=true
  --set gitopsRepository.enabled=true
  --set stepTimeouts.giteaMirrorSeconds=60
  --set stepTimeouts.harborProjectsSeconds=60
  --set stepTimeouts.giteaTokenMintSeconds=60
)

render() { # render <out> [--set ...]
  local out="$1"; shift
  helm template ssc "${CHART_DIR}" --namespace catalyst "${BASE[@]}" "$@" >"${out}" 2>"${out}.err" \
    || { echo "helm template failed:"; cat "${out}.err"; exit 1; }
}
steps_of() { # "order stepName" per step ConfigMap, sorted by order
  yq -r 'select(.kind == "ConfigMap" and .metadata.labels["bp.openova.io/cutover-order"] != null)
    | .metadata.labels["bp.openova.io/cutover-order"] + " " + (.data.stepName // .metadata.name)' "$1" \
    | grep -v '^---$' | sort -n
}
objects_of() { # "kind namespace name" per object, sorted
  yq -r 'select(.kind != null) | .kind + " " + (.metadata.namespace // "-") + " " + .metadata.name' "$1" \
    | grep -v '^---$' | sort
}

render "${TMP}/default.yaml"
render "${TMP}/dead.yaml" "${DEAD[@]}"

echo "[deleted-steps] (a) the chain is six steps, in order"
steps_of "${TMP}/default.yaml" >"${TMP}/steps.txt"
n=$(wc -l <"${TMP}/steps.txt" | tr -d ' ')
orders="$(cut -d' ' -f1 "${TMP}/steps.txt" | paste -sd' ' -)"
chain="$(cut -d' ' -f2 "${TMP}/steps.txt" | paste -sd' ' -)"
if [ "${n}" -eq 6 ]; then pass "6 step ConfigMaps"; else fail "${n} step ConfigMaps, not 6: ${chain}"; fi
if [ "${orders}" = "1 2 3 4 5 6" ]; then pass "orders 1 2 3 4 5 6"; else fail "orders are '${orders}', not '1 2 3 4 5 6'"; fi
if [ "${chain}" = "harbor-prewarm registry-pivot upstream-flip ownership-pivot parent-release egress-block-test" ]; then
  pass "chain ${chain}"
else
  fail "the chain is '${chain}'"
fi

echo "[deleted-steps] (b) totalSteps is the step count"
total=$(yq -r 'select(.kind == "ConfigMap" and .metadata.name == "self-sovereign-cutover-status") | .data.totalSteps' "${TMP}/default.yaml" | grep -v '^---$' | sed -n 1p)
if [ "${total}" = "${n}" ]; then pass "totalSteps ${total}"; else fail "totalSteps is '${total}', the render has ${n} steps"; fi

echo "[deleted-steps] (c) a deleted step's value is ignored"
objects_of "${TMP}/default.yaml" >"${TMP}/obj-default.txt"
objects_of "${TMP}/dead.yaml" >"${TMP}/obj-dead.txt"
if [ "$(wc -l <"${TMP}/obj-default.txt")" -lt 10 ]; then fail "the default render lists under 10 objects"; fi
if diff "${TMP}/obj-default.txt" "${TMP}/obj-dead.txt" >"${TMP}/obj.diff"; then
  pass "same $(wc -l <"${TMP}/obj-default.txt" | tr -d ' ') objects with every deleted step switched on"
else
  fail "the deleted steps' values change the objects:"; sed 's/^/      /' "${TMP}/obj.diff" | sed -n '1,20p'
fi
if grep -Eq "(${DELETED})" "${TMP}/obj-dead.txt"; then
  fail "an object is named for a deleted step: $(grep -E "(${DELETED})" "${TMP}/obj-dead.txt" | sed -n '1,3p' | paste -sd';' -)"
else
  pass "no object named for a deleted step"
fi
if [ "$(steps_of "${TMP}/dead.yaml" | cut -d' ' -f2 | paste -sd' ' -)" = "${chain}" ]; then
  pass "the chain is unchanged"
else
  fail "the chain changes with the deleted steps' values"
fi

echo "[deleted-steps] (d) control: an appended step ConfigMap is seen"
cp "${TMP}/dead.yaml" "${TMP}/control.yaml"
printf '%s\n' '---' 'apiVersion: v1' 'kind: ConfigMap' 'metadata:' '  name: cutover-step-09-gitea-token-mint' \
  '  namespace: catalyst' '  labels:' '    bp.openova.io/cutover-order: "7"' 'data:' '  stepName: gitea-token-mint' >>"${TMP}/control.yaml"
objects_of "${TMP}/control.yaml" >"${TMP}/obj-control.txt"
if ! diff -q "${TMP}/obj-default.txt" "${TMP}/obj-control.txt" >/dev/null \
  && grep -Eq "(${DELETED})" "${TMP}/obj-control.txt" \
  && [ "$(steps_of "${TMP}/control.yaml" | wc -l | tr -d ' ')" -eq 7 ]; then
  pass "the appended step ConfigMap is reported"
else
  fail "the control's appended step ConfigMap is not reported: (c) would pass vacuously"
fi

echo "[deleted-steps] (e) no grant only a deleted step used"
gone_rights() { # the grants of the chart's ClusterRoles that only deleted steps used
  yq -r 'select(.kind == "ClusterRole") | .rules[] | (.apiGroups | join(",")) + " " + (.resources | join(",")) + " " + (.verbs | join(","))' "$1" \
    | grep -v '^---$' | grep -E "${GONE}" | grep -vE "${READ}"
}
GONE='(^| |,)(blueprints|nodes/proxy|customresourcedefinitions|cronjobs)(,| )'
READ='^[^ ]+ (replicationcontrollers|podtemplates|cronjobs|customresourcedefinitions|revisions|servingruntimes|clusterservingruntimes|inferenceservices|,)+ list$'
if [ "$(yq -r 'select(.kind == "ClusterRole") | .rules | length' "${TMP}/default.yaml" | grep -v '^---$' | awk '{s += $1} END {print s + 0}')" -lt 10 ]; then
  fail "the default render's ClusterRoles have under 10 rules"
fi
if gone_rights "${TMP}/default.yaml" >"${TMP}/gone.txt"; then
  fail "the ClusterRole still grants: $(paste -sd';' - <"${TMP}/gone.txt")"
else
  pass "no blueprints or nodes/proxy grant, and no more than list of customresourcedefinitions and cronjobs"
fi
cp "${TMP}/default.yaml" "${TMP}/control-rbac.yaml"
printf '%s\n' '---' 'apiVersion: rbac.authorization.k8s.io/v1' 'kind: ClusterRole' 'metadata:' '  name: control' \
  'rules:' '  - apiGroups: ["batch"]' '    resources: ["cronjobs"]' '    verbs: ["delete"]' >>"${TMP}/control-rbac.yaml"
if gone_rights "${TMP}/control-rbac.yaml" >/dev/null; then
  pass "control: an appended cronjobs grant is reported"
else
  fail "control: an appended cronjobs grant is not reported: (e) would pass vacuously"
fi

if [ "${FAILURES}" -ne 0 ]; then echo "[deleted-steps] ${FAILURES} failure(s)"; exit 1; fi
echo "[deleted-steps] PASS"
