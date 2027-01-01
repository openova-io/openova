#!/bin/sh
# worker-files.sh <private address of a worker>
# Run on ci-runner-1 as root: copies over the private network the root-only files a worker
# needs (the statuses token, the registry login that only reads, the partner pattern of redact-guard),
# mode 600, and fills the worker's caches once from this machine's (the registry caches, act's
# action and cache folders) so that it does not fetch them from the internet again. The release
# keys (signing key, deploy key) and the registry login that publishes (ghcr-push.token) are never
# copied, and a ghcr-pull.token of the worker is removed: releases run on ci-runner-1 alone.
set -eu
w="$1"
key=/root/.ssh/ownci_workers
s="ssh -i $key -o BatchMode=yes -o ConnectTimeout=10"
$s "root@$w" 'umask 077; mkdir -p /root/.config/ownci /etc/ownci /var/lib/ci'
for f in /root/.config/ownci/token /etc/ownci/ghcr-read.token /etc/ownci/partner-redact.regex; do
  [ -s "$f" ] || { echo "worker-files: $f is missing here"; exit 1; }
  $s "root@$w" "umask 077; cat > '$f.new' && chmod 600 '$f.new' && mv '$f.new' '$f'" < "$f"
  echo "worker-files: $f copied"
done
$s "root@$w" 'rm -f /etc/ownci/ghcr-pull.token'
for d in regcache actions cache; do
  [ -d "/var/lib/ci/$d" ] || continue
  rsync -a --delete --exclude registries.yaml -e "$s" "/var/lib/ci/$d/" "root@$w:/var/lib/ci/$d/"
  echo "worker-files: /var/lib/ci/$d filled ($(du -sh "/var/lib/ci/$d" | cut -f1))"
done
