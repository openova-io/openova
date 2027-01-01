#!/usr/bin/env bash
# A Gateway served on host ports has a Service without a node port.
#
# Cilium 1.20 creates that Service with type NodePort in host-network mode and
# has no setting against it, so the chart carries a MutatingAdmissionPolicy.
# This test holds the policy:
#   1. host-network mode on a server with the kind renders the policy and its
#      binding, in the version the server serves (v1 before v1beta1);
#   2. it matches the operator's Services at CREATE and at UPDATE, by the label
#      of their Gateway, and fails closed;
#   3. it states the type LoadBalancer, no allocation, the class of Cilium's
#      Node IPAM and nodePort 0 for every port, and keeps the agents from
#      building a load-balancer entry for the node addresses;
#   4. a Gateway behind a cloud load balancer (host-network mode off) and a
#      server without the kind render neither;
#   5. the Gateway gets its address: Node IPAM is on in the operator's settings,
#      for the nodes of the host network's selector, and the operator restarts
#      when its settings change (it registers Node IPAM only at its start).
#
# Usage: bash gateway-service-without-node-ports.sh [CHART_DIR]; needs helm, yq v4.
set -euo pipefail

CHART="${1:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}"
# The Kubernetes of a Sovereign, from the one place that names the K3s of a node.
NODE_CONTENT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../../.." && pwd)/infra/node-content/manifest.yaml"
KUBE_VERSION="$(sed -n 's/^k3sVersion: \(v[0-9]*\.[0-9]*\.[0-9]*\)+k3s[0-9]*$/\1/p' "$NODE_CONTENT")"
[ -n "$KUBE_VERSION" ] || { echo "FAIL $NODE_CONTENT names no k3sVersion" >&2; exit 1; }
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

GW=gateway.networking.k8s.io/v1
KINDS="$GW/GatewayClass,$GW/Gateway,$GW/HTTPRoute,$GW/GRPCRoute,$GW/TLSRoute,$GW/ReferenceGrant,$GW/BackendTLSPolicy"
ADM=admissionregistration.k8s.io
NAME=gateway-service-without-node-ports

if [ ! -d "$CHART/charts" ]; then
  cp -r "$CHART" "$TMP/chart"
  CHART="$TMP/chart"
  helm dependency build "$CHART" >/dev/null
fi

render() { # render <out> <extra api versions, or -> <helm arguments>
  local out="$1" extra="$2"
  shift 2
  [ "$extra" = "-" ] && extra="" || extra=",$extra"
  helm template cilium "$CHART" --namespace kube-system --kube-version "$KUBE_VERSION" \
    --api-versions "$KINDS$extra" "$@" >"$out"
}

FAIL=0
check() { # check <what> <got> <want>
  if [ "$2" = "$3" ]; then
    echo "PASS $1"
  else
    printf 'FAIL %s\n  got:  %s\n  want: %s\n' "$1" "$2" "$3"
    FAIL=1
  fi
}
policies() { yq ea '[select(.kind == "MutatingAdmissionPolicy*") | .apiVersion + "/" + .kind + "/" + .metadata.name] | join(" ")' "$1"; }
policy() { yq ea -o=json -I=0 "select(.kind == \"MutatingAdmissionPolicy\") | $1" "$2"; }

HOST=(--set cilium.gatewayAPI.enabled=true --set cilium.gatewayAPI.hostNetwork.enabled=true --set cilium.nodeIPAM.enabled=true)
BETA="$ADM/v1beta1/MutatingAdmissionPolicy,$ADM/v1beta1/MutatingAdmissionPolicyBinding"
GA="$ADM/v1/MutatingAdmissionPolicy,$ADM/v1/MutatingAdmissionPolicyBinding"

render "$TMP/beta.yaml" "$BETA" "${HOST[@]}"
render "$TMP/ga.yaml" "$BETA,$GA" "${HOST[@]}"
render "$TMP/none.yaml" - "${HOST[@]}"
render "$TMP/lb.yaml" "$BETA" --set cilium.gatewayAPI.enabled=true --set cilium.gatewayAPI.hostNetwork.enabled=false

check "1. the policy and its binding, v1beta1" "$(policies "$TMP/beta.yaml")" \
  "$ADM/v1beta1/MutatingAdmissionPolicy/$NAME $ADM/v1beta1/MutatingAdmissionPolicyBinding/$NAME"
check "1. v1 where the server serves it" "$(policies "$TMP/ga.yaml")" \
  "$ADM/v1/MutatingAdmissionPolicy/$NAME $ADM/v1/MutatingAdmissionPolicyBinding/$NAME"
check "1. the binding names the policy" \
  "$(yq ea 'select(.kind == "MutatingAdmissionPolicyBinding") | .spec.policyName' "$TMP/beta.yaml")" "$NAME"
check "2. Services at CREATE and UPDATE" "$(policy '.spec.matchConstraints.resourceRules' "$TMP/beta.yaml")" \
  '[{"apiGroups":[""],"apiVersions":["v1"],"operations":["CREATE","UPDATE"],"resources":["services"]}]'
check "2. by the label of their Gateway" "$(policy '.spec.matchConstraints.objectSelector' "$TMP/beta.yaml")" \
  '{"matchExpressions":[{"key":"io.cilium.gateway/owning-gateway","operator":"Exists"}]}'
check "2. fails closed" "$(policy '.spec.failurePolicy' "$TMP/beta.yaml")" '"Fail"'
check "2. only the type with node ports" "$(policy '[.spec.matchConditions[].expression]' "$TMP/beta.yaml")" \
  "[\"object.spec.type == 'NodePort'\"]"
check "3. no node port is left" \
  "$(policy '.spec.mutations[].applyConfiguration.expression' "$TMP/beta.yaml" | tr -s ' ')" \
  '"Object{\n metadata: Object.metadata{\n annotations: {\n \"service.cilium.io/type\": \"ClusterIP\"\n }\n },\n spec: Object.spec{\n type: \"LoadBalancer\",\n allocateLoadBalancerNodePorts: false,\n loadBalancerClass: \"io.cilium/node\",\n ports: object.spec.ports.map(p, Object.spec.ports{\n port: p.port,\n protocol: p.protocol,\n nodePort: 0\n })\n }\n}"'
check "4. a server without the kind gets no policy" "$(policies "$TMP/none.yaml")" ""
check "4. a Gateway behind a cloud load balancer gets no policy" "$(policies "$TMP/lb.yaml")" ""

setting() { yq ea "select(.kind == \"ConfigMap\" and .metadata.name == \"cilium-config\") | .data[\"$1\"] // \"absent\"" "$2"; }
# The values of the managed class: the listeners on the edge nodes only.
render "$TMP/edge.yaml" "$BETA" -f "$CHART/ci/nodeport-render-values.yaml"
SELECTOR="$(setting gateway-api-hostnetwork-nodelabelselector "$TMP/edge.yaml")"
check "5. the host network's selector is rendered" "$SELECTOR" "catalyst.openova.io/node-role=edge"
check "5. the address comes from the same nodes" \
  "$(policy '.spec.mutations[].applyConfiguration.expression' "$TMP/edge.yaml" | grep -o 'match-node-labels[^,]*,' || true)" \
  "match-node-labels\\\": \\\"$SELECTOR\\\","
check "5. Node IPAM is on with the host network" "$(setting enable-node-ipam "$TMP/edge.yaml")" "true"
check "5. Node IPAM is off without it" "$(setting enable-node-ipam "$TMP/lb.yaml")" "absent"
check "5. the operator restarts when its settings change" \
  "$(yq ea 'select(.kind == "Deployment" and .metadata.name == "cilium-operator") | .spec.template.metadata.annotations | has("cilium.io/cilium-configmap-checksum")' "$TMP/edge.yaml")" "true"

[ "$FAIL" -eq 0 ] || exit 1
echo "PASS  a Gateway on host ports has a Service without a node port"
