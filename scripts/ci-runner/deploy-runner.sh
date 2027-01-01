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
#   1. builds the release here (go vet, go test, go build) in a staging folder;
#   2. stages it on every other machine over the private network (rsync to <release>.stage, then
#      a rename to <release>);
#   3. only when every machine has it, switches every machine (this one last).
# Exits 1 naming the machines when a stage or a switch fails; a failed stage switches none.
# /opt/ownci/deployed names the commit of each machine. A release chain that runs keeps its own
# run-push.sh, but the workflows it starts after the switch run the new release: deploy when no
# ownci-push-* and no ownci-standing unit runs, or check that chain's verdict after.
#
# deploy-runner.sh --build <git dir> <ref> <folder>: step 1 alone, into <folder> (which must not
# exist), from the commit <ref> of the repository <git dir>; nothing else is read or changed. The
# pull-request check "ownci built and tested as deploy-runner.sh does" (test-ungated-trees.yaml)
# runs it, so a test of the tool that reads past scripts/ci-runner (the repository around it) or
# the machine fails there and not here.
set -eu

# build <git dir> <commit> <folder>: <folder>/src is scripts/ci-runner of <commit> and nothing
# else of the repository (from src/ownci, ../../.. is the folder above <folder>); ownci is vetted,
# tested and built in src/ownci, into <folder>/ownci.
build() {
  mkdir -p "$3"
  git -C "$1" archive "$2" scripts/ci-runner | tar -x -C "$3"
  mv "$3/scripts/ci-runner" "$3/src"
  rmdir "$3/scripts"
  (
    cd "$3/src/ownci"
    go vet ./...
    go test -count=1 ./...
    CGO_ENABLED=0 go build -trimpath -o "$3/ownci" .
  )
}
if [ "${1:-}" = --build ]; then
  if [ $# -ne 4 ] || [ -e "$4" ]; then
    echo "usage: deploy-runner.sh --build <git dir> <ref> <folder that does not exist>" >&2
    exit 2
  fi
  commit="$(git -C "$2" rev-parse --verify "$3^{commit}")"
  build "$2" "$commit" "$4"
  echo "deploy-runner: the release of $commit is built and tested in $4"
  exit 0
fi

ref="${1:-main}"
CI=/var/lib/ci
MACHINES=/etc/ownci/machines
S="ssh -i /root/.ssh/ownci_workers -o BatchMode=yes"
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
  rm -rf "$stage"
  build "$CI/repo.git" "$sha" "$stage"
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
