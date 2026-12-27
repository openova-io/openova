#!/usr/bin/env bash
# internal-org-route-not-public.sh — CTL-205, SVC-621: the public gateway
# forwards nothing under an internal path that only this cluster calls.
#
# The console host routes /api/ and the API host routes / to catalyst-api, so
# without a rule of its own an internal path is reachable from outside and the
# check of the caller's token is its only gate. The paths are the `closed`
# lines of the API's list of internal routes (internal-routes.txt, whose Go
# test wants a line for every registered internal route).
#
#   1. Each of the four HTTPRoutes of the Sovereign's hosts held by charts —
#      catalyst-ui (console host) and catalyst-api (API host) of this chart,
#      and their region-b mirrors in platform/catalyst-edge-routes — holds
#      exactly one rule for each closed path, with that one PathPrefix match and
#      no backendRefs: the longest prefix wins, and Gateway API forwards nothing
#      for a rule without a backend. No other rule is without a backend or names
#      an internal path, so the internal routes that are called from outside
#      stay reachable.
#   2. Vacuity, per object and path: the check fails on a render whose rule got
#      a backend, and on a render whose rule was removed.
# The fifth route object, an Organization's console route, is rendered by the
# organization-controller (core/controllers/organization/internal/controller/
# tenant_route.go) and checked by its Go test; the acceptance command adds it.
#
# helm and yq only (the assertions read the rendered rules, never a text grep,
# which a YAML comment would satisfy). Runs under yq v4.44.3 as in CI.
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
REPO="$(cd "$CHART_DIR/../../.." && pwd)"
EDGE_DIR="$REPO/platform/catalyst-edge-routes/chart"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
HOSTS=(--set ingress.hosts.console.host=console.t01.omani.works --set ingress.hosts.api.host=api.t01.omani.works)

for dir in "$CHART_DIR" "$EDGE_DIR"; do
  bash "$REPO/scripts/helm-dep.sh" build "$dir" > /dev/null
done
helm template ctl205 "$CHART_DIR" --show-only templates/httproute.yaml "${HOSTS[@]}" > "$TMP/a.yaml"
helm template ctl205 "$EDGE_DIR" --show-only templates/httproute.yaml --set ingress.gateway.enabled=true "${HOSTS[@]}" > "$TMP/b.yaml"

LIST="$REPO/products/catalyst/bootstrap/api/cmd/api/testdata/internal-routes.txt"
PREFIXES="$(awk '$1 == "closed" { print $2 }' "$LIST" | sort)"
case "$PREFIXES" in
  *"/api/v1/internal/organizations"*) ;;
  *) echo "FAIL: $LIST does not close /api/v1/internal/organizations: the check would test too little" >&2; exit 1 ;;
esac
WANT="$(printf '%s\n' "$PREFIXES" | sed 's/^/PathPrefix /; s/$/ matches=1 backends=0/')"
OBJECTS="a:catalyst-ui a:catalyst-api b:catalyst-ui b:catalyst-api"

# internal_rules <rendered> <route>: one line per path match of route that names
# an internal path or whose rule has no backend.
internal_rules() {
  yq ea "select(.kind == \"HTTPRoute\" and .metadata.name == \"$2\") | .spec.rules[] | (.matches | length) as \$m | ((.backendRefs // []) | length) as \$b | .matches[].path | select(\$b == 0 or (.value | test(\"^/api/v1/internal\"))) | .type + \" \" + .value + \" matches=\" + (\$m | tostring) + \" backends=\" + (\$b | tostring)" "$1" | sort
}

# check <rendered> <route>: 0 when route closes exactly the closed paths.
check() {
  local got
  got="$(internal_rules "$1" "$2")"
  if [ "$got" != "$WANT" ]; then
    printf 'route %s of %s: the rules for internal paths are\n%s\nwant exactly\n%s\n' "$2" "$1" "$got" "$WANT"
    return 1
  fi
}

n=0
for obj in $OBJECTS; do
  file="$TMP/${obj%%:*}.yaml" route="${obj#*:}"
  if [ "$(yq ea "select(.kind == \"HTTPRoute\" and .metadata.name == \"$route\") | .metadata.name" "$file")" != "$route" ]; then
    echo "FAIL: the render $file holds no HTTPRoute $route: the check would test nothing" >&2
    exit 1
  fi
  if ! out="$(check "$file" "$route")"; then
    echo "FAIL: $out" >&2
    exit 1
  fi
  # Vacuity of this object: a backend on a rule, and no rule, for each path.
  for prefix in $PREFIXES; do
    yq ea "(select(.metadata.name == \"$route\") | .spec.rules[] | select(.matches[0].path.value == \"$prefix\") | .backendRefs) = [{\"name\": \"catalyst-api\", \"port\": 8080}]" \
      "$file" > "$TMP/with-backend.yaml"
    yq ea "del(select(.metadata.name == \"$route\") | .spec.rules[] | select(.matches[0].path.value == \"$prefix\"))" \
      "$file" > "$TMP/without-rule.yaml"
    for bad in with-backend without-rule; do
      if check "$TMP/$bad.yaml" "$route" > /dev/null; then
        echo "FAIL: the check of $obj passes on the render $bad of $prefix: it cannot fail" >&2
        exit 1
      fi
    done
  done
  n=$((n + 1))
done

echo "PASS: $n route objects forward nothing under" $PREFIXES "(catalyst-ui and catalyst-api of products/catalyst/chart and platform/catalyst-edge-routes/chart); each check fails on a backend and on a missing rule"
