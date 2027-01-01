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
#   (g) with OWNCI_PUSH_CUT=1 a green chain cuts one release of its batch, from the commit whose
#       images it built and not from what main merged since, and starts the release train of the
#       candidate; a failed or refused chain, a batch that ships nothing and a chain by hand cut
#       none; what a chain left unbuilt that failed, was refused or died (GitHub did not answer one
#       fetch) is judged and built before the next cut. A refused commit holds the cuts until the
#       newest to-rerun ran green.
#   (h) FND-715: a refused commit that starts no image build holds the cuts until a person has marked
#       it (`ownci push-judge -accept`); then the next batch is cut. One that starts a build cannot be
#       marked, a mark laid by hand changes nothing, and it holds until its build has run.
#   (i) the other rules of the cut: a push that is judged again, a record of the built images that is
#       missing, chains by hand, a batch of [skip ci] commits, a cut that failed, a first release; and
#       push/failing counts the chains one workflow stops in a row.
#   (j) the standing installation: a green release train names its candidate in push/staged, a failed
#       one does not; foundation-gate-standing.yaml runs only with the lock of the installation, by
#       hand only while the following is stopped, and beside a release chain without its lock and
#       without its release commits; no other workflow runs beside a chain.
# Needs git, jq, yq, flock and a POSIX shell; reaches no network and runs no workflow.
# Usage: OWNCI_BIN=<ownci> sh scripts/ci-runner/test-run-push.sh
set -u
here="$(cd "$(dirname "$0")" && pwd)"
: "${OWNCI_BIN:?an ownci built from scripts/ci-runner/ownci}"
unset OWNCI_PUSH_RETRIES OWNCI_PUSH_BEFORE OWNCI_PUSH_DRY OWNCI_PUSH_CUT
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
cp "$here/run-push.sh" "$here/versions.env" "$here/push-run.txt" "$t/runner/"
: > "$t/runner/host-jobs.txt"
: > "$t/runner/not-run.txt"
echo "# no job is dropped" > "$t/runner/job-drop-push.txt"
cat > "$t/runner/run-workflow.sh" << 'EOF'
run="$1"
wf="$2"
echo "$wf $(git -C "$run/src" rev-parse HEAD)" >> "$TEST_DIR/ran.txt"
mkdir -p "$run/dispatch"
if [ "$wf" = "$(cat "$TEST_DIR/breaks" 2> /dev/null)" ]; then exit 1; fi
if [ -e "$TEST_DIR/merges-$wf" ]; then sh "$TEST_DIR/merges-$wf"; fi
if [ "$wf" = cut-release-candidate.yaml ]; then
  jq -r '.inputs | to_entries | map(.key + "=" + .value) | join(" ")' "$run/event.json" >> "$TEST_DIR/cuts.txt"
  # What `gh workflow run` in the cut's step leaves (image/gh-dispatch.sh).
  printf '%s\n' workflow run release-train.yaml --ref main -f candidate_id=20270101T000000Z-1234567 > "$run/dispatch/1.args"
fi
[ "$wf" = check-release-owned-lines.yaml ] || exit 0
# Of the verdicts, those of the commits of this push, as the check gives them.
sed -n 's/^commit //p' "$run/range.log" > "$run/commits"
grep -F -f "$run/commits" "$TEST_DIR/verdicts.tsv" > "$run/dispatch/push-check.tsv"
grep -q -E "$(printf '\t')(refused|unanswered)$(printf '\t')" "$run/dispatch/push-check.tsv" || exit 0
exit "$(cat "$TEST_DIR/check-rc")"
EOF
cat > "$t/bin/curl" << 'EOF'
#!/bin/sh
echo '{"owner":{"login":"test"}}'
EOF
cat > "$t/bin/ownci" << 'EOF'
#!/bin/sh
[ "$1" = results ] && exit 0
[ "$1" = main-judge ] && exit 0 # what holds a cut: ownci/mainhold_test.go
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

# (g) The release of a batch, without a hand. auto <before> <head>: a chain of the poller.
cp "$here/../../.github/workflows/release-train.yaml" "$gh/.github/workflows/"
g -C "$gh" add -A
g -C "$gh" commit -q -m "the workflow of the release train"
g0="$(git -C "$gh" rev-parse HEAD)"
g -C "$gh" branch rc/20260101T000000Z-aaaaaaa "$g0"
echo "$g0" > "$ci/push/built-to" # poll.sh writes it before the first chain
built() { want "$1 built-to" "$2" "$(cat "$ci/push/built-to")"; }
auto() {
  : > "$t/cuts.txt"
  OWNCI_PUSH_CUT=1
  export OWNCI_PUSH_CUT
  poll "$1" "$2"
  unset OWNCI_PUSH_CUT
}
# released <name> <base>: the chain ended with one cut from the base and the train of its candidate.
released() {
  want "$1 exit" 0 "$got"
  want "$1 cuts" "base=$2 release=true" "$(cat "$t/cuts.txt")"
  want "$1 last" "cut-release-candidate.yaml release-train.yaml" "$(tail -n 2 "$t/ran.txt" | cut -d ' ' -f 1 | tr '\n' ' ' | sed 's/ $//')"
}
merge products/catalyst/bootstrap/api/g.go
g1="$last"
hand docs/ledger/TRACKER.md
g -C "$gh" commit -q --amend -m "docs(tracker): refresh [skip ci]"
g1t="$(git -C "$gh" rev-parse HEAD)"
# Main merges on while the images of the batch are built: that merge is not in the release.
cat > "$t/merges-catalyst-build.yaml" << EOF
rm "$t/merges-catalyst-build.yaml"
echo late >> "$gh/core/services/catalog/late.go"
git -C "$gh" add -A
git -C "$gh" -c user.name=test -c user.email=test@example.invalid -c commit.gpgsign=false commit -q -m "merged while the chain ran"
EOF
verdicts "$g1" pass "$g1t" pass
check 0
auto "$g0" "$g1"
released "(g) green" "$g1t"
built "(g) green" "$g1"
g -C "$gh" branch rc/20260102T000000Z-bbbbbbb "$g1t"
shown

# A failed image build cuts nothing, and the next green chain builds what it left, then cuts.
g2="$(git -C "$gh" rev-parse HEAD)"
echo services-build.yaml > "$t/breaks"
auto "$g1t" "$g2"
want "(g) failed exit" 1 "$got"
want "(g) failed cuts" "" "$(cat "$t/cuts.txt")"
built "(g) failed" "$g1"
shown
rm "$t/breaks"
merge products/catalyst/bootstrap/api/g3.go
g3="$last"
auto "$g2" "$g3"
released "(g) after a failure" "$g3"
want "(g) after a failure ran" "$(runs "$g3" check-release-owned-lines.yaml catalyst-build.yaml check-release-owned-lines.yaml catalyst-build.yaml services-build.yaml cut-release-candidate.yaml release-train.yaml)" "$(ran)"
built "(g) after a failure" "$g3"
g -C "$gh" branch rc/20260103T000000Z-ccccccc "$g3"
shown

# Nothing a Sovereign runs changed; a chain by hand; a refused commit.
merge docs/g.md
g4="$last"
auto "$g3" "$g4"
want "(g) documents exit and cuts" "0 " "$got $(cat "$t/cuts.txt")"
has "(g) documents" "nothing a Sovereign runs changed since rc/20260103T000000Z-ccccccc"
shown
merge products/catalyst/bootstrap/api/g5.go
g5="$last"
: > "$t/cuts.txt"
poll "$g4" "$g5"
want "(g) by hand exit and cuts" "0 " "$got $(cat "$t/cuts.txt")"
shown
hand products/catalyst/chart/g6.yaml
g6="$last"
verdicts "$g6" refused
check 1
auto "$g5" "$g6"
want "(g) refused exit and cuts" "1 " "$got $(cat "$t/cuts.txt")"
has "(g) refused" "no release is cut"
built "(g) refused" "$g5"
shown

# The next batch is green, but nobody has judged the refused commit under it: no release.
merge core/services/catalog/g7.go
g7="$last"
auto "$g6" "$g7"
want "(g) refused, then a green batch: exit and cuts" "1 " "$got $(cat "$t/cuts.txt")"
want "(g) refused, then a green batch ran" "$(runs "$g7" check-release-owned-lines.yaml services-build.yaml check-release-owned-lines.yaml services-build.yaml)" "$(ran)"
built "(g) refused, then a green batch" "$g5"
shown
# A person has judged it and runs the to-rerun of the newest chain.
rerun() {
  : > "$t/ran.txt"
  got=0
  env OWNCI_PUSH_CI="$ci" OWNCI_PUSH_LOCKED=1 sh -c "$(cat "$ci/push/$1/to-rerun")" > "$t/log" 2>&1 || got=$?
}
check 0
rerun "$g7"
want "(g) to-rerun exit and ran" "0 $(runs "$g7" catalyst-build.yaml)" "$got $(ran)"
built "(g) to-rerun" "$g7"
shown
merge core/services/catalog/g8.go
g8="$last"
verdicts "$g8" pass
auto "$g7" "$g8"
released "(g) after the to-rerun" "$g8"
g -C "$gh" branch rc/20260104T000000Z-ddddddd "$g8"
shown

# A to-rerun closes no gap when the chain that wrote it also failed to build something else.
hand products/catalyst/chart/g9.yaml
change core/services/catalog/g9.go
g9="$(git -C "$gh" rev-parse HEAD)"
verdicts "$g9" pass "$last" refused
check 1
echo services-build.yaml > "$t/breaks"
auto "$g8" "$g9"
rm "$t/breaks"
check 0
rerun "$g9"
want "(g) to-rerun of a failed chain exit and ran" "0 $(runs "$g9" catalyst-build.yaml)" "$got $(ran)"
built "(g) to-rerun of a failed chain" "$g8"
shown

merge core/services/catalog/h0.go
h0="$last"
verdicts "$h0" pass
auto "$g9" "$h0"
released "(g) after the failed chain" "$h0"
built "(g) after the failed chain" "$h0"
g -C "$gh" branch rc/20260105T000000Z-eeeeeee "$h0"
shown

# GitHub does not answer one fetch: the chain dies with no word and its image is not built. The
# next batch builds it before it cuts.
merge products/catalyst/bootstrap/api/h1.go
h1="$last"
cat > "$t/merges-check-release-owned-lines.yaml" << EOF
rm "$t/merges-check-release-owned-lines.yaml"
mv "$gh" "$gh.away"
EOF
verdicts "$h1" pass
auto "$h0" "$h1"
mv "$gh.away" "$gh"
[ "$got" != 0 ] || fail "(g) dead: the chain ended green"
want "(g) dead ran and cuts" "$(runs "$h1" check-release-owned-lines.yaml) " "$(ran) $(cat "$t/cuts.txt")"
shown
merge core/services/catalog/h2.go
h2="$last"
verdicts "$h2" pass
auto "$h1" "$h2"
released "(g) after a dead chain" "$h2"
want "(g) after a dead chain ran" "$(runs "$h2" check-release-owned-lines.yaml services-build.yaml check-release-owned-lines.yaml catalyst-build.yaml services-build.yaml cut-release-candidate.yaml release-train.yaml)" "$(ran)"
built "(g) after a dead chain" "$h2"
shown

# (h) A commit the check refuses and that starts no image build: a chart version typed by hand.
g -C "$gh" branch rc/20260106T000000Z-fffffff "$h2"
# accept <commit> <reason>: what a person runs. Its words go to the log, its exit to got.
accept() {
  got=0
  "$OWNCI_BIN" push-judge -ci "$ci" -accept "$1" -by "A Person" -reason "$2" > "$t/log" 2>&1 || got=$?
}
hand platform/stand-in/chart/Chart.yaml
p1="$last"
verdicts "$p1" refused
check 1
auto "$h2" "$p1"
want "(h) refused exit, cuts and ran" "1  $(runs "$p1" check-release-owned-lines.yaml)" "$got $(cat "$t/cuts.txt") $(ran)"
has "(h) refused" "ownci push-judge -accept $p1 -by"
gone "(h) refused" "$ci/push/$p1/to-rerun"
built "(h) refused" "$h2"
shown
merge core/services/catalog/p2.go
p2="$last"
verdicts "$p1" refused "$p2" pass
auto "$p1" "$p2"
want "(h) the batch after it: exit and cuts" "1 " "$got $(cat "$t/cuts.txt")"
want "(h) the batch after it ran" "$(runs "$p2" check-release-owned-lines.yaml services-build.yaml check-release-owned-lines.yaml services-build.yaml)" "$(ran)"
built "(h) the batch after it" "$h2"
shown
accept "$p1" ""
want "(h) a mark without a reason" 1 "$got"
accept "$p2" "nothing refused it"
want "(h) a mark of a commit that passed" 1 "$got"
accept "$p1" "the version is the published one"
want "(h) the mark" 0 "$got"
has "(h) the mark" "$p1 is marked as judged by A Person"
shown
accept "$p1" "once more"
want "(h) a second mark" 1 "$got"
has "(h) a second mark" "was judged already, by A Person"
shown
merge core/services/catalog/p3.go
p3="$last"
verdicts "$p1" refused "$p2" pass "$p3" pass
auto "$p2" "$p3"
released "(h) after the mark" "$p3"
want "(h) after the mark ran" "$(runs "$p3" check-release-owned-lines.yaml services-build.yaml check-release-owned-lines.yaml services-build.yaml cut-release-candidate.yaml release-train.yaml)" "$(ran)"
built "(h) after the mark" "$p3"
g -C "$gh" branch rc/20260107T000000Z-1111111 "$p3"
shown

# One that starts a build, beside one that is marked: it cannot be marked, a mark laid by hand
# changes nothing, and the next batch is held until its image is built.
hand platform/stand-in/chart/Chart.yaml
q0="$last"
hand products/catalyst/chart/q1.yaml
q1="$last"
verdicts "$q0" refused "$q1" refused
auto "$p3" "$q1"
want "(h) with an image exit and cuts" "1 " "$got $(cat "$t/cuts.txt")"
! grep -q -F -e "-accept $q1" "$t/log" || fail "(h) with an image: the log offers a mark"
shown
accept "$q0" "the version is the published one"
want "(h) the one beside it" 0 "$got"
accept "$q1" "looks good"
want "(h) a mark of a commit with an image" 1 "$got"
has "(h) a mark of a commit with an image" "$q1 starts catalyst-build.yaml"
gone "(h) a mark of a commit with an image" "$ci/push/refused/$q1.judged.json"
shown
sed 's/published/other/' "$ci/push/refused/$q0.judged.json" > "$ci/push/refused/$q1.judged.json"
merge core/services/catalog/q2.go
q2="$last"
verdicts "$q0" refused "$q1" refused "$q2" pass
auto "$q1" "$q2"
want "(h) a mark laid by hand exit and cuts" "1 " "$got $(cat "$t/cuts.txt")"
has "(h) a mark laid by hand" "the mark of $q1 does not count: the commit starts catalyst-build.yaml"
has "(h) a mark laid by hand" "WITHHELD: catalyst-build.yaml"
built "(h) a mark laid by hand" "$p3"
shown
rerun "$q2"
want "(h) its to-rerun exit and ran" "0 $(runs "$q2" catalyst-build.yaml)" "$got $(ran)"
built "(h) its to-rerun" "$q2"
shown

# The same with [skip ci]: the chain of that push runs no build at all, and still the commit is one
# that starts one.
hand core/services/catalog/q3.go
g -C "$gh" commit -q --amend -m "by hand [skip ci]"
q3="$(git -C "$gh" rev-parse HEAD)"
verdicts "$q3" refused
auto "$q2" "$q3"
want "(h) [skip ci] exit and ran" "1 $(runs "$q3" check-release-owned-lines.yaml)" "$got $(ran)"
accept "$q3" "it said skip"
want "(h) a mark of a [skip ci] commit with an image" 1 "$got"
has "(h) a mark of a [skip ci] commit with an image" "$q3 starts services-build.yaml"
shown
merge docs/q4.md
q4="$last"
verdicts "$q3" refused "$q4" pass
auto "$q3" "$q4"
want "(h) after [skip ci] exit and cuts" "1 " "$got $(cat "$t/cuts.txt")"
has "(h) after [skip ci]" "WITHHELD: services-build.yaml"
built "(h) after [skip ci]" "$q2"
rerun "$q4"
built "(h) after [skip ci] and its to-rerun" "$q4"
shown

# (i) A push GitHub could not answer for is judged again: no cut, and nothing says the rest is built.
merge products/catalyst/bootstrap/api/r1.go
r1="$last"
verdicts "$r1" unanswered
auto "$q4" "$r1"
want "(i) judged again exit and cuts" "1 " "$got $(cat "$t/cuts.txt")"
gone "(i) judged again" "$ci/push/$r1/rest-built"
built "(i) judged again" "$q4"
shown

# A failing build is counted chain by chain, in one line, until it is green; by then a chain by hand
# over a gap has cut nothing and moved nothing.
check 0
verdicts "$r1" pass
echo catalyst-build.yaml > "$t/breaks"
auto "$q4" "$r1"
want "(i) fails once" "1 $r1 catalyst-build.yaml" "$(cat "$ci/push/failing")"
! grep -q -F "chains in a row" "$t/log" || fail "(i) fails once: counted as again"
shown
merge docs/r2.md
r2="$last"
verdicts "$r1" pass "$r2" pass
auto "$r1" "$r2"
want "(i) fails twice" "2 $r1 catalyst-build.yaml" "$(cat "$ci/push/failing")"
has "(i) fails twice" "; it stopped 2 chains in a row, the first at $r1"
has "(i) fails twice" "STOPPED at the first failure: catalyst-build.yaml"
shown
rm "$t/breaks"
: > "$t/cuts.txt"
poll "$r1" "$r2"
want "(i) by hand over a gap exit and cuts" "0 " "$got $(cat "$t/cuts.txt")"
built "(i) by hand over a gap" "$q4"
want "(i) by hand over a gap: still failing" "2 $r1 catalyst-build.yaml" "$(cat "$ci/push/failing")"
shown
# A chain by hand that names workflows without being the to-rerun of its push closes no gap.
: > "$t/ran.txt"
OWNCI_PUSH_CI="$ci" OWNCI_PUSH_LOCKED=1 OWNCI_PUSH_BEFORE="$q4" sh "$t/runner/run-push.sh" "$r2" services-build.yaml > "$t/log" 2>&1 || fail "(i) one workflow by hand"
built "(i) one workflow by hand" "$q4"
shown

# A cut that failed: the batch is built, and the next batch is cut though it brings documents only.
# A batch of [skip ci] commits does not try it again.
echo cut-release-candidate.yaml > "$t/breaks"
merge docs/r3.md
r3="$last"
verdicts "$r1" pass "$r2" pass "$r3" pass
auto "$r2" "$r3"
want "(i) a failed cut exit and cuts" "1 " "$got $(cat "$t/cuts.txt")"
want "(i) a failed cut: the build is green, the cut fails" "1 cut-release-candidate.yaml" "$(cut -d ' ' -f 1,3 "$ci/push/failing")"
built "(i) a failed cut" "$r3"
shown
hand docs/ledger/TRACKER.md
g -C "$gh" commit -q --amend -m "docs(tracker): refresh [skip ci]"
r4="$(git -C "$gh" rev-parse HEAD)"
auto "$r3" "$r4"
want "(i) [skip ci] only exit and ran" "0 $(runs "$r4" check-release-owned-lines.yaml)" "$got $(ran)"
built "(i) [skip ci] only" "$r4"
shown
merge docs/r5.md
r5="$last"
auto "$r4" "$r5"
want "(i) a cut that fails again" "2 cut-release-candidate.yaml" "$(cut -d ' ' -f 1,3 "$ci/push/failing")"
has "(i) a cut that fails again" "; it stopped 2 chains in a row, the first at $r3"
shown
rm "$t/breaks"
merge docs/r6.md
r6="$last"
auto "$r5" "$r6"
released "(i) after a failed cut" "$r6"
gone "(i) after a failed cut" "$ci/push/failing"
g -C "$gh" branch rc/20260108T000000Z-2222222 "$r6"
shown

# A chain by hand of an older commit does not take the record of the built images back.
poll "$r2" "$r3"
want "(i) an older commit by hand" 0 "$got"
built "(i) an older commit by hand" "$r6"
shown

# What an earlier chain of the same push built counts no more once a later chain of it failed.
hand products/catalyst/chart/s1.yaml
change core/services/catalog/s1.go
s1="$(git -C "$gh" rev-parse HEAD)"
verdicts "$last" refused "$s1" pass
check 1
auto "$r6" "$s1"
want "(i) rest built" "$r6" "$(cat "$ci/push/$s1/rest-built")"
echo services-build.yaml > "$t/breaks"
auto "$r6" "$s1"
rm "$t/breaks"
check 0
rerun "$s1"
built "(i) the rest is built no more" "$r6"
shown

# No record of the built images: no cut, and the chain says why.
verdicts "$last" pass "$s1" pass
mv "$ci/push/built-to" "$t/built-to"
auto "$r6" "$s1"
want "(i) no record exit and cuts" "0 " "$got $(cat "$t/cuts.txt")"
has "(i) no record" "does not say which images are built"
gone "(i) no record" "$ci/push/built-to"
mv "$t/built-to" "$ci/push/built-to"
shown

# The first release: no candidate to compare with, so a batch of documents is cut too.
g -C "$gh" for-each-ref --format='delete %(refname)' 'refs/heads/rc/*' > "$t/refs"
g -C "$gh" update-ref --stdin < "$t/refs"
echo "$s1" > "$ci/push/built-to"
merge docs/t1.md
t1="$last"
verdicts "$t1" pass
auto "$s1" "$t1"
released "(i) the first release" "$t1"
shown

# (j) The standing installation. (g) staged the candidate of each of its green trains. sent <env> ...
# -- <dispatch>: a dispatch with that environment and without the chain lock of (g).
candidate=20270101T000000Z-1234567
standing=foundation-gate-standing.yaml
want "(j) staged" "$candidate" "$(sort -u "$ci/push/staged")"
sent() {
  : > "$t/ran.txt"
  got=0
  timeout 60 env OWNCI_PUSH_CI="$ci" "$@" > "$t/log" 2>&1 || got=$?
}
rp="$t/runner/run-push.sh"
rm "$ci/push/staged"
echo release-train.yaml > "$t/breaks"
sent sh "$rp" -dispatch release-train.yaml "candidate_id=$candidate"
rm "$t/breaks"
want "(j) a failed train: exit, ran" "1 release-train.yaml" "$got $(cut -d ' ' -f 1 "$t/ran.txt")"
gone "(j) a failed train" "$ci/push/staged"
sent sh "$rp" -dispatch release-train.yaml "candidate_id=$candidate"
want "(j) a green train: exit, staged" "0 $candidate" "$got $(cat "$ci/push/staged")"
shown

cp "$here/../../.github/workflows/$standing" "$gh/.github/workflows/"
g -C "$gh" add -A
g -C "$gh" commit -q -m "the workflow of the standing installation"
# by_hand <name> <exit> <ran>: the dispatch a person gives.
by_hand() {
  sent sh "$rp" -dispatch "$standing" "candidate_id=$candidate" env=stand step=update
  want "(j) by hand, $1: exit, ran" "$2 $3" "$got $(cut -d ' ' -f 1 "$t/ran.txt")"
}
by_hand "nobody follows" 0 "$standing"
for state in following updating held; do
  echo "{\"state\": \"$state\"}" > "$ci/standing/standing.json"
  by_hand "$state" 1 ""
  has "(j) by hand, $state" "ownci standing stop"
done
echo '{' > "$ci/standing/standing.json"
by_hand "a record that cannot be read" 1 ""
echo '{"state": "stopped"}' > "$ci/standing/standing.json"
by_hand stopped 0 "$standing"
exec 6>> "$ci/standing/lock"
flock -n 6
by_hand "another run holds the installation" 1 ""
has "(j) by hand, locked" "another run holds the standing installation"
shown

# As ownci standing follow starts it: it holds the lock (6), and a release chain holds its own (5).
echo '{"state": "updating"}' > "$ci/standing/standing.json"
exec 5>> "$ci/push.lock"
flock -n 5
cat > "$t/merges-$standing" << EOF
rm "$t/merges-$standing"
mkdir -p "$gh/products/catalyst/chart"
echo pin >> "$gh/products/catalyst/chart/beside.yaml"
git -C "$gh" add -A
git -C "$gh" -c user.name=test -c user.email=test@example.invalid -c commit.gpgsign=false commit -q -m "deploy: a pin of the release chain"
EOF
sent OWNCI_PUSH_BESIDE=1 OWNCI_STANDING_LOCKED=1 sh "$rp" -dispatch "$standing" "candidate_id=$candidate" env=stand step=gate
want "(j) beside a release chain: exit, ran" "0 $standing" "$got $(cut -d ' ' -f 1 "$t/ran.txt")"
sent OWNCI_PUSH_BESIDE=1 sh "$rp" -dispatch release-train.yaml "candidate_id=$candidate"
want "(j) another workflow beside a chain: exit, ran" "2 " "$got $(cat "$t/ran.txt")"
exec 5>&- 6>&-
shown

rm -rf "$t"
# Go's caches of the machine: a pull request's workflow gets them, a push never. Here because this job
# has Go and an ownci (test-ungated-trees.yaml).
sh "$here/test-go-cache.sh" || rc=1
if [ "$rc" = 0 ]; then echo "test-run-push: every case passed"; else echo "test-run-push: FAILED"; fi
exit "$rc"
