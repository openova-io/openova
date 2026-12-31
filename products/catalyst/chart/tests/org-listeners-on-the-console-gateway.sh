#!/usr/bin/env bash
# bp-catalyst-platform: the organization-controller writes an Organization's
# listener pair, console route and redirect onto the Gateway the console's own
# routes name (ingress.gateway.parentRef). Without console isolation that is
# the shared cilium-gateway; a pair on cilium-gateway-console takes no request
# there, and the Organization's hosts answer nothing. Cases:
#   1. The default render gives the controller and catalyst-api
#      CATALYST_CONSOLE_GATEWAY_NAME cilium-gateway-console and _NAMESPACE
#      kube-system, their own defaults: no Sovereign with console isolation
#      changes.
#   2. ingress.gateway.parentRef.name=cilium-gateway gives the controller and
#      catalyst-api cilium-gateway, the same Gateway the console's HTTPRoute
#      names: the listener pair and the application routes meet on it.
#   3. Kit slot 13 passes the kit key SOVEREIGN_CONSOLE_GATEWAY to
#      ingress.gateway.parentRef.name.
# Usage: bash org-listeners-on-the-console-gateway.sh [CHART_DIR]. Needs helm
# and yq (v4). Exit 0 pass.
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
ROOT="$(cd "$CHART_DIR/../../.." && pwd)"
SLOT="$ROOT/clusters/_template/bootstrap-kit/13-bp-catalyst-platform.yaml"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

fail() { echo "FAIL: $1" >&2; exit 1; }

cd "$CHART_DIR"
if [ ! -d charts ] || [ -z "$(ls -A charts 2> /dev/null)" ]; then
  bash "$ROOT/scripts/helm-dep.sh" build . > /dev/null
fi

render() {
  helm template smoke . --set global.sovereignFQDN=t1.omani.works \
    --set ingress.hosts.console.host=console.t1.omani.works --set ingress.hosts.api.host=api.t1.omani.works "$@" > "$TMP/r.yaml"
}
# ctl <name>: the value of env <name> of the organization-controller's container.
ctl() {
  yq ea "select(.kind == \"Deployment\" and .metadata.name == \"catalyst-organization-controller\") | .spec.template.spec.containers[0].env[] | select(.name == \"$1\") | .value" "$TMP/r.yaml"
}
# api <name>: the value of env <name> of catalyst-api, which parents an
# Organization's application routes (bp-agenity, bp-openova-mcp, the initial
# Applications) to the same Gateway.
api() {
  yq ea "select(.kind == \"Deployment\" and .metadata.name == \"catalyst-api\") | .spec.template.spec.containers[] | select(.name == \"catalyst-api\") | .env[] | select(.name == \"$1\") | .value" "$TMP/r.yaml"
}
# console_parent: the parentRef names of the console's HTTPRoute catalyst-ui.
console_parent() {
  yq ea 'select(.kind == "HTTPRoute" and .metadata.name == "catalyst-ui") | .spec.parentRefs[].name' "$TMP/r.yaml" | sort -u
}

echo "[org-listeners] Case 1: the default render keeps the controller's own defaults"
render
[ "$(yq ea 'select(.kind == "Deployment" and .metadata.name == "catalyst-organization-controller") | .metadata.name' "$TMP/r.yaml")" = catalyst-organization-controller ] ||
  fail "the render holds no Deployment catalyst-organization-controller"
[ "$(ctl CATALYST_CONSOLE_GATEWAY_NAME)" = cilium-gateway-console ] || fail "default CATALYST_CONSOLE_GATEWAY_NAME is '$(ctl CATALYST_CONSOLE_GATEWAY_NAME)', want cilium-gateway-console"
[ "$(ctl CATALYST_CONSOLE_GATEWAY_NAMESPACE)" = kube-system ] || fail "default CATALYST_CONSOLE_GATEWAY_NAMESPACE is '$(ctl CATALYST_CONSOLE_GATEWAY_NAMESPACE)', want kube-system"
[ "$(console_parent)" = cilium-gateway-console ] || fail "the console route names '$(console_parent)', want cilium-gateway-console"
[ "$(api CATALYST_CONSOLE_GATEWAY_NAME)" = cilium-gateway-console ] || fail "catalyst-api CATALYST_CONSOLE_GATEWAY_NAME is '$(api CATALYST_CONSOLE_GATEWAY_NAME)', want cilium-gateway-console"
[ "$(api CATALYST_CONSOLE_GATEWAY_NAMESPACE)" = kube-system ] || fail "catalyst-api CATALYST_CONSOLE_GATEWAY_NAMESPACE is '$(api CATALYST_CONSOLE_GATEWAY_NAMESPACE)', want kube-system"

echo "[org-listeners] Case 2: without console isolation the controller follows the console's routes onto cilium-gateway"
render --set ingress.gateway.parentRef.name=cilium-gateway
[ "$(ctl CATALYST_CONSOLE_GATEWAY_NAME)" = cilium-gateway ] || fail "CATALYST_CONSOLE_GATEWAY_NAME is '$(ctl CATALYST_CONSOLE_GATEWAY_NAME)', want cilium-gateway"
[ "$(console_parent)" = "$(ctl CATALYST_CONSOLE_GATEWAY_NAME)" ] ||
  fail "the console route names '$(console_parent)', the controller '$(ctl CATALYST_CONSOLE_GATEWAY_NAME)': they must be one Gateway"
[ "$(api CATALYST_CONSOLE_GATEWAY_NAME)" = cilium-gateway ] ||
  fail "catalyst-api CATALYST_CONSOLE_GATEWAY_NAME is '$(api CATALYST_CONSOLE_GATEWAY_NAME)': the application routes must name the controller's Gateway"

echo "[org-listeners] Case 3: kit slot 13 passes SOVEREIGN_CONSOLE_GATEWAY to ingress.gateway.parentRef.name"
got="$(yq ea 'select(.kind == "HelmRelease") | .spec.values.ingress.gateway.parentRef.name' "$SLOT")"
[ "$got" = '${SOVEREIGN_CONSOLE_GATEWAY:-cilium-gateway-console}' ] || fail "slot 13 sets ingress.gateway.parentRef.name to '$got'"

echo "[org-listeners] PASS"
