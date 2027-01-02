#!/usr/bin/env bash
# Render check of the function test of bp-ping (templates/tests/function-test.yaml), and of the script
# of its second test, the first calls of a shop (templates/tests/merchant-test.yaml), and of the two
# Pods that try the network rules (templates/tests/fence-test.yaml).
# The contract is docs/RUNBOOKS.md section 4.5; scripts/check-function-test.py checks it. CI runs
# every chart/tests/*.sh as `bash <script> <chart dir>`. Needs helm, yq, jq and python3 with
# PyYAML (the checker).
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
CHECK="$(cd "$CHART_DIR/../../.." && pwd)/scripts/check-function-test.py"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }
CI="$CHART_DIR/ci/render-values.yaml"

# The chart needs its library built; a lock this build wrote is removed again.
if ! ls "$CHART_DIR"/charts/*.tgz >/dev/null 2>&1; then
  had_lock=0; [ ! -e "$CHART_DIR/Chart.lock" ] || had_lock=1
  helm dependency build "$CHART_DIR" >/dev/null
  [ "$had_lock" = 1 ] || rm -f "$CHART_DIR/Chart.lock"
fi

python3 "$CHECK" --self-test > "$TMP/self-test.txt" || { cat "$TMP/self-test.txt" >&2; fail "check-function-test.py --self-test failed"; }

echo "[function-test] Case 1: the bound render carries the test"
helm template ping "$CHART_DIR" -f "$CI" > "$TMP/on.yaml"
python3 "$CHECK" --chart bp-ping --release ping < "$TMP/on.yaml"
helm template ping "$CHART_DIR" -f "$CI" --show-only templates/tests/function-test.yaml > "$TMP/test.yaml"
# pod <yq program>: over the Pod of the test at hand, which a Job makes or which stands by itself
pod() { yq ea -N "(select(.kind == \"Job\") | .spec.template | $1), (select(.kind == \"Pod\") | $1)" "$TMP/test.yaml"; }
rule() { yq ea -N "select(.kind == \"NetworkPolicy\") | $1" "$TMP/test.yaml"; }
[ "$(pod '.spec.containers[0].env[] | .name + "=" + .value' | tr '\n' '|')" = "READY_URLS=http://ping-auth/readyz http://ping-claim/readyz http://ping-ledger/readyz http://ping-offramp/readyz http://ping-transfer/health/ready http://ping-user/readyz|USER_URL=http://ping-user|WAIT_SECONDS=240|ISSUER=https://kubernetes.default.svc.cluster.local|LIFE=600|" ] \
  || fail "the test does not wait for the six services that own a store"
[ "$(pod '.spec.volumes[] | select(.csi) | .name + "=" + .csi.volumeAttributes.secretProviderClass' | sed 's/-[0-9a-f]\{8\}$//' | tr '\n' ' ')" = "internal=ping-jobs " ] \
  || fail "the test does not mount the internal secret, and it alone, as a file"
[ "$(pod '.spec.volumes[] | select(.projected) | .projected.sources[].serviceAccountToken | .audience + " " + (.expirationSeconds | tostring) + " " + .path')" = "user 600 token" ] \
  || fail "the test does not hold one token, for the user service and ten minutes"
[ "$(pod '.spec.serviceAccountName')" = ping ] || fail "the test runs as another account than one that the user service has to refuse"
[ "$(rule '.spec.podSelector.matchExpressions[0].values | join(" ")')" = "auth claim ledger offramp transfer user" ] \
  || fail "the network rule of the test opens another set of services than the test asks"
# Each database that is bound belongs to a service the test waits for, so a binding that leads nowhere is found.
[ "$(yq '.bindings | keys | join(" ")' "$CI")" = "ledger offramp transfer usersvc" ] || fail "the ci values do not bind four databases"
OWNERS=$(yq ea -o=json -I=0 'select(.kind == "Deployment")' "$TMP/on.yaml" | jq -r '.metadata.name + (.spec.template.spec.containers[0].env[]? | select(.name == "POSTGRES_BINDING_DIR") | "=" + .value)' | sort | tr '\n' ' ')
[ "$OWNERS" = "ping-ledger=/bindings/ledger ping-offramp=/bindings/offramp ping-transfer=/bindings/transfer ping-user=/bindings/usersvc " ] \
  || fail "the four databases have other owners: $OWNERS"
# A payout service that is off has no pod, so nobody waits for it.
helm template ping "$CHART_DIR" -f "$CI" --set services.offramp.enabled=false --show-only templates/tests/function-test.yaml > "$TMP/no-payouts.yaml"
[ "$(yq ea -N 'select(.kind == "Job") | .spec.template.spec.containers[0].env[0].value' "$TMP/no-payouts.yaml")" = "http://ping-auth/readyz http://ping-claim/readyz http://ping-ledger/readyz http://ping-transfer/health/ready http://ping-user/readyz" ] \
  || fail "the test waits for a payout service that is off"
[ "$(rule '.spec.ingress[0].from[0].podSelector.matchLabels."app.kubernetes.io/component"')" = "$(pod '.metadata.labels."app.kubernetes.io/component"')" ] \
  || fail "the network rule of the test does not admit the test's Pod"
# Flux records a test hook by its name alone, so the rule has another name than the Job.
[ "$(rule '.metadata.name')" = ping-function-test-ingress ] || fail "the network rule of the test has not a name of its own"

echo "[function-test] Case 1b: its script, with answers of our choice"
# A curl of our own: each address is ready, the question gets $WITH or $WITHOUT the internal secret, and the
# token of another account than that of auth gets $STRANGER. What the token itself says: payments.sh, C6.
mkdir "$TMP/bin"
cat > "$TMP/bin/curl" <<'CURL'
#!/bin/sh
case "$*" in
  *"//${AWAY:-nobody}/readyz") exit 22 ;;
  *"token@$TOKEN"*'Authorization: Bearer {{token:trim}}'*/users/internal/create-or-fetch) printf %s "${STRANGER:-401}" ;;
  *http_code*x-internal-secret*) printf %s "$WITH" ;;
  *http_code*) printf %s "$WITHOUT" ;;
esac
CURL
chmod +x "$TMP/bin/curl"
export TOKEN="$TMP/token"
printf 'x.%s.x' "$(printf '{"iss":"https://kubernetes.default.svc.cluster.local","iat":1766569400,"exp":1766570000}' | base64 -w0 | tr -d '=' | tr '/+' '_-')" > "$TOKEN"
pod '.spec.containers[0].args[0]' | sed "s#=/run/tokens/user/token#=$TOKEN#" > "$TMP/script.sh"
# answers <code without the secret> <code with it> <exit code> <what the last line says>
answers() {
  local code=0
  env PATH="$TMP/bin:$PATH" WITHOUT="$1" WITH="$2" READY_URLS=http://ping-user/readyz USER_URL=http://ping-user WAIT_SECONDS=1 \
    ISSUER=https://kubernetes.default.svc.cluster.local LIFE=600 \
    sh "$TMP/script.sh" > "$TMP/said.txt" 2>&1 || code=$?
  [ "$code" = "$3" ] && grep -q -F -- "$4" <<<"$(tail -1 "$TMP/said.txt")" || fail "with the answers $1 and $2 it ends with $code: $(cat "$TMP/said.txt")"
}
answers 401 404 0 "FUNCTION-TEST pass bp-ping"
answers 404 404 1 "FUNCTION-TEST fail bp-ping an internal question without the secret got 404, not 401"
answers 200 404 1 "without the secret got 200, not 401"
answers 401 401 1 "the question for an unknown phone number got 401, not 404"
answers 401 503 1 "the question for an unknown phone number got 503, not 404"
# The database of the payout service is away: its readiness is the one address that does not answer 200.
code=0
AWAY=ping-offramp env PATH="$TMP/bin:$PATH" WITHOUT=401 WITH=404 READY_URLS="http://ping-ledger/readyz http://ping-offramp/readyz http://ping-user/readyz" \
  USER_URL=http://ping-user WAIT_SECONDS=0 ISSUER=https://kubernetes.default.svc.cluster.local LIFE=600 sh "$TMP/script.sh" > "$TMP/said.txt" 2>&1 || code=$?
[ "$code" = 1 ] && [ "$(tail -1 "$TMP/said.txt")" = "FUNCTION-TEST fail bp-ping no 200 from http://ping-offramp/readyz within 0 seconds" ] \
  || fail "without the database of the payout service it ends with $code: $(cat "$TMP/said.txt")"
STRANGER=503 answers 401 404 1 "a token of another account than that of auth got 503 from the user service, not 401"

echo "[function-test] Case 2: nothing bound, no test"
helm template ping "$CHART_DIR" > "$TMP/off.yaml"
python3 "$CHECK" --chart bp-ping --release ping --absent < "$TMP/off.yaml"

echo "[function-test] Case 3: bound, functionTest.enabled off, no test"
helm template ping "$CHART_DIR" -f "$CI" --set functionTest.enabled=false > "$TMP/switched-off.yaml"
python3 "$CHECK" --chart bp-ping --release ping --absent < "$TMP/switched-off.yaml"

echo "[function-test] Case 4: the first calls of a shop, with answers of our choice"
cat > "$TMP/shop.yaml" <<'YAML'
vendors: {acme-node: {enabled: false}}
merchant:
  enabled: true
  image: {tag: 0.0.0-test, digest: "sha256:0000000000000000000000000000000000000000000000000000000000000000"}
  host: ping-pay.acme.example.com
  database: {ownerPath: mounted/data/default/shared/binding-pay/e1, servicePath: mounted/data/default/shared/binding-pay-service/e1, serviceRole: pay_service}
  shops:
    acme-books: {enabled: true, name: Acme Books, contact: help@books.example.com, wallet: "11111111111111111111111111111111", walletSince: "2026-12-24T00:00:00Z", returnDomains: [books.example.com], eventUrl: https://books.example.com/hooks, methods: [ping], maxPaymentMinor: {USD: 10000}}
  testShop: acme-books
wallet: {merchants: {acme-books: {name: Acme Books, wallets: ["11111111111111111111111111111111"], coins: [USDC]}}}
YAML
helm template ping "$CHART_DIR" -f "$CI" -f "$TMP/shop.yaml" --api-versions cilium.io/v2 > "$TMP/shops.yaml"
python3 "$CHECK" --chart bp-ping --release ping < "$TMP/shops.yaml"
helm template ping "$CHART_DIR" -f "$CI" -f "$TMP/shop.yaml" --api-versions cilium.io/v2 --show-only templates/tests/merchant-test.yaml > "$TMP/test.yaml"
pod '.spec.containers[0].args[0]' > "$TMP/shop.sh"
# A gateway of our own. $WRONG names the one question it answers wrongly; what it was asked goes to $ASKED.
cat > "$TMP/bin/curl" <<'CURL'
#!/bin/sh
all="$*"
case "$all" in *--output*) exit 0 ;; esac
printf '%s\n' "$all" >> "$ASKED"
say() { printf '%s%s' "$2" "$1"; exit 0; }
paid='"receipts":[{"id":"rec_1","method":"ping","simulated":true}],"refunds":[],"disputes":[],"unmatched":[]}'
fresh='"receipts":[],"refunds":[],"disputes":[],"unmatched":[]}'
pay() { printf '{"id":"%s","environment":"test","status":"%s","createdAt":"2026-12-24T03:36:55.739Z",' "$1" "$2"; }
case "$all" in *'token@/run/shop/token'*'Authorization: Bearer {{token:trim}}'*) ;;
  *'Bearer no-such-token'*) [ "$WRONG" = token ] || say 401 '{"error":{"code":"unauthorized","message":"x"}}' ;;
  *) [ "$WRONG" = open ] || say 401 '{"error":{"code":"unauthorized","message":"x"}}' ;;
esac
case "$all" in
  *'/v1/payments?changedFrom=2026-12-24T03:36:55.739Z&changedBefore=20'*Z) [ "$WRONG" = list ] && say 200 '{"payments":[],"nextCursor":null}'
    say 200 "{\"payments\":[$(pay pay_1 paid)$paid],\"nextCursor\":null}" ;;
  *'"step":"pay"'*'/v1/test/payments/pay_1/steps') [ "$WRONG" = step ] && say 404 '{"error":{"code":"not_found","message":"x"}}'
    say 200 "$(pay pay_1 paid)$paid" ;;
  *'"step":"succeed_refund","refundId":"ref_1"'*'/v1/test/payments/pay_1/steps') [ "$WRONG" = refund ] && say 200 "$(pay pay_1 paid)$paid"
    say 200 "$(pay pay_1 paid)\"refunds\":[{\"id\":\"ref_1\",\"status\":\"succeeded\"}]}" ;;
  *-refund*/v1/payments/pay_1/refunds) say 202 '{"id":"ref_1","receiptId":"rec_1","status":"pending"}' ;;
  *'GET '*/v1/payments/pay_1) [ "$WRONG" = read ] && say 200 "$(pay pay_1 open)$paid"; say 200 "$(pay pay_1 paid)$paid" ;;
  *'another buyer'*/v1/payments) [ "$WRONG" = key ] && say 201 "$(pay pay_1 open)$fresh"
    say 409 '{"error":{"code":"idempotency_key_reused","message":"x"}}' ;;
  *'POST '*/v1/payments) [ "$WRONG" = twice ] && [ "$(grep -c token@ "$ASKED")" = 2 ] && say 201 "$(pay pay_2 open)$fresh"
    say 201 "$(pay pay_1 open)$fresh" ;;
esac
say 599 ''
CURL
printf '#!/bin/sh\n' > "$TMP/bin/sleep"; chmod +x "$TMP/bin/sleep"
# shop <the wrong answer, or none> <exit code> <what the last line says>
shop() {
  local code=0; : > "$TMP/asked.txt"
  env PATH="$TMP/bin:$PATH" WRONG="$1" ASKED="$TMP/asked.txt" PAY_URL=https://ping-pay.acme.example.com \
    ORDER="$(pod '.spec.containers[0].env[1].value')" sh "$TMP/shop.sh" > "$TMP/said.txt" 2>&1 || code=$?
  [ "$code" = "$2" ] && grep -q -F -- "$3" <<<"$(tail -1 "$TMP/said.txt")" || fail "with '$1' wrong it ends with $code: $(cat "$TMP/said.txt")"
}
shop none 0 "MERCHANT-TEST pass bp-ping create without a token 401, with a wrong token 401, create 201, the same once more 201, its key for another order 409, play the payment 200, read it 200, refund it 202, play the refund 200, list it 200"
[ "$(sed -n 's/.*Idempotency-Key: \([0-9a-f-]*\) .*/\1/p' "$TMP/asked.txt" | sort -u | wc -l)" = 1 ] || fail "the questions that must be one use several keys"
[ "$(wc -l < "$TMP/said.txt")" = 11 ] || fail "not one line for each question and one for the verdict"
shop open 1 "MERCHANT-TEST fail bp-ping create without a token: 201, not 401"
shop token 1 "with a wrong token: 201, not 401"
shop twice 1 "the same once more made a second payment"
shop key 1 "its key for another order: 201, not 409"
shop step 1 "play the payment: 404 not_found, not 200"
shop read 1 'read it: the answer does not hold "status":"paid"'
shop refund 1 'play the refund: the answer does not hold "status":"succeeded"'
shop list 1 'list it: the answer does not hold "id":"pay_1"'
shop none 0 "pass"  # the same script ends well again, so the refusals above came from the answers

echo "[function-test] Case 5: the two Pods that try the fence, with connections of our choice"
helm template ping "$CHART_DIR" -f "$CI" --api-versions cilium.io/v2 --set networkPolicy.testTarget=db-rw:5432 > "$TMP/fences.yaml"
helm template ping "$CHART_DIR" -f "$CI" --api-versions cilium.io/v2 --set networkPolicy.testTarget=db-rw:5432 --set networkPolicy.denyOthers=false > "$TMP/norules.yaml"
python3 "$CHECK" --chart bp-ping --release ping < "$TMP/fences.yaml"
# A curl of our own. $GOES says how each target answers: "<target>=<exit code>/<time of the name>/<time of the connection>".
# With $SHUT the control does not answer any more once two:443 was asked.
cat > "$TMP/bin/curl" <<'CURL'
#!/bin/sh
for last; do :; done
target=${last#telnet://}
if [ -n "${SHUT:-}" ]; then
  if [ "$target" = two:443 ]; then : > "$SHUT"; elif [ -e "$SHUT" ]; then GOES=''; fi
fi
for one in $GOES 'other=28/0.001/0.000000'; do
  case "$one" in "$target"=* | other=*) IFS=/ read -r code name connect <<ANSWER
${one#*=}
ANSWER
    printf '%s %s' "$name" "$connect"; exit "$code" ;; esac
done
CURL
# A clock of our own: the time of the start is always the same, and with $CLOCK a minute passes with each look.
cat > "$TMP/bin/date" <<'DATE'
#!/bin/sh
case "$1" in -u) echo then; exit ;; esac
[ -n "${CLOCK:-}" ] || exec /bin/date "$@"
n=$(cat "$CLOCK" 2>/dev/null || echo 0); echo $((n + 70)) > "$CLOCK"; echo "$n"
DATE
chmod +x "$TMP/bin/date"
OPENS=28/0.001/0.002
RENDERED=fences
# fence <pod> <how targets answer> <exit code> <what the last line says> [NAME=value for the Pod]
fence() {
  local code=0 want
  yq ea -N "select(.kind == \"Pod\" and .metadata.name == \"ping-$1\") | .spec.containers[0].args[0]" "$TMP/$RENDERED.yaml" > "$TMP/fence.sh"
  want=$(yq ea -N "select(.kind == \"Pod\" and .metadata.name == \"ping-$1\") | .spec.containers[0].env[] | select(.name == \"WANT\") | .value" "$TMP/$RENDERED.yaml")
  : > "$TMP/message.txt"
  env PATH="$TMP/bin:$PATH" GOES="$2" CONTROL=control:53 TARGETS="one:80 two:443" WANT="$want" MESSAGE="$TMP/message.txt" ${5:+"$5"} \
    sh "$TMP/fence.sh" > "$TMP/said.txt" 2>&1 || code=$?
  [ "$code" = "$3" ] && [ "$(tail -1 "$TMP/said.txt")" = "$4 (revision 1, then)" ] && [ "$(cat "$TMP/message.txt")" = "$4 (revision 1, then)" ] \
    || fail "with $2 $1 ends with $code: $(cat "$TMP/said.txt")"
}
for name in fence-test alone-test; do
  fence "$name" "control:53=$OPENS" 0 "FENCE-TEST pass bp-ping $name: control:53 open, one:80 closed, two:443 closed"
  fence "$name" "control:53=$OPENS one:80=0/0.001/0.002" 1 "FENCE-TEST fail bp-ping $name: must be closed: one:80 open"
  fence "$name" "control:53=$OPENS two:443=$OPENS" 1 "FENCE-TEST fail bp-ping $name: must be closed: two:443 open"
  fence "$name" "control:53=$OPENS one:80=$OPENS two:443=$OPENS" 1 "FENCE-TEST fail bp-ping $name: must be closed: one:80 open, two:443 open"
done
fence fence-test "control:53=$OPENS one:80=6/0.000000/0.000000" 1 "FENCE-TEST fail bp-ping fence-test: must be closed: one:80 no such name"
fence fence-test "control:53=$OPENS one:80=7/0.001/0.000000" 1 "FENCE-TEST fail bp-ping fence-test: must be closed: one:80 nobody listens there"
fence fence-test "control:53=$OPENS one:80=28/0.000000/0.000000" 1 "FENCE-TEST fail bp-ping fence-test: must be closed: one:80 no answer from the DNS"
fence fence-test "control:53=$OPENS one:80=28/2.9/0.000000" 0 "FENCE-TEST pass bp-ping fence-test: control:53 open, one:80 closed, two:443 closed"
fence fence-test "control:53=$OPENS one:80=28/3.1/0.000000" 1 "FENCE-TEST fail bp-ping fence-test: must be closed: one:80 the DNS took too long"
fence fence-test "control:53=$OPENS one:80=1/0.000000/0.000000" 1 "FENCE-TEST fail bp-ping fence-test: must be closed: one:80 curl ended with 1"
fence fence-test "" 1 "FENCE-TEST fail bp-ping fence-test: control failed, control:53 must be open: closed" "CLOCK=$TMP/clock.txt"
fence fence-test "control:53=$OPENS" 1 "FENCE-TEST fail bp-ping fence-test: control failed at the end, control:53 must be open: closed" "SHUT=$TMP/shut.txt"
# Without the two rules everything must be open, and nobody can take the result for the other one.
RENDERED=norules
for name in fence-test alone-test; do
  fence "$name" "control:53=$OPENS one:80=$OPENS two:443=$OPENS" 0 "FENCE-TEST pass bp-ping $name WITHOUT the deny rules: control:53 open, one:80 open, two:443 open"
  fence "$name" "control:53=$OPENS one:80=$OPENS" 1 "FENCE-TEST fail bp-ping $name WITHOUT the deny rules: must be open: two:443 closed"
done
rm "$TMP/bin/date"

echo "function-test-render: all cases passed"
