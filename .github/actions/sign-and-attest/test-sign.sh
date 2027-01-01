#!/usr/bin/env bash
# Test of the step "Sign, attest and verify" of .github/actions/sign-and-attest/action.yaml.
#
# It runs the body of that step with stand-in `cosign`, `sleep` and Syft commands, in 24 cases, and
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
# Cases 18 to 24 are about an index for two platforms, whose arm64 half holds a package that its
# amd64 half does not have (stand-in docker, Syft and Trivy, one set of entries per digest):
#  18. each platform's image and then the index are signed, attested and verified by digest;
#  19. the attestation of arm64 does not verify: the step fails, the index is not signed;
#  20. the index lacks a platform the build publishes: the step fails before cosign runs;
#  21. an index for one platform beside a build record: the way of cases 1 to 17;
#  22. the registry serves other bytes than the digest names: the step fails before cosign runs;
#  23. the step "Scan every platform" scans both and names the finding only arm64 has;
#  24. it fails when one platform was not scanned.
# Last, the copy for the repository's own runner (scripts/ci-runner/shims) must be the same file.
# It needs bash and Python 3 with PyYAML. No network, no registry, no cosign.
#
# Run from the repository root: bash .github/actions/sign-and-attest/test-sign.sh
# Exit 0: every case passed. Exit 1: a case failed; the lines above name it.

set -euo pipefail

ACTION="$(cd "$(dirname "$0")" && pwd)/action.yaml"
WORK="$(mktemp -d)"
trap 'rm -rf "${WORK}"' EXIT

# step_body <name of the step> <file>: the body of that step, exactly as the runner gets it.
step_body() {
  python3 - "$ACTION" "$2" "$1" <<'PY'
import sys
import yaml

steps = yaml.safe_load(open(sys.argv[1], encoding="utf-8"))["runs"]["steps"]
body = [s["run"] for s in steps if s.get("name") == sys.argv[3]]
if len(body) != 1:
    sys.exit("test-sign: the action has %d steps named %r" % (len(body), sys.argv[3]))
with open(sys.argv[2], "w", encoding="utf-8") as handle:
    handle.write(body[0])
PY
}
step_body "Sign, attest and verify" "${WORK}/step.sh"

# Stand-in commands. cosign writes one line per call to $CALLS: its arguments, and for a call
# with --key whether the key and its password reached it. STUB_FAIL makes the call whose
# arguments start with that text fail. The entries lie in $REGISTRY/<digest>.signature and
# $REGISTRY/<digest>.attestation, and an attestation holds its bill of materials.
# STUB_LATE="<keyless|key|attestation> <n>" makes the next n reads after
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

all="$*"
REGISTRY="$REGISTRY/${all##*@sha256:}"

# entries <signature|attestation>: what the registry answers to this read.
entries() {
  local left=0
  if [ -s "$REGISTRY.$1.late" ]; then left="$(cat "$REGISTRY.$1.late")"; fi
  if [ "$left" -gt 0 ]; then
    echo $((left - 1)) > "$REGISTRY.$1.late"
    cat "$REGISTRY.$1.before"
  elif [ -f "$REGISTRY.$1" ]; then
    cat "$REGISTRY.$1"
  fi
}

# add <signature|attestation> <keyless|key|attestation> <entry>
add() {
  local seen late
  seen="$(entries "$1")"
  if [ -n "$seen" ]; then seen="${seen}"$'\n'; fi
  printf '%s' "$seen" > "$REGISTRY.$1.before"
  printf '%s%s\n' "$seen" "$3" > "$REGISTRY.$1"
  late="${STUB_LATE:-none 0}"
  if [ "${late% *}" = "$2" ]; then echo "${late#* }" > "$REGISTRY.$1.late"; fi
}

case "$1 $*" in
  "sign "*" --key "*) add signature key '{"Base64Signature":"eA==","Cert":null}' ;;
  "sign "*) add signature keyless '{"Base64Signature":"eA==","Cert":{"Raw":"eA=="}}' ;;
  "attest "*)
    bill="${all##*--predicate }"
    add attestation attestation "{\"payloadType\":\"application/vnd.in-toto+json\",\"bill\":$(cat "${bill%% *}")}" ;;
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
    registry:*) packages="$(cat "$DOCS/${arg##*@sha256:}.packages" 2> /dev/null)" ;;
    spdx-json=*) echo "{\"spdxVersion\":\"SPDX-2.3\",\"packages\":[${packages}]}" > "${arg#spdx-json=}" ;;
  esac
done
SH
# docker serves the document of a digest from $DOCS; Trivy reports the package only one half has.
cat > "${WORK}/bin/docker" <<'SH'
#!/usr/bin/env bash
if [ "${*:1:4}" != "buildx imagetools inspect --raw" ]; then echo "stand-in docker: $*" >&2; exit 1; fi
cat "$DOCS/${5##*@sha256:}"
SH
cat > "${WORK}/bin/trivy" <<'SH'
#!/usr/bin/env bash
all="$*"
digest="${all##*@}"
if [ "$digest" = "$REFUSE" ]; then exit 1; fi
out="${all##*--output }" at="${all##*--platform }"
echo "trivy ${at%% *} ${digest}" >> "$CALLS"
found=""
if [ -f "$DOCS/${digest#sha256:}.packages" ]; then found='{"PkgName":"arm-only","InstalledVersion":"1.0","Severity":"HIGH"}'; fi
echo "{\"SchemaVersion\":2,\"ArtifactName\":\"${*: -1}\",\"Results\":[{\"Vulnerabilities\":[${found}]}]}" > "${out%% *}"
SH
chmod +x "${WORK}/bin/"*

# doc <text>: puts a manifest into the stand-in registry and prints its digest.
DOCS="${WORK}/docs"
mkdir -p "$DOCS"
doc() { local d; d="$(printf '%s' "$1" | sha256sum | cut -d' ' -f1)"; printf '%s' "$1" > "${DOCS}/${d}"; echo "sha256:${d}"; }
DIGEST="$(doc '{"layers":[]}')"
PLATFORMS=""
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
    DOCS="$DOCS" PLATFORMS="$PLATFORMS" GITHUB_OUTPUT="${WORK}/temp-${CASE}/output" \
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
if [ "$(wc -l < "${REGISTRY}/${DIGEST#sha256:}.signature")" -ne 2 ]; then fail "the registry does not hold both signatures"; fi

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

# Cases 18 to 24: an index for two platforms. Only its arm64 half holds the package arm-only.
AMD="$(doc '{"layers":["amd64"]}')"
ARM="$(doc '{"layers":["arm64"]}')"
echo '{"name":"arm-only"}' > "${DOCS}/${ARM#sha256:}.packages"
entry() { printf '{"digest":"%s","platform":{"os":"%s","architecture":"%s"}}' "$1" "$2" "$3"; }
RECORD="$(entry "sha256:$(printf 'e%.0s' $(seq 64))" unknown unknown)"
PLAIN="$DIGEST"
BOTH="$(doc "{\"manifests\":[$(entry "$AMD" linux amd64),$(entry "$ARM" linux arm64),${RECORD}]}")"
HALF="$(doc "{\"manifests\":[$(entry "$AMD" linux amd64),${RECORD}]}")"

# of <digest> <line> ...: the lines, for that digest in place of the plain image's.
of() { local d="$1"; shift; for line in "$@"; do echo "${line//${PLAIN#sha256:}/${d#sha256:}}"; done; }
# bill <digest> <line>: the line, with the bill of materials of that digest.
bill() { echo "${2/sbom-${BOTH#sha256:}/sbom-${1#sha256:}}"; }

# 18. both signatures, for each platform and then for the index, with each platform's own bill.
DIGEST="$BOTH" PLATFORMS="linux/amd64,linux/arm64"
run_case two-platforms refs/heads/main test-key "$PUB" ""
if [ "$CODE" -ne 0 ]; then fail "exit code ${CODE}, expected 0"; fi
ONE=("$KEYLESS_SIGN" "$READ_SIG" "$KEY_SIGN" "$READ_SIG" "$ATTEST" "$READ_ATT" "$VERIFY" "$VERIFY_ATT" "$KEY_VERIFY")
WHOLE="$(of "$BOTH" "$ATTEST")"
expect_calls "$(of "$AMD" "${ONE[@]}")" "$(of "$ARM" "${ONE[@]}")" "$(of "$BOTH" "${ONE[@]:0:4}")" \
  "$(bill "$AMD" "$WHOLE")" "$(of "$BOTH" "$READ_ATT")" "$(bill "$ARM" "$WHOLE")" "$(of "$BOTH" "$READ_ATT")" \
  "$(of "$BOTH" "$VERIFY" "$VERIFY_ATT" "$KEY_VERIFY")"
for d in "$ARM" "$BOTH"; do
  grep -q arm-only "${REGISTRY}/${d#sha256:}.attestation" || fail "the attestation of ${d} does not name the package only arm64 has"
done
if grep -q arm-only "${REGISTRY}/${AMD#sha256:}.attestation"; then fail "the attestation of amd64 names a package it does not have"; fi
LIST="$(sed -n 's/^platforms=//p' "${WORK}/temp-${CASE}/output")"
if [ "$(cat "$LIST")" != "linux/amd64 ${AMD}"$'\n'"linux/arm64 ${ARM}" ]; then fail "the scan is not given both platforms"; fi

# 19. the same on the repository's own runner; the attestation of arm64 does not verify: the step
# fails and the index is not signed.
run_case arm64-bad refs/heads/main test-key "$PUB" "$(of "$ARM" "$KEY_VERIFY_ATT")" no-identity
if [ "$CODE" -eq 0 ]; then fail "exit code 0, expected a failure"; fi
ONE=("$KEY_SIGN" "$READ_SIG" "$KEY_ATTEST" "$READ_ATT" "$KEY_VERIFY" "$KEY_VERIFY_ATT")
expect_calls "$(of "$AMD" "${ONE[@]}")" "$(of "$ARM" "${ONE[@]}")"

# 20. the index has no arm64 half: nothing is signed.
DIGEST="$HALF"
run_case arm64-missing refs/heads/main test-key "$PUB" ""
if [ "$CODE" -eq 0 ]; then fail "exit code 0, expected a failure"; fi
expect_calls
grep -q "^::error::sign-and-attest: .* has no image for linux/arm64" "$OUT" || fail "no error that names linux/arm64"

# 21. an index for one platform beside a build record goes the way of a plain image.
PLATFORMS=""
run_case one-platform refs/heads/main test-key "$PUB" "" no-identity
if [ "$CODE" -ne 0 ]; then fail "exit code ${CODE}, expected 0"; fi
expect_calls "$(of "$HALF" "${ONE[@]}")"
if [ -s "${WORK}/temp-${CASE}/output" ]; then fail "a scan is ordered for an image with one platform"; fi

# 22. the registry serves other bytes than the digest names: nothing is signed.
DIGEST="sha256:$(printf 'f%.0s' $(seq 64))"
cp "${DOCS}/${BOTH#sha256:}" "${DOCS}/${DIGEST#sha256:}"
run_case other-bytes refs/heads/main test-key "$PUB" ""
if [ "$CODE" -eq 0 ]; then fail "exit code 0, expected a failure"; fi
expect_calls
grep -q "its bytes have another digest" "$OUT" || fail "no error about the bytes"

# scan <case> <digest the stand-in Trivy refuses>: runs the step "Scan every platform".
step_body "Scan every platform" "${WORK}/scan.sh" || FAILED=1
scan() {
  CASE="$1" CALLS="${WORK}/calls-$1" OUT="${WORK}/out-$1"
  mkdir -p "${WORK}/temp-$1/trivy-bin"
  cp "${WORK}/bin/trivy" "${WORK}/temp-$1/trivy-bin/trivy"
  printf 'linux/amd64 %s\nlinux/arm64 %s\n' "$AMD" "$ARM" > "${WORK}/list"
  : > "$CALLS"
  CODE=0
  env CALLS="$CALLS" DOCS="$DOCS" REFUSE="$2" REF="ghcr.io/openova-io/openova/test" LIST="${WORK}/list" \
    RUNNER_TEMP="${WORK}/temp-$1" bash -e "${WORK}/scan.sh" > "$OUT" 2>&1 || CODE=$?
}

# 23. both platforms are scanned, and the finding of arm64 is named there only.
scan scanned none
if [ "$CODE" -ne 0 ]; then fail "exit code ${CODE}, expected 0"; fi
expect_calls "trivy linux/amd64 ${AMD}" "trivy linux/arm64 ${ARM}"
grep -q "scanned linux/amd64: 0 known faults" "$OUT" || fail "amd64 is not reported as scanned"
grep -q "^  linux/arm64 arm-only 1.0 HIGH 1$" "$OUT" || fail "the finding only arm64 has is not named"

# 24. arm64 is not scanned: the step fails and says so.
scan not-scanned "$ARM"
if [ "$CODE" -eq 0 ]; then fail "exit code 0, expected a failure"; fi
grep -q "^::error::sign-and-attest: linux/arm64 of .* was not scanned" "$OUT" || fail "no error that names linux/arm64"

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
echo "test-sign: ok, 24 cases of the steps 'Sign, attest and verify' and 'Scan every platform' passed, and the runner's copy is the same file"
