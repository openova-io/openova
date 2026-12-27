#!/bin/sh
# host-run.sh <run dir> <workflow file> <port>
# Runs one host workflow (host-jobs.txt) of a pull request head on the machine where it starts
# soonest (pick-host.sh): here (run-workflow.sh) or on another machine (light-remote.sh, mode
# host). run-pr.sh starts one of these for each host workflow of the head, all at once.
#
# One host workflow at a time on a machine stays the rule of that machine's own queue (host.lock,
# queue.sh); here only the queue is chosen. A workflow that waits OWNCI_HOST_REPICK (120) seconds
# looks for a machine where it would start now; when there is one its run-workflow.sh gives its
# ticket up and ends with 77, before anything of it has run, and it is placed again. The time the
# head's host work began to wait (OWNCI_HOST_SINCE, one for all of the head's host workflows) goes
# with it: a change of machine loses no waiting time, and the wait behind light workflows
# (OWNCI_HOST_MAX_WAIT) is paid once by a head.
set -u
run="$1"
wf="$2"
port="$3"
here="$(cd "$(dirname "$0")" && pwd)"
stem="${wf%.y*ml}"
. "$run/head.env"
OWNCI_HOST_SINCE="${OWNCI_HOST_SINCE:-$(date +%s)}"
OWNCI_HOST_REPICK="${OWNCI_HOST_REPICK:-120}"
export OWNCI_HOST_SINCE OWNCI_HOST_REPICK
at="$run/host-at"
mkdir -p "$at"
while :; do
  # One placement at a time in a run, and each writes where it went before the next one looks.
  exec 9> "$run/.host-at.lock"
  flock 9
  rm -f "$at/$stem"
  target="$(sh "$here/pick-host.sh" "$PR" "$OWNCI_HOST_SINCE" "$at" 2> /dev/null 9>&-)"
  [ -n "$target" ] || target="${OWNCI_ME:-$(hostname)}"
  echo "$target" > "$at/$stem"
  exec 9>&-
  code=0
  if [ "$target" = "${OWNCI_ME:-$(hostname)}" ]; then
    sh "$here/run-workflow.sh" "$run" "$wf" host "$port" || code=$?
  else
    sh "$here/light-remote.sh" "$run" "$wf" "$port" "$target" host || code=$?
  fi
  [ "$code" -eq 77 ] || break
  echo "host-run: $wf left the queue of $target: another machine can start it now"
done
rm -f "$at/$stem"
exit "$code"
