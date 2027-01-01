#!/usr/bin/env bash
# bp-sso-bridge — a registration ConfigMap reaches only the realm that its
# namespace may register in, and only a client that this namespace owns.
#
# EXECUTION of the rendered reconcile.sh against a stub Keycloak and OpenBao
# (curl; one file of clients per realm) and a stub cluster (kubectl). "Refused"
# means: no write to Keycloak, no write to OpenBao, no ExternalSecret, no file,
# a line REFUSED and one Warning Event on the ConfigMap or HelmRelease.
#   (1) every registration that the platform's own charts make is served, and
#       the client carries its owner;
#   (2) a realm that is not the namespace's is refused, the administration
#       realm always;
#   (3) names that are not a DNS label are refused before any request;
#   (4) a client is changed by its owner only; an unmarked one is adopted by
#       the allowed namespace, and in the platform's realm an Organization gets
#       it without the powers that it may not ask for;
#   (5) what an Organization may ask for in the platform's realm is bounded, and
#  (5b) in its own realm: the listed fields and attributes, the audience mapper
#       alone, the scopes that every realm has, exact redirect addresses;
#   (6) a failed read (namespace, Organization, client list, OpenBao) and a
#       409 write nothing and are no refusal;
#   (7) externalSecret.json stays in the ConfigMap's namespace;
#   (8) the platform's registrations go first and their ids are reserved;
#   (9) the lists of platform namespaces are closed by the schema;
#  (10) a HelmRelease gets a client only from a namespace of the platform's
#       releases, and the ids of these releases are reserved;
#  (11) a registration in an Organization's realm uses that realm's own token
#       (ADR-0069), never the sovereign realm's, and waits without a write
#       while the realm's client or its token is not to be had;
#  (12) every client of a registration is sent with fullScopeAllowed false: new,
#       adopted, and an owned one on the next tick; a registration may state
#       the field only as false;
#  (13) a client without a secret states the code flow alone, PKCE with S256,
#       exact redirect addresses and exact https origins (a browser extension's
#       origin is refused for every client); its path in OpenBao holds no secret
#       and no tick warns; a change of publicClient updates the client in place.
#
# Usage: bash tests/app-registration-owner-guard.sh [CHART_DIR]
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
awk '
  /^---/ { doc = 0; blk = 0 }
  /^kind: ConfigMap$/ { doc = 1 }
  blk && /^    / { print substr($0, 5); next }
  blk && /^ *$/ { print ""; next }
  blk { blk = 0 }
  doc && /^  reconcile.sh: \|$/ { blk = 1 }
' "${TMP}/render.yaml" | sed -e 's#/tmp/#${T_DIR}/tmp/#g' \
  -e 's#^SA_DIR=/var/run/secrets/kubernetes.io/serviceaccount$#SA_DIR="${T_DIR}/sa"#' >"${TMP}/reconcile.sh"
[ "$(grep -c '^# ─── main loop' "${TMP}/reconcile.sh")" = 1 ] \
  || { echo "FAIL: the render has no reconcile.sh with one main-loop marker"; exit 1; }
sed -n '1,/^# ─── main loop/p' "${TMP}/reconcile.sh" >"${TMP}/funcs.sh"
for f in upsert_per_org_client reconcile_app_registrations openbao_put sovereign_fqdn; do
  grep -q "^${f}() {" "${TMP}/funcs.sh" || { echo "FAIL: reconcile.sh no longer defines ${f}, which this test replaces or calls"; exit 1; }
done
# The lists the Pod gets, as rendered (empty on a chart without them).
rendered() { grep -A1 "name: $1\$" "${TMP}/render.yaml" | sed -n 's/^ *value: "\(.*\)"$/\1/p'; }
PLATFORM_NS="$(rendered APP_REG_PLATFORM_NAMESPACES)"
RELEASE_NS="$(rendered APP_REG_RELEASE_NAMESPACES)"

cat >"${TMP}/overrides.sh" <<'EOF'
sovereign_fqdn() { echo sov.example.test; }
openbao_put() {
  printf '%s' "$2" | jq -c --arg p "$1" '{path: $p, bundle: .}' >>"${T_DIR}/bundles"
  printf '%s\n' "$1" >>"${T_DIR}/openbao"
}
EOF
cat "${TMP}/funcs.sh" "${TMP}/overrides.sh" >"${TMP}/tick.sh"
printf 'reconcile_app_registrations\n' >>"${TMP}/tick.sh"
# The whole main loop, once: the sleep between two ticks ends it.
cat "${TMP}/funcs.sh" "${TMP}/overrides.sh" - >"${TMP}/loop.sh" <<'EOF'
mint_kc_token() { :; }
openbao_login() { :; }
refresh_kc_credentials() { :; }
operator_email() { :; }
sleep() { [ "$1" != "${INTERVAL_SECONDS}" ] || exit 0; }
EOF
sed -n '/^# ─── main loop/,$p' "${TMP}/reconcile.sh" >>"${TMP}/loop.sh"

mkdir -p "${TMP}/bin"
cat >"${TMP}/bin/kubectl" <<'EOF'
#!/bin/sh
# A cluster in files: ${T_DIR}/cluster/ns-<name>.json, org-<name>.json, cms.json,
# hrs.json (HelmReleases).
case "$*" in
  *"get namespace "*|*"get organizations.orgs.openova.io "*)
    kind=ns; prev=""
    for a in "$@"; do
      case "${prev}" in
        namespace) name="$a" ;;
        organizations.orgs.openova.io) name="$a"; kind=org ;;
      esac
      prev="$a"
    done
    cat "${T_DIR}/cluster/${kind}-${name}.json" 2>/dev/null || exit 1 ;;
  *"get --raw /apis") cat "${T_DIR}/cluster/apis.json" 2>/dev/null || exit 1 ;;
  *"get hr -A"*) cat "${T_DIR}/cluster/hrs.json" 2>/dev/null || exit 1 ;;
  *"get externalsecrets"*) echo '{"items":[]}' ;;
  *"get configmaps -A"*) cat "${T_DIR}/cluster/cms.json" ;;
  *"create -f -"*)
    cat >"${T_DIR}/event.new"
    id="$(jq -r .metadata.name "${T_DIR}/event.new")"
    if [ -f "${T_DIR}/events/${id}" ]; then echo 'Error (AlreadyExists): events already exists' >&2; exit 1; fi
    cp "${T_DIR}/event.new" "${T_DIR}/events/${id}" ;;
  *"apply -f -"*) cat >>"${T_DIR}/applied" ;;
esac
exit 0
EOF
cat >"${TMP}/bin/curl" <<'EOF'
#!/bin/sh
# Keycloak and OpenBao in files: ${T_DIR}/kc/<realm>.json is the realm's client
# list. Every write to Keycloak is a line "<method> <url>" in ${T_DIR}/writes, and
# every client body it receives a line {method, client} in ${T_DIR}/bodies.
# KC_LIST=fail fails the lookup by clientId; KC_POST=409 answers a POST so;
# KC_DELETE=fail fails a DELETE, KC_PUT=fail a PUT. As Keycloak, a PUT removes the
# secret of a public client and mints one for a confidential client without one.
# As Keycloak, a realm answers only its own token: t in the sovereign realm,
# tok-<realm> elsewhere; each token used is a line "<realm> <token>" in
# ${T_DIR}/tokens. OpenBao holds the registrar client of each realm named in
# ${T_DIR}/registrars; REGISTRAR=fail fails that read, REGISTRAR=other answers with
# the client of another realm, KC_TOKEN=none gives the client no token.
method=GET; data=""; wfmt=""; u=""; bearer=""
while [ $# -gt 0 ]; do
  case "$1" in
    -X) method="$2"; shift 2 ;;
    -w) wfmt="$2"; shift 2 ;;
    --data-binary) data="$2"; shift 2 ;;
    -K) bearer="${bearer}$(sed -n 's/.*Authorization: Bearer \([^"]*\).*/\1/p' "$2")"; shift 2 ;;
    -H) case "$2" in "Authorization: Bearer "*) bearer="${2#Authorization: Bearer }" ;; esac; shift 2 ;;
    --max-time|--connect-timeout|-o|--cacert|-d) shift 2 ;;
    -*) shift ;;
    *) u="$1"; shift ;;
  esac
done
printf '%s %s\n' "${method}" "${u}" >>"${T_DIR}/requests"
body="${T_DIR}/body.$$"
case "${data}" in
  @-) cat >"${body}" ;;
  @*) cat "${data#@}" >"${body}" ;;
esac
case "${u}" in
  */v1/auth/*/login) echo '{"auth":{"client_token":"bao"}}'; exit 0 ;;
  */v1/mounted/data/sso-bridge/sa/sso-bridge-reconciler/realm-registrar-*/e1)
    r="${u##*/realm-registrar-}"; r="${r%/e1}"
    if [ "${REGISTRAR:-}" = fail ]; then printf '{}\n503'; exit 0; fi
    if ! grep -x "${r}" "${T_DIR}/registrars" >/dev/null; then printf '{}\n404'; exit 0; fi
    [ "${REGISTRAR:-}" = other ] && r=globex
    printf '{"data":{"data":{"client_id":"application-registrar","client_secret":"s","realm":"%s"}}}\n200' "${r}"; exit 0 ;;
  */realms/*/protocol/openid-connect/token)
    [ "${KC_TOKEN:-}" = none ] && exit 22
    r="${u#*/realms/}"; printf '{"access_token":"tok-%s"}' "${r%%/*}"; exit 0 ;;
  */v1/*/data/*)
    code=404; grep -qx "${u##*/data/}" "${T_DIR}/bao" 2>/dev/null && code=200
    [ "${BAO:-}" = fail ] && code=503
    printf '%s' "${code}"; exit 0 ;;
esac
rest="${u#*/admin/realms/}"
realm="${rest%%/*}"
db="${T_DIR}/kc/${realm}.json"
printf '%s %s\n' "${realm}" "${bearer}" >>"${T_DIR}/tokens"
want="tok-${realm}"; [ "${realm}" = sovereign ] && want=t
if [ "${bearer}" != "${want}" ]; then [ -z "${wfmt}" ] || printf 403; exit 22; fi
[ "${method}" = GET ] || printf '%s %s\n' "${method}" "${u}" >>"${T_DIR}/writes"
case "${method}" in
  POST|PUT) jq -c --arg m "${method}" '{method: $m, client: .}' "${body}" >>"${T_DIR}/bodies" ;;
esac
case "${rest}" in
  "${realm}") code=404; [ -f "${db}" ] && code=200; printf '%s' "${code}" ;;
  */clients\?clientId=*)
    [ "${KC_LIST:-}" = fail ] && exit 22
    jq -c --arg c "${u##*clientId=}" '[.[] | select(.clientId == $c)]' "${db}" ;;
  */clients)
    if [ "${KC_POST:-}" = 409 ]; then printf 409; exit 0; fi
    jq -c --slurpfile n "${body}" '. + [$n[0] + {id: ("id-" + $n[0].clientId)}]' "${db}" >"${db}.new" \
      && mv "${db}.new" "${db}" && printf 201 ;;
  */client-secret)
    # As Keycloak: a public client has no secret.
    id="${u%/client-secret}"
    jq -c --arg i "${id##*/}" '[.[] | select(.id == $i)][0] | if .publicClient == true then {type: "secret"} else {type: "secret", value: (.secret // "kc-secret")} end' "${db}" ;;
  */clients/*/default-client-scopes/*|*/clients/*/optional-client-scopes/*)
    # As Keycloak: a scope that is optional does not become a default by a PUT.
    id="${u#*/clients/}"; id="${id%%/*}"; kind=defaultClientScopes
    case "${u}" in */optional-client-scopes/*) kind=optionalClientScopes ;; esac
    [ "${KC_SCOPE:-}" = fail ] && exit 22
    jq -c --arg i "${id}" --arg s "${u##*/s-}" --arg k "${kind}" --arg m "${method}" 'map(if .id != $i then .
      elif $m == "DELETE" then .[$k] = ((.[$k] // []) - [$s])
      elif ((.defaultClientScopes // []) + (.optionalClientScopes // []) | index([$s])) then .
      else .[$k] += [$s] end)' "${db}" >"${db}.new" && mv "${db}.new" "${db}" ;;
  */clients/*)
    id="${u##*/}"
    if [ "${method}" = DELETE ]; then
      [ "${KC_DELETE:-}" = fail ] && exit 22
      jq -c --arg i "${id}" 'map(select(.id != $i))' "${db}" >"${db}.new" && mv "${db}.new" "${db}"
    elif [ "${method}" = PUT ]; then
      [ "${KC_PUT:-}" = fail ] && exit 22
      # As Keycloak: the scopes stay, an empty attribute goes.
      jq -c --arg i "${id}" --slurpfile n "${body}" 'map(if .id == $i then . * ($n[0] | del(.defaultClientScopes, .optionalClientScopes))
        | (if .attributes then .attributes |= with_entries(select(.value != "")) else . end)
        | if .publicClient == true then del(.secret) else .secret //= "kc-secret" end else . end)' "${db}" >"${db}.new" && mv "${db}.new" "${db}"
    else
      jq -ce --arg i "${id}" '.[] | select(.id == $i)' "${db}"
    fi ;;
  */identity-provider/instances/sovereign-broker)
    [ "${method}" = PUT ] || echo '{"alias":"sovereign-broker","config":{}}' ;;
  */client-scopes) echo '[{"id":"s-web-origins","name":"web-origins"},{"id":"s-acr","name":"acr"},{"id":"s-basic","name":"basic"},{"id":"s-profile","name":"profile"},{"id":"s-roles","name":"roles"},{"id":"s-email","name":"email"},{"id":"s-groups","name":"groups"},{"id":"s-phone","name":"phone"}]' ;;
  *) echo "stub curl: ${method} ${u}" >&2; exit 22 ;;
esac
EOF
chmod +x "${TMP}/bin/kubectl" "${TMP}/bin/curl"

N=0
new_case() {
  # An empty installation: staff realm "sovereign", administration realm
  # "master", customers acme and globex, the internal Organization hq.
  N=$((N + 1))
  T_DIR="${TMP}/case-${N}"
  mkdir -p "${T_DIR}/tmp" "${T_DIR}/kc" "${T_DIR}/cluster" "${T_DIR}/events" "${T_DIR}/sa"
  : >"${T_DIR}/requests"; : >"${T_DIR}/writes"; : >"${T_DIR}/openbao"; : >"${T_DIR}/applied"; : >"${T_DIR}/bao"; : >"${T_DIR}/bodies"; : >"${T_DIR}/bundles"; : >"${T_DIR}/tokens"
  printf '%s\n' acme globex >"${T_DIR}/registrars"
  local r o n
  for r in sovereign master acme globex; do echo '[]' >"${T_DIR}/kc/${r}.json"; done
  for o in acme globex hq; do
    jq -nc --arg o "${o}" '{metadata: {name: $o, labels: {"openova.io/organization": $o}}}' >"${T_DIR}/cluster/ns-${o}.json"
    jq -nc --arg o "${o}" '{metadata: {name: $o}, spec: {kind: (if $o == "hq" then "internal" else "customer" end)}}' >"${T_DIR}/cluster/org-${o}.json"
  done
  for n in kube-system oidc-gate stray flux-system keycloak; do
    jq -nc --arg n "${n}" '{metadata: {name: $n, labels: {}}}' >"${T_DIR}/cluster/ns-${n}.json"
  done
  for n in cms hrs; do echo '{"items":[]}' >"${T_DIR}/cluster/${n}.json"; done
  echo t >"${T_DIR}/sa/token"
}
add() {
  # $1 = namespace, $2 = clientId, $3 = realm, $4 = jq over client.json, $5 = externalSecret.json
  local client
  client="$(jq -nc --arg c "$2" '{clientId: $c, name: $c, enabled: true, publicClient: false,
    standardFlowEnabled: true, directAccessGrantsEnabled: false,
    redirectUris: [("https://" + $c + ".example.test/oauth2/callback")],
    webOrigins: [("https://" + $c + ".example.test")],
    defaultClientScopes: ["web-origins", "acr", "profile", "roles", "email", "groups"],
    protocolMappers: [{name: "aud", protocol: "openid-connect", protocolMapper: "oidc-audience-mapper",
      config: {"included.client.audience": $c, "id.token.claim": "false", "access.token.claim": "true"}}],
    attributes: {"access.token.lifespan": "28800"}}' | jq -c "${4:-.}")"
  jq -c --arg ns "$1" --arg c "$2" --arg r "$3" --arg j "${client}" --arg es "${5:-}" \
    '.items += [{metadata: {name: ($ns + "-sso"), namespace: $ns, labels: {"sso.openova.io/app-registration": $c}},
      data: ({realm: $r, "client.json": $j} + (if $es == "" then {} else {"externalSecret.json": $es} end))}]' \
    "${T_DIR}/cluster/cms.json" >"${T_DIR}/cms.new" && mv "${T_DIR}/cms.new" "${T_DIR}/cluster/cms.json"
}
release() {
  # $1 = namespace, $2 = name, $3 = targetNamespace or "", $4 = values.sso
  jq -c --arg ns "$1" --arg n "$2" --arg t "${3:-}" --argjson sso "${4:-{\"enabled\":true\}}" \
    '.items += [{metadata: {name: $n, namespace: $ns},
      spec: ({values: {sso: $sso}} + (if $t == "" then {} else {targetNamespace: $t} end))}]' \
    "${T_DIR}/cluster/hrs.json" >"${T_DIR}/hrs.new" && mv "${T_DIR}/hrs.new" "${T_DIR}/cluster/hrs.json"
}
have() {
  # $1 = realm, $2 = clientId, $3 = owner or "" — a client that is there already
  jq -c --arg c "$2" --arg o "${3:-}" '. + [{id: ("id-" + $c), clientId: $c, redirectUris: ["https://first.example.test/cb"],
    attributes: (if $o == "" then {} else {"bp-sso-bridge.owner-namespace": $o} end)}]' \
    "${T_DIR}/kc/$1.json" >"${T_DIR}/kc.new" && mv "${T_DIR}/kc.new" "${T_DIR}/kc/$1.json"
}
seed() {
  # $1 = realm, $2 = client JSON — a client that is there already, as given
  jq -c --argjson n "$2" '. + [$n]' "${T_DIR}/kc/$1.json" >"${T_DIR}/kc.new" && mv "${T_DIR}/kc.new" "${T_DIR}/kc/$1.json"
}
kc_id() { jq -r --arg c "$2" '.[] | select(.clientId == $c) | .id' "${T_DIR}/kc/$1.json"; }
bridge() {
  # $1 = tick.sh or loop.sh; the rest: VAR=value
  local script="$1"; shift
  env -u APP_REG_RELEASE_CIDS PATH="${TMP}/bin:${PATH}" T_DIR="${T_DIR}" \
    KC_REALM=sovereign KC_ADDR=http://kc.test KC_ADMIN_TOKEN=t \
    APP_REG_PLATFORM_NAMESPACES="${PLATFORM_NS}" APP_REG_RELEASE_NAMESPACES="${RELEASE_NS}" \
    OPENBAO_ADDR=https://bao.test OPENBAO_KV_MOUNT=openova OPENBAO_K8S_AUTH_PATH=k OPENBAO_K8S_AUTH_ROLE=r OPENBAO_TOKEN=t \
    OPENBAO_WORKLOAD_ROLE=workload OPENBAO_PRODUCER_JWT_FILE="${T_DIR}/sa/token" \
    INTERVAL_SECONDS=77 TIMEOUT_SECONDS=600 SOVEREIGN_FQDN_CM_NS=n SOVEREIGN_FQDN_CM_NAME=n \
    SOVEREIGN_FQDN_ORG_EMAIL_KEY=k SOVEREIGN_FQDN_SOVEREIGN_FQDN_KEY=k \
    KUBERNETES_SERVICE_HOST=127.0.0.1 KUBERNETES_SERVICE_PORT=1 \
    "$@" bash "${TMP}/${script}" >"${T_DIR}/log" 2>&1
}
# The registration ConfigMaps alone, with the releases listed and none found.
tick() { bridge tick.sh APP_REG_RELEASE_CIDS= "$@"; }
# One pass of the main loop: releases, registrations.
full_tick() { bridge loop.sh "$@"; }
show() { grep -m5 -E 'REFUSED|WARN|updated existing|line [0-9]+' "${T_DIR}/log" | sed 's/^/         /'; }
owner() { jq -r --arg c "$2" '.[] | select(.clientId == $c) | .attributes["bp-sso-bridge.owner-namespace"] // "none"' "${T_DIR}/kc/$1.json"; }
served() {
  # $1 = what, $2 = namespace, $3 = clientId, $4 = realm
  if [ "$(owner "$4" "$3")" = "$2" ] && grep -qx "sso/$4/$3" "${T_DIR}/openbao" && ! grep -q REFUSED "${T_DIR}/log"; then
    pass "$1"
  else fail "$1: not served (owner=$(owner "$4" "$3"))"; show; fi
}
served_quiet() { [ "$(owner "$3" "$2")" = "$1" ] && grep -x "sso/$3/$2" "${T_DIR}/openbao" >/dev/null && ! grep REFUSED "${T_DIR}/log" >/dev/null; }
nothing_written() { [ ! -s "${T_DIR}/writes" ] && [ ! -s "${T_DIR}/openbao" ] && [ ! -s "${T_DIR}/applied" ] && [ -z "$(find "${T_DIR}/tmp" -type f ! -name sso-bridge-last-tick)" ]; }
refused() {
  # $1 = what, $2 = namespace, $3 = kind and $4 = name of the refused object
  local e kind="${3:-ConfigMap}" name="${4:-$2-sso}" api=v1
  [ "${kind}" = ConfigMap ] || api=helm.toolkit.fluxcd.io/v2
  e="$(cat "${T_DIR}/events/"* 2>/dev/null | jq -r --arg ns "$2" --arg k "${kind}" --arg n "${name}" --arg a "${api}" 'select(.type == "Warning" and .reason == "AppRegistrationRefused"
    and .metadata.namespace == $ns and .involvedObject == {apiVersion: $a, kind: $k, name: $n, namespace: $ns}
    and (.message | length > 0)) | "event"')"
  if nothing_written && grep -q REFUSED "${T_DIR}/log" && [ "${e}" = event ]; then pass "$1"
  else fail "$1: not refused (events=$(ls "${T_DIR}/events" | wc -l), writes=$(wc -l <"${T_DIR}/writes"), OpenBao=$(wc -l <"${T_DIR}/openbao"), ExternalSecret=$(wc -l <"${T_DIR}/applied"))"; show; fi
}
deferred() {
  if nothing_written && ! grep -q REFUSED "${T_DIR}/log" && [ -z "$(ls "${T_DIR}/events")" ] && grep -q WARN "${T_DIR}/log"; then pass "$1"
  else fail "$1: something was written, or it was reported as a refusal"; show; fi
}

# A client without a secret as the platform's own charts register it.
PUB='. * {publicClient: true, implicitFlowEnabled: false, serviceAccountsEnabled: false, redirectUris: ["https://app.example.test/"], attributes: {"pkce.code.challenge.method": "S256"}}'

echo "(1) the registrations of the platform's own charts"
ES='{"name":"hubble-ui-oidc","namespace":"kube-system","data":[{"secretKey":"client-secret","property":"client_secret"},{"secretKey":"cookie-secret","property":"cookie_secret"}]}'
while IFS='|' read -r ns cid realm edit es; do
  new_case; add "${ns}" "${cid}" "${realm}" "${edit}" "${es}"; tick
  served "${ns}: ${cid} in realm ${realm}" "${ns}" "${cid}" "${realm}"
  if [ -n "${es}" ]; then
    grep -q '^  name: hubble-ui-oidc$' "${T_DIR}/applied" && grep -q 'key: sso/sovereign/hubble-ui$' "${T_DIR}/applied" \
      && pass "${ns}: its ExternalSecret is applied" || fail "${ns}: its ExternalSecret is not applied"
  fi
  tick
  served "${ns}: ${cid} again on the next tick" "${ns}" "${cid}" "${realm}"
done <<EOF
kube-system|hubble-ui|sovereign|.|${ES}
oidc-gate|powerdns-admin|sovereign|.|
oidc-gate|guacamole-gate-region-b|sovereign|.|
acme|agenity-acme|sovereign|.|
hq|agenity-hq|sovereign|.|
acme|wordpress|acme|.|
acme|temporal-frontend|acme|.|
acme|langfuse|acme|.attributes["backchannel.logout.url"] = "http://langfuse-web.acme.svc.cluster.local:3000/out"|
acme|matrix-synapse|acme|.|
acme|librechat|acme|. * {defaultClientScopes: ["web-origins", "openid", "profile", "email", "groups"], protocolMappers: [{name: "cortex-audience", protocol: "openid-connect", protocolMapper: "oidc-audience-mapper", config: {"included.custom.audience": "cortex", "id.token.claim": "false", "access.token.claim": "true"}}]}|
acme|cortex|acme|${PUB}|
acme|fingate-portal|acme|${PUB} * {attributes: {"access.token.signed.response.alg": "PS256"}}|
hq|langfuse|sovereign|.attributes["post.logout.redirect.uris"] = "+"|
hq|fingate-portal|sovereign|${PUB} * {attributes: {"access.token.signed.response.alg": "PS256"}}|
EOF

echo "(1b) the sign-in values of an Organization's registration lie under its own prefix"
# The store of an Organization's namespace opens openova/apps/<namespace>/ only.
MINE='{"name":"app-oidc","namespace":"NS","secretKey":"client-secret","property":"client_secret"}'
while read -r ns cid realm; do
  new_case; add "${ns}" "${cid}" "${realm}" . "${MINE/NS/${ns}}"; tick
  copy="openova/apps/${ns}/sso/${realm}/${cid}"
  if [ "$(sort -u "${T_DIR}/openbao" | tr '\n' ' ')" = "${copy} sso/${realm}/${cid} " ] \
    && [ "$(jq -cs 'map(.bundle) | unique | length' "${T_DIR}/bundles")" = 1 ]; then
    pass "${ns}: the bundle of ${cid} is also under the prefix of ${ns}, the same values"
  else fail "${ns}: written for ${cid}: $(tr '\n' ' ' <"${T_DIR}/openbao")"; show; fi
  grep -q "key: ${copy}\$" "${T_DIR}/applied" && grep -q '^    name: openbao$' "${T_DIR}/applied" \
    && grep -q '^    kind: SecretStore$' "${T_DIR}/applied" && ! grep -q vault-region1 "${T_DIR}/applied" \
    && pass "${ns}: its ExternalSecret reads that copy through the store of the namespace" \
    || fail "${ns}: its ExternalSecret does not read the copy through the store of the namespace"
done <<EOF
acme agenity-acme sovereign
acme wordpress acme
hq langfuse sovereign
EOF
new_case; add kube-system hubble-ui sovereign . "${ES}"; tick
[ "$(cat "${T_DIR}/openbao")" = sso/sovereign/hubble-ui ] && grep -q '^    name: vault-region1$' "${T_DIR}/applied" \
  && pass "a platform namespace: one path, and the store of the platform" \
  || fail "a platform namespace: written $(tr '\n' ' ' <"${T_DIR}/openbao")"

echo "(2) the realm"
new_case; add acme librechat globex; tick
refused "the realm of another Organization" acme
new_case; add acme grafana sovereign; tick
refused "the platform's realm from an Organization's namespace" acme
new_case; add acme agenity-globex sovereign; tick
refused "the workspace client of another Organization" acme
new_case; add hq agenity-globex sovereign; tick
refused "the workspace client of another Organization, from an internal one" hq
new_case; add hq librechat acme; tick
refused "an internal Organization in a customer's realm" hq
for ns in acme hq kube-system oidc-gate; do
  new_case; add "${ns}" gate master; tick
  refused "the administration realm from ${ns}" "${ns}"
done
new_case; add oidc-gate gate acme; tick
refused "an Organization's realm from a platform namespace" oidc-gate
new_case; add stray gate sovereign; tick
refused "a namespace without an Organization that is on no list" stray
new_case; jq -c '.metadata.name = "oidc-gate"' "${T_DIR}/cluster/ns-acme.json" >"${T_DIR}/cluster/ns-oidc-gate.json"; add oidc-gate gate sovereign; tick
refused "a listed namespace that carries an Organization's label" oidc-gate
new_case; add acme realm-management acme; tick
refused "a client id that Keycloak builds in" acme
new_case; have acme application-registrar ""; add acme application-registrar acme; tick
refused "the platform's own client in the Organization's realm" acme
[ "$(owner acme application-registrar)" = none ] && pass "and it stays as it was" || fail "the platform's own client was changed"

echo "(3) names"
for bad in 'acme/x' '../sovereign' 'acme..x' 'acme.x' 'acme?x=1' 'acme#x' 'acme%2fx' 'ACME' '-acme' $'acme\nx'; do
  new_case; add acme librechat "${bad}"; tick
  refused "realm $(printf '%q' "${bad}")" acme
  [ -s "${T_DIR}/requests" ] && fail "realm $(printf '%q' "${bad}"): a request was made"
  case "$(cat "${T_DIR}/log")" in *"REFUSED"*"${bad}"*) false ;; esac || fail "realm $(printf '%q' "${bad}"): the rejected value is in the log"
  new_case; add acme "${bad}" acme; tick
  refused "client id $(printf '%q' "${bad}")" acme
  [ -s "${T_DIR}/requests" ] && fail "client id $(printf '%q' "${bad}"): a request was made"
done
new_case; add acme librechat acme '.clientId = "other"'; tick
refused "a client.json for another client id than the label's" acme
new_case; add acme librechat acme '[.]'; tick
refused "a client.json that is no object" acme

echo "(4) the owner"
new_case; have sovereign agenity-acme globex; add acme agenity-acme sovereign; tick
refused "a client that another namespace registered" acme
new_case; have acme librechat ghost; add acme librechat acme; tick
refused "the same in the Organization's own realm" acme
tick
[ "$(find "${T_DIR}/events" -type f | wc -l)" = 1 ] && pass "a standing refusal is one Event" || fail "a standing refusal is more than one Event"
new_case; have acme librechat ""; add acme librechat acme; tick
served "an unmarked client is adopted in the own realm" acme librechat acme
[ "$(jq -r '.[0].redirectUris[0]' "${T_DIR}/kc/acme.json")" = "https://librechat.example.test/oauth2/callback" ] \
  && pass "and it follows its template" || fail "the adopted client does not follow its template"
new_case; have sovereign hubble-ui ""; add kube-system hubble-ui sovereign; tick
served "an unmarked client is adopted by the platform namespace" kube-system hubble-ui sovereign
new_case; have sovereign langfuse ""; echo sso/sovereign/langfuse >"${T_DIR}/bao"; add hq langfuse sovereign; tick
served "an internal Organization adopts a client that this path registered" hq langfuse sovereign
new_case; have sovereign console ""; add hq console sovereign; tick
refused "an internal Organization and a client that this path did not register" hq
MARKS='.attributes["bp-sso-bridge.owner-namespace"] = "globex" | .attributes["bp-sso-bridge.cookie-secret"] = "chosen" | .id = "chosen"'
new_case; add kube-system hubble-ui sovereign "${MARKS}"; tick
served "attributes of the bridge in a template are not taken over" kube-system hubble-ui sovereign
grep -q chosen "${T_DIR}/kc/sovereign.json" && fail "a value of the template reached the bridge's attributes or the id"
new_case; add acme librechat acme "${MARKS}"; tick
refused "an Organization's template that states them" acme

echo "(4b) an unmarked client in the platform's realm that holds more than its registration may ask for"
MORE='{"id":"id-old","clientId":"agenity-acme","serviceAccountsEnabled":true,"implicitFlowEnabled":true,
  "authorizationServicesEnabled":true,"attributes":{"oauth2.device.authorization.grant.enabled":"true","x":"y"},
  "protocolMappers":[{"name":"hard","protocolMapper":"oidc-hardcoded-claim-mapper"}]}'
FITS='{"id":"id-old","clientId":"agenity-acme","serviceAccountsEnabled":false,"implicitFlowEnabled":false,
  "directAccessGrantsEnabled":false,"fullScopeAllowed":true,"attributes":{"realm_client":"false",
  "client.secret.creation.time":"1","oauth2.device.authorization.grant.enabled":"false"},
  "protocolMappers":[{"id":"m","name":"aud","protocolMapper":"oidc-audience-mapper","config":{"included.client.audience":"agenity-acme"}}]}'
anew() {
  # $1 = what: served, under another id, with nothing of the old client left
  served "$1" acme agenity-acme sovereign
  [ "$(kc_id sovereign agenity-acme)" = id-agenity-acme ] \
    && jq -e '.[0] | (.serviceAccountsEnabled // false) == false and (.implicitFlowEnabled // false) == false
        and (.authorizationServicesEnabled // false) == false and (.attributes | has("x") | not)
        and .attributes["oauth2.device.authorization.grant.enabled"] == null
        and all((.protocolMappers // [])[]; .protocolMapper == "oidc-audience-mapper")' "${T_DIR}/kc/sovereign.json" >/dev/null \
    && pass "$1: created anew, nothing left" || fail "$1: the old client's powers are still there"
}
new_case; seed sovereign "${MORE}"; add acme agenity-acme sovereign; tick
anew "grants, attributes and mappers of the old client"
tick
[ "$(grep -c '^DELETE' "${T_DIR}/writes")" = 1 ] && pass "it is removed once, not on every tick" \
  || fail "removals after two ticks: $(grep -c '^DELETE' "${T_DIR}/writes")"
new_case; seed sovereign "${MORE}"; add acme agenity-acme sovereign 'del(.protocolMappers)'; tick
anew "the same with a template that names no mapper"
new_case; seed sovereign "$(jq -c '.protocolMappers += [{name: "h", protocolMapper: "oidc-hardcoded-claim-mapper"}]' <<<"${FITS}")"; add acme agenity-acme sovereign; tick
anew "one mapper of another kind is enough"
new_case; seed sovereign "${FITS}"; add acme agenity-acme sovereign; tick
served "a client that fits is adopted" acme agenity-acme sovereign
[ "$(kc_id sovereign agenity-acme)" = id-old ] && pass "and keeps its id and its secret" || fail "a client that fits was created anew"
new_case; seed sovereign "${MORE}"; add acme agenity-acme sovereign; tick KC_DELETE=fail
[ ! -s "${T_DIR}/openbao" ] && [ "$(kc_id sovereign agenity-acme)" = id-old ] && [ "$(owner sovereign agenity-acme)" = none ] \
  && ! grep -q '^POST\|^PUT' "${T_DIR}/writes" && pass "a failed removal adopts nothing and writes no secret" || fail "a failed removal went on"
new_case; seed sovereign '{"id":"id-old","clientId":"hubble-ui","serviceAccountsEnabled":true}'; add kube-system hubble-ui sovereign; tick
served "the platform's own client is adopted as it is" kube-system hubble-ui sovereign
[ "$(kc_id sovereign hubble-ui)" = id-old ] && pass "and not created anew" || fail "the platform's own client was created anew"

echo "(4b2) an unmarked client in the Organization's own realm that holds more than its registration may ask for"
new_case; seed acme "$(jq -c '.clientId = "shop"' <<<"${MORE}")"; add acme shop acme; tick
served "it is adopted" acme shop acme
[ "$(kc_id acme shop)" = id-shop ] && jq -e '.[0] | .serviceAccountsEnabled == false and .implicitFlowEnabled == false
    and .authorizationServicesEnabled == false and (.attributes | has("x") | not)
    and all(.protocolMappers[]; .protocolMapper == "oidc-audience-mapper")' "${T_DIR}/kc/acme.json" >/dev/null \
  && pass "created anew from its registration" || fail "the old client's settings are still there"
new_case; seed acme '{"id":"id-old","clientId":"shop","protocolMappers":[{"name":"aud","protocolMapper":"oidc-audience-mapper","config":{"included.custom.audience":"cortex"}}]}'
add acme shop acme; tick
served "a client that fits is adopted there" acme shop acme
[ "$(kc_id acme shop)" = id-old ] && pass "and keeps its id" || fail "a client that fits was created anew"
new_case; seed acme "$(jq -c '.clientId = "shop" | .attributes = {"bp-sso-bridge.owner-namespace": "acme", "oauth2.device.authorization.grant.enabled": "true", "standard.token.exchange.enabled": "true"} | .directAccessGrantsEnabled = true | del(.protocolMappers)' <<<"${MORE}")"
add acme shop acme 'del(.directAccessGrantsEnabled)'; tick
served "an owned client, its registration silent about the grants" acme shop acme
jq -e '.[0] | .id == "id-old" and ([.serviceAccountsEnabled, .implicitFlowEnabled, .directAccessGrantsEnabled, .authorizationServicesEnabled] | all(. == false))
  and .attributes["oauth2.device.authorization.grant.enabled"] == "false" and .attributes["standard.token.exchange.enabled"] == "false"' "${T_DIR}/kc/acme.json" >/dev/null \
  && pass "its other grants are closed in place" || fail "another grant stays"

echo "(4c) broker clients and an internal Organization"
new_case; add hq acme-broker sovereign; tick
refused "the broker client of another Organization's realm" hq
new_case; add hq langfuse sovereign; tick
served "its own client" hq langfuse sovereign
mv "${T_DIR}/cluster/org-hq.json" "${T_DIR}/gone"; : >"${T_DIR}/writes"; : >"${T_DIR}/openbao"; tick
[ ! -s "${T_DIR}/writes" ] && [ ! -s "${T_DIR}/openbao" ] && ! grep -q REFUSED "${T_DIR}/log" \
  && pass "an Organization that cannot be read is no refusal" || fail "an Organization that cannot be read wrote or was refused"
: >"${T_DIR}/cluster/org-hq.json"; tick
[ ! -s "${T_DIR}/writes" ] && [ ! -s "${T_DIR}/openbao" ] && ! grep -q REFUSED "${T_DIR}/log" \
  && pass "nor is an empty answer" || fail "an empty answer for the Organization wrote or was refused"

echo "(4d) a region without the control plane: no definition of an Organization there"
# region KIND APIS: hq has no Organization object; its namespace carries KIND as
# the label of its kind ("" = no label); APIS is the answer of the API server to
# the list of its groups ("" = the read fails).
region() {
  new_case; add hq langfuse sovereign . '{"name":"langfuse-oidc","namespace":"hq","secretKey":"client-secret","property":"client_secret"}'
  mv "${T_DIR}/cluster/org-hq.json" "${T_DIR}/gone"
  [ -z "$1" ] || { jq -c --arg k "$1" '.metadata.labels["openova.io/organization-kind"] = $k' "${T_DIR}/cluster/ns-hq.json" >"${T_DIR}/ns.new" && mv "${T_DIR}/ns.new" "${T_DIR}/cluster/ns-hq.json"; }
  [ -z "$2" ] || printf '%s' "$2" >"${T_DIR}/cluster/apis.json"
}
WITHOUT='{"kind":"APIGroupList","groups":[{"name":"apps"},{"name":"external-secrets.io"}]}'
WITH='{"kind":"APIGroupList","groups":[{"name":"apps"},{"name":"orgs.openova.io"}]}'
region internal "${WITHOUT}"; tick
served "an internal Organization, by the label of its namespace" hq langfuse sovereign
grep -q '^  name: langfuse-oidc$' "${T_DIR}/applied" && pass "and its ExternalSecret is applied" || fail "its ExternalSecret is not applied"
region customer "${WITHOUT}"; tick
refused "a customer, by the label of its namespace" hq
region "" "${WITHOUT}"; tick
deferred "a namespace without the label"
region internal "${WITH}"; tick
deferred "a failed read where Organizations exist: the label does not count"
region internal ""; tick
deferred "a failed list of the groups"
for bad in '{"kind":"Status"}' '{"kind":"APIGroupList","groups":[]}' 'no JSON'; do
  region internal "${bad}"; tick
  deferred "the list of the groups is ${bad}"
done
region internal "${WITHOUT}"
jq -nc '{metadata: {name: "hq"}, spec: {kind: "customer"}}' >"${T_DIR}/cluster/org-hq.json"; tick
refused "the Organization says customer: the label does not count" hq

echo "(5) what an Organization may ask for in the platform's realm"
while IFS='|' read -r what edit; do
  new_case; add acme agenity-acme sovereign "${edit}"; tick
  refused "${what}" acme
  new_case; add hq langfuse sovereign "${edit}"; tick
  refused "${what}, internal Organization" hq
done <<'EOF'
a direct grant|.directAccessGrantsEnabled = true
an implicit grant|.implicitFlowEnabled = true
a service account|.serviceAccountsEnabled = true
a mapper of another kind|.protocolMappers[0].protocolMapper = "oidc-hardcoded-claim-mapper"
an audience of another client|.protocolMappers[0].config["included.client.audience"] = "console"
a redirect address with an open host|.redirectUris = ["https://*"]
a redirect address without https|.redirectUris = ["http://a.example.test/"]
the full scope of roles|.fullScopeAllowed = true
another field|.surrogateAuthRequired = true
another attribute|.attributes["client.use.lightweight.access.token.enabled"] = "true"
EOF

echo "(5b) what an Organization may ask for in its own realm"
while IFS='|' read -r what edit; do
  new_case; add acme shop acme "${edit}"; tick
  refused "own realm: ${what}" acme
  new_case; have acme shop acme; cp "${T_DIR}/kc/acme.json" "${T_DIR}/before"; add acme shop acme "${edit}"; tick
  refused "own realm: ${what}, the client is there" acme
  cmp -s "${T_DIR}/before" "${T_DIR}/kc/acme.json" || fail "own realm: ${what}: the client was changed"
done <<'EOF'
a mapper that adds a role|.protocolMappers = [{name: "r", protocol: "openid-connect", protocolMapper: "oidc-hardcoded-role-mapper", config: {role: "shop.reader"}}]
a mapper that adds a claim|.protocolMappers = [{name: "c", protocol: "openid-connect", protocolMapper: "oidc-hardcoded-claim-mapper", config: {"claim.name": "team", "claim.value": "x"}}]
a mapper that adds a claim, beside the audience mapper|.protocolMappers += [{name: "c", protocol: "openid-connect", protocolMapper: "oidc-hardcoded-claim-mapper", config: {"claim.name": "team", "claim.value": "x"}}]
a mapper of an attribute of the person|.protocolMappers[0].protocolMapper = "oidc-usermodel-attribute-mapper"
a mapper of the audience by roles|.protocolMappers[0].protocolMapper = "oidc-audience-resolve-mapper"
a mapper without a type|del(.protocolMappers[0].protocolMapper)
a mapper of another protocol|.protocolMappers[0].protocol = "saml"
a mapper with another field|.protocolMappers[0].id = "x"
a mapper with another setting|.protocolMappers[0].config["claim.name"] = "team"
a mapper that is no object|.protocolMappers = ["oidc-audience-mapper"]
mappers that are no list|.protocolMappers = {"a": {"protocolMapper": "oidc-audience-mapper"}}
an audience of another client by its id|.protocolMappers[0].config["included.client.audience"] = "wordpress"
a named audience of Keycloak|.protocolMappers[0].config = {"included.custom.audience": "realm-management"}
a named audience of the platform|.protocolMappers[0].config = {"included.custom.audience": "application-registrar"}
a named audience that is no application name|.protocolMappers[0].config = {"included.custom.audience": "partner.shop.acme"}
a default scope that not every realm has|.defaultClientScopes += ["accounts"]
an optional scope that not every realm has|.optionalClientScopes = ["accounts"]
scopes that are no list|.defaultClientScopes = "groups"
the full scope of roles|.fullScopeAllowed = true
a service account|.serviceAccountsEnabled = true
a service account as a string|.serviceAccountsEnabled = "true"
a service account that is null|.serviceAccountsEnabled = null
authorization services|.authorizationServicesEnabled = true
settings of authorization services|.authorizationSettings = {}
direct grants|.directAccessGrantsEnabled = true
the implicit flow|.implicitFlowEnabled = true
a redirect address with an open host|.redirectUris = ["https://*"]
a redirect address with an open part of the host|.redirectUris = ["https://*.example.test/cb"]
a redirect address with an open path|.redirectUris = ["https://shop.example.test/*"]
every redirect address|.redirectUris = ["*"]
a redirect address without https|.redirectUris = ["http://shop.example.test/cb"]
a redirect address without a host|.redirectUris = ["/cb"]
a redirect address with a name before the host|.redirectUris = ["https://shop.example.test@other.test/cb"]
redirect addresses that are no list|.redirectUris = "https://shop.example.test/cb"
a wildcard address after the sign-out|.attributes["post.logout.redirect.uris"] = "https://shop.example.test/*"
a sign-out call to a public address|.attributes["backchannel.logout.url"] = "https://shop.example.test/out"
a sign-out call to another namespace|.attributes["backchannel.logout.url"] = "http://shop.globex.svc.cluster.local/out"
a sign-out call to a name that only ends so|.attributes["backchannel.logout.url"] = "http://shop.globex.svc.cluster.local/.acme.svc"
a sign-out call with a name before the host|.attributes["backchannel.logout.url"] = "http://shop.acme.svc@other.test/out"
a sign-out call to a host that goes on|.attributes["backchannel.logout.url"] = "http://shop.acme.svc.other.test/out"
a sign-out call to an address of a machine|.attributes["backchannel.logout.url"] = "http://127.0.0.1/out"
a sign-out call that is no text|.attributes["backchannel.logout.url"] = {"a": "b"}
the device grant|.attributes["oauth2.device.authorization.grant.enabled"] = "true"
the CIBA grant|.attributes["oidc.ciba.grant.enabled"] = "true"
the exchange of tokens|.attributes["standard.token.exchange.enabled"] = "true"
PKCE method plain|.attributes["pkce.code.challenge.method"] = "plain"
a symmetric signature|.attributes["access.token.signed.response.alg"] = "HS256"
a token without an end|.attributes["access.token.lifespan"] = "-1"
another attribute|.attributes["client.use.lightweight.access.token.enabled"] = "true"
sign-in flows of its own|.authenticationFlowBindingOverrides = {browser: "x"}
a secret of its own choice|.secret = "chosen"
another way to authenticate the client|.clientAuthenticatorType = "client-jwt"
a base address|.rootUrl = "https://shop.example.test"
another protocol|.protocol = "saml"
another field|.surrogateAuthRequired = true
EOF
while IFS='|' read -r what edit; do
  new_case; add acme shop acme "${edit}"; tick
  served "own realm: ${what}" acme shop acme
done <<'EOF'
no mapper and no scopes|del(.protocolMappers, .defaultClientScopes, .attributes)
the scopes that every realm has|.defaultClientScopes = ["acr", "basic", "email", "groups", "org", "profile", "roles", "web-origins"] | .optionalClientScopes = ["address", "microprofile-jwt", "offline_access", "organization", "phone"]
a redirect address with a question mark|.redirectUris = ["https://shop.example.test/a.php?action=b"]
two redirect addresses, one with a port|.redirectUris += ["https://shop.example.test:8443/cb"]
exact addresses after the sign-out|.attributes["post.logout.redirect.uris"] = "https://shop.example.test/a##https://shop.example.test/b"
EOF

echo "(5c) every client: a short token, a sign-out address inside the cluster, the scopes of its registration"
held() { jq -ce "$3" <<<"$(jq -c --arg c "$2" '.[] | select(.clientId == $c)' "${T_DIR}/kc/$1.json")" >/dev/null; }
while IFS='|' read -r what asked want; do
  new_case; add acme shop acme ".attributes = ${asked}"; tick
  served_quiet acme shop acme && held acme shop ".attributes[\"access.token.lifespan\"] == \"${want}\"" \
    && pass "a token of ${what} lives ${want} seconds" || { fail "a token of ${what}: $(jq -c '.[0].attributes' "${T_DIR}/kc/acme.json")"; show; }
done <<'EOF'
a day|{"access.token.lifespan": "86400"}|900
901 seconds|{"access.token.lifespan": "901"}|900
a number too long to count|{"access.token.lifespan": "99999999999999999999"}|900
no wish|{}|900
0 seconds|{"access.token.lifespan": "0"}|900
5 minutes|{"access.token.lifespan": "300"}|300
EOF
for to in kube-system:hubble-ui:sovereign hq:langfuse:sovereign acme:shop:acme; do
  IFS=: read -r ns cid realm <<<"${to}"
  new_case; echo "sso/${realm}/${cid}" >"${T_DIR}/bao"
  seed "${realm}" "$(jq -nc --arg c "${cid}" '{id: "id-old", clientId: $c, redirectUris: ["https://first.example.test/cb"], frontchannelLogout: true,
    defaultClientScopes: ["basic", "web-origins", "acr", "roles", "email", "phone"], optionalClientScopes: ["groups", "offline_access"],
    attributes: {"access.token.lifespan": "28800", "backchannel.logout.url": "https://first.example.test/oauth2/logout"}}')"
  add "${ns}" "${cid}" "${realm}"; tick KC_SCOPE=fail
  grep -q 'client scopes in realm' "${T_DIR}/log" && [ ! -s "${T_DIR}/openbao" ] \
    && pass "${ns}: scopes that cannot be set are said and the pass runs again" || { fail "${ns}: a failed write of the scopes was not said"; show; }
  tick
  if served_quiet "${ns}" "${cid}" "${realm}" && held "${realm}" "${cid}" '.attributes["access.token.lifespan"] == "900"
      and (.attributes | has("backchannel.logout.url") | not) and .frontchannelLogout == false
      and (.defaultClientScopes | sort) == ["acr", "basic", "email", "groups", "profile", "roles", "web-origins"]
      and .optionalClientScopes == ["offline_access"]'; then
    pass "${ns}: an older client has the settings and the scopes of a new one"
  else fail "${ns}: the older client is $(jq -c '.[0]' "${T_DIR}/kc/${realm}.json")"; show; fi
  : >"${T_DIR}/writes"; tick
  grep -q client-scopes "${T_DIR}/writes" && fail "${ns}: the next tick writes the scopes again" || pass "${ns}: the next tick leaves the scopes"
done
new_case; add kube-system hubble-ui sovereign '.attributes["backchannel.logout.url"] = "http://app.other.svc:8080/out"'; tick
served "a platform namespace names the sign-out address of any Service" kube-system hubble-ui sovereign
held sovereign hubble-ui '.attributes["backchannel.logout.url"] == "http://app.other.svc:8080/out"' \
  && pass "and the client holds it" || fail "the client does not hold the sign-out address"

echo "(5d) the client of a platform release: one of an earlier pass follows the template, one of the realm import keeps its own"
cat "${TMP}/funcs.sh" "${TMP}/overrides.sh" - >"${TMP}/release-client.sh" <<'EOF'
upsert_client grafana sov.example.test
EOF
older() {
  # $1 = what, $2 = name of the client that is there, $3 = jq that holds after a pass
  local what="$1" name="$2" want="$3"
  new_case
  seed sovereign "$(jq -nc --arg n "${name}" '{id: "id-old", clientId: "grafana", name: $n, redirectUris: ["https://grafana.example.test/login"],
    defaultClientScopes: ["basic", "email"], optionalClientScopes: ["groups"],
    attributes: {"access.token.lifespan": "28800", "backchannel.logout.url": "https://grafana.example.test/oauth2/logout"}}')"
  bridge release-client.sh
  if held sovereign grafana "(.attributes[\"access.token.lifespan\"] == \"900\") and (.attributes | has(\"backchannel.logout.url\") | not) and (${want})"; then
    pass "${what}"
  else fail "${what}: $(jq -c '.[0]' "${T_DIR}/kc/sovereign.json")"; show; fi
}
older "an older client of this bridge" "grafana (auto by bp-sso-bridge)" \
  '(.redirectUris | index(["https://grafana.example.test/login"]) | not) and (.defaultClientScopes | index(["groups"])) and .optionalClientScopes == []'
older "a client of the realm import" Grafana \
  '.redirectUris == ["https://grafana.example.test/login"] and .defaultClientScopes == ["basic", "email"]'

echo "(6) failed reads"
new_case; add acme librechat acme; mv "${T_DIR}/cluster/ns-acme.json" "${T_DIR}/gone"; tick
deferred "the namespace"
new_case; add hq langfuse sovereign; mv "${T_DIR}/cluster/org-hq.json" "${T_DIR}/gone"; tick
deferred "the Organization"
new_case; add acme librechat acme; tick KC_LIST=fail
deferred "the client list"
new_case; have sovereign langfuse ""; add hq langfuse sovereign; tick BAO=fail
deferred "OpenBao"
new_case; add acme librechat acme; tick KC_POST=409
[ ! -s "${T_DIR}/openbao" ] && ! grep -q client-secret "${T_DIR}/requests" \
  && pass "a 409 reads and writes no secret" || fail "a 409 went on to the client's secret"

echo "(7) externalSecret.json"
new_case; add acme librechat acme . '{"name":"x","namespace":"globex","secretKey":"k","property":"client_secret"}'; tick
[ ! -s "${T_DIR}/applied" ] && grep -q REFUSED "${T_DIR}/log" && pass "another namespace is refused" || fail "an ExternalSecret was applied in another namespace"
new_case; add acme librechat acme . '{"name":"x\n  annotations: {a: b}","namespace":"acme","secretKey":"k"}'; tick
[ ! -s "${T_DIR}/applied" ] && grep -q REFUSED "${T_DIR}/log" && pass "a name with a line break is refused" || fail "an ExternalSecret with a line break in its name was applied"

echo "(8) the platform's client ids"
new_case; add hq powerdns-admin sovereign; add oidc-gate powerdns-admin sovereign; tick
[ "$(owner sovereign powerdns-admin)" = oidc-gate ] && [ "$(grep -c '^POST' "${T_DIR}/writes")" = 1 ] && grep -q 'hq/hq-sso: REFUSED' "${T_DIR}/log" \
  && pass "the platform's registration wins, whatever the order" || { fail "owner of the platform's client: $(owner sovereign powerdns-admin)"; show; }

echo "(9) the chart value"
[ "${PLATFORM_NS}" = "kube-system oidc-gate" ] && pass "the Pod gets the two platform namespaces" || fail "the Pod gets \"${PLATFORM_NS}\""
helm template sso-bridge "${CHART_DIR}" --set enabled=true --set 'appRegistration.platformNamespaces={kube-system,acme}' >/dev/null 2>&1 \
  && fail "the schema accepts another namespace" || pass "the schema accepts no other namespace"
[ "${RELEASE_NS}" = flux-system ] && pass "the Pod gets the namespace of the platform's releases" || fail "the Pod gets \"${RELEASE_NS}\""
for list in 'releaseNamespaces={flux-system,acme}' 'realmNamespaces={keycloak}'; do
  helm template sso-bridge "${CHART_DIR}" --set enabled=true --set "appRegistration.${list}" >/dev/null 2>&1 \
    && fail "the schema accepts ${list}" || pass "the schema refuses ${list}"
done
awk '/^kind: ClusterRole$/ { on = 1 } /^---/ { on = 0 } on' "${TMP}/render.yaml" >"${TMP}/role"
grep -A1 'resources: \["organizations"\]' "${TMP}/role" | grep 'verbs: \["get"\]' >/dev/null \
  && grep -A1 'resources: \["events"\]' "${TMP}/role" | grep 'verbs: \["create"\]' >/dev/null \
  && pass "the ServiceAccount may read Organizations and create Events" || fail "the ClusterRole lacks the read of Organizations or the create of Events"

echo "(10) a HelmRelease with values.sso"
new_case; release flux-system bp-grafana grafana; full_tick
[ "$(kc_id sovereign grafana)" = id-grafana ] && grep -qx sso/grafana "${T_DIR}/openbao" && grep -q 'namespace: grafana$' "${T_DIR}/applied" \
  && ! grep -q REFUSED "${T_DIR}/log" && pass "the platform's release is served in its target namespace" \
  || { fail "the platform's release is not served"; show; }
while IFS='|' read -r what ns name target; do
  new_case; release "${ns}" "${name}" "${target}"; full_tick
  refused "${what}" "${ns}" HelmRelease "${name}"
done <<'EOF'
a release in an Organization's namespace|acme|bp-grafana|
the same of an internal Organization|hq|bp-grafana|
a release in a namespace on no list|stray|bp-grafana|
a release that only targets a platform namespace|acme|bp-grafana|kube-system
a release that targets the namespace of the platform's releases|acme|bp-grafana|flux-system
a release named like a client that Keycloak builds in|flux-system|bp-realm-management|
EOF
new_case; jq -c '.metadata.name = "flux-system"' "${T_DIR}/cluster/ns-acme.json" >"${T_DIR}/cluster/ns-flux-system.json"
release flux-system bp-grafana grafana; full_tick
refused "a listed namespace that carries an Organization's label" flux-system HelmRelease bp-grafana
new_case; have sovereign grafana hq; release flux-system bp-grafana grafana; full_tick
refused "a client that an Organization registered" flux-system HelmRelease bp-grafana
new_case; have sovereign powerdns-admin oidc-gate; release flux-system bp-powerdns-admin powerdns-admin; full_tick
grep -qx sso/powerdns-admin "${T_DIR}/openbao" && ! grep -q REFUSED "${T_DIR}/log" \
  && pass "a client that a platform namespace registered is served" || { fail "a client of a platform namespace is not served"; show; }
new_case; release flux-system bp-grafana grafana; mv "${T_DIR}/cluster/ns-flux-system.json" "${T_DIR}/gone"; full_tick
deferred "a failed read of the namespace"
new_case; release flux-system bp-grafana grafana; full_tick KC_LIST=fail
deferred "a failed read of the client list"
new_case; release flux-system bp-catalyst-platform "" '{"enabled":true,"skipClientUpsert":true}'; add hq catalyst-platform sovereign; full_tick
refused "an internal Organization and the client id of a platform release" hq
new_case; release acme bp-langfuse "" '{"enabled":true,"skipClientUpsert":true}'; add hq langfuse sovereign; full_tick
served "a release outside the list reserves no client id" hq langfuse sovereign
new_case; mv "${T_DIR}/cluster/hrs.json" "${T_DIR}/gone"; add hq langfuse sovereign; full_tick
deferred "an internal Organization while the releases are not listed"

echo "(11) the token in an Organization's realm"
new_case; add acme wordpress acme; tick
if served_quiet acme wordpress acme && [ "$(sort -u "${T_DIR}/tokens")" = "acme tok-acme" ]; then
  pass "the registration in acme's realm uses the token of acme's realm alone"
else fail "tokens used: $(sort -u "${T_DIR}/tokens" | tr '
' ';')"; show; fi
new_case; add acme wordpress acme; add globex wordpress globex; add oidc-gate powerdns-admin sovereign; add hq langfuse sovereign; tick
if served_quiet acme wordpress acme && served_quiet globex wordpress globex && served_quiet hq langfuse sovereign \
  && served_quiet oidc-gate powerdns-admin sovereign \
  && [ "$(sort -u "${T_DIR}/tokens" | tr '
' ';')" = "acme tok-acme;globex tok-globex;sovereign t;" ]; then
  pass "realms of one tick keep their tokens apart, and the platform's own is back afterwards"
else fail "tokens used: $(sort -u "${T_DIR}/tokens" | tr '
' ';')"; show; fi
waits() {
  # $1 = what, $2 = the reason in the log: nothing written, no request to the realm
  deferred "$1"
  grep -F -- "$2" "${T_DIR}/log" >/dev/null && [ ! -s "${T_DIR}/tokens" ] && pass "$1: the log says why, and the realm got no request" \
    || { fail "$1: the log does not say \"$2\", or the realm got a request"; show; }
}
new_case; : >"${T_DIR}/registrars"; add acme wordpress acme; tick
waits "a realm that the organization-controller has not finished" "has stored no registrar client for it yet"
new_case; add acme wordpress acme; tick REGISTRAR=fail
waits "a failed read of the registrar client" "code=503"
new_case; add acme wordpress acme; tick REGISTRAR=other
waits "a registrar client of another realm" "does not hold the registrar client of this realm"
new_case; add acme wordpress acme; tick KC_TOKEN=none
waits "a realm that gives its client no token" "gives its registrar client no token"
new_case; add acme wordpress acme; tick OPENBAO_WORKLOAD_ROLE=
waits "a Pod without the reading role" "no workload role or no readable token file"
new_case; echo globex >"${T_DIR}/registrars"; add acme wordpress acme; add globex wordpress globex; tick
served_quiet globex wordpress globex && [ -z "$(kc_id acme wordpress)" ] \
  && pass "one Organization's missing realm does not hold another's registration" \
  || { fail "a missing realm holds another Organization's registration"; show; }

echo "(12) the scope of a client's tokens"
narrow() {
  # $1 = what, $2 = realm, $3 = clientId, $4 = the methods sent, in order: each
  # body carried false, and so does the client that Keycloak now holds. The last
  # PUT is the one that writes the drawn secrets (client_sso_secrets).
  if [ "$(jq -rs 'map(.method) | join(" ")' "${T_DIR}/bodies")" = "$4" ] \
    && jq -es 'length > 0 and all(.[]; .client.fullScopeAllowed == false)' "${T_DIR}/bodies" >/dev/null \
    && jq -e --arg c "$3" 'map(select(.clientId == $c)) | length == 1 and .[0].fullScopeAllowed == false' "${T_DIR}/kc/$2.json" >/dev/null; then
    pass "$1"
  else fail "$1: sent $(jq -c '[.method, .client.fullScopeAllowed]' "${T_DIR}/bodies" | tr '\n' ' ')"; show; fi
}
while IFS='|' read -r ns cid realm; do
  new_case; add "${ns}" "${cid}" "${realm}"; tick
  served "${ns}: a registration without the field" "${ns}" "${cid}" "${realm}"
  narrow "${ns}: the new client is sent with false" "${realm}" "${cid}" "POST PUT"
  new_case; add "${ns}" "${cid}" "${realm}" '.fullScopeAllowed = false'; tick
  served "${ns}: a registration that states false" "${ns}" "${cid}" "${realm}"
  narrow "${ns}: it is sent with false" "${realm}" "${cid}" "POST PUT"
  for value in true null '"false"' 0; do
    new_case; add "${ns}" "${cid}" "${realm}" ".fullScopeAllowed = ${value}"; tick
    refused "${ns}: a registration that states ${value}" "${ns}"
    new_case; have "${realm}" "${cid}" "${ns}"; cp "${T_DIR}/kc/${realm}.json" "${T_DIR}/before"
    add "${ns}" "${cid}" "${realm}" ".fullScopeAllowed = ${value}"; tick
    refused "${ns}: the same with a client that is there" "${ns}"
    cmp -s "${T_DIR}/before" "${T_DIR}/kc/${realm}.json" || fail "${ns}: the client was changed"
  done
  old="$(jq -nc --arg c "${cid}" '{id: "id-old", clientId: $c, fullScopeAllowed: true}')"
  # An internal Organization adopts only what this path registered before.
  new_case; echo "sso/${realm}/${cid}" >"${T_DIR}/bao"; seed "${realm}" "${old}"; add "${ns}" "${cid}" "${realm}"; tick
  served "${ns}: an unmarked client with the full scope is adopted" "${ns}" "${cid}" "${realm}"
  narrow "${ns}: the adoption is sent with false" "${realm}" "${cid}" "PUT PUT"
  [ "$(kc_id "${realm}" "${cid}")" = id-old ] && pass "${ns}: it keeps its id" || fail "${ns}: it was created anew"
  new_case; seed "${realm}" "$(jq -c --arg ns "${ns}" '.attributes = {"bp-sso-bridge.owner-namespace": $ns}' <<<"${old}")"
  add "${ns}" "${cid}" "${realm}"; tick
  served "${ns}: an owned client with the full scope" "${ns}" "${cid}" "${realm}"
  narrow "${ns}: the next tick sends false, the registration unchanged" "${realm}" "${cid}" "PUT PUT"
  [ "$(kc_id "${realm}" "${cid}")" = id-old ] && pass "${ns}: it keeps its id" || fail "${ns}: it was created anew"
done <<'EOF'
acme|agenity-acme|sovereign
hq|langfuse|sovereign
acme|librechat|acme
kube-system|hubble-ui|sovereign
EOF

echo "(13) a client without a secret"
EXT=chrome-extension://abcdefghijklmnopabcdefghijklmnop
EXT_CB=https://abcdefghijklmnopabcdefghijklmnop.chromiumapp.org/cb
APP=https://app.example.test
bundle_is() {
  # $1 = what, $2 = path, $3 = jq over the last bundle written there
  if jq -es --arg p "$2" "map(select(.path == \$p)) | last | .bundle | $3" "${T_DIR}/bundles" >/dev/null 2>&1; then pass "$1"
  else fail "$1: the bundle has $(jq -cs 'last | .bundle | keys' "${T_DIR}/bundles")"; fi
}
NO_SECRET='(keys - ["authorize_url", "client_id", "end_session_url", "issuer_url", "public_client", "realm", "token_url", "userinfo_url"]) == [] and .public_client == "true" and (.issuer_url | length > 0)'
A_SECRET='.client_secret == "kc-secret" and (has("public_client") | not) and ([.session_secret, .cookie_secret, .crypto_secret] | all(length > 0))'
quiet() { ! grep -qE 'WARN|REFUSED' "${T_DIR}/log"; }
sent() { jq -rs 'map(.method) | join(" ")' "${T_DIR}/bodies"; }

while IFS='|' read -r ns cid realm; do
  new_case; add "${ns}" "${cid}" "${realm}" "${PUB} * {redirectUris: [\"${EXT_CB}\"], webOrigins: [\"${APP}\"]}"; tick
  served "${ns}: a browser extension with the address of its sign-in flow" "${ns}" "${cid}" "${realm}"
  jq -e --arg o "${APP}" --arg r "${EXT_CB}" '.[0] | .webOrigins == [$o] and .redirectUris == [$r] and .publicClient == true
    and .attributes["pkce.code.challenge.method"] == "S256" and .fullScopeAllowed == false' "${T_DIR}/kc/${realm}.json" >/dev/null \
    && pass "${ns}: Keycloak holds both, S256 and the narrow scope" || fail "${ns}: Keycloak holds another client"
  [ "$(sent)" = POST ] && quiet && pass "${ns}: one write and no warning" || { fail "${ns}: sent $(sent)"; show; }
  bundle_is "${ns}: the path holds no secret and says that the client is public" "sso/${realm}/${cid}" "${NO_SECRET}"
  tick
  [ "$(sent)" = "POST PUT" ] && quiet && pass "${ns}: the second tick is one update and no warning" || { fail "${ns}: sent $(sent)"; show; }
  bundle_is "${ns}: the path still holds no secret" "sso/${realm}/${cid}" "${NO_SECRET}"
  [ "$(grep -c '^sso/' "${T_DIR}/openbao")" = 2 ] && ! grep -q client-secret "${T_DIR}/requests" \
    && pass "${ns}: Keycloak is never asked for a secret" || fail "${ns}: Keycloak was asked for a secret"
done <<'EOF'
acme|reader|acme
hq|reader|sovereign
EOF
new_case; add acme reader acme "${PUB} * {webOrigins: [\"${APP}\", \"${APP}:8443\"]}"; tick
served "two exact https origins, one with a port" acme reader acme
new_case; add acme reader acme "${PUB} * {webOrigins: []}"; tick
served "a client without a secret and without an origin" acme reader acme

for ns in acme hq; do
  realm=acme; [ "${ns}" = acme ] || realm=sovereign
  # What no client gets, with or without a secret.
  while IFS='|' read -r what edit; do
    new_case; add "${ns}" reader "${realm}" ". * {serviceAccountsEnabled: false} | ${edit}"; tick
    refused "${ns}: ${what}, a client with a secret" "${ns}"
    new_case; add "${ns}" reader "${realm}" "${PUB} | ${edit}"; tick
    refused "${ns}: ${what}, a client without one" "${ns}"
  done <<EOF
an extension's exact origin|.webOrigins = ["${EXT}"]
an extension's exact origin beside an https origin|.webOrigins += ["${EXT}"]
an extension's origin with a path|.webOrigins = ["${EXT}/x"]
an extension's origin with a trailing slash|.webOrigins = ["${EXT}/"]
an extension's origin with a wildcard|.webOrigins = ["chrome-extension://*"]
an extension id of 31 letters|.webOrigins = ["${EXT%p}"]
an extension id of 33 letters|.webOrigins = ["${EXT}a"]
an extension id with a letter outside a to p|.webOrigins = ["${EXT%p}q"]
an extension id with an upper-case letter|.webOrigins = ["${EXT%p}P"]
an extension id with a digit|.webOrigins = ["${EXT%p}1"]
an extension id with a line break after it|.webOrigins = ["${EXT}\\n"]
the scheme of another browser|.webOrigins = ["moz-extension://abcdefghijklmnopabcdefghijklmnop"]
an extension's origin as redirect address|.redirectUris = ["${EXT}"]
a page of an extension as redirect address|.redirectUris = ["${EXT}/cb.html"]
the same in upper case|.redirectUris = ["CHROME-EXTENSION://abcdefghijklmnopabcdefghijklmnop/cb"]
the origins of all redirect addresses|.webOrigins = ["+"]
every origin|.webOrigins = ["*"]
every origin beside an exact one|.webOrigins += ["*"]
an https origin with a path|.webOrigins = ["https://app.example.test/x"]
an https origin with a trailing slash|.webOrigins = ["https://app.example.test/"]
an https origin with a wildcard|.webOrigins = ["https://*.example.test"]
an http origin|.webOrigins = ["http://app.example.test"]
origins that are no list|.webOrigins = "https://app.example.test"
publicClient as a string|.publicClient = "true"
EOF
  new_case; add "${ns}" reader "${realm}" ".webOrigins = [\"${EXT}\"]"; tick
  refused "${ns}: an extension's origin for a client with a secret" "${ns}"
  new_case; add "${ns}" reader "${realm}" "del(.publicClient) | .webOrigins = [\"${EXT}\"]"; tick
  refused "${ns}: the same where publicClient is not stated" "${ns}"
  # What a client without a secret must state.
  while IFS='|' read -r what edit; do
    new_case; add "${ns}" reader "${realm}" "${PUB} | ${edit}"; tick
    refused "${ns}: without a secret, ${what}" "${ns}"
  done <<'EOF'
no PKCE method|del(.attributes["pkce.code.challenge.method"])
PKCE method plain|.attributes["pkce.code.challenge.method"] = "plain"
no attributes|del(.attributes)
no word on the code flow|del(.standardFlowEnabled)
the code flow off|.standardFlowEnabled = false
no word on the implicit flow|del(.implicitFlowEnabled)
the implicit flow|.implicitFlowEnabled = true
no word on direct grants|del(.directAccessGrantsEnabled)
direct grants|.directAccessGrantsEnabled = true
no word on a service account|del(.serviceAccountsEnabled)
a service account|.serviceAccountsEnabled = true
no redirect address|.redirectUris = []
no list of redirect addresses|del(.redirectUris)
a wildcard redirect address|.redirectUris = ["https://app.example.test/*"]
an http redirect address|.redirectUris = ["http://app.example.test/cb"]
a redirect address with a fragment|.redirectUris = ["https://app.example.test/cb#x"]
no word on origins|del(.webOrigins)
a wildcard address after the sign-out|.attributes["post.logout.redirect.uris"] = "https://app.example.test/*"
the device grant|.attributes["oauth2.device.authorization.grant.enabled"] = "true"
the exchange of tokens|.attributes["standard.token.exchange.enabled"] = "true"
authorization services|.authorizationServicesEnabled = true
the full scope|.fullScopeAllowed = true
EOF
done

# A grant set in Keycloak on an owned client is closed at the next tick.
new_case; seed acme '{"id":"id-old","clientId":"reader","publicClient":true,"implicitFlowEnabled":true,"directAccessGrantsEnabled":true,"webOrigins":["*"],"attributes":{"bp-sso-bridge.owner-namespace":"acme","oauth2.device.authorization.grant.enabled":"true","oidc.ciba.grant.enabled":"true","standard.token.exchange.enabled":"true"}}'
add acme reader acme "${PUB}"; tick
served "an owned client without a secret" acme reader acme
jq -e '.[0] | .id == "id-old" and .implicitFlowEnabled == false and .directAccessGrantsEnabled == false and .webOrigins == ["https://reader.example.test"]
  and .attributes["pkce.code.challenge.method"] == "S256" and ([.attributes["oauth2.device.authorization.grant.enabled",
  "oidc.ciba.grant.enabled", "standard.token.exchange.enabled"]] == ["false", "false", "false"])' "${T_DIR}/kc/acme.json" >/dev/null \
  && pass "another grant and origin set in Keycloak are closed" || fail "another grant or origin stays"

# The owner, and the move to another namespace (README): kube-system first, then
# oidc-gate, both of which may register in the platform's realm.
new_case; add kube-system reader sovereign "${PUB}"; tick
served "its first namespace" kube-system reader sovereign
cp "${T_DIR}/kc/sovereign.json" "${T_DIR}/first"; cp "${T_DIR}/openbao" "${T_DIR}/first-bao"
new_case; cp "${TMP}/case-$((N - 1))/first" "${T_DIR}/kc/sovereign.json"; cp "${TMP}/case-$((N - 1))/first-bao" "${T_DIR}/bao"
add oidc-gate reader sovereign "${PUB}"; tick
refused "another namespace while the client carries the first one's mark" oidc-gate
new_case; jq -c 'map(del(.attributes["bp-sso-bridge.owner-namespace"]))' "${TMP}/case-$((N - 2))/first" >"${T_DIR}/kc/sovereign.json"
cp "${TMP}/case-$((N - 2))/first-bao" "${T_DIR}/bao"; add oidc-gate reader sovereign "${PUB}"; tick
served "the other namespace after the mark is removed" oidc-gate reader sovereign
[ "$(sent)" = PUT ] && quiet && pass "the move updates the client that is there" || { fail "the move sent $(sent)"; show; }
bundle_is "the path holds no secret after the move" sso/sovereign/reader "${NO_SECRET}"
new_case; seed sovereign "$(jq -nc '{id: "id-old", clientId: "reader", publicClient: true, attributes: {"bp-sso-bridge.owner-namespace": ""}}')"
echo sso/sovereign/reader >"${T_DIR}/bao"; add hq reader sovereign "${PUB}"; tick
served "the move to an internal Organization" hq reader sovereign
[ "$(kc_id sovereign reader)" = id-old ] && pass "the client keeps its id" || fail "the client was created anew"

# The state measured on a running installation: a client without a secret, S256
# set, the default scopes narrowed, one audience mapper. Two ticks, no warning.
new_case; seed acme '{"id":"id-old","clientId":"reader","enabled":true,"publicClient":true,"fullScopeAllowed":false,"standardFlowEnabled":true,"implicitFlowEnabled":false,"directAccessGrantsEnabled":false,"serviceAccountsEnabled":false,"redirectUris":["https://app.example.test/"],"webOrigins":["https://reader.example.test"],"defaultClientScopes":["basic","email"],"optionalClientScopes":["offline_access"],"attributes":{"bp-sso-bridge.owner-namespace":"acme","realm_client":"false","pkce.code.challenge.method":"S256"},"protocolMappers":[{"name":"aud","protocol":"openid-connect","protocolMapper":"oidc-audience-mapper","config":{"included.client.audience":"reader","access.token.claim":"true"}}]}'
add acme reader acme "${PUB} * {defaultClientScopes: [\"basic\", \"email\"], optionalClientScopes: [\"offline_access\"]}"
for t in first second; do
  tick
  grep -q 'app-registration\[reader\]: updated existing client in realm acme (kc_id=id-old)' "${T_DIR}/log" && quiet \
    && pass "the measured client, ${t} tick: updated and no warning" || { fail "the measured client, ${t} tick: a warning, or no update"; show; }
done
[ "$(sent)" = "PUT PUT" ] && [ "$(sort "${T_DIR}/openbao" | uniq -c | awk '{printf "%s %s;", $1, $2}')" = "2 openova/apps/acme/sso/acme/reader;2 sso/acme/reader;" ] \
  && pass "one update, one write of the path and one of the namespace's copy at each tick" \
  || fail "the measured client: sent $(sent), OpenBao=$(tr '\n' ' ' <"${T_DIR}/openbao")"
bundle_is "the path of the measured client holds no secret" sso/acme/reader "${NO_SECRET}"

# A registration that changes publicClient, by the owner: one update in place.
again() { echo '{"items":[]}' >"${T_DIR}/cluster/cms.json"; : >"${T_DIR}/writes"; : >"${T_DIR}/bodies"; add "$@"; }
# The scopes of a client are writes of their own (5c).
writes() { grep -v client-scopes "${T_DIR}/writes" | cut -d' ' -f1 | tr '\n' ' '; }
while IFS='|' read -r ns realm; do
  mark="{id: \"id-old\", clientId: \"reader\", description: \"kept\", attributes: {\"bp-sso-bridge.owner-namespace\": \"${ns}\"}}"
  for edit in . 'del(.publicClient)'; do
    new_case; seed "${realm}" "$(jq -nc "${mark} + {publicClient: false, secret: \"old\"}")"; add "${ns}" reader "${realm}" "${edit}"; tick
    bundle_is "${ns}: a client with a secret" "sso/${realm}/reader" '.client_secret == "old"'
    session="$(jq -rs 'last | .bundle.session_secret' "${T_DIR}/bundles")"

    again "${ns}" reader "${realm}" "${PUB}"; tick
    served "${ns}: from a secret to none" "${ns}" reader "${realm}"
    [ "$(writes)" = "PUT " ] && quiet && jq -e '.[0] | .id == "id-old" and .description == "kept" and .publicClient == true and (has("secret") | not)' "${T_DIR}/kc/${realm}.json" >/dev/null \
      && jq -es 'all(.client | has("secret") | not)' "${T_DIR}/bodies" >/dev/null \
      && pass "${ns}: one update; the client stays and its secret is gone" || { fail "${ns}: writes $(writes)"; show; }
    bundle_is "${ns}: the old secret is not in the path" "sso/${realm}/reader" "${NO_SECRET}"

    again "${ns}" reader "${realm}" "${edit}"; tick
    served "${ns}: back to a secret (${edit})" "${ns}" reader "${realm}"
    [ "$(writes)" = "PUT " ] && quiet && jq -e '.[0] | .id == "id-old" and .description == "kept" and .publicClient == false' "${T_DIR}/kc/${realm}.json" >/dev/null \
      && pass "${ns}: one update; the client stays" || { fail "${ns}: writes $(writes)"; show; }
    bundle_is "${ns}: the path holds a new secret, not the old one" "sso/${realm}/reader" "${A_SECRET}"
    bundle_is "${ns}: the generated values are the earlier ones" "sso/${realm}/reader" ".session_secret == \"${session}\""
  done
  # A client that never had a secret: the generated values are drawn once more.
  new_case; seed "${realm}" "$(jq -nc "${mark} + {publicClient: true}")"; add "${ns}" reader "${realm}"; tick
  [ "$(writes)" = "PUT PUT " ] && quiet && [ "$(kc_id "${realm}" reader)" = id-old ] \
    && pass "${ns}: from none to a first secret, in place" || { fail "${ns}: writes $(writes)"; show; }
  bundle_is "${ns}: the first secret is in the path" "sso/${realm}/reader" "${A_SECRET}"

  new_case; seed "${realm}" "$(jq -nc "${mark} + {publicClient: false, secret: \"old\"}")"; cp "${T_DIR}/kc/${realm}.json" "${T_DIR}/before"
  add "${ns}" reader "${realm}" "${PUB}"; tick KC_PUT=fail
  cmp -s "${T_DIR}/before" "${T_DIR}/kc/${realm}.json" && [ ! -s "${T_DIR}/openbao" ] && grep -q WARN "${T_DIR}/log" \
    && pass "${ns}: a failed update changes nothing" || fail "${ns}: a failed update went on"
  tick
  served "${ns}: the next tick makes the change" "${ns}" reader "${realm}"
done <<'EOF'
acme|acme
hq|sovereign
kube-system|sovereign
EOF
new_case; have acme reader globex; add acme reader acme "${PUB}"; tick
refused "the change by a namespace that does not own the client" acme

# An ExternalSecret may ask for what the path holds, and for nothing else.
new_case; add acme reader acme "${PUB}" '{"name":"x","namespace":"acme","data":[{"secretKey":"id","property":"client_id"},{"secretKey":"issuer","property":"issuer_url"}]}'; tick
served "an ExternalSecret with the client id and the issuer" acme reader acme
grep -q 'property: issuer_url$' "${T_DIR}/applied" && pass "it is applied" || fail "it is not applied"
while IFS='|' read -r what es; do
  new_case; add acme reader acme "${PUB}" "${es}"; tick
  refused "an ExternalSecret, ${what}" acme
done <<'EOF'
client_secret|{"name":"x","namespace":"acme","secretKey":"k","property":"client_secret"}
no property, which means client_secret|{"name":"x","namespace":"acme","secretKey":"k"}
cookie_secret beside the client id|{"name":"x","namespace":"acme","data":[{"secretKey":"id","property":"client_id"},{"secretKey":"c","property":"cookie_secret"}]}
EOF

echo
if [ "${FAILURES}" -gt 0 ]; then echo "FAIL: ${FAILURES} assertion(s)"; exit 1; fi
echo "PASS: every assertion"
