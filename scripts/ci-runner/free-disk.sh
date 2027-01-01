#!/bin/sh
# free-disk.sh: frees the space runs leave behind on this machine: the checkout (src, about
# 1.3 GB) of every run folder that no process uses any more, the stopped job containers, the
# volumes of ended jobs, the dangling images and the build cache, and Go's caches down to their limits
# (go-cache.sh). A run that goes on keeps its
# checkout: the workflows it has not started yet copy it. Prints the space before and after.
set -u
here="$(cd "$(dirname "$0")" && pwd)"
# This machine's own limits, also for a run by hand or by a timer.
if [ -f "${OWNCI_MACHINE_ENV:-/etc/ownci/machine.env}" ]; then . "${OWNCI_MACHINE_ENV:-/etc/ownci/machine.env}"; fi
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
# The volumes of ended act jobs (act-<workflow>-<job>-<hash> and its -env twin; no container
# uses them): 152 held 94 GB of ci-runner-1 on 3 December. The shared tool cache (act-toolcache)
# has no hash in its name and stays.
v=0
for vol in $(docker volume ls -q --filter dangling=true 2> /dev/null | grep -E '^act-.*-[0-9a-f]{64}(-env)?$' || true); do
  docker volume rm "$vol" > /dev/null 2>&1 && v=$((v + 1))
done
# The folders of runs that no longer run (job-folder.sh).
ownci jobs -dir /var/lib/ci/jobs || true
docker image prune -f > /dev/null 2>&1 || true
# The build cache (26 GB on ci-runner-1 on 3 December); a build that runs keeps what it uses.
docker builder prune -af > /dev/null 2>&1 || true
# Go's caches: down to their limits, and all of them when the machine is still under the free disk it
# needs to take a workflow (pick-light.sh): they only save time.
sh "$here/go-cache.sh" trim now || true
if [ "$(df --output=avail -B1G / | tail -n 1)" -lt "${OWNCI_MIN_DISK_GB:-40}" ]; then sh "$here/go-cache.sh" empty || true; fi
echo "free-disk: $n checkouts and $v job volumes removed; after: $(df -h / | awk 'NR == 2 {print $4 " free of " $2}')"
