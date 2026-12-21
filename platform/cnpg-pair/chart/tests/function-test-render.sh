#!/usr/bin/env bash
# Render check of the function test of bp-cnpg-pair (templates/tests/function-test.yaml).
# The contract is docs/RUNBOOKS.md section 4.5; scripts/check-function-test.py checks it.
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>`.
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
CHECK="$(cd "$CHART_DIR/../../.." && pwd)/scripts/check-function-test.py"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }
TEST=templates/tests/function-test.yaml
ON=(--set cnpgPair.enabled=true --set cnpgPair.primary.region=region-a --set cnpgPair.replica.region=region-b --set cnpgPair.image.tag=16.4-1)
PRIMARY=cnpg-pair-bp-cnpg-pair-primary
MESH=cnpg-pair-bp-cnpg-pair-primary-mesh
python3 "$CHECK" --self-test > "$TMP/self-test.txt" || { cat "$TMP/self-test.txt" >&2; fail "check-function-test.py --self-test failed"; }

cd "$CHART_DIR"
if [ ! -d charts ] || [ -z "$(ls -A charts 2>/dev/null)" ]; then
  helm dependency build >/dev/null
fi

echo "[function-test] Case 1: the default render (cnpgPair.enabled=false) and the replica side render no test"
helm template cnpg-pair . --namespace cnpg | python3 "$CHECK" --chart bp-cnpg-pair --release cnpg-pair --absent
helm template cnpg-pair . --namespace cnpg "${ON[@]}" --set cnpgPair.side=replica | python3 "$CHECK" --chart bp-cnpg-pair --release cnpg-pair --absent

echo "[function-test] Case 2: on the primary side the test judges the Cluster and the global Service the chart declares"
helm template cnpg-pair . --namespace cnpg "${ON[@]}" > "$TMP/on.yaml"
python3 "$CHECK" --chart bp-cnpg-pair --release cnpg-pair < "$TMP/on.yaml"
[ "$(ls templates/tests)" = "function-test.yaml" ] || fail "templates/tests holds another file than function-test.yaml"
helm template cnpg-pair . --namespace cnpg "${ON[@]}" --show-only "$TEST" > "$TMP/test.yaml"
grep -q -x -F '      image: harbor.openova.io/proxy-ghcr/cloudnative-pg/postgresql:16.4-1' "$TMP/test.yaml" || fail "the test does not keep the image cloudnative-pg/postgresql:16.4-1"
grep -A 1 -x -F '        - name: PRIMARY' "$TMP/test.yaml" | grep -x -F "          value: \"$PRIMARY\"" >/dev/null || fail "the test does not judge the Cluster $PRIMARY"
grep -A 1 -x -F '        - name: MESH' "$TMP/test.yaml" | grep -x -F "          value: \"$MESH\"" >/dev/null || fail "the test does not judge the Service $MESH"
grep -A 2 -x -F 'kind: Cluster' "$TMP/on.yaml" | grep -x -F "  name: $PRIMARY" >/dev/null || fail "the chart renders no Cluster $PRIMARY"
grep -A 2 -x -F '            metadata:' "$TMP/on.yaml" | grep -x -F "              name: $MESH" >/dev/null || fail "the Cluster declares no managed Service $MESH"
grep -q -x -F '                service.cilium.io/global: "true"' "$TMP/on.yaml" || fail "the managed Service does not carry service.cilium.io/global true"
[ "$(grep -E '^kind: ' "$TMP/test.yaml" | tr '\n' ' ')" = "kind: ServiceAccount kind: Role kind: RoleBinding kind: Pod " ] || fail "the test renders more than its ServiceAccount, Role, RoleBinding and Pod"

echo "[function-test] Against stand-ins: the rendered script passes only when all four assertions hold"
# pod_script <render>: the script of the test Pod as Kubernetes hands it to the shell, with the Pod's paths moved under $TMP.
pod_script() {
  awk '/^      args:$/{a=1; next} a && /^        - [|]$/{b=1; next} b && /^$/{print; next} b && /^          /{print substr($0, 11); next} b{exit}' "$1" \
    | sed -e "s#/tmp/#$TMP/run/#g" -e "s#/var/run/secrets/kubernetes.io/serviceaccount#$TMP/etc#g"
}
# runs <pass|fail> <what> <VAR=value>...: runs the script with the stand-ins in $TMP/bin; it must end that way.
BASH_BIN="$(command -v bash)"
runs() {
  local want=$1 what=$2 rc=0 last
  shift 2
  rm -rf "$TMP/run" "$TMP/count" "$TMP/calls"
  mkdir -p "$TMP/run"
  env PATH="$TMP/bin:$PATH" COUNT="$TMP/count" CALLS="$TMP/calls" PRIMARY="$PRIMARY" MESH="$MESH" "$@" "$BASH_BIN" "$TMP/run.sh" > "$TMP/run.out" 2>&1 || rc=$?
  last="$(tail -n 1 "$TMP/run.out")"
  case "$want:$rc:$last" in
    pass:0:"FUNCTION-TEST pass bp-cnpg-pair "* | fail:[1-9]*:"FUNCTION-TEST fail bp-cnpg-pair "*) ;;
    *) fail "$what: exit code $rc, last line: $last" ;;
  esac
}
stub() { mkdir -p "$TMP/bin"; cat > "$TMP/bin/$1"; chmod +x "$TMP/bin/$1"; }
mkdir -p "$TMP/etc" "$TMP/empty"
echo cnpg > "$TMP/etc/namespace"
echo token > "$TMP/etc/token"
printf '#!/bin/sh\nexit 0\n' | stub sleep
# The Cluster reports Ready True from ask READY_AFTER+1 on; MESH_FOUND, ANNOTATION and PG_RC shape the rest.
stub kubectl <<'EOF'
#!/bin/bash
echo "kubectl $*" >> "$CALLS"
[ "$1" = config ] && exit 0
case "$*" in
  *" get cluster.postgresql.cnpg.io "*)
    n=$(( $(cat "$COUNT" 2>/dev/null || echo 0) + 1 )); echo "$n" > "$COUNT"
    if [ "$n" -gt "$READY_AFTER" ]; then printf True; else printf False; fi ;;
  *" get service "*" -o "*) printf '%s' "$ANNOTATION" ;;
  *" get service "*) [ "$MESH_FOUND" = yes ] || { echo "Error from server (NotFound)" >&2; exit 1; } ;;
esac
EOF
stub pg_isready <<'EOF'
#!/bin/bash
echo "pg_isready $*" >> "$CALLS"
[ "$PG_RC" = 0 ] && echo "accepting connections" || echo "no response"
exit "$PG_RC"
EOF
GOOD=(READY_AFTER=3 MESH_FOUND=yes ANNOTATION=true PG_RC=0 SECONDS=0)
pod_script "$TMP/test.yaml" > "$TMP/run.sh"
runs pass "the test does not wait for a Cluster that is Ready only at the fourth ask" "${GOOD[@]}"
grep -q -x -F "kubectl -n cnpg get cluster.postgresql.cnpg.io $PRIMARY -o jsonpath={.status.conditions[?(@.type==\"Ready\")].status}" "$TMP/calls" || fail "the test does not ask the Ready condition of $PRIMARY in its own namespace"
grep -q -x -F "kubectl -n cnpg get service $MESH -o jsonpath={.metadata.annotations.service\\.cilium\\.io/global}" "$TMP/calls" || fail "the test does not read the global annotation of $MESH"
grep -q -x -F "pg_isready -h $PRIMARY-rw.cnpg.svc.cluster.local -p 5432 -t 30" "$TMP/calls" || fail "the test does not ask pg_isready of the -rw endpoint of $PRIMARY"
runs fail "the test passes against a Cluster that never reports Ready" "${GOOD[@]}" READY_AFTER=1000000 SECONDS=239
grep -q -F 'did not report Ready True within 240 seconds' "$TMP/run.out" || fail "without functionTest.timeoutSeconds the wait does not end at second 240 of 300"
runs fail "the test passes without the Service $MESH" "${GOOD[@]}" MESH_FOUND=no
runs fail "the test passes when $MESH is not global" "${GOOD[@]}" ANNOTATION=false
runs fail "the test passes when pg_isready fails" "${GOOD[@]}" PG_RC=2
grep -q -F "pg_isready against $PRIMARY-rw.cnpg.svc.cluster.local:5432 failed: no response" "$TMP/run.out" || fail "the failure of pg_isready does not name the endpoint and its answer"
runs fail "the test passes in an image without kubectl" "${GOOD[@]}" PATH="$TMP/empty"
[ "$(tail -n 1 "$TMP/run.out")" = "FUNCTION-TEST fail bp-cnpg-pair the image has no kubectl" ] || fail "without kubectl the test does not say that the image has no kubectl"

echo "[function-test] Case 3: functionTest.timeoutSeconds is the bound T: the Pod ends at T and the wait 60 seconds before it"
grep -q -x '  activeDeadlineSeconds: 300' "$TMP/test.yaml" || fail "without functionTest.timeoutSeconds the test Pod does not end at 300 seconds"
helm template cnpg-pair . --namespace cnpg "${ON[@]}" --set functionTest.timeoutSeconds=900 --show-only "$TEST" > "$TMP/bound.yaml"
grep -q -x '  activeDeadlineSeconds: 900' "$TMP/bound.yaml" || fail "with functionTest.timeoutSeconds=900 the test Pod does not end at 900 seconds"
pod_script "$TMP/bound.yaml" > "$TMP/run.sh"
runs pass "under T 900 the test does not wait for a Cluster that is Ready after second 600" "${GOOD[@]}" SECONDS=600
runs fail "under T 900 the test passes against a Cluster that never reports Ready" "${GOOD[@]}" READY_AFTER=1000000 SECONDS=839
grep -q -F 'did not report Ready True within 840 seconds' "$TMP/run.out" || fail "under T 900 the wait does not end at second 840"

echo "function-test-render: all cases passed"
