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
#
# The back end is a second listener of the same proxy that answers 200 itself
# and writes one access-log line per request it gets, with the identity
# headers it received; a request that is not in that log never reached a back
# end. The key registry is the one entry the test makes, in the form of
# products/catalyst/bootstrap/api/internal/modelkeys (keyHash sha256:<hex> and
# the metadata organization, name, id), given inline instead of through the
# ConfigMap selector the controller resolves on a Sovereign.
#
# The binary is AGENTGATEWAY_BIN, else agentgateway on PATH, the release the
# chart pins (agentgateway v1.7.0). Without it the test prints SKIP and passes:
# CI's runners carry no agentgateway, so there it proves nothing and says so.
# It needs helm, yq (only plain selections and index access, for the yq
# v4.44.3 of the release), openssl and curl, and binds six free ports of
# 127.0.0.1 only.
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
BIN="${AGENTGATEWAY_BIN:-$(command -v agentgateway || true)}"
if [ -z "$BIN" ] || [ ! -x "$BIN" ]; then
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
cleanup() {
  if [ -n "$PID" ]; then kill "$PID" 2> /dev/null || true; wait "$PID" 2> /dev/null || true; fi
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
        -e 's|\${SOVEREIGN_REGION_KEY:-}|region-a|g' > "$TMP/v.yaml"
! grep -q '\${' "$TMP/v.yaml" || die "the slot values hold a substitution this test does not set"
helm template model-gateway "$CHART_DIR" --namespace model-gateway -f "$TMP/v.yaml" > "$TMP/gw.yaml"
yq 'select(.kind == "AgentgatewayPolicy" and .metadata.name == "model-auth")' "$TMP/gw.yaml" > "$TMP/auth.yaml"
[ -s "$TMP/auth.yaml" ] || die "the render has no AgentgatewayPolicy model-auth"
[ "$(yq '.spec.traffic.jwtAuthentication.providers | length' "$TMP/auth.yaml")" = 1 ] || die "model-auth must have one token provider"
ISSUER="$(yq '.spec.traffic.jwtAuthentication.providers[0].issuer' "$TMP/auth.yaml")"
AUDIENCE="$(yq '.spec.traffic.jwtAuthentication.providers[0].audiences[0]' "$TMP/auth.yaml")"
echo "  the render: token mode $(yq '.spec.traffic.jwtAuthentication.mode' "$TMP/auth.yaml"), key mode $(yq '.spec.traffic.apiKeyAuthentication.mode' "$TMP/auth.yaml"), issuer $ISSUER, audience $AUDIENCE"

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
FORGED="$(token "$TMP/other.pem" "$(claims $((now + 1800)))")"
EXPIRED="$(token "$TMP/signer.pem" "$(claims $((now - 600)))")"
KEY="ovk_ABCDEFGHIJKLMNOPQRSTUVWXYZ234567ABCDEFGH"
UNKNOWN="ovk_QRSTUVWXYZ234567ABCDEFGHIJKLMNOPQRSTUVWX"
HASH="sha256:$(printf '%s' "$KEY" | sha256sum | cut -d ' ' -f 1)"

# Six free ports: the gateway, the back end, admin, readiness, stats, and one spare.
free() { ! (exec 3<> "/dev/tcp/127.0.0.1/$1") 2> /dev/null; }
ok=0
for _ in 1 2 3 4 5 6 7 8 9 10; do
  base=$((20000 + RANDOM % 2000 * 6))
  ok=1; for p in 0 1 2 3 4 5; do free $((base + p)) || ok=0; done
  [ "$ok" = 0 ] || break
done
[ "$ok" = 1 ] || die "found no six free ports"
GW=$base BACK=$((base + 1)) READY=$((base + 3))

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
    {"port": env(BACK), "listeners": [{"protocol": "HTTP", "routes": [{"name": "meter", "policies": {"directResponse": {"status": 200, "body": "metered"}}}]}]}]}' > "$TMP/base.yaml"
# The policy part, from the render: modes in the lower case of the proxy's own file.
yq '{
  "jwtAuth": {"mode": (.spec.traffic.jwtAuthentication.mode | downcase), "issuer": .spec.traffic.jwtAuthentication.providers[0].issuer,
    "audiences": .spec.traffic.jwtAuthentication.providers[0].audiences, "jwks": {"file": strenv(JWKS)}},
  "apiKey": {"mode": (.spec.traffic.apiKeyAuthentication.mode | downcase), "location": .spec.traffic.apiKeyAuthentication.location,
    "keys": [{"keyHash": strenv(HASH), "metadata": {"organization": "acme-apps", "name": "cortex", "id": "01JSPIKE00000000000000AIP0"}}]},
  "transformations": {"request": {"set": (.spec.traffic.transformation.request.set | map({"key": .name, "value": .value}) | from_entries),
    "remove": (.spec.traffic.transformation.request.remove // [])}}}' "$TMP/auth.yaml" > "$TMP/policies.yaml"
POLICIES="$TMP/policies.yaml" yq '.binds[0].listeners[0].routes[0].policies = load(strenv(POLICIES))' "$TMP/base.yaml" > "$TMP/config.yaml"
[ "$(yq '.binds[0].listeners[0].routes[0].policies.apiKey.location.expression' "$TMP/config.yaml")" = "$(yq '.spec.traffic.apiKeyAuthentication.location.expression' "$TMP/auth.yaml")" ] \
  || die "the proxy configuration does not carry the rendered location expression"

SESSION_KEY="$(openssl rand -hex 32)" "$BIN" -f "$TMP/config.yaml" > "$TMP/agw.log" 2>&1 &
PID=$!
ready=0
for _ in $(seq 1 100); do
  if curl -fsS -o /dev/null "http://$READINESS/healthz/ready" 2> /dev/null; then ready=1; break; fi
  kill -0 "$PID" 2> /dev/null || break
  sleep 0.1
done
[ "$ready" = 1 ] || { cat "$TMP/agw.log" >&2; die "the proxy did not get ready"; }

# call <case id> [<Authorization value>|-]: one POST through the gateway with forged identity
# headers and the request id cred-<case id>-0001; "-" sends no Authorization header.
call() {
  local id="cred-$1-0001" auth=(-H "Authorization: ${2:-}")
  [ "${2:--}" != "-" ] || auth=()
  curl -sS -o "$TMP/body-$1" -w '%{http_code}' -X POST "http://127.0.0.1:$GW/v1/chat/completions" \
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
# The log is read after the proxy stopped, so every line of it is written.
kill "$PID" 2> /dev/null || true
wait "$PID" 2> /dev/null || true
PID=""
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
n="$(grep -c . "$TMP/meter.log" || true)"
if [ "$n" = 3 ]; then pass "the back end got 3 requests, the accepted ones"; else fail "the back end got $n requests, want 3 (P1 to P3)"; fi

if [ "$FAIL" != 0 ]; then
  echo "--- the proxy's log"; cat "$TMP/agw.log"
  echo "FAIL: credential-proxy"
  exit 1
fi
echo "PASS: credential-proxy"
