#!/bin/sh
# deploy-runner.sh [<ref>]: puts the runner of main (or <ref>) on every machine of
# /etc/ownci/machines. Run on ci-runner-1, as root, after a runner change is merged.
#
# Layout on every machine: /opt/ownci/releases/<commit>/ holds src/ (scripts/ci-runner of that
# commit) and ownci (built and tested from it); /opt/ownci/current points at one release,
# /opt/ownci/src at current/src and /usr/local/bin/ownci at current/ownci. A machine is switched by
# one rename of current, so its scripts and its binary change together; a script or an ownci that
# runs keeps the copy it started with (the three newest releases are kept).
#
#   1. builds the release here (go vet, go test, go build) in a staging folder, the tests in the
#      repository's layout with the files they read (test-reads.txt; build_release);
#   2. stages it on every other machine over the private network (rsync to <release>.stage, then
#      a rename to <release>);
#   3. only when every machine has it, switches every machine (this one last).
# Exits 1 naming the machines when a stage or a switch fails; a failed stage switches none.
# /opt/ownci/deployed names the commit of each machine. A release chain that runs keeps its own
# run-push.sh, but the workflows it starts after the switch run the new release: deploy when no
# ownci-push-* unit runs, or check that chain's verdict after.
# A release builds with the deploy-runner.sh of the commit it deploys (git show <commit>:...),
# not the copy of the release that runs: an older copy archives scripts/ci-runner alone.
#
# deploy-runner.sh -stage <folder> [<ref>]: step 1 alone, in a new folder it makes under <folder>
# (see below); it refuses /, ., the home folder, /var/lib/ci, /opt/ownci and a checkout.
set -eu
ref="${1:-main}"
CI=/var/lib/ci
MACHINES=/etc/ownci/machines
S="ssh -i /root/.ssh/ownci_workers -o BatchMode=yes"

# build_release <git directory> <commit> <stage folder>: the release of the commit, built and
# tested in the stage folder (an absolute path), an EMPTY folder the caller made: it removes
# nothing there but what it made itself (tree.tar, tree/), and refuses a folder that is missing
# or not empty. The tests run in the repository's layout: the stage's tree/ holds
# scripts/ci-runner and the files of the repository its tests read, the list
# scripts/ci-runner/test-reads.txt of that commit (none for a commit without it); they read them
# as ../../../<path> from scripts/ci-runner/ownci, and a file the list does not name fails them
# (repoFile, hand_test.go). Then src/ (scripts/ci-runner) and ownci; the rest of tree/ goes.
build_release() {
  if [ ! -d "$3" ] || [ -n "$(ls -A "$3")" ]; then
    echo "deploy-runner: $3 is not an empty folder: a release is built only in an empty folder made for it" >&2
    return 1
  fi
  mkdir "$3/tree"
  reads="$(git -C "$1" show "$2:scripts/ci-runner/test-reads.txt" 2> /dev/null | awk '$1 !~ /^#/ && NF {print $1}')"
  # shellcheck disable=SC2086 # a list of paths
  git -C "$1" archive -o "$3/tree.tar" "$2" scripts/ci-runner $reads
  tar -x -C "$3/tree" -f "$3/tree.tar"
  rm -f "$3/tree.tar"
  (
    cd "$3/tree/scripts/ci-runner/ownci"
    go vet ./...
    go test -count=1 ./...
    CGO_ENABLED=0 go build -trimpath -o "$3/ownci" .
  )
  mv "$3/tree/scripts/ci-runner" "$3/src"
  rm -rf "$3/tree"
}

# stage_refused <folder: absolute, links resolved>: why the folder may not hold a stage (nothing
# when it may): the root folder, the folder this runs in, the home folder, the runner's state
# (/var/lib/ci: its token, key and queue), the runner's releases (/opt/ownci), and a folder that
# holds a .git (a checkout). OWNCI_STATE and OWNCI_OPT name the last two only in the tests.
stage_refused() {
  if stage_is "$1" /; then
    echo "it is the root folder"
  elif stage_is "$1" .; then
    echo "it is the folder this runs in"
  elif [ -n "${HOME:-}" ] && stage_is "$1" "$HOME"; then
    echo "it is the home folder ($HOME)"
  elif stage_is "$1" "${OWNCI_STATE:-$CI}"; then
    echo "it is the runner's state (${OWNCI_STATE:-$CI}: its token, key and queue)"
  elif stage_is "$1" "${OWNCI_OPT:-/opt/ownci}"; then
    echo "it is the runner's releases (${OWNCI_OPT:-/opt/ownci})"
  elif [ -e "$1/.git" ]; then
    echo "it holds a .git (a checkout)"
  fi
}

# stage_is <folder: absolute, links resolved> <other folder>: true when they are one folder.
stage_is() {
  [ "$1" = "$(cd "$2" 2> /dev/null && pwd -P || printf '%s' "$2")" ]
}

# deploy-runner.sh -stage <folder> [<ref>]: step 1 alone, the release's build and tests, of <ref>
# (main) of the git directory OWNCI_GIT (/var/lib/ci/repo.git): no fetch, no machine staged or
# switched. The deploy's own test step, run anywhere (a checkout's .git). It builds in a NEW
# folder it makes under <folder> (mktemp -d: <folder>/release.XXXXXX), made first when it is not
# there, and removes nothing else: a folder of stage_refused is refused before anything is written.
if [ "${1:-}" = -stage ]; then
  [ -n "${2:-}" ] || { echo "usage: deploy-runner.sh -stage <folder> [<ref>]" >&2; exit 2; }
  g="${OWNCI_GIT:-$CI/repo.git}"
  c="$(git -C "$g" rev-parse --verify "${3:-main}^{commit}")"
  if [ -e "$2" ] && [ ! -d "$2" ]; then
    echo "deploy-runner: -stage $2 is refused: it is not a folder" >&2
    exit 2
  fi
  if [ -d "$2" ]; then
    why="$(stage_refused "$(cd "$2" && pwd -P)")"
    if [ -n "$why" ]; then
      echo "deploy-runner: -stage $2 is refused: $why; name a folder of its own (the release is built in a new folder under it)" >&2
      exit 2
    fi
  fi
  mkdir -p "$2"
  st="$(mktemp -d "$(cd "$2" && pwd -P)/release.XXXXXX")"
  build_release "$g" "$c" "$st"
  echo "deploy-runner: built and tested in $st"
  exit 0
fi

(
  flock 9
  git -C "$CI/repo.git" fetch -q --prune origin '+refs/heads/*:refs/heads/*'
) 9> "$CI/repo.lock"
sha="$(git -C "$CI/repo.git" rev-parse --verify "$ref^{commit}")"
rel="/opt/ownci/releases/$sha"

# 1. The release, built and tested here.
mkdir -p /opt/ownci/releases
if [ ! -x "$rel/ownci" ]; then
  stage="$rel.stage"
  # The deploy's own folder of this release, left by an earlier deploy that failed.
  rm -rf "$stage"
  mkdir "$stage"
  build_release "$CI/repo.git" "$sha" "$stage"
  rm -rf "$rel"
  mv "$stage" "$rel"
fi

# The switch of one machine: current to the release by one rename; the first time, the folder
# /opt/ownci/src and the file /usr/local/bin/ownci of the older layout give way to the links.
switch='set -e
r="$1"
ln -sfn "$r" /opt/ownci/current.new
mv -T /opt/ownci/current.new /opt/ownci/current
if [ ! -L /opt/ownci/src ]; then
  rm -rf /opt/ownci/src.before-releases
  [ ! -e /opt/ownci/src ] || mv /opt/ownci/src /opt/ownci/src.before-releases
  ln -s /opt/ownci/current/src /opt/ownci/src
fi
if [ ! -L /usr/local/bin/ownci ]; then
  ln -sfn /opt/ownci/current/ownci /usr/local/bin/ownci.new
  mv -T /usr/local/bin/ownci.new /usr/local/bin/ownci
fi
echo "${r##*/}" > /opt/ownci/deployed
ls -1dt /opt/ownci/releases/*/ | tail -n +4 | while read -r old; do
  [ "${old%/}" = "$(readlink -f /opt/ownci/current)" ] || rm -rf "$old"
done'

# 2. Staged on every other machine.
me="$(hostname)"
awk -v me="$me" '$1 !~ /^#/ && NF >= 2 && $1 != me {print $1, $2}' "$MACHINES" > /tmp/deploy-runner.$$
trap 'rm -f /tmp/deploy-runner.$$' EXIT
failed=""
while read -r name addr; do
  if $S "root@$addr" "mkdir -p /opt/ownci/releases && rm -rf '$rel.stage'" < /dev/null &&
    rsync -a -e "$S" "$rel/" "root@$addr:$rel.stage/" < /dev/null &&
    $S "root@$addr" "[ -x '$rel/ownci' ] && rm -rf '$rel.stage' || { rm -rf '$rel' && mv '$rel.stage' '$rel'; }" < /dev/null; then
    echo "deploy-runner: $name ($addr) has the release $sha"
  else
    failed="$failed $name"
  fi
done < /tmp/deploy-runner.$$
if [ -n "$failed" ]; then
  echo "deploy-runner: the release $sha could not be staged on:$failed; no machine was switched" >&2
  exit 1
fi

# 3. Every machine switched, this one last.
while read -r name addr; do
  if $S "root@$addr" "sh -c '$switch' switch '$rel'" < /dev/null; then
    echo "deploy-runner: $name ($addr) runs $sha"
  else
    failed="$failed $name"
  fi
done < /tmp/deploy-runner.$$
if sh -c "$switch" switch "$rel"; then
  echo "deploy-runner: $me runs $sha ($(sha256sum "$rel/ownci" | cut -c1-12))"
else
  failed="$failed $me"
fi
if [ -n "$failed" ]; then
  echo "deploy-runner: the switch to $sha failed on:$failed" >&2
  exit 1
fi
