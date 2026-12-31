#!/usr/bin/env bash
# bp-agenity — with the sign-in gate, nobody else reaches the workspace.
#
# The daemon asks nobody who he is, and the Organization's own policy admits
# every Pod of the namespace and the gateway to every Pod. So a rule has to deny:
#
#   1. With the gate: one policy on the workspace's Pod denies the gateway,
#      other nodes, the world and every Pod but the gate that this chart
#      renders, on every port, and every Pod on the port of the agents' tools.
#      The whole rule is compared: a word more or less can open it.
#   2. With the gate, no policy of this chart admits anybody to the workspace.
#   3. Without the gate, the gateway is admitted as before and nothing is denied.
#   4. The rule of case 1 does not depend on networkPolicy.ingress.allowGatewayEntity:
#      that switch is for the gateway's own way in, and without the rule the
#      workspace is open.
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
gate="$(yq 'select(.kind == "Deployment") | .spec.template.metadata.labels["catalyst.openova.io/component"]' <<<"$out")"
tools="$(yq 'select(.kind == "Service") | .spec.ports[] | select(.name == "mcp") | .port' <<<"$out")"
[ -n "$gate" ] && [ -n "$tools" ] || fail "no gate or no port of the agents' tools rendered"
labels_json="$(yq -o json -I 0 'select(.kind == "StatefulSet") | .spec.selector.matchLabels' <<<"$out")"
want="$(yq -o json 'sort_keys(..)' <<EOF
endpointSelector: {matchLabels: $labels_json}
enableDefaultDeny: {ingress: false, egress: false}
ingressDeny:
  - fromEntities: [ingress, remote-node, world]
  - fromEndpoints:
      - matchExpressions:
          - {key: "k8s:io.kubernetes.pod.namespace", operator: Exists}
          - {key: io.cilium.k8s.policy.cluster, operator: Exists}
          - {key: vcluster.loft.sh/managed-by, operator: Exists}
      - matchExpressions:
          - {key: "k8s:io.kubernetes.pod.namespace", operator: Exists}
          - {key: io.cilium.k8s.policy.cluster, operator: Exists}
          - {key: "k8s:io.kubernetes.pod.namespace", operator: NotIn, values: [acme]}
      - matchExpressions:
          - {key: "k8s:io.kubernetes.pod.namespace", operator: Exists}
          - {key: io.cilium.k8s.policy.cluster, operator: Exists}
          - {key: catalyst.openova.io/component, operator: NotIn, values: ["$gate"]}
  - fromEndpoints:
      - matchExpressions:
          - {key: "k8s:io.kubernetes.pod.namespace", operator: Exists}
          - {key: io.cilium.k8s.policy.cluster, operator: Exists}
    toPorts:
      - ports:
          - {port: "$tools", protocol: TCP}
EOF
)"
got="$(yq -p json -o json '.spec | sort_keys(..)' <<<"$deny")"
diff <(echo "$want") <(echo "$got") >&2 || fail "the rule is not the expected one, see the lines above"

echo "[only-the-gate] Case 2: with the gate nobody is admitted by this chart"
got="$(policies ingress)"
[ -z "$got" ] || fail "a policy admits somebody to the workspace beside the gate: $got"

echo "[only-the-gate] Case 3: without the gate the gateway is admitted, nothing is denied"
out="$(render --set oidcGate.enabled=false)"
got="$(policies ingressDeny)"
[ -z "$got" ] || fail "without the gate a policy denies: $got"
got="$(policies ingress | yq -p json '[.spec.ingress[].fromEntities[]] | join(" ")')"
[ "$got" = ingress ] || fail "without the gate the gateway is not admitted: '$got'"

echo "[only-the-gate] Case 4: the rule stays without allowGatewayEntity"
out="$(render --set networkPolicy.ingress.allowGatewayEntity=false)"
got="$(policies ingressDeny)"
[ "$got" = "$deny" ] || fail "with allowGatewayEntity=false the rule is another one: '${got:-none}'"

echo "[only-the-gate] PASS"
