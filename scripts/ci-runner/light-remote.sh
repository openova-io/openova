#!/bin/sh
# light-remote.sh <run dir> <workflow file> <port> [machine]
# Runs one light workflow of a pull request head on the light machine (the line of
# /etc/ownci/machines whose third word is "light"), for run-pr.sh of an install machine, or for
# a light workflow that waited in this machine's queue and moves to a freer one (queue.sh, move_on).
# The run folder (checkout, event, selection) is copied there once per run, at the same path;
# the workflow runs there in its own systemd unit, in that machine's queue (its places, the
# priority file first), and writes its statuses there; this script waits for the unit, then
# copies the workflow's output, its job logs and its results back here. When the light machine
# cannot be reached, or stops answering for OWNCI_LIGHT_LOST (180) seconds, the workflow runs
# here instead (run-workflow.sh). A stop (TERM) stops the unit there.
set -u
run="$1"
wf="$2"
port="$3"
here="$(cd "$(dirname "$0")" && pwd)"
work="$(dirname "$run")"
stem="${wf%.y*ml}"
. "$run/head.env"
key=/root/.ssh/ownci_workers
# The target: the machine named as the fourth argument, else the light machine of
# /etc/ownci/machines (a line whose third word is "light").
if [ -n "${4:-}" ]; then
  lm="$(awk -v m="$4" '$1 == m {print $1, $2; exit}' /etc/ownci/machines 2> /dev/null)"
else
  lm="$(awk '$1 !~ /^#/ && $3 == "light" {print $1, $2; exit}' /etc/ownci/machines 2> /dev/null)"
fi
name="${lm%% *}"
addr="${lm#* }"
local_run() { exec sh "$here/run-workflow.sh" "$run" "$wf" light "$port"; }
if [ -z "$lm" ] || [ "$name" = "$(hostname)" ] || [ ! -s "$key" ]; then local_run; fi
# One ssh connection per run to the machine: on 9 December the light machine's sshd dropped new
# ones ("past MaxStartups") while every remote workflow asked it every 15 seconds. The first ssh
# of the run opens it (ControlMaster), the others go over it, and it closes 120 seconds after the
# last (ControlPersist). Its socket is .ssh-<machine> in the run folder, named from there (every
# ssh and rsync here runs in the run folder): a socket's path holds at most 107 bytes, ssh adds
# 17 while it opens one, and the run folder's own path is about 87. No "ssh -O exit" at the end:
# the other workflows of the run may still be using the connection.
SSH="ssh -i $key -o BatchMode=yes -o ConnectTimeout=8 -o ServerAliveInterval=10 -o ControlMaster=auto -o ControlPersist=120 -o ControlPath=.ssh-$(printf '%s' "$name" | tr -c 'A-Za-z0-9_.-' '_')"
rsh() { (cd "$run" && $SSH "root@$addr" "$@"); }
rsy() { (cd "$run" && rsync -a -e "$SSH" "$@"); }
# again <command...>: runs the command again, 5 seconds later, while it ends on a dropped
# connection (ssh's exit 255, rsync's 12 or 255), OWNCI_SSH_TRIES (3) times in all.
again() {
  i=1
  while :; do
    "$@" < /dev/null && return 0
    rc=$?
    case "$rc" in 12 | 255) ;; *) return "$rc" ;; esac
    [ "$i" -lt "${OWNCI_SSH_TRIES:-3}" ] || return "$rc"
    echo "light-remote: the connection to $name dropped (exit $rc, try $i): again in 5 s" >&2
    i=$((i + 1))
    sleep 5
  done
}
if ! again rsh "test -f /var/lib/ci/.installed"; then
  echo "light-remote: $name does not answer: $wf runs here"
  local_run
fi

# The run folder, once per run (without other workflows' output, nor the connection's socket).
(
  flock 8
  if [ ! -f "$run/.copied-$name" ]; then
    again rsh "mkdir -p '$run'" &&
      again rsy --exclude 'out-*' --exclude 'artifacts' --exclude 'variants' --exclude '.ssh-*' "$run/" "root@$addr:$run/" &&
      : > "$run/.copied-$name"
  fi
) 8> "$run/.copy.lock"
if [ ! -f "$run/.copied-$name" ]; then
  echo "light-remote: the run folder could not be copied to $name: $wf runs here"
  local_run
fi

# The unit writes its output into the run folder there (out-<workflow>.txt, never copied from
# here): when that file exists, this run's unit has started, and a try again after a dropped
# connection does not start it twice.
u="ownci-wf-${PR}-$(printf '%.12s' "$HEAD_SHA")-$(printf '%s' "$stem" | tr -c 'A-Za-z0-9_-' '_' | cut -c1-60)"
if ! again rsh "test -e '$run/out-$stem.txt' || systemd-run --quiet --unit='$u' --collect --property=TimeoutStopSec=180 --property=KillMode=control-group \
  --property=StandardOutput='file:$run/out-$stem.txt' --property=StandardError='file:$run/out-$stem.txt' \
  --setenv=HOME=/root --setenv=PATH=/usr/local/bin:/usr/local/sbin:/usr/bin:/usr/sbin:/bin:/sbin \
  --setenv=OWNCI_PRIORITY='${OWNCI_PRIORITY:-1.9999999999}' \
  /bin/sh /opt/ownci/src/run-workflow.sh '$run' '$wf' light '$port'"; then
  echo "light-remote: $u could not be started on $name: $wf runs here"
  local_run
fi
echo "light-remote: $wf runs on $name ($u)"
# Queued there: the install of this run need not wait for it (queue.sh, room).
mkdir -p "$run/queued"
: > "$run/queued/$stem"
trap 'rsh "systemctl stop '"'$u'"'" < /dev/null; exit 143' TERM INT

lost=0
while :; do
  sleep 15
  st="$(rsh "systemctl is-active '$u'" < /dev/null 2> /dev/null)"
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
code="$(rsh "systemctl show -p ExecMainStatus --value '$u' 2> /dev/null || echo 1" < /dev/null)"
# The output, the job logs and the results of this workflow come back here.
again rsy "root@$addr:$run/out-$stem.txt" "$run/out-$stem.txt.remote" && {
  cat "$run/out-$stem.txt.remote"
  rm -f "$run/out-$stem.txt.remote"
}
again rsy --exclude 'run-*' --exclude 'state' --exclude 'results.tsv' "root@$addr:$work/" "$work/" || true
rsh "awk -F'\t' -v wf='$wf' '\$1 == wf' '$run/results.tsv' 2> /dev/null" < /dev/null >> "$run/results.tsv" || true
echo "light-remote: $wf ended on $name (exit ${code:-1})"
[ "${code:-1}" = 0 ]
