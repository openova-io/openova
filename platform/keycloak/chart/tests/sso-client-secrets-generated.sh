#!/usr/bin/env bash
# SEC-221 — the secrets of the seven sign-on clients of the sovereign realm are
# generated in the store, never computed from the chart.
#
# Before SEC-221 each was the SHA-256 of the release name, the namespace and
# the client id (plus a salt where one was set). Now each is a value of
# generatedSecrets (platform/secrets-lib): a Password generator and a
# PushSecret write it once at openova/apps/keycloak/keycloak-sso-<client>/e1,
# ExternalSecret keycloak-sso-<client> writes Secret keycloak-sso-<client>
# (key password), the realm import Job mounts that key as the file
# /var/run/secrets/openova/keycloak-sso-<client>, and keycloak-config-cli
# substitutes the placeholder $(file:UTF-8:<that file>) of the realm import
# with it.
#
# Asserts, on the chart as kit slot 09 installs it (release keycloak, namespace
# keycloak):
#   1. each client's secret in the realm import is exactly its placeholder;
#   2. each value is born by a Password and a PushSecret into SecretStore
#      openbao at its path, and ExternalSecret keycloak-sso-<client> writes
#      Secret keycloak-sso-<client> from that path, with register id
#      keycloak-sso-client-secrets;
#   3. the realm import Job sets substitution on and refuses an unresolved
#      placeholder, mounts key password of each Secret at its file, read-only;
#      every placeholder of the import names a mounted file and every mounted
#      file has its placeholder;
#   4. two regions: the primary also pushes each value to the peer's store
#      (ClusterSecretStore vault-<peer>); the secondary generates nothing and
#      renders the seven ExternalSecrets only;
#   5. tenant mode renders no generated value and its realm holds no
#      placeholder;
#   6. a region role other than primary and secondary is refused.
#
# Runs with helm, yq (v4.44.3 in CI) and jq; plain selections, no slices.
set -euo pipefail
shopt -s inherit_errexit

CHART_DIR="$(cd "$(dirname "$0")/.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

CLIENTS="grafana gitea harbor openbao guacamole powerdns-admin hubble-ui"
REALM_CM="keycloak-sovereign-realm-config"
JOB="keycloak-keycloak-config-cli"
DIR="/var/run/secrets/openova"
REGIONS='[{"cloudRegion":"me-east-215-a"},{"cloudRegion":"me-east-215-b"}]'

fail() { echo "FAIL: $*" >&2; exit 1; }

render() { # OUT [helm flags...]
  local out="$1"
  shift
  helm template keycloak "$CHART_DIR" --namespace keycloak \
    --set sovereignFQDN=hw00.omani.works \
    --set keycloak.postgresql.enabled=false --set keycloak.externalDatabase.host=pg.test --set keycloak.externalDatabase.existingSecret=keycloak-database-secret \
    "$@" >"$out" 2>"$out.err"
}
lines() { # FILE: how many non-empty lines (0 for none)
  grep -c . "$1" || true
}
count() { # RENDER KIND NAME: how many objects of that kind and name
  K="$2" N="$3" yq -N 'select(.kind == strenv(K) and .metadata.name == strenv(N)) | .metadata.name' "$1" >"$TMP/count.out"
  lines "$TMP/count.out"
}

echo "=== SEC-221 sign-on client secrets generated (bp-keycloak) ==="
render "$TMP/one.yaml" || fail "the render failed: $(cat "$TMP/one.yaml.err")"
REALM_CM="$REALM_CM" yq -r 'select(.kind == "ConfigMap" and .metadata.name == strenv(REALM_CM)) | .data["sovereign-realm.json"]' "$TMP/one.yaml" >"$TMP/realm.json"
jq -e . "$TMP/realm.json" >/dev/null || fail "the realm import is not JSON"
JOB="$JOB" yq -o=json 'select(.kind == "Job" and .metadata.name == strenv(JOB))' "$TMP/one.yaml" >"$TMP/job.json"
jq -s 'if length == 1 then .[0].spec.template.spec else null end' "$TMP/job.json" >"$TMP/pod.json"
jq -e '.containers | length == 1' "$TMP/pod.json" >/dev/null || fail "the render holds no Job $JOB with one container"

# 1. the placeholder, and nothing else, is each client's secret
for c in $CLIENTS; do
  want="\$(file:UTF-8:$DIR/keycloak-sso-$c)"
  got=$(jq -r --arg c "$c" '[.clients[] | select(.clientId == $c) | .secret // ""] | if length == 1 then .[0] else "" end' "$TMP/realm.json")
  [ "$got" = "$want" ] || fail "1: client $c has no single secret equal to $want"
done
echo "PASS 1: each of the 7 sign-on clients' secret is its placeholder"

# 2. born in the store, written to a Secret by an ExternalSecret
for c in $CLIENTS; do
  n="keycloak-sso-$c"
  path="openova/apps/keycloak/$n/e1"
  [ "$(count "$TMP/one.yaml" Password "$n-e1")" = 1 ] || fail "2: no Password $n-e1"
  N="$n-e1" yq -o=json 'select(.kind == "PushSecret" and .metadata.name == strenv(N))' "$TMP/one.yaml" >"$TMP/push.json"
  jq -e --arg n "$n-e1" --arg p "$path" '.metadata.namespace == "keycloak" and .spec.updatePolicy == "IfNotExists"
      and ([.spec.secretStoreRefs[] | .kind + "/" + .name] == ["SecretStore/openbao"])
      and .spec.selector.generatorRef.kind == "Password" and .spec.selector.generatorRef.name == $n
      and ([.spec.data[] | .match.remoteRef.remoteKey] == [$p])' "$TMP/push.json" >/dev/null \
    || fail "2: PushSecret $n-e1 does not push its Password to SecretStore openbao at $path alone"
  N="$n" yq -o=json 'select(.kind == "ExternalSecret" and .metadata.name == strenv(N))' "$TMP/one.yaml" >"$TMP/es.json"
  jq -e --arg n "$n" --arg p "$path" '.metadata.namespace == "keycloak" and .spec.target.name == $n
      and .metadata.annotations["secrets.openova.io/register-id"] == "keycloak-sso-client-secrets"
      and .spec.secretStoreRef.kind == "SecretStore" and .spec.secretStoreRef.name == "openbao"
      and ([.spec.data[] | .secretKey + "=" + .remoteRef.key + "#" + .remoteRef.property] == ["password=" + $p + "#password"])' "$TMP/es.json" >/dev/null \
    || fail "2: ExternalSecret $n does not write Secret $n key password from $path"
done
[ "$(count "$TMP/one.yaml" SecretStore openbao)" = 1 ] || fail "2: no SecretStore openbao in namespace keycloak"
[ "$(count "$TMP/one.yaml" ServiceAccount eso-reader)" = 1 ] || fail "2: no ServiceAccount eso-reader"
echo "PASS 2: 7 values born by Password and PushSecret, each written to its Secret by an ExternalSecret"

# 3. the realm import Job substitutes every placeholder from a mounted file
jq -e '[.containers[0].env[] | select(.name == "IMPORT_VARSUBSTITUTION_ENABLED") | .value] == ["true"]' "$TMP/pod.json" >/dev/null \
  || fail "3: the realm import Job does not set IMPORT_VARSUBSTITUTION_ENABLED=true"
jq -e '[.containers[0].env[] | select(.name == "IMPORT_VARSUBSTITUTION_UNDEFINEDISERROR") | .value] == ["true"]' "$TMP/pod.json" >/dev/null \
  || fail "3: the realm import Job does not refuse an unresolved placeholder"
jq -e --arg d "$DIR" '[.containers[0].volumeMounts[] | select(.mountPath == $d) | .name + "/" + (.readOnly | tostring)] == ["openova-sso-client-secrets/true"]' "$TMP/pod.json" >/dev/null \
  || fail "3: the Job does not mount volume openova-sso-client-secrets read-only at $DIR alone"
jq -r '.volumes[] | select(.name == "openova-sso-client-secrets") | .projected.sources[] | .secret | .name + " " + (.optional | tostring) + " " + ([.items[] | .key + ">" + .path] | join(","))' "$TMP/pod.json" | sort >"$TMP/sources"
for c in $CLIENTS; do printf 'keycloak-sso-%s true password>keycloak-sso-%s\n' "$c" "$c"; done | sort >"$TMP/sources.want"
cmp -s "$TMP/sources" "$TMP/sources.want" || fail "3: the projected volume is not key password of each of the 7 Secrets at its file: $(diff "$TMP/sources.want" "$TMP/sources" | tr '\n' ' ')"
grep -o '\$(file:UTF-8:[^)]*)' "$TMP/realm.json" | sed -e "s#^\\\$(file:UTF-8:$DIR/##" -e 's/)$//' | sort -u >"$TMP/placeholders"
awk '{ sub(/^password>/, "", $3); print $3 }' "$TMP/sources" | sort -u >"$TMP/files"
[ "$(lines "$TMP/placeholders")" = 7 ] || fail "3: the realm import holds $(lines "$TMP/placeholders") file placeholders below $DIR, want 7"
cmp -s "$TMP/placeholders" "$TMP/files" || fail "3: the placeholders of the import and the files of the Job differ: $(diff "$TMP/placeholders" "$TMP/files" | tr '\n' ' ')"
grep -c '\$(' "$TMP/realm.json" >"$TMP/dollar"
[ "$(cat "$TMP/dollar")" = 7 ] || fail "3: the realm import holds a \$( that is not one of the 7 placeholders"
echo "PASS 3: the Job mounts each of the 7 values as the file its placeholder names, and refuses an unresolved one"

# 4. one value in every region: the primary pushes to the peer, the secondary waits
cat >"$TMP/pri.yaml" <<EOF
secretRegions:
  selfRegion: me-east-215-a
  regions: '$REGIONS'
  regionRole: primary
EOF
cat >"$TMP/sec.yaml" <<EOF
secretRegions:
  selfRegion: me-east-215-b
  regions: '$REGIONS'
  regionRole: secondary
EOF
render "$TMP/a.yaml" -f "$TMP/pri.yaml" || fail "4: the primary's render failed: $(cat "$TMP/a.yaml.err")"
render "$TMP/b.yaml" -f "$TMP/sec.yaml" || fail "4: the secondary's render failed: $(cat "$TMP/b.yaml.err")"
for c in $CLIENTS; do
  N="keycloak-sso-$c-e1" yq -o=json 'select(.kind == "PushSecret" and .metadata.name == strenv(N))' "$TMP/a.yaml" >"$TMP/push-a.json"
  jq -e -s 'length == 1 and ([.[0].spec.secretStoreRefs[] | .kind + "/" + .name] == ["SecretStore/openbao", "ClusterSecretStore/vault-me-east-215-b"])' "$TMP/push-a.json" >/dev/null \
    || fail "4: the primary renders no single PushSecret keycloak-sso-$c-e1 that pushes to its own store and to vault-me-east-215-b"
  [ "$(count "$TMP/b.yaml" ExternalSecret "keycloak-sso-$c")" = 1 ] || fail "4: the secondary renders no ExternalSecret keycloak-sso-$c"
done
yq -N 'select(.kind == "Password" or .kind == "PushSecret") | .metadata.name' "$TMP/b.yaml" >"$TMP/b.names"
n=$(lines "$TMP/b.names")
[ "$n" = 0 ] || fail "4: the secondary renders $n Password or PushSecret objects: it would generate a second value"
echo "PASS 4: the primary pushes each value to the peer's store too; the secondary only reads"

# 5. tenant mode: no generated value, no placeholder
render "$TMP/t.yaml" --set realmConfig.tenant.enabled=true --set realmConfig.tenant.subdomain=acme \
  --set realmConfig.tenant.realmName=org-acme --set realmConfig.tenant.parentDomain=omani.homes \
  || fail "5: the tenant render failed: $(cat "$TMP/t.yaml.err")"
yq -N 'select(.kind == "Password" or .kind == "PushSecret" or .kind == "ExternalSecret" or .kind == "SecretStore") | .metadata.name' "$TMP/t.yaml" >"$TMP/t.names"
n=$(lines "$TMP/t.names")
[ "$n" = 0 ] || fail "5: tenant mode renders $n generated-secret objects"
REALM_CM="$REALM_CM" yq -r 'select(.kind == "ConfigMap" and .metadata.name == strenv(REALM_CM)) | .data | to_entries | .[0].value' "$TMP/t.yaml" >"$TMP/trealm.json"
jq -e . "$TMP/trealm.json" >/dev/null || fail "5: tenant mode renders no realm import"
if grep -q '\$(' "$TMP/trealm.json"; then fail "5: the tenant realm holds a placeholder that its Job could not fill"; fi
echo "PASS 5: tenant mode renders no generated value and no placeholder"

# 6. a wrong region role is refused
if render "$TMP/bad.yaml" --set secretRegions.regionRole=leader; then fail "6: region role leader rendered"; fi
grep -q 'secretRegions.regionRole is "leader", neither primary nor secondary' "$TMP/bad.yaml.err" || fail "6: the refusal does not say why: $(cat "$TMP/bad.yaml.err")"
echo "PASS 6: a region role other than primary and secondary is refused"

echo "=== ALL TESTS PASS ==="
