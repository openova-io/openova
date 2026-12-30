#!/usr/bin/env bash
# G117.5b #2789 — how each client secret of the sovereign realm rotates.
#
# No secret of this chart is derived, so the salt reaches none:
#   - the seven sign-on clients (Tier-1 grafana, gitea, harbor, openbao;
#     Tier-2 guacamole, powerdns-admin, hubble-ui) hold generated values: one
#     rotates by raising its generatedSecrets epoch, and the salt does not
#     reach them;
#   - since SEC-224 catalyst-api-server and the catalyst-pin broker are
#     generated values too (one in every region);
#   - since ACC-641 the per-Organization broker secrets are made by bp-sso-bridge
#     and are not in the chart.
#
# Asserts:
#   1. the salt leaves the seven sign-on clients' secrets their placeholders;
#   2. the salt does not reach catalyst-api-server either: with and without it
#      the realm reads the mounted store file;
#   3. raising the epoch of keycloak-sso-grafana to 2 makes the birth Job
#      write, and the realm import Job read, .../keycloak-sso-grafana/e2,
#      and leaves every other value at e1.
set -euo pipefail

CHART_DIR="$(cd "$(dirname "$0")/.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
CLIENTS="grafana gitea harbor openbao guacamole powerdns-admin hubble-ui"

fail() { echo "FAIL $*" >&2; exit 1; }

render() { # OUT [helm flags...]
  local out="$1"
  shift
  helm template keycloak "$CHART_DIR" --namespace keycloak --set sovereignFQDN=hw00.omani.works "$@" >"$out" 2>"$out.err"
}
realm() { # RENDER: the realm import JSON
  yq -r 'select(.kind == "ConfigMap" and .metadata.name == "keycloak-sovereign-realm-config") | .data["sovereign-realm.json"]' "$1"
}
secret_of() { # REALM_JSON CLIENT
  jq -r --arg c "$2" '.clients[] | select(.clientId == $c) | .secret' "$1"
}

echo "=== G117.5b secret-rotation tests ==="
render "$TMP/none.yaml" || fail "0: the render without a salt failed: $(cat "$TMP/none.yaml.err")"
render "$TMP/salt.yaml" --set "sso.tier1ClientSecretSalt=rotation-2026-06-02" || fail "0: the salted render failed"
render "$TMP/salt2.yaml" --set "sso.tier1ClientSecretSalt=rotation-2026-06-02" || fail "0: the second salted render failed"
realm "$TMP/none.yaml" >"$TMP/none.json"
realm "$TMP/salt.yaml" >"$TMP/salt.json"
realm "$TMP/salt2.yaml" >"$TMP/salt2.json"

# 1. the salt does not reach a sign-on client
for c in $CLIENTS; do
  want="\$(file:UTF-8:/var/run/secrets/openova/keycloak-sso-$c)"
  [ "$(secret_of "$TMP/none.json" "$c")" = "$want" ] || fail "1: without a salt client $c's secret is not $want"
  [ "$(secret_of "$TMP/salt.json" "$c")" = "$want" ] || fail "1: with a salt client $c's secret is not $want"
done
echo "PASS 1: the salt leaves the 7 sign-on clients' secrets their placeholders"

# 2. catalyst-api-server is a generated value (SEC-224): the salt does not reach it
want='$(file:UTF-8:/var/run/secrets/openova/catalyst-api-server)'
for f in none salt salt2; do
  [ "$(secret_of "$TMP/$f.json" catalyst-api-server)" = "$want" ] || fail "2: render $f: the catalyst-api-server secret is not the mounted store file $want"
done
echo "PASS 2: catalyst-api-server reads the mounted store file with and without the salt"

# 3. an epoch raise rotates one sign-on client's value (SEC-341: a mounted
#    value; the birth Job writes the new path, and the realm import Job's
#    SecretProviderClass reads it)
render "$TMP/e2.yaml" --set generatedSecrets.keycloak-sso-grafana.epoch=2 || fail "3: the render with epoch 2 failed: $(cat "$TMP/e2.yaml.err")"
B="$(yq -N 'select(.kind == "Job" and (.metadata.name | test("-secrets-birth-[0-9a-f]{10}$"))) | .metadata.name' "$TMP/e2.yaml")" \
  yq -N 'select(.kind == "ConfigMap" and .metadata.name == strenv(B)) | .data.plan' "$TMP/e2.yaml" | grep -v '^#' | grep . >"$TMP/born" || true
grep -qx 'keycloak/sa/keycloak/keycloak-sso-grafana/e2 32 0 - self' "$TMP/born" || fail "3: the birth Job does not write keycloak-sso-grafana/e2"
if grep -q '/keycloak-sso-grafana/e1 ' "$TMP/born"; then fail "3: epoch 2 still writes keycloak-sso-grafana/e1"; fi
yq -N 'select(.kind == "SecretProviderClass" and .metadata.name == "keycloak-sso-clients") | .spec.parameters.objects' "$TMP/e2.yaml" \
  | yq -N '.[] | select(.objectName == "keycloak-sso-grafana") | .secretPath' >"$TMP/key"
[ "$(cat "$TMP/key")" = "mounted/data/keycloak/sa/keycloak/keycloak-sso-grafana/e2" ] || fail "3: the realm import Job reads keycloak-sso-grafana at $(cat "$TMP/key"), not e2"
for c in gitea harbor openbao guacamole powerdns-admin hubble-ui; do
  grep -qx "keycloak/sa/keycloak/keycloak-sso-$c/e1 32 0 - self" "$TMP/born" || fail "3: the epoch of grafana moved keycloak-sso-$c off e1"
done
echo "PASS 3: raising one value's epoch rotates that value alone"

echo "=== ALL TESTS PASS ==="
