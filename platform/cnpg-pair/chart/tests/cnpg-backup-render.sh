#!/usr/bin/env bash
# cnpg-backup-render.sh - the database of this chart is backed up as soon as the
# chart is given a bucket (decision record 0036, B1 database row).
#
#   1. With bucket, endpoint and region every CloudNativePG Cluster of the render
#      archives into its own path, keeps 30 days, takes the key from the named
#      Secret, and has one ScheduledBackup every day, the first one at once.
#   2. Without a bucket no Cluster has a backup section and no ScheduledBackup
#      renders (no archive that can only fail and fill the volume).
#   3. A bucket without region or endpoint is refused, naming the value.
#
# Usage: bash tests/cnpg-backup-render.sh [CHART_DIR]   (helm 3, yq v4)
export KUBECONFIG=/dev/null LC_ALL=C
set -euo pipefail
chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
cd "$chart_dir"
if grep -q '^dependencies:' Chart.yaml && [ ! -d charts ]; then
  helm dependency build > /dev/null
fi
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
FAIL=0
fail() { echo "FAIL: $*" >&2; FAIL=1; }
pass() { echo "PASS: $*"; }

P=cnpgPair.backup
BASE=(--namespace probe-ns --api-versions postgresql.cnpg.io/v1 --set cnpgPair.enabled=true --set cnpgPair.primary.region=probe-a --set cnpgPair.replica.region=probe-b --set cnpgPair.image.tag=16.3-23)
BUCKET=(--set "$P.objectStore.bucket=probe-bucket")
ENDPOINT=(--set "$P.objectStore.endpoint=https://objects.example.test")
REGION=(--set "$P.region=probe-region")
render() { helm template probe . "${BASE[@]}" "$@"; }
q() { yq -N "$1" "$2" | sed '/^$/d'; }
CLUSTERS='select(.kind == "Cluster" and (.apiVersion | test("^postgresql.cnpg.io/")))'

render "${BUCKET[@]}" "${ENDPOINT[@]}" "${REGION[@]}" > "$TMP/on.yaml"
q "$CLUSTERS | .metadata.name + \" \" + (.metadata.namespace // \"probe-ns\")" "$TMP/on.yaml" > "$TMP/names"
[ -s "$TMP/names" ] || fail "the render holds no CloudNativePG Cluster: nothing was judged"
while read -r name ns; do
  one="$CLUSTERS | select(.metadata.name == \"$name\") | .spec.backup"
  got="$(q "$one | [.barmanObjectStore.destinationPath, .barmanObjectStore.serverName, .barmanObjectStore.endpointURL, .retentionPolicy] | join(\" \")" "$TMP/on.yaml")"
  want="s3://probe-bucket/database/probe-region/$ns $name https://objects.example.test 30d"
  if [ "$got" = "$want" ]; then pass "$name archives into its own path"; else fail "$name: backup is '$got', want '$want'"; fi
  got="$(q "$one.barmanObjectStore.s3Credentials | [.accessKeyId.name, .accessKeyId.key, .secretAccessKey.name, .secretAccessKey.key, .region.name, .region.key] | join(\" \")" "$TMP/on.yaml")"
  if [ "$got" = "object-storage s3-access-key object-storage s3-secret-key object-storage s3-region" ]; then pass "$name takes the key by reference"; else fail "$name: credentials are '$got'"; fi
  got="$(q "select(.kind == \"ScheduledBackup\" and .spec.cluster.name == \"$name\") | [.metadata.namespace, .spec.schedule, .spec.immediate, .spec.method] | join(\"|\")" "$TMP/on.yaml")"
  if [ "$got" = "$ns|0 0 2 * * *|true|barmanObjectStore" ]; then pass "$name has a daily ScheduledBackup"; else fail "$name: ScheduledBackup is '$got'"; fi
done < "$TMP/names"

render > "$TMP/off.yaml"
if [ "$(q "$CLUSTERS | .metadata.name" "$TMP/off.yaml" | wc -l)" -eq "$(wc -l < "$TMP/names")" ] &&
  [ -z "$(q "$CLUSTERS | select(.spec | has(\"backup\")) | .metadata.name" "$TMP/off.yaml")" ] &&
  [ -z "$(q 'select(.kind == "ScheduledBackup") | .metadata.name' "$TMP/off.yaml")" ]; then
  pass "no bucket, no backup section"
else
  fail "without a bucket the render holds a backup section or a ScheduledBackup, or lost a Cluster"
fi

if render "${BUCKET[@]}" "${ENDPOINT[@]}" > /dev/null 2> "$TMP/err" || ! grep -q "$P.region is required" "$TMP/err"; then
  fail "a bucket without a region is not refused by name"; else pass "a bucket without a region is refused"; fi
if render "${BUCKET[@]}" "${REGION[@]}" > /dev/null 2> "$TMP/err" || ! grep -q "$P.objectStore.endpoint is required" "$TMP/err"; then
  fail "a bucket without an endpoint is not refused by name"; else pass "a bucket without an endpoint is refused"; fi

exit "$FAIL"
