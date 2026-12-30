#!/usr/bin/env bash
# bp-agenity — the phones of a workspace come past its sign-in gate, and nothing
# else does.
#
#   1. Without phones.enabled there is no port, no route and no value for them.
#   2. With it the gateway sends exactly /v2/rooms and /phone to the phones' port,
#      and everything else to the gate.
#   3. The gateway may call that one port of the workspace and no other.
#   4. The daemon listens there, and the code on the page names the public host.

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

echo "[phones-come-past-the-gate] Case 1: off"
off="$(render)"
if grep -niE "phones|/v2/rooms|8083" <<<"$off"; then fail "something of the phones is there without phones.enabled"; fi

echo "[phones-come-past-the-gate] Case 2: the routes"
on="$(render --set phones.enabled=true)"
same "the paths to the workspace itself" \
  "$(yq -N 'select(.kind == "HTTPRoute") | .spec.rules[] | select(.backendRefs[0].name == "agenity-bp-agenity") | (.matches[].path | .type + " " + .value) + " " + (.backendRefs[0].port | tostring)' <<<"$on" | sort)" \
  "Exact /phone 8083
PathPrefix /v2/rooms 8083"
same "the paths to the gate" \
  "$(yq -N 'select(.kind == "HTTPRoute") | .spec.rules[] | select(.backendRefs[0].name == "oidc-gate-agenity-acme") | .matches[].path | .type + " " + .value' <<<"$on")" \
  "PathPrefix /"
same "the port of the Service" "$(yq -N 'select(.kind == "Service" and .metadata.name == "agenity-bp-agenity") | .spec.ports[] | select(.name == "phones") | (.port | tostring) + " " + .targetPort' <<<"$on")" "8083 phones"

echo "[phones-come-past-the-gate] Case 3: the gateway's way to the Pod"
policy='select(.kind == "CiliumNetworkPolicy" and .metadata.name == "agenity-bp-agenity-only-the-gate") | .spec.ingressDeny'
same "what the gateway may not call" "$(yq -N "$policy"'[] | select(.fromEntities[] == "ingress") | .toPorts[].ports[] | (.port | tostring) + "-" + (.endPort | tostring) + " " + .protocol' <<<"$on")" "1-8082 ANY
8084-65535 ANY"
same "who may call nothing" "$(yq -N "$policy"'[] | select(has("toPorts") | not) | .fromEntities // [] | .[]' <<<"$on")" "remote-node
world"
same "the other refusals" "$(yq -N -o json -I 0 "$policy"' | map(select(has("fromEndpoints")))' <<<"$on")" "$(yq -N -o json -I 0 "$policy"' | map(select(has("fromEndpoints")))' <<<"$off")"

echo "[phones-come-past-the-gate] Case 4: the daemon"
same "its values" "$(yq -N 'select(.kind == "StatefulSet") | .spec.template.spec.containers[].env[] | select(.name == "CHEPHERD_PHONES_*") | .name + "=" + .value' <<<"$on")" "CHEPHERD_PHONES_LISTEN=:8083
CHEPHERD_PHONES_ADDRESS=https://agenity.acme.example.com"

echo "PASS: only the phones come past the gate, to a port of their own"
