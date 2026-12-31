#!/usr/bin/env bash
# bp-catalyst-platform — BSS-629: the provisioning service can judge the caller
# of its internal route, and the organizations service has the token to show it.
#
# Renders the chart with the marketplace on and asserts:
#   1. One ClusterRoleBinding, org-services-provisioning-tokenreview, binds
#      ClusterRole system:auth-delegator to exactly the account the provisioning
#      Pod runs as.
#   2. The organizations Pod carries a projected token whose audience is
#      InternalAudience of core/services/provisioning/handlers/ready_applications.go,
#      mounted read-only where core/services/tenant/main.go looks for it, and
#      InternalCaller is the account that Pod runs as.
#   3. The provisioning Pod has the pod token and may list Pods.
#   4. With the marketplace off the binding does not render.
#
# Usage: bash tests/provisioning-tokenreview-rbac.sh [CHART_DIR]   (yq v4, helm v3)
set -uo pipefail

chart_dir="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
repo_root="${REPO_ROOT:-$(cd "${chart_dir}/../../.." && pwd)}"
helm="${HELM_BIN:-helm}"
# The chart depends on platform/secrets-lib (SEC-216): build it into charts/ before the first render.
"$helm" dependency build --skip-refresh "${chart_dir}" >/dev/null || { echo "helm dependency build failed"; exit 1; }
tmp="$(mktemp -d)"
trap 'rm -rf "${tmp}"' EXIT
failures=0
check() {
  if [ "$2" = "$3" ]; then echo "  PASS  $1"; else echo "  FAIL  $1: got [$2], want [$3]"; failures=$((failures + 1)); fi
}
render() {  # $1 = output file, $2 = marketplace on or off
  "$helm" template smoke "${chart_dir}" --namespace catalyst-system --set global.sovereignFQDN=t01.omani.works \
    --set ingress.hosts.marketplace.host=marketplace.t01.omani.works --set "ingress.marketplace.enabled=$2" >"$1" 2>"${tmp}/err" \
    || { echo "helm template failed:"; cat "${tmp}/err"; exit 1; }
}
f="${tmp}/on.yaml"
render "${f}" true
render "${tmp}/off.yaml" false

q() { yq ea "$1" "$2"; }   # one expression over every document of a render, collected
go_const() {  # $1 = file, $2 = name: the string value of a Go constant
  sed -n 's/^const '"$2"'[[:space:]]*=[[:space:]]*"\([^"]*\)".*/\1/p' "$1"
}
prov_go="${repo_root}/core/services/provisioning/handlers/ready_applications.go"
crb='[select(.kind == "ClusterRoleBinding" and .metadata.name == "org-services-provisioning-tokenreview")]'
pod() { echo '[select(.kind == "Deployment" and .metadata.name == "'"$1"'" and .metadata.namespace == "org-services")] | .[0].spec.template.spec'; }

echo "[provisioning-tokenreview-rbac] BSS-629"
account="$(q "$(pod provisioning)"' | .serviceAccountName' "${f}")"
check "1 the binding to system:auth-delegator" \
  "$(q "${crb}"' | map(.roleRef | .apiGroup + " " + .kind + " " + .name) | join(";")' "${f}")" \
  "rbac.authorization.k8s.io ClusterRole system:auth-delegator"
check "1 its one subject is the provisioning Pod's account" \
  "$(q "${crb}"' | .[0].subjects | map(.kind + " " + .namespace + "/" + .name) | join(";")' "${f}")" \
  "ServiceAccount org-services/${account}"

check "2 the organizations service's token has the audience the route asks for" \
  "$(q "$(pod organizations)"' | .volumes[] | select(.name == "provisioning-token") | .projected.sources | map(.serviceAccountToken.path + "|" + .serviceAccountToken.audience) | join(";")' "${f}")" \
  "token|$(go_const "${prov_go}" InternalAudience)"
mount="$(q "$(pod organizations)"' | .containers[] | select(.name == "organizations") | .volumeMounts[] | select(.name == "provisioning-token") | .mountPath + " " + (.readOnly | tostring)' "${f}")"
check "2 mounted read-only" "${mount#* }" "true"
check "2 the file is the one its main hands to its calls" "${mount% *}/token" \
  "$(sed -n 's/^[[:space:]]*ProvisioningTokenFile:[[:space:]]*getEnv("PROVISIONING_TOKEN_FILE", "\([^"]*\)"),$/\1/p' "${repo_root}/core/services/tenant/main.go")"
check "2 the admitted account is the one the organizations Pod runs as" \
  "system:serviceaccount:org-services:$(q "$(pod organizations)"' | .serviceAccountName' "${f}")" "$(go_const "${prov_go}" InternalCaller)"

check "3 the provisioning Pod keeps its automounted token" \
  "$(q "$(pod provisioning)"' | .automountServiceAccountToken | tostring' "${f}" | sed 's/^null$/true/')" "true"
check "3 its account may list Pods" \
  "$(q '[select(.kind == "ClusterRole" and .metadata.name == "org-provisioning")] | .[0].rules | map(select((.resources | contains(["pods"])) and (.verbs | contains(["list"])))) | length > 0' "${f}")" "true"

check "4 marketplace off: no binding" "$(q "${crb}"' | length' "${tmp}/off.yaml")" 0

if [ "${failures}" -ne 0 ]; then
  echo "[provisioning-tokenreview-rbac] ${failures} case(s) failed"
  exit 1
fi
echo "[provisioning-tokenreview-rbac] all cases passed"
