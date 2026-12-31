#!/usr/bin/env bash
# bp-system-upgrade-controller chart test: bash platform/system-upgrade-controller/chart/tests/render.sh <chart dir>
#
# C1 The defaults (no k3s version chosen) render the controller, the Plan
#    node-ssh-trust and no Plan of k3s.
# C2 A chosen version renders the two Plans of k3s: control plane first, one node
#    at a time and cordoned; the agents after them, drained. Only while a node
#    runs another version or a Plan exists: a first Plan drains every node once,
#    so a cluster whose every node is at the version gets none.
# C3 Both Plans carry the upgrade window on every day, in the time zone the kit
#    slot passes; the default window is 23:00 to 00:30.
# C4 The agent concurrency the kit slot passes as text is a number in the Plan.
# C5 The chart refuses a version that is not a k3s release, a concurrency below
#    one and a window without a day.
# C6 Every image of the controller and of the Plans of k3s comes through the
#    Harbor proxy; the controller's images are pinned, the upgrade image takes
#    the Plan's version as its tag.
# C7 The controller: one replica, resource requests, the label of cilium's
#    mutual TLS, and the selector label the controller reads its name from. Its
#    anti-affinity keeps a second controller off its node and no Pod of a Plan:
#    a region may have one control-plane node.
# C8 The Plan CRD is the upstream one and every rendered Plan has its required
#    upgrade image; no Service and no NodePort; every object in the release
#    namespace.
# C9 The Plan node-ssh-trust: every Linux node, one at a time, whatever its
#    taints, with no window, cordon or drain; it runs the subcommand
#    node-ssh-trust of the sovereign-ops image at its pin, with no shell, as root
#    in the node's root; its version is the channel's answer, the version of the
#    authority's key, and the pin counts besides, so that a new key and a new pin
#    each run it again; its own ServiceAccount may only read the ConfigMap of
#    the authority's keys; switched off it renders nothing; the chart refuses a
#    tag, a login, a principal or a channel that is not one.
# C10 The Plan api-admission-gate: absent by default; switched on it is one Plan
#    for the control-plane nodes, one at a time, at the image and pin of the Plan
#    node-ssh-trust, and its ServiceAccount may read the one policy, list and
#    patch Services in the namespace of the Gateways, and patch the one release.
# C11 The Plan node-packages: absent by default; with a version it is one Plan
#    for every Linux node whatever its taints, control-plane nodes included, one
#    node at a time, in the order check, drain, packages, as the account that may
#    drain; the check before the drain has no privilege; its window lies between
#    those of kured and k3s; the chart refuses a version that is no label value
#    and a window without a day; the kit slot reads the version from the key the
#    sovereign-admin may set.
# C12 The Plan etcd-snapshot-key: absent by default; switched on it is one Plan for
#    the control-plane nodes, one at a time, with no window, cordon or drain, at the
#    image and pin of the Plan node-ssh-trust; its version is the channel's answer
#    and the pin counts besides; it dials the store over TLS at every stage; its
#    ServiceAccount may read and mark Nodes and request a token of itself, and
#    nothing else; no Secret object is rendered or named.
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
plans() { q "select(.kind == \"Plan\" and (.metadata.name | test(\"^k3s-\"))) | $1" "$2" | tr '\n' ' '; }   # plans <expression> <render>: the Plans of k3s, one line, server first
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
check "C1 the defaults render the controller, the Plan node-ssh-trust and no Plan of k3s" \
  test "$(count "$TMP/none.yaml" Deployment) $(count "$TMP/none.yaml" ConfigMap) $(q 'select(.kind == "Plan") | .metadata.name' "$TMP/none.yaml" | tr '\n' ' ')" = \
  "1 1 node-ssh-trust "

render "$TMP/one.yaml" --set "k3s.version=$V"
check "C2 a chosen version renders the Plans k3s-server and k3s-agent, both at that version" \
  test "$(plans '.metadata.name + "=" + .spec.version' "$TMP/one.yaml")" = "k3s-server=$V k3s-agent=$V "
check "C2 k3s-server: the control-plane nodes, one at a time, cordoned" \
  test "$(q 'select(.metadata.name == "k3s-server") | .spec | (.concurrency | tostring) + " " + (.cordon | tostring) + " " + (.nodeSelector.matchExpressions[0] | .key + " " + .operator + " " + (.values | join(",")))' "$TMP/one.yaml")" = \
  "1 true node-role.kubernetes.io/control-plane In true"
check "C2 k3s-agent: the other nodes, after the control plane (prepare k3s-server), drained" \
  test "$(q 'select(.metadata.name == "k3s-agent") | .spec | (.nodeSelector.matchExpressions[0] | .key + " " + .operator) + " " + (.prepare.args | join(" ")) + " " + (.drain.force | tostring) + " " + (.drain.skipWaitForDeleteTimeout | tostring)' "$TMP/one.yaml")" = \
  "node-role.kubernetes.io/control-plane DoesNotExist prepare k3s-server true 60"
CSA=$(q 'select(.kind == "Deployment") | .spec.template.spec.serviceAccountName' "$TMP/one.yaml")
check "C2 both Plans run as the controller's ServiceAccount, on every node whatever its taints" \
  test "$(plans '.spec.serviceAccountName + "/" + .spec.tolerations[0].operator' "$TMP/one.yaml")" = "$CSA/Exists $CSA/Exists " \
  -a "$(q "select(.kind == \"ServiceAccount\" and .metadata.name == \"$CSA\") | .metadata.name" "$TMP/one.yaml")" = system-upgrade

# The cluster reads of the gate, in a copy of the chart, read a fixture instead.
G="$TMP/gate"
cp -r "$CHART" "$G"
sed -i -e 's|lookup "v1" "Node" "" ""|dict "items" .Values.fixture.nodes|' \
  -e 's|lookup "upgrade.cattle.io/v1" "Plan" $.Release.Namespace .|index $.Values.fixture.plans .|' "$G/templates/_helpers.tpl"
nodes() { local s="" v; for v in "$@"; do s="$s${s:+,}{\"status\":{\"nodeInfo\":{\"kubeletVersion\":\"$v\"}}}"; done; echo "[$s]"; }
gate() {  # gate <nodes JSON> <existing Plans JSON>: how many Plans of k3s render, or the render's error
  if helm template system-upgrade-controller "$G" --namespace kube-system --set "k3s.version=$V" \
    --api-versions upgrade.cattle.io/v1/Plan --set-json "fixture.nodes=$1" --set-json "fixture.plans=$2" \
    >"$TMP/gate.yaml" 2>"$TMP/err"; then yq ea '[select(.kind == "Plan" and (.metadata.name | test("^k3s-")))] | length' "$TMP/gate.yaml"; else cat "$TMP/err"; fi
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

# The controller (v0.21.0, pkg/upgrade/job/job.go) puts on the Pod of a Plan's Job
# its own labels, of which upgrade.cattle.io/controller has the value of its own
# Pod, and every label of the Plan whose key has no "cattle.io/". A required
# anti-affinity also keeps away the Pods that come after the one that declares it.
render "$TMP/all.yaml" --set "k3s.version=$V" --set gatewayAdmission.enabled=true
yq ea -o=json '[.]' "$TMP/all.yaml" >"$TMP/all.json"
affinity() {  # affinity <jq expression>: evaluated over the objects of all.json
  jq -r '
    def holds($l): . as $e | ($l | has($e.key)) as $has |
      if .operator == "In" then $has and (.values | index($l[$e.key])) != null
      elif .operator == "NotIn" then ($has and (.values | index($l[$e.key])) != null) | not
      elif .operator == "Exists" then $has
      elif .operator == "DoesNotExist" then ($has | not)
      else error("unknown operator \(.operator)") end;
    def matches($l): (.labelSelector.matchLabels // {} | to_entries | all(.value == $l[.key]))
      and (.labelSelector.matchExpressions // [] | all(holds($l)));
    def terms: [.[] | select(.spec.template.spec?) | .metadata.name as $w | .spec.template as $t |
      $t.spec.affinity.podAntiAffinity.requiredDuringSchedulingIgnoredDuringExecution // [] | .[] |
      {workload: $w, own: $t.metadata.labels, term: .}];
    def planpods: [.[] | select(.kind == "Plan") | . as $p | {plan: .metadata.name, labels: ({
        "upgrade.cattle.io/controller": "system-upgrade-controller",
        "upgrade.cattle.io/exclusive": (.spec.exclusive // false | tostring),
        "upgrade.cattle.io/node": "node-1",
        "upgrade.cattle.io/plan": .metadata.name,
        "upgrade.cattle.io/version": (.spec.version // "from-the-channel"),
        "plan.upgrade.cattle.io/\($p.metadata.name)": "hash"
      } + (.metadata.labels // {} | with_entries(select(.key | contains("cattle.io/") | not))))}];
    '"$1" "$TMP/all.json"
}
check "C7 the four Plans and the controller's one required anti-affinity are what the next check reads" \
  test "$(affinity '[planpods[].plan] | sort | join(" ")') $(affinity '[terms[].workload] | join(" ")')" = \
  "api-admission-gate k3s-agent k3s-server node-ssh-trust system-upgrade-controller"
KEPT_OFF=$(affinity 'terms as $t | planpods[] | . as $p | $t[] | select(.term | matches($p.labels)) | "\($p.plan) (kept off the node of \(.workload))"')
[ -z "$KEPT_OFF" ] || echo "$KEPT_OFF"
check "C7 no required anti-affinity of the chart keeps the Pod of a Plan off the controller's node" test -z "$KEPT_OFF"
check "C7 the controller's anti-affinity still keeps a second controller off its node" \
  test "$(affinity 'terms[] | select(.workload == "system-upgrade-controller") | .own as $own | .term | "\(matches($own)) \(.topologyKey)"')" = "true kubernetes.io/hostname"

check "C8 the chart's CRD is plans.upgrade.cattle.io, served at v1, with spec.upgrade required" \
  test "$(yq '.metadata.name + " " + (.spec.versions[0].name) + " " + (.spec.versions[0].served | tostring) + " " + (.spec.versions[0].schema.openAPIV3Schema.properties.spec.required | join(","))' "$CHART/crds/plan.yaml")" = \
  "plans.upgrade.cattle.io v1 true upgrade"
check "C8 every rendered Plan has the required upgrade image" \
  test "$(q 'select(.kind == "Plan" and .spec.upgrade.image != null)' "$TMP/one.yaml" | grep -c '^apiVersion:' || true)" = 3 \
  -a "$(count "$TMP/one.yaml" Plan)" = 3
check "C8 no Service and no NodePort" \
  test "$(count "$TMP/one.yaml" Service) $(grep -c -i -E 'type: *NodePort|nodePort:' "$TMP/one.yaml" || true)" = "0 0"
check "C8 every namespaced object is in the release namespace" \
  test "$(yq ea '[select(.metadata.namespace != null and .metadata.namespace != "kube-system")] | length' "$TMP/one.yaml")" = 0 \
  -a "$(yq ea '[select(.kind == "Plan" or .kind == "Deployment" or .kind == "ConfigMap" or .kind == "ServiceAccount" or .kind == "Role" or .kind == "RoleBinding") | select(.metadata.namespace == null)] | length' "$TMP/one.yaml")" = 0

N='select(.kind == "Plan" and .metadata.name == "node-ssh-trust") | .spec'
check "C9 node-ssh-trust: every Linux node, one at a time, whatever its taints" \
  test "$(q "$N"' | (.concurrency | tostring) + " " + (.nodeSelector.matchExpressions | length | tostring) + " " + (.nodeSelector.matchExpressions[0] | .key + " " + .operator + " " + (.values | join(","))) + " " + (.tolerations | length | tostring) + " " + .tolerations[0].operator' "$TMP/one.yaml")" = \
  "1 1 kubernetes.io/os In linux 1 Exists"
check "C9 node-ssh-trust: no window, no cordon, no drain and no prepare step" \
  test "$(q "$N"' | (has("window") | tostring) + " " + (has("cordon") | tostring) + " " + (has("drain") | tostring) + " " + (has("prepare") | tostring)' "$TMP/one.yaml")" = \
  "false false false false"
check "C9 node-ssh-trust runs the subcommand with its flags, through the image's entrypoint: no command, no shell" \
  test "$(q "$N"' | .upgrade | ((has("command") | tostring) + " " + (.args | join(" ")))' "$TMP/one.yaml")" = \
  "false node-ssh-trust --host /host --login catalyst --principal acc.guacamole.catalyst --namespace catalyst-infra --name machine-access"
check "C9 node-ssh-trust runs the sovereign-ops image at the one pinned line the build moves" \
  test "$(q "$N"'.upgrade.image' "$TMP/one.yaml")" = "ghcr.io/openova-io/openova/sovereign-ops:$(yq '.nodeSSHTrust.image.tag' "$CHART/values.yaml")" \
  -a "$(grep -c '^    tag: "[0-9a-f]\{7,40\}"  # sovereign-ops pin$' "$CHART/values.yaml" || true)" = 1
check "C9 node-ssh-trust runs again for a new key: no fixed version, the channel answers with the key's" \
  test "$(q "$N"' | (has("version") | tostring) + " " + .channel' "$TMP/one.yaml")" = \
  "false http://machine-controller-inventory.machine-ops.svc:8082/channels/machine-access"
check "C9 node-ssh-trust runs again for a new pin: the image is part of what the controller compares" \
  test "$(q 'select(.kind == "Plan" and .metadata.name == "node-ssh-trust") | .metadata.annotations["upgrade.cattle.io/digest"]' "$TMP/one.yaml")" = spec.upgrade.image
check "C9 node-ssh-trust pulls with the ghcr-pull Secret the reflector mirrors into the namespace" \
  test "$(q "$N"'.imagePullSecrets[].name' "$TMP/one.yaml")" = ghcr-pull
check "C9 node-ssh-trust runs as root with every capability, on a read-only image" \
  test "$(q "$N"'.upgrade.securityContext | (.privileged | tostring) + " " + (.runAsNonRoot | tostring) + " " + (.runAsUser | tostring) + " " + (.runAsGroup | tostring) + " " + (.readOnlyRootFilesystem | tostring)' "$TMP/one.yaml")" = \
  "true false 0 0 true"
check "C9 node-ssh-trust runs as its own ServiceAccount, not the controller's" \
  test "$(q "$N"'.serviceAccountName' "$TMP/one.yaml")" = node-ssh-trust \
  -a "$(q 'select(.kind == "ServiceAccount" and .metadata.name == "node-ssh-trust") | .metadata.namespace' "$TMP/one.yaml")" = kube-system
check "C9 its ServiceAccount may only get the ConfigMap machine-access, and only it holds that grant" \
  test "$(q 'select(.kind == "ClusterRole" and .metadata.name == "system-upgrade-node-ssh-trust") | .rules | (length | tostring) + " " + (.[0] | (.apiGroups | join(",")) + "/" + (.resources | join(",")) + "/" + (.resourceNames | join(",")) + "/" + (.verbs | join(",")))' "$TMP/one.yaml")" = \
  "1 /configmaps/machine-access/get" \
  -a "$(q 'select(.kind == "ClusterRoleBinding" and .roleRef.name == "system-upgrade-node-ssh-trust") | .roleRef.kind + " " + (.subjects | length | tostring) + " " + (.subjects[0] | .kind + "/" + .name + "/" + .namespace)' "$TMP/one.yaml")" = \
  "ClusterRole 1 ServiceAccount/node-ssh-trust/kube-system" \
  -a "$(q 'select((.kind == "ClusterRoleBinding" or .kind == "RoleBinding") and .metadata.name != "system-upgrade-node-ssh-trust") | .subjects[] | select(.name == "node-ssh-trust") | .name' "$TMP/one.yaml")" = ""

render "$TMP/off.yaml" --set "k3s.version=$V" --set nodeSSHTrust.enabled=false
check "C9 switched off, the chart renders no node-ssh-trust Plan, ServiceAccount or grant" \
  test "$(grep -c 'node-ssh-trust' "$TMP/off.yaml" || true) $(plans '.metadata.name' "$TMP/off.yaml")" = "0 k3s-server k3s-agent "

check "C9 refuses a tag that is not a short SHA" refused 'nodeSSHTrust.image.tag must be the short SHA of a sovereign-ops image, not "latest"' \
  --set nodeSSHTrust.image.tag=latest
check "C9 refuses a login that is not a login name" refused 'nodeSSHTrust.login must be a login name of the node, not "../root"' \
  --set nodeSSHTrust.login=../root
check "C9 refuses a principal that is not one" refused 'nodeSSHTrust.principal must be one principal of a certificate, not "a,b"' \
  --set-string 'nodeSSHTrust.principal=a\,b'
check "C9 refuses a ConfigMap without a name" refused "nodeSSHTrust.configMap must name the namespace and the name of the ConfigMap of the authority's keys" \
  --set nodeSSHTrust.configMap.name=
check "C9 refuses a channel that is no address" refused 'nodeSSHTrust.channel must be the address that answers with the version of the authority' \
  --set nodeSSHTrust.channel=machine-access

check "C10 the defaults render no Plan api-admission-gate" \
  test "$(grep -c 'api-admission-gate' "$TMP/none.yaml" || true)" = 0
render "$TMP/admission.yaml" --set gatewayAdmission.enabled=true
AG='select(.kind == "Plan" and .metadata.name == "api-admission-gate") | .spec'
check "C10 the control-plane nodes, one at a time" \
  test "$(q "$AG"' | (.concurrency | tostring) + " " + (.nodeSelector.matchExpressions[0] | .key + " " + .operator + " " + (.values | join(",")))' "$TMP/admission.yaml")" = \
  "1 node-role.kubernetes.io/control-plane In true"
check "C10 it runs the subcommand on the policy, the release and the namespace" \
  test "$(q "$AG"' | .upgrade.args | join(" ")' "$TMP/admission.yaml")" = \
  "api-admission-gate --host /host --policy gateway-service-without-node-ports --release flux-system/bp-cilium --namespace kube-system"
check "C10 the image and the pin of the Plan node-ssh-trust" \
  test "$(q "$AG"' | .upgrade.image + ":" + .version' "$TMP/admission.yaml")" = \
  "$(q 'select(.kind == "Plan" and .metadata.name == "node-ssh-trust") | .spec.upgrade.image' "$TMP/admission.yaml")"
check "C10 its rights: Services in the namespace of the Gateways, the one release, the API servers' addresses, the one policy" \
  test "$(q 'select((.kind == "Role" or .kind == "ClusterRole") and (.metadata.name | test("api-admission-gate$"))) | .rules[] | (.resources | join(",")) + ":" + ((.resourceNames // []) | join(",")) + ":" + (.verbs | join(","))' "$TMP/admission.yaml" | sort | tr '\n' ' ')" = \
  "endpointslices::list helmreleases:bp-cilium:patch mutatingadmissionpolicies:gateway-service-without-node-ports:get services::list,patch "

NP='select(.kind == "Plan" and .metadata.name == "node-packages") | .spec'
render "$TMP/packages.yaml" --set-string nodePackages.version=2026-12-28
check "C11 no Plan node-packages by default" \
  test -z "$(q "$NP" "$TMP/none.yaml")"
check "C11 one node at a time, every Linux node, control-plane nodes included" \
  test "$(q "$NP"' | (.concurrency | tostring) + " " + (.nodeSelector | to_json(0)) + " " + (.tolerations | to_json(0))' "$TMP/packages.yaml" | tr -d '\n')" = \
  '1 {"matchExpressions":[{"key":"kubernetes.io/os","operator":"In","values":["linux"]}]} [{"operator":"Exists"}]'
LOOK="--days monday,tuesday,wednesday,thursday,friday,saturday,sunday --from 05:30 --to 22:00 --zone UTC --finish 3600s"
OTHER="--days su,mo --from 06:00 --to 21:00 --zone Asia/Tokyo --finish 1800s"
render "$TMP/other-window.yaml" --set-string nodePackages.version=1 --set-json 'nodePackages.window={"days":["su","mo"],"startTime":"06:00","endTime":"21:00","timeZone":"Asia/Tokyo"}' --set nodePackages.jobActiveDeadlineSeconds=1800
check "C11 the order: the check, then the drain, then the packages in the node's root" \
  test "$(q "$NP"' | (.prepare.args | join(" ")) + "; " + (.drain.force | tostring) + " " + .drain.timeout + "; " + (.upgrade.args | join(" "))' "$TMP/packages.yaml")" = \
  "node-packages --check $LOOK; true 10m; node-packages --host /host $LOOK"
check "C11 both steps judge the Plan's own window, whatever its values" \
  test "$(q "$NP"' | (.prepare.args | .[2:] | join(" ")) + "; " + (.upgrade.args | .[3:] | join(" ")) + "; " + (.window.days | join(",")) + " " + .window.startTime + " " + .window.endTime + " " + .window.timeZone + " " + (.jobActiveDeadlineSecs | tostring)' "$TMP/other-window.yaml")" = \
  "$OTHER; $OTHER; su,mo 06:00 21:00 Asia/Tokyo 1800"
# has(), not `//`: the yq of the release workflow (v4.44.3) lets the alternative fire for every document `select` dropped.
check "C11 no step runs a shell, and the drain is the one way the node is cordoned" \
  test "$(q "$NP"' | (.prepare | has("command") | tostring) + " " + (.upgrade | has("command") | tostring) + " " + (has("cordon") | tostring)' "$TMP/packages.yaml")" = "false false false"
check "C11 both steps run the image of the Plan node-ssh-trust at its pin" \
  test "$(q "$NP"' | .prepare.image + " " + .upgrade.image' "$TMP/packages.yaml")" = \
  "$(q 'select(.kind == "Plan" and .metadata.name == "node-ssh-trust") | .spec | .upgrade.image + " " + .upgrade.image' "$TMP/packages.yaml")"
check "C11 the account that drains, the version, the window and the deadline" \
  test "$(q "$NP"' | .serviceAccountName + " " + .version + " " + (.window.days | length | tostring) + " " + .window.startTime + "-" + .window.endTime + " " + .window.timeZone + " " + (.jobActiveDeadlineSecs | tostring)' "$TMP/packages.yaml")" = \
  "system-upgrade 2026-12-28 7 05:30-22:00 UTC 3600"
check "C11 the check has no privilege, the packages have it" \
  test "$(q "$NP"' | (.prepare.securityContext.privileged | tostring) + " " + (.prepare.securityContext.capabilities.drop | join(",")) + " " + (.upgrade.securityContext.privileged | tostring)' "$TMP/packages.yaml")" = \
  "false ALL true"
check "C11 refuses a version that is no label value" \
  refused "nodePackages.version must be a short name" --set-string 'nodePackages.version=a b'
check "C11 refuses a time the program cannot read" \
  refused "a time is HH:MM" --set-string nodePackages.version=1 --set-string nodePackages.window.endTime=10pm
check "C11 refuses a window without a time zone" \
  refused "nodePackages.window.timeZone must name" --set-string nodePackages.version=1 --set-string nodePackages.window.timeZone=
check "C11 refuses a window without a day" \
  refused "nodePackages.window.days must name a day" --set-string nodePackages.version=1 --set-json 'nodePackages.window.days=[]'
REPO=$(cd "$CHART/../../.." && pwd)
check "C11 the kit slot reads the version from NODE_PACKAGES_VERSION, empty by default" \
  test "$(yq 'select(.kind == "HelmRelease") | .spec.values.nodePackages.version' "$REPO/clusters/_template/bootstrap-kit/04a-bp-system-upgrade-controller.yaml")" = '${NODE_PACKAGES_VERSION:=}'
check "C11 the sovereign-admin may set that key" \
  grep -q -x NODE_PACKAGES_VERSION "$REPO/docs/contracts/c5-kit-keys-settable.txt"
check "C12 the defaults render no Plan etcd-snapshot-key" \
  test "$(grep -c 'etcd-snapshot-key' "$TMP/none.yaml" || true)" = 0
render "$TMP/key.yaml" --set etcdSnapshotKey.enabled=true --set global.openbaoListenerStage=both-clients-plain
EK='select(.kind == "Plan" and .metadata.name == "etcd-snapshot-key") | .spec'
check "C12 the control-plane nodes, one at a time, whatever their taints: no window, cordon, drain or prepare step" \
  test "$(q "$EK"' | (.concurrency | tostring) + " " + (.nodeSelector.matchExpressions | length | tostring) + " " + (.nodeSelector.matchExpressions[0] | .key + " " + .operator + " " + (.values | join(","))) + " " + .tolerations[0].operator + " " + ([has("window"), has("cordon"), has("drain"), has("prepare")] | map(tostring) | join(","))' "$TMP/key.yaml")" = \
  "1 1 node-role.kubernetes.io/control-plane In true Exists false,false,false,false"
check "C12 it runs the subcommand on its node and the store's TLS listener at the plain stage of the clients too, through the image's entrypoint" \
  test "$(q "$EK"' | .upgrade | (has("command") | tostring) + " " + (.args | join(" "))' "$TMP/key.yaml")" = \
  'false etcd-snapshot-key --host /host --node $(SYSTEM_UPGRADE_NODE_NAME) --store https://openbao.openbao.svc.cluster.local:8202 --namespace kube-system --account etcd-snapshot-key'
check "C12 no plain address of the store, and the published authority, which may be missing" \
  test "$(q "$EK"' | .upgrade | .args[6] + " " + (.envs[] | .name + "=" + (.valueFrom.configMapKeyRef | .name + "/" + .key + "/" + (.optional | tostring)))' "$TMP/key.yaml") $(grep -c ':8200' "$TMP/key.yaml" || true)" = \
  "https://openbao.openbao.svc.cluster.local:8202 OPENBAO_CA=openbao-listener-ca/ca.crt/true 0"
check "C12 it runs again for a new pair, a way back and a new pin: no fixed version, and the image counts" \
  test "$(q "$EK"' | (has("version") | tostring) + " " + .channel' "$TMP/key.yaml") $(q 'select(.kind == "Plan" and .metadata.name == "etcd-snapshot-key") | .metadata.annotations["upgrade.cattle.io/digest"]' "$TMP/key.yaml")" = \
  "false http://machine-controller-inventory.machine-ops.svc:8082/channels/etcd-snapshot-key spec.upgrade.image"
check "C12 the image, the pin and the security context of the Plan node-ssh-trust" \
  test "$(q "$EK"' | .upgrade | .image + " " + (.securityContext | to_json(0))' "$TMP/key.yaml")" = "$(q "$N"' | .upgrade | .image + " " + (.securityContext | to_json(0))' "$TMP/key.yaml")"
check "C12 its Job is repeated for six hours: the controller starts no other one after the deadline" \
  test "$(q "$EK"' | .jobActiveDeadlineSecs' "$TMP/key.yaml")" = 21600
check "C12 its rights: read and mark Nodes, a token of its own ServiceAccount, nothing else" \
  test "$(q 'select((.kind == "Role" or .kind == "ClusterRole") and (.metadata.name | test("etcd-snapshot-key$"))) | .kind + ":" + (.rules[] | (.resources | join(",")) + ":" + ((.resourceNames // []) | join(",")) + ":" + (.verbs | join(",")))' "$TMP/key.yaml" | sort | tr '\n' ' ')" = \
  "ClusterRole:nodes::get,patch Role:serviceaccounts/token:etcd-snapshot-key:create " \
  -a "$(q 'select(.kind == "ClusterRoleBinding" or .kind == "RoleBinding") | .roleRef.kind + "/" + .roleRef.name + " " + (.subjects[] | select(.name == "etcd-snapshot-key") | .namespace)' "$TMP/key.yaml" | grep -c 'etcd-snapshot-key kube-system$' || true)" = 2
check "C12 no Secret object" \
  test "$(grep -cE '^kind: Secret$|secretKeyRef|secretRef' "$TMP/key.yaml" || true)" = 0
check "C12 refuses a channel that is no address" refused 'etcdSnapshotKey.channel must be the address that answers with the version of the key pair' \
  --set etcdSnapshotKey.enabled=true --set etcdSnapshotKey.channel=etcd-snapshot-key

if [ "$FAIL" -ne 0 ]; then
  echo "bp-system-upgrade-controller chart test: FAIL"
  exit 1
fi
echo "bp-system-upgrade-controller chart test: PASS"
