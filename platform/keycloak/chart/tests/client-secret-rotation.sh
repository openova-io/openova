#!/usr/bin/env bash
# G117.5b #2789 — how each client secret of the sovereign realm rotates.
#
# No secret of this chart is derived:
#   - the seven sign-on clients (Tier-1 grafana, gitea, harbor, openbao;
#     Tier-2 guacamole, powerdns-admin, hubble-ui) hold generated values: one
#     rotates by raising its generatedSecrets epoch;
#   - since SEC-224 catalyst-api-server and the catalyst-pin broker are
#     generated values too (one in every region);
#   - since ACC-641 the per-Organization broker secrets are made by bp-sso-bridge
#     and are not in the chart.
#
# Asserts:
#   1. the seven sign-on clients' secrets are the placeholders of their files;
#   2. the realm reads catalyst-api-server from its mounted store file;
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
render "$TMP/e1.yaml" || fail "0: the render failed: $(cat "$TMP/e1.yaml.err")"
realm "$TMP/e1.yaml" >"$TMP/e1.json"

# 1. each sign-on client reads its file
for c in $CLIENTS; do
  want="\$(file:UTF-8:/var/run/secrets/openova/keycloak-sso-$c)"
  [ "$(secret_of "$TMP/e1.json" "$c")" = "$want" ] || fail "1: client $c's secret is not $want"
done
echo "PASS 1: the 7 sign-on clients' secrets are the placeholders of their files"

# 2. catalyst-api-server is a generated value (SEC-224)
want='$(file:UTF-8:/var/run/secrets/openova/catalyst-api-server)'
[ "$(secret_of "$TMP/e1.json" catalyst-api-server)" = "$want" ] || fail "2: the catalyst-api-server secret is not the mounted store file $want"
echo "PASS 2: catalyst-api-server reads the mounted store file"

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
