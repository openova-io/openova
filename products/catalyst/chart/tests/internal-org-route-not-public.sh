#!/usr/bin/env bash
# internal-org-route-not-public.sh — CTL-205: the public gateway forwards
# nothing under /api/v1/internal/organizations.
#
# The storefront's provisioning service creates an Organization there, and the
# chargeback application suspends and resumes one under it; both call
# catalyst-api's Service inside the cluster. The console host routes /api/ and
# the API host routes / to catalyst-api, so without a rule of its own the path
# is reachable from outside and the TokenReview is its only gate.
#
#   1. Each of the four HTTPRoutes of the Sovereign's hosts held by charts —
#      catalyst-ui (console host) and catalyst-api (API host) of this chart,
#      and their region-b mirrors in platform/catalyst-edge-routes — holds
#      exactly one rule whose match is PathPrefix /api/v1/internal/organizations,
#      and that rule has no backendRefs: the longest prefix wins, and Gateway
#      API forwards nothing for a rule without a backend.
#   2. Vacuity, per object: the check fails on a render whose rule got a
#      backend, and on a render whose rule was removed.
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

PREFIX="/api/v1/internal/organizations"
OBJECTS="a:catalyst-ui a:catalyst-api b:catalyst-ui b:catalyst-api"

# backends_of <rendered> <route>: one line per rule of route whose first match
# is the prefix, holding the number of its backendRefs.
backends_of() {
  yq ea "select(.kind == \"HTTPRoute\" and .metadata.name == \"$2\") | .spec.rules[] | select(.matches[0].path.type == \"PathPrefix\" and .matches[0].path.value == \"$PREFIX\") | .backendRefs | length" "$1"
}

# check <rendered> <route>: 0 when route holds the one rule without a backend.
check() {
  local got
  got="$(backends_of "$1" "$2")"
  if [ "$got" != "0" ]; then
    echo "route $2 of $1: the rules for $PREFIX have backends '$got' (want exactly one rule with 0)"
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
  # Vacuity of this object: a backend on its rule, and no rule.
  yq ea "(select(.metadata.name == \"$route\") | .spec.rules[] | select(.matches[0].path.value == \"$PREFIX\") | .backendRefs) = [{\"name\": \"catalyst-api\", \"port\": 8080}]" \
    "$file" > "$TMP/with-backend.yaml"
  yq ea "del(select(.metadata.name == \"$route\") | .spec.rules[] | select(.matches[0].path.value == \"$PREFIX\"))" \
    "$file" > "$TMP/without-rule.yaml"
  for bad in with-backend without-rule; do
    if check "$TMP/$bad.yaml" "$route" > /dev/null; then
      echo "FAIL: the check of $obj passes on the render $bad: it cannot fail" >&2
      exit 1
    fi
  done
  n=$((n + 1))
done

echo "PASS: $n route objects forward nothing under $PREFIX (catalyst-ui and catalyst-api of products/catalyst/chart and platform/catalyst-edge-routes/chart); each check fails on a backend and on a missing rule"
