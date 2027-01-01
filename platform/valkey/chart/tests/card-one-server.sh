#!/usr/bin/env bash
# The card of bp-valkey (platform/valkey/blueprint.yaml) states what the chart runs. The default render is the one the
# platform installs (the kit slot sets no replica): when it starts one server, the card may declare neither replication
# nor a switchover, and its text may offer neither. A chart that starts a second server makes this test fail too: the
# card is then to be written again with it.
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>`.
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
CARD="$CHART_DIR/../blueprint.yaml"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }

cd "$CHART_DIR"
if [ ! -d charts ] || [ -z "$(ls -A charts 2>/dev/null)" ]; then
  helm dependency build >/dev/null
fi

echo "[card-one-server] Case 1: the default render starts exactly one Valkey server and no other workload"
helm template valkey . --namespace valkey > "$TMP/render.yaml"
yq -N 'select(.kind == "StatefulSet" or .kind == "Deployment" or .kind == "DaemonSet") | .kind + "/" + .metadata.name + " " + (.spec.replicas | tostring)' \
  "$TMP/render.yaml" | awk '$2 != "0"' > "$TMP/servers"
[ "$(cat "$TMP/servers")" = "StatefulSet/valkey-primary 1" ] || fail "the chart starts: $(tr '\n' ',' < "$TMP/servers")"

echo "[card-one-server] Case 2: the card declares one placement, without replication and without a switchover"
[ "$(yq '.spec.topology.supported | join(",")' "$CARD")" = "singleton" ] || fail "the card supports more than singleton"
[ "$(yq '.spec.topology.perTopology | keys | join(",")' "$CARD")" = "singleton" ] || fail "the card describes more than singleton"
[ "$(yq '[.spec.topology | .. | select(tag == "!!map") | select(has("replication") or has("switchover"))] | length' "$CARD")" = "0" ] \
  || fail "the card declares replication or a switchover"

echo "[card-one-server] Case 3: the text a User reads says one server, and offers no replication"
for key in summary description; do
  text="$(yq ".spec.card.$key" "$CARD")"
  grep -q -F 'One server in one region, without a replica and without failover' <<< "$text" || fail "card.$key does not say that one server runs"
  if grep -q -i -E 'replicaof|replication|sentinel' <<< "$text"; then fail "card.$key offers replication, which the chart does not run"; fi
done

echo "card-one-server: all cases passed"
