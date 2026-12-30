#!/usr/bin/env bash
# bp-velero — the object-store credentials Velero mounts are rendered by the
# release itself, from the two values kit slot 34 passes at install
# (s3-access-key and s3-secret-key of flux-system/object-storage, through
# valuesFrom). Rendered with the values of kit slot 34 (spec.values) and
# stand-in s3 keys in place of what its valuesFrom sets.
#
# Why the release and nothing later: harbor-prewarm, the first step of the
# hand-over, refuses while a platform workload is not ready, and the Velero
# pod mounts this Secret without `optional`. A Secret that only a later step
# of the same hand-over writes (the ownership step, order 4) keeps Velero in
# ContainerCreating, and the hand-over can never start.
#
#   C1  Helm renders Secret velero-objectstorage-credentials in namespace
#       velero, type Opaque, with the register id of the same name, as part of
#       the release (no hook); its only key cloud is the AWS-CLI INI file of
#       the slot's two keys, byte for byte.
#   C2  nothing waits for a later writer: no ExternalSecret, no SecretStore, no
#       store reader, no generator and no keep hook (velero-keep-credentials).
#   C3  the readers take what C1 renders: the Velero pod mounts the Secret
#       (not optional) and the BackupStorageLocation names it with key cloud.
#   C4  objectStorage.enabled=false or useExistingSecret=true render no
#       Secret of the chart.
#   C5  an empty access key or secret key is refused, naming the slot: never
#       a Secret with an empty credential.
#   C6  C3 can fail: with the location's key renamed, it names the reader.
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
if [ ! -f charts/velero-12.0.1.tgz ]; then
  "$ROOT/scripts/helm-dep.sh" build . >/dev/null
fi
# A kit key the slot reads with a default renders as that default, as Flux
# substitutes it when the key is unset.
yq e '.spec.values' "$ROOT/clusters/_template/bootstrap-kit/34-velero.yaml" | yq e 'select(.)' \
  | sed 's|\${[A-Z0-9_]*:=\([^}]*\)}|\1|g' > "$TMP/slot.yaml"
if grep -q '\${' "$TMP/slot.yaml"; then
  fail "the slot's values carry a substitution without a default: $(grep '\${' "$TMP/slot.yaml" | tr '\n' ' ')"
fi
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
# q <expression> <file>: the expression on each document of the file.
q() { yq e -N "$1" "$2"; }
sec="select(.kind == \"Secret\" and .metadata.name == \"$S\")"

echo "[bp-velero] C1: the release renders the Secret from the slot's keys"
n="$(q "$sec | .metadata.namespace + \" \" + .type + \" \" + (.metadata.annotations[\"secrets.openova.io/register-id\"] // \"-\") + \" \" + (.metadata.annotations[\"helm.sh/hook\"] // \"no-hook\")" "$TMP/r.yaml")"
[ "$n" = "velero Opaque $S no-hook" ] && pass "C1 Secret $S: namespace velero, Opaque, register id, no hook" || fail "C1 Secret $S: '$n'"
keys="$(q "$sec | ((.stringData // {}) * (.data // {})) | keys | .[]" "$TMP/r.yaml" | tr '\n' ' ')"
q "$sec | .stringData.cloud" "$TMP/r.yaml" > "$TMP/cloud"
printf '[default]\naws_access_key_id=access-of-slot-34\naws_secret_access_key=secret-of-slot-34\n\n' > "$TMP/cloud.want"
[ "$keys" = "cloud " ] && cmp -s "$TMP/cloud" "$TMP/cloud.want" \
  && pass "C1 key cloud only, the INI file of the slot's two keys" || fail "C1 keys '$keys', cloud: $(od -c "$TMP/cloud" | sed -n '1,5p' | tr '\n' ' ')"

echo "[bp-velero] C2: nothing waits for a later writer"
o="$(q 'select(.kind == "ExternalSecret" or .kind == "SecretStore" or .kind == "ClusterSecretStore" or .kind == "Password" or .kind == "PushSecret" or (.kind == "ServiceAccount" and .metadata.name == "eso-reader") or (.kind == "Job" and (.metadata.name | test("-secrets-seed-[0-9a-f]{10}$"))) or .metadata.name == "velero-keep-credentials") | .kind + "/" + .metadata.name' "$TMP/r.yaml" | tr '\n' ' ')"
[ -z "$o" ] && pass "C2 no ExternalSecret, store, generator or keep hook" || fail "C2 rendered: $o"

# readers_ok <render>: each reader of Secret $S in the render, as
# <kind>/<name>:<key>, or <kind>/<name>:volume-optional=<bool> for a volume of
# the whole Secret; one MISSING line per key read that the rendered Secret does
# not hold, and one OPTIONAL line per volume a pod would start without.
readers_ok() {
  {
    yq e -N "select(.kind == \"Deployment\") | .kind + \"/\" + .metadata.name + \":volume-optional=\" + (.spec.template.spec.volumes[] | select(.secret.secretName == \"$S\") | (.secret.optional // false) | tostring)" "$1"
    yq e -N "select(.kind == \"BackupStorageLocation\" and .spec.credential.name == \"$S\") | .kind + \"/\" + .metadata.name + \":\" + .spec.credential.key" "$1"
  } | LC_ALL=C sort -u > "$TMP/readers"
  q "$sec | ((.stringData // {}) * (.data // {})) | keys | .[]" "$1" > "$TMP/written"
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

echo "[bp-velero] C3: the readers take the rendered Secret"
readers_ok "$TMP/r.yaml" > "$TMP/c3"
if [ "$(tr '\n' ' ' < "$TMP/c3")" = "BackupStorageLocation/default:cloud Deployment/velero:volume-optional=false " ]; then
  pass "C3 readers $(tr '\n' ' ' < "$TMP/c3")take only rendered keys, the volume not optional"
else
  fail "C3 readers and keys: $(tr '\n' ' ' < "$TMP/c3")"
fi

echo "[bp-velero] C4: no Secret of the chart without its credentials"
for set in "objectStorage.enabled=false" "objectStorage.useExistingSecret=true"; do
  render "$TMP/c4.yaml" --set "$set"
  o="$(q "$sec | .kind + \"/\" + .metadata.name" "$TMP/c4.yaml" | tr '\n' ' ')"
  [ -z "$o" ] && pass "C4 $set: none" || fail "C4 $set rendered: $o"
done

echo "[bp-velero] C5: an empty key is refused"
for key in accessKey secretKey; do
  if render "$TMP/c5.yaml" --set "objectStorage.s3.$key=" 2> "$TMP/c5.err"; then
    fail "C5 objectStorage.s3.$key empty rendered"
  elif grep -q "objectStorage.s3.$key is required" "$TMP/c5.err" && grep -q 'kit slot 34' "$TMP/c5.err"; then
    pass "C5 objectStorage.s3.$key empty refused, naming the slot"
  else
    fail "C5 objectStorage.s3.$key empty failed otherwise: $(tr '\n' ' ' < "$TMP/c5.err")"
  fi
done

echo "[bp-velero] C6: C3 can fail"
render "$TMP/renamed.yaml" --set 'velero.configuration.backupStorageLocation[0].credential.key=credentials'
readers_ok "$TMP/renamed.yaml" > "$TMP/c6"
grep -qx 'MISSING credentials read by BackupStorageLocation/default' "$TMP/c6" \
  && pass "C6 a location reading a key the Secret lacks names its reader" || fail "C6 not caught: $(tr '\n' ' ' < "$TMP/c6")"

[ "$FAIL" = 0 ] || { echo "FAIL: bp-velero credentials render"; exit 1; }
echo "PASS: bp-velero credentials render"
