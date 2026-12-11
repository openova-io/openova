#!/usr/bin/env bash
# bp-huawei-cloud-controller chart test: bash platform/huawei-cloud-controller/chart/tests/render.sh <chart dir>
#
# C  The render (helm template, yq). The chart's defaults render nothing. Switched on, it renders
#    the VPC route reconciler of the pod address ranges: one ServiceAccount, Secret, ConfigMap and
#    Deployment in kube-system, one ClusterRole and ClusterRoleBinding, each with the names and the
#    component label it had in bp-cilium and the chart labels of this chart. The Secret carries the
#    five values given, unchanged, and the Deployment reads it.
# R  The values the chart refuses when switched on: each of the five required values, empty. The
#    messages of the four values lifted from Secret cloud-credentials name the Secret's key.
set -euo pipefail
CHART=${1:?usage: render.sh <chart dir>}
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
FAIL=0
check() { if "${@:2}"; then echo "  PASS  $1"; else echo "  FAIL  $1"; FAIL=1; fi; }
on() {  # on <out> [helm flags]: switched on with a Sovereign's values, then the flags
  local out=$1
  shift
  helm template huawei-cloud-controller "$CHART" --namespace kube-system --set enabled=true \
    --set cloud=cloud.example.test --set huaweiRegion=region-x --set huaweiAccessKey=ak-x \
    --set huaweiSecretKey=sk-x --set huaweiProjectId=project-x "$@" >"$out"
}
refused() {  # refused <message> [helm flags]
  local msg=$1
  shift
  ! on "$TMP/refused.yaml" "$@" 2>"$TMP/err" && grep -q -F -- "$msg" "$TMP/err"
}
kinds() { yq ea '[select(. != null) | .kind] | sort | join(",")' "$1"; }
of() { yq ea "select(.kind == \"$1\") | $2" "$3"; }

echo "C  render"
helm template huawei-cloud-controller "$CHART" --namespace kube-system >"$TMP/default.yaml"
check "C1 the defaults render no document" test "$(yq ea '[select(. != null)] | length' "$TMP/default.yaml")" = 0
on "$TMP/on.yaml"
check "C2 switched on it renders the six objects of the route reconciler and nothing else" \
  test "$(kinds "$TMP/on.yaml")" = "ClusterRole,ClusterRoleBinding,ConfigMap,Deployment,Secret,ServiceAccount"
check "C3 the names are those the objects had in bp-cilium" \
  test "$(yq ea '[select(. != null) | .kind + "/" + .metadata.name] | sort | join(" ")' "$TMP/on.yaml")" \
  = "ClusterRole/vpc-podcidr-route-reconciler ClusterRoleBinding/vpc-podcidr-route-reconciler ConfigMap/vpc-podcidr-route-reconciler-script Deployment/vpc-podcidr-route-reconciler Secret/vpc-podcidr-route-reconciler-credentials ServiceAccount/vpc-podcidr-route-reconciler"
check "C4 every namespaced object is in kube-system" \
  test "$(yq ea '[select(. != null and .kind != "ClusterRole" and .kind != "ClusterRoleBinding") | .metadata.namespace] | unique | join(",")' "$TMP/on.yaml")" = kube-system
check "C5 every object keeps the component label the kube-system network policy selects" \
  test "$(yq ea '[select(. != null) | .metadata.labels["app.kubernetes.io/component"]] | unique | join(",")' "$TMP/on.yaml")" = vpc-podcidr-route-reconciler
check "C6 every object is labelled with this chart, none with bp-cilium" \
  test "$(yq ea '[select(. != null) | .metadata.labels["app.kubernetes.io/name"]] | unique | join(",")' "$TMP/on.yaml")" = bp-huawei-cloud-controller
check "C7 the Secret carries the five values given, unchanged" \
  test "$(of Secret '[.stringData.HW_AK, .stringData.HW_SK, .stringData.HW_PROJECT_ID, .stringData.HW_REGION, .stringData.HW_CLOUD] | join(" ")' "$TMP/on.yaml")" \
  = "ak-x sk-x project-x region-x cloud.example.test"
check "C8 the Deployment reads that Secret and runs as the ServiceAccount" \
  test "$(of Deployment '[.spec.template.spec.containers[0].envFrom[0].secretRef.name, .spec.template.spec.serviceAccountName] | join(" ")' "$TMP/on.yaml")" \
  = "vpc-podcidr-route-reconciler-credentials vpc-podcidr-route-reconciler"
check "C9 the Deployment's selector matches its Pod labels" \
  test "$(of Deployment '(.spec.selector.matchLabels | to_entries | map(.key + "=" + .value) | join(",")) == (.spec.template.metadata.labels | to_entries | map(.key + "=" + .value) | join(","))' "$TMP/on.yaml")" = true
check "C10 the image and the interval default to the toolbox and 30 seconds" \
  test "$(of Deployment '.spec.template.spec.containers[0].image + " " + (.spec.template.spec.containers[0].env[] | select(.name == "RECONCILE_INTERVAL_SECONDS") | .value)' "$TMP/on.yaml")" \
  = "harbor.openova.io/proxy-dockerhub/alpine/k8s:1.30.0 30"
on "$TMP/set.yaml" --set image=registry.example.test/k8s:1 --set intervalSeconds=45
check "C11 the image and the interval follow the values" \
  test "$(of Deployment '.spec.template.spec.containers[0].image + " " + (.spec.template.spec.containers[0].env[] | select(.name == "RECONCILE_INTERVAL_SECONDS") | .value)' "$TMP/set.yaml")" \
  = "registry.example.test/k8s:1 45"
check "C12 the ConfigMap carries the reconcile script" \
  grep -q -F '/routetables/$rt_id' <<<"$(of ConfigMap '.data["reconcile.sh"]' "$TMP/on.yaml")"
helm template huawei-cloud-controller "$CHART" --namespace kube-system -f "$CHART/ci/nodeport-render-values.yaml" >"$TMP/ci.yaml"
check "C13 the values of the NodePort sweep render the six objects and no Service" \
  test "$(kinds "$TMP/ci.yaml")" = "ClusterRole,ClusterRoleBinding,ConfigMap,Deployment,Secret,ServiceAccount"

echo "R  refusals"
check "R1 no cloud domain" refused "cloud is required" --set cloud=
check "R2 no region: the message names the Secret and the key the release reads it from" \
  refused "huaweiRegion is required (Secret flux-system/cloud-credentials key huawei-region" --set huaweiRegion=
check "R3 no access key" refused "huaweiAccessKey is required (Secret cloud-credentials key huawei-ak)" --set huaweiAccessKey=
check "R4 no secret key" refused "huaweiSecretKey is required (Secret cloud-credentials key huawei-sk)" --set huaweiSecretKey=
check "R5 no project" refused "huaweiProjectId is required (Secret cloud-credentials key huawei-project-id)" --set huaweiProjectId=

exit "$FAIL"
