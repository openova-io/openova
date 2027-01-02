#!/usr/bin/env bash
# front-files.sh - the files front_test.go needs, written into one folder:
#   envoy             the Envoy version of the platform's cilium-envoy
#   filter.wasm       the released Coraza filter
#   composition.json  the Composition waf-coraza
#   vars.json         the variables of the Kustomization provider-compositions:
#                     the data of the ConfigMap sovereign-tls-vars, three zones
#   console.json      the kit's firewall object of the console's Gateway
#   gateway.json      what bp-cilium sets for the Gateway's proxy (cilium.envoy)
#   compose           the Crossplane function that makes the listeners, once per call
#
# The two released files are fetched and checked against their sha256. The
# filter's sha256 is the one bp-cilium pins (cilium corazaFilter), read from its
# values, so the test runs the file an installation runs. The function is built
# from the source of the version the kit pins, read from the kit, with
# testdata/function/main.go in place of its server; Go checks the source
# against its public checksum database.
#
# Usage: bash front-files.sh <folder>   (TestMain runs it)
#   WAF_FRONT_CACHE  a folder that keeps the two files between runs (optional)
# Needs curl, go, helm, unzip and yq v4 on PATH.
set -euo pipefail

OUT="${1:?usage: front-files.sh <folder>}"

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "$HERE/../../.." && pwd)"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
CACHE="${WAF_FRONT_CACHE:-$OUT}"
mkdir -p "$CACHE"

ENVOY_VERSION=1.39.5
ENVOY_SHA256=2057b6e3c2e18738eee1e42edd35dfbdfc615e873a2d060677ff178c5d1238f5
FILTER_VERSION=0.6.0
# The library Flux substitutes the variables of a Kustomization with.
ENVSUBST_VERSION=v1.1.0
FILTER_SHA256="$(yq '.. | select(has("corazaFilter")) | .corazaFilter.sha256' "$REPO/platform/cilium/chart/values.yaml")"

holds() { echo "$2  $1" | sha256sum --check --status; }

if ! holds "$CACHE/envoy" "$ENVOY_SHA256" 2>/dev/null; then
  curl -fsSL --retry 3 -o "$CACHE/envoy" "https://github.com/envoyproxy/envoy/releases/download/v${ENVOY_VERSION}/envoy-${ENVOY_VERSION}-linux-x86_64"
fi
if ! holds "$CACHE/filter.wasm" "$FILTER_SHA256" 2>/dev/null; then
  curl -fsSL --retry 3 -o "$WORK/filter.zip" "https://github.com/corazawaf/coraza-proxy-wasm/releases/download/${FILTER_VERSION}/coraza-proxy-wasm-${FILTER_VERSION}.zip"
  mkdir "$WORK/filter"
  unzip -q "$WORK/filter.zip" -d "$WORK/filter"
  find "$WORK/filter" -name '*.wasm' -exec cp {} "$CACHE/filter.wasm" \;
fi
holds "$CACHE/envoy" "$ENVOY_SHA256" || { echo "FAIL: the Envoy $ENVOY_VERSION file is not the pinned one" >&2; exit 1; }
holds "$CACHE/filter.wasm" "$FILTER_SHA256" || { echo "FAIL: the filter $FILTER_VERSION file is not the one bp-cilium pins" >&2; exit 1; }
chmod 0755 "$CACHE/envoy"

bash "$REPO/scripts/helm-dep.sh" build "$REPO/platform/sovereign-tls-vars/chart" >/dev/null
helm template vars "$REPO/platform/sovereign-tls-vars/chart" --skip-tests \
  --set global.sovereignFQDN=sov.example.test \
  --set 'parentZones[0].name=sov.example.test,parentZones[0].role=primary' \
  --set 'parentZones[1].name=pool-one.test,parentZones[1].role=org-pool' \
  --set 'parentZones[2].name=pool-two.test,parentZones[2].role=org-pool' \
  > "$WORK/vars.yaml"
# The two names of the Sovereign come from the Kustomization's other sources.
yq -o=json 'select(.metadata.name == "sovereign-tls-vars") | .data + {"SOVEREIGN_FQDN": "sov.example.test", "SOVEREIGN_FQDN_DASHED": "sov-example-test"}' "$WORK/vars.yaml" > "$OUT/vars.json"
# One Composition is run for all packs, so theirs must be one file.
for pack in aws given-server hetzner huawei; do
  if ! cmp "$REPO/clusters/_template/providers/$pack/compositions/waf-coraza.yaml" "$REPO/clusters/_template/providers/local/compositions/waf-coraza.yaml"; then
    echo "FAIL: the Composition waf-coraza of the pack $pack is not the one of the pack local" >&2
    exit 1
  fi
done
yq -o=json '.' "$REPO/clusters/_template/providers/local/compositions/waf-coraza.yaml" > "$OUT/composition.json"
yq -o=json '.' "$REPO/clusters/_template/sovereign-firewall/console/firewall.yaml" | sed 's/[$]{SOVEREIGN_FQDN}/sov.example.test/g' > "$OUT/console.json"
yq -o=json '.cilium.envoy' "$REPO/platform/cilium/chart/values.yaml" > "$OUT/gateway.json"

PACKAGE="$(yq 'select(.kind == "Function") | .spec.package' "$REPO/clusters/_template/infrastructure/providers/base/function-patch-and-transform.yaml")"
FUNCTION="github.com/${PACKAGE#*/}"
FUNCTION="${FUNCTION%:*}@${PACKAGE##*:}"
if [[ ! "$FUNCTION" =~ ^github\.com/crossplane-contrib/function-patch-and-transform@v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  echo "FAIL: the kit pins the function as '$PACKAGE'" >&2
  exit 1
fi
export GOTOOLCHAIN=auto GOWORK=off
SOURCE="$(cd "$WORK" && go mod download -json "$FUNCTION" | yq -p=json '.Dir')"
mkdir "$WORK/function"
cp -r "$SOURCE/." "$WORK/function/"
chmod -R u+w "$WORK/function"
cp "$HERE/testdata/function/main.go" "$WORK/function/main.go"
(cd "$WORK/function" && go get "github.com/fluxcd/pkg/envsubst@$ENVSUBST_VERSION" && go build -o "$OUT/compose" .)

if [ "$CACHE" != "$OUT" ]; then
  cp "$CACHE/envoy" "$CACHE/filter.wasm" "$OUT/"
fi
