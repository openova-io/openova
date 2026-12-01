#!/usr/bin/env bash
# The scheduler starts only when its redis answers, so a redis that is away
# when the scheduler Pod is created is a wait, not a restart.
#
# dragonfly scheduler 2.5.0 pings its redis once at start and exits when it does
# not answer: hw307 region a, 29 Nov 2026, after a node restart the Pod was
# created while the redis master was away, 4 restarts, gate check FND-G04 red.
# The upstream chart has no seam for a second init container, so HelmRelease
# bp-dragonfly (kit slot 06) appends wait-for-redis after the render
# (spec.postRenderers, one JSON patch). This test applies that patch to the
# render (a yq append, as the patch's add at initContainers/- does) and:
#   1. the patch is one add of wait-for-redis at the end of the init containers
#      of StatefulSet dragonfly-scheduler, which the render holds;
#   2. wait-for-redis asks the host and port of the scheduler's own redis
#      address (its ConfigMap) with the password Secret the redis master reads;
#   3. its image is the redis master's image pinned by digest; requests equal
#      limits; it runs as non-root without privilege escalation; its script
#      holds no braced variable, which Flux's substitution would rewrite;
#   4. run with a stand-in redis-cli and a fake clock: redis refused for the
#      first 180 s, then PONG -> exit 0 once redis answers, every wait logged;
#      NOAUTH or LOADING is not an answer; never PONG -> exit 1 at its budget.
# Usage: scheduler-waits-for-redis.sh [chart dir]   SLOT overrides the slot file.
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
# The dependencies are built through scripts/helm-dep.sh, which retries a failed download.
HELM_DEP="$(cd "$(dirname "$0")/../../../.." && pwd)/scripts/helm-dep.sh"
SLOT="${SLOT:-$CHART_DIR/../../../clusters/_template/bootstrap-kit/06-bp-dragonfly.yaml}"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

cd "$CHART_DIR"
if [ ! -d charts ] || [ -z "$(ls -A charts 2>/dev/null)" ]; then
  "$HELM_DEP" build >/dev/null
fi
[ -f "$SLOT" ] || fail "no slot file at $SLOT"
yq ea 'select(.kind == "HelmRelease" and .metadata.name == "bp-dragonfly")' "$SLOT" > "$TMP/hr.yaml"
[ -s "$TMP/hr.yaml" ] || fail "the slot holds no HelmRelease bp-dragonfly"
helm template "$(yq '.spec.releaseName' "$TMP/hr.yaml")" . --namespace "$(yq '.spec.targetNamespace' "$TMP/hr.yaml")" > "$TMP/r.yaml"
yq ea 'select(.kind == "StatefulSet" and .metadata.name == "dragonfly-scheduler")' "$TMP/r.yaml" > "$TMP/sts.yaml"
yq ea 'select(.kind == "StatefulSet" and .metadata.name == "dragonfly-redis-master")' "$TMP/r.yaml" > "$TMP/master.yaml"
yq ea 'select(.kind == "ConfigMap" and .metadata.name == "dragonfly-scheduler")' "$TMP/r.yaml" | yq '.data["scheduler.yaml"]' > "$TMP/scheduler.yaml"
[ -s "$TMP/sts.yaml" ] && [ -s "$TMP/master.yaml" ] && [ -s "$TMP/scheduler.yaml" ] || fail "the render lacks the scheduler, the redis master or the scheduler config"

echo "[scheduler-redis] Case 1: the slot appends wait-for-redis to the scheduler's init containers"
yq '[.spec.postRenderers[].kustomize.patches[] | select(.target.kind == "StatefulSet" and .target.name == "dragonfly-scheduler")] | length' "$TMP/hr.yaml" > "$TMP/n"
[ "$(cat "$TMP/n")" = 1 ] || fail "HelmRelease bp-dragonfly has $(cat "$TMP/n") patches of StatefulSet dragonfly-scheduler, want 1"
yq '.spec.postRenderers[].kustomize.patches[] | select(.target.kind == "StatefulSet" and .target.name == "dragonfly-scheduler") | .patch' "$TMP/hr.yaml" > "$TMP/patch.yaml"
[ "$(yq 'length' "$TMP/patch.yaml")" = 1 ] || fail "the patch holds more than one operation"
[ "$(yq '.[0].op + " " + .[0].path' "$TMP/patch.yaml")" = "add /spec/template/spec/initContainers/-" ] || fail "the patch is not an add at the end of the init containers"
yq '.[0].value' "$TMP/patch.yaml" > "$TMP/gate.yaml"
[ "$(yq '.name' "$TMP/gate.yaml")" = wait-for-redis ] || fail "the appended init container is not wait-for-redis"
GATE="$(yq -o=json -I=0 '.' "$TMP/gate.yaml")" yq '.spec.template.spec.initContainers += [env(GATE)]' "$TMP/sts.yaml" > "$TMP/effective.yaml"
[ "$(yq '[.spec.template.spec.initContainers[].name] | join(" ")' "$TMP/effective.yaml")" = "wait-for-manager wait-for-redis" ] \
  || fail "the effective init containers are not wait-for-manager then wait-for-redis"
[ "$(yq '.spec.template.spec.containers[0].name' "$TMP/effective.yaml")" = scheduler ] || fail "the Pod's container is not scheduler"

echo "[scheduler-redis] Case 2: it asks the scheduler's own redis with the master's password"
genv() { yq ".env[] | select(.name == \"$1\") | $2" "$TMP/gate.yaml"; }
[ "$(genv REDIS_HOST .value):$(genv REDIS_PORT .value)" = "$(yq '.database.redis.addrs[0]' "$TMP/scheduler.yaml")" ] \
  || fail "wait-for-redis asks $(genv REDIS_HOST .value):$(genv REDIS_PORT .value), the scheduler uses $(yq '.database.redis.addrs[0]' "$TMP/scheduler.yaml")"
want="$(yq '.spec.template.spec.containers[] | select(.name == "redis") | .env[] | select(.name == "REDIS_PASSWORD") | .valueFrom.secretKeyRef | .name + "/" + .key' "$TMP/master.yaml")"
[ -n "$want" ] && [ "$(genv REDISCLI_AUTH '.valueFrom.secretKeyRef | .name + "/" + .key')" = "$want" ] || fail "REDISCLI_AUTH does not come from $want, the redis master's password"

echo "[scheduler-redis] Case 3: the redis master's image by digest, bounded, non-root, no braced variable"
master_image="$(yq '.spec.template.spec.containers[] | select(.name == "redis") | .image' "$TMP/master.yaml")"
grep -qxE "$(printf '%s' "$master_image" | sed 's/[.]/[.]/g')@sha256:[0-9a-f]{64}" <<<"$(yq '.image' "$TMP/gate.yaml")" || fail "wait-for-redis image is not $master_image pinned by digest"
[ "$(yq '(.resources.requests | to_json) == (.resources.limits | to_json)' "$TMP/gate.yaml")" = true ] || fail "wait-for-redis requests != limits"
[ "$(yq '.securityContext.runAsNonRoot and .securityContext.allowPrivilegeEscalation == false' "$TMP/gate.yaml")" = true ] || fail "wait-for-redis may run as root or escalate"
yq '.command[2]' "$TMP/gate.yaml" > "$TMP/gate.sh"
if grep -qF '${' "$TMP/gate.sh"; then fail "the script holds a braced variable, which Flux's substitution rewrites"; fi
[ "$(genv WAIT_BUDGET_SECONDS .value)" -gt 180 ] || fail "the budget does not outlast a redis away for 3 minutes"

echo "[scheduler-redis] Case 4: run against a stand-in redis that is away for the first 180 s"
mkdir -p "$TMP/bin"
cat > "$TMP/bin/redis-cli" <<'STUB'
#!/bin/sh
echo "$* auth=$REDISCLI_AUTH" >> "$STUB_LOG"
if [ "$(cat "$STUB_CLOCK")" -lt "$STUB_BACK" ]; then echo "Could not connect to Redis at $2:$4: Connection refused"; exit 1; fi
echo "$STUB_ANSWER"
STUB
printf '#!/bin/sh\nshift\nexec "$@"\n' > "$TMP/bin/timeout"
printf '#!/bin/sh\necho $(( $(cat "$STUB_CLOCK") + $1 )) > "$STUB_CLOCK"\n' > "$TMP/bin/sleep"
printf '#!/bin/sh\ncat "$STUB_CLOCK"\n' > "$TMP/bin/date"
chmod +x "$TMP/bin/"*
run_gate() { # <seconds away> <answer once back> <budget> -> exit code of the script
  echo 0 > "$TMP/clock"; : > "$TMP/calls"
  set +e
  REDIS_HOST="$(genv REDIS_HOST .value)" REDIS_PORT="$(genv REDIS_PORT .value)" REDISCLI_AUTH=pw WAIT_BUDGET_SECONDS="$3" \
    STUB_LOG="$TMP/calls" STUB_CLOCK="$TMP/clock" STUB_BACK="$1" STUB_ANSWER="$2" PATH="$TMP/bin:$PATH" sh "$TMP/gate.sh" > "$TMP/out" 2> "$TMP/err"
  local rc=$?
  set -e
  return "$rc"
}
run_gate 180 PONG 900 || fail "redis answered PONG at 180 s but the gate exited non-zero: $(cat "$TMP/err")"
clock="$(cat "$TMP/clock")"
[ "$clock" -ge 180 ] && [ "$clock" -le 182 ] || fail "the gate let the scheduler start at ${clock} s, want as soon as redis answered at 180 s"
[ "$(grep -c 'waiting for redis' "$TMP/out")" = 90 ] || fail "each refused attempt is not logged: $(grep -c 'waiting for redis' "$TMP/out") lines"
grep -q 'answers PONG' "$TMP/out" || fail "success is not logged"
grep -q -- '-h dragonfly-redis-master.dragonfly.svc.cluster.local -p 6379 ping auth=pw' "$TMP/calls" || fail "redis-cli did not get the host, port and password: $(tail -1 "$TMP/calls")"
for answer in "NOAUTH Authentication required." "LOADING Redis is loading the dataset in memory"; do
  if run_gate 0 "$answer" 30; then fail "the gate accepted '$answer' as an answering redis"; fi
done
if run_gate 1000000 PONG 30; then fail "the gate exited 0 although redis never answered"; fi
grep -q 'did not answer PONG within 30 s' "$TMP/err" || fail "an exhausted budget is not reported: $(cat "$TMP/err")"

echo "scheduler-waits-for-redis: all cases passed"
