#!/usr/bin/env bash
# node-roll.sh - the node roll of csi-evs-node (CLD-167): each node Pod that
# runs an older template is replaced on its own node, one node at a time: at
# once when the Pod and the template both carry csi.openova.io/stage-mount=host,
# otherwise at that node's drain; every such Pod is reported.
#
# A. The render. The objects of the roll render with the chart enabled and only
#    then; the script the Deployment runs is files/node-roll.sh (the ConfigMap
#    holds it, the checksum annotation is its sha256); the script's DaemonSet,
#    driver and namespace are those of the render; its RBAC is exactly the
#    rules below; the image honours global.imageRegistry; csi-evs-node updates
#    OnDelete, its plugin mounts the host's kubelet folder (kubeletDir) with
#    Bidirectional propagation, its template carries the stage-mount label and
#    no Secret is mounted through subPath.
# B. The decisions. The script taken from the render runs one pass against a
#    stand-in kubectl that answers from API-shaped fixtures (Nodes, Pods,
#    ControllerRevisions, VolumeAttachments, the DaemonSet, the report) and
#    records every write. Each case compares the Pod deleted, the report's keys
#    and the Events with the values it names.
# C. The watch. A watch that closes within MIN_WATCH ends the script with exit
#    1 after one pass per event, and the other watch is stopped.
# It cannot prove what only a node shows: that the kubelet detaches and the
# DaemonSet creates the replacement.
#
# Usage:
#   bash node-roll.sh           the chart above this file
#   bash node-roll.sh <chart>   that chart directory
#
# Exit code: 0 pass; 1 a render failed or a value differs.
# Needs helm, yq (mikefarah v4), jq, mkfifo and a POSIX sh.
set -euo pipefail
export LC_ALL=C

CHART="${1:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}"
TAG="[node-roll]"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
NS=huawei-evs-csi
rc=0

ok() { echo "$TAG PASS $1"; }
bad() { echo "$TAG FAIL $1"; rc=1; }
# same <label> <got> <want>
same() {
  if [ "$2" = "$3" ]; then ok "$1"; else bad "$1: got '$2', want '$3'"; fi
}

render() {
  if ! helm template huawei-evs-csi "$CHART" --namespace "$NS" "$@" > "$TMP/render.yaml" 2> "$TMP/err"; then
    cat "$TMP/err"
    echo "$TAG FAIL: the chart does not render with $*"
    exit 1
  fi
}
# q <expression>: the expression on the documents of the last render, one line.
q() { yq ea -N "$1" "$TMP/render.yaml"; }
# yq joins strings over every document of its context at once, so a string is
# built from one document only; the kinds and the names are paired by order.
roll_objects() {
  q '[select(.metadata.name == "csi-evs-node-roll*")] | .[] | .kind' > "$TMP/kinds"
  q '[select(.metadata.name == "csi-evs-node-roll*")] | .[] | .metadata.name' > "$TMP/names"
  paste -d/ "$TMP/kinds" "$TMP/names" | sort | tr '\n' ' ' | sed 's/ $//'
}
dep() { q "[select(.kind == \"Deployment\" and .metadata.name == \"csi-evs-node-roll\")] | .[0] | $1"; }
envv() { dep ".spec.template.spec.containers[0].env[] | select(.name == \"$1\") | .value"; }

echo "== A. the render =="
render
same "default render: no object of the roll" "$(roll_objects)" ""
render --set enabled=true --set nodeRoll.enabled=false
same "nodeRoll.enabled=false: no object of the roll" "$(roll_objects)" ""
render --set enabled=true
same "enabled: the objects of the roll" "$(roll_objects)" \
  "ClusterRole/csi-evs-node-roll ClusterRoleBinding/csi-evs-node-roll ConfigMap/csi-evs-node-roll-script Deployment/csi-evs-node-roll Role/csi-evs-node-roll RoleBinding/csi-evs-node-roll ServiceAccount/csi-evs-node-roll"

ds_name="$(q '[select(.kind == "DaemonSet" and .spec.template.metadata.labels["app.kubernetes.io/component"] == "node")] | .[0] | .metadata.name')"
same "the script's DaemonSet is the node DaemonSet of the render" "$(envv DAEMONSET)" "$ds_name"
same "the node DaemonSet updates OnDelete" "$(q "[select(.kind == \"DaemonSet\" and .metadata.name == \"$ds_name\")] | .[0] | .spec.updateStrategy.type")" "OnDelete"
same "the script's driver is the CSIDriver of the render" "$(envv DRIVER)" "$(q '[select(.kind == "CSIDriver")] | .[0] | .metadata.name')"
same "the script's namespace is the release namespace" "$(envv NAMESPACE)" "$NS"
same "the report the script writes is the ConfigMap the Role lets it patch" "$(envv STATUS_CONFIGMAP)" \
  "$(q '[select(.kind == "Role" and .metadata.name == "csi-evs-node-roll")] | .[0] | .rules[] | select(.resources[0] == "configmaps" and .verbs[0] == "get") | .resourceNames[0]')"
same "one replica, Recreate" "$(dep '.spec.replicas') $(dep '.spec.strategy.type')" "1 Recreate"
same "the container runs /scripts/node-roll.sh" "$(dep '.spec.template.spec.containers[0].command | join(" ")')" "/bin/sh /scripts/node-roll.sh"
vol="$(dep '.spec.template.spec.containers[0].volumeMounts[] | select(.mountPath == "/scripts") | .name')"
same "/scripts is the ConfigMap csi-evs-node-roll-script" \
  "$(dep ".spec.template.spec.volumes[] | select(.name == \"$vol\") | .configMap.name")" "csi-evs-node-roll-script"
same "the checksum annotation is the sha256 of files/node-roll.sh" \
  "$(dep '.spec.template.metadata.annotations["checksum/node-roll"]')" "$(sha256sum "$CHART/files/node-roll.sh" | cut -d' ' -f1)"
q '[select(.kind == "ConfigMap" and .metadata.name == "csi-evs-node-roll-script")] | .[0] | .data["node-roll.sh"]' > "$TMP/node-roll.sh"
# yq ends the value it prints with one newline of its own.
{ cat "$CHART/files/node-roll.sh"; echo; } > "$TMP/expected.sh"
if cmp -s "$TMP/node-roll.sh" "$TMP/expected.sh"; then ok "the ConfigMap holds files/node-roll.sh"; else bad "the ConfigMap's node-roll.sh differs from files/node-roll.sh"; fi
state="$(envv STATE_DIR)"
same "STATE_DIR is an emptyDir mounted at it, and HOME" \
  "$(dep ".spec.template.spec.containers[0].volumeMounts[] | select(.mountPath == \"$state\") | .name") $(envv HOME)" "state $state"
same "the state volume is an emptyDir" "$(dep '.spec.template.spec.volumes[] | select(.name == "state") | .emptyDir.sizeLimit')" "16Mi"
same "liveness reads the alive mark, readiness the ready mark" \
  "$(dep '.spec.template.spec.containers[0].livenessProbe.exec.command[2]') | $(dep '.spec.template.spec.containers[0].readinessProbe.exec.command[2]')" \
  "test -n \"\$(find $state/alive -mmin -20 2>/dev/null)\" | test -f $state/ready"
rules() { q "[select(.kind == \"$1\" and .metadata.name == \"csi-evs-node-roll\")] | .[0] | .rules[] | (.apiGroups[0] + \"/\" + .resources[0] + \":\" + (.verbs | join(\",\")) + \":\" + ((.resourceNames // []) | join(\",\")))" | sort | tr '\n' ' ' | sed 's/ $//'; }
same "ClusterRole rules" "$(rules ClusterRole)" "/nodes:list,watch: storage.k8s.io/volumeattachments:list:"
same "Role rules" "$(rules Role)" \
  "/configmaps:create: /configmaps:get,patch:csi-evs-node-roll /events:create: /pods:list,delete: apps/controllerrevisions:list: apps/daemonsets:get,list,watch:"
binding() { q "[select(.kind == \"$1\" and .metadata.name == \"csi-evs-node-roll\")] | .[0] | (.roleRef.kind + \":\" + .roleRef.name + \":\" + .subjects[0].name + \":\" + .subjects[0].namespace)"; }
sa="$(dep '.spec.template.spec.serviceAccountName')"
same "the ClusterRoleBinding gives the ClusterRole to the Deployment's ServiceAccount" "$(binding ClusterRoleBinding)" "ClusterRole:csi-evs-node-roll:$sa:$NS"
same "the RoleBinding gives the Role to the Deployment's ServiceAccount" "$(binding RoleBinding)" "Role:csi-evs-node-roll:$sa:$NS"
same "the ServiceAccount is rendered in the release namespace" "$(q "[select(.kind == \"ServiceAccount\" and .metadata.name == \"$sa\")] | .[0] | .metadata.namespace")" "$NS"
same "the image" "$(dep '.spec.template.spec.containers[0].image')" "harbor.openova.io/proxy-dockerhub/alpine/k8s:1.31.4"
DAEMONSET="$(envv DAEMONSET)"; DRIVER="$(envv DRIVER)"; STATUS_CONFIGMAP="$(envv STATUS_CONFIGMAP)"; MIN_WATCH="$(envv MIN_WATCH)"
render --set enabled=true --set global.imageRegistry=registry.sov.example
same "global.imageRegistry swaps the image host" "$(dep '.spec.template.spec.containers[0].image')" "registry.sov.example/proxy-dockerhub/alpine/k8s:1.31.4"

# The stage mount on the host: the plugin mounts the kubelet folder whole, so the
# kubelet's stage and publish paths below it are host mounts.
KD=/k3s/kubelet
render --set enabled=true --set kubeletDir="$KD"
yq ea -o=json "[select(.kind == \"DaemonSet\" and .metadata.name == \"$ds_name\")] | .[0]" "$TMP/render.yaml" > "$TMP/node-ds.json"
nds() { jq -r --arg k "$KD" "$1" "$TMP/node-ds.json" | tr '\n' ';' | sed 's/;$//'; }
same "the plugin mounts kubeletDir Bidirectional" \
  "$(nds '.spec.template.spec.containers[] | select(.name == "evs-csi-plugin") | .volumeMounts[] | select(.mountPath == $k) | .name + " " + (.mountPropagation // "None")')" "kubelet-dir Bidirectional"
same "that volume is the host's kubeletDir" \
  "$(nds '.spec.template.spec.volumes[] | select(.name == "kubelet-dir") | (.hostPath.path // "not a hostPath")')" "$KD"
same "the template carries csi.openova.io/stage-mount=host" \
  "$(nds '.spec.template.metadata.labels["csi.openova.io/stage-mount"] // "none"')" "host"
same "the Secret cloud-config is mounted, never through subPath" \
  "$(nds '[.spec.template.spec.volumes[] | select(.secret) | .name] as $s | .spec.template.spec.containers[] | .name as $c | .volumeMounts[] | select(.name as $n | any($s[]; . == $n)) | "\($c) \(.name) \(.mountPath) subPath=\(.subPath // .subPathExpr // "none")"')" \
  "evs-csi-plugin evs-config /etc/evs/ subPath=none"
same "the Secret volume is cloud-config" "$(nds '.spec.template.spec.volumes[] | select(.secret) | .secret.secretName')" "cloud-config"

echo "== B. the decisions of one pass =="
# The stand-in kubectl: reads answer from $FAKE/<object>.json, writes are recorded.
mkdir -p "$TMP/bin"
cat > "$TMP/bin/kubectl" <<'FAKE'
#!/usr/bin/env bash
set -u
F="$FAKE"
words=(); ns=""; sel=""; file=""; watch=no
while [ $# -gt 0 ]; do
  case "$1" in
    --request-timeout=*|--field-manager=*|--force-conflicts|--server-side|--ignore-not-found|--wait=false) ;;
    --watch) watch=yes ;;
    -n) ns="$2"; shift ;;
    -l) sel="$2"; shift ;;
    -f) file="$2"; shift ;;
    -o) shift ;;
    *) words+=("$1") ;;
  esac
  shift
done
echo "${words[*]} ns=$ns sel=$sel watch=$watch" >> "$F/calls"
if [ "$watch" = yes ]; then
  case "${words[1]}" in
    nodes) printf 'node/a\nnode/b\n'; exit 0 ;;
    *) echo $$ > "$F/ds-watch.pid"; exec sleep 30 ;;
  esac
fi
case "${words[0]} ${words[1]:-}" in
  "get daemonset") src=ds ;;
  "get controllerrevisions") src=revisions ;;
  "get pods") src=pods ;;
  "get configmap") src=status ;;
  "get nodes") src=nodes ;;
  "get volumeattachments") src=attachments ;;
  "delete pod") [ ! -f "$F/fail.delete" ]; exit $? ;;
  "create ") n=$(find "$F" -name 'event-*.json' | wc -l); cp "$file" "$F/event-$n.json"; exit 0 ;;
  "apply ") cp "$file" "$F/status.json"; exit 0 ;;
  *) echo "stand-in kubectl: not expected: ${words[*]}" >&2; exit 3 ;;
esac
if [ -f "$F/fail.$src" ]; then echo "stand-in kubectl: refused" >&2; exit 1; fi
if [ "$src" = status ] && [ ! -f "$F/status.json" ]; then exit 0; fi
cat "$F/$src.json"
FAKE
chmod +x "$TMP/bin/kubectl"

# The fixtures of a case, from these variables (one object per line):
#   NODES  "<name> <unschedulable true|false> <Ready True|False> <volumesInUse> <volumesAttached>"
#          a volume list is "-" or comma separated; a name without / is a volume of the driver
#   PODS   "<name> <node> <controller-revision-hash> <Ready True|False> <terminating yes|no> [<stage-mount label>]"
#   REVS   "<controller-revision-hash> <revision> <owner uid>"
#   VAS    "<attacher> <node>"
#   GEN, OBS  the DaemonSet's generation and observedGeneration (default 2 and 2)
#   TPL    the template's csi.openova.io/stage-mount label (default host, "-" none)
fixture() {
  F="$TMP/case-$1"
  mkdir -p "$F"
  : > "$F/calls"
  jq -n --arg ds "$DAEMONSET" --arg ns "$NS" --argjson g "${GEN:-2}" --argjson o "${OBS:-2}" --arg tpl "${TPL:-host}" \
    '{"app.kubernetes.io/name": "bp-huawei-evs-csi", "app.kubernetes.io/component": "node"} as $sel
    | {apiVersion: "apps/v1", kind: "DaemonSet", metadata: {name: $ds, namespace: $ns, uid: "ds-uid", generation: $g},
      spec: {selector: {matchLabels: $sel},
             template: {metadata: {labels: ($sel + (if $tpl == "-" then {} else {"csi.openova.io/stage-mount": $tpl} end))}}},
      status: {observedGeneration: $o}}' > "$F/ds.json"
  printf '%s\n' "${REVS-}" | jq -Rn --arg ds "$DAEMONSET" '{apiVersion: "v1", kind: "List", items: [inputs | select(length > 0) | split(" ")
    | {apiVersion: "apps/v1", kind: "ControllerRevision", revision: (.[1] | tonumber),
       metadata: {name: ($ds + "-" + .[0]), labels: {"controller-revision-hash": .[0]},
                  ownerReferences: [{apiVersion: "apps/v1", kind: "DaemonSet", name: $ds, uid: .[2], controller: true}]}}]}' > "$F/revisions.json"
  printf '%s\n' "${NODES-}" | jq -Rn --arg drv "$DRIVER" 'def vols: if . == "-" then [] else split(",") | map(if test("/") then . else "kubernetes.io/csi/" + $drv + "^" + . end) end;
    {apiVersion: "v1", kind: "List", items: [inputs | select(length > 0) | split(" ")
    | {apiVersion: "v1", kind: "Node", metadata: {name: .[0]}, spec: (if .[1] == "true" then {unschedulable: true} else {} end),
       status: {conditions: [{type: "MemoryPressure", status: "False"}, {type: "Ready", status: .[2]}],
                volumesInUse: (.[3] | vols), volumesAttached: (.[4] | vols | map({name: ., devicePath: ""}))}}]}' > "$F/nodes.json"
  printf '%s\n' "${PODS-}" | jq -Rn '{apiVersion: "v1", kind: "List", items: [inputs | select(length > 0) | split(" ")
    | {apiVersion: "v1", kind: "Pod",
       metadata: ({name: .[0], uid: ("uid-" + .[0]), labels: ({"controller-revision-hash": .[2]}
                    + (if (.[5] // "-") == "-" then {} else {"csi.openova.io/stage-mount": .[5]} end))}
                  + (if .[4] == "yes" then {deletionTimestamp: "2026-11-29T00:00:00Z"} else {} end)),
       spec: {nodeName: .[1]}, status: {conditions: [{type: "Ready", status: .[3]}]}}]}' > "$F/pods.json"
  printf '%s\n' "${VAS-}" | jq -Rn '{apiVersion: "v1", kind: "List", items: [inputs | select(length > 0) | split(" ")
    | {apiVersion: "storage.k8s.io/v1", kind: "VolumeAttachment", metadata: {name: ("va-" + .[1])},
       spec: {attacher: .[0], nodeName: .[1], source: {persistentVolumeName: "pv"}}}]}' > "$F/attachments.json"
}

# run <case> <expected exit>: one pass of the script of the render.
run() {
  local got=0
  FAKE="$F" PATH="$TMP/bin:$PATH" NAMESPACE="$NS" DAEMONSET="$DAEMONSET" DRIVER="$DRIVER" \
    STATUS_CONFIGMAP="$STATUS_CONFIGMAP" STATE_DIR="$F/state" POD_NAME=roll-0 \
    sh "$TMP/node-roll.sh" pass > "$F/log" 2>&1 || got=$?
  same "$1: the pass exits $2" "$got" "$2"
  [ "$got" = "$2" ] || sed 's/^/    /' "$F/log"
}
deleted() { grep '^delete pod' "$F/calls" | cut -d' ' -f3 | tr '\n' ' ' | sed 's/ $//' || true; }
report() { jq -r --arg k "$1" '.data[$k]' "$F/status.json"; }
events() {
  find "$F" -name 'event-*.json' -exec jq -r '.type + " " + .reason + " " + .involvedObject.kind + "/" + .involvedObject.name + " " + .involvedObject.uid + " " + .metadata.namespace' {} \; | sort | tr '\n' ';'
}
writes() { grep -cE '^(apply|create|delete) ' "$F/calls" || true; }
# judged <case> <deleted> <outdated> <held>: a pass that judged, its deletion and its report.
judged() {
  same "$1: deleted" "$(deleted)" "$2"
  same "$1: outdated" "$(report outdated)" "$3"
  same "$1: outdatedCount" "$(report outdatedCount)" "$(printf '%s' "$3" | grep -c . || true)"
  same "$1: held" "$(report held)" "$4"
  same "$1: revision" "$(report revision)" "new"
  same "$1: owner" "$(jq -r '.metadata.ownerReferences[0] | .kind + "/" + .name + " " + .uid' "$F/status.json")" "DaemonSet/$DAEMONSET ds-uid"
  same "$1: the ready mark" "$(test -f "$F/state/ready" && echo set)" "set"
}
# unjudged <case>: nothing written, the ready mark removed.
unjudged() {
  same "$1: no write" "$(writes)" "0"
  same "$1: no report" "$(test -f "$F/status.json" && echo written)" ""
  same "$1: the ready mark removed" "$(test -f "$F/state/ready" && echo set)" ""
}
D=evs.csi.huaweicloud.com
W="Warning OutdatedTemplate Pod"
REVS="old 1 ds-uid
new 2 ds-uid"

NODES="a false True v1 v1
b false True - -"; PODS="pa a new True no
pb b new True no"; fixture current
run current 0
judged current "" "" ""
same "current: no Event" "$(events)" ""

NODES="a false True v1 v1
b false True - -"; PODS="pa a old True no
pb b new True no"; fixture schedulable
run schedulable 0
judged schedulable "" "a pa old" "a pa waits: its node is schedulable"
same "schedulable: a Warning on the outdated Pod" "$(events)" "$W/pa uid-pa $NS;"
run schedulable-again 0
same "schedulable, second pass: no new Event" "$(events)" "$W/pa uid-pa $NS;"
same "schedulable, second pass: the report is not written again" "$(grep -c '^apply ' "$F/calls")" "1"

NODES="a true True - -
b false True - -"; PODS="pa a old True no
pb b new True no"; VAS="$D a"; fixture attached
run attached 0
judged attached "" "a pa old" "a pa waits: 1 VolumeAttachment(s) of $D name its node"

VAS=""; NODES="a true True v1 -
b false True - -"; fixture in-use
run in-use 0
judged in-use "" "a pa old" "a pa waits: its node holds 1 volume(s) of $D"

NODES="a true True - v1
b false True - -"; fixture attached-status
run attached-status 0
judged attached-status "" "a pa old" "a pa waits: its node holds 1 volume(s) of $D"

NODES="a true False - -
b false True - -"; fixture node-not-ready
run node-not-ready 0
judged node-not-ready "" "a pa old" "a pa waits: its node is not Ready"

NODES="a true True kubernetes.io/csi/other.csi.example^v9 kubernetes.io/csi/other.csi.example^v9
b false True - -"; VAS="other.csi.example a"; fixture drained
run drained 0
judged drained "pa" "a pa old" ""
same "drained: lastReplaced" "$(report lastReplaced | sed -E 's/^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z /<time> /')" "<time> a pa old"
same "drained: a Warning on the Pod and a Normal on the DaemonSet" "$(events)" "Normal NodePodReplaced DaemonSet/$DAEMONSET ds-uid $NS;$W/pa uid-pa $NS;"
VAS=""; PODS="pa2 a new False no
pb b new True no"; cp "$F/status.json" "$TMP/after-drain.json"; fixture after-replacement
cp "$TMP/after-drain.json" "$F/status.json"
run after-replacement 0
judged after-replacement "" "" ""
same "after the replacement: lastReplaced stays" "$(report lastReplaced)" "$(jq -r '.data.lastReplaced' "$TMP/after-drain.json")"

NODES="a true True - -
b false True - -"; PODS="pa a old True no
pb b new True no"; fixture delete-refused
: > "$F/fail.delete"; mkdir -p "$F/state"; : > "$F/state/ready"
run delete-refused 1
same "delete-refused: the deletion was asked for" "$(deleted)" "pa"
same "delete-refused: the report lists the Pod, no lastReplaced" "$(report outdated)|$(report lastReplaced)" "a pa old|"
same "delete-refused: only the Warning, no NodePodReplaced" "$(events)" "$W/pa uid-pa $NS;"
same "delete-refused: the ready mark removed" "$(test -f "$F/state/ready" && echo set)" ""

NODES="a true True - -
b true True - -
c false True - -"; PODS="pb b old True no
pa a old True no
pc c new True no"; fixture two-drained
run two-drained 0
judged two-drained "pa" "a pa old
b pb old" "b pb waits: one node at a time, pa on a first"

NODES="a true True - -
b false True - -"; PODS="pa a old True no
pb b new False no"; fixture other-not-ready
run other-not-ready 0
judged other-not-ready "" "a pa old" "a pa waits: the node Pod pb on b is not Ready or is terminating"

PODS="pa a old True no
pb b new True yes"; fixture other-terminating
run other-terminating 0
judged other-terminating "" "a pa old" "a pa waits: the node Pod pb on b is not Ready or is terminating"

PODS="pa a old False no
pb b new True no"; fixture own-not-ready
run own-not-ready 0
judged own-not-ready "pa" "a pa old" ""

PODS="pa a old True yes
pb b new True no"; fixture terminating
run terminating 0
judged terminating "" "a pa old" "a pa waits: it is terminating"

PODS="pa a new True no
pb b new True no"; REVS="new 2 ds-uid
other 5 other-uid"; fixture foreign-revision
run foreign-revision 0
judged foreign-revision "" "" ""

# A revert: the DaemonSet controller gives the earlier template's revision the
# highest number again, so its Pods are current and the newer one's outdated.
REVS="old 3 ds-uid
new 2 ds-uid"; PODS="pa a old True no
pb b new True no"; fixture revert
run revert 0
same "revert: the revision, the outdated Pod and no deletion" "$(report revision)|$(report outdated)|$(report held)|$(deleted)" \
  "old|b pb new|b pb waits: its node is schedulable|"

REVS="old 1 ds-uid
new 2 ds-uid"; PODS="pa a old True no"
GEN=3 OBS=2 fixture not-observed
mkdir -p "$F/state"; : > "$F/state/ready"
run not-observed 1
unjudged not-observed

REVS="new 2 other-uid"; fixture no-revision
mkdir -p "$F/state"; : > "$F/state/ready"
run no-revision 1
unjudged no-revision

REVS="old 1 ds-uid
new 2 ds-uid"; fixture read-fails
: > "$F/fail.attachments"; mkdir -p "$F/state"; : > "$F/state/ready"
run read-fails 1
unjudged read-fails

fixture selector
run selector 0
same "selector: the lists use the DaemonSet's selector" "$(grep -E '^get (pods|controllerrevisions) ' "$F/calls" | sed 's/.* sel=//; s/ watch=.*//' | sort -u)" \
  "app.kubernetes.io/name=bp-huawei-evs-csi,app.kubernetes.io/component=node"

# A node Pod and a template that both carry csi.openova.io/stage-mount=host
# stage on the host: such a Pod is replaced on a schedulable node that holds
# volumes, still one node at a time and only while every other node Pod is Ready.
msgs() { find "$F" -name 'event-*.json' -exec jq -r '.reason + ": " + .message' {} \; | sort | tr '\n' ';'; }
DRAIN="at that node's next drain (cordoned, no volume of $D attached or in use)"
HOST="without a drain, one node at a time (it and the template stage on the host)"
NODES="a false True v1 v1
b false True - -"; PODS="pa a old True no host
pb b new True no host"; VAS="$D a"; fixture host
run host 0
judged host "pa" "a pa old" ""
same "host: the messages name the host" "$(msgs)" \
  "NodePodReplaced: deleted pa on a, which ran revision old: the Pod and the template stage on the host, so the node keeps its volumes staged; the DaemonSet creates it from revision new;OutdatedTemplate: runs revision old of DaemonSet $DAEMONSET, whose template is revision new; it is replaced on a $HOST;"

PODS="pa a old True no
pb b new True no host"; fixture host-pod-unlabelled
run host-pod-unlabelled 0
judged host-pod-unlabelled "" "a pa old" "a pa waits: its node is schedulable"
same "host-pod-unlabelled: the Warning names the drain" "$(msgs)" \
  "OutdatedTemplate: runs revision old of DaemonSet $DAEMONSET, whose template is revision new; it is replaced on a $DRAIN;"

PODS="pa a old True no host
pb b new True no host"; TPL=- fixture host-template-unlabelled
run host-template-unlabelled 0
judged host-template-unlabelled "" "a pa old" "a pa waits: its node is schedulable"
same "host-template-unlabelled: the Warning names the drain" "$(msgs)" \
  "OutdatedTemplate: runs revision old of DaemonSet $DAEMONSET, whose template is revision new; it is replaced on a $DRAIN;"

NODES="a false False v1 v1
b false True - -"; fixture host-node-not-ready
run host-node-not-ready 0
judged host-node-not-ready "" "a pa old" "a pa waits: its node is not Ready"

NODES="a false True v1 v1
b false True - -"; PODS="pa a old True yes host
pb b new True no host"; fixture host-terminating
run host-terminating 0
judged host-terminating "" "a pa old" "a pa waits: it is terminating"

PODS="pa a old True no host
pb b new False no host"; fixture host-other-not-ready
run host-other-not-ready 0
judged host-other-not-ready "" "a pa old" "a pa waits: the node Pod pb on b is not Ready or is terminating"

NODES="a false True v1 v1
b false True v2 v2
c false True - -"; PODS="pb b old True no host
pa a old True no host
pc c new True no host"; VAS="$D a
$D b"; fixture host-two
run host-two 0
judged host-two "pa" "a pa old
b pb old" "b pb waits: one node at a time, pa on a first"
VAS=""

echo "== C. the watch =="
PODS="pa a new True no"; NODES="a false True - -
b false True - -"; fixture watch
got=0
FAKE="$F" PATH="$TMP/bin:$PATH" NAMESPACE="$NS" DAEMONSET="$DAEMONSET" DRIVER="$DRIVER" \
  STATUS_CONFIGMAP="$STATUS_CONFIGMAP" STATE_DIR="$F/state" POD_NAME=roll-0 MIN_WATCH="$MIN_WATCH" \
  sh "$TMP/node-roll.sh" > "$F/log" 2>&1 || got=$?
same "watch: a watch that closes at once ends the script with exit 1" "$got" "1"
same "watch: the two watches" "$(grep 'watch=yes' "$F/calls" | sort | tr '\n' ';')" \
  "get daemonset $DAEMONSET ns=$NS sel= watch=yes;get nodes ns= sel= watch=yes;"
same "watch: one pass per event before the close" "$(grep -c "^get daemonset $DAEMONSET ns=$NS sel= watch=no" "$F/calls")" "2"
same "watch: the alive mark" "$(test -f "$F/state/alive" && echo set)" "set"
pid="$(cat "$F/ds-watch.pid" 2> /dev/null || true)"
if [ -z "$pid" ]; then bad "watch: the DaemonSet watch never started"
elif kill -0 "$pid" 2> /dev/null; then bad "watch: the DaemonSet watch $pid still runs"; kill "$pid"
else ok "watch: the other watch is stopped"; fi

exit "$rc"
