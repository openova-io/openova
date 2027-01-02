#!/usr/bin/env bash
# event-outbox-queries-render.sh - the bundled database of the services reports
# how old the oldest event is that has not left an outbox.
#
#   1. The Cluster names the ConfigMap with the query, and the query reads the
#      databases of orgPostgres.cluster.eventOutboxDatabases alone.
#   2. Without such a database neither renders.
#
# Usage: bash tests/event-outbox-queries-render.sh [CHART_DIR]   (helm 3, yq v4)
export KUBECONFIG=/dev/null LC_ALL=C
set -euo pipefail
cd "$(cd "${1:-$(dirname "$0")/..}" && pwd)"
if grep -q '^dependencies:' Chart.yaml && [ ! -d charts ]; then
  helm dependency build > /dev/null
fi
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
FAIL=0
fail() { echo "FAIL: $*" >&2; FAIL=1; }
pass() { echo "PASS: $*"; }
render() {
  helm template probe . --namespace probe-ns --api-versions postgresql.cnpg.io/v1 \
    --set ingress.marketplace.enabled=true --show-only templates/org-services/cnpg-cluster.yaml "$@"
}

render > "$TMP/on.yaml"
ref="$(yq -N 'select(.kind == "Cluster") | .metadata.namespace + " " + .spec.monitoring.customQueriesConfigMap[0].name + "/" + .spec.monitoring.customQueriesConfigMap[0].key' "$TMP/on.yaml" | sed '/^$/d')"
if [ "$ref" = "org-services org-pg-event-outbox/queries" ]; then pass "the Cluster names the query"; else fail "the Cluster takes its queries from '$ref'"; fi
yq -N 'select(.kind == "ConfigMap" and .metadata.namespace == "org-services" and .metadata.name == "org-pg-event-outbox" and .metadata.labels."cnpg.io/reload" == "true") | .data.queries' "$TMP/on.yaml" > "$TMP/queries.yaml"
got="$(yq -N '.outbox_oldest_unsent | [.primary, (.target_databases | join(",")), (.metrics | length), (.query | contains("event_outbox"))] | join(" ")' "$TMP/queries.yaml")"
if [ "$got" = "true org_auth,org_billing,org_organizations 3 true" ]; then pass "the query reads the databases of auth, billing and the Organizations"; else fail "the outbox query is '$got'"; fi

render --set 'orgPostgres.cluster.eventOutboxDatabases=null' > "$TMP/off.yaml"
if grep -q '^kind: Cluster$' "$TMP/off.yaml" && ! grep -qE 'customQueriesConfigMap|event-outbox' "$TMP/off.yaml"; then
  pass "no outbox, no query"
else
  fail "without an outbox the render still holds the query, or lost the Cluster"
fi

exit "$FAIL"
