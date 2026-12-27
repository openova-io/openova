#!/usr/bin/env bash
# Render check of the function test of bp-axon (templates/tests/function-test.yaml).
# The contract is docs/RUNBOOKS.md section 4.5; scripts/check-function-test.py checks it.
# The rendered script is then run against a stand-in for Axon. CI runs every chart/tests/*.sh as
# `bash <script> <chart dir>`. Needs helm, yq, Node 22 and python3 with PyYAML (the checker).
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
CHECK="$(cd "$CHART_DIR/../../.." && pwd)/scripts/check-function-test.py"
TMP="$(mktemp -d)"
trap 'rm -rf "${TMP:?}"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }
TEST=templates/tests/function-test.yaml

cd "$CHART_DIR"
if ! ls charts/*.tgz >/dev/null 2>&1; then
  had_lock=0; [ ! -e Chart.lock ] || had_lock=1
  helm dependency build >/dev/null
  [ "$had_lock" = 1 ] || rm -f Chart.lock
fi
render() { helm template axon . --namespace axon "$@"; }

echo "[function-test] Case 1: the primary region's render carries the test"
render > "$TMP/primary.yaml"
python3 "$CHECK" --chart bp-axon --release axon < "$TMP/primary.yaml"
render --show-only "$TEST" > "$TMP/test.yaml"
pod() { yq "select(.kind == \"Job\") | $1" "$TMP/test.yaml"; }
[ "$(pod '.spec.template.spec.containers[0].env[] | select(.name == "BASE_URL") | .value')" = "http://axon.axon.svc.cluster.local:3000/v1" ] || fail "the test does not ask Axon's Service"
[ "$(pod '.spec.template.spec.containers[0].env[] | select(.name == "MODELS") | .value')" = '["sim-default","sim-fable","sim-fast","sim-haiku","sim-opus","sim-sonnet"]' ] || fail "the test does not ask for the models of axon.modelMap"
[ "$(pod '.spec.template.spec.containers[0].image')" = "$(yq '.image.repository + "@" + .image.digest' values.yaml)" ] || fail "the test does not run in Axon's own image"
[ "$(pod '.spec.template.metadata.labels["app.kubernetes.io/name"]')" = "axon-function-test" ] || fail "the Service or the policy of Axon would take the test Pod for its own"

echo "[function-test] Case 2: a region without Axon has no test"
render --set secondary=true > "$TMP/secondary.yaml"
python3 "$CHECK" --chart bp-axon --release axon --absent < "$TMP/secondary.yaml"

echo "[function-test] Case 3: its policies open the model port and no other"
cnp() { N="$1" yq "select(.kind == \"CiliumNetworkPolicy\" and .metadata.name == strenv(N)) | $2" "$TMP/test.yaml"; }
[ "$(cnp axon-function-test-egress '.spec.egress[].toPorts[0].ports[0].port' | tr '\n' ' ')" = "53 3000 " ] || fail "the test Pod's egress is not DNS and the model port"
[ "$(cnp axon-function-test-axon '.spec.endpointSelector.matchLabels["app.kubernetes.io/name"] + " " + .spec.ingress[0].fromEndpoints[0].matchLabels["app.kubernetes.io/name"] + " " + .spec.ingress[0].toPorts[0].ports[0].port + " " + (.spec.ingress | length | tostring)')" = "axon axon-function-test 3000 1" ] \
  || fail "Axon does not admit the test Pod on 3000 alone"
[ "$(yq -N 'select(.kind == "CiliumNetworkPolicy") | .metadata.annotations["helm.sh/hook"]' "$TMP/test.yaml" | tr '\n' ' ')" = "test test " ] || fail "a policy of the test would stay after it"

echo "[function-test] Against a stand-in for Axon: the rendered script judges the answers"
pod '.spec.template.spec.containers[0].args[0]' > "$TMP/script.mjs"
if grep -q -F '$$' "$TMP/script.mjs"; then fail "the script writes two dollar signs in a row"; fi
# Loaded before the script. Axon answers 503 for the first LATE requests, then lists LISTED; it refuses the first FULL
# files with 429; the file comes back with ADDED after it, it is lost LOST times (404), and DELETED is the status of its
# deletion. A pause ends at once and moves the clock.
cat > "$TMP/standin.cjs" <<'STANDIN'
const { LATE, LISTED, FULL, LOST, ADDED, DELETED } = process.env;
let asked = 0, now = 0, files = 0, reads = 0, kept;
Date.now = () => now;
globalThis.setTimeout = (next, ms) => { now += ms; return setImmediate(next); };
globalThis.fetch = async (url, { method = "GET", body } = {}) => {
  const answer = (text, status = 200) => new Response(text, { status });
  if (++asked <= Number(LATE)) return answer("starting", 503);
  const path = new URL(url).pathname;
  if (path === "/v1/models") return answer(LISTED);
  if (method === "POST" && path === "/v1/files" && ++files <= Number(FULL)) return answer("full", 429);
  if (method === "POST" && path === "/v1/files") { kept = await body.get("file").text(); return answer('{"id":"file-1"}'); }
  if (method === "DELETE" && path === "/v1/files/file-1") return answer("{}", Number(DELETED));
  if (path === "/v1/files/file-1/content" && ++reads <= Number(LOST)) return answer("no such file", 404);
  if (path === "/v1/files/file-1/content") return answer(kept + ADDED);
  return answer("no such route", 404);
};
STANDIN
both='{"data":[{"id":"sim-default"},{"id":"sim-fast"}]}'
# runs <pass|fail> <what> <words the last line holds> <VAR=value>...: the script ends that way, with exit code 0 or not.
runs() {
  local want=$1 what=$2 words=$3 rc=0 last
  shift 3
  env LATE=0 LISTED="$both" FULL=0 LOST=0 ADDED= DELETED=200 BASE_URL=http://axon:3000/v1 MODELS='["sim-default","sim-fast"]' \
    "$@" node -r "$TMP/standin.cjs" --input-type=module -e "$(cat "$TMP/script.mjs")" > "$TMP/run.out" 2>&1 || rc=$?
  last="$(tail -n 1 "$TMP/run.out")"
  case "$want:$rc:$last" in
    pass:0:"FUNCTION-TEST pass bp-axon "*"$words"* | fail:1:"FUNCTION-TEST fail bp-axon "*"$words"*) ;;
    *) fail "$what: exit code $rc, last line: $last" ;;
  esac
}
runs pass "Axon that is ready late" "a file came back as it was kept" LATE=20
runs pass "Axon that is full for two files" "a file came back as it was kept" FULL=2
runs pass "Axon that restarts and loses a file" "a file came back as it was kept" LOST=1
runs pass "a model name with a space" "the models my model are listed" LISTED='{"data":[{"id":"my model"}]}' MODELS='["my model"]'
runs fail "Axon that stays full" "POST of a file answered 429: full" FULL=100
runs fail "Axon that is never ready" "did not answer 200 within 240 seconds (last: 503" LATE=100000
runs fail "a model that is not listed" "does not name the model sim-fast" LISTED='{"data":[{"id":"sim-default"}]}'
runs fail "an answer that is no JSON" "the wait for GET http://axon:3000/v1/models: " LISTED=starting
runs fail "a file that comes back changed" "did not come back as it was kept" ADDED=x
runs fail "a file that cannot be deleted" "DELETE of the file answered 500" DELETED=500

echo "function-test-render: all cases passed"
