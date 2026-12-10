#!/bin/sh
# run-main.sh <workflow file> ... - runs workflows on the head of main as it is, posting no
# status: to tell a red job of a pull request from one that is red on main already.
#
# The checkout is origin/main itself (no merge; HEAD^1 is main's parent). The event is a
# pull_request whose head and base are main's head commit, built from OWNCI_EVENT_PR's pull
# request object (default 9493) with head.sha, base.sha, head.ref and base.ref replaced; the
# selection is that pull request's changed paths, so the same jobs are selected as on it. Every
# workflow named runs, whether its path filter matches or not. Logs under
# /var/lib/ci/main/<sha>/ (the job logs) and /var/lib/ci/main/<sha>/run-<time>-<pid>/.
#
# OWNCI_DISPATCH=<workflow file> [OWNCI_DISPATCH_JOB=<job id>] run-main.sh [name=value ...]: a
# start by hand of that one workflow (that one job) as a workflow_dispatch on main at its head,
# a check run (dispatch.sh); the checkout is the branch main at that commit; no status.
set -eu
here="$(cd "$(dirname "$0")" && pwd)"
REPO="${OWNCI_REPO:-openova-io/openova}"
CI=/var/lib/ci
HEADER_FILE=/root/.config/ownci/auth.header
api() { curl -fsS --retry 3 -H @"$HEADER_FILE" -H 'Accept: application/vnd.github+json' "https://api.github.com/$1"; }
[ "$#" -gt 0 ] || [ -n "${OWNCI_DISPATCH:-}" ] || { echo "usage: run-main.sh <workflow file> ... | OWNCI_DISPATCH=<workflow file> run-main.sh [name=value ...]"; exit 2; }

(
  flock 9
  git -C "$CI/repo.git" fetch -q --prune origin '+refs/heads/*:refs/heads/*'
) 9> "$CI/repo.lock"
sha="$(git -C "$CI/repo.git" rev-parse refs/heads/main)"
work="$CI/main/$sha"
run="$work/run-$(date -u +%Y%m%dT%H%M%SZ)-$$"
mkdir -p "$run"
git clone -q "$CI/repo.git" "$run/src"
git -C "$run/src" remote set-url origin "https://github.com/$REPO.git"
git -C "$run/src" checkout -q --detach "$sha"
pr="${OWNCI_EVENT_PR:-9493}"
api "repos/$REPO/pulls/$pr" > "$run/pr.json"
api "repos/$REPO" > "$run/repo.json"
api "repos/$REPO/pulls/$pr/files?per_page=100" | jq -r '.[].filename' > "$run/changed.txt"
{
  echo "REPO=$REPO"
  echo "PR=0"
  echo "HEAD_SHA=$sha"
  echo "BASE_SHA=$sha"
  echo "MERGE_SHA=$sha"
  echo "PR_AUTHOR=$(jq -r .user.login "$run/pr.json")"
} > "$run/head.env"
if [ -n "${OWNCI_DISPATCH:-}" ]; then
  git -C "$run/src" checkout -q -B main "$sha"
  echo "EVENT_REF=refs/heads/main" >> "$run/head.env"
  . "$here/dispatch.sh"
  echo "run-main: main at $sha; start by hand of $OWNCI_DISPATCH${OWNCI_DISPATCH_JOB:+ (job $OWNCI_DISPATCH_JOB)}; run folder $run"
  rc=0
  dispatch_run "$run" refs/heads/main "$(jq -r .user.login "$run/pr.json")" true "$@" || rc=$?
  exit "$rc"
fi
jq -n --slurpfile pr "$run/pr.json" --slurpfile repo "$run/repo.json" --arg sha "$sha" '{
  action: "synchronize", number: $pr[0].number, after: $sha,
  pull_request: ($pr[0] | .head.sha = $sha | .base.sha = $sha | .head.ref = "main" | .base.ref = "main"),
  repository: $repo[0], organization: {login: $repo[0].owner.login}, sender: $pr[0].user}' > "$run/event.json"
ownci select -repo "$run/src" -changed "$run/changed.txt" -base-ref main -action synchronize \
  -host-jobs "$here/host-jobs.txt" -any-paths "$(printf '%s,' "$@")" -all > "$run/selection-all.tsv"
: > "$run/selection.tsv"
for wf in "$@"; do
  # Every named workflow runs: ownci select applies no path filter to it (-any-paths).
  awk -F'\t' -v wf="$wf" '$2 == wf && $1 == "run"' "$run/selection-all.tsv" >> "$run/selection.tsv"
done
echo "run-main: main at $sha; $(wc -l < "$run/selection.tsv") jobs of $# workflows; run folder $run"
n=0
for wf in "$@"; do
  n=$((n + 1))
  mode="$(awk -F'\t' -v wf="$wf" '$2 == wf {print $4; exit}' "$run/selection.tsv")"
  OWNCI_DRY=true sh "$here/run-workflow.sh" "$run" "$wf" "${mode:-light}" $((34900 + n)) > "$run/out-${wf%.y*ml}.txt" 2>&1 || true
  echo "run-main: $wf ended"
done
ownci results -file "$run/results.tsv" 2> /dev/null || true
