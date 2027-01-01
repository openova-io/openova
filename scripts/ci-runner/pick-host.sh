#!/bin/sh
# pick-host.sh [-free] <pull request> <since> [folder]
# pick-host.sh -probe <pull request> <age>
#
# Prints the name of the machine (/etc/ownci/machines) where one more host workflow
# (host-jobs.txt) starts soonest. A machine is judged by, in this order: the host workflows that
# run and wait there (one runs at a time; a release chain that runs there, run-push.sh, counts as
# one more), memory under the floor of the queue, light workflows
# that wait there or for it (they go first until the head's host work has waited OWNCI_HOST_MAX_WAIT,
# queue.sh), and the load. This machine wins when no other is better by more than its load, and is
# the answer when no other answers within 5 seconds. A machine whose third word is "light", one that
# is kept free (queue/drain), one that holds the login that publishes (/etc/ownci/ghcr-push.token),
# one that is not installed, one with less than OWNCI_MIN_DISK_GB (40,
# the floor at which poll.sh clears a disk) of free disk and one whose host.hold does not name the
# pull request are never the answer (this machine still is, when there is no other).
#
#   <since>   the time (seconds) from which the head's host work waits; 0 = from now
#   [folder]  one file per host workflow of this run, holding the machine it was given: a sibling
#             placed a moment ago has no ticket there yet, so it is counted from here. Written
#             <machine>:<folder> it is read on that machine: a workflow that waits elsewhere than
#             where its run was started has only an old copy of it (OWNCI_HOST_AT, host-run.sh).
#   -free     prints a machine other than this one where the workflow would start now, or nothing
#             (also when [folder] is on a machine that does not answer: the workflow then stays).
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
  [ ! -e "${OWNCI_PUSH_LOGIN:-/etc/ownci/ghcr-push.token}" ] || exit 0
  if [ -f "$QD/host.hold" ] && ! grep -q -x -F "$pr" "$QD/host.hold"; then exit 0; fi
  # An answer that is no number (df failed) is no reason to pass the machine over.
  disk_gb="$(df --output=avail -B1G "$CI" 2> /dev/null | tail -n 1 | tr -d ' ')"
  case "$disk_gb" in
    "" | *[!0-9]*) ;;
    *) [ "$disk_gb" -ge "${OWNCI_MIN_DISK_GB:-40}" ] || exit 0 ;;
  esac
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
  # A release chain builds on the whole machine for as long as it holds push.lock. Looked at with a
  # shared lock; a chain that starts at this moment waits for the lock and gets it at once.
  if [ -e "$CI/push.lock" ]; then
    exec 7< "$CI/push.lock"
    flock -n -s 7 || hosts=$((hosts + 1))
    exec 7<&-
  fi
  class=$((hosts * 4))
  free_kb="$(awk '$1 == "MemAvailable:" {print $2}' /proc/meminfo)"
  [ "$free_kb" -gt $((${OWNCI_MIN_FREE_GB:-16} * 1024 * 1024)) ] || class=$((class + 2))
  if [ -n "$(ls "$QD/light" 2> /dev/null)" ] || [ -n "$(find "$QD/light.waits" -newermt '30 seconds ago' 2> /dev/null)" ]; then
    [ "$age" -ge "${OWNCI_HOST_MAX_WAIT:-1200}" ] || class=$((class + 1))
  fi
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
# on <address> <command>: on another machine, given up after 5 seconds.
on() { timeout 5 ssh -i "$key" -o BatchMode=yes -o ConnectTimeout=3 "root@$1" "$2" < /dev/null 2> /dev/null; }

# The machines given to this run's host workflows, one per line, read once.
placed=""
home="$me"
case "$at" in
  [!/]*:/*)
    home="${at%%:*}"
    at="${at#*:}"
    ;;
esac
if [ -n "$at" ] && [ "$home" = "$me" ]; then
  placed="$(cat "$at"/* 2> /dev/null)"
elif [ -n "$at" ]; then
  a="$(awk -v m="$home" '$1 == m {print $2; exit}' "$machines" 2> /dev/null)"
  # Not known where the others of this run went: a workflow that waits here keeps its place.
  if [ -z "$a" ] || ! placed="$(on "$a" "cat '$at'/* 2> /dev/null; true")"; then
    [ -z "$free" ] || exit 0
  fi
fi

# score <machine> <its probe's answer>: one number, the lowest wins; nothing for no answer.
score() {
  given="$(printf '%s\n' "$placed" | grep -c -x -F -- "$1")"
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
    n="$(score "$m" "$(on "$a" "sh /opt/ownci/src/pick-host.sh -probe '$pr' '$age'")")"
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
