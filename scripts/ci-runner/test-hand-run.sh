#!/bin/sh
# test-hand-run.sh: a start by hand on a pull request's head (dispatch_run, dispatch.sh) through
# the runner's own run-workflow.sh, queue.sh, sweep.sh and leak-check.sh, in a copy of the
# runner whose secret lists name files of the test, with stand-ins (first in PATH) for act (it
# records its arguments, the secrets it was given and its event file), docker (it records each
# call; it lists nothing) and ownci (it records each call with the note of the statuses; watch
# runs the act command after "--"; select and hand print the test's lines). The state of the
# runner (OWNCI_STATE: the queue, the locks, the host lock) is a folder of the test.
#
#   A. A start by hand of the job by-hand of hand.yaml, a host job, with an input: never the
#      release side. act plays workflow_dispatch with the event's ref (the branch) and inputs,
#      -j by-hand, and GITHUB_WORKFLOW_REF of the branch; it gets the secrets of job-secrets.txt
#      and none of push-secrets.txt, which is never opened (a FIFO whose writer would record
#      it); no registry credential (the login lines keep secrets.GITHUB_TOKEN), no job dropped by
#      job-drop-push.txt, no release key in the checkout, no dispatch folder: nothing published.
#      The job logs go to the hand folder of the head (dispatch_work), not to the timer's. The
#      statuses of the start say "started by hand"; ci-gate is posted before it and again after
#      act ended, with the jobs of a start by hand (hand.tsv), the install left out and every
#      context of the head's pull_request selection counted (-expect selection-pr.tsv). act ends
#      its first attempt with a failure in a setup step (75): before the second, the pack and the
#      hand-over fixture of the first go (pack_leftovers: second review of pull request 9663,
#      finding 4).
#   B. The control: the same workflow played as the release side (run-push.sh -dispatch: no
#      OWNCI_HAND). push-secrets.txt is read, its secret and the registry credential reach act,
#      job-drop-push.txt drops its job, the release key goes into the checkout and the dispatch
#      folder is mounted: the stand-ins see each one, so A's absences are measured.
#   C. A host start by hand while the install hold names another pull request: its job's status
#      says "held", with the note; it runs once the hold is lifted (finding 8).
# Exits 1 when a case fails; takes about 20 seconds. Needs jq, yq, git, flock, mkfifo, timeout, ss.
export KUBECONFIG=/dev/null
set -u
src_here="$(cd "$(dirname "$0")" && pwd)"
T="$(mktemp -d)"
writer=""
cleanup() {
  [ -z "$writer" ] || kill "$writer" 2> /dev/null
  rm -rf "$T"
}
trap cleanup EXIT
rc=0
fail() { echo "test-hand-run: FAILED: $*"; rc=1; }

# The runner, in a copy: its scripts and lists; regcache.sh and host-metrics.sh do nothing here.
R="$T/runner"
mkdir -p "$R" "$T/bin" "$T/state" "$T/home"
cp "$src_here"/*.sh "$src_here"/*.txt "$src_here"/*.env "$src_here"/*.awk "$R/"
cp -r "$src_here/shims" "$R/"
printf '#!/bin/sh\nexit 0\n' > "$R/regcache.sh"
printf '#!/bin/sh\nexit 0\n' > "$R/host-metrics.sh"
printf 'job-only-secret-0123456789\n' > "$T/job-only.secret"
printf 'pull-token-secret-abcdef0123\n' > "$T/pull.token"
printf 'push-only-secret-9876543210\n' > "$T/push-only.secret"
printf 'api-token-secret-zyxwvu98765\n' > "$T/api.token"
printf 'release key\n' > "$T/release-cosign.pub"
printf 'hand.yaml JOB_ONLY %s\nhand.yaml GITHUB_TOKEN %s\n' "$T/job-only.secret" "$T/pull.token" > "$R/job-secrets.txt"
printf 'hand.yaml other\n' > "$R/job-drop-push.txt"
# push-secrets.txt: a FIFO; its writer records that it was opened for reading.
push_fifo() {
  rm -f "$R/push-secrets.txt" "$T/push-secrets-read"
  mkfifo "$R/push-secrets.txt"
  (printf '* PUSH_ONLY %s\n* GITHUB_TOKEN %s\n' "$T/push-only.secret" "$T/api.token" > "$R/push-secrets.txt" && : > "$T/push-secrets-read") &
  writer=$!
}

# The stand-ins.
cat > "$T/bin/act" << 'EOF'
#!/bin/sh
F="$HAND_FAKE"
n=$(($(cat "$F/act-n" 2> /dev/null || echo 0) + 1))
echo "$n" > "$F/act-n"
echo "act $n" >> "$F/calls"
: > "$F/act-argv.$n"
prev=""
for a in "$@"; do
  printf '%s\n' "$a" >> "$F/act-argv.$n"
  [ "$prev" != -e ] || cp "$a" "$F/act-event.$n"
  prev="$a"
done
{
  echo "JOB_ONLY=${JOB_ONLY:-unset}"
  echo "PUSH_ONLY=${PUSH_ONLY:-unset}"
  echo "GITHUB_TOKEN=${GITHUB_TOKEN:-unset}"
  echo "OWNCI_REGISTRY_TOKEN=${OWNCI_REGISTRY_TOKEN:-unset}"
} > "$F/act-env.$n"
code="$(sed -n "${n}p" "$F/act-exits" 2> /dev/null)"
exit "${code:-0}"
EOF
cat > "$T/bin/docker" << 'EOF'
#!/bin/sh
echo "docker $*" >> "$HAND_FAKE/calls"
[ "$1" != events ] || exec sleep 600
exit 0
EOF
cat > "$T/bin/ownci" << 'EOF'
#!/bin/sh
F="$HAND_FAKE"
echo "ownci note=[${OWNCI_STATUS_NOTE:-}] $*" >> "$F/calls"
case "$1" in
  select)
    case " $* " in *" -event workflow_dispatch "*) cat "$F/select-dispatch.tsv" ;; *) cat "$F/select-pr.tsv" ;; esac ;;
  hand) cat "$F/hand.tsv" ;;
  watch)
    shift
    while [ "$#" -gt 0 ] && [ "$1" != -- ]; do
      [ "$1" != -logdir ] || echo "$2" > "$F/watch-logdir"
      shift
    done
    shift
    exec "$@" ;;
esac
exit 0
EOF
chmod +x "$T/bin/act" "$T/bin/docker" "$T/bin/ownci"
PATH="$T/bin:$PATH"
HAND_FAKE="$T"
# The queue admits at once: no memory floor, no load limit, no gap (OWNCI_VCPUS and
# OWNCI_LOADAVG for a queue that reads them).
echo "0.00 0.00 0.00 1/1 1" > "$T/loadavg"
OWNCI_STATE="$T/state" OWNCI_MACHINE_ENV=/dev/null OWNCI_RELEASE_KEY="$T/release-cosign.pub" OWNCI_MIN_FREE_GB=0
OWNCI_MAX_LOAD=1000000 OWNCI_VCPUS=1000000 OWNCI_LOADAVG="$T/loadavg" OWNCI_LIGHT_GAP=0 OWNCI_WORKFLOW_TIMEOUT=120
HOME="$T/home"
export PATH HAND_FAKE OWNCI_STATE OWNCI_MACHINE_ENV OWNCI_RELEASE_KEY OWNCI_MIN_FREE_GB OWNCI_MAX_LOAD OWNCI_VCPUS \
  OWNCI_LOADAVG OWNCI_LIGHT_GAP OWNCI_WORKFLOW_TIMEOUT HOME

tab="$(printf '\t')"
printf 'run\thand.yaml\tby-hand\thost\tby-hand\t-\t-\tno path filter\nrun\thand.yaml\tother\thost\tother\t-\t-\tno path filter\n' > "$T/select-dispatch.tsv"
printf 'run\tconformance-local.yaml\tconformance-local\thost\tconformance-local\t-\t-\tx\nrun\tw.yaml\tlint\tlight\tlint\t-\t-\tx\n' > "$T/select-pr.tsv"
printf 'conformance-local.yaml\thandover-hermetic\thandover-hermetic\trequired\tOWNCI_DISPATCH=conformance-local.yaml OWNCI_DISPATCH_JOB=handover-hermetic sh /opt/ownci/src/run-pr.sh 7\tthe change touches tests/hermetic/handover/x\n' > "$T/hand.tsv"

# The head: a checkout of hand.yaml on its branch, as run-pr.sh makes it for a start by hand.
mkcheckout() { # <folder>
  mkdir -p "$1/.github/workflows" "$1/keys"
  cat > "$1/.github/workflows/hand.yaml" << 'EOF'
name: hand
on:
  pull_request:
  workflow_dispatch:
    inputs:
      note:
        required: false
jobs:
  by-hand:
    if: github.event_name != 'pull_request'
    runs-on: ubuntu-latest
    steps:
      - uses: docker/login-action@v3
        with:
          registry: ghcr.io
          password: ${{ secrets.GITHUB_TOKEN }}
      - run: echo "note ${{ inputs.note }}"
  other:
    runs-on: ubuntu-latest
    steps:
      - run: echo other
EOF
  git -C "$1" -c init.defaultBranch=main init -q
  git -C "$1" -c user.name=x -c user.email=x@x add -A
  git -C "$1" -c user.name=x -c user.email=x@x commit -q -m fixture
  git -C "$1" update-ref refs/remotes/origin/main HEAD
  git -C "$1" checkout -q -B fix/hand
}
# shellcheck source=dispatch.sh
. "$R/dispatch.sh"
# shellcheck disable=SC2034 # read by dispatch_run (dispatch.sh)
here="$R" REPO=o/r
mkrun() { # <run folder> <pr> <head>: head.env, repo.json and pr-changed.txt of run-pr.sh
  mkdir -p "$1"
  mkcheckout "$1/src"
  printf 'REPO=o/r\nPR=%s\nHEAD_SHA=%s\nBASE_SHA=%s\nMERGE_SHA=%s\nPR_AUTHOR=someone\nEVENT_REF=refs/heads/fix/hand\nBASE_REF=main\n' "$2" "$3" "$3" "$3" > "$1/head.env"
  echo '{"name": "r", "full_name": "o/r", "owner": {"login": "o"}}' > "$1/repo.json"
  echo tests/hermetic/handover/x > "$1/pr-changed.txt"
}
has() { grep -q -x -F -- "$2" "$T/act-argv.$1"; }
after() { awk -v f="$2" 'p {print; exit} $0 == f {p = 1}' "$T/act-argv.$1"; }

# A. A start by hand of one job, a host job, whose first attempt fails in a setup step.
sha=0123456789abcdef0123456789abcdef01234567
work="$(dispatch_work "$T/ci" 7 "$sha")"
run="$work/run-a"
mkrun "$run" 7 "$sha"
push_fifo
printf '75\n0\n' > "$T/act-exits"
: > "$T/calls"
(OWNCI_DISPATCH=hand.yaml OWNCI_DISPATCH_JOB=by-hand dispatch_run "$run" refs/heads/fix/hand someone false note='two words') > "$T/a.out" 2>&1 ||
  fail "A: dispatch_run ended with an error: $(tail -n 3 "$T/a.out")"
[ "$(cat "$T/act-n" 2> /dev/null)" = 2 ] || fail "A: act ran $(cat "$T/act-n" 2> /dev/null || echo 0) times, want 2 (an attempt again after 75): $(tail -n 5 "$run/out-hand.txt")"
if [ -f "$T/act-argv.1" ]; then
  [ "$(head -n 1 "$T/act-argv.1")" = workflow_dispatch ] || fail "A: act plays $(head -n 1 "$T/act-argv.1"), not workflow_dispatch"
  [ "$(after 1 -j)" = by-hand ] || fail "A: act's -j is '$(after 1 -j)', not by-hand"
  [ "$(grep -c -x -F -- -j "$T/act-argv.1")" = 1 ] || fail "A: act got -j more than once"
  [ "$(jq -r '[.ref, .inputs.note, (has("pull_request") | tostring)] | join("|")' "$T/act-event.1" 2> /dev/null)" = "refs/heads/fix/hand|two words|false" ] ||
    fail "A: the event act plays: $(cat "$T/act-event.1" 2> /dev/null)"
  has 1 "GITHUB_WORKFLOW_REF=o/r/.github/workflows/hand.yaml@refs/heads/fix/hand" || fail "A: GITHUB_WORKFLOW_REF is not of the branch"
  has 1 JOB_ONLY || fail "A: the secret of job-secrets.txt was not given (-s JOB_ONLY)"
  if has 1 PUSH_ONLY; then fail "A: the secret of push-secrets.txt was given (-s PUSH_ONLY)"; fi
  if has 1 OWNCI_REGISTRY_TOKEN; then fail "A: the registry credential was given (-s OWNCI_REGISTRY_TOKEN)"; fi
  grep -q -x -F "GITHUB_TOKEN=$(cat "$T/pull.token")" "$T/act-env.1" || fail "A: GITHUB_TOKEN is not the job's of job-secrets.txt"
  grep -q -x -F "PUSH_ONLY=unset" "$T/act-env.1" || fail "A: act had the secret of push-secrets.txt in its environment"
  if grep -q -F OWNCI_DISPATCH_DIR "$T/act-argv.1" || grep -q -F /ownci-dispatch "$T/act-argv.1"; then fail "A: the dispatch folder of the release side was given"; fi
fi
[ ! -e "$T/push-secrets-read" ] || fail "A: push-secrets.txt was opened"
[ ! -e "$run/dispatch" ] || fail "A: the dispatch folder of the release side was made"
[ ! -e "$run/src/keys/release-cosign.pub" ] || fail "A: the release key was put in the checkout"
# shellcheck disable=SC2016 # the workflow's own expression, literally
grep -q 'password: ${{ secrets.GITHUB_TOKEN }}' "$run/variants/hand.yaml" 2> /dev/null || fail "A: the login does not keep secrets.GITHUB_TOKEN (the registry credential replaced it)"
[ "$(yq '.jobs | has("other")' "$run/variants/hand.yaml" 2> /dev/null)" = true ] || fail "A: job-drop-push.txt dropped the job other"
[ "$(cat "$T/watch-logdir" 2> /dev/null)" = "$T/ci/hand/7-$sha" ] || fail "A: the job logs go to '$(cat "$T/watch-logdir" 2> /dev/null)', not the hand folder $T/ci/hand/7-$sha"
[ ! -e "$T/ci/7" ] || fail "A: the timer's folder of the head was made"
grep -q "^ownci note=\[started by hand\] queue " "$T/calls" || fail "A: the pending statuses of the start do not say started by hand"
grep -q "^ownci note=\[started by hand\] watch " "$T/calls" || fail "A: the statuses of the jobs do not say started by hand"
grep -q -F "ownci note=[started by hand] select -repo $run/pr-merge -changed $run/pr-changed.txt " "$T/calls" ||
  fail "A: the head's pull_request selection was not made on the head merged into main ($run/pr-merge): $(grep ' select ' "$T/calls")"
[ ! -e "$run/pr-merge" ] || fail "A: the merge's tree $run/pr-merge stays"
g="ownci note=[] gate -repo o/r -sha $sha -exclude conformance-local -hand $run/hand.tsv -expect $run/selection-pr.tsv"
[ "$(grep -c -x -F "$g" "$T/calls")" = 2 ] || fail "A: ci-gate was not posted twice as '$g': $(grep ' gate ' "$T/calls")"
awk -v g="$g" '$0 == "act 2" {a = 1} a && $0 == g {f = 1} END {exit !f}' "$T/calls" || fail "A: ci-gate was not posted after act ended"
awk '$0 == "act 1" {a = 1} $0 == "act 2" {ok = p; a = 0} a && /^docker container ls .*name=handover-parent-/ {p = 1} END {exit !ok}' "$T/calls" ||
  fail "A: the pack and the hand-over fixture were not cleared before the second attempt"
[ "$rc" -ne 0 ] || echo "test-hand-run: A. a start by hand is a check run of workflow_dispatch, never the release side; ci-gate after it; the fixture cleared before attempt 2"
kill "$writer" 2> /dev/null
writer=""

# B. The control: the release side (no OWNCI_HAND) sees push-secrets.txt and publishes.
run="$T/ci/main/$sha/run-b"
mkrun "$run" 0 "$sha"
awk -F'\t' '$3 == "by-hand"' "$T/select-dispatch.tsv" > "$run/selection.tsv"
cp "$T/act-event.1" "$run/event.json" 2> /dev/null || echo '{}' > "$run/event.json"
push_fifo
rm -f "$T/act-n" "$T/act-exits"
(OWNCI_EVENT=workflow_dispatch OWNCI_DRY=true sh "$R/run-workflow.sh" "$run" hand.yaml light 34990) > "$T/b.out" 2>&1 ||
  fail "B: the release side ended with an error: $(tail -n 3 "$T/b.out")"
[ -e "$T/push-secrets-read" ] || fail "B: the release side did not open push-secrets.txt"
if [ -f "$T/act-argv.1" ]; then
  has 1 PUSH_ONLY || fail "B: the release side did not get the secret of push-secrets.txt"
  grep -q -x -F "GITHUB_TOKEN=$(cat "$T/api.token")" "$T/act-env.1" || fail "B: the release side's GITHUB_TOKEN is not the API token of push-secrets.txt"
  grep -q -F OWNCI_DISPATCH_DIR "$T/act-argv.1" || fail "B: the release side has no dispatch folder"
else
  fail "B: act did not run: $(tail -n 3 "$T/b.out")"
fi
[ -e "$run/src/keys/release-cosign.pub" ] || fail "B: the release key was not put in the checkout"
grep -q 'secrets.OWNCI_REGISTRY_TOKEN' "$run/variants/hand.yaml" 2> /dev/null || fail "B: the release side's login does not read the registry credential"
[ "$(yq '.jobs | has("other")' "$run/variants/hand.yaml" 2> /dev/null)" = false ] || fail "B: job-drop-push.txt did not drop the job other"
[ "$rc" -ne 0 ] || echo "test-hand-run: B. the control: the release side reads push-secrets.txt, the registry credential and the key, drops its job and publishes"
kill "$writer" 2> /dev/null
writer=""

# C. A host start by hand under an install hold that names another pull request.
mkdir -p "$T/state/queue"
echo 9999 > "$T/state/queue/host.hold"
run="$work/run-c"
mkrun "$run" 7 "$sha"
rm -f "$T/act-n" "$T/act-exits"
: > "$T/calls"
(OWNCI_DISPATCH=hand.yaml OWNCI_DISPATCH_JOB=by-hand dispatch_run "$run" refs/heads/fix/hand someone false) > "$T/c.out" 2>&1 &
c=$!
n=0
held="ownci note=[started by hand] status -repo o/r -sha $sha -context by-hand -state pending -description held: "
until grep -q -F "$held" "$T/calls" || [ "$n" -ge 30 ]; do
  sleep 1
  n=$((n + 1))
done
grep -q -F "$held" "$T/calls" || fail "C: the status of a start by hand held by the install hold does not say held"
[ ! -e "$T/act-n" ] || fail "C: act ran while the hold named another pull request"
rm -f "$T/state/queue/host.hold"
n=0
while kill -0 "$c" 2> /dev/null && [ "$n" -lt 60 ]; do
  sleep 1
  n=$((n + 1))
done
if kill -0 "$c" 2> /dev/null; then
  kill "$c"
  fail "C: the start by hand did not run once the hold was lifted"
fi
[ "$(cat "$T/act-n" 2> /dev/null)" = 1 ] || fail "C: act did not run after the hold was lifted"
[ "$rc" -ne 0 ] || echo "test-hand-run: C. a host start by hand under the install hold says held, then runs"

[ "$rc" -ne 0 ] || echo "test-hand-run: passed"
exit "$rc"
