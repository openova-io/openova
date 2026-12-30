#!/bin/sh
# test-queue.sh: ten light workflows ask the queue of one machine at the same moment (queue.sh,
# with a scratch queue folder and a stand-in for docker); they must start one at a time, at least
# OWNCI_LIGHT_GAP seconds apart: the starts the queue records ($QD/admitted.log, under its
# admission lock). Twice: through the queue's order (wait_turn), and with every asker calling
# admit at once, as if each took itself for the first (only the lock keeps them apart). Then the
# two admission rules of 17 December: (a) an install whose ticket has waited OWNCI_HOST_MAX_WAIT
# (1200) seconds starts while light tickets wait, a younger one does not; (b) while a heavy
# workflow (heavy-workflows.txt) runs, a light workflow starts though a ticket of a heavy workflow
# waits before it; and (c) an install waits in the same way for a light workflow of the common line of
# all machines that found no room here in the last 30 seconds. Prints each start; exits 1 on any failure. Takes about twenty gaps: the test's
# gap is 3 s (at the runners' 10 s it took over 200 s and was taken for a hang under a 120 s
# limit), and the askers have 30 gaps, so an asker the queue never admits fails the test
# instead of hanging it. Run it on a machine of the runner (it needs flock and GNU date).
set -u
here="$(cd "$(dirname "$0")" && pwd)"
gap="${OWNCI_LIGHT_GAP:-3}"
if [ "${1:-}" = ask ]; then
  # One asker: a workflow of its own process, as run-workflow.sh is.
  QD="$2"
  HOST_LOCK="$QD/host.lock"
  mode=light PR=1 wf="w$3.yaml" EVENT=pull_request heavy_others=""
  q="$QD/light"
  ticket="$q/1.0_0000001_$$_w$3"
  : > "$ticket"
  docker() { :; }
  # shellcheck source=queue.sh
  . "$here/queue.sh"
  if [ "$4" = order ]; then
    wait_turn
  else
    until admit; do sleep 0.1; done
    rm -f "$ticket"
  fi
  exit 0
fi
if [ "${1:-}" = host ]; then
  # One install asker whose ticket was written <age> seconds ago: exits 0 when it is admitted.
  QD="$2"
  # shellcheck disable=SC2034 # queue.sh reads them
  HOST_LOCK="$QD/host.lock"
  # shellcheck disable=SC2034
  mode=host PR=1 wf=h.yaml EVENT=pull_request heavy_others=""
  q="$QD/host"
  ticket="$q/1.0_0000001_$$_h"
  touch -d "@$(($(date +%s) - $3))" "$ticket"
  # shellcheck source=queue.sh
  . "$here/queue.sh"
  if admit; then exit 0; fi
  exit 1
fi
check() { # <queue folder> <what>
  awk '{print $1, $3}' "$1/admitted.log" | sort -n | awk -v gap="$gap" -v what="$2" '
    { printf "%s: start %s at +%.3f s\n", what, $2, (NR == 1 ? 0 : ($1 - t0) / 1000) }
    NR == 1 { t0 = $1 }
    NR > 1 && $1 - prev < gap * 1000 { bad = 1; printf "  %s started %.3f s after the one before it\n", $2, ($1 - prev) / 1000 }
    { prev = $1; n++ }
    END { if (n != 10) { print "only " n " of 10 started"; exit 1 } exit bad }'
}
export OWNCI_LIGHT_GAP="$gap" OWNCI_MAX_LOAD=100000 OWNCI_MIN_FREE_GB=0 OWNCI_MAX_LIGHT=100 OWNCI_MAX_JOBS=100000
unset OWNCI_HOST_MAX_WAIT
rc=0
for how in order race; do
  QD="$(mktemp -d)"
  mkdir -p "$QD/light" "$QD/running" "$QD/heavy"
  : > "$QD/admitted.log"
  pids=""
  i=0
  while [ "$i" -lt 10 ]; do
    i=$((i + 1))
    sh "$0" ask "$QD" "$i" "$how" 2> /dev/null &
    pids="$pids $!"
  done
  n=0
  until [ "$(wc -l < "$QD/admitted.log")" -ge 10 ] || [ "$n" -ge $((gap * 30)) ]; do
    sleep 1
    n=$((n + 1))
  done
  # shellcheck disable=SC2086 # one process id per word
  kill $pids 2> /dev/null
  wait
  check "$QD" "$how" || rc=1
  rm -rf "$QD"
done

# (a) An install waits behind light tickets until its own ticket has waited OWNCI_HOST_MAX_WAIT.
QD="$(mktemp -d)"
mkdir -p "$QD/light" "$QD/running" "$QD/heavy" "$QD/host"
: > "$QD/light/1.0_0000001_$$_w1"
if sh "$0" host "$QD" 60; then
  echo "host: an install whose ticket waited 60 s started while a light ticket waits"
  rc=1
fi
if sh "$0" host "$QD" 1300; then
  echo "host: an install whose ticket waited 1300 s started while a light ticket waits"
else
  echo "host: an install whose ticket waited 1300 s did not start while a light ticket waits"
  rc=1
fi

# (c) No light ticket here, but one of the common line asked for a place a moment ago (light.waits).
rm -f "$QD/light/"*
: > "$QD/light.waits"
if sh "$0" host "$QD" 60; then
  echo "host: an install started while a light workflow of the common line waits for this machine"
  rc=1
fi
touch -d '40 seconds ago' "$QD/light.waits"
if sh "$0" host "$QD" 60; then
  echo "host: an install started when no light workflow of the common line had asked for 40 s"
else
  echo "host: an install did not start though no light workflow of the common line had asked for 40 s"
  rc=1
fi
rm -rf "$QD"

# (b) A heavy workflow runs and a ticket of a heavy workflow waits first in the light queue (this
# process stands in for both): a light workflow behind it starts all the same.
hw="$(awk '$1 !~ /^#/ && NF >= 2 {sub(/\.ya?ml$/, "", $1); print $1; exit}' "$here/heavy-workflows.txt")"
QD="$(mktemp -d)"
mkdir -p "$QD/light" "$QD/running" "$QD/heavy"
echo 6 > "$QD/heavy/$$"
: > "$QD/light/0.5_0000001_$$_$hw"
sh "$0" ask "$QD" 1 order > /dev/null 2>&1 &
asker=$!
n=0
until [ -s "$QD/admitted.log" ] || [ "$n" -ge $((gap * 10)) ]; do
  sleep 0.2
  n=$((n + 1))
done
kill "$asker" 2> /dev/null
wait
if grep -q ' light w1.yaml ' "$QD/admitted.log" 2> /dev/null; then
  echo "heavy: a light workflow started while $hw runs and a ticket of it waits first"
else
  echo "heavy: a light workflow waited behind a ticket of $hw while $hw runs"
  rc=1
fi
rm -rf "$QD"
[ "$rc" -eq 0 ] && echo "test-queue: 10 starts each way, each at least $gap s after the one before it; host and heavy admission as above" || echo "test-queue: FAILED"
exit "$rc"
