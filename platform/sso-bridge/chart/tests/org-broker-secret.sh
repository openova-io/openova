#!/usr/bin/env bash
# org-broker-secret.sh (ACC-641)
#
# The sign-in of an Organization trusts the platform's sign-in by one secret:
# the client <slug>-broker of the platform realm and the identity provider
# sovereign-broker of the Organization's realm both hold it, and OpenBao keeps
# it. This test RUNS the rendered reconciler against a stand-in Keycloak and
# OpenBao and reads what each of them holds afterwards.
#
# The stand-in Keycloak masks the secret of an identity provider in every read
# and answers absence with an empty list or a 404, as Keycloak does.
set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
TMP="$(mktemp -d)"
trap 'rm -rf "${TMP}"' EXIT
FAILED=0
CASE=""
fail() { echo "FAIL [${CASE}]: $*"; sed 's/^/    | /' "${T_DIR}/log" | tail -n 15; FAILED=1; }
ok() { echo "PASS [${CASE}]"; }

helm template sso-bridge "${CHART_DIR}" --set enabled=true >"${TMP}/render.yaml"
awk '/^---/ { doc = 0; blk = 0 } /^kind: ConfigMap$/ { doc = 1 }
  blk && /^    / { print substr($0, 5); next }
  blk && /^ *$/ { print ""; next }
  blk { blk = 0 }
  doc && /^  reconcile.sh: \|$/ { blk = 1 }' "${TMP}/render.yaml" \
  | sed -e 's#/tmp/#${T_DIR}/tmp/#g' >"${TMP}/reconcile.sh"
sed -n '1,/^# ─── main loop/p' "${TMP}/reconcile.sh" >"${TMP}/tick.sh"
grep -q '^reconcile_per_org_realms() {' "${TMP}/tick.sh" || {
  echo "FAIL: the rendered reconciler has no reconcile_per_org_realms"; exit 1; }
cat >>"${TMP}/tick.sh" <<'EOF'
sovereign_fqdn() { echo sov.example.test; }
mint_kc_master_admin_token() { KC_MASTER_ADMIN_TOKEN=t; }
reconcile_per_org_realms
EOF
bash -n "${TMP}/tick.sh"

env_of() {
  awk -v want="$1" '!done && $1 == "value:" && last == want { sub(/^ *value: "/, ""); sub(/"$/, ""); print; done = 1 }
    { last = ($1 == "-" && $2 == "name:") ? $3 : "" }' "${TMP}/render.yaml"
}
PLATFORM_NS="$(env_of APP_REG_PLATFORM_NAMESPACES)"
RELEASE_NS="$(env_of APP_REG_RELEASE_NAMESPACES)"
REALM_NS="$(env_of APP_REG_REALM_NAMESPACES)"

mkdir -p "${TMP}/bin"
cat >"${TMP}/bin/kubectl" <<'EOF'
#!/usr/bin/env bash
case "$*" in
  *"get configmaps"*per-org-realm*) cat "${T_DIR}/orgs.json" ;;
  *"get namespace"*) echo '{"metadata":{"name":"keycloak","labels":{}}}' ;;
  *) echo '{"items":[]}' ;;
esac
EOF
cat >"${TMP}/bin/curl" <<'EOF'
#!/usr/bin/env bash
# Stand-in for Keycloak and OpenBao. A file in ${T_DIR}/fail breaks one call.
method=GET url="" data="" strict=0 want_code=0 out=""
while [ $# -gt 0 ]; do
  case "$1" in
    -X) method="$2"; shift 2 ;;
    -w) want_code=1; shift 2 ;;
    -o) out="$2"; shift 2 ;;
    -d | --data-binary)
      case "$2" in
        @-) data="$(cat)" ;;
        @*) data="$(cat "${2#@}")" ;;
        *) data="$2" ;;
      esac
      shift 2 ;;
    --max-time | --connect-timeout | -H | --cacert | -K) shift 2 ;;
    -f*) strict=1; shift ;;
    -*) shift ;;
    *) url="$1"; shift ;;
  esac
done
reply() {
  # $1 = status, $2 = body
  if [ "${strict}" = 1 ] && [ "$1" -ge 400 ]; then
    [ "${want_code}" = 0 ] || printf '\n%s' "$1"
    exit 22
  fi
  [ "${out}" = /dev/null ] || printf '%s' "${2:-}"
  if [ "${want_code}" = 1 ]; then
    [ "${out}" = /dev/null ] || printf '\n'
    printf '%s' "$1"
  fi
  exit 0
}
broken() { [ ! -e "${T_DIR}/fail/$1" ] || reply 503 '{}'; }
clients="${T_DIR}/kc/clients.json"
save() { cat >"$1.new" && mv "$1.new" "$1"; }
case "${method} ${url}" in
  "GET https://bao.test/v1/openova/data/org/"*)
    broken store-read
    slug="${url#*/data/org/}"; slug="${slug%%/*}"
    [ -s "${T_DIR}/bao-${REGION}/${slug}.json" ] || reply 404 '{"errors":[]}'
    reply 200 "$(jq -c '{data: .}' "${T_DIR}/bao-${REGION}/${slug}.json")" ;;
  "POST https://bao.test/v1/openova/data/org/"*)
    broken store-write
    slug="${url#*/data/org/}"; slug="${slug%%/*}"
    printf '%s' "${data}" | jq -c . | save "${T_DIR}/bao-${REGION}/${slug}.json"
    reply 200 '{}' ;;
  "GET "*"/admin/realms/sovereign/clients?clientId="*)
    broken client-lookup
    reply 200 "$(jq -c --arg c "${url#*clientId=}" '[.[] | select(.clientId == $c)]' "${clients}")" ;;
  "GET "*"/admin/realms/sovereign/clients/"*"/client-secret")
    broken client-secret
    id="${url%/client-secret}"; id="${id##*/}"
    reply 200 "$(jq -c --arg i "${id}" '.[] | select(.id == $i) | {type: "secret", value: .secret}' "${clients}")" ;;
  "PUT "*"/admin/realms/sovereign/clients/"* | "POST "*"/admin/realms/sovereign/clients")
    broken client-write
    [ ! -s "${T_DIR}/other-region" ] || {
      # The other region writes its own value right after this one.
      data="$(printf '%s' "${data}" | jq -c --rawfile s "${T_DIR}/other-region" '.secret = $s')"
      : >"${T_DIR}/other-region"
    }
    jq -c --argjson n "${data}" '($n + {id: ("id-" + $n.clientId)}) as $n
      | [.[] | select(.clientId != $n.clientId)] + [$n]' "${clients}" | save "${clients}"
    [ "${method}" = PUT ] && reply 204
    reply 201 ;;
  "GET "*"/identity-provider/instances/sovereign-broker")
    slug="${url#*/admin/realms/}"; slug="${slug%%/*}"
    reply 200 "$(jq -c '.identityProviders[0] | if .config.clientSecret then .config.clientSecret = "**********" else . end' \
      "${T_DIR}/kc/realm-${slug}.json")" ;;
  "PUT "*"/identity-provider/instances/sovereign-broker")
    broken idp-write
    slug="${url#*/admin/realms/}"; slug="${slug%%/*}"
    jq -c --argjson n "${data}" '.identityProviders[0] = $n' "${T_DIR}/kc/realm-${slug}.json" \
      | save "${T_DIR}/kc/realm-${slug}.json"
    echo "${slug}" >>"${T_DIR}/idp-writes"
    reply 204 ;;
  "POST "*"/admin/realms")
    printf '%s' "${data}" >"${T_DIR}/kc/realm-$(printf '%s' "${data}" | jq -r .realm).json"
    reply 201 ;;
  "GET "*"/admin/realms/"*)
    [ -s "${T_DIR}/kc/realm-${url##*/}.json" ] && reply 200 '{}'
    reply 404 '{}' ;;
esac
echo "stand-in: no answer for ${method} ${url}" >&2
exit 7
EOF
chmod +x "${TMP}/bin/kubectl" "${TMP}/bin/curl"

# ─── the state of one case ───────────────────────────────────────────────────
n=0
start() {
  CASE="$1"; n=$((n + 1)); export T_DIR="${TMP}/case-${n}"
  mkdir -p "${T_DIR}/tmp" "${T_DIR}/kc" "${T_DIR}/bao-a" "${T_DIR}/bao-b" "${T_DIR}/fail"
  echo '[]' >"${T_DIR}/kc/clients.json"
  : >"${T_DIR}/log"; : >"${T_DIR}/idp-writes"
}
realm_json() {
  jq -nc --arg s "$1" '{realm: $s, enabled: true, identityProviders: [{alias: "sovereign-broker",
    providerId: "oidc", config: {clientId: ($s + "-broker"), syncMode: "IMPORT"}}]}'
}
orgs() {
  local s
  for s in "$@"; do
    jq -nc --arg s "${s}" --arg r "$(realm_json "${s}")" '{metadata: {name: ("realm-" + $s), namespace: "keycloak",
      labels: {"catalyst.openova.io/per-org-realm": "true", "catalyst.openova.io/org-slug": $s}},
      data: {"org-realm.json": $r}}'
  done | jq -sc '{items: .}' >"${T_DIR}/orgs.json"
}
OLD="0123456789abcdef0123456789abcdef0123456789abcdef"
existed() {
  # $1 = an Organization that an earlier chart made: one computed value on
  # both ends and in OpenBao, no mark anywhere.
  local s="$1" f
  realm_json "${s}" | jq -c --arg v "${OLD}" '.identityProviders[0].config.clientSecret = $v' >"${T_DIR}/kc/realm-${s}.json"
  jq -c --arg s "${s}" --arg v "${OLD}" '. + [{id: ("id-" + $s + "-broker"), clientId: ($s + "-broker"), secret: $v,
    attributes: {"access.token.lifespan": "900"}}]' "${T_DIR}/kc/clients.json" >"${T_DIR}/c" && mv "${T_DIR}/c" "${T_DIR}/kc/clients.json"
  for f in a b; do
    jq -nc --arg s "${s}" --arg v "${OLD}" '{data: {client_id: ($s + "-broker"), client_secret: $v, org_slug: $s}}' \
      >"${T_DIR}/bao-${f}/${s}.json"
  done
}
tick() {
  REGION="${1:-a}" PATH="${TMP}/bin:${PATH}" \
    KC_REALM=sovereign KC_MASTER_REALM=master KC_ADDR=http://kc.test KC_ADMIN_TOKEN=t \
    APP_REG_PLATFORM_NAMESPACES="${PLATFORM_NS}" APP_REG_RELEASE_NAMESPACES="${RELEASE_NS}" APP_REG_REALM_NAMESPACES="${REALM_NS}" \
    OPENBAO_ADDR=https://bao.test OPENBAO_KV_MOUNT=openova OPENBAO_K8S_AUTH_PATH=k OPENBAO_K8S_AUTH_ROLE=r OPENBAO_TOKEN=t \
    INTERVAL_SECONDS=77 TIMEOUT_SECONDS=600 SOVEREIGN_FQDN_CM_NS=n SOVEREIGN_FQDN_CM_NAME=n \
    SOVEREIGN_FQDN_ORG_EMAIL_KEY=k SOVEREIGN_FQDN_SOVEREIGN_FQDN_KEY=k \
    KUBERNETES_SERVICE_HOST=127.0.0.1 KUBERNETES_SERVICE_PORT=1 \
    bash "${TMP}/tick.sh" >>"${T_DIR}/log" 2>&1 || true
}
of_client() { jq -r --arg c "$1-broker" '.[] | select(.clientId == $c) | .secret // empty' "${T_DIR}/kc/clients.json"; }
of_idp() { [ ! -s "${T_DIR}/kc/realm-$1.json" ] || jq -r '.identityProviders[0].config.clientSecret // empty' "${T_DIR}/kc/realm-$1.json"; }
of_store() { [ ! -s "${T_DIR}/bao-${2:-a}/$1.json" ] || jq -r '.data.client_secret // empty' "${T_DIR}/bao-${2:-a}/$1.json"; }
agree() {
  # $1 = slug, $2 = region: both ends and OpenBao hold one drawn value.
  local v; v="$(of_client "$1")"
  [[ "${v}" =~ ^[0-9a-f]{64}$ ]] || { fail "$1: the client holds no drawn secret"; return 1; }
  [ "$(of_idp "$1")" = "${v}" ] || { fail "$1: the identity provider holds another secret than the client"; return 1; }
  [ "$(of_store "$1" "${2:-a}")" = "${v}" ] || { fail "$1: OpenBao (region ${2:-a}) holds another secret than the client"; return 1; }
}
still_old() {
  [ "$(of_client "$1")" = "${OLD}" ] && [ "$(of_idp "$1")" = "${OLD}" ] || { fail "$1: one end lost the secret both shared"; return 1; }
}

# ─── cases ───────────────────────────────────────────────────────────────────
start "two Organizations get two unrelated secrets that stay the same in the next run"
orgs acme bravo; tick
if agree acme && agree bravo; then
  A="$(of_client acme)"; B="$(of_client bravo)"
  tick
  if [ "${A}" = "${B}" ]; then fail "both Organizations have one secret"
  elif [ "$(of_client acme)" != "${A}" ] || [ "$(of_client bravo)" != "${B}" ]; then fail "the next run changed a secret"
  elif [ "$(wc -l <"${T_DIR}/idp-writes")" -ne 2 ]; then fail "the next run wrote an identity provider again"
  elif agree acme && agree bravo; then ok; fi
fi

start "the same Organization on another installation gets another secret"
orgs acme; tick
if agree acme; then
  if [ "$(of_client acme)" = "${A:-}" ]; then fail "the secret follows from the Organization's name"; else ok; fi
fi

start "no secret is written to the log"
orgs acme; tick
if agree acme; then
  if grep -qF -e "$(of_client acme)" "${T_DIR}/log"; then fail "the log holds the secret"; else ok; fi
fi

start "an Organization that existed before gets a drawn secret on both ends, once"
orgs acme; existed acme; tick
if agree acme; then
  A="$(of_client acme)"; tick
  if [ "$(of_client acme)" != "${A}" ]; then fail "the next run replaced it again"
  elif [ "$(jq -r '.[0].attributes["access.token.lifespan"]' "${T_DIR}/kc/clients.json")" != 900 ]; then fail "the client lost what it had"
  elif agree acme; then ok; fi
fi

for broken in store-read store-write client-lookup client-write; do
  start "an existing Organization keeps its sign-in while ${broken} fails, and gets the new secret afterwards"
  orgs acme; existed acme; : >"${T_DIR}/fail/${broken}"; tick
  if still_old acme; then
    mv "${T_DIR}/fail/${broken}" "${T_DIR}/was"; tick
    if agree acme; then ok; fi
  fi
done

start "a drawn secret is not replaced while the client's secret cannot be read"
orgs acme; tick; A="$(of_client acme)"
: >"${T_DIR}/fail/client-secret"; tick
if [ -z "${A}" ] || [ "$(of_client acme)" != "${A}" ] || [ "$(of_store acme)" != "${A}" ]; then fail "the secret changed"; elif agree acme; then ok; fi

start "a run that stopped before the identity provider is finished by the next one"
orgs acme; existed acme; : >"${T_DIR}/fail/idp-write"; tick
A="$(of_client acme)"; mv "${T_DIR}/fail/idp-write" "${T_DIR}/was"; tick
if [ "$(of_client acme)" != "${A}" ]; then fail "the next run drew another secret"; elif agree acme; then ok; fi

start "a Keycloak that was built again gets the secret that OpenBao holds"
orgs acme; tick; A="$(of_store acme)"
echo '[]' >"${T_DIR}/kc/clients.json"; mv "${T_DIR}/kc/realm-acme.json" "${T_DIR}/was"; tick
if [ -z "${A}" ] || [ "$(of_client acme)" != "${A}" ]; then fail "the secret changed"; elif agree acme; then ok; fi

start "an identity provider that lost the secret gets it again once the broker client is deleted"
orgs acme; tick; A="$(of_store acme)"
jq -c '.identityProviders[0].config.clientSecret = "by-hand"' "${T_DIR}/kc/realm-acme.json" >"${T_DIR}/r" && mv "${T_DIR}/r" "${T_DIR}/kc/realm-acme.json"
echo '[]' >"${T_DIR}/kc/clients.json"; tick
if [ -z "${A}" ] || [ "$(of_client acme)" != "${A}" ]; then fail "the secret changed"; elif agree acme; then ok; fi

start "a client secret that a person changed in Keycloak reaches OpenBao and the identity provider"
orgs acme; tick
N="$(printf 'c%.0s' {1..64})"
jq -c --arg v "${N}" '.[0].secret = $v' "${T_DIR}/kc/clients.json" >"${T_DIR}/c" && mv "${T_DIR}/c" "${T_DIR}/kc/clients.json"; tick
if [ "$(of_client acme)" != "${N}" ]; then fail "the client lost it"; elif agree acme; then ok; fi

start "two regions with one Keycloak and an OpenBao each end with one secret, and then write nothing more"
orgs acme; existed acme; tick a; tick b
if agree acme a && agree acme b; then
  W="$(wc -l <"${T_DIR}/idp-writes")"; tick a; tick b
  if [ "$(wc -l <"${T_DIR}/idp-writes")" -ne "${W}" ]; then fail "the regions keep writing the identity provider"; else ok; fi
fi

start "when the other region's value won in Keycloak, that value is published"
orgs acme; existed acme
printf '%s' "$(printf 'b%.0s' {1..64})" >"${T_DIR}/other-region"; tick a
if [ "$(of_client acme)" != "$(printf 'b%.0s' {1..64})" ]; then fail "the stand-in did not play the other region"; elif agree acme a; then ok; fi

[ "${FAILED}" -eq 0 ] || { echo "org-broker-secret: FAILED"; exit 1; }
echo "org-broker-secret: all cases pass"
