#!/usr/bin/env bash
# The database operator's replicas (CTL-827). Only the operator can name
# another instance as the standby that confirms a write, so a second replica
# must stand on another machine and take over by the lease. That it does not
# hold the install while it waits for its machine is kit slot 16's
# healthCheckExprs, judged by
# tests/e2e/bootstrap-kit/cnpg_operator_replicas_ctl827_test.go.
#
# Usage: bash tests/operator-replicas.sh [CHART_DIR]
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

if ! ls "$CHART_DIR"/charts/cloudnative-pg-*.tgz >/dev/null 2>&1; then
  helm dependency build "$CHART_DIR" >/dev/null 2>&1 || true
fi

fail() { echo "FAIL: $1"; exit 1; }

# render FILE [helm flags]: the operator's Deployment as JSON.
render() {
  local out="$1"; shift
  helm template bp-cnpg "$CHART_DIR" --namespace cnpg-system "$@" > "$TMP/all.yaml"
  python3 - "$TMP/all.yaml" > "$out" <<'EOF'
import json, sys, yaml
found = [d for d in yaml.safe_load_all(open(sys.argv[1])) if d and d["kind"] == "Deployment"
         and d["spec"]["template"]["metadata"]["labels"].get("app.kubernetes.io/name") == "cloudnative-pg"]
assert len(found) == 1, "operator Deployments: %d, want 1" % len(found)
json.dump(found[0], sys.stdout)
EOF
}

render "$TMP/one.json"
render "$TMP/two.json" --set cloudnative-pg.replicaCount=2

[ "$(jq .spec.replicas "$TMP/one.json")" = 1 ] || fail "the chart's own default is not one replica"
echo "PASS: one replica without a setting (single machine)"

[ "$(jq .spec.replicas "$TMP/two.json")" = 2 ] || fail "replicaCount 2 does not give two replicas"
jq -e '.spec.template.spec.containers[0].args | index("--leader-elect")' "$TMP/two.json" >/dev/null || fail "the replicas elect no leader"
echo "PASS: two replicas, one acting by the lease"

# The spread must be hard, per machine, per revision, and select the Pods.
# Without minDomains 2 the scheduler puts both replicas on one machine while
# it knows no second one, and nothing moves them later.
jq -e '.spec.template as $t | $t.spec.topologySpreadConstraints // [] | any(
    .topologyKey == "kubernetes.io/hostname" and .whenUnsatisfiable == "DoNotSchedule" and .maxSkew == 1 and .minDomains == 2
    and (.matchLabelKeys // [] | index("pod-template-hash"))
    and (.labelSelector.matchLabels | length > 0 and (to_entries | all($t.metadata.labels[.key] == .value))))' \
  "$TMP/two.json" >/dev/null || fail "two replicas may stand on one machine"
echo "PASS: two replicas never share a machine"

# A rolling update may take floor(replicas * maxUnavailable) replicas away.
# With two it must be one: a replica that waits for its machine is already
# away, and an upgrade would never replace the other one. With one it is none.
for f in one two; do
  kept="$(jq '(.spec.strategy.rollingUpdate.maxUnavailable // "25%") as $m
    | .spec.replicas - (if ($m | type) == "string" then (.spec.replicas * ($m | rtrimstr("%") | tonumber) / 100 | floor) else $m end)' "$TMP/$f.json")"
  [ "$kept" = 1 ] || fail "$f: an upgrade keeps $kept replicas, want 1"
done
echo "PASS: an upgrade keeps one replica and goes on while the other waits for its machine"
