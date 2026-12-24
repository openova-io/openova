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
#   (5) what an Organization may ask for in the platform's realm is bounded;
#   (6) a failed read (namespace, Organization, client list, OpenBao) and a
#       409 write nothing and are no refusal;
#   (7) externalSecret.json stays in the ConfigMap's namespace;
#   (8) the platform's registrations go first and their ids are reserved;
#   (9) the lists of platform namespaces are closed by the schema;
#  (10) a HelmRelease gets a client only from a namespace of the platform's
#       releases, and the ids of these releases are reserved;
#  (11) an Organization's realm is created only from the realm namespace and only
#       under the Organization's own name;
#  (12) every client of a registration is sent with fullScopeAllowed false: new,
#       adopted, and an owned one on the next tick; a registration may state
#       the field only as false.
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
REALM_NS="$(rendered APP_REG_REALM_NAMESPACES)"

cat >"${TMP}/overrides.sh" <<'EOF'
sovereign_fqdn() { echo sov.example.test; }
openbao_put() { printf '%s\n' "$1" >>"${T_DIR}/openbao"; }
EOF
cat "${TMP}/funcs.sh" "${TMP}/overrides.sh" >"${TMP}/tick.sh"
printf 'reconcile_app_registrations\n' >>"${TMP}/tick.sh"
# The whole main loop, once: the sleep between two ticks ends it.
cat "${TMP}/funcs.sh" "${TMP}/overrides.sh" - >"${TMP}/loop.sh" <<'EOF'
mint_kc_token() { :; }
openbao_login() { :; }
refresh_kc_credentials() { :; }
operator_email() { :; }
mint_kc_master_admin_token() { KC_MASTER_ADMIN_TOKEN=t; }
sleep() { [ "$1" != "${INTERVAL_SECONDS}" ] || exit 0; }
EOF
sed -n '/^# ─── main loop/,$p' "${TMP}/reconcile.sh" >>"${TMP}/loop.sh"

mkdir -p "${TMP}/bin"
cat >"${TMP}/bin/kubectl" <<'EOF'
#!/bin/sh
# A cluster in files: ${T_DIR}/cluster/ns-<name>.json, org-<name>.json, cms.json,
# realms.json (ConfigMaps of Organization realms), hrs.json (HelmReleases).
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
  *"get hr -A"*) cat "${T_DIR}/cluster/hrs.json" 2>/dev/null || exit 1 ;;
  *"get configmaps -A"*per-org-realm*) cat "${T_DIR}/cluster/realms.json" ;;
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
# KC_DELETE=fail fails a DELETE.
method=GET; data=""; wfmt=""; u=""
while [ $# -gt 0 ]; do
  case "$1" in
    -X) method="$2"; shift 2 ;;
    -w) wfmt="$2"; shift 2 ;;
    --data-binary) data="$2"; shift 2 ;;
    --max-time|--connect-timeout|-H|-o|--cacert|-d) shift 2 ;;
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
  */v1/*/data/*)
    code=404; grep -qx "${u##*/data/}" "${T_DIR}/bao" 2>/dev/null && code=200
    [ "${BAO:-}" = fail ] && code=503
    printf '%s' "${code}"; exit 0 ;;
esac
case "${u}" in
  */admin/realms)
    printf '%s %s\n' "${method}" "${u}" >>"${T_DIR}/writes"
    echo '[]' >"${T_DIR}/kc/$(jq -r .realm "${body}").json"; printf 201; exit 0 ;;
esac
rest="${u#*/admin/realms/}"
realm="${rest%%/*}"
db="${T_DIR}/kc/${realm}.json"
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
  */client-secret) printf '{"value":"kc-secret"}' ;;
  */clients/*)
    id="${u##*/}"
    if [ "${method}" = DELETE ]; then
      [ "${KC_DELETE:-}" = fail ] && exit 22
      jq -c --arg i "${id}" 'map(select(.id != $i))' "${db}" >"${db}.new" && mv "${db}.new" "${db}"
    elif [ "${method}" = PUT ]; then
      jq -c --arg i "${id}" --slurpfile n "${body}" 'map(if .id == $i then . * $n[0] else . end)' "${db}" >"${db}.new" && mv "${db}.new" "${db}"
    else
      jq -ce --arg i "${id}" '.[] | select(.id == $i)' "${db}"
    fi ;;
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
  : >"${T_DIR}/requests"; : >"${T_DIR}/writes"; : >"${T_DIR}/openbao"; : >"${T_DIR}/applied"; : >"${T_DIR}/bao"; : >"${T_DIR}/bodies"
  local r o n
  for r in sovereign master acme globex; do echo '[]' >"${T_DIR}/kc/${r}.json"; done
  for o in acme globex hq; do
    jq -nc --arg o "${o}" '{metadata: {name: $o, labels: {"openova.io/organization": $o}}}' >"${T_DIR}/cluster/ns-${o}.json"
    jq -nc --arg o "${o}" '{metadata: {name: $o}, spec: {kind: (if $o == "hq" then "internal" else "customer" end)}}' >"${T_DIR}/cluster/org-${o}.json"
  done
  for n in kube-system oidc-gate stray flux-system keycloak; do
    jq -nc --arg n "${n}" '{metadata: {name: $n, labels: {}}}' >"${T_DIR}/cluster/ns-${n}.json"
  done
  for n in cms realms hrs; do echo '{"items":[]}' >"${T_DIR}/cluster/${n}.json"; done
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
org_realm() {
  # $1 = namespace, $2 = slug of the label, $3 = .realm of the realm JSON
  jq -nc --arg ns "$1" --arg s "$2" --arg r "$3" '{items: [{
    metadata: {name: "keycloak-org-realm-test-config", namespace: $ns,
      labels: {"catalyst.openova.io/per-org-realm": "true", "catalyst.openova.io/org-slug": $s}},
    data: {"org-realm.json": ({realm: $r, enabled: true,
      identityProviders: [{alias: "sovereign-broker", config: {clientSecret: "broker-secret"}}]} | tojson)}}]}' \
    >"${T_DIR}/cluster/realms.json"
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
  env -u APP_REG_RELEASE_CIDS PATH="${TMP}/bin:${PATH}" T_DIR="${T_DIR}" "$@" \
    KC_REALM=sovereign KC_MASTER_REALM=master KC_ADDR=http://kc.test KC_ADMIN_TOKEN=t \
    APP_REG_PLATFORM_NAMESPACES="${PLATFORM_NS}" APP_REG_RELEASE_NAMESPACES="${RELEASE_NS}" APP_REG_REALM_NAMESPACES="${REALM_NS}" \
    OPENBAO_ADDR=https://bao.test OPENBAO_KV_MOUNT=openova OPENBAO_K8S_AUTH_PATH=k OPENBAO_K8S_AUTH_ROLE=r OPENBAO_TOKEN=t \
    INTERVAL_SECONDS=77 TIMEOUT_SECONDS=600 SOVEREIGN_FQDN_CM_NS=n SOVEREIGN_FQDN_CM_NAME=n \
    SOVEREIGN_FQDN_ORG_EMAIL_KEY=k SOVEREIGN_FQDN_SOVEREIGN_FQDN_KEY=k \
    KUBERNETES_SERVICE_HOST=127.0.0.1 KUBERNETES_SERVICE_PORT=1 \
    bash "${TMP}/${script}" >"${T_DIR}/log" 2>&1
}
# The registration ConfigMaps alone, with the releases listed and none found.
tick() { bridge tick.sh APP_REG_RELEASE_CIDS= "$@"; }
# One pass of the main loop: releases, realms, registrations.
full_tick() { bridge loop.sh "$@"; }
show() { grep -m5 -E 'REFUSED|WARN|line [0-9]+' "${T_DIR}/log" | sed 's/^/         /'; }
owner() { jq -r --arg c "$2" '.[] | select(.clientId == $c) | .attributes["bp-sso-bridge.owner-namespace"] // "none"' "${T_DIR}/kc/$1.json"; }
served() {
  # $1 = what, $2 = namespace, $3 = clientId, $4 = realm
  if [ "$(owner "$4" "$3")" = "$2" ] && grep -qx "sso/$4/$3" "${T_DIR}/openbao" && ! grep -q REFUSED "${T_DIR}/log"; then
    pass "$1"
  else fail "$1: not served (owner=$(owner "$4" "$3"))"; show; fi
}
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
acme|langfuse|acme|.attributes["backchannel.logout.url"] = "https://x.example.test/out"|
acme|matrix-synapse|acme|.|
acme|librechat|acme|.|
acme|cortex|acme|.publicClient = true|
acme|fingate-portal|acme|.publicClient = true|
hq|langfuse|sovereign|.attributes["post.logout.redirect.uris"] = "+"|
hq|fingate-portal|sovereign|. * {publicClient: true, attributes: {"access.token.signed.response.alg": "PS256"}}|
EOF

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
new_case; add acme librechat acme '.attributes["bp-sso-bridge.owner-namespace"] = "globex" | .attributes["bp-sso-bridge.cookie-secret"] = "chosen" | .id = "chosen"'; tick
served "attributes of the bridge in a template are not taken over" acme librechat acme
grep -q chosen "${T_DIR}/kc/acme.json" && fail "a value of the template reached the bridge's attributes or the id"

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
[ "${RELEASE_NS}|${REALM_NS}" = "flux-system|keycloak" ] && pass "the Pod gets the namespaces of releases and realms" || fail "the Pod gets \"${RELEASE_NS}|${REALM_NS}\""
for list in 'releaseNamespaces={flux-system,acme}' 'realmNamespaces={keycloak,acme}'; do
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

echo "(11) the realm of an Organization"
new_case; org_realm keycloak newco newco; full_tick
[ -f "${T_DIR}/kc/newco.json" ] && [ "$(kc_id sovereign newco-broker)" = id-newco-broker ] \
  && grep -qx org/newco/keycloak/sovereign-broker-secret "${T_DIR}/openbao" && ! grep -q REFUSED "${T_DIR}/log" \
  && pass "the platform's ConfigMap creates the realm and its broker client" || { fail "the realm is not created"; show; }
while IFS='|' read -r what ns slug realm; do
  new_case; org_realm "${ns}" "${slug}" "${realm}"; full_tick
  refused "${what}" "${ns}" ConfigMap keycloak-org-realm-test-config
  [ -s "${T_DIR}/requests" ] && fail "${what}: a request was made"
done <<'EOF'
from an Organization's namespace|acme|newco|newco
from its own Organization's namespace|acme|acme|acme
from a namespace on no list|stray|newco|newco
from the namespace of the platform's releases|flux-system|newco|newco
the administration realm|keycloak|master|master
the platform's realm|keycloak|sovereign|sovereign
a name with a slash|keycloak|acme/x|acme/x
a name with a dot|keycloak|..|..
a realm that is not the one of the label|keycloak|newco|sovereign
EOF
new_case; org_realm keycloak newco newco; mv "${T_DIR}/cluster/ns-keycloak.json" "${T_DIR}/gone"; full_tick
deferred "a failed read of the namespace"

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

echo
if [ "${FAILURES}" -gt 0 ]; then echo "FAIL: ${FAILURES} assertion(s)"; exit 1; fi
echo "PASS: every assertion"
