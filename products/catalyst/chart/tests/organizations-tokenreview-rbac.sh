#!/usr/bin/env bash
# bp-catalyst-platform — SEC-620: the organizations service can judge the
# caller of its internal routes, and billing has the token to show it.
#
# Renders the chart with the marketplace on and asserts:
#   1. One ClusterRoleBinding, org-services-organizations-tokenreview, binds
#      ClusterRole system:auth-delegator to exactly ServiceAccount
#      org-services/organizations, and no other binding names that account.
#   2. The organizations Pod runs as organizations with no automounted token;
#      its projected volume holds the pod's own token (no audience: the API
#      server's) and the cluster CA, mounted read-only where
#      core/services/shared/tokenreview/tokenreview.go reads them.
#   3. The billing Pod carries a projected token whose audience is
#      InternalAudience of core/services/tenant/handlers/internal_caller.go,
#      mounted read-only where core/services/billing/main.go looks for it, and InternalCaller is the account that Pod runs as.
#   4. INTERNAL_TOKENLESS_UNTIL renders only for the upgrade that first gives
#      billing its token: not in this render, not with no billing Deployment,
#      not with one that has the token; with one that lacks it, a time within
#      the hour from now.
#   5. With the marketplace off the binding does not render.
#
# Usage: bash tests/organizations-tokenreview-rbac.sh [CHART_DIR]   (yq v4, helm v3)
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

base=(--namespace catalyst-system --set global.sovereignFQDN=t01.omani.works
  --set ingress.hosts.marketplace.host=marketplace.t01.omani.works)
render() {  # $1 = output file, the rest: helm flags
  local out="$1"; shift
  "$helm" template smoke "${chart_dir}" "${base[@]}" "$@" >"${out}" 2>"${tmp}/err" \
    || { echo "helm template failed:"; cat "${tmp}/err"; exit 1; }
}
render "${tmp}/on.yaml" --set ingress.marketplace.enabled=true
render "${tmp}/off.yaml" --set ingress.marketplace.enabled=false

q() { yq ea "$1" "$2"; }   # one expression over every document of a render, collected
go_const() {  # $1 = file, $2 = name: the string value of a Go constant
  sed -n 's/^\(const \|[[:space:]]*\)'"$2"'[[:space:]]*=[[:space:]]*"\([^"]*\)".*/\2/p' "$1"
}
review_go="${repo_root}/core/services/shared/tokenreview/tokenreview.go"
tenant_go="${repo_root}/core/services/tenant/handlers/internal_caller.go"
billing_go="${repo_root}/core/services/billing/main.go"
binds_sa='[select((.kind == "ClusterRoleBinding" or .kind == "RoleBinding") and ((.subjects // []) | map(select(.kind == "ServiceAccount" and .name == "organizations" and .namespace == "org-services")) | length) > 0)]'
crb='[select(.kind == "ClusterRoleBinding" and .metadata.name == "org-services-organizations-tokenreview")]'
pod() { echo '[select(.kind == "Deployment" and .metadata.name == "'"$1"'" and .metadata.namespace == "org-services")] | .[0].spec.template.spec'; }
sources='.projected.sources | map((.serviceAccountToken.path // "") + "|" + (.serviceAccountToken.audience // "") + "|" + (.configMap.name // "") + "|" + ((.configMap.items // []) | map(.key + ">" + .path) | join(","))) | join(";")'
mount_of() {  # $1 = deployment (and container), $2 = volume: "<path> <readOnly>"
  q "$(pod "$1")"' | .containers[] | select(.name == "'"$1"'") | .volumeMounts[] | select(.name == "'"$2"'") | .mountPath + " " + (.readOnly | tostring)' "${f}"
}
f="${tmp}/on.yaml"

echo "[organizations-tokenreview-rbac] SEC-620"
check "1 one ClusterRoleBinding org-services-organizations-tokenreview to system:auth-delegator" \
  "$(q "${crb}"' | map(.roleRef | .apiGroup + " " + .kind + " " + .name) | join(";")' "${f}")" \
  "rbac.authorization.k8s.io ClusterRole system:auth-delegator"
check "1 its one subject is ServiceAccount org-services/organizations" \
  "$(q "${crb}"' | .[0].subjects | map(.kind + " " + .namespace + "/" + .name) | join(";")' "${f}")" \
  "ServiceAccount org-services/organizations"
check "1 no other binding names ServiceAccount org-services/organizations" \
  "$(q "${binds_sa}"' | map(.kind + " " + .metadata.name) | join(";")' "${f}")" \
  "ClusterRoleBinding org-services-organizations-tokenreview"

check "2 the organizations Pod runs as organizations with no automounted token" \
  "$(q "$(pod organizations)"' | .serviceAccountName + " " + (.automountServiceAccountToken | tostring)' "${f}")" "organizations false"
check "2 volume kube-api-access: the pod token with the API server's audience, and the cluster CA" \
  "$(q "$(pod organizations)"' | .volumes[] | select(.name == "kube-api-access") | '"${sources}" "${f}")" \
  "token|||;||kube-root-ca.crt|ca.crt>ca.crt"
mount="$(mount_of organizations kube-api-access)"
check "2 mounted read-only" "${mount#* }" "true"
check "2 the token file is DefaultPodJWTFile" "${mount% *}/token" "$(go_const "${review_go}" DefaultPodJWTFile)"
check "2 the CA file is DefaultClusterCAFile" "${mount% *}/ca.crt" "$(go_const "${review_go}" DefaultClusterCAFile)"

check "3 billing's token has the audience the internal routes ask for" \
  "$(q "$(pod billing)"' | .volumes[] | select(.name == "organizations-token") | '"${sources}" "${f}")" \
  "token|$(go_const "${tenant_go}" InternalAudience)||"
mount="$(mount_of billing organizations-token)"
check "3 mounted read-only" "${mount#* }" "true"
check "3 the file is the default of billing's TENANT_TOKEN_FILE" "${mount% *}/token" \
  "$(sed -n 's/.*getEnv("TENANT_TOKEN_FILE", "\([^"]*\)").*/\1/p' "${billing_go}")"
check "3 the admitted account is the one the billing Pod runs as" \
  "system:serviceaccount:org-services:$(q "$(pod billing)"' | .serviceAccountName' "${f}")" \
  "$(go_const "${tenant_go}" InternalCaller)"

check "4 a render without a cluster demands the token" \
  "$(q "$(pod organizations)"' | [.containers[].env[] | select(.name == "INTERNAL_TOKENLESS_UNTIL")] | length' "${f}")" 0
# The live billing Deployment comes from a lookup, which a render cannot fill:
# the template that judges it is rendered on its own with each state of it.
probe="${tmp}/probe"
mkdir -p "${probe}/templates"
cp "${chart_dir}/templates/org-services/_internal-token-grace.tpl" "${probe}/templates/"
printf 'apiVersion: v2\nname: probe\nversion: 0.0.1\n' >"${probe}/Chart.yaml"
printf 'until: {{ include "org-services.internalTokenlessUntil" .Values.live | quote }}\n' >"${probe}/templates/probe.yaml"
until_for() {  # $1 = the live Deployment as JSON
  printf '{"live": %s}\n' "$1" >"${tmp}/live.json"
  "$helm" template probe "${probe}" -f "${tmp}/live.json" | yq '.until'
}
volumes() { printf '{"kind":"Deployment","spec":{"template":{"spec":{%s}}}}' "$1"; }
check "4 no billing Deployment (a fresh install): no grace" "$(until_for '{}')" ""
check "4 billing already has the token: no grace" \
  "$(until_for "$(volumes '"volumes":[{"name":"kube-api-access"},{"name":"organizations-token"}]')")" ""
now="$(date -u +%s)"
for state in '"volumes":[{"name":"kube-api-access"}]' '"containers":[]'; do
  until="$(until_for "$(volumes "${state}")")"
  end="$(date -u -d "${until:-1970-01-01}" +%s)"
  left=$((end - now))
  if [ "${left}" -ge 3595 ] && [ "${left}" -le 3660 ]; then
    pass "4 billing without the token (${state%%:*}): a grace of one hour"
  else
    fail "4 billing without the token (${state%%:*}): got [${until}], ${left} s from now, want one hour"
  fi
done

check "5 marketplace off: the binding does not render" "$(q "${crb}"' | length' "${tmp}/off.yaml")" 0

if [ "${failures}" -ne 0 ]; then
  echo "[organizations-tokenreview-rbac] ${failures} case(s) failed"
  exit 1
fi
echo "[organizations-tokenreview-rbac] all cases passed"
