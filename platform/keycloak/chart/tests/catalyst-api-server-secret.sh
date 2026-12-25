#!/usr/bin/env bash
# catalyst-api-server-secret.sh — the client secret of realm client
# catalyst-api-server is one value in the store, one in every region, read as
# a file by every reader (SEC-224).
#
# Before SEC-224 the value was derived from the salt and written by this chart
# as Secret catalyst-kc-sa-credentials, then reflected to catalyst-system and
# copied by hand to the sso-bridge namespace. Since SEC-224 it is
# generatedSecrets.catalyst-api-server (platform/secrets-lib), rendered in
# sovereign mode only. The primary's seed Job writes it in its own store
# (seeded from the Secret earlier releases wrote, so an upgrade keeps it) and
# writes the reader copies of catalyst-system/catalyst-api-server (bp-catalyst-
# platform: catalyst-api) and sso-bridge/catalyst-api-server (bp-sso-bridge),
# both under key client-secret. The birth Job copies it below mounted/ for the
# realm import, which reads it as a file. A peer region receives the value by
# the PushSecret and its seed Job writes the two reader copies from it.
#
# Asserts:
#   1. sovereign mode: the seed Job's plan seeds the value from Secret
#      catalyst-kc-sa-credentials and writes exactly the two reader copies;
#      the birth Job copies it for account keycloak; SecretProviderClass
#      keycloak-sso-clients mounts it, and client catalyst-api-server of the
#      realm import names that file;
#   2. two regions: the primary pushes the value to the peers; the secondary
#      seeds nothing, writes the two reader copies from the value it received,
#      and without either birthReaders entry its render fails naming it;
#   3. no render holds a Secret catalyst-kc-sa-credentials,
#      catalyst-kc-master-admin-credentials or catalyst-api-server;
#   4. the Organization realm render (realmConfig.tenant) holds nothing of
#      catalyst-api-server's value.
#
# Usage:  platform/keycloak/chart/tests/catalyst-api-server-secret.sh
# Exit:   0 = correct, 1 = a finding. Runs with helm, yq (v4.44.3 in CI) and jq.
set -euo pipefail
shopt -s inherit_errexit

CHART="$(cd "$(dirname "$0")/.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
REGIONS='[{"cloudRegion":"me-east-215-a"},{"cloudRegion":"me-east-215-b"}]'
FILE='$(file:UTF-8:/var/run/secrets/openova/catalyst-api-server)'
READER_API='openova/apps/catalyst-system/catalyst-api-server/e1 0 0 reader:bp-catalyst-platform:client-secret self'
READER_SSO='openova/apps/sso-bridge/catalyst-api-server/e1 0 0 reader:bp-sso-bridge:client-secret self'

fail() { echo "FAIL: $*" >&2; exit 1; }

render() { # OUT [helm flags...]
  local out="$1"
  shift
  helm template keycloak "$CHART" --namespace keycloak \
    --set sovereignFQDN=hw00.omani.works \
    --set keycloak.postgresql.enabled=false --set keycloak.externalDatabase.host=pg.test --set keycloak.externalDatabase.existingSecret=keycloak-database-secret \
    "$@" >"$out" 2>"$out.err"
}
# plan RENDER JOB: the lines of the plan of the Job secrets-<JOB>-<hash>
plan() {
  J="$2" yq -N 'select(.kind == "ConfigMap" and (.metadata.name | test("-secrets-" + strenv(J) + "-[0-9a-f]{10}$"))) | .data.plan' "$1" | grep -v '^#' | grep . || true
}
has() { # FILE LINE
  grep -q -x -F "$2" "$1"
}
names() { # RENDER: kind and name of every object
  yq -N 'select(.kind != null) | .kind + " " + .metadata.name' "$1"
}

echo "=== SEC-224: the client secret of catalyst-api-server (bp-keycloak) ==="

# 1. sovereign mode, one region
render "$TMP/one.yaml" || fail "1: the render failed: $(cat "$TMP/one.yaml.err")"
plan "$TMP/one.yaml" seed >"$TMP/seed"
grep -F '/catalyst-api-server/' "$TMP/seed" >"$TMP/seed.api" || true
printf '%s\n' "openova/apps/keycloak/catalyst-api-server/e1 32 0 seed:catalyst-kc-sa-credentials/client-secret self" \
  "$READER_API" "$READER_SSO" >"$TMP/seed.want"
cmp -s <(sort "$TMP/seed.api") <(sort "$TMP/seed.want") \
  || fail "1: the seed plan of catalyst-api-server is not 'seeded from catalyst-kc-sa-credentials, then the two reader copies': $(tr '\n' '|' <"$TMP/seed.api")"
plan "$TMP/one.yaml" birth >"$TMP/birth"
grep -q -x -E 'keycloak/sa/keycloak/catalyst-api-server/e1 0 0 /etc/secrets-birth/copy-[0-9]+/password self' "$TMP/birth" \
  || fail "1: the birth Job does not copy catalyst-api-server below mounted/ for account keycloak"
yq -N 'select(.kind == "SecretProviderClass" and .metadata.name == "keycloak-sso-clients") | .spec.parameters.objects' "$TMP/one.yaml" \
  | yq -N '.[] | select(.objectName == "catalyst-api-server") | .secretPath + " " + .secretKey' >"$TMP/spc"
[ "$(cat "$TMP/spc")" = "mounted/data/keycloak/sa/keycloak/catalyst-api-server/e1 password" ] \
  || fail "1: SecretProviderClass keycloak-sso-clients does not mount catalyst-api-server from its copy: '$(cat "$TMP/spc")'"
yq -r 'select(.kind == "ConfigMap" and .metadata.name == "keycloak-sovereign-realm-config") | .data["sovereign-realm.json"]' "$TMP/one.yaml" >"$TMP/realm.json"
got="$(jq -r '[.clients[] | select(.clientId == "catalyst-api-server") | .secret] | if length == 1 then .[0] else "" end' "$TMP/realm.json")"
[ "$got" = "$FILE" ] || fail "1: client catalyst-api-server's secret is '$got', want $FILE"
echo "PASS 1: one region: seeded, reader copies written for bp-catalyst-platform and bp-sso-bridge, mounted for the realm import, which names the file"

# 2. two regions
printf "secretRegions:\n  selfRegion: me-east-215-a\n  regions: '%s'\n  regionRole: primary\n" "$REGIONS" >"$TMP/pri.yaml"
printf "secretRegions:\n  selfRegion: me-east-215-b\n  regions: '%s'\n  regionRole: secondary\n" "$REGIONS" >"$TMP/sec.yaml"
render "$TMP/a.yaml" -f "$TMP/pri.yaml" || fail "2: the primary's render failed: $(cat "$TMP/a.yaml.err")"
render "$TMP/b.yaml" -f "$TMP/sec.yaml" || fail "2: the secondary's render failed: $(cat "$TMP/b.yaml.err")"
names "$TMP/a.yaml" >"$TMP/a.names"
has "$TMP/a.names" "PushSecret catalyst-api-server-e1" || fail "2: the primary does not push catalyst-api-server to the peers"
plan "$TMP/b.yaml" seed >"$TMP/seed-b"
grep -F '/catalyst-api-server/' "$TMP/seed-b" >"$TMP/seed-b.api" || true
[ "$(wc -l <"$TMP/seed-b.api")" = 3 ] || fail "2: the secondary's seed plan of catalyst-api-server has not three lines: $(tr '\n' '|' <"$TMP/seed-b.api")"
head -1 "$TMP/seed-b.api" | grep -x -E 'openova/apps/keycloak/catalyst-api-server/e1 0 0 received:/etc/secrets-birth/copy-[0-9]+/password self' >/dev/null \
  || fail "2: the secondary does not first take catalyst-api-server from the value it received: $(tr '\n' '|' <"$TMP/seed-b.api")"
tail -n +2 "$TMP/seed-b.api" | sort >"$TMP/seed-b.readers"
printf '%s\n' "$READER_API" "$READER_SSO" | sort >"$TMP/readers.want"
cmp -s "$TMP/seed-b.readers" "$TMP/readers.want" \
  || fail "2: the secondary does not write exactly the two reader copies: $(tr '\n' '|' <"$TMP/seed-b.readers")"
if grep -q 'seed:' "$TMP/seed-b"; then fail "2: the secondary seeds a value: $(tr '\n' ' ' <"$TMP/seed-b")"; fi
for r in catalyst-system/catalyst-api-server sso-bridge/catalyst-api-server; do
  rest="$(yq -N -o=json -I=0 '[.openova.secrets.birthReaders[] | select(.namespace == "keycloak") | .readers[]]' "$CHART/values.yaml" | R="$r" jq -c '[.[] | select(. != env.R)]')"
  if render "$TMP/b0.yaml" -f "$TMP/sec.yaml" --set-json "openova.secrets.birthReaders=[{\"namespace\":\"keycloak\",\"readers\":$rest}]"; then
    fail "2: a secondary without the birthReaders entry $r rendered"
  fi
  grep -q -F "needs the entry {namespace: keycloak, readers: [..., $r]}" "$TMP/b0.yaml.err" \
    || fail "2: the refusal does not name the birthReaders entry $r: $(cat "$TMP/b0.yaml.err")"
done
echo "PASS 2: two regions: the primary pushes; the secondary writes both reader copies from the value it received, and needs each birthReaders entry"

# 3. no Secret of the value in any render
for f in one a b; do
  names "$TMP/$f.yaml" >"$TMP/$f.names"
  if grep -x -E 'Secret (catalyst-kc-sa-credentials|catalyst-kc-master-admin-credentials|catalyst-api-server)' "$TMP/$f.names"; then
    fail "3: render $f holds a Secret of catalyst-api-server's value"
  fi
done
echo "PASS 3: no render holds a Secret of catalyst-api-server's value"

# 4. the Organization realm render. Its values are required: an errored render
# holds nothing and would pass vacuously, so the render must succeed and be
# substantial.
render "$TMP/t.yaml" --set realmConfig.tenant.enabled=true --set realmConfig.tenant.realmName=org-acme \
  --set realmConfig.tenant.orgSlug=acme --set realmConfig.tenant.parentDomain=omani.homes --set realmConfig.tenant.subdomain=acme \
  || fail "4: the Organization realm render failed: $(cat "$TMP/t.yaml.err")"
[ "$(wc -c <"$TMP/t.yaml")" -ge 5000 ] || fail "4: the Organization realm render is too small to judge"
if grep -n -E 'catalyst-api-server/e1|catalyst-kc-sa-credentials' "$TMP/t.yaml"; then fail "4: the Organization realm render holds something of catalyst-api-server's value"; fi
names "$TMP/t.yaml" >"$TMP/t.names"
if grep -n -E '(PushSecret|ExternalSecret|Secret) catalyst-api-server' "$TMP/t.names"; then fail "4: the Organization realm render holds an object of catalyst-api-server's value"; fi
echo "PASS 4: the Organization realm render holds nothing of catalyst-api-server's value"

echo "=== ALL TESTS PASS ==="
