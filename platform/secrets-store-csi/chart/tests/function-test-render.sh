#!/usr/bin/env bash
# Render check of the function test of bp-secrets-store-csi (templates/tests/function-test.yaml).
# The contract is docs/RUNBOOKS.md section 4.5; scripts/check-function-test.py checks it.
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>`. Needs bash, helm and jq; no cluster.
# Case 2 runs the test Pod's own script against stand-ins: a store (curl) that keeps the value it is sent, and a
# cluster (kubectl) whose reader Pod runs the reader's own command over a mounted file holding what the store holds.
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
ROOT="$(cd "$CHART_DIR/../../.." && pwd)"
CHECK="$ROOT/scripts/check-function-test.py"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }
TEST=templates/tests/function-test.yaml
VALUE_PATH=openbao/sa/eso-reader/function-test/e1
READER=secrets-store-csi-function-test-reader

python3 "$CHECK" --self-test > "$TMP/self-test.txt" || { cat "$TMP/self-test.txt" >&2; fail "check-function-test.py --self-test failed"; }
cd "$CHART_DIR"
if [ ! -d charts ] || [ -z "$(ls -A charts 2>/dev/null)" ]; then
  HELM_CONFIG_HOME="$TMP/hc" HELM_CACHE_HOME="$TMP/hk" HELM_DATA_HOME="$TMP/hd" helm dependency update . >/dev/null
fi

echo "[function-test] Case 1: the contract, and the store, identity and rights the test names"
helm template secrets-store-csi . --namespace kube-system > "$TMP/default.yaml"
python3 "$CHECK" --chart bp-secrets-store-csi --release secrets-store-csi < "$TMP/default.yaml"
helm template secrets-store-csi . --namespace kube-system --show-only "$TEST" > "$TMP/test.yaml"
sh "$ROOT/scripts/check-kube-access-rendered.sh" "$TMP/test.yaml" || fail "the test hook runs kubectl before it sets up its API access through kube-access-lib"
[ "$(grep -c -x '  namespace: openbao' "$TMP/test.yaml")" = 4 ] || fail "the four objects of the test are not all in the store's namespace openbao"
grep -q -x '  serviceAccountName: eso-reader' "$TMP/test.yaml" || fail "the test Pod does not run as eso-reader, the service account role eso-ns binds"
for env in 'BAO_ADDR|"https://openbao.openbao.svc.cluster.local:8202"' "VALUE_PATH|\"$VALUE_PATH\"" "READER|\"$READER\""; do
  grep -A1 -x "        - name: ${env%%|*}" "$TMP/test.yaml" | grep -x -F "          value: ${env#*|}" >/dev/null || fail "the test Pod's ${env%%|*} is not ${env#*|}"
done
sed -n '/^kind: Role$/,/^---$/p' "$TMP/test.yaml" | sed -n '/^rules:$/,/^---$/p' > "$TMP/rules.txt"
cat > "$TMP/rules.want" <<'EOF'
rules:
  - apiGroups: [""]
    resources: ["pods"]
    verbs: ["get", "create", "delete"]
  - apiGroups: [""]
    resources: ["pods/log"]
    verbs: ["get"]
  - apiGroups: [""]
    resources: ["events"]
    verbs: ["list"]
  - apiGroups: ["secrets-store.csi.x-k8s.io"]
    resources: ["secretproviderclasses"]
    verbs: ["get", "create", "delete"]
---
EOF
diff "$TMP/rules.want" "$TMP/rules.txt" > /dev/null || fail "the test Role grants other rights than get, create and delete on pods and secretproviderclasses, get on pods/log and list on events"
if grep -q -E '^kind: (ClusterRole|ClusterRoleBinding|Secret)$|secretObjects|secretKeyRef|secretRef' "$TMP/test.yaml"; then
  fail "the test grants a right outside its namespace, writes a Secret or syncs the mounted value into one"
fi
if helm template secrets-store-csi . --namespace kube-system --set functionTest.namespace= --show-only "$TEST" > /dev/null 2>&1; then
  fail "without functionTest.namespace the test still renders"
fi

echo "[function-test] Case 2: against stand-ins, the reader passes only on the value the test gave the store"
# pod_script <render>: the script of the test Pod as Kubernetes hands it to the shell (the block under args; it has no $$),
# with the Pod's paths moved under $TMP.
pod_script() {
  awk '/^      args:$/{a=1; next} a && /^        - [|]$/{b=1; next} b && /^$/{print; next} b && /^          /{print substr($0, 11); next} b{exit}' "$1" \
    | sed -e "s#/tmp/#$TMP/run/#g" -e "s#/var/run/secrets/kubernetes.io/serviceaccount#$TMP/etc#g"
}
stub() { mkdir -p "$TMP/bin"; cat > "$TMP/bin/$1"; chmod +x "$TMP/bin/$1"; }
printf '#!/bin/sh\nexit 0\n' | stub sleep
stub curl <<'EOF'
#!/bin/sh
# The store. The first $UNREADY logins answer as $FIRST says (down, sealed, norole), then as $LOGIN says (ok, refused).
# A call other than the login needs the login's token. It keeps the body of a create in $S/store.json.
out=/dev/null method=GET data="" url="" hdr=""
while [ $# -gt 0 ]; do
  case "$1" in -o) out=$2; shift ;; -X) method=$2; shift ;; --data) data=${2#@}; shift ;; -H) hdr=$2; shift ;; -w | --max-time | --cacert) shift ;; -*) ;; *) url=$1 ;; esac
  shift
done
p=${url#"$BAO_ADDR"/v1/}
echo "$method $p" >> "$S/curl.log"
say() { printf '%s' "$2" > "$out"; printf '%s' "$1"; }
if [ "$method $p" = "POST auth/kubernetes/login" ]; then
  grep -q -F '"role":"eso-ns","jwt":"a.b.c"' "$data" || { say 400 '{"errors":["no jwt"]}'; exit 0; }
  n=$(( $(cat "$S/logins" 2>/dev/null || echo 0) + 1 )); echo "$n" > "$S/logins"
  if [ "$n" -le "$UNREADY" ]; then
    case "$FIRST" in down) printf 000; exit 7 ;; sealed) say 503 '{"errors":["Vault is sealed"]}' ;; norole) say 400 '{"errors":["invalid role name \"eso-ns\""]}' ;; esac
  elif [ "$LOGIN" = ok ]; then say 200 '{"auth":{"client_token":"t-1","policies":["eso-ns"]}}'
  else say 403 '{"errors":["permission denied"]}'; fi
  exit 0
fi
[ "$hdr" = "X-Vault-Token: t-1" ] || { say 403 '{"errors":["permission denied"]}'; exit 0; }
case "$method $p" in
  "DELETE mounted/metadata/$VALUE_PATH") rm -f "$S/store.json"; say 204 "" ;;
  "POST mounted/data/$VALUE_PATH")
    if [ "$PUT" = ok ] && [ ! -f "$S/store.json" ] && jq -e '.options.cas == 0 and (.data.value | test("^FUNCTION-TEST-[0-9a-f]{40}$"))' "$data" > /dev/null; then
      cp "$data" "$S/store.json"; jq -r .data.value "$data" >> "$S/values.log"; say 200 '{"data":{"version":1}}'; else say 403 '{"errors":["permission denied"]}'; fi ;;
  "POST auth/token/revoke-self") say 204 "" ;;
  *) say 404 '{"errors":[]}' ;;
esac
EOF
stub kubectl <<'EOF'
#!/bin/sh
# The cluster. A create keeps the object as $S/<kind>.json. The reader stays Pending for $PENDING reads of its phase,
# then runs the reader's own command over a mounted file: what the store holds (MOUNT=store), another value or nothing.
case "$1" in config) exit 0 ;; esac
case "$*" in
  *" delete "*) a="$*" r=${a#* delete }; echo "delete ${r%% *}" >> "$S/kubectl.log" ;;
  *" create -f -"*) cat > "$S/obj.json"; k=$(jq -r .kind "$S/obj.json"); mv "$S/obj.json" "$S/$k.json"; echo "create $k" >> "$S/kubectl.log" ;;
  *" get pod $READER -o jsonpath={.status.phase}")
    n=$(( $(cat "$S/reads" 2>/dev/null || echo 0) + 1 )); echo "$n" > "$S/reads"
    [ "$n" -gt "$PENDING" ] || { printf Pending; exit 0; }
    if [ ! -f "$S/phase" ]; then
      mkdir -p "$S/mnt"
      case "$MOUNT" in store) jq -j .data.value "$S/store.json" > "$S/mnt/value" ;; other) printf 'FUNCTION-TEST-other' > "$S/mnt/value" ;; empty) : > "$S/mnt/value" ;; esac
      c=$(jq -r '.spec.containers[0].command[2]' "$S/Pod.json" | sed "s#/mnt/value/#$S/mnt/#g")
      if sh -c "$c" "$(jq -r '.spec.containers[0].command[3]' "$S/Pod.json")" > "$S/reader.log"; then echo Succeeded > "$S/phase"; else echo Failed > "$S/phase"; fi
    fi
    printf '%s' "$(cat "$S/phase")" ;;
  *" get events --field-selector involvedObject.name=$READER,reason=FailedMount "*) printf 'rpc error: code = Unknown desc = provider not found: provider "openbao"' ;;
  *" logs $READER -c reader") cat "$S/reader.log" ;;
  *) echo "the stand-in does not know: kubectl $*" >&2; exit 1 ;;
esac
EOF
mkdir -p "$TMP/etc"; printf 'a.b.c' > "$TMP/etc/token"; printf 'openbao' > "$TMP/etc/namespace"
# runs <pass|fail> <what> <VAR=value>...: runs the script with the stand-ins in a fresh state $S; it must end that way.
runs() {
  local want=$1 what=$2 rc=0 last
  shift 2
  S="$TMP/state"; rm -rf "$S" "$TMP/run"; mkdir -p "$S" "$TMP/run"
  env PATH="$TMP/bin:$PATH" S="$S" HOME="$TMP/run" TEST_NAMESPACE=openbao BAO_ADDR=http://store VALUE_PATH="$VALUE_PATH" \
    READER="$READER" READER_IMAGE=kubectl:stand-in POD_NAME=secrets-store-csi-function-test POD_UID=uid-1 \
    UNREADY=0 FIRST=sealed LOGIN=ok PUT=ok PENDING=0 MOUNT=store "$@" bash "$TMP/run.sh" > "$TMP/run.out" 2>&1 || rc=$?
  last="$(tail -n 1 "$TMP/run.out")"
  case "$want:$rc:$last" in
    pass:0:"FUNCTION-TEST pass bp-secrets-store-csi "* | fail:[1-9]*:"FUNCTION-TEST fail bp-secrets-store-csi "*) ;;
    *) fail "$what: exit code $rc, last line: $last" ;;
  esac
}
# cleaned: the reader, its SecretProviderClass, the value and the token are gone at the end.
cleaned() {
  [ ! -f "$S/store.json" ] || fail "$1: the value is still in the store"
  [ "$(tail -n 1 "$S/curl.log")" = "POST auth/token/revoke-self" ] || fail "$1: the token was not revoked last"
  [ "$(tail -n 2 "$S/kubectl.log" | tr '\n' ' ')" = "delete pod delete secretproviderclass " ] || fail "$1: the reader and its SecretProviderClass were not deleted at the end"
}
pod_script "$TMP/test.yaml" > "$TMP/run.sh"
runs pass "a sealed store that admits the login at the 4th try, a reader that runs at the 3rd read" UNREADY=3 PENDING=2
[ "$(grep -c -x 'POST auth/kubernetes/login' "$S/curl.log")" = 4 ] || fail "the test did not ask the sealed store again until it admitted the login"
[ "$(sed -n 5,6p "$S/curl.log" | tr '\n' ' ')" = "DELETE mounted/metadata/$VALUE_PATH POST mounted/data/$VALUE_PATH " ] || fail "the test did not delete an earlier value before it created its own"
[ "$(sed -n 1,4p "$S/kubectl.log" | tr '\n' ' ')" = "delete pod delete secretproviderclass create SecretProviderClass create Pod " ] || fail "the test did not delete an earlier reader before it created the SecretProviderClass and the reader"
jq -e --arg p "mounted/data/$VALUE_PATH" '.spec.provider == "openbao" and .spec.parameters.roleName == "workload" and .spec.parameters.audience == "openbao"
  and .spec.parameters.openbaoAddress == "http://store" and .spec.parameters.objects == "- objectName: value\n  secretPath: \($p)\n  secretKey: value\n"
  and (.spec | has("secretObjects") | not) and .metadata.ownerReferences[0].uid == "uid-1"' "$S/SecretProviderClass.json" > /dev/null \
  || fail "the SecretProviderClass is not one of provider openbao, role workload, audience openbao, for the value's path, without a Secret and owned by the test Pod"
jq -e --arg r "$READER" '.spec.serviceAccountName == "eso-reader" and .spec.volumes[0].csi.driver == "secrets-store.csi.k8s.io"
  and .spec.volumes[0].csi.volumeAttributes.secretProviderClass == $r and .metadata.ownerReferences[0].uid == "uid-1"' "$S/Pod.json" > /dev/null \
  || fail "the reader Pod does not mount the SecretProviderClass through the driver as eso-reader, owned by the test Pod"
v="$(cat "$S/values.log")"
[ "$(jq -r '.spec.containers[0].command[3]' "$S/Pod.json")" = "$v" ] || fail "the reader is not given the value the store was sent"
if grep -q -F "$v" "$TMP/run.out"; then fail "the test prints the value"; fi
cleaned "after a pass"
runs pass "a store that lacks role eso-ns for two logins" UNREADY=2 FIRST=norole
runs fail "the test passes while the reader's file holds another value" MOUNT=other
grep -q -F "is not the value the test wrote (phase Failed; the reader said 'differs')" "$TMP/run.out" || fail "a reader that reads another value does not fail naming it"
cleaned "after a reader that read another value"
runs fail "the test passes while the reader's file is empty" MOUNT=empty
runs fail "the test passes while the store refuses the login" LOGIN=refused
[ "$(grep -c . "$S/curl.log")" = 1 ] || fail "a refused login was asked again"
runs fail "the test passes while the store refuses the value" PUT=refused
grep -q -F "role eso-ns did not create mounted/data/$VALUE_PATH (HTTP 403)" "$TMP/run.out" || fail "a refused value does not fail naming its path"
runs fail "the test passes while the store never answers" UNREADY=1000000 FIRST=down SECONDS=239
grep -q -F "admitted no login for role eso-ns within 240 seconds" "$TMP/run.out" || fail "without functionTest.timeoutSeconds the wait for the store does not end at second 240 of 300"
runs fail "the test passes while the driver never mounts the value" PENDING=1000000 SECONDS=239
grep -q -F "the reader Pod did not run within 240 seconds (phase 'Pending'); the driver's last mount error: 'rpc error: code = Unknown desc = provider not found" "$TMP/run.out" || fail "a value that is never mounted does not fail naming the driver's mount error"
cleaned "after a reader that never ran"

echo "[function-test] Case 3: functionTest.timeoutSeconds is the bound T: the Pod ends at T, its waits 60 seconds before it"
grep -q -x '  activeDeadlineSeconds: 300' "$TMP/test.yaml" || fail "without functionTest.timeoutSeconds the test Pod does not end at 300 seconds"
helm template secrets-store-csi . --namespace kube-system --set functionTest.timeoutSeconds=600 --show-only "$TEST" > "$TMP/bound.yaml"
grep -q -x '  activeDeadlineSeconds: 600' "$TMP/bound.yaml" || fail "with functionTest.timeoutSeconds=600 the test Pod does not end at 600 seconds"
pod_script "$TMP/bound.yaml" > "$TMP/run.sh"
runs pass "under T 600 a store that admits the login after second 500" UNREADY=3 SECONDS=500
runs fail "under T 600 the test passes while the store never answers" UNREADY=1000000 FIRST=down SECONDS=539
grep -q -F "admitted no login for role eso-ns within 540 seconds" "$TMP/run.out" || fail "under T 600 the wait for the store does not end at second 540"

echo "function-test-render: all cases passed"
