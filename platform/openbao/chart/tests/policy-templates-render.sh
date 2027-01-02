#!/usr/bin/env bash
# bp-openbao — mounts, templated policies and generic roles (SEC-190).
#
# The configuration reconciler's desired state (ConfigMap
# openbao-config-desired, templates/_config.tpl) carries, besides what it
# carried before:
#
#   T1  one secrets-mount op per entry of `engines`: db/ (database, SEC-290),
#       mounted/ (kv version 2), ssh/ (SEC-310) and transit/ (transit), after
#       the kv mount and before any policy; the reconciler's own grant may
#       create exactly these mounts, configure transit keys and write token
#       roles, and nothing else of transit or auth/token;
#   T2  policies workload, eso-ns, tofu-state, tofu-state-backup,
#       tofu-state-mint and sovereign-admin, each with exactly the text below:
#       one policy for every namespace, the identity of the caller written as
#       the literal template {{identity.entity.aliases.AUTH_ACCESSOR_KUBERNETES
#       .metadata.service_account_namespace}} (and _name), which Helm leaves
#       alone and the reconciler completes with the accessor of its mount;
#       eso-ns may create below mounted/ and reads there only the keys of its
#       namespace's backup buckets, <ns>/backup/* (SEC-631), which workload
#       never names, and
#       writes the metadata of a push to its own namespace of the apps prefix;
#       no policy of these has sudo except sovereign-admin on lease lookup;
#       workload (PRD-607) updates transit/sign/<ns>.<sa>.* and reads
#       transit/keys/<ns>.<sa>.* of the caller, also with engines.db null,
#       and neither line with engines.transit null; it updates only
#       git-grant-* of the caller's own account below mounted/ (ACC-640);
#   T3  auth roles workload (any service account, audience openbao), eso-ns,
#       tofu-state-mint and tofu-state (stateKey.jobIdentities, audience
#       openbao), 15m / 1h; tofu-state-backup only when
#       stateKey.backupIdentities is set (15m / 15m);
#   T4  the state key transit/keys/tofu-state, aes256-gcm96, exportable, with
#       plaintext backup allowed and never deletable, written after the
#       policies; token role tofu-state (policy tofu-state, orphan, not
#       renewable, at most 1h) after every auth role; stateKey.name moves the
#       key and the paths of its policies;
#   T5  the sign-on reconciler writes the sovereign-admin text as
#       sso-operator-admin (no `path "*"` any more) and maps the admin group to
#       sovereign-admin and tofu-state-backup, the ops group to
#       sovereign-admin;
#   T6  engines without transit: no state-key op and no grant on
#       sys/mounts/transit;
#   T7  the baseline of every OIDC login, sso-operator-read, reads and lists
#       but denies the values of the kv mount and of mounted/, all of
#       transit/ (the state key is exportable) and all of db/ (SEC-290: a
#       read there makes a database user or returns a role's password);
#   T8  the database engine (SEC-290): policy db-binder, exactly the text
#       below (create, update and read on the connection, static and dynamic
#       roles of the caller's own namespace, update on rotate-role there,
#       delete on its static roles and read of its views of the regions at
#       secret/data/openova/apps/<ns>/db.regions/ (SEC-291) and of the copies
#       of its own databases' static roles at .../<ns>/db.static/ (SOV-664:
#       which of the two logins the pods hold), nothing else),
#       and role db-binder (service accounts openbao-db-binder
#       and *-openbao-db-binder of any namespace, audience openbao, 15m /
#       1h); policy workload reads the caller's own db/creds/<ns>.<sa>.* and
#       db/static-creds/<ns>.<sa>.* and (SEC-291) the copies of a static
#       role at secret/data/openova/apps/+/db.static/<ns>/<sa>/; with engines.db null no db/ mount, no
#       policy or role db-binder, and workload is the three mounted/ lines and
#       the transit lines.
#   T9  the client certificate a product's process presents to a partner
#       (PRD-512): with the PKI on, in the primary and the secondary region,
#       one role pki/roles/partner-client for every namespace (client only,
#       any key, at most 8760h, the cap of the pki/ mount, stored), whose only
#       name is the URI urn:openova:partner-client:<namespace of the
#       caller>:<service account of the caller>, written once after the pki/
#       mount; no other name: no free common name, DNS name, localhost or IP
#       address (the role's fields, each checked by name). Policy workload is
#       the text of T2 plus update on pki/sign/partner-client, also with
#       engines.db null; no other policy may write pki/sign/ or pki/issue/
#       partner-client. A caller asking for the URI name of another service
#       account of its namespace, or of another namespace, is refused: the
#       table fills the template in as OpenBao does (tests/e2e/
#       bp-openbao-config-live.sh L12 has OpenBao itself refuse it, and each
#       request with another name). With the PKI off nothing of it renders.
#   T10 transitKeys (PRD-512): each entry <ns>/<sa>/<name> is one op write
#       transit/keys/<ns>.<sa>.<name>, RSA 3072, not exportable, after key
#       access-recordings and in the order of the list; T1 to T4 stay as
#       they are; no policy but the reconciler's own names transit/keys/ or
#       pki/roles/, save the read of the caller's own keys (PRD-607), in
#       workload and transit-keys-peer-<peer>, each its exact text. The
#       failure table: not a list (a string, a map, false,
#       0, an empty string), an entry of another form (a trailing hyphen, an
#       empty segment among them), one listed twice, one on the state key or
#       its config, a list without engines.transit; each fails the render and
#       names the fault.
#   T11 the binding Jobs of bp-postgres (SVC-320): policy postgres-binding,
#       exactly create and update on mounted/data/<caller's namespace>/
#       shared/binding-* and sa/<any account>/binding-* (SEC-622), and read
#       and delete on their metadata, nothing else
#       (no read of a value); role postgres-binding (service accounts
#       postgres-binding and *-postgres-binding of any namespace, audience
#       openbao, 15m / 1h); both also with engines.db null.
#   T12 the public keys of a workload's transit keys in every region
#       (PRD-607): in region A of the peers A and B, workload also mints
#       identity/oidc/token/openbao-peer-transit-keys (no other policy but
#       the reconciler's may), whose identity role names the caller's
#       namespace, service account and A, the last client of the identity
#       key; for peer B, policy transit-keys-peer-<B> reads only
#       transit/keys/<ns>.<sa>.* of the namespace and service account the
#       token of B names (alias metadata of mount jwt-peer-<B>), and role
#       transit-keys of jwt-peer-<B> binds audience openbao-peer-transit-keys
#       and region B, maps both claims and gives that policy alone; policy
#       before role, both waiting on B's discovery. With engines.transit
#       null none of it renders. The key a service account signs with is
#       <ns>.<sa>.<name> (T10): each part has no dot, so the glob of one
#       service account never reaches another's key.
#   T13 the signers of a listed transit key (PRD-607): with the key a/x/sig
#       listed, in A of the peers A and B and in one region, no policy but
#       workload may update transit/sign/a.x.sig, and none but workload,
#       transit-keys-peer-<B> and the reconciler's may read
#       transit/keys/a.x.sig.
#
# Vacuity: the checker must fail on a render whose eso-ns policy may read
# below mounted/, and on one whose workload role lost its audience; the
# checkers of T9, T10 and T12 on copies with one fault each.
# The checker of T13 too.
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
cd "$CHART_DIR"
if ! ls charts/*.tgz >/dev/null 2>&1; then helm dependency build >/dev/null; fi

FAIL=0
pass() { echo "  PASS  $1"; }
fail() { echo "  FAIL  $1"; FAIL=1; }

printf 'seal "static" {\n  current_key_id = "k1"\n}\n' > "$TMP/stanza.hcl"
render() {  # $1 out, rest: more helm flags
  local out=$1; shift
  helm template openbao . --namespace openbao --set-file seal.stanza="$TMP/stanza.hcl" "$@" > "$out"
}
desired() {  # $1 render, $2 key of openbao-config-desired -> the value, or nothing
  yq "select(.kind == \"ConfigMap\" and .metadata.name == \"openbao-config-desired\") | .data[\"$2\"] | select(. != null)" "$1"
}
extract() {  # $1 render, $2 directory: one file per key of openbao-config-desired
  local k; mkdir -p "$2"
  for k in $(yq "select(.kind == \"ConfigMap\" and .metadata.name == \"openbao-config-desired\") | .data | keys | .[]" "$1"); do desired "$1" "$k" > "$2/$k"; done
}
value() { cat "$1/$2" 2>/dev/null || true; }                         # $1 directory, $2 key -> the value, or nothing
policy() { value "$1" "sys.policies.acl.$2.json" | jq -j .policy; }  # $1 directory, $2 name -> policy text
payload() { value "$1" "$2" | jq -c -S .; }                            # $1 directory, $2 key -> sorted JSON

NS='{{identity.entity.aliases.AUTH_ACCESSOR_KUBERNETES.metadata.service_account_namespace}}'
SA='{{identity.entity.aliases.AUTH_ACCESSOR_KUBERNETES.metadata.service_account_name}}'
want_policy() {  # $1 name $2 key name -> the exact text the chart must render
  case "$1" in
    workload-notransit) printf 'path "mounted/data/%s/sa/%s/*" {\n  capabilities = ["read"]\n}\npath "mounted/data/%s/sa/%s/git-grant-*" {\n  capabilities = ["read", "update"]\n}\npath "mounted/data/%s/shared/*" {\n  capabilities = ["read"]\n}\npath "mounted/data/+/sa/+/for/%s/%s/*" {\n  capabilities = ["read"]\n}\npath "db/creds/%s.%s.*" {\n  capabilities = ["read"]\n}\npath "db/static-creds/%s.%s.*" {\n  capabilities = ["read"]\n}\npath "secret/data/openova/apps/+/db.static/%s/%s/*" {\n  capabilities = ["read"]\n}\n' "$NS" "$SA" "$NS" "$SA" "$NS" "$NS" "$SA" "$NS" "$SA" "$NS" "$SA" "$NS" "$SA" ;;
    transit-lines) printf 'path "transit/sign/%s.%s.*" {\n  capabilities = ["update"]\n}\n' "$NS" "$SA"; want_policy transit-read "${2-}" ;;
    transit-read) printf 'path "transit/keys/%s.%s.*" {\n  capabilities = ["read"]\n}\n' "$NS" "$SA" ;;
    transit-keys-peer) printf 'path "transit/keys/{{identity.entity.aliases.AUTH_ACCESSOR_OF(jwt-peer-%s).metadata.openova_namespace}}.{{identity.entity.aliases.AUTH_ACCESSOR_OF(jwt-peer-%s).metadata.openova_service_account}}.*" {\n  capabilities = ["read"]\n}\n' "$2" "$2" ;;
    workload) want_policy workload-notransit "${2-}"; want_policy transit-lines "${2-}" ;;
    workload-peers) want_policy workload "${2-}"; printf 'path "identity/oidc/token/openbao-peer-transit-keys" {\n  capabilities = ["read"]\n}\n' ;;
    workload-pki) want_policy workload "${2-}"; printf 'path "pki/sign/partner-client" {\n  capabilities = ["update"]\n}\n' ;;
    workload-nodb) printf 'path "mounted/data/%s/sa/%s/*" {\n  capabilities = ["read"]\n}\npath "mounted/data/%s/sa/%s/git-grant-*" {\n  capabilities = ["read", "update"]\n}\npath "mounted/data/%s/shared/*" {\n  capabilities = ["read"]\n}\npath "mounted/data/+/sa/+/for/%s/%s/*" {\n  capabilities = ["read"]\n}\n' "$NS" "$SA" "$NS" "$SA" "$NS" "$NS" "$SA"; want_policy transit-lines "${2-}" ;;
    workload-nodb-pki) want_policy workload-nodb "${2-}"; printf 'path "pki/sign/partner-client" {\n  capabilities = ["update"]\n}\n' ;;
    db-binder) printf 'path "db/config/%s.*" {\n  capabilities = ["create", "update", "read"]\n}\npath "db/roles/%s.*" {\n  capabilities = ["create", "update", "read"]\n}\npath "db/static-roles/%s.*" {\n  capabilities = ["create", "update", "read", "delete"]\n}\npath "db/rotate-role/%s.*" {\n  capabilities = ["update"]\n}\npath "secret/data/openova/apps/%s/db.regions/*" {\n  capabilities = ["read"]\n}\npath "secret/data/openova/apps/%s/db.static/*" {\n  capabilities = ["read"]\n}\n' "$NS" "$NS" "$NS" "$NS" "$NS" "$NS" ;;
    postgres-binding) printf 'path "mounted/data/%s/shared/binding-*" {\n  capabilities = ["create", "update"]\n}\npath "mounted/metadata/%s/shared/binding-*" {\n  capabilities = ["read", "delete"]\n}\npath "mounted/data/%s/sa/+/binding-*" {\n  capabilities = ["create", "update"]\n}\npath "mounted/metadata/%s/sa/+/binding-*" {\n  capabilities = ["read", "delete"]\n}\n' "$NS" "$NS" "$NS" "$NS" ;;
    eso-ns) printf 'path "mounted/data/%s/*" {\n  capabilities = ["create"]\n}\npath "mounted/data/%s/backup/*" {\n  capabilities = ["read"]\n}\npath "mounted/metadata/%s/*" {\n  capabilities = ["read", "delete"]\n}\npath "secret/data/openova/apps/%s/*" {\n  capabilities = ["create", "update", "read"]\n}\npath "secret/metadata/openova/apps/%s/*" {\n  capabilities = ["create", "update", "read", "list", "delete"]\n}\n' "$NS" "$NS" "$NS" "$NS" "$NS" ;;
    tofu-state) printf 'path "transit/datakey/plaintext/%s" {\n  capabilities = ["update"]\n}\npath "transit/decrypt/%s" {\n  capabilities = ["update"]\n}\n' "$2" "$2" ;;
    tofu-state-backup) printf 'path "transit/backup/%s" {\n  capabilities = ["read"]\n}\n' "$2" ;;
    tofu-state-mint) printf 'path "auth/token/create/tofu-state" {\n  capabilities = ["update"]\n}\n' ;;
    sovereign-admin) printf 'path "secret/metadata/*" {\n  capabilities = ["read", "list"]\n}\npath "mounted/metadata/*" {\n  capabilities = ["read", "list"]\n}\npath "sys/mounts" {\n  capabilities = ["read"]\n}\npath "sys/auth" {\n  capabilities = ["read"]\n}\npath "sys/policies/acl/*" {\n  capabilities = ["read", "list"]\n}\npath "sys/leases/lookup/*" {\n  capabilities = ["read", "list", "sudo"]\n}\npath "sys/leases/revoke/*" {\n  capabilities = ["update"]\n}\n' ;;
  esac
}
NEW_POLICIES="workload eso-ns tofu-state tofu-state-backup tofu-state-mint sovereign-admin db-binder postgres-binding"

# check <directory> <key name>: prints one line per fault of T1 to T4.
check() {
  local r=$1 key=$2 p n
  value "$r" manifest | grep . > "$TMP/manifest"
  # T1
  [ "$(sed -n '2,6p' "$TMP/manifest" | tr '\n' ';')" = "secrets-mount sys/mounts/secret;secrets-mount sys/mounts/db;secrets-mount sys/mounts/mounted;secrets-mount sys/mounts/ssh;secrets-mount sys/mounts/transit;" ] \
    || echo "T1 ops 2 to 6 are not the kv, db, mounted, ssh and transit mounts: $(sed -n '2,6p' "$TMP/manifest" | tr '\n' ';')"
  [ "$(payload "$r" sys.mounts.db.json)" = '{"type":"database"}' ] || echo "T1 db/ payload $(payload "$r" sys.mounts.db.json)"
  [ "$(payload "$r" sys.mounts.mounted.json)" = '{"options":{"version":"2"},"type":"kv"}' ] || echo "T1 mounted/ payload $(payload "$r" sys.mounts.mounted.json)"
  [ "$(payload "$r" sys.mounts.transit.json)" = '{"type":"transit"}' ] || echo "T1 transit/ payload $(payload "$r" sys.mounts.transit.json)"
  policy "$r" openbao-config-admin > "$TMP/admin.hcl"
  grep -E '^path "(sys/mounts/|transit/|auth/token/)' "$TMP/admin.hcl" > "$TMP/admin-new.txt" || true
  printf '%s\n' 'path "sys/mounts/secret" { capabilities = ["create", "update"] }' 'path "sys/mounts/db" { capabilities = ["create", "update"] }' \
    'path "sys/mounts/mounted" { capabilities = ["create", "update"] }' \
    'path "sys/mounts/ssh" { capabilities = ["create", "update"] }' \
    'path "sys/mounts/transit" { capabilities = ["create", "update"] }' 'path "transit/keys/*" { capabilities = ["create", "update", "read"] }' \
    'path "transit/keys/+/config" { capabilities = ["create", "update"] }' 'path "auth/token/roles/*" { capabilities = ["create", "update", "read"] }' > "$TMP/admin-new.want"
  cmp -s "$TMP/admin-new.txt" "$TMP/admin-new.want" || echo "T1 config-admin grants on mounts, transit and auth/token: $(tr '\n' ';' < "$TMP/admin-new.txt")"
  # T2
  for p in $NEW_POLICIES; do
    want_policy "$p" "$key" > "$TMP/want.hcl"
    policy "$r" "$p" > "$TMP/got.hcl"
    cmp -s "$TMP/want.hcl" "$TMP/got.hcl" || echo "T2 policy $p differs: $(tr '\n' ' ' < "$TMP/got.hcl")"
    if [ "$p" != sovereign-admin ] && grep -q sudo "$TMP/got.hcl"; then echo "T2 policy $p has sudo"; fi
  done
  [ "$(policy "$r" eso-ns | awk '/^path "mounted\/data\// && !/\/backup\/\*" \{$/ {getline; print}' | grep -cE '"(read|update|list)"')" = 0 ] || echo "T2 eso-ns may read or update a value below mounted/ outside backup/"
  [ "$(policy "$r" workload | grep -c '/backup/')" = 0 ] || echo "T2 workload names the backup tier"
  [ "$(policy "$r" sovereign-admin | grep -c sudo)" = 1 ] || echo "T2 sovereign-admin has sudo on more than lease lookup"
  # T3
  [ "$(payload "$r" auth.kubernetes.role.workload.json)" = '{"audience":"openbao","bound_service_account_names":["*"],"bound_service_account_namespaces":["*"],"max_ttl":"1h","policies":["workload"],"ttl":"15m"}' ] \
    || echo "T3 role workload $(payload "$r" auth.kubernetes.role.workload.json)"
  [ "$(payload "$r" auth.kubernetes.role.eso-ns.json)" = '{"bound_service_account_names":["eso-reader"],"bound_service_account_namespaces":["*"],"max_ttl":"1h","policies":["eso-ns"],"ttl":"15m"}' ] \
    || echo "T3 role eso-ns $(payload "$r" auth.kubernetes.role.eso-ns.json)"
  [ "$(payload "$r" auth.kubernetes.role.tofu-state-mint.json)" = '{"bound_service_account_names":["eso-reader"],"bound_service_account_namespaces":["crossplane-system"],"max_ttl":"1h","policies":["eso-ns","tofu-state-mint"],"ttl":"15m"}' ] \
    || echo "T3 role tofu-state-mint $(payload "$r" auth.kubernetes.role.tofu-state-mint.json)"
  [ "$(payload "$r" auth.kubernetes.role.db-binder.json)" = '{"audience":"openbao","bound_service_account_names":["openbao-db-binder","*-openbao-db-binder"],"bound_service_account_namespaces":["*"],"max_ttl":"1h","policies":["db-binder"],"ttl":"15m"}' ] \
    || echo "T8 role db-binder $(payload "$r" auth.kubernetes.role.db-binder.json)"
  [ "$(payload "$r" auth.kubernetes.role.postgres-binding.json)" = '{"audience":"openbao","bound_service_account_names":["postgres-binding","*-postgres-binding"],"bound_service_account_namespaces":["*"],"max_ttl":"1h","policies":["postgres-binding"],"ttl":"15m"}' ] \
    || echo "T11 role postgres-binding $(payload "$r" auth.kubernetes.role.postgres-binding.json)"
  # T4
  [ "$(payload "$r" "transit.keys.$key.json")" = '{"allow_plaintext_backup":true,"exportable":true,"type":"aes256-gcm96"}' ] || echo "T4 key $key $(payload "$r" "transit.keys.$key.json")"
  [ "$(payload "$r" "transit.keys.$key.config.json")" = '{"allow_plaintext_backup":true,"deletion_allowed":false,"exportable":true}' ] || echo "T4 key config $(payload "$r" "transit.keys.$key.config.json")"
  [ "$(payload "$r" auth.token.roles.tofu-state.json)" = '{"allowed_policies":["tofu-state"],"orphan":true,"renewable":false,"token_explicit_max_ttl":"1h"}' ] \
    || echo "T4 token role $(payload "$r" auth.token.roles.tofu-state.json)"
  n="$(grep -n -x "write transit/keys/$key" "$TMP/manifest" | cut -d: -f1)"
  [ -n "$n" ] && [ "$(sed -n "$((n+1))p" "$TMP/manifest")" = "write transit/keys/$key/config" ] \
    && [ "$(grep -n -F 'write sys/policies/' "$TMP/manifest" | tail -1 | cut -d: -f1)" -lt "$n" ] \
    && [ "$(grep -n -F 'write auth/kubernetes/role/' "$TMP/manifest" | sed -n 1p | cut -d: -f1)" -gt "$n" ] \
    || echo "T4 the key and its config are not written after the last policy and before the first role"
  [ "$(grep -v -E '^(write identity/|mount sys/auth/|write auth/jwt-peer-)' "$TMP/manifest" | tail -1)" = "write auth/token/roles/tofu-state" ] || echo "T4 the token role is not written after every auth role"
}

render "$TMP/default.yaml"; extract "$TMP/default.yaml" "$TMP/d"
check "$TMP/d" tofu-state > "$TMP/t.txt"
if [ ! -s "$TMP/t.txt" ]; then pass "T1-T4, T8, T11 mounts, the eight policies, the generic roles, roles db-binder and postgres-binding, the state key and token role tofu-state"
else fail "T1-T4 $(tr '\n' ';' < "$TMP/t.txt")"; fi

# T3: the identities of stateKey
if [ "$(payload "$TMP/d" auth.kubernetes.role.tofu-state.json)" = '{"audience":"openbao","bound_service_account_names":["sovereign-ops"],"bound_service_account_namespaces":["catalyst"],"max_ttl":"1h","policies":["tofu-state"],"ttl":"15m"}' ] \
  && [ ! -e "$TMP/d/auth.kubernetes.role.tofu-state-backup.json" ]; then
  pass "T3 role tofu-state binds sovereign-ops in catalyst; no tofu-state-backup role without backup identities"
else fail "T3 default tofu-state roles: $(payload "$TMP/d" auth.kubernetes.role.tofu-state.json)"; fi
render "$TMP/ids.yaml" --set 'stateKey.jobIdentities[0].serviceAccount=sovereign-ops,stateKey.jobIdentities[0].namespace=catalyst,stateKey.jobIdentities[1].serviceAccount=provider,stateKey.jobIdentities[1].namespace=crossplane-system' \
  --set 'stateKey.backupIdentities[0].serviceAccount=gate,stateKey.backupIdentities[0].namespace=acceptance-gate'
extract "$TMP/ids.yaml" "$TMP/ids"
if [ "$(payload "$TMP/ids" auth.kubernetes.role.tofu-state.json)" = '{"audience":"openbao","bound_service_account_names":["sovereign-ops","provider"],"bound_service_account_namespaces":["catalyst","crossplane-system"],"max_ttl":"1h","policies":["tofu-state"],"ttl":"15m"}' ] \
  && [ "$(payload "$TMP/ids" auth.kubernetes.role.tofu-state-backup.json)" = '{"audience":"openbao","bound_service_account_names":["gate"],"bound_service_account_namespaces":["acceptance-gate"],"max_ttl":"15m","policies":["tofu-state-backup"],"ttl":"15m"}' ]; then
  pass "T3 two job identities bind both; a backup identity renders role tofu-state-backup, 15m / 15m"
else fail "T3 identities: $(payload "$TMP/ids" auth.kubernetes.role.tofu-state.json) $(payload "$TMP/ids" auth.kubernetes.role.tofu-state-backup.json)"; fi

# T4: stateKey.name moves the key and its policies
render "$TMP/name.yaml" --set stateKey.name=state-b; extract "$TMP/name.yaml" "$TMP/name"
check "$TMP/name" state-b > "$TMP/t.txt"
if [ ! -s "$TMP/t.txt" ] && [ ! -e "$TMP/name/transit.keys.tofu-state.json" ]; then pass "T4 stateKey.name moves the key and the paths of policies tofu-state and tofu-state-backup"
else fail "T4 stateKey.name $(tr '\n' ';' < "$TMP/t.txt")"; fi

# T5: the script as the sign-on Deployment mounts it
yq 'select(.kind == "ConfigMap" and .metadata.name == "openbao-sso-configure") | .data["reconcile.sh"]' "$TMP/default.yaml" > "$TMP/sso.sh"
sed -n "s/^ *ADMIN_POLICY_PAYLOAD='\(.*\)'\$/\1/p" "$TMP/sso.sh" | jq -j .policy > "$TMP/sso-admin.hcl"
want_policy sovereign-admin tofu-state > "$TMP/want.hcl"
if [ -s "$TMP/sso-admin.hcl" ] && cmp -s "$TMP/want.hcl" "$TMP/sso-admin.hcl" && ! grep -q -F 'path \"*\" { capabilities = [\"read\",\"create\"' "$TMP/sso.sh" \
  && grep -q -x -F "      _p='\"sovereign-admin\"'" "$TMP/sso.sh" \
  && grep -q -x -F "      [ \"\${g}\" = \"\${OIDC_ADMIN_GROUP}\" ] && _p='\"sovereign-admin\",\"tofu-state-backup\"'" "$TMP/sso.sh" \
  && [ "$(grep -c -F '"policies":[%s]}' "$TMP/sso.sh")" = 2 ] && ! grep -q -F '"policies":["sso-operator-admin"]' "$TMP/sso.sh"; then
  pass "T5 sso-operator-admin carries the sovereign-admin text; admins map to sovereign-admin + tofu-state-backup, ops to sovereign-admin"
else fail "T5 sign-on reconciler: admin text $(tr '\n' ' ' < "$TMP/sso-admin.hcl")"; fi

# T6
render "$TMP/notransit.yaml" --set engines.transit=null; extract "$TMP/notransit.yaml" "$TMP/nt"
if [ ! -e "$TMP/nt/transit.keys.tofu-state.json" ] && ! grep -q 'transit' "$TMP/nt/manifest" \
  && ! policy "$TMP/nt" openbao-config-admin | grep -F 'sys/mounts/transit' >/dev/null && policy "$TMP/nt" openbao-config-admin | grep -F 'sys/mounts/mounted' >/dev/null \
  && [ "$(policy "$TMP/nt" workload)" = "$(want_policy workload-notransit)" ]; then
  pass "T6 engines without transit: no transit mount, no state-key op, no grant on sys/mounts/transit, no transit line in workload"
else fail "T6 engines without transit"; fi

# T7: the OIDC baseline, as the sign-on Deployment writes it
sed -n "s/^ *READ_POLICY_PAYLOAD='\(.*\)'\$/\1/p" "$TMP/sso.sh" | jq -j .policy > "$TMP/sso-read.hcl"
printf 'path "*" { capabilities = ["read","list"] }\npath "secret/data/*" { capabilities = ["deny"] }\npath "mounted/data/*" { capabilities = ["deny"] }\npath "transit/*" { capabilities = ["deny"] }\npath "db/*" { capabilities = ["deny"] }\n' > "$TMP/want-read.hcl"
if [ -s "$TMP/sso-read.hcl" ] && cmp -s "$TMP/want-read.hcl" "$TMP/sso-read.hcl"; then
  pass "T7 sso-operator-read, the baseline of every OIDC login, denies secret/data, mounted/data, transit/ and db/"
else fail "T7 sso-operator-read: $(tr '\n' ' ' < "$TMP/sso-read.hcl")"; fi

# T8: the database engine off (engines.db null)
render "$TMP/nodb.yaml" --set engines.db=null; extract "$TMP/nodb.yaml" "$TMP/ndb"
want_policy workload-nodb tofu-state > "$TMP/want-nodb.hcl"
if [ ! -e "$TMP/ndb/sys.mounts.db.json" ] && ! grep -q -F 'sys/mounts/db' "$TMP/ndb/manifest" \
  && [ ! -e "$TMP/ndb/sys.policies.acl.db-binder.json" ] && [ ! -e "$TMP/ndb/auth.kubernetes.role.db-binder.json" ] \
  && ! policy "$TMP/ndb" openbao-config-admin | grep -F 'sys/mounts/db' >/dev/null \
  && policy "$TMP/ndb" workload > "$TMP/got-nodb.hcl" && cmp -s "$TMP/want-nodb.hcl" "$TMP/got-nodb.hcl"; then
  pass "T8 engines.db null: no db/ mount or grant, no policy or role db-binder, workload has mounted/ only"
else fail "T8 engines.db null: $(tr '\n' ' ' < "$TMP/ndb/manifest" | grep -o 'sys/mounts/db' || true) workload $(policy "$TMP/ndb" workload | tr '\n' ' ')"; fi
want_policy postgres-binding tofu-state > "$TMP/want-pgb.hcl"
if policy "$TMP/ndb" postgres-binding > "$TMP/got-pgb.hcl" && [ -s "$TMP/got-pgb.hcl" ] && cmp -s "$TMP/want-pgb.hcl" "$TMP/got-pgb.hcl" \
  && [ "$(payload "$TMP/ndb" auth.kubernetes.role.postgres-binding.json)" = "$(payload "$TMP/d" auth.kubernetes.role.postgres-binding.json)" ] \
  && [ -n "$(payload "$TMP/d" auth.kubernetes.role.postgres-binding.json)" ]; then
  pass "T11 engines.db null: policy and role postgres-binding unchanged (the binding Jobs need no db/ engine)"
else fail "T11 engines.db null: policy $(tr '\n' ' ' < "$TMP/got-pgb.hcl") role $(payload "$TMP/ndb" auth.kubernetes.role.postgres-binding.json)"; fi

# Vacuity: the same checker on two copies of the default state, each with one fault
cp -r "$TMP/d" "$TMP/m1"
sed -i 's/capabilities = \[\\"create\\"\]/capabilities = [\\"create\\", \\"read\\"]/' "$TMP/m1/sys.policies.acl.eso-ns.json"
check "$TMP/m1" tofu-state > "$TMP/v1.txt"
if grep -q 'T2 eso-ns may read' "$TMP/v1.txt"; then pass "vacuity: an eso-ns policy that may read below mounted/ is caught"; else fail "vacuity: eso-ns read below mounted/ passed"; fi
cp -r "$TMP/d" "$TMP/m2"
sed -i 's/"audience":"openbao",//' "$TMP/m2/auth.kubernetes.role.workload.json"
check "$TMP/m2" tofu-state > "$TMP/v2.txt"
if grep -q 'T3 role workload' "$TMP/v2.txt"; then pass "vacuity: a workload role without audience is caught"; else fail "vacuity: a workload role without audience passed"; fi
cp -r "$TMP/d" "$TMP/m3"
sed -i 's|"openbao-db-binder","\*-openbao-db-binder"|"*"|' "$TMP/m3/auth.kubernetes.role.db-binder.json"
sed -i 's|db/config/{{identity|db/config/*{{identity|' "$TMP/m3/sys.policies.acl.db-binder.json"
check "$TMP/m3" tofu-state > "$TMP/v3.txt"
if grep -q 'T8 role db-binder' "$TMP/v3.txt" && grep -q 'T2 policy db-binder differs' "$TMP/v3.txt"; then pass "vacuity: a db-binder role of any service account and a policy beyond the caller's namespace are caught"
else fail "vacuity: a widened db-binder role or policy passed: $(tr '\n' ';' < "$TMP/v3.txt")"; fi
cp -r "$TMP/d" "$TMP/m3b"
sed -i 's|"postgres-binding","\*-postgres-binding"|"*"|' "$TMP/m3b/auth.kubernetes.role.postgres-binding.json"
sed -i 's|\[\\"create\\", \\"update\\"\]|[\\"create\\", \\"update\\", \\"read\\"]|' "$TMP/m3b/sys.policies.acl.postgres-binding.json"
check "$TMP/m3b" tofu-state > "$TMP/v3b.txt"
if grep -q 'T11 role postgres-binding' "$TMP/v3b.txt" && grep -q 'T2 policy postgres-binding differs' "$TMP/v3b.txt"; then pass "vacuity: a postgres-binding role of any service account and a policy that may read a binding are caught"
else fail "vacuity: a widened postgres-binding role or policy passed: $(tr '\n' ';' < "$TMP/v3b.txt")"; fi

# T9 and T10 (PRD-512)
R_PARTNER="{\"allow_any_name\":false,\"allow_bare_domains\":false,\"allow_glob_domains\":false,\"allow_ip_sans\":false,\"allow_localhost\":false,\"allow_subdomains\":false,\"allow_wildcard_certificates\":false,\"allowed_domains\":[],\"allowed_uri_sans\":[\"urn:openova:partner-client:$NS:$SA\"],\"allowed_uri_sans_template\":true,\"client_flag\":true,\"cn_validations\":[\"email\",\"hostname\"],\"enforce_hostnames\":false,\"key_type\":\"any\",\"max_ttl\":\"8760h\",\"no_store\":false,\"require_cn\":false,\"server_flag\":false}"
K_SIGN='{"exportable":false,"type":"rsa-3072"}'
line_no() { { grep -n -x -F "$2" "$1" || true; } | cut -d: -f1 | sed -n 1p; }  # $1 file, $2 line -> its first line number, or nothing

# partner <directory>: one line per fault of T9 on a render with the PKI on.
partner() {
  local r=$1 n m
  { value "$r" manifest | grep . || true; } > "$TMP/pm"
  want_policy workload-pki tofu-state > "$TMP/want-pki.hcl"
  policy "$r" workload > "$TMP/got-pki.hcl"
  cmp -s "$TMP/want-pki.hcl" "$TMP/got-pki.hcl" || echo "T9 policy workload: $(tr '\n' ' ' < "$TMP/got-pki.hcl")"
  [ "$(payload "$r" pki.roles.partner-client.json)" = "$R_PARTNER" ] || echo "T9 role partner-client $(payload "$r" pki.roles.partner-client.json)"
  n="$(line_no "$TMP/pm" 'secrets-mount sys/mounts/pki')"; m="$(line_no "$TMP/pm" 'write pki/roles/partner-client')"
  [ "$(grep -c -x -F 'write pki/roles/partner-client' "$TMP/pm" || true)" = 1 ] && [ -n "$n" ] && [ "$n" -lt "$m" ] \
    || echo "T9 role partner-client is not written once after the pki/ mount (mount at ${n:-none}, role at ${m:-none})"
  grep -q -x -F 'path "pki/roles/*" { capabilities = ["create", "update", "read"] }' <<<"$(policy "$r" openbao-config-admin)" || echo "T9 the reconciler's grant lacks pki/roles/*"
  # No policy but workload may write the role's sign or issue path.
  may "$r" workload 'create|update|patch|sudo' pki/sign/partner-client pki/issue/partner-client | sed 's/^/T9 /'
}
# may <directory> <policies to skip> <capabilities> <path>...: one line per
# path of each other policy that holds one of the capabilities on one of the
# paths, its glob (+, a trailing *, a template) read as OpenBao reads it.
may() {
  local r=$1 skip=$2 caps=$3 f pn line re t; shift 3
  for f in "$r"/sys.policies.acl.*.json; do
    pn="${f##*/sys.policies.acl.}"; pn="${pn%.json}"
    case " $skip " in *" $pn "*) continue ;; esac
    jq -j .policy "$f" | tr '\n' ' ' | { grep -o -E 'path "[^"]*" *\{ *capabilities *= *\[[^]]*\]' || true; } > "$TMP/pp.txt"
    while IFS= read -r line; do
      grep -q -E "\"($caps)\"" <<<"$line" || continue
      # shellcheck disable=SC2016  # $ is a regex character to escape, not a shell expansion
      re="$(sed -E -e 's/^path "([^"]*)".*/\1/' -e 's/\{\{[^}]*\}\}/\x01/g' -e 's/[][\.^$(){}|?]/\\&/g' -e 's/\+/\x01/g' \
        -e 's/\*$/\x02/' -e 's/\*/\\*/g' -e 's|\x01|[^/]+|g' -e 's|\x02|.*|' <<<"$line")"
      for t in "$@"; do
        if [[ "$t" =~ ^${re}$ ]]; then echo "policy $pn may $t"; fi
      done
    done < "$TMP/pp.txt"
  done
}
# names <directory>: one line per field of role partner-client that lets
# OpenBao 2.7.2 sign a name other than the role's URI name, or refuse the
# request that carries only it (L12 of the live test has OpenBao refuse each
# such request).
names() {
  local f
  f="$(value "$1" pki.roles.partner-client.json)"
  [ -n "$f" ] || { echo "T9 role partner-client is missing"; return 0; }
  [ "$(jq -c '[.allow_any_name, .allowed_domains, .allow_bare_domains, .allow_subdomains, .allow_glob_domains, .allow_wildcard_certificates]' <<<"$f")" = '[false,[],false,false,false,false]' ] \
    || echo "T9 a request with only a common name or with a DNS name is not refused: $(jq -c '{allow_any_name, allowed_domains, allow_bare_domains, allow_subdomains, allow_glob_domains, allow_wildcard_certificates}' <<<"$f")"
  [ "$(jq -c .allow_localhost <<<"$f")" = false ] || echo "T9 a request naming localhost is not refused: allow_localhost $(jq -c .allow_localhost <<<"$f") (absent is true)"
  [ "$(jq -c .allow_ip_sans <<<"$f")" = false ] || echo "T9 a request with an IP address is not refused: allow_ip_sans $(jq -c .allow_ip_sans <<<"$f") (absent is true)"
  [ "$(jq -c .cn_validations <<<"$f")" = '["email","hostname"]' ] || echo "T9 a common name that is neither a host name nor an email is not refused: cn_validations $(jq -c .cn_validations <<<"$f")"
  [ "$(jq -c .require_cn <<<"$f")" = false ] || echo "T9 the request with only the URI name is refused: require_cn $(jq -c .require_cn <<<"$f") (absent is true)"
}
# refusal <directory>: one line per row of the table on which the role's URI
# name, its template filled in with the caller's namespace and service account
# as OpenBao fills it, signs where the row refuses or refuses where the row
# signs.
refusal() {
  local pat c s uri want got p
  pat="$(value "$1" pki.roles.partner-client.json | jq -r '.allowed_uri_sans[]?' 2>/dev/null || true)"
  [ -n "$pat" ] || { echo "T9 role partner-client has no URI name"; return 0; }
  [ "$(value "$1" pki.roles.partner-client.json | jq -r .allowed_uri_sans_template)" = true ] || echo "T9 role partner-client does not fill in its template"
  while read -r c s uri want; do
    got=refused
    while IFS= read -r p; do
      p="${p//"$NS"/$c}"; p="${p//"$SA"/$s}"
      # shellcheck disable=SC2053 # the URI name of the role is a glob
      [[ "$uri" == $p ]] && got=signed
    done <<<"$pat"
    [ "$got" = "$want" ] || echo "T9 caller $c/$s asking for $uri is $got, want $want"
  done <<'EOF'
a x urn:openova:partner-client:a:x signed
b x urn:openova:partner-client:b:x signed
a y urn:openova:partner-client:a:y signed
a x urn:openova:partner-client:a:y refused
a y urn:openova:partner-client:a:x refused
a x urn:openova:partner-client:a:x:y refused
a x urn:openova:partner-client:b:x refused
b x urn:openova:partner-client:a:x refused
a x urn:openova:partner-client:ab:x refused
ab x urn:openova:partner-client:a:x refused
a xy urn:openova:partner-client:a:x refused
a x urn:openova:partner-client:a refused
a x urn:openova:partner-client:a: refused
a x urn:openova:access:exec:a:x refused
EOF
}
# keys <directory> <dotted key names of transitKeys, in order>: one line per fault of T10.
keys() {
  local r=$1 k want got p n txt; shift
  want="write transit/keys/tofu-state;write transit/keys/tofu-state/config;write transit/keys/access-recordings;"
  for k in "$@"; do want="${want}write transit/keys/$k;"; done
  got="$(value "$r" manifest | grep -F 'transit/keys/' | tr '\n' ';' || true)"
  [ "$got" = "$want" ] || echo "T10 the key ops are $got want $want"
  for k in "$@"; do [ "$(payload "$r" "transit.keys.$k.json")" = "$K_SIGN" ] || echo "T10 key $k $(payload "$r" "transit.keys.$k.json")"; done
  for p in "$r"/sys.policies.acl.*.json; do
    [ "$p" != "$r/sys.policies.acl.openbao-config-admin.json" ] || continue
    # PRD-607: the one read of the caller's own keys, in workload and in
    # transit-keys-peer-<peer>, each as its exact text, is the only exception.
    n="${p##*/sys.policies.acl.}"; n="${n%.json}"; txt="$(jq -j .policy "$p")"
    if [ "$n" = workload ]; then txt="${txt//"$(want_policy transit-read)"/}"; fi
    if [ "${n#transit-keys-peer-}" != "$n" ]; then txt="${txt//"$(want_policy transit-keys-peer "${n#transit-keys-peer-}")"/}"; fi
    if grep -q -E 'transit/keys/|pki/roles/' <<<"$txt"; then echo "T10 policy $n.json names transit/keys/ or pki/roles/"; fi
  done
}
# refused <message> <helm flags>...: one line if the render does not fail with that message.
refused() {
  local want=$1 msg; shift
  if msg="$(render "$TMP/bad.yaml" "$@" 2>&1)"; then echo "T10 renders: $*"
  elif ! grep -q -F -- "$want" <<<"$msg"; then echo "T10 fails without '$want': $* ($(grep -m1 -o 'Error: .*' <<<"$msg" || true))"; fi
}

# T9: the PKI on in each region, and off
# T10 the client certificate of an open-banking partner (PRD-504): with the
#     PKI on, role pki-partner/roles/fingate-partner, on the mount of partner
#     certificates only, signs only the common name
#     <partner>.<application>.<namespace of the caller> and the URI name
#     urn:openova:fingate-partner:<namespace of the caller>:<partner>.<application>
#     (both templated, client only, stored, a named largest lifetime), never a
#     name outside the caller's namespace, and the shared pki/ holds no partner
#     role; policy fingate-registrar is that one sign path, nothing else: no
#     revoke and no list on any mount, no transit key, no mounted path (the
#     registrar holds no credential at the sign-in service); auth role
#     fingate-registrar binds service account fingate-registrar to workload
#     and fingate-registrar; the organization controller's producer role
#     holds its producer policy alone.
R_FINGATE="{\"allow_any_name\":false,\"allow_bare_domains\":false,\"allow_glob_domains\":false,\"allow_ip_sans\":false,\"allow_localhost\":false,\"allow_subdomains\":true,\"allow_wildcard_certificates\":false,\"allowed_domains\":[\"$NS\"],\"allowed_domains_template\":true,\"allowed_uri_sans\":[\"urn:openova:fingate-partner:$NS:*\"],\"allowed_uri_sans_template\":true,\"client_flag\":true,\"cn_validations\":[\"hostname\"],\"enforce_hostnames\":true,\"key_type\":\"any\",\"max_ttl\":\"8760h\",\"no_store\":false,\"require_cn\":true,\"server_flag\":false}"
# T10 (PRD-507) the serving certificate of fingate's public host and of a
#     ledger: role pki-partner/roles/fingate-server issues, server only, not
#     stored, only fingate.<namespace of the caller>.<anything> and
#     <name>.<namespace of the caller>.svc; policy fingate-server is its one
#     issue path; auth role fingate-server binds service accounts fingate-api
#     and fingate-ledger to that policy alone.
R_FG_SERVER="{\"allow_any_name\":false,\"allow_bare_domains\":false,\"allow_glob_domains\":true,\"allow_ip_sans\":false,\"allow_localhost\":false,\"allow_subdomains\":true,\"allow_wildcard_certificates\":false,\"allowed_domains\":[\"fingate.$NS.*\",\"$NS.svc\"],\"allowed_domains_template\":true,\"client_flag\":false,\"cn_validations\":[\"hostname\"],\"enforce_hostnames\":true,\"key_bits\":256,\"key_type\":\"ec\",\"max_ttl\":\"720h\",\"no_store\":true,\"require_cn\":true,\"server_flag\":true,\"ttl\":\"72h\"}"
fingate() {
  local r=$1 f
  [ "$(payload "$r" pki-partner.roles.fingate-partner.json)" = "$R_FINGATE" ] || echo "T10 role fingate-partner $(payload "$r" pki-partner.roles.fingate-partner.json)"
  [ "$(payload "$r" pki-partner.roles.fingate-server.json)" = "$R_FG_SERVER" ] || echo "T10 role fingate-server $(payload "$r" pki-partner.roles.fingate-server.json)"
  printf 'path "pki-partner/issue/fingate-server" {\n  capabilities = ["update"]\n}\n' > "$TMP/want-fs.hcl"
  policy "$r" fingate-server > "$TMP/got-fs.hcl"
  cmp -s "$TMP/want-fs.hcl" "$TMP/got-fs.hcl" || echo "T10 policy fingate-server: $(tr '\n' ' ' < "$TMP/got-fs.hcl")"
  f="$(find "$r" -maxdepth 1 -name 'auth.*.role.fingate-server.json' | sed -n 1p)"
  [ -n "$f" ] && jq -e '.bound_service_account_names == ["fingate-api","fingate-ledger"] and (.token_policies // .policies) == ["fingate-server"]' "$f" > /dev/null 2>&1 \
    || echo "T10 auth role fingate-server: ${f:-missing} $(jq -c . "${f:-/dev/null}" 2>/dev/null)"
  [ -z "$(payload "$r" pki.roles.fingate-partner.json)" ] || echo "T10 the shared pki/ holds the role fingate-partner"
  printf 'path "pki-partner/sign/fingate-partner" {\n  capabilities = ["update"]\n}\n' > "$TMP/want-fg.hcl"
  policy "$r" fingate-registrar > "$TMP/got-fg.hcl"
  cmp -s "$TMP/want-fg.hcl" "$TMP/got-fg.hcl" || echo "T10 policy fingate-registrar: $(tr '\n' ' ' < "$TMP/got-fg.hcl")"
  [ -z "$(policy "$r" registrar-recovery)" ] || echo "T10 policy registrar-recovery is rendered"
  f="$(find "$r" -maxdepth 1 -name 'auth.*.role.producer-organization-controller.json' | sed -n 1p)"
  [ -n "$f" ] && jq -e '(.token_policies // .policies) == ["producer-organization-controller"]' "$f" > /dev/null 2>&1 \
    || echo "T10 auth role producer-organization-controller: ${f:-missing} $(jq -c . "${f:-/dev/null}" 2>/dev/null)"
  f="$(find "$r" -maxdepth 1 -name 'auth.*.role.fingate-registrar.json' | sed -n 1p)"
  [ -n "$f" ] && jq -e '.bound_service_account_names == ["fingate-registrar"] and (.token_policies // .policies) == ["workload","fingate-registrar"]' "$f" > /dev/null 2>&1 \
    || echo "T10 auth role fingate-registrar: ${f:-missing} $(jq -c . "${f:-/dev/null}" 2>/dev/null)"
}
for reg in primary secondary; do
  render "$TMP/pki-$reg.yaml" --set pki.enabled=true --set pki.regionRole=$reg; extract "$TMP/pki-$reg.yaml" "$TMP/pki-$reg"
  { partner "$TMP/pki-$reg"; names "$TMP/pki-$reg"; refusal "$TMP/pki-$reg"; fingate "$TMP/pki-$reg"; } > "$TMP/t.txt"
  if [ ! -s "$TMP/t.txt" ]; then pass "T9 $reg: one role partner-client for every namespace, client only, at most 8760h; its one name the URI of the caller's namespace and service account, no other name; another service account and another namespace refused; only workload may sign with it"
  else fail "T9 $reg $(tr '\n' ';' < "$TMP/t.txt")"; fi
done
if [ -s "$TMP/d/manifest" ] && [ ! -e "$TMP/d/pki.roles.partner-client.json" ] && ! grep -r -q -F partner-client "$TMP/d"; then
  pass "T9 the PKI off: no role partner-client, no policy line of it"
else fail "T9 the PKI off renders partner-client"; fi
render "$TMP/pki-nodb.yaml" --set pki.enabled=true --set pki.regionRole=primary --set engines.db=null; extract "$TMP/pki-nodb.yaml" "$TMP/pki-nodb"
want_policy workload-nodb-pki tofu-state > "$TMP/want-nodb-pki.hcl"
if policy "$TMP/pki-nodb" workload > "$TMP/got-nodb-pki.hcl" && cmp -s "$TMP/want-nodb-pki.hcl" "$TMP/got-nodb-pki.hcl" && [ ! -e "$TMP/pki-nodb/sys.mounts.db.json" ]; then
  pass "T9 the PKI on with engines.db null: workload reads mounted/ and keeps the sign line"
else fail "T9 the PKI on with engines.db null: workload $(tr '\n' ' ' < "$TMP/got-nodb-pki.hcl")"; fi

# T10: two entries; the empty default; the failure table
render "$TMP/keys.yaml" --set 'transitKeys[0]=b-2/y/k-2' --set 'transitKeys[1]=a/x/sig'; extract "$TMP/keys.yaml" "$TMP/k"
{ check "$TMP/k" tofu-state; keys "$TMP/k" b-2.y.k-2 a.x.sig; } > "$TMP/t.txt"
if [ ! -s "$TMP/t.txt" ]; then pass "T10 transitKeys b-2/y/k-2 and a/x/sig: keys b-2.y.k-2 and a.x.sig in that order, RSA 3072, not exportable; T1 to T4 unchanged"
else fail "T10 transitKeys $(tr '\n' ';' < "$TMP/t.txt")"; fi
{ keys "$TMP/d"; keys "$TMP/pki-primary"; keys "$TMP/pki-secondary"; } > "$TMP/t.txt"
if [ ! -s "$TMP/t.txt" ]; then pass "T10 the empty list, the PKI off and on: no other key; no policy but the reconciler's names transit/keys/ or pki/roles/"
else fail "T10 defaults $(tr '\n' ';' < "$TMP/t.txt")"; fi
{
  refused 'transitKeys must be a list of <namespace>/<service account>/<key name>' --set transitKeys=x
  refused 'transitKeys: "a/x" is not <namespace>/<service account>/<key name>' --set 'transitKeys[0]=a/x'
  refused 'transitKeys: "a/x/sig/z" is not' --set 'transitKeys[0]=a/x/sig/z'
  refused 'transitKeys: "a/X/sig" is not' --set 'transitKeys[0]=a/X/sig'
  refused 'transitKeys: "a.b/x/sig" is not' --set 'transitKeys[0]=a.b/x/sig'
  refused 'transitKeys: "a/x/-sig" is not' --set 'transitKeys[0]=a/x/-sig'
  refused 'transitKeys: "a/x/sig-" is not' --set 'transitKeys[0]=a/x/sig-'
  refused 'transitKeys: "a//sig" is not' --set 'transitKeys[0]=a//sig'
  refused 'transitKeys must be a list' --set-json 'transitKeys={}'
  refused 'transitKeys must be a list' --set transitKeys=false
  refused 'transitKeys must be a list' --set transitKeys=0
  refused 'transitKeys must be a list' --set-json 'transitKeys=""'
  refused 'transitKeys: "a/x/sig" is listed twice' --set 'transitKeys[0]=a/x/sig' --set 'transitKeys[1]=b/y/k' --set 'transitKeys[2]=a/x/sig'
  refused 'transitKeys: "a/b/c" names transit/keys/a.b.c, which the chart writes as the state key or its config' --set stateKey.name=a.b.c --set 'transitKeys[0]=a/b/c'
  refused 'transitKeys: "x/y/config" names transit/keys/x.y.config, which the chart writes as the state key or its config' --set stateKey.name=x.y --set 'transitKeys[0]=x/y/config'
  refused 'transitKeys needs engines.transit' --set engines.transit=null --set 'transitKeys[0]=a/x/sig'
} > "$TMP/t.txt"
if [ ! -s "$TMP/t.txt" ]; then pass "T10 failure table: five values that are not a list (a string, a map, false, 0, an empty string), six entries of another form (a trailing hyphen and an empty segment among them), one listed twice, the state key, its config, transit off; each fails the render naming the fault"
else fail "T10 failure table $(tr '\n' ';' < "$TMP/t.txt")"; fi

# Vacuity of T9 and T10: the same checkers on copies with one fault each
caught() {  # $1 what the copy does, $2 the fault the checker must report, $3 its report
  if grep -q -F -- "$2" "$3"; then pass "vacuity: $1 is caught"; else fail "vacuity: $1 passed: $(tr '\n' ';' < "$3")"; fi
}
cp -r "$TMP/pki-primary" "$TMP/m4"
sed -i 's/"server_flag":false/"server_flag":true/' "$TMP/m4/pki.roles.partner-client.json" 2>/dev/null || true
partner "$TMP/m4" > "$TMP/v4.txt"; caught "a role partner-client that also signs server certificates" "T9 role partner-client" "$TMP/v4.txt"
cp -r "$TMP/pki-primary" "$TMP/m5"
jq -c '.allowed_uri_sans = ["urn:openova:partner-client:*"]' "$TMP/pki-primary/pki.roles.partner-client.json" > "$TMP/m5/pki.roles.partner-client.json" 2>/dev/null || true
refusal "$TMP/m5" > "$TMP/v5.txt"; caught "a URI name of any namespace" "asking for urn:openova:partner-client:b:x is signed, want refused" "$TMP/v5.txt"
cp -r "$TMP/pki-primary" "$TMP/m6"
jq -c '.policy |= (split("path \"pki/sign/partner-client\"") | .[0])' "$TMP/pki-primary/sys.policies.acl.workload.json" > "$TMP/m6/sys.policies.acl.workload.json" 2>/dev/null || true
partner "$TMP/m6" > "$TMP/v6.txt"; caught "a workload policy without the sign line" "T9 policy workload" "$TMP/v6.txt"
cp -r "$TMP/k" "$TMP/m7"
sed -i 's/"exportable":false/"exportable":true/' "$TMP/m7/transit.keys.a.x.sig.json" 2>/dev/null || true
keys "$TMP/m7" b-2.y.k-2 a.x.sig > "$TMP/v7.txt"; caught "an exportable key of transitKeys" "T10 key a.x.sig" "$TMP/v7.txt"
cp -r "$TMP/k" "$TMP/m8"
jq -c '.policy += "path \"transit/keys/*\" {\n  capabilities = [\"create\"]\n}\n"' "$TMP/k/sys.policies.acl.access-binder.json" > "$TMP/m8/sys.policies.acl.access-binder.json" 2>/dev/null || true
keys "$TMP/m8" b-2.y.k-2 a.x.sig > "$TMP/v8.txt"; caught "a policy beside the reconciler's that may create a key" "T10 policy access-binder.json names" "$TMP/v8.txt"
cp -r "$TMP/pki-primary" "$TMP/m9"
jq -c '.allow_any_name = true' "$TMP/pki-primary/pki.roles.partner-client.json" > "$TMP/m9/pki.roles.partner-client.json" 2>/dev/null || true
{ partner "$TMP/m9"; names "$TMP/m9"; } > "$TMP/v9.txt"; caught "allow_any_name true again" "T9 a request with only a common name or with a DNS name is not refused" "$TMP/v9.txt"
cp -r "$TMP/pki-primary" "$TMP/m10"
jq -c '.allow_ip_sans = true' "$TMP/pki-primary/pki.roles.partner-client.json" > "$TMP/m10/pki.roles.partner-client.json" 2>/dev/null || true
{ partner "$TMP/m10"; names "$TMP/m10"; } > "$TMP/v10.txt"; caught "IP names allowed" "T9 a request with an IP address is not refused" "$TMP/v10.txt"
cp -r "$TMP/pki-primary" "$TMP/m11"
jq -c --arg ns "$NS" '.allowed_uri_sans = ["urn:openova:partner-client:" + $ns + ":*"]' "$TMP/pki-primary/pki.roles.partner-client.json" > "$TMP/m11/pki.roles.partner-client.json" 2>/dev/null || true
refusal "$TMP/m11" > "$TMP/v11.txt"; caught "the service-account part dropped from the URI name" "T9 caller a/y asking for urn:openova:partner-client:a:x is signed, want refused" "$TMP/v11.txt"
cp -r "$TMP/pki-primary" "$TMP/m12"
jq -c '.policy += "path \"pki/sign/+\" {\n  capabilities = [\"update\"]\n}\n"' "$TMP/pki-primary/sys.policies.acl.pki-sign-internal.json" > "$TMP/m12/sys.policies.acl.pki-sign-internal.json" 2>/dev/null || true
partner "$TMP/m12" > "$TMP/v12.txt"; caught "another policy that may sign with any role" "T9 policy pki-sign-internal may pki/sign/partner-client" "$TMP/v12.txt"
cp -r "$TMP/pki-primary" "$TMP/m13"
jq -c '.policy += "path \"pki/issue/partner*\" { capabilities = [\"create\"] }\n"' "$TMP/pki-primary/sys.policies.acl.access-session.json" > "$TMP/m13/sys.policies.acl.access-session.json" 2>/dev/null || true
partner "$TMP/m13" > "$TMP/v13.txt"; caught "another policy that may issue with the role" "T9 policy access-session may pki/issue/partner-client" "$TMP/v13.txt"

# T12 (PRD-607): region A of the peers A and B
PA=hw-me-east-215-a-rtz-prod; PB=hw-me-east-215-b-rtz-prod
peers() {  # $1 out, rest: more helm flags
  local out=$1; shift
  jq -n --arg s "$PA" --arg b "$PB" '{peerTrust: {selfRegion: $s, regions: ([$s, $b] | map({cloudRegion: ., provider: "huawei"}) | tojson)}}' > "$out.values.json"
  render "$out" --set baoAddress=http://openbao.openbao.svc.cluster.local:8200 -f "$out.values.json" "$@"
}
# transit <directory>: one line per fault of T12.
transit() {
  local r=$1 probe pl pr
  value "$r" manifest | grep . > "$TMP/t12-manifest"
  [ "$(policy "$r" workload)" = "$(want_policy workload-peers)" ] || echo "T12 policy workload: $(policy "$r" workload | tr '\n' ' ')"
  [ "$(policy "$r" "transit-keys-peer-$PB")" = "$(want_policy transit-keys-peer "$PB")" ] || echo "T12 policy transit-keys-peer-$PB: $(policy "$r" "transit-keys-peer-$PB" | tr '\n' ' ')"
  [ "$(payload "$r" "auth.jwt-peer-$PB.role.transit-keys.json")" = "$(jq -c -S -n --arg p "$PB" '{role_type: "jwt", bound_audiences: ["openbao-peer-transit-keys"], user_claim: "sub", bound_claims: {openova_region: $p}, claim_mappings: {openova_namespace: "openova_namespace", openova_service_account: "openova_service_account"}, token_policies: ["transit-keys-peer-" + $p], token_ttl: "15m", token_max_ttl: "1h"}')" ] \
    || echo "T12 role transit-keys of jwt-peer-$PB: $(payload "$r" "auth.jwt-peer-$PB.role.transit-keys.json")"
  [ "$(payload "$r" identity.oidc.role.openbao-peer-transit-keys.json)" = "$(jq -c -S -n --arg t "{\"openova_namespace\":$NS,\"openova_service_account\":$SA,\"openova_region\":\"$PA\"}" '{client_id: "openbao-peer-transit-keys", key: "openbao-peer-push", template: $t, ttl: "15m"}')" ] \
    || echo "T12 identity role openbao-peer-transit-keys: $(payload "$r" identity.oidc.role.openbao-peer-transit-keys.json)"
  [ "$(value "$r" identity.oidc.key.openbao-peer-push.json | jq -r '.allowed_client_ids[-1]')" = openbao-peer-transit-keys ] || echo "T12 the identity key does not allow client openbao-peer-transit-keys"
  probe="$({ grep -x -E "mount sys/auth/jwt-peer-$PB [^ ]+" "$TMP/t12-manifest" || true; } | cut -d' ' -f3)"
  pl="$(line_no "$TMP/t12-manifest" "write sys/policies/acl/transit-keys-peer-$PB $probe")"
  pr="$(line_no "$TMP/t12-manifest" "write auth/jwt-peer-$PB/role/transit-keys $probe")"
  [ -n "$probe" ] && [ -n "$pl" ] && [ -n "$pr" ] && [ "$pl" -lt "$pr" ] || echo "T12 the peer's policy and role are not written in that order on its discovery: ${pl:-none} ${pr:-none} ${probe:-none}"
  ! grep -q -E "jwt-peer-$PA|transit-keys-peer-$PA" "$TMP/t12-manifest" || echo "T12 region A trusts itself"
  may "$r" 'workload openbao-config-admin' 'read|create|update|patch|sudo' identity/oidc/token/openbao-peer-transit-keys | sed 's/^/T12 /'
}
peers "$TMP/peers.yaml"; extract "$TMP/peers.yaml" "$TMP/pr"
{ transit "$TMP/pr"; keys "$TMP/pr"; } > "$TMP/t.txt"
if [ ! -s "$TMP/t.txt" ]; then pass "T12 peers A and B, in A: workload signs with and reads its own keys and mints the transit-keys token; B's workload reads its own keys here, by a role bound to region B; no other policy mints the token or names transit/keys/"
else fail "T12 peers $(tr '\n' ';' < "$TMP/t.txt")"; fi
peers "$TMP/peers-nt.yaml" --set engines.transit=null; extract "$TMP/peers-nt.yaml" "$TMP/pnt"
if [ -s "$TMP/pnt/manifest" ] && grep -q -F "mount sys/auth/jwt-peer-$PB" "$TMP/pnt/manifest" && ! grep -r -q -F transit-keys "$TMP/pnt" \
  && [ "$(policy "$TMP/pnt" workload)" = "$(want_policy workload-notransit)" ]; then
  pass "T12 peers with engines.transit null: no transit line, no transit-keys policy, role or client"
else fail "T12 peers with engines.transit null: workload $(policy "$TMP/pnt" workload | tr '\n' ' ') $(grep -r -l -F transit-keys "$TMP/pnt" | tr '\n' ' ')"; fi
cp -r "$TMP/pr" "$TMP/m14"
jq -c 'del(.bound_claims)' "$TMP/pr/auth.jwt-peer-$PB.role.transit-keys.json" > "$TMP/m14/auth.jwt-peer-$PB.role.transit-keys.json" 2>/dev/null || true
transit "$TMP/m14" > "$TMP/v14.txt"; caught "a peer role transit-keys bound to no region" "T12 role transit-keys of jwt-peer-$PB" "$TMP/v14.txt"
cp -r "$TMP/pr" "$TMP/m15"
jq -c '.policy |= sub("\\.\\{\\{[^}]*openova_service_account\\}\\}"; "")' "$TMP/pr/sys.policies.acl.transit-keys-peer-$PB.json" > "$TMP/m15/sys.policies.acl.transit-keys-peer-$PB.json" 2>/dev/null || true
{ transit "$TMP/m15"; keys "$TMP/m15"; } > "$TMP/v15.txt"; caught "a peer read of every key of the namespace" "T10 policy transit-keys-peer-$PB.json names transit/keys/" "$TMP/v15.txt"
cp -r "$TMP/pr" "$TMP/m16"
jq -c '.policy += "path \"transit/keys/*\" {\n  capabilities = [\"read\"]\n}\n"' "$TMP/pr/sys.policies.acl.workload.json" > "$TMP/m16/sys.policies.acl.workload.json" 2>/dev/null || true
keys "$TMP/m16" > "$TMP/v16.txt"; caught "a workload read of every key" "T10 policy workload.json names transit/keys/" "$TMP/v16.txt"
cp -r "$TMP/pr" "$TMP/m17"
jq -c '.allowed_client_ids -= ["openbao-peer-transit-keys"]' "$TMP/pr/identity.oidc.key.openbao-peer-push.json" > "$TMP/m17/identity.oidc.key.openbao-peer-push.json" 2>/dev/null || true
transit "$TMP/m17" > "$TMP/v17.txt"; caught "an identity key without the client" "T12 the identity key does not allow" "$TMP/v17.txt"
cp -r "$TMP/pr" "$TMP/m18"
jq -c '.policy += "path \"identity/oidc/token/+\" {\n  capabilities = [\"read\"]\n}\n"' "$TMP/pr/sys.policies.acl.access-binder.json" > "$TMP/m18/sys.policies.acl.access-binder.json" 2>/dev/null || true
transit "$TMP/m18" > "$TMP/v18.txt"; caught "another policy that may mint the token" "T12 policy access-binder may identity/oidc/token/openbao-peer-transit-keys" "$TMP/v18.txt"
cp -r "$TMP/pr" "$TMP/m19"
jq -c '.template |= sub(",\"openova_service_account\":[^,]*"; "")' "$TMP/pr/identity.oidc.role.openbao-peer-transit-keys.json" > "$TMP/m19/identity.oidc.role.openbao-peer-transit-keys.json" 2>/dev/null || true
transit "$TMP/m19" > "$TMP/v19.txt"; caught "a token that names no service account" "T12 identity role openbao-peer-transit-keys" "$TMP/v19.txt"
# signers <directory>: one line per fault of T13: per policy but workload that
# may sign with the listed key a.x.sig, and per policy but workload, the
# peer's and the reconciler's that may read its public key.
signers() {
  may "$1" workload 'create|update|patch|sudo' transit/sign/a.x.sig | sed 's/^/T13 /'
  may "$1" "workload transit-keys-peer-$PB openbao-config-admin" 'read|create|update|patch|sudo' transit/keys/a.x.sig | sed 's/^/T13 /'
}
peers "$TMP/peers-k.yaml" --set 'transitKeys[0]=a/x/sig'; extract "$TMP/peers-k.yaml" "$TMP/pk"
{ signers "$TMP/pk"; signers "$TMP/k"; } > "$TMP/t13.txt"
if [ -s "$TMP/pk/sys.policies.acl.transit-keys-peer-$PB.json" ] && [ ! -s "$TMP/t13.txt" ]; then pass "T13 key a/x/sig listed, in A and in one region: only workload may sign with it; only workload, transit-keys-peer-$PB and the reconciler may read its public key"
else fail "T13 key a/x/sig listed: $(tr '\n' ';' < "$TMP/t13.txt")"; fi
cp -r "$TMP/pk" "$TMP/m20"
jq -c '.policy += "path \"transit/sign/*\" {\n  capabilities = [\"update\"]\n}\n"' "$TMP/pk/sys.policies.acl.transit-keys-peer-$PB.json" > "$TMP/m20/sys.policies.acl.transit-keys-peer-$PB.json" 2>/dev/null || true
signers "$TMP/m20" > "$TMP/v20.txt"; caught "a peer token that may sign" "T13 policy transit-keys-peer-$PB may transit/sign/a.x.sig" "$TMP/v20.txt"
cp -r "$TMP/pk" "$TMP/m21"
jq -c '.policy += "path \"transit/sign/+\" {\n  capabilities = [\"update\"]\n}\n"' "$TMP/pk/sys.policies.acl.access-binder.json" > "$TMP/m21/sys.policies.acl.access-binder.json" 2>/dev/null || true
signers "$TMP/m21" > "$TMP/v21.txt"; caught "another policy that may sign with the key" "T13 policy access-binder may transit/sign/a.x.sig" "$TMP/v21.txt"
cp -r "$TMP/pk" "$TMP/m22"
jq -c '.policy += "path \"transit/keys/+\" {\n  capabilities = [\"read\"]\n}\n"' "$TMP/pk/sys.policies.acl.access-binder.json" > "$TMP/m22/sys.policies.acl.access-binder.json" 2>/dev/null || true
signers "$TMP/m22" > "$TMP/v22.txt"; caught "another policy that may read the public key" "T13 policy access-binder may transit/keys/a.x.sig" "$TMP/v22.txt"

if [ "$FAIL" -ne 0 ]; then echo "FAIL: bp-openbao mounts, templated policies and generic roles"; exit 1; fi
echo "PASS: bp-openbao mounts, templated policies and generic roles"
