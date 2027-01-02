#!/usr/bin/env bash
# Render test of the scheduled database backup of bp-postgres (decision record
# 0036, B1 database row and B7; FND-183): templates/backup.yaml and the
# helpers bp-postgres.backup* of templates/_helpers.tpl.
#
#   B1  Default render (no bucket): no ScheduledBackup and no spec.backup.
#   B2  A bucket on a singleton: the Cluster archives to
#       s3://<bucket>/database/<region>/<namespace> under its own name, with the
#       key pair from the named Secret, and the chart renders no Secret; one
#       ScheduledBackup at the defaults of record 0036 (02:00 daily, 30 days).
#   B3  A bucket on a replica half: the replica Cluster archives under its
#       own name and its region's path, and the ScheduledBackup targets it.
#   B3c An upgrade brings a database that never archived to its archive: its
#       primary restarts in place, because a switchover waits for an upload
#       that the old Pod cannot do. One that archives switches over.
#   B4  A bucket with any one required value empty fails the render and
#       names that value.
#   B5  The schedule and the retention are values an installation may change.
#   B6  The Secret register's entry database-backup-bucket is class K in the
#       namespace of the platform database clusters and matches the default
#       Secret name, and nothing longer.
#   B7  The kit: slots 16a, 16c and 16d, rendered with the values they set and
#       the values they take from flux-system/object-storage, give each of the
#       three shared databases an archive and one ScheduledBackup, and the
#       bucket's Secret is copied into the namespace of the databases.
#
# Usage: bash tests/backup-render.sh [CHART_DIR]. Needs helm and yq (v4).
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
ROOT="$(cd "$CHART_DIR/../../.." && pwd)"
REGISTER="$ROOT/scripts/secret-guard-baselines/secret-object-register.yaml"
TEMPLATE="$ROOT/clusters/_template"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }
pass() { echo "  PASS  $1"; }
# want <label> <expected> <actual>
life_of() { # <label> <cluster> <archive name>: the cluster's name and the time of the render
  [[ "$3" =~ ^$2-[0-9]{8}t[0-9]{6}z$ ]] || fail "$1: '$3' is not a new archive name of $2"
}
want() { [ "$3" = "$2" ] || fail "$1: expected '$2', got '$3'"; }
# count <kind> <file>: the number of documents of that kind
count() { yq -N "select(.kind == \"$1\") | .metadata.name" "$2" | grep -c . || true; }

cd "$CHART_DIR"
if [ ! -d charts ] || [ -z "$(ls -A charts 2>/dev/null)" ]; then
  helm dependency build >/dev/null
fi
API=(--api-versions postgresql.cnpg.io/v1)

cat > "$TMP/on.values.yaml" <<'YAML'
instance:
  name: shared-pg
  namespace: shared-data
topology:
  mode: singleton
  instances: 1
backup:
  region: region-a
  objectStore:
    bucket: sov-bucket
    endpoint: https://s3.example.test
YAML

# ── B1 ────────────────────────────────────────────────────────────────────
helm template shared-pg . --namespace shared-data "${API[@]}" \
  --set instance.name=shared-pg --set instance.namespace=shared-data > "$TMP/default.yaml"
want "B1 Clusters" "1" "$(count Cluster "$TMP/default.yaml")"
want "B1 ScheduledBackups" "0" "$(count ScheduledBackup "$TMP/default.yaml")"
want "B1 spec.backup" "null" "$(yq -N 'select(.kind == "Cluster") | .spec.backup' "$TMP/default.yaml")"
pass "B1 default render, no bucket: no ScheduledBackup, no spec.backup"

# ── B2 ────────────────────────────────────────────────────────────────────
helm template shared-pg . --namespace shared-data "${API[@]}" -f "$TMP/on.values.yaml" > "$TMP/on.yaml"
yq -N 'select(.kind == "Cluster")' "$TMP/on.yaml" > "$TMP/on-cluster.yaml"
c() { yq -N "$1" "$TMP/on-cluster.yaml"; }
want "B2 Cluster" "shared-pg" "$(c '.metadata.name')"
want "B2 retentionPolicy" "30d" "$(c '.spec.backup.retentionPolicy')"
want "B2 destinationPath" "s3://sov-bucket/database/region-a/shared-data" "$(c '.spec.backup.barmanObjectStore.destinationPath')"
life="$(c '.spec.backup.barmanObjectStore.serverName')"
life_of "B2 serverName" shared-pg "$life"
# A newer S3 client adds a checksum to every upload; some S3-compatible stores refuse it.
CHECKSUMS="AWS_REQUEST_CHECKSUM_CALCULATION=when_required,AWS_RESPONSE_CHECKSUM_VALIDATION=when_required"
checksums() { yq -N 'select(.kind == "Cluster") | [.spec.env[] | .name + "=" + .value] | sort | join(",")' "$1" | sed "/^\$/d"; }
want "B2 checksum variables" "$CHECKSUMS" "$(checksums "$TMP/on.yaml")"
# An instance that starts before the store's login never archives, so it waits for the Secret.
LOGIN="object-storage s3-region false"
waits() { yq -N 'select(.kind == "Cluster") | .spec.projectedVolumeTemplate.sources[].secret | [.name, .items[].key, .optional // false] | join(" ")' "$1" | sed "/^\$/d"; }
want "B2 waits for the login" "$LOGIN" "$(waits "$TMP/on.yaml")"
want "B2 without a bucket nothing to wait for" "" "$(waits "$TMP/default.yaml")"
# The version with its digest: a node that holds the build under another tag starts it
# without a pull, also where the registry itself stands on this database. Every place
# that names this version names the same digest.
PIN=':[0-9]+\.[0-9][^:/@]*@sha256:[0-9a-f]{64}$'
pin="$(yq -N '.instance.pgVersion' values.yaml)"
want "B2 one digest for this version" "@${pin#*@}" \
  "$(git -C "$ROOT" grep -hE "(pgVersion|default|image:|IMG=).*${pin%%@*}" -- platform products infra ':!*/Chart.yaml' | sed -E "s/^.*${pin%%@*}//; s/[^@0-9a-z:].*$//" | sort -u)"
want "B2 one image version" "1" "$(c '.spec.imageName' | grep -cE "$PIN")"
want "B2 endpointURL" "https://s3.example.test" "$(c '.spec.backup.barmanObjectStore.endpointURL')"
for k in accessKeyId:s3-access-key secretAccessKey:s3-secret-key region:s3-region; do
  want "B2 s3Credentials.${k%%:*}" "object-storage/${k#*:}" \
    "$(c ".spec.backup.barmanObjectStore.s3Credentials.${k%%:*}.name + \"/\" + .spec.backup.barmanObjectStore.s3Credentials.${k%%:*}.key")"
done
want "B2 keys under s3Credentials" "accessKeyId,region,secretAccessKey" "$(c '.spec.backup.barmanObjectStore.s3Credentials | keys | sort | join(",")')"
want "B2 Secrets rendered" "$(count Secret "$TMP/default.yaml")" "$(count Secret "$TMP/on.yaml")"
yq -N 'select(.kind == "ScheduledBackup")' "$TMP/on.yaml" > "$TMP/on-sb.yaml"
b() { yq -N "$1" "$TMP/on-sb.yaml"; }
want "B2 ScheduledBackups" "1" "$(count ScheduledBackup "$TMP/on.yaml")"
want "B2 ScheduledBackup" "$life-daily/shared-data" "$(b '.metadata.name + "/" + .metadata.namespace')"
want "B2 schedule" "0 0 2 * * *" "$(b '.spec.schedule')"
want "B2 target" "shared-pg/barmanObjectStore/self/true" "$(b '.spec.cluster.name + "/" + .spec.method + "/" + .spec.backupOwnerReference + "/" + (.spec.immediate | tostring)')"
pass "B2 singleton: archive path, server name, key Secret reference and one daily ScheduledBackup at the defaults of record 0036"

# ── B3 ────────────────────────────────────────────────────────────────────
cat > "$TMP/replica.values.yaml" <<'YAML'
topology:
  mode: active-hot-standby
  side: replica
  instances: 3
  primary: { region: region-a }
  replica: { region: region-b }
backup:
  region: region-b
YAML
helm template shared-pg . --namespace shared-data "${API[@]}" -f "$TMP/on.values.yaml" -f "$TMP/replica.values.yaml" > "$TMP/replica.yaml"
want "B3 Clusters" "shared-pg-replica" "$(yq -N 'select(.kind == "Cluster") | .metadata.name' "$TMP/replica.yaml")"
life="$(yq -N 'select(.kind == "Cluster") | .spec.backup.barmanObjectStore.serverName' "$TMP/replica.yaml")"
life_of "B3 serverName" shared-pg-replica "$life"
want "B3 checksum variables" "$CHECKSUMS" "$(checksums "$TMP/replica.yaml")"
want "B3 waits for the login" "$LOGIN" "$(waits "$TMP/replica.yaml")"
want "B3 one image version" "1" "$(yq -N 'select(.kind == "Cluster") | .spec.imageName' "$TMP/replica.yaml" | grep -cE "$PIN")"
want "B3 archive" "s3://sov-bucket/database/region-b/shared-data" \
  "$(yq -N 'select(.kind == "Cluster") | .spec.backup.barmanObjectStore.destinationPath' "$TMP/replica.yaml")"
want "B3 ScheduledBackup" "$life-daily shared-pg-replica" \
  "$(yq -N 'select(.kind == "ScheduledBackup") | .metadata.name + " " + .spec.cluster.name' "$TMP/replica.yaml")"
pass "B3 replica half: the replica Cluster archives under its own name and region, and the ScheduledBackup targets it"

# ── B3b ─────────────────────────────────────────────────────────────────────
# One archive per life of the database. A copy of the chart in which each read of
# the cluster is a value and the time is a random word: helm template has no
# cluster, and two names of one second are equal.
swap() { # <file> <from> <to>, on exactly one line of the copy
  [ "$(grep -c -F -- "$2" "$TMP/chart/templates/$1")" = 1 ] || fail "B3b not one line of $1 holds: $2"
  sed -i "s|$2|$3|" "$TMP/chart/templates/$1"
}
lives() { # <chart> <file>: serverName, ScheduledBackup, record and its policy
  helm template shared-pg "$1" --namespace shared-data "${API[@]}" -f "$TMP/on.values.yaml" > "$2"
  { yq -N 'select(.kind == "Cluster") | .spec.backup.barmanObjectStore.serverName' "$2"
    yq -N 'select(.kind == "ScheduledBackup") | .metadata.name' "$2"
    yq -N 'select(.kind == "ConfigMap" and .metadata.name == "shared-pg-archives") | (.data | keys | join(" ")) + "|" + .metadata.annotations."helm.sh/resource-policy"' "$2"
  } | paste -sd' '
}
LIVE='lookup "postgresql.cnpg.io/v1" "Cluster" $namespace $name'
copy() {
  rm -rf "$TMP/chart"; cp -r . "$TMP/chart"
  swap _helpers.tpl 'dateInZone "20060102t150405z" now "UTC"' 'uuidv4'
  swap backup.yaml 'lookup "v1" "ConfigMap" $namespace $record' '(dict "data" (dict "earlier-life" "s3://sov-bucket/earlier"))'
}
copy
got="$(lives "$TMP/chart" "$TMP/new.yaml")"; life="${got%% *}"
[[ "$life" == shared-pg-*-*-* ]] || fail "B3b a new life is named '$life'"
want "B3b a new life" "$life $(cut -c1-63 <<<"$life-daily") earlier-life $life|keep" "$got"
want "B3b the path in the record" "s3://sov-bucket/database/region-a/shared-data" \
  "$(LIFE="$life" yq -N 'select(.kind == "ConfigMap" and .metadata.name == "shared-pg-archives") | .data[strenv(LIFE)]' "$TMP/new.yaml")"
swap _helpers.tpl "$LIVE" '(dict "spec" (dict "backup" (dict "barmanObjectStore" (dict "serverName" "shared-pg"))))'
want "B3b a Cluster that stands" "shared-pg shared-pg-daily earlier-life shared-pg|keep" "$(lives "$TMP/chart" "$TMP/kept.yaml")"
copy
swap _helpers.tpl "$LIVE" '(dict "spec" (dict "backup" (dict "barmanObjectStore" (dict "destinationPath" "s3://x"))))'
got="$(lives "$TMP/chart" "$TMP/plain.yaml")"
want "B3b an archive without a serverName" "shared-pg" "${got%% *}"
pass "B3b a new life gets a new archive in every object, a Cluster that stands keeps its own, and the record keeps the earlier names"

# ── B3c ─────────────────────────────────────────────────────────────────────
# The primary with followers, rendered over a Cluster in each state it can stand in.
cat > "$TMP/primary.values.yaml" <<'YAML'
topology:
  mode: active-hot-standby
  side: primary
  instances: 3
  primary: { region: region-a }
  replica: { region: region-b }
YAML
METHOD_LIVE='lookup "postgresql.cnpg.io/v1" "Cluster" $namespace $cluster'
method() { # <the Cluster that stands, a template expression> [helm flag...]: how the primary is updated, and whether the archive is set
  rm -rf "$TMP/chart"; cp -r . "$TMP/chart"
  swap _helpers.tpl "$METHOD_LIVE" "$1"
  swap _helpers.tpl "$LIVE" "$1"
  helm template shared-pg "$TMP/chart" --namespace shared-data "${API[@]}" -f "$TMP/on.values.yaml" -f "$TMP/primary.values.yaml" "${@:2}" \
    | yq -N 'select(.kind == "Cluster") | [.metadata.name, .spec.instances, .spec.primaryUpdateMethod, (.spec.backup != null)] | join(" ")' | sed '/^$/d'
}
standing() { # <spec> <status of ContinuousArchiving, or none>
  local conditions='(list (dict "type" "Ready" "status" "True"))'
  [ "$2" = none ] || conditions="(list (dict \"type\" \"Ready\" \"status\" \"True\") (dict \"type\" \"ContinuousArchiving\" \"status\" \"$2\"))"
  echo "(dict \"spec\" $1 \"status\" (dict \"conditions\" $conditions))"
}
WITH='(dict "backup" (dict "barmanObjectStore" (dict "serverName" "shared-pg")))'
want "B3c an archive that never worked" "shared-pg 3 restart true" "$(method "$(standing "$WITH" False)")"
want "B3c an archive the operator says nothing of" "shared-pg 3 restart true" "$(method "$(standing "$WITH" none)")"
want "B3c no archive before, and the operator reports True" "shared-pg 3 restart true" "$(method "$(standing '(dict "instances" 1)' True)")"
want "B3c an archive that works" "shared-pg 3 switchover true" "$(method "$(standing "$WITH" True)")"
want "B3c a new database" "shared-pg 3 switchover true" "$(method '(dict)')"
want "B3c no bucket" "shared-pg 3 switchover false" "$(method "$(standing '(dict "instances" 3)' True)" --set-string backup.objectStore.bucket=)"
pass "B3c the primary of a database that does not archive restarts in place at the upgrade, one that archives switches over"

# ── B4 ────────────────────────────────────────────────────────────────────
for k in objectStore.endpoint objectStore.secretName region; do
  if helm template shared-pg . --namespace shared-data "${API[@]}" -f "$TMP/on.values.yaml" \
      --set-string "backup.$k=" > /dev/null 2> "$TMP/b4.err"; then
    fail "B4 backup.$k empty: the render succeeded"
  fi
  grep -q -F "backup.$k is required" "$TMP/b4.err" || fail "B4 backup.$k empty: the error does not name the value: $(cat "$TMP/b4.err")"
done
pass "B4 with a bucket, each of the three other required values, when empty, fails the render and is named"

# ── B5 ────────────────────────────────────────────────────────────────────
helm template shared-pg . --namespace shared-data "${API[@]}" -f "$TMP/on.values.yaml" \
  --set-string backup.schedule="0 30 3 * * *" --set-string backup.retentionPolicy=14d > "$TMP/override.yaml"
want "B5 schedule" "0 30 3 * * *" "$(yq -N 'select(.kind == "ScheduledBackup") | .spec.schedule' "$TMP/override.yaml")"
want "B5 retentionPolicy" "14d" "$(yq -N 'select(.kind == "Cluster") | .spec.backup.retentionPolicy' "$TMP/override.yaml")"
pass "B5 an installation may change the schedule and the retention"

# ── B6 ────────────────────────────────────────────────────────────────────
[ -f "$REGISTER" ] || fail "B6 register not found: $REGISTER"
want "B6 entry" "shared-data K none" "$(yq -N '.entries[] | select(.id == "database-backup-bucket") | .namespace + " " + .class + " " + .removal' "$REGISTER")"
re="$(yq -N '.entries[] | select(.id == "database-backup-bucket") | .name' "$REGISTER")"
name="$(yq -N '.backup.objectStore.secretName' values.yaml)"
grep -q -E "$re" <<<"$name" || fail "B6 the entry's name $re does not match the default Secret $name"
for n in object-storage-x shared-pg-object-storage; do
  if grep -q -E "$re" <<<"$n"; then fail "B6 the entry's name $re matches $n"; fi
done
pass "B6 the register entry database-backup-bucket matches the default Secret of the backup"

# ── B7 ────────────────────────────────────────────────────────────────────
# A slot's own values, with each ${NAME}, ${NAME:-default} and ${NAME:=default}
# replaced as Flux does; the names set here are those the case needs.
slot_values() {
  yq -N "select(.kind == \"HelmRelease\" and .metadata.name == \"$2\") | .spec.values" "$TEMPLATE/bootstrap-kit/$1" \
    | sed -E -e 's/\$\{SOVEREIGN_ENABLE_SHARED_PG(:?[-=][^}]*)?\}/true/g' \
             -e 's/\$\{SOVEREIGN_REGION_CANONICAL_LABEL(:?[-=][^}]*)?\}/region-a/g' \
             -e 's/\$\{SOVEREIGN_FQDN(:?[-=][^}]*)?\}/sovereign.example.test/g' \
             -e 's/\$\{[A-Z0-9_]+:?[-=]([^}]*)\}/\1/g'
}
# from <slot file> <release> <target path>: the Secret and the key it is read from, and whether it may be absent
from() {
  yq -N "select(.kind == \"HelmRelease\" and .metadata.name == \"$2\") | .spec.valuesFrom[] | select(.targetPath == \"$3\") | .kind + \"/\" + .name + \"/\" + .valuesKey + \"/\" + ((.optional // false) | tostring)" "$TEMPLATE/bootstrap-kit/$1"
}
# The names of this purpose, last and optional: only an installation whose platform
# store is the kit's own has this ConfigMap (INF-646).
PURPOSES='ConfigMap/${OBJECT_STORAGE_PURPOSES_MAP:=object-storage-purposes-unused}'
for s in 16a-bp-postgres-shared:shared-pg 16c-bp-postgres-shared-b:shared-pg-b 16d-bp-postgres-shared-c:shared-pg-c; do
  file="${s%%:*}.yaml"; rel="bp-${file#*-bp-}"; rel="${rel%.yaml}"; db="${s##*:}"
  want "B7 $file bucket" "$(printf '%s\n' Secret/object-storage/s3-bucket/false "$PURPOSES/DATABASE_ARCHIVES_BUCKET/true")" \
    "$(from "$file" "$rel" backup.objectStore.bucket)"
  want "B7 $file login" "$PURPOSES/DATABASE_ARCHIVES_SECRET/true" "$(from "$file" "$rel" backup.objectStore.secretName)"
  want "B7 $file endpoint" "Secret/object-storage/s3-endpoint/false" "$(from "$file" "$rel" backup.objectStore.endpoint)"
  slot_values "$file" "$rel" > "$TMP/$db.values.yaml"
  helm template "$db" . --namespace shared-data "${API[@]}" -f "$TMP/$db.values.yaml" \
    --set-string backup.objectStore.bucket=sov-bucket --set-string backup.objectStore.endpoint=https://s3.example.test > "$TMP/$db.yaml"
  life="$(yq -N 'select(.kind == "Cluster") | .spec.backup.barmanObjectStore.serverName' "$TMP/$db.yaml")"
  life_of "B7 $file serverName" "$db" "$life"
  want "B7 $file checksum variables" "$CHECKSUMS" "$(checksums "$TMP/$db.yaml")"
  want "B7 $file waits for the login" "$LOGIN" "$(waits "$TMP/$db.yaml")"
  want "B7 $file one image version" "1" "$(yq -N 'select(.kind == "Cluster") | .spec.imageName' "$TMP/$db.yaml" | grep -cE "$PIN")"
  want "B7 $file ScheduledBackup" "$life-daily/shared-data/$db" \
    "$(yq -N 'select(.kind == "ScheduledBackup") | .metadata.name + "/" + .metadata.namespace + "/" + .spec.cluster.name' "$TMP/$db.yaml")"
  want "B7 $file archive" "$db s3://sov-bucket/database/region-a/shared-data $life object-storage" \
    "$(yq -N 'select(.kind == "Cluster") | .metadata.name + " " + (.spec.backup.barmanObjectStore | .destinationPath + " " + .serverName + " " + .s3Credentials.accessKeyId.name)' "$TMP/$db.yaml")"
done
for a in reflection-allowed-namespaces reflection-auto-namespaces; do
  names="$(yq -N ".metadata.annotations.\"reflector.v1.k8s.emberstack.com/$a\"" "$TEMPLATE/bootstrap-secrets/object-storage.yaml")"
  grep -q -x -F shared-data <<<"${names//,/$'\n'}" || fail "B7 object-storage: $a does not name shared-data"
done
pass "B7 kit slots 16a, 16c and 16d: each shared database archives and has one daily ScheduledBackup, and the bucket's Secret reaches shared-data"

echo "backup-render: all cases passed"
