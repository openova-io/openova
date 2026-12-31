#!/usr/bin/env bash
# bp-mimir — a part of the platform that can no longer sign in to its database
# is alerted; a mistyped password is not (SOV-663).
#
#   D1  Prometheus' own rule test (promtool) runs the rendered rule over series
#       as the collector sends them, one sample for each refusal:
#         - refused every 30 seconds: fires within minutes, names role,
#           database and database cluster, and ends when the refusals end;
#         - refused once in each start of a container that waits five minutes
#           between two starts: fires;
#         - one refused login, on a series that is new and on one that already
#           stands at 41: never fires;
#         - three attempts within a minute, by a person: never fires;
#   D2  the collector makes the count the rule reads, with the labels it reads
#       (platform/opentelemetry/chart/values.yaml);
#   D3  without the PrometheusRule kind the chart renders without the alert;
#   D4  each check can fail.
#
# promtool comes from Prometheus' release, by its SHA-256; PROMTOOL_BIN names a
# binary that is there already.
# Usage: tests/database-logins-refused.sh [chart_dir] (yq v4.44.3).
set -euo pipefail

PROMETHEUS_VERSION=3.8.1
PROMETHEUS_SHA256=a09972ced892cd298e353eb9559f1a90f499da3fb4ff0845be352fc138780ee7

chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
root="$(cd "$chart_dir/../../.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }
otel_values="$root/platform/opentelemetry/chart/values.yaml"
[ -s "$otel_values" ] || fail "$otel_values is missing or empty"
KIND=monitoring.coreos.com/v1/PrometheusRule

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

if ! ls "$chart_dir"/charts/*.tgz >/dev/null 2>&1; then
  bash "$root/scripts/helm-dep.sh" build "$chart_dir" >/dev/null
fi
# render <out> [helm args]: the release, and the rules of its object in <out>.rules.
render() {
  local out="$1"; shift
  helm template mimir "$chart_dir" --namespace mimir "$@" > "$out" 2> "$out.err" || fail "helm template failed: $(cat "$out.err")"
  yq ea 'select(.kind == "PrometheusRule" and .metadata.name == "*-database-logins") | .spec' "$out" > "$out.rules"
}

cat > "$TMP/cases.yaml" <<'EOF'
rule_files: [rules.yaml]
evaluation_interval: 1m
tests:
  - name: refused every 30 seconds for 20 minutes
    interval: 30s
    input_series:
      - series: 'database_logins_refused_total{namespace="shared-data", cluster="shared-pg", pod="shared-pg-1", database="keycloak", role="keycloak"}'
        values: '1+1x40'
    alert_rule_test:
      - {eval_time: 9m, alertname: DatabaseLoginsRefused, exp_alerts: []}
      - eval_time: 10m
        alertname: DatabaseLoginsRefused
        exp_alerts:
          - exp_labels: {severity: critical, namespace: shared-data, database: keycloak, role: keycloak, entity_kind: Cluster, entity_name: shared-pg}
            exp_annotations:
              summary: "The database shared-data/shared-pg keeps refusing the login of the role keycloak to keycloak"
              description: "The part of the platform that signs in with this role has no access to its data. What to look at first stands in the runbooks, section \"A database refuses a login\"."
      - {eval_time: 28m, alertname: DatabaseLoginsRefused, exp_alerts: []}
  - name: refused once in each start of a container, with more than five minutes between two starts
    interval: 30s
    input_series:
      - series: 'database_logins_refused_total{namespace="gitea", cluster="gitea-pg", pod="gitea-pg-1", database="gitea", role="gitea"}'
        values: '1 _x11 2 _x11 3 _x11 4 _x11 5'
    alert_rule_test:
      - eval_time: 14m
        alertname: DatabaseLoginsRefused
        exp_alerts:
          - exp_labels: {severity: critical, namespace: gitea, database: gitea, role: gitea, entity_kind: Cluster, entity_name: gitea-pg}
            exp_annotations:
              summary: "The database gitea/gitea-pg keeps refusing the login of the role gitea to gitea"
              description: "The part of the platform that signs in with this role has no access to its data. What to look at first stands in the runbooks, section \"A database refuses a login\"."
  - name: one refused login, on a new series and on one that stands at 41, and three within a minute
    interval: 30s
    input_series:
      - series: 'database_logins_refused_total{namespace="harbor", cluster="new", pod="new-1", database="a", role="a"}'
        values: '_x10 1 _x60'
      - series: 'database_logins_refused_total{namespace="harbor", cluster="old", pod="old-1", database="b", role="b"}'
        values: '41 _x40 42 _x60'
      - series: 'database_logins_refused_total{namespace="harbor", cluster="person", pod="person-1", database="c", role="c"}'
        values: '_x10 1 2 3 _x60'
    promql_expr_test:
      # The rule sees the login; it is the time that keeps the alert back.
      - expr: count(count_over_time(database_logins_refused_total[7m]) > 0)
        eval_time: 6m
        exp_samples: [{labels: '{}', value: 3}]
    alert_rule_test:
EOF
for m in $(seq 1 35); do
  echo "      - {eval_time: ${m}m, alertname: DatabaseLoginsRefused, exp_alerts: []}" >> "$TMP/cases.yaml"
done

d1() {
  [ -s "$1.rules" ] || { echo "no PrometheusRule for the refused logins"; return 1; }
  cp "$1.rules" "$TMP/rules.yaml"
  "$promtool" test rules "$TMP/cases.yaml"
}
# d2 <collector values>: the count and the labels of the rendered expression.
d2() {
  local labels
  labels="$(yq '.["opentelemetry-collector"].config.connectors["count/database_logins"].logs.database_logins_refused_total.attributes | map(.key) | join(",")' "$1")"
  [ "$labels" = namespace,cluster,pod,database,role ] || { echo "the collector's count has the labels '$labels'"; return 1; }
}

render "$TMP/r.yaml" --api-versions "$KIND"
d1 "$TMP/r.yaml" > "$TMP/why" 2>&1 || fail "D1: $(cat "$TMP/why")"
echo "  ok    D1 a login that stays refused is alerted, a mistyped one is not"
d2 "$otel_values" > "$TMP/why" || fail "D2: $(cat "$TMP/why")"
echo "  ok    D2 the collector makes the count"
render "$TMP/nokind.yaml"
[ ! -s "$TMP/nokind.yaml.rules" ] || fail "D3: the alert is rendered without its kind"
echo "  ok    D3 no alert without its kind"

# refuse <what> <helm args>: D1 refuses the changed rule.
refuse() {
  local what="$1"; shift
  render "$TMP/m.yaml" --api-versions "$KIND" "$@"
  if d1 "$TMP/m.yaml" > "$TMP/why" 2>&1; then fail "D4: D1 accepts $what"; fi
  echo "  ok    D4 D1 refuses $what"
}
refuse "an alert that one refused login fires" --set databaseLoginRules.for=5m
refuse "an alert that misses a container's starts" --set databaseLoginRules.gap=3m
refuse "an alert after an hour" --set databaseLoginRules.for=1h
refuse "no alert" --set databaseLoginRules.enabled=false
sed 's/- key: role/- key: user/' "$otel_values" > "$TMP/otel.yaml"
if d2 "$TMP/otel.yaml" >/dev/null; then fail "D4: D2 accepts a count without the role"; fi
echo "  ok    D4 D2 refuses a count without the role"

echo "bp-mimir: a login that a database keeps refusing is alerted (D1-D4)"
