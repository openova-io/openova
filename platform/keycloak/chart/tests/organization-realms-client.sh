#!/usr/bin/env bash
# organization-realms-client.sh: the one account that makes an Organization's
# realm has the right to do that and no other (ADR-0050).
#
# Keycloak lets nobody make a realm but an account of realm master. The chart
# imports one client into realm master, organization-realms, whose service
# account holds realm role create-realm alone: it may make a realm and
# administer the realms it made itself, and no other realm answers it. Its
# secret is a generated value: the seed Job writes it in the store and the
# reader copy of catalyst-system/organization-realms, which the
# organization-controller (bp-catalyst-platform) reads as a file.
#
# Asserts:
#   1. one region: the import of realm master holds that client and its account
#      and nothing else, with create-realm as the only role and tokens that do
#      not grow with the number of realms; the secret is the mounted file; the
#      seed Job writes the value and its one reader copy; in realm sovereign
#      only an administrator changes a person's address;
#   2. two regions: the primary pushes the value; the secondary seeds none and
#      writes the reader copy from what it received, and its render fails
#      without the birthReaders entry;
#   3. nobody outside namespace keycloak reads the administrator's password, no
#      Secret of the value is rendered, and the values offer no list of
#      Organization realms and no salt;
#   4. the render of an Organization's own Keycloak holds nothing of it.
#
# Usage:  platform/keycloak/chart/tests/organization-realms-client.sh
# Exit:   0 = correct, 1 = a finding. Runs with helm, yq (v4.44.3 in CI) and jq.
set -euo pipefail
shopt -s inherit_errexit

CHART="$(cd "$(dirname "$0")/.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
REGIONS='[{"cloudRegion":"region-a"},{"cloudRegion":"region-b"}]'
FILE='$(file:UTF-8:/var/run/secrets/openova/organization-realms)'
READER='openova/apps/catalyst-system/organization-realms/e1 0 0 reader:bp-catalyst-platform:client-secret self'

fail() { echo "FAIL: $*" >&2; exit 1; }

render() { # OUT [helm flags...]
  local out="$1"
  shift
  helm template keycloak "$CHART" --namespace keycloak \
    --set sovereignFQDN=hw00.omani.works \
    --set keycloak.postgresql.enabled=false --set keycloak.externalDatabase.host=pg.test --set keycloak.externalDatabase.existingSecret=keycloak-database-secret \
    "$@" >"$out" 2>"$out.err"
}
plan() { # RENDER JOB: the lines of the plan of the Job secrets-<JOB>-<hash>
  J="$2" yq -N 'select(.kind == "ConfigMap" and (.metadata.name | test("-secrets-" + strenv(J) + "-[0-9a-f]{10}$"))) | .data.plan' "$1" | grep -v '^#' | grep . || true
}
names() { # RENDER: kind and name of every object
  yq -N 'select(.kind != null) | .kind + " " + .metadata.name' "$1"
}

echo "=== ADR-0050: the client that makes the Organizations' realms (bp-keycloak) ==="

# 1. one region
render "$TMP/one.yaml" || fail "1: the render failed: $(cat "$TMP/one.yaml.err")"
yq -r 'select(.kind == "ConfigMap" and .metadata.name == "keycloak-sovereign-realm-config") | .data["master-realm.json"]' "$TMP/one.yaml" >"$TMP/master.json"
jq -e --arg f "$FILE" '
  (keys == ["clients", "realm", "users"]) and .realm == "master"
  and (.clients | length == 1) and (.users | length == 1)
  and (.clients[0] | .clientId == "organization-realms" and .secret == $f
       and .serviceAccountsEnabled == true and .publicClient == false
       and .standardFlowEnabled == false and .implicitFlowEnabled == false and .directAccessGrantsEnabled == false
       and .fullScopeAllowed == true and (.defaultClientScopes | index("roles") != null)
       and .attributes["client.use.lightweight.access.token.enabled"] == "true")
  and (.users[0] | .serviceAccountClientId == "organization-realms" and .realmRoles == ["create-realm"] and (has("clientRoles") | not))
' "$TMP/master.json" >/dev/null || fail "1: the import of realm master is not the one client organization-realms whose account holds create-realm alone and whose tokens stay small: $(jq -c 'del(.clients[].description)' "$TMP/master.json")"
yq -r 'select(.kind == "ConfigMap" and .metadata.name == "keycloak-sovereign-realm-config") | .data["sovereign-realm.json"]' "$TMP/one.yaml" >"$TMP/sovereign.json"
editors="$(jq -c '[.. | objects | select(.providerId? == "declarative-user-profile") | .config["kc.user.profile.config"][0] | fromjson | .attributes[] | select(.name == "email") | .permissions.edit]' "$TMP/sovereign.json")"
[ "$editors" = '[["admin"]]' ] || fail "1: in realm sovereign the address of an account is edited by $editors, want an administrator alone: an Organization knows its owners by it"
plan "$TMP/one.yaml" seed >"$TMP/seed"
grep -F '/organization-realms/' "$TMP/seed" | sort >"$TMP/seed.got" || true
printf '%s\n' 'openova/apps/keycloak/organization-realms/e1 32 0 seed:organization-realms/password self' "$READER" | sort >"$TMP/seed.want"
cmp -s "$TMP/seed.got" "$TMP/seed.want" || fail "1: the seed plan of organization-realms: $(tr '\n' '|' <"$TMP/seed.got")"
plan "$TMP/one.yaml" birth >"$TMP/birth"
grep -q -x -E 'keycloak/sa/keycloak/organization-realms/e1 0 0 /etc/secrets-birth/copy-[0-9]+/password self' "$TMP/birth" \
  || fail "1: the birth Job does not copy organization-realms below mounted/ for account keycloak"
yq -N 'select(.kind == "SecretProviderClass" and .metadata.name == "keycloak-sso-clients") | .spec.parameters.objects' "$TMP/one.yaml" \
  | yq -N '.[] | select(.objectName == "organization-realms") | .secretPath + " " + .secretKey' >"$TMP/spc"
[ "$(cat "$TMP/spc")" = "mounted/data/keycloak/sa/keycloak/organization-realms/e1 password" ] \
  || fail "1: the realm import does not mount organization-realms from its copy: '$(cat "$TMP/spc")'"
echo "PASS 1: realm master gets one client whose account may make realms and nothing else, with small tokens; its secret is a mounted file with one reader copy; a person's address is changed by an administrator only"

# 2. two regions
printf "secretRegions:\n  selfRegion: region-a\n  regions: '%s'\n  regionRole: primary\n" "$REGIONS" >"$TMP/pri.yaml"
printf "secretRegions:\n  selfRegion: region-b\n  regions: '%s'\n  regionRole: secondary\n" "$REGIONS" >"$TMP/sec.yaml"
render "$TMP/a.yaml" -f "$TMP/pri.yaml" || fail "2: the primary's render failed: $(cat "$TMP/a.yaml.err")"
render "$TMP/b.yaml" -f "$TMP/sec.yaml" || fail "2: the secondary's render failed: $(cat "$TMP/b.yaml.err")"
names "$TMP/a.yaml" >"$TMP/a.names"
grep -q -x -F 'PushSecret organization-realms-e1' "$TMP/a.names" || fail "2: the primary does not push organization-realms to the peers"
plan "$TMP/b.yaml" seed >"$TMP/seed-b"
grep -F '/organization-realms/' "$TMP/seed-b" >"$TMP/seed-b.got" || true
[ "$(wc -l <"$TMP/seed-b.got")" = 2 ] && grep -q -x -F "$READER" "$TMP/seed-b.got" \
  && grep -q -x -E 'openova/apps/keycloak/organization-realms/e1 0 0 received:/etc/secrets-birth/copy-[0-9]+/password self' "$TMP/seed-b.got" \
  || fail "2: the secondary does not write the reader copy from the value it received: $(tr '\n' '|' <"$TMP/seed-b.got")"
rest="$(yq -N -o=json -I=0 '[.openova.secrets.birthReaders[] | select(.namespace == "keycloak") | .readers[]]' "$CHART/values.yaml" | jq -c '[.[] | select(. != "catalyst-system/organization-realms")]')"
if render "$TMP/b0.yaml" -f "$TMP/sec.yaml" --set-json "openova.secrets.birthReaders=[{\"namespace\":\"keycloak\",\"readers\":$rest}]"; then
  fail "2: a secondary without the birthReaders entry catalyst-system/organization-realms rendered"
fi
grep -q -F 'needs the entry {namespace: keycloak, readers: [..., catalyst-system/organization-realms]}' "$TMP/b0.yaml.err" \
  || fail "2: the refusal does not name the birthReaders entry: $(cat "$TMP/b0.yaml.err")"
echo "PASS 2: two regions: the primary pushes; the secondary writes the reader copy from the value it received"

# 3. nothing beside it
for f in one a b; do
  names "$TMP/$f.yaml" >"$TMP/$f.names"
  if grep -x -F 'Secret organization-realms' "$TMP/$f.names"; then fail "3: render $f holds a Secret of the value"; fi
  plan "$TMP/$f.yaml" seed >"$TMP/$f.seed"
  if grep -E '^openova/apps/[^/]+/keycloak-admin/' "$TMP/$f.seed" | grep -v '^openova/apps/keycloak/'; then
    fail "3: render $f gives the administrator's password to a reader outside namespace keycloak"
  fi
done
[ "$(yq '(has("tenantRealms") or has("sso"))' "$CHART/values.yaml")" = false ] || fail "3: the values still offer tenantRealms or sso"
echo "PASS 3: no Secret of the value, no reader of the administrator's password, no list of realms and no salt in the values"

# 4. the render of an Organization's own Keycloak must succeed and be
# substantial: an errored render holds nothing and would pass.
render "$TMP/t.yaml" --set realmConfig.tenant.enabled=true --set realmConfig.tenant.realmName=org-acme \
  --set realmConfig.tenant.orgSlug=acme --set realmConfig.tenant.parentDomain=omani.homes --set realmConfig.tenant.subdomain=acme \
  || fail "4: the render of an Organization's own Keycloak failed: $(cat "$TMP/t.yaml.err")"
[ "$(wc -c <"$TMP/t.yaml")" -ge 5000 ] || fail "4: that render is too small to judge"
if grep -n -F 'organization-realms' "$TMP/t.yaml"; then fail "4: an Organization's own Keycloak gets something of organization-realms"; fi
echo "PASS 4: an Organization's own Keycloak gets nothing of it"

echo "=== ALL TESTS PASS ==="
