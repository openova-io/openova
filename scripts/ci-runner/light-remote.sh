#!/bin/sh
# light-remote.sh <run dir> <workflow file> <port> [machine] [light|host]
# Runs one workflow of a pull request head on another machine: a light one (the default) for
# run-pr.sh, on the machine named or on the light machine (the line of /etc/ownci/machines whose
# third word is "light"); a host one for host-run.sh, on the machine named.
# The run folder (checkout, event, selection) is copied there once per run, at the same path;
# the workflow runs there in its own systemd unit, in that machine's queue (its places, the
# priority file first), and writes its statuses there; this script waits for the unit, then
# copies the workflow's output, its job logs and its results back here. When the light machine
# cannot be reached, or stops answering for OWNCI_LIGHT_LOST (180) seconds, the workflow runs
# here instead (run-workflow.sh). A stop (TERM) stops the unit there. A host workflow takes its
# age and the place of its run's list of machines there (OWNCI_HOST_SINCE, OWNCI_HOST_AT); one that gives its place up there ends with 77 here too (host-run.sh).
set -u
run="$1"
wf="$2"
port="$3"
mode="${5:-light}"
here="$(cd "$(dirname "$0")" && pwd)"
work="$(dirname "$run")"
stem="${wf%.y*ml}"
. "$run/head.env"
key=/root/.ssh/ownci_workers
SSH="ssh -i $key -o BatchMode=yes -o ConnectTimeout=8 -o ServerAliveInterval=10"
# The target: the machine named as the fourth argument, else the light machine of
# /etc/ownci/machines (a line whose third word is "light").
if [ -n "${4:-}" ]; then
  lm="$(awk -v m="$4" '$1 == m {print $1, $2; exit}' /etc/ownci/machines 2> /dev/null)"
else
  lm="$(awk '$1 !~ /^#/ && $3 == "light" {print $1, $2; exit}' /etc/ownci/machines 2> /dev/null)"
fi
name="${lm%% *}"
addr="${lm#* }"
local_run() { exec sh "$here/run-workflow.sh" "$run" "$wf" "$mode" "$port"; }
if [ -z "$lm" ] || [ "$name" = "$(hostname)" ] || [ ! -s "$key" ]; then local_run; fi
if ! $SSH "root@$addr" "test -f /var/lib/ci/.installed" < /dev/null 2> /dev/null; then
  echo "light-remote: $name does not answer: $wf runs here"
  local_run
fi

# The run folder, once per run (without other workflows' output).
(
  flock 8
  # A host workflow may come hours after the first copy: a folder that was cleared there is copied again.
  if [ -f "$run/.copied-$name" ] && ! $SSH "root@$addr" "test -d '$run/src'" < /dev/null 2> /dev/null; then rm -f "$run/.copied-$name"; fi
  if [ ! -f "$run/.copied-$name" ]; then
    $SSH "root@$addr" "mkdir -p '$run'" < /dev/null &&
      rsync -a --exclude 'out-*' --exclude 'artifacts' --exclude 'variants' -e "$SSH" "$run/" "root@$addr:$run/" < /dev/null &&
      : > "$run/.copied-$name"
  fi
) 8> "$run/.copy.lock"
if [ ! -f "$run/.copied-$name" ]; then
  echo "light-remote: the run folder could not be copied to $name: $wf runs here"
  local_run
fi

u="ownci-wf-${PR}-$(printf '%.12s' "$HEAD_SHA")-$(printf '%s' "$stem" | tr -c 'A-Za-z0-9_-' '_' | cut -c1-60)-${run##*-}"
# The name ends in the run's own number: a run of one workflow by name (run-pr.sh <pr> <workflow>)
# goes on beside the head's whole run, and systemd-run refuses the name of a unit that is loaded.
# Without --collect: it unloads a unit that failed the moment it ends, and systemctl show answers
# for an unloaded unit with the defaults, ExecMainStatus 0: a workflow that had died in its first
# second was reported "exit 0". The failed unit stays until its status is read below; one that an
# earlier run left under this name is cleared first (systemd-run refuses a name that is loaded).
# The stop is set before the start: a stop that comes between the two would leave the unit there.
trap '$SSH "root@$addr" "systemctl stop '"'$u'"'; systemctl reset-failed '"'$u'"' 2> /dev/null" < /dev/null; exit 143' TERM INT
if ! $SSH "root@$addr" "rm -f '$run/out-$stem.txt'; systemctl reset-failed '$u' 2> /dev/null; systemd-run --quiet --unit='$u' --property=TimeoutStopSec=180 --property=KillMode=control-group \
  --property=StandardOutput='file:$run/out-$stem.txt' --property=StandardError='file:$run/out-$stem.txt' \
  --setenv=HOME=/root --setenv=PATH=/usr/local/bin:/usr/local/sbin:/usr/bin:/usr/sbin:/bin:/sbin \
  --setenv=OWNCI_PRIORITY='${OWNCI_PRIORITY:-1.9999999999}' \
  --setenv=OWNCI_HOST_SINCE='${OWNCI_HOST_SINCE:-}' --setenv=OWNCI_HOST_REPICK='${OWNCI_HOST_REPICK:-0}' \
  --setenv=OWNCI_HOST_AT='${OWNCI_HOST_AT:-}' \
  /bin/sh /opt/ownci/src/run-workflow.sh '$run' '$wf' '$mode' '$port'" < /dev/null; then
  echo "light-remote: $u could not be started on $name: $wf runs here"
  local_run
fi
echo "light-remote: $wf runs on $name ($u)"

lost=0
while :; do
  sleep 15
  st="$($SSH "root@$addr" "systemctl is-active '$u'" < /dev/null 2> /dev/null)"
  rc=$?
  if [ "$rc" -eq 255 ] || [ -z "$st" ]; then
    lost=$((lost + 15))
    if [ "$lost" -ge "${OWNCI_LIGHT_LOST:-180}" ]; then
      echo "light-remote: $name stopped answering: $wf runs here"
      local_run
    fi
    continue
  fi
  lost=0
  case "$st" in active | activating | deactivating | reloading) continue ;; esac
  break
done
# How the unit ended: ExecMainCode 1 is an exit, with its code in ExecMainStatus; 2 and 3 are an
# end by a signal, with the signal there. A unit that succeeded is unloaded: 0 and 0. An answer
# that cannot be read is no success.
how="$($SSH "root@$addr" "systemctl show -p ExecMainCode -p ExecMainStatus '$u'; systemctl reset-failed '$u' 2> /dev/null" < /dev/null)"
code="$(printf '%s\n' "$how" | awk -F= '$1 == "ExecMainCode" {c = $2} $1 == "ExecMainStatus" {s = $2}
  END {if (c == "" || s == "") print 1; else if (c == 2 || c == 3) print 128 + s; else print s}')"
# The output, the job logs and the results of this workflow come back here.
rsync -a -e "$SSH" "root@$addr:$run/out-$stem.txt" "$run/out-$stem.txt.remote" < /dev/null && {
  cat "$run/out-$stem.txt.remote"
  rm -f "$run/out-$stem.txt.remote"
}
# Only this workflow's own files, by the names its results lines give, and never over a newer file
# here: the whole head folder of the other machine (rsync -a) put a stale copy over a log a job
# here still wrote (19 December).
$SSH "root@$addr" "awk -F'\t' -v wf='$wf' '\$1 == wf' '$run/results.tsv' 2> /dev/null" < /dev/null > "$run/results-$stem.remote" || true
ownci fetch-logs -ssh "$SSH" -from "root@$addr" -logdir "$work" -lines "$run/results-$stem.remote" < /dev/null || true
cat "$run/results-$stem.remote" >> "$run/results.tsv"
rm -f "$run/results-$stem.remote"
echo "light-remote: $wf ended on $name (exit $code)"
# 143 is this script's own word for "this run was stopped" (the trap above). A unit that was
# stopped on the other machine while this run goes on is a workflow that did not run to its end.
if [ "$code" = 143 ]; then
  echo "light-remote: $wf was stopped on $name"
  exit 1
fi
exit "$code"
