#!/usr/bin/env bash
# Render check of the function test of bp-cortex (templates/tests/function-test.yaml).
# The contract is docs/RUNBOOKS.md section 4.5; scripts/check-function-test.py checks it. The test
# itself is the cortex image's function-test command (products/cortex/cmd/cortex), whose own Go
# tests judge its pass and fail lines; here the Pod must hand it the bindings, the model key, the
# definitions and the two lines. CI runs every chart/tests/*.sh as `bash <script> <chart dir>`.
# Needs helm, yq and python3 with PyYAML (the checker).
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
CHECK="$(cd "$CHART_DIR/../../.." && pwd)/scripts/check-function-test.py"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }
TEST=templates/tests/function-test.yaml
CI="$CHART_DIR/ci/render-values.yaml"

python3 "$CHECK" --self-test > "$TMP/self-test.txt" || { cat "$TMP/self-test.txt" >&2; fail "check-function-test.py --self-test failed"; }

echo "[function-test] Case 1: the bound render carries the test"
helm template cortex "$CHART_DIR" -f "$CI" > "$TMP/on.yaml"
python3 "$CHECK" --chart bp-cortex --release cortex < "$TMP/on.yaml"
helm template cortex "$CHART_DIR" -f "$CI" --show-only "$TEST" > "$TMP/test.yaml"
[ "$(yq '.spec.template.spec.containers[0].args | join(" ")' "$TMP/test.yaml")" = "function-test --database-dir=/bindings/db --originals-dir=/bindings/originals --embed-alias=embed-small --embed-dimensions=768 --model-gateway-url=http://model-gateway.model-gateway.svc.cluster.local:8080/v1 --model-key-file=/var/run/secrets/openova/model-key --definitions-file=/etc/cortex/definitions.yaml --wait=240s --pass-line=FUNCTION-TEST pass bp-cortex  --fail-line=FUNCTION-TEST fail bp-cortex " ] \
  || fail "the test does not run function-test on the bindings, the model key and the definitions with both lines"
[ "$(yq '[.spec.template.spec.containers[0].volumeMounts[] | .name + "=" + .mountPath] | join(" ")' "$TMP/test.yaml")" = "binding-db=/bindings/db binding-originals=/bindings/originals model-key=/var/run/secrets/openova definitions=/etc/cortex tmp=/tmp" ] \
  || fail "the test does not mount both bindings, the model key, the definitions and /tmp"
[ "$(yq '.spec.template.spec.serviceAccountName + " " + (.spec.template.spec.automountServiceAccountToken | tostring)' "$TMP/test.yaml")" = "cortex-function-test false" ] \
  || fail "the test does not run as its own ServiceAccount without an API token"
[ "$(yq '.spec.template.metadata.labels."app.kubernetes.io/component"' "$TMP/test.yaml")" = "function-test" ] || fail "the Service would select the test Pod"

echo "[function-test] Case 2: nothing bound, no test"
helm template cortex "$CHART_DIR" > "$TMP/off.yaml"
python3 "$CHECK" --chart bp-cortex --release cortex --absent < "$TMP/off.yaml"

echo "function-test-render: all cases passed"
