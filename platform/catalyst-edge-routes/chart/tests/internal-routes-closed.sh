#!/usr/bin/env bash
# internal-routes-closed.sh — SVC-621: the second region's console and API
# routes close the same internal paths as the first region's.
#
# Each `closed` line of the API's list of internal routes has exactly one rule
# without a backend on both routes of this chart, and no other rule is without a
# backend. The deeper check, with the first region's routes and its vacuity
# cases, is products/catalyst/chart/tests/internal-org-route-not-public.sh.
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
REPO="$(cd "$CHART_DIR/../../.." && pwd)"
LIST="$REPO/products/catalyst/bootstrap/api/cmd/api/testdata/internal-routes.txt"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

bash "$REPO/scripts/helm-dep.sh" build "$CHART_DIR" > /dev/null
helm template t "$CHART_DIR" --show-only templates/httproute.yaml --set ingress.gateway.enabled=true \
  --set ingress.hosts.console.host=console.example.test --set ingress.hosts.api.host=api.example.test > "$TMP/r.yaml"

want="$(awk '$1 == "closed" { print $2 }' "$LIST" | sort)"
[ -n "$want" ] || { echo "FAIL: $LIST closes nothing: the check would test nothing" >&2; exit 1; }
for route in catalyst-ui catalyst-api; do
  got="$(yq ea "select(.kind == \"HTTPRoute\" and .metadata.name == \"$route\") | .spec.rules[] | select(((.backendRefs // []) | length) == 0) | .matches[] | select(.path.type == \"PathPrefix\") | .path.value" "$TMP/r.yaml" | sort)"
  if [ "$got" != "$want" ]; then
    printf 'FAIL: %s closes\n%s\nwant\n%s\n' "$route" "$got" "$want" >&2
    exit 1
  fi
done
echo "PASS: catalyst-ui and catalyst-api of this chart close" $want
