#!/usr/bin/env bash
# bp-sso-bridge — the session, cookie and crypto secrets of an app-registration
# client's OpenBao bundle are drawn at random once per client and kept in
# Keycloak, never computed from the client secret (SEC-222; the keys came with
# #2807, #5416 and #5466).
#
# EXECUTION of the rendered reconcile.sh's upsert_per_org_client against a stub
# Keycloak (curl) that keeps one client in a file and stores what is PUT or
# POSTed, with openbao_put recording the bundle. Each part able to fail; on the
# chart before SEC-222 parts 1, 2, 4, 5, 6, 7 and 8 fail (the values were the
# SHA-256 of clientId|<tag>|realm|client secret, so two Sovereigns with the same
# inputs held the same values, Keycloak held none, and nothing read the client
# back); part 3 passes there too, because a derived value is stable as well:
#   (1) a new client: the bundle holds session (64 hex), cookie (32 hex) and
#       crypto (64 hex), three different values, none the client secret or
#       the old derivation, each the attribute Keycloak now holds;
#   (2) another Sovereign, the same clientId, realm and client secret: other
#       values (nothing computes them from those inputs);
#   (3) the next tick: the same three values, and no PUT of new ones;
#   (4) a client holding a malformed cookie secret: only that one is drawn
#       again, the other two are kept;
#   (5) the client's template PUT keeps the attributes it does not name;
#   (6) the read of the client fails: nothing is written to OpenBao;
#   (7) the PUT of the drawn values fails: nothing is written to OpenBao;
#   (8) Keycloak answers the PUT but does not keep the values: nothing is
#       written to OpenBao.
#
# Usage: bash tests/g117-5c-fu-session-secret-bundle.sh [CHART_DIR]
# shellcheck disable=SC2015,SC2016  # pass/fail chains; ${T_DIR} is expanded by the script under test
set -uo pipefail

CHART_DIR="${1:-$(cd "$(dirname "${BASH_SOURCE[0]:-$0}")/.." && pwd)}"
CHART_DIR="$(cd "${CHART_DIR}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "${TMP}"' EXIT
FAILURES=0
fail() { echo "  FAIL — $*"; FAILURES=$((FAILURES + 1)); }
pass() { echo "  ok   — $*"; }

helm template sso-bridge "${CHART_DIR}" --set enabled=true >"${TMP}/render.yaml" 2>"${TMP}/render.err" \
  || { echo "helm template failed:"; cat "${TMP}/render.err"; exit 1; }
# reconcile.sh: the block of the reconciler ConfigMap, its 4 spaces of indent off.
awk '
  /^---/ { doc = 0; blk = 0 }
  /^kind: ConfigMap$/ { doc = 1 }
  blk && /^    / { print substr($0, 5); next }
  blk && /^ *$/ { print ""; next }
  blk { blk = 0 }
  doc && /^  reconcile.sh: \|$/ { blk = 1 }
' "${TMP}/render.yaml" | sed -e 's#/tmp/#${T_DIR}/#g' \
  -e 's#^SA_DIR=/var/run/secrets/kubernetes.io/serviceaccount$#SA_DIR="${T_DIR}/sa"#' >"${TMP}/reconcile.sh"
[ "$(grep -c '^# ─── main loop' "${TMP}/reconcile.sh")" = 1 ] && grep -q '^SA_DIR="${T_DIR}/sa"$' "${TMP}/reconcile.sh" \
  || { echo "FAIL: the render has no reconcile.sh with one main-loop marker and the SA_DIR line this test moves"; exit 1; }
sed -n '1,/^# ─── main loop/p' "${TMP}/reconcile.sh" >"${TMP}/funcs.sh"
for f in upsert_per_org_client openbao_put sovereign_fqdn; do
  grep -q "^${f}() {" "${TMP}/funcs.sh" || { echo "FAIL: reconcile.sh no longer defines ${f}, which this test replaces or calls"; exit 1; }
done
cat >"${TMP}/overrides.sh" <<'EOF'
sovereign_fqdn() { echo sov.example.test; }
openbao_put() { printf '%s %s\n' "$1" "$2" >>"${T_DIR}/openbao"; }
EOF
# One upsert of the app-registration ConfigMap in ${T_DIR}/cm.json; exit 3 when it fails.
cat "${TMP}/funcs.sh" "${TMP}/overrides.sh" >"${TMP}/upsert.sh"
printf 'upsert_per_org_client "$(cat "${T_DIR}/cm.json")" || exit 3\n' >>"${TMP}/upsert.sh"

mkdir -p "${TMP}/bin"
cat >"${TMP}/bin/kubectl" <<'EOF'
#!/bin/sh
# The namespace acme belongs to the Organization acme.
case "$*" in
  *"get namespace acme "*) printf '%s' '{"metadata":{"name":"acme","labels":{"openova.io/organization":"acme"}}}' ;;
esac
exit 0
EOF
cat >"${TMP}/bin/curl" <<'EOF'
#!/bin/sh
# Keycloak with one client, kept in ${T_DIR}/client.json (id k1). Each PUT and
# POST stores its body; ${T_DIR}/puts gets one line per PUT, its body source.
# KC_GET=fail fails the read of the client by id; KC_PUT=fail fails every PUT;
# KC_PUT=drop answers a PUT and keeps nothing. OpenBao holds the registrar client
# of the realm acme, and Keycloak gives that client a token (ADR-0050).
method=GET; data=""; wfmt=""; u=""
while [ $# -gt 0 ]; do
  case "$1" in
    -X) method="$2"; shift 2 ;;
    --data-binary) data="$2"; shift 2 ;;
    -w) wfmt="$2"; shift 2 ;;
    -o|-H|-K|-d|--cacert|--max-time|--connect-timeout) shift 2 ;;
    -*) shift ;;
    *) u="$1"; shift ;;
  esac
done
body() { case "${data}" in @-) cat ;; @*) cat "${data#@}" ;; *) printf '%s' "${data}" ;; esac; }
st="${T_DIR}/client.json"; code=200; resp=""
case "${method} ${u}" in
  "GET "*"/clients?clientId="*) if [ -s "${st}" ]; then resp="[$(cat "${st}")]"; else resp="[]"; fi ;;
  "GET "*"/clients/k1/client-secret") resp='{"value":"s3cret"}' ;;
  "GET "*"/clients/k1") [ "${KC_GET:-}" = fail ] && exit 22; resp="$(cat "${st}")" ;;
  "PUT "*"/clients/k1")
    echo "${data}" >>"${T_DIR}/puts"
    [ "${KC_PUT:-}" = fail ] && exit 22
    if [ "${KC_PUT:-}" = drop ]; then body >/dev/null; else body >"${st}.new" && mv "${st}.new" "${st}"; fi ;;
  "POST "*"/clients") body | jq -c '. + {id: "k1"}' >"${st}"; code=201 ;;
  "GET "*"/admin/realms/"*) : ;;
  "POST http://openbao.test/v1/auth/kubernetes/login") resp='{"auth":{"client_token":"t"}}' ;;
  "GET http://openbao.test/v1/mounted/data/sso-bridge/sa/sso-bridge-reconciler/realm-registrar-acme/e1")
    resp='{"data":{"data":{"client_id":"application-registrar","client_secret":"s","realm":"acme"}}}' ;;
  "POST http://keycloak.test/realms/acme/protocol/openid-connect/token") resp='{"access_token":"tok-acme"}' ;;
  *) echo "stub curl: unexpected ${method} ${u}" >&2; exit 7 ;;
esac
printf '%s' "${resp}"
case "${wfmt}" in '') ;; '\n'*) printf '\n%s' "${code}" ;; *) printf '%s' "${code}" ;; esac
exit 0
EOF
chmod +x "${TMP}/bin/kubectl" "${TMP}/bin/curl"
TEMPLATE='{"clientId":"librechat","protocol":"openid-connect","attributes":{"post.logout.redirect.uris":"https://chat.acme.test/*"}}'
jq -nc --arg c "${TEMPLATE}" '{metadata:{name:"librechat-sso",namespace:"acme",labels:{"sso.openova.io/app-registration":"librechat"}},data:{realm:"acme","client.json":$c}}' >"${TMP}/cm.json" \
  && jq -e . "${TMP}/cm.json" >/dev/null || { echo "FAIL: the test's own ConfigMap is not JSON"; exit 1; }

run_upsert() {  # $1 = run name, $2 = run whose client.json it starts from ("" = no client); the rest: VAR=value
  local d="${TMP}/$1" from="$2"; shift 2
  mkdir -p "${d}/sa" && echo token >"${d}/sa/token" && : >"${d}/openbao" && : >"${d}/puts" && cp "${TMP}/cm.json" "${d}/cm.json"
  if [ -n "${from}" ]; then cp "${TMP}/${from}/client.json" "${d}/client.json"; else : >"${d}/client.json"; fi
  env T_DIR="${d}" PATH="${TMP}/bin:${PATH}" KC_REALM=sovereign KC_ADDR=http://keycloak.test KC_ADMIN_TOKEN=test \
    OPENBAO_ADDR=http://openbao.test OPENBAO_KV_MOUNT=secret OPENBAO_K8S_AUTH_PATH=kubernetes OPENBAO_K8S_AUTH_ROLE=sso-bridge \
    OPENBAO_WORKLOAD_ROLE=workload OPENBAO_PRODUCER_JWT_FILE="${d}/sa/token" \
    INTERVAL_SECONDS=77 TIMEOUT_SECONDS=600 SOVEREIGN_FQDN_CM_NS=catalyst SOVEREIGN_FQDN_CM_NAME=sovereign-fqdn \
    SOVEREIGN_FQDN_ORG_EMAIL_KEY=orgEmail SOVEREIGN_FQDN_SOVEREIGN_FQDN_KEY=sovereignFQDN RECONCILER_NAMESPACE=sso-bridge \
    "$@" timeout 60 bash "${TMP}/upsert.sh" >"${d}/log" 2>&1
}
# The three values of the bundle written in run $1, as "session cookie crypto" ("" when none was written).
# The bundle is written twice: at its path and, the same values, under the namespace's own prefix.
bundle_vals() {
  [ "$(sed 's/ .*//' "${TMP}/$1/openbao" | tr '\n' ' ')" = 'sso/acme/librechat openova/apps/acme/sso/acme/librechat ' ] \
    && [ "$(sed 's/^[^ ]* //' "${TMP}/$1/openbao" | sort -u | wc -l)" = 1 ] || return 0
  sed -n '1s/^[^ ]* //p' "${TMP}/$1/openbao" | jq -r '[.session_secret, .cookie_secret, .crypto_secret] | map(. // "") | join(" ")'
}
# The three attributes Keycloak holds for the client after run $1.
kc_vals() {
  jq -r '.attributes // {} | [.["bp-sso-bridge.session-secret"], .["bp-sso-bridge.cookie-secret"], .["bp-sso-bridge.crypto-secret"]] | map(. // "") | join(" ")' \
    "${TMP}/$1/client.json" 2>/dev/null
}
drawn_puts() { grep -c '^@-$' "${TMP}/$1/puts"; }
HEX64='^[0-9a-f]{64}$'; HEX32='^[0-9a-f]{32}$'

echo "[sso-secrets] (1) a new client gets three drawn values"
run_upsert new "" || fail "new: the upsert failed: $(tail -n 3 "${TMP}/new/log" | tr '\n' ' ')"
read -r s1 c1 x1 <<<"$(bundle_vals new)"
[[ "${s1:-}" =~ ${HEX64} ]] && [[ "${c1:-}" =~ ${HEX32} ]] && [[ "${x1:-}" =~ ${HEX64} ]] \
  && pass "sso/acme/librechat holds session (64 hex), cookie (32 hex), crypto (64 hex)" \
  || fail "the bundle's values are '$(bundle_vals new)': $(head -c 400 "${TMP}/new/openbao")"
[ -n "${s1:-}" ] && [ "${s1}" != "${x1}" ] && [ "${s1:0:32}" != "${c1}" ] && [ "${x1:0:32}" != "${c1}" ] \
  && pass "the three values differ" || fail "two of the values are the same: '${s1:-}' '${c1:-}' '${x1:-}'"
d_s="$(printf '%s|session|%s|%s' librechat acme s3cret | sha256sum | cut -c1-64)"
d_c="$(printf '%s|cookie|%s|%s' librechat acme s3cret | sha256sum | cut -c1-32)"
d_x="$(printf '%s|crypto|%s|%s' librechat acme s3cret | sha256sum | cut -c1-64)"
[ -n "${s1:-}" ] && [ "${s1}" != "${d_s}" ] && [ "${c1}" != "${d_c}" ] && [ "${x1}" != "${d_x}" ] \
  && [ "${s1}" != s3cret ] && [ "${c1}" != s3cret ] && [ "${x1}" != s3cret ] \
  && pass "none is the client secret or its SHA-256 derivation" || fail "a value is the client secret or derived from it"
[ "$(kc_vals new)" = "${s1:-} ${c1:-} ${x1:-}" ] && [ -n "${s1:-}" ] \
  && pass "Keycloak holds the same three values as client attributes" \
  || fail "Keycloak holds '$(kc_vals new)', the bundle '${s1:-} ${c1:-} ${x1:-}'"

echo "[sso-secrets] (2) another Sovereign, the same clientId, realm and client secret"
run_upsert other "" || fail "other: the upsert failed: $(tail -n 3 "${TMP}/other/log" | tr '\n' ' ')"
read -r s2 c2 x2 <<<"$(bundle_vals other)"
[[ "${s2:-}" =~ ${HEX64} ]] && [ "${s2}" != "${s1:-}" ] && [ "${c2:-}" != "${c1:-}" ] && [ "${x2:-}" != "${x1:-}" ] \
  && pass "other values: no input computes them" || fail "the second Sovereign got '${s2:-} ${c2:-} ${x2:-}', the first '${s1:-} ${c1:-} ${x1:-}'"

echo "[sso-secrets] (3) the next tick keeps the values"
run_upsert next new || fail "next: the upsert failed: $(tail -n 3 "${TMP}/next/log" | tr '\n' ' ')"
[ -n "${s1:-}" ] && [ "$(bundle_vals next)" = "${s1} ${c1} ${x1}" ] && pass "the bundle holds the same three values" \
  || fail "the next tick wrote '$(bundle_vals next)', the first '${s1:-} ${c1:-} ${x1:-}'"
[ "$(drawn_puts next)" = 0 ] && [ "$(grep -c . "${TMP}/next/puts")" = 1 ] \
  && pass "one PUT, the client template; no drawn values PUT" || fail "the next tick PUT: $(tr '\n' ' ' <"${TMP}/next/puts")"

echo "[sso-secrets] (4) a malformed cookie secret is drawn again, the others kept"
mkdir -p "${TMP}/bad" && jq -c '.attributes["bp-sso-bridge.cookie-secret"] = "not-a-hex-value"' "${TMP}/new/client.json" >"${TMP}/bad/client.json"
run_upsert fix bad || fail "fix: the upsert failed: $(tail -n 3 "${TMP}/fix/log" | tr '\n' ' ')"
read -r s4 c4 x4 <<<"$(bundle_vals fix)"
[ -n "${s1:-}" ] && [ "${s4:-}" = "${s1}" ] && [ "${x4:-}" = "${x1}" ] && [[ "${c4:-}" =~ ${HEX32} ]] && [ "${c4}" != "${c1}" ] \
  && [ "$(drawn_puts fix)" = 1 ] && pass "session and crypto kept, a new cookie secret drawn and PUT once" \
  || fail "the bundle after the repair is '${s4:-} ${c4:-} ${x4:-}', drawn PUTs $(drawn_puts fix)"

echo "[sso-secrets] (5) the template PUT keeps the attributes it does not name"
[ "$(jq -r '.attributes["post.logout.redirect.uris"]' "${TMP}/next/client.json")" = 'https://chat.acme.test/*' ] \
  && [ "$(kc_vals next)" = "${s1:-} ${c1:-} ${x1:-}" ] && [ -n "${s1:-}" ] \
  && pass "after the template PUT Keycloak holds the template's attribute and the three values" \
  || fail "after the template PUT Keycloak holds '$(jq -c '.attributes' "${TMP}/next/client.json" 2>&1)'"

echo "[sso-secrets] (6) the read of the client fails"
run_upsert get-fail new KC_GET=fail; rc=$?
[ "${rc}" = 3 ] && [ ! -s "${TMP}/get-fail/openbao" ] && grep -q 'read of client k1 in realm acme failed' "${TMP}/get-fail/log" \
  && pass "nothing written to OpenBao; the upsert failed and said why" \
  || fail "exit ${rc}, OpenBao got '$(head -c 300 "${TMP}/get-fail/openbao")', log: $(tail -n 2 "${TMP}/get-fail/log" | tr '\n' ' ')"

echo "[sso-secrets] (7) the PUT of the drawn values fails"
run_upsert put-fail "" KC_PUT=fail; rc=$?
[ "${rc}" = 3 ] && [ ! -s "${TMP}/put-fail/openbao" ] && [ "$(drawn_puts put-fail)" = 1 ] \
  && pass "the PUT was tried; nothing written to OpenBao" \
  || fail "exit ${rc}, drawn PUTs $(drawn_puts put-fail), OpenBao got '$(head -c 300 "${TMP}/put-fail/openbao")'"

echo "[sso-secrets] (8) Keycloak answers the PUT and keeps nothing"
run_upsert put-drop "" KC_PUT=drop; rc=$?
[ "${rc}" = 3 ] && [ ! -s "${TMP}/put-drop/openbao" ] && grep -q 'holds no secrets after the PUT' "${TMP}/put-drop/log" \
  && pass "nothing written to OpenBao; the values drawn but not kept are never published" \
  || fail "exit ${rc}, OpenBao got '$(head -c 300 "${TMP}/put-drop/openbao")'"

if [ "${FAILURES}" -gt 0 ]; then echo "g117-5c-fu-session-secret-bundle: ${FAILURES} failure(s)"; exit 1; fi
echo "g117-5c-fu-session-secret-bundle: all checks passed"
