#!/usr/bin/env bash
# The instance of a product (ADR-0041), rendered with exactly the values that
# the Blueprint's spec.manifests.values holds, as an installation from the
# catalog renders it:
#
#   1. one server with a volume, no JetStream controller, no stream of the
#      platform, no Secret object;
#   2. authentication on, the credential mounted from the path that the birth
#      Job writes, for the server and for the function test;
#   3. port 4222 alone, on a ClusterIP Service, admitted from Pods of the same
#      namespace alone;
#   4. three servers as an option, and no other number;
#   5. no render without a usable source for the credential;
#   6. the function test signs in, and fails when a client without the
#      credential is served or fails for another reason than the refusal.
#
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>`.
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
CHECK="$(cd "$CHART_DIR/../../.." && pwd)/scripts/check-function-test.py"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }

cd "$CHART_DIR"
if [ ! -d charts ] || [ -z "$(ls -A charts 2>/dev/null)" ]; then
  helm dependency build >/dev/null
fi

yq '.spec.manifests.values' ../blueprint.yaml > "$TMP/card.yaml"
[ "$(yq 'tag' "$TMP/card.yaml")" = "!!map" ] || fail "the Blueprint holds no spec.manifests.values"

# render <file> <helm flags>...: release `shop` in namespace `acme`, with the card's values.
render() { local out=$1; shift; helm template shop . --namespace acme --values "$TMP/card.yaml" "$@" > "$out"; }
json() { yq ea -o=json '[select(. != null)]' "$1" > "$1.json"; }
# holds <render> <what> <jq condition over the list of objects>
holds() {
  jq -e "def one(k; n): [.[] | select(.kind == k and .metadata.name == n)] | if length == 1 then .[0] else error(\"\(length) \(k) \(n)\") end; $3" \
    "$1.json" > "$TMP/jq.out" 2>&1 || fail "$2 ($(tail -n 1 "$TMP/jq.out"))"
}

echo "[product] Case 1: the card's own values"
render "$TMP/one.yaml"
json "$TMP/one.yaml"
one="$TMP/one.yaml"
holds "$one" "the kinds are not those of a product's instance" \
  '([.[].kind] | unique) == ["ConfigMap","Job","NetworkPolicy","PodDisruptionBudget","SecretProviderClass","Service","ServiceAccount","StatefulSet"]'
holds "$one" "more than one workload stays up" '[.[] | select(.kind == "StatefulSet" or .kind == "Deployment" or .kind == "DaemonSet")] | length == 1'
holds "$one" "not one server" 'one("StatefulSet"; "shop-nats").spec.replicas == 1'
holds "$one" "the volume is not 10Gi" \
  'one("StatefulSet"; "shop-nats").spec.volumeClaimTemplates | length == 1 and .[0].spec.resources.requests.storage == "10Gi"'
holds "$one" "an object lies outside the namespace of the release" 'all(.[]; .metadata.namespace == "acme")'

echo "[product] Case 2: the server version is the platform's"
image="$(yq '.nats.container.image | .registry + "/" + .repository + ":" + .tag' values.yaml)"
holds "$one" "the server does not run $image" "one(\"StatefulSet\"; \"shop-nats\").spec.template.spec.containers | length == 1 and .[0].image == \"$image\""

echo "[product] Case 3: authentication and the credential"
holds "$one" "the configuration has no user with the mounted password" \
  'one("ConfigMap"; "shop-nats-config").data["nats.conf"] | test("authorization [{]\\s+user: product\\s+password: [$]NATS_PASSWORD\\s+[}]")'
holds "$one" "the class does not mount one file from the store" \
  'one("SecretProviderClass"; "shop-nats-client").spec | .provider == "openbao" and (has("secretObjects") | not)
   and (.parameters.objects | test("^- objectName: password\n  secretPath: mounted/data/acme/shared/shop-nats-client/e1\n  secretKey: password\n?$"))'
holds "$one" "the birth Job does not write the path that the class reads" \
  '[.[] | select(.kind == "ConfigMap") | .data // {} | .[] | select(test("(^|\n)(mounted/)?(data/)?acme/shared/shop-nats-client/e1 32 0 - self"))] | length == 1'
holds "$one" "the server and the function test do not mount the class" \
  '[one("StatefulSet"; "shop-nats"), one("Job"; "shop-function-test")]
   | all(.[]; [.spec.template.spec.volumes[] | .csi | objects | select(.driver == "secrets-store.csi.k8s.io") | .volumeAttributes.secretProviderClass] == ["shop-nats-client"])'
holds "$one" "the server does not read the mounted file at its start" \
  'one("StatefulSet"; "shop-nats").spec.template.spec.containers[0] | (.args[0] | contains("NATS_PASSWORD=password")) and any(.volumeMounts[]; .name == "credential" and .mountPath == "/var/run/secrets/openova")'

echo "[product] Case 4: who reaches it"
holds "$one" "the client Service is not ClusterIP with port 4222 alone" \
  'one("Service"; "shop-nats").spec | .type == "ClusterIP" and [.ports[].port] == [4222]'
holds "$one" "a Service is not ClusterIP or has another port than 4222" \
  'all(.[] | select(.kind == "Service"); .spec.type == "ClusterIP" and [.spec.ports[].port] == [4222])'
holds "$one" "the policy does not admit port 4222 from the own namespace alone" \
  'one("NetworkPolicy"; "shop-nats").spec | .policyTypes == ["Ingress"]
   and .ingress == [{"from": [{"podSelector": {}}], "ports": [{"protocol": "TCP", "port": 4222}]}]'
holds "$one" "the policy or a Service does not select the server, or selects the test" \
  '[one("NetworkPolicy"; "shop-nats").spec.podSelector.matchLabels, one("Service"; "shop-nats").spec.selector, one("PodDisruptionBudget"; "shop-nats").spec.selector.matchLabels] as $s
   | one("StatefulSet"; "shop-nats").spec.template.metadata.labels as $l | one("Job"; "shop-function-test").spec.template.metadata.labels as $t
   | all($s[]; . as $m | (all($m | to_entries[]; $l[.key] == .value)) and (all($m | to_entries[]; $t[.key] == .value) | not))'

echo "[product] Case 5: a raised epoch replaces the server"
render "$TMP/epoch.yaml" --set generatedSecrets.nats-client.epoch=2
json "$TMP/epoch.yaml"
holds "$TMP/epoch.yaml" "the Pod template does not follow the epoch" \
  'one("StatefulSet"; "shop-nats").spec.template.metadata.annotations["catalyst.openova.io/credential"] == "mounted/data/acme/shared/shop-nats-client/e2"'

echo "[product] Case 6: three servers"
render "$TMP/three.yaml" --set productInstance.servers=3 --set productInstance.storage.size=20Gi
json "$TMP/three.yaml"
three="$TMP/three.yaml"
holds "$three" "not three servers of 20Gi" \
  'one("StatefulSet"; "shop-nats").spec | .replicas == 3 and .volumeClaimTemplates[0].spec.resources.requests.storage == "20Gi"'
holds "$three" "the cluster has no authentication of its own" \
  'one("ConfigMap"; "shop-nats-config").data["nats.conf"] | test("cluster [{][^{]+authorization [{]\\s+user: route\\s+password: [$]ROUTE_PASSWORD") and contains("routes: $NATS_ROUTES")'
holds "$three" "the route credential is not one of the servers alone" \
  '(one("SecretProviderClass"; "shop-nats-server").spec.parameters.objects | contains("secretPath: mounted/data/acme/shared/shop-nats-client/e1") and contains("secretPath: mounted/data/acme/sa/shop-nats-server/shop-nats-routes/e1"))
   and (one("SecretProviderClass"; "shop-nats-client").spec.parameters.objects | contains("routes") | not)
   and (one("StatefulSet"; "shop-nats").spec.template.spec | .serviceAccountName == "shop-nats-server" and any(.volumes[]; .csi.volumeAttributes.secretProviderClass == "shop-nats-server"))
   and one("ServiceAccount"; "shop-nats-server").metadata.namespace == "acme"'
holds "$three" "the birth Job does not write the path of the route credential" \
  '[.[] | select(.kind == "ConfigMap") | .data // {} | .[] | select(test("(^|\n)(mounted/)?(data/)?acme/sa/shop-nats-server/shop-nats-routes/e1 32 0 - self"))] | length == 1'
render "$TMP/three-epoch.yaml" --set productInstance.servers=3 --set generatedSecrets.nats-client.epoch=2
json "$TMP/three-epoch.yaml"
holds "$TMP/three-epoch.yaml" "a new client credential also replaces the route credential, so a restarted server cannot join the others" \
  'one("StatefulSet"; "shop-nats").spec.template.metadata.annotations | .["catalyst.openova.io/credential"] == "mounted/data/acme/shared/shop-nats-client/e2"
   and .["catalyst.openova.io/route-credential"] == "mounted/data/acme/sa/shop-nats-server/shop-nats-routes/e1"'
holds "$three" "the servers do not name each other" \
  'one("StatefulSet"; "shop-nats").spec.template.spec.containers[0].args[0] | [scan("@shop-nats-[0-9][.]shop-nats-headless[.]acme[.]svc[.]cluster[.]local:6222")] | unique | length == 3'
holds "$three" "port 6222 is not admitted from the servers alone" \
  'one("StatefulSet"; "shop-nats").spec.selector.matchLabels as $own | one("NetworkPolicy"; "shop-nats").spec.ingress
   == [{"from": [{"podSelector": {}}], "ports": [{"protocol": "TCP", "port": 4222}]},
       {"from": [{"podSelector": {"matchLabels": $own}}], "ports": [{"protocol": "TCP", "port": 6222}]}]'
holds "$three" "the function test does not write a stream of three replicas" 'one("Job"; "shop-function-test").spec.template.spec.containers[0].args[0] | contains("--storage file --replicas 3 ")'

echo "[product] Case 7: another registry"
render "$TMP/registry.yaml" --set global.imageRegistry=registry.example.test
json "$TMP/registry.yaml"
holds "$TMP/registry.yaml" "an image of the server or of the test is not read from global.imageRegistry" \
  '[one("StatefulSet"; "shop-nats"), one("Job"; "shop-function-test")] | all(.[].spec.template.spec.containers[]; .image | startswith("registry.example.test/proxy-dockerhub/"))'

echo "[product] Case 8: what does not render"
# refused <what> <words of the message> <helm flags>...
refused() {
  local what=$1 words=$2
  shift 2
  if helm template shop . --namespace acme "$@" > "$TMP/refused.out" 2> "$TMP/refused.err"; then fail "$what renders"; fi
  grep -q -F -- "$words" "$TMP/refused.err" || fail "$what: the message does not say '$words': $(cat "$TMP/refused.err")"
}
none="has no source for its credential: set generatedSecrets.nats-client"
refused "an instance without a credential source" "$none" --set platformInstance=false
yq '.generatedSecrets = {}' "$TMP/card.yaml" > "$TMP/none.yaml"
refused "the card's values without the credential source" "$none" --values "$TMP/none.yaml"
refused "a credential that is a Secret object" "delivery: mounted" --values "$TMP/card.yaml" --set generatedSecrets.nats-client.delivery=synced
refused "a credential of one service account" "scope: shared" --values "$TMP/card.yaml" --set generatedSecrets.nats-client.scope=sa
refused "a credential that starts empty" "no placeholder" --values "$TMP/card.yaml" --set generatedSecrets.nats-client.placeholder=true
refused "two servers" "must be 1 or 3" --values "$TMP/card.yaml" --set productInstance.servers=2
refused "a form that is no boolean" "must be true or false" --values "$TMP/card.yaml" --set-string platformInstance=false

echo "[product] Case 9: the function test against stand-ins"
python3 "$CHECK" --chart bp-nats-jetstream --release shop < "$one"
jq -r '.[] | select(.kind == "Job" and .metadata.name == "shop-function-test") | .spec.template.spec.containers[0].args[0]' "$one.json" \
  | sed -e "s#/tmp/#$TMP/run/#g" -e "s#/etc/function-test/credential/#$TMP/etc/#g" > "$TMP/test.sh"
mkdir -p "$TMP/bin" "$TMP/etc"
printf 'a-mounted-credential' > "$TMP/etc/password"
printf '#!/bin/sh\nexit 0\n' > "$TMP/bin/sleep"
cat > "$TMP/bin/nats" <<'EOF'
#!/bin/sh
# A server with one user. $OPEN is what it does with a client that brings no credential.
echo "$*" >> "$LOG"
if [ "${NATS_USER:-}:${NATS_PASSWORD:-}" != "product:a-mounted-credential" ]; then
  case "$OPEN" in
    refuse) echo "nats: error: nats: Authorization Violation"; exit 1 ;;
    down) echo "nats: error: nats: no servers available for connection"; exit 1 ;;
  esac
fi
shift 2
case "$1 $2" in
  "stream add") echo "Stream $3 was created" ;;
  "stream rm") echo "deleted" ;;
  "consumer add") echo "Consumer reader was created" ;;
  "consumer next") cat "$LOG.msg" ;;
  "request "*) printf '%s' "$3" > "$LOG.msg"; echo "{\"stream\":\"FUNCTION_TEST_${2#function-test.}\",\"seq\":1}" ;;
esac
EOF
chmod +x "$TMP/bin/nats" "$TMP/bin/sleep"
# runs <refuse|serve|down> <first words of the last line>
runs() {
  local rc=0 last
  rm -rf "$TMP/run"
  mkdir -p "$TMP/run"
  : > "$TMP/calls"
  env PATH="$TMP/bin:$PATH" LOG="$TMP/calls" OPEN="$1" NATS_URL=nats://shop-nats:4222 bash "$TMP/test.sh" > "$TMP/run.out" 2>&1 || rc=$?
  last="$(tail -n 1 "$TMP/run.out")"
  case "$rc:$last" in
    0:"FUNCTION-TEST pass "* | [1-9]*:"FUNCTION-TEST fail "*) ;;
    *) fail "the function test ($1) ended with $rc: $last" ;;
  esac
  case "$last" in *"$2"*) ;; *) fail "the function test ($1) says '$last', not '$2'" ;; esac
  ! grep -q -F "a-mounted-credential" "$TMP/calls" "$TMP/run.out" || fail "the function test ($1) shows the credential on a command line or in its log"
  grep -q "stream rm" "$TMP/calls" || fail "the function test ($1) leaves its stream"
}
runs refuse "FUNCTION-TEST pass bp-nats-jetstream"
runs serve "a client without the credential was served"
runs down "a client without the credential was not refused by the server"

echo "PASS: the instance of a product"
