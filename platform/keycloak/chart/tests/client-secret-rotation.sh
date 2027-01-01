#!/usr/bin/env bash
# G117.5b #2789: how a client secret of the sovereign realm rotates.
#
# Every client secret of the two realm imports is a generated value (SEC-221,
# SEC-224, ADR-0069): it rotates by raising the epoch of its generatedSecrets
# entry, and by nothing else. No secret is derived from the release name, the
# namespace, the client id or a salt any more.
#
# Asserts:
#   1. every secret of every client in both imports is a placeholder that names
#      a mounted file, the chart has no value a client secret could be derived
#      with (ACC-632: no key sso), and a salt still given in values changes
#      nothing of the render;
#   2. raising the epoch of keycloak-sso-grafana to 2 makes the birth Job
#      write, and the realm import Job read, .../keycloak-sso-grafana/e2,
#      and leaves every other value at e1.
set -euo pipefail

CHART_DIR="$(cd "$(dirname "$0")/.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

fail() { echo "FAIL $*" >&2; exit 1; }

render() { # OUT [helm flags...]
  local out="$1"
  shift
  helm template keycloak "$CHART_DIR" --namespace keycloak --set sovereignFQDN=hw00.omani.works "$@" >"$out" 2>"$out.err"
}

echo "=== G117.5b secret-rotation tests ==="
render "$TMP/none.yaml" || fail "0: the render failed: $(cat "$TMP/none.yaml.err")"
render "$TMP/salt.yaml" --set "sso.tier1ClientSecretSalt=rotation-example" || fail "0: the render with a salt failed: $(cat "$TMP/salt.yaml.err")"

# 1. nothing derived
[ "$(yq -r 'has("sso")' "$CHART_DIR/values.yaml")" = false ] || fail "1: values.yaml has the key sso"
for k in sovereign-realm.json master-realm.json; do
  for r in none salt; do
    K="$k" yq -r 'select(.kind == "ConfigMap" and .metadata.name == "keycloak-sovereign-realm-config") | .data[strenv(K)]' "$TMP/$r.yaml" >"$TMP/$r-$k"
  done
  jq -r '.clients[] | select(has("secret")) | .clientId + " " + .secret' "$TMP/none-$k" >"$TMP/secrets"
  [ -s "$TMP/secrets" ] || fail "1: $k holds no client with a secret"
  if grep -v -E '^[^ ]+ \$\(file:UTF-8:/var/run/secrets/openova/[a-z0-9-]+\)$' "$TMP/secrets" | cut -d' ' -f1 >"$TMP/bad"; then
    fail "1: $k: the secret of these clients is no mounted file: $(tr '\n' ' ' <"$TMP/bad")"
  fi
  cmp -s "$TMP/none-$k" "$TMP/salt-$k" || fail "1: $k changes with a salt"
done
echo "PASS 1: every client secret of both imports is a mounted file; a salt changes nothing"

# 2. an epoch raise rotates one sign-on client's value (SEC-341: a mounted
#    value; the birth Job writes the new path, and the realm import Job's
#    SecretProviderClass reads it)
render "$TMP/e2.yaml" --set generatedSecrets.keycloak-sso-grafana.epoch=2 || fail "2: the render with epoch 2 failed: $(cat "$TMP/e2.yaml.err")"
B="$(yq -N 'select(.kind == "Job" and (.metadata.name | test("-secrets-birth-[0-9a-f]{10}$"))) | .metadata.name' "$TMP/e2.yaml")" \
  yq -N 'select(.kind == "ConfigMap" and .metadata.name == strenv(B)) | .data.plan' "$TMP/e2.yaml" | grep -v '^#' | grep . >"$TMP/born" || true
grep -qx 'keycloak/sa/keycloak/keycloak-sso-grafana/e2 32 0 - self' "$TMP/born" || fail "2: the birth Job does not write keycloak-sso-grafana/e2"
if grep -q '/keycloak-sso-grafana/e1 ' "$TMP/born"; then fail "2: epoch 2 still writes keycloak-sso-grafana/e1"; fi
yq -N 'select(.kind == "SecretProviderClass" and .metadata.name == "keycloak-sso-clients") | .spec.parameters.objects' "$TMP/e2.yaml" \
  | yq -N '.[] | select(.objectName == "keycloak-sso-grafana") | .secretPath' >"$TMP/key"
[ "$(cat "$TMP/key")" = "mounted/data/keycloak/sa/keycloak/keycloak-sso-grafana/e2" ] || fail "2: the realm import Job reads keycloak-sso-grafana at $(cat "$TMP/key"), not e2"
for c in gitea harbor openbao guacamole powerdns-admin hubble-ui; do
  grep -qx "keycloak/sa/keycloak/keycloak-sso-$c/e1 32 0 - self" "$TMP/born" || fail "2: the epoch of grafana moved keycloak-sso-$c off e1"
done
echo "PASS 2: raising one value's epoch rotates that value alone"

echo "=== ALL TESTS PASS ==="
