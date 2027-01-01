#!/usr/bin/env bash
# bp-catalyst-platform — SVC-635: the default address of the tenant service
# names a Service that this chart creates.
#
# A service that asks the tenant service reads TENANT_URL and, when it is not
# set, takes DefaultURL of core/services/shared/orgroutes/orgroutes.go. Renders
# the chart with the marketplace on and asserts:
#   1. DefaultURL is http://<name>.<namespace>.svc.cluster.local:<port> of a
#      rendered Service that is not a deprecated alias.
#   2. TENANT_URL of ConfigMap org-services-config is the same address, so a
#      set and a missing setting lead to the same place.
#   3. Every core/services/*/main.go that reads TENANT_URL takes that shared
#      default, never an address of its own.
# Before SVC-635 the gateway, the notification and the domain service each named
# a Service `organization` that never existed: case 3 fails there, and case 1
# fails with that name in DefaultURL.
#
# Usage: bash tests/tenant-service-default-address.sh [CHART_DIR]   (yq v4, helm v3)
set -uo pipefail

chart_dir="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
repo_root="${REPO_ROOT:-$(cd "${chart_dir}/../../.." && pwd)}"
helm="${HELM_BIN:-helm}"
# The chart depends on platform/secrets-lib (SEC-216): build it into charts/ before the first render.
"$helm" dependency build --skip-refresh "${chart_dir}" >/dev/null || { echo "helm dependency build failed"; exit 1; }
tmp="$(mktemp -d)"
trap 'rm -rf "${tmp}"' EXIT
failures=0
pass() { echo "  PASS  $1"; }
fail() { echo "  FAIL  $1"; failures=$((failures + 1)); }
check() { if [ "$2" = "$3" ]; then pass "$1"; else fail "$1: got [$2], want [$3]"; fi; }

f="${tmp}/on.yaml"
"$helm" template smoke "${chart_dir}" --namespace catalyst-system \
  --set global.sovereignFQDN=t01.omani.works \
  --set ingress.hosts.marketplace.host=marketplace.t01.omani.works \
  --set ingress.marketplace.enabled=true >"${f}" 2>"${tmp}/err" \
  || { echo "helm template failed:"; cat "${tmp}/err"; exit 1; }

default_url="$(sed -n 's/^const DefaultURL = "\([^"]*\)"$/\1/p' "${repo_root}/core/services/shared/orgroutes/orgroutes.go")"

echo "[tenant-service-default-address] SVC-635"
# Every address under which a Service of the chart answers, aliases left out.
addresses="$(yq ea '[select(.kind == "Service" and .metadata.annotations["catalyst.openova.io/deprecated-alias-for"] == null)] | .[] | . as $s | .spec.ports[] | "http://" + $s.metadata.name + "." + $s.metadata.namespace + ".svc.cluster.local:" + (.port | tostring)' "${f}")"
if [ -n "${default_url}" ] && grep -qxF -- "${default_url}" <<<"${addresses}"; then
  pass "1 DefaultURL names a Service of the chart (${default_url})"
else
  fail "1 DefaultURL [${default_url}] names no Service of the chart"
fi

check "2 TENANT_URL of org-services-config is DefaultURL" \
  "$(yq ea '[select(.kind == "ConfigMap" and .metadata.name == "org-services-config")] | .[0].data.TENANT_URL' "${f}")" \
  "${default_url}"

readers=0
for main in "${repo_root}"/core/services/*/main.go; do
  grep -q '"TENANT_URL"' "${main}" || continue
  readers=$((readers + 1))
  service="$(basename "$(dirname "${main}")")"
  check "3 ${service} takes the shared default" \
    "$(sed -n 's/.*getEnv("TENANT_URL", \(.*\)).*/\1/p' "${main}")" "orgroutes.DefaultURL"
done
if [ "${readers}" -eq 0 ]; then fail "3 no core/services/*/main.go reads TENANT_URL"; fi

if [ "${failures}" -ne 0 ]; then
  echo "[tenant-service-default-address] ${failures} case(s) failed"
  exit 1
fi
echo "[tenant-service-default-address] all cases passed"
