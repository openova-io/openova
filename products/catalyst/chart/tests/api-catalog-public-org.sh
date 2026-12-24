#!/usr/bin/env bash
# bp-catalyst-platform: catalyst-api reads the public catalog Organization from
# the value the catalog service reads (services.catalog.publicOrg). With two
# different values the API judges a card against another Organization's cards
# than the catalog serves. Cases:
#   1. The default render gives both exactly the default of values.yaml.
#   2. An overlay's value reaches both.
#   3. An empty value gives catalyst-api the default, never an empty name.
#   4. The Kustomize install, applied as it is, names the default.
# Usage: bash api-catalog-public-org.sh [CHART_DIR]. Needs helm and yq (v4).
# Exit 0 pass.
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
ROOT="$(cd "$CHART_DIR/../../.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

fail() { echo "FAIL: $1" >&2; exit 1; }

cd "$CHART_DIR"
if [ ! -d charts ] || [ -z "$(ls -A charts 2> /dev/null)" ]; then
  bash "$ROOT/scripts/helm-dep.sh" build . > /dev/null
fi

render() {
  helm template smoke . --set global.sovereignFQDN=sovereign.example.test "$@" > "$TMP/r.yaml"
}
# org <file> <container>: the values of CATALOG_PUBLIC_ORG of that container, one per line.
org() {
  yq ea "select(.kind == \"Deployment\") | .spec.template.spec.containers[] | select(.name == \"$2\") | .env[] | select(.name == \"CATALOG_PUBLIC_ORG\") | .value" "$1"
}
# both <want>: catalyst-api and the catalog service hold exactly <want>, once each.
both() {
  local c got
  for c in catalyst-api "$CATALOG"; do
    got="$(org "$TMP/r.yaml" "$c")"
    [ "$got" = "$1" ] || fail "$c: CATALOG_PUBLIC_ORG is '$got', want '$1'"
  done
}

CATALOG="$(helm template smoke . --set global.sovereignFQDN=sovereign.example.test --show-only templates/services/catalog/deployment.yaml | yq ea 'select(.kind == "Deployment") | .spec.template.spec.containers[0].name' -)"
DEFAULT="$(yq '.services.catalog.publicOrg' values.yaml)"
[ -n "$CATALOG" ] || fail "no container of the catalog service in the render"
[ "$DEFAULT" = catalog ] || fail "services.catalog.publicOrg of values.yaml is '$DEFAULT', want the in-code default 'catalog'"

echo "[api-catalog-public-org] Case 1: the default render"
render
both "$DEFAULT"
echo "  PASS"

echo "[api-catalog-public-org] Case 2: an overlay's value reaches both"
render --set services.catalog.publicOrg=shared-cards
both shared-cards
echo "  PASS"

echo "[api-catalog-public-org] Case 3: an empty value gives catalyst-api the default"
render --set services.catalog.publicOrg=
got="$(org "$TMP/r.yaml" catalyst-api)"
[ "$got" = "$DEFAULT" ] || fail "catalyst-api: CATALOG_PUBLIC_ORG is '$got', want '$DEFAULT'"
echo "  PASS"

echo "[api-catalog-public-org] Case 4: the Kustomize install names the default"
got="$(org templates/api-deployment-kustomize.yaml catalyst-api)"
[ "$got" = "$DEFAULT" ] || fail "the Kustomize install: CATALOG_PUBLIC_ORG is '$got', want '$DEFAULT'"
echo "  PASS"

echo "[api-catalog-public-org] all cases passed"
