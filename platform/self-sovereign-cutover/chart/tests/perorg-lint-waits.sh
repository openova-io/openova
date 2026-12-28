#!/usr/bin/env bash
# SOV-680: the lint of the Organizations' releases waits for the controllers.
#
# After the registry switch the controllers write each Organization's releases
# again, which takes them a while. The step measured once, so it failed on a
# release that was a minute late, and it did not say who held a release back.
# This test runs the rendered lint, its wait and the step's driver for a
# Sovereign with two regions, on a clock that only sleep moves.
#
# Usage: bash tests/perorg-lint-waits.sh [CHART_DIR]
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
WAIT=$(yq -r '.containers[] | select(.name == "egress-block-test") | .env[] | select(.name == "PERORG_HR_WAIT_SECONDS") | .value' "${TMP}/pod.yaml")
case "${WAIT}" in ''|*[!0-9]*) fail "the step has no length for the wait: '${WAIT}'"; WAIT=600 ;; *) pass "the wait is ${WAIT} s long by default" ;; esac
{
  awk '/^run_perorg_hr_values_registry_lint\(\) \{$/ {f=1} f {print} f && /^\}$/ {exit}' "${TMP}/step.sh"
  awk '/# perorg-wait BEGIN/ {f=1} f {print} /# perorg-wait END/ {exit}' "${TMP}/step.sh"
  awk '/^if \[ "\$\{FLUX_SOURCE_HOST_LINT\}" = "true" \]/ {f=1} f {print} f && /^fi$/ {exit}' "${TMP}/step.sh"
} >"${TMP}/blocks.raw"
grep -q '_fs_verdict' "${TMP}/blocks.raw" && grep -q '_pv_scanned' "${TMP}/blocks.raw" || { echo "the step holds no lint or no driver"; exit 1; }

# green_at: from that second on the Organization's release names the Sovereign's
# registry; in region late_region alone it is late at all. unread: that region
# cannot be read.
cat >"${TMP}/prelude.sh" <<'EOF'
set -eu
date() { cat "${D}/clock"; }
sleep() { echo "$1" >>"${D}/slept"; echo $(($(cat "${D}/clock") + $1)) >"${D}/clock"; }
step_fail() { echo "STEP_FAIL: $1"; exit 1; }
kubectl() {
  r=primary
  case "$1" in
    --kubeconfig) r=$(basename "$2" .yaml); shift 2 ;;
    --kubeconfig=*) r=$(basename "${1#--kubeconfig=}" .yaml); shift ;;
  esac
  case "$*" in
    *"patch configmap"*) return 0 ;;
    *"get namespaces"*) echo acme ;;
    *"get helmreleases"*)
      if [ "${r}" = "${UNREAD:-}" ]; then echo "connection refused" >&2; return 1; fi
      h=registry.alpha.example.org
      if [ "${r}" = "${LATE_REGION:-}" ] && [ "$(cat "${D}/clock")" -lt "${GREEN_AT}" ]; then h=origin.example; fi
      echo 'flux-system|cilium||{}'
      echo "acme|shop|acme|{\"image\":\"${h}/shop:1\"}"
      echo "acme|site|acme|{\"image\":\"${h}/site:1\"}" ;;
  esac
}
FLUX_SOURCE_HOST_LINT=false; FLUX_SOURCE_HEALTH_LINT=false; PROVIDER_PACKAGE_HOST_LINT=false; PERORG_HR_VALUES_LINT=true
PERORG_HR_MOTHERSHIP_HOSTS=origin.example; PERORG_HR_ALLOW_RELEASES=""; CUTOVER_NAMESPACE=catalyst; STATUS_CONFIGMAP=status
EOF
cat >"${TMP}/sovereign-ops" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "$*" >>"${D}/ops"
echo '{"command":"release-owners","result":"success","evidence":["region '"$3"': release acme/shop: its owner Application acme/shop: Ready=False (BlueprintMissing): no such Blueprint","region '"$3"': release acme/site: its owner Organization acme: Ready=False (Held): a step is held"],"error":""}'
EOF
chmod +x "${TMP}/sovereign-ops"

# run <case>: ends in rc, out, and the seconds slept.
run() {
  D="${TMP}/$1"; export D
  mkdir -p "${D}/work" "${D}/skc"; : >"${D}/skc/second.yaml"; : >"${D}/slept"; : >"${D}/ops"; echo 1000 >"${D}/clock"
  { cat "${TMP}/prelude.sh"
    sed -e "s#/work/#${D}/work/#g" -e "s#/ops/sovereign-ops#${TMP}/sovereign-ops#g" -e "s#/secondary-kubeconfigs/#${D}/skc/#g" "${TMP}/blocks.raw"
    echo 'echo WENT-ON'; } >"${D}/run.sh"
  WORK_DIR="${D}/work" PERORG_HR_WAIT_SECONDS="${WAIT}" sh "${D}/run.sh" >"${D}/out" 2>&1; rc=$?
  slept=$(awk '{s += $1} END {print s + 0}' "${D}/slept")
}

export GREEN_AT=0 LATE_REGION="" UNREAD=""
run green
if [ "${rc}" = 0 ] && grep -qx WENT-ON "${D}/out" && [ "${slept}" = 0 ]; then pass "green at once: the step goes on and does not wait"; else fail "green at once: rc=${rc}, waited ${slept} s: $(tail -3 "${D}/out")"; fi

export GREEN_AT=1030 LATE_REGION=second
run late
if [ "${rc}" = 0 ] && grep -qx WENT-ON "${D}/out" && [ "$(wc -l <"${D}/slept")" = 2 ]; then pass "green after two rounds: the step goes on"; else fail "green after two rounds: rc=${rc}, slept $(wc -l <"${D}/slept") times: $(tail -3 "${D}/out")"; fi
if grep -q 'region second: not yet written again .*: acme/shop acme/site ;' "${D}/out"; then pass "each round names the releases it waits for"; else fail "a round does not name its releases"; fi

export GREEN_AT=999999
run red
if [ "${rc}" != 0 ] && ! grep -qx WENT-ON "${D}/out"; then pass "red after the limit: the step fails"; else fail "a real finding passed: rc=${rc}"; fi
if [ "${slept}" -ge "${WAIT}" ] && [ "${slept}" -lt $((WAIT + 60)) ]; then pass "it waited the limit and no longer"; else fail "it waited ${slept} s, the limit is ${WAIT} s"; fi
if grep -q '^STEP_FAIL: .*acme/shop: its owner Application acme/shop: Ready=False (BlueprintMissing): no such Blueprint.*acme/site: its owner Organization acme: Ready=False (Held)' "${D}/out"; then
  pass "the verdict names each release with its owner's own reason"
else fail "the verdict names no owner: $(tail -2 "${D}/out")"; fi
if [ "$(cat "${D}/ops")" = 'release-owners --region second --releases acme/shop acme/site ' ]; then pass "it asks for these releases in their region"; else fail "it asks: $(cat "${D}/ops")"; fi

export LATE_REGION="" UNREAD=second
run unread
if [ "${rc}" != 0 ] && ! grep -qx WENT-ON "${D}/out" && grep -q 'FAIL — region second: cannot enumerate helmreleases' "${D}/out"; then pass "a region that cannot be read stays red"; else fail "a region that cannot be read: rc=${rc}: $(tail -3 "${D}/out")"; fi

if [ "${FAILURES}" -gt 0 ]; then echo "RESULT: FAIL (${FAILURES})"; exit 1; fi
echo "RESULT: PASS"
