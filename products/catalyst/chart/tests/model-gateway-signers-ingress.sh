#!/usr/bin/env bash
# bp-catalyst-platform — the model gateway's controller, for the signer key set
# of agent tokens, and its proxy, for the role of the person behind a token
# (AIP-636), and no other pod of their namespace, reach catalyst-api on 8080.
# baseline-default-deny selects every pod of catalyst-system and its
# list of admitted namespaces does not name model-gateway, so a rule of its own
# (`specs` of the same object) carries the flow. Without it the gateway holds
# no keys and answers 401 to every agent token, and refuses each token that acts
# for a person. Each case below fails on a
# render that has no such rule, whose peer is widened to the namespace, or
# whose port is not the one the gateway's chart dials. yq v4.44.3, as in CI.
set -euo pipefail

chart_dir="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
gateway_chart="$chart_dir/../../../platform/model-gateway/chart"
helm dependency build --skip-refresh "$chart_dir" > /dev/null

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

fail() { echo "FAIL: $1" >&2; exit 1; }

is() { [ "$(yq "$2" "$4")" = "$3" ] || fail "$1: got '$(yq "$2" "$4")', want '$3'"; }

helm template smoke "$chart_dir" > "$tmp/all.yaml"
yq 'select(.kind == "CiliumNetworkPolicy" and .metadata.name == "baseline-default-deny" and .metadata.namespace == "catalyst-system")' "$tmp/all.yaml" > "$tmp/cnp.yaml"
[ -s "$tmp/cnp.yaml" ] || fail "the baseline of catalyst-system is not rendered"
yq '.specs[] | select([.ingress[].fromEndpoints[].matchLabels["k8s:io.kubernetes.pod.namespace"]] | contains(["model-gateway"]))' "$tmp/cnp.yaml" > "$tmp/rule.yaml"
[ -s "$tmp/rule.yaml" ] || fail "no rule admits the model gateway's controller to catalyst-api"

echo "[model-gateway-signers] Case 1: the rule selects the catalyst-api pods only"
is "endpointSelector" '.endpointSelector | to_json(0)' '{"matchLabels":{"app.kubernetes.io/name":"catalyst-api"}}' "$tmp/rule.yaml"
is "keys of the rule" 'keys | sort | to_json(0)' '["description","endpointSelector","ingress"]' "$tmp/rule.yaml"

echo "[model-gateway-signers] Case 2: two peers, the controller pods and the proxy pods of model-gateway"
is "ingress rules" '.ingress | length' "1" "$tmp/rule.yaml"
is "peers" '.ingress[0].fromEndpoints | length' "2" "$tmp/rule.yaml"
is "peer labels" '.ingress[0].fromEndpoints[0].matchLabels | to_json(0)' '{"k8s:io.kubernetes.pod.namespace":"model-gateway","k8s:app.kubernetes.io/name":"agentgateway"}' "$tmp/rule.yaml"
is "peer cluster key" '.ingress[0].fromEndpoints[0].matchExpressions | to_json(0)' '[{"key":"io.cilium.k8s.policy.cluster","operator":"Exists"}]' "$tmp/rule.yaml"
is "proxy labels" '.ingress[0].fromEndpoints[1].matchLabels | to_json(0)' '{"k8s:io.kubernetes.pod.namespace":"model-gateway","k8s:catalyst.openova.io/model-plane":"gateway"}' "$tmp/rule.yaml"
is "proxy cluster key" '.ingress[0].fromEndpoints[1].matchExpressions | to_json(0)' '[{"key":"io.cilium.k8s.policy.cluster","operator":"Exists"}]' "$tmp/rule.yaml"
is "other peer kinds" '.ingress[0] | keys | to_json(0)' '["fromEndpoints","toPorts"]' "$tmp/rule.yaml"
is "the namespace in the baseline's own rules" '[.spec.ingress[] | to_json(0) | select(test("model-gateway"))] | length' "0" "$tmp/cnp.yaml"
# The controller's pods take their name label from the dependency's name, unless
# the gateway's chart overrides it.
is "controller chart" '[.dependencies[] | select(.name == "agentgateway")] | length' "1" "$gateway_chart/Chart.yaml"
is "controller name override" '.agentgateway.nameOverride // ""' "" "$gateway_chart/values.yaml"
# The proxy's pods carry the label the gateway's chart gives them.
grep -q -x -F 'catalyst.openova.io/model-plane: gateway' "$gateway_chart/templates/_helpers.tpl" || fail "the gateway's chart no longer labels its proxy pods catalyst.openova.io/model-plane: gateway"

echo "[model-gateway-signers] Case 3: the port and Service the gateway's chart dials"
is "ports" '.ingress[0].toPorts | to_json(0)' '[{"ports":[{"port":"8080","protocol":"TCP"}]}]' "$tmp/rule.yaml"
is "key set address" '.auth.jwksURL' "http://catalyst-api.catalyst-system.svc.cluster.local:8080/api/v1/auth/signers.jwks" "$gateway_chart/values.yaml"

echo "PASS: only the model gateway's controller and its proxy reach catalyst-api, on TCP 8080 only"
