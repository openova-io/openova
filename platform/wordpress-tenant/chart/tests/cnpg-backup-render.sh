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
#   4. An archive belongs to one life of a database: a Cluster that does not stand
#      yet gets a new archive name, one that stands keeps the name it has, and the
#      kept record names the earlier ones.
#   5. A Cluster that archives sets the two checksum variables of the S3 client
#      (some S3-compatible stores refuse the checksum a newer client adds), and its
#      image names one version, never a floating tag. Its instances wait for the
#      login of the store: one that starts before it never archives.
#   6. The values at the place before decision record 0083 hold; the block backup wins.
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

P=backup
BASE=(--namespace probe-ns --api-versions postgresql.cnpg.io/v1 --set adminUser.email=admin@acme.example.test)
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
  want="^s3://probe-bucket/database/probe-region/$ns $name-[0-9]{8}t[0-9]{6}z https://objects.example.test 30d\$"
  if [[ "$got" =~ $want ]]; then pass "$name archives into its own path"; else fail "$name: backup is '$got', want '$want'"; fi
  got="$(q "$one.barmanObjectStore.s3Credentials | [.accessKeyId.name, .accessKeyId.key, .secretAccessKey.name, .secretAccessKey.key, .region.name, .region.key] | join(\" \")" "$TMP/on.yaml")"
  if [ "$got" = "object-storage s3-access-key object-storage s3-secret-key object-storage s3-region" ]; then pass "$name takes the key by reference"; else fail "$name: credentials are '$got'"; fi
  got="$(q "select(.kind == \"ScheduledBackup\" and .spec.cluster.name == \"$name\") | [.metadata.namespace, .spec.schedule, .spec.immediate, .spec.method] | join(\"|\")" "$TMP/on.yaml")"
  if [ "$got" = "$ns|0 0 2 * * *|true|barmanObjectStore" ]; then pass "$name has a daily ScheduledBackup"; else fail "$name: ScheduledBackup is '$got'"; fi
  got="$(q "$CLUSTERS | select(.metadata.name == \"$name\") | .spec.env[] | .name + \"=\" + .value" "$TMP/on.yaml" | sort | paste -sd ' ')"
  if [ "$got" = "AWS_REQUEST_CHECKSUM_CALCULATION=when_required AWS_RESPONSE_CHECKSUM_VALIDATION=when_required" ]; then
    pass "$name sends a checksum only where the store demands one"; else fail "$name: the archiver's checksum variables are '$got'"; fi
  got="$(q "$CLUSTERS | select(.metadata.name == \"$name\") | .spec | [.projectedVolumeTemplate.sources[].secret | [.name, .items[].key, .optional // false] | join(\" \")] | join(\",\")" "$TMP/on.yaml")"
  want="$(q "$one.barmanObjectStore.s3Credentials.region | [.name, .key, false] | join(\" \")" "$TMP/on.yaml")"
  if [ "$got" = "$want" ]; then pass "$name does not start before the store's login is there"; else fail "$name: waits for '$got', want '$want'"; fi
  got="$(q "$CLUSTERS | select(.metadata.name == \"$name\") | .spec.imageName" "$TMP/on.yaml")"
  # By digest too: a node that holds the build under another tag starts it without a pull.
  if [[ "$got" =~ :[0-9]+\.[0-9][^:/@]*@sha256:[0-9a-f]{64}$ ]]; then pass "$name names one image version and its digest"; else fail "$name: '$got' is not a version with its digest"; fi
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

# The place of the block before decision record 0083: what an owner set there holds.
old=database.backup
render --set "$old.objectStore.bucket=own-bucket" --set "$old.objectStore.endpoint=https://own.example.test" --set "$old.region=own-region" \
  --set "$old.objectStore.secretName=own-login" --set "$old.retentionPolicy=90d" --set "$old.schedule=0 0 4 * * *" > "$TMP/old.yaml"
render "${BUCKET[@]}" "${ENDPOINT[@]}" "${REGION[@]}" --set "$P.retentionPolicy=7d" \
  --set "$old.objectStore.bucket=own-bucket" --set "$old.region=own-region" --set "$old.retentionPolicy=90d" > "$TMP/both.yaml"
spec='[.barmanObjectStore.destinationPath, .barmanObjectStore.endpointURL, .barmanObjectStore.s3Credentials.accessKeyId.name, .retentionPolicy] | join(" ")'
while read -r name ns; do
  got="$(q "$CLUSTERS | select(.metadata.name == \"$name\") | .spec.backup | $spec" "$TMP/old.yaml") $(q "select(.kind == \"ScheduledBackup\" and .spec.cluster.name == \"$name\") | .spec.schedule" "$TMP/old.yaml")"
  if [ "$got" = "s3://own-bucket/database/own-region/$ns https://own.example.test own-login 90d 0 0 4 * * *" ]; then
    pass "$name: the values at $old hold"; else fail "$name: the values at $old give '$got'"; fi
  got="$(q "$CLUSTERS | select(.metadata.name == \"$name\") | .spec.backup | $spec" "$TMP/both.yaml")"
  if [ "$got" = "s3://probe-bucket/database/probe-region/$ns https://objects.example.test object-storage 7d" ]; then
    pass "$name: $P wins over $old"; else fail "$name: with both places the backup is '$got'"; fi
done < "$TMP/names"
if render --set "$old.objectStore.bucket=own-bucket" --set "$old.objectStore.endpoint=https://own.example.test" > /dev/null 2> "$TMP/err" || ! grep -q "$P.region is required" "$TMP/err"; then
  fail "a bucket at $old without a region is not refused"; else pass "a bucket at $old without a region is refused"; fi

# A copy of the chart in which each read of the cluster is a value and the time is
# a random word: helm template has no cluster, and two names of one second are equal.
swap() { # <from> <to>: in the one define file of the copy, on exactly one line
  [ "$(grep -c -F -- "$1" "$TMP/chart/templates/_cnpg-backup.tpl")" = 1 ] || fail "not one line holds: $1"
  sed -i "s|$1|$2|" "$TMP/chart/templates/_cnpg-backup.tpl"
}
copy() {
  rm -rf "$TMP/chart"; cp -r "$chart_dir" "$TMP/chart"
  swap 'dateInZone "20060102t150405z" now "UTC"' 'uuidv4'
  swap 'lookup "v1" "ConfigMap" .namespace $record' '(dict "data" (dict "0-earlier" "s3://probe-bucket/earlier"))'
}
objects() { # <file> <name>: serverName|schedule|names in the record|keep policy
  q "$CLUSTERS | select(.metadata.name == \"$2\") | .spec.backup.barmanObjectStore.serverName" "$1"
  q "select(.kind == \"ScheduledBackup\" and .spec.cluster.name == \"$2\") | .metadata.name" "$1"
  q "select(.kind == \"ConfigMap\" and .metadata.name == \"$2-archives\") | (.data | keys | join(\" \")) + \"|\" + .metadata.annotations.\"helm.sh/resource-policy\"" "$1"
}
copy
helm template probe "$TMP/chart" "${BASE[@]}" "${BUCKET[@]}" "${ENDPOINT[@]}" "${REGION[@]}" > "$TMP/new.yaml"
swap 'lookup "postgresql.cnpg.io/v1" "Cluster" .namespace .name' '(dict "spec" (dict "backup" (dict "barmanObjectStore" (dict "serverName" "kept-life"))))'
helm template probe "$TMP/chart" "${BASE[@]}" "${BUCKET[@]}" "${ENDPOINT[@]}" "${REGION[@]}" > "$TMP/kept.yaml"
copy
swap 'lookup "postgresql.cnpg.io/v1" "Cluster" .namespace .name' '(dict "spec" (dict "backup" (dict "barmanObjectStore" (dict "destinationPath" "s3://x"))))'
helm template probe "$TMP/chart" "${BASE[@]}" "${BUCKET[@]}" "${ENDPOINT[@]}" "${REGION[@]}" > "$TMP/plain.yaml"
while read -r name ns; do
  got="$(objects "$TMP/new.yaml" "$name" | paste -sd' ')"
  life="${got%% *}"
  daily="$(printf '%s-daily' "$life" | cut -c1-63)"
  if [[ "$life" == "$name"-*-*-* ]] && [ "$got" = "$life ${daily%-} 0-earlier $life|keep" ]; then
    pass "$name: a new life has one new archive name in every object, and the record keeps the earlier one"
  else fail "$name: a new life renders '$got'"; fi
  got="$(objects "$TMP/kept.yaml" "$name" | paste -sd' ')"
  if [ "$got" = "kept-life kept-life-daily 0-earlier kept-life|keep" ]; then pass "$name: a Cluster that stands keeps its archive"
  else fail "$name: a Cluster that stands renders '$got'"; fi
  got="$(objects "$TMP/plain.yaml" "$name" | paste -sd' ')"
  if [ "${got%% *}" = "$name" ]; then pass "$name: an archive without a serverName is the one of the Cluster's name"
  else fail "$name: an archive without a serverName becomes '$got'"; fi
done < "$TMP/names"

exit "$FAIL"
