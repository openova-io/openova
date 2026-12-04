#!/bin/sh
# test-sweep.sh [file [queue file]]: sweep_leftovers (sweep.sh, or the file named, which defines
# it; queue.sh, or the second file named, for the queue of scenario 4) against a
# stand-in for docker and for ps (scripts first in PATH, reading files of a scratch folder) and
# real processes for the runs in progress (sleep; the host lock held by flock), with a scratch
# queue folder. The age ps gives a process is the test's own (a run "started" 30 minutes ago),
# the age of a mark in running/ is its time of change (set with touch); whether a process lives
# is the real process's. The sweep runs in a shell of its own (sh -c), as run-workflow.sh does,
# so that the runs of the test are not its descendants.
#
#   1. A host job started by hand through the queue (a mark in running/ 30 minutes old, the host
#      lock, no ownci watch) made its registry 15 minutes ago: it stays (pull request 9651
#      removed it on ci-runner-2, 4 December). A light run and an ownci watch are in progress too.
#      The leftover of a dead run (made 2 hours ago, before every run in progress; its run's mark
#      names a dead pid) goes; a container younger than the oldest run in progress stays; act's
#      job containers and the registry caches stay. The fixed name of this workflow (lock-k3s)
#      goes whatever its age, also one made 10 minutes ago, during the host job: a finished run of
#      intent-lock-apiserver.yaml leaves it, and a kept one fails the next run "container name
#      already in use" (9517).
#   2. A process that holds the host lock without the queue (no mark, no ticket), 40 minutes in:
#      its container of 25 minutes ago stays.
#   3. Every run has ended: every container older than 60 s goes but act's and the caches;
#      lock-k3s goes whatever its age.
#   4. The age of a run is the time since it was admitted (second review of pull request 9663,
#      finding 5, and its third review): while a host run holds the host lock, a host workflow
#      whose process has waited 3 hours in the queue (queue.sh's wait_turn, which tries the host
#      lock every 2 s) owns no container; a light run whose process is 2 hours old but whose mark
#      was written 5 minutes ago was admitted then. A leftover of an hour ago goes; a container
#      of 3 minutes ago stays. Before the third review a try that failed left the host lock open
#      in the waiting shell, and the sweep counted it with its whole wait.
#   5. The sweeping run's own descendants are not runs in progress (finding 4): a host run holds
#      the host lock, and its child (its docker events) inherits the descriptor, 30 minutes old.
#      Before its second attempt, what its first attempt left 20 minutes ago (the registry
#      handover-parent-registry) goes.
#   6. The holders of the host lock are listed under queue.sh's admission lock (third review,
#      finding 5): a waiting host workflow whose try of the host lock is in progress (slowed to
#      5 s by a stand-in flock, the descriptor open, admit.lock held) when the sweep starts is not
#      counted; without admit.lock around the listing the sweep counts it every time.
# Exits 1 on the first scenario that fails. Needs flock, find with -lname, GNU date and touch.
export KUBECONFIG=/dev/null
set -u
here="$(cd "$(dirname "$0")" && pwd)"
lib="${1:-$here/sweep.sh}"
queue="${2:-$here/queue.sh}"
T="$(mktemp -d)"
pids=""
cleanup() {
  # shellcheck disable=SC2086 # a list of pids of this test
  [ -z "$pids" ] || kill $pids 2> /dev/null
  rm -rf "$T"
}
trap cleanup EXIT
mkdir -p "$T/bin" "$T/q/running" "$T/q/host" "$T/q/light"
# docker: "ps -a --format ..." lists $T/containers ("<id> <name> <created>"), "rm -f <id or name>"
# removes its line and logs its name in $T/removed.
cat > "$T/bin/docker" << 'EOF'
#!/bin/sh
F="$SWEEP_FAKE"
case "$1 $2" in
  "ps -a") cat "$F/containers" ;;
  "rm -f")
    awk -v c="$3" '$1 == c || $2 == c {print $2; f = 1} END {exit !f}' "$F/containers" >> "$F/removed" || exit 1
    awk -v c="$3" '$1 != c && $2 != c' "$F/containers" > "$F/containers.new"
    mv "$F/containers.new" "$F/containers" ;;
  *) exit 0 ;;
esac
EOF
# ps: the processes of $T/ps-list ("<pid> <args>") with "-eo pid=,args=" or "-eo etimes=,args="
# (their age from $T/ages, main's sweep); "-o etimes= -p <pid>" gives the age of $T/ages; the
# tree of the processes ("-e -o pid= -o ppid=") is the real one.
cat > "$T/bin/ps" << 'EOF'
#!/bin/sh
F="$SWEEP_FAKE"
case "$*" in
  "-eo pid=,args=") cat "$F/ps-list" ;;
  "-eo etimes=,args=") awk 'NR == FNR {age[$1] = $2; next} {p = $1; $1 = ""; print age[p] $0}' "$F/ages" "$F/ps-list" ;;
  "-o etimes= -p "*) awk -v p="$4" '$1 == p {print "  " $2}' "$F/ages" ;;
  "-e -o pid= -o ppid=") PATH=/usr/bin:/bin exec ps "$@" ;;
esac
EOF
chmod +x "$T/bin/docker" "$T/bin/ps"
PATH="$T/bin:$PATH"
SWEEP_FAKE="$T"
QD="$T/q"
HOST_LOCK="$T/host.lock"
wf=intent-lock-apiserver.yaml
cnames=lock-k3s
export PATH SWEEP_FAKE QD HOST_LOCK wf cnames
rc=0
now="$(date +%s)"
at() { date -d "@$((now - $1))" '+%Y-%m-%d %H:%M:%S %z %Z'; }
container() { echo "id-$1 $1 $(at "$2")" >> "$T/containers"; }
live() { sleep 600 & pids="$pids $!"; echo "$1 $!" >> "$T/live"; echo "$! $2" >> "$T/ages"; }
# mark <pid> <seconds ago>: queue.sh's admit wrote the mark of <pid> then.
mark() { : > "$T/q/running/$1"; touch -d "@$((now - $2))" "$T/q/running/$1"; }
# hold_lock: one process that holds the host lock as queue.sh's host run does (the descriptor
# open, flock on it), until it is killed.
hold_lock() { exec 9>> "$HOST_LOCK"; flock 9; exec sleep 600; }
pid_of() { awk -v n="$1" '$1 == n {print $2}' "$T/live"; }
# expect <scenario> <name> gone|stays
expect() {
  if grep -q -x -F "$2" "$T/removed" 2> /dev/null; then got=gone; else got=stays; fi
  if [ "$got" != "$3" ]; then
    echo "test-sweep: FAILED: $1: $2 $got, want $3"
    rc=1
  fi
}
sweep() { : > "$T/removed"; sh -c '. "$1"; sweep_leftovers' sh "$lib" > "$T/out" 2>&1; }
reset() {
  # shellcheck disable=SC2086 # a list of pids of this test
  [ -z "$pids" ] || kill $pids 2> /dev/null
  wait 2> /dev/null
  pids=""
  rm -f "$T/q/running/"* "$T/q/host/"*
  : > "$T/ages"
  : > "$T/live"
  : > "$T/ps-list"
  : > "$T/containers"
}

# 1. A host job started by hand through the queue, with a light run, a watch, and a dead run's mark.
reset
hold_lock &
pids="$pids $!"
host=$!
echo "$host 1800" >> "$T/ages"
mark "$host" 1800
live light 300
mark "$(pid_of light)" 300
sh -c 'exit 0' &
dead=$!
wait "$dead"
mark "$dead" 99999
echo "$dead 99999" >> "$T/ages"
echo "4242 /usr/local/bin/ownci watch -select x" > "$T/ps-list"
echo "4242 120" >> "$T/ages"
sleep 1
container handover-parent-registry 900
container catalyst-sov-example-a 840
container dead-run-leftover 7200
container young 100
container act-w-job-1 9999
container ownci-regcache-ghcr 9999
container lock-k3s 600
sweep
expect "a host job started by hand through the queue" handover-parent-registry stays
expect "a host job started by hand through the queue" catalyst-sov-example-a stays
expect "a dead run's leftover" dead-run-leftover gone
expect "younger than the oldest run in progress" young stays
expect "an act job container" act-w-job-1 stays
expect "a registry cache" ownci-regcache-ghcr stays
expect "the fixed name of this workflow, made during a host job" lock-k3s gone
: > "$T/containers"
container lock-k3s 4000
sweep
expect "the fixed name of this workflow, made before every run in progress" lock-k3s gone
[ "$rc" -ne 0 ] || echo "test-sweep: 1. a host job started by hand keeps its containers; a dead run's leftover goes"

# 2. A process that holds the host lock without the queue.
reset
hold_lock &
pids="$!"
echo "$! 2400" >> "$T/ages"
sleep 1
container its-registry 1500
container older-leftover 3000
sweep
expect "a holder of the host lock without the queue" its-registry stays
expect "a holder of the host lock without the queue" older-leftover gone
[ "$rc" -ne 0 ] || echo "test-sweep: 2. a holder of the host lock outside the queue keeps its containers"

# 3. Every run has ended.
reset
container young 100
container lock-k3s 30
container act-w-job-1 9999
container ownci-regcache-ghcr 9999
container old 600
sweep
expect "no run in progress" young gone
expect "no run in progress" old gone
expect "no run in progress" lock-k3s gone
expect "no run in progress" act-w-job-1 stays
expect "no run in progress" ownci-regcache-ghcr stays
[ "$rc" -ne 0 ] || echo "test-sweep: 3. with no run in progress every leftover goes, act's and the caches stay"

# 4. A run's age is the time since it was admitted. The host lock is held, and a host workflow
# waits for it in the queue: queue.sh's own wait_turn, which tries the host lock every 2 s.
reset
hold_lock &
pids="$pids $!"
echo "$! 240" >> "$T/ages"
mark "$!" 240
# shellcheck disable=SC2016 # the script of sh -c expands its own variables
sh -c '
  mode=host PR=1 wf=conformance-local.yaml EVENT=pull_request heavy_others="" OWNCI_MIN_FREE_GB=0
  q="$QD/host"
  ticket="$q/1.9999999999_0000001_$$_conformance-local"
  : > "$ticket"
  . "$1"
  wait_turn
' sh "$queue" > /dev/null 2>&1 &
waiting=$!
pids="$pids $waiting"
echo "$waiting 10800" >> "$T/ages"
live light 7200
mark "$(pid_of light)" 300
container hour-old-leftover 3600
container its-container 180
sleep 1
kill -0 "$waiting" 2> /dev/null || { echo "test-sweep: FAILED: 4: the waiting host workflow ended"; rc=1; }
[ ! -e "$T/q/running/$waiting" ] || { echo "test-sweep: FAILED: 4: the waiting host workflow was admitted while the host lock was held"; rc=1; }
sweep
expect "a host workflow that waits in the queue for the held host lock, and a light run admitted 5 minutes ago" hour-old-leftover gone
expect "a light run admitted 5 minutes ago" its-container stays
[ "$rc" -ne 0 ] || echo "test-sweep: 4. a run counts from its admission; a workflow that waits for the host lock owns nothing"

# 5. The sweeping host run's own child holds the host lock (its docker events).
reset
container handover-parent-registry 1200
container another-leftover 7200
: > "$T/removed"
# shellcheck disable=SC2016 # the script of sh -c expands its own variables
sh -c '
  exec 6>> "$HOST_LOCK"
  flock 6
  : > "$QD/running/$$"
  touch -d "@$(($2 - 1800))" "$QD/running/$$"
  sleep 600 &
  child=$!
  echo "$child 1800" >> "$SWEEP_FAKE/ages"
  echo "$$ 1800" >> "$SWEEP_FAKE/ages"
  . "$1"
  sweep_leftovers
  kill "$child"
' sh "$lib" "$now" > "$T/out" 2>&1
expect "the first attempt of the run that sweeps, its child holding the host lock" handover-parent-registry gone
expect "a dead run's leftover beside the run that sweeps" another-leftover gone
[ "$rc" -ne 0 ] || echo "test-sweep: 5. the run's own children are no run in progress: its first attempt's leftovers go"

# 6. The holders of the host lock are listed under the admission lock. A host workflow that has
# waited 3 hours tries the host lock inside queue.sh's admit, as in 4, but its try is slow: a
# stand-in flock (first in its PATH) waits 5 s with the host lock's descriptor open before it
# tries. The sweep starts while that try holds admit.lock: it waits for it, and then the waiting
# workflow holds no descriptor of the host lock. A sweep that lists the holders without
# admit.lock sees the try every time (not only in a race) and counts its 3 hours.
reset
hold_lock &
pids="$pids $!"
echo "$! 240" >> "$T/ages"
mark "$!" 240
mkdir -p "$T/slow"
FLOCK="$(command -v flock)"
export FLOCK
cat > "$T/slow/flock" << 'EOF'
#!/bin/sh
if [ "$*" = "-n 6" ]; then
  : > "$SWEEP_FAKE/trying"
  sleep 5
fi
exec "$FLOCK" "$@"
EOF
chmod +x "$T/slow/flock"
rm -f "$T/trying"
# shellcheck disable=SC2016 # the script of sh -c expands its own variables
PATH="$T/slow:$PATH" sh -c '
  mode=host PR=1 wf=conformance-local.yaml EVENT=pull_request heavy_others="" OWNCI_MIN_FREE_GB=0
  q="$QD/host"
  ticket="$q/1.9999999999_0000001_$$_conformance-local"
  : > "$ticket"
  . "$1"
  wait_turn
' sh "$queue" > /dev/null 2>&1 &
waiting=$!
pids="$pids $waiting"
echo "$waiting 10800" >> "$T/ages"
container hour-old-leftover 3600
container its-container 180
n=0
until [ -e "$T/trying" ] || [ "$n" -ge 50 ]; do
  sleep 0.2
  n=$((n + 1))
done
[ -e "$T/trying" ] || { echo "test-sweep: FAILED: 6: the waiting host workflow never tried the host lock"; rc=1; }
sweep
expect "a host workflow whose try of the host lock is in progress when the sweep starts" hour-old-leftover gone
expect "a host run admitted 4 minutes ago" its-container stays
[ ! -e "$T/q/running/$waiting" ] || { echo "test-sweep: FAILED: 6: the waiting host workflow was admitted while the host lock was held"; rc=1; }
[ "$rc" -ne 0 ] || echo "test-sweep: 6. the holders of the host lock are listed under admit.lock: a try in progress is never one"

reset
if [ "$rc" -eq 0 ]; then
  echo "test-sweep: passed"
else
  echo "test-sweep: FAILED; the last sweep said:"
  cat "$T/out"
fi
exit "$rc"
