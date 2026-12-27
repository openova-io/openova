#!/usr/bin/env bash
# bp-cilium: a person who does not get in at the gate of the network observer
# (Hubble) reads what happened, and the sign-in page can name the application.
#
# A sign-in may take an hour, the proxy reads its page from the mounted
# ConfigMap, that ConfigMap holds the page of this chart, a changed page starts
# the proxy again, and the sign-in client is registered with the name of the
# application. platform/oidc-gate/chart/tests/gate-page-render.sh holds that the
# two charts have the same page.
#
# Usage: gate-page-render.sh [chart dir]
# Needs helm, yq (v4) and bash; no cluster.
set -euo pipefail
chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
helm="${HELM_BIN:-helm}"
fail() { echo "[gate-page] FAIL: $*" >&2; exit 1; }

# The seven kinds templates/gateway-api-kinds-required.yaml refuses to render without.
GWAPI_V1_KINDS="gateway.networking.k8s.io/v1/GatewayClass,gateway.networking.k8s.io/v1/Gateway,gateway.networking.k8s.io/v1/HTTPRoute,gateway.networking.k8s.io/v1/GRPCRoute,gateway.networking.k8s.io/v1/TLSRoute,gateway.networking.k8s.io/v1/ReferenceGrant,gateway.networking.k8s.io/v1/BackendTLSPolicy"
if [ ! -d "$chart_dir/charts" ] || [ -z "$(ls -A "$chart_dir/charts")" ]; then
  (cd "$chart_dir" && bash ../../../scripts/helm-dep.sh build . >/dev/null)
fi
render="$("$helm" template cilium "$chart_dir" --namespace kube-system --api-versions "$GWAPI_V1_KINDS" \
  --set catalystOverlay.hubbleUI.enabled=true \
  --set catalystOverlay.hubbleUI.auth=oidc \
  --set catalystOverlay.hubbleUI.sovereignFQDN=smoke.example.com \
  --set cilium.clustermesh.apiserver.service.lbIpam.enabled=false)"
page="$chart_dir/files/gate-error.html"

gate() { yq "select(.kind == \"Deployment\" and .metadata.name == \"hubble-ui-oauth2-proxy\") | .spec.template | $1" <<<"$render"; }
args="$(gate '.spec.containers[0].args[]')"
[ -n "$args" ] || fail "the render has no gate"
grep -qx -- '--cookie-csrf-expire=1h' <<<"$args" || fail "a sign-in may not take an hour"
dir="$(sed -n 's/^--custom-templates-dir=//p' <<<"$args")"
volume="$(dir="$dir" gate '.spec.containers[0].volumeMounts[] | select(.mountPath == strenv(dir)) | .name')"
[ -n "$dir" ] && [ -n "$volume" ] || fail "nothing is mounted where the proxy looks for its page ('$dir')"
map="$(volume="$volume" gate '.spec.volumes[] | select(.name == strenv(volume)) | .configMap.name')"
got="$(map="$map" yq 'select(.kind == "ConfigMap" and .metadata.name == strenv(map)) | .data["error.html"]' <<<"$render")"
[ "$got" = "$(cat "$page")" ] || fail "the ConfigMap '$map' does not hold the page of the chart"
[ "$(gate '.metadata.annotations["checksum/pages"]')" = "$(sha256sum <"$page" | cut -d' ' -f1)" ] \
  || fail "a changed page does not start the proxy again"

name="$(yq -N 'select(.kind == "ConfigMap" and .data["client.json"] != null) | .data["client.json"] | from_json | .name' <<<"$render")"
[ "$name" = "Cilium Hubble UI" ] || fail "the sign-in client is registered as: $name"
echo "[gate-page] PASS"
