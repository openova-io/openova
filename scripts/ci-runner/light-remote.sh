#!/bin/sh
# light-remote.sh <run dir> <workflow file> <port> [machine] [light|host]
# Runs one workflow of a pull request head on another machine: a light one (the default) for
# run-pr.sh, on the machine named or on the light machine (the line of /etc/ownci/machines whose
# third word is "light"); a host one for host-run.sh, on the machine named.
# The run folder (checkout, event, selection) is copied there once per run, at the same path;
# the workflow runs there in its own systemd unit, in that machine's queue (its places, the
# priority file first), and writes its statuses there; this script waits for the unit, then
# copies the workflow's output, its job logs and its results back here. When the light machine
# cannot be reached, or does not answer the looks of OWNCI_LIGHT_LOST (180) seconds (12 looks, up
# to about 280 seconds when each waits for its connection), the workflow runs here instead
# (run-workflow.sh), and the unit there ends by itself: it runs under a lease that each look here
# renews, and stops about OWNCI_LIGHT_LOST seconds after the last one. A stop, of this script
# (TERM) or of the unit there, ends with 143.
# A light workflow that the common line of all machines sent there (light-run.sh, OWNCI_TURN) does not run
# here in those cases: this script ends with 78 and light-run.sh asks for another machine. Results of
# the machine given up are never fetched. One that was not admitted there in OWNCI_TURN_WAIT seconds
# ends with 77 here too.
# A run that posts no status (OWNCI_DRY, run-main.sh) posts none from there either.
# A host workflow takes its age and the place of its run's list of machines there (OWNCI_HOST_SINCE, OWNCI_HOST_AT); one that gives its place up there ends with 77 here too (host-run.sh).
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
else_="runs here"
[ -z "${OWNCI_TURN:-}" ] || else_="goes to another machine"
local_run() {
  [ -z "${OWNCI_TURN:-}" ] || exit 78
  exec sh "$here/run-workflow.sh" "$run" "$wf" "$mode" "$port"
}
if [ -z "$lm" ] || [ "$name" = "$(hostname)" ] || [ ! -s "$key" ]; then local_run; fi
if ! $SSH "root@$addr" "test -f /var/lib/ci/.installed" < /dev/null 2> /dev/null; then
  echo "light-remote: $name does not answer: $wf $else_"
  local_run
fi

# The run folder, once per run and machine (without other workflows' output).
(
  flock 8
  # A host workflow may come hours after the first copy: a folder that was cleared there is copied again.
  # Only that machine's own answer (1) says so: after a connection that failed (255) a second copy would
  # overwrite results.tsv there, with results of this run that were not fetched yet. A folder that is gone
  # after all refuses the start below.
  if [ -f "$run/.copied-$name" ]; then
    there=0
    $SSH "root@$addr" "test -d '$run/src'" < /dev/null 2> /dev/null || there=$?
    [ "$there" -ne 1 ] || rm -f "$run/.copied-$name"
  fi
  if [ ! -f "$run/.copied-$name" ]; then
    # 24: a file went away while it was copied. The round goes on here and has short-lived ones (.line-*, results-*).
    $SSH "root@$addr" "mkdir -p '$run'" < /dev/null &&
      { rsync -a --exclude 'out-*' --exclude 'artifacts' --exclude 'variants' -e "$SSH" "$run/" "root@$addr:$run/" < /dev/null || [ $? -eq 24 ]; } &&
      : > "$run/.copied-$name"
  fi
) 8> "$run/.copy-$name.lock"
if [ ! -f "$run/.copied-$name" ]; then
  echo "light-remote: the run folder could not be copied to $name: $wf $else_"
  local_run
fi

u="ownci-wf-${PR}-$(printf '%.12s' "$HEAD_SHA")-$(printf '%s' "$stem" | tr -c 'A-Za-z0-9_-' '_' | cut -c1-60)-${run##*-}"
# The name ends in the run's own number: a run of one workflow by name (run-pr.sh <pr> <workflow>)
# goes on beside the head's whole run, and systemd-run refuses the name of a unit that is loaded.
# Without --collect: it unloads a unit that failed the moment it ends, and systemctl show answers
# for an unloaded unit with the defaults, ExecMainStatus 0: a workflow that had died in its first
# second was reported "exit 0". The failed unit stays until its status is read below; one that an
# earlier run left under this name is cleared first (systemd-run refuses a name that is loaded).
# The lease: a file there, renewed by the start and by every look below. A small loop in the unit's
# own control group (so it starts and ends with the workflow) looks at its age by that machine's
# clock alone, and stops the unit when nobody renewed it for OWNCI_LIGHT_LOST seconds: this machine
# went away, or this script was killed, or its stop did not get through. It takes two looks in a
# row that find no fresh lease: one find that failed ends nothing. $lease.lost says that it
# was the lease that ended the unit. The loop's command line does not name run-workflow.sh: the
# scripts that stop runs find a workflow by that name. No "${" in the two scripts: systemd would
# expand it.
lease="$run/.lease-$stem"
lost_after="${OWNCI_LIGHT_LOST:-180}"
# shellcheck disable=SC2016 # the scripts expand their own arguments, there
lease_loop='old=; while sleep 5; do if [ -n "$(find "$1" -newermt "$2 seconds ago")" ]; then old=; elif [ -z "$old" ]; then old=1; else : > "$1.lost"; systemctl stop --no-block "$3"; fi; done'
# shellcheck disable=SC2016
leased='(sh -c "$1" lease "$2" "$3" "$4" > /dev/null 2>&1 &); shift 4; exec /bin/sh "$@"'
rm -f "$run/.stopped-$stem"
# The stop is set before the start: a stop that comes between the two would leave the unit there.
trap '$SSH "root@$addr" "systemctl stop '"'$u'"'; systemctl reset-failed '"'$u'"' 2> /dev/null" < /dev/null; exit 143' TERM INT
if ! $SSH "root@$addr" "[ -d '$run/src' ] || exit 1; rm -f '$run/out-$stem.txt' '$lease.lost'; touch '$lease'; systemctl reset-failed '$u' 2> /dev/null; systemd-run --quiet --unit='$u' --property=TimeoutStopSec=180 --property=KillMode=control-group \
  --property=StandardOutput='file:$run/out-$stem.txt' --property=StandardError='file:$run/out-$stem.txt' \
  --setenv=HOME=/root --setenv=PATH=/usr/local/bin:/usr/local/sbin:/usr/bin:/usr/sbin:/bin:/sbin \
  --setenv=OWNCI_PRIORITY='${OWNCI_PRIORITY:-1.9999999999}' \
  --setenv=OWNCI_HOST_SINCE='${OWNCI_HOST_SINCE:-}' --setenv=OWNCI_HOST_REPICK='${OWNCI_HOST_REPICK:-0}' \
  --setenv=OWNCI_HOST_AT='${OWNCI_HOST_AT:-}' \
  --setenv=OWNCI_TURN='${OWNCI_TURN:-}' --setenv=OWNCI_TURN_WAIT='${OWNCI_TURN_WAIT:-}' \
  --setenv=OWNCI_READY='${OWNCI_READY:-}' --setenv=OWNCI_DRY='${OWNCI_DRY:-}' \
  /bin/sh -c '$leased' sh '$lease_loop' '$lease' '$lost_after' '$u' \
  /opt/ownci/src/run-workflow.sh '$run' '$wf' '$mode' '$port'" < /dev/null; then
  echo "light-remote: $u could not be started on $name: $wf $else_"
  local_run
fi
echo "light-remote: $wf runs on $name ($u)"

lost=0
while :; do
  sleep 15
  st="$($SSH "root@$addr" "touch '$lease'; systemctl is-active '$u'" < /dev/null 2> /dev/null)"
  rc=$?
  if [ "$rc" -eq 255 ] || [ -z "$st" ]; then
    lost=$((lost + 15))
    if [ "$lost" -ge "$lost_after" ]; then
      echo "light-remote: $name stopped answering: $wf $else_"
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
how="$($SSH "root@$addr" "test ! -e '$lease.lost' || echo lost; rm -f '$lease' '$lease.lost'; systemctl show -p ExecMainCode -p ExecMainStatus '$u'; systemctl reset-failed '$u' 2> /dev/null" < /dev/null)"
code="$(printf '%s\n' "$how" | awk -F= '$1 == "ExecMainCode" {c = $2} $1 == "ExecMainStatus" {s = $2}
  END {if (c == "" || s == "") print 1; else if (c == 2 || c == 3) print 128 + s; else print s}')"
# The output of this workflow comes back here, then its results and its job logs.
rsync -a -e "$SSH" "root@$addr:$run/out-$stem.txt" "$run/out-$stem.txt.remote" < /dev/null && {
  cat "$run/out-$stem.txt.remote"
  rm -f "$run/out-$stem.txt.remote"
}
echo "light-remote: $wf ended on $name (exit $code)"
# The lease ran out there, and the contact came back before this script gave the machine up: as
# with a machine that stopped answering, the workflow runs here. 137: it did not end in time.
# Before its results are fetched: the run here counts its tries from 1 again, and a line of a later
# try there would win over it (latestResults), as would a line under a name the run here never writes.
case "$how" in lost*)
  if [ "$code" = 143 ] || [ "$code" = 137 ]; then
    echo "light-remote: $name was out of contact for ${lost_after}s and ended $wf: it $else_"
    local_run
  fi
  ;;
esac
# Only this workflow's own files, by the names its results lines give, and never over a newer file
# here: the whole head folder of the other machine (rsync -a) put a stale copy over a log a job
# here still wrote (19 December).
$SSH "root@$addr" "awk -F'\t' -v wf='$wf' '\$1 == wf' '$run/results.tsv' 2> /dev/null" < /dev/null > "$run/results-$stem.remote" || true
ownci fetch-logs -ssh "$SSH" -from "root@$addr" -logdir "$work" -lines "$run/results-$stem.remote" < /dev/null || true
cat "$run/results-$stem.remote" >> "$run/results.tsv"
rm -f "$run/results-$stem.remote"
# A stop is 143 from every machine. The trap above answers for a stop of this run; when only the
# unit there was stopped, this run goes on, and the file tells ownci unrun to give the jobs their
# final state: nobody else does.
if [ "$code" = 143 ]; then
  echo "light-remote: $wf was stopped on $name"
  echo "the workflow was stopped on $name" > "$run/.stopped-$stem"
fi
exit "$code"
