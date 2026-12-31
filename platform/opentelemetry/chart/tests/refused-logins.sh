#!/usr/bin/env bash
# bp-opentelemetry — the collector counts the logins a database refuses
# (SOV-663). PostgreSQL reports a refused login in its log alone.
#
# The test runs the collector of the version the chart pins, with the rendered
# filelog receiver, processors, connector and pipelines of the logs. The log
# files lie in a folder of the test and the writers write to files; nothing else
# is changed. The lines are the CSV log of PostgreSQL 16 for real refused
# logins, in the JSON form of the operator's instance manager (CloudNativePG
# 1.29, pkg/management/postgres/logpipe: an empty field is left out) and in the
# file format of containerd.
#
#   R1  a refused login is counted once, with namespace, cluster, pod, database
#       and role: a wrong password (28P01), a role that is gone, a role that may
#       not log in (28000), a physical replica;
#   R2  nothing else is counted: another error of the database, a statement
#       whose text names the state, the same line of another container;
#   R3  a further refusal raises the running total, and without one no sample is
#       sent (the alert of bp-mimir relies on it);
#   R4  every line still reaches the log store, unchanged;
#   R5  the count holds the five labels and nothing of the message;
#   R6  the test can fail: without the transform nothing is counted.
#
# OTELCOL_BIN names a binary of the pinned version that is there already.
# Usage: tests/refused-logins.sh [chart_dir] (yq v4.44.3).
set -euo pipefail

OTELCOL_VERSION=0.150.1
OTELCOL_SHA256=82d87c52ee28c9b8753b475494f23ab041f98e6d73a20f4ecbff248d88e29a33

chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
tmp="$(mktemp -d)"
pid=""
cleanup() { [ -z "$pid" ] || { kill "$pid" 2>/dev/null || true; wait "$pid" 2>/dev/null || true; }; rm -rf "$tmp"; }
trap cleanup EXIT
die() {
  echo "FAIL: $1" >&2
  [ ! -s "$tmp/collector.log" ] || tail -20 "$tmp/collector.log" >&2
  exit 1
}
pass() { echo "  ok    $1"; }

pinned="$(yq '.["opentelemetry-collector"].image.tag' "$chart_dir/values.yaml")"
[ "$pinned" = "$OTELCOL_VERSION" ] || die "the chart pins the collector $pinned, this test runs $OTELCOL_VERSION: move the version and its SHA-256 here too"
if [ -n "${OTELCOL_BIN:-}" ]; then
  otelcol="$OTELCOL_BIN"
else
  url="https://github.com/open-telemetry/opentelemetry-collector-releases/releases/download/v$OTELCOL_VERSION/otelcol-contrib_${OTELCOL_VERSION}_linux_amd64.tar.gz"
  curl -sSfL --retry 3 --max-time 300 -o "$tmp/otelcol.tgz" "$url" || die "downloading $url failed"
  echo "$OTELCOL_SHA256  $tmp/otelcol.tgz" | sha256sum -c --quiet - || die "$url is not the pinned file"
  tar -xzf "$tmp/otelcol.tgz" -C "$tmp" otelcol-contrib
  otelcol="$tmp/otelcol-contrib"
fi

if ! ls "$chart_dir"/charts/*.tgz >/dev/null 2>&1; then
  bash "$chart_dir/../../../scripts/helm-dep.sh" build "$chart_dir" >/dev/null
fi
helm template opentelemetry "$chart_dir" --namespace opentelemetry > "$tmp/render.yaml" 2> "$tmp/render.err" || die "helm template failed: $(cat "$tmp/render.err")"
yq ea -N 'select(.kind == "ConfigMap" and .metadata.name == "opentelemetry-opentelemetry-collector-agent") | .data.relay' "$tmp/render.yaml" > "$tmp/relay.yaml"
[ -s "$tmp/relay.yaml" ] || die "the render has no collector configuration"

# config <out> <name>: the rendered configuration, reading <tmp>/<name>/pods and
# writing <tmp>/<name>/metrics.json and logs.json.
config() {
  mkdir -p "$tmp/$2/pods"
  DIR="$tmp/$2" yq '
    .receivers = {"filelog": .receivers.filelog}
    | .receivers.filelog.include = [strenv(DIR) + "/pods/*/*/*.log"]
    | .exporters = {"file/metrics": {"path": strenv(DIR) + "/metrics.json"}, "file/logs": {"path": strenv(DIR) + "/logs.json"}}
    | del(.extensions) | del(.service.extensions)
    | .service.telemetry = {"metrics": {"level": "none"}}
    | del(.service.pipelines.traces) | del(.service.pipelines.metrics)
    | .service.pipelines.logs.receivers = ["filelog"]
    | (.service.pipelines[].exporters[] | select(. == "otlp_http/mimir")) = "file/metrics"
    | (.service.pipelines[].exporters[] | select(. == "otlp_http/loki")) = "file/logs"
  ' "$tmp/relay.yaml" > "$1"
}
start() {
  "$otelcol" --config "$1" > "$tmp/collector.log" 2>&1 & pid=$!
  for _ in $(seq 120); do
    if grep -q 'Everything is ready' "$tmp/collector.log"; then return 0; fi
    kill -0 "$pid" 2>/dev/null || die "the collector ended"
    sleep 0.5
  done
  die "the collector did not start"
}
stop() { kill "$pid"; wait "$pid" 2>/dev/null || true; pid=""; }

# line <dir> <pod folder> <container> <logging_pod> <record>: one line of a container.
line() {
  mkdir -p "$tmp/$1/pods/$2/$3"
  printf '%s stdout F {"level":"info","ts":"2026-12-31T11:57:36.112Z","logger":"postgres","msg":"record","logging_pod":"%s","record":%s}\n' \
    "$(date -u +%Y-%m-%dT%H:%M:%S.%NZ)" "$4" "$5" >> "$tmp/$1/pods/$2/$3/0.log"
}
shared=shared-data_shared-pg-1_0b1c0a52-6c1c-4c39-9a1e-0d6f5e0f7a11
org=acme_wordpress-db-2-x-web-x-acme_5f0a7f3e-2f0b-4d0e-8d53-6f1f0c9f2b22
wrong_password='{"log_time":"2026-12-31 11:57:36.112 UTC","user_name":"keycloak","database_name":"keycloak","process_id":"1737534","connection_from":"192.0.2.10:59756","session_id":"6b364330.1a833e","session_line_num":"1","command_tag":"authentication","session_start_time":"2026-12-31 11:57:36 UTC","virtual_transaction_id":"3/5","transaction_id":"0","error_severity":"FATAL","sql_state_code":"28P01","message":"password authentication failed for user \"keycloak\"","detail":"Connection matched file \"/var/lib/postgresql/data/pgdata/pg_hba.conf\" line 1: \"host all all 127.0.0.1/32 scram-sha-256\"","backend_type":"client backend","query_id":"0"}'
role_gone='{"log_time":"2026-12-31 11:57:36.121 UTC","user_name":"gone","database_name":"keycloak","process_id":"1737536","error_severity":"FATAL","sql_state_code":"28P01","message":"password authentication failed for user \"gone\"","detail":"Role \"gone\" does not exist.\nConnection matched file \"/var/lib/postgresql/data/pgdata/pg_hba.conf\" line 1: \"host all all 127.0.0.1/32 scram-sha-256\"","backend_type":"client backend","query_id":"0"}'
no_login='{"log_time":"2026-12-31 11:57:36.130 UTC","user_name":"nologin","database_name":"wordpress","process_id":"1737538","command_tag":"startup","error_severity":"FATAL","sql_state_code":"28000","message":"role \"nologin\" is not permitted to log in","backend_type":"client backend","query_id":"0"}'
replica='{"log_time":"2026-12-31 11:57:36.140 UTC","user_name":"streaming_replica","process_id":"1737541","error_severity":"FATAL","sql_state_code":"28000","message":"no pg_hba.conf entry for replication connection from host \"192.0.2.11\", user \"streaming_replica\", no encryption","backend_type":"walsender","query_id":"0"}'
no_database='{"log_time":"2026-12-31 11:57:36.138 UTC","user_name":"keycloak","database_name":"nodb","process_id":"1737540","command_tag":"startup","error_severity":"FATAL","sql_state_code":"3D000","message":"database \"nodb\" does not exist","backend_type":"client backend","query_id":"0"}'
statement='{"log_time":"2026-12-31 11:57:36.149 UTC","user_name":"keycloak","database_name":"keycloak","process_id":"1737542","command_tag":"SELECT","error_severity":"ERROR","sql_state_code":"42703","message":"column \"nothing\" does not exist","query":"select nothing as \"sql_state_code\":\"28P01\"","query_pos":"8","application_name":"psql","backend_type":"client backend","query_id":"0"}'

# first <dir>: the first lines; seven of them.
first() {
  line "$1" "$shared" postgres shared-pg-1 "$wrong_password"
  line "$1" "$shared" postgres shared-pg-1 "$role_gone"
  line "$1" "$shared" postgres shared-pg-1 "$replica"
  line "$1" "$shared" postgres shared-pg-1 "$no_database"
  line "$1" "$shared" postgres shared-pg-1 "$statement"
  line "$1" "$org" postgres wordpress-db-2 "$no_login"
  line "$1" "$shared" other shared-pg-1 "$wrong_password"
}
# points <dir>: each sample sent, "name|temporality|monotonic|labels|value".
points() {
  [ -s "$tmp/$1/metrics.json" ] || return 0
  yq -p json -o json -I 0 '.' "$tmp/$1/metrics.json" | jq -r '.resourceMetrics[].scopeMetrics[].metrics[] | . as $m | .sum.dataPoints[]
    | "\($m.name)|\($m.sum.aggregationTemporality)|\($m.sum.isMonotonic)|\([.attributes[] | "\(.key)=\(.value.stringValue)"] | sort | join(","))|\(.asInt)"' | sort
}
logs() {
  [ -s "$tmp/$1/logs.json" ] || return 0
  jq -r '.resourceLogs[].scopeLogs[].logRecords[].body.stringValue' "$tmp/$1/logs.json"
}
# lines_of <n> <function> <dir>: waits until it prints n lines.
lines_of() {
  local n=0
  for _ in $(seq 60); do
    n="$("$2" "$3" | wc -l)"
    [ "$n" -lt "$1" ] || return 0
    sleep 0.5
  done
  echo "    $2 has $n lines, want $1"; return 1
}

config "$tmp/a.yaml" a
start "$tmp/a.yaml"
first a
lines_of 7 logs a || die "R4: not every line reached the log store"
lines_of 4 points a || die "R1: $(points a)"
# 2 is the temporality "cumulative", the one the metric store takes.
want='database_logins_refused_total|2|true|cluster=shared-pg,database=keycloak,namespace=shared-data,pod=shared-pg-1,role=gone|1
database_logins_refused_total|2|true|cluster=shared-pg,database=keycloak,namespace=shared-data,pod=shared-pg-1,role=keycloak|1
database_logins_refused_total|2|true|cluster=shared-pg,database=replication,namespace=shared-data,pod=shared-pg-1,role=streaming_replica|1
database_logins_refused_total|2|true|cluster=wordpress-db,database=wordpress,namespace=acme,pod=wordpress-db-2-x-web-x-acme,role=nologin|1'
[ "$(points a)" = "$want" ] || die "R1, R2, R5: want
$want
got
$(points a)"
pass "R1 a refused login is counted with its namespace, cluster, pod, database and role"
pass "R2 no other line is counted"
pass "R5 the count holds the five labels alone"

line a "$shared" postgres shared-pg-1 "$wrong_password"
lines_of 5 points a || die "R3: the further refusal is not counted"
sleep 5
got="$(points a | grep 'role=keycloak' | sed 's/.*|//' | tr '\n' ' ')"
[ "$got" = "1 2 " ] || die "R3: the totals of the role keycloak are '$got', want '1 2 '"
[ "$(points a | wc -l)" = 5 ] || die "R3: samples were sent without a refusal"
pass "R3 a further refusal raises the total; without one no sample is sent"

cut -d ' ' -f 4- "$tmp"/a/pods/*/*/0.log | sort > "$tmp/written"
logs a | sort > "$tmp/stored"
cmp -s "$tmp/written" "$tmp/stored" || die "R4: the log store has other lines than the containers wrote"
pass "R4 every line reaches the log store unchanged"
stop

config "$tmp/b-full.yaml" b
yq '.service.pipelines.logs.processors -= ["transform/database_logins"]' "$tmp/b-full.yaml" > "$tmp/b.yaml"
start "$tmp/b.yaml"
first b
lines_of 7 logs b || die "R6: not every line reached the log store"
sleep 2
[ -z "$(points b)" ] || die "R6: counted without the transform: $(points b)"
pass "R6 without the transform nothing is counted"

echo "bp-opentelemetry: the collector counts the logins a database refuses (R1-R6)"
