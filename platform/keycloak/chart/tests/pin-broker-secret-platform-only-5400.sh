#!/usr/bin/env bash
# pin-broker-secret-platform-only-5400.sh — the client secret of identity
# provider catalyst-pin is a platform value in the store, one in every region,
# and no per-Organization release can touch it (#5400, SEC-224).
#
# #5400: Secret catalyst-pin-broker-credentials carried reflector annotations
# targeting catalyst-system. bp-keycloak installs per Organization as well as
# at platform tier, so a per-Organization release rendered it and reflected its own copy
# over the platform's: last writer wins, catalyst-api presented a secret
# Keycloak did not hold, and every application federating through the pin
# broker got 401 invalid_client. It looked like a flake, green or red by the
# order the Organizations were created in.
#
# Since SEC-224 no Secret of this chart holds the value and it is computed
# from nothing: it is generatedSecrets.catalyst-pin-broker (platform/secrets-lib),
# rendered in sovereign mode only. The primary's seed Job writes it in its own
# store (seeded from the Secret earlier releases wrote, so an upgrade keeps it)
# and writes the reader copy of catalyst-system/catalyst-pin-broker, which
# bp-catalyst-platform syncs for catalyst-api; the birth Job copies it below
# mounted/ for the realm import, which reads it as a file. A peer region
# receives the value by the PushSecret and its seed Job writes the reader copy
# from it, as role secrets-birth-readers-keycloak, which bp-openbao makes for
# the paths of birthReaders alone.
#
# Asserts:
#   1. sovereign mode: the seed Job's plan seeds the value from Secret
#      catalyst-pin-broker-credentials and writes the reader copy for
#      bp-catalyst-platform; the birth Job copies it for account keycloak;
#      SecretProviderClass keycloak-sso-clients mounts it, and provider
#      catalyst-pin of the realm import names that file;
#   2. two regions: the primary pushes the value to the peers; the secondary
#      seeds nothing, writes the reader copy from the value it received (the
#      Secret its ExternalSecret writes, read as a volume) as role
#      secrets-birth-readers-keycloak, and without the birthReaders entry its
#      render fails naming it;
#   3. no render holds a Secret catalyst-pin-broker-credentials or
#      catalyst-pin-broker, and nothing of the pin broker carries a reflector
#      annotation;
#   4. the Organization realm render holds nothing of the pin broker and no reflector
#      annotation at all;
#   5. kit slot 08 gives bp-openbao, for namespace keycloak, exactly the
#      readers of this chart's openova.secrets.birthReaders, so the store makes
#      role secrets-birth-readers-keycloak for every reader copy a peer's seed
#      Job writes, and for no other path.
#
# Usage:  platform/keycloak/chart/tests/pin-broker-secret-platform-only-5400.sh
# Exit:   0 = correct, 1 = a finding. Runs with helm, yq (v4.44.3 in CI), jq
#         and sed.
set -euo pipefail
shopt -s inherit_errexit

CHART="$(cd "$(dirname "$0")/.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
REGIONS='[{"cloudRegion":"me-east-215-a"},{"cloudRegion":"me-east-215-b"}]'
FILE='$(file:UTF-8:/var/run/secrets/openova/catalyst-pin-broker)'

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

echo "=== #5400 / SEC-224: the pin broker's client secret (bp-keycloak) ==="

# 1. sovereign mode, one region
render "$TMP/one.yaml" || fail "1: the render failed: $(cat "$TMP/one.yaml.err")"
plan "$TMP/one.yaml" seed >"$TMP/seed"
has "$TMP/seed" "openova/apps/keycloak/catalyst-pin-broker/e1 32 0 seed:catalyst-pin-broker-credentials/client-secret self" \
  || fail "1: the seed Job does not seed catalyst-pin-broker from Secret catalyst-pin-broker-credentials: $(tr '\n' ' ' <"$TMP/seed")"
has "$TMP/seed" "openova/apps/catalyst-system/catalyst-pin-broker/e1 0 0 reader:bp-catalyst-platform:client-secret self" \
  || fail "1: the seed Job writes no reader copy of catalyst-system/catalyst-pin-broker for bp-catalyst-platform"
plan "$TMP/one.yaml" birth >"$TMP/birth"
grep -q -x -E 'keycloak/sa/keycloak/catalyst-pin-broker/e1 0 0 /etc/secrets-birth/copy-[0-9]+/password self' "$TMP/birth" \
  || fail "1: the birth Job does not copy catalyst-pin-broker below mounted/ for account keycloak"
yq -N 'select(.kind == "SecretProviderClass" and .metadata.name == "keycloak-sso-clients") | .spec.parameters.objects' "$TMP/one.yaml" \
  | yq -N '.[] | select(.objectName == "catalyst-pin-broker") | .secretPath + " " + .secretKey' >"$TMP/spc"
[ "$(cat "$TMP/spc")" = "mounted/data/keycloak/sa/keycloak/catalyst-pin-broker/e1 password" ] \
  || fail "1: SecretProviderClass keycloak-sso-clients does not mount catalyst-pin-broker from its copy: '$(cat "$TMP/spc")'"
yq -r 'select(.kind == "ConfigMap" and .metadata.name == "keycloak-sovereign-realm-config") | .data["sovereign-realm.json"]' "$TMP/one.yaml" >"$TMP/realm.json"
got="$(jq -r '[.identityProviders[] | select(.alias == "catalyst-pin") | .config.clientSecret] | if length == 1 then .[0] else "" end' "$TMP/realm.json")"
[ "$got" = "$FILE" ] || fail "1: provider catalyst-pin's client secret is '$got', want $FILE"
echo "PASS 1: one region: seeded, reader copy written for bp-catalyst-platform, mounted for the realm import, which names the file"

# 2. two regions
printf "secretRegions:\n  selfRegion: me-east-215-a\n  regions: '%s'\n  regionRole: primary\n" "$REGIONS" >"$TMP/pri.yaml"
printf "secretRegions:\n  selfRegion: me-east-215-b\n  regions: '%s'\n  regionRole: secondary\n" "$REGIONS" >"$TMP/sec.yaml"
render "$TMP/a.yaml" -f "$TMP/pri.yaml" || fail "2: the primary's render failed: $(cat "$TMP/a.yaml.err")"
render "$TMP/b.yaml" -f "$TMP/sec.yaml" || fail "2: the secondary's render failed: $(cat "$TMP/b.yaml.err")"
names "$TMP/a.yaml" >"$TMP/a.names"
has "$TMP/a.names" "PushSecret catalyst-pin-broker-e1" || fail "2: the primary does not push catalyst-pin-broker to the peers"
plan "$TMP/b.yaml" seed >"$TMP/seed-b"
cat >"$TMP/seed-b.want" <<'EOF'
openova/apps/keycloak/catalyst-pin-broker/e1 0 0 received:/etc/secrets-birth/copy-1/password self
openova/apps/catalyst-system/catalyst-pin-broker/e1 0 0 reader:bp-catalyst-platform:client-secret self
EOF
grep -F 'catalyst-pin-broker' "$TMP/seed-b" >"$TMP/seed-b.pin" || true
cmp -s "$TMP/seed-b.pin" "$TMP/seed-b.want" || fail "2: the secondary's seed plan of the pin broker is not 'received, then the reader copy': $(tr '\n' ' ' <"$TMP/seed-b.pin")"
if grep -q 'seed:' "$TMP/seed-b"; then fail "2: the secondary seeds a value: $(tr '\n' ' ' <"$TMP/seed-b")"; fi
yq -N 'select(.kind == "Job" and (.metadata.name | test("-secrets-seed-[0-9a-f]{10}$"))) | .spec.template.spec | ([.containers[0].env[] | select(.name == "BAO_ROLE") | .value] | join(",")) + " " + ([.volumes[] | select(.name == "copy-1") | .secret.secretName] | join(","))' "$TMP/b.yaml" | { grep '[^ ]' || true; } >"$TMP/job-b"
[ "$(cat "$TMP/job-b")" = "secrets-birth-readers-keycloak catalyst-pin-broker" ] \
  || fail "2: the secondary's seed Job is not role secrets-birth-readers-keycloak reading Secret catalyst-pin-broker as volume copy-1: '$(cat "$TMP/job-b")'"
if render "$TMP/b0.yaml" -f "$TMP/sec.yaml" --set-json 'openova.secrets.birthReaders=[{"namespace":"keycloak","readers":["catalyst-system/catalyst-api-server","sso-bridge/catalyst-api-server","catalyst-system/organization-realms"]}]'; then fail "2: a secondary without the pin broker's birthReaders entry rendered"; fi
grep -q -F 'needs the entry {namespace: keycloak, readers: [..., catalyst-system/catalyst-pin-broker]}' "$TMP/b0.yaml.err" \
  || fail "2: the refusal does not name the birthReaders entry: $(cat "$TMP/b0.yaml.err")"
echo "PASS 2: two regions: the primary pushes; the secondary writes the reader copy from the value it received, and needs its birthReaders entry"

# 3. no Secret of the pin broker, no reflection
for f in one a b; do
  names "$TMP/$f.yaml" >"$TMP/$f.names"
  if grep -x -E 'Secret catalyst-pin-broker(-credentials)?' "$TMP/$f.names"; then fail "3: render $f holds a Secret of the pin broker"; fi
  yq -N 'select(.metadata.name | test("pin-broker")) | .metadata.annotations // {} | keys | .[] | select(test("reflector"))' "$TMP/$f.yaml" >"$TMP/$f.refl"
  if grep -q . "$TMP/$f.refl"; then fail "3: an object of the pin broker in render $f carries a reflector annotation"; fi
done
echo "PASS 3: no render holds a Secret of the pin broker, and none of its objects is reflected"

# 4. the Organization realm render. Its values are required: an errored render
# holds nothing and would pass vacuously, so the render must succeed and be
# substantial.
render "$TMP/t.yaml" --set realmConfig.tenant.enabled=true --set realmConfig.tenant.realmName=org-acme \
  --set realmConfig.tenant.orgSlug=acme --set realmConfig.tenant.parentDomain=omani.homes --set realmConfig.tenant.subdomain=acme \
  || fail "4: the Organization realm render failed: $(cat "$TMP/t.yaml.err")"
[ "$(wc -c <"$TMP/t.yaml")" -ge 5000 ] || fail "4: the Organization realm render is too small to judge"
if grep -n 'pin-broker' "$TMP/t.yaml"; then fail "4: the Organization realm render holds something of the pin broker"; fi
if grep -n 'reflection-auto-namespaces' "$TMP/t.yaml"; then fail "4: the Organization realm render carries a reflector annotation: a per-Org release must never reflect into a shared namespace"; fi
echo "PASS 4: the Organization realm render holds nothing of the pin broker and reflects nothing"

# 5. The library refuses a peer's render when openova.secrets.birthReaders
# lacks a reader (check 2), but the role is made by bp-openbao from kit slot
# 08: a reader missing there renders green and the peer's seed Job is refused
# by the store. The slot's substitutions are resolved to their defaults first.
KIT="$CHART/../../../clusters/_template/bootstrap-kit/08-openbao.yaml"
sed -E 's/\$\{[A-Z_0-9]+:=([^}]*)\}/\1/g' "$KIT" \
  | yq -N 'select(.kind == "HelmRelease") | .spec.values.birthReaders[] | select(.namespace == "keycloak") | .readers[]' | sort >"$TMP/kit.readers"
yq -N '.openova.secrets.birthReaders[] | select(.namespace == "keycloak") | .readers[]' "$CHART/values.yaml" | sort >"$TMP/chart.readers"
[ -s "$TMP/chart.readers" ] || fail "5: this chart's openova.secrets.birthReaders names no reader of namespace keycloak"
cmp -s "$TMP/kit.readers" "$TMP/chart.readers" \
  || fail "5: kit slot 08 birthReaders of namespace keycloak '$(tr '\n' ' ' <"$TMP/kit.readers")' differ from this chart's '$(tr '\n' ' ' <"$TMP/chart.readers")'"
echo "PASS 5: kit slot 08 makes the role of namespace keycloak for exactly this chart's $(wc -l <"$TMP/chart.readers") birth readers"

echo "=== ALL TESTS PASS ==="
