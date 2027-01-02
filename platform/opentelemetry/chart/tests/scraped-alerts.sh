#!/usr/bin/env bash
# bp-opentelemetry — the alerts on what the collector's receivers read, run by
# Prometheus' own rule test (promtool) over the series as the store receives
# them: each scraped series, with the labels namespace, pod and cluster.
#
#   A1  database-archive.yaml: the database of an Organization whose archive
#       fails raises DatabaseArchiveFailing after 15 minutes, as one of the
#       platform does, and the alert names its namespace and its cluster; so does
#       one that never archived (the time of a success is -1 then). It ends with
#       the next archived segment. A database that archives raises nothing;
#   A2  more than ten waiting segments raise DatabaseArchiveWaiting, and a database
#       that never had a base backup, or none for two days, DatabaseWithoutBackup;
#       its followers, which report the time 0, and the head of a replica cluster do
#       not;
#   A3  the series of A1 and A2 pass the last rule of the receiver, in the
#       namespace of an Organization and of the platform; another series of an
#       Organization's database does not (the limits of the store are sized for it);
#   A4  each check can fail;
#   A5  object-store-places.yaml: with the shipped number of places (three servers,
#       100 each) the alert comes above 240 taken ones, over the sum of the servers
#       and not for a single one, and the receiver forwards the two series it reads.
#
# promtool comes from Prometheus' release, by its SHA-256; PROMTOOL_BIN names a
# binary that is there already.
# Usage: tests/scraped-alerts.sh [chart_dir] (yq v4.44.3).
set -euo pipefail

PROMETHEUS_VERSION=3.8.1
PROMETHEUS_SHA256=a09972ced892cd298e353eb9559f1a90f499da3fb4ff0845be352fc138780ee7

chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
rules="$(cd "$chart_dir/../../.." && pwd)/clusters/_template/sovereign-region/observability"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }
pass() { echo "  ok    $*"; }

if [ -n "${PROMTOOL_BIN:-}" ]; then
  promtool="$PROMTOOL_BIN"
else
  name="prometheus-$PROMETHEUS_VERSION.linux-amd64"
  url="https://github.com/prometheus/prometheus/releases/download/v$PROMETHEUS_VERSION/$name.tar.gz"
  curl -sSfL --retry 3 --max-time 300 -o "$TMP/prometheus.tgz" "$url" || fail "downloading $url failed"
  echo "$PROMETHEUS_SHA256  $TMP/prometheus.tgz" | sha256sum -c --quiet - || fail "$url is not the pinned file"
  tar -xzf "$TMP/prometheus.tgz" -C "$TMP" "$name/promtool"
  promtool="$TMP/$name/promtool"
fi

# judge <rule file> <cases>: the cases over the rules of the file.
judge() {
  yq '.spec' "$1" > "$TMP/rules.yaml"
  cp "$2" "$TMP/cases.yaml"
  "$promtool" test rules "$TMP/cases.yaml"
}

archive="$rules/database-archive.yaml"
cat > "$TMP/archive-cases.yaml" <<'EOF'
rule_files: [rules.yaml]
evaluation_interval: 1m
tests:
  - name: the archive of an Organization's database fails from minute 5 on and works again from minute 30 on
    interval: 1m
    input_series:
      - series: 'cnpg_pg_stat_archiver_last_archived_time{namespace="acme", pod="web-db-1", cluster="web-db"}'
        values: '1000+60x4 1240x25 3100+60x30'
      - series: 'cnpg_pg_stat_archiver_last_failed_time{namespace="acme", pod="web-db-1", cluster="web-db"}'
        values: '-1x4 1300+60x24 2740x30'
      - series: 'cnpg_pg_stat_archiver_last_archived_time{namespace="acme", pod="good-db-1", cluster="good-db"}'
        values: '1000+60x60'
      - series: 'cnpg_pg_stat_archiver_last_failed_time{namespace="acme", pod="good-db-1", cluster="good-db"}'
        values: '-1x60'
    alert_rule_test:
      - {eval_time: 18m, alertname: DatabaseArchiveFailing, exp_alerts: []}
      - eval_time: 21m
        alertname: DatabaseArchiveFailing
        exp_alerts:
          - exp_labels: {severity: critical, namespace: acme, cluster: web-db, entity_kind: Cluster, entity_name: web-db}
            exp_annotations:
              summary: "The database acme/web-db fails to archive its WAL: it cannot be restored to a point after its last archived segment, and its volume fills."
      - {eval_time: 35m, alertname: DatabaseArchiveFailing, exp_alerts: []}
  - name: a database of an Organization never archived, one of the platform fails
    interval: 1m
    input_series:
      - series: 'cnpg_pg_stat_archiver_last_archived_time{namespace="acme", pod="new-db-1", cluster="new-db"}'
        values: '-1x30'
      - series: 'cnpg_pg_stat_archiver_last_failed_time{namespace="acme", pod="new-db-1", cluster="new-db"}'
        values: '1000+60x30'
      - series: 'cnpg_pg_stat_archiver_last_archived_time{namespace="shared-data", pod="shared-pg-1", cluster="shared-pg"}'
        values: '900x30'
      - series: 'cnpg_pg_stat_archiver_last_failed_time{namespace="shared-data", pod="shared-pg-1", cluster="shared-pg"}'
        values: '1000+60x30'
    alert_rule_test:
      - eval_time: 16m
        alertname: DatabaseArchiveFailing
        exp_alerts:
          - exp_labels: {severity: critical, namespace: acme, cluster: new-db, entity_kind: Cluster, entity_name: new-db}
            exp_annotations:
              summary: "The database acme/new-db fails to archive its WAL: it cannot be restored to a point after its last archived segment, and its volume fills."
          - exp_labels: {severity: critical, namespace: shared-data, cluster: shared-pg, entity_kind: Cluster, entity_name: shared-pg}
            exp_annotations:
              summary: "The database shared-data/shared-pg fails to archive its WAL: it cannot be restored to a point after its last archived segment, and its volume fills."
  - name: segments of an Organization's database wait for the archive
    interval: 1m
    input_series:
      - series: 'cnpg_collector_pg_wal_archive_status{namespace="acme", pod="web-db-1", cluster="web-db", value="ready"}'
        values: '11x30'
      - series: 'cnpg_collector_pg_wal_archive_status{namespace="acme", pod="good-db-1", cluster="good-db", value="ready"}'
        values: '10x30'
      - series: 'cnpg_collector_pg_wal_archive_status{namespace="acme", pod="good-db-1", cluster="good-db", value="done"}'
        values: '40x30'
    alert_rule_test:
      - eval_time: 16m
        alertname: DatabaseArchiveWaiting
        exp_alerts:
          - exp_labels: {severity: warning, namespace: acme, cluster: web-db, entity_kind: Cluster, entity_name: web-db}
            exp_annotations:
              summary: "More than ten WAL segments of the database acme/web-db have waited for the archive for 15 minutes."
  - name: a database has a backup each day, one has none since two days, one never had one, one is a replica of a peer
    interval: 5m
    input_series:
      - {series: 'cnpg_collector_last_available_backup_timestamp{namespace="acme", pod="good-db-1", cluster="good-db"}', values: '0x287 86400x287 172800x287'}
      - {series: 'cnpg_collector_last_available_backup_timestamp{namespace="acme", pod="good-db-2", cluster="good-db"}', values: '0x864'}
      - {series: 'cnpg_pg_stat_archiver_archived_count{namespace="acme", pod="good-db-1", cluster="good-db"}', values: '0+1x864'}
      - {series: 'cnpg_collector_last_available_backup_timestamp{namespace="acme", pod="late-db-1", cluster="late-db"}', values: '3600x864'}
      - {series: 'cnpg_pg_stat_archiver_archived_count{namespace="acme", pod="late-db-1", cluster="late-db"}', values: '0+1x864'}
      - {series: 'cnpg_collector_last_available_backup_timestamp{namespace="acme", pod="never-db-1", cluster="never-db"}', values: '0x864'}
      - {series: 'cnpg_pg_stat_archiver_archived_count{namespace="acme", pod="never-db-1", cluster="never-db"}', values: '0x864'}
      - {series: 'cnpg_collector_last_available_backup_timestamp{namespace="acme", pod="copy-db-1", cluster="copy-db"}', values: '0x864'}
    alert_rule_test:
      - {eval_time: 47h, alertname: DatabaseWithoutBackup, exp_alerts: []}
      - eval_time: 60h
        alertname: DatabaseWithoutBackup
        exp_alerts:
          - exp_labels: {severity: warning, namespace: acme, cluster: late-db, entity_kind: Cluster, entity_name: late-db}
            exp_annotations:
              summary: "The database acme/late-db has no base backup of the last two days: it cannot be restored to its present state."
          - exp_labels: {severity: warning, namespace: acme, cluster: never-db, entity_kind: Cluster, entity_name: never-db}
            exp_annotations:
              summary: "The database acme/never-db has no base backup of the last two days: it cannot be restored to its present state."
EOF
judge "$archive" "$TMP/archive-cases.yaml" > "$TMP/why" 2>&1 || fail "A1, A2: $(cat "$TMP/why")"
pass "A1, A2 an Organization's database that does not archive is alerted, one that archives is not"

# passes <values> <receiver> <label values joined by ;>: the series passes the receiver's keep rule.
passes() {
  local re
  re="$(R="$2" yq '.["opentelemetry-collector"].config.receivers[strenv(R)].config.scrape_configs[0].metric_relabel_configs[] | select(.action == "keep") | .regex' "$1")"
  [ -n "$re" ] || { echo "the receiver $2 has no keep rule"; return 2; }
  [[ "$3" =~ ^($re)$ ]]
}
a3() {
  local s
  for s in acme shared-data; do
    for m in cnpg_pg_stat_archiver_last_archived_time cnpg_pg_stat_archiver_last_failed_time cnpg_collector_pg_wal_archive_status cnpg_collector_last_available_backup_timestamp cnpg_outbox_oldest_unsent_age_seconds; do
      passes "$1" prometheus/cnpg "$s;$m" || { echo "dropped: $m of $s"; return 1; }
    done
  done
  for s in 'acme;cnpg_pg_settings_setting' 'acme;cnpg_pg_stat_database_xact_commit' 'not-shared-data;cnpg_pg_settings_setting' 'acme;go_goroutines'; do
    ! passes "$1" prometheus/cnpg "$s" || { echo "forwarded: $s"; return 1; }
  done
  passes "$1" prometheus/cnpg 'shared-data;cnpg_pg_settings_setting' || { echo "the platform's databases lost a series"; return 1; }
}
a3 "$chart_dir/values.yaml" > "$TMP/why" || fail "A3: $(cat "$TMP/why")"
pass "A3 the receiver forwards what the alerts read of every database, and of an Organization's nothing else"

# refuse <what> <sed expression>: the cases refuse the changed rule file.
refuse() {
  sed "$2" "$archive" > "$TMP/bad-rules.yaml"
  ! cmp -s "$archive" "$TMP/bad-rules.yaml" || fail "A4: '$1' changes nothing"
  if judge "$TMP/bad-rules.yaml" "$TMP/archive-cases.yaml" > "$TMP/why" 2>&1; then fail "A4: accepted: $1"; fi
  pass "A4 refused: $1"
}
refuse "an alert for the platform's databases alone" "s/cnpg_pg_stat_archiver_last_failed_time)/cnpg_pg_stat_archiver_last_failed_time{namespace='shared-data'})/"
refuse "an alert for the head of a replica cluster" 's/ and max by (namespace, cluster) (cnpg_pg_stat_archiver_archived_count) >= 0//'
refuse "an alert after an hour" 's/"for": "15m"/"for": "1h"/'
refuse "an alert at the first waiting segment" 's/ > 10"/ > 1"/'
sed 's/cnpg_pg_stat_archiver_\.+|//' "$chart_dir/values.yaml" > "$TMP/values.yaml"
if a3 "$TMP/values.yaml" > "$TMP/why"; then fail "A4: a receiver that drops the archiver's state is accepted"; fi
pass "A4 refused: a receiver that drops the archiver's state of an Organization's database"

places="$rules/object-store-places.yaml"
cat > "$TMP/places-cases.yaml" <<'EOF'
rule_files: [rules.yaml]
evaluation_interval: 1m
tests:
  - name: 240 places of 300 are taken, 85 of them on one server; one more from minute 30 on
    interval: 1m
    input_series:
      - {series: 'SeaweedFS_volumeServer_max_volumes{namespace="seaweedfs", pod="seaweedfs-volume-0"}', values: '100x60'}
      - {series: 'SeaweedFS_volumeServer_max_volumes{namespace="seaweedfs", pod="seaweedfs-volume-1"}', values: '100x60'}
      - {series: 'SeaweedFS_volumeServer_max_volumes{namespace="seaweedfs", pod="seaweedfs-volume-2"}', values: '100x60'}
      - {series: 'SeaweedFS_volumeServer_volumes{namespace="seaweedfs", pod="seaweedfs-volume-0", collection="a", type="volume"}', values: '45x60'}
      - {series: 'SeaweedFS_volumeServer_volumes{namespace="seaweedfs", pod="seaweedfs-volume-0", collection="b", type="volume"}', values: '40x60'}
      - {series: 'SeaweedFS_volumeServer_volumes{namespace="seaweedfs", pod="seaweedfs-volume-1", collection="a", type="volume"}', values: '80x60'}
      - {series: 'SeaweedFS_volumeServer_volumes{namespace="seaweedfs", pod="seaweedfs-volume-2", collection="c", type="volume"}', values: '75x29 76x30'}
    alert_rule_test:
      - {eval_time: 29m, alertname: ObjectStorePlacesLow, exp_alerts: []}
      - {eval_time: 40m, alertname: ObjectStorePlacesLow, exp_alerts: []}
      - eval_time: 46m
        alertname: ObjectStorePlacesLow
        exp_alerts:
          - exp_labels: {severity: warning, namespace: seaweedfs, entity_kind: StatefulSet, entity_name: seaweedfs-volume}
            exp_annotations:
              summary: "80.33% of the places of the object store seaweedfs are taken. When none is left, a new bucket accepts no object, and a new database has no backup."
EOF
judge "$places" "$TMP/places-cases.yaml" > "$TMP/why" 2>&1 || fail "A5: $(cat "$TMP/why")"
a5() {
  local m
  for m in SeaweedFS_volumeServer_max_volumes SeaweedFS_volumeServer_volumes; do
    passes "$1" prometheus/seaweedfs "$m" || { echo "dropped: $m"; return 1; }
  done
  ! passes "$1" prometheus/seaweedfs SeaweedFS_volumeServer_total_disk_size || { echo "forwarded: a series no alert reads"; return 1; }
}
a5 "$chart_dir/values.yaml" > "$TMP/why" || fail "A5: $(cat "$TMP/why")"
pass "A5 the object store's places are alerted above 240 of 300, before the last one is taken"
refuse_places() {
  sed "$2" "$places" > "$TMP/bad-rules.yaml"
  ! cmp -s "$places" "$TMP/bad-rules.yaml" || fail "A5: '$1' changes nothing"
  if judge "$TMP/bad-rules.yaml" "$TMP/places-cases.yaml" > "$TMP/why" 2>&1; then fail "A5: accepted: $1"; fi
  pass "A5 refused: $1"
}
refuse_places "an alert for each server alone" 's/sum by (namespace)/sum by (namespace, pod)/g'
refuse_places "an alert when the store is full" 's/> 0.8"/> 0.99"/'
sed 's/|SeaweedFS_volumeServer_volumes$//' "$chart_dir/values.yaml" > "$TMP/values.yaml"
if a5 "$TMP/values.yaml" > "$TMP/why"; then fail "A5: a receiver that drops the taken places is accepted"; fi
pass "A5 refused: a receiver that drops the taken places"

echo "bp-opentelemetry: the alerts speak for every database the collector reads, and for the object store's places (A1-A5)"
