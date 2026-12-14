#!/bin/sh
# test-handover.sh: a waiting light workflow moves to a freer machine, and the install of a run
# starts after the run's light workflows have queued (queue.sh, with a scratch queue folder, a
# stand-in for docker, and stand-ins for pick-light.sh and light-remote.sh). Four cases:
#   moves   a light workflow waits behind another; pick-light.sh first answers this machine, then
#           another: it hands itself to light-remote.sh exactly once, and, run here again as
#           light-remote.sh does when that machine does not answer, never again;
#   stays   a light workflow that was admitted and runs never hands itself over;
#   order   the install of a run asks first, its two light workflows 3 and 6 seconds later: the
#           install starts after both;
#   beyond  a run of three light workflows, two at a time (xargs -P 2, more than OWNCI_PARALLEL):
#           its xargs is ended while two run, as relight.sh does, so the third never queues; the
#           install, which asked first, waits until the run marks the rest (queued_all), then starts.
# Prints each case; exits 1 when one fails. Takes about 55 seconds. Run it on a machine of the
# runner (it needs flock and GNU date).
set -u
here="$(cd "$(dirname "$0")" && pwd)"
if [ "${1:-}" = ask ]; then
  # One asker, a workflow of its own process as run-workflow.sh is:
  # ask <queue folder> <mode> <workflow> <priority> <may move: 1 or 0> [<seconds it runs>]
  QD="$2"
  HOST_LOCK="$QD/host.lock"
  mode="$3" PR=1 wf="$4" EVENT=pull_request heavy_others=""
  run="$QD/run" port=0
  q="$QD/$mode"
  ticket="$q/${5}_0000001_$$_${wf%.y*ml}"
  : > "$ticket"
  if [ "$6" = 1 ]; then OWNCI_MAY_MOVE=1 && export OWNCI_MAY_MOVE; else unset OWNCI_MAY_MOVE; fi
  docker() { :; }
  # shellcheck source=queue.sh
  . "$here/queue.sh"
  # The stand-ins of pick-light.sh and light-remote.sh.
  here="$QD/fake"
  wait_turn
  sleep "${7:-0}"
  exit 0
fi

export OWNCI_LIGHT_GAP=0 OWNCI_MAX_LOAD=100000 OWNCI_MIN_FREE_GB=0 OWNCI_MAX_LIGHT=100 OWNCI_MAX_JOBS=100000 OWNCI_WAIT_NOTICE=2
me="$here/$(basename "$0")"
# setup: a scratch queue folder; pick-light.sh answers this machine <local> times, then
# other-machine; light-remote.sh records its arguments and runs the workflow here again, as its
# local_run does (light, the same priority, may move only if it still may).
setup() {
  QD="$(mktemp -d)"
  mkdir -p "$QD/light" "$QD/host" "$QD/running" "$QD/heavy" "$QD/run" "$QD/fake"
  cat > "$QD/fake/pick-light.sh" << EOF
n=\$((\$(cat '$QD/picks' 2> /dev/null || echo 0) + 1))
echo "\$n" > '$QD/picks'
if [ "\$n" -le $1 ]; then hostname; else echo other-machine; fi
EOF
  cat > "$QD/fake/light-remote.sh" << EOF
echo "\$*" >> '$QD/handed.log'
exec sh '$me' ask '$QD' light "\$2" 1.0 "\${OWNCI_MAY_MOVE:-0}"
EOF
}
lines() { if [ -f "$1" ]; then wc -l < "$1"; else echo 0; fi; }
rc=0
pass() { echo "test-handover: $1: passed"; }
fail() {
  echo "test-handover: $1: FAILED: $2"
  sed 's/^/  /' "$QD/out.txt"
  rc=1
}

# moves
setup 1
sleep 300 &
blocker=$!
: > "$QD/light/0.5_0000002_${blocker}_blocker"
timeout 60 sh "$0" ask "$QD" light a.yaml 1.0 1 > "$QD/out.txt" 2>&1 &
asker=$!
sleep 12
kill "$blocker"
wait "$blocker" 2> /dev/null # (a process not yet reaped still answers kill -0)
wait "$asker"
handed="$(lines "$QD/handed.log")"
if [ "$handed" -ne 1 ]; then
  fail moves "it handed itself over $handed times, not once"
elif [ "$(cat "$QD/handed.log")" != "$QD/run a.yaml 0 other-machine" ]; then
  fail moves "light-remote.sh was given: $(cat "$QD/handed.log")"
elif [ "$(awk '{print $2, $3}' "$QD/admitted.log" 2> /dev/null)" != "light a.yaml" ]; then
  fail moves "it was not started here once after it came back"
else
  pass moves
fi
rm -rf "$QD"

# stays
setup 0
timeout 60 sh "$0" ask "$QD" light a.yaml 1.0 1 7 > "$QD/out.txt" 2>&1
if [ "$(lines "$QD/handed.log")" -ne 0 ]; then
  fail stays "a running workflow handed itself over"
elif [ "$(lines "$QD/admitted.log")" -ne 1 ]; then
  fail stays "it was not started"
else
  pass stays
fi
rm -rf "$QD"

# order
setup 0
printf 'a.yaml\nb.yaml\n' > "$QD/run/light-workflows.txt"
timeout 60 sh "$0" ask "$QD" host install.yaml 1.0 0 > "$QD/out.txt" 2>&1 &
sleep 3
timeout 60 sh "$0" ask "$QD" light a.yaml 1.0 0 >> "$QD/out.txt" 2>&1 &
sleep 3
timeout 60 sh "$0" ask "$QD" light b.yaml 1.0 0 >> "$QD/out.txt" 2>&1 &
wait
got="$(awk '{print $3}' "$QD/admitted.log" 2> /dev/null | tr '\n' ' ')"
if [ "$got" != "a.yaml b.yaml install.yaml " ]; then
  fail order "the starts were: $got"
else
  pass order
fi
rm -rf "$QD"

# beyond
setup 0
printf 'a.yaml\nb.yaml\nc.yaml\n' > "$QD/run/light-workflows.txt"
timeout 60 sh "$0" ask "$QD" host install.yaml 1.0 0 > "$QD/out.txt" 2>&1 &
inst=$!
sleep 2
# shellcheck disable=SC2016 # the script of sh -c expands its own arguments
xargs -P 2 -L 1 sh -c 'exec sh "$0" ask "$1" light "$2" 1.0 0 14' "$me" "$QD" < "$QD/run/light-workflows.txt" >> "$QD/out.txt" 2>&1 &
xp=$!
sleep 4
kill -TERM "$xp"
sleep 6
if grep -q ' install.yaml$' "$QD/admitted.log" 2> /dev/null; then
  fail beyond "the install started before the run marked the workflow it never started"
else
  (. "$here/queue.sh" && queued_all "$QD/run")
  wait "$inst"
  got="$(awk '{print $3}' "$QD/admitted.log" 2> /dev/null | tr '\n' ' ')"
  case "$got" in
    "a.yaml b.yaml install.yaml " | "b.yaml a.yaml install.yaml ") pass beyond ;;
    *) fail beyond "the starts were: $got" ;;
  esac
fi
sleep 8 # (the two orphaned light workflows end)
rm -rf "$QD"

[ "$rc" -eq 0 ] && echo "test-handover: all passed" || echo "test-handover: FAILED"
exit "$rc"
