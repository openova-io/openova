#!/bin/sh
# run-pr.sh <pull request number> [workflow file ...]
#
# Runs the pull-request workflows of .github/workflows that apply to the head of one pull
# request of openova-io/openova, under act, on this machine, and writes the result of every
# job as a commit status on the head commit (context = the name GitHub gives the job's check).
# With workflow files after the number, only those of the selected ones run: the command a
# status of the runner's error names ("runner error, not the change's: ...; by hand: sh
# /opt/ownci/src/run-pr.sh <pr> <workflow>"), on the machine of the head once its run has
# ended; it writes those jobs again with their real result.
#
#   1. fetches every branch and the head into /var/lib/ci/repo.git and checks out the merge of
#      the head into the base (HEAD^1 = base, HEAD^2 = head), as GitHub's checkout of a pull
#      request does;
#   2. lists the changed paths (merge base to head) and selects the workflows (ownci select):
#      a pull_request trigger, its branch and type filters, its path filters, and no write
#      permission of any kind; not-run.txt names those that apply and are not run here;
#   3. writes the pull_request event from the pull request itself (the API's own object);
#   4. posts pending for every selected job, then runs the light workflows in job containers,
#      several at once, and the host workflows (host-jobs.txt) on the machine, one at a time;
#   5. keeps every log under /var/lib/ci/<pr>/<head sha>/ (the logs of the jobs, results.tsv)
#      and the checkout, event and selection of this run under .../run-<time>/.
# Two runs of the same head may overlap (for example the install of host-jobs.txt and a
# second run of a light workflow): each has its own run folder.
set -eu
here="$(cd "$(dirname "$0")" && pwd)"
. "$here/versions.env"
REPO="${OWNCI_REPO:-openova-io/openova}"
CI=/var/lib/ci
TOKEN_FILE=/root/.config/ownci/token
HEADER_FILE=/root/.config/ownci/auth.header
# Each light workflow runs on the machine with the most room for it (pick-light.sh): here, or
# on another machine of /etc/ownci/machines (light-remote.sh), so that no machine sits idle
# while a head's light workflows wait in the queue of another. Up to 10 at once per run.
PARALLEL="${OWNCI_PARALLEL:-10}"

pr="${1:?usage: run-pr.sh <pull request number> [workflow file ...]}"
shift
only="$*"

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
mkdir -p "$run"
# The pid of this run (poll.sh stops a run whose head was superseded, by its process group).
echo "$$" > "$work/run-pr.pid"
# .done tells poll.sh that this run ended (a run whose unit is gone without it was lost, for
# example in a reboot, and is queued again).
trap 'rm -rf "$tmp"; : > "$work/.done"; [ "$(cat "$work/run-pr.pid" 2> /dev/null)" != "$$" ] || rm -f "$work/run-pr.pid"' EXIT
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
base_sha="$(git -C "$src" rev-parse HEAD)"
# GitHub's own merge commit of the pull request (refs/pull/<n>/merge) is tested when it merges
# this head into main's head as the runner sees it. GitHub computes it again only when it gets
# round to it, not when main moves: 9517's was of a main 20 commits old at 16:05 UTC on
# 3 December, and its work-package scope check failed on a plan rule main had changed. So when
# its first parent is not main's head, the pull request is read once (a read can make GitHub
# compute it again) and the ref is looked at for up to 60 s; if it is still of another main, the
# runner merges the head into main's head itself (the tree GitHub would build), and only the
# workflows that fetch github.sha from GitHub (the install family, host-jobs.txt "install":
# conformance-local's decide step, "git fetch origin $BASE_SHA $MERGE_SHA", found no merge made
# here, "not our ref", 9503) keep GitHub's commit (GH_MERGE_SHA, run-workflow.sh).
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
if [ -n "$gh_merge" ] && [ "$gh_base" != "$main_sha" ]; then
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
ownci select -repo "$src" -changed "$run/changed.txt" -base-ref "$base_ref" -action synchronize \
  -host-jobs "$here/host-jobs.txt" -not-run "$here/not-run.txt" -all > "$run/selection-all.tsv"
# selection-head.tsv: the head's whole selection; selection.tsv: the workflows this run runs (all,
# or those named: a run started by hand, run-pr.sh <pr> <workflow>, or a held install). A
# context two workflows of the head share is combined from every part of the head's selection
# (ownci restate, watch).
awk -F'\t' '$1 == "run"' "$run/selection-all.tsv" > "$run/selection-head.tsv"
if [ -n "$only" ]; then
  : > "$run/selection.tsv"
  for wf in $only; do
    awk -F'\t' -v wf="$wf" '$2 == wf' "$run/selection-head.tsv" >> "$run/selection.tsv"
  done
else
  cp "$run/selection-head.tsv" "$run/selection.tsv"
fi
log "base $base_sha; $(wc -l < "$run/changed.txt") changed paths; $(cut -f2 "$run/selection.tsv" | sort -u | wc -l) workflows, $(wc -l < "$run/selection.tsv") jobs selected"
# Ruling 275 (batch mode): the install check (host-jobs.txt, third word "install") gates no
# single pull request; it is judged on main (run-main.sh). It runs on a pull request head only
# when /var/lib/ci/queue/install-prs lists the pull request (one number per line); elsewhere its
# jobs are written as skipped and not run.
if ! grep -q -x -F "$pr" /var/lib/ci/queue/install-prs 2> /dev/null; then
  for w in $(awk '$1 !~ /^#/ && $3 == "install" {print $1}' "$here/host-jobs.txt"); do
    awk -F'\t' -v w="$w" '$2 == w {print $5}' "$run/selection.tsv" | sort -u > "$run/install-skipped.txt"
    for s in selection.tsv selection-head.tsv; do
      awk -F'\t' -v w="$w" '$2 != w' "$run/$s" > "$run/$s.new" && mv "$run/$s.new" "$run/$s"
    done
    while read -r job; do
      [ -n "$job" ] || continue
      ownci status -repo "$REPO" -sha "$head_sha" -context "$job" -state success \
        -description "skipped: the install is judged on main (ruling 275), not on a pull request" || true
    done < "$run/install-skipped.txt"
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

# The head's earlier results of the workflows this run does not run (ownci earlier): a context
# they share with a workflow of this run is combined from them too, by the watchers (the file is
# in the run folder, which light-remote.sh copies) and by ownci restate. Every run of the head
# runs on this machine, and light-remote.sh brings each remote workflow's lines back here. No
# file (they could not be read): those parts are error of the runner, never success.
if ownci earlier -head "$work" -run "$run" -select "$run/selection.tsv" -head-select "$run/selection-head.tsv" > "$run/earlier.tsv.new"; then
  mv "$run/earlier.tsv.new" "$run/earlier.tsv"
else
  rm -f "$run/earlier.tsv.new"
  log "the head's earlier results could not be read: a context shared with a workflow this run does not run is written error"
fi

# 4. Pending for every job, then the runs. A post that failed never stops the run (fourth review
# of pull request 9653, B1: a failed pending post ended it before anything ran and before
# ci-gate's first post, and no workflow of the head ever ran): it is logged, every later post is
# still made, ci-gate last (post_end), and run-pr.sh exits 1 at its end (post_failed).
# post_pending posts pending for every job, then ci-gate's; returns 1 when a post failed.
post_pending() {
  pending_rc=0
  ownci queue -select "$run/selection.tsv" -logdir "$work" -sha "$head_sha" -repo "$REPO" || {
    pending_rc=1
    log "a pending status could not be posted: the run goes on; each job's watcher posts its status"
  }
  ownci status -repo "$REPO" -sha "$head_sha" -context ci-gate -state pending \
    -description "waits until every selected job of this head has ended ($(hostname))" || {
    pending_rc=1
    log "ci-gate's pending could not be posted: the run goes on; ci-gate is posted when the light workflows have ended"
  }
  return "$pending_rc"
}
post_failed=0
post_pending || post_failed=1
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

(
  n=0
  while read -r wf; do
    n=$((n + 1))
    log "host workflow $wf waits for the machine"
    sh "$here/run-workflow.sh" "$run" "$wf" host $((34600 + n)) > "$run/out-${wf%.y*ml}.txt" 2>&1 \
      || log "host workflow $wf failed"
    log "host workflow $wf ended"
  done < "$run/host-workflows.txt"
) &
host_pid=$!

# Each light workflow gets its own port for act's artifact server: 34700 + its number in this
# run, + 100 for every run of the machine that is running (the pid keeps runs apart).
base_port=$((34700 + ($$ % 50) * 100))
n=0
# shellcheck disable=SC2016 # the script of sh -c expands its own arguments
while read -r wf; do
  n=$((n + 1))
  printf '%s %s\n' "$wf" $((base_port + n))
done < "$run/light-workflows.txt" | xargs -r -P "$PARALLEL" -L 1 sh -c '
  run="$1"; here="$2"; wf="$3"; port="$4"
  printf "%s start %s\n" "$(date -u +%H:%M:%S)" "$wf"
  target="$(sh "$here/pick-light.sh" 2> /dev/null)"
  if [ -z "$target" ] || [ "$target" = "$(hostname)" ]; then
    set -- run-workflow.sh "$run" "$wf" light "$port"
  else
    set -- light-remote.sh "$run" "$wf" "$port" "$target"
  fi
  if sh "$here/$1" "$2" "$3" "$4" "${5:-}" > "$run/out-${wf%.y*ml}.txt" 2>&1; then r=ok; else r=failed; fi
  printf "%s end   %s %s\n" "$(date -u +%H:%M:%S)" "$wf" "$r"
' sh "$run" "$here" || true

# 5. ci-gate, from the light workflows alone (ruling 275: the install is judged on main after
# merges, it is no gate for a merge): success when every other status of the head but the
# install checks is success; its description names the install's state. Posted when the light
# workflows have ended, and again when the install has.
excl="$(awk 'NR == FNR { if ($1 !~ /^#/ && $3 == "install") inst[$1 " " $2] = 1; next }
  ($2 " " $3) in inst {print $5}' "$here/host-jobs.txt" FS='\t' "$run/selection-all.tsv" | sort -u | paste -s -d, -)"
# A context two workflows share (a job of the same name in each) is written once more from the
# run's results first: a part that ran on another machine was not known to the other's watcher.
# In a run of some of the head's workflows (started by hand), a part this run does not run is
# the head's earlier result of it (earlier.tsv).
# post_end posts the shared contexts (ownci restate), then ci-gate, after the light workflows and
# again after the host workflows. A failed post never keeps ci-gate from being posted (fourth
# review of pull request 9653, B1: one failed post of the last restate stopped the run before
# the post that ends ci-gate, and ci-gate stayed pending until a new head). Returns 1 when a
# post failed, after logging the command that posts it by hand.
post_end() {
  end_rc=0
  ownci restate -select "$run/selection.tsv" -head-select "$run/selection-head.tsv" -earlier "$run/earlier.tsv" -results "$run/results.tsv" -sha "$head_sha" -repo "$REPO" -pr "$pr" || {
    end_rc=1
    log "the shared contexts could not be posted; by hand: ownci restate -select $run/selection.tsv -head-select $run/selection-head.tsv -earlier $run/earlier.tsv -results $run/results.tsv -sha $head_sha -repo $REPO -pr $pr"
  }
  ownci gate -repo "$REPO" -sha "$head_sha" -exclude "$excl" || {
    end_rc=1
    log "ci-gate could not be posted; by hand: ownci gate -repo $REPO -sha $head_sha -exclude '$excl'"
  }
  return "$end_rc"
}
[ ! -e "$run/stopped" ] || exit 143
post_end || log "a post failed: the same statuses are posted again once the host workflows have ended"
wait "$host_pid" || true
[ ! -e "$run/stopped" ] || exit 143
post_end || post_failed=1

# 6. The results of this run's workflows.
log "results (workflow, context, state, seconds, log):"
# The latest try of each job (ownci results): a line of an earlier try is history.
ownci results -file "$run/results.tsv" || true
if ! ownci results -file "$run/results.tsv" -select "$run/selection-ran.tsv" -check > /dev/null 2>&1; then exit 1; fi
[ "$post_failed" = 0 ] || { log "a status could not be posted (the log above names it and the command that posts it by hand)"; exit 1; }
