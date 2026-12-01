#!/usr/bin/env bash
# bp-newapi — NewAPI starts only when its Redis answers, so a Redis that is away
# when the newapi Pod is created is a wait, not a restart (FND-G04).
#
# NewAPI v0.13.2 pings Redis once at start and stops with `[FATAL] Redis ping
# test failed`: hw307 region a, 29 Nov 2026, the Pod was created at 02:25:07
# while valkey-primary-0 was away (Ready at 02:25:55), 4 restarts, gate check
# FND-G04 red. The chart's init container wait-for-redis holds the start until
# the Redis of REDIS_CONN_STRING answers. This test renders the chart with the
# values of the REAL kit slot 80 (clusters/_template/bootstrap-kit/80-newapi.yaml,
# its ${VAR} placeholders replaced as Flux postBuild does) and:
#   1. the slot render holds wait-for-redis after wait-for-sql-dsn, and its
#      REDIS_CONN_STRING is the newapi container's own entry, for the slot's
#      valkey.url and for an operator Secret (valkey.existingSecret);
#      valkey.enabled=false renders no wait;
#   2. it runs the newapi image, requests equal limits, non-root, no privilege
#      escalation, no plain env value under a secret-shaped name, a budget of
#      at least 600 s, and no `$$` or `$(VAR)` that Kubernetes would expand;
#   3. the rendered script, run against a stand-in Redis on 127.0.0.1 that
#      replies -NOAUTH, then -LOADING, then nothing, then +PONG, exits 0 only
#      after the +PONG; a Redis that refuses connections for some seconds and
#      then answers +PONG is waited out (exit 0, after the refused window, two
#      or more refused attempts logged); it sends AUTH with the decoded
#      password when the string carries one and never prints it; -WRONGPASS
#      does not pass; a Redis that never answers +PONG, or refuses every
#      connection, ends in exit 1 at the budget.
# Needs helm, yq, bash, timeout and OpenBSD nc (ubuntu runners carry it).
# Usage: redis-wait-render.sh [chart dir]   SLOT overrides the slot file.
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
# The dependencies are built through scripts/helm-dep.sh, which retries a failed download.
HELM_DEP="$(cd "$(dirname "$0")/../../../.." && pwd)/scripts/helm-dep.sh"
SLOT="${SLOT:-$CHART_DIR/../../../clusters/_template/bootstrap-kit/80-newapi.yaml}"
TMP="$(mktemp -d)"
STANDIN_PID=""
cleanup() {
  if [ -n "$STANDIN_PID" ]; then stop_standin; fi
  rm -rf "$TMP"
}
trap cleanup EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

cd "$CHART_DIR"
if [ ! -d charts ] || [ -z "$(ls -A charts 2>/dev/null)" ]; then
  "$HELM_DEP" build >/dev/null
fi
[ -f "$SLOT" ] || fail "no slot file at $SLOT"
sed -E -e 's/\$\{SOVEREIGN_FQDN\}/t00.omani.works/g' -e 's/\$\{[A-Za-z0-9_]+:[=-]([^}]*)\}/\1/g' "$SLOT" > "$TMP/slot.yaml"
yq e 'select(.kind == "HelmRelease" and .metadata.name == "bp-newapi") | .spec.values' "$TMP/slot.yaml" > "$TMP/values.yaml"
[ -s "$TMP/values.yaml" ] && [ "$(yq e 'type' "$TMP/values.yaml")" = '!!map' ] || fail "the slot holds no HelmRelease bp-newapi with spec.values"

render() { # render <out> [helm args...]: the newapi Deployment of the slot render
  local out=$1
  shift
  helm template newapi . -f "$TMP/values.yaml" --api-versions external-secrets.io/v1beta1 "$@" > "$TMP/render.yaml" || fail "helm template $* failed"
  yq e 'select(.kind == "Deployment" and .metadata.name == "newapi-bp-newapi")' "$TMP/render.yaml" > "$out"
  [ -s "$out" ] || fail "the render ($*) holds no Deployment newapi-bp-newapi"
}
gate() { yq e ".spec.template.spec.initContainers[] | select(.name == \"wait-for-redis\") | ($2)" "$1"; }
conn() { yq e -o=json -I=0 ".spec.template.spec.$2[] | select(.name == \"$3\") | .env[] | select(.name == \"REDIS_CONN_STRING\")" "$1"; }

echo "[redis-wait] Case 1: the slot render waits for the Redis the newapi container pings"
render "$TMP/slot-deploy.yaml"
names="$(yq e '[.spec.template.spec.initContainers[].name] | join(" ")' "$TMP/slot-deploy.yaml")"
case " $names" in
  *" wait-for-sql-dsn wait-for-redis") ;;
  *) fail "the init containers are '$names', want wait-for-redis last, right after wait-for-sql-dsn" ;;
esac
main_conn="$(conn "$TMP/slot-deploy.yaml" containers newapi)"
[ -n "$main_conn" ] || fail "the newapi container has no REDIS_CONN_STRING in the slot render"
[ "$(conn "$TMP/slot-deploy.yaml" initContainers wait-for-redis)" = "$main_conn" ] \
  || fail "wait-for-redis REDIS_CONN_STRING $(conn "$TMP/slot-deploy.yaml" initContainers wait-for-redis) is not the newapi container's $main_conn"
render "$TMP/secret-deploy.yaml" --set valkey.existingSecret=newapi-valkey-conn
want='{"name":"REDIS_CONN_STRING","valueFrom":{"secretKeyRef":{"name":"newapi-valkey-conn","key":"REDIS_CONN_STRING"}}}'
[ "$(conn "$TMP/secret-deploy.yaml" containers newapi)" = "$want" ] || fail "with valkey.existingSecret the newapi container does not read the Secret: $(conn "$TMP/secret-deploy.yaml" containers newapi)"
[ "$(conn "$TMP/secret-deploy.yaml" initContainers wait-for-redis)" = "$want" ] || fail "with valkey.existingSecret wait-for-redis does not read the Secret the newapi container reads"
render "$TMP/off-deploy.yaml" --set valkey.enabled=false
[ -z "$(gate "$TMP/off-deploy.yaml" .name)" ] || fail "valkey.enabled=false still renders wait-for-redis"
[ -z "$(conn "$TMP/off-deploy.yaml" containers newapi)" ] || fail "valkey.enabled=false still hands the newapi container a REDIS_CONN_STRING"

echo "[redis-wait] Case 2: the newapi image, bounded, non-root, no plain secret, nothing Kubernetes expands"
[ "$(gate "$TMP/slot-deploy.yaml" .image)" = "$(yq e '.spec.template.spec.containers[] | select(.name == "newapi") | .image' "$TMP/slot-deploy.yaml")" ] \
  || fail "wait-for-redis image $(gate "$TMP/slot-deploy.yaml" .image) is not the newapi container's"
[ "$(gate "$TMP/slot-deploy.yaml" '(.resources.requests | to_json) == (.resources.limits | to_json)')" = true ] || fail "wait-for-redis requests != limits"
[ "$(gate "$TMP/slot-deploy.yaml" '(.securityContext.runAsNonRoot == true) and (.securityContext.allowPrivilegeEscalation == false)')" = true ] || fail "wait-for-redis may run as root or escalate"
[ "$(gate "$TMP/slot-deploy.yaml" '[.env[] | select(.name | test("(?i)PASSWORD|TOKEN|KEY|SECRET")) | select(.value != null)] | length')" = 0 ] \
  || fail "wait-for-redis has a plain env value under a secret-shaped name (kit policy secret-not-in-env)"
budget="$(gate "$TMP/slot-deploy.yaml" '.env[] | select(.name == "REDIS_WAIT_BUDGET_SECONDS") | .value')"
[ "$budget" -ge 600 ] || fail "the budget $budget s does not outlast a Redis away for 10 minutes"
gate "$TMP/slot-deploy.yaml" '.command[2]' > "$TMP/wait.sh"
[ "$(gate "$TMP/slot-deploy.yaml" '.command[0]')" = /bin/bash ] || fail "the wait does not run under bash, which /dev/tcp needs"
if grep -qF '$$' "$TMP/wait.sh"; then fail "the script holds \$\$, which Kubernetes turns into \$"; fi
if grep -qE '\$\(REDIS_[A-Z_]+\)' "$TMP/wait.sh"; then fail "the script holds \$(REDIS_...), which Kubernetes expands"; fi

echo "[redis-wait] Case 3: the script against a stand-in Redis on 127.0.0.1"
is_open() { (exec 3<>"/dev/tcp/127.0.0.1/$1") 2>/dev/null; }
PORT=""
for _ in $(seq 40); do
  p=$(( 20000 + RANDOM % 30000 ))
  if ! is_open "$p"; then PORT=$p; break; fi
done
[ -n "$PORT" ] || fail "no free port on 127.0.0.1"
# standin <reply>...: one listener per connection; each sends its reply (SILENT:
# none, the connection stays open for 4 s) and records what the client sent in
# $TMP/sent.<n> and the reply in line n of $TMP/served, for connections that
# completed only; the last reply repeats for every later connection.
standin() {
  local i=0 r
  while [ ! -e "$TMP/stop" ]; do
    i=$(( i + 1 ))
    r=$1
    if [ $# -gt 1 ]; then shift; fi
    if [ "$r" = SILENT ]; then
      if sleep 4 | nc -l 127.0.0.1 "$PORT" > "$TMP/sent.$i" 2>/dev/null; then echo "$r" >> "$TMP/served"; fi
    else
      if printf '%b' "$r" | nc -l 127.0.0.1 "$PORT" > "$TMP/sent.$i" 2>/dev/null; then echo "$r" >> "$TMP/served"; fi
    fi
  done
}
# The readiness check here opens connection 1, so every stand-in starts with a
# throwaway reply for it; connection 2 is the first the script can make.
start_standin() {
  rm -f "$TMP"/served "$TMP"/sent.* "$TMP/stop"
  standin "$@" 2>/dev/null &
  STANDIN_PID=$!
  for _ in $(seq 50); do
    if is_open "$PORT"; then return 0; fi
    sleep 0.1
  done
  fail "the stand-in does not listen on 127.0.0.1:$PORT"
}
stop_standin() {
  touch "$TMP/stop"
  for _ in $(seq 50); do
    pkill -P "$STANDIN_PID" 2>/dev/null || true
    if ! kill -0 "$STANDIN_PID" 2>/dev/null; then break; fi
    sleep 0.1
  done
  wait "$STANDIN_PID" 2>/dev/null || true
  STANDIN_PID=""
}
run_wait() { # run_wait <conn string> <budget>: exit code of the script; output in $TMP/out
  local rc=0
  env -i PATH="$PATH" REDIS_CONN_STRING="$1" REDIS_WAIT_BUDGET_SECONDS="$2" REDIS_WAIT_INTERVAL_SECONDS=1 REDIS_WAIT_ATTEMPT_SECONDS=2 \
    bash "$TMP/wait.sh" > "$TMP/out" 2>&1 || rc=$?
  return "$rc"
}
start_standin '+PONG\r\n' '-NOAUTH Authentication required.\r\n' '-LOADING Redis is loading the dataset in memory\r\n' SILENT '+PONG\r\n'
rc=0; run_wait "redis://127.0.0.1:$PORT" 60 || rc=$?
stop_standin
[ "$rc" = 0 ] || fail "the stand-in answered +PONG after NOAUTH, LOADING and silence, but the wait exited $rc: $(cat "$TMP/out")"
served="$(cut -d' ' -f1 "$TMP/served" | tr '\n' ' ')"
[ "$served" = '+PONG\r\n -NOAUTH -LOADING SILENT +PONG\r\n ' ] || fail "the stand-in served '$served', want the probe, NOAUTH, LOADING, silence, +PONG and nothing after"
grep -q 'replied -NOAUTH' "$TMP/out" || fail "-NOAUTH was not refused as an answer: $(cat "$TMP/out")"
grep -q 'replied -LOADING' "$TMP/out" || fail "-LOADING was not refused as an answer: $(cat "$TMP/out")"
grep -q 'no reply within 2s' "$TMP/out" || fail "an open port that never replies was not refused: $(cat "$TMP/out")"
grep -qE "^\[redis-gate\] redis at 127[.]0[.]0[.]1:$PORT answers [+]PONG \(attempt [0-9]+\): NewAPI starts$" <<<"$(tail -n 1 "$TMP/out")" \
  || fail "the wait did not end on the +PONG: $(tail -n 1 "$TMP/out")"
[ "$(cat "$TMP/sent.5")" = "$(printf '*1\r\n$4\r\nPING\r')" ] || fail "the attempt that passed did not send exactly PING: $(od -c "$TMP/sent.5" | head -3)"
if grep -q 'AUTH' "$TMP"/sent.*; then fail "the wait sent AUTH although the string carries no password"; fi

# A Redis that is not listening yet, the state it is in when the Pod is created:
# every connection is refused for REFUSED seconds, then a stand-in answers +PONG.
REFUSED=5
refused_lines() { grep -cE "^\[redis-gate\] waiting for redis at 127[.]0[.]0[.]1:$PORT \(attempt [0-9]+: .*[Cc]onnection refused" "$TMP/out" || true; }
if is_open "$PORT"; then fail "127.0.0.1:$PORT is listening before the refused window"; fi
t0=$(date +%s)
run_wait "redis://127.0.0.1:$PORT" 60 &
wait_pid=$!
sleep "$REFUSED"
start_standin '+PONG\r\n'
rc=0; wait "$wait_pid" || rc=$?
t1=$(date +%s)
stop_standin
[ "$rc" = 0 ] || fail "connections refused for ${REFUSED}s and then +PONG, but the wait exited $rc: $(cat "$TMP/out")"
[ $(( t1 - t0 )) -ge "$REFUSED" ] && [ $(( t1 - t0 )) -le $(( REFUSED + 10 )) ] \
  || fail "the wait ended after $(( t1 - t0 )) s, want after the ${REFUSED} s refused window and soon after the +PONG"
[ "$(refused_lines)" -ge 2 ] || fail "the log holds $(refused_lines) refused attempts, want 2 or more: $(cat "$TMP/out")"
grep -qE "^\[redis-gate\] redis at 127[.]0[.]0[.]1:$PORT answers [+]PONG \(attempt [0-9]+\): NewAPI starts$" <<<"$(tail -n 1 "$TMP/out")" \
  || fail "the wait did not end on the +PONG after the refused window: $(tail -n 1 "$TMP/out")"

pw='s3cr@t/pa:ss'
start_standin '+PONG\r\n' '+OK\r\n+PONG\r\n'
rc=0; run_wait "redis://default:s3cr%40t%2Fpa%3Ass@127.0.0.1:$PORT/0" 60 || rc=$?
stop_standin
[ "$rc" = 0 ] || fail "AUTH +OK then +PONG did not pass: $(cat "$TMP/out")"
printf '*3\r\n$4\r\nAUTH\r\n$7\r\ndefault\r\n$%d\r\n%s\r\n*1\r\n$4\r\nPING\r\n' "${#pw}" "$pw" > "$TMP/want-sent"
cmp -s "$TMP/want-sent" "$TMP/sent.2" || fail "the wait did not send AUTH default <decoded password> then PING: $(od -c "$TMP/sent.2" | head -5)"
if grep -qF -e "$pw" -e 's3cr%40t' "$TMP/out"; then fail "the wait printed the password"; fi
start_standin '+PONG\r\n' '-WRONGPASS invalid username-password pair or user is disabled.\r\n'
rc=0; run_wait "redis://:wrong@127.0.0.1:$PORT" 3 || rc=$?
stop_standin
[ "$rc" = 1 ] || fail "-WRONGPASS to AUTH did not end in exit 1 at the budget: exit $rc"
grep -q 'replied -WRONGPASS' "$TMP/out" || fail "-WRONGPASS is not named: $(cat "$TMP/out")"
grep -q 'AUTH' "$TMP/sent.2" || fail "the wait sent no AUTH for ':wrong@'"

echo "[redis-wait] Case 4: a Redis that never answers +PONG ends the wait with exit 1 at its budget"
start_standin '+PONG\r\n' '-LOADING Redis is loading the dataset in memory\r\n'
t0=$(date +%s)
rc=0; run_wait "redis://127.0.0.1:$PORT" 5 || rc=$?
t1=$(date +%s)
stop_standin
[ "$rc" = 1 ] || fail "a Redis that stays LOADING did not end in exit 1: exit $rc"
grep -q 'FATAL: redis at 127.0.0.1:'"$PORT"' did not answer +PONG within 5s (last attempt: replied -LOADING)' "$TMP/out" || fail "the bound is not reported: $(tail -n 1 "$TMP/out")"
[ $(( t1 - t0 )) -ge 5 ] && [ $(( t1 - t0 )) -le 9 ] || fail "the wait ended after $(( t1 - t0 )) s, want at its 5 s budget"
t0=$(date +%s)
rc=0; run_wait "redis://127.0.0.1:$PORT" 3 || rc=$?
t1=$(date +%s)
[ "$rc" = 1 ] || fail "with nothing listening the wait did not end in exit 1: exit $rc"
grep -q 'did not answer +PONG within 3s' "$TMP/out" || fail "the refused bound is not reported: $(tail -n 1 "$TMP/out")"
[ $(( t1 - t0 )) -ge 3 ] && [ $(( t1 - t0 )) -le 7 ] || fail "with nothing listening the wait ended after $(( t1 - t0 )) s, want at its 3 s budget"
[ "$(refused_lines)" -ge 2 ] || fail "with nothing listening the log holds $(refused_lines) refused attempts, want 2 or more: $(cat "$TMP/out")"

echo "redis-wait-render: all cases passed"
