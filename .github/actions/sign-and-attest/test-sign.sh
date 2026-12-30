#!/usr/bin/env bash
# Test of the step "Sign, attest and verify" of .github/actions/sign-and-attest/action.yaml.
#
# It runs the body of that step with stand-in `cosign`, `sleep` and Syft commands, in 17 cases, and
# checks which cosign commands ran and when the step waited. The stand-in cosign records its
# arguments and keeps the entries of a stand-in registry, which can serve a write late; the
# stand-in sleep only records. Cases 1 to 6 run with an Actions identity token
# (ACTIONS_ID_TOKEN_REQUEST_URL set), as on GitHub's runners:
#   1. on main with the release key: the keyless signature, the release-key signature without a
#      log upload, the attestation, the two keyless verifications and the release-key verification
#      against keys/release-cosign.pub, in this order;
#   2. on main without the key: the keyless commands only, and a warning;
#   3. on another ref with the key: the keyless commands only, and a notice;
#   4. on main with the key and no public key file: the step fails before cosign runs;
#   5. on main with the key, when the release-key verification fails: the step fails;
#   6. on main with the key, when the release-key signature fails: the step fails.
# Cases 7 to 9 run without it, as on the repository's own runner (scripts/ci-runner):
#   7. on main with the key: the release-key signature and attestation without a log upload, and
#      their two verifications against keys/release-cosign.pub; no keyless command;
#   8. on main without the key: the step fails before cosign runs;
#   9. on another ref with the key: the step fails before cosign runs.
# Cases 10 to 17 are about a registry that answers "nothing there" after it took a write. The step
# waits for its own write and for nothing else:
#  10. the attestation is served at the third read: the step waits 1 and 2 seconds and passes;
#  11. the attestation is never served: the step fails after 60 seconds, says that the registry did
#      not serve its write, and verifies nothing;
#  12. the attestation is served and does not verify: the step fails at once, with one verification
#      and no wait;
#  13. as 12, but served late: the wait is for the presence only, the verification runs once;
#  14. the keyless signature is served late: the release-key signature waits for it, and both are
#      there at the end (cosign replaces the tag when it reads "not found" before it writes);
#  15. the release-key signature is served late and the keyless one is there: the older entry does
#      not pass for the new one;
#  16. the release-key signature is never served: the step fails before it attests;
#  17. the registry refuses the read back: the step fails at once with cosign's words.
# Last, the copy for the repository's own runner (scripts/ci-runner/shims) must be the same file.
# It needs bash and Python 3 with PyYAML. No network, no registry, no cosign.
#
# Run from the repository root: bash .github/actions/sign-and-attest/test-sign.sh
# Exit 0: every case passed. Exit 1: a case failed; the lines above name it.

set -euo pipefail

ACTION="$(cd "$(dirname "$0")" && pwd)/action.yaml"
WORK="$(mktemp -d)"
trap 'rm -rf "${WORK}"' EXIT

# The body of the step "Sign, attest and verify", exactly as the runner gets it.
python3 - "$ACTION" "${WORK}/step.sh" <<'PY'
import sys
import yaml

steps = yaml.safe_load(open(sys.argv[1], encoding="utf-8"))["runs"]["steps"]
body = [s["run"] for s in steps if s.get("name") == "Sign, attest and verify"]
if len(body) != 1:
    sys.exit("test-sign: the action has %d steps named 'Sign, attest and verify'" % len(body))
with open(sys.argv[2], "w", encoding="utf-8") as handle:
    handle.write(body[0])
PY

# Stand-in commands. cosign writes one line per call to $CALLS: its arguments, and for a call
# with --key whether the key and its password reached it. STUB_FAIL makes the call whose
# arguments start with that text fail. The entries lie in $REGISTRY/signature and
# $REGISTRY/attestation. STUB_LATE="<keyless|key|attestation> <n>" makes the next n reads after
# that write answer with what was there before it. As in cosign 2.4.1, a write reads the entries,
# adds one and writes them all, and verify-attestation without any entry prints an empty list.
mkdir -p "${WORK}/bin"
cat > "${WORK}/bin/cosign" <<'SH'
#!/usr/bin/env bash
line="$*"
case " $* " in
  *" --key env://RELEASE_KEY "*) line="${line} [key=${RELEASE_KEY:-} password=${COSIGN_PASSWORD:-}]" ;;
esac
echo "$line" >> "$CALLS"
if [ -n "${STUB_FAIL:-}" ] && [[ "$*" == "${STUB_FAIL}"* ]]; then
  echo "Error: stand-in refusal" >&2
  exit 1
fi

# entries <signature|attestation>: what the registry answers to this read.
entries() {
  local left=0
  if [ -s "$REGISTRY/$1.late" ]; then left="$(cat "$REGISTRY/$1.late")"; fi
  if [ "$left" -gt 0 ]; then
    echo $((left - 1)) > "$REGISTRY/$1.late"
    cat "$REGISTRY/$1.before"
  elif [ -f "$REGISTRY/$1" ]; then
    cat "$REGISTRY/$1"
  fi
}

# add <signature|attestation> <keyless|key|attestation> <entry>
add() {
  local seen late
  seen="$(entries "$1")"
  if [ -n "$seen" ]; then seen="${seen}"$'\n'; fi
  printf '%s' "$seen" > "$REGISTRY/$1.before"
  printf '%s%s\n' "$seen" "$3" > "$REGISTRY/$1"
  late="${STUB_LATE:-none 0}"
  if [ "${late% *}" = "$2" ]; then echo "${late#* }" > "$REGISTRY/$1.late"; fi
}

case "$1 $*" in
  "sign "*" --key "*) add signature key '{"Base64Signature":"eA==","Cert":null}' ;;
  "sign "*) add signature keyless '{"Base64Signature":"eA==","Cert":{"Raw":"eA=="}}' ;;
  "attest "*) add attestation attestation '{"payloadType":"application/vnd.in-toto+json"}' ;;
  "download download signature "*)
    got="$(entries signature)"
    if [ -z "$got" ]; then echo "Error: no signatures associated with $3" >&2; exit 1; fi
    echo "$got" ;;
  "download download attestation "*)
    got="$(entries attestation)"
    if [ -z "$got" ]; then echo "Error: found no attestations" >&2; exit 1; fi
    echo "$got" ;;
  "verify "*)
    want='"Cert":{'
    if [ "$2" = --key ]; then want='"Cert":null'; fi
    got="$(entries signature)"
    if [[ "$got" != *"$want"* ]]; then echo "Error: no signatures found" >&2; exit 1; fi ;;
  "verify-attestation "*)
    got="$(entries attestation)"
    if [ -z "$got" ]; then echo "Error: no matching attestations: " >&2; exit 1; fi ;;
esac
SH
cat > "${WORK}/bin/sleep" <<'SH'
#!/usr/bin/env bash
echo "sleep $*" >> "$CALLS"
SH
cat > "${WORK}/bin/syft" <<'SH'
#!/usr/bin/env bash
if [ "${1:-}" = version ]; then
  echo "Version: 1.43.0"
  exit 0
fi
for arg in "$@"; do
  case "$arg" in
    spdx-json=*) echo '{"spdxVersion": "SPDX-2.3"}' > "${arg#spdx-json=}" ;;
  esac
done
SH
chmod +x "${WORK}/bin/cosign" "${WORK}/bin/sleep" "${WORK}/bin/syft"

DIGEST="sha256:$(printf 'a%.0s' $(seq 64))"
IMAGE="ghcr.io/openova-io/openova/test@${DIGEST}"
IDENTITY='^https://github\.com/openova-io/openova/\.github/workflows/'
ISSUER="https://token.actions.githubusercontent.com"
mkdir -p "${WORK}/workspace/keys"
printf -- '-----BEGIN PUBLIC KEY-----\ntest\n-----END PUBLIC KEY-----\n' > "${WORK}/workspace/keys/release-cosign.pub"

FAILED=0

# run_case <name> <ref> <key> <public key path> <text a failing cosign call starts with> [no-identity]
# Runs the step; leaves its exit code in $CODE, its output in $OUT and the cosign calls and waits
# in $CALLS. $LATE (STUB_LATE of the stand-in cosign) holds for this one case.
LATE=""
run_case() {
  CASE="$1"
  CALLS="${WORK}/calls-${CASE}"
  OUT="${WORK}/out-${CASE}"
  REGISTRY="${WORK}/registry-${CASE}"
  : > "$CALLS"
  mkdir -p "${WORK}/temp-${CASE}" "$REGISTRY"
  set +e
  identity_url="https://token.actions.example.invalid/id"
  if [ "${6:-}" = no-identity ]; then identity_url=""; fi
  env -u ACTIONS_ID_TOKEN_REQUEST_URL ${identity_url:+ACTIONS_ID_TOKEN_REQUEST_URL="$identity_url"} \
    PATH="${WORK}/bin:${PATH}" CALLS="$CALLS" STUB_FAIL="$5" STUB_LATE="$LATE" REGISTRY="$REGISTRY" \
    REF="ghcr.io/openova-io/openova/test" DIGEST="$DIGEST" SBOM_SOURCE="" \
    SYFT="${WORK}/bin/syft" ISSUER="$ISSUER" \
    RELEASE_KEY="$3" RELEASE_KEY_PASSWORD="test-password" RELEASE_PUBLIC_KEY="$4" \
    GITHUB_REF="$2" GITHUB_REPOSITORY="openova-io/openova" RUNNER_TEMP="${WORK}/temp-${CASE}" \
    bash -e "${WORK}/step.sh" > "$OUT" 2>&1
  CODE=$?
  set -e
  LATE=""
}

fail() {
  echo "test-sign: FAIL case ${CASE}: $1"
  echo "--- output of the step:"
  cat "$OUT"
  echo "--- cosign calls:"
  cat "$CALLS"
  FAILED=1
}

KEYLESS_SIGN="sign --yes ${IMAGE}"
KEY_SIGN="sign --yes --key env://RELEASE_KEY --tlog-upload=false ${IMAGE} [key=test-key password=test-password]"
ATTEST="attest --yes --type spdxjson --predicate ${WORK}/temp-CASE/sbom-${DIGEST#sha256:}.spdx.json ${IMAGE}"
VERIFY="verify --certificate-identity-regexp ${IDENTITY} --certificate-oidc-issuer ${ISSUER} ${IMAGE}"
VERIFY_ATT="verify-attestation --type spdxjson --certificate-identity-regexp ${IDENTITY} --certificate-oidc-issuer ${ISSUER} ${IMAGE}"
KEY_VERIFY="verify --key ${WORK}/workspace/keys/release-cosign.pub --insecure-ignore-tlog=true ${IMAGE}"
KEY_ATTEST="attest --yes --key env://RELEASE_KEY --tlog-upload=false --type spdxjson --predicate ${WORK}/temp-CASE/sbom-${DIGEST#sha256:}.spdx.json ${IMAGE} [key=test-key password=test-password]"
KEY_VERIFY_ATT="verify-attestation --key ${WORK}/workspace/keys/release-cosign.pub --insecure-ignore-tlog=true --type spdxjson ${IMAGE}"
READ_SIG="download signature ${IMAGE}"
READ_ATT="download attestation ${IMAGE}"

# expect_calls <line> ...: the cosign calls and waits of the case are exactly these lines, in this order.
expect_calls() {
  local want
  want="$(printf '%s\n' "$@" | sed "s#temp-CASE#temp-${CASE}#")"
  if [ "$(cat "$CALLS")" != "$want" ]; then
    fail "the cosign calls differ; expected:
${want}"
  fi
}

# 1. main, with the key.
run_case with-key refs/heads/main test-key "${WORK}/workspace/keys/release-cosign.pub" ""
if [ "$CODE" -ne 0 ]; then fail "exit code ${CODE}, expected 0"; fi
expect_calls "$KEYLESS_SIGN" "$READ_SIG" "$KEY_SIGN" "$READ_SIG" "$ATTEST" "$READ_ATT" \
  "$VERIFY" "$VERIFY_ATT" "$KEY_VERIFY"
grep -q "carries the release-key signature" "$OUT" || fail "no line saying the release-key signature is there"

# 2. main, without the key.
run_case no-key refs/heads/main "" "${WORK}/workspace/keys/release-cosign.pub" ""
if [ "$CODE" -ne 0 ]; then fail "exit code ${CODE}, expected 0"; fi
expect_calls "$KEYLESS_SIGN" "$READ_SIG" "$ATTEST" "$READ_ATT" "$VERIFY" "$VERIFY_ATT"
grep -q "^::warning::sign-and-attest: no release key was passed" "$OUT" || fail "no warning that the key is missing"

# 3. another ref, with the key.
run_case other-ref refs/heads/wp/test test-key "${WORK}/workspace/keys/release-cosign.pub" ""
if [ "$CODE" -ne 0 ]; then fail "exit code ${CODE}, expected 0"; fi
expect_calls "$KEYLESS_SIGN" "$READ_SIG" "$ATTEST" "$READ_ATT" "$VERIFY" "$VERIFY_ATT"
grep -q "^::notice::sign-and-attest: the release key is used on refs/heads/main only" "$OUT" || fail "no notice that the key is used on main only"

# 4. main, with the key, without the public key file.
run_case no-public-key refs/heads/main test-key "${WORK}/workspace/keys/missing.pub" ""
if [ "$CODE" -eq 0 ]; then fail "exit code 0, expected a failure"; fi
expect_calls
grep -q "^::error::sign-and-attest: the release key was passed" "$OUT" || fail "no error about the missing public key"

# 5. main, with the key, the release-key verification fails.
run_case bad-key-verify refs/heads/main test-key "${WORK}/workspace/keys/release-cosign.pub" "verify --key"
if [ "$CODE" -eq 0 ]; then fail "exit code 0, expected a failure"; fi
expect_calls "$KEYLESS_SIGN" "$READ_SIG" "$KEY_SIGN" "$READ_SIG" "$ATTEST" "$READ_ATT" \
  "$VERIFY" "$VERIFY_ATT" "$KEY_VERIFY"

# 6. main, with the key, the release-key signature fails.
run_case bad-key-sign refs/heads/main test-key "${WORK}/workspace/keys/release-cosign.pub" "sign --yes --key"
if [ "$CODE" -eq 0 ]; then fail "exit code 0, expected a failure"; fi
expect_calls "$KEYLESS_SIGN" "$READ_SIG" "$KEY_SIGN"

# 7. main, with the key, no Actions identity token.
run_case key-only refs/heads/main test-key "${WORK}/workspace/keys/release-cosign.pub" "" no-identity
if [ "$CODE" -ne 0 ]; then fail "exit code ${CODE}, expected 0"; fi
expect_calls "$KEY_SIGN" "$READ_SIG" "$KEY_ATTEST" "$READ_ATT" "$KEY_VERIFY" "$KEY_VERIFY_ATT"
grep -q "^::notice::sign-and-attest: no Actions identity token" "$OUT" || fail "no notice that only the release key signs"

# 8. main, without the key, no Actions identity token.
run_case key-only-no-key refs/heads/main "" "${WORK}/workspace/keys/release-cosign.pub" "" no-identity
if [ "$CODE" -eq 0 ]; then fail "exit code 0, expected a failure"; fi
expect_calls
grep -q "^::error::sign-and-attest: there is no Actions identity token" "$OUT" || fail "no error that nothing can sign"

# 9. another ref, with the key, no Actions identity token.
run_case key-only-other-ref refs/heads/wp/test test-key "${WORK}/workspace/keys/release-cosign.pub" "" no-identity
if [ "$CODE" -eq 0 ]; then fail "exit code 0, expected a failure"; fi
expect_calls

PUB="${WORK}/workspace/keys/release-cosign.pub"

# 10. the attestation is served at the third read.
LATE="attestation 2"
run_case attestation-late refs/heads/main test-key "$PUB" "" no-identity
if [ "$CODE" -ne 0 ]; then fail "exit code ${CODE}, expected 0"; fi
expect_calls "$KEY_SIGN" "$READ_SIG" "$KEY_ATTEST" "$READ_ATT" "sleep 1" "$READ_ATT" "sleep 2" "$READ_ATT" \
  "$KEY_VERIFY" "$KEY_VERIFY_ATT"
grep -q "does not serve the attestation yet, asking again in 1 seconds" "$OUT" || fail "the first wait is not logged"
grep -q "does not serve the attestation yet, asking again in 2 seconds" "$OUT" || fail "the second wait is not logged"
grep -q "the registry serves the attestation (waited 3 seconds)" "$OUT" || fail "the end of the wait is not logged"

# 11. the attestation is never served.
LATE="attestation 999"
run_case attestation-never refs/heads/main test-key "$PUB" "" no-identity
if [ "$CODE" -eq 0 ]; then fail "exit code 0, expected a failure"; fi
expect_calls "$KEY_SIGN" "$READ_SIG" "$KEY_ATTEST" "$READ_ATT" "sleep 1" "$READ_ATT" "sleep 2" "$READ_ATT" \
  "sleep 4" "$READ_ATT" "sleep 8" "$READ_ATT" "sleep 15" "$READ_ATT" "sleep 30" "$READ_ATT"
grep -q "^::error::sign-and-attest: the registry did not serve this step's own write, the attestation of .* within 60 seconds" "$OUT" \
  || fail "no error that the registry did not serve the attestation"

# 12. the attestation is served and does not verify.
run_case attestation-bad refs/heads/main test-key "$PUB" "verify-attestation" no-identity
if [ "$CODE" -eq 0 ]; then fail "exit code 0, expected a failure"; fi
expect_calls "$KEY_SIGN" "$READ_SIG" "$KEY_ATTEST" "$READ_ATT" "$KEY_VERIFY" "$KEY_VERIFY_ATT"

# 13. the attestation is served at the second read and does not verify.
LATE="attestation 1"
run_case attestation-late-bad refs/heads/main test-key "$PUB" "verify-attestation" no-identity
if [ "$CODE" -eq 0 ]; then fail "exit code 0, expected a failure"; fi
expect_calls "$KEY_SIGN" "$READ_SIG" "$KEY_ATTEST" "$READ_ATT" "sleep 1" "$READ_ATT" "$KEY_VERIFY" "$KEY_VERIFY_ATT"

# 14. the keyless signature is served at the second read, then the release key signs.
LATE="keyless 1"
run_case keyless-late refs/heads/main test-key "$PUB" ""
if [ "$CODE" -ne 0 ]; then fail "exit code ${CODE}, expected 0"; fi
expect_calls "$KEYLESS_SIGN" "$READ_SIG" "sleep 1" "$READ_SIG" "$KEY_SIGN" "$READ_SIG" "$ATTEST" "$READ_ATT" \
  "$VERIFY" "$VERIFY_ATT" "$KEY_VERIFY"
if [ "$(wc -l < "${REGISTRY}/signature")" -ne 2 ]; then fail "the registry does not hold both signatures"; fi

# 15. the release-key signature is served at the second read; the first shows the keyless one only.
LATE="key 1"
run_case key-late refs/heads/main test-key "$PUB" ""
if [ "$CODE" -ne 0 ]; then fail "exit code ${CODE}, expected 0"; fi
expect_calls "$KEYLESS_SIGN" "$READ_SIG" "$KEY_SIGN" "$READ_SIG" "sleep 1" "$READ_SIG" "$ATTEST" "$READ_ATT" \
  "$VERIFY" "$VERIFY_ATT" "$KEY_VERIFY"

# 16. the release-key signature is never served.
LATE="key 999"
run_case key-never refs/heads/main test-key "$PUB" "" no-identity
if [ "$CODE" -eq 0 ]; then fail "exit code 0, expected a failure"; fi
expect_calls "$KEY_SIGN" "$READ_SIG" "sleep 1" "$READ_SIG" "sleep 2" "$READ_SIG" "sleep 4" "$READ_SIG" \
  "sleep 8" "$READ_SIG" "sleep 15" "$READ_SIG" "sleep 30" "$READ_SIG"
grep -q "^::error::sign-and-attest: the registry did not serve this step's own write, the release-key signature of .* within 60 seconds" "$OUT" \
  || fail "no error that the registry did not serve the release-key signature"

# 17. the registry refuses the read back.
run_case read-refused refs/heads/main test-key "$PUB" "download attestation" no-identity
if [ "$CODE" -eq 0 ]; then fail "exit code 0, expected a failure"; fi
expect_calls "$KEY_SIGN" "$READ_SIG" "$KEY_ATTEST" "$READ_ATT"
grep -q "^::error::sign-and-attest: reading back the attestation of .* failed: Error: stand-in refusal" "$OUT" \
  || fail "no error with cosign's own words"

# The copy the repository's own runner puts in place of an older action (run-workflow.sh).
SHIM="$(dirname "$ACTION")/../../../scripts/ci-runner/shims/sign-and-attest.action.yaml"
if ! cmp "$ACTION" "$SHIM"; then
  echo "test-sign: FAIL: scripts/ci-runner/shims/sign-and-attest.action.yaml is not the same file as the action; copy the action over it"
  FAILED=1
fi

if [ "$FAILED" -ne 0 ]; then
  echo "test-sign: failed"
  exit 1
fi
echo "test-sign: ok, 17 cases of the step 'Sign, attest and verify' passed, and the runner's copy is the same file"
