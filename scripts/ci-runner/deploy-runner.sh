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
#   1. builds the release here (go vet, go test, go build, test-queue.sh rules,
#      test-leftovers.sh, test-run-workflow.sh, test-run-pr.sh, test-leak-check.sh) in a staging
#      folder;
#   2. stages it on every other machine over the private network (rsync to <release>.stage, then
#      a rename to <release>);
#   3. only when every machine has it, switches every machine (this one last).
# Exits 1 naming the machines when a stage or a switch fails; a failed stage switches none.
# /opt/ownci/deployed names the commit of each machine. A release chain that runs keeps its own
# run-push.sh, but the workflows it starts after the switch run the new release: deploy when no
# ownci-push-* unit runs, or check that chain's verdict after.
set -eu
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
  mkdir -p "$stage"
  git -C "$CI/repo.git" archive "$sha" scripts/ci-runner | tar -x -C "$stage"
  mv "$stage/scripts/ci-runner" "$stage/src"
  rmdir "$stage/scripts"
  (
    cd "$stage/src/ownci"
    go vet ./...
    go test -count=1 ./...
    CGO_ENABLED=0 go build -trimpath -o "$stage/ownci" .
    # The admission rules of the queue, the wait for a job's containers, what run-workflow.sh does
    # around the plays of a workflow, what run-pr.sh does when a post fails and the leak check of
    # the kept outputs.
    sh ../test-queue.sh rules
    sh ../test-leftovers.sh
    sh ../test-run-workflow.sh
    sh ../test-run-pr.sh
    sh ../test-leak-check.sh
  )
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
