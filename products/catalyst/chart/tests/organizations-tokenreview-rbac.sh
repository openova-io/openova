#!/usr/bin/env bash
# bp-catalyst-platform — SEC-620: the organizations service can judge the
# caller of its internal routes, and billing has the token to show it.
#
# Renders the chart with the marketplace on and asserts:
#   1. One ClusterRoleBinding, org-services-organizations-tokenreview, binds
#      ClusterRole system:auth-delegator to exactly ServiceAccount
#      org-services/organizations; besides it only the RoleBinding of 4 names
#      that account.
#   2. The organizations Pod runs as organizations with no automounted token;
#      its projected volume holds the pod's own token (no audience: the API
#      server's) and the cluster CA, mounted read-only where
#      core/services/shared/tokenreview/tokenreview.go reads them.
#   3. The billing Pod carries a projected token whose audience is
#      InternalAudience of core/services/tenant/handlers/internal_caller.go,
#      mounted read-only where core/services/billing/main.go looks for it, and
#      InternalCaller is the account that Pod runs as.
#   4. The grace for billing of the release before (SEC-629) is wired at both
#      ends. The organizations service: main.go connects the check, the Pods it
#      looks for are the billing Pods of this render, the volume it looks for
#      is the one with their token, and it may list Pods in org-services and
#      nothing else. Billing: main.go hands the token file to the calls (3).
#   5. The way back: the organizations Pod carries a projected token whose
#      audience is InternalAudience of
#      core/services/billing/handlers/internal_caller.go, mounted read-only at
#      DefaultBillingTokenFile, and InternalCaller there is the account that Pod
#      runs as. Without it no name of an unpaid order is ever given back.
#   6. With the marketplace off none of the bindings renders.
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
check "1 the bindings that name ServiceAccount org-services/organizations are these two" \
  "$(q "${binds_sa}"' | (map(.kind) | join(";")) + " " + (map(.metadata.name) | join(";"))' "${f}")" \
  "ClusterRoleBinding;RoleBinding org-services-organizations-tokenreview;organizations-older-billing"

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
check "3 the file is the one billing's main hands to its calls" "${mount% *}/token" \
  "$(sed -n 's/^[[:space:]]*TenantTokenFile:[[:space:]]*getEnv("TENANT_TOKEN_FILE", "\([^"]*\)"),$/\1/p' "${billing_go}")"
check "3 the admitted account is the one the billing Pod runs as" \
  "system:serviceaccount:org-services:$(q "$(pod billing)"' | .serviceAccountName' "${f}")" \
  "$(go_const "${tenant_go}" InternalCaller)"

older_go="${repo_root}/core/services/tenant/handlers/older_billing.go"
label="$(go_const "${older_go}" billingPodLabel)"
check "4 the organizations service's main connects the check to the cluster's API, once" \
  "$(grep -cE '^[[:space:]]*h\.CheckInternalCallersWith\(api\)$' "${repo_root}/core/services/tenant/main.go")" 1
check "4 the Pods it looks for are the billing Deployment's, and of no other Deployment" \
  "$(q '[select(.kind == "Deployment" and .metadata.namespace == "'"$(go_const "${older_go}" billingPodNamespace)"'" and .spec.template.metadata.labels["'"${label%%=*}"'"] == "'"${label#*=}"'")] | map(.metadata.name) | join(";")' "${f}")" \
  "billing"
check "4 the volume it looks for is the one that holds billing's token" \
  "$(q "$(pod billing)"' | [.volumes[] | select(.projected.sources[].serviceAccountToken.audience == "'"$(go_const "${tenant_go}" InternalAudience)"'") | .name] | join(";")' "${f}")" \
  "$(go_const "${older_go}" billingTokenVolume)"
role='[select(.kind == "Role" and .metadata.name == "organizations-older-billing" and .metadata.namespace == "org-services")]'
check "4 the Role allows the list of Pods and nothing else" \
  "$(q "${role}"' | .[0].rules | map((.apiGroups | join(",")) + "|" + (.resources | join(",")) + "|" + (.verbs | join(","))) | join(";")' "${f}")" \
  "|pods|list"
check "4 its RoleBinding in org-services names that Role and one subject" \
  "$(q '[select(.kind == "RoleBinding" and .metadata.name == "organizations-older-billing" and .metadata.namespace == "org-services")] | map(.roleRef.kind + " " + .roleRef.name + " " + (.subjects | map(.kind + " " + .namespace + "/" + .name) | join(","))) | join(";")' "${f}")" \
  "Role organizations-older-billing ServiceAccount org-services/organizations"

asked_go="${repo_root}/core/services/billing/handlers/internal_caller.go"
check "5 the organizations service's token has the audience billing's internal routes ask for" \
  "$(q "$(pod organizations)"' | .volumes[] | select(.name == "billing-token") | '"${sources}" "${f}")" \
  "token|$(go_const "${asked_go}" InternalAudience)||"
mount="$(mount_of organizations billing-token)"
check "5 mounted read-only" "${mount#* }" "true"
check "5 the file is the one the service reads" "${mount% *}/token" \
  "$(go_const "${repo_root}/core/services/tenant/handlers/name_payment.go" DefaultBillingTokenFile)"
check "5 the account billing admits is the one the organizations Pod runs as" \
  "system:serviceaccount:org-services:$(q "$(pod organizations)"' | .serviceAccountName' "${f}")" \
  "$(go_const "${asked_go}" InternalCaller)"

check "6 marketplace off: no binding names the account" "$(q "${binds_sa}"' | length' "${tmp}/off.yaml")" 0

if [ "${failures}" -ne 0 ]; then
  echo "[organizations-tokenreview-rbac] ${failures} case(s) failed"
  exit 1
fi
echo "[organizations-tokenreview-rbac] all cases passed"
