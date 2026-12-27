#!/usr/bin/env bash
# bp-network-policies: the serving probes of the Application controller and of
# the continuum observer (core/controllers/pkg/serving/gateway_address.go) dial
# the gateway from inside, at the load balancer addresses in the status of its
# Service, on 443 or 8443. Kit slot 26 is filled as Flux fills it, and rendered
# with catalyst-system enforced, for a single region and for the first and the
# second region of a pair, whose slots differ in the mesh peer they name:
#   G1  Every pod of the namespace, so both callers, reaches the gateway by the
#       entities ingress, host and remote-node: Cilium judges a node's address by
#       its entity and never by a range.
#   G2  With the network registry, the edge address of each region is admitted
#       once, as a single address: there a cloud's load balancer may stand.
#   G3  Without the registry no address is named, and the rule of G1 stands.
#
# Usage: bash tests/gateway-from-inside.sh [CHART_DIR]
# Needs: bash, helm, jq, yq v4. No cluster.
export KUBECONFIG=/dev/null
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
REPO="$(cd "$CHART_DIR/../../.." && pwd)"
SLOT="$REPO/clusters/_template/bootstrap-kit/26-network-policies.yaml"
SCRATCH="${TMPDIR:-/tmp}"
TMP="$(mktemp -d "$SCRATCH/np-gateway-inside.XXXXXX")"
trap 'rm -rf "$TMP"' EXIT

fails=0
is() { # WHAT GOT WANT
  if [ "$2" = "$3" ]; then printf 'ok   %s\n' "$1"
  else printf "FAIL: %s: got '%s', want '%s'\n" "$1" "$2" "$3"; fails=$((fails + 1)); fi
}

# render <mesh peers JSON> <registry JSON>: allow-catalyst-system of the region
# with those peers into $TMP/allow.yaml.
render() {
  sed -e "s|\${CILIUM_MESH_PEERS_JSON:=\[\]}|$1|g" -e 's|${SOVEREIGN_FQDN}|t01.example.org|g' \
    -e 's/${[A-Z0-9_]*:[=-]\([^{}]*\)}/\1/g' "$SLOT" > "$TMP/slot.yaml"
  yq 'select(.kind == "HelmRelease") | .spec.values' "$TMP/slot.yaml" > "$TMP/values.yaml"
  helm template np "$CHART_DIR" --skip-tests -f "$TMP/values.yaml" --set 'enforcedNamespaces={catalyst-system}' \
    --set-json "networkRegistry=$(printf '%s' "$2" | jq -Rs .)" > "$TMP/out.yaml"
  yq 'select(.kind == "CiliumClusterwideNetworkPolicy" and .metadata.name == "allow-catalyst-system")' "$TMP/out.yaml" > "$TMP/allow.yaml"
  [ -s "$TMP/allow.yaml" ] || { echo "FAIL: allow-catalyst-system is not rendered"; exit 1; }
}

# The rules of the whole namespace: .spec, or in the form with a list the entry
# whose selector names no pod label.
whole='(.spec, .specs[]) | select(. != null) | select((.endpointSelector.matchLabels | keys) == ["io.kubernetes.pod.namespace"]) | .egress[]'
entities() { yq -N -o=json -I=0 "$whole"' | select((.toEntities // []) | contains(["host"])) | [.toEntities, .toPorts]' "$TMP/allow.yaml"; }
edges() { yq -N -o=json -I=0 "$whole"' | select(.toCIDR != null) | select(.toPorts[].ports[].port == "8443") | [.toCIDR, .toPorts]' "$TMP/allow.yaml"; }

ports='[{"ports":[{"port":"443","protocol":"TCP"},{"port":"8443","protocol":"TCP"}]}]'
one='{"regions":[{"edgeAddress":"203.0.113.10"}]}'
two='{"regions":[{"edgeAddress":"203.0.113.10"},{"edgeAddress":"198.51.100.20"}]}'
same='{"regions":[{"edgeAddress":"203.0.113.10"},{"edgeAddress":"203.0.113.10"}]}'

for role in single first second; do
  case "$role" in
    single) peers='[]' ;;
    first) peers='[{"name":"region-b","port":2379,"ips":["198.51.100.20"]}]' ;;
    second) peers='[{"name":"region-a","port":2379,"ips":["203.0.113.10"]}]' ;;
  esac
  render "$peers" ""
  is "slot 26 of the region $role names its peers" "$(yq -o=json -I=0 '.meshPeers' "$TMP/values.yaml")" "$peers"
  is "G1 $role: every pod reaches the gateway by its entities" "$(entities)" "[[\"ingress\",\"host\",\"remote-node\"],$ports]"
  is "G3 $role: without a registry no address is named" "$(edges)" ""
  render "$peers" "$one"
  is "G2 $role: the edge address of one region" "$(edges)" "[[\"203.0.113.10/32\"],$ports]"
  render "$peers" "$two"
  is "G2 $role: the edge addresses of two regions" "$(edges)" "[[\"203.0.113.10/32\",\"198.51.100.20/32\"],$ports]"
  render "$peers" "$same"
  is "G2 $role: an address two regions share is named once" "$(edges)" "[[\"203.0.113.10/32\"],$ports]"
done

[ "$fails" -eq 0 ] || { printf '%s check(s) failed\n' "$fails"; exit 1; }
