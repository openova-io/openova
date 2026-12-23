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
#   3. it states the type LoadBalancer, no allocation, a class of its own and
#      nodePort 0 for every port;
#   4. a Gateway behind a cloud load balancer (host-network mode off) and a
#      server without the kind render neither.
#
# Usage: bash gateway-service-without-node-ports.sh [CHART_DIR]; needs helm, yq v4.
set -euo pipefail

CHART="${1:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}"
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
  helm template cilium "$CHART" --namespace kube-system --kube-version 1.35.10 \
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

HOST=(--set cilium.gatewayAPI.enabled=true --set cilium.gatewayAPI.hostNetwork.enabled=true)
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
  '"Object{\n spec: Object.spec{\n type: \"LoadBalancer\",\n allocateLoadBalancerNodePorts: false,\n loadBalancerClass: \"bp.openova.io/host-ports\",\n ports: object.spec.ports.map(p, Object.spec.ports{\n port: p.port,\n protocol: p.protocol,\n nodePort: 0\n })\n }\n}"'
check "4. a server without the kind gets no policy" "$(policies "$TMP/none.yaml")" ""
check "4. a Gateway behind a cloud load balancer gets no policy" "$(policies "$TMP/lb.yaml")" ""

[ "$FAIL" -eq 0 ] || exit 1
echo "PASS  a Gateway on host ports has a Service without a node port"
