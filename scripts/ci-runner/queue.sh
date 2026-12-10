#!/bin/sh
# queue.sh: the queue of one machine, sourced by run-workflow.sh and by test-queue.sh. It reads
# mode (light or host), PR, wf, EVENT, heavy_others, q (the queue folder of the mode), ticket
# (this workflow's ticket in it), QD (the state folder, /var/lib/ci/queue) and HOST_LOCK.
#
# A workflow starts when its ticket is the first one and the machine has room (room): a light
# one while the 1-minute load is under the machine's vCPUs and no host workflow is in its
# bring-up, a host one while the load is under half the vCPUs (with the caps below), and either
# only while the machine does not wait on its disk (io_pressure). Admission
# is one at a time on the machine (admit, $QD/admit.lock): the caps are checked, the start time is
# recorded and the workflow is counted (running, heavy) under that one lock, for the workflows
# of this machine's runs and those another machine starts here (light-remote.sh) alike, so two
# workflows that both take themselves for the first cannot start together.

# shellcheck disable=SC2154 # the caller sets the variables named above
room() {
  free_kb="$(awk '$1 == "MemAvailable:" {print $2}' /proc/meminfo)"
  [ "$free_kb" -gt $(( ${OWNCI_MIN_FREE_GB:-16} * 1024 * 1024 )) ] || return 1
  # The machine's vCPUs and its 1-minute load (OWNCI_VCPUS and OWNCI_LOADAVG only for the tests).
  vcpus="${OWNCI_VCPUS:-$(nproc)}"
  load="$(awk '{print int($1)}' "${OWNCI_LOADAVG:-/proc/loadavg}")"
  # No start, light or host, while the machine waits on its disk: some task waited for it in
  # OWNCI_MAX_IO_PRESSURE (25; a host workflow: 10) per cent or more of the last 10 seconds. On
  # 4 December the machines stood at a load of 34 with 2 of 16 cores busy: the load was disk wait
  # (iowait 25 to 39 %, "some avg10" 38 %, about 900 synchronous writes a second on the system
  # disk, 119 of 125 GB of memory free), which the load rule below reads as work. When the file
  # cannot be read the load rule alone decides, and the log says so once. Bounded as the load
  # rule is: a host workflow that waited OWNCI_HOST_LOAD_WAIT (1800) seconds in the queue starts
  # under the light workflows' limit, so a steady disk load that light workflows still start
  # beside never holds it for ever (fourth review of pull request 9653, I2). room_why names the
  # rule that refused, for wait_turn's line.
  room_why=""
  io_max="${OWNCI_MAX_IO_PRESSURE:-25}"
  if [ "$mode" = host ] && [ "${waited:-0}" -lt "${OWNCI_HOST_LOAD_WAIT:-1800}" ]; then io_max="${OWNCI_MAX_IO_PRESSURE:-10}"; fi
  io="$(io_pressure)"
  if [ "$io" = unknown ]; then
    [ -n "${io_said:-}" ] || echo "run-workflow: $wf: ${OWNCI_PSI_IO:-/proc/pressure/io} cannot be read: the load rule alone decides its start"
    io_said=1
  else
    [ "$io" -lt "$io_max" ] || { room_why="the machine waits on its disk: io pressure $io %, limit $io_max %"; return 1; }
  fi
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
    # A host workflow (two regions of the local pack: the install, the mesh test, the registry
    # test) starts only while the 1-minute load is under half the vCPUs. On 4 December 11 of 21
    # started at a load of 8 or more (up to 33) and the loads peaked at 13 to 69; at 31 a
    # "docker run --rm" took 37 s instead of 0.4 s: act's own Docker calls passed their
    # deadlines and failed jobs that had passed. OWNCI_HOST_MAX_LOAD can only lower it.
    # Bounded: light workflows may keep the load between half the vCPUs and the vCPUs for hours,
    # so after OWNCI_HOST_LOAD_WAIT (1800) seconds in the queue (wait_turn's waited) a host
    # workflow starts under the light workflows' limit, the vCPUs.
    host_max=$((vcpus / 2))
    [ "${OWNCI_HOST_MAX_LOAD:-$host_max}" -ge "$host_max" ] || host_max="$OWNCI_HOST_MAX_LOAD"
    [ "${waited:-0}" -lt "${OWNCI_HOST_LOAD_WAIT:-1800}" ] || host_max="$vcpus"
    [ "$load" -lt "$host_max" ] || { room_why="load $load, limit $host_max"; return 1; }
    exec 6> "$HOST_LOCK"
    flock -n 6 || return 1
    return 0
  fi
  # While an install check runs (it holds host.lock), the light workflows leave it room: on
  # pull request 9493 the install's 40-minute limit ran out at a 1-minute load of 35 to 47,
  # with the kit core one release short of Ready. Then at most OWNCI_MAX_LIGHT_BESIDE_HOST (6)
  # light workflows run and the load limit is OWNCI_MAX_LOAD_BESIDE_HOST (16).
  # No new light workflow while the 1-minute load is at or above the machine's vCPUs, whatever
  # a machine's own limit says (measured 10:52: ci-runner-1 at load 29 on 16 cores with 10
  # places; 4 December: ci-runner-3, allowed 32, at load 31).
  max_load="${OWNCI_MAX_LOAD:-$vcpus}"
  max_light="${OWNCI_MAX_LIGHT:-10}"
  exec 4> "$HOST_LOCK"
  if ! flock -n 4; then
    max_load="${OWNCI_MAX_LOAD_BESIDE_HOST:-16}"
    max_light="${OWNCI_MAX_LIGHT_BESIDE_HOST:-6}"
  else
    flock -u 4
  fi
  exec 4>&-
  [ "$max_load" -le "$vcpus" ] || max_load="$vcpus"
  [ "$load" -lt "$max_load" ] || { room_why="load $load, limit $max_load"; return 1; }
  # Nor while a host workflow is in its bring-up: the first OWNCI_HOST_BRINGUP (600) seconds
  # after its admission ($QD/host.bringup: "<end in ms> <pid>", written by admit), while its
  # process lives. The load it is about to add does not show in the 1-minute load yet (4
  # December: its first 10 minutes took the load from 4 to 18, from 15 to 47).
  if [ -s "$QD/host.bringup" ]; then
    read -r bringup_end bringup_pid < "$QD/host.bringup" || true
    if [ -n "${bringup_pid:-}" ] && kill -0 "$bringup_pid" 2> /dev/null && [ "$(date +%s%3N)" -lt "${bringup_end:-0}" ]; then
      return 1
    fi
  fi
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

# io_pressure: the share of the last 10 seconds in which some task of the machine waited for its
# disk ("some avg10" of /proc/pressure/io; OWNCI_PSI_IO only for the tests), in whole percent, or
# "unknown" when the file is not there or cannot be read (a kernel without pressure stall
# information).
io_pressure() {
  io_v="$(awk '$1 == "some" { for (i = 2; i <= NF; i++) if ($i ~ /^avg10=[0-9]+(\.[0-9]+)?$/) { print int(substr($i, 7)); exit } }' "${OWNCI_PSI_IO:-/proc/pressure/io}" 2> /dev/null)" || io_v=""
  case "$io_v" in '' | *[!0-9]*) echo unknown ;; *) echo "$io_v" ;; esac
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
    # A host workflow's bring-up: no light workflow starts beside it until its end (room).
    [ "$mode" != host ] || echo "$((${admitted_ms:-$(date +%s%3N)} + ${OWNCI_HOST_BRINGUP:-600} * 1000)) $$" > "$QD/host.bringup"
    : > "$QD/running/$$"
  fi
  flock -u 5
  exec 5>&-
  return "$admit_rc"
}

# wait_turn waits until this workflow is admitted, then removes its ticket.
wait_turn() {
  waited=0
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
    room_why=""
    if [ "$first" = "${ticket##*/}" ] && admit; then break; fi
    [ $((waited % 300)) -ne 0 ] || echo "run-workflow: $wf waits in the queue of $mode workflows (${waited}s${room_why:+; $room_why})"
    sleep 2
    waited=$((waited + 2))
  done
  rm -f "$ticket"
}
