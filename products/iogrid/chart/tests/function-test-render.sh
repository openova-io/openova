#!/usr/bin/env bash
# Render check of the function test of bp-iogrid (templates/tests/function-test.yaml, templates/function-test-access.yaml). The contract is
# docs/RUNBOOKS.md section 4.5; scripts/check-function-test.py checks it. Here also: the pod runs the
# script of files/function-test.js with the files and addresses it reads, and reaches what it tests. Then the script runs
# against a stand-in for everything it asks: with the right answers it passes, and each wrong one turns it red.
# Needs helm, yq, jq, Node 22 and python3 with PyYAML (the checker).
set -euo pipefail

CHART="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
CHECK="$(cd "$CHART/../../.." && pwd)/scripts/check-function-test.py"
CI="$CHART/ci/render-values.yaml"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }

python3 "$CHECK" --self-test > "$TMP/self-test.txt" || { cat "$TMP/self-test.txt" >&2; fail "check-function-test.py --self-test failed"; }

echo "[function-test] Case 1: the complete render carries the test"
helm template grid "$CHART" -n default -f "$CI" > "$TMP/on.yaml"
python3 "$CHECK" --chart bp-iogrid --release grid < "$TMP/on.yaml"
# The Job's Pod, with the labels it gets
yq 'select(.kind == "Job" and .metadata.name == "grid-function-test") | .spec.template' "$TMP/on.yaml" > "$TMP/pod.yaml"
# Why a run failed is the message of its container: the line that an installation reads.
[ "$(yq '.spec.containers[0].terminationMessagePolicy' "$TMP/pod.yaml")" = FallbackToLogsOnError ] || fail "a failed run does not leave its last line"
yq '.spec.containers[0].args[1]' "$TMP/pod.yaml" > "$TMP/script.js"
[ "$(cat "$TMP/script.js")" = "$(cat "$CHART/files/function-test.js")" ] || fail "the pod runs another script than files/function-test.js"
[ "$(yq '.spec.containers[0].env[] | .name + "=" + .value' "$TMP/pod.yaml" | tr '\n' ' ')" = "RELEASE=grid BUILDS=off CACHE=grid-cache-rtz-a-valkey:6379 CACHE_FILE=/var/run/secrets/iogrid-cache/password EVENTS=grid-events-rtz-a-nats:4222 EVENTS_USER=product EVENTS_FILE=/var/run/secrets/iogrid-events/password " ] || fail "the script does not get the release, the two servers and the state of builds"
if grep -q -F '$$' "$TMP/script.js" || grep -q -F '$(' "$TMP/script.js"; then fail "the script holds two dollar signs in a row or one before a bracket: Kubernetes changes both"; fi
class="$(yq '.spec.volumes[] | select(.name == "files") | .csi.volumeAttributes.secretProviderClass' "$TMP/pod.yaml")"
[ "$(CLASS="$class" yq 'select(.kind == "SecretProviderClass" and .metadata.name == strenv(CLASS)) | .spec.parameters.objects' "$TMP/on.yaml" | grep -o 'objectName: [a-z-]*' | tr '\n' ' ')" = "objectName: service-token " ] \
  || fail "the test does not get exactly the service token"
theirs() { S="$1" yq '.spec.volumes[] | select(.name == strenv(S)) | .csi.volumeAttributes.secretProviderClass' "$TMP/pod.yaml"; S="$1" yq '.spec.containers[0].volumeMounts[] | select(.name == strenv(S)) | .mountPath' "$TMP/pod.yaml"; }
[ "$(theirs events | tr '\n' ' ')" = "grid-events-rtz-a-nats-client /var/run/secrets/iogrid-events " ] || fail "the test does not get the password of the event server from the class that comes with it"
[ "$(theirs cache | tr '\n' ' ')" = "grid-cache-rtz-a-valkey-password /var/run/secrets/iogrid-cache " ] || fail "the test does not get the password of the cache from the class that comes with it"
[ "$(yq '.metadata.labels."grid-cache-rtz-a-valkey-client"' "$TMP/pod.yaml")" = true ] || fail "the test does not carry the label that the cache wants to see"
# The script plays a caller from outside: with the same mark that every public route writes.
mark="$(yq -N 'select(.kind == "HTTPRoute") | .spec.rules[].filters[].requestHeaderModifier.set[] | .name + "=" + .value' "$TMP/on.yaml" | sort -u | tr '[:upper:]' '[:lower:]')"
[ "$mark" = "x-iogrid-from-outside=1" ] || fail "the public routes write another mark: $mark"
grep -qF "headers[\"${mark%=*}\"] = \"${mark#*=}\"" "$TMP/script.js" || fail "the script does not send the mark of the public routes"
[ "$(grep 'outside: true' "$TMP/script.js" | grep -vc /v1/xcode-versions)" = 6 ] || fail "the script does not call all six services that take the token as from outside"
# Whoever runs the test for an Organization may start a Job and nothing else, so everything it needs belongs to the release.
[ "$(yq -N 'select(.metadata.annotations."helm.sh/hook" != null) | .kind + " " + .metadata.name + " " + .metadata.annotations."helm.sh/hook"' "$TMP/on.yaml" | grep -v secrets-birth | tr '\n' ',')" = "Job grid-function-test test," ] \
  || fail "something else than the Job is a hook of the test"
yq -N 'select(.metadata.annotations."helm.sh/hook" == null) | .kind + " " + .metadata.name' "$TMP/on.yaml" > "$TMP/released"
for needed in "ServiceAccount grid-function-test" "NetworkPolicy grid-function-test" "NetworkPolicy grid-function-test-in" "SecretProviderClass $class"; do
  grep -qxF "$needed" "$TMP/released" || fail "$needed is no object of the release"
done
[ "$(yq '.metadata.labels."app.kubernetes.io/component"' "$TMP/pod.yaml")" = "function-test" ] || fail "a Service would select the test Pod"
# Every service the script waits for exists, and both policies name it.
grep -o 'const names = .*' "$TMP/script.js" | grep -oE '"[a-z-]+"' | tr -d '"' > "$TMP/names"
printf 'web\nadmin\n' >> "$TMP/names"
[ "$(wc -l < "$TMP/names")" = 10 ] || fail "the script waits for other services than expected"
while read -r name; do
  [ "$(yq "select(.kind == \"Service\" and .metadata.name == \"grid-$name\") | .metadata.name" "$TMP/on.yaml")" = "grid-$name" ] || fail "no Service grid-$name"
done < "$TMP/names"
for policy in grid-function-test grid-function-test-in; do
  yq -o=json -I=0 "select(.kind == \"NetworkPolicy\" and .metadata.name == \"$policy\")" "$TMP/on.yaml" | jq -r '.. | objects | select(has("operator")) | .values[]' | sort > "$TMP/reached"
  diff <(sort "$TMP/names") "$TMP/reached" > /dev/null || fail "$policy names other workloads than the script calls"
done

echo "[function-test] Case 2: it reaches the cache and the event server, also those in another namespace whose passwords are stored"
# <render>: what it reaches beside the DNS server and the services, as <namespace>/<labels>:<port>
reaches() { yq -o=json -I=0 'select(.kind == "NetworkPolicy" and .metadata.name == "grid-function-test")' "$1" | jq -r '[.spec.egress[2:][] | .ports[0].port as $p | .to | if length == 1 then .[0] else error("more than one") end
  | "\(.namespaceSelector.matchLabels["kubernetes.io/metadata.name"])/\(.podSelector.matchLabels | to_entries | map("\(.key)=\(.value)") | join(",")):\($p)"] | join(" ")'; }
[ "$(reaches "$TMP/on.yaml")" = "default/app.kubernetes.io/instance=grid-cache-rtz-a:6379 default/app.kubernetes.io/instance=grid-events-rtz-a:4222" ] || fail "the test cannot reach the two servers, or more than them"
helm template grid "$CHART" -n default -f "$CI" --set cache.host=cache.other.svc --set cache.namespace=other --set-json 'cache.podLabels={"app":"cache"}' \
  --set cache.passwordClass= --set cache.credential=cache --set cache.port=6380 --set cache.clientLabels=null --set events.host=events.other.svc --set events.namespace=other --set-json 'events.podLabels={"app":"events"}' \
  --set events.username=grid --set events.passwordClass= --set events.credential=events --set events.port=4223 > "$TMP/other.yaml"
python3 "$CHECK" --chart bp-iogrid --release grid < "$TMP/other.yaml"
[ "$(reaches "$TMP/other.yaml")" = "other/app=cache:6380 other/app=events:4223" ] || fail "the test cannot reach the servers of another namespace"
[ "$(yq 'select(.kind == "Job" and .metadata.name == "grid-function-test") | .spec.template.spec.containers[0].env[] | select(.name == "*_FILE") | .value' "$TMP/other.yaml" | tr '\n' ' ')" = "/var/run/secrets/iogrid/cache-password /var/run/secrets/iogrid/events-password " ] || fail "the test does not read the stored passwords"
echo "[function-test] Case 3: nothing bound, no test"
helm template grid "$CHART" -n default > "$TMP/off.yaml"
python3 "$CHECK" --chart bp-iogrid --release grid --absent < "$TMP/off.yaml"

echo "[function-test] Case 4: the script judges the answers"
# Loaded before the script. WRONG=<n>: the n-th answer is a wrong one, a refusal in the place of a success and the other
# way round. LOST=<what>: the answers are right but for this one thing, or this service is never ready. A pause ends at once.
cat > "$TMP/standin.cjs" <<'STANDIN'
const net = require("node:net"), fs = require("node:fs"), { EventEmitter } = require("node:events");
const { WRONG, LOST, COUNT } = process.env;
let now = 0, asked = 0, checks = 5, challenge, workspace, key, alarm;
const wrong = () => ++asked === Number(WRONG);
Date.now = () => now;
globalThis.setTimeout = (next, ms) => { now += ms; return setImmediate(next); };
// A service that never answers: the bound of a whole run comes after a moment, the one of a single call never.
if (LOST === "an answer") {
  const timeout = AbortSignal.timeout.bind(AbortSignal);
  AbortSignal.timeout = (ms) => timeout(ms === 290_000 ? 200 : 3_600_000);
  setInterval(() => {}, 1000);
}
const read = fs.readFileSync;
fs.readFileSync = (file, ...more) => (String(file).startsWith("/var/run/secrets/") ? `value of ${file}\n` : read(file, ...more));
process.on("exit", () => fs.writeFileSync(COUNT, String(asked)));

function right(service, method, path, headers, body) {
  if (path === "/v1/xcode-versions") return [403, { error: LOST === "the word" ? "" : "builds_off" }];
  if (path === "/account") return [200];
  if (path === "/api/auth/csrf") return [200, { csrfToken: LOST === "the start of a sign-in" ? "" : "x" }];
  if (path === "/v1/auth/siws/start") { challenge = `iogrid:identity:siws:${body.wallet_address}`; return [200]; }
  if (headers.authorization !== "Bearer value of /var/run/secrets/iogrid/service-token" || headers["x-iogrid-from-outside"]) return [401];
  const admin = headers["x-iogrid-user-roles"] === "ADMIN", list = (one, name) => (one && LOST !== name ? [one] : []);
  switch (`${method} ${service}${path}`) {
    case "POST identity-svc/internal/v1/users/sign-in": return [200, { id: "person-1", created: LOST === "the person" }];
    case "GET gateway-bff/api/v1/me": return [200, { id: LOST === "the name" ? "" : headers["x-iogrid-user-id"] }];
    case "GET gateway-bff/api/v1/workspaces": return [200, { workspaces: list(workspace, "the workspace") }];
    case "POST gateway-bff/api/v1/workspaces": workspace = { id: "workspace-1", name: body.name }; return [201];
    case "POST gateway-bff/api/v1/customer/api-keys": key = { id: "key-1" }; return [201, key];
    case "GET gateway-bff/api/v1/customer/api-keys": return [200, { keys: list(key, "the key") }];
    case "DELETE gateway-bff/api/v1/customer/api-keys/key-1": return [204];
    case "POST billing-svc/v1/alarms": alarm = { id: "alarm-1", ...body }; return [200];
    case "GET gateway-bff/api/v1/admin/alarms": return admin ? [200, { alarms: list(alarm, "the alarm") }] : [403];
    case "POST gateway-bff/api/v1/admin/alarms/alarm-1/close": if (LOST !== "the end of the alarm") alarm = undefined; return admin ? [200] : [403];
    case "GET gateway-bff/api/v1/admin/credit": return admin ? [200, LOST === "the balances" ? {} : { accounts: [] }] : [403];
    case "POST antiabuse-svc/iogrid.antiabuse.v1.AbuseFilterService/CheckDomain": if (LOST !== "the record") checks += 1; return [200];
    case "POST providers-svc/iogrid.providers.v1.ProviderRegistrationService/IssuePairingToken":
    case "POST providers-svc/iogrid.providers.v1.ProviderRegistrationService/ListProviders":
    case "GET gateway-bff/api/v1/customer/workloads":
    case "GET gateway-bff/api/v1/customer/vpn/sessions": return [200];
    default: return [404];
  }
}
globalThis.fetch = async (url, { method = "GET", headers = {}, body } = {}) => {
  const { hostname, pathname } = new URL(url), service = hostname.slice("grid-".length);
  if (LOST === "an answer" && pathname === "/account") return new Promise(() => {});
  if (pathname === "/readyz") return new Response("", { status: LOST === service ? 503 : 200 });
  const [status, json = {}] = right(service, method, pathname, headers, body && JSON.parse(body));
  const said = wrong() ? (status < 400 ? 500 : 200) : status;
  return new Response(said === 204 ? null : JSON.stringify(json), { status: said });
};
net.connect = (port, host) => {
  const socket = new EventEmitter(), bad = wrong(), later = (name, what) => setImmediate(() => socket.emit(name, what));
  socket.setTimeout = () => {};
  socket.end = () => later("close");
  socket.destroy = (error) => { later("error", error); later("close"); };
  if (`${host}:${port}` === "grid-cache-rtz-a-valkey:6379") {
    later("connect");
    socket.write = (text) => {
      const words = text.split("\r\n").filter((w) => w && !/^[*$]\d+$/.test(w)), [auth, password, command, name] = words;
      const known = auth === "AUTH" && password === "value of /var/run/secrets/iogrid-cache/password";
      later("data", Buffer.from(bad || !known ? "-WRONGPASS invalid password\r\n-NOAUTH\r\n"
        : `+OK\r\n${command === "PING" ? "+PONG" : command === "EXISTS" && name === challenge && LOST !== "the challenge" ? ":1" : ":0"}\r\n`));
    };
  } else if (`${host}:${port}` === "grid-events-rtz-a-nats:4222") {
    later("data", Buffer.from("INFO {}\r\n"));
    socket.write = (text) => {
      const login = JSON.parse(text.match(/^CONNECT (.*)\r$/m)[1]);
      if (bad || login.user !== "product" || login.pass !== "value of /var/run/secrets/iogrid-events/password") return later("data", Buffer.from("-ERR 'Authorization Violation'\r\n"));
      const answer = JSON.stringify(LOST === text.match(/INFO\.(\w+)/)[1] ? { error: { description: "stream not found" } } : { state: { messages: checks } });
      return later("data", Buffer.from(`MSG answer 1 ${answer.length}\r\n${answer}\r\n`));
    };
  } else socket.destroy(new Error(`nobody at ${host}:${port}`));
  return socket;
};
STANDIN
mapfile -t ENV < <(yq '.spec.containers[0].env[] | .name + "=" + .value' "$TMP/pod.yaml")
pass="$(yq '.spec.containers[0].args[3]' "$TMP/pod.yaml")"; red="$(yq '.spec.containers[0].args[4]' "$TMP/pod.yaml")"
# runs <pass|fail> <what> <words of the last line> [<VAR=value>...]
runs() {
  local want=$1 what=$2 words=$3 rc=0 last
  shift 3
  env WRONG= LOST= COUNT="$TMP/count" "${ENV[@]}" "$@" node -r "$TMP/standin.cjs" --eval "$(cat "$TMP/script.js")" -- "$pass" "$red" > "$TMP/run.out" 2>&1 || rc=$?
  last="$(tail -n 1 "$TMP/run.out")"
  case "$want:$rc:$last" in
    pass:0:"FUNCTION-TEST pass bp-iogrid "*"$words"* | fail:1:"FUNCTION-TEST fail bp-iogrid "*"$words"*) ;;
    *) fail "$what: exit code $rc, last line: $last" ;;
  esac
}
runs pass "every answer is right" "cache, sign-in, accounts"
answers="$(cat "$TMP/count")"
[ "$answers" -ge 42 ] || fail "the script asked only $answers questions"
for n in $(seq "$answers"); do runs fail "answer $n of $answers is wrong" "" WRONG="$n"; done
while IFS='|' read -r lost words; do runs fail "without $lost" "$words" LOST="$lost"; done <<'END'
web|grid-web:3000/readyz is not ready: 503
billing-svc|grid-billing-svc:8080/readyz is not ready: 503
the challenge|cache: identity-svc keeps its sign-in challenges in memory
the start of a sign-in|web: a sign-in can be started
the person|accounts: the same person is found again
the name|API: the person is known
the workspace|accounts: the workspace is read back
the key|billing: the API key is read back
the alarm|alarms: the console sees it
the end of the alarm|alarms: it is gone
the balances|credit: the console reads the balances
the word|builds: their address says that they are not switched on
the record|events: the check is stored
AUDIT|stream AUDIT: stream not found
BILLING|stream BILLING: stream not found
an answer|the run did not end within 290 seconds
END
runs fail "another password of the cache" "cache: it refuses: WRONGPASS" CACHE_FILE=/var/run/secrets/other
runs fail "another address of the cache" "cache: nobody at elsewhere:6379" CACHE=elsewhere:6379
runs fail "another user of the event server" "the event server refuses" EVENTS_USER=other

echo "function-test-render: all cases passed"
