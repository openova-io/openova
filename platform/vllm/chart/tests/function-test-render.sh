#!/usr/bin/env bash
# Render check of the function test of bp-vllm (templates/tests/function-test.yaml).
# The contract is docs/RUNBOOKS.md section 4.5; scripts/check-function-test.py checks it.
# The rendered script is then run against a stand-in curl: it passes when the model
# answers the one chat request with a call of the tool get_weather that names a city,
# sends the API key from the key file when there is one, and fails on any other answer.
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>`. Needs helm, yq, jq and
# python3 with PyYAML (the checker).
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
CHECK="$(cd "$CHART_DIR/../../.." && pwd)/scripts/check-function-test.py"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }
TEST=templates/tests/function-test.yaml
SERVE=(--set home=true --set enabled=true --set networkPolicy.hubEgress=true)
KEY=(--set apiKey.secretProviderClass=vllm-api-key)
ROOT=http://vllm-bp-vllm.vllm.svc.cluster.local:8000
MODEL=qwen2.5-1.5b-instruct

python3 "$CHECK" --self-test > "$TMP/self-test.txt" || { cat "$TMP/self-test.txt" >&2; fail "check-function-test.py --self-test failed"; }

cd "$CHART_DIR"
if [ ! -d charts ] || [ -z "$(ls -A charts 2>/dev/null)" ]; then
  helm dependency build >/dev/null
fi

echo "[function-test] Case 1: the serving render carries the test, which sends one chat request with one tool to the release's Service"
helm template vllm . --namespace vllm "${SERVE[@]}" > "$TMP/serve.yaml"
python3 "$CHECK" --chart bp-vllm --release vllm < "$TMP/serve.yaml"
helm template vllm . --namespace vllm "${SERVE[@]}" --show-only "$TEST" > "$TMP/test.yaml"
env_of() { yq ".spec.containers[0].env[] | select(.name == \"$2\") | .value" "$1"; }
[ "$(env_of "$TMP/test.yaml" BASE_URL)" = "$ROOT/v1" ] || fail "the test does not ask the release's Service on the serving port"
[ "$(env_of "$TMP/test.yaml" HEALTH_URL)" = "$ROOT/health" ] || fail "the test does not wait on the server's /health"
[ "$(env_of "$TMP/test.yaml" MODEL)" = "$MODEL" ] || fail "the test does not name model.servedName"
[ -z "$(env_of "$TMP/test.yaml" KEY_FILE)" ] || fail "without apiKey the test reads a key file"
REQUEST="$(env_of "$TMP/test.yaml" REQUEST)"
[ "$(printf '%s' "$REQUEST" | jq -r '[.model, .messages[0].role, .tools[0].type, .tools[0].function.name, (.tools[0].function.parameters.required | join(",")), .tool_choice, (.max_tokens | tostring), (.temperature | tostring), (.tools | length | tostring)] | join(" ")')" \
  = "$MODEL user function get_weather city auto 256 0 1" ] || fail "the request is not one chat request with the one tool get_weather: $REQUEST"
[ "$(yq '.metadata.labels."app.kubernetes.io/name"' "$TMP/test.yaml")" != "bp-vllm" ] || fail "the Service would select the test Pod"
[ "$(yq '.metadata.labels."catalyst.openova.io/function-test"' "$TMP/test.yaml")" = "true" ] || fail "the network policy cannot let the test Pod in"
[ "$(yq '.spec.automountServiceAccountToken' "$TMP/test.yaml")" = "false" ] || fail "the test Pod mounts a service account token"
grep -q -x '  name: vllm-bp-vllm' "$TMP/serve.yaml" || fail "the chart renders no Service vllm-bp-vllm"

echo "[function-test] Case 2: no workloads, no test"
helm template vllm . --namespace vllm > "$TMP/off.yaml"
python3 "$CHECK" --chart bp-vllm --release vllm --absent < "$TMP/off.yaml"
helm template vllm . --namespace vllm --set home=true > "$TMP/home.yaml"
python3 "$CHECK" --chart bp-vllm --release vllm --absent < "$TMP/home.yaml"
helm template vllm . --namespace vllm --set enabled=true > "$TMP/enabled.yaml"
python3 "$CHECK" --chart bp-vllm --release vllm --absent < "$TMP/enabled.yaml"

echo "[function-test] Case 3: functionTest.timeoutSeconds is the bound T"
helm template vllm . --namespace vllm "${SERVE[@]}" --set functionTest.timeoutSeconds=900 --show-only "$TEST" > "$TMP/bound.yaml"
[ "$(yq '.spec.activeDeadlineSeconds' "$TMP/bound.yaml")" = "900" ] || fail "with functionTest.timeoutSeconds=900 the test Pod does not end at 900 seconds"
grep -q -F 'within 780 seconds' "$TMP/bound.yaml" || fail "under T 900 the wait does not end 120 seconds before it"

echo "[function-test] Case 4: with an API key the test reads the same key file as the server"
helm template vllm . --namespace vllm "${SERVE[@]}" "${KEY[@]}" > "$TMP/key-serve.yaml"
python3 "$CHECK" --chart bp-vllm --release vllm < "$TMP/key-serve.yaml"
helm template vllm . --namespace vllm "${SERVE[@]}" "${KEY[@]}" --show-only "$TEST" > "$TMP/key.yaml"
[ "$(env_of "$TMP/key.yaml" KEY_FILE)" = "/var/run/secrets/openova/api/config.yaml" ] || fail "the test does not read the server's key file"
[ "$(yq '.spec.volumes[] | select(.name == "api-key") | .csi.driver + " " + .csi.volumeAttributes.secretProviderClass' "$TMP/key.yaml")" = "secrets-store.csi.k8s.io vllm-api-key" ] \
  || fail "the test's key is not mounted from apiKey.secretProviderClass"
[ "$(yq '.spec.containers[0].volumeMounts[] | select(.name == "api-key") | .mountPath + " " + (.readOnly | tostring)' "$TMP/key.yaml")" = "/var/run/secrets/openova/api true" ] \
  || fail "the test's key is not mounted read-only at the key file's folder"
if grep -q -E 'secretKeyRef|kind: Secret$' "$TMP/key-serve.yaml"; then fail "the render with a key reads or writes a Secret"; fi

echo "[function-test] Against a stand-in curl: the rendered script judges the answer"
# The scripts as Kubernetes hands them to the shell, with their /tmp moved under $TMP/run.
yq '.spec.containers[0].args[0]' "$TMP/test.yaml" | sed -e "s#/tmp/#$TMP/run/#g" > "$TMP/run.sh"
yq '.spec.containers[0].args[0]' "$TMP/key.yaml" | sed -e "s#/tmp/#$TMP/run/#g" > "$TMP/run-key.sh"
cmp -s "$TMP/run.sh" "$TMP/run-key.sh" || fail "the script differs with an API key (the key is to be read at run time only)"
if grep -q -F '$$' "$TMP/run.sh"; then fail "the script writes two dollar signs in a row"; fi
mkdir -p "$TMP/bin"
printf '#!/bin/sh\nexit 0\n' > "$TMP/bin/sleep"
cat > "$TMP/bin/curl" <<'EOF'
#!/bin/bash
# Refuses the first $REFUSE connections, then answers GET .../health with 200 and
# POST .../v1/chat/completions with the file $ANSWER and the code $CODE, when the
# header file names the authorization $WANT_AUTH and the body asks the model
# $WANT_MODEL with the tool get_weather; 401 or 400 otherwise.
n=$(( $(cat "$COUNT" 2>/dev/null || echo 0) + 1 )); echo "$n" > "$COUNT"
if [ "$n" -le "$REFUSE" ]; then echo "curl: (7) Failed to connect" >&2; printf 000; exit 7; fi
out=""; url=""; data=""; auth="no header file"
while [ $# -gt 0 ]; do
  case "$1" in
    -o) out=$2; shift ;;
    -H) case "$2" in @*) auth="$(cat "${2#@}")" ;; esac; shift ;;
    --data) data=$2; shift ;;
    -w|--max-time) shift ;;
    http*) url=$1 ;;
  esac
  shift
done
case "$url" in
  */health) printf 200 ;;
  */v1/chat/completions)
    [ "$auth" = "$WANT_AUTH" ] || { printf 401; exit 0; }
    asked="$(printf '%s' "$data" | jq -r '.model + " " + .tools[0].function.name + " " + .tool_choice')"
    [ "$asked" = "$WANT_MODEL get_weather auto" ] || { printf 400; exit 0; }
    cp "$ANSWER" "$out"; printf '%s' "$CODE" ;;
  *) printf 404 ;;
esac
EOF
chmod +x "$TMP/bin/sleep" "$TMP/bin/curl"
call() { printf '{"choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":null,"tool_calls":[{"id":"chatcmpl-tool-1","type":"function","function":{"name":"%s","arguments":%s}}]}}]}' "$1" "$2"; }
call get_weather '"{\"city\": \"Muscat\"}"' > "$TMP/good.json"
printf '{"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"It is sunny in Muscat."}}]}' > "$TMP/notool.json"
call get_time '"{\"city\": \"Muscat\"}"' > "$TMP/othertool.json"
call get_weather '"{\"town\": \"Muscat\"}"' > "$TMP/nocity.json"
call get_weather '"{\"city\": 7}"' > "$TMP/numcity.json"
call get_weather '"Muscat"' > "$TMP/notjson.json"
printf '{"object":"error","message":"The model `other` does not exist.","code":404}' > "$TMP/error.json"
printf 'api-key: "000123"\n' > "$TMP/config.yaml"
printf 'api_key: "000123"\n' > "$TMP/wrongkey.yaml"
# runs <pass|fail> <what> <VAR=value>...: the script ends that way, with exit code 0 or not.
runs() {
  local want=$1 what=$2 rc=0 last
  shift 2
  rm -rf "$TMP/run" "$TMP/count"
  mkdir -p "$TMP/run"
  env PATH="$TMP/bin:$PATH" COUNT="$TMP/count" WANT_MODEL="$MODEL" WANT_AUTH="" \
    BASE_URL="$ROOT/v1" HEALTH_URL="$ROOT/health" MODEL="$MODEL" REQUEST="$REQUEST" \
    "$@" bash "$TMP/run.sh" > "$TMP/run.out" 2>&1 || rc=$?
  last="$(tail -n 1 "$TMP/run.out")"
  case "$want:$rc:$last" in
    pass:0:"FUNCTION-TEST pass bp-vllm "* | fail:[1-9]*:"FUNCTION-TEST fail bp-vllm "*) ;;
    *) fail "$what: exit code $rc, last line: $last" ;;
  esac
}
runs pass "a server that comes up late and calls the tool" REFUSE=20 SECONDS=0 ANSWER="$TMP/good.json" CODE=200
grep -q -x "FUNCTION-TEST pass bp-vllm $MODEL called get_weather for the city Muscat" "$TMP/run.out" || fail "the pass line does not name the model and the city"
runs fail "an answer in words without a tool call" REFUSE=0 SECONDS=0 ANSWER="$TMP/notool.json" CODE=200
grep -q -F "$MODEL answered without a call of the tool get_weather: " "$TMP/run.out" || fail "an answer without a tool call is not named so"
runs fail "a call of another tool" REFUSE=0 SECONDS=0 ANSWER="$TMP/othertool.json" CODE=200
runs fail "a call without a city" REFUSE=0 SECONDS=0 ANSWER="$TMP/nocity.json" CODE=200
grep -q -F "$MODEL called get_weather without a city" "$TMP/run.out" || fail "a call without a city is not named so"
runs fail "a city that is not a string" REFUSE=0 SECONDS=0 ANSWER="$TMP/numcity.json" CODE=200
runs fail "arguments that are not JSON" REFUSE=0 SECONDS=0 ANSWER="$TMP/notjson.json" CODE=200
runs fail "an error answer" REFUSE=0 SECONDS=0 ANSWER="$TMP/error.json" CODE=404
grep -q -F "chat/completions answered 404" "$TMP/run.out" || fail "an error answer is not named by its code"
runs fail "another model name" REFUSE=0 SECONDS=0 ANSWER="$TMP/good.json" CODE=200 WANT_MODEL=other
runs fail "a server that wants a key the test does not send" REFUSE=0 SECONDS=0 ANSWER="$TMP/good.json" CODE=200 WANT_AUTH="Authorization: Bearer 000123"
grep -q -F "answered 401" "$TMP/run.out" || fail "a refused key is not named by its code"
runs fail "a server that never answers" REFUSE=1000000 SECONDS=179 ANSWER="$TMP/good.json" CODE=200
grep -q -F 'within 180 seconds' "$TMP/run.out" || fail "under the default T 300 the wait does not end at second 180"
runs pass "a key file: the key is sent as the Bearer token" REFUSE=0 SECONDS=0 ANSWER="$TMP/good.json" CODE=200 KEY_FILE="$TMP/config.yaml" WANT_AUTH="Authorization: Bearer 000123"
if grep -q -F '000123' "$TMP/run.out"; then fail "the script prints the API key"; fi
runs fail "a key file without api-key" REFUSE=0 SECONDS=0 ANSWER="$TMP/good.json" CODE=200 KEY_FILE="$TMP/wrongkey.yaml" WANT_AUTH="Authorization: Bearer 000123"
grep -q -F "holds no api-key" "$TMP/run.out" || fail "a key file without api-key is not named so"
runs fail "a key file that is not there" REFUSE=0 SECONDS=0 ANSWER="$TMP/good.json" CODE=200 KEY_FILE="$TMP/absent.yaml" WANT_AUTH=""
grep -q -F "holds no api-key" "$TMP/run.out" || fail "a missing key file is not named so"

echo "function-test-render: all cases passed"
