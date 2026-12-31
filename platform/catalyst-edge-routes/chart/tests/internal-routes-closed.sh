#!/usr/bin/env bash
# internal-routes-closed.sh — SVC-621, SVC-629: the second region's console and
# API routes close the API's internal routes as the first region's do.
#
# Both routes of this chart have one rule without a backend, for the whole
# prefix /api/v1/internal, and open with an Exact rule only the paths that the
# API's list of internal routes names for their kind of host. The deeper check,
# with the first region's routes and its vacuity cases, is
# products/catalyst/chart/tests/internal-org-route-not-public.sh.
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
REPO="$(cd "$CHART_DIR/../../.." && pwd)"
LIST="$REPO/products/catalyst/bootstrap/api/cmd/api/testdata/internal-routes.txt"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

bash "$REPO/scripts/helm-dep.sh" build "$CHART_DIR" > /dev/null
helm template t "$CHART_DIR" --show-only templates/httproute.yaml --set ingress.gateway.enabled=true \
  --set ingress.hosts.console.host=console.example.test --set ingress.hosts.api.host=api.example.test > "$TMP/r.yaml"

for pair in catalyst-ui:console catalyst-api:api; do
  route="${pair%%:*}" kind="${pair#*:}"
  opened="$(awk -v host="$kind" '$1 == "outside" && $3 == host { print "Exact " $2 " 1" }' "$LIST" | sort)"
  [ -n "$opened" ] || { echo "FAIL: $LIST opens nothing on the $kind host: the check would test too little" >&2; exit 1; }
  want="$opened
PathPrefix /api/v1/internal 0"
  got="$(yq ea "select(.kind == \"HTTPRoute\" and .metadata.name == \"$route\") | .spec.rules[] | ((.backendRefs // []) | length) as \$b | .matches[].path | select(\$b == 0 or (.value | test(\"^/api/v1/internal\"))) | .type + \" \" + .value + \" \" + (\$b | tostring)" "$TMP/r.yaml" | sort)"
  if [ "$got" != "$want" ]; then
    printf 'FAIL: the internal rules of %s (type, path, backends) are\n%s\nwant\n%s\n' "$route" "$got" "$want" >&2
    exit 1
  fi
done
echo "PASS: catalyst-ui and catalyst-api of this chart close /api/v1/internal and open only the listed paths of their host"
