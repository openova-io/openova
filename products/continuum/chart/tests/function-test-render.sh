#!/usr/bin/env bash
# Render check of the function test of bp-continuum (templates/tests/function-test.yaml),
# and (case 6) of the file the controller reads its Gitea token from.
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
grep -A 3 -E '^kind: Service$' "$TMP/on.yaml" | grep -E '^  name: continuum-controller$' >/dev/null || fail "the chart renders no Service continuum-controller"
grep -A 1 -E '^    - name: health$' "$TMP/on.yaml" | grep -E '^      port: 8081$' >/dev/null || fail "the Service continuum-controller does not serve the health port 8081"
grep -q -F -- '--health-probe-bind-address=:8081' "$TMP/on.yaml" || fail "the controller does not serve its probes on 8081"
grep -A 2 -F 'livenessProbe:' "$TMP/on.yaml" | grep -F 'path: /healthz' >/dev/null || fail "the controller's probe path is not /healthz, the path the test asks"
grep -q -F 'value: "https://kubernetes.default.svc.cluster.local:443/apis/dr.openova.io/v1"' "$TMP/on.yaml" || fail "the test does not ask the discovery of dr.openova.io/v1"
grep -q -F "grep -q -E '\"name\" *: *\"continuums\"' /tmp/answer" "$TMP/on.yaml" || fail "the test does not look for the resource continuums in the answer"
grep -q -F -- '--cacert "${sa}/ca.crt" -H "Authorization: Bearer $(cat "${sa}/token")"' "$TMP/on.yaml" || fail "the test does not send its token and verify the API with the cluster CA"
grep -q -F 'serviceAccountName: continuum-function-test' "$TMP/on.yaml" || fail "the test Pod does not run as its own ServiceAccount"
helm template continuum . --namespace catalyst-system "${ON[@]}" --show-only templates/tests/function-test.yaml > "$TMP/test.yaml"
[ "$(grep -E '^kind: ' "$TMP/test.yaml" | tr '\n' ' ')" = "kind: ServiceAccount kind: Job " ] || fail "the test renders more than its ServiceAccount and Job (discovery needs no role)"
grep -q -F '"${SECONDS}" -lt 240 ]' "$TMP/on.yaml" || fail "the default T is not 300 with the wait ending at 240"

echo "[function-test] Case 3: the definition asked for is the one crds/ ships"
grep -q -E '^  name: continuums\.dr\.openova\.io$' crds/continuum.yaml && grep -q -E '^    plural: continuums$' crds/continuum.yaml || fail "crds/continuum.yaml does not define continuums.dr.openova.io"
grep -A 1 -E '^    - name: v1$' crds/continuum.yaml | grep -E '^      served: true$' >/dev/null || fail "crds/continuum.yaml does not serve v1"

echo "[function-test] Case 4: another namespace, health port and bound are followed"
helm template continuum . --namespace dr "${ON[@]}" --set continuum.health.port=9443 --set functionTest.timeoutSeconds=600 > "$TMP/other.yaml"
grep -q -F 'value: "http://continuum-controller.dr.svc.cluster.local:9443/healthz"' "$TMP/other.yaml" || fail "the test does not follow the namespace and continuum.health.port"
grep -q -F '"${SECONDS}" -lt 540 ]' "$TMP/other.yaml" || fail "functionTest.timeoutSeconds=600 does not give T 600 with the wait ending at 540"

echo "[function-test] Case 5: with the writer lease on, the witness bearer is a file the CSI driver mounts from the store, never a Secret"
! grep -q -E '^kind: SecretProviderClass$' "$TMP/on.yaml" || fail "the writer lease is off, yet the chart renders a SecretProviderClass"
helm template continuum . --namespace catalyst-system "${ON[@]}" --set continuum.writer.witnessURL=https://w.test --set continuum.writer.sovereignFQDN=t1.sov.test > "$TMP/lease.yaml"
SPC='select(.kind == "SecretProviderClass" and .metadata.name == "continuum-witness")'
yq -e "$SPC | select(.spec.provider == \"openbao\" and .spec.parameters.roleName == \"workload\" and .spec.parameters.audience == \"openbao\" and (.spec | has(\"secretObjects\") | not))" "$TMP/lease.yaml" > /dev/null || fail "no SecretProviderClass continuum-witness of provider openbao, role workload, audience openbao and without secretObjects"
yq -e "$SPC | .spec.parameters.objects | from_yaml | .[] | select(.objectName == \"bearer\" and .secretPath == \"mounted/data/catalyst-system/sa/continuum-controller/witness-bearer/e1\" and .secretKey == \"bearer\")" "$TMP/lease.yaml" > /dev/null || fail "the SecretProviderClass does not mount the key bearer of mounted/data/catalyst-system/sa/continuum-controller/witness-bearer/e1 as the file bearer"
DEP='select(.kind == "Deployment") | .spec.template.spec'
yq -e "$DEP | .volumes[] | select(.name == \"witness\" and .csi.driver == \"secrets-store.csi.k8s.io\" and .csi.readOnly == true and .csi.volumeAttributes.secretProviderClass == \"continuum-witness\")" "$TMP/lease.yaml" > /dev/null || fail "the volume witness is not the read-only CSI volume of the SecretProviderClass continuum-witness"
yq -e "$DEP | .containers[0].volumeMounts[] | select(.name == \"witness\" and .mountPath == \"/var/run/continuum/witness\" and .readOnly == true)" "$TMP/lease.yaml" > /dev/null || fail "the controller does not mount the volume witness read-only at /var/run/continuum/witness"
yq -e "$DEP | .containers[0].env[] | select(.name == \"WITNESS_BEARER_PATH\" and .value == \"/var/run/continuum/witness/bearer\")" "$TMP/lease.yaml" > /dev/null || fail "WITNESS_BEARER_PATH is not the mounted file /var/run/continuum/witness/bearer"
[ "$(yq ea '[select(.kind == "Secret")] | length' "$TMP/lease.yaml")" = 0 ] || fail "the chart renders a Secret"
[ "$(yq ea "[$DEP | .volumes[] | select(has(\"secret\")) | .name] | join(\",\")" "$TMP/lease.yaml")" = git-token ] || fail "the controller has a volume of kind secret besides the Gitea token of case 6"
[ "$(yq ea "[$DEP | .containers[].env[] | select(.valueFrom.secretKeyRef != null and ((.name | test(\"WITNESS|BEARER\")) or .valueFrom.secretKeyRef.name == \"continuum-witness\" or .valueFrom.secretKeyRef.key == \"bearer\"))] | length" "$TMP/lease.yaml")" = 0 ] || fail "a secretKeyRef holds the witness bearer"
helm template continuum . --namespace dr "${ON[@]}" --set continuum.writer.witnessURL=https://w.test --set continuum.writer.sovereignFQDN=t1.sov.test --set continuum.writer.witnessBearer.secretPath=mounted/data/dr/sa/continuum-controller/witness-bearer/e2 > "$TMP/lease-dr.yaml"
yq -e "$SPC | select(.metadata.namespace == \"dr\") | .spec.parameters.objects | from_yaml | .[] | select(.secretPath == \"mounted/data/dr/sa/continuum-controller/witness-bearer/e2\")" "$TMP/lease-dr.yaml" > /dev/null || fail "continuum.writer.witnessBearer.secretPath and the namespace are not followed"

echo "[function-test] Case 6: the Gitea token is a file of the optional Secret, so a token written after the start is used without a restart"
# A follower region gets the Secret only after the controller runs there, and Reloader
# restarts nothing for a Secret that is created (reloadOnCreate false). A variable read
# once at start stayed empty for good (core/controllers/continuum/cmd/main.go, gitToken).
[ "$(yq ea "[$DEP | .containers[].env[] | select(.valueFrom.secretKeyRef != null)] | length" "$TMP/on.yaml")" = 0 ] || fail "a variable of the controller is read from a Secret at start"
yq -e "$DEP | .containers[0].env[] | select(.name == \"GITEA_TOKEN_FILE\" and .value == \"/var/run/continuum/git/token\")" "$TMP/on.yaml" > /dev/null || fail "GITEA_TOKEN_FILE is not /var/run/continuum/git/token"
yq -e "$DEP | .containers[0].volumeMounts[] | select(.name == \"git-token\" and .mountPath == \"/var/run/continuum/git\" and .readOnly == true and (has(\"subPath\") | not))" "$TMP/on.yaml" > /dev/null || fail "the controller does not mount the volume git-token read-only and whole (a subPath is never updated)"
yq -e "$DEP | .volumes[] | select(.name == \"git-token\" and .secret.secretName == \"catalyst-gitea-token\" and .secret.optional == true and (.secret.items | length) == 1 and .secret.items[0].key == \"continuum-token\" and .secret.items[0].path == \"token\")" "$TMP/on.yaml" > /dev/null || fail "the volume git-token is not the key continuum-token alone of the optional Secret catalyst-gitea-token: Continuum's own token, not the control plane's"
helm template continuum . --namespace catalyst-system "${ON[@]}" --set continuum.git.tokenSecret.name=other-token > "$TMP/token.yaml"
yq -e "$DEP | .volumes[] | select(.name == \"git-token\" and .secret.secretName == \"other-token\")" "$TMP/token.yaml" > /dev/null || fail "the volume git-token does not follow continuum.git.tokenSecret.name"

echo "[function-test] Case 7: the writer region reads its own token, every other region the copy of the writer's, whichever region the chart is told is the writer"
# The platform chart keeps any catalyst-gitea-token it finds and mints only without one,
# and a Git server refuses another region's token: the two must never share a name.
A=xx-one-rtz-prod B=xx-two-rtz-prod
for c in "$A $A catalyst-gitea-token" "$A $B continuum-writer-gitea-token" "$B $B catalyst-gitea-token" "$B $A continuum-writer-gitea-token"; do
  read -r writer own want <<< "$c"
  helm template continuum . --namespace catalyst-system --set continuum.enabled=true --set "continuum.region=$own" --set "continuum.git.writerRegionID=$writer" > "$TMP/role.yaml"
  got="$(yq ea "[$DEP | .volumes[] | select(.name == \"git-token\" and .secret.optional == true and (.secret.items | length) == 1 and .secret.items[0].key == \"continuum-token\") | .secret.secretName] | join(\",\")" "$TMP/role.yaml")"
  [ "$got" = "$want" ] || fail "writer $writer, own region $own: the token comes from the Secret '$got', want $want"
done
echo "function-test-render: all cases passed"
