#!/usr/bin/env bash
# bp-cilium — G117.5 W3.D1 #2744 Hubble UI decorative-gate removal guard.
#
# Verifies:
#   1. The HTTPRoute no longer emits the misleading
#      `catalyst.openova.io/hubble-ui-auth` annotation that pre-this-fix
#      defaulted to `oidc` while NO OIDC enforcement filter was actually
#      attached — security theater per Aux-2 audit.
#   2. The default `catalystOverlay.hubbleUI.auth` value is `none` (not
#      `oidc`) so operators consciously accept the unauthenticated
#      exposure until the planned oauth2-proxy sidecar Wave lands.

set -euo pipefail
# The seven kinds templates/gateway-api-kinds-required.yaml refuses to render without.
GWAPI_V1_KINDS="gateway.networking.k8s.io/v1/GatewayClass,gateway.networking.k8s.io/v1/Gateway,gateway.networking.k8s.io/v1/HTTPRoute,gateway.networking.k8s.io/v1/GRPCRoute,gateway.networking.k8s.io/v1/TLSRoute,gateway.networking.k8s.io/v1/ReferenceGrant,gateway.networking.k8s.io/v1/BackendTLSPolicy"

chart_dir="$(cd "$(dirname "$0")/.." && pwd)"
helm="${HELM_BIN:-helm}"

"$helm" dependency build "$chart_dir" >/dev/null 2>&1 || true

base_args=(
  --api-versions "$GWAPI_V1_KINDS"
  --set catalystOverlay.hubbleUI.enabled=true
  --set catalystOverlay.hubbleUI.sovereignFQDN=smoke.example.com
  --set cilium.clustermesh.apiserver.service.lbIpam.enabled=false
)

out=$("$helm" template smoke "$chart_dir" "${base_args[@]}" --show-only templates/hubble-ui-httproute.yaml 2>/dev/null)

# ── Case 1: decorative annotation is GONE ─────────────────────────────────
echo "[g117-w3d1-hubble-decorative-gate-removed] Case 1: hubble-ui-auth annotation is gone"
if grep -q "catalyst.openova.io/hubble-ui-auth" <<<"$out"; then
  echo "FAIL: misleading hubble-ui-auth annotation still rendered" >&2
  echo "$out" | grep -B1 -A1 "hubble-ui-auth" >&2
  exit 1
fi
echo "  PASS"

# ── Case 2: default auth flipped to 'none' ────────────────────────────────
echo "[g117-w3d1-hubble-decorative-gate-removed] Case 2: catalystOverlay.hubbleUI.auth default is 'none'"
# Default check by reading values.yaml directly.
default_auth=$(python3 -c "
import yaml
with open('${chart_dir}/values.yaml') as f:
    d = yaml.safe_load(f)
print(d.get('catalystOverlay', {}).get('hubbleUI', {}).get('auth', ''))
")
if [ "$default_auth" != "none" ]; then
  echo "FAIL: catalystOverlay.hubbleUI.auth default is '$default_auth' (expected 'none')" >&2
  exit 1
fi
echo "  PASS (auth=$default_auth)"

# ── Case 3: HTTPRoute still renders the canonical hostname ───────────────
echo "[g117-w3d1-hubble-decorative-gate-removed] Case 3: HTTPRoute still renders hubble.<fqdn> hostname"
if ! grep -q '"hubble.smoke.example.com"' <<<"$out"; then
  echo "FAIL: HTTPRoute hostname missing or wrong" >&2
  exit 1
fi
echo "  PASS"

# ── Case 4: the route names the https port (NET-623) ─────────────────────
echo "[g117-w3d1-hubble-decorative-gate-removed] Case 4: the parentRef names the https port, not every listener"
if ! grep -qE '^      port: 443$' <<<"$out"; then
  echo "FAIL: the parentRef names no https port: hubble.<fqdn> would answer over plain HTTP" >&2
  exit 1
fi
# NET-629: the Gateway changes its https port while the firewall is switched on
# or off; the route names both ports, whichever of the two the kit gives it.
for port in 443 8444; do
  got=$("$helm" template smoke "$chart_dir" "${base_args[@]}" --set "catalystOverlay.hubbleUI.gatewayRef.port=$port" \
    --show-only templates/hubble-ui-httproute.yaml | yq '[.spec.parentRefs[] | .namespace + "/" + .name + ":" + (.port | tostring)] | sort | join(" ")')
  if [ "$got" != "kube-system/cilium-gateway:443 kube-system/cilium-gateway:8444" ]; then
    echo "FAIL: with port $port the route names '$got', want the Gateway on 443 and on 8444, once each" >&2
    exit 1
  fi
done
echo "  PASS"

echo "[bp-cilium G117.5 W3.D1 hubble decorative-gate removal] All cases PASS"
