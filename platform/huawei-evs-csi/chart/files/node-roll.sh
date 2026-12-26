#!/bin/sh
# node-roll.sh - the node roll of bp-huawei-evs-csi (CLD-167).
#
# The node DaemonSet updates OnDelete: its plugin stages each EVS volume in its
# own mount namespace, so a replaced node Pod drops the stage mount of every EVS
# volume attached to its node (templates/node-daemonset.yaml). This script
# replaces each node Pod that runs an older template than its DaemonSet, on its
# own node, at that node's drain, and reports every node Pod that runs an older
# template.
#
# A pass reads the DaemonSet, its ControllerRevisions, its Pods, the report, the
# Nodes and the VolumeAttachments, then judges:
#   current    the controller-revision-hash of the DaemonSet's ControllerRevision
#              with the highest revision, judged only once the DaemonSet
#              controller has observed the DaemonSet's generation;
#   outdated   a node Pod whose controller-revision-hash is not the current one;
#   free       an outdated Pod, not terminating, whose node is cordoned
#              (spec.unschedulable), Ready, named by no VolumeAttachment of the
#              driver and holds no volume of the driver in status.volumesInUse
#              or status.volumesAttached: its disks are detached, so none is
#              staged.
# It deletes at most one Pod per pass: the first free one by node name, and only
# while every other node Pod is Ready and not terminating, so the nodes take the
# new template one at a time. The DaemonSet creates the replacement from the
# current template. No other Pod is ever deleted.
#
# The report is the ConfigMap STATUS_CONFIGMAP, owned by the DaemonSet; the pass
# writes it, the chart does not render it. Keys: revision; outdated, one line
# "<node> <pod> <revision>" per outdated node Pod; outdatedCount; held, one line
# per outdated Pod that was not replaced, with the reason; lastReplaced. A node
# Pod that becomes outdated gets a Warning Event OutdatedTemplate; each
# replacement a Normal Event NodePodReplaced on the DaemonSet. A pass that cannot
# read an input or judge the revision changes nothing, writes no report and
# removes the ready mark; a pass whose deletion is refused writes the report and
# removes the ready mark.
#
# Without an argument it watches the Nodes and the DaemonSet and runs one pass
# per event: a cordon, a detach and a node's Ready change each change its Node;
# a new template and a node Pod's Ready change each change the DaemonSet. When a
# watch closes the script starts again by exec; a watch that closes within
# MIN_WATCH seconds of the start ends it with exit 1, so the kubelet backs off.
#
# kubectl takes the in-cluster login only while its client configuration is the
# default one; --request-timeout makes it another one, and kubectl then calls
# localhost:8080. So the script first writes a kubeconfig for the Pod's own
# service account and exports it as KUBECONFIG for every call and both watches.
# The kubeconfig names the token's file, never its content: the kubelet renews
# the token. When the address, the CA or the token is missing the script says
# which and exits 1.
#
# Usage: node-roll.sh         watch and judge
#        node-roll.sh pass    one pass; exit 0 judged, 1 not judged
# Env: NAMESPACE, DAEMONSET, DRIVER, STATUS_CONFIGMAP, STATE_DIR (writable: the
#      marks alive and ready, the event pipe, the files of a pass, the
#      kubeconfig), POD_NAME, MIN_WATCH (seconds, default 60);
#      KUBERNETES_SERVICE_HOST and KUBERNETES_SERVICE_PORT, set by the kubelet;
#      SERVICEACCOUNT_DIR (ca.crt and token, default the mounted one).
set -u
fm=--field-manager=catalyst-evs-node-roll
d="${STATE_DIR}"
w="${d}/pass"
log() { echo "$(date -u +%Y-%m-%dT%H:%M:%SZ) [node-roll] $*"; }
k() { kubectl --request-timeout=30s "$@"; }

# api_access: write the kubeconfig of the Pod's service account and export it.
api_access() {
  sa="${SERVICEACCOUNT_DIR:-/var/run/secrets/kubernetes.io/serviceaccount}"
  host="${KUBERNETES_SERVICE_HOST:-}"
  port="${KUBERNETES_SERVICE_PORT:-}"
  lacks=""
  [ -n "${host}" ] || lacks="${lacks} KUBERNETES_SERVICE_HOST"
  [ -n "${port}" ] || lacks="${lacks} KUBERNETES_SERVICE_PORT"
  [ -s "${sa}/ca.crt" ] && [ -r "${sa}/ca.crt" ] || lacks="${lacks} ${sa}/ca.crt"
  [ -s "${sa}/token" ] && [ -r "${sa}/token" ] || lacks="${lacks} ${sa}/token"
  if [ -n "${lacks}" ]; then
    log "the API server cannot be called, missing:${lacks}"
    return 1
  fi
  case "${host}" in *:*) host="[${host}]" ;; esac
  if ! printf '%s\n' 'apiVersion: v1' 'kind: Config' \
      'clusters:' '- name: in-cluster' '  cluster:' \
      "    server: https://${host}:${port}" "    certificate-authority: ${sa}/ca.crt" \
      'users:' '- name: serviceaccount' '  user:' "    tokenFile: ${sa}/token" \
      'contexts:' '- name: in-cluster' '  context:' '    cluster: in-cluster' '    user: serviceaccount' \
      'current-context: in-cluster' > "${d}/kubeconfig"; then
    log "the kubeconfig ${d}/kubeconfig could not be written"
    return 1
  fi
  export KUBECONFIG="${d}/kubeconfig"
}

# event <type> <reason> <apiVersion> <kind> <name> <uid> <message>
event() {
  jq -n --arg ns "${NAMESPACE}" --arg type "$1" --arg reason "$2" --arg av "$3" \
    --arg kind "$4" --arg name "$5" --arg uid "$6" --arg msg "$7" \
    --arg pod "${POD_NAME:-}" --arg now "$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
    '{apiVersion: "v1", kind: "Event",
      metadata: {generateName: ($name + "."), namespace: $ns},
      involvedObject: {apiVersion: $av, kind: $kind, name: $name, namespace: $ns, uid: $uid},
      type: $type, reason: $reason, message: $msg,
      source: {component: "csi-evs-node-roll"},
      reportingComponent: "catalyst-evs-node-roll", reportingInstance: $pod,
      firstTimestamp: $now, lastTimestamp: $now, count: 1}' > "${w}/event.json" \
    && k create -f "${w}/event.json" "${fm}" > /dev/null \
    || log "the Event $2 on $4 $5 could not be written: $7"
}

# The judgement of one pass, from the files it read.
plan='
def ready: ([(.status.conditions // [])[] | select(.type == "Ready")][0].status // "") == "True";
$ds[0] as $d
| ("kubernetes.io/csi/" + $driver + "^") as $pfx
| [$revisions[0].items[]
   | select(any((.metadata.ownerReferences // [])[]; .uid == $d.metadata.uid and .controller == true))] as $revs
| (if ($revs | length) == 0 then ""
   else ($revs | max_by(.revision) | .metadata.labels["controller-revision-hash"] // "") end) as $current
| ([$nodes[0].items[] | .metadata.name as $n | {key: $n, value: {
     cordoned: (.spec.unschedulable == true), ready: ready,
     volumes: ([(.status.volumesInUse // [])[], ((.status.volumesAttached // [])[] | .name)]
               | map(select(startswith($pfx))) | length),
     attachments: ([$attachments[0].items[] | select(.spec.attacher == $driver and .spec.nodeName == $n)]
                   | length)}}] | from_entries) as $node
| ([$pods[0].items[] | {pod: .metadata.name, uid: .metadata.uid, node: (.spec.nodeName // ""),
     revision: (.metadata.labels["controller-revision-hash"] // ""), ready: ready,
     terminating: (.metadata.deletionTimestamp != null)}] | sort_by(.node, .pod)) as $all
| if ($d.status.observedGeneration // 0) != $d.metadata.generation then
    {judged: false, why: "the DaemonSet controller has not observed generation \($d.metadata.generation) of \($d.metadata.name)"}
  elif $current == "" then
    {judged: false, why: "no ControllerRevision owned by \($d.metadata.name) names a controller-revision-hash"}
  else
    [$all[] | select(.revision != $current) | ($node[.node] // null) as $n
     | . + {wait: (if .terminating then "it is terminating"
                   elif $n == null then "its node is not listed"
                   elif ($n.cordoned | not) then "its node is schedulable"
                   elif ($n.ready | not) then "its node is not Ready"
                   elif $n.attachments > 0 then "\($n.attachments) VolumeAttachment(s) of \($driver) name its node"
                   elif $n.volumes > 0 then "its node holds \($n.volumes) volume(s) of \($driver)"
                   else "" end)}] as $outdated
    | ([$outdated[] | select(.wait == "")][0]) as $free
    | (if $free == null then null
       else [$all[] | select(.pod != $free.pod and ((.ready | not) or .terminating))][0] end) as $busy
    | ($free != null and $busy == null) as $go
    | {judged: true, revision: $current, uid: $d.metadata.uid, outdated: $outdated,
       replace: (if $go then $free else null end),
       held: [$outdated[] | select($go and .pod == $free.pod | not)
              | "\(.node) \(.pod) waits: " + (if .wait != "" then .wait
                  elif $busy != null then "the node Pod \($busy.pod) on \(if $busy.node == "" then "no node" else $busy.node end) is not Ready or is terminating"
                  else "one node at a time, \($free.pod) on \($free.node) first" end)]}
  end'

pass() {
  mkdir -p "${w}" || return 1
  rm -f "${w}"/*.json
  if ! { k -n "${NAMESPACE}" get daemonset "${DAEMONSET}" -o json > "${w}/ds.json" \
      && sel=$(jq -er '.spec.selector.matchLabels | to_entries | map(.key + "=" + .value) | join(",") | select(. != "")' "${w}/ds.json") \
      && k -n "${NAMESPACE}" get controllerrevisions -l "${sel}" -o json > "${w}/revisions.json" \
      && k -n "${NAMESPACE}" get pods -l "${sel}" -o json > "${w}/pods.json" \
      && k -n "${NAMESPACE}" get configmap "${STATUS_CONFIGMAP}" --ignore-not-found -o json > "${w}/status.json" \
      && k get nodes -o json > "${w}/nodes.json" \
      && k get volumeattachments -o json > "${w}/attachments.json"; }; then
    rm -f "${d}/ready"
    log "a read failed; nothing was changed"
    return 1
  fi
  if ! jq -n --arg driver "${DRIVER}" --slurpfile ds "${w}/ds.json" \
      --slurpfile revisions "${w}/revisions.json" --slurpfile pods "${w}/pods.json" \
      --slurpfile nodes "${w}/nodes.json" --slurpfile attachments "${w}/attachments.json" \
      "${plan}" > "${w}/plan.json"; then
    rm -f "${d}/ready"
    log "the inputs could not be judged; nothing was changed"
    return 1
  fi
  if [ "$(jq -r '.judged' "${w}/plan.json")" != true ]; then
    rm -f "${d}/ready"
    log "not judged: $(jq -r '.why' "${w}/plan.json"); nothing was changed"
    return 1
  fi
  current=$(jq -r '.revision' "${w}/plan.json")
  uid=$(jq -r '.uid' "${w}/plan.json")
  replaced=""
  refused=""
  rp=$(jq -r '.replace.pod // ""' "${w}/plan.json")
  if [ -n "${rp}" ]; then
    rn=$(jq -r '.replace.node' "${w}/plan.json")
    rr=$(jq -r '.replace.revision' "${w}/plan.json")
    if k -n "${NAMESPACE}" delete pod "${rp}" --wait=false > /dev/null; then
      replaced="$(date -u +%Y-%m-%dT%H:%M:%SZ) ${rn} ${rp} ${rr}"
      log "replaced ${rp} on ${rn}: it ran revision ${rr}, the template is revision ${current}"
      event Normal NodePodReplaced apps/v1 DaemonSet "${DAEMONSET}" "${uid}" \
        "deleted ${rp} on ${rn}, which ran revision ${rr}: the node is cordoned and holds no volume of ${DRIVER}; the DaemonSet creates it from revision ${current}"
    else
      refused="deleting ${rp} on ${rn} was refused"
      log "${refused}"
    fi
  fi
  # A Warning Event on each node Pod that the last report did not list.
  jq -r --slurpfile old "${w}/status.json" '
    ((($old[0] // {}).data.outdated // "") | split("\n")) as $seen
    | .outdated[] | select(("\(.node) \(.pod) \(.revision)") as $l | any($seen[]; . == $l) | not)
    | "\(.pod) \(.uid) \(.node) \(.revision)"' "${w}/plan.json" > "${w}/new-outdated" || { rm -f "${d}/ready"; log "the new outdated Pods could not be listed"; return 1; }
  while read -r op ou on orv; do
    event Warning OutdatedTemplate v1 Pod "${op}" "${ou}" \
      "runs revision ${orv} of DaemonSet ${DAEMONSET}, whose template is revision ${current}; it is replaced on ${on} at that node's next drain (cordoned, no volume of ${DRIVER} attached or in use)" < /dev/null
  done < "${w}/new-outdated"
  if ! jq -n --slurpfile p "${w}/plan.json" --slurpfile old "${w}/status.json" \
      --arg replaced "${replaced}" --arg ns "${NAMESPACE}" --arg name "${STATUS_CONFIGMAP}" \
      --arg ds "${DAEMONSET}" '
    $p[0] as $p | ((($old[0] // {}).data) // {}) as $o
    | {apiVersion: "v1", kind: "ConfigMap",
       metadata: {name: $name, namespace: $ns,
                  labels: {"app.kubernetes.io/name": "bp-huawei-evs-csi", "app.kubernetes.io/component": "node-roll"},
                  ownerReferences: [{apiVersion: "apps/v1", kind: "DaemonSet", name: $ds, uid: $p.uid}]},
       data: {revision: $p.revision,
              outdated: ([$p.outdated[] | "\(.node) \(.pod) \(.revision)"] | join("\n")),
              outdatedCount: ($p.outdated | length | tostring),
              held: ($p.held | join("\n")),
              lastReplaced: (if $replaced != "" then $replaced else ($o.lastReplaced // "") end)}}' \
      > "${w}/report.json"; then
    rm -f "${d}/ready"
    log "the report could not be built"
    return 1
  fi
  if ! jq -e --slurpfile old "${w}/status.json" '($old[0] // {}) as $o
      | .data == ($o.data // {}) and .metadata.ownerReferences == ($o.metadata.ownerReferences // [] | map({apiVersion, kind, name, uid}))' \
      "${w}/report.json" > /dev/null; then
    if ! k apply --server-side --force-conflicts "${fm}" -f "${w}/report.json" > /dev/null; then
      rm -f "${d}/ready"
      log "the report could not be written"
      return 1
    fi
    log "report: $(jq -r '.data.outdatedCount' "${w}/report.json") node Pod(s) outdated; held: $(jq -r '.data.held | gsub("\n"; "; ")' "${w}/report.json")"
  fi
  # A refused deletion is reported above and leaves the pass not ready.
  if [ -n "${refused}" ]; then
    rm -f "${d}/ready"
    return 1
  fi
  : > "${d}/ready"
  return 0
}

# watch_one <kubectl arguments>: one watch; its closing is written as a line.
watch_one() {
  kubectl "$@" --watch -o name &
  echo "$!" >> "${d}/watch.pids"
  wait "$!"
  echo "closed: the watch kubectl $*"
}

main() {
  rm -f "${d}/events" "${d}/watch.pids"
  mkfifo "${d}/events" || exit 1
  start=$(date +%s)
  watch_one get nodes > "${d}/events" &
  watch_one -n "${NAMESPACE}" get daemonset "${DAEMONSET}" > "${d}/events" &
  : > "${d}/alive"
  while IFS= read -r line; do
    case "${line}" in
      closed:*) log "${line}"; break ;;
    esac
    pass < /dev/null || :
    : > "${d}/alive"
  done < "${d}/events"
  kill $(cat "${d}/watch.pids" 2> /dev/null) 2> /dev/null
  if [ $(($(date +%s) - start)) -lt "${MIN_WATCH:-60}" ]; then
    log "a watch closed within ${MIN_WATCH:-60}s of the start; exit 1"
    exit 1
  fi
  exec /bin/sh "$0"
}

case "${1:-}" in
  pass|"") ;;
  *) echo "usage: node-roll.sh [pass]" >&2; exit 2 ;;
esac
mkdir -p "${d}" || exit 1
api_access || { rm -f "${d}/ready"; exit 1; }
if [ "${1:-}" = pass ]; then pass; exit $?; fi
main
