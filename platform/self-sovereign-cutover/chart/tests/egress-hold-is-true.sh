#!/usr/bin/env bash
# SOV-680: nothing opens a way out while the hold stands, and no exit of the
# step leaves a region closed.
#
# Allow rules of several network policies add up, so the step closes with a deny
# what the other policies of a region open (sovereign-ops egress-ways --phase
# close) and reads them again after the apply and in each poll of the window
# (--phase check). What the subcommand decides is tested in Go
# (core/cmd/sovereign-ops/internal/egressways; with the step's own arguments and
# every cloud pack in internal/cloudopening/step_test.go). This test runs the rendered
# blocks of the step, from the first region's apply to the removal of the holds,
# for a Sovereign with two regions. A stub kubectl keeps the hold each region has.
#
# Usage: bash tests/egress-hold-is-true.sh [CHART_DIR]
set -uo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "${TMP}"' EXIT
FAILURES=0
fail() { echo "  FAIL - $*"; FAILURES=$((FAILURES + 1)); }
pass() { echo "  ok   - $*"; }

helm template ssc "${CHART_DIR}" --set sovereign.fqdn=alpha.example.org \
  --show-only templates/08-egress-block-test-job.yaml >"${TMP}/render.yaml" || exit 1
yq -r '.data.podSpec' "${TMP}/render.yaml" >"${TMP}/pod.yaml" || exit 1
yq -r '.containers[] | select(.name == "egress-block-test") | .args[0]' "${TMP}/pod.yaml" >"${TMP}/step.sh" || exit 1
S="${TMP}/step.sh"
{
  awk '/# egress-ways BEGIN/ {f=1} f {print} /# egress-ways END/ {exit}' "${S}"
  awk '/# cloud-opening-primary BEGIN/ || /^  if \[ -f \/work\/egress-deny\.yaml \]; then$/ {f=1} f && /^else$/ {exit} f {print}' "${S}"
  awk '/^secondary_policy_teardown\(\) \{$/ {f=1} f && /# region-verdict BEGIN/ {exit} f {print}' "${S}"
} >"${TMP}/blocks.raw"
for want in 'apply -f /work/egress-deny.yaml' 'extending the deny-egress hold' 'window complete' 'secondary egressDeny removed'; do
  grep -qF -- "${want}" "${TMP}/blocks.raw" || { echo "the blocks of the step do not hold '${want}'"; exit 1; }
done

# kubectl keeps each region's hold in live/<region>. FAIL_APPLY=<region>: the
# answer of that apply is lost, the object is there. TERM_APPLY=<region>: the
# Pod is ended in that apply.
cat >"${TMP}/kubectl" <<'EOF'
#!/usr/bin/env bash
region=primary; verb=""; file=""
while [ $# -gt 0 ]; do
  case "$1" in
    --kubeconfig) region=$(basename "$2" .yaml); shift ;;
    --kubeconfig=*) region=$(basename "${1#--kubeconfig=}" .yaml) ;;
    apply|delete|get) verb=$1 ;;
    -f) file=$2; shift ;;
  esac
  shift
done
case "${verb}" in
  delete) rm -f "${D}/live/${region}" ;;
  apply)
    cp "${file}" "${D}/live/${region}"; echo "${region}" >>"${D}/applied"
    [ "${TERM_APPLY:-}" != "${region}" ] || kill -TERM "$(cat "${D}/pid")"
    [ "${FAIL_APPLY:-}" != "${region}" ] || { echo "connection lost" >&2; exit 1; } ;;
esac
exit 0
EOF
# egress-ways: a policy that opens a way out is the file late/<region>; it is
# there from the start, or from the first read of the region in the window on
# (late/<region>.window).
cat >"${TMP}/sovereign-ops" <<'EOF'
#!/usr/bin/env bash
echo "$*" >>"${D}/ops"
[ "$1" = egress-ways ] || { echo '{"evidence":["600"],"error":""}'; exit 0; }
case "$3" in
  close)
    [ "${REFUSED:-}" != "$5" ] || { echo '{"result":"failed","evidence":[],"error":"region '"$5"': its network policies cannot be read"}'; exit 1; }
    echo "closed" >>"$7"
    echo '{"result":"success","evidence":["*.'"$5"'.cloud.example port-53-everywhere","closed for the hold: origin.example, opened by CiliumNetworkPolicy registry/registry"],"error":""}' ;;
  check)
    for r in $5; do
      grep -qx closed "${D}/live/${r}" 2>/dev/null || { echo '{"result":"failed","evidence":[],"error":"region '"${r}"': the closed hold is not there"}'; exit 1; }
      if [ -f "${D}/late/${r}" ]; then echo '{"result":"failed","evidence":[],"error":"region '"${r}"': NetworkPolicy tools/late opens a way out to 0.0.0.0/0 that the hold does not close"}'; exit 1; fi
      [ ! -f "${D}/late/${r}.window" ] || mv "${D}/late/${r}.window" "${D}/late/${r}"
    done
    echo '{"result":"success","evidence":[],"error":""}' ;;
esac
EOF
chmod +x "${TMP}/kubectl" "${TMP}/sovereign-ops"

cat >"${TMP}/prelude.sh" <<'EOF'
set -eu
echo $$ >"${D}/pid"
step_fail() { echo "STEP_FAIL: $1"; exit 1; }
status_record() { echo "RECORD $1=$2"; }
ws_regressed() { :; }
getent() { :; }
ENFORCE_CIDR_BLOCK=true; DEFAULT_DENY_EGRESS=true; POLICY_APPLIED=""; RUN_ID=7
SECONDARY_EXTRA_ALLOW_CIDRS=""; SOVEREIGN_FQDN=alpha.example.org; LOCAL_REGISTRY_HOST=registry.alpha.example.org
PROOF_ARGS=""; FRONT_DOOR_JUDGED=""; FRONT_DOOR_HOSTS=""; STATUS_CONFIGMAP=status
EOF

# start <case>: a fresh folder for the case.
start() {
  D="${TMP}/$1"; export D
  mkdir -p "${D}/work/cloud-opening" "${D}/live" "${D}/late" "${D}/skc"
  : >"${D}/skc/second.yaml"; : >"${D}/ops"; : >"${D}/applied"
  echo base >"${D}/work/egress-deny.yaml"
  : >"${D}/work/cloud-opening/primary.yaml"; : >"${D}/work/cloud-opening/second.yaml"
  sed -e "s#/work/#${D}/work/#g" -e "s#/ops/sovereign-ops#${TMP}/sovereign-ops#g" \
    -e "s#/secondary-kubeconfigs/#${D}/skc/#g" -e "s#^poll_interval=30#poll_interval=${POLL:-1}#" "${TMP}/blocks.raw" >"${D}/blocks.sh"
  { cat "${TMP}/prelude.sh" "${D}/blocks.sh"; echo 'echo "new_failures=${new_failures}"'; } >"${D}/run.sh"
}
# go: the step's shell in the background, as a process of its own that a signal
# reaches alone; ends in its exit code.
go() {
  PATH="${TMP}:${PATH}" DURATION_SECONDS="${DURATION:-2}" sh "${D}/run.sh" >"${D}/out" 2>&1 &
  step=$!
  if [ -n "${TERM_WINDOW:-}" ]; then
    local i=0
    until grep -q 'entering .* survival window' "${D}/out" || [ "${i}" -ge 100 ]; do sleep 0.1; i=$((i + 1)); done
    sleep 1; began=${SECONDS}; kill -TERM "${step}"
  fi
  wait "${step}"; rc=$?
}
released() {
  if [ -z "$(ls "${D}/live")" ] && [ -s "${D}/applied" ]; then pass "$1: no region stays closed"
  else fail "$1: still closed: $(ls "${D}/live" | tr '\n' ' '); applied: $(tr '\n' ' ' <"${D}/applied")"; fi
}
says() { if grep -qF -- "$1" "${D}/out"; then pass "$2"; else fail "$2: $(tail -4 "${D}/out")"; fi; }

echo "1. nothing opens a way out"
start clean; go
if [ "${rc}" = 0 ] && grep -qx 'new_failures=0' "${D}/out"; then pass "the window ends clean"; else fail "rc=${rc}: $(tail -4 "${D}/out")"; fi
released "after the window"
for r in primary second; do
  says "region ${r}: beside the cluster itself, these stay open during the hold: *.${r}.cloud.example port-53-everywhere" "region ${r}: the log lists what stays open"
  says "RECORD step.egress-block-test.region.${r}.stayedOpen=7:*.${r}.cloud.example port-53-everywhere" "region ${r}: the report carries that list"
  says "region ${r}: closed for the hold: origin.example, opened by CiliumNetworkPolicy registry/registry" "region ${r}: the way out another policy opens is closed and named"
done

echo "2. a policy that comes later, in the window"
for r in primary second; do
  start "late-${r}"; : >"${D}/late/${r}.window"; go
  if [ "${rc}" = 0 ] && ! grep -qx 'new_failures=0' "${D}/out"; then pass "region ${r}: the window counts it"; else fail "region ${r}: rc=${rc}: $(tail -4 "${D}/out")"; fi
  says "region ${r}: NetworkPolicy tools/late opens a way out to 0.0.0.0/0" "region ${r}: the step names the policy"
  if [ "${r}" = primary ]; then f=own_region_failed.txt; w=network-policies; else f=secondary_failed_regions.txt; w=second; fi
  if grep -qx "${w}" "${D}/work/${f}" 2>/dev/null; then pass "region ${r}: its verdict is failed"; else fail "region ${r}: its verdict is not failed"; fi
  released "region ${r}"
done

echo "3. a way out that is open when the hold is applied"
for r in primary second; do
  start "open-${r}"; : >"${D}/late/${r}"; go
  if [ "${rc}" = 1 ]; then pass "region ${r}: the step fails"; else fail "region ${r}: rc=${rc}"; fi
  says "STEP_FAIL: SOV-680: the hold does not close region ${r}: region ${r}: NetworkPolicy tools/late" "region ${r}: the step says why"
  released "region ${r}"
done

echo "4. a region whose policies cannot be read"
start unread; export REFUSED=second; go; unset REFUSED
if [ "${rc}" = 1 ]; then pass "the step fails"; else fail "rc=${rc}"; fi
says "STEP_FAIL: SOV-680: the hold did not begin in region second" "the step names the region"
released "an unread region"

echo "5. an apply whose answer is lost"
for r in primary second; do
  start "lost-${r}"; export FAIL_APPLY=${r}; go; unset FAIL_APPLY
  if [ "${rc}" != 0 ]; then pass "region ${r}: the step fails"; else fail "region ${r}: rc=${rc}"; fi
  released "region ${r}"
done

echo "6. the Pod is ended"
for r in primary second; do
  start "term-${r}"; export TERM_APPLY=${r}; go; unset TERM_APPLY
  if [ "${rc}" = 143 ]; then pass "in the apply of region ${r}: the step ends"; else fail "in the apply of region ${r}: rc=${rc}, the step went on"; fi
  released "in the apply of region ${r}"
done
POLL=20; DURATION=60; start term-window; TERM_WINDOW=yes; go; TERM_WINDOW=""
if [ "${rc}" = 143 ] && [ $((SECONDS - began)) -lt 10 ]; then pass "in the window: the step ends at once"; else fail "in the window: rc=${rc} after $((SECONDS - began)) s"; fi
released "in the window"

if [ "${FAILURES}" -gt 0 ]; then echo "RESULT: FAIL (${FAILURES})"; exit 1; fi
echo "RESULT: PASS"
