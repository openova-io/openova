#!/usr/bin/env bash
# bp-continuum — the observer of every region may reach that region's gateway
# from inside: 443 (shared gateway) and 8443 (console gateway) over TCP.
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>`.
set -euo pipefail
CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }

helm template continuum "$CHART_DIR" --namespace catalyst-system --set continuum.enabled=true --set continuum.region=region-a \
  --show-only templates/networkpolicy.yaml > "$TMP/np.yaml"

for port in 443 8443; do
  echo "[observer-gateway] TCP $port is open to any address (an edge node or a cloud balancer)"
  [ "$(yq "[.spec.egress[] | select(has(\"to\") | not) | .ports[] | select(.port == $port and .protocol == \"TCP\")] | length" "$TMP/np.yaml")" = "1" ] || fail "the NetworkPolicy does not open TCP $port to the gateway"
done
echo "[observer-gateway] no egress rule is without a port"
[ "$(yq '[.spec.egress[] | select((.ports // []) | length == 0)] | length' "$TMP/np.yaml")" = "0" ] || fail "an egress rule opens every port"

echo "PASS: the observer reaches its region's gateway on 443 and 8443"
