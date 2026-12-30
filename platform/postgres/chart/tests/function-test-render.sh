#!/usr/bin/env bash
# Render check of the function test of bp-postgres (templates/tests/function-test.yaml).
# The contract is docs/RUNBOOKS.md section 4.5; scripts/check-function-test.py checks it.
# The test logs in as its own static role of OpenBao's database engine (SEC-292,
# bp-postgres.functionTestRole), read as mounted files, the same way before and
# after the owners retire; Case 7 is a copy of the chart whose test mounts the old
# role Secret, which the check of Case 4 must refuse.
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>`. Needs helm and yq v4.
export KUBECONFIG=/dev/null LC_ALL=C
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
CHECK="$(cd "$CHART_DIR/../../.." && pwd)/scripts/check-function-test.py"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }
one() { yq e "$2" "$1" | grep -v -x -e '---' -e '' || true; }
# count <file> <expression>: how many nodes the expression yields over all the
# documents of the file (one eval-all, so a document it skips counts nothing).
count() { yq ea "[$2] | length" "$1"; }

python3 "$CHECK" --self-test > "$TMP/self-test.txt" || { cat "$TMP/self-test.txt" >&2; fail "check-function-test.py --self-test failed"; }

cd "$CHART_DIR"
if [ ! -d charts ] || [ -z "$(ls -A charts 2>/dev/null)" ]; then
  helm dependency build >/dev/null
fi
API=(--api-versions postgresql.cnpg.io/v1)
SA=shared-pg-function-test

echo "[function-test] Case 1: without the CNPG API the chart renders no test"
helm template shared-pg . --namespace shared-data > "$TMP/cold.yaml"
python3 "$CHECK" --chart bp-postgres --release shared-pg --absent < "$TMP/cold.yaml"

echo "[function-test] Case 2: enabled=false renders no test"
helm template shared-pg . --namespace shared-data "${API[@]}" --set enabled=false > "$TMP/off.yaml"
python3 "$CHECK" --chart bp-postgres --release shared-pg --absent < "$TMP/off.yaml"

echo "[function-test] Case 3: no databases declared"
helm template shared-pg . --namespace shared-data "${API[@]}" --set instance.name=shared-pg > "$TMP/none.yaml"
python3 "$CHECK" --chart bp-postgres --release shared-pg < "$TMP/none.yaml"
helm template shared-pg . --namespace shared-data "${API[@]}" --set instance.name=shared-pg \
  --show-only templates/tests/function-test.yaml > "$TMP/none-test.yaml"
grep -q -F 'value: "none"' "$TMP/none-test.yaml" || fail "an empty databases list does not select mode none"
grep -q -F 'FUNCTION-TEST pass bp-postgres no databases declared' "$TMP/none-test.yaml" || fail "the reason 'no databases declared' is missing"

cat > "$TMP/write.values.yaml" <<'YAML'
instance: { name: shared-pg, namespace: shared-data }
databaseCredentials: { functionTest: true }
databases:
  - name: registry
    owner: harbor
    reflect: { secretName: harbor-database-secret, namespaces: [harbor] }
  - name: gitea
    owner: gitea
YAML

# check_write <render of the test file>: the test logs in as its static role,
# read from the files the CSI driver mounts through SecretProviderClass $SA, and
# reads no Secret. Prints the first broken clause and returns 1.
check_write() {
  local f="$1" got
  got="$(one "$f" 'select(.kind == "Job") | .spec.template.spec.containers[0].env[] | select(.name == "TEST_MODE") | .value')"
  [ "$got" = write ] || { echo "the test is in mode '$got', not write"; return 1; }
  got="$(one "$f" 'select(.kind == "Job") | .spec.template.spec.containers[0].env[] | select(.name == "PGHOST") | .value')"
  [ "$got" = shared-pg-rw.shared-data.svc.cluster.local ] || { echo "the test dials '$got', not shared-pg-rw"; return 1; }
  got="$(one "$f" 'select(.kind == "Job") | .spec.template.spec.containers[0].env[] | select(.name == "PGDATABASE") | .value')"
  [ "$got" = registry ] || { echo "the test logs in to '$got', not the first database registry"; return 1; }
  got="$(one "$f" 'select(.kind == "Job") | .spec.template.spec.serviceAccountName')"
  [ "$got" = "$SA" ] || { echo "the test Pod runs as ServiceAccount '$got', not $SA"; return 1; }
  got="$(count "$f" 'select(.kind == "ServiceAccount")')"
  [ "$got" = 0 ] || { echo "the test file renders $got ServiceAccounts, want none: an object of the test is deleted when the test passes"; return 1; }
  got="$(one "$f" 'select(.kind == "Job") | .spec.template.spec.volumes[] | .name + " " + .csi.driver + " " + .csi.volumeAttributes.secretProviderClass')"
  [ "$got" = "role secrets-store.csi.k8s.io $SA" ] || { echo "the test mounts the volumes '$got', want 'role secrets-store.csi.k8s.io $SA' only"; return 1; }
  got="$(one "$f" 'select(.kind == "Job") | .spec.template.spec.containers[0].volumeMounts[] | .name + " " + .mountPath')"
  [ "$got" = "role /etc/function-test/role" ] || { echo "the test mounts '$got', want 'role /etc/function-test/role'"; return 1; }
  got="$(count "$f" 'select(.kind == "Job") | .. | select(tag == "!!map") | select(has("secret") or has("secretName") or has("secretKeyRef") or has("secretRef") or has("projected"))')"
  [ "$got" = 0 ] || { echo "the test Pod names a Secret ($got places)"; return 1; }
  got="$(count "$f" 'select(.kind == "Job") | .spec.template.spec.containers[0].env[] | select(.name == "PGUSER" or .name == "PGPASSWORD")')"
  [ "$got" = 0 ] || { echo "the test Pod sets PGUSER or PGPASSWORD in its env, not from the mounted files"; return 1; }
  grep -q -F 'PGUSER="$(cat /etc/function-test/role/username)"' "$f" || { echo "the script does not read the user from the mounted username file"; return 1; }
  grep -q -F 'PGPASSWORD="$(cat /etc/function-test/role/password)"' "$f" || { echo "the script does not read the password from the mounted password file"; return 1; }
  grep -q -F 'table="function_test.function_test_' "$f" || { echo "the script does not write in schema function_test"; return 1; }
}

# check_account <full render>: ServiceAccount $SA is an object of the release and
# no hook. The copy of the test's role logs in to OpenBao as it every minute, so
# it must stand before, between and after the runs of the test; Helm deletes a
# hook's ServiceAccount when the test passes. Prints the broken clause, returns 1.
check_account() {
  local f="$1" got
  got="$(one "$f" 'select(.kind == "ServiceAccount" and .metadata.name == "'"$SA"'") | .metadata.namespace + " " + (.metadata.annotations."helm.sh/hook" // "no-hook") + " " + (.automountServiceAccountToken | tostring)')"
  [ "$got" = "shared-data no-hook false" ] || { echo "ServiceAccount $SA renders as '$got', want 'shared-data no-hook false'"; return 1; }
}
# check_copy <full render>: the copy of the test's role exists, and the
# ServiceAccount it logs in as is the one of check_account.
check_copy() {
  local f="$1" got
  got="$(one "$f" 'select(.kind == "VaultDynamicSecret" and .spec.path == "db/static-creds/shared-data.'"$SA"'.registry") | .spec.provider.auth.kubernetes.serviceAccountRef.name')"
  [ "$got" = "$SA" ] || { echo "the copy of the test's role logs in as '$got', want $SA"; return 1; }
  check_account "$f"
}

echo "[function-test] Case 4: primary side, the test's static role, before and after the owners retire"
for ret in false true; do
  helm template shared-pg . --namespace shared-data "${API[@]}" -f "$TMP/write.values.yaml" --set "rolePasswords.retired=$ret" > "$TMP/write-$ret.yaml"
  python3 "$CHECK" --chart bp-postgres --release shared-pg < "$TMP/write-$ret.yaml"
  helm template shared-pg . --namespace shared-data "${API[@]}" -f "$TMP/write.values.yaml" --set "rolePasswords.retired=$ret" \
    --show-only templates/tests/function-test.yaml > "$TMP/write-test-$ret.yaml"
  check_write "$TMP/write-test-$ret.yaml" > "$TMP/why" || fail "retired=$ret: $(cat "$TMP/why")"
  w="$TMP/write-$ret.yaml"
  check_account "$w" > "$TMP/why" || fail "retired=$ret: $(cat "$TMP/why")"
  got="$(one "$w" 'select(.kind == "SecretProviderClass" and .metadata.name == "'"$SA"'") | .spec.parameters.objects')"
  n="$(grep -c -F 'secretPath: db/static-creds/shared-data.shared-pg-function-test.registry' <<< "$got" || true)"
  [ "$n" = 2 ] || fail "retired=$ret: SecretProviderClass $SA does not read username and password at db/static-creds/shared-data.shared-pg-function-test.registry"
  got="$(one "$w" 'select(.kind == "ConfigMap" and .metadata.name == "shared-pg-openbao-db-roles") | .data."shared-data.shared-pg-function-test.registry"')"
  [ "$got" = '{"database":"registry","role":"function_test","serviceAccount":"shared-pg-function-test"}' ] || fail "retired=$ret: the binder's entries hold '$got' for the test, want role function_test of $SA on registry"
  got="$(one "$w" 'select(.kind == "Cluster") | .spec.managed.roles[] | select(.name == "function_test") | (.login | tostring) + " " + (.passwordSecret.name // "-") + " " + ((.inRoles // []) | join(","))')"
  [ "$got" = "true - " ] || fail "retired=$ret: the Cluster declares function_test as '$got', want a login with no password Secret and no membership"
  got="$(one "$w" 'select(.kind == "Database") | .metadata.name + ":" + ((.spec.schemas // []) | map(.name + "/" + .owner) | join(","))' | tr '\n' ' ')"
  [ "$got" = "shared-pg-registry:function_test/function_test shared-pg-gitea: " ] || fail "retired=$ret: the Databases declare the schemas '$got', want schema function_test owned by function_test in registry only"
  echo "  ok    retired=$ret: the test reads role function_test from $SA, a binder entry, a login of the Cluster that owns schema function_test"
done
cmp -s "$TMP/write-test-false.yaml" "$TMP/write-test-true.yaml" || fail "the test renders differently before and after the owners retire"
echo "  ok    the test renders byte for byte the same before and after the owners retire"
grep -q -x '              cnpg.io/cluster: shared-pg' "$TMP/write-test-false.yaml" || fail "the test NetworkPolicy does not let the Pod reach the Cluster shared-pg"
grep -q -x '              k8s-app: kube-dns' "$TMP/write-test-false.yaml" || fail "the test NetworkPolicy does not let the Pod reach cluster DNS"

echo "[function-test] Case 4b: primary side of two regions: the test reads the copy in its own region's store"
cat > "$TMP/two.values.yaml" <<'YAML'
instance: { name: shared-pg, namespace: shared-data }
databaseCredentials: { functionTest: true }
topology:
  mode: active-hot-standby
  side: primary
  instances: 1
  primary: { region: hz-fsn-rtz-prod }
  replica: { region: hz-hel-rtz-prod }
secretRegions: { selfRegion: hz-fsn-rtz-prod, regions: [hz-fsn-rtz-prod, hz-hel-rtz-prod] }
databases:
  - name: registry
    owner: harbor
YAML
helm template shared-pg . --namespace shared-data "${API[@]}" -f "$TMP/two.values.yaml" > "$TMP/two.yaml"
python3 "$CHECK" --chart bp-postgres --release shared-pg < "$TMP/two.yaml"
got="$(one "$TMP/two.yaml" 'select(.kind == "SecretProviderClass" and .metadata.name == "'"$SA"'") | .spec.parameters.objects')"
copy=secret/data/openova/apps/shared-data/db.static/shared-data/$SA/registry
n="$(grep -c -x -F "  secretPath: $copy" <<< "$got" || true)"
[ "$n" = 2 ] || fail "two regions: SecretProviderClass $SA reads username and password at $copy $n times, want 2"
n="$(grep -c -F 'db/static-creds/' <<< "$got" || true)"
[ "$n" = 0 ] || fail "two regions: SecretProviderClass $SA reads the engine's path db/static-creds/ ($n objects), not the copy in its region's store"
echo "  ok    two regions: $SA reads username and password at $copy"
check_copy "$TMP/two.yaml" > "$TMP/why" || fail "two regions: $(cat "$TMP/why")"
echo "  ok    two regions: the copy logs in as $SA, an object of the release that outlives the test"

echo "[function-test] Case 5: replica side: no credential, readiness of the replica Cluster"
cat > "$TMP/replica.values.yaml" <<'YAML'
instance: { name: shared-pg, namespace: shared-data }
databaseCredentials: { functionTest: true }
topology:
  mode: active-hot-standby
  side: secondary
  instances: 1
  primary: { region: hz-fsn-rtz-prod }
  replica: { region: hz-hel-rtz-prod }
secretRegions: { selfRegion: hz-hel-rtz-prod, regions: [hz-fsn-rtz-prod, hz-hel-rtz-prod] }
databases:
  - name: registry
    owner: harbor
YAML
helm template shared-pg . --namespace shared-data "${API[@]}" -f "$TMP/replica.values.yaml" > "$TMP/replica.yaml"
python3 "$CHECK" --chart bp-postgres --release shared-pg < "$TMP/replica.yaml"
helm template shared-pg . --namespace shared-data "${API[@]}" -f "$TMP/replica.values.yaml" \
  --show-only templates/tests/function-test.yaml > "$TMP/replica-test.yaml"
grep -q -F 'value: "ready"' "$TMP/replica-test.yaml" || fail "a replica side does not select mode ready"
grep -q -F 'value: "this is a replica side, so no login was tried"' "$TMP/replica-test.yaml" || fail "the replica-side test does not say why it tried no login"
grep -q -F 'value: "shared-pg-replica-rw.shared-data.svc.cluster.local"' "$TMP/replica-test.yaml" || fail "the replica-side test does not dial shared-pg-replica-rw"
grep -q -x '              cnpg.io/cluster: shared-pg-replica' "$TMP/replica-test.yaml" || fail "the test NetworkPolicy does not let the Pod reach the Cluster shared-pg-replica"
[ "$(count "$TMP/replica-test.yaml" 'select(.kind == "Job") | .. | select(tag == "!!map") | select(has("secretName") or has("csi"))')" = 0 ] || fail "the replica-side test mounts a credential, but it logs in nowhere"
check_account "$TMP/replica.yaml" > "$TMP/why" || fail "replica side: $(cat "$TMP/why")"
# Promoted, this side writes the copies, while its test stays at readiness.
helm template shared-pg . --namespace shared-data "${API[@]}" -f "$TMP/replica.values.yaml" --set topology.promoted=true > "$TMP/promoted.yaml"
python3 "$CHECK" --chart bp-postgres --release shared-pg < "$TMP/promoted.yaml"
check_copy "$TMP/promoted.yaml" > "$TMP/why" || fail "promoted replica side: $(cat "$TMP/why")"
echo "  ok    a replica side holds $SA too, so its copy of the test's role has its identity once the side is promoted"
# A pre-flip secondary (a replica side without the pair) declares no static
# role, the test's neither: no role function_test, no SecretProviderClass, no
# schema, and it runs no Cluster (SOV-649), so the test dials nothing and says so.
helm template shared-pg . --namespace shared-data "${API[@]}" -f "$TMP/write.values.yaml" --set topology.side=replica > "$TMP/preflip.yaml"
python3 "$CHECK" --chart bp-postgres --release shared-pg < "$TMP/preflip.yaml"
[ "$(count "$TMP/preflip.yaml" 'select((.kind == "SecretProviderClass" or .kind == "ServiceAccount") and .metadata.name == "'"$SA"'"), (select(.kind == "Cluster") | .spec.managed.roles[]? | select(.name == "function_test")), (select(.kind == "Database") | .spec.schemas[]?), (select(.kind == "ConfigMap") | .data."shared-data.shared-pg-function-test.registry" | select(. != null))')" = 0 ] || fail "a pre-flip secondary declares the test's role, its SecretProviderClass, ServiceAccount, binder entry or schema"
[ "$(one "$TMP/preflip.yaml" 'select(.kind == "Job") | .spec.template.spec.containers[0].env[] | select(.name == "TEST_MODE") | .value')" = none ] || fail "the test of a pre-flip secondary dials a Cluster that this region does not run yet"
grep -q -F 'FUNCTION-TEST pass bp-postgres no database Cluster in this region until the database pair is switched on' "$TMP/preflip.yaml" || fail "the test of a pre-flip secondary does not say why it dials nothing"
echo "  ok    a pre-flip secondary: nothing to dial, and neither the test's role nor its SecretProviderClass, binder entry or schema"

echo "[function-test] Case 6: no static role declared for the test (functionTest false): readiness only, no login"
helm template shared-pg . --namespace shared-data "${API[@]}" -f "$TMP/write.values.yaml" --set databaseCredentials.functionTest=false > "$TMP/nort.yaml"
python3 "$CHECK" --chart bp-postgres --release shared-pg < "$TMP/nort.yaml"
helm template shared-pg . --namespace shared-data "${API[@]}" -f "$TMP/write.values.yaml" --set databaseCredentials.functionTest=false \
  --show-only templates/tests/function-test.yaml > "$TMP/nort-test.yaml"
grep -q -F 'value: "ready"' "$TMP/nort-test.yaml" || fail "without the test's role the test is not in mode ready"
grep -q -F 'value: "no static role is declared for the test (databaseCredentials.functionTest), so no login was tried"' "$TMP/nort-test.yaml" || fail "without the test's role the test does not say why it tried no login"
[ "$(count "$TMP/nort-test.yaml" 'select(.kind == "ServiceAccount"), (select(.kind == "Job") | .spec.template.spec.volumes[]?), (select(.kind == "Job") | .spec.template.spec.serviceAccountName | select(. != null))')" = 0 ] || fail "without the test's role the test renders a ServiceAccount or a volume"
[ "$(count "$TMP/nort.yaml" 'select((.kind == "SecretProviderClass" or .kind == "ServiceAccount") and .metadata.name == "'"$SA"'"), (select(.kind == "Cluster") | .spec.managed.roles[]? | select(.name == "function_test"))')" = 0 ] || fail "without the test's role the chart still declares role function_test, its SecretProviderClass or its ServiceAccount"
echo "  ok    readiness only, no ServiceAccount, no volume, no role function_test"
if helm template shared-pg . --namespace shared-data "${API[@]}" -f "$TMP/write.values.yaml" --set instance.namespace=other > "$TMP/ns.yaml" 2> "$TMP/ns.err"; then
  fail "the test's role of an instance outside the release's namespace renders"
fi
grep -q -F 'databaseCredentials.functionTest needs the instance in the release' "$TMP/ns.err" || fail "an instance outside the release's namespace fails for another reason: $(tail -n 1 "$TMP/ns.err")"
echo "  ok    an instance outside the release's namespace is refused: the test reads its role in the database's own namespace"

echo "[function-test] Case 7: mutant, the test mounts the old role Secret shared-pg-harbor"
cp -r "$CHART_DIR" "$TMP/mutant"
sed -i -e 's/^          csi:$/          secret:/' -e 's/^            driver: secrets-store.csi.k8s.io$/            secretName: "shared-pg-harbor"/' \
  -e '/^            readOnly: true$/d' -e '/^            volumeAttributes:$/d' -e '/^              secretProviderClass: /d' "$TMP/mutant/templates/tests/function-test.yaml"
helm template shared-pg "$TMP/mutant" --namespace shared-data "${API[@]}" -f "$TMP/write.values.yaml" \
  --show-only templates/tests/function-test.yaml > "$TMP/mutant-test.yaml"
grep -q -x '            secretName: "shared-pg-harbor"' "$TMP/mutant-test.yaml" || fail "the mutant was not applied"
if check_write "$TMP/mutant-test.yaml" > "$TMP/why"; then
  fail "a test that mounts the role Secret shared-pg-harbor passes the check of Case 4"
fi
echo "  ok    refused: $(cat "$TMP/why")"

echo "[function-test] Case 8: mutant, the test's ServiceAccount is a hook of the test again"
cp -r "$CHART_DIR" "$TMP/hooked"
sed -i '/^  name: {{ .serviceAccount }}$/a\  annotations: { helm.sh/hook: test, helm.sh/hook-delete-policy: "before-hook-creation,hook-succeeded" }' "$TMP/hooked/templates/openbao-db-bind-job.yaml"
helm template shared-pg "$TMP/hooked" --namespace shared-data "${API[@]}" -f "$TMP/two.values.yaml" > "$TMP/hooked.yaml"
if check_copy "$TMP/hooked.yaml" > "$TMP/why"; then
  fail "a copy that logs in as a ServiceAccount the test deletes passes the check of Case 4b"
fi
grep -q -F "renders as 'shared-data test false'" "$TMP/why" || fail "the mutant was not applied: $(cat "$TMP/why")"
echo "  ok    refused: $(cat "$TMP/why")"

echo "function-test-render: all cases passed"
