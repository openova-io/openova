#!/bin/sh
# test-run-pr.sh: what run-pr.sh does when a post to GitHub fails, against a stand-in for ownci
# that fails the commands each case names (never one that always succeeds). Its two posting
# functions are read from run-pr.sh itself and run under set -eu, as run-pr.sh runs them:
#   - post_pending: a failed pending post of ownci queue never keeps ci-gate's pending from being
#     posted, and the run goes on (it returns 1, run-pr.sh records it and exits 1 at its end);
#   - post_end: a failed post of ownci restate never keeps ci-gate from being posted (fourth
#     review of pull request 9653, B1: run-pr.sh stopped before the post that ends ci-gate, and
#     ci-gate stayed pending until a new head); the log names the command that posts it by hand.
# Exits 1 when a case fails; takes a second.
set -eu
here="$(cd "$(dirname "$0")" && pwd)"
T="$(mktemp -d)"
trap 'rm -rf "$T"' EXIT
mkdir -p "$T/bin" "$T/run"
PATH="$T/bin:$PATH"
OWNCI_FAKE="$T"
export PATH OWNCI_FAKE
bad=0
fail() {
  echo "test-run-pr: FAILED: $*"
  bad=1
}
# The stand-in: records each call (its command and the context it posts), exits 1 when
# $OWNCI_FAKE/fail lists its command.
cat > "$T/bin/ownci" << 'EOF'
#!/bin/sh
echo "$*" >> "$OWNCI_FAKE/calls"
! grep -q -x -F "$1" "$OWNCI_FAKE/fail" 2> /dev/null
EOF
chmod +x "$T/bin/ownci"
for f in post_pending post_end; do
  sed -n "/^$f() {\$/,/^}\$/p" "$here/run-pr.sh" > "$T/$f.sh"
  if ! grep -q "^$f() {\$" "$T/$f.sh" || [ "$(wc -l < "$T/$f.sh")" -le 8 ]; then
    fail "$f is not read from run-pr.sh"
  fi
  # run-pr.sh records a failure of each and goes on.
  grep -q -x "$f || post_failed=1" "$here/run-pr.sh" || fail "run-pr.sh does not call $f as 'post_failed' records it"
  # shellcheck disable=SC1090 # read from run-pr.sh above
  . "$T/$f.sh"
done
log() { echo "$*" >> "$T/log"; }
# shellcheck disable=SC2034 # read by the functions of run-pr.sh
run="$T/run" work="$T" head_sha=abc REPO=o/r pr=9653 excl="install"

# case <what> <commands that fail> <function> <want rc> <calls wanted, in order, by command>
case_() {
  what="$1" failing="$2" fn="$3" want="$4" calls="$5"
  rm -f "$T/calls" "$T/log"
  echo "$failing" | tr " " "\n" > "$T/fail"
  rc=0
  "$fn" || rc=1
  got="$(cut -d' ' -f1 "$T/calls" 2> /dev/null | paste -s -d' ' -)"
  [ "$rc" = "$want" ] || fail "$what: $fn returned $rc, want $want"
  [ "$got" = "$calls" ] || fail "$what: calls '$got', want '$calls'"
}
case_ "every post made" "" post_end 0 "restate gate"
grep -q -e "-pr 9653" "$T/calls" || fail "post_end: ownci restate gets no -pr (the by-hand command of a runner's error names it)"
case_ "restate's post failed" restate post_end 1 "restate gate"
grep -q "by hand: ownci restate .* -pr 9653" "$T/log" || fail "restate's post failed: the log names no by-hand command: $(cat "$T/log")"
case_ "ci-gate's post failed" gate post_end 1 "restate gate"
grep -q "by hand: ownci gate -repo o/r -sha abc -exclude 'install'" "$T/log" || fail "ci-gate's post failed: the log names no by-hand command: $(cat "$T/log")"
case_ "every pending posted" "" post_pending 0 "queue status"
grep -q "status .*-context ci-gate -state pending" "$T/calls" || fail "post_pending: no pending of ci-gate"
case_ "a pending post of queue failed" queue post_pending 1 "queue status"
case_ "ci-gate's pending failed" status post_pending 1 "queue status"
[ "$bad" = 0 ] && echo "test-run-pr: a failed post never stops run-pr.sh before ci-gate is posted; the log names the command that posts it by hand"
exit "$bad"
