#!/usr/bin/env bash
# sign-in-bridge-on-console-host.sh — the console host answers the browser step
# of the sign-in bridge.
#
# The console session cookie belongs to the console host alone, so the bridge
# (/oidc/auth of catalyst-api) reads it there; the API host sends the browser
# to that address. Without the route the browser would get the console's page
# instead and no application sign-in would finish.
#
#   1. The HTTPRoute catalyst-ui of this chart and its region-b mirror in
#      platform/catalyst-edge-routes hold exactly one rule under /oidc: an
#      Exact match on /oidc/auth with the one backend catalyst-api:8080. The
#      bridge's other endpoints are not served on the console host.
#   2. Vacuity, per chart: the check fails on a render without the rule, on one
#      whose rule goes to another backend, and on one whose match is a prefix.
#
# helm and yq only: the assertions read the rendered rules.
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
REPO="$(cd "$CHART_DIR/../../.." && pwd)"
EDGE_DIR="$REPO/platform/catalyst-edge-routes/chart"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
HOSTS=(--set ingress.hosts.console.host=console.example.test --set ingress.hosts.api.host=api.example.test)

for dir in "$CHART_DIR" "$EDGE_DIR"; do
  bash "$REPO/scripts/helm-dep.sh" build "$dir" > /dev/null
done
helm template bridge "$CHART_DIR" --show-only templates/httproute.yaml "${HOSTS[@]}" > "$TMP/a.yaml"
helm template bridge "$EDGE_DIR" --show-only templates/httproute.yaml --set ingress.gateway.enabled=true "${HOSTS[@]}" > "$TMP/b.yaml"

ROUTE='select(.kind == "HTTPRoute" and .metadata.name == "catalyst-ui")'
RULE='select(.matches[].path.value == "/oidc*")'
WANT="Exact /oidc/auth catalyst-api:8080"

# check <rendered>: 0 when the console route holds the one rule and no other.
check() {
  local got
  got="$(yq ea "$ROUTE | .spec.rules[] | $RULE | (.matches | map(.path.type + \" \" + .path.value) | join(\",\")) + \" \" + (.backendRefs | map(.name + \":\" + (.port | tostring)) | join(\",\"))" "$1")"
  if [ "$got" != "$WANT" ]; then
    echo "the console route of $1 holds under /oidc: '$got' (want '$WANT')"
    return 1
  fi
}

for file in "$TMP/a.yaml" "$TMP/b.yaml"; do
  if [ "$(yq ea "$ROUTE | .spec.hostnames[0]" "$file")" != "console.example.test" ]; then
    echo "FAIL: the render $file holds no console route: the check would test nothing" >&2
    exit 1
  fi
  if ! out="$(check "$file")"; then
    echo "FAIL: $out" >&2
    exit 1
  fi
  yq ea "del($ROUTE | .spec.rules[] | $RULE)" "$file" > "$TMP/without-rule.yaml"
  yq ea "($ROUTE | .spec.rules[] | $RULE | .backendRefs[0].name) = \"catalyst-ui\"" "$file" > "$TMP/other-backend.yaml"
  yq ea "($ROUTE | .spec.rules[] | $RULE | .matches[0].path.type) = \"PathPrefix\"" "$file" > "$TMP/prefix.yaml"
  for bad in without-rule other-backend prefix; do
    if check "$TMP/$bad.yaml" > /dev/null; then
      echo "FAIL: the check of $file passes on the render $bad: it cannot fail" >&2
      exit 1
    fi
  done
done

echo "PASS: the console route of both charts sends exactly /oidc/auth to catalyst-api:8080 and nothing else under /oidc; each check fails without the rule, with another backend and with a prefix match"
