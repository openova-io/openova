#!/usr/bin/env bash
# bootstrapOwned.intent render gate for the chart-seeded Application (CTL-172,
# CTL-176).
#
# templates/application-cr.yaml takes spec.placement and spec.regions, each
# field on its own, from the first of:
#   1. bootstrapOwned.intent.<field>, when it is set and not empty: the
#      placement committed to Git, which the slot passes in (CTL-174);
#   2. the seed.
# The chart never reads the live Application back (CTL-176): no template of
# the chart calls `lookup` for the kind Application, and
# templates/application-cr.yaml calls `lookup` for nothing at all.
#
# `helm template` has no cluster, so no render can show that a live object is
# ignored: case [0] reads the templates for the call instead, and the render
# cases show the two sources that remain.
#
# No yq: the two fields are read with grep from a one-document render.
#
# Usage: bash tests/bootstrap-owned-intent-render.sh [CHART_DIR]
set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

# The seed placement of this chart, and the values that make it render its
# Application.
SEED_PLACEMENT='active-hot-standby'
ENABLE=(--set cnpgPair.enabled=true --set cnpgPair.application.enabled=true
        --set cnpgPair.primary.region=rg-one-rtz-prod --set cnpgPair.replica.region=rg-two-rtz-prod
        --set cnpgPair.image.tag=16.3-23)
SHOW=(--show-only templates/application-cr.yaml --api-versions apps.openova.io/v1)
SEED_REGIONS='["platform-bootstrap-owned-host"]'

fail() { echo "FAIL: $*" >&2; exit 1; }

# Subcharts: build them when they are missing, as other chart tests do.
if grep -q '^dependencies:' "$CHART_DIR/Chart.yaml" && [ -z "$(ls -A "$CHART_DIR/charts" 2>/dev/null)" ]; then
  helm dependency build "$CHART_DIR" > /dev/null
fi

echo "[0] no template reads the live Application back"
TPL="$CHART_DIR/templates/application-cr.yaml"
[ -f "$TPL" ] || fail "templates/application-cr.yaml is missing"
# The call to read an Application, with any spacing between its words.
LOOKUP_APP_RE='lookup[[:space:]]+"apps\.openova\.io/v1"[[:space:]]+"Application"'
rc=0
grep -rlE "$LOOKUP_APP_RE" "$CHART_DIR/templates" > "$TMP/lookup-app.txt" || rc=$?
case "$rc" in
  0) cat "$TMP/lookup-app.txt" >&2; fail "a template of the chart reads the live Application back with lookup" ;;
  1) ;;
  *) fail "grep could not read $CHART_DIR/templates (exit $rc)" ;;
esac
rc=0
grep -nw 'lookup' "$TPL" > "$TMP/lookup-any.txt" || rc=$?
case "$rc" in
  0) cat "$TMP/lookup-any.txt" >&2; fail "templates/application-cr.yaml calls lookup" ;;
  1) ;;
  *) fail "grep could not read $TPL (exit $rc)" ;;
esac
echo "ok: no lookup"

# render NAME [HELM ARGS...]: the Application alone, into $TMP/NAME.yaml
render() {
  local name=$1
  shift
  if ! helm template rel "$CHART_DIR" "${ENABLE[@]}" "${SHOW[@]}" "$@" > "$TMP/$name.yaml" 2> "$TMP/$name.err"; then
    cat "$TMP/$name.err" >&2
    fail "$name: the render failed"
  fi
}

# expect NAME REGIONS PLACEMENT: the one spec.regions and spec.placement line
expect() {
  local got_r got_p
  got_r=$(grep -E '^  regions: ' "$TMP/$1.yaml" || true)
  got_p=$(grep -E '^  placement: ' "$TMP/$1.yaml" || true)
  [ "$got_r" = "  regions: $2" ] || fail "$1: spec.regions renders as [${got_r}], want [  regions: $2]"
  [ "$got_p" = "  placement: $3" ] || fail "$1: spec.placement renders as [${got_p}], want [  placement: $3]"
  echo "ok: $1"
}

printf '%s\n' 'bootstrapOwned:' '  intent:' '    placement: {mode: active-active}' \
  '    regions: [region-a, region-b]' > "$TMP/intent-both.yaml"
printf '%s\n' 'bootstrapOwned:' '  intent:' '    placement: active-passive' > "$TMP/intent-placement.yaml"
printf '%s\n' 'bootstrapOwned:' '  intent:' '    regions: [region-c]' > "$TMP/intent-regions.yaml"
printf '%s\n' 'bootstrapOwned:' '  intent:' '    placement: ""' '    regions: []' > "$TMP/intent-empty.yaml"

echo "[1] intent unset: the seed"
render unset
expect unset "$SEED_REGIONS" "$SEED_PLACEMENT"

echo "[2] intent sets both fields: intent wins over the seed"
render both -f "$TMP/intent-both.yaml"
expect both '["region-a","region-b"]' '{"mode":"active-active"}'
# Nothing but the two fields differs from the render without intent.
if ! diff <(grep -vE '^  (regions|placement): ' "$TMP/unset.yaml") \
          <(grep -vE '^  (regions|placement): ' "$TMP/both.yaml") > "$TMP/both.diff"; then
  cat "$TMP/both.diff" >&2
  fail "both: intent changed more than spec.placement and spec.regions"
fi

echo "[3] intent sets placement only, as a mode string: each field on its own"
render placement -f "$TMP/intent-placement.yaml"
expect placement "$SEED_REGIONS" '"active-passive"'

echo "[4] intent sets regions only: regions from intent, placement from the seed"
render regions-only -f "$TMP/intent-regions.yaml"
expect regions-only '["region-c"]' "$SEED_PLACEMENT"

echo "[5] intent fields set but empty: an empty field counts as unset"
render empty -f "$TMP/intent-empty.yaml"
expect empty "$SEED_REGIONS" "$SEED_PLACEMENT"

echo "PASS: bootstrapOwned.intent takes precedence over the seed, and no template reads the live Application back"
