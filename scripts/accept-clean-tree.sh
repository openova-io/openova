#!/bin/bash
# accept-clean-tree.sh - runs one acceptance command of a work package from the same state as every other one.
#
# Usage: bash scripts/accept-clean-tree.sh <command>      (run in the checkout whose work is under test)
#
# scripts/plan.py accept runs each acceptance command of a package through this script. It adds a temporary
# git worktree (git worktree add --detach, as scripts/release-candidate.sh does) of the work of the checkout,
# runs the command there with bash -euo pipefail, and removes the worktree when the command has ended: when it
# passed, when it failed, and when this script is stopped (TERM, INT, HUP). On every exit the command and every
# process it started are ended first, so nothing it left running writes into a removed tree. Its exit status
# is the command's; 3 when the worktree cannot be made; 128+N when stopped by signal N. A stop sent to the
# process group of plan.py (timeout(1), Ctrl-C, a runner that cancels the job) reaches this script; when only
# plan.py is ended, the command runs to its end and its worktree is removed then.
#
# Why: the commands of a package ran one after another in one tree, so a file one of them wrote changed what
# the next one did. A first `bash scripts/helm-dep.sh build <chart>` found no Chart.lock, so helm resolved the
# dependencies and wrote Chart.lock and charts/*.tgz (both ignored by Git); a second one then found the lock,
# and a build from a lock needs the repositories defined: "no repository definition for ..." (SEC-229 A2).
# Now no command sees what an earlier one wrote, ignored or not, and each builds what it needs.
#
# The work of the checkout is HEAD with its uncommitted changes, tracked or untracked, and without the files
# Git ignores: what a commit of `git add -A` would hold, as a checkout of the pushed commit has it. An executor
# runs `plan.py accept --id` before the commit (docs/PROTOCOL.md 11.3 step 5), so HEAD alone is the branch
# point and holds none of the work. The tree is written from an index of its own (a copy of the checkout's)
# and, when it differs from HEAD's, made a commit whose parent is HEAD; a clean checkout, as in CI, runs HEAD
# itself. The commands are read from the plan of the same checkout, so they and the tree they run on agree.
#
# The worktree shares the objects and the refs of the checkout: origin/main, and the base and the head of a
# pull request, are known in it, and `git merge-base origin/main HEAD` there is the one of the checkout. The
# environment of the command is the caller's (PATH, HOME, RUNNER_TEMP); its standard input is /dev/null. An
# acceptance command never reads a terminal: one that prompts fails at once, it does not hang (a read of its
# standard input gets end of file, a read of the terminal, as a credential prompt or a pager does, gets EIO). The
# files, the index and the refs of the checkout are never written (the objects of the work are added to the
# shared object store). The worktree is made under TMPDIR (default /tmp); its hooks are not run.
set -u

if [ "$#" -ne 1 ]; then
  echo "usage: $0 <command>" >&2
  exit 2
fi
# One path for every command of one accept run: plan.py ($PPID) runs them one after another, so the folder
# $TMPDIR/plan-accept-<pid of plan.py> is made, used and removed by one command at a time; the path is reused, never
# what was in it. The Go build cache keys a package outside GOROOT on its folder (without -trimpath, which a test that
# finds its testdata through runtime.Caller cannot take), so a package of the work one command compiled is found in
# the cache by the next. When that folder exists (two runs under one parent at once, a folder a run of a reused pid
# left, one another user made), mkdir does not follow or reuse it and a fresh mktemp folder is used.
tmp="${TMPDIR:-/tmp}/plan-accept-$PPID"
if ! mkdir -m 700 "$tmp" 2>/dev/null; then
  tmp="$(mktemp -d "${TMPDIR:-/tmp}/plan-accept-XXXXXX")" || exit 3
fi
job=
admin=

# A stop that comes after the fork and before job=$! finds job empty: the cleanup then takes $!, which the fork has
# set already, because bash runs a trap only between commands. The other way, the trap set after job=$! with the
# signals blocked in between, is not open to a bash script: bash cannot block a signal, and one ignored with
# trap '' is dropped, not held, so that stop would be lost.
cleanup() {
  job="${job:-${!:-}}"
  if [ -n "$job" ]; then
    kill -KILL -- "-$job" 2>/dev/null
    wait "$job" 2>/dev/null
  fi
  if ! git worktree remove --force --force "$tmp/tree" >/dev/null 2>&1; then
    chmod -R u+w "$tmp" 2>/dev/null
    rm -rf "$tmp"
    # Only this run's own entry, never `git worktree prune`: another stale worktree of the checkout is not this run's.
    if ! git worktree remove --force --force "$tmp/tree" >/dev/null 2>&1 && [ -n "$admin" ] && [ -f "$admin/gitdir" ]; then
      rm -rf "$admin"
    fi
  fi
  rm -rf "$tmp"
}
trap cleanup EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

# work prints the commit of the work of the checkout: HEAD, or a commit of HEAD's tree with the changes.
work() {
  local head index tree
  head="$(git rev-parse --verify --quiet 'HEAD^{commit}')" || return 1
  index="$(git rev-parse --git-path index)" || return 1
  if [ -f "$index" ]; then
    cp "$index" "$tmp/index" || return 1
  else
    GIT_INDEX_FILE="$tmp/index" git read-tree "$head" || return 1
  fi
  GIT_INDEX_FILE="$tmp/index" git add -A -- ':/' || return 1
  tree="$(GIT_INDEX_FILE="$tmp/index" git write-tree)" || return 1
  if [ "$tree" = "$(git rev-parse "$head^{tree}")" ]; then
    echo "$head"
    return
  fi
  GIT_AUTHOR_NAME=accept-clean-tree GIT_AUTHOR_EMAIL=accept-clean-tree@example.invalid \
    GIT_COMMITTER_NAME=accept-clean-tree GIT_COMMITTER_EMAIL=accept-clean-tree@example.invalid \
    git commit-tree --no-gpg-sign -p "$head" -m "the uncommitted work of the checkout on $head" "$tree"
}

if ! commit="$(work)" || ! git -c core.hooksPath=/dev/null worktree add --quiet --detach "$tmp/tree" "$commit" \
  || ! admin="$(git -C "$tmp/tree" rev-parse --absolute-git-dir)"; then
  echo "accept-clean-tree: no worktree of HEAD and the work of the checkout could be made in $PWD" >&2
  exit 3
fi
# The command runs as a job of its own process group (set -m), so the cleanup ends what it started too. Its standard
# input is /dev/null, and SIGTTIN and SIGTTOU are ignored in it: on a terminal its group is not the foreground one,
# and a read of the terminal then fails with EIO at once instead of stopping the command.
set -m
(trap '' TTIN TTOU && cd "$tmp/tree" && exec bash -euo pipefail -c "$1") < /dev/null &
job=$!
set +m
wait "$job"
exit "$?"
