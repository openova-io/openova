#!/usr/bin/env bash
# bp-cilium: no value and no policy uses an option Cilium 1.20 removed (NET-310).
#
# The 1.20.4 chart's values.schema.json allows unknown keys, so a removed value
# is dropped at render without a word, and the agent keeps running without the
# behaviour it named. The removed options are listed in upstream's
# Documentation/operations/upgrade-current.inc at v1.20.4 ("Removed Options").
#
# Cases:
#   1. No removed value is set under `cilium:` in the chart's values.yaml, in the
#      HelmRelease of the bootstrap-kit slot (01-cilium.yaml) or in the mesh
#      layer (sovereign-tls/cilium-mesh-values.yaml) the slot reads.
#   2. No CiliumNetworkPolicy or CiliumClusterwideNetworkPolicy of the tree has
#      a toPorts rule of kind kafka, l7 or l7proto (Kafka-aware policy and the
#      Envoy Go extensions, proxylib, are removed).
# Needs yq v4. Exit 0 pass, 1 fail.
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
ROOT="$(cd "$CHART_DIR/../../.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }

# Paths below `cilium.`; a match is the removed key itself or anything under it.
# encryption.strictMode.egress.* is the replacement and stays allowed.
REMOVED='^cilium\.(clustermesh\.enableMCSAPISupport|hubble\.redact\.kafka|encryption\.strictMode\.(enabled|cidrs|allowRemoteNodeIdentities)|encryption\.ipsec\.(encryptedOverlay|interface)|l2podAnnouncements\.interface|preflight\.tofqdnsPreCache)(\.|$)'

echo "[removed-options] Case 1: no removed value is set"
yq '.. | path | join(".")' "$CHART_DIR/values.yaml" > "$TMP/chart.paths"
yq 'select(.kind == "HelmRelease") | .spec.values | .. | path | join(".")' \
  "$ROOT/clusters/_template/bootstrap-kit/01-cilium.yaml" | sed 's|^spec\.values\.||' > "$TMP/slot.paths"
# The mesh layer is a values document with Flux substitutes; take each default.
yq '.data["values.yaml"]' "$ROOT/clusters/_template/sovereign-tls/cilium-mesh-values.yaml" \
  | sed -E 's/\$\{[A-Z0-9_]+:=([^}]*)\}/\1/g' > "$TMP/layer.yaml"
yq '.. | path | join(".")' "$TMP/layer.yaml" > "$TMP/layer.paths"
for src in chart slot layer; do
  grep -q '^cilium\.' "$TMP/$src.paths" || fail "the $src values hold no cilium.* path; the reader is broken"
  if grep -E "$REMOVED" "$TMP/$src.paths" > "$TMP/$src.hits"; then
    fail "the $src values set an option Cilium 1.20 removed: $(tr '\n' ' ' < "$TMP/$src.hits")"
  fi
done
echo "  PASS"

echo "[removed-options] Case 2: no Cilium policy has a kafka, l7 or l7proto rule"
git -C "$ROOT" grep -l -E 'kind: *Cilium(Clusterwide)?NetworkPolicy' -- '*.yaml' '*.yml' '*.tpl' ':!docs' > "$TMP/policies" || true
[ -s "$TMP/policies" ] || fail "found no Cilium policy file; the search is broken"
if (cd "$ROOT" && xargs grep -n -E '^[[:space:]]*(-[[:space:]]*)?(kafka|l7|l7proto):' < "$TMP/policies") > "$TMP/rules"; then
  fail "a Cilium policy uses a removed rule kind: $(tr '\n' ' ' < "$TMP/rules")"
fi
echo "  PASS ($(wc -l < "$TMP/policies") policy files)"
