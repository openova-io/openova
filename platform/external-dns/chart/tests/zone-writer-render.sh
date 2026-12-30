#!/usr/bin/env bash
# bp-external-dns: only the region that writes the Sovereign's zones writes
# records; the PowerDNS of every other region holds copies, and a record written
# into a copy keeps the writer's next changes out of it.
#
#   W1 the chart's defaults and kit slot 12 with one region: provider pdns.
#   W2 two regions, the values of kit slot 12: the writer runs pdns, the other
#      region inmemory, with the region list as a list (as Flux delivers it) and
#      as a JSON string. Apart from the provider the two render alike.
#   W3 a promotion (the writer value names the other region) exchanges the two;
#      a writer value that names no listed region, or none, leaves the role to
#      decide, as in bp-powerdns.
#   W4 an unreadable list and an element without its region fail the render.
#   W5 kit slot 12 names the regions with the same four values as slot 11, so
#      both charts take the same region for the writer.
#
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>` under the yq of
# the release (v4.44.3).
set -euo pipefail

chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
kit="$(git -C "$(dirname "$0")" rev-parse --show-toplevel)/clusters/_template/bootstrap-kit"
slot="$kit/12-external-dns.yaml"
helm="${HELM_BIN:-helm}"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }
pass() { echo "PASS: $1"; }

if [ -z "$(ls -A "$chart_dir/charts" 2>/dev/null)" ]; then
  lock=0
  [ ! -f "$chart_dir/Chart.lock" ] || lock=1
  "$helm" dependency build "$chart_dir" >/dev/null
  [ "$lock" = 1 ] || rm -f "$chart_dir/Chart.lock"
fi

quote=""
# slot_values <role> <regions json> <self> <writer>: the values of kit slot 12
# as Flux delivers them; with quote=\' the region list stays a string
slot_values() {
  yq 'select(.kind == "HelmRelease") | .spec.values' "$slot" \
    | sed -e 's/\${PARENT_DOMAINS_FILTER:-\["\${SOVEREIGN_FQDN}"\]}/["t1.sov.test"]/' \
      -e 's/\${SOVEREIGN_FQDN}/t1.sov.test/g' \
      -e "s/\\\${SOVEREIGN_REGION_ROLE:=primary}/$1/" \
      -e "s/'\\\${SOVEREIGN_REGIONS_JSON:-}'/$quote$2$quote/" \
      -e "s/\\\${SOVEREIGN_REGION_CANONICAL_LABEL:-}/$3/" \
      -e "s/\\\${SOVEREIGN_WRITER_REGION_ID:=\\\${SOVEREIGN_PRIMARY_REGION:=}}/$4/" > "$tmp/values.yaml"
  left="$(grep -v '^[[:space:]]*#' "$tmp/values.yaml" | grep '\${' || true)"
  [ -z "$left" ] || fail "a Flux variable of slot 12 is left: $left"
}
render() { "$helm" template external-dns "$chart_dir" -n external-dns "$@"; }
provider() { yq -N 'select(.kind == "Deployment") | .spec.template.spec.containers[0].args[]' "$1" | sed -n 's/^--provider=//p'; }
# want <provider> <what> <slot_values arguments>
want() {
  local p="$1" what="$2" got
  shift 2
  slot_values "$@"
  render -f "$tmp/values.yaml" > "$tmp/render.yaml"
  got="$(provider "$tmp/render.yaml")"
  [ "$got" = "$p" ] || fail "$what: the provider is '$got', want '$p'"
}

render > "$tmp/default.yaml"
got="$(provider "$tmp/default.yaml")"
[ "$got" = pdns ] || fail "W1 the default render has the provider '$got', want pdns"
want pdns "W1 one region" primary "" "" ""
want pdns "W1 a list of one region" primary '[{"cloudRegion":"region-a"}]' region-a region-a
pass "W1 one region writes its zones"

regions='[{"cloudRegion":"region-a"},{"cloudRegion":"region-b"}]'
for quote in "" "'"; do
  want pdns "W2 the writer region" primary "$regions" region-a region-a
  cp "$tmp/render.yaml" "$tmp/writer.yaml"
  want inmemory "W2 the other region writes into its copy of the zones" secondary "$regions" region-b region-a
  sed 's/--provider=inmemory/--provider=pdns/' "$tmp/render.yaml" | cmp -s - "$tmp/writer.yaml" || fail "W2 the two regions differ in more than the provider"
done
quote=""
pass "W2 of two regions only the writer writes records"

want pdns "W3 the promoted region" secondary "$regions" region-b region-b
want inmemory "W3 the former writer" primary "$regions" region-a region-b
want pdns "W3 an unlisted writer, the primary role" primary "$regions" region-a region-x
want inmemory "W3 an unlisted writer, the secondary role" secondary "$regions" region-b region-x
want inmemory "W3 no writer value, the secondary role" secondary "$regions" region-b ""
want inmemory "W3 bare region ids" secondary '["region-a","region-b"]' region-b region-a
pass "W3 a promotion exchanges the two; without a listed writer the role decides"

quote="'"
slot_values secondary '[{"cloudRegion":"region-a"},' region-b region-a
if render -f "$tmp/values.yaml" > "$tmp/bad.yaml" 2>&1; then fail "W4 an unreadable region list renders"; fi
grep -q 'JSON' "$tmp/bad.yaml" || fail "W4 the render fails for another reason: $(tail -3 "$tmp/bad.yaml")"
quote=""
slot_values secondary '[{"cloudRegion":"region-a"},{"role":"secondary"}]' region-b region-a
if render -f "$tmp/values.yaml" > "$tmp/bad.yaml" 2>&1; then fail "W4 a region without a name renders"; fi
grep -q 'element 1 of the region list names no region (cloudRegion)' "$tmp/bad.yaml" || fail "W4 the render fails without a clear text: $(tail -3 "$tmp/bad.yaml")"
pass "W4 an unreadable list and an element without its region fail the render"

for k in role json self writer; do
  a="$(yq "select(.kind == \"HelmRelease\") | .spec.values.external-dns.regions.$k" "$slot")"
  b="$(yq "select(.kind == \"HelmRelease\") | .spec.values.regions.$k" "$kit/11-powerdns.yaml")"
  [ -n "$b" ] && [ "$b" != null ] || fail "W5 slot 11 names no regions.$k"
  [ "$a" = "$b" ] || fail "W5 regions.$k is '$a' in slot 12 and '$b' in slot 11"
done
pass "W5 slot 12 and slot 11 name the regions and the writer alike"
