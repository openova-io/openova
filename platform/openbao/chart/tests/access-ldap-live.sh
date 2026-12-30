#!/usr/bin/env bash
# bp-openbao — the store's part of a session of kind rdp (ACC-222), against a
# real OpenBao of the version the chart runs with the directory account library
# that spike ACC-221 ran: secrets-ldap v0.1.1 of openbao/openbao-plugins.
#
# A target of kind rdp owns library set acc.<namespace>.<target> of ldap/; the
# access controller (role access-binder) writes it and removes it, and the
# session pod (role access-session-db) checks one account of it out with ttl
# 55m. With engines.ldap the chart grants the binder one path segment below
# ldap/library/ (`ldap/library/+`) and not the glob the spike recommended,
# `ldap/library/acc.*`: a glob ends a path anywhere, so it also covers
# ldap/library/acc.<namespace>.<target>/check-out, and a check-out by the
# controller would hand it a directory password. L3 holds that reason.
#
# No directory runs here: ldap/config names a closed port. The plugin contacts
# the directory to write a set (seen: 500 "error connecting to host"), so no set
# exists, a write of a set is a create, and a check-out finds no set. A request
# the policy lets through is answered by the plugin, the same as root's answer
# to the same request; a request the policy refuses answers 403 before the
# plugin sees it. What a token holds on a path it is not sent is read from
# sys/capabilities-self. The precedent is tests/access-revoke-live.sh (dev
# server, the jwt stand-in for the Kubernetes login, the identity template
# resolved through its accessor).
#
#   L1  the default render has no line of ldap/; with engines.ldap the session
#       policy has the one line of its namespace's sets with ttl 55m, the binder
#       policy the one line ldap/library/+, and ldap/ is mounted as type ldap
#   L2  the binder passes the policy on a create of a set and deletes it, holds
#       create, delete and update on the set and deny on its check-out, and is
#       refused the check-out, the check-in, the manage check-in, the set's
#       status, a read of the set, the list of sets, a static role, ldap/config
#   L3  control: a token of the spike's line ldap/library/acc.* passes the
#       policy on a check-out (the plugin answers, as it answers root)
#   L4  the session of namespace alpha passes the policy on a check-out of an
#       alpha set with ttl 55m or with no body (then the set's ttl, which the
#       controller writes as 55m), and is refused a beta set, ttl 1h, ttl 3300,
#       a parameter besides ttl, a create of a set, a read of the set and
#       ldap/config; it holds update on its namespace's sets and their
#       check-out and nothing on another namespace's. The create is refused
#       only because no set exists here: on an existing set the same body is an
#       update, which the update it holds lets through (ttl 55m is the one
#       value it may write; docs/ledger/plan/found/ACC-222.md)
#
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>`.
# Tools: helm, yq, jq, openssl, curl, tar, sha256sum.
set -euo pipefail

chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
OPENBAO_VERSION="${OPENBAO_VERSION:-2.7.2}"
# The plugin release and both digests, as spike ACC-221 checked them.
PLUGIN_URL="https://github.com/openbao/openbao-plugins/releases/download/secrets-ldap-v0.1.1/openbao-plugin-secrets-ldap_linux_amd64_v1.tar.gz"
PLUGIN_TGZ_SHA="d8f5cdf5dd3b5ed72c342473335717dc705fa1c9801b9dcfe4e2cdeece7121f0"
PLUGIN_BIN="openbao-plugin-secrets-ldap_linux_amd64_v1"
PLUGIN_BIN_SHA="4b24d4deec624d76bd8f950dfaf6f59822de14cfb9bd344e2e7c4c492cc77789"
for t in helm yq jq openssl curl tar sha256sum; do command -v "$t" >/dev/null || { echo "FAIL: $t required"; exit 2; }; done
TMP="$(mktemp -d)"
PID=""
trap '[ -z "$PID" ] || kill "$PID" 2>/dev/null || true; rm -rf "$TMP"' EXIT
FAIL=0
pass() { echo "  ok    $1"; }
fail() { echo "  FAIL  $1"; FAIL=1; }
die() { echo "FATAL: $1"; tail -n 20 "$TMP/dev.log" 2>/dev/null || true; exit 1; }

mkdir -p "$TMP/bin" "$TMP/home" "$TMP/p" "$TMP/d" "$TMP/plugins"
if [ -n "${BAO_BIN:-}" ]; then ln -s "$BAO_BIN" "$TMP/bin/bao"; else
  url="https://github.com/openbao/openbao/releases/download/v${OPENBAO_VERSION}/openbao_${OPENBAO_VERSION}_linux_amd64.tar.gz"
  curl -sSfL --retry 3 --max-time 300 -o "$TMP/bao.tgz" "$url" || die "downloading $url failed"
  tar -xzf "$TMP/bao.tgz" -C "$TMP/bin" bao || die "the tarball holds no bao"
fi
"$TMP/bin/bao" version >/dev/null || die "bao does not run"
curl -sSfL --retry 3 --max-time 300 -o "$TMP/plugin.tgz" "$PLUGIN_URL" || die "downloading $PLUGIN_URL failed"
[ "$(sha256sum "$TMP/plugin.tgz" | cut -d' ' -f1)" = "$PLUGIN_TGZ_SHA" ] || die "the plugin tarball's digest is not $PLUGIN_TGZ_SHA"
tar -xzf "$TMP/plugin.tgz" -C "$TMP/plugins" "$PLUGIN_BIN" || die "the plugin tarball holds no $PLUGIN_BIN"
[ "$(sha256sum "$TMP/plugins/$PLUGIN_BIN" | cut -d' ' -f1)" = "$PLUGIN_BIN_SHA" ] || die "the plugin's digest is not $PLUGIN_BIN_SHA"
chmod 755 "$TMP/plugins/$PLUGIN_BIN"

if ! ls "$chart_dir"/charts/*.tgz >/dev/null 2>&1; then
  had_lock=0; [ ! -e "$chart_dir/Chart.lock" ] || had_lock=1
  helm dependency build "$chart_dir" >/dev/null || die "helm dependency build failed"
  [ "$had_lock" = 1 ] || rm -f "$chart_dir/Chart.lock"
fi
render() {  # $1 output, then helm flags: the desired state's ConfigMap
  local o="$1"; shift
  helm template openbao "$chart_dir" --namespace openbao "$@" \
    | yq 'select(.kind == "ConfigMap" and .metadata.name == "openbao-config-desired")' > "$o"
}
key() { K="$2" yq '.data[strenv(K)] // ""' "$1"; }  # $1 render, $2 key -> the value or nothing
render "$TMP/default.yaml"
render "$TMP/desired.yaml" --set engines.ldap.type=ldap
for k in sys.policies.acl.access-session.json sys.policies.acl.access-binder.json sys.mounts.ldap.json \
  auth.kubernetes.role.access-session-db.json auth.kubernetes.role.access-binder.json; do
  key "$TMP/desired.yaml" "$k" > "$TMP/p/$k"
  jq -e . "$TMP/p/$k" >/dev/null 2>&1 || die "the desired state with engines.ldap has no $k"
done

NS='{{identity.entity.aliases.AUTH_ACCESSOR_KUBERNETES.metadata.service_account_namespace}}'
echo "[bp-openbao] L1: the rendered lines of ldap/"
d=""
for k in sys.policies.acl.access-session.json sys.policies.acl.access-binder.json; do
  [ "$(key "$TMP/default.yaml" "$k" | jq -r .policy | grep -c -F 'ldap/' || true)" = 0 ] || d="$d $k"
done
[ -z "$(key "$TMP/default.yaml" sys.mounts.ldap.json)" ] || d="$d sys.mounts.ldap.json"
[ -z "$d" ] && pass "the default render has no line of ldap/" || fail "the default render carries ldap/ in:$d"
want="$(printf 'path "ldap/library/acc.%s.*" {\n  capabilities = ["update"]\n  allowed_parameters = {\n    "ttl" = ["55m"]\n  }\n}' "$NS")"
got="$(jq -r .policy "$TMP/p/sys.policies.acl.access-session.json" | grep -A5 -F 'ldap/' || true)"
[ "$got" = "$want" ] && pass "access-session: its namespace's sets, update, ttl 55m only" || fail "access-session's ldap/ lines: $got"
got="$(jq -r .policy "$TMP/p/sys.policies.acl.access-binder.json" | grep -A2 -F 'ldap/' || true)"
[ "$got" = "$(printf 'path "ldap/library/+" {\n  capabilities = ["create", "update", "delete"]\n}')" ] \
  && pass "access-binder: the one line ldap/library/+" || fail "access-binder's ldap/ lines: $got"
[ "$(jq -c . "$TMP/p/sys.mounts.ldap.json")" = '{"type":"ldap"}' ] && pass "ldap/ is mounted as type ldap" || fail "the mount: $(cat "$TMP/p/sys.mounts.ldap.json")"

open() { (exec 3<>"/dev/tcp/127.0.0.1/$1") 2>/dev/null; }
for _ in $(seq 40); do P=$(( 20000 + RANDOM % 30000 )); open "$P" || open "$((P + 1))" || break; done
for _ in $(seq 40); do Q=$(( 20000 + RANDOM % 30000 )); [ "$Q" = "$P" ] || [ "$Q" = "$((P + 1))" ] || open "$Q" || break; done
U="http://127.0.0.1:$P"
HOME="$TMP/home" "$TMP/bin/bao" server -dev -dev-root-token-id=root -dev-listen-address="127.0.0.1:$P" \
  -dev-plugin-dir="$TMP/plugins" > "$TMP/dev.log" 2>&1 & PID=$!
for _ in $(seq 120); do curl -s -o /dev/null --max-time 5 "$U/v1/sys/health" && break; sleep 0.5; done
curl -s -o /dev/null --max-time 5 "$U/v1/sys/health" || die "the dev server did not come up"

# call <token> <method> <path> [body]: prints the status; the answer is in $TMP/out.
call() {
  local a=(); [ -z "${4:-}" ] || a=(-d "$4")
  curl -s -o "$TMP/out" -w '%{http_code}' -X "$2" -H "X-Vault-Token: $1" "${a[@]}" "$U/v1/$3"
}
root() { local c; c="$(call root "$@")"; case "$c" in 2*) ;; *) die "$2 $c: $(cat "$TMP/out")";; esac; }

root PUT sys/plugins/catalog/secret/ldap "{\"sha256\":\"$PLUGIN_BIN_SHA\",\"command\":\"$PLUGIN_BIN\"}"
root POST sys/mounts/ldap "$(jq -c . "$TMP/p/sys.mounts.ldap.json")"
root POST ldap/config "{\"url\":\"ldap://127.0.0.1:$Q\",\"binddn\":\"cn=binder,dc=live,dc=test\",\"bindpass\":\"live-test-bind\",\"userdn\":\"dc=live,dc=test\"}"

openssl genrsa -out "$TMP/jwt.key" 2048 2>/dev/null
openssl rsa -in "$TMP/jwt.key" -pubout -out "$TMP/jwt.pub" 2>/dev/null
AUD="$(jq -r .audience "$TMP/p/auth.kubernetes.role.access-session-db.json")"
b64() { openssl base64 -A | tr '+/' '-_' | tr -d '='; }
mint() {  # $1 namespace $2 service account
  local now h p s
  now="$(date +%s)"
  h="$(printf '{"alg":"RS256","typ":"JWT"}' | b64)"
  p="$(printf '{"iss":"live-test","sub":"system:serviceaccount:%s:%s","aud":"%s","iat":%s,"nbf":%s,"exp":%s,"kubernetes.io":{"namespace":"%s","sa":"%s"}}' \
    "$1" "$2" "$AUD" "$now" "$((now - 5))" "$((now + 900))" "$1" "$2" | b64)"
  s="$(printf '%s.%s' "$h" "$p" | openssl dgst -sha256 -sign "$TMP/jwt.key" -binary | b64)"
  printf '%s.%s.%s' "$h" "$p" "$s"
}
root POST sys/auth/login-jwt '{"type":"jwt"}'
root POST auth/login-jwt/config "$(jq -n --rawfile k "$TMP/jwt.pub" '{jwt_validation_pubkeys: [$k], bound_issuer: "live-test"}')"
root GET sys/auth
ACC="$(jq -r '.data["login-jwt/"].accessor' "$TMP/out")"
[ -n "$ACC" ] && [ "$ACC" != null ] || die "login-jwt has no accessor"
for x in access-session access-binder; do
  root PUT "sys/policies/acl/$x" "$(jq -c --arg a "$ACC" '{policy: (.policy | gsub("AUTH_ACCESSOR_KUBERNETES"; $a))}' "$TMP/p/sys.policies.acl.$x.json")"
done
standin() {  # $1 rendered role file: the role on login-jwt
  jq -c '{role_type: "jwt", user_claim: "sub", bound_audiences: [.audience], token_policies: .policies,
    token_ttl: .ttl, token_max_ttl: .max_ttl, bound_claims_type: "glob",
    bound_claims: {"/kubernetes.io/sa": .bound_service_account_names, "/kubernetes.io/namespace": .bound_service_account_namespaces},
    claim_mappings: {"/kubernetes.io/namespace": "service_account_namespace", "/kubernetes.io/sa": "service_account_name"}}' "$1"
}
root POST auth/login-jwt/role/access-session-db "$(standin "$TMP/p/auth.kubernetes.role.access-session-db.json")"
root POST auth/login-jwt/role/access-binder "$(standin "$TMP/p/auth.kubernetes.role.access-binder.json")"
login() {  # $1 role $2 namespace $3 service account -> the token
  curl -s -X POST -d "{\"role\":\"$1\",\"jwt\":\"$(mint "$2" "$3")\"}" "$U/v1/auth/login-jwt/login" | jq -r .auth.client_token
}
S="$(login access-session-db alpha access-session)"
B="$(login access-binder guacamole access-controller)"
[ "${#S}" -gt 8 ] && [ "${#B}" -gt 8 ] || die "a login failed: $S $B"
root PUT sys/policies/acl/spike-binder '{"policy":"path \"ldap/library/acc.*\" { capabilities = [\"create\", \"update\", \"delete\"] }"}'
root POST auth/token/create '{"policies":["spike-binder"],"no_default_policy":true,"ttl":"15m"}'
X="$(jq -r .auth.client_token "$TMP/out")"

SET='{"service_account_names":["desk-1","desk-2"],"ttl":"55m","max_ttl":"55m","disable_check_in_enforcement":false}'
OUT='PUT ldap/library/acc.alpha.desk/check-out {"ttl":"55m"}'
same() {  # $1 token, then method path body: "<code> <root's code>" of the one request
  local t="$1" c r; shift
  c="$(call "$t" "$@")"; r="$(call root "$@")"; echo "$c $r"
}
caps() {  # $1 token, then paths: the capabilities on each, in order, or the status
  local t="$1" c; shift
  c="$(call "$t" POST sys/capabilities-self "$(jq -cn '{paths: $ARGS.positional}' --args "$@")")"
  if [ "$c" = 200 ]; then jq -c '[$ARGS.positional[] as $p | .data[$p]]' --args "$@" < "$TMP/out"; else echo "$c"; fi
}

echo "[bp-openbao] L2: the binder writes and removes a set, and nothing more"
read -r c r <<<"$(same "$B" POST ldap/library/acc.alpha.desk "$SET")"
[ "$c" != 403 ] && [ "$c" = "$r" ] && pass "create of acc.alpha.desk: the policy lets it through ($c, as root's)" || fail "the binder's create: $c, root $r"
c="$(call "$B" DELETE ldap/library/acc.alpha.desk)"
[ "$c" = 204 ] && pass "delete of acc.alpha.desk: 204" || fail "the binder's delete answered $c"
for x in "$OUT" 'PUT ldap/library/acc.alpha.desk/check-in {}' 'PUT ldap/library/manage/acc.alpha.desk/check-in {}' \
  'GET ldap/library/acc.alpha.desk/status' 'GET ldap/library/acc.alpha.desk' 'LIST ldap/library' \
  'POST ldap/static-role/desk-1 {"username":"desk-1","rotation_period":"1h"}' 'POST ldap/config {"url":"ldap://elsewhere"}'; do
  read -r meth path body <<<"$x"
  c="$(call "$B" "$meth" "$path" "$body")"
  [ "$c" = 403 ] && pass "$meth $path: 403" || fail "$meth $path answered $c"
done
m="$(caps "$B" ldap/library/acc.alpha.desk/check-out ldap/library/acc.alpha.desk ldap/library/acc.beta.desk)"
[ "$m" = '[["deny"],["create","delete","update"],["create","delete","update"]]' ] \
  && pass "the binder holds deny on a check-out and create, delete and update on a set of any namespace" || fail "the binder's capabilities: $m"

echo "[bp-openbao] L3: control, the spike's line ldap/library/acc.*"
read -r meth path body <<<"$OUT"
read -r c r <<<"$(same "$X" "$meth" "$path" "$body")"
[ "$c" != 403 ] && [ "$c" = "$r" ] && pass "a token of ldap/library/acc.* passes the policy on check-out ($c, as root's)" || fail "the spike's line on check-out: $c, root $r"

echo "[bp-openbao] L4: the session of alpha checks out of its namespace's sets only"
read -r c r <<<"$(same "$S" "$meth" "$path" "$body")"
[ "$c" != 403 ] && [ "$c" = "$r" ] && pass "check-out of acc.alpha.desk, ttl 55m: the policy lets it through ($c, as root's)" || fail "the session's check-out: $c, root $r"
read -r c r <<<"$(same "$S" "$meth" "$path")"
[ "$c" != 403 ] && [ "$c" = "$r" ] && pass "check-out of acc.alpha.desk with no body: the policy lets it through ($c, as root's)" || fail "the session's check-out with no body: $c, root $r"
# The POST of acc.alpha.desk is a create, since no set exists here; on an existing set it is an update and passes.
for x in 'PUT ldap/library/acc.beta.desk/check-out {"ttl":"55m"}' 'PUT ldap/library/acc.alpha.desk/check-out {"ttl":"1h"}' \
  'PUT ldap/library/acc.alpha.desk/check-out {"ttl":3300}' 'PUT ldap/library/acc.alpha.desk/check-out {"ttl":"55m","service_account_names":["desk-1"]}' \
  'POST ldap/library/acc.alpha.desk {"ttl":"55m"}' 'GET ldap/library/acc.alpha.desk' 'POST ldap/config {"url":"ldap://elsewhere"}'; do
  read -r meth path body <<<"$x"
  c="$(call "$S" "$meth" "$path" "$body")"
  [ "$c" = 403 ] && pass "$meth $path $body: 403" || fail "$meth $path $body answered $c"
done
m="$(caps "$S" ldap/library/acc.alpha.desk/check-out ldap/library/acc.alpha.desk ldap/library/acc.beta.desk/check-out ldap/library/acc.beta.desk)"
[ "$m" = '[["update"],["update"],["deny"],["deny"]]' ] \
  && pass "the session holds update on its namespace's set and check-out, and nothing on beta's" || fail "the session's capabilities: $m"

if [ "$FAIL" -ne 0 ]; then echo "FAIL: bp-openbao access ldap (live)"; exit 1; fi
echo "PASS: bp-openbao access ldap (live) — the binder writes and removes the sets and cannot check out; a session checks out of its namespace's sets with ttl 55m only"
