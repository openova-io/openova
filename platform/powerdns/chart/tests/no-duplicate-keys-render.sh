#!/usr/bin/env bash
# bp-powerdns — no rendered document writes one key of a mapping twice.
#
# `helm template` and a plain `helm install` accept a mapping with the same key
# twice. Flux does not: it reads every rendered manifest again before it
# applies it, with a parser that refuses a second key, and the whole install
# ends there ("mapping key ... already defined"). The labels helper of this
# chart ends with catalyst.openova.io/component, so a template that takes the
# helper and writes that label once more renders such a document.
#
#   E1 no mapping of any document of any render holds a key twice;
#   E2 the renders hold the two objects that only some values bring: the
#      SecretProviderClass powerdns-zone-transfer (an own zone, two regions) and
#      the ConfigMap powerdns-geo-failover-spec (an Application in two regions);
#   E3 the check itself sees a key written twice.
#
# Renders: the values of kit slot 11 with one region, the writer of two regions
# with an Application placed in both, the secondary of two and the writer before
# the registry of the regions exists; and the chart's own defaults.
#
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>` under the yq of
# the release (v4.44.3).
set -euo pipefail

chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
root="$(git -C "$(dirname "$0")" rev-parse --show-toplevel)"
slot="$root/clusters/_template/bootstrap-kit/11-powerdns.yaml"
helm="${HELM_BIN:-helm}"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }
pass() { echo "PASS: $1"; }

# Subcharts: built only when they are missing, as the chart's other tests do. A
# Chart.lock this build writes is removed again.
if [ -z "$(ls -A "$chart_dir/charts" 2>/dev/null)" ]; then
  lock=0
  [ ! -f "$chart_dir/Chart.lock" ] || lock=1
  "$helm" dependency build "$chart_dir" >/dev/null
  [ "$lock" = 1 ] || rm -f "$chart_dir/Chart.lock"
fi

# The values of the slot, its substitutes filled in as Flux does (see
# service-endpoints-render.sh).
release="$(yq 'select(.kind == "HelmRelease" and .metadata.name == "bp-powerdns") | .spec.releaseName' "$slot")"
yq 'select(.kind == "HelmRelease" and .metadata.name == "bp-powerdns") | .spec.values | ... comments=""' "$slot" \
  | sed -e 's/\${PARENT_DOMAINS_YAML}/[{name: "sov.test", role: "primary"}]/' \
    -e 's/\${SOVEREIGN_FQDN}/t1.sov.test/' \
    -e 's/\${WILDCARD_CERT_ISSUER:=}/letsencrypt-dns01-prod-own-zone/' \
    -e 's/\${POWERDNS_DNSDIST_HOSTPORT:=false}/true/' \
    -e 's/\${SOVEREIGN_LB_IP:=}/192.0.2.10/' \
    -e 's/\${SOVEREIGN_CONSOLE_LB_IP:=}/192.0.2.11/' \
    -e 's/\${[A-Z0-9_]*:[=-]\([^{}]*\)}/\1/g' \
    -e 's/\${[A-Z0-9_]*:[=-]\([^{}]*\)}/\1/g' > "$tmp/kit.yaml"
if grep -F '${' "$tmp/kit.yaml"; then fail "a substitute of slot 11 has no value here"; fi

printf '%s' '[{"cloudRegion":"a"},{"cloudRegion":"b"}]' > "$tmp/two.json"
printf '%s' '{"regions":[{"meshEndpoint":{"ips":["10.1.0.5"]},"edgeAddress":"192.0.2.21"},{"meshEndpoint":{"ips":["10.2.0.5"]},"edgeAddress":"192.0.2.22"}]}' > "$tmp/registry.json"
render() { "$helm" template "$release" "$chart_dir" -n powerdns --api-versions postgresql.cnpg.io/v1 "$@"; }
two() { render -f "$tmp/kit.yaml" --set-file "regions.json=$tmp/two.json" --set-file "regions.registry=$tmp/registry.json" "$@"; }
render -f "$tmp/kit.yaml" > "$tmp/one-region.yaml"
two --set regions.self=a --set 'geoFailover.records[0].hostname=shop.t1.sov.test' \
  --set 'geoFailover.records[0].regions={a,b}' > "$tmp/writer.yaml"
two --set regions.role=secondary --set regions.self=b > "$tmp/secondary.yaml"
render -f "$tmp/kit.yaml" --set-file "regions.json=$tmp/two.json" --set regions.self=a > "$tmp/early.yaml"
render --set 'zones[0].name=t1.sov.test' --set anycast.enabled=true > "$tmp/defaults.yaml"

# twice <render>: a line "Kind/name: path: key,key" for each mapping that holds
# a key a second time.
twice() {
  yq -N '(.kind + "/" + .metadata.name) as $o
    | .. | select(tag == "!!map")
    | select((keys | length) != (keys | unique | length))
    | $o + ": " + (path | join(".")) + ": " + (keys | group_by(.) | map(select(length > 1) | .[0]) | join(","))' "$1"
}

# E3 first: a check that sees nothing proves nothing.
printf '%s\n' 'kind: ConfigMap' 'metadata:' '  name: probe' '  labels:' '    a: one' '    b: two' '    a: three' > "$tmp/probe.yaml"
[ "$(twice "$tmp/probe.yaml")" = "ConfigMap/probe: metadata.labels: a" ] \
  || fail "E3: the check does not see a key written twice: $(twice "$tmp/probe.yaml")"
pass "E3: the check sees a key written twice"

has() {
  yq -N '.kind + "/" + .metadata.name' "$tmp/$1.yaml" > "$tmp/names"
  grep -Fxq "$2" "$tmp/names" || fail "E2: the render $1 has no $2: $(tr '\n' ' ' < "$tmp/names")"
}
has writer SecretProviderClass/powerdns-zone-transfer
has secondary SecretProviderClass/powerdns-zone-transfer
has writer ConfigMap/powerdns-geo-failover-spec
pass "E2: the renders hold the objects that only two regions bring"

bad=0
for r in one-region writer secondary early defaults; do
  twice "$tmp/$r.yaml" > "$tmp/found"
  while IFS= read -r line; do
    [ -n "$line" ] || continue
    echo "FAIL: E1: $r: $line is written twice" >&2
    bad=1
  done < "$tmp/found"
done
[ "$bad" = 0 ] || exit 1
pass "E1: no rendered mapping holds a key twice"
