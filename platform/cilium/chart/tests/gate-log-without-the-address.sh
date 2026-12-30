#!/usr/bin/env bash
# bp-cilium: the log of the sign-in gate holds no request address.
#
# oauth2-proxy writes the path and the query of every request by default, and
# the query can carry a one-time code or a token. For every container of the
# render that runs the program:
#   1. --request-logging-format is given once, uses only the variables listed
#      here (RequestURI is the address) and keeps host, method, status, size
#      and duration.
#   2. --standard-logging-format is given once and is the one that leaves out
#      the text of the lines that quote a request.
# After that broken renders must each fail, so a test that cannot fail does
# not pass.
#
# Usage: gate-log-without-the-address.sh [chart dir]
# Needs helm, yq (v4) and bash; no cluster.
set -euo pipefail
chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
helm="${HELM_BIN:-helm}"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

# The seven kinds templates/gateway-api-kinds-required.yaml refuses to render without.
GWAPI_V1_KINDS="gateway.networking.k8s.io/v1/GatewayClass,gateway.networking.k8s.io/v1/Gateway,gateway.networking.k8s.io/v1/HTTPRoute,gateway.networking.k8s.io/v1/GRPCRoute,gateway.networking.k8s.io/v1/TLSRoute,gateway.networking.k8s.io/v1/ReferenceGrant,gateway.networking.k8s.io/v1/BackendTLSPolicy"
if [ ! -d "$chart_dir/charts" ] || [ -z "$(ls -A "$chart_dir/charts")" ]; then
  (cd "$chart_dir" && bash ../../../scripts/helm-dep.sh build . >/dev/null)
fi
"$helm" template cilium "$chart_dir" --namespace kube-system --api-versions "$GWAPI_V1_KINDS" \
  --set catalystOverlay.hubbleUI.enabled=true \
  --set catalystOverlay.hubbleUI.auth=oidc \
  --set catalystOverlay.hubbleUI.sovereignFQDN=smoke.example.com \
  --set cilium.clustermesh.apiserver.service.lbIpam.enabled=false >"$tmp/render.yaml"

standard='[{{.Timestamp}}] [{{.File}}] {{if or (eq (printf "%.11s" .File) "director.go") (eq (printf "%.12s" .File) "validator.go") (eq (printf "%.2s" .Message) "&{")}}(request data left out){{else}}{{.Message}}{{end}}'
gates='select(.kind == "Deployment") | .spec.template.spec.containers[] | select(.image == "*oauth2-proxy*")'

# judge <render>: prints the first fault and returns 1, or returns 0.
judge() {
  local n i args format rest v
  n="$(yq ea "[$gates] | length" "$1")"
  [ "$n" = 1 ] || { echo "the render has $n gates, expected 1"; return 1; }
  for ((i = 0; i < n; i++)); do
    args="$(yq ea "[$gates] | .[$i].args[]" "$1")"
    [ "$(grep -c '^--request-logging-format=' <<<"$args")" = 1 ] || { echo "gate $i: not one request format"; return 1; }
    format="$(sed -n 's/^--request-logging-format=//p' <<<"$args")"
    rest="$format"
    for v in Client Host Protocol RequestDuration RequestID RequestMethod ResponseSize StatusCode Timestamp Upstream UserAgent Username; do
      rest="${rest//"{{.$v}}"/}"
    done
    case "$rest" in *'{{'*) echo "gate $i: the request format uses more than the listed variables: $rest"; return 1 ;; esac
    for v in Host RequestMethod StatusCode ResponseSize RequestDuration; do
      case "$format" in *"{{.$v}}"*) ;; *) echo "gate $i: the request format lost $v"; return 1 ;; esac
    done
    [ "$(sed -n 's/^--standard-logging-format=//p' <<<"$args")" = "$standard" ] \
      || { echo "gate $i: the standard format is not the one that leaves out request data"; return 1; }
  done
}

fault="$(judge "$tmp/render.yaml")" || { echo "FAIL: $fault" >&2; exit 1; }
echo "[gate-log-without-the-address] the log of 1 gate(s) holds no request address"

# broken <name> <sed edit of the render> <expected fault>
broken() {
  sed "$2" "$tmp/render.yaml" >"$tmp/$1.yaml"
  if fault="$(judge "$tmp/$1.yaml")"; then echo "FAIL: broken render $1 passes" >&2; exit 1; fi
  case "$fault" in *"$3"*) echo "  ok: $1 fails" ;; *) echo "FAIL: $1 failed for another reason: $fault" >&2; exit 1 ;; esac
}
broken no-request-format '/--request-logging-format=/d' "not one request format"
broken address-in-the-format 's/{{.Upstream}}/{{.RequestURI}}/' "more than the listed variables"
broken address-in-another-spelling 's/{{.Upstream}}/{{ .RequestURI }}/' "more than the listed variables"
broken no-status 's/{{.StatusCode}} //' "lost StatusCode"
broken no-standard-format '/--standard-logging-format=/d' "standard format"
echo "[gate-log-without-the-address] PASS"
