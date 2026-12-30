#!/usr/bin/env bash
# route-host-ownership-table.sh - the policy route-host-ownership decides each host of
# tests/route-host-ownership/hosts.tsv as the table says (SEC-648). The API
# (internal/routehosts) and the charts bp-wordpress-tenant and bp-librechat are tested with
# the same table, so the three cannot disagree about what a host may be.
#
# It writes one HTTPRoute of the namespace acme for each line into a folder of its own and
# runs `kyverno test` on it with the policy and the Gateways of tests/route-host-ownership.
#
# Usage: bash route-host-ownership-table.sh    Exit code: 0 pass, 1 a line is decided otherwise.
set -euo pipefail
export LC_ALL=C
SUITE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/route-host-ownership"
TAG="[route-host-ownership-table]"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
cp "$SUITE"/crd-*.yaml "$SUITE/cluster-resources.yaml" "$SUITE/policy.yaml" "$TMP/"

n=0 pass="" fail=""
: >"$TMP/resources.yaml"
while IFS=$'\t' read -r host owner chart word; do
  case "$host" in '#'* | '') continue ;; esac
  n=$((n + 1))
  case "$owner" in
    admit) pass="$pass      - acme/line-$n"$'\n' ;;
    refuse) fail="$fail      - acme/line-$n"$'\n' ;;
    *) echo "$TAG FAIL the line of $host says $owner, not admit or refuse"; exit 1 ;;
  esac
  printf -- '---\napiVersion: gateway.networking.k8s.io/v1\nkind: HTTPRoute\nmetadata: {name: line-%s, namespace: acme}\nspec:\n  parentRefs: [{name: cilium-gateway-console, namespace: kube-system}]\n  hostnames: ["%s"]\n  rules: [{backendRefs: [{name: web, port: 80}]}]\n' \
    "$n" "$host" >>"$TMP/resources.yaml"
  echo "  line-$n $host: $owner"
done <"$SUITE/hosts.tsv"
if [ -z "$pass" ] || [ -z "$fail" ]; then
  echo "$TAG FAIL hosts.tsv needs a host that is admitted and one that is refused"
  exit 1
fi

result() {
  printf '  - policy: route-host-ownership\n    isValidatingPolicy: true\n    kind: HTTPRoute\n    resources:\n%s    result: %s\n' "$2" "$1"
}
{
  printf 'apiVersion: cli.kyverno.io/v1alpha1\nkind: Test\nmetadata: {name: route-host-ownership-table}\n'
  printf 'clusterResources: [cluster-resources.yaml]\npolicies: [policy.yaml]\nresources: [resources.yaml]\nresults:\n'
  result pass "$pass"
  result fail "$fail"
} >"$TMP/kyverno-test.yaml"
kyverno test "$TMP"
echo "$TAG PASS $n hosts"
