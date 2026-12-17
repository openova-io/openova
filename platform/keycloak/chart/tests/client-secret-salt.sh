#!/usr/bin/env bash
# SEC-060 — no Keycloak client secret of a Sovereign can be computed from its
# release name and namespace.
#
# The one family of client secrets this chart still derives is the per-Org
# sovereign-broker: the SHA-256 of a seed made of the release name, the
# namespace, a fixed word and the Organization's slug. Since SEC-060 the seed
# also carries sso.tier1ClientSecretSalt, a random salt per Sovereign that
# bootstrap-kit slot 09 reads from the seed Secret of first boot. The seven
# sign-on clients hold generated values since SEC-221
# (tests/sso-client-secrets-generated.sh), the catalyst-pin broker and the
# catalyst-api-server service account since SEC-224: the realm names the file of
# each, and no salt reaches them.
#
# Asserts:
#   1. two salts give two different per-Org broker secrets; the seven sign-on
#      clients, the catalyst-pin broker and the catalyst-api-server service
#      account are their file placeholders under both, and no Secret carries a
#      client secret;
#   2. one salt renders the same secret every time;
#   3. an install by Flux (the cluster serves helm.toolkit.fluxcd.io/v2) with
#      sso.requireSalt=true and no salt fails, naming SEC-060; the same values
#      rendered without a cluster (helm template, the kit renderers of CI, which
#      never read valuesFrom) render;
#   4. an upgrade by Flux with sso.requireSalt=true and no salt (a Sovereign
#      installed before the salt existed) renders the secret it had before:
#      SHA-256 of "<release>|<namespace>|tenant-broker|<slug>", and with a salt
#      "<seed>|<salt>".
#
# Runs with helm, yq (v4.44.3 in CI) and jq; plain selections, no slices.
set -euo pipefail

CHART_DIR="$(cd "$(dirname "$0")/.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

REALM_CM="keycloak-sovereign-realm-config"
ORG_CM="keycloak-org-realm-acme-config"
SSO_CLIENTS="grafana gitea harbor openbao guacamole powerdns-admin hubble-ui"

fail() { echo "FAIL: $*" >&2; exit 1; }

# render OUT [helm flags...]: the chart as slot 09 installs it (release
# keycloak in namespace keycloak), with one per-Org realm. The bundled
# PostgreSQL is off: its subchart refuses an upgrade render without its
# passwords, and no secret of this test comes from it.
render() {
  local out="$1"
  shift
  helm template keycloak "$CHART_DIR" --namespace keycloak \
    --set sovereignFQDN=hw00.omani.works \
    --set "tenantRealms[0].slug=acme" \
    --set keycloak.postgresql.enabled=false --set keycloak.externalDatabase.host=pg.test --set keycloak.externalDatabase.existingSecret=keycloak-database-secret \
    --set sso.requireSalt=true "$@" >"$out" 2>"$out.err"
}

# broker RENDER: the per-Org broker secret of Organization acme.
broker() {
  yq -r "select(.kind == \"ConfigMap\" and .metadata.name == \"$ORG_CM\") | .data[\"org-realm.json\"]" "$1" \
    | jq -r '.identityProviders[] | select(.alias == "sovereign-broker") | .config.clientSecret'
}

# FLUX: the API helm-controller's install sees on a Sovereign and a render
# without a cluster does not.
FLUX="--api-versions=helm.toolkit.fluxcd.io/v2"

sha() { printf '%s' "$1" | sha256sum | cut -d' ' -f1; }

echo "=== SEC-060 client-secret salt (bp-keycloak) ==="

SALT_A="sec060-salt-a-0123456789abcdefghijklmnopqrstuvwxyzABCD"
SALT_B="sec060-salt-b-0123456789abcdefghijklmnopqrstuvwxyzABCD"
render "$TMP/a.yaml" --set "sso.tier1ClientSecretSalt=$SALT_A" || fail "the render with salt A failed: $(cat "$TMP/a.yaml.err")"
render "$TMP/a2.yaml" --set "sso.tier1ClientSecretSalt=$SALT_A" || fail "the second render with salt A failed"
render "$TMP/b.yaml" --set "sso.tier1ClientSecretSalt=$SALT_B" || fail "the render with salt B failed"

# 1. the broker differs under two salts; every other client secret is a placeholder
A=$(broker "$TMP/a.yaml")
B=$(broker "$TMP/b.yaml")
grep -q -x -E '[0-9a-f]{64}' <<<"$A" || fail "1: salt A's broker secret is not 64 hex characters"
grep -q -x -E '[0-9a-f]{64}' <<<"$B" || fail "1: salt B's broker secret is not 64 hex characters"
[ "$A" != "$B" ] || fail "1: the broker secret is the same under two salts"
for r in a b; do
  realm=$(yq -r "select(.kind == \"ConfigMap\" and .metadata.name == \"$REALM_CM\") | .data[\"sovereign-realm.json\"]" "$TMP/$r.yaml")
  for c in $SSO_CLIENTS; do
    [ "$(printf '%s' "$realm" | jq -r --arg c "$c" '.clients[] | select(.clientId == $c) | .secret')" = "\$(file:UTF-8:/var/run/secrets/openova/keycloak-sso-$c)" ] \
      || fail "1: with salt $r the sign-on client $c holds a secret that is not its placeholder"
  done
  [ "$(printf '%s' "$realm" | jq -r '.clients[] | select(.clientId == "catalyst-api-server") | .secret')" = "\$(file:UTF-8:/var/run/secrets/openova/catalyst-api-server)" ] \
    || fail "1: with salt $r the catalyst-api-server client holds a secret that is not its placeholder"
  [ "$(printf '%s' "$realm" | jq -r '.identityProviders[] | select(.alias == "catalyst-pin") | .config.clientSecret')" = "\$(file:UTF-8:/var/run/secrets/openova/catalyst-pin-broker)" ] \
    || fail "1: with salt $r the catalyst-pin broker holds a secret that is not its placeholder"
  for s in catalyst-kc-sa-credentials catalyst-kc-master-admin-credentials; do
    [ -z "$(yq -r "select(.kind == \"Secret\" and .metadata.name == \"$s\") | .metadata.name" "$TMP/$r.yaml")" ] \
      || fail "1: with salt $r the chart writes Secret $s"
  done
done
echo "PASS 1: two salts give two different per-Org broker secrets; the service account, the pin broker and the 7 sign-on clients are placeholders, in no Secret"

# 2. render-stable
[ "$(broker "$TMP/a2.yaml")" = "$A" ] || fail "2: one salt rendered different secrets twice"
echo "PASS 2: one salt renders the same secret every time"

# 3. an install by Flux without a salt is refused; a render without a cluster is not
if render "$TMP/none.yaml" "$FLUX"; then
  fail "3: an install by Flux with sso.requireSalt=true and no salt rendered"
fi
grep -q 'sso.requireSalt is true and sso.tier1ClientSecretSalt is empty' "$TMP/none.yaml.err" \
  || fail "3: the refusal does not say why: $(cat "$TMP/none.yaml.err")"
grep -q 'SEC-060' "$TMP/none.yaml.err" || fail "3: the refusal does not name SEC-060"
render "$TMP/kit.yaml" || fail "3: the render without a cluster failed: $(cat "$TMP/kit.yaml.err")"
echo "PASS 3: an install by Flux with sso.requireSalt=true and no salt fails; the render without a cluster does not"

# 4. an upgrade of a Sovereign installed before the salt keeps its secret
render "$TMP/up.yaml" "$FLUX" --is-upgrade || fail "4: an upgrade without a salt was refused: $(cat "$TMP/up.yaml.err")"
[ "$(broker "$TMP/up.yaml")" = "$(sha 'keycloak|keycloak|tenant-broker|acme')" ] \
  || fail "4: the unsalted broker secret is not the SHA-256 of its old seed"
[ "$A" = "$(sha "keycloak|keycloak|tenant-broker|acme|$SALT_A")" ] \
  || fail "4: the salted broker secret is not the SHA-256 of <seed>|<salt>"
echo "PASS 4: an upgrade without a salt renders the secret of before; with a salt the seed is <seed>|<salt>"

echo "=== ALL TESTS PASS ==="
