#!/bin/sh
# queue.sh: the queue of one machine, sourced by run-workflow.sh, test-queue.sh and
# test-handover.sh. It reads mode (light or host), PR, wf, EVENT, heavy_others, q (the queue
# folder of the mode), ticket (this workflow's ticket in it), QD (the state folder,
# /var/lib/ci/queue), HOST_LOCK, and run, port and here (the run folder, the workflow's port,
# the folder of the scripts) when it may hand a waiting workflow to another machine (move_on).
#
# A workflow starts when its ticket is the first one and the machine has room (room). Admission
# is one at a time on the machine (admit, $QD/admit.lock): the caps are checked, the start time is
# recorded and the workflow is counted (running, heavy) under that one lock, for the workflows
# of this machine's runs and those another machine starts here (light-remote.sh) alike, so two
# workflows that both take themselves for the first cannot start together.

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
    # The light workflows go first (ruling 275: the install is no gate for a merge): an install
    # starts only when no light workflow waits on this machine.
    if [ -n "$(ls "$QD/light" 2> /dev/null)" ]; then
      return 1
    fi
    # And only when every light workflow of its own run has queued, here or on another machine
    # (a mark in $run/queued: wait_turn, light-remote.sh, and run-pr.sh when one ends): run-pr.sh
    # starts the install first, and on 9 December it took the machine before the run's light
    # workflows were in the queue; beside an install only 6 of them run.
    if [ -n "${run:-}" ] && [ -s "$run/light-workflows.txt" ]; then
      while read -r l; do
        [ -z "$l" ] || [ -e "$run/queued/${l%.y*ml}" ] || return 1
      done < "$run/light-workflows.txt"
    fi
    exec 6> "$HOST_LOCK"
    flock -n 6 || return 1
    return 0
  fi
  # While an install check runs (it holds host.lock), the light workflows leave it room: on
  # pull request 9493 the install's 40-minute limit ran out at a 1-minute load of 35 to 47,
  # with the kit core one release short of Ready. Then at most OWNCI_MAX_LIGHT_BESIDE_HOST (6)
  # light workflows run and the load limit is OWNCI_MAX_LOAD_BESIDE_HOST (16).
  # No new light workflow while the 1-minute load is above the machine's cores (measured 10:52:
  # ci-runner-1 at load 29 on 16 cores with 10 places).
  max_load="${OWNCI_MAX_LOAD:-$(nproc)}"
  max_light="${OWNCI_MAX_LIGHT:-10}"
  exec 4> "$HOST_LOCK"
  if ! flock -n 4; then
    max_load="${OWNCI_MAX_LOAD_BESIDE_HOST:-16}"
    max_light="${OWNCI_MAX_LIGHT_BESIDE_HOST:-6}"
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
  elif [ -n "$cap" ]; then
    max_light=$((cap + 1))
  fi
  # A release (push mode, run-push.sh) runs one workflow at a time on the machine: it is not
  # counted against the light places, only against the load and the memory.
  if [ "$EVENT" = pull_request ]; then
    [ "$running" -lt "$max_light" ] || return 1
  fi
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
admit() {
  exec 5> "$QD/admit.lock"
  flock 5
  admit_rc=1
  admitted_ms=""
  if room; then
    admit_rc=0
    # The admissions of the machine, one line each: the recorded start (ms), the mode, the workflow.
    echo "${admitted_ms:-$(date +%s%3N)} $mode $wf" >> "$QD/admitted.log"
    [ -z "$heavy_others" ] || [ "$mode" != light ] || echo "$heavy_others" > "$QD/heavy/$$"
    : > "$QD/running/$$"
  fi
  flock -u 5
  exec 5>&-
  return "$admit_rc"
}

# move_on: a light workflow of a pull request that waits here asks pick-light.sh again; when
# another machine has more room, it gives up its ticket and goes there as run-pr.sh would have
# sent it (light-remote.sh, the same port and the same output). Only a workflow run-pr.sh started
# here may (OWNCI_MAY_MOVE=1), once: light-remote.sh and a workflow it runs here never move again.
# On 9 December 12 light workflows of a head waited 31 minutes here at load 17 while the light
# machine stood idle: run-pr.sh asks pick-light.sh only when a workflow starts.
move_on() {
  [ "${OWNCI_MAY_MOVE:-}" = 1 ] && [ "$mode" = light ] && [ "$EVENT" = pull_request ] || return 0
  target="$(sh "$here/pick-light.sh" 2> /dev/null)" || return 0
  [ -n "$target" ] && [ "$target" != "$(hostname)" ] || return 0
  echo "run-workflow: $wf waited ${waited}s here; $target has more room: it moves there (light-remote.sh)"
  rm -f "$ticket"
  unset OWNCI_MAY_MOVE
  exec sh "$here/light-remote.sh" "$run" "$wf" "$port" "$target"
}

# queued_all <run folder>: marks every light workflow of the run queued. run-pr.sh calls it when
# its xargs has ended: a workflow not started by then never queues here (relight.sh ends the
# xargs; beyond OWNCI_PARALLEL the last ones start only as others end), and room would keep
# the install of the run out for ever.
queued_all() {
  mkdir -p "$1/queued"
  while read -r qw; do
    [ -z "$qw" ] || : > "$1/queued/${qw%.y*ml}"
  done < "$1/light-workflows.txt"
}

# wait_turn waits until this workflow is admitted, then removes its ticket. A light workflow
# marks itself queued in its run first (room, the install of the run). At each notice
# (OWNCI_WAIT_NOTICE, 300 seconds) it says it waits and may move to another machine (move_on).
wait_turn() {
  waited=0
  notice="${OWNCI_WAIT_NOTICE:-300}"
  if [ "$mode" = light ] && [ -n "${run:-}" ]; then
    mkdir -p "$run/queued"
    : > "$run/queued/${wf%.y*ml}"
  fi
  while :; do
    for t in "$q"/*; do
      [ -e "$t" ] || continue
      p="$(printf '%s' "${t##*/}" | cut -d_ -f3)"
      kill -0 "$p" 2> /dev/null || rm -f "$t"
    done
    # The order: $QD/priority (poll.sh) first, in its order, read at every turn,
    # then the ticket's own priority.
    first="$(ls "$q" | awk -F_ -v pf="$QD/priority" '
      BEGIN { n = 0; while ((getline l < pf) > 0) { gsub(/[^0-9]/, "", l); if (l != "" && !(l in at)) at[l] = ++n } }
      { pr = $2 + 0; k = (pr > 0 && (pr in at)) ? sprintf("0.0%04d", at[pr]) : $1; print k "\t" $0 }' | sort | head -n 1 | cut -f2)"
    if [ "$first" = "${ticket##*/}" ] && admit; then break; fi
    if [ $((waited % notice)) -eq 0 ]; then
      echo "run-workflow: $wf waits in the queue of $mode workflows (${waited}s)"
      [ "$waited" -eq 0 ] || move_on
    fi
    sleep 2
    waited=$((waited + 2))
  done
  rm -f "$ticket"
}
