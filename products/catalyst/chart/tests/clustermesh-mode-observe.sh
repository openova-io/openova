#!/usr/bin/env bash
# bp-catalyst-platform: catalyst-api only reads the mesh (NET-131, NET-140).
#
# The mesh of a Sovereign comes from Git: the mesh layer, ConfigMap
# flux-system/cilium-mesh-values, which bp-cilium reads through valuesFrom.
# catalyst-api only reads it (products/catalyst/bootstrap/api/internal/meshstatus)
# and writes nothing, so it takes no mesh setting from a value: no mode switch
# and no port to dial a peer on. For one release both Deployment templates keep
# the literal CATALYST_CLUSTERMESH_MODE=observe, because an image built before
# NET-140 reads an unset mode as establish (the raw-Kustomize twin pins such an
# image until the deploy bump). The only environment variable whose name
# contains CLUSTERMESH in the container catalyst-api is that literal.
#
# Cases:
#   1. The default render of templates/api-deployment.yaml.
#   2. A render that sets the former values catalystApi.clustermesh.mode and
#      catalystApi.clusterMeshDialPort: they change nothing.
#   3. The raw-Kustomize twin templates/api-deployment-kustomize.yaml (applied
#      as plain YAML, never rendered by Helm).
#
# Usage: bash clustermesh-mode-observe.sh [CHART_DIR]
# Needs helm and yq (v4). Exit 0 pass, 1 fail.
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

# container <file>: the number of containers catalyst-api of the Deployment
# catalyst-api, so a case cannot pass on a render without that container.
container() {
  yq ea '[select(.kind == "Deployment" and .metadata.name == "catalyst-api") | .spec.template.spec.containers[] | select(.name == "catalyst-api")] | length' "$1"
}

# mesh <file>: the variables of the container catalyst-api whose names contain
# CLUSTERMESH, as name=value, one per line.
mesh() {
  yq ea 'select(.kind == "Deployment" and .metadata.name == "catalyst-api") | .spec.template.spec.containers[] | select(.name == "catalyst-api") | .env[] | select(.name | test("CLUSTERMESH")) | .name + "=" + .value' "$1"
}

# check <file> <what>: the container is there and its only mesh variable is
# the literal CATALYST_CLUSTERMESH_MODE=observe. Each yq output is assigned
# first, so a yq failure stops the test instead of reading as a match.
check() {
  local n m
  n="$(container "$1")"
  [ "$n" = 1 ] || fail "$2 has no single container catalyst-api"
  m="$(mesh "$1")"
  [ "$m" = "CATALYST_CLUSTERMESH_MODE=observe" ] || fail "$2 renders '$(printf '%s' "$m" | tr '\n' ' ')', not exactly CATALYST_CLUSTERMESH_MODE=observe"
}

echo "[clustermesh-mode] Case 1: the default render carries only the observe literal"
helm template smoke . --set global.sovereignFQDN=omantel.biz --show-only templates/api-deployment.yaml > "$TMP/default.yaml"
check "$TMP/default.yaml" "the default render"
echo "  PASS"

echo "[clustermesh-mode] Case 2: the former values change nothing"
helm template smoke . --set global.sovereignFQDN=omantel.biz --set catalystApi.clustermesh.mode=establish \
  --set catalystApi.clusterMeshDialPort=12379 --show-only templates/api-deployment.yaml > "$TMP/former.yaml"
check "$TMP/former.yaml" "the render with the former values"
echo "  PASS"

echo "[clustermesh-mode] Case 3: the raw-Kustomize twin carries only the observe literal"
check templates/api-deployment-kustomize.yaml "templates/api-deployment-kustomize.yaml"
echo "  PASS"

echo "[clustermesh-mode] all cases passed"
