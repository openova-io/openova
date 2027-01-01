#!/usr/bin/env bash
# Cutover step 08 fails at once when a roll cannot finish or the Sovereign's registry
# does not answer, and names what is stuck.
#
# WHAT WAS MEASURED. On a fresh two-region install on 20 Nov 2026 (hw310) step 08's
# forced roll of deployment/harbor-registry left its new Pod in ImagePullBackOff. The
# roll was reported after its 600 s budget as "ROLL_FAIL deployment/harbor-registry",
# without the Pod or the image; the sweep went on to roll three more workloads; the
# retried Job then spent 23 minutes in the pre-hold self-heal, 138 copies into the
# registry that was down, none OK. The engine recorded no failure for about two hours.
#
# THE RULE. A roll has one budget (values freshPullProof.timeoutSeconds). When it is
# over and the roll did not finish, the step fails at once, rolls nothing more, and its
# last line and step.egress-block-test.lastError name the workload, each Pod that is
# not Ready, and each container's waiting reason and image. Before each self-heal copy
# round the step asks the registry whether it answers; a round without an answer copies
# nothing, and offlineMirror.selfHeal.registryAnswer.rounds such rounds in a row fail
# the step with "the Sovereign's registry does not answer" and the registry Pods' states.
#
# WHAT THIS TEST DOES. It renders the chart and cuts from step 08's script the blocks
# step-record, mirror-completeness and fresh-pull-run and the roll functions, then runs
# them under /bin/sh with `set -eu` and stubbed kubectl, curl, sleep and skopeo:
#   1 a roll whose new Pod never becomes Ready fails within its budget, names the
#     workload, the Pod, its waiting reason and its image, and rolls nothing after it
#   2 rolls that finish pass and roll every workload
#   3 a registry that never answers fails the self-heal after the stated rounds, across
#     images, with the registry message and the registry Pod, and copies nothing
#   4 a registry that answers is copied into as before; the check is told the switches of
#     the capabilities, whose images step 03 left out, and none when none is set
# On origin/main the render has no block step-record: the test fails (and there the
# roll record names no Pod and the sweep goes on; the self-heal copies without asking).
#
# Usage: bash tests/step08-fails-at-once-names-what-is-stuck.sh [CHART_DIR]
set -uo pipefail

CHART_DIR="${1:-$(cd "$(dirname "${BASH_SOURCE[0]:-$0}")/.." && pwd)}"
CHART_DIR="$(cd "${CHART_DIR}" && pwd)"
FQDN="hw310.omani.works"
TMP="$(mktemp -d)"
trap 'rm -rf "${TMP}"' EXIT
FAILURES=0
fail() { echo "  FAIL — $*"; FAILURES=$((FAILURES + 1)); }
pass() { echo "  ok   — $*"; }

helm template ssc "${CHART_DIR}" --set closureCopy.version=1.2.3 --set closureCopy.capabilities=SPEECH=false --set sovereign.fqdn="${FQDN}" --set sovereign.harborPublicURL="https://registry.${FQDN}" \
  >"${TMP}/render.yaml" 2>"${TMP}/render.err" || { echo "helm template failed:"; cat "${TMP}/render.err"; exit 1; }
yq 'select(.kind == "ConfigMap" and .metadata.name == "cutover-step-08-egress-block-test") | .data["podSpec"]' "${TMP}/render.yaml" >"${TMP}/s08.yaml"
yq '.containers[0].args[0]' "${TMP}/s08.yaml" >"${TMP}/s08.sh"
yq '.containers[0].env[] | select(has("value")) | "export " + .name + "='"'"'" + .value + "'"'"'"' "${TMP}/s08.yaml" >"${TMP}/env.sh"
block() { awk -v b="# $2 BEGIN" -v e="# $2 END" '$0 == b {f = 1} f {print} $0 == e {f = 0}' "$1"; }
fn() { awk -v n="$2() {" '$0 == n {f = 1} f {print} f && $0 == "}" {f = 0}' "$1"; }
block "${TMP}/s08.sh" step-record >"${TMP}/record.sh"
block "${TMP}/s08.sh" closure-check >"${TMP}/closure.sh"
{ for f in long roll_failed roll_and_check_workload workload_rwo_evs_reason run_fresh_pull_proof run_fresh_pull_all; do fn "${TMP}/s08.sh" "${f}"; done
  block "${TMP}/s08.sh" fresh-pull-run; } >"${TMP}/roll.sh"
for f in status_record step_fail workload_pod_states; do
  grep -q "^${f}() {$" "${TMP}/record.sh" || { echo "[step08-at-once] step 08 of the render has no block step-record with ${f}: nothing to run"; exit 1; }
done
grep -q '^closure_verify() {$' "${TMP}/closure.sh" || { echo "[step08-at-once] the block closure-check of the render has no closure_verify"; exit 1; }
for f in roll_failed roll_and_check_workload run_fresh_pull_all; do
  grep -q "^${f}() {$" "${TMP}/roll.sh" || { echo "[step08-at-once] step 08 of the render has no ${f}"; exit 1; }
done
grep -q '^# fresh-pull-run END$' "${TMP}/roll.sh" || { echo "[step08-at-once] step 08 of the render has no block fresh-pull-run"; exit 1; }
BUDGET=$(sed -n "s/^export FRESH_PULL_TIMEOUT='\([0-9]*\)'$/\1/p" "${TMP}/env.sh")
[ -n "${BUDGET}" ] || { echo "[step08-at-once] the render states no roll budget (FRESH_PULL_TIMEOUT)"; exit 1; }

REG_IMG="harbor.openova.io/proxy-dockerhub/goharbor/registry-photon:v2.14.3"
CTL_IMG="harbor.openova.io/proxy-dockerhub/goharbor/harbor-registryctl:v2.14.3"
POD="harbor-registry-779f7d4b56-v6vrj"
cat >"${TMP}/pods.json" <<JSON
{"items": [{"metadata": {"name": "${POD}"}, "spec": {"nodeName": "a-w455a23"},
  "status": {"phase": "Pending", "conditions": [{"type": "Ready", "status": "False", "reason": "ContainersNotReady"}],
   "containerStatuses": [
    {"name": "registry", "ready": false, "image": "${REG_IMG}", "state": {"waiting": {"reason": "ImagePullBackOff"}}},
    {"name": "registryctl", "ready": false, "image": "${CTL_IMG}", "state": {"waiting": {"reason": "ImagePullBackOff"}}}]}}]}
JSON
mkdir -p "${TMP}/bin"
printf '#!/bin/sh\necho "skopeo version 1.16.1"\n' >"${TMP}/bin/skopeo"
chmod +x "${TMP}/bin/skopeo"

# The stubs. kubectl answers the workloads, the registry Deployment and its Pods, and
# records every call; a roll of a workload named in ${D}/stuck never finishes. curl
# answers the registry probe with ${D}/probe ("none": no HTTP answer, curl exit 7) and
# every manifest HEAD with 502. offlinemirror_* stand for the resolver.
cat >"${TMP}/stubs.sh" <<'STUBS'
set -eu
sleep() { echo "$1" >>"${D}/sleeps"; }
kubectl() {
  echo "kubectl $*" >>"${D}/kubectl.log"
  case "$*" in
    "get deployments -A -o jsonpath="*) cat "${D}/workloads" ;;
    "get daemonsets -A -o jsonpath="*|"get statefulsets -A -o jsonpath="*) ;;
    "get nodes -o jsonpath="*) echo me-east-215-a ;;
    "get deployment "*" -o jsonpath={range .spec.template.spec.volumes"*) ;;
    "patch deployment/"*) ;;
    "rollout status deployment/"*) [ ! -f "${D}/slow" ] || exec sleep 40; ! grep -qxF "${3#deployment/}" "${D}/stuck" ;;
    "get deployment harbor-registry -n harbor -o json") echo '{"spec": {"selector": {"matchLabels": {"app": "harbor", "component": "registry"}}}}' ;;
    "get pods -n harbor -l app=harbor,component=registry -o jsonpath="*) echo "ImagePullBackOff ImagePullBackOff " ;;
    "get pods -n harbor -l app=harbor,component=registry -o json") cat "${D}/../pods.json" ;;
    *" patch configmap "*) printf '%s\n' "$*" >>"${D}/patches" ;;
    *) echo "unexpected kubectl $*" >&2; return 1 ;;
  esac
}
curl() {
  for _a in "$@"; do _last="${_a}"; done
  case "${_last}" in
    */v2/) echo probe >>"${D}/probes"; [ "$(cat "${D}/probe")" != none ] || { printf '000'; return 7; }; cat "${D}/probe" ;;
    */manifests/*) printf '502' ;;
    *) return 22 ;;
  esac
}
STUBS
# The sovereign-ops stub of the closure check: logs its arguments, exits with ${D}/ops_rc.
printf '%s\n' '#!/bin/sh' 'echo "$*" >>"${D}/copies"' 'exit "$(cat "${D}/ops_rc" 2>/dev/null || echo 0)"' >"${TMP}/ops"
chmod +x "${TMP}/ops"

# run <case> <part> [registry answer]: the record block and the part under /bin/sh with
# set -eu; the log is <case>/out, the exit code <case>/rc.
run() {
  local d="${TMP}/$1"
  mkdir -p "${d}/work"; : >"${d}/kubectl.log"; : >"${d}/patches"; : >"${d}/probes"; : >"${d}/copies"; : >"${d}/sleeps"
  [ -f "${d}/stuck" ] || : >"${d}/stuck"
  printf '%s\n' "${3:-none}" >"${d}/probe"
  for f in record "$2"; do sed -e "s#/work/#${d}/work/#g" -e "s#/ops/sovereign-ops#${TMP}/ops#g" "${TMP}/${f}.sh" >"${d}/${f}.sh"; done
  ( cd "${d}" && PATH="${TMP}/bin:${PATH}" D="${d}" sh -c '. "$1"; . "$2"; POLICY_APPLIED=yes; RUN_ID=1765000910; HARBOR_USERNAME=admin; HARBOR_PASSWORD=x; RELEASE_PUBLIC_KEY_B64="${KEY-a2V5}"; . "$3"; . "$4"; echo "STEP WENT ON"' \
    sh "${TMP}/env.sh" "${TMP}/stubs.sh" "${d}/record.sh" "${d}/$2.sh" ) >"${d}/out" 2>&1
  echo $? >"${d}/rc"
}
show() { echo "    case $1: exit $(cat "${TMP}/$1/rc")"; sed 's/^/      | /' "${TMP}/$1/out"; }
has() { grep -qF -- "$2" "${TMP}/$1/out"; }

echo "── Case 1: a roll whose Pod never becomes Ready fails within its budget, names what is stuck, rolls nothing after it ──"
mkdir -p "${TMP}/1"
printf 'deployment harbor harbor-registry=%s %s \ndeployment harbor harbor-portal=harbor.openova.io/proxy-dockerhub/goharbor/harbor-portal:v2.14.3 \n' \
  "${REG_IMG}" "${CTL_IMG}" >"${TMP}/1/workloads"
echo harbor-registry >"${TMP}/1/stuck"
run 1 roll
FATAL=$(grep -F '[egress-block-test] FATAL: FRESH-PULL proof FAILED' "${TMP}/1/out" || true)
printf '%s\n' "${FATAL}" >"${TMP}/1/fatal"
if [ "$(cat "${TMP}/1/rc")" != 0 ] && ! has 1 "STEP WENT ON" \
    && grep -qxF "kubectl rollout status deployment/harbor-registry -n harbor --timeout=${BUDGET}s" "${TMP}/1/kubectl.log" \
    && ! grep -qE '(patch|rollout status) deployment/harbor-portal' "${TMP}/1/kubectl.log" \
    && grep -qF "deployment harbor/harbor-registry did not roll out under deny-egress (budget ${BUDGET}s)" "${TMP}/1/fatal" \
    && grep -qF "Pod ${POD} (node a-w455a23, Pending, Ready=False): container registry waiting ImagePullBackOff image ${REG_IMG}" "${TMP}/1/fatal" \
    && grep -qF "container registryctl waiting ImagePullBackOff image ${CTL_IMG}" "${TMP}/1/fatal" \
    && grep -F 'step.egress-block-test.lastError' "${TMP}/1/patches" >"${TMP}/1/lasterror" && grep -qF "${POD}" "${TMP}/1/lasterror"; then
  pass "the step fails at the end of the ${BUDGET}s budget, names harbor-registry, ${POD}, ImagePullBackOff and both images, records it as lastError, and rolls no further workload"
else fail "case 1"; show 1; fi

echo "── Case 2: rolls that finish pass, and every workload is rolled ──"
mkdir -p "${TMP}/2"; cp "${TMP}/1/workloads" "${TMP}/2/workloads"
run 2 roll
if [ "$(cat "${TMP}/2/rc")" = 0 ] && has 2 "STEP WENT ON" && grep -q 'rollout status deployment/harbor-portal' "${TMP}/2/kubectl.log" \
    && ! grep -q 'lastError' "${TMP}/2/patches"; then
  pass "both rolls finish, both are rolled, the step goes on and records no failure"
else fail "case 2"; show 2; fi

echo "── Case 3: a registry that does not answer (closure-copy exit 75) fails before the hold, recorded as lastError ──"
mkdir -p "${TMP}/3"; echo 75 >"${TMP}/3/ops_rc"
run 3 closure
if [ "$(cat "${TMP}/3/rc")" != 0 ] && ! has 3 "STEP WENT ON" && ! has 3 "closure check PASS" \
    && has 3 "closure-copy --verify-only exited 75, 75 = transient" \
    && grep -q -- '--verify-only' "${TMP}/3/copies" && ! grep -q -- '--from' "${TMP}/3/copies" \
    && grep -q -- "--to registry.${FQDN}" "${TMP}/3/copies" \
    && grep -F 'step.egress-block-test.lastError' "${TMP}/3/patches" >"${TMP}/3/lasterror" && grep -qF "closure is not complete" "${TMP}/3/lasterror"; then
  pass "one verify of the local registry only, the step fails at once naming exit 75, recorded as lastError"
else fail "case 3"; show 3; fi

echo "── Case 4: a complete closure passes and the step goes on ──"
mkdir -p "${TMP}/4"; echo 0 >"${TMP}/4/ops_rc"
run 4 closure
if [ "$(cat "${TMP}/4/rc")" = 0 ] && has 4 "closure check PASS" && has 4 "STEP WENT ON" \
    && [ "$(grep -c . "${TMP}/4/copies")" = 1 ] && ! grep -q 'lastError' "${TMP}/4/patches"; then
  pass "one verify, PASS, no failure recorded"
else fail "case 4"; show 4; fi
grep -q -- " --capabilities SPEECH=false" "${TMP}/4/copies" && pass "the verify leaves out what step 03 left out" \
  || { fail "case 4: the verify is not told the switches"; cat "${TMP}/4/copies"; }
mkdir -p "${TMP}/4w"; echo 0 >"${TMP}/4w/ops_rc"
sed -i "s/^export RELEASE_CAPABILITIES=.*/export RELEASE_CAPABILITIES=''/" "${TMP}/env.sh"
run 4w closure
if [ "$(cat "${TMP}/4w/rc")" = 0 ] && grep -q -- --verify-only "${TMP}/4w/copies" && ! grep -q -- --capabilities "${TMP}/4w/copies"; then
  pass "no switch set: the whole release is verified"
else fail "case 4, no switch"; show 4w; fi

mkdir -p "${TMP}/4v"; echo 0 >"${TMP}/4v/ops_rc"
sed -i "s/^export RELEASE_VERSION=.*/export RELEASE_VERSION=''/" "${TMP}/env.sh"
run 4v closure
sed -i "s/^export RELEASE_VERSION=.*/export RELEASE_VERSION='1.2.3'/" "${TMP}/env.sh"
if [ "$(cat "${TMP}/4v/rc")" != 0 ] && ! has 4v "STEP WENT ON" && has 4v "no release version" && [ ! -s "${TMP}/4v/copies" ]; then
  pass "no release version: no verify, the step fails"
else fail "case 4, no version"; show 4v; fi

echo "── Case 5: no release key anywhere: the step fails and sovereign-ops never runs ──"
mkdir -p "${TMP}/5"; echo 0 >"${TMP}/5/ops_rc"
KEY="" run 5 closure
if [ "$(cat "${TMP}/5/rc")" != 0 ] && ! has 5 "STEP WENT ON" && has 5 "no release public key" && [ ! -s "${TMP}/5/copies" ]; then
  pass "no key: no verify, the step fails"
else fail "case 5"; show 5; fi

echo "── Case 6: the Pod is ended during a roll: the network opens at once, no further workload is rolled (SOV-694) ──"
mkdir -p "${TMP}/6"; cp "${TMP}/1/workloads" "${TMP}/6/workloads"; : >"${TMP}/6/slow"; : >"${TMP}/6/kubectl.log"
{ echo 'echo $$ >"${D}/pid"; hold_release() { echo RELEASED; }'; block "${TMP}/s08.sh" hold-guard; cat "${TMP}/roll.sh"; } >"${TMP}/ended.sh"
run 6 ended &
for _ in $(seq 100); do grep -q 'rollout status' "${TMP}/6/kubectl.log" && break; sleep 0.1; done
began=${SECONDS}; kill -TERM "$(cat "${TMP}/6/pid")"; wait
if [ "$(cat "${TMP}/6/rc")" = 143 ] && [ $((SECONDS - began)) -lt 10 ] && [ "$(grep -c RELEASED "${TMP}/6/out")" = 2 ] \
    && ! grep -q 'deployment/harbor-portal' "${TMP}/6/kubectl.log"; then
  pass "the step ends within the roll and releases the hold"
else fail "case 6, after $((SECONDS - began)) s"; show 6; fi

echo
if [ "${FAILURES}" -gt 0 ]; then echo "[step08-at-once] ${FAILURES} case(s) FAILED"; exit 1; fi
echo "[step08-at-once] all cases passed"
