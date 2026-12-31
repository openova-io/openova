#!/usr/bin/env bash
# SEC-060, ACC-641 — this chart computes no Keycloak client secret at all.
#
# The last family it derived was the per-Org sovereign-broker: the SHA-256 of a
# seed made of the release name, the namespace, a fixed word and the
# Organization's slug. bp-sso-bridge now makes one
# at random per Organization and gives it to both ends of the sign-in
# (platform/sso-bridge/chart/tests/org-broker-secret.sh). The seven sign-on
# clients hold generated values since SEC-221
# (tests/sso-client-secrets-generated.sh), the catalyst-pin broker and the
# catalyst-api-server service account since SEC-224.
#
# Asserts, as a render without a cluster, as an install by Flux and as an
# upgrade by Flux:
#   1. the Organization's realm has the sovereign-broker identity provider and
#      no clientSecret in it;
#   2. the realm is byte for byte the same in all three, and the chart has no
#      value a client secret could be derived with (ACC-632: no key sso);
#   3. the seven sign-on clients, catalyst-api-server and catalyst-pin hold the
#      placeholder of their file, and no Secret carries a client secret.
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
    "$@" >"$out" 2>"$out.err"
}

# org_realm RENDER: the realm document of Organization acme.
org_realm() {
  yq -r "select(.kind == \"ConfigMap\" and .metadata.name == \"$ORG_CM\") | .data[\"org-realm.json\"]" "$1"
}

# FLUX: the API helm-controller's install sees on a Sovereign and a render
# without a cluster does not.
FLUX="--api-versions=helm.toolkit.fluxcd.io/v2"

echo "=== bp-keycloak computes no client secret ==="

render "$TMP/kit.yaml" || fail "no cluster: $(cat "$TMP/kit.yaml.err")"
render "$TMP/install.yaml" "$FLUX" || fail "install by Flux: $(cat "$TMP/install.yaml.err")"
render "$TMP/upgrade.yaml" "$FLUX" --is-upgrade || fail "upgrade by Flux: $(cat "$TMP/upgrade.yaml.err")"
FIRST=$(org_realm "$TMP/kit.yaml")
[ -n "$FIRST" ] || fail "1: the render holds no realm for Organization acme"
[ "$(yq -r 'has("sso")' "$CHART_DIR/values.yaml")" = false ] || fail "2: values.yaml has the key sso"

for file in "$TMP/kit.yaml" "$TMP/install.yaml" "$TMP/upgrade.yaml"; do
  r=$(basename "$file" .yaml)
  org=$(org_realm "$file")
  jq -e '[.identityProviders[] | select(.alias == "sovereign-broker")] | length == 1' <<<"$org" >/dev/null \
    || fail "1: $r: the Organization's realm has no sovereign-broker identity provider"
  jq -e '[.. | objects | select(has("clientSecret"))] | length == 0' <<<"$org" >/dev/null \
    || fail "1: $r: the Organization's realm carries a clientSecret"
  [ "$org" = "$FIRST" ] || fail "2: $r: the Organization's realm is not that of the render without a cluster"
  realm=$(yq -r "select(.kind == \"ConfigMap\" and .metadata.name == \"$REALM_CM\") | .data[\"sovereign-realm.json\"]" "$file")
  for c in $SSO_CLIENTS; do
    [ "$(printf '%s' "$realm" | jq -r --arg c "$c" '.clients[] | select(.clientId == $c) | .secret')" = "\$(file:UTF-8:/var/run/secrets/openova/keycloak-sso-$c)" ] \
      || fail "3: $r: the sign-on client $c holds a secret that is not its placeholder"
  done
  [ "$(printf '%s' "$realm" | jq -r '.clients[] | select(.clientId == "catalyst-api-server") | .secret')" = "\$(file:UTF-8:/var/run/secrets/openova/catalyst-api-server)" ] \
    || fail "3: $r: the catalyst-api-server client holds a secret that is not its placeholder"
  [ "$(printf '%s' "$realm" | jq -r '.identityProviders[] | select(.alias == "catalyst-pin") | .config.clientSecret')" = "\$(file:UTF-8:/var/run/secrets/openova/catalyst-pin-broker)" ] \
    || fail "3: $r: the catalyst-pin broker holds a secret that is not its placeholder"
  for s in catalyst-kc-sa-credentials catalyst-kc-master-admin-credentials; do
    [ -z "$(yq -r "select(.kind == \"Secret\" and .metadata.name == \"$s\") | .metadata.name" "$file")" ] \
      || fail "3: $r: the chart writes Secret $s"
  done
done
echo "PASS 1: the Organization's realm carries no client secret, at an install and at an upgrade"
echo "PASS 2: the Organization's realm is the same in every render, and no value derives a client secret"
echo "PASS 3: the service account, the pin broker and the 7 sign-on clients are placeholders, in no Secret"

echo "=== ALL TESTS PASS ==="
