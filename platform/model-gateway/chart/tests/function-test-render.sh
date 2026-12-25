#!/usr/bin/env bash
# Render check of the function test of bp-model-gateway (templates/tests/function-test.yaml).
# The contract is docs/RUNBOOKS.md section 4.5; scripts/check-function-test.py checks it.
# The rendered script is then run against a stand-in curl. CI runs every chart/tests/*.sh as
# `bash <script> <chart dir>`. Needs helm, yq and python3 with PyYAML (the checker).
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
CHECK="$(cd "$CHART_DIR/../../.." && pwd)/scripts/check-function-test.py"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }
TEST=templates/tests/function-test.yaml
SERVE=(--set crdsAndController=false --set auth.issuer=https://console.t1.example.org --set meter.eventSource=model-gateway/t1.example.org/a)

python3 "$CHECK" --self-test > "$TMP/self-test.txt" || { cat "$TMP/self-test.txt" >&2; fail "check-function-test.py --self-test failed"; }

cd "$CHART_DIR"
if ! ls charts/*.tgz >/dev/null 2>&1; then
  had_lock=0; [ ! -e Chart.lock ] || had_lock=1
  helm dependency build >/dev/null
  [ "$had_lock" = 1 ] || rm -f Chart.lock
fi
render() { helm template model-gateway . --namespace model-gateway "$@"; }

echo "[function-test] Case 1: the primary region's render carries the test, which asks the meter and the gateway"
render "${SERVE[@]}" > "$TMP/serve.yaml"
python3 "$CHECK" --chart bp-model-gateway --release model-gateway < "$TMP/serve.yaml"
render "${SERVE[@]}" --show-only "$TEST" > "$TMP/test.yaml"
pod() { yq "select(.kind == \"Pod\") | $1" "$TMP/test.yaml"; }
[ "$(pod '.spec.containers[0].env[] | select(.name == "METER_URL") | .value')" = "http://model-meter.model-gateway.svc.cluster.local:9090/readyz" ] || fail "the test does not ask the meter's admin Service"
[ "$(pod '.spec.containers[0].env[] | select(.name == "GATEWAY_URL") | .value')" = "http://model-gateway.model-gateway.svc.cluster.local:8080/v1/chat/completions" ] || fail "the test does not ask the gateway's Service"
[ "$(pod '.metadata.labels["app.kubernetes.io/name"]')" = "model-gateway-function-test" ] || fail "a Service or a policy of the chart would take the test Pod for its own"

echo "[function-test] Case 2: no gateway in the release, no test"
render > "$TMP/controller.yaml"
python3 "$CHECK" --chart bp-model-gateway --release model-gateway --absent < "$TMP/controller.yaml"
render --set crdsAndController=false --set secondary=true > "$TMP/secondary.yaml"
python3 "$CHECK" --chart bp-model-gateway --release model-gateway --absent < "$TMP/secondary.yaml"

echo "[function-test] Case 3: functionTest.timeoutSeconds is the bound T"
render "${SERVE[@]}" --set functionTest.timeoutSeconds=3600 --show-only "$TEST" > "$TMP/bound.yaml"
[ "$(yq 'select(.kind == "Pod") | .spec.activeDeadlineSeconds' "$TMP/bound.yaml")" = "3600" ] || fail "with functionTest.timeoutSeconds=3600 the test Pod does not end at 3600 seconds"
grep -q -F 'within 3540 seconds' "$TMP/bound.yaml" || fail "under T 3600 the wait does not end 60 seconds before it"

echo "[function-test] Case 4: the policies of the test open the two ports it asks and no other"
cnp() { N="$1" yq "select(.kind == \"CiliumNetworkPolicy\" and .metadata.name == strenv(N)) | $2" "$TMP/test.yaml"; }
[ "$(cnp model-gateway-function-test '.spec.egress[].toPorts[0].ports[0].port' | tr '\n' ' ')" = "53 8080 9090 " ] || fail "the test Pod's egress is not DNS, the gateway and the meter"
[ "$(cnp model-gateway-function-test-meter '.spec.endpointSelector.matchLabels["app.kubernetes.io/name"] + " " + .spec.ingress[0].fromEndpoints[0].matchLabels["app.kubernetes.io/name"] + " " + .spec.ingress[0].toPorts[0].ports[0].port')" = "model-meter model-gateway-function-test 9090" ] \
  || fail "the meter does not admit the test Pod on 9090 alone"

echo "[function-test] Against a stand-in curl: the rendered script judges the answers"
pod '.spec.containers[0].args[0]' | sed -e "s#/tmp/#$TMP/run/#g" > "$TMP/run.sh"
if grep -q -F '$$' "$TMP/run.sh"; then fail "the script writes two dollar signs in a row"; fi
mkdir -p "$TMP/bin"
printf '#!/bin/sh\nexit 0\n' > "$TMP/bin/sleep"
cat > "$TMP/bin/curl" <<'EOF'
#!/bin/bash
# The meter answers 503 for the first $LATE requests, then $METER; the gateway answers $GATEWAY.
n=$(( $(cat "$COUNT" 2>/dev/null || echo 0) + 1 )); echo "$n" > "$COUNT"
case "${!#}" in
  */readyz) if [ "$n" -le "$LATE" ]; then printf 503; else printf '%s' "$METER"; fi ;;
  */v1/chat/completions) printf '%s' "$GATEWAY" ;;
  *) printf 404 ;;
esac
EOF
chmod +x "$TMP/bin/sleep" "$TMP/bin/curl"
# runs <pass|fail> <what> <VAR=value>...: the script ends that way, with exit code 0 or not.
runs() {
  local want=$1 what=$2 rc=0 last
  shift 2
  rm -rf "$TMP/run" "$TMP/count"
  mkdir -p "$TMP/run"
  env PATH="$TMP/bin:$PATH" COUNT="$TMP/count" LATE=0 METER_URL=http://model-meter:9090/readyz GATEWAY_URL=http://model-gateway:8080/v1/chat/completions \
    "$@" bash "$TMP/run.sh" > "$TMP/run.out" 2>&1 || rc=$?
  last="$(tail -n 1 "$TMP/run.out")"
  case "$want:$rc:$last" in
    pass:0:"FUNCTION-TEST pass bp-model-gateway "* | fail:[1-9]*:"FUNCTION-TEST fail bp-model-gateway "*) ;;
    *) fail "$what: exit code $rc, last line: $last" ;;
  esac
}
runs pass "a meter that is ready late" LATE=20 METER=200 GATEWAY=401
runs fail "a meter that is never ready" SECONDS=239 METER=503 GATEWAY=401
grep -q -F 'http://model-meter:9090/readyz did not answer 200 within 240 seconds (last: 503' "$TMP/run.out" || fail "the failure does not name the meter: $(cat "$TMP/run.out")"
runs fail "a gateway that lets a request without a credential through" SECONDS=239 METER=200 GATEWAY=200
grep -q -F 'did not answer 401' "$TMP/run.out" || fail "the failure does not name the gateway's answer"

echo "function-test-render: all cases passed"
