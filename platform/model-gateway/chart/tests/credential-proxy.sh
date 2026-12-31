#!/usr/bin/env bash
# Proxy test of the credential policy model-auth (AIP-270): the agentgateway
# proxy binary, run on its own outside any cluster, with the policy as this
# chart renders it for the primary region from slot 81 (the modes, the issuer,
# the audience, the key's location expression, the headers it sets and the one
# it removes, read from the render, not written here), answers each kind of
# credential as templates/policies.yaml says:
#
#   P1  a valid agent token: 200; the back end gets organization, principal and
#       principal kind agent from the token, never the caller's values, and no
#       Authorization header
#   P2  a registered virtual key: 200; organization and principal from the
#       key's metadata, principal kind application, no Authorization header
#   P3  the same key after "bearer " in lower case: 200, as P2
#   P4  each of these is 401 and reaches no back end, so no meter can write an
#       entry of it: (a) no Authorization header; (b) "Bearer " and an empty
#       value; (c) a malformed token; (d) a well-formed token signed by another
#       key; (e) an expired token of the right issuer and key; (f) an ovk_ key
#       that is not in the registry
#   P5  the listener children (publish.enabled true, AIP-321), with the policy
#       model-auth-children as the chart renders it: (a) a child Sovereign's
#       key: 200, organization and principal from its metadata, kind
#       application; (b) a valid agent token of this Sovereign, (c) the key of
#       an ordinary Organization (registered for llm, not for children) and
#       (d) no Authorization header are each 401 and reach no back end
#   P6  the person behind a token (AIP-636), with the rule extAuth of the
#       render: (a) a token of a person is asked about with GET at the path the
#       chart names, the token as Bearer and no identity header of the caller,
#       and passes; (b) the very same token, after the person's role was
#       lowered, is refused at the next request with the answer of catalyst-api
#       and reaches no back end; (c) while catalyst-api does not answer it is
#       403 and reaches no back end; (d) a token without a person and (e) a
#       virtual key are never asked about and pass in each of the three states;
#       the proxy's log line of (b) and of (c) carries the token's identifier
#
# catalyst-api's part in P6 is a second proxy process, which answers the
# question 200 or 403 and logs what it was asked; it is started again with the
# other answer between two calls and then stopped. That catalyst-api itself
# gives the other answer as soon as the role changes is proven where the role is
# read (products/catalyst/bootstrap/api/internal/agenttoken,
# TestStandingFollowsThePerson).
#
# The back end is a second listener of the same proxy that answers 200 itself
# and writes one access-log line per request it gets, with the identity
# headers it received; a request that is not in that log never reached a back
# end. The key registry is the two entries the test makes, in the form of
# products/catalyst/bootstrap/api/internal/modelkeys (keyHash sha256:<hex>, the
# metadata organization, name, id, and the labels of the key's ConfigMap: an
# ordinary Organization's key agentgateway.dev/apikey, a child Sovereign's key
# that and openova.io/model-key-child); each listener gets the entries its
# rendered configMapSelector.matchLabels select, as the controller resolves
# them on a Sovereign, so a selector that stops telling a child's key from an
# ordinary one fails P5 (c).
#
# The binary is AGENTGATEWAY_BIN, else agentgateway on PATH, the release the
# chart pins (agentgateway v1.7.0). In CI (CI is set) a missing binary FAILS the
# test: the chart-tests jobs of chart-tests-pr.yaml and blueprint-release.yaml
# copy the binary out of the image values.yaml pins by digest and set
# AGENTGATEWAY_BIN, so a green job has run the rules. Outside CI a missing
# binary prints SKIP and passes. It needs helm, yq (only plain selections and index access, for the yq
# v4.44.3 of the release), openssl and curl, and binds ten free ports of
# 127.0.0.1 only.
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
BIN="${AGENTGATEWAY_BIN:-$(command -v agentgateway || true)}"
if [ -z "$BIN" ] || [ ! -x "$BIN" ]; then
  if [ -n "${CI:-}" ]; then
    echo "FAIL: credential-proxy: no agentgateway binary in CI (the job must set AGENTGATEWAY_BIN to the pinned binary)" >&2
    exit 1
  fi
  echo "[bp-model-gateway] SKIP credential-proxy: no agentgateway binary (set AGENTGATEWAY_BIN or put agentgateway on PATH)"
  exit 0
fi
for t in helm yq openssl curl; do
  command -v "$t" > /dev/null || { echo "FAIL: $t is not on PATH" >&2; exit 1; }
done
SLOT="$(cd "$CHART_DIR/../../.." && pwd)/clusters/_template/bootstrap-kit/81-bp-model-gateway.yaml"
[ -f "$SLOT" ] || { echo "FAIL: the slot file $SLOT must exist" >&2; exit 1; }
TMP="$(mktemp -d)"
PID=""
API_PID=""
stop() { [ -z "$1" ] || { kill "$1" 2> /dev/null || true; wait "$1" 2> /dev/null || true; }; }
cleanup() {
  stop "$PID"
  stop "$API_PID"
  rm -rf "$TMP"
}
trap cleanup EXIT
FAIL=0
fail() { echo "  FAIL  $1"; FAIL=1; }
pass() { echo "  ok    $1"; }
die() { echo "FAIL: $1" >&2; exit 1; }
echo "[bp-model-gateway] credential-proxy: $("$BIN" --version 2> /dev/null | yq -p json '.version' 2> /dev/null || echo "version unknown") at $BIN"

# The render, as tests/render.sh makes it for the primary region.
if ! ls "$CHART_DIR"/charts/*.tgz > /dev/null 2>&1; then
  had_lock=0; [ ! -e "$CHART_DIR/Chart.lock" ] || had_lock=1
  helm dependency build "$CHART_DIR" > /dev/null
  [ "$had_lock" = 1 ] || rm -f "$CHART_DIR/Chart.lock"
fi
yq ea 'select(.kind == "HelmRelease") | .spec.values' "$SLOT" \
  | sed -e 's|\${SECONDARY_HR_SUSPEND:=false}|false|g' -e 's|\${SOVEREIGN_FQDN}|t1.example.org|g' \
        -e 's|\${SOVEREIGN_REGION_KEY:-}|region-a|g' -e 's|\${[A-Z_]*:=\([^}]*\)}|\1|g' > "$TMP/v.yaml"
! grep -q '\${' "$TMP/v.yaml" || die "the slot values hold a substitution this test does not set"
helm template model-gateway "$CHART_DIR" --namespace model-gateway -f "$TMP/v.yaml" > "$TMP/gw.yaml"
yq 'select(.kind == "AgentgatewayPolicy" and .metadata.name == "model-auth")' "$TMP/gw.yaml" > "$TMP/auth.yaml"
[ -s "$TMP/auth.yaml" ] || die "the render has no AgentgatewayPolicy model-auth"
[ "$(yq '.spec.traffic.jwtAuthentication.providers | length' "$TMP/auth.yaml")" = 1 ] || die "model-auth must have one token provider"
ISSUER="$(yq '.spec.traffic.jwtAuthentication.providers[0].issuer' "$TMP/auth.yaml")"
AUDIENCE="$(yq '.spec.traffic.jwtAuthentication.providers[0].audiences[0]' "$TMP/auth.yaml")"
echo "  the render: token mode $(yq '.spec.traffic.jwtAuthentication.mode' "$TMP/auth.yaml"), key mode $(yq '.spec.traffic.apiKeyAuthentication.mode' "$TMP/auth.yaml"), issuer $ISSUER, audience $AUDIENCE"
# The question about the person behind a token: one rule, its address split into host and path.
[ "$(yq '.spec.traffic.extAuth.conditional | length' "$TMP/auth.yaml")" = 1 ] || die "model-auth must ask about the person behind a token by one rule (extAuth.conditional)"
STANDING_URL="$(yq '.spec.traffic.extAuth.conditional[0].policy.url' "$TMP/auth.yaml")"
STANDING_HOST="${STANDING_URL#http://}"; STANDING_PATH="/${STANDING_HOST#*/}"; STANDING_HOST="${STANDING_HOST%%/*}"
JWKS_HOST="$(yq '.spec.traffic.jwtAuthentication.providers[0].jwks.remote.backendRef | .name + "." + .namespace + ".svc.cluster.local:" + (.port | tostring)' "$TMP/auth.yaml")"
[ "$STANDING_HOST" = "$JWKS_HOST" ] || die "the question goes to $STANDING_HOST, the keys come from $JWKS_HOST"
API_SOURCE="$CHART_DIR/../../../products/catalyst/bootstrap/api/internal/agenttoken/standing.go"
grep -q -x -F "const StandingPath = \"$STANDING_PATH\"" "$API_SOURCE" || die "catalyst-api does not serve $STANDING_PATH ($API_SOURCE)"
[ "$(yq '.spec.traffic.extAuth.conditional[0].policy | has("cache")' "$TMP/auth.yaml")" = false ] || die "an answer about a person must not be kept"
echo "  the person behind a token is asked about at $STANDING_URL when $(yq '.spec.traffic.extAuth.conditional[0].condition' "$TMP/auth.yaml")"
# The listener children's policy, from the render with the route on.
helm template model-gateway "$CHART_DIR" --namespace model-gateway -f "$TMP/v.yaml" --set publish.enabled=true > "$TMP/gw-pub.yaml"
yq 'select(.kind == "AgentgatewayPolicy" and .metadata.name == "model-auth-children")' "$TMP/gw-pub.yaml" > "$TMP/children.yaml"
[ -s "$TMP/children.yaml" ] || die "the render with publish.enabled has no AgentgatewayPolicy model-auth-children"
[ "$(yq '.spec.traffic | has("jwtAuthentication")' "$TMP/children.yaml")" = false ] || die "model-auth-children must verify no token"
echo "  the render with the route on: model-auth-children key mode $(yq '.spec.traffic.apiKeyAuthentication.mode' "$TMP/children.yaml")"

# The signer key of the tokens and its key set; another key for the forged token.
b64url() { base64 -w 0 | tr '+/' '-_' | tr -d '='; }
openssl genrsa -out "$TMP/signer.pem" 2048 2> /dev/null
openssl genrsa -out "$TMP/other.pem" 2048 2> /dev/null
modulus="$(openssl rsa -in "$TMP/signer.pem" -noout -modulus | sed 's/^Modulus=//')"
N="$(printf '%b' "$(printf '%s' "$modulus" | sed 's/../\\x&/g')" | b64url)"
printf '{"keys":[{"kty":"RSA","use":"sig","alg":"RS256","kid":"k1","n":"%s","e":"AQAB"}]}\n' "$N" > "$TMP/jwks.json"
# token <key file> <claims JSON>: an RS256 token with kid k1.
token() {
  local in
  in="$(printf '{"alg":"RS256","typ":"JWT","kid":"k1"}' | b64url).$(printf '%s' "$2" | b64url)"
  printf '%s.%s' "$in" "$(printf '%s' "$in" | openssl dgst -sha256 -sign "$1" -binary | b64url)"
}
now="$(date +%s)"
claims() { printf '{"iss":"%s","aud":["%s","platform-tools"],"sub":"agent:acme/correlator","typ":"agent","org_id":"acme","agent":"correlator","iat":%s,"exp":%s}' "$ISSUER" "$AUDIENCE" "$((now - 60))" "$1"; }
GOOD="$(token "$TMP/signer.pem" "$(claims $((now + 1800)))")"
person_claims() { claims "$1" | sed 's|}$|,"jti":"person-token-0001","acting_person":{"email":"person@example.org","tier":"admin"}}|'; }
PERSON="$(token "$TMP/signer.pem" "$(person_claims $((now + 1800)))")"
FORGED="$(token "$TMP/other.pem" "$(claims $((now + 1800)))")"
EXPIRED="$(token "$TMP/signer.pem" "$(claims $((now - 600)))")"
KEY="ovk_ABCDEFGHIJKLMNOPQRSTUVWXYZ234567ABCDEFGH"
UNKNOWN="ovk_QRSTUVWXYZ234567ABCDEFGHIJKLMNOPQRSTUVWX"
HASH="sha256:$(printf '%s' "$KEY" | sha256sum | cut -d ' ' -f 1)"
CHILD_KEY="ovk_234567ABCDEFGHIJKLMNOPQRSTUVWXYZ234567AB"
CHILD_HASH="sha256:$(printf '%s' "$CHILD_KEY" | sha256sum | cut -d ' ' -f 1)"
CHILD_ORG="0sovereign-$(printf '%s' 'child.t1.example.org' | sha256sum | cut -c 1-40)"
# The registry: <labels k=v,k=v> <keyHash> <organization> <name> <id>, one key a line.
REGISTRY="agentgateway.dev/apikey=true $HASH acme-apps cortex 01JSPIKE00000000000000AIP0
agentgateway.dev/apikey=true,openova.io/model-key-child=true $CHILD_HASH $CHILD_ORG child-sovereign 01JSPIKE00000000000000AIP1"
# selected <policy file> <out file>: the registry entries whose labels hold every pair of the
# policy's rendered configMapSelector.matchLabels, as the proxy's keys list.
selected() {
  local sel labels hash org name id pair ok out=""
  [ "$(yq '.spec.traffic.apiKeyAuthentication.configMapSelector | has("matchExpressions")' "$1")" = false ] \
    || die "$1: the key selector has matchExpressions, which this test does not resolve"
  sel="$(yq '.spec.traffic.apiKeyAuthentication.configMapSelector.matchLabels | to_entries | .[] | .key + "=" + .value' "$1")"
  [ -n "$sel" ] || die "$1: the key selector has no matchLabels"
  while read -r labels hash org name id; do
    ok=1
    for pair in $sel; do case ",$labels," in *",$pair,"*) ;; *) ok=0 ;; esac; done
    [ "$ok" = 0 ] || out="$out${out:+,}{\"keyHash\":\"$hash\",\"metadata\":{\"organization\":\"$org\",\"name\":\"$name\",\"id\":\"$id\"}}"
  done <<< "$REGISTRY"
  printf '[%s]\n' "$out" > "$2"
  echo "  $(yq '.metadata.name' "$1") selects $(printf '%s' "$sel" | tr '\n' ' ')-> $(yq 'length' "$2") key(s)"
}
selected "$TMP/auth.yaml" "$TMP/keys.json"
selected "$TMP/children.yaml" "$TMP/children-keys.json"

# Ten free ports: the gateway, the back end, admin, readiness, stats, the listener children, and
# four of catalyst-api's stand-in: its listener, admin, readiness, stats.
free() { ! (exec 3<> "/dev/tcp/127.0.0.1/$1") 2> /dev/null; }
ok=0
for _ in 1 2 3 4 5 6 7 8 9 10; do
  base=$((20000 + RANDOM % 1200 * 10))
  ok=1; for p in 0 1 2 3 4 5 6 7 8 9; do free $((base + p)) || ok=0; done
  [ "$ok" = 0 ] || break
done
[ "$ok" = 1 ] || die "found no ten free ports"
GW=$base BACK=$((base + 1)) READY=$((base + 3)) CHILD=$((base + 5)) API=$((base + 6))

# The proxy's configuration: the route llm with the rendered policy, its back end the
# second listener, which answers 200 itself (directResponse) and logs what it got.
export ISSUER AUDIENCE HASH GW BACK JWKS="$TMP/jwks.json" BACKEND="127.0.0.1:$BACK"
export ADMIN="127.0.0.1:$((base + 2))" READINESS="127.0.0.1:$READY" STATS="127.0.0.1:$((base + 4))"
yq -n '{"config": {"adminAddr": strenv(ADMIN), "readinessAddr": strenv(READINESS), "statsAddr": strenv(STATS)},
  "frontendPolicies": {"accessLog": {"add": {
    "rid": "default(request.headers[\"x-request-id\"], \"\")",
    "org": "default(request.headers[\"x-openova-organization\"], \"\")",
    "principal": "default(request.headers[\"x-openova-principal\"], \"\")",
    "kind": "default(request.headers[\"x-openova-principal-kind\"], \"\")",
    "authz": "\"authorization\" in request.headers ? \"present\" : \"absent\""}}},
  "binds": [
    {"port": env(GW), "listeners": [{"protocol": "HTTP", "routes": [{"name": "llm", "backends": [{"host": strenv(BACKEND)}], "policies": {}}]}]},
    {"port": env(BACK), "listeners": [{"protocol": "HTTP", "routes": [{"name": "meter", "policies": {"directResponse": {"status": 200, "body": "metered"}}}]}]}]}' > "$TMP/log.yaml"
# What the chart adds to the proxy's log line.
doc="$TMP/access-log.yaml"
yq 'select(.kind == "AgentgatewayPolicy" and .metadata.name == "model-access-log")' "$TMP/gw.yaml" > "$doc"
[ -s "$doc" ] || die "the render has no AgentgatewayPolicy model-access-log"
yq '.spec.frontend.accessLog.attributes.add | map({"key": .name, "value": .expression}) | from_entries' "$doc" > "$TMP/log-add.yaml"
LOG_ADD="$TMP/log-add.yaml" yq '.frontendPolicies.accessLog.add *= load(strenv(LOG_ADD))' "$TMP/log.yaml" > "$TMP/base.yaml"
# The policy part, from the render: modes in the lower case of the proxy's own file.
# The address of the question becomes the stand-in's; failureMode Allow or Deny as the controller
# maps FailOpen and FailClosed.
export STANDING_PATH STANDIN="127.0.0.1:$API" UNANSWERED=deny
[ "$(yq '.spec.traffic.extAuth.conditional[0].policy.failureMode // "FailClosed"' "$TMP/auth.yaml")" = FailClosed ] || UNANSWERED=allow
KEYS="$TMP/keys.json" yq '{
  "extAuthz": {"conditional": [{"condition": .spec.traffic.extAuth.conditional[0].condition, "host": strenv(STANDIN),
    "failureMode": strenv(UNANSWERED),
    "protocol": {"http": {"path": "\"" + strenv(STANDING_PATH) + "\"", "addRequestHeaders": (.spec.traffic.extAuth.conditional[0].policy.http.addRequestHeaders // {})}}}]},
  "jwtAuth": {"mode": (.spec.traffic.jwtAuthentication.mode | downcase), "preserveToken": (.spec.traffic.jwtAuthentication.preserveToken // false), "issuer": .spec.traffic.jwtAuthentication.providers[0].issuer,
    "audiences": .spec.traffic.jwtAuthentication.providers[0].audiences, "jwks": {"file": strenv(JWKS)}},
  "apiKey": {"mode": (.spec.traffic.apiKeyAuthentication.mode | downcase), "location": .spec.traffic.apiKeyAuthentication.location,
    "keys": load(strenv(KEYS))},
  "transformations": {"request": {"set": (.spec.traffic.transformation.request.set | map({"key": .name, "value": .value}) | from_entries),
    "remove": (.spec.traffic.transformation.request.remove // [])}}}' "$TMP/auth.yaml" > "$TMP/policies.yaml"
export CHILD KEYS="$TMP/children-keys.json"
yq '{
  "apiKey": {"mode": (.spec.traffic.apiKeyAuthentication.mode | downcase), "location": .spec.traffic.apiKeyAuthentication.location,
    "keys": load(strenv(KEYS))},
  "transformations": {"request": {"set": (.spec.traffic.transformation.request.set | map({"key": .name, "value": .value}) | from_entries),
    "remove": (.spec.traffic.transformation.request.remove // [])}}}' "$TMP/children.yaml" > "$TMP/children-policies.yaml"
# The route children: a third bind, its back end the same second listener.
POLICIES="$TMP/policies.yaml" CPOLICIES="$TMP/children-policies.yaml" yq '.binds[0].listeners[0].routes[0].policies = load(strenv(POLICIES))
  | .binds += [{"port": env(CHILD), "listeners": [{"protocol": "HTTP", "routes": [{"name": "children", "backends": [{"host": strenv(BACKEND)}], "policies": load(strenv(CPOLICIES))}]}]}]' "$TMP/base.yaml" > "$TMP/config.yaml"
[ "$(yq '.binds[0].listeners[0].routes[0].policies.apiKey.location.expression' "$TMP/config.yaml")" = "$(yq '.spec.traffic.apiKeyAuthentication.location.expression' "$TMP/auth.yaml")" ] \
  || die "the proxy configuration does not carry the rendered location expression"

# api <status> <body>: catalyst-api's stand-in, started again with this answer to a GET of the path;
# anything else is 404. Each line of its log is one question.
export API API_ADMIN="127.0.0.1:$((API + 1))" API_READY="127.0.0.1:$((API + 2))" API_STATS="127.0.0.1:$((API + 3))"
api() {
  stop "$API_PID"; API_PID=""
  STATUS="$1" BODY="$2" yq -n '{"config": {"adminAddr": strenv(API_ADMIN), "readinessAddr": strenv(API_READY), "statsAddr": strenv(API_STATS)},
    "frontendPolicies": {"accessLog": {"add": {
      "bearer": "default(request.headers[\"authorization\"], \"\")",
      "forged": "\"x-openova-organization\" in request.headers ? \"present\" : \"absent\""}}},
    "binds": [{"port": env(API), "listeners": [{"protocol": "HTTP", "routes": [{"name": "standing",
      "matches": [{"path": {"exact": strenv(STANDING_PATH)}, "method": "GET"}],
      "policies": {"directResponse": {"status": env(STATUS), "body": strenv(BODY)}}}]}]}]}' > "$TMP/api.yaml"
  SESSION_KEY="$(openssl rand -hex 32)" "$BIN" -f "$TMP/api.yaml" >> "$TMP/api.log" 2>&1 &
  API_PID=$!
  ready_at "$API_READY" "$API_PID" "$TMP/api.log"
}
# ready_at <readiness address> <pid> <log>: waits until that proxy is ready.
ready_at() {
  local _
  for _ in $(seq 1 100); do
    ! curl -fsS -o /dev/null "http://$1/healthz/ready" 2> /dev/null || return 0
    kill -0 "$2" 2> /dev/null || break
    sleep 0.1
  done
  cat "$3" >&2; die "a proxy did not get ready"
}
api 200 '{"stands":true}'

SESSION_KEY="$(openssl rand -hex 32)" "$BIN" -f "$TMP/config.yaml" > "$TMP/agw.log" 2>&1 &
PID=$!
ready_at "$READINESS" "$PID" "$TMP/agw.log"

# call <case id> [<Authorization value>|-] [<port>]: one POST through the gateway (the route llm,
# or the one on <port>) with forged identity headers and the request id cred-<case id>-0001;
# "-" sends no Authorization header.
call() {
  local id="cred-$1-0001" auth=(-H "Authorization: ${2:-}")
  [ "${2:--}" != "-" ] || auth=()
  curl -sS -o "$TMP/body-$1" -w '%{http_code}' -X POST "http://127.0.0.1:${3:-$GW}/v1/chat/completions" \
    -H 'Content-Type: application/json' -H "X-Request-Id: $id" "${auth[@]}" \
    -H 'X-Openova-Organization: forged' -H 'X-Openova-Principal: forged' -H 'X-Openova-Principal-Kind: forged' \
    -d '{"model":"conformance-echo","messages":[{"role":"user","content":"probe"}]}' > "$TMP/status-$1" || echo 000 > "$TMP/status-$1"
}
call p1 "Bearer $GOOD"
call p2 "Bearer $KEY"
call p3 "bearer $KEY"
call a -
call b "Bearer "
call c "Bearer not-a-token"
call d "Bearer $FORGED"
call e "Bearer $EXPIRED"
call f "Bearer $UNKNOWN"
call c1 "Bearer $CHILD_KEY" "$CHILD"
call c2 "Bearer $GOOD" "$CHILD"
call c3 "Bearer $KEY" "$CHILD"
call c4 - "$CHILD"
# P6: one token of a person, one without and a key, while the person has the role, after the role
# was lowered, and while catalyst-api does not answer.
call s1 "Bearer $PERSON"
api 403 '{"error":"acting-person-not-admin"}'
call s2 "Bearer $PERSON"
call s2t "Bearer $GOOD"
call s2k "Bearer $KEY"
stop "$API_PID"; API_PID=""
call s3 "Bearer $PERSON"
call s3t "Bearer $GOOD"
call s3k "Bearer $KEY"
# The log is read after the proxy stopped, so every line of it is written.
stop "$PID"; PID=""
grep -F 'route=default/meter' "$TMP/agw.log" > "$TMP/meter.log" || true
seen() { grep -F "rid=\"cred-$1-0001\"" "$TMP/meter.log" || true; }
field() { printf '%s\n' "$1" | grep -o " $2=\"[^\"]*\"" | sed -e "s/^ $2=\"//" -e 's/"$//'; }

echo "[bp-model-gateway] P1-P3: a valid agent token or a registered key is accepted"
# accepted <case> <what> <organization> <principal> <kind>
accepted() {
  local status line
  status="$(cat "$TMP/status-$1")"; line="$(seen "$1")"
  if [ "$status" != 200 ]; then fail "$2: answered $status, want 200 ($(cat "$TMP/body-$1"))"; return; fi
  if [ "$(printf '%s' "$line" | grep -c . || true)" != 1 ]; then fail "$2: answered 200 and the back end logged $(printf '%s' "$line" | grep -c . || true) requests of it, want 1"; return; fi
  got="$(field "$line" org) $(field "$line" principal) $(field "$line" kind) $(field "$line" authz)"
  if [ "$got" = "$3 $4 $5 absent" ]; then pass "$2: 200; the back end got organization $3, principal $4, kind $5, no Authorization"
  else fail "$2: the back end got organization, principal, kind, Authorization '$got', want '$3 $4 $5 absent'"; fi
}
accepted p1 "P1 a valid agent token" acme correlator agent
accepted p2 "P2 a registered virtual key" acme-apps cortex application
accepted p3 "P3 the registered key after lower-case bearer" acme-apps cortex application

echo "[bp-model-gateway] P4: every other request is 401 and reaches no back end"
# refused <case> <what>
refused() {
  local status
  status="$(cat "$TMP/status-$1")"
  if [ "$status" != 401 ]; then fail "$2: answered $status, want 401"
  elif [ -n "$(seen "$1")" ]; then fail "$2: answered 401 and reached the back end"
  else pass "$2: 401 '$(head -c 80 "$TMP/body-$1")', no back end reached"; fi
}
refused a "(a) no Authorization header"
refused b "(b) Bearer and an empty value"
refused c "(c) a malformed token"
refused d "(d) a token signed by another key"
refused e "(e) an expired token of the right issuer and key"
refused f "(f) an ovk_ key that is not in the registry"

echo "[bp-model-gateway] P5: the listener children admits a child Sovereign's key and nothing else"
accepted c1 "P5 (a) a child Sovereign's key" "$CHILD_ORG" child-sovereign application
refused c2 "P5 (b) a valid agent token of this Sovereign"
refused c3 "P5 (c) the key of an ordinary Organization"
refused c4 "P5 (d) no Authorization header"

echo "[bp-model-gateway] P6: a token of a person holds as long as the person's role, at each request"
# lowered <case> <what> <text of the answer>: 403 with that text, no back end reached, and one line
# of the proxy's log with the status and the token's identifier.
lowered() {
  local status
  status="$(cat "$TMP/status-$1")"
  if [ "$status" != 403 ]; then fail "$2: answered $status, want 403"
  elif ! grep -q -F "$3" "$TMP/body-$1"; then fail "$2: answered '$(head -c 80 "$TMP/body-$1")', want '$3'"
  elif [ -n "$(seen "$1")" ]; then fail "$2: answered 403 and reached the back end"
  else pass "$2: 403 '$(head -c 80 "$TMP/body-$1")', no back end reached"; fi
}
accepted s1 "(a) a token of a person who has the role" acme correlator agent
lowered s2 "(b) the same token after the role was lowered" acting-person-not-admin
lowered s3 "(c) the same token while catalyst-api does not answer" "authorization failed"
accepted s2t "(d) a token without a person, role lowered" acme correlator agent
accepted s3t "(d) a token without a person, no catalyst-api" acme correlator agent
accepted s2k "(e) a virtual key, role lowered" acme-apps cortex application
accepted s3k "(e) a virtual key, no catalyst-api" acme-apps cortex application
asked="$(grep -F 'route=default/standing' "$TMP/api.log" | grep -c . || true)"
right="$(grep -F 'route=default/standing' "$TMP/api.log" | grep -F "bearer=\"Bearer $PERSON\"" | grep -F 'forged="absent"' | grep -c -F "http.method=GET" || true)"
if [ "$asked $right" = "2 2" ] && [ "$(grep -c 'http.path=' "$TMP/api.log" || true)" = 2 ]; then pass "catalyst-api was asked twice, for the requests (a) and (b): GET $STANDING_PATH with the token as Bearer, without the caller's identity headers"
else fail "catalyst-api was asked $asked times, $right of them right, want 2 and 2: $(grep 'http.path=' "$TMP/api.log" | cut -c 1-300)"; fi
logged="$(grep -F 'route=default/llm' "$TMP/agw.log" | grep -F 'http.status=403' | grep -c -F 'tokenId="person-token-0001"' || true)"
if [ "$logged" = 2 ]; then pass "the proxy's log has one line for each of the two refusals, with the token's identifier"
else fail "the proxy's log has $logged lines of a refusal with the token's identifier, want 2"; fi
n="$(grep -c . "$TMP/meter.log" || true)"
if [ "$n" = 9 ]; then pass "the back end got 9 requests, the accepted ones"; else fail "the back end got $n requests, want 9 (P1 to P3, P5 (a), P6 (a), (d) and (e))"; fi

if [ "$FAIL" != 0 ]; then
  echo "--- the proxy's log"; cat "$TMP/agw.log"
  echo "--- the log of catalyst-api's stand-in"; cat "$TMP/api.log"
  echo "FAIL: credential-proxy"
  exit 1
fi
echo "PASS: credential-proxy"
