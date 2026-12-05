#!/bin/bash
# accept-clean-tree.sh - runs one acceptance command of a work package from the same state as every other one.
#
# Usage: bash scripts/accept-clean-tree.sh <command>      (run in the checkout whose commit HEAD is under test)
#
# scripts/plan.py accept runs each acceptance command of a package through this script. It adds a temporary
# git worktree of the commit HEAD (git worktree add --detach, as scripts/release-candidate.sh does), runs the
# command there with bash -euo pipefail, and removes the worktree when the command has ended: when it passed,
# when it failed, and when this script is stopped (TERM, INT, HUP; the command and every process it started
# are ended first). Its exit status is the command's; 3 when the worktree cannot be made; 128+N when stopped by
# signal N. A stop sent to the process group of plan.py (timeout(1), Ctrl-C, a runner that cancels the job)
# reaches this script; when only plan.py is ended, the command runs to its end and its worktree is removed then.
#
# Why: the commands of a package ran one after another in one tree, so a file one of them wrote changed what
# the next one did. A first `bash scripts/helm-dep.sh build <chart>` found no Chart.lock, so helm resolved the
# dependencies and wrote Chart.lock and charts/*.tgz (both ignored by Git); a second one then found the lock,
# and a build from a lock needs the repositories defined: "no repository definition for ..." (SEC-229 A2).
# Now no command sees what an earlier one wrote, ignored or not, and each builds what it needs.
#
# The worktree shares the objects and the refs of the checkout: origin/main, and the base and the head of a
# pull request, are known in it. The environment of the command is the caller's (PATH, HOME, RUNNER_TEMP);
# its standard input is /dev/null. The checkout it is run in is never written, and its uncommitted changes are
# not part of what is run. The worktree is made under TMPDIR (default /tmp); its hooks are not run.
set -u

if [ "$#" -ne 1 ]; then
  echo "usage: $0 <command>" >&2
  exit 2
fi
tmp="$(mktemp -d "${TMPDIR:-/tmp}/plan-accept-XXXXXX")" || exit 3
job=

cleanup() {
  if [ -n "$job" ]; then
    kill -KILL -- "-$job" 2>/dev/null
    wait "$job" 2>/dev/null
  fi
  if ! git worktree remove --force --force "$tmp/tree" >/dev/null 2>&1; then
    chmod -R u+w "$tmp" 2>/dev/null
    rm -rf "$tmp"
    git worktree prune >/dev/null 2>&1
  fi
  rm -rf "$tmp"
}
trap cleanup EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

if ! git -c core.hooksPath=/dev/null worktree add --quiet --detach "$tmp/tree" HEAD; then
  echo "accept-clean-tree: no worktree of HEAD could be made in $PWD" >&2
  exit 3
fi
# The command runs as a job of its own process group (set -m), so a stop ends what it started too.
set -m
(cd "$tmp/tree" && exec bash -euo pipefail -c "$1") < /dev/null &
job=$!
set +m
wait "$job"
code=$?
job=
exit "$code"
