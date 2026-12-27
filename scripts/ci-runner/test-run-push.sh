#!/bin/sh
# test-run-push.sh: runs the main loop of run-push.sh (FND-143) on a scratch runner folder and a
# scratch "GitHub" repository, with the real `ownci select` and `ownci push-judge` (OWNCI_BIN, an
# ownci built from ./ownci) and a stand-in for run-workflow.sh that records what it ran and plays
# check-release-owned-lines.yaml from a file of verdicts.
#   (a) five merges the check passes: every release workflow of the push runs once.
#   (b) five merges and a push by hand that changes a pin: only the release workflow the hand
#       push's paths select (catalyst-build.yaml) is withheld; the others run once; to-rerun of
#       the push runs the withheld one for the head; the count of judgments is cleared.
#   (c) GitHub's API cannot answer for two polls, then answers: the push runs nothing and the
#       poller judges it again (last-main back, .pushed gone, the count 1 then 2); at the third
#       poll it passes, its builds run once and the count is cleared.
#   (d) GitHub's rate limit is spent: the push runs nothing, nothing waits, and its state holds the
#       count and the time before which the poller does not judge it (`ownci push-judge -due`);
#       judged after, its builds run once and the state is cleared.
#   (e) dry runs with the repository's own workflow files: a merge that changes a path of
#       bp-fingate plans build-bp-fingate.yaml, and `-dispatch cut-release-candidate.yaml
#       dry_run=true` plans the cut (push-run.txt lists both); nothing runs.
#   (f) a merge starts two workflows push-run.txt has no line for: the one whose SECOND job pushes
#       an image (the shape of access-controller-build.yaml) is named as publishing, never "a
#       check"; a check is still "a check".
#   (g) the runner of another repository (instance.sh): its own fetch URL and lists are used, no
#       call goes to GitHub, and without lists of its own it refuses to start.
#   (h) a machine that publishes plays no pull request.
#   (i) a pull request's job of another repository gets no Docker socket, no option that reaches the
#       machine and a cache of its own, and never runs on the machine itself; a push run keeps the
#       socket; this repository's own runs get no new argument.
#   (j) a pull request of another repository is read from the source the machine has now, and no
#       volume of an earlier round is left when its jobs start.
#   (k) nor is a container of act that a cut round left; none is touched while a workflow of another
#       round runs, and one that cannot be removed ends the round.
#   (l) a head of another repository that conflicts with main ends its round with exit code 4 and says
#       so, a merge that fails for another reason with 1; for this repository it stays exit code 0.
# Needs git, jq, yq, flock and a POSIX shell; reaches no network and runs no workflow.
# Usage: OWNCI_BIN=<ownci> sh scripts/ci-runner/test-run-push.sh
set -u
here="$(cd "$(dirname "$0")" && pwd)"
: "${OWNCI_BIN:?an ownci built from scripts/ci-runner/ownci}"
OWNCI_INSTANCE_FILE=/nonexistent
export OWNCI_INSTANCE_FILE
unset OWNCI_REPO OWNCI_FETCH_URL OWNCI_LISTS OWNCI_OFFLINE OWNCI_PUSH_RETRIES OWNCI_PUSH_BEFORE OWNCI_PUSH_DRY
t="$(mktemp -d)"
TEST_DIR="$t"
export TEST_DIR OWNCI_BIN
rc=0
loud=0
fail() { echo "FAIL: $*"; rc=1; loud=1; }
want() { [ "$2" = "$3" ] || fail "$1: want [$2], got [$3]"; }
gone() { [ ! -e "$2" ] || fail "$1: $2 is left"; }
has() { grep -q -F "$2" "$t/log" || fail "$1: the log has no [$2]"; }
# shown: the log of the last run, after a failure.
shown() { [ "$loud" = 0 ] || sed 's/^/    | /' "$t/log"; loud=0; }
g() { git -c user.name=test -c user.email=test@example.invalid -c commit.gpgsign=false "$@"; }
# runs <commit> <workflow> ...: what ran.txt holds once they ran for the commit; ran: what it holds.
runs() {
  c="$1"
  shift
  for w in "$@"; do printf '%s %s,' "$w" "$c"; done
}
ran() { tr '\n' ',' < "$t/ran.txt"; }

# The runner: run-push.sh as it is, its lists empty, stand-ins for run-workflow.sh, curl and
# `ownci results` (the stand-in's exit is the run's result).
mkdir -p "$t/runner" "$t/bin" "$t/gh/.github/workflows" "$t/ci/push"
cp "$here/run-push.sh" "$here/instance.sh" "$here/versions.env" "$here/push-run.txt" "$t/runner/"
: > "$t/runner/host-jobs.txt"
: > "$t/runner/not-run.txt"
echo "# no job is dropped" > "$t/runner/job-drop-push.txt"
cat > "$t/runner/run-workflow.sh" << 'EOF'
run="$1"
wf="$2"
echo "$wf $(git -C "$run/src" rev-parse HEAD)" >> "$TEST_DIR/ran.txt"
[ "$wf" = check-release-owned-lines.yaml ] || exit 0
mkdir -p "$run/dispatch"
cp "$TEST_DIR/verdicts.tsv" "$run/dispatch/push-check.tsv"
exit "$(cat "$TEST_DIR/check-rc")"
EOF
cat > "$t/bin/curl" << 'EOF'
#!/bin/sh
echo '{"owner":{"login":"test"}}'
EOF
cat > "$t/bin/ownci" << 'EOF'
#!/bin/sh
[ "$1" = results ] && exit 0
exec "$OWNCI_BIN" "$@"
EOF
chmod +x "$t/bin/curl" "$t/bin/ownci"
PATH="$t/bin:$PATH"
export PATH

# The "GitHub" repository: the check on every push of main, and two builds with path filters.
gh="$t/gh"
g init -q -b main "$gh"
workflow() {
  {
    printf 'name: %s\non:\n  push:\n    branches: [main]\n' "$1"
    [ -z "$2" ] || printf "    paths: ['%s']\n" "$2"
    printf "jobs:\n  one:\n    runs-on: ubuntu-latest\n    steps:\n      - run: 'true'\n"
  } > "$gh/.github/workflows/$1"
}
workflow check-release-owned-lines.yaml ""
workflow catalyst-build.yaml 'products/catalyst/**'
workflow services-build.yaml 'core/services/**'
g -C "$gh" add -A
g -C "$gh" commit -q -m base
base="$(git -C "$gh" rev-parse HEAD)"
# merge <path>: a pull request that changes the path, merged; hand <path>: a push by hand to
# main. Each sets last to the commit on main.
change() {
  mkdir -p "$gh/$(dirname "$1")"
  echo "line" >> "$gh/$1"
  g -C "$gh" add -A
  g -C "$gh" commit -q -m "change $1"
}
merge() {
  g -C "$gh" checkout -q -b pr
  change "$1"
  g -C "$gh" checkout -q main
  g -C "$gh" merge -q --no-ff -m "Merge pull request: $1" pr
  g -C "$gh" branch -q -D pr
  last="$(git -C "$gh" rev-parse HEAD)"
}
hand() {
  change "$1"
  last="$(git -C "$gh" rev-parse HEAD)"
}
# verdicts <commit> <pass|refused|unanswered> ...: what the check judges; check <rc>: its exit.
verdicts() {
  : > "$t/verdicts.tsv"
  while [ $# -gt 1 ]; do
    printf '%s\t%s\ttest\n' "$1" "$2" >> "$t/verdicts.tsv"
    shift 2
  done
}
check() { echo "$1" > "$t/check-rc"; }

ci="$t/ci"
git init -q --bare -b main "$ci/repo.git"
git -C "$ci/repo.git" remote add origin "$gh"
# poll <before> <head>: what poll.sh starts for the pushes since <before> (its last-main is <head>).
poll() {
  echo "$2" > "$ci/push/last-main"
  : > "$t/ran.txt"
  got=0
  OWNCI_PUSH_CI="$ci" OWNCI_PUSH_LOCKED=1 OWNCI_PUSH_BEFORE="$1" sh "$t/runner/run-push.sh" "$2" > "$t/log" 2>&1 || got=$?
}

# (a) Five merges, every commit passed: everything runs once.
merge products/catalyst/bootstrap/api/a.go
a1="$last"
merge core/services/catalog/a.go
a2="$last"
merge docs/a.md
a3="$last"
merge platform/cilium/chart/a.yaml
a4="$last"
merge products/catalyst/bootstrap/ui/a.ts
a5="$last"
verdicts "$a1" pass "$a2" pass "$a3" pass "$a4" pass "$a5" pass
check 0
poll "$base" "$a5"
want "(a) exit" 0 "$got"
want "(a) ran" "$(runs "$a5" check-release-owned-lines.yaml catalyst-build.yaml services-build.yaml)" "$(ran)"
gone "(a)" "$ci/push/$a5/to-rerun"
shown

# (b) Five merges and a push by hand that changes a pin: only catalyst-build.yaml, which the hand
# push's path selects, is withheld (also for the merges that select it); services-build.yaml runs.
merge products/catalyst/bootstrap/api/b.go
b1="$last"
merge core/services/catalog/b.go
b2="$last"
hand products/catalyst/chart/pin.yaml
bh="$last"
merge docs/b.md
b3="$last"
merge platform/cilium/chart/b.yaml
b4="$last"
merge products/catalyst/bootstrap/ui/b.ts
b5="$last"
verdicts "$b1" pass "$b2" pass "$bh" refused "$b3" pass "$b4" pass "$b5" pass
check 1
echo 3 > "$ci/push/$a5/.judged-again"
poll "$a5" "$b5"
want "(b) exit" 1 "$got"
want "(b) ran" "$(runs "$b5" check-release-owned-lines.yaml services-build.yaml)" "$(ran)"
has "(b)" "WITHHELD: catalyst-build.yaml"
want "(b) to-rerun" "OWNCI_PUSH_BEFORE=$a5 sh $t/runner/run-push.sh $b5 catalyst-build.yaml" "$(cat "$ci/push/$b5/to-rerun" 2> /dev/null)"
gone "(b) the count of judgments" "$ci/push/$a5/.judged-again"
shown
# A person judged the hand push: to-rerun runs the withheld workflow for the head, and only it.
: > "$t/ran.txt"
check 0
got=0
env OWNCI_PUSH_CI="$ci" OWNCI_PUSH_LOCKED=1 sh -c "$(cat "$ci/push/$b5/to-rerun")" > "$t/log" 2>&1 || got=$?
want "(b) to-rerun exit" 0 "$got"
want "(b) to-rerun ran" "$(runs "$b5" catalyst-build.yaml)" "$(ran)"
shown

# (c) GitHub's API cannot answer for two polls: nothing of the push runs and the poller judges it
# again; at the third poll it answers, and the builds run once.
merge products/catalyst/bootstrap/api/c.go
c1="$last"
merge core/services/catalog/c.go
c2="$last"
verdicts "$c1" unanswered "$c2" pass
check 1
for k in 1 2; do
  poll "$b5" "$c2"
  want "(c) poll $k exit" 1 "$got"
  want "(c) poll $k ran" "$(runs "$c2" check-release-owned-lines.yaml)" "$(ran)"
  has "(c) poll $k" "JUDGED AGAIN AT THE NEXT POLL ($k of 12)"
  want "(c) poll $k last-main" "$b5" "$(cat "$ci/push/last-main")"
  gone "(c) poll $k" "$ci/push/$c2/.pushed"
  want "(c) poll $k count" "$k" "$(cat "$ci/push/$b5/.judged-again" 2> /dev/null)"
  shown
done
verdicts "$c1" pass "$c2" pass
check 0
poll "$b5" "$c2"
want "(c) poll 3 exit" 0 "$got"
want "(c) poll 3 ran" "$(runs "$c2" check-release-owned-lines.yaml catalyst-build.yaml services-build.yaml)" "$(ran)"
gone "(c) poll 3 the count of judgments" "$ci/push/$b5/.judged-again"
shown

# (d) GitHub's rate limit is spent (a fourth field, the reset; unknown: an hour from now): the push
# runs nothing, nothing waits, and the push's state holds the count and the time before which the
# poller does not judge it again (`ownci push-judge -due` says it); judged after, its builds run.
merge products/catalyst/bootstrap/api/d.go
d1="$last"
printf '%s\tunanswered\ttest\tunknown\n' "$d1" > "$t/verdicts.tsv"
check 1
poll "$c2" "$d1"
want "(d) exit" 1 "$got"
want "(d) ran" "$(runs "$d1" check-release-owned-lines.yaml)" "$(ran)"
has "(d)" "JUDGED AGAIN AFTER GITHUB'S RATE LIMIT RESETS, AT "
want "(d) last-main" "$c2" "$(cat "$ci/push/last-main")"
want "(d) count" 1 "$(head -n 1 "$ci/push/$c2/.judged-again" 2> /dev/null)"
nb="$(sed -n 's/^not-before //p' "$ci/push/$c2/.judged-again" 2> /dev/null)"
[ -n "$nb" ] || fail "(d) the state holds no not-before time"
want "(d) due" "$nb" "$("$OWNCI_BIN" push-judge -due -ci "$ci" -before "$c2" 2>&1)"
shown
verdicts "$d1" pass
check 0
poll "$c2" "$d1"
want "(d) after the reset exit" 0 "$got"
want "(d) after the reset ran" "$(runs "$d1" check-release-owned-lines.yaml catalyst-build.yaml)" "$(ran)"
gone "(d) after the reset the state" "$ci/push/$c2/.judged-again"
want "(d) after the reset due" "" "$("$OWNCI_BIN" push-judge -due -ci "$ci" -before "$c2" 2>&1)"
shown

# (e) The repository's own build-bp-fingate.yaml and cut-release-candidate.yaml, dry
# (OWNCI_PUSH_DRY=1: it plans and runs nothing): a merge that changes a path of bp-fingate plans
# build-bp-fingate.yaml, and a dispatch of the cut with dry_run=true plans the cut, never "not run
# here".
cp "$here/../../.github/workflows/build-bp-fingate.yaml" "$here/../../.github/workflows/cut-release-candidate.yaml" "$gh/.github/workflows/"
g -C "$gh" add -A
g -C "$gh" commit -q -m "the workflows of bp-fingate and of the cut"
e0="$(git -C "$gh" rev-parse HEAD)"
merge products/fingate/Containerfile
e1="$last"
: > "$t/ran.txt"
got=0
OWNCI_PUSH_CI="$ci" OWNCI_PUSH_LOCKED=1 OWNCI_PUSH_DRY=1 OWNCI_PUSH_BEFORE="$e0" sh "$t/runner/run-push.sh" "$e1" > "$t/log" 2>&1 || got=$?
want "(e) dry push exit" 0 "$got"
has "(e) dry push" "RUN  build-bp-fingate.yaml"
has "(e) dry push" "build-bp-fingate.yaml: jobs that start"
want "(e) dry push ran" "" "$(ran)"
gone "(e) dry push" "$ci/push/$e1/.pushed"
shown
got=0
OWNCI_PUSH_CI="$ci" OWNCI_PUSH_LOCKED=1 OWNCI_PUSH_DRY=1 sh "$t/runner/run-push.sh" -dispatch cut-release-candidate.yaml dry_run=true > "$t/log" 2>&1 || got=$?
want "(e) dry dispatch exit" 0 "$got"
has "(e) dry dispatch" "RUN  cut-release-candidate.yaml"
has "(e) dry dispatch" "cut-release-candidate.yaml: jobs that start"
has "(e) dry dispatch" "    cut ("
! grep -q -F "not run here: cut-release-candidate.yaml" "$t/log" || fail "(e) dry dispatch: the cut is not run here"
want "(e) dry dispatch ran" "" "$(ran)"
shown

# (f) Two workflows push-run.txt has no line for, dry: a test job, then a job that pushes an image;
# and a check.
printf 'name: pub\non:\n  push:\n    branches: [main]\n    paths: ["products/pub/**"]\njobs:\n  test:\n    runs-on: ubuntu-latest\n    steps:\n      - run: go test ./...\n  build:\n    needs: test\n    runs-on: ubuntu-latest\n    permissions:\n      packages: write\n    steps:\n      - run: docker push ghcr.io/x/pub:1\n' > "$gh/.github/workflows/pub-second-job.yaml"
workflow lint.yaml 'products/pub/**'
g -C "$gh" add -A
g -C "$gh" commit -q -m "a workflow that pushes in its second job, and a check"
f0="$(git -C "$gh" rev-parse HEAD)"
merge products/pub/a.go
f1="$last"
: > "$t/ran.txt"
got=0
OWNCI_PUSH_CI="$ci" OWNCI_PUSH_LOCKED=1 OWNCI_PUSH_DRY=1 OWNCI_PUSH_BEFORE="$f0" sh "$t/runner/run-push.sh" "$f1" > "$t/log" 2>&1 || got=$?
want "(f) dry push exit" 0 "$got"
has "(f) dry push" "not run here: pub-second-job.yaml"
has "(f) dry push" "it publishes (job build asks to write packages) and push-run.txt has no line for it"
! grep -F "not run here: pub-second-job.yaml" "$t/log" | grep -q -F "a check" || fail "(f) the workflow that pushes is called a check"
grep -F "not run here: lint.yaml" "$t/log" | grep -q -F ": a check: it publishes and commits nothing" || fail "(f) the check is not called a check"
want "(f) dry push ran" "" "$(ran)"
shown

# (g) Another repository: its list names pub-second-job.yaml, this repository's does not. The
# stand-in for curl fails, so a read that is not answered from the offline folder ends the run.
printf '#!/bin/sh\necho "curl was called" >&2\nexit 1\n' > "$t/bin/curl"
mkdir -p "$t/lists" "$t/offline" "$t/ci2/push"
for l in heavy-workflows host-jobs job-drop-push job-secrets not-run push-secrets push-vars step-drop uses-map; do
  echo "# none" > "$t/lists/$l.txt"
done
echo '{"owner":{"login":"other"}}' > "$t/offline/repo.json"
printf 'OWNCI_REPO=other/product\nOWNCI_FETCH_URL=%s\nOWNCI_LISTS=%s\nOWNCI_OFFLINE=%s\n' "$gh" "$t/lists" "$t/offline" > "$t/instance.env"
: > "$t/ran.txt"
got=0
OWNCI_INSTANCE_FILE="$t/instance.env" OWNCI_PUSH_CI="$t/ci2" OWNCI_PUSH_LOCKED=1 OWNCI_PUSH_BEFORE="$f0" sh "$t/runner/run-push.sh" "$f1" > "$t/log" 2>&1 || got=$?
want "(g) no push-run.txt exit" 2 "$got"
has "(g) no push-run.txt" "has no push-run.txt"
shown
echo "pub-second-job.yaml" > "$t/lists/push-run.txt"
got=0
OWNCI_INSTANCE_FILE="$t/instance.env" OWNCI_PUSH_CI="$t/ci2" OWNCI_PUSH_LOCKED=1 OWNCI_PUSH_BEFORE="$f0" sh "$t/runner/run-push.sh" "$f1" > "$t/log" 2>&1 || got=$?
want "(g) push exit" 0 "$got"
want "(g) ran" "$(runs "$f1" pub-second-job.yaml)" "$(ran)"
want "(g) fetched from" "$gh" "$(git -C "$t/ci2/repo.git" remote get-url origin)"
grep -q -r -F "REPO=other/product" --include=head.env "$t/ci2" || fail "(g) no head.env names the repository"
! grep -q -F "curl was called" "$t/log" || fail "(g) a read went to GitHub"
shown

# (h) A machine that publishes plays no pull request: run-pr.sh ends before it reads or fetches.
cp "$here/run-pr.sh" "$t/runner/run-pr.sh"
echo "OWNCI_ROLE=publish" >> "$t/instance.env"
: > "$t/ran.txt"
got=0
OWNCI_INSTANCE_FILE="$t/instance.env" sh "$t/runner/run-pr.sh" 1 > "$t/log" 2>&1 || got=$?
want "(h) pull request on a publishing machine exit" 2 "$got"
has "(h) pull request on a publishing machine" "a publishing machine plays no pull request"
want "(h) ran" "" "$(ran)"
shown

# (i) What a job of another repository can reach: the real run-workflow.sh with a folder of the test for
# /var/lib/ci, the real ownci but for watch, whose arguments (act's own among them) are recorded, and a
# stand-in for docker.
#   play <instance file> <event> <workflow>: its exit code; one argument a line in args.txt.
mkdir -p "$t/iso/bin" "$t/iso/work/run/src/.github/workflows" "$t/iso/ci"
for f in versions.env instance.sh queue.sh run-workflow.sh; do
  sed "s#/var/lib/ci#$t/iso/ci#g" "$here/$f" > "$t/iso/$f"
done
cp "$here"/*.txt "$t/iso/"
printf '#!/bin/sh\nexit 0\n' > "$t/iso/bin/docker"
cat > "$t/iso/bin/ownci" <<EOF
#!/bin/sh
if [ "\$1" = watch ]; then printf '%s\n' "\$@" > "$t/iso/args.txt"; exit 0; fi
exec "$OWNCI_BIN" "\$@"
EOF
chmod +x "$t/iso/bin/docker" "$t/iso/bin/ownci"
printf 'name: Check\non: pull_request\njobs:\n  a:\n    runs-on: ubuntu-latest\n    steps:\n      - run: "true"\n' > "$t/iso/work/run/src/.github/workflows/check.yaml"
g -C "$t/iso/work/run/src" init -q -b main
g -C "$t/iso/work/run/src" commit -q --allow-empty -m start
echo '{}' > "$t/iso/work/run/event.json"
printf 'check\tcheck.yaml\ta\tlight\ta\n' > "$t/iso/work/run/selection.tsv"
grep -v OWNCI_ROLE "$t/instance.env" > "$t/iso/product.env"
play() {
  printf 'REPO=%s\nPR=7\nHEAD_SHA=%s\nBASE_SHA=%s\nMERGE_SHA=%s\nPR_AUTHOR=someone\n' "$4" "$f1" "$f0" "$f1" > "$t/iso/work/run/head.env"
  rm -f "$t/iso/args.txt" "$t/iso/work/run/results.tsv"
  : > "$t/iso/work/run/results.tsv"
  got=0
  PATH="$t/iso/bin:$PATH" OWNCI_INSTANCE_FILE="$1" OWNCI_EVENT="$2" OWNCI_DRY=true OWNCI_MAX_LOAD=99999 OWNCI_MIN_FREE_GB=0 OWNCI_LIGHT_GAP=0 \
    timeout 120 sh "$t/iso/run-workflow.sh" "$t/iso/work/run" "$3" light 0 > "$t/log" 2>&1 || got=$?
}
# after <argument>: the argument that follows it; arg <argument>: how often it stands there.
after() { awk -v a="$1" 'p {print; exit} $0 == a {p = 1}' "$t/iso/args.txt" 2> /dev/null; }
arg() { grep -c -x -F -e "$1" "$t/iso/args.txt" 2> /dev/null || true; }
play "$t/iso/product.env" pull_request check.yaml other/product
want "(i) pull request exit" 0 "$got"
want "(i) pull request: socket" - "$(after --container-daemon-socket)"
want "(i) pull request: options policy" restrict "$(after --container-options-policy)"
want "(i) pull request: cache" "$t/iso/ci/cache/pr-7" "$(after --cache-server-path)"
want "(i) pull request: github.repository" 1 "$(arg GITHUB_REPOSITORY=other/product)"
want "(i) pull request: its owner" 1 "$(arg GITHUB_REPOSITORY_OWNER=other)"
shown
play "$t/iso/product.env" push check.yaml other/product
want "(i) push exit" 0 "$got"
want "(i) push: the socket stays" 0 "$(arg --container-daemon-socket)"
want "(i) push: cache" "$t/iso/ci/cache" "$(after --cache-server-path)"
want "(i) push: github.repository" 1 "$(arg GITHUB_REPOSITORY=other/product)"
shown
play /nonexistent pull_request check.yaml openova-io/openova
want "(i) this repository exit" 0 "$got"
want "(i) this repository: act ran" pull_request "$(after act)"
want "(i) this repository: no new argument" 0 "$(grep -c -E -e '^--container-(daemon-socket|options-policy)$|^GITHUB_REPOSITORY' "$t/iso/args.txt")"
want "(i) this repository: cache" "$t/iso/ci/cache" "$(after --cache-server-path)"
shown
echo "check.yaml a bind" > "$t/lists/host-jobs.txt"
play "$t/iso/product.env" pull_request check.yaml other/product
want "(i) on the machine itself exit" 2 "$got"
has "(i) on the machine itself" "refused for a pull request of another repository"
[ ! -e "$t/iso/args.txt" ] || fail "(i) act ran on the machine itself"
echo "# none" > "$t/lists/host-jobs.txt"
shown

# (j) The rest of a pull request's round of another repository: run-pr.sh reads its head from the
# source the machine has now, also when its mirror was made with another one, and removes every volume
# of an earlier round before a job starts; a volume still in use ends the run.
mkdir -p "$t/pr/bin" "$t/pr/ci"
for f in versions.env instance.sh queue.sh run-pr.sh; do
  [ ! -f "$here/$f" ] || sed "s#/var/lib/ci#$t/pr/ci#g" "$here/$f" > "$t/pr/$f"
done
printf '#!/bin/sh\necho "$2" >> "%s/pr/jobs.txt"\n' "$t" > "$t/pr/run-workflow.sh"
cat > "$t/pr/bin/docker" <<EOF
#!/bin/sh
case "\$1 \$2" in
  "volume ls") cat "$t/pr/volumes" ;;
  "ps -a") if [ "\$3" = -q ]; then awk '{print \$1}' "$t/pr/containers"; else cat "$t/pr/containers"; fi ;;
  "rm -f") [ "\$3" = -v ] && [ ! -e "$t/pr/stuck" ] || exit 1; grep -v "^\$4 " "$t/pr/containers" > "$t/pr/containers.new"; mv "$t/pr/containers.new" "$t/pr/containers" ;;
  "volume rm") [ ! -e "$t/pr/busy" ] || exit 1; grep -v -x -F "\$3" "$t/pr/volumes" > "$t/pr/volumes.new"; mv "$t/pr/volumes.new" "$t/pr/volumes" ;;
esac
EOF
printf '#!/bin/sh\ncat "%s/pr/procs"\n' "$t" > "$t/pr/bin/ps"
: > "$t/pr/containers"
echo "/sbin/init" > "$t/pr/procs"
# The claim of a head is a file of the machine itself (ownci/claim_test.go covers it).
printf '#!/bin/sh\n[ "$1" != claim ] || exit 0\nexec "%s" "$@"\n' "$OWNCI_BIN" > "$t/pr/bin/ownci"
chmod +x "$t/pr/bin/docker" "$t/pr/bin/ps" "$t/pr/bin/ownci"
git init -q --bare "$t/pr/source.git"
g init -q -b main "$t/pr/tree"
mkdir -p "$t/pr/tree/.github/workflows"
cp "$t/iso/work/run/src/.github/workflows/check.yaml" "$t/pr/tree/.github/workflows/"
g -C "$t/pr/tree" add .github/workflows/check.yaml
g -C "$t/pr/tree" commit -q -m base
g -C "$t/pr/tree" push -q "$t/pr/source.git" main
b="$(git -C "$t/pr/tree" rev-parse HEAD)"
echo change > "$t/pr/tree/a.txt"
g -C "$t/pr/tree" add a.txt
g -C "$t/pr/tree" commit -q -m head
h="$(git -C "$t/pr/tree" rev-parse HEAD)"
g -C "$t/pr/tree" push -q "$t/pr/source.git" HEAD:refs/pull/7/head
sed -e "s#^OWNCI_FETCH_URL=.*#OWNCI_FETCH_URL=$t/pr/source.git#" -e "s#^OWNCI_OFFLINE=.*#OWNCI_OFFLINE=$t/pr#" "$t/iso/product.env" > "$t/pr/product.env"
jq -n --arg h "$h" --arg b "$b" '{number: 7, state: "open", head: {sha: $h, ref: "topic", repo: {full_name: "other/product"}}, base: {sha: $b, ref: "main", repo: {full_name: "other/product"}}, user: {login: "someone"}, created_at: "2026-01-01T00:00:00Z", changed_files: 1}' > "$t/pr/pull-7.json"
echo '{"owner":{"login":"other"},"default_branch":"main"}' > "$t/pr/repo.json"
git init -q --bare "$t/pr/ci/repo.git"
git -C "$t/pr/ci/repo.git" remote add origin ssh://nobody@example.invalid/old.git
round() { # [instance file]
  : > "$t/pr/jobs.txt"
  got=0
  PATH="$t/pr/bin:$PATH" OWNCI_INSTANCE_FILE="$t/pr/${1:-product.env}" OWNCI_DRY=true timeout 120 sh "$t/pr/run-pr.sh" 7 > "$t/log" 2>&1 || got=$?
}
printf 'act-toolcache\nleft-by-a-job\n' > "$t/pr/volumes"
round
want "(j) read from" "$t/pr/source.git" "$(git -C "$t/pr/ci/repo.git" remote get-url origin)"
want "(j) the head arrived" "$h" "$(git -C "$t/pr/ci/repo.git" rev-parse -q --verify refs/pull/7/head)"
want "(j) volumes left" "" "$(cat "$t/pr/volumes")"
want "(j) ran" check.yaml "$(cat "$t/pr/jobs.txt")"
shown
echo act-toolcache > "$t/pr/volumes"
: > "$t/pr/busy"
round
want "(j) a volume in use exit" 1 "$got"
has "(j) a volume in use" "is still in use: nothing runs"
want "(j) a volume in use ran" "" "$(cat "$t/pr/jobs.txt")"
shown

# (k) What a cut round left of act's containers: a job's, and a service of one.
rm -f "$t/pr/busy"
: > "$t/pr/volumes"
left='a1 act-check-one-database
b2 act-check-one
c3 ownci-regcache-one
d4 by-hand'
printf '%s\n' "$left" > "$t/pr/containers"
round
want "(k) containers left" "c3 ownci-regcache-one d4 by-hand" "$(tr '\n' ' ' < "$t/pr/containers" | sed 's/ $//')"
want "(k) ran" check.yaml "$(cat "$t/pr/jobs.txt")"
shown
for p in "sh $here/run-workflow.sh other.yaml" "/usr/local/bin/ownci watch -logdir x"; do
  printf '%s\n' "$left" > "$t/pr/containers"
  printf '/sbin/init\n%s\n' "$p" > "$t/pr/procs"
  round
  want "(k) another round's containers ($p)" "$left" "$(cat "$t/pr/containers")"
  has "(k) another round ($p)" "a workflow of another round runs on this machine"
  shown
done
echo "/sbin/init" > "$t/pr/procs"
: > "$t/pr/stuck"
round
want "(k) a container that stays exit" 1 "$got"
has "(k) a container that stays" "the container a1 of an earlier round could not be removed: nothing runs"
want "(k) a container that stays ran" "" "$(cat "$t/pr/jobs.txt")"
rm -f "$t/pr/stuck"
shown

# (l) main and the head both change a.txt.
: > "$t/pr/containers"
g -C "$t/pr/tree" checkout -q --detach "$b"
echo other > "$t/pr/tree/a.txt"
g -C "$t/pr/tree" add a.txt
g -C "$t/pr/tree" commit -q -m conflict
g -C "$t/pr/tree" push -q "$t/pr/source.git" HEAD:main
rm -rf "$t/pr/ci/7"
round
want "(l) exit" 4 "$got"
has "(l) a conflict" "the head does not merge with main"
has "(l) the file" "conflicts: a.txt"
want "(l) ran" "" "$(cat "$t/pr/jobs.txt")"
want "(l) results" "" "$(find "$t/pr/ci/7" -name results.tsv)"
shown
sed 's#^OWNCI_REPO=.*#OWNCI_REPO=openova-io/openova#' "$t/pr/product.env" > "$t/pr/own.env"
cp "$t/pr/pull-7.json" "$t/pr/pull-7.kept"
sed 's#other/product#openova-io/openova#g' "$t/pr/pull-7.kept" > "$t/pr/pull-7.json"
round own.env
want "(l) this repository exit" 0 "$got"
has "(l) this repository" "no workflow runs, no status is written"
want "(l) this repository ran" "" "$(cat "$t/pr/jobs.txt")"
shown
# A head without a commit in common with main: git refuses the merge, no file conflicts.
g -C "$t/pr/tree" checkout -q --orphan alone
g -C "$t/pr/tree" commit -q -m alone
o="$(git -C "$t/pr/tree" rev-parse HEAD)"
g -C "$t/pr/tree" push -q "$t/pr/source.git" +HEAD:refs/pull/7/head
jq --arg h "$o" '.head.sha = $h' "$t/pr/pull-7.kept" > "$t/pr/pull-7.json"
round
want "(l) no common commit exit" 1 "$got"
has "(l) no common commit" "nothing ran: fatal: refusing to merge unrelated histories"
shown

rm -rf "$t"
if [ "$rc" = 0 ]; then echo "test-run-push: every case passed"; else echo "test-run-push: FAILED"; fi
exit "$rc"
