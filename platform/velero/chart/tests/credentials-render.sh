#!/usr/bin/env bash
# bp-velero — the object-store credentials are two values of the namespace's
# store, rendered through platform/secrets-lib (SEC-247). Rendered with the
# values of kit slot 34 (spec.values) and stand-in s3 keys, as the slot's
# valuesFrom still sets them.
#
#   V1  Helm renders no Secret velero-objectstorage-credentials, and no
#       Password, PushSecret or seed Job; the s3 keys of the values appear
#       nowhere: nothing here writes or generates a credential.
#   V2  ExternalSecret velero-objectstorage-credentials (register id of the same
#       name, its writer named) writes Secret velero-objectstorage-credentials,
#       Owner, type Opaque, from openova/apps/velero/velero-objectstorage-
#       credentials/e1 and openova/apps/velero/s3-secret-key/e1 (key password),
#       the paths the ownership step of the hand-over writes; its key cloud is
#       the AWS-CLI INI file chart 1.2.3 rendered, byte for byte.
#   V3  the Velero pod mounts the Secret (not optional: while it is absent the
#       pod waits) and the BackupStorageLocation names it with key cloud, a
#       key V2 writes.
#   V4  the pre-upgrade hook velero-keep-credentials: every object of it is a
#       pre-upgrade hook only; its Role gets and patches that one Secret and
#       nothing else; its Job runs files/keep-secret.sh as is, through
#       harbor.openova.io/proxy-*, asks for CPU and memory, and its pod carries
#       labels the Velero Deployment does not select.
#   V5  objectStorage.enabled=false or useExistingSecret=true render no
#       ExternalSecret, no SecretStore and no hook.
#   V6  another objectStorage.credentialsSecretName is refused.
#   V7  V3 can fail: with the template's key cloud renamed, it names the
#       BackupStorageLocation.
#
# Usage: tests/credentials-render.sh [chart_dir]. CI runs it under the yq of
# the release (v4.44.3); only plain selections are used.
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
ROOT="$(git -C "$CHART_DIR" rev-parse --show-toplevel)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
FAIL=0
pass() { echo "  ok    $1"; }
fail() { echo "  FAIL  $1"; FAIL=1; }
S=velero-objectstorage-credentials

cd "$CHART_DIR"
if [ ! -f charts/secrets-lib-0.1.0.tgz ] || [ ! -f charts/velero-12.0.1.tgz ]; then
  "$ROOT/scripts/helm-dep.sh" build . >/dev/null
fi
# The listener stage as Flux substitutes it when the kit key is unset (SEC-330).
yq e '.spec.values' "$ROOT/clusters/_template/bootstrap-kit/34-velero.yaml" | yq e 'select(.)' | sed 's|\${OPENBAO_LISTENER_STAGE:=both-clients-plain}||g' > "$TMP/slot.yaml"
cat > "$TMP/stand-in.yaml" <<'VALUES'
objectStorage:
  s3:
    accessKey: access-of-slot-34
    secretKey: secret-of-slot-34
VALUES
# render <out> [helm args]: the chart with the slot's values and the stand-ins.
render() {
  local out="$1"; shift
  helm template velero . --namespace velero -f "$TMP/slot.yaml" -f "$TMP/stand-in.yaml" \
    --set 'velero.configuration.backupStorageLocation[0].bucket=b' \
    --set 'velero.configuration.backupStorageLocation[0].config.region=r' \
    --set 'velero.configuration.backupStorageLocation[0].config.s3Url=https://s3.example' \
    --set-string 'velero.configuration.backupStorageLocation[0].config.checksumAlgorithm=' \
    "$@" > "$out"
}
render "$TMP/r.yaml"
q() { yq ea -N "$1" "$2"; }

echo "[bp-velero] V1: no Secret of Helm, no generator"
n="$(q "select(.kind == \"Secret\" and .metadata.name == \"$S\") | .metadata.name" "$TMP/r.yaml")"
g="$(q 'select(.kind == "Password" or .kind == "PushSecret" or (.kind == "Job" and (.metadata.name | test("^secrets-seed-")))) | .kind + "/" + .metadata.name' "$TMP/r.yaml")"
v="$(grep -c 'access-of-slot-34\|secret-of-slot-34' "$TMP/r.yaml" || true)"
[ -z "$n" ] && [ -z "$g" ] && [ "$v" = 0 ] && pass "V1 no Secret $S, no generator, the s3 keys rendered nowhere" || fail "V1 rendered: '$n' '$g', s3 keys in $v lines"

echo "[bp-velero] V2: the ExternalSecret"
es="select(.kind == \"ExternalSecret\" and .metadata.name == \"$S\")"
got="$(q "$es | .metadata.annotations[\"secrets.openova.io/register-id\"] + \" \" + .spec.target.name + \" \" + .spec.target.creationPolicy + \" \" + (.spec.target.template.type // \"-\") + \" \" + .spec.secretStoreRef.kind + \"/\" + .spec.secretStoreRef.name" "$TMP/r.yaml")"
[ "$got" = "$S $S Owner Opaque SecretStore/openbao" ] && pass "V2 register id, target Secret Owner, type Opaque, store openbao" || fail "V2 '$got'"
w="$(q "$es | .metadata.annotations[\"secrets.openova.io/writer\"]" "$TMP/r.yaml")"
case "$w" in
  *"ownership step of the hand-over"*) pass "V2 writer: $w" ;;
  *) fail "V2 writer annotation: '$w'" ;;
esac
refs="$(q "$es | .spec.data[] | .secretKey + \"=\" + .remoteRef.key + \"#\" + .remoteRef.property" "$TMP/r.yaml" | tr '\n' ' ')"
[ "$refs" = "password=openova/apps/velero/$S/e1#password s3-secret-key=openova/apps/velero/s3-secret-key/e1#password " ] \
  && pass "V2 it reads the two paths the ownership step writes" || fail "V2 reads: $refs"
keys="$(q "$es | .spec.target.template.data | keys | .[]" "$TMP/r.yaml" | tr '\n' ' ')"
q "$es | .spec.target.template.data.cloud" "$TMP/r.yaml" > "$TMP/cloud"
printf '[default]\naws_access_key_id={{ .password }}\naws_secret_access_key={{ index . "s3-secret-key" }}\n\n' > "$TMP/cloud.want"
[ "$keys" = "cloud " ] && cmp -s "$TMP/cloud" "$TMP/cloud.want" \
  && pass "V2 key cloud only, the INI file of chart 1.2.3" || fail "V2 keys '$keys', cloud: $(od -c "$TMP/cloud" | sed -n '1,5p' | tr '\n' ' ')"
st="$(yq e -N 'select(.kind == "SecretStore" or (.kind == "ServiceAccount" and .metadata.name == "eso-reader")) | .kind + "/" + .metadata.name' "$TMP/r.yaml" | LC_ALL=C sort | tr '\n' ' ')"
[ "$st" = "SecretStore/openbao ServiceAccount/eso-reader " ] && pass "V2 the namespace's store and its reader" || fail "V2 store objects: $st"

# readers_ok <render>: each reader of Secret $S in the render, as
# <kind>/<name>:<key>, or <kind>/<name>:volume-optional=<bool> for a volume of
# the whole Secret; one MISSING line per key read that the ExternalSecret's
# template does not write, and one OPTIONAL line per volume a pod would start
# without.
readers_ok() {
  {
    yq e -N "select(.kind == \"Deployment\") | .kind + \"/\" + .metadata.name + \":volume-optional=\" + (.spec.template.spec.volumes[] | select(.secret.secretName == \"$S\") | (.secret.optional // false) | tostring)" "$1"
    yq e -N "select(.kind == \"BackupStorageLocation\" and .spec.credential.name == \"$S\") | .kind + \"/\" + .metadata.name + \":\" + .spec.credential.key" "$1"
  } | LC_ALL=C sort -u > "$TMP/readers"
  q "$es | .spec.target.template.data | keys | .[]" "$1" > "$TMP/written"
  while IFS= read -r r; do
    echo "$r"
    k="${r##*:}"
    case "$k" in
      volume-optional=false) ;;
      volume-optional=*) echo "OPTIONAL ${r%%:*}" ;;
      *) grep -qxF -- "$k" "$TMP/written" || echo "MISSING $k read by ${r%%:*}" ;;
    esac
  done < "$TMP/readers"
}

echo "[bp-velero] V3: the readers wait for the Secret and take a written key"
readers_ok "$TMP/r.yaml" > "$TMP/v3"
if [ "$(tr '\n' ' ' < "$TMP/v3")" = "BackupStorageLocation/default:cloud Deployment/velero:volume-optional=false " ]; then
  pass "V3 readers $(tr '\n' ' ' < "$TMP/v3")take only written keys, the volume not optional"
else
  fail "V3 readers and keys: $(tr '\n' ' ' < "$TMP/v3")"
fi

echo "[bp-velero] V4: the keep hook"
hooks="$(yq e -N 'select(.metadata.name == "velero-keep-credentials") | .kind + "=" + .metadata.annotations["helm.sh/hook"]' "$TMP/r.yaml" | LC_ALL=C sort | tr '\n' ' ')"
[ "$hooks" = "Job=pre-upgrade Role=pre-upgrade RoleBinding=pre-upgrade ServiceAccount=pre-upgrade " ] && pass "V4 four objects, each a pre-upgrade hook only" || fail "V4 hook objects: $hooks"
role="$(q 'select(.kind == "Role" and .metadata.name == "velero-keep-credentials") | .rules[] | (.verbs | join(",")) + " " + (.resources | join(",")) + " " + (.resourceNames | join(","))' "$TMP/r.yaml")"
[ "$role" = "get,patch secrets $S" ] && pass "V4 Role: get and patch on Secret $S only" || fail "V4 Role rules: '$role'"
job='select(.kind == "Job" and .metadata.name == "velero-keep-credentials")'
printf '%s\n' "$(q "$job | .spec.template.spec.containers[0].args[0]" "$TMP/r.yaml")" > "$TMP/script"
cmp -s "$TMP/script" files/keep-secret.sh && pass "V4 the Job runs files/keep-secret.sh as is" || fail "V4 the Job's script differs from files/keep-secret.sh"
img="$(q "$job | .spec.template.spec.containers[0].image + \" \" + .spec.template.spec.containers[0].resources.requests.cpu + \" \" + .spec.template.spec.containers[0].resources.requests.memory" "$TMP/r.yaml")"
case "$img" in
  harbor.openova.io/proxy-*" "?*" "?*) pass "V4 image and requests: $img" ;;
  *) fail "V4 image and requests: '$img'" ;;
esac
sel="$(q 'select(.kind == "Deployment" and .metadata.name == "velero") | .spec.selector.matchLabels | to_entries | .[] | .key + "=" + .value' "$TMP/r.yaml")"
lab="$(q "$job | .spec.template.metadata.labels | to_entries | .[] | .key + \"=\" + .value" "$TMP/r.yaml")"
selected=yes
while IFS= read -r l; do grep -qxF -- "$l" <<< "$lab" || selected=no; done <<< "$sel"
[ -n "$sel" ] && [ "$selected" = no ] && pass "V4 the hook pod is not selected by Deployment velero" || fail "V4 the hook pod's labels match the Deployment's selector: $(printf '%s ' "$lab")"

echo "[bp-velero] V5: no store objects without the credentials of the chart"
for set in "objectStorage.enabled=false" "objectStorage.useExistingSecret=true"; do
  render "$TMP/v5.yaml" --set "$set"
  o="$(yq e -N 'select(.kind == "ExternalSecret" or .kind == "SecretStore" or .metadata.name == "velero-keep-credentials") | .kind + "/" + .metadata.name' "$TMP/v5.yaml" | tr '\n' ' ')"
  [ -z "$o" ] && pass "V5 $set: none" || fail "V5 $set rendered: $o"
done

echo "[bp-velero] V6: another Secret name is refused"
if render "$TMP/v6.yaml" --set objectStorage.credentialsSecretName=velero-s3 2> "$TMP/v6.err"; then
  fail "V6 credentialsSecretName=velero-s3 rendered"
elif grep -q 'writes the credentials Secret under its own name' "$TMP/v6.err"; then
  pass "V6 credentialsSecretName=velero-s3 refused"
else
  fail "V6 failed otherwise: $(tr '\n' ' ' < "$TMP/v6.err")"
fi

echo "[bp-velero] V7: V3 can fail"
cat > "$TMP/renamed.yaml" <<'VALUES'
generatedSecrets:
  velero-objectstorage-credentials:
    template:
      data:
        cloud: null
        credentials: "[default]\naws_access_key_id={{ .password }}\n"
VALUES
render "$TMP/renamed.r.yaml" -f "$TMP/renamed.yaml"
readers_ok "$TMP/renamed.r.yaml" > "$TMP/v7"
grep -qx 'MISSING cloud read by BackupStorageLocation/default' "$TMP/v7" \
  && pass "V7 a template without key cloud names its reader" || fail "V7 not caught: $(tr '\n' ' ' < "$TMP/v7")"

[ "$FAIL" = 0 ] || { echo "FAIL: bp-velero credentials render"; exit 1; }
echo "PASS: bp-velero credentials render"
