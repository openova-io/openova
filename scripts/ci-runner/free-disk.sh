#!/bin/sh
# free-disk.sh: frees the space runs leave behind on this machine: the checkout (src, about
# 1.3 GB) of every run folder that no process uses any more, the stopped job containers and the
# dangling images. A run that goes on keeps its checkout: the workflows it has not started yet
# copy it. Prints the space before and after.
set -u
echo "free-disk: before: $(df -h / | awk 'NR == 2 {print $4 " free of " $2}')"
active="$(mktemp)"
ps -eo args | grep -o -E '/var/lib/ci/[^ ]*/run-[0-9TZ]+-[0-9]+(-[0-9]+)?' | sort -u > "$active"
n=0
for s in /var/lib/ci/*/*/run-*/src /var/lib/ci/*/*/run-*/src-* /var/lib/ci/push/*/run-*/src; do
  [ -d "$s" ] || continue
  r="${s%/src*}"
  grep -q -x -F "$r" "$active" && continue
  rm -rf "$s"
  n=$((n + 1))
done
rm -f "$active"
docker container prune -f > /dev/null 2>&1 || true
docker image prune -f > /dev/null 2>&1 || true
echo "free-disk: $n checkouts removed; after: $(df -h / | awk 'NR == 2 {print $4 " free of " $2}')"
