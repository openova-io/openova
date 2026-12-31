#!/bin/sh
# queue.sh: the queue of one machine, sourced by run-workflow.sh and by test-queue.sh. It reads
# mode (light or host), PR, wf, EVENT, heavy_others, q (the queue folder of the mode), ticket
# (this workflow's ticket in it), QD (the state folder, /var/lib/ci/queue) and HOST_LOCK.
#
# A workflow starts when its ticket is the first one and the machine has room (room). Admission
# is one at a time on the machine (admit, $QD/admit.lock): the caps are checked, the start time is
# recorded and the workflow is counted (running, heavy) under that one lock, for the workflows
# of this machine's runs and those another machine starts here (light-remote.sh) alike, so two
# workflows that both take themselves for the first cannot start together.
#
# A host workflow of a pull request that waits here looks every OWNCI_HOST_REPICK seconds (host-run.sh;
# unset = never) for another machine where it would start now (pick-host.sh -free, which leaves out
# the machines given to other host workflows of the same run, OWNCI_HOST_AT). wait_turn then
# removes its ticket and names that machine in moved. The waiting process itself decides, between
# two tries at its own admission: a workflow is never both admitted here and given away. A
# workflow that has already run here (OWNCI_DISK_REQUEUE) stays.
#
# A light workflow that the common line of all machines sent here (light-run.sh, OWNCI_TURN) gives its
# ticket up in the same way when it was not admitted in OWNCI_TURN_WAIT seconds, and waits in that
# line again: the room it was sent for has gone, and another machine may have some.

# first_ticket <folder> [skip]: the ticket that is first in a folder of tickets named
# <priority>_<pull request>_<pid>_<workflow>: $QD/priority (poll.sh) first, in its order, read at
# every turn, then the ticket's own priority. That file lies on the home machine; another one has the copy
# that came with the last answer of the common line (any.priority, ownci turn). A ticket whose
# process is gone is removed. skip: workflows left out, each followed by "|".
first_ticket() {
  for t in "$1"/*; do
    [ -e "$t" ] || continue
    p="$(printf '%s' "${t##*/}" | cut -d_ -f3)"
    kill -0 "$p" 2> /dev/null || rm -f "$t"
  done
  # shellcheck disable=SC2012 # the names are the runner's own
  ls "$1" | awk -F_ -v skip="${2:-}" 'BEGIN { n = split(skip, a, "|"); for (i = 1; i <= n; i++) if (a[i] != "") h[a[i]] = 1 } !($4 in h)' | awk -F_ -v qd="$QD" '
      BEGIN { n = 0; split("priority any.priority", pf, " "); for (i = 1; i <= 2; i++) while ((getline l < (qd "/" pf[i])) > 0) { gsub(/[^0-9]/, "", l); if (l != "" && !(l in at)) at[l] = ++n } }
      { pr = $2 + 0; k = (pr > 0 && (pr in at)) ? sprintf("0.0%04d", at[pr]) : $1; print k "\t" $0 }' | sort | head -n 1 | cut -f2
}

# shellcheck disable=SC2154 # the caller sets the variables named above
room() {
  free_kb="$(awk '$1 == "MemAvailable:" {print $2}' /proc/meminfo)"
  [ "$free_kb" -gt $(( ${OWNCI_MIN_FREE_GB:-16} * 1024 * 1024 )) ] || return 1
  if [ "$mode" = host ]; then
    # $QD/host.hold, when it exists, lists the only pull requests whose install
    # may start (one number per line): for example while main cannot install, only its fix.
    if [ -f "$QD/host.hold" ] && ! grep -q -x -F "$PR" "$QD/host.hold"; then
      return 1
    fi
    # The light workflows go first (the install-after-merge rule: the install is no gate for a merge): an install
    # starts only when no light workflow waits on this machine, and none waits in the common line
    # that found no room here a moment ago (light.waits, pick-light.sh -probe).
    if [ -n "$(ls "$QD/light" 2> /dev/null)" ] || [ -n "$(find "$QD/light.waits" -newermt '30 seconds ago' 2> /dev/null)" ]; then
      # ... unless this one has waited long: on 17 December the light queue was never empty and
      # host workflows that the merge gate needs (two-region, registry drain) waited for hours.
      # The ticket's time is the one from which the head's host work waits (OWNCI_HOST_SINCE,
      # wait_turn): a head waits this long once, not once for each of its host workflows.
      [ $(( $(date +%s) - $(stat -c %Y "$ticket" 2> /dev/null || date +%s) )) -ge "${OWNCI_HOST_MAX_WAIT:-1200}" ] || return 1
    fi
    exec 6> "$HOST_LOCK"
    flock -n 6 || return 1
    return 0
  fi
  # While an install check runs (it holds host.lock), the light workflows leave it room: on
  # pull request 9493 the install's 40-minute limit ran out at a 1-minute load of 35 to 47,
  # with the kit core one release short of Ready. Then at most OWNCI_MAX_LIGHT_BESIDE_HOST (6, or
  # OWNCI_MAX_LIGHT when that is less) light workflows run and the load limit is OWNCI_MAX_LOAD_BESIDE_HOST (16).
  # Without an install, no new light workflow at a 1-minute load of twice the machine's cores or more:
  # one number for all machines (32) let the load of one with 8 cores reach 35, and Go's 15-minute limit ended
  # the race suite of the acceptance tests there. OWNCI_MAX_LOAD (/etc/ownci/machine.env) wins. The common
  # line judges a machine by this same line (pick-light.sh -probe).
  max_load="${OWNCI_MAX_LOAD:-$((2 * $(nproc)))}"
  # And no more light workflows at once than half the machine's cores, at least 2: a Go job starts as many
  # compile processes as the machine has cores, and the load shows them too late. Five of them with cold
  # caches started on 8 cores at load 6.7 and brought it to 89. OWNCI_MAX_LIGHT wins in the same way.
  max_light="${OWNCI_MAX_LIGHT:-$(($(nproc) / 2))}"
  [ -n "${OWNCI_MAX_LIGHT:-}" ] || [ "$max_light" -ge 2 ] || max_light=2
  exec 4> "$HOST_LOCK"
  if ! flock -n 4; then
    max_load="${OWNCI_MAX_LOAD_BESIDE_HOST:-16}"
    [ "$max_light" -le 6 ] || max_light=6
    max_light="${OWNCI_MAX_LIGHT_BESIDE_HOST:-$max_light}"
  else
    flock -u 4
  fi
  exec 4>&-
  load="$(awk '{print int($1)}' /proc/loadavg)"
  [ "$load" -lt "$max_load" ] || return 1
  # A machine being kept free ($QD/drain, for a measured install) takes no light
  # workflow; and no new one while its running job containers (act-*) reach its cores: one
  # admitted workflow can start a whole matrix at once, before the load shows it (12:31:
  # load 50 on 16 cores).
  [ ! -e "$QD/drain" ] || return 1
  jobs_now="$(docker ps -q --filter name=^act- 2> /dev/null | wc -l)"
  [ "$jobs_now" -lt "${OWNCI_MAX_JOBS:-$(nproc)}" ] || return 1
  running=0
  for f in "$QD/running/"*; do
    [ -e "$f" ] || continue
    if kill -0 "${f##*/}" 2> /dev/null; then running=$((running + 1)); else rm -f "$f"; fi
  done
  # A heavy workflow (heavy-workflows.txt: <workflow> <others>) runs with at most <others>
  # other light workflows on the machine: it waits until no more run, and while it runs the
  # machine takes no more (test-bootstrap-api-integration.yaml runs "go test -timeout=10m" on a
  # package of about 610 s on 8 loaded cores: our own load timed it out).
  mkdir -p "$QD/heavy"
  cap=""
  for h in "$QD/heavy/"*; do
    [ -e "$h" ] || continue
    if kill -0 "${h##*/}" 2> /dev/null; then
      c="$(cat "$h")"
      if [ -z "$cap" ] || [ "$c" -lt "$cap" ]; then cap="$c"; fi
    else
      rm -f "$h"
    fi
  done
  if [ -n "$heavy_others" ]; then
    [ -z "$cap" ] || return 1
    [ "$running" -le "$heavy_others" ] || return 1
  elif [ -n "$cap" ] && [ "$cap" -lt "$max_light" ]; then
    max_light=$((cap + 1))
  fi
  # A release (push mode, run-push.sh) runs one workflow at a time on the machine: it is not
  # counted against the light places, only against the load and the memory.
  if [ "$EVENT" = pull_request ]; then
    [ "$running" -lt "$max_light" ] || return 1
  fi
  # pick-light.sh -probe asks only whether there is room: nothing starts and nothing is recorded.
  [ -z "${probe:-}" ] || return 0
  # The gap: from the start recorded last (milliseconds), under the lock of admit.
  last="$QD/light.last"
  now_ms="$(date +%s%3N)"
  prev=0
  if [ -s "$last" ]; then prev="$(cat "$last")"; elif [ -e "$last" ]; then prev=$(($(stat -c %Y "$last") * 1000)); fi
  [ $((now_ms - prev)) -ge $((${OWNCI_LIGHT_GAP:-10} * 1000)) ] || return 1
  echo "$now_ms" > "$last"
  admitted_ms="$now_ms"
  return 0
}

# admit: room, under the machine's one admission lock.
# shellcheck disable=SC2154 # as above
admit() {
  exec 5> "$QD/admit.lock"
  flock 5
  admit_rc=1
  admitted_ms=""
  if room; then
    admit_rc=0
    # The admissions of the machine, one line each: the recorded start (ms), the mode, the workflow, the
    # pull request, and the seconds since its round handed it out ("-": no round did, or it is a second
    # start of the same one). wait-times.sh reads them.
    admitted_s="$(date +%s)" # run-workflow.sh counts its run time from here
    ready="${OWNCI_READY:-${OWNCI_HOST_SINCE:-}}"
    if [ -z "$ready" ] || [ "$EVENT" != pull_request ] || [ "${OWNCI_DISK_REQUEUE:-0}" -gt 0 ]; then
      ready=-
    else
      ready=$((admitted_s - ready))
      [ "$ready" -ge 0 ] || ready=0
    fi
    echo "${admitted_ms:-$(date +%s%3N)} $mode $wf ${PR:-0} $ready" >> "$QD/admitted.log"
    [ -z "$heavy_others" ] || [ "$mode" != light ] || echo "$heavy_others" > "$QD/heavy/$$"
    : > "$QD/running/$$"
  fi
  flock -u 5
  exec 5>&-
  return "$admit_rc"
}

# wait_lock <name> <what> <command>...: waits until <command> takes a lock of this machine. A workflow
# that was admitted and waits here holds no place: its running ticket goes, and the machine starts
# another one. The waiters of a lock have tickets of their own ($QD/lock-waits/<name>), and only the first
# one, in the order of the queue, tries. It takes its place back at once, not through a second
# admission: one that holds a lock and waits for a place could wait for ever behind others that hold
# the places and wait for its lock. So the machine runs, for a while, at most one workflow over its
# limit for each lock that was waited for. The mark of a heavy workflow stays: few others may start
# meanwhile, as when it runs. elsewhere (run-workflow.sh) ends a workflow that another machine can take.
# shellcheck disable=SC2154 # as above
wait_lock() {
  lock_line="$QD/lock-waits/$1"
  lock_what="$2"
  shift 2
  mkdir -p "$lock_line"
  lock_ticket="$lock_line/${ticket##*/}"
  : > "$lock_ticket"
  gave_back=0
  until [ "$(first_ticket "$lock_line")" = "${ticket##*/}" ] && "$@"; do
    elsewhere "$lock_what"
    if [ "$gave_back" = 0 ]; then
      echo "run-workflow: $wf waits for $lock_what on this machine and gives its place back meanwhile"
      rm -f "$QD/running/$$"
      gave_back=1
    fi
    sleep 3
  done
  [ "$gave_back" = 0 ] || : > "$QD/running/$$"
  rm -f "$lock_ticket"
}

# lock_folder <folder>: takes the lock that is a folder with the pid of its holder; a holder that is
# gone frees it.
lock_folder() {
  if ! mkdir "$1" 2> /dev/null; then
    o="$(cat "$1/pid" 2> /dev/null)"
    [ -n "$o" ] && ! kill -0 "$o" 2> /dev/null || return 1
    rm -rf "$1"
    mkdir "$1" 2> /dev/null || return 1
  fi
  echo "$$" > "$1/pid"
}

# wait_turn waits until this workflow is admitted, or until it gives its place up (moved: the
# machine that can start it now, or the common line), then removes its ticket.
# shellcheck disable=SC2154 # as above
wait_turn() {
  waited=0
  moved=""
  # A host ticket has waited as long as the head's host work, on whatever machine (host-run.sh).
  if [ "$mode" = host ] && [ -n "${OWNCI_HOST_SINCE:-}" ]; then touch -d "@$OWNCI_HOST_SINCE" "$ticket"; fi
  # Not all at the same second: the workflows of a head began to wait together.
  repick="${OWNCI_HOST_REPICK:-0}"
  repick_at=$((repick + $$ % (repick / 4 + 1)))
  while :; do
    # OWNCI_PASS_WAITING_HEAVY: while a heavy workflow runs, a ticket of a heavy workflow cannot start; a light
    # workflow does not wait behind it (the heavy one is first again as soon as the running one ends).
    skip=""
    if [ -z "$heavy_others" ] && [ "$mode" = light ] && [ -n "$(ls "$QD/heavy" 2> /dev/null)" ]; then
      skip="$(awk '$1 !~ /^#/ && NF >= 2 {s = $1; sub(/\.ya?ml$/, "", s); printf "%s|", s}' "${here:-/opt/ownci/src}/heavy-workflows.txt" 2> /dev/null)"
    fi
    first="$(first_ticket "$q" "$skip")"
    if [ "$first" = "${ticket##*/}" ] && admit; then break; fi
    if [ "$mode" = host ] && [ "$repick" -gt 0 ] && [ "${OWNCI_DISK_REQUEUE:-0}" -eq 0 ] && [ "$waited" -ge "$repick_at" ]; then
      repick_at=$((waited + repick))
      moved="$(sh "$here/pick-host.sh" -free "$PR" "${OWNCI_HOST_SINCE:-0}" "${OWNCI_HOST_AT:-}" 2> /dev/null || true)"
      if [ -n "$moved" ]; then break; fi
    fi
    if [ "$mode" = light ] && [ -n "${OWNCI_TURN:-}" ] && [ "${OWNCI_DISK_REQUEUE:-0}" -eq 0 ] && [ "$waited" -ge "${OWNCI_TURN_WAIT:-90}" ]; then
      moved="the common line"
      break
    fi
    [ $((waited % 300)) -ne 0 ] || echo "run-workflow: $wf waits in the queue of $mode workflows (${waited}s)"
    sleep 2
    waited=$((waited + 2))
  done
  rm -f "$ticket"
}
