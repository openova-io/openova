#!/bin/sh
# sweep.sh: sweep_leftovers, sourced by run-workflow.sh (before each attempt of a workflow) and
# by test-sweep.sh. It reads QD (the queue folder, /var/lib/ci/queue), HOST_LOCK
# (/var/lib/ci/host.lock), wf, and cnames (the fixed container names of this workflow, whose
# locks this run holds: take_lock in run-workflow.sh).
#
# The containers of dead runs go; never a container of a run in progress on this machine. A run
# in progress is known by its process, whoever started it, and its age is how long ago it was
# admitted, not how long it waited before (a run that only waits owns no container):
#   - an `ownci watch` (the act run of a workflow, started after its admission): its age (ps
#     etimes);
#   - a live process with a mark in $QD/running (queue.sh's admit writes one when it admits a
#     workflow, light or host, or a command started through the queue by hand): the mark's age
#     (its time of change);
#   - a process that has the host lock $HOST_LOCK open while it is locked (/proc/<pid>/fd): the
#     host run and its children, also one that took the lock without the queue: its mark's age
#     when it has one, else its own.
# A ticket that waits in the queue ($QD/host, $QD/light) is no run in progress: a waiting
# workflow opens the host lock only inside queue.sh's admit, to try it, and closes it again when
# it is not its turn; the host lock's holders are looked for under that same admission lock
# ($QD/admit.lock), so a try is never seen.
# This process (the workflow that sweeps) and its descendants are not counted: its children
# inherit its descriptors (its `docker events` holds the host lock of a host run), and what its
# own earlier attempt left still goes. A container goes when it is neither an act job container
# (act-*) nor a registry cache (ownci-regcache-*) and was created more than 60 s before the
# oldest run in progress was admitted. A container of a fixed name of this workflow (cnames)
# goes whatever its age: this run holds that name's lock, and every job the runner starts takes
# it (run-workflow.sh), so no run in progress owns it; intent-lock-apiserver.yaml leaves lock-k3s
# after every run, and a kept one fails the next run "container name already in use" (9517).
# The sweep removes containers only (docker rm -f, without -v): no volume and no network.
#
# Before 4 December only an `ownci watch` counted: on ci-runner-2 the light workflow
# check-no-credential-prefix-logging.yaml of pull request 9651 removed the registry
# handover-parent-registry of a host job started by hand through the queue (a ticket, a mark, the
# host lock, no watch) 16 minutes into that job, which then failed "no route to host".

# sweep_age <pid>: the seconds since the process started; nothing when it is gone.
sweep_age() {
  ps -o etimes= -p "$1" 2> /dev/null | tr -d ' '
}

# sweep_mine: this process and its descendants, one pid per line.
sweep_mine() {
  ps -e -o pid= -o ppid= 2> /dev/null | awk -v me="$$" '{ parent[$1] = $2 } END {
    mine[me] = 1
    for (more = 1; more;) {
      more = 0
      for (p in parent) if (!(p in mine) && (parent[p] in mine)) { mine[p] = 1; more = 1 }
    }
    for (p in mine) print p
  }'
}

# sweep_runs: "<pid> <seconds since it was admitted>" of every run in progress, one per line.
sweep_runs() {
  sr_now="$(date +%s)"
  for p in $(ps -eo pid=,args= 2> /dev/null | awk '$2 ~ /(^|\/)ownci$/ && $3 == "watch" {print $1}'); do
    echo "$p $(sweep_age "$p")"
  done
  for m in "$QD/running/"*; do
    [ -e "$m" ] || continue
    kill -0 "${m##*/}" 2> /dev/null || continue
    t="$(stat -c %Y "$m" 2> /dev/null)" || continue
    echo "${m##*/} $((sr_now - t))"
  done
  # Under the machine's admission lock (queue.sh admit), which a waiting workflow holds while it
  # tries the host lock: a minute at most, then without it; without the queue folder, without it.
  { flock -w 60 8 || :; sweep_held; } 8>> "$QD/admit.lock" 2> /dev/null || sweep_held
}

# sweep_held: "<pid> <age>" of every process without a mark in $QD/running that has the host
# lock open while it is locked (/proc/<pid>/fd), with its own age.
sweep_held() {
  if ! (flock -n 9) 9>> "$HOST_LOCK" 2> /dev/null; then
    for p in $(find /proc/[0-9]*/fd -maxdepth 1 -lname "$HOST_LOCK" 2> /dev/null | cut -d/ -f3 | sort -u); do
      [ ! -e "$QD/running/$p" ] || continue
      echo "$p $(sweep_age "$p")"
    done
  fi
  return 0
}

# sweep_oldest: the largest age of the "<pid> <age>" lines it reads, this process and its
# descendants left out; 0 when there is none.
sweep_oldest() {
  so_mine=" $(sweep_mine | tr '\n' ' ')"
  so=0
  while read -r p a; do
    case "$so_mine" in *" $p "*) continue ;; esac
    if [ -n "${a:-}" ] && [ "$a" -gt "$so" ]; then so="$a"; fi
  done
  echo "$so"
}

# shellcheck disable=SC2154 # wf and cnames are the caller's
sweep_leftovers() {
  now="$(date +%s)"
  cutoff=$((now - $(sweep_runs | sweep_oldest) - 60))
  docker ps -a --format '{{.ID}} {{.Names}} {{.CreatedAt}}' 2> /dev/null | awk '$2 !~ /^act-/ && $2 !~ /^ownci-regcache-/' |
    while read -r id name created; do
      c="$(date -d "$(printf '%s' "$created" | awk '{print $1, $2, $3}')" +%s 2> /dev/null)" || continue
      fixed=false
      for n in $cnames; do
        if [ "$n" = "$name" ]; then fixed=true; fi
      done
      if [ "$c" -lt "$cutoff" ]; then
        docker rm -f "$id" > /dev/null 2>&1 && echo "run-workflow: removed the leftover container $name (created $created, before every run in progress here)"
      elif [ "$fixed" = true ]; then
        docker rm -f "$id" > /dev/null 2>&1 && echo "run-workflow: removed the leftover container $name (a fixed name of $wf)"
      fi
    done
  return 0
}
