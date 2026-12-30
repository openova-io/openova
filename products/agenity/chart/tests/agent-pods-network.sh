#!/usr/bin/env bash
# bp-agenity — who reaches whom while agents have Pods of their own
# (agentPods.enabled). Each case has tries that must stay refused.
#
#   1. An agent's Pod reaches the port of the agents' tools and no other port of
#      the workspace, also when it carries the gate's label. Nobody else reaches
#      that port: not the gate, not another Pod, not an agent's Pod of another
#      namespace, of the vCluster or of a second installation in the same
#      namespace. The page is the gate's alone.
#   2. The program that creates the Pods is reached by the workspace alone.
#   3. The workspace reaches that program, which calls the Kubernetes API and
#      the DNS and nothing else.
#   4. Without the gate the page stays closed to an agent's Pod too.
#   5. With the switch off an agent's Pod reaches nothing.
#   6. The denials hold by themselves: also where a rule of somebody else admits
#      every Pod of every namespace and of every cluster of the mesh.
#   7. In a namespace that is shared with others (networkPolicy.egress.denyCluster)
#      the workspace still reaches the program that creates the Pods, and no other
#      Pod. The guests' port stays the gateway's, and closed to an agent's Pod.
#   8. The sign-ins of Claude on claims (agentPods.signIns) open no way: every
#      policy of the chart stays as it is.
#   9. The port on which the workspace really listens to other Pods
#      (CHEPHERD_MCP_LISTEN) is the one that the rules hold, also when it is
#      moved, with the gate and without it. With the switch off it listens to
#      its own Pod only.
#
# The rendered policies are read as Cilium's documentation says: a denial wins,
# an admission is needed, NotIn also means a Pod without the key, a selector
# without a namespace means the policy's own, and one that does not name the
# cluster means the policy's own cluster. The Organization's own policy,
# which admits every Pod of the namespace and the gateway to every port, stands
# beside them, so a rule that only does not admit is not enough. What Cilium
# itself does is not proven here.
#
# Usage: agent-pods-network.sh [chart dir]
# Needs helm, yq, jq and bash; no cluster.

set -euo pipefail

chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
helm="${HELM_BIN:-helm}"

fail() {
  echo "FAIL: $1" >&2
  exit 1
}

# load <helm arguments...>: $own_rules becomes the policies of the chart as JSON
# lines, $rules these and the Organization's own.
load() {
  out="$("$helm" template agenity "$chart_dir" --namespace acme \
    --set "sovereignFqdn=acme.example.com" \
    --set "httpRoute.hostnames[0]=agenity.acme.example.com" \
    --set "oidcGate.issuerHost=example.com" \
    --set "oidcGate.allowedGroups[0]=acme" \
    --api-versions "cilium.io/v2" \
    --api-versions "external-secrets.io/v1" "$@")" || fail "the chart does not render"
  rules="$(yq -N -o json -I 0 'select(.kind == "CiliumNetworkPolicy") | .spec' <<<"$out")"
  own_rules="$rules"
  rules+='
{"endpointSelector":{},"ingress":[{"fromEntities":["ingress"]},{"fromEndpoints":[{"matchLabels":{"k8s:io.kubernetes.pod.namespace":"acme"}}]}]}'
  # The labels of each Pod are read from the render, so a rule that selects a
  # Pod that does not exist is no rule.
  workspace="$(pod StatefulSet agenity-bp-agenity)"
  gate="$(pod Deployment oidc-gate-agenity-acme)"
  program="$(pod Deployment agenity-bp-agenity-pods)"
}
# pod <kind> <name>: its labels, with the namespace and the cluster that Cilium adds.
pod() {
  yq -N -o json -I 0 "select(.kind == \"$1\" and .metadata.name == \"$2\") | .spec.template.metadata.labels" <<<"$out" |
    jq -c '. + {"io.kubernetes.pod.namespace": "acme", "io.cilium.k8s.policy.cluster": "one"}'
}
# caller <labels...>: a Pod with these labels, in the namespace acme unless one says so.
caller() {
  jq -nc '{"io.kubernetes.pod.namespace": "acme", "io.cilium.k8s.policy.cluster": "one"}
    + ([$ARGS.positional[] | split("=") | {(.[0]): .[1]}] | add // {})' --args "$@"
}

# shellcheck disable=SC2016
read_rules='
  def key: ltrimstr("k8s:");
  # A selector on the labels in . ; $own is the namespace a selector means that names none.
  # The cluster it then means is "one", where all policies of this test lie.
  def meets($s; $own):
    . as $l
    | (($s.matchLabels // {}) | to_entries | map({key: .key, operator: "In", values: [.value]}))
      + ($s.matchExpressions // [])
      | map(.key |= key)
      | (if $own == null or any(.[]; .key == "io.kubernetes.pod.namespace") then .
         else . + [{key: "io.kubernetes.pod.namespace", operator: "In", values: [$own]}] end)
      | (if $own == null or any(.[]; .key == "io.cilium.k8s.policy.cluster") then .
         else . + [{key: "io.cilium.k8s.policy.cluster", operator: "In", values: ["one"]}] end)
      | all(.[]; . as $e
          | if $e.operator == "In" then $l[$e.key] as $v | $v != null and any($e.values[]; . == $v)
            elif $e.operator == "NotIn" then $l[$e.key] as $v | all($e.values[]; . != $v)
            elif $e.operator == "Exists" then $l[$e.key] != null
            else $l[$e.key] == null end);
  def port($rule):
    $rule.toPorts == null or any($rule.toPorts[].ports[];
      (.protocol == "ANY" or .protocol == $protocol)
      and ((.port | tonumber) as $low | $port >= $low and $port <= (.endPort // $low)));
  def peer($rule; $side):
    if ($peer | type) == "string" then any(($rule[$side + "Entities"] // [])[]; . == $peer or . == "all")
    else any(($rule[$side + "Endpoints"] // [])[]; . as $s | $peer | meets($s; "acme")) end;
  def hit($kind; $side): any(.[]; any((.[$kind] // [])[]; . as $r | port($r) and peer($r; $side)));
  map(select(.endpointSelector as $s | $pod | meets($s; null)))
  | (if $way == "in" then ["ingress", "from"] else ["egress", "to"] end) as [$kind, $side]
  | if hit($kind + "Deny"; $side) then "refused" elif hit($kind; $side) then "reached" else "refused" end'

# expect <reached|refused> <what> <in|out> <the Pod with the rules> <the other side> <port> [protocol]
expect() {
  local got peer="$5"
  case "$peer" in "{"*) ;; *) peer="\"$peer\"" ;; esac
  got="$(jq -rs --arg way "$3" --argjson pod "$4" --argjson peer "$peer" --argjson port "$6" --arg protocol "${7:-TCP}" "$read_rules" <<<"$rules")"
  [ "$got" = "$1" ] || fail "$2, port $6 ${7:-TCP}: $got, expected $1"
}

mine=agenity.org/pods-of=agenity-bp-agenity
agent="$(caller app.kubernetes.io/component=agent-pod "$mine")"
agent_second="$(caller app.kubernetes.io/component=agent-pod agenity.org/pods-of=second-bp-agenity)"
agent_nobodys="$(caller app.kubernetes.io/component=agent-pod)"
agent_as_gate="$(caller "$mine" app.kubernetes.io/component=agent-pod catalyst.openova.io/component=oidc-gate-agenity-acme)"
agent_elsewhere="$(caller "$mine" app.kubernetes.io/component=agent-pod io.kubernetes.pod.namespace=other)"
agent_vcluster="$(caller "$mine" app.kubernetes.io/component=agent-pod vcluster.loft.sh/managed-by=acme)"
other="$(caller app.kubernetes.io/name=wordpress app.kubernetes.io/instance=agenity)"

echo "[agent-pods-network] Case 1: the workspace"
load --set agentPods.enabled=true --set agentPods.image.tag=v0.18.1
[ -n "$workspace" ] && [ -n "$gate" ] && [ -n "$program" ] || fail "a Pod is not rendered, the test proves nothing"
expect reached "an agent's Pod to the agents' tools" in "$workspace" "$agent" 9090
for port in 1 22 8080 9089 9091 65535; do
  expect refused "an agent's Pod to the workspace" in "$workspace" "$agent" "$port"
  expect refused "an agent's Pod with the gate's label to the workspace" in "$workspace" "$agent_as_gate" "$port"
done
expect refused "an agent's Pod to the workspace" in "$workspace" "$agent" 9090 UDP
expect refused "an agent's Pod to the workspace" in "$workspace" "$agent" 8080 UDP
expect reached "the gate to the page" in "$workspace" "$gate" 8080
expect refused "the gate to the agents' tools" in "$workspace" "$gate" 9090
for port in 8080 9090; do
  expect refused "an agent's Pod of another namespace" in "$workspace" "$agent_elsewhere" "$port"
  expect refused "an agent's Pod of the vCluster" in "$workspace" "$agent_vcluster" "$port"
  expect refused "an agent's Pod of a second installation" in "$workspace" "$agent_second" "$port"
  expect refused "an agent's Pod that names no installation" in "$workspace" "$agent_nobodys" "$port"
  expect refused "another Pod of the namespace" in "$workspace" "$other" "$port"
  expect refused "the program that creates the Pods" in "$workspace" "$program" "$port"
  for entity in ingress world remote-node; do
    expect refused "$entity to the workspace" in "$workspace" "$entity" "$port"
  done
done

echo "[agent-pods-network] Case 2: the program that creates the Pods"
expect reached "the workspace to the program" in "$program" "$workspace" 9091
in_vcluster="$(jq -c '. + {"vcluster.loft.sh/managed-by": "acme"}' <<<"$workspace")"
elsewhere="$(jq -c '. + {"io.kubernetes.pod.namespace": "other"}' <<<"$workspace")"
second="$(jq -c '. + {"app.kubernetes.io/instance": "second"}' <<<"$workspace")"
expect refused "an agent's Pod to the program" in "$program" "$agent" 9091
expect refused "the gate to the program" in "$program" "$gate" 9091
expect refused "another Pod to the program" in "$program" "$other" 9091
expect refused "a workspace of the vCluster to the program" in "$program" "$in_vcluster" 9091
expect refused "a workspace of another namespace to the program" in "$program" "$elsewhere" 9091
expect refused "the workspace of a second release to the program" in "$program" "$second" 9091
for entity in ingress world remote-node; do
  expect refused "$entity to the program" in "$program" "$entity" 9091
done

echo "[agent-pods-network] Case 3: what the two may call"
expect reached "the workspace calls the program" out "$workspace" "$program" 9091
expect refused "the workspace calls the program" out "$workspace" "$program" 8080
expect refused "the workspace calls an agent's Pod" out "$workspace" "$agent" 9091
expect refused "the workspace calls the Kubernetes API" out "$workspace" kube-apiserver 443
expect reached "the program calls the Kubernetes API" out "$program" kube-apiserver 443
expect refused "the program calls the workspace" out "$program" "$workspace" 9090
expect refused "the program calls an agent's Pod" out "$program" "$agent" 443
expect refused "the program calls outside" out "$program" world 443

echo "[agent-pods-network] Case 4: without the gate"
load --set agentPods.enabled=true --set agentPods.image.tag=v0.18.1 --set oidcGate.enabled=false
expect reached "the gateway to the page" in "$workspace" ingress 8080
expect reached "an agent's Pod to the agents' tools" in "$workspace" "$agent" 9090
expect refused "an agent's Pod to the page" in "$workspace" "$agent" 8080
for one in "$other" "$agent_elsewhere" "$agent_vcluster" "$agent_second" "$agent_nobodys"; do
  expect refused "a Pod that is no agent's Pod of the namespace to the agents' tools" in "$workspace" "$one" 9090
done
# With no policy but the chart's own, the port has to be opened by the chart.
rules="$own_rules"
expect reached "an agent's Pod to the agents' tools" in "$workspace" "$agent" 9090
expect refused "an agent's Pod to the page" in "$workspace" "$agent" 8080

echo "[agent-pods-network] Case 5: with the switch off"
load
expect reached "the gate to the page" in "$workspace" "$gate" 8080
expect refused "the gate to the agents' tools" in "$workspace" "$gate" 9090
expect refused "an agent's Pod to the page" in "$workspace" "$agent" 8080
expect refused "an agent's Pod to the agents' tools" in "$workspace" "$agent" 9090

echo "[agent-pods-network] Case 6: where another rule admits every Pod of the mesh"
every_pod='
{"endpointSelector":{},"ingress":[{"fromEndpoints":[{"matchExpressions":[{"key":"k8s:io.kubernetes.pod.namespace","operator":"Exists"},{"key":"io.cilium.k8s.policy.cluster","operator":"Exists"}]}]}]}'
# Without the gate first: the rule of the gate denies other namespaces as well.
load --set agentPods.enabled=true --set agentPods.image.tag=v0.18.1 --set oidcGate.enabled=false
rules+="$every_pod"
expect reached "an agent's Pod to the agents' tools" in "$workspace" "$agent" 9090
expect refused "an agent's Pod of another namespace to the agents' tools" in "$workspace" "$agent_elsewhere" 9090
expect refused "an agent's Pod of another namespace to the page" in "$workspace" "$agent_elsewhere" 8080
load --set agentPods.enabled=true --set agentPods.image.tag=v0.18.1
rules+="$every_pod"
far() { jq -c '. + {"io.cilium.k8s.policy.cluster": "two"}' <<<"$1"; }
expect reached "a Pod of another namespace to a Pod without a rule of this chart" in "$other" "$agent_elsewhere" 9090
expect reached "a Pod of another cluster to a Pod without a rule of this chart" in "$other" "$(far "$other")" 9090
expect reached "an agent's Pod to the agents' tools" in "$workspace" "$agent" 9090
expect refused "an agent's Pod to the page" in "$workspace" "$agent" 8080
expect refused "an agent's Pod of another namespace to the agents' tools" in "$workspace" "$agent_elsewhere" 9090
expect refused "an agent's Pod of another namespace to the page" in "$workspace" "$agent_elsewhere" 8080
expect refused "an agent's Pod of another cluster to the page" in "$workspace" "$(far "$agent")" 8080
expect refused "another Pod of another cluster to the agents' tools" in "$workspace" "$(far "$other")" 9090
expect refused "a workspace of another namespace to the program" in "$program" "$elsewhere" 9091
expect refused "another Pod of another cluster to the program" in "$program" "$(far "$other")" 9091
# The policy that adds the agents' Pods to the workspace changes no default: else
# it would close the workspace's ways out where they are left open on purpose.
got="$(yq -N -o json -I 0 'select(.kind == "CiliumNetworkPolicy" and .metadata.name == "agenity-bp-agenity-pods-and-the-workspace") | .spec.enableDefaultDeny' <<<"$out")"
[ "$got" = '{"ingress":false,"egress":false}' ] || fail "the added policy of the workspace changes a default: $got"

echo "[agent-pods-network] Case 7: in a namespace that is shared with others"
# What an Organization opens for calls out of every Pod of its namespace.
rest_of_the_organization='
{"endpointSelector":{},"egress":[{"toEndpoints":[{"matchExpressions":[{"key":"k8s:io.kubernetes.pod.namespace","operator":"Exists"},{"key":"io.cilium.k8s.policy.cluster","operator":"Exists"}]}]},{"toEntities":["kube-apiserver"]}]}'
load --set agentPods.enabled=true --set agentPods.image.tag=v0.18.1 --set networkPolicy.egress.denyCluster=true --set direct.enabled=true
rules+="$rest_of_the_organization"
second="$(jq -c '. + {"app.kubernetes.io/instance": "second"}' <<<"$program")"
elsewhere="$(jq -c '. + {"io.kubernetes.pod.namespace": "other"}' <<<"$program")"
in_vcluster="$(jq -c '. + {"vcluster.loft.sh/managed-by": "acme"}' <<<"$program")"
dns="$(caller io.kubernetes.pod.namespace=kube-system k8s-app=kube-dns)"
expect reached "the workspace calls the program" out "$workspace" "$program" 9091
expect reached "the workspace asks the DNS" out "$workspace" "$dns" 53 UDP
for one in "$other" "$gate" "$agent" "$second" "$elsewhere" "$in_vcluster"; do
  for port in 80 5432 9091; do
    expect refused "the workspace calls a Pod that is not the program: $one" out "$workspace" "$one" "$port"
  done
done
expect refused "the workspace calls the Kubernetes API" out "$workspace" kube-apiserver 443
expect reached "the gateway to the guests' port" in "$workspace" ingress 8083
expect refused "the gateway to the page" in "$workspace" ingress 8080
expect refused "the gateway to the agents' tools" in "$workspace" ingress 9090
expect refused "an agent's Pod to the guests' port" in "$workspace" "$agent" 8083
expect reached "an agent's Pod to the agents' tools" in "$workspace" "$agent" 9090
# Without agents in Pods of their own the program is a Pod like every other one.
load --set networkPolicy.egress.denyCluster=true
rules+="$rest_of_the_organization"
program="$(caller app.kubernetes.io/name=bp-agenity-pods app.kubernetes.io/instance=agenity)"
expect refused "the workspace calls what is named like the program" out "$workspace" "$program" 9091

echo "[agent-pods-network] Case 8: with a claim for the sign-in of each Claude account"
policies() { yq -N -o json -I 0 'select(.kind == "CiliumNetworkPolicy" or .kind == "NetworkPolicy")' <<<"$out"; }
load --set agentPods.enabled=true --set agentPods.image.tag=v0.18.1
before="$(policies)"
load --set agentPods.enabled=true --set agentPods.image.tag=v0.18.1 --set agentPods.signIns.enabled=true
grep -q -- "--account-claims" <<<"$out" || fail "the sign-ins are not on, the test proves nothing"
[ "$(policies)" = "$before" ] || fail "a policy changes with the sign-ins"
expect refused "the program calls the maker of Claude" out "$program" world 443
expect refused "an agent's Pod to the page" in "$workspace" "$agent" 8080
expect refused "an agent's Pod to the program" in "$program" "$agent" 9091

echo "[agent-pods-network] Case 9: the port that listens to other Pods"
# listens: the address of the agents' tools in the workspace, empty for the daemon's own, 127.0.0.1.
listens() { yq -N 'select(.kind == "StatefulSet") | .spec.template.spec.containers[].env[] | select(.name == "CHEPHERD_MCP_LISTEN") | .value' <<<"$out"; }
for moved in 9090 9191; do
  for gate_on in true false; do
    load --set agentPods.enabled=true --set agentPods.image.tag=v0.18.1 --set service.mcpPort=$moved --set oidcGate.enabled=$gate_on
    # Whatever another rule of the namespace admits: only denials hold here.
    rules+="$every_pod"
    port="$(listens)"
    [ "$port" = "0.0.0.0:$moved" ] || fail "the agents' tools listen on '$port', expected 0.0.0.0:$moved: an agent's Pod finds nobody"
    port="${port##*:}"
    expect reached "an agent's Pod to the port that listens" in "$workspace" "$agent" "$port"
    for one in "$other" "$program" "$agent_second" "$agent_nobodys" "$agent_elsewhere" "$agent_vcluster" "$(far "$other")" "$(far "$agent_second")" "$(far "$agent_nobodys")"; do
      expect refused "a Pod that is no agent's Pod of this installation to the port that listens: $one" in "$workspace" "$one" "$port"
    done
    if [ "$gate_on" = true ]; then expect refused "the gate to the port that listens" in "$workspace" "$gate" "$port"; fi
    # The one that is not closed (templates/agent-pods.yaml says why). Without a
    # rule of somebody else that admits the other region it is refused.
    expect reached "an agent's Pod of the same name in another region" in "$workspace" "$(far "$agent")" "$port"
    rules="${rules%"$every_pod"}"
    expect refused "an agent's Pod of the same name in another region" in "$workspace" "$(far "$agent")" "$port"
  done
done
load
[ -z "$(listens)" ] || fail "with the switch off the agents' tools listen on $(listens), expected the daemon's own address"

echo "[agent-pods-network] PASS"
