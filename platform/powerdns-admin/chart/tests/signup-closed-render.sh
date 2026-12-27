#!/usr/bin/env bash
# bp-powerdns-admin: nobody becomes the administrator by registering first.
#
# PowerDNS-Admin 0.4.2 opens /register unless SIGNUP_ENABLED says otherwise,
# and makes the first registered user its Administrator. Asserts that the
# rendered container always carries SIGNUP_ENABLED, as "False" unless a value
# of exactly true asks for self-registration.
#
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>` after `helm
# dependency build` (chart-tests-pr.yaml).
set -uo pipefail

chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "${tmp}"' EXIT
failures=0

check() {  # $1 = label, $2 = wanted value, the rest: helm flags
  local label="$1" want="$2" got; shift 2
  helm template powerdns-admin "${chart_dir}" -n powerdns-admin "$@" >"${tmp}/out.yaml" 2>"${tmp}/err" \
    || { echo "helm template failed:"; cat "${tmp}/err"; exit 1; }
  got="$(yq ea '[select(.kind == "Deployment") | .spec.template.spec.containers[] | select(.name == "powerdns-admin") | .env[] | select(.name == "SIGNUP_ENABLED") | .value] | join(",")' "${tmp}/out.yaml")"
  if [ "${got}" = "${want}" ]; then echo "  PASS  ${label}"; else echo "  FAIL  ${label}: got [${got}], want [${want}]"; failures=$((failures + 1)); fi
}

check "default values close self-registration" False
check "with sign-on configured it stays closed" False --set sso.enabled=true --set sso.sovereignFqdn=example.test
check "with sign-on off it stays closed" False --set sso.enabled=false
check "a removed value closes it" False --set config.signupEnabled=null
check "an empty value closes it" False --set config.signupEnabled=
check "true opens it" True --set config.signupEnabled=true

[ "${failures}" = 0 ] || { echo "FAIL: signup-closed-render (${failures})"; exit 1; }
echo "PASS: signup-closed-render"
