#!/usr/bin/env bash
# bp-huawei-cloud-controller chart test: bash platform/huawei-cloud-controller/chart/tests/render.sh <chart dir>
#
# C  The render (helm template, yq). The chart's defaults render nothing. Switched on with a
#    Sovereign's values, it renders the VPC route reconciler of the pod address ranges and the cloud
#    controller, nothing else. The route reconciler is one ServiceAccount, Secret, ConfigMap and
#    Deployment in kube-system, one ClusterRole and ClusterRoleBinding, each with the names and the
#    component label it had in bp-cilium and the chart labels of this chart. The Secret carries the
#    five values given, unchanged, and the Deployment reads it.
# D  The cloud controller of the load-balancer members. It renders whenever the chart is switched
#    on (it is the one writer of the members): a ServiceAccount, Role, RoleBinding and Deployment in
#    kube-system and a ClusterRole and ClusterRoleBinding, all named cloud-controller, and a Role and
#    RoleBinding cloud-controller-network-registry in flux-system; no Service and no host network or
#    port. Its image defaults to the catalyst-api pin of values.yaml (the line the build writes),
#    and names the pull secret ghcr-pull. Its arguments carry the values, the credential Secret is
#    mounted under the key names the cloud adapter reads, and its rights are the nodes it watches,
#    its Lease, its status ConfigMap, the get of the network registry ConfigMap and, only when
#    routeCronJob is set, that CronJob and Jobs. sweepPeerRegionMembers defaults to false (make
#    before break: the other regions' members are left) and passes true or false whole.
# R  The values the chart refuses when switched on: each of the five required values, empty. The
#    messages of the four values lifted from Secret cloud-credentials name the Secret's key. For the
#    controller: no image repository or tag, no Sovereign domain, no TLS value, a TLS value that is
#    no boolean, no deployment id, region key or primary region key (the values that name the
#    region's doors), a sweep value that is no boolean; and the route reconciler's values alone.
set -euo pipefail
CHART=${1:?usage: render.sh <chart dir>}
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
FAIL=0
check() { if "${@:2}"; then echo "  PASS  $1"; else echo "  FAIL  $1"; FAIL=1; fi; }
# The route reconciler's values of a Sovereign, and the controller's (domain, TLS value, the three
# values that name the region's doors). Helm applies --set-string after --set, so a test that sets
# the TLS value with --set-string overrides the --set of SOV whatever its place.
ROUTEV=(--set cloud=cloud.example.test --set huaweiRegion=region-x --set huaweiAccessKey=ak-x
  --set huaweiSecretKey=sk-x --set huaweiProjectId=project-x)
SOV=(--set cloudController.sovereignFQDN=sov.example.test --set cloudController.cloudAPIInsecureTLS=false
  --set cloudController.deploymentID=dep-1 --set cloudController.regionKey=hw-b-rtz-prod --set cloudController.primaryRegionKey=hw-a-rtz-prod)
on() {  # on <out> [helm flags]: switched on with a Sovereign's values, then the flags
  local out=$1
  shift
  helm template huawei-cloud-controller "$CHART" --namespace kube-system --set enabled=true "${ROUTEV[@]}" "${SOV[@]}" "$@" >"$out"
}
# The controller's image, given; CC adds the TLS value as a string.
CC0=(--set cloudController.image.repository=registry.example.test/catalyst-api --set cloudController.image.tag=abc1234)
DOOR="--deployment-id=dep-1 --region-key=hw-b-rtz-prod --primary-region-key=hw-a-rtz-prod"
CC=("${CC0[@]}" --set-string cloudController.cloudAPIInsecureTLS=false)
refused() {  # refused <message> [helm flags]
  local msg=$1
  shift
  ! on "$TMP/refused.yaml" "$@" 2>"$TMP/err" && grep -q -F -- "$msg" "$TMP/err"
}
# The route reconciler's objects: those with its component label.
RSEL='select(. != null and .metadata.labels["app.kubernetes.io/component"] == "vpc-podcidr-route-reconciler")'
of() { yq ea "$RSEL | select(.kind == \"$1\") | $2" "$3"; }
# cc <kind> <expression> <file>: the expression on the cloud controller's object of that kind
cc() { yq ea "select(.kind == \"$1\" and .metadata.name == \"cloud-controller\") | $2" "$3"; }
names() { yq ea '[select(. != null) | .kind + "/" + .metadata.name] | sort | join(" ")' "$1"; }
rnames() { yq ea "[$RSEL | .kind + \"/\" + .metadata.name] | sort | join(\" \")" "$1"; }
args() { cc Deployment '.spec.template.spec.containers[0].args | join(" ")' "$1"; }
ROUTE="ClusterRole/vpc-podcidr-route-reconciler ClusterRoleBinding/vpc-podcidr-route-reconciler ConfigMap/vpc-podcidr-route-reconciler-script Deployment/vpc-podcidr-route-reconciler Secret/vpc-podcidr-route-reconciler-credentials ServiceAccount/vpc-podcidr-route-reconciler"
BOTH="ClusterRole/cloud-controller ClusterRole/vpc-podcidr-route-reconciler ClusterRoleBinding/cloud-controller ClusterRoleBinding/vpc-podcidr-route-reconciler ConfigMap/vpc-podcidr-route-reconciler-script Deployment/cloud-controller Deployment/vpc-podcidr-route-reconciler Role/cloud-controller Role/cloud-controller-network-registry RoleBinding/cloud-controller RoleBinding/cloud-controller-network-registry Secret/vpc-podcidr-route-reconciler-credentials ServiceAccount/cloud-controller ServiceAccount/vpc-podcidr-route-reconciler"

echo "C  render"
helm template huawei-cloud-controller "$CHART" --namespace kube-system >"$TMP/default.yaml"
check "C1 the defaults render no document" test "$(yq ea '[select(. != null)] | length' "$TMP/default.yaml")" = 0
on "$TMP/on.yaml"
check "C2 switched on it renders the six objects of the route reconciler and the eight of the cloud controller, nothing else" \
  test "$(names "$TMP/on.yaml")" = "$BOTH"
check "C3 the route reconciler's names are those the objects had in bp-cilium" test "$(rnames "$TMP/on.yaml")" = "$ROUTE"
check "C4 every namespaced object is in kube-system but the network registry's Role and RoleBinding, in flux-system" \
  test "$(yq ea '[select(. != null and .kind != "ClusterRole" and .kind != "ClusterRoleBinding" and .metadata.name != "cloud-controller-network-registry") | .metadata.namespace] | unique | join(",")' "$TMP/on.yaml") $(yq ea '[select(.metadata.name == "cloud-controller-network-registry") | .metadata.namespace] | unique | join(",")' "$TMP/on.yaml")" = "kube-system flux-system"
check "C5 every object keeps one of the two component labels the kube-system network policy selects" \
  test "$(yq ea '[select(. != null) | .metadata.labels["app.kubernetes.io/component"]] | unique | join(",")' "$TMP/on.yaml")" = cloud-controller,vpc-podcidr-route-reconciler
check "C6 every object is labelled with this chart, none with bp-cilium" \
  test "$(yq ea '[select(. != null) | .metadata.labels["app.kubernetes.io/name"]] | unique | join(",")' "$TMP/on.yaml")" = bp-huawei-cloud-controller
check "C7 the Secret carries the five values given, unchanged" \
  test "$(of Secret '[.stringData.HW_AK, .stringData.HW_SK, .stringData.HW_PROJECT_ID, .stringData.HW_REGION, .stringData.HW_CLOUD] | join(" ")' "$TMP/on.yaml")" \
  = "ak-x sk-x project-x region-x cloud.example.test"
check "C8 the route reconciler's Deployment reads that Secret and runs as its ServiceAccount" \
  test "$(of Deployment '[.spec.template.spec.containers[0].envFrom[0].secretRef.name, .spec.template.spec.serviceAccountName] | join(" ")' "$TMP/on.yaml")" \
  = "vpc-podcidr-route-reconciler-credentials vpc-podcidr-route-reconciler"
check "C9 the route reconciler's Deployment's selector matches its Pod labels" \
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
check "C13 the values of the NodePort sweep render the objects of both templates and no Service" \
  test "$(names "$TMP/ci.yaml")" = "$BOTH"

echo "D  cloud controller"
helm template huawei-cloud-controller "$CHART" --namespace kube-system "${SOV[@]}" "${CC[@]}" >"$TMP/off.yaml"
check "D1 the controller's values alone, the chart switched off, render no document" \
  test "$(yq ea '[select(. != null)] | length' "$TMP/off.yaml")" = 0
on "$TMP/cc.yaml" "${CC[@]}"
check "D2 switched on it renders the eight objects of the controller beside the route reconciler's" \
  test "$(names "$TMP/cc.yaml")" = "$BOTH"
check "D3 the controller's objects carry its component label, the chart's name, and sit in kube-system but the network registry's, in flux-system" \
  test "$(yq ea '[select(.metadata.labels["app.kubernetes.io/component"] == "cloud-controller") | .kind + "/" + .metadata.name + "/" + .metadata.labels["app.kubernetes.io/name"] + "/" + (.metadata.namespace // "-")] | sort | join(" ")' "$TMP/cc.yaml")" \
  = "ClusterRole/cloud-controller/bp-huawei-cloud-controller/- ClusterRoleBinding/cloud-controller/bp-huawei-cloud-controller/- Deployment/cloud-controller/bp-huawei-cloud-controller/kube-system Role/cloud-controller-network-registry/bp-huawei-cloud-controller/flux-system Role/cloud-controller/bp-huawei-cloud-controller/kube-system RoleBinding/cloud-controller-network-registry/bp-huawei-cloud-controller/flux-system RoleBinding/cloud-controller/bp-huawei-cloud-controller/kube-system ServiceAccount/cloud-controller/bp-huawei-cloud-controller/kube-system"
check "D4 the arguments: the Huawei adapter, the domain, the three values that name the region's doors, the credential directory, the edge nodes, the TLS value, the default sweep false" \
  test "$(args "$TMP/cc.yaml")" \
  = "--provider=huawei --sovereign-fqdn=sov.example.test $DOOR --credentials-dir=/etc/catalyst/cloud-credentials --member-selector=catalyst.openova.io/node-role=edge --cloud-api-insecure-tls=false --sweep-peer-region-members=false"
check "D5 the image follows the values and the command is the binary of the catalyst-api image" \
  test "$(cc Deployment '.spec.template.spec.containers[0].image + " " + (.spec.template.spec.containers[0].command | join(" "))' "$TMP/cc.yaml")" \
  = "registry.example.test/catalyst-api:abc1234 /usr/local/bin/cloud-controller"
check "D6 the credential Secret is mounted read-only at the credential directory, each key under the adapter's name" \
  test "$(cc Deployment '(.spec.template.spec.volumes[] | select(.name == "cloud-credentials") | .secret | .secretName + " " + (.items | map(.key + "=" + .path) | join(","))) + " " + (.spec.template.spec.containers[0].volumeMounts[] | select(.name == "cloud-credentials") | .mountPath + " " + (.readOnly | tostring))' "$TMP/cc.yaml")" \
  = "vpc-podcidr-route-reconciler-credentials HW_AK=access_key,HW_SK=secret_key,HW_PROJECT_ID=project_id,HW_REGION=region,HW_CLOUD=cloud_api_domain /etc/catalyst/cloud-credentials true"
check "D7 every key the mount names is a key of that Secret" \
  test "$(of Secret '.stringData | keys | sort | join(",")' "$TMP/cc.yaml")" \
  = "$(cc Deployment '.spec.template.spec.volumes[0].secret.items | map(.key) | sort | join(",")' "$TMP/cc.yaml")"
check "D8 the pod knows its namespace, runs as the ServiceAccount, and its selector matches its labels" \
  test "$(cc Deployment '[(.spec.template.spec.containers[0].env[] | select(.name == "POD_NAMESPACE") | .valueFrom.fieldRef.fieldPath), .spec.template.spec.serviceAccountName, ((.spec.selector.matchLabels | to_entries | map(.key + "=" + .value) | join(",")) == (.spec.template.metadata.labels | to_entries | map(.key + "=" + .value) | join(",")) | tostring)] | join(" ")' "$TMP/cc.yaml")" \
  = "metadata.namespace cloud-controller true"
check "D9 one replica, no host network, no host port, no Service, no node port" \
  test "$(cc Deployment '[(.spec.replicas | tostring), (.spec.template.spec.hostNetwork // false | tostring), ([.spec.template.spec.containers[].ports[] | select(has("hostPort"))] | length | tostring)] | join(" ")' "$TMP/cc.yaml") $(yq ea '[select(.kind == "Service")] | length' "$TMP/cc.yaml") $(grep -c -i nodeport "$TMP/cc.yaml" || true)" \
  = "1 false 0 0 0"
check "D10 it runs as nobody on a read-only root, without privilege escalation or capabilities" \
  test "$(cc Deployment '[(.spec.template.spec.securityContext.runAsNonRoot | tostring), (.spec.template.spec.securityContext.runAsUser | tostring), (.spec.template.spec.containers[0].securityContext.readOnlyRootFilesystem | tostring), (.spec.template.spec.containers[0].securityContext.allowPrivilegeEscalation | tostring), (.spec.template.spec.containers[0].securityContext.capabilities.drop | join(","))] | join(" ")' "$TMP/cc.yaml")" \
  = "true 65534 true false ALL"
check "D11 the cluster rights are reading and watching the nodes, nothing else" \
  test "$(cc ClusterRole '[.rules[] | (.apiGroups | join("|")) + ":" + (.resources | join("|")) + ":" + (.verbs | join("|"))] | join(" ")' "$TMP/cc.yaml")" \
  = ":nodes:get|list|watch"
check "D12 the namespace rights: the Lease, the status ConfigMap and events, no CronJob and no Job" \
  test "$(cc Role '[.rules[] | (.apiGroups | join("|")) + ":" + (.resources | join("|")) + ":" + ((.resourceNames // []) | join("|")) + ":" + (.verbs | join("|"))] | join(" ")' "$TMP/cc.yaml")" \
  = "coordination.k8s.io:leases::create coordination.k8s.io:leases:cloud-controller:get|update :configmaps::create :configmaps:cloud-controller-status:get|update |events.k8s.io:events::create|patch"
check "D13 the bindings give those rights to the controller's ServiceAccount" \
  test "$(yq ea '[select((.kind == "RoleBinding" or .kind == "ClusterRoleBinding") and .metadata.name == "cloud-controller") | .kind + ">" + .roleRef.kind + "/" + .roleRef.name + ">" + (.subjects | map(.kind + "/" + .namespace + "/" + .name) | join(","))] | sort | join(" ")' "$TMP/cc.yaml")" \
  = "ClusterRoleBinding>ClusterRole/cloud-controller>ServiceAccount/kube-system/cloud-controller RoleBinding>Role/cloud-controller>ServiceAccount/kube-system/cloud-controller"
on "$TMP/route.yaml" "${CC[@]}" --set cloudController.routeCronJob=pod-routes --set-string cloudController.cloudAPIInsecureTLS=true \
  --set 'cloudController.memberSelector=catalyst.openova.io/node-role in (edge) #x'
check "D14 a route CronJob adds its argument and the rights to read it and create Jobs; the selector passes whole, ' #' included" \
  test "$(args "$TMP/route.yaml") | $(cc Role '[.rules[] | select(.apiGroups[0] == "batch") | (.resources | join("|")) + ":" + ((.resourceNames // []) | join("|")) + ":" + (.verbs | join("|"))] | join(" ")' "$TMP/route.yaml")" \
  = "--provider=huawei --sovereign-fqdn=sov.example.test $DOOR --credentials-dir=/etc/catalyst/cloud-credentials --member-selector=catalyst.openova.io/node-role in (edge) #x --cloud-api-insecure-tls=true --sweep-peer-region-members=false --route-cronjob=kube-system/pod-routes | cronjobs:pod-routes:get jobs::create"
on "$TMP/bool.yaml" "${CC0[@]}" --set cloudController.cloudAPIInsecureTLS=true
check "D15 a boolean TLS value is passed as its word" \
  test "$(cc Deployment '.spec.template.spec.containers[0].args[] | select(test("^--cloud-api-insecure-tls"))' "$TMP/bool.yaml")" = "--cloud-api-insecure-tls=true"
PIN=$(yq '.cloudController.image.repository + ":" + .cloudController.image.tag' "$CHART/values.yaml")
check "D16 the default image is the catalyst-api pin of values.yaml: the build's marked line, a short SHA" \
  test "$(cc Deployment '.spec.template.spec.containers[0].image' "$TMP/on.yaml") $(grep -c -E '^    tag: "[0-9a-f]{7,40}"  # catalyst-api pin$' "$CHART/values.yaml")" \
  = "$PIN 1"
check "D17 the pod names the pull secret ghcr-pull of the first-party registry" \
  test "$(cc Deployment '.spec.template.spec.imagePullSecrets | map(.name) | join(",")' "$TMP/on.yaml")" = ghcr-pull
on "$TMP/sweep.yaml" "${CC[@]}" --set cloudController.sweepPeerRegionMembers=true
check "D18 sweepPeerRegionMembers true passes --sweep-peer-region-members=true, the default false" \
  test "$(cc Deployment '.spec.template.spec.containers[0].args[] | select(test("^--sweep-peer-region-members"))' "$TMP/sweep.yaml") $(cc Deployment '.spec.template.spec.containers[0].args[] | select(test("^--sweep-peer-region-members"))' "$TMP/on.yaml") $(yq '.cloudController.sweepPeerRegionMembers' "$CHART/values.yaml")" \
  = "--sweep-peer-region-members=true --sweep-peer-region-members=false false"
check "D19 flux-system: the get of the ConfigMap sovereign-network-registry and nothing else, bound to the controller's ServiceAccount" \
  test "$(yq ea 'select(.kind == "Role" and .metadata.name == "cloud-controller-network-registry") | [.rules[] | (.apiGroups | join("|")) + ":" + (.resources | join("|")) + ":" + ((.resourceNames // []) | join("|")) + ":" + (.verbs | join("|"))] | join(" ")' "$TMP/cc.yaml") $(yq ea 'select(.kind == "RoleBinding" and .metadata.name == "cloud-controller-network-registry") | .roleRef.kind + "/" + .roleRef.name + ">" + (.subjects | map(.kind + "/" + .namespace + "/" + .name) | join(","))' "$TMP/cc.yaml")" \
  = ":configmaps:sovereign-network-registry:get Role/cloud-controller-network-registry>ServiceAccount/kube-system/cloud-controller"

echo "R  refusals"
check "R1 no cloud domain" refused "cloud is required" --set cloud=
check "R2 no region: the message names the Secret and the key the release reads it from" \
  refused "huaweiRegion is required (Secret flux-system/cloud-credentials key huawei-region" --set huaweiRegion=
check "R3 no access key" refused "huaweiAccessKey is required (Secret cloud-credentials key huawei-ak)" --set huaweiAccessKey=
check "R4 no secret key" refused "huaweiSecretKey is required (Secret cloud-credentials key huawei-sk)" --set huaweiSecretKey=
check "R5 no project" refused "huaweiProjectId is required (Secret cloud-credentials key huawei-project-id)" --set huaweiProjectId=
check "R6 the controller without a Sovereign domain" \
  refused "cloudController.sovereignFQDN is required (the release sets it from SOVEREIGN_FQDN)" "${CC[@]}" --set cloudController.sovereignFQDN=
check "R7 the controller without a TLS value" \
  refused "cloudController.cloudAPIInsecureTLS is required (the release sets it from CLOUD_API_INSECURE_TLS)" "${CC[@]}" --set-string cloudController.cloudAPIInsecureTLS=
check "R8 a TLS value that is no boolean" \
  refused 'cloudController.cloudAPIInsecureTLS must be "true" or "false", not "yes"' "${CC[@]}" --set-string cloudController.cloudAPIInsecureTLS=yes
check "R9 the controller without a deployment id" \
  refused "cloudController.deploymentID is required (the release sets it from SOVEREIGN_DEPLOYMENT_ID)" "${CC[@]}" --set cloudController.deploymentID=
check "R10 the controller without this region's key" \
  refused "cloudController.regionKey is required (the release sets it from SOVEREIGN_REGION_KEY)" "${CC[@]}" --set cloudController.regionKey=
check "R11 the controller without the primary region's key" \
  refused "cloudController.primaryRegionKey is required (the release sets it from SOVEREIGN_PRIMARY_REGION)" "${CC[@]}" --set cloudController.primaryRegionKey=
check "R12 the controller without an image tag" \
  refused "cloudController.image.tag is required (the build writes it: the # catalyst-api pin line of values.yaml)" --set cloudController.image.tag=
check "R13 the controller without an image repository" refused "cloudController.image.repository is required" --set cloudController.image.repository=
check "R15 a sweep value that is no boolean" \
  refused 'cloudController.sweepPeerRegionMembers must be true or false, not "yes"' "${CC[@]}" --set-string cloudController.sweepPeerRegionMembers=yes
helm template huawei-cloud-controller "$CHART" --namespace kube-system --set enabled=true "${ROUTEV[@]}" >"$TMP/route-only.yaml" 2>"$TMP/err" && ROUTEONLY=rendered || ROUTEONLY=refused
check "R14 switched on with the route reconciler's values alone: refused, the controller cannot be off" \
  test "$ROUTEONLY $(grep -c -F 'cloudController.sovereignFQDN is required' "$TMP/err" || true)" = "refused 1"

exit "$FAIL"
