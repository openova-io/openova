#!/bin/sh
# stop-runs.sh: on this machine, ends every run of the runner by its own process tree: the
# units ownci-run-*, ownci-install-* and ownci-wf-* (stopped by their exact names, as listed),
# and any run-pr.sh started by hand outside them (its pid and descendants, run-workflow.sh first,
# so that their trap removes their job containers). A long test of main (ownci-main-*) is stopped
# too: it gave no verdict, and poll.sh starts it again. Statuses are left as they are: the runs are
# queued again by poll.sh. Releases (ownci-push-*) are not touched.
for u in $(systemctl list-units 'ownci-run-*' 'ownci-install-*' 'ownci-main-*' 'ownci-wf-*' --state=active --no-legend --plain | awk '{print $1}'); do
  systemctl stop "$u" && echo "stop-runs: $u stopped"
done
tree() {
  echo "$1"
  for c in $(ps -o pid= --ppid "$1"); do tree "$c"; done
}
for p in $(pgrep -f '^(/bin/)?sh /opt/ownci/src/run-pr.sh '); do
  kill -0 "$p" 2> /dev/null || continue
  pids="$(tree "$p")"
  rw=""
  for q in $pids; do
    case "$(tr '\0' ' ' < "/proc/$q/cmdline" 2> /dev/null)" in *run-workflow.sh*) rw="$rw $q" ;; esac
  done
  # shellcheck disable=SC2086 # lists of pids
  [ -z "$rw" ] || kill -TERM $rw 2> /dev/null
  n=0
  while [ "$n" -lt 30 ]; do
    alive=""
    for q in $rw; do kill -0 "$q" 2> /dev/null && alive="$alive $q"; done
    [ -n "$alive" ] || break
    sleep 2
    n=$((n + 1))
  done
  # shellcheck disable=SC2086 # a list of pids
  kill -TERM $pids 2> /dev/null
  echo "stop-runs: the run tree of $p ($(echo "$pids" | wc -w) processes) ended"
done
