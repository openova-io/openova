#!/bin/sh
# relight.sh <pr>: on the machine that runs a pull request head, hands the light workflows of
# its run that have not started yet to the light machine: the light part of the run (its xargs
# and the workflows still waiting in this machine's queue, by their process ids) is ended, and
# those workflows run again in a run of their own (unit ownci-install-<pr>-<sha12>, which
# run-pr.sh gives to light-remote.sh). Workflows that already started stay where they run.
set -u
pr="$1"
u="$(systemctl list-units "ownci-run-$pr-*" --state=active --no-legend --plain | awk '{print $1; exit}' | sed 's/\.service$//')"
[ -n "$u" ] || { echo "relight: no run of $pr here"; exit 0; }
pid="$(systemctl show -p MainPID --value "$u")"
prio="$(tr '\0' '\n' < "/proc/$pid/environ" | sed -n 's/^OWNCI_PRIORITY=//p')"
sha="$(tr '\0' '\n' < "/proc/$pid/environ" | sed -n 's/^OWNCI_EXPECT_SHA=//p')"
work="/var/lib/ci/$pr/$sha"
xp="$(ps -o pid=,args= --ppid "$pid" | awk '$2 == "xargs" {print $1; exit}')"
[ -n "$xp" ] || { echo "relight: the light part of $u has ended"; exit 0; }
run=""
waiting=""
for c in $(ps -o pid= --ppid "$xp"); do
  for w in $(ps -o pid= --ppid "$c"); do
    # shellcheck disable=SC2046 # the words of a command line
    set -- $(tr '\0' ' ' < "/proc/$w/cmdline")
    [ "${2:-}" = /opt/ownci/src/run-workflow.sh ] || continue
    run="$3"
    if ! grep -q 'starts after' "$run/out-${4%.y*ml}.txt" 2> /dev/null; then waiting="$waiting $w"; fi
  done
done
kill -TERM "$xp"
# shellcheck disable=SC2086 # a list of pids
[ -z "$waiting" ] || kill -TERM $waiting
sleep 12
[ -n "$run" ] || run="$(ls -d "$work"/run-* | tail -n 1)"
list=""
while read -r wf; do
  grep -q 'starts after' "$run/out-${wf%.y*ml}.txt" 2> /dev/null || list="$list $wf"
done < "$run/light-workflows.txt"
[ -n "$list" ] || { echo "relight: every light workflow of $pr has started"; exit 0; }
lu="ownci-install-$pr-$(printf '%.12s' "$sha")"
systemctl is-active --quiet "$lu" && { echo "relight: $lu runs already"; exit 0; }
# shellcheck disable=SC2086 # the workflow files, one word each
systemd-run --quiet --unit="$lu" --collect --property=TimeoutStopSec=180 --property=KillMode=control-group \
  --property=StandardOutput="append:$work/run-pr.out" --property=StandardError="append:$work/run-pr.out" \
  --setenv=HOME=/root --setenv=PATH=/usr/local/bin:/usr/local/sbin:/usr/bin:/usr/sbin:/bin:/sbin \
  --setenv=OWNCI_PRIORITY="$prio" --setenv=OWNCI_EXPECT_SHA="$sha" /bin/sh /opt/ownci/src/run-pr.sh "$pr" $list
echo "relight: $pr: $(echo $list | wc -w) light workflows go to the light machine ($lu)"
