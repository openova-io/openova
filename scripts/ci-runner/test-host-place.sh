#!/bin/sh
# test-host-place.sh: where a host workflow (host-jobs.txt) runs, on check machines that are folders of
# this one: each has its own queue, host.lock and machine.env; a stand-in for ssh runs a command
# "on" the machine of its address. The real pick-host.sh, host-run.sh and queue.sh run.
#   1. pick-host.sh: the machine it names, for each thing a machine is judged by.
#   2. wait_turn: a waiting host workflow leaves its queue only for a machine that can start it now.
#   3. host-run.sh: three heads with three host workflows each on three machines; each workflow runs
#      once, never two at a time on a machine, more than one machine is used, nothing waits forever.
#   4. the wait behind light workflows (OWNCI_HOST_MAX_WAIT) is paid once by a head.
#   5. a workflow that waits on one machine is brought to the one that comes free, and the time the
#      head has waited counts there too, before a light workflow that waits there.
# Prints each case; exits 1 on any failure. Takes about a minute (flock and GNU date).
set -u
here="$(cd "$(dirname "$0")" && pwd)"

if [ "${1:-}" = work ]; then
  # work <workflow> <seconds>: what run-workflow.sh does around the queue, on the machine of
  # OWNCI_CI: ticket, turn, the workflow itself (a sleep, holding host.lock), end.
  wf="$2"
  mode=host EVENT=pull_request heavy_others=""
  QD="$OWNCI_CI/queue"
  # shellcheck disable=SC2034 # queue.sh reads them
  HOST_LOCK="$OWNCI_CI/host.lock"
  q="$QD/host"
  ticket="$q/1.0_$(printf '%07d' "$PR")_$$_$wf"
  : > "$ticket"
  # shellcheck source=queue.sh
  . "$here/queue.sh"
  wait_turn
  if [ -n "$moved" ]; then
    echo "$PR $wf left $OWNCI_ME for $moved" >> "$LAB/moves"
    exit 77
  fi
  # A folder is made by one process only: a second workflow on this machine is seen here.
  mkdir "$OWNCI_CI/busy" 2> /dev/null || echo "$PR $wf $OWNCI_ME" >> "$LAB/overlap"
  sleep "$3"
  rmdir "$OWNCI_CI/busy" 2> /dev/null
  echo "$PR $wf $OWNCI_ME" >> "$LAB/ran"
  rm -f "$QD/running/$$"
  exit 0
fi

LAB="$(mktemp -d)"
export LAB
rc=0
pids=""
stop_all() {
  # shellcheck disable=SC2086 # one process id per word
  [ -z "$pids" ] || kill $pids 2> /dev/null
  pids=""
}
trap 'stop_all; rm -rf "$LAB"' EXIT
mkdir -p "$LAB/bin" "$LAB/src"
echo key > "$LAB/key"

# ssh: the last two arguments are root@<address> and the command.
cat > "$LAB/bin/ssh" << 'EOF'
#!/bin/sh
while [ "$#" -gt 2 ]; do shift; done
m="${1#root@}"
[ ! -e "$LAB/$m/down" ] || exit 255
OWNCI_CI="$LAB/$m/ci" OWNCI_MACHINE_ENV="$LAB/$m/machine.env" OWNCI_ME="$m"
export OWNCI_CI OWNCI_MACHINE_ENV OWNCI_ME
eval "$(printf '%s' "$2" | sed "s#/opt/ownci/src#$LAB/src#g")"
EOF
chmod +x "$LAB/bin/ssh"
cp "$here/pick-host.sh" "$here/host-run.sh" "$here/queue.sh" "$here/heavy-workflows.txt" "$LAB/src/"
# The two that host-run.sh starts: the workflow on this machine, and on another one.
cat > "$LAB/src/run-workflow.sh" << 'EOF'
#!/bin/sh
exec sh "$LAB/src/test-host-place.sh" work "$2" "${WORK:-2}"
EOF
cat > "$LAB/src/light-remote.sh" << 'EOF'
#!/bin/sh
[ "$5" = host ] || exit 9
OWNCI_CI="$LAB/$4/ci" OWNCI_MACHINE_ENV="$LAB/$4/machine.env" OWNCI_ME="$4"
export OWNCI_CI OWNCI_MACHINE_ENV OWNCI_ME
exec sh "$LAB/src/run-workflow.sh" "$1" "$2" host "$3"
EOF
cp "$here/test-host-place.sh" "$LAB/src/"

export PATH="$LAB/bin:$PATH" OWNCI_KEY="$LAB/key" OWNCI_MACHINES="$LAB/machines"
export OWNCI_ME=a OWNCI_CI="$LAB/a/ci" OWNCI_MACHINE_ENV="$LAB/a/machine.env" OWNCI_MIN_FREE_GB=0
unset OWNCI_HOST_MAX_WAIT OWNCI_DISK_REQUEUE OWNCI_HOST_REPICK OWNCI_HOST_SINCE

# fresh: three idle machines, a (this one), b and c.
fresh() {
  rm -rf "$LAB/a" "$LAB/b" "$LAB/c" "$LAB/at" "$LAB/ran" "$LAB/moves" "$LAB/overlap"
  for m in a b c; do
    mkdir -p "$LAB/$m/ci/queue/light" "$LAB/$m/ci/queue/host" "$LAB/$m/ci/queue/running" "$LAB/$m/ci/queue/heavy"
    : > "$LAB/$m/ci/.installed"
    echo 'OWNCI_MIN_FREE_GB=0' > "$LAB/$m/machine.env"
  done
  printf '# name address role\na a\nb b\nc c\n' > "$LAB/machines"
  : > "$LAB/ran"
  : > "$LAB/moves"
  : > "$LAB/overlap"
}
# queued <machine>: a host workflow waits there; light <machine>: a light one (this process stands in).
queued() { : > "$LAB/$1/ci/queue/host/1.0_0000009_$$_x"; }
light() { : > "$LAB/$1/ci/queue/light/1.0_0000009_$$_l"; }
# running <machine> [seconds]: a host workflow runs there, for that long or until stop_all.
running() {
  flock "$LAB/$1/ci/host.lock" sleep "${2:-60}" &
  pids="$pids $!"
  n=0
  while flock -n "$LAB/$1/ci/host.lock" true && [ "$n" -lt 50 ]; do
    sleep 0.1
    n=$((n + 1))
  done
}
# want <what> <the machine or machines that are right> <pick-host.sh's arguments>
want() {
  what="$1"
  right="$2"
  shift 2
  got="$(sh "$LAB/src/pick-host.sh" "$@")"
  [ -n "$got" ] || got=none
  case " $right " in
    *" $got "*) echo "ok: $what: $got" ;;
    *)
      echo "FAILED: $what: $got, not $right"
      rc=1
      ;;
  esac
}
verdict() { # <what> <0 = as it must be>
  if [ "$2" -eq 0 ]; then echo "ok: $1"; else
    echo "FAILED: $1"
    rc=1
  fi
}

# 1. The machine that is named.
now="$(date +%s)"
old=$((now - 1300))
fresh
want "all free: this machine" a 7 "$now"
want "all free, for one that waits here" "b c" -free 7 "$now"
running a
want "a host workflow runs here: another machine" "b c" 7 "$now"
queued b
want "... and one waits on b" c 7 "$now"
light c
want "... and light ones wait on c, the head is young" c 7 "$now"
want "... for one that waits here: none would start it now" none -free 7 "$now"
want "... but the head's host work has waited its time" c -free 7 "$old"
touch "$LAB/c/ci/queue/drain"
want "... and c is kept free" none -free 7 "$old"
rm "$LAB/c/ci/queue/drain"
echo 8 > "$LAB/c/ci/queue/host.hold"
want "... and c holds host work for another pull request" none -free 7 "$old"
want "... which is this one" c -free 8 "$old"
rm "$LAB/c/ci/queue/host.hold" "$LAB/c/ci/.installed"
want "... and c is not installed" none -free 7 "$old"
: > "$LAB/c/ci/.installed"
echo 'OWNCI_MIN_FREE_GB=9999999' > "$LAB/c/machine.env"
want "... and c has no memory" none -free 7 "$old"
echo 'OWNCI_MIN_FREE_GB=0' > "$LAB/c/machine.env"
: > "$LAB/c/down"
want "... and c does not answer" none -free 7 "$old"
rm "$LAB/c/down"
printf 'a a\nb b\nc c light\n' > "$LAB/machines"
want "... and c is the machine for light work" none -free 7 "$old"
stop_all
wait 2> /dev/null

fresh
: > "$LAB/b/down"
: > "$LAB/c/down"
running a
want "no other machine answers: this one" a 7 "$now"
rm "$OWNCI_MACHINES"
want "no list of machines: this one" a 7 "$now"
stop_all
wait 2> /dev/null

fresh
mkdir "$LAB/at"
echo a > "$LAB/at/first"
want "a sibling was just given this machine" "b c" 7 "$now" "$LAB/at"
echo b > "$LAB/at/second"
want "... and another one b" c 7 "$now" "$LAB/at"
echo c > "$LAB/at/third"
want "... and another one c" a 7 "$now" "$LAB/at"

# 2. A host workflow that waits here (a host workflow runs here).
# waits <seconds> <variable=value...>: how the one that waits ended; 124 = it still waits.
waits() {
  secs="$1"
  shift
  env PR=7 "$@" timeout "$secs" sh "$LAB/src/test-host-place.sh" work w 0
  code=$?
}
fresh
running a
waits 20 OWNCI_HOST_REPICK=2
[ "$code" -eq 77 ] && [ -z "$(ls "$LAB/a/ci/queue/host")" ]
verdict "waiting here, b and c free: the ticket is given up (exit $code)" $?
waits 7 OWNCI_HOST_REPICK=0
[ "$code" -eq 124 ]
verdict "without OWNCI_HOST_REPICK it stays (exit $code)" $?
waits 7 OWNCI_HOST_REPICK=2 OWNCI_DISK_REQUEUE=1
[ "$code" -eq 124 ]
verdict "one that already ran here stays (exit $code)" $?
queued b
queued c
waits 7 OWNCI_HOST_REPICK=2
[ "$code" -eq 124 ]
verdict "no machine is free: it keeps its place (exit $code)" $?
stop_all
wait 2> /dev/null

# 3. Three heads, three host workflows each, all from machine a.
heads() { # <first pull request> <last> <seconds each works>
  h="$1"
  while [ "$h" -le "$2" ]; do
    mkdir -p "$LAB/run-$h"
    echo "PR=$h" > "$LAB/run-$h/head.env"
    for w in x y z; do
      env PR="$h" WORK="$3" OWNCI_HOST_REPICK=2 OWNCI_HOST_SINCE="${since:-$(date +%s)}" \
        sh "$LAB/src/host-run.sh" "$LAB/run-$h" "$w.yaml" 1 > /dev/null 2>&1 &
      pids="$pids $!"
    done
    h=$((h + 1))
  done
}
ended() { # <how many workflows> <seconds at most>
  n=0
  while [ "$(wc -l < "$LAB/ran")" -lt "$1" ] && [ "$n" -lt "$2" ]; do
    sleep 1
    n=$((n + 1))
  done
}
fresh
heads 1 3 4
ended 9 90
sort "$LAB/ran" | sed 's/^/  /'
sed 's/^/  /' "$LAB/moves"
[ "$(cut -d' ' -f1,2 "$LAB/ran" | sort -u | wc -l)" -eq 9 ] && [ "$(wc -l < "$LAB/ran")" -eq 9 ]
verdict "nine host workflows of three heads each ran once (${n}s)" $?
[ ! -s "$LAB/overlap" ]
verdict "never two host workflows at a time on a machine" $?
[ "$(cut -d' ' -f3 "$LAB/ran" | sort -u | wc -l)" -eq 3 ]
verdict "all three machines were used" $?
stop_all
wait 2> /dev/null

# 4. One machine, a light workflow always waits: the three host workflows of a head wait 6 s
# together (OWNCI_HOST_MAX_WAIT here), not 6 s each after the end of the one before.
fresh
echo 'a a' > "$LAB/machines"
light a
export OWNCI_HOST_MAX_WAIT=6
began="$(date +%s)"
heads 1 1 5
ended 1 60
[ $(($(date +%s) - began)) -ge 6 ]
verdict "the first waits its time behind the light workflow" $?
ended 3 60
# 6 + 3 x 5 and the queue's 2-second steps; paid three times it is 6 + 5 + 6 + 5 + 6 + 5 = 33.
took=$(($(date +%s) - began))
[ "$(wc -l < "$LAB/ran")" -eq 3 ] && [ "$took" -lt 31 ]
verdict "the head's three host workflows paid that wait once (${took}s)" $?
[ ! -s "$LAB/overlap" ]
verdict "one at a time" $?
stop_all
wait 2> /dev/null

# 5. A host workflow runs on each machine and a light one always waits on b; the one on b ends first.
# The head has waited 1000 s, more than the 60 s a host workflow waits behind light ones here.
fresh
export OWNCI_HOST_MAX_WAIT=60
light b
running a
running c
running b 6
mkdir -p "$LAB/run-7"
echo "PR=7" > "$LAB/run-7/head.env"
env PR=7 WORK=1 OWNCI_HOST_REPICK=2 OWNCI_HOST_SINCE=$(($(date +%s) - 1000)) \
  sh "$LAB/src/host-run.sh" "$LAB/run-7" x.yaml 1 > "$LAB/run-7/out" 2>&1 &
pids="$pids $!"
ended 1 30
[ "$(cat "$LAB/ran")" = "7 x.yaml b" ] && grep -c 'left the queue' "$LAB/run-7/out" > "$LAB/run-7/moved"
verdict "the waiting workflow was brought to b and ran there at once (${n}s)" $?
stop_all
wait 2> /dev/null

[ "$rc" -eq 0 ] && echo "test-host-place: all as it must be" || echo "test-host-place: FAILED"
exit "$rc"
