#!/usr/bin/env bash
# bp-catalyst-platform: catalyst-api's mesh step only reads the mesh (NET-131).
#
# The mesh of a Sovereign comes from Git: the mesh layer, ConfigMap
# flux-system/cilium-mesh-values, which bp-cilium reads through valuesFrom.
# catalyst-api therefore runs its mesh step in the mode observe
# (CATALYST_CLUSTERMESH_MODE, products/catalyst/bootstrap/api/internal/meshstatus),
# which reads the mesh and writes nothing. The value is catalystApi.clustermesh.mode.
#
# Cases:
#   1. The default render of templates/api-deployment.yaml gives the container
#      catalyst-api exactly one CATALYST_CLUSTERMESH_MODE, with value observe.
#   2. The value comes from catalystApi.clustermesh.mode: establish renders establish.
#   3. The raw-Kustomize twin templates/api-deployment-kustomize.yaml (applied
#      as plain YAML, never rendered by Helm) carries exactly one
#      CATALYST_CLUSTERMESH_MODE, with the literal value observe.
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

# mode <file>: the values of CATALYST_CLUSTERMESH_MODE of the container
# catalyst-api of the Deployment catalyst-api, one per line.
mode() {
  yq ea 'select(.kind == "Deployment" and .metadata.name == "catalyst-api") | .spec.template.spec.containers[] | select(.name == "catalyst-api") | .env[] | select(.name == "CATALYST_CLUSTERMESH_MODE") | .value' "$1"
}

echo "[clustermesh-mode] Case 1: the default render observes"
helm template smoke . --set global.sovereignFQDN=omantel.biz --show-only templates/api-deployment.yaml > "$TMP/default.yaml"
[ "$(mode "$TMP/default.yaml")" = observe ] || fail "CATALYST_CLUSTERMESH_MODE of the default render is '$(mode "$TMP/default.yaml" | tr '\n' ' ')', not exactly one observe"
echo "  PASS"

echo "[clustermesh-mode] Case 2: the value comes from catalystApi.clustermesh.mode"
helm template smoke . --set global.sovereignFQDN=omantel.biz --set catalystApi.clustermesh.mode=establish \
  --show-only templates/api-deployment.yaml > "$TMP/establish.yaml"
[ "$(mode "$TMP/establish.yaml")" = establish ] || fail "catalystApi.clustermesh.mode=establish renders '$(mode "$TMP/establish.yaml" | tr '\n' ' ')'"
echo "  PASS"

echo "[clustermesh-mode] Case 3: the raw-Kustomize twin observes"
[ "$(mode templates/api-deployment-kustomize.yaml)" = observe ] \
  || fail "templates/api-deployment-kustomize.yaml carries CATALYST_CLUSTERMESH_MODE '$(mode templates/api-deployment-kustomize.yaml | tr '\n' ' ')', not exactly one observe"
echo "  PASS"

echo "[clustermesh-mode] all cases passed"
