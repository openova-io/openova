#!/usr/bin/env bash
# SOV-260 — behavioural test for the Day-2 reconciler's closure check and
# repair (12-daytwo-harbor-pin-reconciler.yaml). The reconciler verifies the
# signed release closure against the local registry with
# `sovereign-ops closure-copy --verify-only` and repairs it with the same
# `closure-copy` step 3 runs, behind the one delivery gate.
#
# The script under test is cut from the RENDERED chart (never a hand-kept
# copy) at the `# The Day-2 loop.` marker, so the endless loop is stripped and
# reconcile_once runs once per call. kubectl and sovereign-ops are stubs:
#   - kubectl serves the request / audit / status ConfigMaps from files and
#     records every ConfigMap the cycle writes;
#   - sovereign-ops logs its arguments and answers with the exit code the
#     case sets (0 = complete, 75 = registry unreachable, 1 = incomplete);
#     a successful copy makes the next verify answer 0.
set -uo pipefail

CHART_DIR="$(cd "$(dirname "$0")/.." && pwd)"
TMP="$(mktemp -d)"
trap '[ -n "${KEEP_TMP:-}" ] && echo "kept ${TMP}" || rm -rf "${TMP}"' EXIT
FAILURES=0
fail() { echo "  FAIL — $*"; FAILURES=$((FAILURES + 1)); }
pass() { echo "  ok   — $*"; }

helm template ssc "${CHART_DIR}" --set sovereign.fqdn=hw292.omani.works --set daytwoReconciler.enabled=true \
  --show-only templates/12-daytwo-harbor-pin-reconciler.yaml >"${TMP}/render.yaml" 2>"${TMP}/render.err" || {
  echo "helm template failed:"; cat "${TMP}/render.err"; exit 1
}
awk 'go && /^[[:space:]]*# The Day-2 loop\./{exit} go{print} /^[[:space:]]*- \|$/{go=1}' "${TMP}/render.yaml" \
  | sed -e 's/^              //' -e "s,^WORK=/tmp/daytwo-work$,WORK=\"\${CASE_DIR}/work\"," >"${TMP}/script.sh"
for fn in reconcile_once closure_check closure_repair daytwo_delivery_allowed publish_health; do
  grep -q "^${fn}() {" "${TMP}/script.sh" || { echo "FAIL — ${fn} not found in the extracted reconciler script"; exit 1; }
done
grep -q '^WORK="${CASE_DIR}/work"$' "${TMP}/script.sh" || { echo "FAIL — the WORK line moved; the test cannot redirect it"; exit 1; }
if grep -q '^while : ; do' "${TMP}/script.sh"; then echo "FAIL — the loop was not stripped"; exit 1; fi

mkdir -p "${TMP}/bin"
printf '%s\n' '#!/usr/bin/env bash' \
  'echo "kubectl $*" >> "${CASE_DIR}/kubectl.log"' \
  'case "$*" in' \
  '  *"get configmap self-sovereign-cutover-status"*) cat "${CASE_DIR}/cutoverComplete" 2>/dev/null; exit 0 ;;' \
  '  *"get configmap daytwo-request -o json"*) [ -f "${CASE_DIR}/request.json" ] || exit 1; cat "${CASE_DIR}/request.json"; exit 0 ;;' \
  '  *"get configmap daytwo-audit"*lastConsumedRequestId*) cat "${CASE_DIR}/lastConsumed" 2>/dev/null; exit 0 ;;' \
  '  *"get configmap"*) exit 1 ;;' \
  '  *"get secret release-signing-key"*) printf %s "${STUB_SECRET_KEY:-}"; exit 0 ;;' \
  '  *"create configmap daytwo-audit"*) for a in "$@"; do case "$a" in --from-literal=lastConsumedRequestId=*) printf %s "${a#--from-literal=lastConsumedRequestId=}" >"${CASE_DIR}/lastConsumed" ;; esac; done; exit 0 ;;' \
  '  *"create configmap daytwo-missing"*) for a in "$@"; do case "$a" in --from-file=manifest.txt=*) cp "${a#--from-file=manifest.txt=}" "${CASE_DIR}/manifest.txt" ;; esac; done; exit 0 ;;' \
  '  *"apply -f -"*) cat >/dev/null; exit 0 ;;' \
  'esac' 'exit 0' >"${TMP}/bin/kubectl"
printf '%s\n' '#!/usr/bin/env bash' \
  'echo "$*" >> "${CASE_DIR}/ops.log"' \
  'case " $* " in' \
  '  *" --verify-only "*) exit "$(cat "${CASE_DIR}/verify_rc")" ;;' \
  'esac' \
  'rc="${STUB_COPY_RC:-0}"; [ "$rc" = 0 ] && echo 0 > "${CASE_DIR}/verify_rc"' \
  'exit "$rc"' >"${TMP}/ops"
chmod +x "${TMP}/bin/kubectl" "${TMP}/ops"

# run_cycle <case dir> — one reconcile_once in a fresh shell.
run_cycle() {
  ( export CASE_DIR="$1" PATH="${TMP}/bin:${PATH}" OPS_BIN="${TMP}/ops" \
      HARBOR_PUBLIC_URL="https://registry.hw292.omani.works" HARBOR_PASSWORD="pw" \
      RELEASE_NAMESPACE="cutover" REQUEST_CM="daytwo-request" DELIVERY_AUDIT_CM="daytwo-audit" \
      MISSING_MANIFEST_CM="daytwo-missing" ORIGIN_REGISTRY_HOST="ghcr.io" \
      REGISTRY_PATH_RELEASE="openova-io/release" SOURCE_HOST_LINT_ENABLED="false"
    # shellcheck disable=SC1091
    . "${TMP}/script.sh" >/dev/null
    reconcile_once >"$1/cycle.log" 2>&1
    echo "$CLOSURE_STATUS" > "$1/status" ) 2>>"$1/stderr"
}
# new_case <name> <mode> <verify rc> [publicKey]
new_case() {
  D="${TMP}/$1"; mkdir -p "$D"; : > "$D/ops.log"; echo "$3" > "$D/verify_rc"
  export RECONCILE_MODE="$2" RELEASE_PUBLIC_KEY_B64="${4-a2V5}" STUB_COPY_RC=0 STUB_SECRET_KEY=""
}
copies() { grep -vc -- '--verify-only' "$1/ops.log"; }
health() { cat "$1/work/health"; }

echo "1. detect + an incomplete closure: reported, never copied"
new_case c1 detect 1; run_cycle "$D"
[ "$(copies "$D")" = 0 ] && pass "no copy in detect" || fail "detect mode copied: $(cat "$D/ops.log")"
[ "$(cat "$D/status")" = incomplete ] && pass "status incomplete" || fail "status $(cat "$D/status")"
grep -qx 'NOTREADY closure-incomplete' "$D/work/health" && pass "NOTREADY closure-incomplete" || fail "health: $(health "$D")"
grep -q ALL_PINS_PRESENT "$D/manifest.txt" 2>/dev/null && fail "manifest claims ALL_PINS_PRESENT" || pass "manifest withholds ALL_PINS_PRESENT"

echo "2. detect + a complete closure: READY and the manifest says so"
new_case c2 detect 0; run_cycle "$D"
grep -qx READY "$D/work/health" && pass "READY" || fail "health: $(health "$D")"
grep -q ALL_PINS_PRESENT "$D/manifest.txt" 2>/dev/null && pass "ALL_PINS_PRESENT" || fail "manifest lacks ALL_PINS_PRESENT"
grep -q -- '--verify-only' "$D/ops.log" && ! grep -q -- '--from' "$D/ops.log" && pass "verify reads only the local registry" || fail "verify args: $(cat "$D/ops.log")"

echo "3. request + an open window: one whole-closure repair, then the window closes"
new_case c3 request 1
printf '%s' '{"data":{"requestId":"r1","requestedBy":"admin","scope":"ALL_MISSING"}}' > "$D/request.json"
run_cycle "$D"
[ "$(copies "$D")" = 1 ] && pass "one copy" || fail "copies=$(copies "$D")"
grep -v -- '--verify-only' "$D/ops.log" | grep -q -- '--from ghcr.io' && pass "copy from the origin" || fail "copy args: $(cat "$D/ops.log")"
grep -qx READY "$D/work/health" && pass "READY after the repair" || fail "health: $(health "$D")"
[ "$(cat "$D/lastConsumed" 2>/dev/null)" = r1 ] && pass "request r1 consumed" || fail "r1 not consumed"
echo 1 > "$D/verify_rc"; run_cycle "$D"
[ "$(copies "$D")" = 1 ] && pass "a consumed request never copies again" || fail "copies=$(copies "$D") after consumption"

echo "4. request naming single artifacts: refused, never widened"
new_case c4 request 1
printf '%s' '{"data":{"requestId":"r2","scope":"ghcr.io/openova-io/foo:1.0"}}' > "$D/request.json"
run_cycle "$D"
[ "$(copies "$D")" = 0 ] && pass "per-artifact scope refused" || fail "copied for a per-artifact scope"

echo "5. warm + the registry unreachable (exit 75): transient, no copy"
new_case c5 warm 75; run_cycle "$D"
[ "$(cat "$D/status")" = transient ] && pass "status transient" || fail "status $(cat "$D/status")"
[ "$(copies "$D")" = 0 ] && pass "no copy on a transient verify" || fail "copied on exit 75"
grep -qx 'NOTREADY closure-transient' "$D/work/health" && pass "NOTREADY closure-transient" || fail "health: $(health "$D")"

echo "6. warm + a failing copy: NOTREADY, audited repair-failed"
new_case c6 warm 1; export STUB_COPY_RC=1; run_cycle "$D"
[ "$(copies "$D")" = 1 ] && pass "one copy attempt" || fail "copies=$(copies "$D")"
grep -qx 'NOTREADY closure-incomplete' "$D/work/health" && pass "NOTREADY closure-incomplete" || fail "health: $(health "$D")"
grep -q 'repair-failed' "$D/cycle.log" && pass "repair-failed audited" || fail "no repair-failed audit line"

echo "7. no release key anywhere: never calls sovereign-ops, NOTREADY"
new_case c7 warm 0 ""; run_cycle "$D"
[ -s "$D/ops.log" ] && fail "sovereign-ops ran without a key" || pass "sovereign-ops not run"
grep -qx 'NOTREADY closure-no-release-key' "$D/work/health" && pass "NOTREADY closure-no-release-key" || fail "health: $(health "$D")"

echo "8. the key falls back to flux-system/release-signing-key"
new_case c8 detect 0 ""; export STUB_SECRET_KEY="a2V5"; run_cycle "$D"
grep -qx READY "$D/work/health" && pass "READY with the fallback key" || fail "health: $(health "$D")"

echo
if [ "${FAILURES}" -gt 0 ]; then echo "daytwo-closure: ${FAILURES} failure(s)"; exit 1; fi
echo "daytwo-closure: all cases pass"
