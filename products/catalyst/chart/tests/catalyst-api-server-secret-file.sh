#!/usr/bin/env bash
# SEC-224 — catalyst-api reads the catalyst-api-server client secret as a file
# from the store; nothing derives it and no Secret manifest carries it.
#
# bp-keycloak (slot 09) generates the value once (generatedSecrets
# catalyst-api-server, pushToPeers: one value in every region) and its seed Job
# writes the reader copy openova/apps/catalyst-system/catalyst-api-server/e<epoch>.
# This chart only reads it: templates/catalyst-api-pin-broker.yaml renders the
# ExternalSecret, api-deployment.yaml mounts Secret catalyst-api-server at
# /var/run/secrets/catalyst-api-server, and internal/secretfile (ServerDir)
# reads the file client-secret. Before SEC-224 the host bridge derived the
# value from the client-secret salt and two more Secrets carried copies.
#
# Asserts:
#   1. ExternalSecrets catalyst-system/catalyst-api-server and
#      catalyst-pin-broker read the paths bp-keycloak's seed Job writes, at
#      bp-keycloak's epoch, into the key secretfile.ClientSecretKey, the file
#      that ServerClientSecret and the pin broker's read in cmd/api open;
#   2. catalyst-api mounts that Secret at the directory secretfile.ServerDir
#      reads, and no container takes the client secret from the environment;
#   3. the chart renders no Secret catalyst-kc-sa-credentials,
#      catalyst-kc-master-admin-credentials or the organization-controller's
#      Keycloak Secret, Secret catalyst-openova-kc-credentials carries no client
#      secret, and the chart has no salt value;
#   4. a mothership renders no reader (it has no bp-keycloak seed Job).
#
# Runs with helm and yq.
set -euo pipefail

CHART_DIR="$(cd "$(dirname "$0")/.." && pwd)"
REPO="$(cd "$CHART_DIR/../../.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL $*" >&2; exit 1; }
NAME=catalyst-api-server

echo "=== SEC-224 catalyst-api-server client secret read as a file ==="
bash "$REPO/scripts/helm-dep.sh" build "$CHART_DIR" >/dev/null 2>"$TMP/d.err" || fail "0: the dependency build failed: $(cat "$TMP/d.err")"
helm template catalyst "$CHART_DIR" --namespace catalyst-system --set global.sovereignFQDN=hw00.omani.works >"$TMP/s.yaml" 2>"$TMP/s.err" \
  || fail "0: the render failed: $(cat "$TMP/s.err")"
helm template catalyst "$CHART_DIR" --namespace catalyst-system --set global.sovereignFQDN=hw00.omani.works --set global.sovereignMode=mothership >"$TMP/m.yaml" 2>"$TMP/m.err" \
  || fail "0: the mothership render failed: $(cat "$TMP/m.err")"

# 1. the reader, into the key secretfile.ClientSecretKey that ServerClientSecret
# and the pin broker's read in cmd/api/main.go open
SF="$REPO/products/catalyst/bootstrap/api/internal/secretfile/secretfile.go"
key="$(grep -o -E '^const ClientSecretKey = "[^"]*"' "$SF" | sed 's/.*"\(.*\)"/\1/')"
[ -n "$key" ] || fail "1: secretfile.go has no 'const ClientSecretKey = \"...\"' line"
for s in "$NAME" catalyst-pin-broker; do
  ES="select(.kind == \"ExternalSecret\" and .metadata.name == \"$s\")"
  epoch="$(yq -r ".generatedSecrets[\"$s\"].epoch" "$REPO/platform/keycloak/chart/values.yaml")"
  got="$(yq -r "$ES | .metadata.namespace + \" \" + .spec.target.name + \" \" + .spec.data[0].remoteRef.key + \" \" + (.spec.target.template.data | keys | join(\",\"))" "$TMP/s.yaml")"
  want="catalyst-system $s openova/apps/catalyst-system/$s/e$epoch $key"
  [ "$got" = "$want" ] || fail "1: the reader is '$got', not '$want'"
done
grep -q -F 'ReadFrom(ServerDir, ClientSecretKey)' "$SF" || fail "1: ServerClientSecret does not read ClientSecretKey"
grep -q -F 'secretfile.ReadOrWarn(secretfile.ClientSecretKey,' "$REPO/products/catalyst/bootstrap/api/cmd/api/main.go" || fail "1: cmd/api/main.go does not read the pin broker's secretfile.ClientSecretKey"
echo "PASS 1: ExternalSecrets catalyst-system/$NAME and catalyst-pin-broker read openova/apps/catalyst-system/<name>/e<epoch> into key $key, the file secretfile.ClientSecretKey that both reads open"

# 2. mounted at secretfile.ServerDir; never an environment variable
dir="$(grep -o -E '^var ServerDir = "[^"]*"' "$REPO/products/catalyst/bootstrap/api/internal/secretfile/secretfile.go" | sed 's/.*"\(.*\)"/\1/')"
API='select(.kind == "Deployment" and .metadata.name == "catalyst-api") | .spec.template.spec'
vol="$(yq -r "$API | .volumes[] | select(.secret.secretName == \"$NAME\") | .name" "$TMP/s.yaml")"
mnt="$(V="$vol" yq -r "$API | .containers[] | .volumeMounts[] | select(.name == strenv(V)) | .mountPath" "$TMP/s.yaml")"
[ -n "$vol" ] && [ -n "$dir" ] && [ "$mnt" = "$dir" ] || fail "2: Secret $NAME is mounted at '$mnt' (volume '$vol'); secretfile.ServerDir reads '$dir'"
env="$(yq -r 'select(.kind == "Deployment") | .spec.template.spec.containers[] | .env[]? | select(.valueFrom.secretKeyRef.name == "catalyst-api-server" or .valueFrom.secretKeyRef.name == "catalyst-kc-sa-credentials" or .valueFrom.secretKeyRef.name == "catalyst-openova-kc-credentials") | select(.name | test("CLIENT_SECRET")) | .name' "$TMP/s.yaml" | grep -v -x -E 'null|---' || true)"
api_env="$(yq -r "$API | .containers[] | .env[]? | .name" "$TMP/s.yaml" | grep -x -E 'CATALYST_KC_SA_CLIENT_SECRET|CATALYST_OPENOVA_KC_SA_CLIENT_SECRET' || true)"
[ -z "$api_env" ] || fail "2: catalyst-api takes the client secret from the environment: $api_env"
echo "PASS 2: catalyst-api mounts Secret $NAME at $dir (secretfile.ServerDir); no client-secret environment variable in catalyst-api (other Deployments: ${env:-none})"

# 3. no derived copy, no salt
for s in catalyst-kc-sa-credentials catalyst-kc-master-admin-credentials organization-controller-keycloak; do
  n="$(S="$s" yq -r 'select(.kind == "Secret" and .metadata.name == strenv(S)) | .metadata.name' "$TMP/s.yaml" | grep -c -x -F "$s" || true)"
  [ "$n" = 0 ] || fail "3: the chart still renders Secret $s"
done
# The bridge Secret keeps the Keycloak address and the mail settings, never the client secret.
keys="$(yq -r 'select(.kind == "Secret" and .metadata.name == "catalyst-openova-kc-credentials") | (.stringData // {}) + (.data // {}) | keys | .[]' "$TMP/s.yaml" | grep -v -x -E 'null|---' || true)"
[ -n "$keys" ] || fail "3: the fixture lost Secret catalyst-openova-kc-credentials; this check needs it"
if grep -q -E '^kc-sa-client-secret$|client-secret|admin' <<<"$keys"; then
  fail "3: Secret catalyst-openova-kc-credentials still carries a client secret: $(printf '%s ' $keys)"
fi
[ "$(yq -r '.sso // {} | keys | map(select(test("(?i)salt"))) | length' "$CHART_DIR/values.yaml")" = 0 ] || fail "3: values.yaml still has a salt under sso"
echo "PASS 3: no Secret carries a derived or copied client secret, and the chart has no salt"

# 4. none on a mothership
mnames="$(yq -r 'select(.kind == "ExternalSecret") | .metadata.name' "$TMP/m.yaml")"
if grep -q -x "$NAME" <<<"$mnames"; then
  fail "4: a mothership renders the $NAME reader"
fi
echo "PASS 4: a mothership renders no $NAME reader"
echo "=== ALL TESTS PASS ==="
