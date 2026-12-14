#!/bin/sh
# test-leak-check.sh: leak-check.sh reads the outputs of the jobs kept for a later try
# (kept-<workflow>.jsonl, ownci watch), which hold the raw values act logged for step outputs and
# which act does not mask (second review of pull request 9653, finding 6), also once put aside
# (kept-<workflow>.jsonl.not-kept-<time>, run-workflow.sh's keep_jobs). A credential-shaped
# value there is a hit: a token by its first 8 characters, any other secret by its whole value,
# also where JSON escaped it (Go's encoding/json writes & < > as escapes of six characters).
# A stand-in for ownci records the failure status. Exits 1 on the first case that fails; takes
# a second; needs a POSIX shell, jq and coreutils.
set -u
here="$(cd "$(dirname "$0")" && pwd)"
T="$(mktemp -d)" || exit 1
trap 'rm -rf "$T"' EXIT
mkdir -p "$T/bin" "$T/head/run-1"
cat > "$T/bin/ownci" << 'EOF'
#!/bin/sh
echo "$*" >> "$OWNCI_FAKE/status"
EOF
chmod +x "$T/bin/ownci"
PATH="$T/bin:$PATH"
OWNCI_FAKE="$T"
export PATH OWNCI_FAKE
run="$T/head/run-1"
printf 'REPO=o/r\nHEAD_SHA=0123456789abcdef0123456789abcdef01234567\n' > "$run/head.env"
: > "$run/results.tsv"
printf 'tkn8Fake-0of-the-leak-check-test-only-9Zq' > "$T/token"
printf 'p4ss&w<rd>-Zq81vNx3' > "$T/password"
bad=0
fail() { echo "test-leak-check: FAILED: $*"; bad=1; }

# check <case> <want exit code>: leak-check.sh of w.yaml with both secrets.
check() {
  rm -f "$T/status"
  sh "$here/leak-check.sh" "$run" w.yaml "GITHUB_TOKEN=$T/token" "DB_PASSWORD=$T/password" > "$T/out" 2>&1
  got=$?
  [ "$got" -eq "$2" ] || fail "$1: leak-check.sh exited $got, want $2: $(cat "$T/out")"
  if [ "$2" -eq 1 ] && ! grep -q 'context ownci secret-leak -state failure' "$T/status" 2> /dev/null; then
    fail "$1: no failure status ownci secret-leak was posted"
  fi
}

# 1. Kept outputs without a secret value: no hit.
echo '{"job":"detect","context":"which charts changed","outputs":{"changed":{"matrix":"{\"include\":[]}"}}}' > "$run/kept-w.jsonl"
check "kept outputs without a secret" 0

# 2. The token as a step output of a kept job: a hit, in kept-w.jsonl.
echo '{"job":"detect","context":"which charts changed","outputs":{"tok":{"t":"tkn8Fake-0of-the-leak-check-test-only-9Zq"}}}' > "$run/kept-w.jsonl"
check "the token in kept-w.jsonl" 1
grep -q 'GITHUB_TOKEN of w.yaml is in .*/kept-w.jsonl' "$T/out" || fail "the token in kept-w.jsonl: the hit does not name the secret and the file: $(cat "$T/out")"

# 3. The password as Go's encoding/json writes it, & < > escaped (bs: the backslash of the
# escapes): a hit, read from the decoded value.
bs="$(printf '\134')"
printf '{"job":"detect","outputs":{"db":{"p":"p4ss%su0026w%su003crd%su003e-Zq81vNx3"}}}\n' "$bs" "$bs" "$bs" > "$run/kept-w.jsonl"
grep -q -F 'p4ss&w' "$run/kept-w.jsonl" && fail "the test wrote the password unescaped"
check "the password JSON-escaped in kept-w.jsonl" 1
grep -q 'DB_PASSWORD of w.yaml is in .*/kept-w.jsonl' "$T/out" || fail "the escaped password: the hit does not name the secret and the file: $(cat "$T/out")"

# 4. A kept file put aside when it could not be kept: still read.
rm -f "$run/kept-w.jsonl"
echo '{"job":"detect","outputs":{"tok":{"t":"tkn8Fake-0of-the-leak-check-test-only-9Zq"}}}' > "$run/kept-w.jsonl.not-kept-1796342400"
check "the token in a kept file put aside" 1
rm -f "$run/kept-w.jsonl.not-kept-1796342400"

# 5. A kept file jq cannot read: a hit, its values could not be looked at.
echo '{"job":"detect","outputs":' > "$run/kept-w.jsonl"
check "a kept file that cannot be read" 1

[ "$bad" -eq 0 ] && echo "test-leak-check: a secret value among the kept outputs of a job is caught, as written and as JSON escaped it"
exit "$bad"
