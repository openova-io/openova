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
# part <container> <render>: the lines of one container of the test Pod.
part() { awk -v n="$1" '/^    - name: /{on=($3==n)} /^  [a-zA-Z]/{on=0} on' "$2"; }
part function-test "$TMP/test.yaml" > "$TMP/main.yaml"
part tools "$TMP/test.yaml" > "$TMP/tools.yaml"
IMAGE="$(sed -n 's/^  imageName: //p' "$TMP/on.yaml" | tr -d '"')"
[ -n "$IMAGE" ] || fail "the Cluster names no image"
grep -q -x -F "      image: \"$IMAGE\"" "$TMP/main.yaml" || fail "the test does not run in the image of its Cluster, $IMAGE"
grep -q -x -F '      image: "harbor.openova.io/proxy-dockerhub/alpine/k8s:1.31.4"' "$TMP/tools.yaml" || fail "the init container does not take kubectl from the kit's kubectl image"
helm template cnpg-pair . --namespace cnpg "${ON[@]}" --set functionTest.image=registry.example/proxy-dockerhub/alpine/k8s:9 --show-only "$TEST" > "$TMP/image.yaml"
part tools "$TMP/image.yaml" | grep -x -F '      image: "registry.example/proxy-dockerhub/alpine/k8s:9"' >/dev/null || fail "functionTest.image does not set the image kubectl comes from"
grep -A 1 -x -F '        - name: PRIMARY' "$TMP/test.yaml" | grep -x -F "          value: \"$PRIMARY\"" >/dev/null || fail "the test does not judge the Cluster $PRIMARY"
grep -A 1 -x -F '        - name: MESH' "$TMP/test.yaml" | grep -x -F "          value: \"$MESH\"" >/dev/null || fail "the test does not judge the Service $MESH"
grep -A 2 -x -F 'kind: Cluster' "$TMP/on.yaml" | grep -x -F "  name: $PRIMARY" >/dev/null || fail "the chart renders no Cluster $PRIMARY"
grep -A 2 -x -F '            metadata:' "$TMP/on.yaml" | grep -x -F "              name: $MESH" >/dev/null || fail "the Cluster declares no managed Service $MESH"
grep -q -x -F '                service.cilium.io/global: "true"' "$TMP/on.yaml" || fail "the managed Service does not carry service.cilium.io/global true"
[ "$(grep -E '^kind: ' "$TMP/test.yaml" | tr '\n' ' ')" = "kind: NetworkPolicy kind: ServiceAccount kind: Role kind: RoleBinding kind: Pod " ] || fail "the test renders another set than its ServiceAccount, Role, RoleBinding, NetworkPolicy and Pod"
# The policy opens port 5432 of the primary to the test Pod only, and never stands without the chart's own policy.
awk '/^---$/{on=0} /^kind: NetworkPolicy$/{on=1} on' "$TMP/test.yaml" | sed -n '/^spec:$/,$p' > "$TMP/policy.txt"
cat > "$TMP/policy.want" <<EOF
spec:
  podSelector:
    matchLabels:
      cnpg.io/cluster: $PRIMARY
  policyTypes: ["Ingress"]
  ingress:
    - from:
        - podSelector:
            matchLabels:
              app.kubernetes.io/instance: cnpg-pair
              catalyst.openova.io/function-test: "true"
      ports:
        - port: 5432
          protocol: TCP
EOF
diff "$TMP/policy.want" "$TMP/policy.txt" >&2 || fail "the policy of the test does not admit exactly the test Pod to port 5432 of $PRIMARY"
awk '/^kind: Pod$/{on=1} on' "$TMP/test.yaml" > "$TMP/pod.yaml"
grep -q -x -F '    app.kubernetes.io/instance: cnpg-pair' "$TMP/pod.yaml" && grep -q -x -F '    catalyst.openova.io/function-test: "true"' "$TMP/pod.yaml" || fail "the test Pod does not carry the labels its policy admits"
helm template cnpg-pair . --namespace cnpg "${ON[@]}" --set cnpgPair.networkPolicy.enabled=false --show-only "$TEST" > "$TMP/open.yaml"
if grep -q -x 'kind: NetworkPolicy' "$TMP/open.yaml"; then fail "without the chart's own policy the test's policy would close the primary to every other client"; fi

echo "[function-test] Against stand-ins: the rendered script passes only when all four assertions hold"
# Each container runs with a PATH that holds only what its image has: the PostgreSQL
# image ($TMP/pg) has pg_isready and no kubectl, so the script finds kubectl only
# where the init container put it.
# pod_script <container> <render>: its script as Kubernetes hands it to the shell, with the Pod's paths moved under $TMP.
# First each Pod path becomes a mark, then each mark its folder: $TMP may itself lie
# in /tmp/, and an expression must not rewrite a path that an earlier one put in.
pod_script() {
  local y
  y="$(part "$1" "$2")"
  awk '/^      args:$/{a=1; next} a && /^        - [|]$/{b=1; next} b && /^$/{print; next} b && /^          /{print substr($0, 11); next} b{exit}' <<<"$y" \
    | sed -e 's#/tools#@TOOLS@#g' -e 's#/tmp/#@RUN@/#g' -e 's#/var/run/secrets/kubernetes.io/serviceaccount#@ACCOUNT@#g' \
      -e "s#@TOOLS@#$TMP/tools#g" -e "s#@RUN@#$TMP/run#g" -e "s#@ACCOUNT@#$TMP/etc#g"
}
# runs <pass|fail> <what> <VAR=value>...: runs the init script, then the script; it must end that way.
BASH_BIN="$(command -v bash)"
SH_BIN="$(command -v sh)"
runs() {
  local want=$1 what=$2 rc=0 last
  shift 2
  rm -rf "$TMP/run" "$TMP/tools" "$TMP/count" "$TMP/calls"
  mkdir -p "$TMP/run" "$TMP/tools"
  env PATH="$TMP/k8s" "$SH_BIN" "$TMP/init.sh" > "$TMP/init.out" 2>&1 || fail "the init container does not hand over kubectl: $(cat "$TMP/init.out")"
  env PATH="$TMP/pg" COUNT="$TMP/count" CALLS="$TMP/calls" PRIMARY="$PRIMARY" MESH="$MESH" "$@" "$BASH_BIN" "$TMP/run.sh" > "$TMP/run.out" 2>&1 || rc=$?
  last="$(tail -n 1 "$TMP/run.out")"
  case "$want:$rc:$last" in
    pass:0:"FUNCTION-TEST pass bp-cnpg-pair "* | fail:[1-9]*:"FUNCTION-TEST fail bp-cnpg-pair "*) ;;
    *) fail "$what: exit code $rc, last line: $last" ;;
  esac
}
# stub <image folder> <tool>: a stand-in from standard input.
stub() { cat > "$TMP/$1/$2"; chmod +x "$TMP/$1/$2"; }
mkdir -p "$TMP/etc" "$TMP/empty" "$TMP/k8s" "$TMP/pg" "$TMP/pg-bare"
ln -s "$(command -v cp)" "$TMP/k8s/cp"
for tool in cat cut tail tr; do
  ln -s "$(command -v "$tool")" "$TMP/pg/$tool"
  ln -s "$(command -v "$tool")" "$TMP/pg-bare/$tool"
done
echo cnpg > "$TMP/etc/namespace"
echo token > "$TMP/etc/token"
printf '#!/bin/sh\nexit 0\n' | stub pg sleep
# The Cluster reports Ready True from ask READY_AFTER+1 on; MESH_FOUND, ANNOTATION and PG_RC shape the rest.
stub k8s kubectl <<'EOF'
#!/bin/bash
PATH=/usr/bin:/bin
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
stub pg pg_isready <<'EOF'
#!/bin/bash
echo "pg_isready $*" >> "$CALLS"
[ "$PG_RC" = 0 ] && echo "accepting connections" || echo "no response"
exit "$PG_RC"
EOF
GOOD=(READY_AFTER=3 MESH_FOUND=yes ANNOTATION=true PG_RC=0 SECONDS=0)
pod_script tools "$TMP/test.yaml" > "$TMP/init.sh"
pod_script function-test "$TMP/test.yaml" > "$TMP/run.sh"
[ -s "$TMP/init.sh" ] && [ -s "$TMP/run.sh" ] || fail "the test Pod has not the two scripts, of the init container and of the test"
runs pass "the test does not wait for a Cluster that is Ready only at the fourth ask" "${GOOD[@]}"
echo "  ready:     exit 0, $(tail -n 1 "$TMP/run.out")"
grep -q -x -F "kubectl -n cnpg get cluster.postgresql.cnpg.io $PRIMARY -o jsonpath={.status.conditions[?(@.type==\"Ready\")].status}" "$TMP/calls" || fail "the test does not ask the Ready condition of $PRIMARY in its own namespace"
grep -q -x -F "kubectl -n cnpg get service $MESH -o jsonpath={.metadata.annotations.service\\.cilium\\.io/global}" "$TMP/calls" || fail "the test does not read the global annotation of $MESH"
grep -q -x -F "pg_isready -h $PRIMARY-rw.cnpg.svc.cluster.local -p 5432 -t 30" "$TMP/calls" || fail "the test does not ask pg_isready of the -rw endpoint of $PRIMARY"
runs fail "the test passes against a Cluster that never reports Ready" "${GOOD[@]}" READY_AFTER=1000000 SECONDS=239
echo "  not ready: exit not 0, $(tail -n 1 "$TMP/run.out")"
grep -q -F 'did not report Ready True within 240 seconds' "$TMP/run.out" || fail "without functionTest.timeoutSeconds the wait does not end at second 240 of 300"
runs fail "the test passes without the Service $MESH" "${GOOD[@]}" MESH_FOUND=no
runs fail "the test passes when $MESH is not global" "${GOOD[@]}" ANNOTATION=false
runs fail "the test passes when pg_isready fails" "${GOOD[@]}" PG_RC=2
grep -q -F "pg_isready against $PRIMARY-rw.cnpg.svc.cluster.local:5432 failed: no response" "$TMP/run.out" || fail "the failure of pg_isready does not name the endpoint and its answer"
runs fail "the test passes in an image without pg_isready" "${GOOD[@]}" PATH="$TMP/pg-bare"
[ "$(tail -n 1 "$TMP/run.out")" = "FUNCTION-TEST fail bp-cnpg-pair the PostgreSQL image has no pg_isready" ] || fail "without pg_isready the test does not name the missing tool"
rm -rf "$TMP/tools"; mkdir "$TMP/tools"
if env PATH="$TMP/empty" "$SH_BIN" "$TMP/init.sh" > "$TMP/init.out" 2>/dev/null; then fail "the init container passes in an image without kubectl"; fi
[ "$(tail -n 1 "$TMP/init.out")" = "FUNCTION-TEST fail bp-cnpg-pair the tools image has no kubectl" ] || fail "without kubectl the init container does not name the missing tool"
if env PATH="$TMP/pg" PRIMARY="$PRIMARY" MESH="$MESH" "$BASH_BIN" "$TMP/run.sh" > "$TMP/run.out" 2>&1; then fail "the test passes without the copied kubectl"; fi
[ "$(tail -n 1 "$TMP/run.out")" = "FUNCTION-TEST fail bp-cnpg-pair the init container left no $TMP/tools/kubectl" ] || fail "without the copied kubectl the test does not say so"

echo "[function-test] Case 3: functionTest.timeoutSeconds is the bound T: the Pod ends at T and the wait 60 seconds before it"
grep -q -x '  activeDeadlineSeconds: 300' "$TMP/test.yaml" || fail "without functionTest.timeoutSeconds the test Pod does not end at 300 seconds"
helm template cnpg-pair . --namespace cnpg "${ON[@]}" --set functionTest.timeoutSeconds=900 --show-only "$TEST" > "$TMP/bound.yaml"
grep -q -x '  activeDeadlineSeconds: 900' "$TMP/bound.yaml" || fail "with functionTest.timeoutSeconds=900 the test Pod does not end at 900 seconds"
pod_script function-test "$TMP/bound.yaml" > "$TMP/run.sh"
runs pass "under T 900 the test does not wait for a Cluster that is Ready after second 600" "${GOOD[@]}" SECONDS=600
runs fail "under T 900 the test passes against a Cluster that never reports Ready" "${GOOD[@]}" READY_AFTER=1000000 SECONDS=839
grep -q -F 'did not report Ready True within 840 seconds' "$TMP/run.out" || fail "under T 900 the wait does not end at second 840"

echo "function-test-render: all cases passed"
