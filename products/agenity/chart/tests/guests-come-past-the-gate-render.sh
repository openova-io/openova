#!/usr/bin/env bash
# bp-agenity — phones and invited Agenities come past the sign-in gate of a
# workspace, and nothing else does.
#
#   1. Without direct.enabled there is no port, no route and no value for them.
#   2. With it the gateway sends exactly /v2/rooms, /phone and /join to their port,
#      and everything else to the gate.
#   3. The gateway may call that one port of the workspace and no other.
#   4. The daemon listens there, and a code or an invitation names the public host.

set -euo pipefail

chart_dir="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
helm="${HELM_BIN:-helm}"

render() {
  "$helm" template agenity "$chart_dir" \
    --set "sovereignFqdn=acme.example.com" \
    --set "httpRoute.hostnames[0]=agenity.acme.example.com" \
    --set "oidcGate.issuerHost=sovereign.example.com" \
    --set "oidcGate.allowedGroups[0]=acme" \
    --api-versions "cilium.io/v2" \
    --api-versions "external-secrets.io/v1" \
    "$@"
}

fail() {
  echo "FAIL: $1" >&2
  exit 1
}

same() { [ "$2" = "$3" ] || fail "$1: '$2', not '$3'"; }

echo "[guests-come-past-the-gate] Case 1: off"
off="$(render)"
if grep -niE "/v2/rooms|_DIRECT_|8083" <<<"$off"; then fail "something for guests is there without direct.enabled"; fi

echo "[guests-come-past-the-gate] Case 2: the routes"
on="$(render --set direct.enabled=true)"
same "the paths to the workspace itself" \
  "$(yq -N 'select(.kind == "HTTPRoute") | .spec.rules[] | select(.backendRefs[0].name == "agenity-bp-agenity") | (.matches[].path | .type + " " + .value) + " " + (.backendRefs[0].port | tostring)' <<<"$on" | sort)" \
  "Exact /join 8083
Exact /phone 8083
PathPrefix /v2/rooms 8083"
same "the paths to the gate" \
  "$(yq -N 'select(.kind == "HTTPRoute") | .spec.rules[] | select(.backendRefs[0].name == "oidc-gate-agenity-acme") | .matches[].path | .type + " " + .value' <<<"$on")" \
  "PathPrefix /"
same "the port of the Service" "$(yq -N 'select(.kind == "Service" and .metadata.name == "agenity-bp-agenity") | .spec.ports[] | select(.name == "direct") | (.port | tostring) + " " + .targetPort' <<<"$on")" "8083 direct"

echo "[guests-come-past-the-gate] Case 3: the gateway's way to the Pod"
policy='select(.kind == "CiliumNetworkPolicy" and .metadata.name == "agenity-bp-agenity-only-the-gate") | .spec.ingressDeny'
# The gateway arrives as ingress or as remote-node, so both have the same one port.
for entity in ingress remote-node; do
  same "what $entity may not call" "$(yq -N "$policy"'[] | select(.fromEntities[] == "'"$entity"'") | .toPorts[].ports[] | (.port | tostring) + "-" + (.endPort | tostring) + " " + .protocol' <<<"$on")" "1-8082 ANY
8084-65535 ANY"
done
same "who may call nothing" "$(yq -N "$policy"'[] | select(has("toPorts") | not) | .fromEntities // [] | .[]' <<<"$on")" "world"
same "the other refusals" "$(yq -N -o json -I 0 "$policy"' | map(select(has("fromEndpoints")))' <<<"$on")" "$(yq -N -o json -I 0 "$policy"' | map(select(has("fromEndpoints")))' <<<"$off")"

echo "[guests-come-past-the-gate] Case 4: the daemon"
same "its values" "$(yq -N 'select(.kind == "StatefulSet") | .spec.template.spec.containers[].env[] | select(.name == "AGENITY_DIRECT_*") | .name + "=" + .value' <<<"$on")" "AGENITY_DIRECT_LISTEN=:8083
AGENITY_DIRECT_ADDRESS=https://agenity.acme.example.com"

echo "PASS: only guests come past the gate, to a port of their own"
