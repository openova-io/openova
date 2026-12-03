#!/bin/sh
# deploy-runner.sh [<ref>]: puts the runner of main (or <ref>) on every machine of
# /etc/ownci/machines together. Run on ci-runner-1, as root, after a runner change is merged:
#   1. scripts/ci-runner of that commit (from the mirror /var/lib/ci/repo.git, fetched first);
#   2. its ownci tested (go vet, go test) and built;
#   3. both put in place here (/opt/ownci/src, /usr/local/bin/ownci) and copied to the other
#      machines over the private network; rsync replaces each file by a new one, so a script
#      that runs keeps the copy it started with.
# /opt/ownci/deployed names the commit. A release chain that runs keeps its own copy of
# run-push.sh, but the workflows it starts after the deploy run the new scripts: deploy when no
# chain runs (systemctl list-units 'ownci-push-*'), or check that chain's verdict after.
set -eu
ref="${1:-main}"
CI=/var/lib/ci
MACHINES=/etc/ownci/machines
KEY=/root/.ssh/ownci_workers
(
  flock 9
  git -C "$CI/repo.git" fetch -q --prune origin '+refs/heads/*:refs/heads/*'
) 9> "$CI/repo.lock"
sha="$(git -C "$CI/repo.git" rev-parse --verify "$ref^{commit}")"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
git -C "$CI/repo.git" archive "$sha" scripts/ci-runner | tar -x -C "$tmp"
(
  cd "$tmp/scripts/ci-runner/ownci"
  go vet ./...
  go test -count=1 ./...
  CGO_ENABLED=0 go build -trimpath -o "$tmp/ownci" .
)
rsync -a --delete "$tmp/scripts/ci-runner/" /opt/ownci/src/
install -m 0755 "$tmp/ownci" /usr/local/bin/ownci.new
mv /usr/local/bin/ownci.new /usr/local/bin/ownci
echo "$sha" > /opt/ownci/deployed
me="$(hostname)"
S="ssh -i $KEY -o BatchMode=yes"
awk -v me="$me" '$1 !~ /^#/ && NF >= 2 && $1 != me {print $1, $2}' "$MACHINES" | while read -r name addr; do
  if $S "root@$addr" "mkdir -p /tmp/ownci-deploy" < /dev/null &&
    rsync -a --delete -e "$S" /opt/ownci/src/ "root@$addr:/opt/ownci/src/" < /dev/null &&
    rsync -a -e "$S" /usr/local/bin/ownci /opt/ownci/deployed "root@$addr:/tmp/ownci-deploy/" < /dev/null &&
    $S "root@$addr" "install -m 0755 /tmp/ownci-deploy/ownci /usr/local/bin/ownci.new && mv /usr/local/bin/ownci.new /usr/local/bin/ownci && mv /tmp/ownci-deploy/deployed /opt/ownci/deployed" < /dev/null; then
    echo "deploy-runner: $name ($addr) runs $sha"
  else
    echo "deploy-runner: $name ($addr) could not be updated" >&2
  fi
done
echo "deploy-runner: $me runs $sha ($(sha256sum /usr/local/bin/ownci | cut -c1-12))"
