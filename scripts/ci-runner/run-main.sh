#!/bin/sh
# run-main.sh <workflow file> ... - runs workflows on the head of main as it is, posting no
# status: to tell a red job of a pull request from one that is red on main already.
# run-main.sh -install - runs every install check of host-jobs.txt (ownci installs) so: the
# install-after-merge rule judges them on main after merges. The exit is 1 when a job of a
# workflow it ran did not pass, or when a workflow it was given selected no job (renamed, misspelled,
# without a pull_request trigger): the others still run.
# run-main.sh -commit <commit of main> <workflow file> ... - the same on that commit: poll.sh starts
# the long tests of main-tests.txt so (ownci main-judge), with
#   OWNCI_MAIN_RECORD  a file the run folder is written to, where ownci main-judge reads the results;
#   OWNCI_MAIN_PLACE=1 a host workflow runs on the machine where it starts soonest (host-run.sh).
#
# The checkout is that commit itself (no merge; HEAD^1 is its parent). The event is a
# pull_request whose head and base are that commit, built from OWNCI_EVENT_PR's pull
# request object (default 9493) with head.sha, base.sha, head.ref and base.ref replaced; the
# selection is that pull request's changed paths, so the same jobs are selected as on it. Every
# workflow named runs, whether its path filter matches or not. Logs under
# /var/lib/ci/main/<sha>/ (the job logs) and /var/lib/ci/main/<sha>/run-<time>-<pid>/.
set -eu
here="$(cd "$(dirname "$0")" && pwd)"
REPO="${OWNCI_REPO:-openova-io/openova}"
CI=/var/lib/ci
HEADER_FILE=/root/.config/ownci/auth.header
api() { curl -fsS --retry 3 -H @"$HEADER_FILE" -H 'Accept: application/vnd.github+json' "https://api.github.com/$1"; }
want=refs/heads/main
if [ "${1:-}" = -commit ] && [ "$#" -gt 2 ]; then
  want="$2"
  shift 2
fi
if [ "$*" = -install ]; then
  # shellcheck disable=SC2046 # one workflow file name per line, no blanks in a name
  set -- $(ownci installs -host-jobs "$here/host-jobs.txt")
fi
[ "$#" -gt 0 ] || { echo "usage: run-main.sh -install | [-commit <commit of main>] <workflow file> ..."; exit 2; }

(
  flock 9
  git -C "$CI/repo.git" fetch -q --prune origin '+refs/heads/*:refs/heads/*'
) 9> "$CI/repo.lock"
sha="$(git -C "$CI/repo.git" rev-parse --verify "$want^{commit}")"
git -C "$CI/repo.git" merge-base --is-ancestor "$sha" refs/heads/main || { echo "run-main: $sha is not on main"; exit 1; }
work="$CI/main/$sha"
run="$work/run-$(date -u +%Y%m%dT%H%M%SZ)-$$"
mkdir -p "$run"
[ -z "${OWNCI_MAIN_RECORD:-}" ] || echo "$run" > "$OWNCI_MAIN_RECORD"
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
none=""
for wf in "$@"; do
  n=$((n + 1))
  if ! awk -F'\t' -v wf="$wf" '$2 == wf {f = 1} END {exit !f}' "$run/selection.tsv"; then
    none="$none $wf"
    continue
  fi
  mode="$(awk -F'\t' -v wf="$wf" '$2 == wf {print $4; exit}' "$run/selection.tsv")"
  if [ "$mode" = host ] && [ "${OWNCI_MAIN_PLACE:-}" = 1 ]; then
    OWNCI_DRY=true sh "$here/host-run.sh" "$run" "$wf" $((34900 + n)) > "$run/out-${wf%.y*ml}.txt" 2>&1 || true
  else
    OWNCI_DRY=true sh "$here/run-workflow.sh" "$run" "$wf" "${mode:-light}" $((34900 + n)) > "$run/out-${wf%.y*ml}.txt" 2>&1 || true
  fi
  echo "run-main: $wf ended"
done
ownci results -file "$run/results.tsv" 2> /dev/null || true
bad=0
ownci results -file "$run/results.tsv" -select "$run/selection.tsv" -check > /dev/null 2>&1 || bad=1
for wf in $none; do
  echo "run-main: $wf did not run: no job of it was selected"
  bad=1
done
exit "$bad"
