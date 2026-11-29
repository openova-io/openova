#!/usr/bin/env bash
# Render check of the function test of bp-continuum (templates/tests/function-test.yaml).
# The contract is docs/RUNBOOKS.md section 4.5; scripts/check-function-test.py checks it.
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>`.
set -euo pipefail
CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
CHECK="$(cd "$CHART_DIR/../../.." && pwd)/scripts/check-function-test.py"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }
ON=(--set continuum.enabled=true --set continuum.region=hw-me-east-215-a-rtz-prod)
python3 "$CHECK" --self-test > "$TMP/self-test.txt" || { cat "$TMP/self-test.txt" >&2; fail "check-function-test.py --self-test failed"; }
cd "$CHART_DIR"

echo "[function-test] Case 1: the default render (continuum.enabled=false) renders no test"
helm template continuum . --namespace catalyst-system | python3 "$CHECK" --chart bp-continuum --release continuum --absent

echo "[function-test] Case 2: the test asks /healthz of the controller's Service and the discovery of dr.openova.io/v1"
helm template continuum . --namespace catalyst-system "${ON[@]}" > "$TMP/on.yaml"
python3 "$CHECK" --chart bp-continuum --release continuum < "$TMP/on.yaml"
grep -q -F 'value: "http://continuum-controller.catalyst-system.svc.cluster.local:8081/healthz"' "$TMP/on.yaml" || fail "the test does not ask GET /healthz of continuum-controller on port 8081"
grep -A 3 -E '^kind: Service$' "$TMP/on.yaml" | grep -q -E '^  name: continuum-controller$' || fail "the chart renders no Service continuum-controller"
grep -A 1 -E '^    - name: health$' "$TMP/on.yaml" | grep -q -E '^      port: 8081$' || fail "the Service continuum-controller does not serve the health port 8081"
grep -q -F -- '--health-probe-bind-address=:8081' "$TMP/on.yaml" || fail "the controller does not serve its probes on 8081"
grep -A 2 -F 'livenessProbe:' "$TMP/on.yaml" | grep -q -F 'path: /healthz' || fail "the controller's probe path is not /healthz, the path the test asks"
grep -q -F 'value: "https://kubernetes.default.svc.cluster.local:443/apis/dr.openova.io/v1"' "$TMP/on.yaml" || fail "the test does not ask the discovery of dr.openova.io/v1"
grep -q -F "grep -q -E '\"name\" *: *\"continuums\"' /tmp/answer" "$TMP/on.yaml" || fail "the test does not look for the resource continuums in the answer"
grep -q -F -- '--cacert "${sa}/ca.crt" -H "Authorization: Bearer $(cat "${sa}/token")"' "$TMP/on.yaml" || fail "the test does not send its token and verify the API with the cluster CA"
grep -q -F 'serviceAccountName: continuum-function-test' "$TMP/on.yaml" || fail "the test Pod does not run as its own ServiceAccount"
helm template continuum . --namespace catalyst-system "${ON[@]}" --show-only templates/tests/function-test.yaml > "$TMP/test.yaml"
[ "$(grep -E '^kind: ' "$TMP/test.yaml" | tr '\n' ' ')" = "kind: ServiceAccount kind: Pod " ] || fail "the test renders more than its ServiceAccount and Pod (discovery needs no role)"
grep -q -F 'activeDeadlineSeconds: 300' "$TMP/on.yaml" && grep -q -F '"${SECONDS}" -lt 240 ]' "$TMP/on.yaml" || fail "the default T is not 300 with the wait ending at 240"

echo "[function-test] Case 3: the definition asked for is the one crds/ ships"
grep -q -E '^  name: continuums\.dr\.openova\.io$' crds/continuum.yaml && grep -q -E '^    plural: continuums$' crds/continuum.yaml || fail "crds/continuum.yaml does not define continuums.dr.openova.io"
grep -A 1 -E '^    - name: v1$' crds/continuum.yaml | grep -q -E '^      served: true$' || fail "crds/continuum.yaml does not serve v1"

echo "[function-test] Case 4: another namespace, health port and bound are followed"
helm template continuum . --namespace dr "${ON[@]}" --set continuum.health.port=9443 --set functionTest.timeoutSeconds=600 > "$TMP/other.yaml"
grep -q -F 'value: "http://continuum-controller.dr.svc.cluster.local:9443/healthz"' "$TMP/other.yaml" || fail "the test does not follow the namespace and continuum.health.port"
grep -q -F 'activeDeadlineSeconds: 600' "$TMP/other.yaml" && grep -q -F '"${SECONDS}" -lt 540 ]' "$TMP/other.yaml" || fail "functionTest.timeoutSeconds=600 does not give T 600 with the wait ending at 540"
echo "function-test-render: all cases passed"
