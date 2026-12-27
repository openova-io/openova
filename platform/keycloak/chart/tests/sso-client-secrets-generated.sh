#!/usr/bin/env bash
# SEC-221 — the secrets of the seven sign-on clients of the sovereign realm are
# generated in the store, never computed from the chart.
#
# Before SEC-221 each was the SHA-256 of the release name, the namespace and
# the client id (plus a salt where one was set). Now each is a value of
# generatedSecrets (platform/secrets-lib), mounted since SEC-341: the birth Job
# writes it once at mounted/keycloak/sa/keycloak/keycloak-sso-<client>/e1, no
# Secret holds it, the realm import Job mounts it as the file
# /var/run/secrets/openova/keycloak-sso-<client>, and keycloak-config-cli
# substitutes the placeholder $(file:UTF-8:<that file>) of the realm import
# with it.
#
# Asserts, on the chart as kit slot 09 installs it (release keycloak, namespace
# keycloak):
#   1. each client's secret in the realm import is exactly its placeholder;
#   2. each value is a line of the birth Job at its path, and no Secret,
#      ExternalSecret, Password or PushSecret of it is rendered;
#   3. the realm import Job sets substitution on and refuses an unresolved
#      placeholder, mounts SecretProviderClass keycloak-sso-clients, whose
#      objects read each value's path (and the copies of the pin broker's and
#      catalyst-api-server's client secrets, since SEC-224), read-only at the
#      files;
#      every placeholder of the import names a mounted file and every mounted
#      file has its placeholder;
#   4. two regions: no Job of either region logs in at the peer (reached over
#      the cluster mesh alone, after the primary's kit is Ready); the primary
#      writes each value in its own region and imports the realm; the
#      secondary generates nothing and renders no realm import Job;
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
REALM_CM="$REALM_CM" yq -r 'select(.kind == "ConfigMap" and .metadata.name == strenv(REALM_CM)) | .data["master-realm.json"]' "$TMP/one.yaml" >"$TMP/master.json"
jq -e '.realm == "master"' "$TMP/master.json" >/dev/null || fail "the import of realm master is not JSON of that realm"
cat "$TMP/realm.json" "$TMP/master.json" >"$TMP/imports"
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

# plan RENDER: the lines of the birth Job's plan (no comment)
plan() {
  B="$(yq -N 'select(.kind == "Job" and (.metadata.name | test("-secrets-birth-[0-9a-f]{10}$"))) | .metadata.name' "$1")" \
    yq -N 'select(.kind == "ConfigMap" and .metadata.name == strenv(B)) | .data.plan' "$1" | grep -v '^#' | grep . || true
}
SA="$(yq -N 'select(.kind == "Job" and .metadata.name == "keycloak-keycloak-config-cli") | .spec.template.spec.serviceAccountName' "$TMP/one.yaml")"
[ -n "$SA" ] || fail "the realm import Job names no account"

# 2. born in the store by the birth Job; no Secret of any kind
plan "$TMP/one.yaml" >"$TMP/plan"
for c in $CLIENTS; do
  n="keycloak-sso-$c"
  grep -q -x -F "keycloak/sa/$SA/$n/e1 32 0 - self" "$TMP/plan" || fail "2: the birth Job's plan has no line for $n at keycloak/sa/$SA/$n/e1"
  for k in Secret ExternalSecret Password PushSecret; do
    [ "$(count "$TMP/one.yaml" "$k" "$n")" = 0 ] && [ "$(count "$TMP/one.yaml" "$k" "$n-e1")" = 0 ] || fail "2: the render holds a $k of $n"
  done
done
echo "PASS 2: 7 values born by the birth Job below account $SA; no Secret, ExternalSecret, Password or PushSecret of them"

# 3. the realm import Job substitutes every placeholder from a mounted file
jq -e '[.containers[0].env[] | select(.name == "IMPORT_VARSUBSTITUTION_ENABLED") | .value] == ["true"]' "$TMP/pod.json" >/dev/null \
  || fail "3: the realm import Job does not set IMPORT_VARSUBSTITUTION_ENABLED=true"
jq -e '[.containers[0].env[] | select(.name == "IMPORT_VARSUBSTITUTION_UNDEFINEDISERROR") | .value] == ["true"]' "$TMP/pod.json" >/dev/null \
  || fail "3: the realm import Job does not refuse an unresolved placeholder"
jq -e --arg d "$DIR" '[.containers[0].volumeMounts[] | select(.mountPath == $d) | .name + "/" + (.readOnly | tostring)] == ["openova-sso-clients/true"]' "$TMP/pod.json" >/dev/null \
  || fail "3: the Job does not mount volume openova-sso-clients read-only at $DIR alone"
jq -e '[.volumes[] | select(.name == "openova-sso-clients") | .csi | .driver + "|" + (.readOnly | tostring) + "|" + .volumeAttributes.secretProviderClass] == ["secrets-store.csi.k8s.io|true|keycloak-sso-clients"]' "$TMP/pod.json" >/dev/null \
  || fail "3: volume openova-sso-clients is not the CSI volume of SecretProviderClass keycloak-sso-clients"
yq -N 'select(.kind == "SecretProviderClass" and .metadata.name == "keycloak-sso-clients") | .spec.parameters.objects' "$TMP/one.yaml" \
  | yq -N '.[] | .objectName + " " + .secretPath + " " + .secretKey' | sort >"$TMP/objects"
for n in $(for c in $CLIENTS; do printf 'keycloak-sso-%s ' "$c"; done) catalyst-pin-broker catalyst-api-server organization-realms; do printf '%s mounted/data/keycloak/sa/%s/%s/e1 password\n' "$n" "$SA" "$n"; done | sort >"$TMP/objects.want"
cmp -s "$TMP/objects" "$TMP/objects.want" || fail "3: the objects of SecretProviderClass keycloak-sso-clients are not each value's file at its path: $(diff "$TMP/objects.want" "$TMP/objects" | tr '\n' ' ')"
grep -o '\$(file:UTF-8:[^)]*)' "$TMP/imports" | sed -e "s#^\\\$(file:UTF-8:$DIR/##" -e 's/)$//' | sort -u >"$TMP/placeholders"
awk '{ print $1 }' "$TMP/objects" | sort -u >"$TMP/files"
[ "$(lines "$TMP/placeholders")" = 10 ] || fail "3: the two imports hold $(lines "$TMP/placeholders") file placeholders below $DIR, want 10"
cmp -s "$TMP/placeholders" "$TMP/files" || fail "3: the placeholders of the import and the files of the Job differ: $(diff "$TMP/placeholders" "$TMP/files" | tr '\n' ' ')"
grep -c '\$(' "$TMP/imports" >"$TMP/dollar"
[ "$(cat "$TMP/dollar")" = 10 ] || fail "3: an import holds a \$( that is not one of the 10 placeholders"
echo "PASS 3: the Job mounts each of the 7 values, the pin broker's, the catalyst-api-server client's (SEC-224) and the organization-realms client's (ADR-0050) as the file its placeholder names, and refuses an unresolved one"

# 4. two regions: each Job writes its own region only (a peer's OpenBao is
#    reached over the cluster mesh alone, which the parent connects after the
#    primary's kit is Ready: a Job that logs in at the peer first fails every
#    attempt on a fresh install); the primary is the one writer of each value
#    and the realm's one importer; the secondary births nothing and imports
#    nothing
printf "secretRegions:\n  selfRegion: me-east-215-a\n  regions: '%s'\n  regionRole: primary\n" "$REGIONS" >"$TMP/pri.yaml"
printf "secretRegions:\n  selfRegion: me-east-215-b\n  regions: '%s'\n  regionRole: secondary\n" "$REGIONS" >"$TMP/sec.yaml"
render "$TMP/a.yaml" -f "$TMP/pri.yaml" || fail "4: the primary's render failed: $(cat "$TMP/a.yaml.err")"
render "$TMP/b.yaml" -f "$TMP/sec.yaml" || fail "4: the secondary's render failed: $(cat "$TMP/b.yaml.err")"
plan "$TMP/a.yaml" >"$TMP/plan-a"
plan "$TMP/b.yaml" >"$TMP/plan-b"
for c in $CLIENTS; do
  grep -q -x -F "keycloak/sa/$SA/keycloak-sso-$c/e1 32 0 - self" "$TMP/plan-a" || fail "4: the primary's birth Job does not write keycloak-sso-$c in its own region alone"
  if grep -q -F "/keycloak-sso-$c/" "$TMP/plan-b"; then fail "4: the secondary's birth Job writes keycloak-sso-$c: it would make a second value"; fi
done
for f in a b; do
  awk 'NF >= 5 && $5 != "self"' "$TMP/plan-$f" >"$TMP/reach-$f"
  [ "$(lines "$TMP/reach-$f")" = 0 ] || fail "4: a plan line of region $f reaches the peers, unreachable until the mesh exists: $(tr '\n' ' ' <"$TMP/reach-$f")"
  yq -N 'select(.kind == "Job" and (.metadata.name | test("-secrets-(birth|seed)-[0-9a-f]{10}$"))) | .spec.template.spec.containers[0].env[] | select(.name == "PEERS") | .value' "$TMP/$f.yaml" | grep . >"$TMP/peers-$f" || true
  [ "$(lines "$TMP/peers-$f")" = 0 ] || fail "4: a Job of region $f logs in at the peers $(tr '\n' ' ' <"$TMP/peers-$f")"
done
[ "$(count "$TMP/a.yaml" Job "$JOB")" = 1 ] || fail "4: the primary renders no realm import Job $JOB"
[ "$(count "$TMP/b.yaml" Job "$JOB")" = 0 ] || fail "4: the secondary renders the realm import Job $JOB: the primary imports the one realm of the database the regions share"
[ "$(count "$TMP/b.yaml" SecretProviderClass keycloak-sso-clients)" = 0 ] || fail "4: the secondary renders SecretProviderClass keycloak-sso-clients, whose paths it never writes"
yq -N 'select(.kind == "Password" or .kind == "PushSecret") | .metadata.name' "$TMP/a.yaml" "$TMP/b.yaml" | grep '^keycloak-sso-' >"$TMP/ab.names" || true
yq -N 'select(.kind == "Password" or .kind == "PushSecret") | .metadata.name' "$TMP/b.yaml" >>"$TMP/ab.names"
n=$(lines "$TMP/ab.names")
[ "$n" = 0 ] || fail "4: $n Password or PushSecret objects of a sign-on client secret, or in the secondary: $(tr '\n' ' ' <"$TMP/ab.names")"
echo "PASS 4: two regions: every Job writes its own region only; the primary births each value and imports the realm; the secondary births and imports nothing"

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
