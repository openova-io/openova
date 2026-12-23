#!/usr/bin/env bash
# bp-agenity — with the sign-in gate, nobody else reaches the workspace.
#
# The daemon asks nobody who he is, and the Organization's own policy admits
# every Pod of the namespace and the gateway to every Pod. So a rule has to deny:
#
#   1. With the gate: one policy on the workspace's Pod denies the gateway,
#      other nodes, the world and every Pod but the gate, on every port, and
#      every Pod on the port of the agents' tools. It turns no default deny on.
#   2. The Pod it lets through is the gate that this chart renders.
#   3. With the gate, no policy of this chart admits anybody to the workspace.
#   4. Without the gate, the gateway is admitted as before and nothing is denied.
#
# What Cilium does with the policy is not proven here: this reads the render.
#
# Usage: only-the-gate-reaches-the-workspace.sh [chart dir]
# Needs helm, yq and bash; no cluster.

set -euo pipefail

chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
helm="${HELM_BIN:-helm}"

fail() {
  echo "FAIL: $1" >&2
  exit 1
}

render() {
  "$helm" template agenity "$chart_dir" --namespace acme \
    --set "sovereignFqdn=acme.example.com" \
    --set "httpRoute.hostnames[0]=agenity.acme.example.com" \
    --set "oidcGate.issuerHost=example.com" \
    --set "oidcGate.allowedGroups[0]=acme" \
    --api-versions "cilium.io/v2" \
    --api-versions "external-secrets.io/v1" "$@" || fail "the chart does not render"
}

# The policies on the workspace's Pod with a rule of the kind $1, as JSON lines.
policies() {
  labels="$labels" kind="$1" yq -o json -I 0 'select(.kind == "CiliumNetworkPolicy" and (.spec | has(strenv(kind)))
    and (.spec.endpointSelector.matchLabels | to_entries | map(.key + "=" + .value) | sort | join(",")) == strenv(labels))' <<<"$out"
}

out="$(render)"
labels="$(yq 'select(.kind == "StatefulSet") | .spec.selector.matchLabels | to_entries | map(.key + "=" + .value) | sort | join(",")' <<<"$out")"
[ -n "$labels" ] || fail "no workspace rendered, the test proves nothing"

echo "[only-the-gate] Case 1: everybody but the gate is denied"
deny="$(policies ingressDeny)"
[ -n "$deny" ] && [ "$(wc -l <<<"$deny")" = 1 ] || fail "expected one policy that denies, got: '${deny:-none}'"
got="$(yq -p json -o json -I 0 '.spec.enableDefaultDeny' <<<"$deny")"
[ "$got" = '{"ingress":false,"egress":false}' ] || fail "the policy turns a default deny on"
got="$(yq -p json '[.spec.ingressDeny[] | select(has("toPorts") | not) | .fromEntities // [] | .[]] | sort | join(" ")' <<<"$deny")"
[ "$got" = "ingress remote-node world" ] || fail "denied on every port are the entities '$got'"
rule="$(yq -p json -o json -I 0 '.spec.ingressDeny[] | select((has("toPorts") | not) and has("fromEndpoints")) | .fromEndpoints' <<<"$deny")"
[ "$(yq -p json 'length' <<<"$rule")" = 1 ] || fail "expected one selector of Pods denied on every port, got: '$rule'"
got="$(yq -p json '[.[0].matchExpressions[] | .key + " " + .operator] | sort | join(", ")' <<<"$rule")"
[ "$got" = "catalyst.openova.io/component NotIn, k8s:io.kubernetes.pod.namespace Exists" ] || fail "the Pods denied are chosen by '$got'"
tools="$(yq 'select(.kind == "Service") | .spec.ports[] | select(.name == "mcp") | .port' <<<"$out")"
got="$(yq -p json '.spec.ingressDeny[] | select(has("toPorts")) | [.toPorts[].ports[].port, (.fromEndpoints[].matchExpressions | map(.key + " " + .operator) | join(","))] | join(" ")' <<<"$deny")"
[ "$got" = "$tools k8s:io.kubernetes.pod.namespace Exists" ] || fail "the port of the agents' tools ($tools) is denied as '$got'"

echo "[only-the-gate] Case 2: the Pod let through is the gate"
let="$(yq -p json '.[0].matchExpressions[] | select(.operator == "NotIn") | .values | join(" ")' <<<"$rule")"
got="$(yq 'select(.kind == "Deployment") | .spec.template.metadata.labels["catalyst.openova.io/component"]' <<<"$out")"
[ -n "$got" ] && [ "$let" = "$got" ] || fail "the rule lets '$let' through, the gate is '$got'"

echo "[only-the-gate] Case 3: with the gate nobody is admitted by this chart"
got="$(policies ingress)"
[ -z "$got" ] || fail "a policy admits somebody to the workspace beside the gate: $got"

echo "[only-the-gate] Case 4: without the gate the gateway is admitted, nothing is denied"
out="$(render --set oidcGate.enabled=false)"
got="$(policies ingressDeny)"
[ -z "$got" ] || fail "without the gate a policy denies: $got"
got="$(policies ingress | yq -p json '[.spec.ingress[].fromEntities[]] | join(" ")')"
[ "$got" = ingress ] || fail "without the gate the gateway is not admitted: '$got'"

echo "[only-the-gate] PASS"
