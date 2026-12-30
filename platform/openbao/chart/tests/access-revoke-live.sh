#!/usr/bin/env bash
# bp-openbao — the store's part of the end of a session's database user
# (ACC-132), against a real OpenBao of the version the chart runs.
#
# A session of kind database logs in as role access-session-db; the database
# engine's lease of the session's dynamic user belongs to that login token. At
# the close the controller (core/controllers/access) looks the reported
# accessor up, accepts it only as a login of access-session-db by service
# account access-session of the session pod's namespace, and revokes it.
# OpenBao revokes a token's leases with the token (RevokeByToken of
# vault/expiration.go, v2.7.2); for the dynamic user's lease the database engine
# then runs the binder's revocation statements (r1 and r2 of
# platform/secrets-lib/chart/templates/_db-binder.tpl), which the images job's
# TestImagesTogether runs on a real PostgreSQL. Here a PKI certificate issued
# by the session token with generate_lease stands for that lease.
#
# The precedent is platform/secrets-lib/chart/tests/birth-live.sh: a
# `bao server -dev` (BAO_BIN, else the release tarball), a free port, and a jwt
# login (login-jwt) standing for the Kubernetes TokenReview, with the service
# account and namespace mapped into the token's metadata as the Kubernetes
# method puts them (meta.service_account_name, meta.service_account_namespace).
# The Kubernetes method also writes meta.role (builtin/credential/kubernetes
# path_login.go of v2.7.2); the jwt stand-in cannot, so the controller's check
# of the role is its unit test's (TestSessionClose_RevokesOnlyItsOwnLogin).
#
#   V1  the rendered policy access-binder: lookup-accessor of the session's
#       accessor gives its service account and namespace and never the token
#       (data.id empty); an unknown accessor answers 400
#   V2  the binder holds no other right on the token or its lease: lookup and
#       revoke by token, create, sys/leases revoke and revoke-prefix answer 403
#   V3  the rendered role access-session-db: the token lives at most 55
#       minutes, the longest session of kind database
#   V4  revoke-accessor ends the token (lookup-self answers 403) and its lease
#       (sys/leases/lookup answers 400, the certificate is revoked)
#   V5  another session's login (namespace beta) and its lease are untouched
#
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>`.
# Tools: helm, yq, jq, openssl, curl, tar.
set -euo pipefail

chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
OPENBAO_VERSION="${OPENBAO_VERSION:-2.7.2}"
for t in helm yq jq openssl curl tar; do command -v "$t" >/dev/null || { echo "FAIL: $t required"; exit 2; }; done
TMP="$(mktemp -d)"
PID=""
trap '[ -z "$PID" ] || kill "$PID" 2>/dev/null || true; rm -rf "$TMP"' EXIT
FAIL=0
pass() { echo "  ok    $1"; }
fail() { echo "  FAIL  $1"; FAIL=1; }
die() { echo "FATAL: $1"; tail -n 20 "$TMP/dev.log" 2>/dev/null || true; exit 1; }

mkdir -p "$TMP/bin" "$TMP/home" "$TMP/p"
if [ -n "${BAO_BIN:-}" ]; then ln -s "$BAO_BIN" "$TMP/bin/bao"; else
  url="https://github.com/openbao/openbao/releases/download/v${OPENBAO_VERSION}/openbao_${OPENBAO_VERSION}_linux_amd64.tar.gz"
  curl -sSfL --retry 3 --max-time 300 -o "$TMP/bao.tgz" "$url" || die "downloading $url failed"
  tar -xzf "$TMP/bao.tgz" -C "$TMP/bin" bao || die "the tarball holds no bao"
fi
"$TMP/bin/bao" version >/dev/null || die "bao does not run"

# The rendered desired state (chart defaults): the policy and the two roles.
if ! ls "$chart_dir"/charts/*.tgz >/dev/null 2>&1; then
  had_lock=0; [ ! -e "$chart_dir/Chart.lock" ] || had_lock=1
  helm dependency build "$chart_dir" >/dev/null || die "helm dependency build failed"
  [ "$had_lock" = 1 ] || rm -f "$chart_dir/Chart.lock"
fi
helm template openbao "$chart_dir" --namespace openbao \
  | yq 'select(.kind == "ConfigMap" and .metadata.name == "openbao-config-desired")' > "$TMP/desired.yaml"
for k in sys.policies.acl.access-binder.json auth.kubernetes.role.access-session-db.json auth.kubernetes.role.access-binder.json; do
  K="$k" yq '.data[strenv(K)]' "$TMP/desired.yaml" > "$TMP/p/$k"
  jq -e . "$TMP/p/$k" >/dev/null 2>&1 || die "the desired state has no $k"
done

open() { (exec 3<>"/dev/tcp/127.0.0.1/$1") 2>/dev/null; }
for _ in $(seq 40); do P=$(( 20000 + RANDOM % 30000 )); open "$P" || open "$((P + 1))" || break; done
U="http://127.0.0.1:$P"
HOME="$TMP/home" "$TMP/bin/bao" server -dev -dev-root-token-id=root -dev-listen-address="127.0.0.1:$P" > "$TMP/dev.log" 2>&1 & PID=$!
for _ in $(seq 120); do curl -s -o /dev/null --max-time 5 "$U/v1/sys/health" && break; sleep 0.5; done
curl -s -o /dev/null --max-time 5 "$U/v1/sys/health" || die "the dev server did not come up"

# call <token> <method> <path> [body]: prints the status; the answer is in $TMP/out.
call() {
  local a=(); [ -z "${4:-}" ] || a=(-d "$4")
  curl -s -o "$TMP/out" -w '%{http_code}' -X "$2" -H "X-Vault-Token: $1" "${a[@]}" "$U/v1/$3"
}
root() { local c; c="$(call root "$@")"; case "$c" in 2*) ;; *) die "$2 $c: $(cat "$TMP/out")";; esac; }

# The login stand-in, as in birth-live.sh.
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
root PUT sys/policies/acl/access-binder "$(jq -c '{policy: .policy}' "$TMP/p/sys.policies.acl.access-binder.json")"
root PUT sys/policies/acl/db-lease '{"policy":"path \"pki/issue/db-lease\" { capabilities = [\"update\"] }"}'
standin() {  # $1 rendered role file, $2 extra policy: the role on login-jwt
  jq -c --arg x "$2" '{role_type: "jwt", user_claim: "sub", bound_audiences: [.audience], token_policies: (.policies + [$x] | map(select(. != ""))),
    token_ttl: .ttl, token_max_ttl: .max_ttl, bound_claims_type: "glob",
    bound_claims: {"/kubernetes.io/sa": .bound_service_account_names, "/kubernetes.io/namespace": .bound_service_account_namespaces},
    claim_mappings: {"/kubernetes.io/namespace": "service_account_namespace", "/kubernetes.io/sa": "service_account_name"}}' "$1"
}
root POST auth/login-jwt/role/access-session-db "$(standin "$TMP/p/auth.kubernetes.role.access-session-db.json" db-lease)"
root POST auth/login-jwt/role/access-binder "$(standin "$TMP/p/auth.kubernetes.role.access-binder.json" "")"
root POST sys/mounts/pki '{"type":"pki"}'
root POST pki/root/generate/internal '{"common_name":"live-test","ttl":"24h"}'
root POST pki/roles/db-lease '{"allow_any_name":true,"generate_lease":true,"key_type":"ec","key_bits":256,"ttl":"55m"}'

login() {  # $1 role $2 namespace $3 service account -> "<token> <accessor>"
  curl -s -X POST -d "{\"role\":\"$1\",\"jwt\":\"$(mint "$2" "$3")\"}" "$U/v1/auth/login-jwt/login" | jq -r '"\(.auth.client_token) \(.auth.accessor)"'
}
read -r S1 A1 <<<"$(login access-session-db alpha access-session)"
read -r S2 A2 <<<"$(login access-session-db beta access-session)"
read -r B _ <<<"$(login access-binder guacamole access-controller)"
[ "${#S1}" -gt 8 ] && [ "${#S2}" -gt 8 ] && [ "${#B}" -gt 8 ] || die "a login failed: $S1 $S2 $B"
issue() {  # $1 token -> "<lease> <serial>"
  [ "$(call "$1" POST pki/issue/db-lease '{"common_name":"v-session"}')" = 200 ] || die "issue: $(cat "$TMP/out")"
  jq -r '"\(.lease_id) \(.data.serial_number)"' "$TMP/out"
}
read -r L1 N1 <<<"$(issue "$S1")"
read -r L2 N2 <<<"$(issue "$S2")"
[ -n "$L1" ] && [ "$L1" != null ] || die "the certificate has no lease"

echo "[bp-openbao] V1: lookup-accessor by the binder"
c="$(call "$B" POST auth/token/lookup-accessor "{\"accessor\":\"$A1\"}")"
m="$(jq -c '[.data.meta.service_account_name, .data.meta.service_account_namespace, .data.id]' "$TMP/out")"
[ "$c" = 200 ] && [ "$m" = '["access-session","alpha",""]' ] && pass "the accessor names access-session of alpha, never the token" || fail "lookup-accessor: $c $m"
c="$(call "$B" POST auth/token/lookup-accessor '{"accessor":"no-such-accessor"}')"
[ "$c" = 400 ] && pass "an unknown accessor answers 400" || fail "an unknown accessor answered $c"

echo "[bp-openbao] V2: no other right of the binder"
for x in "POST auth/token/lookup {\"token\":\"$S1\"}" "POST auth/token/revoke {\"token\":\"$S1\"}" "POST auth/token/create {}" \
  "PUT sys/leases/revoke {\"lease_id\":\"$L1\"}" "PUT sys/leases/revoke-prefix/pki {}"; do
  read -r meth path body <<<"$x"
  c="$(call "$B" "$meth" "$path" "$body")"
  [ "$c" = 403 ] && pass "$meth $path: 403" || fail "$meth $path answered $c"
done

echo "[bp-openbao] V3: the login's lifetime"
call "$B" POST auth/token/lookup-accessor "{\"accessor\":\"$A1\"}" >/dev/null
t="$(jq -r .data.creation_ttl "$TMP/out")"
[ "$t" -gt 0 ] && [ "$t" -le 3300 ] && pass "the session's login lives $t s, at most 55 minutes" || fail "the session's login lives $t s"

echo "[bp-openbao] V4: revoke-accessor ends the token and its lease"
c="$(call "$B" POST auth/token/revoke-accessor "{\"accessor\":\"$A1\"}")"
case "$c" in 2*) pass "revoke-accessor: $c";; *) fail "revoke-accessor answered $c: $(cat "$TMP/out")";; esac
for _ in $(seq 40); do [ "$(call root PUT sys/leases/lookup "{\"lease_id\":\"$L1\"}")" = 400 ] && break; sleep 0.25; done
[ "$(call "$S1" GET auth/token/lookup-self)" = 403 ] && pass "the session's token is gone" || fail "the session's token still answers"
[ "$(call root PUT sys/leases/lookup "{\"lease_id\":\"$L1\"}")" = 400 ] && pass "its lease is gone" || fail "its lease $L1 remains"
root GET "pki/cert/$N1"
[ "$(jq -r .data.revocation_time "$TMP/out")" -gt 0 ] && pass "the certificate of the lease is revoked" || fail "the certificate $N1 is not revoked"

echo "[bp-openbao] V5: another session untouched"
[ "$(call "$S2" GET auth/token/lookup-self)" = 200 ] && [ "$(call root PUT sys/leases/lookup "{\"lease_id\":\"$L2\"}")" = 200 ] \
  && root GET "pki/cert/$N2" && [ "$(jq -r .data.revocation_time "$TMP/out")" = 0 ] \
  && pass "the session of beta, its lease and its certificate stand" || fail "the session of beta was touched"
[ "$A2" != "$A1" ] || fail "two logins share an accessor"

if [ "$FAIL" -ne 0 ]; then echo "FAIL: bp-openbao access revoke (live)"; exit 1; fi
echo "PASS: bp-openbao access revoke (live) — the binder looks the accessor up and revokes it; the token and its lease end, another session's stand"
