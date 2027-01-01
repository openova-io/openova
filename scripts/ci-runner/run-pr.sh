#!/bin/sh
# run-pr.sh <pull request number> [workflow file ...]
#
# Runs the pull-request workflows of .github/workflows that apply to the head of one pull
# request of openova-io/openova, under act, on this machine, and writes the result of every
# job as a commit status on the head commit (context = the name GitHub gives the job's check).
# With workflow files after the number, only those of the selected ones run.
#
#   1. fetches every branch and the head into /var/lib/ci/repo.git and checks out the merge of
#      the head into the base (HEAD^1 = base, HEAD^2 = head), as GitHub's checkout of a pull
#      request does;
#   2. lists the changed paths (merge base to head) and selects the workflows (ownci select):
#      a pull_request trigger, its branch and type filters, its path filters, and no write
#      permission of any kind; not-run.txt names those that apply and are not run here;
#   3. writes the pull_request event from the pull request itself (the API's own object);
#   4. posts pending for every selected job, then runs the light workflows in job containers,
#      several at once, and the host workflows (host-jobs.txt) on a machine itself, one at a
#      time on each machine, each where it starts soonest (host-run.sh);
#   5. keeps every log under /var/lib/ci/<pr>/<head sha>/ (the logs of the jobs, results.tsv)
#      and the checkout, event and selection of this run under .../run-<time>/.
# A whole run of a head claims it across the machines before it posts anything (ownci claim): never two
# whole runs of one head at once. A run of named workflows (the install of host-jobs.txt held
# back, relight.sh) may overlap the whole run: each has its own run folder.
set -eu
here="$(cd "$(dirname "$0")" && pwd)"
. "$here/versions.env"
REPO="${OWNCI_REPO:-openova-io/openova}"
CI=/var/lib/ci
TOKEN_FILE=/root/.config/ownci/token
HEADER_FILE=/root/.config/ownci/auth.header
# Each light workflow runs on the first machine of /etc/ownci/machines that has room for it
# (light-run.sh): it waits in the common line of all machines, not in the queue of one, so that no
# machine sits idle while a head's light workflows wait for another. When that line is away, at
# most this many at once per run go to the machine with the lowest load at that moment.
PARALLEL="${OWNCI_PARALLEL:-10}"

pr="${1:?usage: run-pr.sh <pull request number> [workflow file ...]}"
shift
only="$*"
case "$pr" in
  *[!0-9]* | 0*)
    echo "run-pr: '$pr' is no number of a pull request"
    exit 2
    ;;
esac

log() { printf '%s run-pr %s: %s\n' "$(date -u +%H:%M:%S)" "$pr" "$*"; }

if [ ! -s "$HEADER_FILE" ]; then
  (umask 077 && printf 'Authorization: Bearer %s\n' "$(cat "$TOKEN_FILE")" > "$HEADER_FILE")
fi
api() { curl -fsS --retry 3 -H @"$HEADER_FILE" -H 'Accept: application/vnd.github+json' "https://api.github.com/$1"; }

mkdir -p "$CI"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
OWNCI_PRIORITY="${OWNCI_PRIORITY:-1.9999999999}"
export OWNCI_PRIORITY
api "repos/$REPO/pulls/$pr" > "$tmp/pr.json"
state="$(jq -r .state "$tmp/pr.json")"
head_sha="$(jq -r .head.sha "$tmp/pr.json")"
head_repo="$(jq -r .head.repo.full_name "$tmp/pr.json")"
base_ref="$(jq -r .base.ref "$tmp/pr.json")"
author="$(jq -r .user.login "$tmp/pr.json")"
[ "$state" = open ] || { log "pull request is $state"; exit 1; }
# poll.sh names the head it queued; a newer head is the next poll's.
if [ -n "${OWNCI_EXPECT_SHA:-}" ] && [ "$OWNCI_EXPECT_SHA" != "$head_sha" ]; then
  log "the head is now $head_sha, not $OWNCI_EXPECT_SHA: not run"
  exit 0
fi
# A head from another repository would run code of someone else with this machine's token.
[ "$head_repo" = "$REPO" ] || { log "head is in $head_repo, not $REPO: not run"; exit 1; }

work="$CI/$pr/$head_sha"
run="$work/run-$(date -u +%Y%m%dT%H%M%SZ)-$$"
# One run of a head at a time across the machines (ownci claim, on the first machine of
# /etc/ownci/machines): a start of the poll does not run while another run holds the head; any
# other start (by hand: a run again) ends the earlier run first. Two runs of fe62044d1e of 11011
# ran at once on 19 December (the poll's on ci-runner-1, one by hand on ci-runner-2). A run with
# workflow files named (the held install, relight.sh) completes the head's run and claims nothing.
if [ -z "$only" ]; then
  claim=rerun
  [ "${OWNCI_STARTED_BY:-}" != poll ] || claim=yield
  rc=0
  ownci claim -pr "$pr" -sha "$head_sha" -run "${run##*/}" -pid "$$" -mode "$claim" || rc=$?
  if [ "$rc" = 3 ]; then mkdir -p "$work" && : > "$work/.done"; log "another run holds the head: not run"; exit 0; fi
  [ "$rc" = 0 ] || { log "the head could not be claimed: not run (the poll queues it again)"; exit 1; }
fi
mkdir -p "$run"
# The pid of this run (poll.sh stops a run whose head was superseded, by its process group).
echo "$$" > "$work/run-pr.pid"
# .done tells poll.sh that this run ended (a run whose unit is gone without it was lost, for
# example in a reboot, and is queued again); the claim of the head goes (only this run's).
trap 'rm -rf "$tmp"; [ -n "$only" ] || ownci claim -pr "$pr" -sha "$head_sha" -run "${run##*/}" -pid "$$" -mode release || true; : > "$work/.done"; [ "$(cat "$work/run-pr.pid" 2> /dev/null)" != "$$" ] || rm -f "$work/run-pr.pid"' EXIT
trap 'log "stopped"; : > "$run/stopped"; exit 143' TERM INT
cp "$tmp/pr.json" "$run/pr.json"
api "repos/$REPO" > "$run/repo.json"
# The checkouts of runs of this head older than a day go; the logs stay.
find "$work" -mindepth 2 -maxdepth 2 -name src -path "$work/run-*" -mmin +1440 -exec rm -rf {} + 2> /dev/null || true

# 1. The mirror (every branch, as checkout with fetch-depth 0 has them) and the merge.
(
  flock 9
  if [ ! -d "$CI/repo.git" ]; then
    git init -q --bare "$CI/repo.git"
    git -C "$CI/repo.git" remote add origin "https://github.com/$REPO.git"
  fi
  git -C "$CI/repo.git" symbolic-ref HEAD "refs/heads/$base_ref"
  git -C "$CI/repo.git" fetch -q --prune origin '+refs/heads/*:refs/heads/*' "+refs/pull/$pr/head:refs/pull/$pr/head"
) 9> "$CI/repo.lock"
src="$run/src"
git clone -q "$CI/repo.git" "$src"
git -C "$src" remote set-url origin "https://github.com/$REPO.git"
git -C "$src" fetch -q "$CI/repo.git" "refs/pull/$pr/head"
[ "$(git -C "$src" rev-parse FETCH_HEAD)" = "$head_sha" ] || { log "the mirror has another head than the API"; exit 1; }
git -C "$src" checkout -q --detach "origin/$base_ref"
# OWNCI_ON, a second round the queue asked for (ownci merge): <commit of main>[+<head>...], the main
# this head will land on: main with the pull requests in front of it already merged. It is origin/main
# of this checkout, and the base of the event.
if [ -n "${OWNCI_ON:-}" ]; then
  git -C "$src" checkout -q --detach "${OWNCI_ON%%+*}"
  for h in $(printf '%s' "$OWNCI_ON" | tr '+' ' '); do
    [ "$h" != "${OWNCI_ON%%+*}" ] || continue
    git -C "$src" -c user.name=ownci -c user.email=ownci@users.noreply.github.com merge -q --no-ff -m "Merge $h" "$h" \
      > "$run/merge-front.log" 2>&1 || { log "$h, in front of this head, does not merge: not run"; exit 1; }
  done
  git -C "$src" update-ref "refs/remotes/origin/$base_ref" HEAD
fi
base_sha="$(git -C "$src" rev-parse HEAD)"
# GitHub's own merge commit of the pull request (refs/pull/<n>/merge) is tested when it merges
# this head into main's head as the runner sees it. GitHub computes it again only when it gets
# round to it, not when main moves: 9517's was of a main 20 commits old at 16:05 UTC on
# 3 December, and its work-package scope check failed on a plan rule main had changed. So when
# its first parent is not main's head, the pull request is read once (a read can make GitHub
# compute it again) and the ref is looked at for up to 60 s; if it is still of another main, the
# runner merges the head into main's head itself (the tree GitHub would build), and only the
# workflow that fetches github.sha from GitHub (conformance-local: its decide step, "git fetch
# origin $BASE_SHA $MERGE_SHA", found no merge made here, "not our ref", 9503) keeps GitHub's
# commit (GH_MERGE_SHA, run-workflow.sh).
main_sha="$base_sha"
read_gh_merge() {
  gh_merge=""
  gh_base=""
  git -C "$src" fetch -q origin "+refs/pull/$pr/merge:refs/remotes/pr-merge" 2> /dev/null || return 0
  m="$(git -C "$src" rev-parse refs/remotes/pr-merge)"
  p1="$(git -C "$src" rev-parse "$m^1" 2> /dev/null)" || return 0
  if [ "$(git -C "$src" rev-parse "$m^2" 2> /dev/null)" = "$head_sha" ] && [ -n "$p1" ] \
    && git -C "$src" merge-base --is-ancestor "$p1" "origin/$base_ref"; then
    gh_merge="$m"
    gh_base="$p1"
  fi
}
read_gh_merge
if [ -n "$gh_merge" ] && [ "$gh_base" != "$main_sha" ] && [ -z "${OWNCI_ON:-}" ]; then
  api "repos/$REPO/pulls/$pr" > /dev/null 2>&1 || true
  waited=0
  while [ "$waited" -lt 60 ] && [ "$gh_base" != "$main_sha" ]; do
    sleep 10
    waited=$((waited + 10))
    read_gh_merge
  done
fi
if [ -n "$gh_merge" ] && [ "$gh_base" = "$main_sha" ]; then
  git -C "$src" checkout -q --detach "$gh_merge"
  tested="GitHub's merge commit $gh_merge of $head_sha into main $main_sha"
  gh_merge=""
elif git -C "$src" -c user.name=ownci -c user.email=ownci@users.noreply.github.com \
  merge -q --no-ff -m "Merge $head_sha into $base_sha" "$head_sha" > "$run/merge.log" 2>&1; then
  tested="the runner's merge $(git -C "$src" rev-parse HEAD) of $head_sha into main $main_sha"
  if [ -n "$gh_merge" ]; then
    tested="$tested (GitHub's merge commit $gh_merge is of the older main $gh_base: the install family tests it)"
  else
    tested="$tested (GitHub has no merge commit of this head)"
  fi
else
  # GitHub runs no pull_request workflow on a head that conflicts with its base either: no
  # status is written; the next head (a rebase) gets its run.
  log "the head does not merge into $base_ref at $base_sha: no workflow runs, no status is written"
  rm -rf "$src"
  exit 0
fi
log "head $head_sha ($(jq -r .head.ref "$run/pr.json")), run $run; tests $tested"
{
  echo "REPO=$REPO"
  echo "PR=$pr"
  echo "HEAD_SHA=$head_sha"
  echo "BASE_SHA=$base_sha"
  echo "MERGE_SHA=$(git -C "$src" rev-parse HEAD)"
  echo "PR_AUTHOR=$author"
  if [ -n "$gh_merge" ]; then
    echo "GH_MERGE_SHA=$gh_merge"
    echo "GH_BASE_SHA=$gh_base"
  fi
} > "$run/head.env"

# 2. Changed paths and the selection.
mb="$(git -C "$src" merge-base "$base_sha" "$head_sha")"
git -C "$src" diff --name-only --no-renames "$mb" "$head_sha" > "$run/changed.txt"
# A list that is not whole ends the round red: a check that is missing there is one nobody waits for.
# It gets its name only once it is whole: the poll judges the head by the newest selection-all.tsv (ownci settle).
no_list() {
  log "the list of checks could not be made whole: no check runs"
  [ "${OWNCI_SELECT_ONLY:-}" = 1 ] || ownci status -repo "$REPO" -sha "$head_sha" -context ci-gate -state error \
    -description "the list of checks could not be made whole, so no check ran ($(hostname)): see the run's log, then run the head again" || true
  exit 1
}
ownci select -repo "$src" -changed "$run/changed.txt" -base-ref "$base_ref" -action synchronize \
  -host-jobs "$here/host-jobs.txt" -not-run "$here/not-run.txt" -all > "$run/selection-all.tsv.new" || no_list
mv "$run/selection-all.tsv.new" "$run/selection-all.tsv" || no_list
awk -F'\t' -v only=" $only " '$1 == "run" && (only == "  " || index(only, " " $2 " "))' "$run/selection-all.tsv" > "$run/selection.tsv.new" || no_list
mv "$run/selection.tsv.new" "$run/selection.tsv" || no_list
log "base $base_sha; $(wc -l < "$run/changed.txt") changed paths; $(cut -f2 "$run/selection.tsv" | sort -u | wc -l) workflows, $(wc -l < "$run/selection.tsv") jobs selected"
# The install-after-merge rule (batch mode): an install check (host-jobs.txt, third word "install")
# gates no single pull request; it is judged on main (run-main.sh -install). It runs on a pull
# request head when the pull request changes its own inputs (ownci installs, install-own.txt) or
# /var/lib/ci/queue/install-prs lists the pull request (one number per line): ci-gate judges it
# then. Elsewhere its whole workflow is skipped. ownci skip is the only line that takes a workflow
# out of the selection: it records it, and ci-gate waits for every other job (ownci/skip.go).
ownci installs -host-jobs "$here/host-jobs.txt" -changed "$run/changed.txt" > "$run/install-own.txt"
if ! grep -q -x -F "$pr" /var/lib/ci/queue/install-prs 2> /dev/null; then
  for w in $(awk '$1 !~ /^#/ && $3 == "install" {print $1}' "$here/host-jobs.txt"); do
    if grep -q -x -F "$w" "$run/install-own.txt"; then
      log "install check $w runs: this pull request changes its own inputs"
      continue
    fi
    ownci skip -run "$run" -workflow "$w" > "$tmp/skipped"
    while read -r job; do
      [ -n "$job" ] || continue
      ownci status -repo "$REPO" -sha "$head_sha" -context "$job" -state success \
        -description "skipped: the install is judged on main after merges, not on a pull request" || true
    done < "$tmp/skipped"
  done
fi
if [ "${OWNCI_SELECT_ONLY:-}" = 1 ]; then
  cat "$run/selection.tsv"
  exit 0
fi

# 3. The event: the pull request as the API gives it; its base is the commit the merge was made on.
jq -n --slurpfile pr "$run/pr.json" --slurpfile repo "$run/repo.json" --arg base "$base_sha" '{
  action: "synchronize", number: $pr[0].number, after: $pr[0].head.sha,
  pull_request: ($pr[0] | .base.sha = $base), repository: $repo[0],
  organization: {login: $repo[0].owner.login}, sender: $pr[0].user}' > "$run/event.json"

# 4. Pending for every job, then the runs.
ownci queue -select "$run/selection.tsv" -logdir "$work" -sha "$head_sha" -repo "$REPO"
ownci status -repo "$REPO" -sha "$head_sha" -context ci-gate -state pending \
  -description "waits until every selected job of this head has ended ($(hostname))"
awk -F'\t' '$4 == "host" {print $2}' "$run/selection.tsv" | sort -u > "$run/host-workflows.txt"
awk -F'\t' '$4 == "light" {print $2}' "$run/selection.tsv" | sort -u | grep -v -x -F -f "$run/host-workflows.txt" > "$run/light-workflows.txt" || true
# A "bind" workflow (host-jobs.txt) runs on the machine but is queued as a light one.
for w in $(awk '$1 !~ /^#/ && $3 == "bind" {print $1}' "$here/host-jobs.txt"); do
  if grep -q -x -F "$w" "$run/host-workflows.txt"; then
    grep -v -x -F "$w" "$run/host-workflows.txt" > "$tmp/host-workflows" || true
    cat "$tmp/host-workflows" > "$run/host-workflows.txt"
    echo "$w" >> "$run/light-workflows.txt"
  fi
done
# The install hold (/var/lib/ci/queue/host.hold, run-workflow.sh): when it does not name this
# pull request, its host workflows do not wait in this run; their statuses stay pending with the
# reason, the head is marked, and poll.sh starts them in a run of their own once the hold lifts.
hold=/var/lib/ci/queue/host.hold
if [ -s "$run/host-workflows.txt" ] && [ -f "$hold" ] && ! grep -q -x -F "$pr" "$hold"; then
  cp "$run/host-workflows.txt" "$work/.install-held"
  while read -r wf; do
    awk -F'\t' -v wf="$wf" '$2 == wf {print $5}' "$run/selection.tsv" | while read -r name; do
      ownci status -repo "$REPO" -sha "$head_sha" -context "$name" -state pending \
        -description "held: the installs wait until main can install again; this one runs then ($(hostname))"
    done
  done < "$run/host-workflows.txt"
  log "installs held: $(tr '\n' ' ' < "$run/host-workflows.txt")"
  cp "$run/host-workflows.txt" "$run/held.txt"
  : > "$run/host-workflows.txt"
fi
# The jobs this run judges: its selection without the held installs (ownci results -check).
touch "$run/held.txt"
awk -F'\t' -v held=" $(tr '\n' ' ' < "$run/held.txt")" 'index(held, " " $2 " ") == 0' "$run/selection.tsv" > "$run/selection-ran.tsv"

# The host workflows of the head, all at once: each waits in the queue of the machine where it
# starts soonest (host-run.sh), so one does not wait for the end of the one before it while
# another machine is free. They share the time from which they wait (OWNCI_HOST_SINCE).
(
  OWNCI_HOST_SINCE="$(date +%s)"
  export OWNCI_HOST_SINCE
  n=0
  while read -r wf; do
    n=$((n + 1))
    (
      log "host workflow $wf waits for a machine"
      code=0
      sh "$here/host-run.sh" "$run" "$wf" $((34600 + n)) > "$run/out-${wf%.y*ml}.txt" 2>&1 < /dev/null || code=$?
      case "$code" in 0) ;; 143) log "host workflow $wf was stopped" ;; *) log "host workflow $wf failed" ;; esac
      ownci unrun -run "$run" -workflow "$wf" -code "$code" -sha "$head_sha" -repo "$REPO" 2>&1 < /dev/null \
        || log "host workflow $wf ended without a result for every job"
      log "host workflow $wf ended"
    ) &
  done < "$run/host-workflows.txt"
  wait
) &
host_pid=$!

# Each light workflow gets a number (the scripts' <port> argument): 34700 + its number in this
# run, + 100 per run. It is no longer the port of act's artifact server: ownci watch reserves
# that one from the kernel (a port picked here was taken before act bound it, 20 December).
base_port=$((34700 + ($$ % 50) * 100))
# The longest first: a long one that starts late is what a round waits for at its end (by name, the longest
# check ended last in 35 of 47 rounds, 30 December). The length is the run time of the workflow's last green
# run in a round of this machine (light-run.sh); one without any goes before all. The new list counts only
# when it is whole: a full disk takes no workflow out of the round.
awk -v f="$CI/queue/lengths" 'BEGIN {while ((getline l < f) > 0) {split(l, a, " "); s[a[1]] = a[2]}}
  {printf "%d\t%s\n", ($1 in s) ? s[$1] : 999999, $1}' "$run/light-workflows.txt" | sort -k1,1nr -k2,2 | cut -f2 > "$run/light-workflows.new"
[ "$(wc -l < "$run/light-workflows.new")" -ne "$(wc -l < "$run/light-workflows.txt")" ] || mv "$run/light-workflows.new" "$run/light-workflows.txt"
n=0
# shellcheck disable=SC2016 # the script of sh -c expands its own arguments
while read -r wf; do
  n=$((n + 1))
  printf '%s %s\n' "$wf" $((base_port + n))
done < "$run/light-workflows.txt" | OWNCI_PARALLEL="$PARALLEL" xargs -r -P 0 -L 1 sh -c '
  run="$1"; here="$2"; repo="$3"; sha="$4"; wf="$5"; port="$6"
  printf "%s waits %s\n" "$(date -u +%H:%M:%S)" "$wf"
  code=0
  sh "$here/light-run.sh" "$run" "$wf" "$port" > "$run/out-${wf%.y*ml}.txt" 2>&1 || code=$?
  r=ok
  [ "$code" = 0 ] || r=failed
  # Every job it was selected for has a final state now, or it is not ok (ownci/unrun.go).
  ownci unrun -run "$run" -workflow "$wf" -code "$code" -sha "$sha" -repo "$repo" 2>&1 || r=failed
  [ "$code" != 143 ] || r=stopped
  printf "%s end   %s %s\n" "$(date -u +%H:%M:%S)" "$wf" "$r"
' sh "$run" "$here" "$REPO" "$head_sha" || true

# 5. ci-gate: success when every job selected for the head (selection-all.tsv, also in a run of named
# workflows) has ended green, by its status and by the results on this machine; a job without either is
# pending (ownci/gateround.go). Only a workflow that a run of the head recorded as skipped (ownci skip,
# above) is not judged; the description names it. Posted when the light workflows have ended, and again
# when the host workflows have.
# A context two workflows share (a job of the same name in each) is written once more from the
# run's results first: a part that ran on another machine was not known to the other's watcher.
[ ! -e "$run/stopped" ] || exit 143
ownci restate -select "$run/selection.tsv" -results "$run/results.tsv" -sha "$head_sha" -repo "$REPO" || log "the shared contexts could not be written"
ownci gate -repo "$REPO" -sha "$head_sha" -select "$run/selection-all.tsv" || log "ci-gate could not be posted"
wait "$host_pid" || true
[ ! -e "$run/stopped" ] || exit 143
ownci restate -select "$run/selection.tsv" -results "$run/results.tsv" -sha "$head_sha" -repo "$REPO" || log "the shared contexts could not be written"
ownci gate -repo "$REPO" -sha "$head_sha" -select "$run/selection-all.tsv" || log "ci-gate could not be posted"
# What the round proved, and of which main, goes to the queue that merges (ownci tested, ownci merge):
# a green head merges now, or gets its second round. A record that does not arrive is no fault of the
# round: the head then waits for a run again.
ownci tested -sha "$head_sha" -base "${OWNCI_ON:-$base_sha}" -select "$run/selection.tsv" -results "$run/results.tsv" \
  || log "what this round tested could not be recorded: the queue does not merge this head"

# 6. The results of this run's workflows.
log "results (workflow, context, state, seconds, log):"
# The latest try of each job (ownci results): a line of an earlier try is history.
ownci results -file "$run/results.tsv" || true
if ! ownci results -file "$run/results.tsv" -select "$run/selection-ran.tsv" -check > /dev/null 2>&1; then exit 1; fi
