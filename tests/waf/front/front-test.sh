#!/usr/bin/env bash
# front-test.sh - the front listener of the Composition waf-coraza, with the
# released Coraza filter, in the Envoy version of the platform's cilium-envoy
# (ADR-0038). front_test.go says what it sends and what it expects.
#
# The two released files are fetched once and checked against their sha256. The
# filter's sha256 is the one bp-cilium pins (cilium corazaFilter), read from its
# values, so this test runs the file an installation runs. No container and no
# cluster is used; every listener is on 127.0.0.1.
#
# Usage: bash tests/waf/front/front-test.sh [go test flags]
#   WAF_FRONT_CACHE  a folder that keeps the two files between runs (optional)
# Needs curl, go, helm, unzip and yq v4 on PATH.
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "$HERE/../../.." && pwd)"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
CACHE="${WAF_FRONT_CACHE:-$WORK/cache}"
mkdir -p "$CACHE"

ENVOY_VERSION=1.39.5
ENVOY_SHA256=2057b6e3c2e18738eee1e42edd35dfbdfc615e873a2d060677ff178c5d1238f5
FILTER_VERSION=0.6.0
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
yq -o=json 'select(.metadata.name == "sovereign-tls-vars") | .data' "$WORK/vars.yaml" > "$WORK/vars.json"
yq -o=json '.' "$REPO/clusters/_template/providers/local/compositions/waf-coraza.yaml" > "$WORK/composition.json"

export WAF_FRONT_ENVOY="$CACHE/envoy" WAF_FRONT_WASM="$CACHE/filter.wasm"
export WAF_FRONT_COMPOSITION="$WORK/composition.json" WAF_FRONT_VARS="$WORK/vars.json"
cd "$HERE"
go test -count=1 -timeout 20m "$@" ./...
