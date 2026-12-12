#!/usr/bin/env bash
# bp-openbao — the OpenBao objects of the access plane (ACC-105, ADR-0033),
# in the desired state of the reconciler (ConfigMap openbao-config-desired).
#
#   A1  policies, word for word: access-session (update on
#       pki/issue/access-exec-self and, ACC-131, on ssh/issue/acc.<the
#       caller's own namespace>.*), access-session-platform (update on
#       pki/issue/access-exec), access-binder (update on
#       transit/sign/access-recordings and transit/verify/access-recordings,
#       ACC-132, update on auth/token/lookup-accessor and
#       auth/token/revoke-accessor and no other token path, and, ACC-131, create, update and delete on ssh/roles/acc.*); none of
#       them names sys/, and no other ssh/ path.
#   A2  auth roles of kubernetes/, payloads exactly: access-session (service
#       account access-session, any namespace, policies workload and
#       access-session), access-session-platform (access-session of
#       guacamole, policy access-session-platform), both 5m and at most 10m;
#       ACC-132, access-session-db (the account and policies of
#       access-session, 55m and at most 55m: a session of kind database lasts
#       at most 55 minutes and its database user dies with the token, which
#       the controller revokes at the close by its accessor);
#       access-binder (access-controller of guacamole only, policy
#       access-binder, 15m and at most 1h); each takes only a token for
#       audience openbao.
#   A3  roles access-exec and access-exec-self of pki/ in the primary and the
#       secondary region: client certificates only, EC P-256, 5m and at most
#       10m, never stored, any name, URI names urn:openova:access:exec:*;
#       access-exec-self only with the namespace of the caller's service
#       account (the identity template, AUTH_ACCESSOR_KUBERNETES for the
#       reconciler to fill in).
#   A4  transit key access-recordings: ed25519, not exportable.
#   A5  the ops that name access, once each and in order: the three policies,
#       the transit key, the two PKI roles, the four auth roles; pki/ and
#       transit/ are mounted before their objects; the reconciler's grant
#       covers the PKI roles and the transit key it writes.
#   A6  chart defaults (pki off): policies and auth roles, no PKI role of the
#       access plane; transit off: no transit key.
#   A7  the SSH authority off (engines.ssh absent): the three policies name no
#       ssh/ path, the rest of each word for word.
#
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>` under the yq of
# the release (v4.44.3); only plain selections and index access are used.
set -euo pipefail

chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
FAIL=0
fail() { echo "  FAIL  $1"; FAIL=1; }
pass() { echo "  ok    $1"; }
if ! ls "$chart_dir"/charts/*.tgz >/dev/null 2>&1; then
  had_lock=0; [ ! -e "$chart_dir/Chart.lock" ] || had_lock=1
  helm dependency build "$chart_dir" >/dev/null
  [ "$had_lock" = 1 ] || rm -f "$chart_dir/Chart.lock"
fi

# render <label> <helm flags>...: <label>.yaml, the manifest and each payload of openbao-config-desired.
render() {
  local d="$tmp/$1" k
  shift
  mkdir -p "$d/p"
  helm template openbao "$chart_dir" --namespace openbao "$@" > "$d/render.yaml"
  yq 'select(.kind == "ConfigMap" and .metadata.name == "openbao-config-desired")' "$d/render.yaml" > "$d/desired.yaml"
  yq '.data.manifest' "$d/desired.yaml" > "$d/manifest"
  while read -r k; do
    K="$k" yq '.data[strenv(K)]' "$d/desired.yaml" > "$d/p/$k"
  done < <(yq '.data | keys | .[]' "$d/desired.yaml")
}
# same <label> <file> <expected JSON>: the payload equals the expected value, key order aside.
same() {
  local got want
  got="$(jq -S -c . "$2" 2>/dev/null || echo "<no payload>")"
  want="$(jq -S -c . <<<"$3")"
  if [ "$got" = "$want" ]; then pass "$1"; else fail "$1: got $got, want $want"; fi
}
policy_of() { jq -j .policy "$1/p/sys.policies.acl.$2.json" 2>/dev/null || echo "<no policy $2>"; }
line_of() { grep -nxF "$2" "$1/manifest" | cut -d: -f1 || true; }
before() {
  local a b
  a="$(line_of "$1" "$2")"; b="$(line_of "$1" "$3")"
  if [ -n "$a" ] && [ -n "$b" ] && [ "$a" -lt "$b" ]; then pass "$4"; else fail "$4: '$2' at line ${a:-none}, '$3' at line ${b:-none}"; fi
}

render primary --set pki.enabled=true --set pki.regionRole=primary
render secondary --set pki.enabled=true --set pki.regionRole=secondary
render defaults
render notransit --set engines.transit=null
render nossh --set engines.ssh=null

P_SESSION_BASE='path "pki/issue/access-exec-self" {
  capabilities = ["update"]
}'
P_SESSION="$P_SESSION_BASE"'
path "ssh/issue/acc.{{identity.entity.aliases.AUTH_ACCESSOR_KUBERNETES.metadata.service_account_namespace}}.*" {
  capabilities = ["update"]
}'
P_PLATFORM='path "pki/issue/access-exec" {
  capabilities = ["update"]
}'
P_BINDER_BASE='path "transit/sign/access-recordings" {
  capabilities = ["update"]
}
path "transit/verify/access-recordings" {
  capabilities = ["update"]
}
path "auth/token/revoke-accessor" {
  capabilities = ["update"]
}
path "auth/token/lookup-accessor" {
  capabilities = ["update"]
}'
P_BINDER="$P_BINDER_BASE"'
path "ssh/roles/acc.*" {
  capabilities = ["create", "update", "delete"]
}'
R_SESSION='{"bound_service_account_names":["access-session"],"bound_service_account_namespaces":["*"],"policies":["workload","access-session"],"ttl":"5m","max_ttl":"10m","audience":"openbao"}'
R_SESSION_DB='{"bound_service_account_names":["access-session"],"bound_service_account_namespaces":["*"],"policies":["workload","access-session"],"ttl":"55m","max_ttl":"55m","audience":"openbao"}'
R_PLATFORM='{"bound_service_account_names":["access-session"],"bound_service_account_namespaces":["guacamole"],"policies":["access-session-platform"],"ttl":"5m","max_ttl":"10m","audience":"openbao"}'
R_BINDER='{"bound_service_account_names":["access-controller"],"bound_service_account_namespaces":["guacamole"],"policies":["access-binder"],"ttl":"15m","max_ttl":"1h","audience":"openbao"}'
EXEC='"allow_any_name":true,"enforce_hostnames":false,"client_flag":true,"server_flag":false,"key_type":"ec","key_bits":256,"ttl":"5m","max_ttl":"10m","no_store":true'
K_EXEC="{$EXEC,\"allowed_uri_sans\":[\"urn:openova:access:exec:*\"]}"
K_SELF="{$EXEC,\"allowed_uri_sans_template\":true,\"allowed_uri_sans\":[\"urn:openova:access:exec:{{identity.entity.aliases.AUTH_ACCESSOR_KUBERNETES.metadata.service_account_namespace}}:*\"]}"
ORDER='write sys/policies/acl/access-session
write sys/policies/acl/access-session-platform
write sys/policies/acl/access-binder
write transit/keys/access-recordings
write pki/roles/access-exec
write pki/roles/access-exec-self
write auth/kubernetes/role/access-session
write auth/kubernetes/role/access-session-db
write auth/kubernetes/role/access-session-platform
write auth/kubernetes/role/access-binder'

echo "[bp-openbao] A1: the three policies of the access plane"
d="$tmp/primary"
for pair in "access-session:$P_SESSION" "access-session-platform:$P_PLATFORM" "access-binder:$P_BINDER"; do
  name="${pair%%:*}"; want="${pair#*:}"
  got="$(policy_of "$d" "$name")"
  [ "$got" = "$want" ] && pass "policy $name, word for word" || fail "policy $name is: $got"
  n="$(grep -cE 'sys/' <<<"$got" || true)"
  [ "$n" = 0 ] && pass "policy $name names no sys/ path" || fail "policy $name has $n lines on sys/"
done

echo "[bp-openbao] A2: the four auth roles"
same "role access-session" "$d/p/auth.kubernetes.role.access-session.json" "$R_SESSION"
same "role access-session-db: 55 minutes at most, the longest session of kind database" "$d/p/auth.kubernetes.role.access-session-db.json" "$R_SESSION_DB"
same "role access-session-platform" "$d/p/auth.kubernetes.role.access-session-platform.json" "$R_PLATFORM"
same "role access-binder: access-controller of guacamole alone" "$d/p/auth.kubernetes.role.access-binder.json" "$R_BINDER"

echo "[bp-openbao] A3: the two PKI roles, primary and secondary"
for r in primary secondary; do
  same "$r: role access-exec of pki/" "$tmp/$r/p/pki.roles.access-exec.json" "$K_EXEC"
  same "$r: role access-exec-self of pki/" "$tmp/$r/p/pki.roles.access-exec-self.json" "$K_SELF"
done

echo "[bp-openbao] A4: the transit key"
same "transit key access-recordings" "$d/p/transit.keys.access-recordings.json" '{"type":"ed25519","exportable":false}'

echo "[bp-openbao] A5: order, once each, the reconciler's grant"
for r in primary secondary; do
  got="$(grep -F access "$tmp/$r/manifest" || true)"
  [ "$got" = "$ORDER" ] && pass "$r: the ten ops of the access plane, once each, in order" || fail "$r: the ops naming access are: $(tr '\n' ';' <<<"$got")"
  before "$tmp/$r" "secrets-mount sys/mounts/pki" "write pki/roles/access-exec" "$r: pki/ is mounted before role access-exec"
  before "$tmp/$r" "secrets-mount sys/mounts/transit" "write transit/keys/access-recordings" "$r: transit/ is mounted before key access-recordings"
done
admin="$(policy_of "$d" openbao-config-admin)"
for line in 'path "pki/roles/*" { capabilities = ["create", "update", "read"] }' 'path "transit/keys/*" { capabilities = ["create", "update", "read"] }'; do
  grep -qxF "$line" <<<"$admin" && pass "the reconciler's grant holds: $line" || fail "the reconciler's grant lacks: $line"
done

echo "[bp-openbao] A6: PKI off, transit off"
d="$tmp/defaults"
n="$(grep -cF 'pki/roles/access-' "$d/manifest" || true)"
got="$(grep -F access "$d/manifest" | grep -vF pki/roles/ || true)"
[ "$n" = 0 ] && [ "$got" = "$(grep -vF pki/roles/ <<<"$ORDER")" ] && pass "chart defaults: the policies, the key and the auth roles, no PKI role" \
  || fail "chart defaults: $n PKI roles of the access plane; ops: $(tr '\n' ';' <<<"$got")"
n="$(grep -cF 'transit/keys/access-recordings' "$tmp/notransit/manifest" || true)"
m="$(grep -cF 'write auth/kubernetes/role/access-binder' "$tmp/notransit/manifest" || true)"
[ "$n" = 0 ] && [ "$m" = 1 ] && pass "transit off: no key access-recordings, role access-binder stays" || fail "transit off: $n key ops, $m role ops"

echo "[bp-openbao] A7: the SSH authority off"
d="$tmp/nossh"
for pair in "access-session:$P_SESSION_BASE" "access-session-platform:$P_PLATFORM" "access-binder:$P_BINDER_BASE"; do
  name="${pair%%:*}"; want="${pair#*:}"
  got="$(policy_of "$d" "$name")"
  [ "$got" = "$want" ] && pass "SSH off: policy $name, word for word, no ssh/ path" || fail "SSH off: policy $name is: $got"
done

if [ "$FAIL" -ne 0 ]; then echo "FAIL: bp-openbao access plane"; exit 1; fi
echo "PASS: bp-openbao access plane — three policies (with the SSH lines of ACC-131 when the SSH authority is on), four auth roles (access-session-db of ACC-132), two PKI roles and the transit key of ACC-105"
