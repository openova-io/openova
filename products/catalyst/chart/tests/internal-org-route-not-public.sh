#!/usr/bin/env bash
# internal-org-route-not-public.sh — CTL-205, SVC-621, SVC-629: the public
# gateway forwards nothing under /api/v1/internal but the paths that a caller
# outside this cluster needs, each on the one kind of host it needs.
#
# The console host routes /api/ and the API host routes / to catalyst-api, so
# without a rule of its own an internal path is reachable from outside and the
# check of the caller's token is its only gate. The opened paths are the
# `outside` lines of the API's list of internal routes (internal-routes.txt,
# whose Go test wants a line for every registered internal route).
#
#   1. Each of the four HTTPRoutes of the Sovereign's hosts held by charts —
#      catalyst-ui (console host) and catalyst-api (API host) of this chart,
#      and their region-b mirrors in platform/catalyst-edge-routes — holds
#      exactly one rule for the prefix /api/v1/internal with that one match and
#      no backendRefs (Gateway API forwards nothing for a rule without a
#      backend), and exactly one Exact rule with a backend for each path that
#      the list opens on its kind of host. No other rule is without a backend or
#      names an internal path.
#   2. Vacuity, per object: the check fails on a render whose closing rule got a
#      backend or was removed, on a render without the rule of an opened path,
#      and on a render that opens an internal path the list does not name for
#      this host.
#   3. The console image's own proxy of /api/ closes the same prefix.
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
PREFIX=/api/v1/internal
# opened <api|console>: the paths that the list opens on this kind of host.
opened() { awk -v host="$1" '$1 == "outside" && $3 == host { print $2 }' "$LIST"; }
for kind in api console; do
  [ -n "$(opened "$kind")" ] || { echo "FAIL: $LIST opens nothing on the $kind host: the check would test too little" >&2; exit 1; }
done
# want <route>: the lines of internal_rules that this route must have.
want() {
  local kind=api
  [ "$1" = catalyst-api ] || kind=console
  { echo "PathPrefix $PREFIX matches=1 backends=0"; opened "$kind" | sed 's/^/Exact /; s/$/ matches=1 backends=1/'; } | sort
}
OBJECTS="a:catalyst-ui a:catalyst-api b:catalyst-ui b:catalyst-api"

# internal_rules <rendered> <route>: one line per path match of route that names
# an internal path or whose rule has no backend.
internal_rules() {
  yq ea "select(.kind == \"HTTPRoute\" and .metadata.name == \"$2\") | .spec.rules[] | (.matches | length) as \$m | ((.backendRefs // []) | length) as \$b | .matches[].path | select(\$b == 0 or (.value | test(\"^/api/v1/internal\"))) | .type + \" \" + .value + \" matches=\" + (\$m | tostring) + \" backends=\" + (\$b | tostring)" "$1" | sort
}

# check <rendered> <route>: 0 when route closes the prefix and opens exactly the
# paths of its host.
check() {
  local got want
  got="$(internal_rules "$1" "$2")"
  want="$(want "$2")"
  if [ "$got" != "$want" ]; then
    printf 'route %s of %s: the rules for internal paths are\n%s\nwant exactly\n%s\n' "$2" "$1" "$got" "$want"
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
  # Vacuity of this object.
  rule="select(.metadata.name == \"$route\") | .spec.rules[]"
  yq ea "($rule | select(.matches[0].path.value == \"$PREFIX\") | .backendRefs) = [{\"name\": \"catalyst-api\", \"port\": 8080}]" \
    "$file" > "$TMP/bad-prefix-with-backend.yaml"
  yq ea "del($rule | select(.matches[0].path.value == \"$PREFIX\"))" "$file" > "$TMP/bad-prefix-open.yaml"
  yq ea "($rule | select(.matches[0].path.value == \"$PREFIX\") | .matches[0].path.value) = \"$PREFIX/organizations\"" \
    "$file" > "$TMP/bad-one-route-closed.yaml"
  yq ea "(select(.metadata.name == \"$route\") | .spec.rules) += [{\"matches\": [{\"path\": {\"type\": \"Exact\", \"value\": \"$PREFIX/organizations\"}}], \"backendRefs\": [{\"name\": \"catalyst-api\", \"port\": 8080}]}]" \
    "$file" > "$TMP/bad-unlisted-open.yaml"
  bads="prefix-with-backend prefix-open one-route-closed unlisted-open"
  for path in $(want "$route" | awk '$1 == "Exact" { print $2 }'); do
    bad="without-$(basename "$(dirname "$path")")-$(basename "$path")"
    yq ea "del($rule | select(.matches[0].path.value == \"$path\"))" "$file" > "$TMP/bad-$bad.yaml"
    bads="$bads $bad"
  done
  for bad in $bads; do
    if [ ! -s "$TMP/bad-$bad.yaml" ] || cmp -s "$file" "$TMP/bad-$bad.yaml"; then
      echo "FAIL: the render $bad of $obj was not made" >&2
      exit 1
    fi
    if check "$TMP/bad-$bad.yaml" "$route" > /dev/null; then
      echo "FAIL: the check of $obj passes on the render $bad: it cannot fail" >&2
      exit 1
    fi
  done
  n=$((n + 1))
done

# The console image serves /api/ too, for a console host that sends everything
# to it: its proxy must close the prefix before that location.
NGINX="$REPO/products/catalyst/bootstrap/ui/nginx.conf"
if ! awk '/^ *location \^~ \/api\/v1\/internal \{$/ { getline; if ($0 ~ /^ *return 404;$/) ok = 1 } END { exit !ok }' "$NGINX"; then
  echo "FAIL: $NGINX does not answer 404 under $PREFIX" >&2
  exit 1
fi

echo "PASS: $n route objects forward nothing under $PREFIX but" $(opened console) "on the console host and" $(opened api) "on the API host (catalyst-ui and catalyst-api of products/catalyst/chart and platform/catalyst-edge-routes/chart); each check fails on an open prefix, on an unlisted path and on a missing one"
