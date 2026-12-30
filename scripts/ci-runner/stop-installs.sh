#!/bin/sh
# stop-installs.sh: on this machine, ends every install check (host-jobs.txt, third word
# "install") of a pull request that /var/lib/ci/queue/install-prs does not list (the
# install-after-merge rule of README.md),
# by its own processes: an install that runs gets its act ended (the timeout child of its
# run-workflow.sh, whose trap removes the pack), one that waits leaves the queue; its status
# becomes success "skipped".
REPO="${OWNCI_REPO:-openova-io/openova}"
here="$(cd "$(dirname "$0")" && pwd)"
for w in $(awk '$1 !~ /^#/ && $3 == "install" {print $1}' "$here/host-jobs.txt"); do
  for p in $(pgrep -f "run-workflow.sh /var/lib/ci/[0-9]+/[0-9a-f]+/run-[^ ]+ $w host"); do
    args="$(tr '\0' ' ' < "/proc/$p/cmdline" 2> /dev/null)"
    run="$(echo "$args" | awk '{print $3}')"
    pr="$(echo "$run" | cut -d/ -f5)"
    sha="$(echo "$run" | cut -d/ -f6)"
    grep -q -x -F "$pr" /var/lib/ci/queue/install-prs 2> /dev/null && continue
    t="$(pgrep -x -P "$p" timeout)"
    if [ -n "$t" ]; then kill -TERM "$t"; else kill -TERM "$p"; fi
    echo "stop-installs: $w of $pr ($sha) ended"
    awk -F'\t' -v w="$w" '$2 == w {print $5}' "$run/selection.tsv" | sort -u | while read -r job; do
      ownci status -repo "$REPO" -sha "$sha" -context "$job" -state success \
        -description "skipped: the install is judged on main after merges, not on a pull request" > /dev/null
    done
  done
done
