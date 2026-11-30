#!/usr/bin/env bash
# bp-powerdns-admin — SEC-345: the sign-on client secret reaches PowerDNS-Admin
# as a mounted file, never through a Secret object.
#
# Renders the chart as kit slot 11a renders it (release powerdns-admin,
# namespace powerdns-admin) and asserts the values each clause names:
#   1. No rendered document names the Secret pda-sso-oidc-credentials, the
#      chart renders no ExternalSecret, and its one Secret is the registered
#      stub pdns-api-credentials.
#   2. Container powerdns-admin reads the client secret from the file
#      /var/run/secrets/openova/client-secret (OIDC_OAUTH_SECRET_FILE) and
#      sets no OIDC_OAUTH_SECRET; it has no envFrom, the Pod has no init
#      container, and the Deployment carries no Reloader annotation.
#   3. SecretProviderClass powerdns-admin mounts the Flask key and the
#      client secret, key client_secret of
#      mounted/data/powerdns-admin/shared/sso-oidc/e1, and sets no
#      secretObjects.
#   4. With sso.sovereignFqdn the sign-on settings are exactly the client id,
#      the file and the realm's endpoints (the authorize URL with the
#      kc_idp_hint); with sso.idpHint empty the authorize URL has no hint.
#   5. Without sso.sovereignFqdn they are the client id and the file only.
#   6. sso.enabled=false mounts the Flask key only and sets no OIDC_OAUTH_
#      variable.
#   7. Kit slot 11a sets sso.mountedCopy and sso.skipExternalSecret, so
#      bp-sso-bridge writes the mounted copy and applies no ExternalSecret.
#   8. The register has no entry pda-sso-oidc and no class U entry for
#      namespace powerdns-admin; its class T entry pda-pdns-api-key stays.
# Case 0 asserts that each render holds the Deployment the cases read.
# On the chart before SEC-345 cases 1 to 5, 7 and the last two of 8 fail.
#
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>` after `helm
# dependency build` (chart-tests-pr.yaml), under the yq of the release
# (v4.44.3); only plain selections and index access are used.
set -uo pipefail

chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
repo="$(cd "${chart_dir}/../../.." && pwd)"
register="${repo}/scripts/secret-guard-baselines/secret-object-register.yaml"
slot="${repo}/clusters/_template/bootstrap-kit/11a-bp-powerdns-admin.yaml"
helm="${HELM_BIN:-helm}"
tmp="$(mktemp -d)"
trap 'rm -rf "${tmp}"' EXIT
failures=0
pass() { echo "  PASS  $1"; }
fail() { echo "  FAIL  $1"; failures=$((failures + 1)); }
check() { if [ "$2" = "$3" ]; then pass "$1"; else fail "$1: got [$2], want [$3]"; fi; }

render() {  # $1 = output file, the rest: helm flags
  local out="$1"; shift
  "${helm}" template powerdns-admin "${chart_dir}" -n powerdns-admin "$@" >"${out}" 2>"${tmp}/err" \
    || { echo "helm template failed:"; cat "${tmp}/err"; exit 1; }
}
render "${tmp}/fqdn.yaml" --set sso.sovereignFqdn=t01.omani.works --api-versions external-secrets.io/v1beta1
render "${tmp}/nohint.yaml" --set sso.sovereignFqdn=t01.omani.works --set sso.idpHint=
render "${tmp}/default.yaml"
render "${tmp}/off.yaml" --set sso.enabled=false

q() { yq ea "$1" "$2"; }   # one expression over every document of a render, collected
dep='[select(.kind == "Deployment" and .metadata.name == "powerdns-admin-bp-powerdns-admin")] | .[0]'
ctr="${dep}"' | .spec.template.spec.containers[] | select(.name == "powerdns-admin")'
oidc_env="${ctr}"' | [.env[] | select(.name | test("^OIDC_OAUTH_(KEY|SECRET|SECRET_FILE|METADATA_URL|AUTHORIZE_URL|TOKEN_URL|API_URL|LOGOUT_URL)$")) | .name + "=" + .value] | to_json(0)'
spc='[select(.kind == "SecretProviderClass" and .metadata.name == "powerdns-admin")] | .[0]'
flask='{"objectName":"flask-secret-key","secretPath":"mounted/data/powerdns-admin/sa/powerdns-admin/flask-secret-key/e1","secretKey":"password"}'
f="${tmp}/fqdn.yaml"

echo "[sso-mounted-render] SEC-345"
check "0 each render holds the one Deployment powerdns-admin-bp-powerdns-admin" \
  "$(for r in fqdn nohint default off; do q '[select(.kind == "Deployment" and .metadata.name == "powerdns-admin-bp-powerdns-admin")] | length' "${tmp}/${r}.yaml"; done | tr '\n' ' ')" "1 1 1 1 "
check "1 no document names pda-sso-oidc-credentials" "$(grep -c -F pda-sso-oidc-credentials "${f}")" 0
check "1 no ExternalSecret is rendered" "$(q '[select(.kind == "ExternalSecret")] | length' "${f}")" 0
check "1 the one Secret is the registered stub pdns-api-credentials" \
  "$(q '[select(.kind == "Secret") | .metadata.name] | to_json(0)' "${f}")" '["pdns-api-credentials"]'

check "2 container powerdns-admin reads the client secret from the mounted file" \
  "$(q "${ctr}"' | [.env[] | select(.name == "OIDC_OAUTH_SECRET" or .name == "OIDC_OAUTH_SECRET_FILE") | .name + "=" + .value] | to_json(0)' "${f}")" \
  '["OIDC_OAUTH_SECRET_FILE=/var/run/secrets/openova/client-secret"]'
check "2 the file's directory is the read-only mount of volume openova-secrets" \
  "$(q "${ctr}"' | .volumeMounts[] | select(.mountPath == "/var/run/secrets/openova") | .name + " " + (.readOnly | tostring)' "${f}")" \
  "openova-secrets true"
check "2 container powerdns-admin has no envFrom" "$(q "${ctr}"' | .envFrom | length' "${f}")" 0
check "2 the Pod has no init container" "$(q "${dep}"' | .spec.template.spec.initContainers | length' "${f}")" 0
check "2 the Deployment carries no annotation (the Reloader's is gone)" \
  "$(q "${dep}"' | .metadata.annotations | length' "${f}")" 0
check "2 no volume is a Secret volume" \
  "$(q "${dep}"' | [.spec.template.spec.volumes[] | select(.secret != null)] | length' "${f}")" 0

check "3 SecretProviderClass powerdns-admin mounts the Flask key and the client secret" \
  "$(q "${spc}"' | .spec.parameters.objects | from_yaml | to_json(0)' "${f}")" \
  "[${flask},{\"objectName\":\"client-secret\",\"secretPath\":\"mounted/data/powerdns-admin/shared/sso-oidc/e1\",\"secretKey\":\"client_secret\"}]"
check "3 its spec is provider and parameters only (no secretObjects)" \
  "$(q "${spc}"' | .spec | keys | sort | to_json(0)' "${f}")" '["parameters","provider"]'
check "3 its role and audience" \
  "$(q "${spc}"' | .spec.provider + " " + .spec.parameters.roleName + " " + .spec.parameters.audience' "${f}")" \
  "openbao workload openbao"

o="https://auth.t01.omani.works/realms/sovereign/protocol/openid-connect"
check "4 the sign-on settings with sso.sovereignFqdn" "$(q "${oidc_env}" "${f}")" \
  "[\"OIDC_OAUTH_KEY=powerdns-admin\",\"OIDC_OAUTH_SECRET_FILE=/var/run/secrets/openova/client-secret\",\"OIDC_OAUTH_METADATA_URL=https://auth.t01.omani.works/realms/sovereign/.well-known/openid-configuration\",\"OIDC_OAUTH_AUTHORIZE_URL=${o}/auth?kc_idp_hint=catalyst-pin\",\"OIDC_OAUTH_TOKEN_URL=${o}/token\",\"OIDC_OAUTH_API_URL=${o}/userinfo\",\"OIDC_OAUTH_LOGOUT_URL=${o}/logout\"]"
check "4 with sso.idpHint empty the authorize URL carries no hint" \
  "$(q "${ctr}"' | .env[] | select(.name == "OIDC_OAUTH_AUTHORIZE_URL") | .value' "${tmp}/nohint.yaml")" "${o}/auth"
check "5 without sso.sovereignFqdn the client id and the file only" "$(q "${oidc_env}" "${tmp}/default.yaml")" \
  '["OIDC_OAUTH_KEY=powerdns-admin","OIDC_OAUTH_SECRET_FILE=/var/run/secrets/openova/client-secret"]'

check "6 sso.enabled=false mounts the Flask key only" \
  "$(q "${spc}"' | .spec.parameters.objects | from_yaml | to_json(0)' "${tmp}/off.yaml")" "[${flask}]"
check "6 sso.enabled=false sets no OIDC_OAUTH_ variable" \
  "$(q "${ctr}"' | [.env[] | select(.name | test("^OIDC_OAUTH_"))] | length' "${tmp}/off.yaml")" 0

check "7 kit slot 11a: sso.mountedCopy and sso.skipExternalSecret" \
  "$(yq ea '[select(.kind == "HelmRelease")] | .[0].spec.values.sso | (.mountedCopy | tostring) + " " + (.skipExternalSecret | tostring)' "${slot}")" "true true"

check "8 the register is read: its entry pda-pdns-api-key stays, class T" \
  "$(yq e '.entries[] | select(.id == "pda-pdns-api-key") | .namespace + " " + .class' "${register}")" "powerdns-admin T"
check "8 the register has no entry pda-sso-oidc" \
  "$(yq e '[.entries[] | select(.id == "pda-sso-oidc")] | length' "${register}")" 0
check "8 the register has no class U entry for namespace powerdns-admin" \
  "$(yq e '[.entries[] | select(.namespace == "powerdns-admin" and .class == "U")] | length' "${register}")" 0

if [ "${failures}" -ne 0 ]; then echo "[sso-mounted-render] ${failures} case(s) FAILED"; exit 1; fi
echo "[sso-mounted-render] all cases PASS"
