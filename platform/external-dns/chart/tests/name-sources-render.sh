#!/usr/bin/env bash
# bp-external-dns: the kinds whose names are published are exactly the ones that
# an admission rule of platform/kyverno-policies holds to their owner (SEC-659).
#
#   N1 the chart's defaults render the sources service and gateway-httproute and
#      no other, and no argument that makes a name in another way.
#   N2 the values of kit slot 12 leave that as it is.
#   N3 the policy dns-name-ownership matches the kinds of both sources, a Service
#      also by the write of its status, and reads the two annotations in which
#      they state a name.
#   N4 the program reads only those two kinds and the ones it needs for their
#      addresses: its ClusterRole grants no Ingress.
#
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>` under the yq of
# the release (v4.44.3).
set -euo pipefail

chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
root="$(git -C "$(dirname "$0")" rev-parse --show-toplevel)"
slot="$root/clusters/_template/bootstrap-kit/12-external-dns.yaml"
policy="$root/platform/kyverno-policies/chart/tests/dns-name-ownership/policy.yaml"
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

# judge <case> <helm arguments>: the sources and the other arguments of a render
judge() {
  local case="$1" got made
  shift
  "$helm" template external-dns "$chart_dir" -n external-dns "$@" > "$tmp/$case.yaml"
  yq -N 'select(.kind == "Deployment") | .spec.template.spec.containers[0].args[]' "$tmp/$case.yaml" > "$tmp/args"
  got="$(sed -n 's/^--source=//p' "$tmp/args" | sort | paste -sd' ' -)"
  [ "$got" = "gateway-httproute service" ] || fail "$case the sources are '$got', want 'gateway-httproute service'"
  made="$(grep -E '^--(fqdn-template|combine-fqdn-annotation|compatibility|connector-source-server|crd-source)' "$tmp/args" || true)"
  [ -z "$made" ] || fail "$case an argument makes names in another way: $made"
}

judge N1
pass "N1 the defaults publish the names of Services and HTTPRoutes"

yq 'select(.kind == "HelmRelease") | .spec.values' "$slot" \
  | sed -e 's/\${PARENT_DOMAINS_FILTER:-\["\${SOVEREIGN_FQDN}"\]}/["t1.sov.test"]/' \
    -e 's/\${SOVEREIGN_FQDN}/t1.sov.test/g' -e 's/\${SOVEREIGN_REGION_ROLE:=primary}/primary/' \
    -e 's/\${SOVEREIGN_REGIONS_JSON:-}//' -e 's/\${SOVEREIGN_REGION_CANONICAL_LABEL:-}//' \
    -e 's/\${SOVEREIGN_WRITER_REGION_ID:=\${SOVEREIGN_PRIMARY_REGION:=}}//' > "$tmp/slot.yaml"
left="$(grep -v '^[[:space:]]*#' "$tmp/slot.yaml" | grep '\${' || true)"
[ -z "$left" ] || fail "N2 a Flux variable of slot 12 is left: $left"
grep -q 't1.sov.test' "$tmp/slot.yaml" || fail "N2 slot 12 gave no values"
judge N2 -f "$tmp/slot.yaml"
pass "N2 kit slot 12 publishes the names of the same two kinds"

kinds="$(yq -N '.spec.matchConstraints.resourceRules[].resources[]' "$policy" | sort | paste -sd' ' -)"
[ "$kinds" = "httproutes services services/status" ] || fail "N3 dns-name-ownership matches '$kinds', want 'httproutes services services/status'"
yq -N '.spec.variables[] | select(.name == "entries") | .expression' "$policy" > "$tmp/entries.cel"
for annotation in hostname internal-hostname; do
  grep -qF "'external-dns.alpha.kubernetes.io/$annotation'" "$tmp/entries.cel" || fail "N3 dns-name-ownership does not read the annotation $annotation"
done
pass "N3 the policy dns-name-ownership holds both kinds"

granted="$(yq -N 'select(.kind == "ClusterRole") | .rules[].resources[]' "$tmp/N1.yaml" | sort -u | paste -sd' ' -)"
case " $granted " in
  *" ingresses "*) fail "N4 the ClusterRole grants Ingresses: $granted" ;;
  *" httproutes "*) pass "N4 the ClusterRole grants no Ingress" ;;
  *) fail "N4 the ClusterRole of the render does not grant HTTPRoutes: '$granted'" ;;
esac
