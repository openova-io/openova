#!/usr/bin/env bash
# bp-system-upgrade-controller chart test: bash platform/system-upgrade-controller/chart/tests/render.sh <chart dir>
#
# C1 The defaults (no k3s version chosen) render the controller and no Plan.
# C2 A chosen version renders the two Plans of k3s: control plane first, one node
#    at a time and cordoned; the agents after them, drained. Only while a node
#    runs another version or a Plan exists: a first Plan drains every node once,
#    so a cluster whose every node is at the version gets none.
# C3 Both Plans carry the upgrade window on every day, in the time zone the kit
#    slot passes; the default window is 23:00 to 00:30.
# C4 The agent concurrency the kit slot passes as text is a number in the Plan.
# C5 The chart refuses a version that is not a k3s release, a concurrency below
#    one and a window without a day.
# C6 Every image comes through the Harbor proxy; the controller's images are
#    pinned, the upgrade image takes the Plan's version as its tag.
# C7 The controller: one replica, resource requests, the label of cilium's
#    mutual TLS, and the selector label the controller reads its name from.
# C8 The Plan CRD is the upstream one and every rendered Plan has its required
#    upgrade image; no Service and no NodePort; every object in the release
#    namespace.
set -euo pipefail
CHART=${1:?usage: render.sh <chart dir>}
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
FAIL=0
V=v1.31.4+k3s1
pass() { echo "  PASS  $1"; }
check() { if "${@:2}"; then pass "$1"; else echo "  FAIL  $1"; FAIL=1; fi; }
q() { yq ea "[$1] | .[]" "$2"; }   # q <expression> <render>: every result, one document read as one list
count() { yq ea "[select(.kind == \"$2\")] | length" "$1"; }
plans() { q "select(.kind == \"Plan\") | $1" "$2" | tr '\n' ' '; }   # plans <expression> <render>: one line, server first
render() {  # render <out> [helm flags]
  local out=$1
  shift
  helm template system-upgrade-controller "$CHART" --namespace kube-system "$@" >"$out" ||
    { echo "  FAIL  the chart renders with ${*:-the defaults}"; exit 1; }
}
refused() {  # refused <message> [helm flags]
  local msg=$1
  shift
  ! helm template system-upgrade-controller "$CHART" --namespace kube-system "$@" >/dev/null 2>"$TMP/err" &&
    grep -q -F -- "$msg" "$TMP/err"
}

echo "C  render"
render "$TMP/none.yaml"
check "C1 the defaults render the controller and no Plan" \
  test "$(count "$TMP/none.yaml" Deployment) $(count "$TMP/none.yaml" ConfigMap) $(count "$TMP/none.yaml" Plan)" = "1 1 0"

render "$TMP/one.yaml" --set "k3s.version=$V"
check "C2 a chosen version renders the Plans k3s-server and k3s-agent, both at that version" \
  test "$(plans '.metadata.name + "=" + .spec.version' "$TMP/one.yaml")" = "k3s-server=$V k3s-agent=$V "
check "C2 k3s-server: the control-plane nodes, one at a time, cordoned" \
  test "$(q 'select(.metadata.name == "k3s-server") | .spec | (.concurrency | tostring) + " " + (.cordon | tostring) + " " + (.nodeSelector.matchExpressions[0] | .key + " " + .operator + " " + (.values | join(",")))' "$TMP/one.yaml")" = \
  "1 true node-role.kubernetes.io/control-plane In true"
check "C2 k3s-agent: the other nodes, after the control plane (prepare k3s-server), drained" \
  test "$(q 'select(.metadata.name == "k3s-agent") | .spec | (.nodeSelector.matchExpressions[0] | .key + " " + .operator) + " " + (.prepare.args | join(" ")) + " " + (.drain.force | tostring) + " " + (.drain.skipWaitForDeleteTimeout | tostring)' "$TMP/one.yaml")" = \
  "node-role.kubernetes.io/control-plane DoesNotExist prepare k3s-server true 60"
check "C2 both Plans run as the chart's ServiceAccount, on every node whatever its taints" \
  test "$(plans '.spec.serviceAccountName + "/" + .spec.tolerations[0].operator' "$TMP/one.yaml")" = \
  "$(q 'select(.kind == "ServiceAccount") | .metadata.name' "$TMP/one.yaml")/Exists $(q 'select(.kind == "ServiceAccount") | .metadata.name' "$TMP/one.yaml")/Exists "

# The cluster reads of the gate, in a copy of the chart, read a fixture instead.
G="$TMP/gate"
cp -r "$CHART" "$G"
sed -i -e 's|lookup "v1" "Node" "" ""|dict "items" .Values.fixture.nodes|' \
  -e 's|lookup "upgrade.cattle.io/v1" "Plan" $.Release.Namespace .|index $.Values.fixture.plans .|' "$G/templates/_helpers.tpl"
nodes() { local s="" v; for v in "$@"; do s="$s${s:+,}{\"status\":{\"nodeInfo\":{\"kubeletVersion\":\"$v\"}}}"; done; echo "[$s]"; }
gate() {  # gate <nodes JSON> <existing Plans JSON>: how many Plans render, or the render's error
  if helm template system-upgrade-controller "$G" --namespace kube-system --set "k3s.version=$V" \
    --api-versions upgrade.cattle.io/v1/Plan --set-json "fixture.nodes=$1" --set-json "fixture.plans=$2" \
    >"$TMP/gate.yaml" 2>"$TMP/err"; then count "$TMP/gate.yaml" Plan; else cat "$TMP/err"; fi
}
check "C2 the fixture stands in for both cluster reads" test "$(grep -c 'lookup "' "$G/templates/_helpers.tpl" || true)" = 0
check "C2 every node already at the version and no Plan yet: no Plan, so no node is drained" \
  test "$(gate "$(nodes "$V" "$V")" '{}')" = 0
check "C2 one node at another version: both Plans" test "$(gate "$(nodes "$V" v1.30.6+k3s1)" '{}')" = 2
check "C2 a Plan already there: both Plans stay, every node at the version or not" \
  test "$(gate "$(nodes "$V" "$V")" '{"k3s-agent":{"kind":"Plan"}}')" = 2
check "C3 the default window: 23:00 to 00:30 UTC on all seven days, on both Plans" \
  test "$(plans '.spec.window | .startTime + "-" + .endTime + "/" + .timeZone + "/" + (.days | length | tostring)' "$TMP/one.yaml")" = \
  "23:00-00:30/UTC/7 23:00-00:30/UTC/7 "

render "$TMP/zone.yaml" --set "k3s.version=$V" --set k3s.window.timeZone=Asia/Muscat --set-string k3s.agentConcurrency=3
check "C3 the time zone the kit slot passes is the window's zone on both Plans" \
  test "$(plans '.spec.window.timeZone' "$TMP/zone.yaml")" = "Asia/Muscat Asia/Muscat "
check "C4 a concurrency passed as text is the number of agent nodes at once; the control plane stays at one" \
  test "$(plans '(.spec.concurrency | tag) + (.spec.concurrency | tostring)' "$TMP/zone.yaml")" = "!!int1 !!int3 "

check "C5 refuses a version that is not a k3s release" refused 'k3s.version must be a k3s release such as v1.31.4+k3s1, not "1.31.4"' \
  --set k3s.version=1.31.4
check "C5 refuses a release of another distribution" refused 'not "v1.31.4+rke2r1"' --set k3s.version=v1.31.4+rke2r1
check "C5 refuses a concurrency of zero" refused 'k3s.agentConcurrency must be a whole number of at least 1, not "0"' \
  --set "k3s.version=$V" --set k3s.agentConcurrency=0
check "C5 refuses a concurrency that is not a number" refused 'k3s.agentConcurrency must be a whole number of at least 1, not "many"' \
  --set "k3s.version=$V" --set-string k3s.agentConcurrency=many
check "C5 refuses a window without a day" refused 'k3s.window.days must name at least one day' \
  --set "k3s.version=$V" --set-json 'k3s.window.days=[]'

P='harbor.openova.io/proxy-dockerhub/rancher/'
check "C6 the controller image is the Harbor proxy's, pinned to v0.21.0" \
  test "$(q 'select(.kind == "Deployment") | .spec.template.spec.containers[0].image' "$TMP/one.yaml")" = "${P}system-upgrade-controller:v0.21.0"
check "C6 the image of the cordon and drain step is the Harbor proxy's, pinned" \
  test "$(q 'select(.kind == "ConfigMap") | .data.SYSTEM_UPGRADE_JOB_KUBECTL_IMAGE' "$TMP/one.yaml")" = "${P}kubectl:v1.30.3"
check "C6 the upgrade and prepare images are the Harbor proxy's k3s-upgrade, untagged: the version is the tag" \
  test "$(plans '.spec.upgrade.image' "$TMP/one.yaml")$(q 'select(.metadata.name == "k3s-agent") | .spec.prepare.image' "$TMP/one.yaml")" = \
  "${P}k3s-upgrade ${P}k3s-upgrade ${P}k3s-upgrade"

D='select(.kind == "Deployment") | .spec'
check "C7 one controller replica that rolls with Recreate" \
  test "$(q "$D"' | (.replicas | tostring) + " " + .strategy.type' "$TMP/one.yaml")" = "1 Recreate"
check "C7 the controller declares cpu and memory requests" \
  test "$(q "$D"' | .template.spec.containers[0].resources.requests | keys | sort | join(",")' "$TMP/one.yaml")" = cpu,memory
check "C7 the controller's pod carries the label of cilium's mutual TLS" \
  test "$(q "$D"'.template.metadata.labels["policy.cilium.io/enforced"]' "$TMP/one.yaml")" = true
check "C7 the controller reads its name from the selector label it is selected by" \
  test "$(q "$D"'.selector.matchLabels["upgrade.cattle.io/controller"]' "$TMP/one.yaml")" = system-upgrade-controller \
  -a "$(q "$D"'.template.metadata.labels["upgrade.cattle.io/controller"]' "$TMP/one.yaml")" = system-upgrade-controller \
  -a "$(q "$D"'.template.spec.containers[0].env[] | select(.name == "SYSTEM_UPGRADE_CONTROLLER_NAME") | .valueFrom.fieldRef.fieldPath' "$TMP/one.yaml")" = \
  "metadata.labels['upgrade.cattle.io/controller']"

check "C8 the chart's CRD is plans.upgrade.cattle.io, served at v1, with spec.upgrade required" \
  test "$(yq '.metadata.name + " " + (.spec.versions[0].name) + " " + (.spec.versions[0].served | tostring) + " " + (.spec.versions[0].schema.openAPIV3Schema.properties.spec.required | join(","))' "$CHART/crds/plan.yaml")" = \
  "plans.upgrade.cattle.io v1 true upgrade"
check "C8 every rendered Plan has the required upgrade image" \
  test "$(q 'select(.kind == "Plan" and .spec.upgrade.image != null)' "$TMP/one.yaml" | grep -c '^apiVersion:' || true)" = 2
check "C8 no Service and no NodePort" \
  test "$(count "$TMP/one.yaml" Service) $(grep -c -i -E 'type: *NodePort|nodePort:' "$TMP/one.yaml" || true)" = "0 0"
check "C8 every namespaced object is in the release namespace" \
  test "$(yq ea '[select(.metadata.namespace != null and .metadata.namespace != "kube-system")] | length' "$TMP/one.yaml")" = 0 \
  -a "$(yq ea '[select(.kind == "Plan" or .kind == "Deployment" or .kind == "ConfigMap" or .kind == "ServiceAccount" or .kind == "Role" or .kind == "RoleBinding") | select(.metadata.namespace == null)] | length' "$TMP/one.yaml")" = 0

if [ "$FAIL" -ne 0 ]; then
  echo "bp-system-upgrade-controller chart test: FAIL"
  exit 1
fi
echo "bp-system-upgrade-controller chart test: PASS"
