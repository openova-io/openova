#!/usr/bin/env bash
# bp-ping chart test: bash <chart dir>/tests/payments.sh [<chart dir>]
# Who is signed in, the way between wallet and the payment gateway (wallet.merchants, ping.payments), claim
# links, and what an update meets. Needs helm, yq, jq.
#
# R  The pod of the cache: no update changes it before the images on offer survive that.
# O  Off while no merchant is named: no token, no rule, no Service, and wallet and the gateway as before.
# T  Tokens: who holds one, for whom, and for ten minutes each. One for the API of the cluster have only those
#    that check a token of others. No account gets a right.
# N  Port 8081: a Service of its own, no route, open for wallet's pod and closed for every other one. The
#    API of the cluster opens for the pods that check a token, and for nothing else.
# S  What both programs are told, and that each word means the same at both sides.
# L  The two lists: written separately, compared, and the shop and the field named when they differ.
# V  The values: what the schema refuses.
# E  Claim links: who is told what with each word of claimLinks, and that none opens without an escrow.
# B  The lowest build of the app that may move money: needed on the main network.
# J  The scheduled jobs: what their logs hold.
# G  The gate of the back office: the id of its sign-in client. The rest of it is tested in the catalog.
# K  The classes of the credentials: kept by an update, and for one update under their old names too.
# H  The cache: its data stay, its password is on no command line and in no log, and an open server or one
#    that hangs is not healthy. The start and the probes run here over stand-ins for the two programs.
# A  Who is signed in: auth alone has the seeds, seven services check with its public keys, and nobody else can
#    answer in its place. user and wallet know auth by a token of its account.
# C  The Pods of `helm test`, whose scripts run here with answers of our choice.
set -euo pipefail
CHART=$(cd "${1:-$(dirname "$0")/..}" && pwd)
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
FAIL=0
is() { if [ "$2" = "$3" ]; then echo "  PASS  $1"; else echo "  FAIL  $1"; echo "        got:  $2"; echo "        want: $3"; FAIL=1; fi; }
ok() { if "${@:2}"; then echo "  PASS  $1"; else echo "  FAIL  $1"; FAIL=1; fi; }
if ! ls "$CHART"/charts/*.tgz "$CHART"/charts/*/Chart.yaml >/dev/null 2>&1; then
  had_lock=0; [ ! -e "$CHART/Chart.lock" ] || had_lock=1
  helm dependency build "$CHART" >/dev/null
  [ "$had_lock" = 1 ] || rm -f "$CHART/Chart.lock"
fi

# Everything is an example: the image tags are invented and no address below has an owner.
yq -o=json '.' "$CHART/values.yaml" >"$TMP/values.json"
IMAGE='{"tag":"0.0.0-test","digest":"sha256:0000000000000000000000000000000000000000000000000000000000000000"}'
jq --argjson image "$IMAGE" '{global: {imageRegistry: "registry.example.com"}, cache: {install: true}, secretsBirth: {enabled: true},
  services: (.services | map_values({image: $image})),
  bindings: ([("ledger", "transfer", "usersvc") | {(.): {capability: "postgres", contract: "v1", path: "mounted/data/default/shared/binding-\(.)/e1", mountPath: "/bindings/\(.)"}}] | add),
  openova: {endpoints: [{name: "app", hostname: "ping.acme.example.com"}]}}' "$TMP/values.json" >"$TMP/base.json"
BOOKS=11111111111111111111111111111111 FILMS=11111111111111111111111111111112 THIRD=11111111111111111111111111111113 FOURTH=11111111111111111111111111111114
cat >"$TMP/gateway.yaml" <<YAML
merchant:
  enabled: true
  image: {repository: ghcr.io/openova-io/openova/ping-merchant-service, tag: 0.0.0-test, digest: "sha256:0000000000000000000000000000000000000000000000000000000000000000"}
  host: ping-pay.acme.example.com
  database: {ownerPath: mounted/data/default/shared/binding-pay/e1, servicePath: mounted/data/default/shared/binding-pay-service/e2, serviceRole: pay_service_0a1b2c3d}
YAML
cat >"$TMP/shops.yaml" <<YAML
merchant:
  shops:
    acme-books: &shop
      enabled: true
      name: Acme Books
      nameAr: أكمي
      contact: help@books.example.com
      wallet: "$BOOKS"
      walletSince: "2026-12-24T00:00:00Z"
      returnDomains: [books.example.com]
      eventUrl: https://books.example.com/hooks/ping
      methods: [ping, card]
      maxPaymentMinor: {USD: 19900, OMR: 7600, GRID: 500000}
    acme-films:
      <<: *shop
      enabled: false
      name: Acme Films
      wallet: "$FILMS"
YAML
cat >"$TMP/list.yaml" <<YAML
wallet:
  merchants:
    acme-books: {name: Acme Books, nameAr: أكمي, wallets: ["$BOOKS"], formerWallets: ["$THIRD"], coins: [USDC, GRID]}
    acme-films: {name: Acme Films, nameAr: أكمي, wallets: ["$FILMS"], coins: [USDC, GRID]}
YAML
# The kinds of a cluster, as an install knows them. A render without them knows none.
CILIUM=(--api-versions cilium.io/v2 --api-versions apps/v1/Deployment)
BASE=(-f "$TMP/base.json" "${CILIUM[@]}")
PAY=("${BASE[@]}" -f "$TMP/gateway.yaml" -f "$TMP/shops.yaml" -f "$TMP/list.yaml")

# render <name> <helm flags>: the objects as one JSON list in $OUT/<name>.json
OUT=$TMP/renders; mkdir "$OUT"
render() {
  local n=$1; shift
  helm template ping "$CHART" "$@" >"$OUT/$n.yaml"
  yq ea -o=json -I=0 '[select(. != null)]' "$OUT/$n.yaml" >"$OUT/$n.json"
}
# j <name> <jq program>
j() { jq -r "$WORDS $2" "$OUT/$1.json"; }
WORDS='
def one($k; $n): [.[] | select(.kind == $k and .metadata.name == $n)][0];
def pod: .spec.jobTemplate.spec.template.spec // .spec.template.spec // .spec;
def runs: .[] | select(.kind | IN("Deployment", "StatefulSet", "DaemonSet", "Job", "CronJob", "Pod"));
def tokens: [pod.volumes[]?.projected.sources[]?.serviceAccountToken | select(.)];
def env($n): [pod.containers[].env[]? | select(.name == $n) | .value][0];
def labels: (.spec.jobTemplate.spec.template // .spec.template // .).metadata.labels // {};
def classes: pod.volumes[]?.csi.volumeAttributes.secretProviderClass | select(.);
# reads: by the name of a class, the paths in OpenBao that it asks for
def reads: [.[] | select(.kind == "SecretProviderClass") | {(.metadata.name): [.spec.parameters.objects | scan("secretPath: \"([^\"]+)\"") | .[0]]}] | add;
def names: sort | join(" ");
def policy: .[] | select(.kind | IN("NetworkPolicy", "CiliumNetworkPolicy"));
'
# refused <message> <helm flags>
refused() {
  local msg=$1; shift
  if helm template ping "$CHART" "$@" >/dev/null 2>"$TMP/err"; then echo "  FAIL  passed: $msg"; FAIL=1
  elif grep -q -F -- "$msg" "$TMP/err"; then echo "  PASS  refused: $msg"
  else echo "  FAIL  not '$msg': $(head -c 700 "$TMP/err")"; FAIL=1; fi
}
SCHEMA="don't meet the specifications of the schema"

echo "R  the cache"
# Every change of this pod replaces the cache, and an image that does not find a cache again stays down or
# goes silent until somebody starts it anew. So a change is red here until somebody has written into this
# list which images are on offer and why they survive it. Only then the new sums go in, each beside its old one.
#   0.1.0   the pod of the first entry of the catalog. Images of transfer and wallet from before Ping's commit
#           ac7e86f2 do NOT survive a change: they give a cache up for good after 1.2 seconds. Those that
#           contain it try again for ever. The trial versions from before the catalog have another pod, so
#           the step from one of them to this chart needs such images too.
#   the version after   the liveness probe asks a question, because a server that hangs keeps its port open
#           (0.1.0: 408ca08db8fd0815). Only for images that contain ac7e86f2.
CACHE=dd6b9bcdb602da62
render none "${BASE[@]}"
is "R1 its pod is the one that this list names. Another one? Read the list above this line" "$(j none 'one("Deployment"; "ping-valkey").spec.template' | jq -cS . | sha256sum | cut -c1-16)" "$CACHE"

echo "O  off"
render gateway "${BASE[@]}" -f "$TMP/gateway.yaml"
render pay "${PAY[@]}"
# holders <render>: every pod that holds a token, and for whom. Only OpenBao takes that of the Job.
holders() { j "$1" '[runs | select(tokens | length > 0) | (.metadata.name | sub("-[0-9a-f]{8,10}$"; "")) + ": " + (tokens | map(.audience // "the API") | names)] | sort | .[]'; }
SIGN_IN='ping-auth: user wallet
ping-secrets-birth: openbao
ping-user: the API
ping-wallet: the API'
is "O1 without a merchant no pod has a token but for the sign-in, with the gateway off or on" "$(holders none)
$(holders gateway)" "$SIGN_IN
$SIGN_IN"
is "O1 and nothing opens port 8081" "$(j gateway '[.[] | select(.kind != "Deployment") | select(tostring | test("8081"))] | length')" 0
is "O2 the gateway changes nothing at wallet as long as no merchant is named" "$(j gateway '[one("Deployment"; "ping-wallet"), one("NetworkPolicy"; "ping-wallet")] | tostring')" "$(j none '[one("Deployment"; "ping-wallet"), one("NetworkPolicy"; "ping-wallet")] | tostring')"
is "O3 what a named merchant adds" "$(jq -rn --slurpfile a "$OUT/gateway.json" --slurpfile b "$OUT/pay.json" '[$a[0][] | .kind + "/" + .metadata.name] as $old | [$b[0][] | .kind + "/" + .metadata.name | select(test("secrets-birth|SecretProviderClass|merchant-internet$") | not) | select(IN($old[]) | not)] | sort | .[]')" "CiliumNetworkPolicy/ping-merchant-internal-deny
ConfigMap/ping-wallet-merchants
NetworkPolicy/ping-merchant-internal
Service/ping-merchant-internal"
is "O3 and what it changes of the objects that were there" "$(jq -rn --slurpfile a "$OUT/gateway.json" --slurpfile b "$OUT/pay.json" '($a[0] | map({(.kind + "/" + .metadata.name): .}) | add) as $old | [$b[0][] | (.kind + "/" + .metadata.name) as $n | select($old[$n] and $old[$n] != .) | $n] | sort | .[]')" "CiliumNetworkPolicy/ping-cluster-keys
ConfigMap/ping-merchant
Deployment/ping-merchant
Deployment/ping-wallet
NetworkPolicy/ping-wallet"
render listed "${BASE[@]}" -f "$TMP/list.yaml"
is "O4 with the gateway off wallet still knows whose wallets it protects, and has no way to anybody" "$(j listed 'one("Deployment"; "ping-wallet") | [env("MERCHANT_LIST_PATH"), env("MERCHANT_SERVICE_URL"), env("MERCHANT_SERVICE_ACCOUNT")] | tostring') $(j listed '[.[] | select(tostring | test("8081"))] | length')
$(holders listed)" '["/etc/merchants/merchants.json",null,null] 0
'"$SIGN_IN"
render nowallet "${PAY[@]}" --set services.wallet.enabled=false
is "O5 without wallet no way opens for the gateway either" "$(holders nowallet) $(j nowallet '[policy | select(tostring | test("8081")) | .metadata.name] | names')" "${SIGN_IN%
*} "
render before "${PAY[@]}" --set merchant.payInApp=false,networkPolicy.testTarget=db-rw:5432,merchant.testShop=acme-books,functionTest.enabled=true
is "O6 with images that cannot pay from the app no way opens, and no Pod of helm test asks for one" "$(holders before | grep -v function-test)
$(j before '[.[] | select(.kind != "Deployment") | select(tostring | test("8081")) | .metadata.name] | names'); $(j before '[.[] | select(.kind == "Pod") | .metadata.name] | names')" "$SIGN_IN
; ping-alone-test ping-fence-test ping-function-test ping-merchant-test"

echo "T  tokens"
render tested "${PAY[@]}" --set networkPolicy.testTarget=db-rw:5432,merchant.testShop=acme-books,functionTest.enabled=true --set jobs.items.grid-scan.enabled=true
is "T1 the audiences of every pod that holds a token, those of helm test too" "$(holders tested)" "ping-auth: user wallet
ping-function-test: user
ping-merchant-way-test: ping-nobody the API
ping-merchant: the API wallet
ping-secrets-birth: openbao
ping-user: the API
ping-wallet-way-test: ping-nobody the API
ping-wallet: ping-merchant the API"
is "T2 each for ten minutes" "$(j tested '[runs | tokens[] | select(.audience != "openbao") | .expirationSeconds] | unique | tostring')" "[600]"
is "T3 no account and no pod mounts one by itself" "$(j tested '[(.[] | select(.kind == "ServiceAccount")), (runs | pod) | .automountServiceAccountToken] | unique | tostring')" "[false]"
is "T4 no account of the release gets a right in the cluster" "$(j tested '[.[] | select(.kind | test("Role"))] | length')" 0
is "T5 wallet keeps the account under which its credentials lie, the gateway its own" "$(j pay '[one("Deployment"; "ping-wallet", "ping-merchant") | pod.serviceAccountName] | join(" ")')" "ping ping-merchant"
is "T6 the step that makes the tables gets no token" "$(j pay '[one("Deployment"; "ping-merchant") | pod.initContainers[].volumeMounts[].name] | names')" "list owner"

echo "N  the network"
INTERNAL='one("Service"; "ping-merchant-internal")'
is "N1 the port has a Service inside the cluster, to the pods of the gateway" "$(j pay "$INTERNAL | [.spec.type, .spec.ports, .spec.selector] | tostring")" '["ClusterIP",[{"name":"internal","port":8081,"targetPort":"internal","protocol":"TCP"}],{"app.kubernetes.io/name":"bp-ping","app.kubernetes.io/instance":"ping","app.kubernetes.io/component":"merchant"}]'
is "N1 the Service for shops does not name it" "$(j pay 'one("Service"; "ping-merchant").spec.ports | tostring')" '[{"name":"http","port":80,"targetPort":"http","protocol":"TCP"}]'
is "N2 no route leads to it, and to wallet only the path of the app" "$(j pay '[.[] | select(.kind == "HTTPRoute") | .spec.rules[] | select(.backendRefs[].name | test("internal|wallet")) | (.matches[].path | .type + " " + .value) + " " + .backendRefs[].name] | unique | join("; ")')" "PathPrefix /wallet ping-wallet"
is "N3 a rule opens it for the pods of wallet alone" "$(j pay '[policy | . as $p | .spec.ingress[]? | select(tostring | test("8081")) | $p.metadata.name + " " + ($p.spec.podSelector.matchLabels["app.kubernetes.io/component"]) + " " + tostring] | .[]')" 'ping-merchant-internal merchant {"from":[{"podSelector":{"matchLabels":{"app.kubernetes.io/name":"bp-ping","app.kubernetes.io/instance":"ping","app.kubernetes.io/component":"wallet"}}}],"ports":[{"protocol":"TCP","port":8081}]}'
is "N4 a deny closes it for every other pod, whatever else admits the pods of the namespace" "$(j pay 'one("CiliumNetworkPolicy"; "ping-merchant-internal-deny").spec | tostring')" '{"endpointSelector":{"matchLabels":{"app.kubernetes.io/name":"bp-ping","app.kubernetes.io/instance":"ping","app.kubernetes.io/component":"merchant"}},"enableDefaultDeny":{"ingress":false,"egress":false},"ingressDeny":[{"fromEndpoints":[{"matchExpressions":[{"key":"k8s:io.kubernetes.pod.namespace","operator":"Exists"},{"key":"io.cilium.k8s.policy.cluster","operator":"Exists"},{"key":"k8s:app.kubernetes.io/component","operator":"NotIn","values":["wallet"]}]}],"toPorts":[{"ports":[{"port":"8081","protocol":"TCP"}]}]}]}'
is "N4 and the pods of others stay closed out by the rule of the release" "$(j pay 'one("CiliumNetworkPolicy"; "ping-fence-deny").spec.ingressDeny | tostring | test("NotIn.*ping")')" true
is "N5 the gateway may ask wallet" "$(j gateway '[one("NetworkPolicy"; "ping-wallet").spec.ingress[].from[].podSelector.matchExpressions[].values[]] | names') -> $(j pay '[one("NetworkPolicy"; "ping-wallet").spec.ingress[].from[].podSelector.matchExpressions[].values[]] | names')" "auth notify -> auth merchant notify"
# opened <render>: the rules that open the API of the cluster, and for whom
opened() { j "$1" '[policy | . as $p | .spec.egress[]? | select(.toEntities) | $p.metadata.name + " " + ($p.spec.endpointSelector | tostring) + " " + tostring] | .[]'; }
is "N6 the API of the cluster opens for the pods that check a token, by one rule" "$(opened pay)" 'ping-cluster-keys {"matchLabels":{"app.kubernetes.io/name":"bp-ping","app.kubernetes.io/instance":"ping"},"matchExpressions":[{"key":"app.kubernetes.io/component","operator":"In","values":["merchant","user","wallet"]}]} {"toEntities":["kube-apiserver"],"toPorts":[{"ports":[{"port":"443","protocol":"TCP"},{"port":"6443","protocol":"TCP"}]}]}'
is "N6 and without a merchant not for the gateway" "$(opened gateway)" "$(opened pay | sed 's/"merchant",//')"
is "N7 no Service has a port at the nodes" "$(j tested '[.[] | select(.kind == "Service") | select(.spec.type != "ClusterIP" or (.spec.ports | any(has("nodePort"))))] | length')" 0
is "N8 no pod asks for more than 500m, all its containers together" "$(j tested 'def m: tostring | if endswith("m") then rtrimstr("m") | tonumber else tonumber * 1000 end; [runs | . as $o | (pod | [([.containers[].resources.requests.cpu | m] | add), ([.initContainers[]?.resources.requests.cpu | m] | max // 0)] | max) as $sum | select($sum > 500) | $o.metadata.name + " " + ($sum | tostring)] | names')" ""

echo "S  the settings"
w() { j pay "one(\"Deployment\"; \"ping-wallet\") | env(\"$1\")"; }
m() { j pay "one(\"Deployment\"; \"ping-merchant\") | env(\"$1\")"; }
VAULT_PROGRAM=$(jq -r .solana.networks.devnet.EARN_VAULT_PROGRAM_ID "$TMP/values.json") SHARES=$(jq -r .solana.networks.devnet.V_USDC_MINT "$TMP/values.json")
is "S1 wallet finds the gateway at the port of the Service" "$(w MERCHANT_SERVICE_URL)" "http://ping-merchant-internal:8081"
is "S2 the token of wallet is made for what the gateway asks for" "$(j pay 'one("Deployment"; "ping-wallet") | tokens | map(.audience // empty) | .[0]')" "$(m MERCHANT_INTERNAL_AUDIENCE)"
is "S2 and the gateway answers the account that the pod of wallet has" "$(m MERCHANT_INTERNAL_CALLER)" "system:serviceaccount:default:$(j pay 'one("Deployment"; "ping-wallet") | pod.serviceAccountName')"
is "S3 wallet answers the account that the pod of the gateway has" "$(w MERCHANT_SERVICE_ACCOUNT)" "system:serviceaccount:default:$(j pay 'one("Deployment"; "ping-merchant") | pod.serviceAccountName')"
is "S4 both read the same keys and expect the same issuer" "$(w CLUSTER_KEYS) $(w CLUSTER_ISSUER)" "$(m MERCHANT_CLUSTER_KEYS) $(m MERCHANT_CLUSTER_ISSUER)"
render issuer "${PAY[@]}" --set clusterIssuer=https://issuer.example.com/id/ABC --set networkPolicy.testTarget=db-rw:5432
is "S4 the issuer of a cluster that has another one, at all that check a token and in the test" "$(j issuer '[one("Deployment"; "ping-user", "ping-wallet") | env("CLUSTER_ISSUER")] + [one("Deployment"; "ping-merchant") | env("MERCHANT_CLUSTER_ISSUER")] + [one("Pod"; "ping-wallet-way-test", "ping-merchant-way-test") | env("ISSUER")] | unique | join(" ")')" "https://issuer.example.com/id/ABC"
# files <render> <Deployment>: every path in its variables that no mount holds
files() { j "$1" "one(\"Deployment\"; \"$2\") | pod.containers[0] | [.volumeMounts[]?.mountPath] as \$m | [.env[]? | select(.value | startswith(\"/\")) | select(any(.value | split(\",\")[]; . as \$p | any(\$m[]; . as \$x | \$p == \$x or (\$p | startswith(\$x + \"/\")) or (\$x | startswith(\$p + \"/\"))) | not)) | .name] | names"; }
is "S5 every path that they are told is mounted" "$(files pay ping-wallet)$(files pay ping-merchant)" ""
is "S5 and before a shop is named the gateway has the paths of three that it does not need yet" "$(files gateway ping-merchant)" "MERCHANT_EVENT_KEYS_DIR MERCHANT_TOKENS_DIR MERCHANT_WALLET_TOKEN_FILE"
is "S6 the token and the certificate of the cluster lie where both programs look" "$(j pay '[one("Deployment"; "ping-wallet", "ping-merchant") | (pod.containers[0].volumeMounts[] | select(.name == "cluster").mountPath), (pod.volumes[] | select(.name == "cluster").projected.sources | map(.serviceAccountToken.path // .configMap.items[0].path) | names)] | join(" ")') $(w NODE_EXTRA_CA_CERTS) $(m MERCHANT_CLUSTER_DIR)" "/var/run/secrets/kubernetes.io/serviceaccount ca.crt token /var/run/secrets/kubernetes.io/serviceaccount ca.crt token /var/run/secrets/kubernetes.io/serviceaccount/ca.crt /var/run/secrets/kubernetes.io/serviceaccount"
SETTINGS='one("ConfigMap"; "ping-settings").data'
is "S7 the vault is that of wallet" "$(m MERCHANT_VAULT_PROGRAM) $(m MERCHANT_VAULT_SHARE_MINT) $(m MERCHANT_VAULT_ADDRESS)" "$(j pay "$SETTINGS | [.EARN_VAULT_PROGRAM_ID, .V_USDC_MINT, .EARN_VAULT_PDA] | join(\" \")")"
render nopda "${PAY[@]}" --set solana.networks.devnet.EARN_VAULT_PDA=null
is "S7 its address goes with the setting of wallet" "$(j nopda 'one("Deployment"; "ping-merchant") | [env("MERCHANT_VAULT_PROGRAM"), env("MERCHANT_VAULT_ADDRESS")] | tostring')" "[\"$VAULT_PROGRAM\",null]"
render novault "${PAY[@]}" --set solana.networks.devnet.EARN_VAULT_PROGRAM_ID=null,solana.networks.devnet.V_USDC_MINT=null
is "S7 none of it without a vault" "$(j novault '[one("Deployment"; "ping-merchant").spec.template.spec.containers[0].env[].name | select(test("VAULT"))] | names')" ""
refused "names only one of EARN_VAULT_PROGRAM_ID and V_USDC_MINT" "${PAY[@]}" --set solana.networks.devnet.V_USDC_MINT=null
refused "names only one of EARN_VAULT_PROGRAM_ID and V_USDC_MINT" "${PAY[@]}" --set solana.networks.devnet.EARN_VAULT_PROGRAM_ID=null
is "S8 the coins are the same at both" "$(m MERCHANT_MINT_USDC) $(m MERCHANT_MINT_GRID)" "$(j pay "$SETTINGS.DEVNET_USDC_MINT") $(w DEVNET_GRID_MINT)"
refused "would take different coins as USDC" "${PAY[@]}" --set "solana.networks.devnet.SOLANA_USDC_MINT=$SHARES"
BUILDS=$(printf '0%.0s' $(seq 64))
render builds "${BASE[@]}" --set "services.web-claim.env.IOS_BUILD=adhoc-363/Ping-adhoc-363.ipa@sha256:$BUILDS,services.web-claim.env.ANDROID_BUILD=android-25/Ping-android-25.apk@sha256:$BUILDS"
is "S9 the install page hands out the two files that are named" "$(j builds 'one("Deployment"; "ping-web-claim") | [env("IOS_BUILD"), env("ANDROID_BUILD")] | join(" ")')" "adhoc-363/Ping-adhoc-363.ipa@sha256:$BUILDS android-25/Ping-android-25.apk@sha256:$BUILDS"
is "S9 and none while none is named" "$(j none 'one("Deployment"; "ping-web-claim") | [env("IOS_BUILD"), env("ANDROID_BUILD")] | tostring')" "[null,null]"
stops() { j "$1" '[.[] | select(.kind == "Deployment" and .spec.template.spec.terminationGracePeriodSeconds) | .metadata.name + " " + (.spec.template.spec.terminationGracePeriodSeconds | tostring) + " " + (.spec.strategy | tostring)] | join("; ")'; }
is "S10 an app download may end while the new pod already answers, and no other service waits so long" "$(stops none)" 'ping-web-claim 330 {"type":"RollingUpdate","rollingUpdate":{"maxSurge":1,"maxUnavailable":0}}'
is "S11 one that hangs is found by a question and not given those 330 seconds" "$(j none 'one("Deployment"; "ping-web-claim").spec.template.spec.containers[0].livenessProbe | [.httpGet.path, .timeoutSeconds, .terminationGracePeriodSeconds] | join(" ")')" "/ 5 10"

echo "L  the two lists"
is "L1 the file of wallet: its own list, without what only the chart compares" "$(j pay 'one("ConfigMap"; "ping-wallet-merchants").data["merchants.json"]' | jq -cS .)" "{\"merchants\":[{\"formerWallets\":[\"$THIRD\"],\"id\":\"acme-books\",\"name\":\"Acme Books\",\"nameAr\":\"أكمي\",\"wallets\":[\"$BOOKS\"]},{\"id\":\"acme-films\",\"name\":\"Acme Films\",\"nameAr\":\"أكمي\",\"wallets\":[\"$FILMS\"]}]}"
# started <render> <render>: the Deployments whose pods the step replaces
started() { jq -rn --slurpfile a "$OUT/$1.json" --slurpfile b "$OUT/$2.json" '($a[0] | map(select(.kind == "Deployment") | {(.metadata.name): .spec.template}) | add) as $old | [$b[0][] | select(.kind == "Deployment" and .spec.template != $old[.metadata.name]) | .metadata.name] | sort | join(" ")'; }
render pay2 "${PAY[@]}" --set "wallet.merchants.acme-books.wallets={$BOOKS,$FOURTH}"
render pay3 "${PAY[@]}" --set merchant.shops.acme-books.maxOpenPayments=5
is "L2 a change of one list starts the pods that read it, and no others" "$(started pay pay2); $(started pay pay3)" "ping-wallet; ping-merchant"
# less <file> <yq path>...: the installation without these values. Helm has no way to take one away.
less() {
  local f=$1; shift
  cp "$TMP/shops.yaml" "$TMP/less-shops.yaml"; cp "$TMP/list.yaml" "$TMP/less-list.yaml"
  yq "explode(.) | del($(IFS=,; echo "$*"))" "$TMP/$f.yaml" >"$TMP/less-$f.yaml"
}
LESS=("${BASE[@]}" -f "$TMP/gateway.yaml" -f "$TMP/less-shops.yaml" -f "$TMP/less-list.yaml")
DIFFER="the two lists of merchants differ: "
less list .wallet.merchants.acme-books
refused "${DIFFER}merchant.shops.acme-books is on and wallet.merchants has no acme-books." "${LESS[@]}"
refused "${DIFFER}merchant.shops.acme-books is on and wallet.merchants has no acme-books; merchant.shops.acme-films is off and wallet.merchants has no acme-films." "${BASE[@]}" -f "$TMP/gateway.yaml" -f "$TMP/shops.yaml"
refused "${DIFFER}merchant.shops.acme-books.name is \"Acme Boooks\", wallet.merchants.acme-books.name is \"Acme Books\"." "${PAY[@]}" --set merchant.shops.acme-books.name="Acme Boooks"
less list .wallet.merchants.acme-books.nameAr
refused "merchant.shops.acme-books.nameAr is \"أكمي\", wallet.merchants.acme-books.nameAr is \"\"." "${LESS[@]}"
refused "${DIFFER}merchant.shops.acme-books.wallet $FILMS is not one of wallet.merchants.acme-books.wallets." "${PAY[@]}" --set merchant.shops.acme-books.wallet="$FILMS"
refused "${DIFFER}merchant.shops.acme-books.wallet is one of wallet.merchants.acme-books.formerWallets, where no new money goes: take ping out of merchant.shops.acme-books.methods." "${PAY[@]}" --set merchant.shops.acme-books.wallet="$THIRD"
refused "${DIFFER}merchant.shops.acme-books.maxPaymentMinor takes GRID and USDC, wallet.merchants.acme-books.coins says USDC." "${PAY[@]}" --set 'wallet.merchants.acme-books.coins={USDC}'
less shops .merchant.shops.acme-books.maxPaymentMinor.GRID
refused "takes USDC, wallet.merchants.acme-books.coins says GRID and USDC." "${LESS[@]}"
less shops .merchant.shops.acme-books.maxPaymentMinor.GRID .merchant.shops.acme-books.maxPaymentMinor.USD
refused "takes no coin, wallet.merchants.acme-books.coins says GRID." "${LESS[@]}" --set 'wallet.merchants.acme-books.coins={GRID}'
refused "name is \"A\", wallet.merchants.acme-books.name is \"Acme Books\"; merchant.shops.acme-books.wallet $FILMS is not one of" "${PAY[@]}" --set merchant.shops.acme-books.name=A,merchant.shops.acme-books.wallet="$FILMS"
refused "wallet.merchants names $BOOKS twice, in acme-books and in acme-toys." "${PAY[@]}" --set "wallet.merchants.acme-toys.name=Acme Toys,wallet.merchants.acme-toys.wallets={$BOOKS},wallet.merchants.acme-toys.coins={USDC}"
refused "wallet.merchants names $BOOKS twice, in acme-books and in acme-books." "${PAY[@]}" --set "wallet.merchants.acme-books.formerWallets={$BOOKS}" --set 'merchant.shops.acme-books.methods={card}'
LOST="[{\"lostSince\":\"2026-12-24T09:30:00Z\",\"wallet\":\"$BOOKS\"}]"
render lost "${PAY[@]}" --set 'merchant.shops.acme-books.methods={card}' --set-json 'wallet.merchants.acme-books.wallets=[]' --set-json "wallet.merchants.acme-books.formerWallets=$LOST"
is "L3 a lost wallet: no new money, and it stays on the list with its hour" "$(j lost 'one("ConfigMap"; "ping-wallet-merchants").data["merchants.json"] | fromjson | .merchants[0] | [.wallets, .formerWallets] | tostring')" "[[],$LOST]"
refused "acme-books.formerWallets, where no new money goes" "${PAY[@]}" --set-json 'wallet.merchants.acme-books.wallets=[]' --set-json "wallet.merchants.acme-books.formerWallets=$LOST"
less shops .merchant.shops.acme-films
render gone "${LESS[@]}"
is "L4 the entry of wallet may outlive the shop" "$(j gone '[one("ConfigMap"; "ping-merchant", "ping-wallet-merchants").data["merchants.json"] | fromjson | .merchants | map(.id) | join(" ")] | join("; ")')" "acme-books; acme-books acme-films"
# The gateway writes down the first wallet of every shop in its list, for good, also of one that is off.
OFF=merchant.shops.acme-films OWN=wallet.merchants.acme-films
less shops ".$OFF.maxPaymentMinor.GRID"
render off "${LESS[@]}" --set "$OFF.name=Old,$OFF.nameAr="
is "L5 the name and the coins of a shop that is off do not count" "$(j off 'one("ConfigMap"; "ping-merchant").data["merchants.json"] | fromjson | .merchants[1] | [.enabled, .name, .maxPaymentMinor.USD] | tostring')" '[false,"Old",19900]'
render past "${PAY[@]}" --set-json "$OWN.wallets=[]" --set-json "$OWN.formerWallets=[{\"lostSince\":\"2026-12-24T09:30:00Z\",\"wallet\":\"$FILMS\"}]"
is "L5 and its wallet may be a former one" "$(j past 'one("ConfigMap"; "ping-wallet-merchants").data["merchants.json"] | fromjson | .merchants[1].wallets | tostring')" "[]"
refused "${DIFFER}$OFF.wallet $FOURTH is not one of $OWN.wallets." "${PAY[@]}" --set "$OFF.wallet=$FOURTH"
refused "${DIFFER}$OFF.wallet $FILMS is not one of $OWN.wallets." "${PAY[@]}" --set "$OWN.wallets={$FOURTH}"
less list ".$OWN"
refused "${DIFFER}$OFF is off and wallet.merchants has no acme-films." "${LESS[@]}"
refused "${DIFFER}$OFF is off and wallet.merchants has no acme-films." "${LESS[@]}" --set merchant.payInApp=false
# One wallet at two shops, in one list and in both.
refused "${DIFFER}$OFF.wallet $BOOKS is not one of $OWN.wallets." "${PAY[@]}" --set "$OFF.wallet=$BOOKS"
refused "${DIFFER}wallet.merchants names $BOOKS twice, in acme-books and in acme-films." "${PAY[@]}" --set "$OFF.wallet=$BOOKS,$OWN.wallets={$BOOKS}"
NEEDS="wallet.merchants needs networkPolicy.enabled and networkPolicy.denyOthers"
refused "$NEEDS" "${PAY[@]}" --set networkPolicy.enabled=false
refused "$NEEDS" "${PAY[@]}" --set networkPolicy.denyOthers=false
render nodeny "${PAY[@]}" --set networkPolicy.denyOthers=false,merchant.enabled=false
is "L6 with the gateway off the deny rules may go, for the test that shows what they do" "$(j nodeny '[policy | select(.spec.ingressDeny or .spec.egressDeny)] | length')" 0

echo "V  wrong values"
A=wallet.merchants.acme-books
for wrong in "$A.wallet=$BOOKS" "$A.wallets=null" "$A.coins=null" "$A.name=null" "$A.name=" "$A.name= Acme Books" "$A.coins={USDT}" "$A.coins={USDC,USDC}" \
  "$A.wallets={0OIl11111111111111111111111111111}" "$A.wallets={1111}" "$A.wallets={$BOOKS,$BOOKS}" "wallet.merchants.Acme.name=x" "wallet.shops=x" \
  "clusterIssuer=http://issuer.example.com" "signInSeed=c" "signInSeed=" "generatedSecrets.sign-seed-b.length=48" "services.web-claim.env.IOS_BUILD=adhoc-363/Ping.ipa" "services.web-claim.env.ANDROID_BUILD=android-latest/Ping.apk@sha256:$BUILDS" \
  "services.web-claim.readiness.terminationGracePeriodSeconds=10" "merchant.payInApp=no"; do
  refused "$SCHEMA" "${PAY[@]}" --set "$wrong"
done
refused "$SCHEMA" "${PAY[@]}" --set-json "$A.wallets=[]" --set-json "$A.formerWallets=[]"
refused "$SCHEMA" "${PAY[@]}" --set-json "$A.formerWallets=[{\"wallet\":\"$BOOKS\"}]"
refused "$SCHEMA" "${PAY[@]}" --set-json "$A.formerWallets=[{\"wallet\":\"$BOOKS\",\"lostSince\":\"yesterday\"}]"
# The limits of a single person must not count everybody together. The second line asks the chart itself, for a
# render that leaves the schema out.
refused "$SCHEMA" "${PAY[@]}" --set-string settings.TRUSTED_PROXY_HOPS=1
refused "settings.TRUSTED_PROXY_HOPS does not match ^0\$" "${PAY[@]}" --set-string settings.TRUSTED_PROXY_HOPS=1 --skip-schema-validation
is "V no service believes the address that a caller names" "$(j pay '[.[] | select(.kind == "ConfigMap" and .metadata.name == "ping-settings") | .data.TRUSTED_PROXY_HOPS], [.[] | select(.kind == "Deployment") | pod.containers[].env[]? | select(.name == "TRUSTED_PROXY_HOPS")] | tojson' | xargs)" "[0] []"

echo "E  claim links"
# The address decides where the money of a link goes, so it stands here word for word a second time.
PROGRAM=66zKuioNYyJEun61rBre63KdqT6T17r5QcsvuEZ6yB1L
ALL=("${BASE[@]}" --set services.offramp.enabled=true,settings.OFFRAMP_TREASURY_USDC_ADDRESS="$BOOKS")
# told <render>: every service that is told something about claim links, each value as JSON writes it. The
# address of the claim service is none of it.
told() { j "$1" '[.[] | select(.kind == "Deployment") | .metadata.name as $n | pod.containers[].env[]? | select(.name | startswith("CLAIM_") and . != "CLAIM_SERVICE_URL") | $n + " " + .name + "=" + (.value | tojson)] | sort | .[]'; }
# links <transfer paused> <wallet paused>: what told says then
links() { printf 'ping-claim CLAIM_ESCROW_PROGRAM_ID="%s"\nping-transfer CLAIM_ESCROW_PROGRAM_ID="%s"\nping-transfer CLAIM_LINKS_PAUSED="%s"\nping-wallet CLAIM_ESCROW_PROGRAM_ID="%s"\nping-wallet CLAIM_LINKS_PAUSED="%s"\n' "$PROGRAM" "$PROGRAM" "$1" "$PROGRAM" "$2"; }
NAMED="solana.networks.devnet.CLAIM_ESCROW_PROGRAM_ID=$PROGRAM"
render silent "${ALL[@]}" --set "$NAMED"
for word in closed wallet open; do render "$word" "${ALL[@]}" --set "$NAMED,claimLinks=$word"; done
is "E1 closed: nobody begins a link, and those that hold money are paid out" "$(told closed)" "$(links true true)"
is "E1 wallet: whoever has begun one can still put its money aside" "$(told wallet)" "$(links true false)"
is "E1 open" "$(told open)" "$(links false false)"
is "E2 nothing said is closed" "$(cmp "$OUT/silent.yaml" "$OUT/closed.yaml" && echo same)" same
is "E3 each step starts one service: first wallet, then transfer" "$(started closed wallet), $(started wallet open)" "ping-wallet, ping-transfer"
is "E4 neither of the two in the settings that every container reads anew when it starts" "$(j open 'one("ConfigMap"; "ping-settings").data | keys | map(select(test("ESCROW|PAUSED"))) | tostring')" "[]"
MAIN=("${BASE[@]}" --set-string settings.SOLANA_CLUSTER=mainnet-beta,settings.MIN_APP_BUILD_IOS=364,settings.MIN_APP_BUILD_ANDROID=25)
render main "${MAIN[@]}"
PAUSED='ping-transfer CLAIM_LINKS_PAUSED="true"
ping-wallet CLAIM_LINKS_PAUSED="true"'
is "E5 the chart names no escrow by itself, on neither network: an image from before the pause would open claim links" "$(told none) $(told main)" "$PAUSED $PAUSED"
for word in wallet open; do
  refused "claimLinks is $word, and solana.networks.mainnet-beta has no CLAIM_ESCROW_PROGRAM_ID: links may hold money here" "${MAIN[@]}" --set "claimLinks=$word"
  refused "claimLinks is $word, and solana.networks.devnet has no CLAIM_ESCROW_PROGRAM_ID: links may hold money here" "${BASE[@]}" --set "claimLinks=$word"
  for off in claim transfer wallet; do
    refused "claimLinks is $word, and services.$off is off" "${BASE[@]}" --set "$NAMED,claimLinks=$word,services.$off.enabled=false"
  done
done
is "E6 images from before Ping's commit f1ed2825 still learn where a link leads" "$(j none "$SETTINGS | [.CLAIM_URL, .CLAIM_URL_BASE] | unique | tostring")" '["https://ping.acme.example.com/c"]'
# Each wrong word at the schema, and at the chart behind it.
for wrong in claimLinks=true claimLinks=Open claimLinks=transfer claimLinks=; do
  refused "$SCHEMA" "${BASE[@]}" --set "$wrong"
  refused "claimLinks is none of closed, wallet and open" "${BASE[@]}" --skip-schema-validation --set "$wrong"
done
refused "$SCHEMA" "${BASE[@]}" --set-string claimLinks=true
refused "claimLinks is none of closed, wallet and open" "${BASE[@]}" --set claimLinks=null
for name in CLAIM_LINKS_PAUSED CLAIM_ESCROW_PROGRAM_ID; do
  refused "$SCHEMA" "${BASE[@]}" --set-string "settings.$name=false"
  refused "settings.$name is not a setting of this chart" "${BASE[@]}" --skip-schema-validation --set-string "settings.$name=false"
  refused "$SCHEMA" "${BASE[@]}" --set-string "services.wallet.env.$name=false"
  refused "services.wallet.env.$name is not a setting of this chart" "${BASE[@]}" --skip-schema-validation --set-string "services.wallet.env.$name=false"
done

echo "B  the lowest build of the app"
is "B1 on the main network the services get both" "$(j main "$SETTINGS | [.MIN_APP_BUILD_IOS, .MIN_APP_BUILD_ANDROID] | tostring")" '["364","25"]'
is "B2 on the test network nobody needs one" "$(j none "$SETTINGS | [.MIN_APP_BUILD_IOS, .MIN_APP_BUILD_ANDROID] | tostring")" "[null,null]"
refused "settings.MIN_APP_BUILD_IOS is empty: on mainnet-beta wallet, transfer, claim and offramp do not start without" "${MAIN[@]}" --set-string settings.MIN_APP_BUILD_IOS=
refused "settings.MIN_APP_BUILD_ANDROID is empty: on mainnet-beta wallet, transfer, claim and offramp do not start without" "${MAIN[@]}" --set-string settings.MIN_APP_BUILD_ANDROID=
for wrong in 0 0364 1.0 adhoc-364 1234567890; do
  refused "$SCHEMA" "${MAIN[@]}" --set-string "settings.MIN_APP_BUILD_IOS=$wrong"
  refused "settings.MIN_APP_BUILD_ANDROID does not match" "${MAIN[@]}" --skip-schema-validation --set-string "settings.MIN_APP_BUILD_ANDROID=$wrong"
done

echo "J  the scheduled jobs"
render jobs "${BASE[@]}" --set jobs.items.cctp-rebalance.enabled=true,jobs.items.grid-scan.enabled=true,jobs.items.receive-scan.enabled=true,jobs.items.treasury-check.enabled=true
# check <job> <answer>: what its second step prints about that answer, and its exit code
check() {
  local a code=0
  printf '%s' "$2" >"$TMP/answer"
  mapfile -t a < <(j jobs "one(\"CronJob\"; \"ping-$1\") | pod.containers[0].args[]")
  awk "${a[@]:0:3}" "$TMP/answer" >"$TMP/log" || code=$?
  tr -d '"' <"$TMP/log"; echo "$code"
}
ANSWER='{"outcome":"done","scanned":1,"perUser":[{"userId":"5b1f","walletAddress":"'$BOOKS'","newReceipts":1}]}'
NOT="the answer does not hold outcome:[a-z-]+, see the log of the service"
is "J1 a scan says how it ended, and no person and no wallet stands in its log" "$(check receive-scan "$ANSWER" | xargs) $(check grid-scan "$ANSWER" | xargs)" "outcome:done 0 outcome:done 0"
is "J1 and an answer that does not say it is red, and is not shown either" "$(check receive-scan "${ANSWER/outcome/result}" | xargs) $(check grid-scan '' | xargs)" "$NOT 1 $NOT 1"
is "J2 so it is with the two jobs of the treasury" "$(check cctp-rebalance '{"live":true,"outcome":"stub"}' | xargs) $(check cctp-rebalance '{"live":true,"outcome":"burn-stranded"}' | tail -n 1) $(check treasury-check '{"address":"x","solBalance":"1.0000"}' | xargs) $(check treasury-check '{"address":"x","solBalance":"0.9999"}' | tail -n 1)" "outcome:stub 0 1 solBalance:1 0 1"

echo "G  the gate of the back office"
render gate "${BASE[@]}" --set 'services.back-office.enabled=true,gate.realm=acme,gate.issuerURL=https://auth.example.com/realms/acme,gate.allowedGroups={ping-operators},hosts.backOffice={ping-office.acme.example.com}'
is "G1 its sign-in client has one id everywhere, one word as the bridge takes it, the same as in the catalog" "$(j gate '[(.[] | select(.kind == "ConfigMap" and .metadata.name == "ping-gate-sso-registration") | .metadata.labels["sso.openova.io/app-registration"], (.data["client.json"] | fromjson | .clientId, .protocolMappers[0].config["included.client.audience"], (.protocolMappers[0].name | rtrimstr("-audience")))),(one("Deployment"; "ping-gate") | pod.containers[0].args[] | select(startswith("--client-id=")) | ltrimstr("--client-id="))] | (length | tostring) + " " + (unique | join(" "))')" "5 ping-default-2f3d8729"

echo "K  the classes"
render old "${PAY[@]}" --set openbao.oldClassNames=true
CLASSES='[.[] | select(.kind == "SecretProviderClass")]'
is "K1 an update takes away none of them" "$(j old "$CLASSES | map(.metadata.annotations[\"helm.sh/resource-policy\"]) | unique | tostring")" '["keep"]'
is "K2 the name says the content, and a pod mounts no other" "$(j old '([.[] | select(.kind == "SecretProviderClass") | .metadata.name] | unique) as $there | [runs | pod.volumes[]?.csi.volumeAttributes.secretProviderClass | select(.)] | unique | (map(test("-[0-9a-f]{8}$")) | unique | tostring) + " " + (. - $there | tostring)')" "[true] []"
is "K3 for one update each is there twice, with one content" "$(j old "$CLASSES | (map({key: .metadata.name, value: .spec}) | from_entries) as \$all | [\$all | to_entries[] | select(.key | test(\"-[0-9a-f]{8}$\")) | \$all[.key[:-9]] == .value] | unique | tostring")" "[true]"
is "K3 and otherwise once" "$(j pay "$CLASSES | map(.metadata.name | test(\"-[0-9a-f]{8}$\")) | unique | tostring") $(j pay "$CLASSES | length * 2")" "[true] $(j old "$CLASSES | length")"
is "K4 the pods are the same with and without the second name" "$(started pay old)" ""

echo "H  the cache"
is "H1 the data are written before the answer, never pushed out, and lie on a volume that an uninstall leaves" "$(j none 'one("Deployment"; "ping-valkey") as $d | one("PersistentVolumeClaim"; "ping-valkey") as $c | ($d | pod.containers[0].volumeMounts[] | select(.mountPath == "/data").name) as $n | (one("ConfigMap"; "ping-valkey").data["valkey.conf"] | split("\n") | map(select(test("^(dir|append|save|maxmemory-policy)"))) | join(", ")) + "; " + ($d | pod.volumes[] | select(.name == $n).persistentVolumeClaim.claimName) + " " + $c.metadata.annotations["helm.sh/resource-policy"] + " " + $d.spec.strategy.type')" 'dir /data, appendonly yes, appendfsync always, save "", maxmemory-policy noeviction; ping-valkey keep Recreate'
mkdir -p "$TMP/cache/bin"
printf '#!/bin/sh\necho "$@" | sed "s#%s/##g" >"%s"\n' "$TMP/cache" "$TMP/cache/asked" >"$TMP/cache/bin/valkey-server"
# Lets in everybody ($OPEN) or whoever has the password, and then gives $ANSWER.
printf '%s\n' '#!/bin/sh' 'if [ "$OPEN" = yes ] || [ "${REDISCLI_AUTH:-}" = example ]; then echo "$ANSWER"; else echo "NOAUTH Authentication required."; fi' >"$TMP/cache/bin/valkey-cli"
chmod +x "$TMP/cache/bin/valkey-server" "$TMP/cache/bin/valkey-cli"
# start <password>: the start of the cache with that password file
start() {
  rm -rf "$TMP/cache/run"; mkdir "$TMP/cache/run"
  printf '%s' "$1" >"$TMP/cache/password"
  j none 'one("ConfigMap"; "ping-valkey").data["valkey.conf"]' >"$TMP/cache/valkey.conf"
  j none 'one("Deployment"; "ping-valkey") | pod.containers[0].args[0]' | sed "s#/run/secrets/ping/cache-password#$TMP/cache/password#; s#/etc/valkey/#$TMP/cache/#; s#/run/valkey/#$TMP/cache/run/#g" >"$TMP/cache/start.sh"
  if PATH="$TMP/cache/bin:$PATH" sh "$TMP/cache/start.sh" >"$TMP/cache/said" 2>&1; then echo "starts on $(cat "$TMP/cache/asked") with $(cat "$TMP/cache/run/users.acl")"; else echo "no: $(cat "$TMP/cache/said")"; fi
}
NO="no: the password file is empty or holds more than letters and digits"
is "H2 the server asks for the password of the file, and does not start on none or on one that could break the line" "$(start example); $(start ''); $(start 'exam +ple')" "starts on valkey.conf --aclfile run/users.acl with user default on >example ~* &* +@all; $NO; $NO"
start example >/dev/null
is "H3 the password stands in the list of users alone, for nobody else to read" "$(grep -rl example "$TMP/cache/run" "$TMP/cache/valkey.conf" "$TMP/cache/asked" "$TMP/cache/said" | sed "s#$TMP/cache/##"; stat -c %a "$TMP/cache/run/users.acl")" "$(printf 'run/users.acl\n600')"
is "H3 in memory" "$(j none 'one("Deployment"; "ping-valkey") | pod | (.containers[0].volumeMounts[] | select(.mountPath == "/run/valkey").name) as $n | .volumes[] | select(.name == $n).emptyDir.medium')" Memory
# healthy <OPEN> <ANSWER>: what the start probe and the readiness probe say
healthy() {
  for probe in startupProbe readinessProbe; do
    j none "one(\"Deployment\"; \"ping-valkey\") | pod.containers[0].$probe.exec.command[2]" | sed "s#/run/secrets/ping/cache-password#$TMP/cache/password#" >"$TMP/cache/probe.sh"
    if OPEN=$1 ANSWER=$2 PATH="$TMP/cache/bin:$PATH" sh "$TMP/cache/probe.sh"; then echo yes; else echo no; fi
  done | xargs
}
is "H4 healthy is a server that refuses without the password and answers with it: not one that is open, loads or is away" "$(healthy no PONG); $(healthy yes PONG); $(healthy no LOADING); $(healthy yes 'Could not connect')" "yes yes; no no; no no; no no"
is "H5 one that hangs is ended after a minute without an answer, and any answer will do" "$(j none 'one("Deployment"; "ping-valkey") | pod.containers[0].livenessProbe | tostring')" '{"exec":{"command":["valkey-cli","ping"]},"periodSeconds":10,"timeoutSeconds":5,"failureThreshold":6}'

echo "A  who is signed in"
# Everything is on, so that no pod is forgotten: the payouts, the jobs, the gate, the gateway and helm test.
render all "${PAY[@]}" --set "services.offramp.enabled=true,settings.OFFRAMP_TREASURY_USDC_ADDRESS=$BOOKS" \
  --set jobs.items.cctp-rebalance.enabled=true,jobs.items.grid-scan.enabled=true,jobs.items.receive-scan.enabled=true,jobs.items.treasury-check.enabled=true \
  --set networkPolicy.testTarget=db-rw:5432,merchant.testShop=acme-books,functionTest.enabled=true \
  --set 'services.back-office.enabled=true,gate.realm=acme,gate.issuerURL=https://auth.example.com/realms/acme,gate.allowedGroups={ping-operators}' \
  --set 'hosts.backOffice={ping-office.acme.example.com},hosts.api={ping-api.acme.example.com},hosts.site={ping-site.acme.example.com}'
SEVEN="earn-vault gamification notify offramp transfer user wallet"
PUBLISHED=/.well-known/jwks.json
is "A1 seven services check a sign-in, all with the public keys of one address" "$(j all '[.[] | select(.kind == "Deployment") | env("JWT_PUBLIC_KEYS_URL") as $at | select($at) | .metadata.name + " " + $at] | sort | .[]')" "$(for name in $SEVEN; do echo "ping-$name http://ping-auth$PUBLISHED"; done)"
# Whoever answers there can sign in as anybody. So the Service behind the name has nothing but a selector, no
# list of addresses beside it, and the selector finds the pods of auth alone, also among those of helm test.
answers() {
  j "$1" '. as $all | [runs | env("JWT_PUBLIC_KEYS_URL") | select(.) | capture("^http://(?<name>[a-z0-9-]+)/").name] | unique
    | map(. as $name | $all | one("Service"; $name).spec as $s | ($s | keys | join(" ")) + " -> "
      + ([runs | labels as $l | select($s.selector | to_entries | all(.value == $l[.key])) | .kind + "/" + .metadata.name] | names))
    + ($all | map(select(.kind | IN("Endpoints", "EndpointSlice")) | .metadata.name)) | join("; ")'
}
is "A2 the address leads to the pods of auth and to no other" "$(answers all)" "ports selector type -> Deployment/ping-auth"
is "A2 and they answer the seven" "$(j all '[one("NetworkPolicy"; "ping-auth").spec.ingress[] | select(.ports) | .from[].podSelector.matchExpressions[].values[]] | names')" "$SEVEN"
for name in JWT_PUBLIC_KEYS_URL JWT_PUBLIC_KEYS JWT_PUBLIC_KEYS_FILE JWT_SECRET JWT_KEY_SEEDS JWT_PRIVATE_KEY_FILE AUTH_SERVICE_ACCOUNT CLUSTER_KEYS CLUSTER_ISSUER; do
  refused "$SCHEMA" "${BASE[@]}" --set "services.user.env.$name=x"
  refused "services.user.env.$name is not a setting of this chart" "${BASE[@]}" --skip-schema-validation --set "services.user.env.$name=x"
done
refused "settings.JWT_PUBLIC_KEYS_URL is not a setting of this chart" "${BASE[@]}" --skip-schema-validation --set settings.JWT_PUBLIC_KEYS_URL=x
# opens <render>: the public paths that lead to auth, and which of them would lead to the public keys too
opens() {
  j "$1" 'def covers: (.type // "PathPrefix") as $t | (.value // "/") as $v | "'"$PUBLISHED"'"
      | . == $v or ($t == "PathPrefix" and startswith(($v | rtrimstr("/")) + "/")) or ($t | IN("PathPrefix", "Exact") | not);
    [.[] | select(.kind == "HTTPRoute") | .spec.rules[] | select(any(.backendRefs[]?; .name == "ping-auth")) | (.filters // [] | length) as $changed
      | (.matches // [{}])[] | (.path // {}) | (.value // "/") + (if covers then " OPENS THE KEYS" else "" end) + (if $changed > 0 then " CHANGES THE PATH" else "" end)] | unique | join(", ")'
}
is "A3 no public path leads to them" "$(opens all)" "/auth, /device"
is "A3 nor the gate of the back office" "$(j all '[one("Deployment"; "ping-gate") | pod.containers[].args[]? | select(test("//ping-auth[:/]"))] | length')" 0
is "A4 no pod asks for a file outside the folder of its account and the shared tier: it would wait for ever" "$(j all 'reads as $reads | [runs | .metadata.name as $n | pod.serviceAccountName as $a | classes | $reads[.][] | capture("/sa/(?<of>[^/]+)/").of | select(. != $a) | $n + " in " + .] | unique | join("; ")')" ""
is "A4 the seeds are read by auth, and nobody else has its account but its cache" "$(j all 'reads as $reads | ([runs | select([classes | $reads[.][]] | any(test("sign-seed"))) | .metadata.name] | names) + "; " + ([runs | select(pod.serviceAccountName == "ping-auth") | .metadata.name] | names)')" "ping-auth; ping-auth ping-auth-valkey"
is "A4 auth reads nothing that others read" "$(j all 'reads as $reads | [one("Deployment"; "ping-auth") | classes | $reads[.][]] | join(" ")')" "mounted/data/default/sa/ping-auth/ping-auth-cache-password/e1 mounted/data/default/sa/ping-auth/ping-sign-seed-a/e1 mounted/data/default/sa/ping-auth/ping-sign-seed-b/e1"
is "A4 the Job makes them there, 64 letters and digits" "$(j none '[.[] | select(.kind | IN("Job", "ConfigMap")) | tostring | scan("default/sa/ping-auth/ping-sign-seed-[ab]/e1 [0-9]+ [0-9]+")] | unique | join("; ")')" "default/sa/ping-auth/ping-sign-seed-a/e1 64 0; default/sa/ping-auth/ping-sign-seed-b/e1 64 0"
render other "${BASE[@]}" --set signInSeed=b
render anew "${BASE[@]}" --set generatedSecrets.sign-seed-a.epoch=2
seeds() { j "$1" 'one("Deployment"; "ping-auth") | env("JWT_KEY_SEEDS_FILE")'; }
is "A5 the first of the two signs, and signInSeed says which that is" "$(seeds none) $(seeds other)" "/run/secrets/ping/sign-seed-a,/run/secrets/ping/sign-seed-b /run/secrets/ping/sign-seed-b,/run/secrets/ping/sign-seed-a"
is "A5 a change of the key starts auth alone" "$(started none other), $(started none anew)" "ping-auth, ping-auth"
refused '"sign-seed-c" is not an entry of generatedSecrets' "${BASE[@]}" --skip-schema-validation --set signInSeed=c
is "A6 the old secret is gone from every pod" "$(grep -c JWT_SECRET "$OUT/all.yaml" || true)" 0
is "A6 auth has no secret in common with the others, and both paths to a token" "$(j all 'one("Deployment"; "ping-auth") | [env("INTERNAL_SERVICE_SECRET", "INTERNAL_SERVICE_SECRET_FILE", "USER_SERVICE_TOKEN_PATH", "WALLET_SERVICE_TOKEN_PATH")] | tostring')" '[null,null,"/run/tokens/user/token","/run/tokens/wallet/token"]'
is "A6 at each path lies the token for that service" "$(j all 'one("Deployment"; "ping-auth") | pod as $p | [$p.containers[0].volumeMounts[] | select(.mountPath | startswith("/run/tokens/")) | .name as $n | .mountPath + "/" + ($p.volumes[] | select(.name == $n).projected.sources[].serviceAccountToken | .path + " for " + .audience)] | join(", ")')" "/run/tokens/user/token for user, /run/tokens/wallet/token for wallet"
is "A7 user and wallet, and they alone, answer the account that the pod of auth has, also without a merchant" "$(j none '[.[] | select(.kind == "Deployment") | env("AUTH_SERVICE_ACCOUNT") as $a | select($a) | .metadata.name + " " + $a] | sort | join(", ")')" "$(j none 'one("Deployment"; "ping-auth") | pod.serviceAccountName | "ping-user system:serviceaccount:default:\(.), ping-wallet system:serviceaccount:default:\(.)"')"
is "A7 and check its token with the keys of the cluster" "$(j none '[one("Deployment"; "ping-user", "ping-wallet") | [env("CLUSTER_KEYS", "CLUSTER_ISSUER", "NODE_EXTRA_CA_CERTS")] | join(" ")] | unique | join("; ")')" "https://kubernetes.default.svc/openid/v1/jwks https://kubernetes.default.svc.cluster.local /var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
is "A8 every path that a service is told is mounted" "$(for name in $(j all '.[] | select(.kind == "Deployment") | .metadata.name'); do files all "$name"; done | xargs)" ""
is "A9 the seven are not ready before they have the keys, and are asked every ten seconds or more often" "$(j all '[.[] | select(.kind == "Deployment" and env("JWT_PUBLIC_KEYS_URL")) | . as $d | pod.containers[0].readinessProbe | select((.httpGet.path | IN("/readyz", "/health/ready") | not) or .periodSeconds > 10) | $d.metadata.name] | names')" ""
OF_AUTH='one("Deployment"; "ping-auth-valkey")'
is "A10 auth has a cache of its own, and each cache admits its own readers" "$(j all 'one("Deployment"; "ping-auth") | env("REDIS_URL")') $(j all '[one("NetworkPolicy"; "ping-auth-valkey", "ping-valkey").spec.ingress[].from[].podSelector.matchExpressions[].values | names] | join("; ")')" "redis://ping-auth-valkey:6379 auth; claim compliance config gamification notify offramp transfer wallet"
# same <render>: the pod of a cache without its name, its account, its size and its password
same() { j "$1" "$2"' | .spec | del(.template.spec.containers[0].resources, .template.metadata.annotations) | tostring | gsub("auth-(?<name>valkey|cache-password)"; .name) | gsub("ping-valkey-[0-9a-f]{8}"; "CLASS") | sub("\"serviceAccountName\":\"ping-auth\""; "\"serviceAccountName\":\"ping\"")'; }
is "A10 it is the same server as the other one, so what H says holds for it too" "$(same all "$OF_AUTH" | sha256sum)" "$(same all 'one("Deployment"; "ping-valkey")' | sha256sum)"
is "A10 with the same rules for its data" "$(j all '[one("ConfigMap"; "ping-auth-valkey", "ping-valkey").data["valkey.conf"] | sub("maxmemory [0-9a-z]+"; "")] | unique | length') $(j all 'one("PersistentVolumeClaim"; "ping-auth-valkey") | .metadata.annotations["helm.sh/resource-policy"] + " " + .metadata.labels["openova.io/volume-name"] + " " + .spec.resources.requests.storage')" "1 keep auth-cache 1Gi"
render external "${BASE[@]}" --set cache.install=false,cache.external.url=redis://cache:6379,cache.external.passwordPath=mounted/data/default/shared/cache/e3
is "A11 with a cache from elsewhere auth uses that one, as all do" "$(j external '[.[] | select(.kind == "Deployment") | env("REDIS_URL") | select(.)] | unique | join(" ")') $(j external 'reads as $reads | [one("Deployment"; "ping-auth") | classes | $reads[.][]] | .[0]') $(j external '[.[] | select(.metadata.name | test("valkey"))] | length')" "redis://cache:6379 mounted/data/default/shared/cache/e3 0"
refused "services.earn-vault calls auth, and services.auth is off" "${BASE[@]}" --set services.auth.enabled=false
refused "networkPolicy.enabled needs a cluster with cilium.io/v2: user and wallet check" -f "$TMP/base.json" --api-versions apps/v1/Deployment
refused "networkPolicy.enabled needs a cluster with cilium.io/v2: user and wallet check" --api-versions apps/v1/Deployment
render unfenced -f "$TMP/base.json" --api-versions apps/v1/Deployment --set networkPolicy.enabled=false
is "A12 without the rules it needs no Cilium" "$(j unfenced '[policy] | length')" 0
render offline -f "$TMP/base.json"
is "A12 a render without a cluster contains the same objects as an install" "$(j offline tostring | sha256sum)" "$(j none tostring | sha256sum)"

echo "C  the Pods of helm test"
is "C1 there while the test of the fence is" "$(j tested '[.[] | select(.kind == "Pod") | .metadata.name] | names') | $(j pay '[.[] | select(.kind == "Pod") | .metadata.name] | names')" "ping-alone-test ping-fence-test ping-function-test ping-merchant-test ping-merchant-way-test ping-sibling-test ping-wallet-way-test | "
c() { j tested "one(\"Pod\"; \"ping-$1\") | $2"; }
is "C2 a pod of another product and one of ours with the account of wallet find the port closed" "$(c fence-test '.metadata.labels["app.kubernetes.io/instance"] + " " + env("TARGETS")'); $(c sibling-test '.metadata.labels["app.kubernetes.io/component"] + " " + .spec.serviceAccountName + " " + env("CONTROL") + " " + env("TARGETS") + " " + env("WANT")')" "ping-somebody-else ping-auth-valkey:6379 ping-valkey:6379 ping-auth:80 ping-user:80 ping-merchant:80 ping-merchant-internal:8081; user ping db-rw:5432 ping-merchant-internal:8081 closed"
is "C3 the pods that try the way carry the labels and the account of the two programs" "$(for p in wallet-way-test merchant-way-test; do c $p '[.metadata.labels["app.kubernetes.io/component"], .spec.serviceAccountName, env("OTHER")] | join(" ")'; done)" "wallet ping http://ping-merchant-internal:8081/internal/v1/payments
merchant ping-merchant http://ping-wallet/internal/v1/payer-checks"
is "C4 no Pod of helm test is ever ready" "$(j tested '[.[] | select(.kind == "Pod" and (.metadata.name | test("way|sibling|alone|fence-test"))) | .spec.containers[].readinessProbe.exec.command] | unique | tostring')" '[["false"]]'
mkdir "$TMP/bin" "$TMP/cluster"
# A curl of our own: $KEYS_SAY and $WITHOUT and $WITH are the codes, and `never` is no connection.
cat >"$TMP/bin/curl" <<'CURL'
#!/bin/sh
echo "$*" >>"$ASKED"
case "$*" in
  *jwks*) code=$KEYS_SAY; body=${KEYS_ARE:-'{"keys":[{"use":"sig","kty":"RSA","kid":"a"}]}'} ;;
  *expand-header*) code=$WITH; body='{"code":"unauthorized"}' ;;
  *) code=$WITHOUT; body='{"code":"unauthorized"}' ;;
esac
[ "$code" != never ] || { printf 000; exit 28; }
printf '%s%s' "$body" "$code"
CURL
printf '#!/bin/sh\n' >"$TMP/bin/sleep"
# With $CLOCK a minute passes with each look at it.
cat >"$TMP/bin/date" <<'DATE'
#!/bin/sh
case "$1" in -u) echo then; exit ;; esac
n=$(cat "$CLOCK" 2>/dev/null || echo 0); echo $((n + 35)) >"$CLOCK"; echo "$n"
DATE
chmod +x "$TMP/bin/curl" "$TMP/bin/sleep" "$TMP/bin/date"
CLAIMS='{"aud":["n?~"],"exp":1766570000,"iat":1766569400,"iss":"https://kubernetes.default.svc.cluster.local","sub":"system:serviceaccount:default:ping"}'
token() { printf 'x.%s.y' "$(printf %s "$1" | base64 -w0 | tr '/+' '_-' | tr -d =)"; }
# way <pod> <keys> <without a token> <with one> <exit code> <the last line> [NAME=value] [<claims of its tokens>]
way() {
  local code=0
  c "$1" '.spec.containers[0].args[0]' >"$TMP/way.sh"
  token "${8:-$CLAIMS}" >"$TMP/nobody"; token "${8:-$CLAIMS}" >"$TMP/cluster/token"
  : >"$TMP/asked"; : >"$TMP/message"; rm -f "$TMP/clock"
  env PATH="$TMP/bin:$PATH" ASKED="$TMP/asked" CLOCK="$TMP/clock" KEYS_SAY="$2" WITHOUT="$3" WITH="$4" KEYS=https://api/jwks LIFE="$(c "$1" 'env("LIFE")')" \
    ISSUER=https://kubernetes.default.svc.cluster.local OTHER=http://other CLUSTER="$TMP/cluster" NOBODY="$TMP/nobody" MESSAGE="$TMP/message" ${7:+"$7"} \
    sh "$TMP/way.sh" >"$TMP/said" 2>&1 || code=$?
  is "C5 $1, $2 $3 $4 ${7:-}: ${6:0:60}" "$code $(tail -1 "$TMP/said")|$(cat "$TMP/message")" "$5 $6 (revision 1, then)|$6 (revision 1, then)"
}
for p in wallet-way-test merchant-way-test; do
  way "$p" 200 401 401 0 "PAYMENTS-TEST pass bp-ping $p: tokens of 600 seconds, issuer https://kubernetes.default.svc.cluster.local, keys of the cluster 200, http://other without a token 401, with a token for nobody 401"
done
is "C5 the token of the API goes to the API alone, and no token stands on a command line" "$(grep -c "token@$TMP/cluster/token .*https://api/jwks" "$TMP/asked") $(grep -c "token@$TMP/nobody .*http://other" "$TMP/asked") $(wc -l <"$TMP/asked") $(grep -c eyJ "$TMP/asked" || true)" "1 1 3 0"
P=wallet-way-test
VCLUSTER="So it is with pods that carry the label vcluster.loft.sh/managed-by: there nobody can pay from the app, and a new customer gets no record. Go back to the version before and tell the platform: its own service has to check the tokens then"
way $P 403 401 401 1 "PAYMENTS-TEST fail bp-ping $P: the token $TMP/cluster/token lives 315360000 seconds, and 600 were asked for. $VCLUSTER" "" "${CLAIMS/1766570000/2081929400}"
is "C5 that is the first question: nobody was asked before it" "$(wc -l <"$TMP/asked")" 0
way $P 200 401 401 1 "PAYMENTS-TEST fail bp-ping $P: the token $TMP/cluster/token does not say how long it lives" "" "${CLAIMS/\"iat\":1766569400,/}"
way $P 403 401 401 1 "PAYMENTS-TEST fail bp-ping $P: https://api/jwks answered 403, not 200"
way $P never 401 401 1 "PAYMENTS-TEST fail bp-ping $P: no answer from https://api/jwks within 60 seconds: curl ended with 28"
way $P 200 401 401 1 "PAYMENTS-TEST fail bp-ping $P: https://api/jwks answered without a key" 'KEYS_ARE={"keys":[]}'
way $P 200 401 401 1 "PAYMENTS-TEST fail bp-ping $P: the tokens of this cluster are made by https://kubernetes.default.svc.cluster.local, both programs expect https://elsewhere: set clusterIssuer" ISSUER=https://elsewhere
way $P 200 never 401 1 "PAYMENTS-TEST fail bp-ping $P: no answer from http://other within 60 seconds: curl ended with 28"
way $P 200 404 404 1 "PAYMENTS-TEST fail bp-ping $P: http://other, without a token: 404, its image does not know these calls"
way $P 200 200 401 1 "PAYMENTS-TEST fail bp-ping $P: http://other, without a token: 200, not 401"
way $P 200 401 503 1 "PAYMENTS-TEST fail bp-ping $P: http://other, with a token for nobody: 503, it cannot check a token: no keys, or a setting is missing"
way $P 200 401 200 1 "PAYMENTS-TEST fail bp-ping $P: http://other, with a token for nobody: 200, not 401"

# The last part of the function test. The parts before it are tested in the catalog.
printf '%s\n' '#!/bin/sh' 'case "$*" in *create-or-fetch) printf %s "$USER_SAYS" ;; *http_code*x-internal-secret*) printf 404 ;; *http_code*) printf 401 ;; esac' >"$TMP/bin/curl"
c function-test '.spec.containers[0].args[0]' | sed "s#/run/tokens/user/token#$TMP/nobody#" >"$TMP/function.sh"
# signs <answer of user> <exit code> <the last line> [<claims of its token>]
signs() {
  local code=0
  token "${4:-$CLAIMS}" >"$TMP/nobody"
  PATH="$TMP/bin:$PATH" USER_SAYS="$1" READY_URLS='' USER_URL=http://user WAIT_SECONDS=1 LIFE="$(c function-test 'env("LIFE")')" ISSUER="$(c function-test 'env("ISSUER")')" sh "$TMP/function.sh" >"$TMP/said" 2>&1 || code=$?
  is "C6 user says $1: ${3:0:70}" "$code $(tail -1 "$TMP/said")" "$2 FUNCTION-TEST $3"
}
signs 401 0 "pass bp-ping the stores answer, the user service looks up a phone number and checks who calls"
signs 503 1 "fail bp-ping a token of another account than that of auth got 503 from the user service, not 401"
signs 200 1 "fail bp-ping a token of another account than that of auth got 200 from the user service, not 401"
signs 401 1 "fail bp-ping a token of the cluster lives 315360000 seconds, and 600 were asked for: the user service refuses that of auth, and a new customer gets no record. So it is in a vCluster: tell the platform" "${CLAIMS/1766570000/2081929400}"
signs 401 1 "fail bp-ping a token of the cluster does not say how long it lives" "${CLAIMS/\"iat\":1766569400,/}"
signs 401 1 "fail bp-ping the tokens of this cluster are made by https://elsewhere, our programs expect https://kubernetes.default.svc.cluster.local: set clusterIssuer" "${CLAIMS/kubernetes.default.svc.cluster.local/elsewhere}"

[ "$FAIL" = 0 ] && echo "payments: all passed" || { echo "payments: FAILED"; exit 1; }
