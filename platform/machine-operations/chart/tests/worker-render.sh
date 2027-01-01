#!/usr/bin/env bash
# bp-machine-operations: render test of the joined workers (kind MachineWorker,
# docs/RUNBOOKS.md, "A machine the Sovereign did not create joins as a worker").
#
#   W1  workers.hostedRewrites is the map the node registries of the platform
#       get (bp-self-sovereign-cutover, registryPivot.hostedRewrites), so a
#       joined machine takes its images as every other node does.
#   W2  The operations controller gets that map, whole, as --hosted-rewrites.
#   W3  The controller has the verbs on Nodes a join and a removal need, and none
#       that makes one. (render.sh R5 holds that it has none on Secrets.)
# Usage: bash tests/worker-render.sh [CHART_DIR]. Exit 0 = pass.
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
CUTOVER="$(cd "$CHART_DIR/../../.." && pwd)/platform/self-sovereign-cutover/chart/values.yaml"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }

want="$(yq -o=json -I=0 '.registryPivot.hostedRewrites | sort_keys(..)' "$CUTOVER")"
have="$(yq -o=json -I=0 '.workers.hostedRewrites | sort_keys(..)' "$CHART_DIR/values.yaml")"
[ "$want" != null ] || fail "W1: $CUTOVER has no registryPivot.hostedRewrites"
[ "$have" = "$want" ] || fail "W1: workers.hostedRewrites is $have, the nodes of the platform get $want"

helm template machine-operations "$CHART_DIR" --namespace machine-ops --set enabled=true \
  --set image=registry.example/catalyst-api:test --set runner.image=registry.example/machine-runner@sha256:0 \
  --set evidence.endpoint=https://objects.example --set evidence.region=example-1 > "$TMP/on.yaml"

yq 'select(.kind == "Deployment" and .metadata.name == "machine-controller-operations")
  | .spec.template.spec.containers[0].command[] | select(test("^--hosted-rewrites="))' "$TMP/on.yaml" > "$TMP/flag"
sed 's/^--hosted-rewrites=//' "$TMP/flag" > "$TMP/flag.json"
[ "$(yq -p=json -o=json -I=0 'sort_keys(..)' "$TMP/flag.json")" = "$want" ] || fail "W2: the controller gets $(cat "$TMP/flag")"

yq 'select(.kind == "ClusterRole" and .metadata.name == "machine-controller-operations")
  | .rules[] | select(.resources[] == "nodes") | .verbs | sort | join(" ")' "$TMP/on.yaml" > "$TMP/nodes"
[ "$(grep -v '^---$' "$TMP/nodes")" = "delete get list patch watch" ] || fail "W3: the verbs on Nodes are $(cat "$TMP/nodes")"
echo "OK: the joined workers render"
