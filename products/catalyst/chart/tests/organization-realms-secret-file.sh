#!/usr/bin/env bash
# organization-realms-secret-file.sh (ADR-0050): the organization-controller
# keeps a Keycloak realm for every Organization with a client of the master
# realm. This test holds the seam between the two charts and the controller:
#   1. the switch is on by default, and off on a mothership;
#   2. the client id the controller uses is the client bp-keycloak imports into
#      the master realm;
#   3. the client secret comes from the reader copy bp-keycloak's seed writes,
#      at the same epoch, and reaches the controller as a FILE at the path the
#      controller is told to read;
#   4. no environment variable of any workload takes that secret, and no other
#      workload mounts it;
#   5. a mothership renders no reader for it;
#   6. with the switch off the controller still has the secret: it removes the
#      realm of an Organization that is deleted (the right to erasure).
set -euo pipefail
CHART_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
REPO="$(cd "$CHART_DIR/../../.." && pwd)"
KC="$REPO/platform/keycloak/chart"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

bash "$REPO/scripts/helm-dep.sh" build "$CHART_DIR" >/dev/null
bash "$REPO/scripts/helm-dep.sh" build "$KC" >/dev/null
helm template catalyst "$CHART_DIR" --namespace catalyst-system \
  --set global.sovereignFQDN=example.test > "$TMP/s.yaml"
helm template catalyst "$CHART_DIR" --namespace catalyst-system \
  --set global.sovereignFQDN=example.test --set global.sovereignMode=mothership > "$TMP/m.yaml"
helm template keycloak "$KC" --namespace keycloak \
  --set global.sovereignFQDN=example.test --set sovereignFQDN=example.test > "$TMP/k.yaml"

ctrl='select(.kind == "Deployment" and (.metadata.name | test("organization-controller$")))'
env_of() { # <render> <name>
  N="$2" yq ea -N "$ctrl"' | .spec.template.spec.containers[].env[] | select(.name == strenv(N)) | .value' "$1"
}

# 1. the switch
[ "$(env_of "$TMP/s.yaml" CATALYST_PER_ORG_REALM_ENABLED)" = "true" ] \
  || fail "a Sovereign does not keep the Organizations' realms by default"
[ "$(env_of "$TMP/m.yaml" CATALYST_PER_ORG_REALM_ENABLED)" = "false" ] \
  || fail "a mothership switches the Organizations' realms on"
echo "ok   the switch: on for a Sovereign, off on a mothership"

# 2. the client
id="$(env_of "$TMP/s.yaml" CATALYST_KC_REALMS_CLIENT_ID)"
[ -n "$id" ] || fail "the controller is not told which client keeps the realms"
master="$(yq ea -N 'select(.kind == "ConfigMap") | .data."master-realm.json" | select(. != null)' "$TMP/k.yaml")"
[ -n "$master" ] || fail "bp-keycloak imports nothing into the master realm"
got="$(jq -r '.realm + " " + ([.clients[].clientId] | join(","))' <<<"$master")"
[ "$got" = "master $id" ] || fail "the controller uses client $id, bp-keycloak imports: $got"
echo "ok   the client $id is the one bp-keycloak imports into the master realm"

# 3. the secret, as a file
epoch="$(yq -r '.generatedSecrets."organization-realms".epoch' "$KC/values.yaml")"
[ "$epoch" != "null" ] || fail "bp-keycloak generates no organization-realms secret"
es="$(yq ea -N 'select(.kind == "ExternalSecret" and .metadata.name == "organization-realms") | .metadata.namespace + " " + .spec.target.name + " " + .spec.data[0].remoteRef.key + " " + (.spec.target.template.data | keys | join(","))' "$TMP/s.yaml")"
want="catalyst-system organization-realms openova/apps/catalyst-system/organization-realms/e$epoch client-secret"
[ "$es" = "$want" ] || fail "the reader is '$es', want '$want'"
vol="$(yq ea -N "$ctrl"' | .spec.template.spec.volumes[] | select(.secret.secretName == "organization-realms") | .name' "$TMP/s.yaml")"
[ -n "$vol" ] || fail "the organization-controller does not mount the secret"
dir="$(V="$vol" yq ea -N "$ctrl"' | .spec.template.spec.containers[].volumeMounts[] | select(.name == strenv(V)) | .mountPath' "$TMP/s.yaml")"
file="$(env_of "$TMP/s.yaml" CATALYST_KC_REALMS_SECRET_FILE)"
[ "$file" = "$dir/client-secret" ] || fail "the controller reads '$file', the secret is mounted at '$dir'"
echo "ok   the secret comes from the reader copy (epoch $epoch) as the file $file"

# 4. nobody else, and never an environment variable
envs="$(yq ea -N '.. | select(tag == "!!map" and has("secretKeyRef")) | .secretKeyRef.name | select(. == "organization-realms")' "$TMP/s.yaml")"
froms="$(yq ea -N '.. | select(tag == "!!map" and has("secretRef")) | .secretRef.name | select(. == "organization-realms")' "$TMP/s.yaml")"
[ -z "$envs$froms" ] || fail "an environment variable takes the secret"
users="$(yq ea -N 'select(.spec.template.spec.volumes != null) | select(.spec.template.spec.volumes[].secret.secretName == "organization-realms") | .kind + "/" + .metadata.name' "$TMP/s.yaml")"
case "$users" in
  Deployment/*organization-controller) ;;
  *) fail "the secret is mounted by: $users" ;;
esac
echo "ok   only the organization-controller takes the secret, never as an environment variable"

# 5. a mothership
m="$(yq ea -N 'select(.kind == "ExternalSecret" and .metadata.name == "organization-realms") | .metadata.name' "$TMP/m.yaml")"
[ -z "$m" ] || fail "a mothership renders a reader of the secret"
echo "ok   a mothership renders no reader"

# 6. the switch off
helm template catalyst "$CHART_DIR" --namespace catalyst-system \
  --set global.sovereignFQDN=example.test --set controllers.organization.perOrgRealmEnabled=false > "$TMP/off.yaml"
[ "$(env_of "$TMP/off.yaml" CATALYST_PER_ORG_REALM_ENABLED)" = "false" ] \
  || fail "perOrgRealmEnabled=false does not reach the controller"
off="$(yq ea -N "$ctrl"' | .spec.template.spec.volumes[] | select(.secret.secretName == "organization-realms") | .name' "$TMP/off.yaml") $(env_of "$TMP/off.yaml" CATALYST_KC_REALMS_SECRET_FILE)"
[ "$off" = "$vol $file" ] || fail "with the switch off the controller has '$off' of the secret, want '$vol $file'"
reader="$(yq ea -N 'select(.kind == "ExternalSecret" and .metadata.name == "organization-realms") | .metadata.name' "$TMP/off.yaml")"
[ "$reader" = "organization-realms" ] || fail "with the switch off nothing reads the secret for the controller"
echo "ok   with the switch off the controller keeps the secret it removes realms with"
echo "PASS organization-realms-secret-file"
