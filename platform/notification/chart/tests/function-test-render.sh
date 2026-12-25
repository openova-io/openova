#!/usr/bin/env bash
# Render check of the function test of bp-notification (templates/tests/function-test.yaml).
# The contract is docs/RUNBOOKS.md section 4.5; scripts/check-function-test.py checks it.
# The rendered script is then run against a stand-in curl. CI runs every chart/tests/*.sh as
# `bash <script> <chart dir>`. Needs helm, yq and python3 with PyYAML (the checker).
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
REPO="$(cd "$CHART_DIR/../../.." && pwd)"
CHECK="$REPO/scripts/check-function-test.py"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }
TEST=templates/tests/function-test.yaml

python3 "$CHECK" --self-test > "$TMP/self-test.txt" || { cat "$TMP/self-test.txt" >&2; fail "check-function-test.py --self-test failed"; }

if ! ls "$CHART_DIR"/charts/*.tgz >/dev/null 2>&1; then
  had_lock=0; [ ! -e "$CHART_DIR/Chart.lock" ] || had_lock=1
  bash "$REPO/scripts/helm-dep.sh" build "$CHART_DIR" >/dev/null
  [ "$had_lock" = 1 ] || rm -f "$CHART_DIR/Chart.lock"
fi
render() {
  helm template notification "$CHART_DIR" --namespace notification --set global.sovereignFQDN=t01.example.org \
    --api-versions apps/v1/Deployment --api-versions postgresql.cnpg.io/v1 --api-versions cilium.io/v2 "$@"
}
PARENT=(--set mailMode=parent --set parent.url=https://notification.parent.example.org --set parent.callerId=d-0123)

echo "[function-test] Case 1: both modes carry the test, which asks /readyz"
render > "$TMP/own.yaml"
python3 "$CHECK" --chart bp-notification --release notification < "$TMP/own.yaml"
render "${PARENT[@]}" > "$TMP/parent.yaml"
python3 "$CHECK" --chart bp-notification --release notification < "$TMP/parent.yaml"
render --show-only "$TEST" > "$TMP/test.yaml"
render "${PARENT[@]}" --show-only "$TEST" > "$TMP/test-parent.yaml"
pod() { yq "select(.kind == \"Pod\") | $2" "$TMP/$1.yaml"; }
[ "$(pod test '.spec.containers[0].env[] | select(.name == "READY_URL") | .value')" = "http://notification.notification.svc.cluster.local:8080/readyz" ] || fail "the test does not ask the service's /readyz"
[ "$(pod test '.metadata.labels["app.kubernetes.io/name"]')" = "notification-function-test" ] || fail "a Service or a policy of the chart would take the test Pod for its own"

echo "[function-test] Case 2: functionTest.timeoutSeconds is the bound T"
render --set functionTest.timeoutSeconds=3600 --show-only "$TEST" > "$TMP/bound.yaml"
[ "$(pod bound '.spec.activeDeadlineSeconds')" = "3600" ] || fail "with functionTest.timeoutSeconds=3600 the test Pod does not end at 3600 seconds"
grep -q -F 'within 3540 seconds' "$TMP/bound.yaml" || fail "under T 3600 the wait does not end 60 seconds before it"

echo "[function-test] Case 3: the policies of the test open the one port it asks and no other"
cnp() { N="$1" yq "select(.kind == \"CiliumNetworkPolicy\" and .metadata.name == strenv(N)) | $2" "$TMP/test.yaml"; }
[ "$(cnp notification-function-test '.spec.egress[].toPorts[0].ports[0].port' | tr '\n' ' ')" = "53 8080 " ] || fail "the test Pod's egress is not DNS and the service"
[ "$(cnp notification-function-test-service '.spec.endpointSelector.matchLabels["app.kubernetes.io/name"] + " " + .spec.ingress[0].fromEndpoints[0].matchLabels["app.kubernetes.io/name"] + " " + .spec.ingress[0].toPorts[0].ports[0].port')" = "notification notification-function-test 8080" ] \
  || fail "the service does not admit the test Pod on 8080 alone"

echo "[function-test] Against a stand-in curl: the rendered script judges the answers"
for t in test test-parent; do
  pod "$t" '.spec.containers[0].args[0]' | sed -e "s#/tmp/#$TMP/run/#g" > "$TMP/$t.sh"
  if grep -q -F '$$' "$TMP/$t.sh"; then fail "the script writes two dollar signs in a row"; fi
done
mkdir -p "$TMP/bin"
printf '#!/bin/sh\nexit 0\n' > "$TMP/bin/sleep"
cat > "$TMP/bin/curl" <<'EOF'
#!/bin/bash
# The service answers 503 for the first $LATE requests, then $CODE with the path $WAY.
n=$(( $(cat "$COUNT" 2>/dev/null || echo 0) + 1 )); echo "$n" > "$COUNT"
printf '{"status":"ok","path":"%s"}' "$WAY" > "$ANSWER"
case "${!#}" in
  */readyz) if [ "$n" -le "$LATE" ]; then printf 503; else printf '%s' "$CODE"; fi ;;
  *) printf 404 ;;
esac
EOF
chmod +x "$TMP/bin/sleep" "$TMP/bin/curl"
# runs <pass|fail> <script> <what> <VAR=value>...: the script ends that way, with exit code 0 or not.
runs() {
  local want=$1 script=$2 what=$3 rc=0 last
  shift 3
  rm -rf "$TMP/run" "$TMP/count"
  mkdir -p "$TMP/run"
  env PATH="$TMP/bin:$PATH" COUNT="$TMP/count" ANSWER="$TMP/run/answer" LATE=0 CODE=200 WAY=closed READY_URL=http://notification:8080/readyz \
    "$@" bash "$TMP/$script.sh" > "$TMP/run.out" 2>&1 || rc=$?
  last="$(tail -n 1 "$TMP/run.out")"
  case "$want:$rc:$last" in
    pass:0:"FUNCTION-TEST pass bp-notification "* | fail:[1-9]*:"FUNCTION-TEST fail bp-notification "*) ;;
    *) fail "$what: exit code $rc, last line: $last" ;;
  esac
}
runs pass test "a service that is ready late" LATE=20
runs pass test "mode own with no offer yet: its closed path is no fault" WAY=closed
runs fail test "a service that is never ready" SECONDS=239 CODE=503
grep -q -F 'http://notification:8080/readyz did not answer 200 within 240 seconds (last: 503' "$TMP/run.out" || fail "the failure does not name the service: $(cat "$TMP/run.out")"
runs pass test-parent "a child whose parent knows it" LATE=3 WAY=open
runs fail test-parent "a child whose parent does not know it" SECONDS=239 WAY=closed
grep -q -F 'did not answer 200 with "path":"open"' "$TMP/run.out" || fail "the failure does not name the closed way: $(cat "$TMP/run.out")"

echo "function-test-render: all cases passed"
