#!/usr/bin/env bash
# bp-cert-manager-powerdns-webhook: the Sovereign's own zone gets a pair of
# ClusterIssuers of its own, and the two issuers of the central path do not
# change (SOV-310).
#
# Kit slot 49 sets values.ownZone. The pair letsencrypt-dns01-prod-own-zone
# and letsencrypt-dns01-staging-own-zone then writes the challenges of the
# Sovereign's zone into the Sovereign's own PowerDNS. A Sovereign names that
# pair in WILDCARD_CERT_ISSUER only when its parent delegates its zone to it;
# every other Sovereign and every Organization keeps the issuers
# letsencrypt-dns01-prod-powerdns and letsencrypt-dns01-staging-powerdns.
#
# Cases:
#   Z1 the default render holds no issuer of the own zone.
#   Z2 the values of kit slot 49 (its Flux variables replaced) render the
#      pair: production and staging ACME directories, distinct account keys,
#      one solver each, for the zone t1.sov.test only, with the in-cluster
#      API host and the Secret powerdns-webhook-api-key.
#   Z3 the two issuers of the central path render byte for byte the same
#      with and without values.ownZone; given a commit as the second
#      argument, also the same as that commit's chart renders them with the
#      values of kit slot 49 (the acceptance command gives origin/main).
#   Z4 SOV-330: with Organization pool domains among the parent domains of
#      kit slot 49 (ownZone.parentDomains, role org-pool), each issuer of the
#      pair has one solver per zone, the own zone first: dnsZones of exactly
#      that zone, the in-cluster API host and the Secret
#      powerdns-webhook-api-key; an entry of another role gets none.
#
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>` under the yq of
# the release (v4.44.3); only plain selections and index access are used.
set -euo pipefail

chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
base="${2:-}"
root="$(git -C "$(dirname "$0")" rev-parse --show-toplevel)"
slot="$root/clusters/_template/bootstrap-kit/49-bp-cert-manager-powerdns-webhook.yaml"
helm="${HELM_BIN:-helm}"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }
pass() { echo "PASS: $1"; }
central="letsencrypt-dns01-prod-powerdns letsencrypt-dns01-staging-powerdns"

# Subcharts: built only when they are missing, as the chart's other tests do
# (CI's chart-test job has built them; a build over its Chart.lock needs every
# repository added). A Chart.lock this build writes is removed again.
if [ -z "$(ls -A "$chart_dir/charts" 2>/dev/null)" ]; then
  lock=0
  [ ! -f "$chart_dir/Chart.lock" ] || lock=1
  "$helm" dependency build "$chart_dir" >/dev/null
  [ "$lock" = 1 ] || rm -f "$chart_dir/Chart.lock"
fi

# issuer <render> <name>: the ClusterIssuer <name> of the render, as Helm wrote it
issuer() {
  awk -v want="  name: $2" '
    $0 == "---" { if (keep) printf "%s", doc; doc = ""; keep = 0; kind = 0; next }
    { doc = doc $0 "\n" }
    $0 == "kind: ClusterIssuer" { kind = 1 }
    kind && $0 == want { keep = 1 }
    END { if (keep) printf "%s", doc }' "$1"
}

# Z1
"$helm" template cert-manager-powerdns-webhook "$chart_dir" -n cert-manager --set clusterIssuer.enabled=true > "$tmp/default.yaml"
[ "$(grep -c -e '-own-zone$' "$tmp/default.yaml" || true)" = 0 ] || fail "Z1 the default render holds an issuer of the own zone"
pass "Z1 the default render holds no issuer of the own zone"

# Z2
yq 'select(.kind == "HelmRelease") | .spec.values' "$slot" \
  | sed -e 's/\${SOVEREIGN_FQDN}/t1.sov.test/g' -e 's/\${PDNS_API_HOST:=\([^}]*\)}/\1/g' \
    -e 's/\${PARENT_DOMAINS_YAML:=\[\]}/[{name: "sov.test", role: "primary"}]/' > "$tmp/slot.yaml"
left="$(grep -v '^[[:space:]]*#' "$tmp/slot.yaml" | grep '\${' || true)"
[ -z "$left" ] || fail "Z2 a Flux variable of slot 49 is left: $left"
"$helm" template cert-manager-powerdns-webhook "$chart_dir" -n cert-manager -f "$tmp/slot.yaml" > "$tmp/slot-render.yaml"
for v in "prod https://acme-v02.api.letsencrypt.org/directory production" "staging https://acme-staging-v02.api.letsencrypt.org/directory staging"; do
  set -- $v
  name="letsencrypt-dns01-$1-own-zone"
  issuer "$tmp/slot-render.yaml" "$name" > "$tmp/own.yaml"
  got="$(yq '[.metadata.labels["catalyst.openova.io/issuer-env"], .spec.acme.server, .spec.acme.privateKeySecretRef.name, (.spec.acme.solvers | length | tostring), (.spec.acme.solvers[0].selector.dnsZones | join(",")), .spec.acme.solvers[0].dns01.webhook.config.host, .spec.acme.solvers[0].dns01.webhook.config.apiKeySecretRef.name, .spec.acme.solvers[0].dns01.webhook.config.apiKeySecretRef.key] | join(" ")' "$tmp/own.yaml")"
  want="$3 $2 $name-account-key 1 t1.sov.test http://powerdns.powerdns.svc.cluster.local:8081 powerdns-webhook-api-key api-key"
  [ "$got" = "$want" ] || fail "Z2 $name is '$got', want '$want'"
done
pass "Z2 slot 49 renders the pair of the own zone: one solver for t1.sov.test on the Sovereign's own PowerDNS"

# Z3
yq 'del(.ownZone)' "$tmp/slot.yaml" > "$tmp/slot-without.yaml"
"$helm" template cert-manager-powerdns-webhook "$chart_dir" -n cert-manager -f "$tmp/slot-without.yaml" > "$tmp/without.yaml"
renders="$tmp/without.yaml"
if [ -n "$base" ]; then
  mkdir -p "$tmp/base"
  git -C "$root" archive "$base" platform/cert-manager-powerdns-webhook/chart | tar -x -C "$tmp/base"
  cp -R "$chart_dir/charts" "$tmp/base/platform/cert-manager-powerdns-webhook/chart/"
  "$helm" template cert-manager-powerdns-webhook "$tmp/base/platform/cert-manager-powerdns-webhook/chart" -n cert-manager -f "$tmp/slot.yaml" > "$tmp/base.yaml"
  renders="$renders $tmp/base.yaml"
fi
for name in $central; do
  issuer "$tmp/slot-render.yaml" "$name" > "$tmp/this.yaml"
  grep -q -x 'kind: ClusterIssuer' "$tmp/this.yaml" || fail "Z3 $name is not rendered"
  for r in $renders; do
    issuer "$r" "$name" > "$tmp/other.yaml"
    cmp -s "$tmp/this.yaml" "$tmp/other.yaml" || fail "Z3 $name differs from $(basename "$r" .yaml): $(diff "$tmp/other.yaml" "$tmp/this.yaml" | head -5)"
  done
done
pass "Z3 the issuers of the central path are byte for byte those rendered without the own zone${base:+ and those of $base}"

# Z4
sed -e 's/{name: "sov.test", role: "primary"}/{name: "sov.test", role: "primary"}, {name: "pool.test", role: "org-pool"}, {name: "Pool2.Test.", role: "org-pool"}, {name: "other.test", role: "other"}/' "$tmp/slot.yaml" > "$tmp/slot-pools.yaml"
grep -q 'name: "pool.test", role: "org-pool"' "$tmp/slot-pools.yaml" || fail "Z4 the parent domains of slot 49 hold no Organization pool domain to test with"
"$helm" template cert-manager-powerdns-webhook "$chart_dir" -n cert-manager -f "$tmp/slot-pools.yaml" > "$tmp/pools-render.yaml"
for name in letsencrypt-dns01-prod-own-zone letsencrypt-dns01-staging-own-zone; do
  issuer "$tmp/pools-render.yaml" "$name" > "$tmp/own.yaml"
  got="$(yq '[(.spec.acme.solvers | length | tostring), (.spec.acme.solvers[0].selector.dnsZones | join(",")), (.spec.acme.solvers[1].selector.dnsZones | join(",")), (.spec.acme.solvers[2].selector.dnsZones | join(","))] | join(" ")' "$tmp/own.yaml")"
  [ "$got" = "3 t1.sov.test pool.test pool2.test" ] || fail "Z4 $name solves '$got', want '3 t1.sov.test pool.test pool2.test'"
  for i in 1 2; do
    got="$(yq "[.spec.acme.solvers[$i].dns01.webhook.config.host, .spec.acme.solvers[$i].dns01.webhook.config.apiKeySecretRef.name, .spec.acme.solvers[$i].dns01.webhook.config.apiKeySecretRef.key] | join(\" \")" "$tmp/own.yaml")"
    [ "$got" = "http://powerdns.powerdns.svc.cluster.local:8081 powerdns-webhook-api-key api-key" ] || fail "Z4 $name solver $i writes to '$got'"
  done
done
pass "Z4 each issuer of the own zone has one solver per Organization pool domain, on the Sovereign's own PowerDNS"
