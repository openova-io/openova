#!/bin/sh
# pick-host.sh [-free] <pull request> <since> [folder]
# pick-host.sh -probe <pull request> <age>
#
# Prints the name of the machine (/etc/ownci/machines) where one more host workflow
# (host-jobs.txt) starts soonest. A machine is judged by, in this order: the host workflows that
# run and wait there (one runs at a time), memory under the floor of the queue, light workflows
# that wait there (they go first until the head's host work has waited OWNCI_HOST_MAX_WAIT,
# queue.sh), and the load. This machine wins when no other is better by more than its load, and is
# the answer when no other answers within 5 seconds. A machine whose third word is "light", one that
# is kept free (queue/drain), one that is not installed and one whose host.hold does not name the
# pull request are never the answer (this machine still is, when there is no other).
#
#   <since>   the time (seconds) from which the head's host work waits; 0 = from now
#   [folder]  one file per host workflow of this run, holding the machine it was given: a sibling
#             placed a moment ago has no ticket there yet, so it is counted from here
#   -free     prints a machine other than this one where the workflow would start now, or nothing.
#             queue.sh asks it for a host workflow that waits here.
#   -probe    one machine's own answer, "<class> <load per core x 100>"; no answer = not usable.
#
# It decides nothing for good: the place is taken only by the machine's own admission (queue.sh, the
# lock host.lock). Two that choose one free machine at the same moment queue there.
set -u
CI="${OWNCI_CI:-/var/lib/ci}"
QD="$CI/queue"

if [ "${1:-}" = -probe ]; then
  pr="$2"
  age="$3"
  if [ -f "${OWNCI_MACHINE_ENV:-/etc/ownci/machine.env}" ]; then . "${OWNCI_MACHINE_ENV:-/etc/ownci/machine.env}"; fi
  [ -f "$CI/.installed" ] || exit 0
  [ ! -e "$QD/drain" ] || exit 0
  if [ -f "$QD/host.hold" ] && ! grep -q -x -F "$pr" "$QD/host.hold"; then exit 0; fi
  hosts=0
  for t in "$QD/host/"*; do
    [ -e "$t" ] || continue
    p="$(printf '%s' "${t##*/}" | cut -d_ -f3)"
    if kill -0 "$p" 2> /dev/null; then hosts=$((hosts + 1)); fi
  done
  # The lock is held by the host workflow that runs; tried and given back at once. An admission
  # that meets this moment tries again two seconds later.
  exec 7> "$CI/host.lock"
  flock -n 7 || hosts=$((hosts + 1))
  exec 7>&-
  class=$((hosts * 4))
  free_kb="$(awk '$1 == "MemAvailable:" {print $2}' /proc/meminfo)"
  [ "$free_kb" -gt $((${OWNCI_MIN_FREE_GB:-16} * 1024 * 1024)) ] || class=$((class + 2))
  if [ -n "$(ls "$QD/light" 2> /dev/null)" ] && [ "$age" -lt "${OWNCI_HOST_MAX_WAIT:-1200}" ]; then class=$((class + 1)); fi
  echo "$class $(awk -v c="$(nproc)" '{print int($1 * 100 / c)}' /proc/loadavg)"
  exit 0
fi

free=""
if [ "${1:-}" = -free ]; then
  free=1
  shift
fi
pr="$1"
since="${2:-0}"
at="${3:-}"
me="${OWNCI_ME:-$(hostname)}"
key="${OWNCI_KEY:-/root/.ssh/ownci_workers}"
machines="${OWNCI_MACHINES:-/etc/ownci/machines}"
age=0
[ "$since" -le 0 ] || age=$(($(date +%s) - since))
[ "$age" -ge 0 ] || age=0

# score <machine> <its probe's answer>: one number, the lowest wins; nothing for no answer.
score() {
  given=0
  if [ -n "$at" ] && [ -d "$at" ]; then given="$(cat "$at"/* 2> /dev/null | grep -c -x -F -- "$1")"; fi
  printf '%s\n' "$2" | awk -v given="$given" -v own="$([ "$1" = "$me" ] && echo 1)" '
    NF == 2 && $1 ~ /^[0-9]+$/ && $2 ~ /^[0-9]+$/ {
      l = $2 > 99998 ? 99998 : $2
      print ($1 + 4 * given) * 100000 + (own ? 0 : l + 1) }'
}

best=""
bestn=""
if [ -z "$free" ]; then
  best="$me"
  bestn="$(score "$me" "$(sh "$0" -probe "$pr" "$age" 2> /dev/null)")"
fi
if [ -s "$machines" ] && [ -s "$key" ]; then
  while read -r m a role _; do
    case "$m" in "" | "#"*) continue ;; esac
    if [ "$m" = "$me" ] || [ "$role" = light ]; then continue; fi
    n="$(score "$m" "$(timeout 5 ssh -i "$key" -o BatchMode=yes -o ConnectTimeout=3 "root@$a" "sh /opt/ownci/src/pick-host.sh -probe '$pr' '$age'" < /dev/null 2> /dev/null)")"
    [ -n "$n" ] || continue
    # A free machine: nothing runs or waits before this workflow there (class 0).
    if [ -n "$free" ] && [ "$n" -ge 100000 ]; then continue; fi
    if [ -z "$bestn" ] || [ "$n" -lt "$bestn" ]; then
      best="$m"
      bestn="$n"
    fi
  done < "$machines"
fi
[ -z "$best" ] || echo "$best"
