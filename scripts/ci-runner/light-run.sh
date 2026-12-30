#!/bin/sh
# light-run.sh <run dir> <workflow file> <port>
# Runs one light workflow of a pull request head on the machine that has room for it first. run-pr.sh
# starts one of these for each light workflow of the head, all at once; this process owns the
# workflow until it has ended, wherever it runs, so run-pr.sh waits for all of them before the gate.
#
# The common line of all machines (ownci turn, on the home machine: the first line of
# /etc/ownci/machines) says which machine takes the next workflow, in the order of queue.sh: the
# priority file, then the priority of the run (fix/, then age), then the place in the round: the
# longest first (run-pr.sh writes light-workflows.txt in that order). Only the first of each line goes on
# to the next one: the round's (.line-*), this machine's ($QD/any/), the common one. Ordinary and
# heavy workflows have a line each, and so have those that some machine could not run: what holds one
# of these does not hold the others. A workflow is bound to a machine only when that machine has room,
# not when its round begins.
#
# It then runs here (run-workflow.sh) or there (light-remote.sh), with the number it was given
# (OWNCI_TURN). That machine's queue keeps the last word. The workflow asks again, with its old age:
#   77  it was not admitted there in OWNCI_TURN_WAIT seconds; nothing of it has run;
#   78  the machine did not answer, stopped answering (light-remote.sh), or cannot run it now (a secret file is
#       missing, another workflow holds the service containers, kind or a port; run-workflow.sh): it is not
#       asked for this workflow again. What it may still do there ends by its lease, its results are
#       not fetched, and a status it still posts belongs to an earlier start than the next try's (ownci
#       ledger, by the clock of each machine).
# After OWNCI_TURN_MOVES (20) of these, the workflow goes its round's own way.
#
# The round's own way is what every workflow did before: the machine with the lowest load now
# (pick-light.sh), and the queue there however long it takes, for at most OWNCI_PARALLEL (10)
# workflows of a round at once. It is taken when the common line cannot be asked twice in a row
# or no machine answers it (away), when this machine takes no part (off: $QD/any-machine on the home machine
# lists the ones that do) and when no machine is left for this workflow (none). One that waits for such
# a place has left this machine's line: the workflows behind it ask for a machine meanwhile.
set -u
run="$1"
wf="$2"
port="$3"
here="$(cd "$(dirname "$0")" && pwd)"
stem="${wf%.y*ml}"
. "$run/head.env"
QD="${OWNCI_CI:-/var/lib/ci}/queue"
me="${OWNCI_ME:-$(hostname)}"
away="$QD/any.away"
# A heavy workflow (heavy-workflows.txt) waits longer where it was sent: few others may run there.
kind=ordinary
limit="${OWNCI_TURN_WAIT:-90}"
if awk -v wf="$wf" '$1 == wf {f = 1} END {exit !f}' "$here/heavy-workflows.txt" 2> /dev/null; then
  kind=heavy
  limit="${OWNCI_TURN_WAIT_HEAVY:-900}"
fi
unset OWNCI_TURN OWNCI_TURN_WAIT
line="$kind"
mine=""
# The place in the round is a part of the priority, so every line and every queue keeps the order.
place="$(awk -v wf="$wf" '$0 == wf {printf "%04d", NR; exit}' "$run/light-workflows.txt" 2> /dev/null)"
place="${place:-9999}"
export OWNCI_PRIORITY="${OWNCI_PRIORITY:-1.9999999999}.$place"
ticket="${OWNCI_PRIORITY}_$(printf '%07d' "$PR")_$$_$(printf '%s' "$stem" | tr -c 'A-Za-z0-9.-' _)"
# shellcheck source=queue.sh
. "$here/queue.sh"

# A stop reaches the workflow through this process, wherever it waits.
child=""
stop() {
  trap '' TERM INT
  rm -f "$QD/any/$line/$ticket" ${mine:+"$mine"}
  if [ -n "$child" ]; then
    kill -TERM "$child" 2> /dev/null
    wait "$child"
  fi
  exit 143
}
trap stop TERM INT

# start <script> <argument>...: its exit code is in code. The place held here is not its own.
start() {
  script="$1"
  shift
  sh "$here/$script" "$@" 8>&- < /dev/null &
  child=$!
  code=0
  wait "$child" || code=$?
  child=""
}

# slot: one of the round's places for workflows that go its own way, held until this process ends.
slot() {
  i=1
  while [ "$i" -le "${OWNCI_PARALLEL:-10}" ]; do
    exec 8> "$run/.slot-$i"
    ! flock -n 8 || return 0
    i=$((i + 1))
  done
  exec 8>&-
  return 1
}

# line_up waits until no workflow of the round is before this one in its line. The line is a folder of
# <place in the round>_<pid>; one whose process is gone is removed. A round has up to a hundred of
# these processes, so nothing but sleep is started here.
line_up() {
  mkdir -p "$run/.line-$line"
  mine="$run/.line-$line/${place}_$$"
  while :; do
    [ -e "$mine" ] || : > "$mine"
    set -- "$run/.line-$line/"*
    [ "$1" != "$mine" ] || return 0
    if ! kill -0 "${1##*_}" 2> /dev/null; then
      rm -f "$1"
    elif [ "${2:-}" = "$mine" ]; then
      sleep 1
    else
      sleep 3
    fi
  done
}

# keep_length: how long this workflow ran, wherever it ran (run-workflow.sh says it at a green end only): the
# next rounds of this machine start with the longest (run-pr.sh).
keep_length() {
  length="$(sed -n 's/^run-workflow: .* ran for \([0-9][0-9]*\)s$/\1/p' "$run/out-$stem.txt" 2> /dev/null | tail -n 1)"
  [ -n "$length" ] || return 0
  (
    flock 7
    awk -v wf="$wf" '$1 != wf' "$QD/lengths" 2> /dev/null > "$QD/lengths.new"
    echo "$wf $length" >> "$QD/lengths.new"
    mv "$QD/lengths.new" "$QD/lengths"
  ) 7> "$QD/lengths.lock"
}

# next_place waits in the lines until this workflow has a place: target and turn; target is empty
# when it goes its round's own way. While own is set it keeps its place in the round's line alone: the rest
# of the round takes the round's own places after it, the longest first.
next_place() {
  target=""
  turn=""
  bad=0
  line="$kind${not:+-again}"
  mkdir -p "$QD/any/$line"
  line_up
  [ -n "$own" ] || : > "$QD/any/$line/$ticket"
  while :; do
    # The common line is away or not for this machine: nobody here asks it for a minute.
    if [ -n "$own" ] || [ -n "$(find "$away" -newermt "${OWNCI_TURN_AWAY:-60} seconds ago" 2> /dev/null)" ]; then
      if slot; then break; fi
      sleep 2
      continue
    fi
    if [ "$(first_ticket "$QD/any/$line")" != "$ticket" ]; then
      sleep 2
      continue
    fi
    set -- -ticket "$ticket" -from "$me" -not "$not" -waited $(($(date +%s) - began))
    [ "$kind" != heavy ] || set -- "$@" -heavy
    answer="$(ownci turn "$@" 2>> "$run/turn-errors.txt")" || answer=""
    case "$answer" in
      "go "*)
        target="${answer#go }"
        turn="${target#* }"
        target="${target%% *}"
        break
        ;;
      wait) bad=0 ;;
      none)
        own="no machine is left for it in the common line"
        rm -f "$QD/any/$line/$ticket"
        ;;
      off | away) echo "$answer" > "$away" ;;
      *)
        bad=$((bad + 1))
        if [ "$bad" -ge 2 ]; then echo "no answer" > "$away"; fi
        ;;
    esac
    sleep 2
  done
  rm -f "$QD/any/$line/$ticket" "$mine"
}

began="$(date +%s)"
export OWNCI_READY="$began"
own=""
not=""
moves=0
while :; do
  next_place
  if [ -z "$target" ]; then
    # After a machine was given up, only this one: a machine that was out of contact may still hold
    # lines of the try that it ended.
    target="$me"
    [ -n "$not" ] || target="$(sh "$here/pick-light.sh" 2> /dev/null)"
    echo "light-run: $wf goes to ${target:-$me}, its round's own way (${own:-the common line: $(cat "$away" 2> /dev/null)})"
    if [ -z "$target" ] || [ "$target" = "$me" ]; then
      start run-workflow.sh "$run" "$wf" light "$port"
    else
      start light-remote.sh "$run" "$wf" "$port" "$target"
    fi
    break
  fi
  echo "light-run: $wf goes to $target after $(($(date +%s) - began))s (number $turn)"
  export OWNCI_TURN="$turn" OWNCI_TURN_WAIT="$limit"
  if [ "$target" = "$me" ]; then
    start run-workflow.sh "$run" "$wf" light "$port"
  else
    start light-remote.sh "$run" "$wf" "$port" "$target"
  fi
  unset OWNCI_TURN OWNCI_TURN_WAIT
  case "$code" in
    77) ;;
    78) not="${not:+$not,}$target" ;;
    *) break ;;
  esac
  moves=$((moves + 1))
  echo "light-run: $wf did not run on $target: it waits in the common line again (move $moves)"
  [ "$moves" -lt "${OWNCI_TURN_MOVES:-20}" ] || own="it moved $moves times"
done
keep_length
exit "$code"
