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
#      several at once, and the host workflows (host-jobs.txt) on the machine, one at a time;
#   5. keeps every log under /var/lib/ci/<pr>/<head sha>/ (the logs of the jobs, results.tsv)
#      and the checkout, event and selection of this run under .../run-<time>/.
# A whole run of a head claims it across the machines before it posts anything (ownci claim): never two
# whole runs of one head at once. A run of named workflows (the install of host-jobs.txt held
# back, relight.sh) may overlap the whole run: each has its own run folder.
#
# Exit code: 0 when no job is red (or nothing was to be played: another run holds the head), 1 when a
# job is red (results.tsv says which) or the round could not be played, 2 for a call this machine does
# not take, 143 when it was stopped, and on another repository's machine (instance.sh) 4 when the head
# does not merge with its base: no job ran and there is no results.tsv, so the host that started the
# round writes the status error from it.
set -eu
here="$(cd "$(dirname "$0")" && pwd)"
. "$here/versions.env"
. "$here/instance.sh"
[ "${OWNCI_ROLE:-check}" = check ] || { echo "run-pr.sh: a publishing machine plays no pull request" >&2; exit 2; }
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

# gate: ci-gate, judged from the head's statuses at GitHub. Without a token here (OWNCI_OFFLINE)
# whoever reads this run's results judges it.
gate() {
  [ -z "$OWNCI_OFFLINE" ] || return 0
  ownci gate -repo "$REPO" -sha "$head_sha" -exclude "$excl" || log "ci-gate could not be posted"
}
log() { printf '%s run-pr %s: %s\n' "$(date -u +%H:%M:%S)" "$pr" "$*"; }

if [ -z "$OWNCI_OFFLINE" ] && [ ! -s "$HEADER_FILE" ]; then
  (umask 077 && printf 'Authorization: Bearer %s\n' "$(cat "$TOKEN_FILE")" > "$HEADER_FILE")
fi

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
    git -C "$CI/repo.git" remote add origin "$FETCH_URL"
  fi
  [ "$REPO" = "$PLATFORM_REPO" ] || git -C "$CI/repo.git" remote set-url origin "$FETCH_URL"
  git -C "$CI/repo.git" symbolic-ref HEAD "refs/heads/$base_ref"
  git -C "$CI/repo.git" fetch -q --prune origin '+refs/heads/*:refs/heads/*' "+refs/pull/$pr/head:refs/pull/$pr/head"
) 9> "$CI/repo.lock"
src="$run/src"
git clone -q "$CI/repo.git" "$src"
git -C "$src" remote set-url origin "$FETCH_URL"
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
elif [ "$REPO" != "$PLATFORM_REPO" ]; then
  # The host that started this round writes the statuses and sees only what the round says: a
  # conflict has an exit code of its own, a merge that failed for another reason is no conflict.
  conflicts="$(git -C "$src" diff --name-only --diff-filter=U)"
  rm -rf "$src"
  if [ -z "$conflicts" ]; then
    log "the merge of the head into $base_ref at $base_sha failed: nothing ran: $(tail -n 1 "$run/merge.log")"
    exit 1
  fi
  log "conflicts: $(printf '%s' "$conflicts" | tr '\n' ' ')"
  log "the head does not merge with $base_ref at $base_sha: no job ran"
  exit 4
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
  -host-jobs "$LISTS/host-jobs.txt" -not-run "$LISTS/not-run.txt" -all > "$run/selection-all.tsv"
if [ -n "$only" ]; then
  : > "$run/selection.tsv"
  for wf in $only; do
    awk -F'\t' -v wf="$wf" '$1 == "run" && $2 == wf' "$run/selection-all.tsv" >> "$run/selection.tsv"
  done
else
  awk -F'\t' '$1 == "run"' "$run/selection-all.tsv" > "$run/selection.tsv"
fi
log "base $base_sha; $(wc -l < "$run/changed.txt") changed paths; $(cut -f2 "$run/selection.tsv" | sort -u | wc -l) workflows, $(wc -l < "$run/selection.tsv") jobs selected"
# The install-after-merge rule (batch mode): the install check (host-jobs.txt, third word "install") gates no
# single pull request; it is judged on main (run-main.sh). It runs on a pull request head only
# when /var/lib/ci/queue/install-prs lists the pull request (one number per line); elsewhere its
# jobs are written as skipped and not run.
if ! grep -q -x -F "$pr" /var/lib/ci/queue/install-prs 2> /dev/null; then
  for w in $(awk '$1 !~ /^#/ && $3 == "install" {print $1}' "$LISTS/host-jobs.txt"); do
    awk -F'\t' -v w="$w" '$2 == w {print $5}' "$run/selection.tsv" | sort -u > "$run/install-skipped.txt"
    awk -F'\t' -v w="$w" '$2 != w' "$run/selection.tsv" > "$run/selection.tsv.new" && mv "$run/selection.tsv.new" "$run/selection.tsv"
    while read -r job; do
      [ -n "$job" ] || continue
      ownci status -dry="${OWNCI_DRY:-false}" -repo "$REPO" -sha "$head_sha" -context "$job" -state success \
        -description "skipped: the install is judged on main after merges, not on a pull request" || true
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

# Docker keeps a named volume from one run to the next, and act mounts one (act-toolcache, the tools
# a job's steps start) into every job: what a job of one pull request leaves there, a job of the next
# would run. On another repository's machine, which plays one pull request at a time, none outlives
# the round before. Nor does a container of act (act-*: a job, or a service of one): a round that
# was cut leaves them, and one in use holds its volume and its port. They are listed before the
# machine's processes are, so none of a round that starts now is among them; while a workflow of
# another round runs here (this one has started none yet), none is touched.
if [ "$REPO" != "$PLATFORM_REPO" ]; then
  left="$(docker ps -a --format '{{.ID}} {{.Names}}')" || { log "docker does not list its containers: nothing runs"; exit 1; }
  procs="$(ps -eo args=)" || { log "the machine does not list its processes: nothing runs"; exit 1; }
  if printf '%s\n' "$procs" | awk '{for (i = 1; i <= 3; i++) if ($i ~ /(^|\/)run-workflow\.sh$/) f = 1}
    $1 ~ /(^|\/)ownci$/ && $2 == "watch" {f = 1} END {exit !f}'; then
    log "a workflow of another round runs on this machine: its containers are not touched"
  else
    for c in $(printf '%s\n' "$left" | awk '$2 ~ /^act-/ {print $1}'); do
      docker rm -f -v "$c" > /dev/null 2>&1 || true
      # One that is gone by itself is as good as removed; one that stays is not.
      still="$(docker ps -a -q --no-trunc)" || { log "docker does not list its containers: nothing runs"; exit 1; }
      case "$still" in *"$c"*) log "the container $c of an earlier round could not be removed: nothing runs"; exit 1 ;; esac
      log "removed the container $c of an earlier round"
    done
  fi
  volumes="$(docker volume ls -q)" || { log "docker does not list its volumes: nothing runs"; exit 1; }
  for v in $volumes; do
    docker volume rm "$v" > /dev/null 2>&1 || { log "the volume $v of an earlier round is still in use: nothing runs"; exit 1; }
  done
fi

# 4. Pending for every job, then the runs.
ownci queue -dry="${OWNCI_DRY:-false}" -select "$run/selection.tsv" -logdir "$work" -sha "$head_sha" -repo "$REPO"
ownci status -dry="${OWNCI_DRY:-false}" -repo "$REPO" -sha "$head_sha" -context ci-gate -state pending \
  -description "waits until every selected job of this head has ended ($(hostname))"
awk -F'\t' '$4 == "host" {print $2}' "$run/selection.tsv" | sort -u > "$run/host-workflows.txt"
awk -F'\t' '$4 == "light" {print $2}' "$run/selection.tsv" | sort -u | grep -v -x -F -f "$run/host-workflows.txt" > "$run/light-workflows.txt" || true
# A "bind" workflow (host-jobs.txt) runs on the machine but is queued as a light one.
for w in $(awk '$1 !~ /^#/ && $3 == "bind" {print $1}' "$LISTS/host-jobs.txt"); do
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
      ownci status -dry="${OWNCI_DRY:-false}" -repo "$REPO" -sha "$head_sha" -context "$name" -state pending \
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
    code=0
    sh "$here/run-workflow.sh" "$run" "$wf" host $((34600 + n)) > "$run/out-${wf%.y*ml}.txt" 2>&1 || code=$?
    [ "$code" = 0 ] || log "host workflow $wf failed"
    ownci unrun -dry="${OWNCI_DRY:-false}" -run "$run" -workflow "$wf" -code "$code" -sha "$head_sha" -repo "$REPO" 2>&1 \
      || log "host workflow $wf ended without a result for every job"
    log "host workflow $wf ended"
  done < "$run/host-workflows.txt"
) &
host_pid=$!

# Each light workflow gets a number (the scripts' <port> argument): 34700 + its number in this
# run, + 100 per run. It is no longer the port of act's artifact server: ownci watch reserves
# that one from the kernel (a port picked here was taken before act bound it, 20 December).
base_port=$((34700 + ($$ % 50) * 100))
n=0
# shellcheck disable=SC2016 # the script of sh -c expands its own arguments
while read -r wf; do
  n=$((n + 1))
  printf '%s %s\n' "$wf" $((base_port + n))
done < "$run/light-workflows.txt" | xargs -r -P "$PARALLEL" -L 1 sh -c '
  run="$1"; here="$2"; repo="$3"; sha="$4"; wf="$5"; port="$6"
  printf "%s start %s\n" "$(date -u +%H:%M:%S)" "$wf"
  target="$(sh "$here/pick-light.sh" 2> /dev/null)"
  if [ -z "$target" ] || [ "$target" = "$(hostname)" ]; then
    set -- run-workflow.sh "$run" "$wf" light "$port"
  else
    set -- light-remote.sh "$run" "$wf" "$port" "$target"
  fi
  code=0
  sh "$here/$1" "$2" "$3" "$4" "${5:-}" > "$run/out-${wf%.y*ml}.txt" 2>&1 || code=$?
  r=ok
  [ "$code" = 0 ] || r=failed
  # Every job it was selected for has a final state now, or it is not ok (ownci/unrun.go).
  ownci unrun -dry="${OWNCI_DRY:-false}" -run "$run" -workflow "$wf" -code "$code" -sha "$sha" -repo "$repo" 2>&1 || r=failed
  printf "%s end   %s %s\n" "$(date -u +%H:%M:%S)" "$wf" "$r"
' sh "$run" "$here" "$REPO" "$head_sha" || true

# 5. ci-gate, from the light workflows alone (the install-after-merge rule: the install is judged on main after
# merges, it is no gate for a merge): success when every other status of the head but the
# install checks is success; its description names the install's state. Posted when the light
# workflows have ended, and again when the install has.
excl="$(awk 'NR == FNR { if ($1 !~ /^#/ && $3 == "install") inst[$1 " " $2] = 1; next }
  ($2 " " $3) in inst {print $5}' "$LISTS/host-jobs.txt" FS='\t' "$run/selection-all.tsv" | sort -u | paste -s -d, -)"
# A context two workflows share (a job of the same name in each) is written once more from the
# run's results first: a part that ran on another machine was not known to the other's watcher.
[ ! -e "$run/stopped" ] || exit 143
ownci restate -dry="${OWNCI_DRY:-false}" -select "$run/selection.tsv" -results "$run/results.tsv" -sha "$head_sha" -repo "$REPO" || log "the shared contexts could not be written"
gate
wait "$host_pid" || true
[ ! -e "$run/stopped" ] || exit 143
ownci restate -dry="${OWNCI_DRY:-false}" -select "$run/selection.tsv" -results "$run/results.tsv" -sha "$head_sha" -repo "$REPO" || log "the shared contexts could not be written"
gate

# 6. The results of this run's workflows.
log "results (workflow, context, state, seconds, log):"
# The latest try of each job (ownci results): a line of an earlier try is history.
ownci results -file "$run/results.tsv" || true
if ! ownci results -file "$run/results.tsv" -select "$run/selection-ran.tsv" -check > /dev/null 2>&1; then exit 1; fi
