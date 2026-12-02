#!/bin/sh
# run-pr.sh <pull request number> [workflow file ...]
#
# Runs the pull-request workflows of .github/workflows that apply to the head of one pull
# request of openova-io/openova, under act, on this machine, and writes the result of every
# job as a commit status on the head commit (context = the name GitHub gives the job's check).
# With workflow files after the number, only those of the selected ones run.
#
#   1. fetches main and the head into /var/lib/ci/repo.git and checks out the merge of the
#      head into main (HEAD^1 = main, HEAD^2 = the head), as GitHub's checkout of a pull request;
#   2. lists the changed paths (merge base to head) and selects the workflows (ownci select):
#      a pull_request trigger, its branch and type filters, its path filters, and no
#      permission to write contents or packages;
#   3. writes the pull_request event from the pull request itself (the API's own object);
#   4. posts pending for every selected job, then runs the light workflows in job containers,
#      several at once, and the host workflows (host-jobs.txt) on the machine, one at a time;
#   5. keeps every log under /var/lib/ci/<pr>/<head sha>/.
set -eu
here="$(cd "$(dirname "$0")" && pwd)"
. "$here/versions.env"
REPO="${OWNCI_REPO:-openova-io/openova}"
CI=/var/lib/ci
TOKEN_FILE=/root/.config/ownci/token
HEADER_FILE=/root/.config/ownci/auth.header
PARALLEL="${OWNCI_PARALLEL:-4}"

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
api "repos/$REPO/pulls/$pr" > "$tmp/pr.json"
state="$(jq -r .state "$tmp/pr.json")"
head_sha="$(jq -r .head.sha "$tmp/pr.json")"
head_repo="$(jq -r .head.repo.full_name "$tmp/pr.json")"
base_ref="$(jq -r .base.ref "$tmp/pr.json")"
author="$(jq -r .user.login "$tmp/pr.json")"
[ "$state" = open ] || { log "pull request is $state"; exit 1; }
# A head from another repository would run code of someone else with this machine's token.
[ "$head_repo" = "$REPO" ] || { log "head is in $head_repo, not $REPO: not run"; exit 1; }

work="$CI/$pr/$head_sha"
mkdir -p "$work"
cp "$tmp/pr.json" "$work/pr.json"
api "repos/$REPO" > "$work/repo.json"
log "head $head_sha ($(jq -r .head.ref "$work/pr.json")), base $base_ref, work $work"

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
rm -rf "$work/src"
git clone -q "$CI/repo.git" "$work/src"
git -C "$work/src" remote set-url origin "https://github.com/$REPO.git"
git -C "$work/src" fetch -q "$CI/repo.git" "refs/pull/$pr/head"
[ "$(git -C "$work/src" rev-parse FETCH_HEAD)" = "$head_sha" ] || { log "the mirror has another head than the API"; exit 1; }
git -C "$work/src" checkout -q --detach "origin/$base_ref"
base_sha="$(git -C "$work/src" rev-parse HEAD)"
if ! git -C "$work/src" -c user.name=ownci -c user.email=ownci@users.noreply.github.com \
  merge -q --no-ff -m "Merge $head_sha into $base_sha" "$head_sha" > "$work/merge.log" 2>&1; then
  log "the head does not merge into $base_ref"
  ownci status -repo "$REPO" -sha "$head_sha" -context ownci -state failure \
    -description "the head does not merge into $base_ref at ${base_sha%"${base_sha#????????????}"}: no workflow ran"
  exit 1
fi
merge_sha="$(git -C "$work/src" rev-parse HEAD)"
{
  echo "REPO=$REPO"
  echo "PR=$pr"
  echo "HEAD_SHA=$head_sha"
  echo "BASE_SHA=$base_sha"
  echo "MERGE_SHA=$merge_sha"
  echo "PR_AUTHOR=$author"
} > "$work/head.env"

# 2. Changed paths and the selection.
mb="$(git -C "$work/src" merge-base "$base_sha" "$head_sha")"
git -C "$work/src" diff --name-only --no-renames "$mb" "$head_sha" > "$work/changed.txt"
ownci select -repo "$work/src" -changed "$work/changed.txt" -base-ref "$base_ref" -action synchronize \
  -host-jobs "$here/host-jobs.txt" -not-run "$here/not-run.txt" -all > "$work/selection-all.tsv"
if [ -n "$only" ]; then
  : > "$work/selection.tsv"
  for wf in $only; do
    awk -F'\t' -v wf="$wf" '$1 == "run" && $2 == wf' "$work/selection-all.tsv" >> "$work/selection.tsv"
  done
else
  awk -F'\t' '$1 == "run"' "$work/selection-all.tsv" > "$work/selection.tsv"
fi
log "$(wc -l < "$work/changed.txt") changed paths; $(cut -f2 "$work/selection.tsv" | sort -u | wc -l) workflows, $(wc -l < "$work/selection.tsv") jobs selected"
if [ "${OWNCI_SELECT_ONLY:-}" = 1 ]; then
  cat "$work/selection.tsv"
  exit 0
fi

# 3. The event: the pull request as the API gives it; its base is the commit the merge was made on.
jq -n --slurpfile pr "$work/pr.json" --slurpfile repo "$work/repo.json" --arg base "$base_sha" '{
  action: "synchronize", number: $pr[0].number, after: $pr[0].head.sha,
  pull_request: ($pr[0] | .base.sha = $base), repository: $repo[0],
  organization: {login: $repo[0].owner.login}, sender: $pr[0].user}' > "$work/event.json"

# 4. Pending for every job, then the runs.
rm -rf "$work/state"
ownci queue -select "$work/selection.tsv" -logdir "$work" -sha "$head_sha" -repo "$REPO"
: > "$work/results.tsv"
awk -F'\t' '$4 == "host" {print $2}' "$work/selection.tsv" | sort -u > "$work/host-workflows.txt"
awk -F'\t' '$4 == "light" {print $2}' "$work/selection.tsv" | sort -u | grep -v -x -F -f "$work/host-workflows.txt" > "$work/light-workflows.txt" || true

(
  n=0
  while read -r wf; do
    n=$((n + 1))
    log "host workflow $wf waits for the machine"
    flock "$CI/host.lock" sh "$here/run-workflow.sh" "$work" "$wf" host $((34600 + n)) > "$work/run-${wf%.y*ml}.out" 2>&1 \
      || log "host workflow $wf failed"
    log "host workflow $wf ended"
  done < "$work/host-workflows.txt"
) &
host_pid=$!

n=0
# Each light workflow gets its own port for act's artifact server.
# shellcheck disable=SC2016 # the script of sh -c expands its own arguments
while read -r wf; do
  n=$((n + 1))
  printf '%s %s\n' "$wf" $((34700 + n))
done < "$work/light-workflows.txt" | xargs -P "$PARALLEL" -L 1 sh -c '
  work="$1"; here="$2"; wf="$3"; port="$4"
  printf "%s start %s\n" "$(date -u +%H:%M:%S)" "$wf"
  if sh "$here/run-workflow.sh" "$work" "$wf" light "$port" > "$work/run-${wf%.y*ml}.out" 2>&1; then r=ok; else r=failed; fi
  printf "%s end   %s %s\n" "$(date -u +%H:%M:%S)" "$wf" "$r"
' sh "$work" "$here" || true
wait "$host_pid" || true

# 5. The results.
log "results (workflow, context, state, seconds, log):"
sort "$work/results.tsv"
if grep -q -P '\tfailure\t' "$work/results.tsv"; then exit 1; fi
