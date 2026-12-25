#!/usr/bin/env bash
# bp-catalyst-platform — BSS-124: order capture (billing) may make the debit
# port's one TokenReview call, and nothing more.
#
# Renders the chart with the marketplace on and asserts the values each clause
# names:
#   1. One ClusterRoleBinding, org-services-billing-tokenreview, binds
#      ClusterRole system:auth-delegator to exactly ServiceAccount
#      org-services/billing.
#   2. No other binding names that ServiceAccount.
#   3. The billing Pod runs as billing with no automounted token, and its
#      projected volume kube-api-access holds the pod's own token (no
#      audience: the API server's) and the cluster CA, mounted read-only.
#   4. The mounted files are the ones the code reads: DefaultPodJWTFile and
#      DefaultClusterCAFile of core/services/shared/auth/tokenreview/tokenreview.go.
#   5. With the marketplace off the binding does not render.
# On the chart before BSS-124 cases 1 to 4 fail.
#
# Usage: bash tests/billing-tokenreview-rbac.sh [CHART_DIR]   (yq v4, helm v3)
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
go_const() {  # the string value of a Go constant in tokenreview.go
  sed -n 's/^[[:space:]]*'"$1"'[[:space:]]*=[[:space:]]*"\([^"]*\)".*/\1/p' \
    "${repo_root}/core/services/shared/auth/tokenreview/tokenreview.go"
}
binds_sa='[select((.kind == "ClusterRoleBinding" or .kind == "RoleBinding") and ((.subjects // []) | map(select(.kind == "ServiceAccount" and .name == "billing" and .namespace == "org-services")) | length) > 0)]'
crb='[select(.kind == "ClusterRoleBinding" and .metadata.name == "org-services-billing-tokenreview")]'
pod='[select(.kind == "Deployment" and .metadata.name == "billing" and .metadata.namespace == "org-services")] | .[0].spec.template.spec'
f="${tmp}/on.yaml"

echo "[billing-tokenreview-rbac] BSS-124"
check "1 one ClusterRoleBinding org-services-billing-tokenreview" "$(q "${crb}"' | length' "${f}")" 1
check "1 it binds ClusterRole system:auth-delegator" \
  "$(q "${crb}"' | .[0].roleRef | .apiGroup + " " + .kind + " " + .name' "${f}")" \
  "rbac.authorization.k8s.io ClusterRole system:auth-delegator"
check "1 its one subject is ServiceAccount org-services/billing" \
  "$(q "${crb}"' | .[0].subjects | map(.kind + " " + .namespace + "/" + .name) | join(";")' "${f}")" \
  "ServiceAccount org-services/billing"

check "2 no other binding names ServiceAccount org-services/billing" \
  "$(q "${binds_sa}"' | map(.kind + " " + .metadata.name + " " + .roleRef.name) | join(";")' "${f}")" \
  "ClusterRoleBinding org-services-billing-tokenreview system:auth-delegator"

check "3 the billing Pod runs as billing with no automounted token" \
  "$(q "${pod}"' | .serviceAccountName + " " + (.automountServiceAccountToken | tostring)' "${f}")" "billing false"
check "3 volume kube-api-access: the pod token with the API server's audience, and the cluster CA" \
  "$(q "${pod}"' | .volumes[] | select(.name == "kube-api-access") | .projected.sources | map((.serviceAccountToken.path // "") + "|" + (.serviceAccountToken.audience // "") + "|" + (.configMap.name // "") + "|" + ((.configMap.items // []) | map(.key + ">" + .path) | join(","))) | join(";")' "${f}")" \
  "token|||;||kube-root-ca.crt|ca.crt>ca.crt"
mount="$(q "${pod}"' | .containers[] | select(.name == "billing") | .volumeMounts[] | select(.name == "kube-api-access") | .mountPath + " " + (.readOnly | tostring)' "${f}")"
check "3 the billing container mounts it read-only" "${mount#* }" "true"

dir="${mount% *}"
check "4 the token file is DefaultPodJWTFile of tokenreview.go" "${dir}/token" "$(go_const DefaultPodJWTFile)"
check "4 the CA file is DefaultClusterCAFile of tokenreview.go" "${dir}/ca.crt" "$(go_const DefaultClusterCAFile)"

check "5 marketplace off: the binding does not render" "$(q "${crb}"' | length' "${tmp}/off.yaml")" 0

if [ "${failures}" -ne 0 ]; then
  echo "[billing-tokenreview-rbac] ${failures} case(s) failed"
  exit 1
fi
echo "[billing-tokenreview-rbac] all cases passed"
