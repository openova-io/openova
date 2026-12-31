#!/usr/bin/env bash
# tests/e2e/org-platform-scope/run.sh — the per-Organization admission scopes
# (#7067) and the retiring releases (#10245), on a REAL apiserver (kind)
# running REAL Kyverno.
#
# The Kyverno CLI cannot see what matters here: the in-tree Priority plugin
# runs before the webhook (and on some apiservers again after it), and the
# ResourceQuota plugin charges by scope. Only an apiserver shows both. The
# script applies the org-controller's OWN render — gitops.Render for the
# static objects (scoped/: an Organization without a retiring release;
# retiring/: one that still runs every retiring release), and the controller's
# own credit computation run against this apiserver
# (TestE2E_ClasslessCreditRender) for both quotas. Every expected quota figure
# is read from those renders, i.e. from the scope's own tables; the pod sizes
# below are the only fixtures.
#
#   a. a new Organization (globex): no pod, no retiring release — both quotas
#      are the static render, live on the apiserver as rendered;
#   0. an existing Organization (acme) wedged the way hw307 was: classless
#      platform pods, the classless AND stamped pods of both retiring releases
#      (bp-newapi, bp-openclaw), a per-user pod, customer pods, under an
#      unscoped plan-quota with no headroom; the keycloak-config-cli hook is
#      refused;
#   1. RBAC missing: the controller cannot list pods; neither quota drops
#      below what is live or below the static bound;
#   2. first real render: the credit is the classless platform pods, the
#      retiring releases are recognised, platform-quota is the retiring render
#      (static table + their rows); the refused hook is admitted and charged
#      to platform-quota;
#   3. vcluster-0 and bp-agenity-0 restart stamped (the credit drops by each
#      pod's request); WordPress and Stalwart restart as the customer's;
#   4. the retiring releases are removed (Flux prunes them): the credit keeps
#      only the remaining classless platform pods and platform-quota is the
#      static table again;
#   5. a customer pod over the plan is refused, the existing ones keep
#      running, and a synced pod claiming the class is refused.
#
# Needs: a disposable cluster (current kubectl context) with Kyverno, go.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/../../.." && pwd)"
NS=acme
NEW=globex
CLS=catalyst-org-platform
OUT="$(mktemp -d)"
KCFG="${KUBECONFIG:-$HOME/.kube/config}"
KEYS=(requests.cpu requests.memory limits.cpu limits.memory)
HOOK_CPU=250m
HOOK_MEM=256Mi
fail=0
pass() { echo "PASS  $*"; }
bad() { echo "FAIL  $*"; fail=1; }

echo "== render the static objects (gitops.Render, plan m) -> $OUT"
(cd "$ROOT/core/controllers/organization" &&
  ORG_PLATFORM_SCOPE_RENDER_DIR="$OUT" go test ./internal/gitops/ -count=1 \
    -run '^TestPlatformScope_WriteRenderForAdmissionPreflight$' >/dev/null)

# qv <key> <quantity> — cpu in millicores, memory in bytes; NaN when unreadable.
qv() {
  awk -v k="$1" -v q="$2" 'BEGIN {
    if (q == "") { print "NaN"; exit }
    if (k ~ /cpu$/) {
      if (q ~ /^[0-9.]+m$/) { sub(/m$/, "", q); printf "%.0f\n", q; exit }
      if (q ~ /^[0-9.]+$/) { printf "%.0f\n", q * 1000; exit }
      print "NaN"; exit
    }
    n = q; u = q; sub(/[A-Za-z]+$/, "", n); sub(/^[0-9.]+/, "", u)
    f[""] = 1; f["k"] = 1000; f["M"] = 1e6; f["G"] = 1e9
    f["Ki"] = 1024; f["Mi"] = 1048576; f["Gi"] = 1073741824; f["Ti"] = 1099511627776
    if (n == "" || !(u in f)) { print "NaN"; exit }
    printf "%.0f\n", n * f[u]
  }'
}
num() { case "$1" in '' | *[!0-9]*) return 1 ;; esac; }
eqv() { num "$1" && num "$2" && [ "$1" -eq "$2" ]; }
gev() { num "$1" && num "$2" && [ "$1" -ge "$2" ]; }
show() {
  num "$2" || { echo "$2"; return; }
  case "$1" in *cpu) echo "${2}m" ;; *) echo "$(($2 / 1048576))Mi" ;; esac; }

# fhard <file> <key> — the hard figure a rendered quota carries.
fhard() { awk -v k="$2:" '/^  hard:/ { h = 1; next } h && $1 == k { v = $2; gsub(/"/, "", v); print v; exit }' "$1"; }
fq() { qv "$2" "$(fhard "$1" "$2")"; }
hard() { kubectl -n "$1" get resourcequota "$2" -o "jsonpath={.spec.hard['${3//./\\.}']}" 2>/dev/null || true; }
shard() { kubectl -n "$1" get resourcequota "$2" -o "jsonpath={.status.hard['${3//./\\.}']}" 2>/dev/null || true; }
used() { kubectl -n "$1" get resourcequota "$2" -o "jsonpath={.status.used['${3//./\\.}']}" 2>/dev/null || true; }
lq() { qv "$3" "$(hard "$1" "$2" "$3")"; }
uq() { qv "$3" "$(used "$1" "$2" "$3")"; }

# settle <ns> <quota> — the quota controller has computed status for the
# current spec (quota admission refuses while it has not).
settle() {
  local k ok
  for _ in $(seq 1 60); do
    ok=1
    for k in "${KEYS[@]}"; do
      [ -n "$(used "$1" "$2" "$k")" ] && eqv "$(qv "$k" "$(shard "$1" "$2" "$k")")" "$(lq "$1" "$2" "$k")" || ok=0
    done
    [ "$ok" = 1 ] && return 0
    sleep 2
  done
  return 1
}
# wait_used <ns> <quota> <key> <want>
wait_used() {
  for _ in $(seq 1 60); do eqv "$(uq "$1" "$2" "$3")" "$4" && return 0; sleep 2; done
  return 1
}

# Fixtures: 'name|labels|cpu-req|mem-req|cpu-lim|mem-lim'.
fidx() { case "$1" in requests.cpu) echo 3 ;; requests.memory) echo 4 ;; limits.cpu) echo 5 ;; limits.memory) echo 6 ;; esac; }
# fsum <key> <entry>... — the sum of the entries' figures for key.
fsum() {
  local k="$1" i s=0 e v
  shift
  i="$(fidx "$k")"
  for e in "$@"; do
    v="$(qv "$k" "$(cut -d'|' -f"$i" <<<"$e")")"
    num "$v" || { echo NaN; return; }
    s=$((s + v))
  done
  echo "$s"
}

# credit_render <slug> [impersonate] — the controller's credit computation
# against this apiserver, rendered into plan-quota ($OUT/<slug>-plan.yaml) and
# platform-quota ($OUT/<slug>-platform.yaml); prints the computation's line.
credit_render() {
  (cd "$ROOT/core/controllers/organization" &&
    ORG_PLATFORM_SCOPE_KUBECONFIG="$KCFG" ORG_PLATFORM_SCOPE_SLUG="$1" \
      ORG_PLATFORM_SCOPE_CREDIT_OUT="$OUT/$1-plan.yaml" ORG_PLATFORM_SCOPE_PLATFORM_OUT="$OUT/$1-platform.yaml" \
      ORG_PLATFORM_SCOPE_IMPERSONATE="${2:-}" \
      go test ./internal/controller/ -count=1 -v -run '^TestE2E_ClasslessCreditRender$' | grep -E 'credit known=' | sed 's/^ *//') || true
}
# cr <log> <key|pods|retiring> — a figure of the computation's line.
cr() {
  local seg v
  case "$2" in
    pods) sed -n 's/.*; pods=\([0-9]*\).*/\1/p' <<<"$1"; return ;;
    retiring) sed -n 's/.* retiring=\[\([^]]*\)\].*/\1/p' <<<"$1"; return ;;
    requests.*) seg="$(sed -n 's/.*requests cpu=\([^ ]*\) memory=\([^;]*\);.*/\1 \2/p' <<<"$1")" ;;
    limits.*) seg="$(sed -n 's/.*limits cpu=\([^ ]*\) memory=\([^;]*\);.*/\1 \2/p' <<<"$1")" ;;
  esac
  case "$2" in *.cpu) v="${seg%% *}" ;; *) v="${seg#* }" ;; esac
  qv "$2" "$v"
}
# Plan-quota's scope is immutable: applied the way Flux's force annotation
# does it (delete + create on change).
apply_plan_quota() {
  kubectl -n "$1" delete resourcequota plan-quota --ignore-not-found --wait >/dev/null
  kubectl apply -f "$OUT/$1-plan.yaml" >/dev/null
  settle "$1" plan-quota || bad "$1 plan-quota status never computed"
}
apply_platform_quota() {
  kubectl apply -f "$OUT/$1-platform.yaml" >/dev/null
  settle "$1" platform-quota || bad "$1 platform-quota status never computed"
}

pod() { # pod <name> <labels-json> <cpu-req> <mem-req> <cpu-lim> <mem-lim> [priorityClassName]
  local pc=""
  [ -n "${7:-}" ] && pc="\"priorityClassName\": \"$7\","
  cat <<EOF
{"apiVersion":"v1","kind":"Pod","metadata":{"name":"$1","namespace":"$NS","labels":$2},
 "spec":{$pc "terminationGracePeriodSeconds":0,"containers":[{"name":"c","image":"registry.k8s.io/pause:3.9",
  "resources":{"requests":{"cpu":"$3","memory":"$4"},"limits":{"cpu":"$5","memory":"$6"}}}]}}
EOF
}
create() { pod "$@" | kubectl create -f - 2>&1; }
klass() { kubectl -n "$NS" get pod "$1" -o 'jsonpath={.spec.priorityClassName}/{.spec.priority}/{.spec.preemptionPolicy}' 2>/dev/null || true; }
# stamped: the class name is set; the computed figures are the class's own
# (Priority plugin re-invoked, as on hw307) or absent (not re-invoked, kind).
stamped() { case "$(klass "$1")" in "$CLS/1000000/Never" | "$CLS//") return 0 ;; *) return 1 ;; esac; }
classless() { [ -z "$(kubectl -n "$NS" get pod "$1" -o 'jsonpath={.spec.priorityClassName}' 2>/dev/null || echo missing)" ]; }
mk() { local IFS='|'; set -- $1; create "$1" "$2" "$3" "$4" "$5" "$6" "${CLASS:-}"; }
# recreate <entry> — delete the pod and create it again (classless, as a
# controller would), retrying while the quota still counts the old one.
recreate() {
  local name="${1%%|*}" out=""
  kubectl -n "$NS" delete pod "$name" --wait >/dev/null
  for _ in $(seq 1 15); do
    out="$(CLASS="" mk "$1" || true)"
    grep -q created <<<"$out" && break
    sleep 2
  done
  echo "$out"
}

# acme's platform pods (classless: created before the policy, as live).
VCLUSTER='vcluster-0|{"app":"vcluster"}|500m|1Gi|500m|1Gi'
KEYCLOAK='bp-keycloak-0|{"app.kubernetes.io/instance":"bp-keycloak","app.kubernetes.io/name":"keycloak"}|1|2Gi|1|2Gi'
KEYCLOAK_PG='bp-keycloak-postgresql-0|{"app.kubernetes.io/instance":"bp-keycloak","app.kubernetes.io/name":"postgresql"}|500m|512Mi|500m|512Mi'
AGENITY='bp-agenity-0|{"app.kubernetes.io/instance":"bp-agenity","app.kubernetes.io/name":"bp-agenity"}|1005m|2064Mi|1050m|2112Mi'
OIDC_GATE='oidc-gate-agenity|{"app.kubernetes.io/name":"bp-oidc-gate"}|50m|64Mi|50m|64Mi'
PLATFORM=("$VCLUSTER" "$KEYCLOAK" "$KEYCLOAK_PG" "$AGENITY" "$OIDC_GATE")
# The retiring releases: classless pods from before the policy ...
RETIRING_CLASSLESS=(
  'bp-newapi-newapi-pg-1|{"cnpg.io/cluster":"bp-newapi-newapi-pg"}|500m|512Mi|500m|512Mi'
  'bp-openclaw-controller|{"app.kubernetes.io/instance":"bp-openclaw","app.kubernetes.io/name":"bp-openclaw"}|250m|512Mi|250m|512Mi'
)
# ... and a pod the policy stamped (created after it).
RETIRING_STAMPED=(
  'bp-newapi-7d9f8-x|{"app.kubernetes.io/instance":"bp-newapi","app.kubernetes.io/name":"bp-newapi"}|510m|288Mi|510m|288Mi'
)
# An openclaw per-user pod carries the release's labels and is the customer's.
PER_USER=(
  'agenity-u1-x|{"app.kubernetes.io/instance":"bp-openclaw","app.kubernetes.io/component":"per-user-pod"}|10m|16Mi|10m|16Mi'
  # So does an agent Pod, of the agent workspace that starts it.
  'agent-u1-x|{"app.kubernetes.io/instance":"bp-agenity","app.kubernetes.io/name":"bp-agenity","app.kubernetes.io/component":"agent-pod"}|10m|16Mi|10m|16Mi'
)
WORDPRESS='bp-wordpress-tenant|{"app.kubernetes.io/instance":"bp-wordpress-tenant"}|100m|256Mi|100m|256Mi'
STALWART='bp-stalwart-tenant-0|{"app.kubernetes.io/instance":"bp-stalwart-tenant"}|200m|512Mi|200m|512Mi'
CUSTOMER=(
  'bookstack-x-acme-x-vcluster|{"app":"bookstack","vcluster.loft.sh/managed-by":"vcluster"}|50m|128Mi|50m|128Mi'
  "$STALWART"
  "$WORDPRESS"
  'wordpress-db-1|{"cnpg.io/cluster":"wordpress-db"}|100m|256Mi|100m|256Mi'
)
HOOK="hook|{}|$HOOK_CPU|$HOOK_MEM|$HOOK_CPU|$HOOK_MEM"

echo "== a. a new Organization ($NEW): the static quotas"
kubectl create namespace "$NEW" >/dev/null
log="$(credit_render "$NEW")"
echo "    $log" | cut -c1-200
grep -q "known=true" <<<"$log" && [ "$(cr "$log" pods)" = 0 ] && [ -z "$(cr "$log" retiring)" ] &&
  pass "$NEW: credit known, no platform pod, no retiring release" || bad "$NEW credit: $log"
for k in "${KEYS[@]}"; do
  s="$(fq "$OUT/scoped/platformquota.yaml" "$k")"
  eqv "$(fq "$OUT/$NEW-platform.yaml" "$k")" "$s" && pass "$NEW platform-quota $k = the static table ($(show "$k" "$s"))" ||
    bad "$NEW platform-quota $k = $(fhard "$OUT/$NEW-platform.yaml" "$k"), want $(fhard "$OUT/scoped/platformquota.yaml" "$k")"
  b="$(fq "$OUT/scoped/resourcequota.yaml" "$k")"
  eqv "$(fq "$OUT/$NEW-plan.yaml" "$k")" "$b" && pass "$NEW plan-quota $k = the plan's bound ($(show "$k" "$b"))" ||
    bad "$NEW plan-quota $k = $(fhard "$OUT/$NEW-plan.yaml" "$k"), want $(fhard "$OUT/scoped/resourcequota.yaml" "$k")"
done
s="$(fq "$OUT/scoped/platformquota.yaml" requests.cpu)"
r="$(fq "$OUT/retiring/platformquota.yaml" requests.cpu)"
num "$s" && num "$r" && [ "$s" -lt "$r" ] && pass "the retiring releases' rows add to the static table (${s}m < ${r}m)" ||
  bad "the retiring render does not exceed the static one ($s vs $r)"
apply_plan_quota "$NEW"
apply_platform_quota "$NEW"
for k in "${KEYS[@]}"; do
  eqv "$(lq "$NEW" platform-quota "$k")" "$(fq "$OUT/scoped/platformquota.yaml" "$k")" &&
    eqv "$(lq "$NEW" plan-quota "$k")" "$(fq "$OUT/scoped/resourcequota.yaml" "$k")" &&
    pass "$NEW live $k as rendered" || bad "$NEW live $k: platform $(hard "$NEW" platform-quota "$k"), plan $(hard "$NEW" plan-quota "$k")"
done

echo "== 0. an existing Organization ($NS) wedged, running both retiring releases"
kubectl apply -f "$OUT/scoped/namespace.yaml" >/dev/null
# The transitional plan-quota (unscoped). Created roomy so the pods admit,
# then set to what they use — no headroom, as live.
cat <<EOF | kubectl apply -f - >/dev/null
apiVersion: v1
kind: ResourceQuota
metadata: {name: plan-quota, namespace: $NS}
spec: {hard: {requests.cpu: "20", requests.memory: 40Gi, limits.cpu: "40", limits.memory: 80Gi}}
EOF
settle "$NS" plan-quota || bad "roomy plan-quota status never computed"
for p in "${PLATFORM[@]}" "${RETIRING_CLASSLESS[@]}" "${CUSTOMER[@]}"; do mk "$p" >/dev/null; done
kubectl apply -f "$OUT/scoped/priorityclass.yaml" -f "$OUT/scoped/platform-scope-policy.yaml" -f "$OUT/scoped/platformquota.yaml" >/dev/null
kubectl -n "$NS" wait --for=jsonpath='{.status.conditionStatus.ready}'=true --timeout=120s \
  namespacedmutatingpolicy.policies.kyverno.io/org-platform-scope \
  namespacedvalidatingpolicy.policies.kyverno.io/org-platform-scope-synced-pods >/dev/null
settle "$NS" platform-quota || bad "platform-quota status never computed"
sleep 5
for p in "${RETIRING_STAMPED[@]}"; do
  name="${p%%|*}"
  mk "$p" >/dev/null || true
  stamped "$name" && pass "a retiring release's new pod is stamped ($name $(klass "$name"))" || bad "retiring pod $name not stamped: $(klass "$name")"
done
for p in "${PER_USER[@]}"; do
  name="${p%%|*}"
  mk "$p" >/dev/null || true
  classless "$name" && pass "the per-user pod stays the customer's ($name, no class)" || bad "per-user pod $name: $(klass "$name")"
done
ALL=("${PLATFORM[@]}" "${RETIRING_CLASSLESS[@]}" "${CUSTOMER[@]}" "${RETIRING_STAMPED[@]}" "${PER_USER[@]}")
for k in "${KEYS[@]}"; do
  wait_used "$NS" plan-quota "$k" "$(fsum "$k" "${ALL[@]}")" || bad "plan-quota used $k = $(used "$NS" plan-quota "$k"), want $(show "$k" "$(fsum "$k" "${ALL[@]}")")"
  wait_used "$NS" platform-quota "$k" "$(fsum "$k" "${RETIRING_STAMPED[@]}")" || bad "platform-quota used $k = $(used "$NS" platform-quota "$k")"
done
patch=""
for k in "${KEYS[@]}"; do patch="$patch\"$k\":\"$(used "$NS" plan-quota "$k")\","; done
kubectl -n "$NS" patch resourcequota plan-quota --type merge -p "{\"spec\":{\"hard\":{${patch%,}}}}" >/dev/null
settle "$NS" plan-quota || bad "wedged plan-quota status never computed"
cat <<EOF | kubectl create -f - >/dev/null
apiVersion: batch/v1
kind: Job
metadata:
  name: bp-keycloak-keycloak-config-cli
  namespace: $NS
  annotations: {"helm.sh/hook": "post-install,post-upgrade"}
spec:
  backoffLimit: 6
  template:
    metadata:
      labels: {app.kubernetes.io/instance: bp-keycloak, app.kubernetes.io/name: keycloak, app.kubernetes.io/component: keycloak-config-cli}
    spec:
      restartPolicy: Never
      containers:
        - name: keycloak-config-cli
          image: registry.k8s.io/pause:3.9
          resources: {requests: {cpu: $HOOK_CPU, memory: $HOOK_MEM}, limits: {cpu: $HOOK_CPU, memory: $HOOK_MEM}}
EOF
ev=""
for _ in $(seq 1 30); do
  ev="$(kubectl -n "$NS" get events --field-selector involvedObject.name=bp-keycloak-keycloak-config-cli -o jsonpath='{.items[*].message}' 2>/dev/null || true)"
  grep -q "exceeded quota: plan-quota" <<<"$ev" && break
  sleep 2
done
grep -q "exceeded quota: plan-quota" <<<"$ev" && pass "wedge reproduced: the hook is refused by the unscoped plan-quota" || bad "hook was not refused under the unscoped quota: $ev"

echo "== 1. RBAC missing: the controller cannot list pods -> never below what is live or the static bound"
kubectl apply -f "$OUT/scoped/platform-scope-rbac.yaml" >/dev/null
kubectl -n "$NS" delete rolebinding org-controller-platform-scope-read >/dev/null
log="$(credit_render "$NS" system:serviceaccount:catalyst-system:catalyst-organization-controller)"
echo "    $log" | cut -c1-200
grep -q "known=false" <<<"$log" && pass "pod list forbidden -> credit unknown" || bad "credit was computed without the read RBAC: $log"
declare -A prev prevp
for k in "${KEYS[@]}"; do prev[$k]="$(lq "$NS" plan-quota "$k")"; prevp[$k]="$(lq "$NS" platform-quota "$k")"; done
apply_plan_quota "$NS"
for k in "${KEYS[@]}"; do
  now="$(lq "$NS" plan-quota "$k")"
  gev "$now" "${prev[$k]}" && gev "$now" "$(fq "$OUT/scoped/resourcequota.yaml" "$k")" &&
    pass "unknown credit holds plan-quota $k at $(show "$k" "$now") (>= the live hard and the plan's bound)" ||
    bad "unknown credit plan-quota $k = $(hard "$NS" plan-quota "$k") (live was $(show "$k" "${prev[$k]}"))"
done
kubectl -n "$NS" get resourcequota plan-quota -o jsonpath='{.spec.scopeSelector.matchExpressions[0].operator}' | grep NotIn >/dev/null &&
  pass "plan-quota scoped NotIn even with the credit unknown" || bad "plan-quota not scoped"
for k in "${KEYS[@]}"; do
  f="$(fq "$OUT/$NS-platform.yaml" "$k")"
  gev "$f" "${prevp[$k]}" && gev "$f" "$(fq "$OUT/scoped/platformquota.yaml" "$k")" &&
    pass "unknown credit keeps platform-quota $k at $(show "$k" "$f") (>= live and the static table)" ||
    bad "unknown credit platform-quota $k = $(fhard "$OUT/$NS-platform.yaml" "$k")"
done
apply_platform_quota "$NS"

echo "== 2. first real render: the classless credit and the retiring releases"
kubectl apply -f "$OUT/scoped/platform-scope-rbac.yaml" >/dev/null
log="$(credit_render "$NS")"
echo "    $log" | cut -c1-200
CREDITED=("${PLATFORM[@]}" "${RETIRING_CLASSLESS[@]}")
grep -q "known=true" <<<"$log" && pass "credit known" || bad "credit: $log"
[ "$(cr "$log" retiring)" = "bp-newapi bp-openclaw" ] && pass "both retiring releases recognised, stamped and classless pods alike" ||
  bad "retiring = [$(cr "$log" retiring)]"
[ "$(cr "$log" pods)" = "${#CREDITED[@]}" ] && pass "the classless platform pods credited: ${#CREDITED[@]}" || bad "credited pods $(cr "$log" pods), want ${#CREDITED[@]}"
for k in "${KEYS[@]}"; do
  c="$(cr "$log" "$k")"
  eqv "$c" "$(fsum "$k" "${CREDITED[@]}")" && pass "credit $k = the classless platform pods ($(show "$k" "$c"))" ||
    bad "credit $k = $c, want $(fsum "$k" "${CREDITED[@]}")"
  b="$(fq "$OUT/scoped/resourcequota.yaml" "$k")"
  num "$b" && num "$c" && eqv "$(fq "$OUT/$NS-plan.yaml" "$k")" "$((b + c))" && pass "plan-quota $k = the plan's bound + the credit" ||
    bad "plan-quota $k = $(fhard "$OUT/$NS-plan.yaml" "$k"), want bound $b + credit $c"
  eqv "$(fq "$OUT/$NS-platform.yaml" "$k")" "$(fq "$OUT/retiring/platformquota.yaml" "$k")" &&
    pass "platform-quota $k = the static table + the retiring rows ($(fhard "$OUT/$NS-platform.yaml" "$k"))" ||
    bad "platform-quota $k = $(fhard "$OUT/$NS-platform.yaml" "$k"), want $(fhard "$OUT/retiring/platformquota.yaml" "$k")"
done
apply_plan_quota "$NS"
apply_platform_quota "$NS"
hookpod=""
for _ in $(seq 1 90); do
  hookpod="$(kubectl -n "$NS" get pod -l job-name=bp-keycloak-keycloak-config-cli -o jsonpath='{.items[0].metadata.name}' 2>/dev/null || true)"
  [ -n "$hookpod" ] && break
  sleep 2
done
[ -n "$hookpod" ] && stamped "$hookpod" && pass "the refused hook's retry is ADMITTED and stamped ($hookpod $(klass "$hookpod"))" || bad "hook still not admitted: '$hookpod'"
for k in "${KEYS[@]}"; do
  w="$(fsum "$k" "${RETIRING_STAMPED[@]}" "$HOOK")"
  wait_used "$NS" platform-quota "$k" "$w" && pass "platform-quota charges the stamped retiring pod + the hook: $k $(show "$k" "$w")" ||
    bad "platform-quota used $k = $(used "$NS" platform-quota "$k"), want $(show "$k" "$w")"
done

echo "== 3. vcluster-0 and bp-agenity-0 restart stamped; WordPress and Stalwart restart as the customer's"
for p in "$VCLUSTER" "$AGENITY"; do
  name="${p%%|*}"
  before="$(cr "$log" requests.cpu)"
  out="$(recreate "$p")"
  grep -q created <<<"$out" && stamped "$name" && pass "restarted $name admitted + stamped" || bad "restart $name: $out $(klass "$name")"
  log="$(credit_render "$NS")"
  apply_plan_quota "$NS"
  apply_platform_quota "$NS"
  want="$(fsum requests.cpu "$p")"
  after="$(cr "$log" requests.cpu)"
  num "$before" && num "$after" && eqv "$((before - after))" "$want" && pass "credit requests.cpu dropped by $name's request: ${before}m -> ${after}m" ||
    bad "credit after $name: ${before}m -> ${after}m, want a drop of ${want}m"
done
for p in "$WORDPRESS" "$STALWART"; do
  name="${p%%|*}"
  out="$(recreate "$p")"
  grep -q created <<<"$out" && classless "$name" && pass "restarted $name admitted as the customer's" || bad "restart $name: $out $(klass "$name")"
done

echo "== 4. the retiring releases removed (Flux prunes them): platform-quota is the static table"
for p in "${RETIRING_CLASSLESS[@]}" "${RETIRING_STAMPED[@]}" "${PER_USER[@]}"; do
  kubectl -n "$NS" delete pod "${p%%|*}" --wait >/dev/null
done
log="$(credit_render "$NS")"
echo "    $log" | cut -c1-200
LEFT=("$KEYCLOAK" "$KEYCLOAK_PG" "$OIDC_GATE")
grep -q "known=true" <<<"$log" && [ -z "$(cr "$log" retiring)" ] && pass "no retiring release left" || bad "after the removal: $log"
[ "$(cr "$log" pods)" = "${#LEFT[@]}" ] && pass "the credit keeps the ${#LEFT[@]} classless platform pods left" || bad "credited pods $(cr "$log" pods), want ${#LEFT[@]}"
for k in "${KEYS[@]}"; do
  c="$(cr "$log" "$k")"
  eqv "$c" "$(fsum "$k" "${LEFT[@]}")" && pass "credit $k = the classless platform pods left ($(show "$k" "$c"))" ||
    bad "credit $k = $c, want $(fsum "$k" "${LEFT[@]}")"
  b="$(fq "$OUT/scoped/resourcequota.yaml" "$k")"
  num "$b" && num "$c" && eqv "$(fq "$OUT/$NS-plan.yaml" "$k")" "$((b + c))" && pass "plan-quota $k = the plan's bound + the credit" ||
    bad "plan-quota $k = $(fhard "$OUT/$NS-plan.yaml" "$k"), want bound $b + credit $c"
  eqv "$(fq "$OUT/$NS-platform.yaml" "$k")" "$(fq "$OUT/scoped/platformquota.yaml" "$k")" &&
    pass "platform-quota $k = the static table ($(fhard "$OUT/$NS-platform.yaml" "$k"))" ||
    bad "platform-quota $k = $(fhard "$OUT/$NS-platform.yaml" "$k"), want $(fhard "$OUT/scoped/platformquota.yaml" "$k")"
done
apply_plan_quota "$NS"
apply_platform_quota "$NS"
for k in "${KEYS[@]}"; do
  h="$(lq "$NS" platform-quota "$k")"
  u="$(uq "$NS" platform-quota "$k")"
  eqv "$h" "$(fq "$OUT/scoped/platformquota.yaml" "$k")" && gev "$h" "$u" &&
    pass "live platform-quota $k = the static table, used $(show "$k" "$u") of $(show "$k" "$h")" ||
    bad "live platform-quota $k hard $(hard "$NS" platform-quota "$k") used $(used "$NS" platform-quota "$k")"
done

echo "== 5. the customer over its plan; synced claim"
h="$(lq "$NS" plan-quota requests.cpu)"
u="$(uq "$NS" plan-quota requests.cpu)"
over=""
num "$h" && num "$u" && over="$((h - u + 1))m"
out="$(create new-customer '{"app":"x"}' "${over:-1m}" 16Mi "${over:-1m}" 16Mi || true)"
grep -q "exceeded quota: plan-quota" <<<"$out" && pass "a NEW customer pod over the plan ($over) is refused" || bad "new customer pod ($over): $out"
for p in "${CUSTOMER[@]}"; do
  name="${p%%|*}"
  [ "$(kubectl -n "$NS" get pod "$name" -o jsonpath='{.metadata.name}/{.metadata.deletionTimestamp}' 2>/dev/null || true)" = "$name/" ] &&
    pass "existing customer pod $name keeps running" || bad "customer pod $name disturbed"
done
out="$(create sneaky-x-acme-x-vcluster '{"app.kubernetes.io/instance":"bp-keycloak","vcluster.loft.sh/managed-by":"vcluster"}' 10m 16Mi 10m 16Mi "$CLS" || true)"
grep -q -E "org-platform-scope-synced-pods|may not carry PriorityClass" <<<"$out" && pass "synced pod claiming the class refused" || bad "synced claim: $out"

kubectl -n "$NS" get resourcequota
kubectl -n "$NS" get pods -o custom-columns=NAME:.metadata.name,CLASS:.spec.priorityClassName,PRIORITY:.spec.priority

if [ "$fail" -ne 0 ]; then
  echo "== FAIL: the per-Organization admission scopes do not hold on a real apiserver"
  exit 1
fi
echo "== PASS: every assertion held on a real apiserver"
