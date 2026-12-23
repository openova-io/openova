#!/usr/bin/env bash
# bp-agenity — the order form (spec.configSchema of the card) and the chart
# agree. The form fills in its defaults, an install through the API does not,
# so a default that stands in one place only gives two different workspaces.
#
#   1. the form asks exactly for the settings listed here: the sign-in gate and
#      the volume sizes (they cannot change later) are not in it;
#   2. each default of the form is the chart's own value;
#   3. the form takes the keys the platform writes beside a person's: it is not
#      closed at any level;
#   4. the form's pattern for a host is the one the chart judges with, so the
#      form refuses what would stop the render.
set -euo pipefail

chart_dir="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
card="$chart_dir/../blueprint.yaml"

fail() { echo "FAIL: $*" >&2; exit 1; }

echo "[order-form] Case 1: the settings of the form"
want="agent.model networkPolicy.egress.extraHosts"
got="$(yq '[.spec.configSchema | .. | select(tag == "!!map" and has("default")) | path | map(select(. != "spec" and . != "configSchema" and . != "properties")) | join(".")] | sort | join(" ")' "$card")"
[ "$got" = "$want" ] || fail "the form asks for '$got', want '$want'"
leaves="$(yq '[.spec.configSchema | .. | select(tag == "!!map" and has("type") and .type != "object" and has("title"))] | length' "$card")"
[ "$leaves" = 2 ] || fail "$leaves settings in the form, 2 of them with a default"
echo "  PASS"

echo "[order-form] Case 2: each default is the chart's value"
[ "$(yq '.spec.configSchema.properties.agent.properties.model.default' "$card")" = "$(yq '.agent.model' "$chart_dir/values.yaml")" ] || fail "agent.model differs"
[ "$(yq -o=json -I=0 '.spec.configSchema.properties.networkPolicy.properties.egress.properties.extraHosts.default' "$card")" = "$(yq -o=json -I=0 '.networkPolicy.egress.extraHosts' "$chart_dir/values.yaml")" ] || fail "networkPolicy.egress.extraHosts differs"
echo "  PASS"

echo "[order-form] Case 3: the form is open for the platform's own keys"
got="$(yq '[.spec.configSchema | .. | select(tag == "!!map" and has("additionalProperties"))] | length' "$card")"
[ "$got" = 0 ] || fail "$got level(s) set additionalProperties"
echo "  PASS"

echo "[order-form] Case 4: one pattern for a host"
pattern="$(yq '.spec.configSchema.properties.networkPolicy.properties.egress.properties.extraHosts.items.pattern' "$card")"
helpers="$(cat "$chart_dir/templates/_helpers.tpl")"
case "$helpers" in
  *"regexMatch \"$pattern\""*) ;;
  *) fail "templates/_helpers.tpl does not judge with $pattern" ;;
esac
echo "  PASS"

echo "[bp-agenity order-form] All cases PASS"
