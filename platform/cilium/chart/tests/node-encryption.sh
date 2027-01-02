#!/usr/bin/env bash
# bp-cilium: how the traffic between nodes is encrypted.
#
#   1. The chart's own values encrypt with WireGuard, the nodes' own addresses
#      included, and ask for no shared key.
#   2. The values the first boot writes on a given machine whose kernel has no
#      WireGuard give IPsec: the agents mount their key as a file from the
#      Secret the first boot made, and the chart makes none. The MTU is the
#      node interface's, as with WireGuard: Cilium 1.20.4 takes off what it
#      needs itself (95 bytes for WireGuard, 77 for IPsec).
#   3. Nothing but the lines that say how is different between the two.
#   4. The chart without its rule renders the same: for a cluster with WireGuard
#      the rule changes nothing.
#   5. Values the agents would take and not do fail the render, each with its
#      own reason; the same values without the one wrong part render.
#
# Usage: bash tests/node-encryption.sh [CHART_DIR]. Needs helm and yq (v4).
set -euo pipefail
# The seven kinds templates/gateway-api-kinds-required.yaml refuses to render without.
GWAPI_V1_KINDS="gateway.networking.k8s.io/v1/GatewayClass,gateway.networking.k8s.io/v1/Gateway,gateway.networking.k8s.io/v1/HTTPRoute,gateway.networking.k8s.io/v1/GRPCRoute,gateway.networking.k8s.io/v1/TLSRoute,gateway.networking.k8s.io/v1/ReferenceGrant,gateway.networking.k8s.io/v1/BackendTLSPolicy"

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
cd "$CHART_DIR"
if [ ! -d charts ] || [ -z "$(ls -A charts 2> /dev/null)" ]; then
  helm dependency build > /dev/null
fi

fail() { echo "FAIL: $1" >&2; exit 1; }

# render <out> <helm args...>
render() {
  local out=$1
  shift
  helm template cilium . --api-versions "$GWAPI_V1_KINDS" --namespace kube-system \
    --set cilium.ipv4NativeRoutingCIDR=10.40.0.0/13 "$@" > "$out" 2> "$out.err"
}

# setting <file> <key>: the value of a key of cilium-config, empty if absent.
setting() {
  K="$2" yq ea 'select(.kind == "ConfigMap" and .metadata.name == "cilium-config") | .data[strenv(K)] // ""' "$1"
}

# expect <file> <key> <value>
expect() {
  local got
  got="$(setting "$1" "$2")"
  [ "$got" = "$3" ] || fail "cilium-config $2 is '$got', expected '$3'"
}

# key_mounts <file>: the Secret the agents mount at /etc/ipsec, empty if none.
key_mounts() {
  yq ea 'select(.kind == "DaemonSet" and .metadata.name == "cilium") | .spec.template.spec |
    (.containers[] | select(.name == "cilium-agent") | .volumeMounts[] | select(.mountPath == "/etc/ipsec") | .name) as $v |
    .volumes[] | select(.name == $v) | .secret.secretName' "$1"
}

ipsec=(--set cilium.encryption.type=ipsec --set cilium.encryption.nodeEncryption=false)

render "$TMP/wireguard.yaml" || fail "the chart's own values do not render: $(cat "$TMP/wireguard.yaml.err")"
expect "$TMP/wireguard.yaml" enable-wireguard true
expect "$TMP/wireguard.yaml" encrypt-node true
expect "$TMP/wireguard.yaml" enable-ipsec ""
expect "$TMP/wireguard.yaml" mtu 1500
[ -z "$(key_mounts "$TMP/wireguard.yaml")" ] || fail "WireGuard mounts a shared key"
echo "  ok  the chart's own values: WireGuard"

render "$TMP/ipsec.yaml" "${ipsec[@]}" || fail "IPsec does not render: $(cat "$TMP/ipsec.yaml.err")"
expect "$TMP/ipsec.yaml" enable-ipsec true
expect "$TMP/ipsec.yaml" ipsec-key-file /etc/ipsec/keys
expect "$TMP/ipsec.yaml" enable-wireguard ""
expect "$TMP/ipsec.yaml" mtu 1500
expect "$TMP/ipsec.yaml" routing-mode native
[ "$(key_mounts "$TMP/ipsec.yaml")" = cilium-ipsec-keys ] || fail "the agents do not mount the Secret cilium-ipsec-keys"
[ -z "$(yq ea 'select(.kind == "Secret" and .metadata.name == "cilium-ipsec-keys") | .metadata.name' "$TMP/ipsec.yaml")" ] || fail "the chart makes the key itself"
echo "  ok  the values of a machine without WireGuard: IPsec"

# Every render makes the certificates of Hubble anew, and the checksum follows
# the settings; "secret:" alone opens the volume of the key.
diff "$TMP/wireguard.yaml" "$TMP/ipsec.yaml" | grep '^[<>]' |
  grep -v -i -E 'ipsec|wireguard|encrypt|(ca|tls)\.(crt|key): |configmap-checksum: |^> +secret:$' > "$TMP/other" || true
[ ! -s "$TMP/other" ] || fail "more than the encryption differs: $(cut -c1-60 "$TMP/other")"
echo "  ok  nothing else differs"

cp -a "$CHART_DIR" "$TMP/without"
rm "$TMP/without/templates/node-encryption.yaml"
(cd "$TMP/without" && render "$TMP/without.yaml") || fail "the chart without its rule does not render"
diff "$TMP/wireguard.yaml" "$TMP/without.yaml" | grep '^[<>]' | grep -v -E '(ca|tls)\.(crt|key): |configmap-checksum: ' > "$TMP/other" || true
[ ! -s "$TMP/other" ] || fail "the rule changes the chart's own values: $(cut -c1-60 "$TMP/other")"
echo "  ok  the rule itself renders nothing"

# refused <what> <reason> <helm args...>
refused() {
  local what=$1 reason=$2
  shift 2
  if render "$TMP/refused.yaml" "$@"; then fail "$what renders"; fi
  grep -qF "$reason" "$TMP/refused.yaml.err" || fail "$what is refused for another reason: $(cat "$TMP/refused.yaml.err")"
  echo "  ok  refused: $what"
}
mesh=(--set cilium.clustermesh.useAPIServer=true --set cilium.cluster.name=a --set cilium.cluster.id=1)
peers=(--set cilium.clustermesh.config.enabled=true --set cilium.cluster.name=a --set cilium.cluster.id=1)
refused "a third way" "encrypted with wireguard or with ipsec" --set cilium.encryption.type=ztunnel
refused "no way named" "encrypted with wireguard or with ipsec" --set cilium.encryption.type=
refused "IPsec that says it covers the nodes" "nodeEncryption is on with type ipsec" --set cilium.encryption.type=ipsec
refused "IPsec with the mesh's API server" "the cluster mesh is on" "${ipsec[@]}" "${mesh[@]}"
refused "IPsec with the mesh's peers" "the cluster mesh is on" "${ipsec[@]}" "${peers[@]}"
render "$TMP/mesh.yaml" "${mesh[@]}" || fail "WireGuard with a mesh does not render: $(cat "$TMP/mesh.yaml.err")"
render "$TMP/off.yaml" --set cilium.encryption.enabled=false || fail "a machine alone without encryption does not render: $(cat "$TMP/off.yaml.err")"
expect "$TMP/off.yaml" enable-wireguard ""
expect "$TMP/off.yaml" enable-ipsec ""
echo "PASS: node encryption"
