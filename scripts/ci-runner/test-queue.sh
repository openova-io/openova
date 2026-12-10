#!/bin/sh
# test-queue.sh [rules]: the queue of one machine (queue.sh, with a scratch queue folder, a
# stand-in for docker and a 1-minute load of the test's choosing).
#
# rules (a few seconds): the admission by load. A light workflow starts only while the load is
# under the machine's vCPUs, whatever OWNCI_MAX_LOAD allows, and not while a host workflow is in
# its bring-up; a host workflow only while the load is under half the vCPUs (OWNCI_HOST_MAX_LOAD
# can only lower it), under the vCPUs once it waited OWNCI_HOST_LOAD_WAIT (1800 s), and its
# admission starts its bring-up. Neither starts while some task waited for the disk in
# OWNCI_MAX_IO_PRESSURE (25; a host workflow 10, 25 once it waited OWNCI_HOST_LOAD_WAIT) per cent
# of the last 10 seconds or more ("some avg10" of /proc/pressure/io, here a fixture file below,
# at or above the limit); without that file the load rule alone decides, and the log says so
# once. A refusal names the rule that refused (wait_turn logs it).
#
# Without an argument, also: ten light workflows ask the queue at the same moment; they must
# start one at a time, at least OWNCI_LIGHT_GAP (10) seconds apart: the starts the queue records
# ($QD/admitted.log, under its admission lock). Twice: through the queue's order (wait_turn), and
# with every asker calling admit at once, as if each took itself for the first (only the lock
# keeps them apart). Prints each start; exits 1 when two starts are closer. Takes about twenty
# gaps. Run it on a machine of the runner (it needs flock and GNU date).
set -u
here="$(cd "$(dirname "$0")" && pwd)"
gap="${OWNCI_LIGHT_GAP:-10}"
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
if [ "${1:-}" = io ]; then
  # io <file>: what io_pressure reads from a file of the form of /proc/pressure/io.
  OWNCI_PSI_IO="$2"
  # shellcheck source=queue.sh
  . "$here/queue.sh"
  io_pressure
  exit 0
fi
if [ "${1:-}" = admit ] || [ "${1:-}" = twice ]; then
  # One admission: admit <queue folder> <mode> <1-minute load>; exit 0 when admitted. twice: two
  # admissions in one process, as wait_turn asks every 2 seconds.
  QD="$2"
  HOST_LOCK="$QD/host.lock"
  mode="$3" PR=1 wf="w.yaml" EVENT=pull_request heavy_others=""
  echo "$4 1.00 1.00 1/100 1" > "$QD/loadavg"
  OWNCI_LOADAVG="$QD/loadavg"
  docker() { :; }
  # shellcheck source=queue.sh
  . "$here/queue.sh"
  if [ "$1" = twice ]; then admit || true; fi
  admit
  rc=$?
  [ -z "${room_why:-}" ] || echo "refused: $room_why"
  exit "$rc"
fi
export OWNCI_MIN_FREE_GB=0 OWNCI_MAX_JOBS=100000 OWNCI_VCPUS=16
# The disk wait of the machine (io_pressure): fixtures of /proc/pressure/io. Every case reads
# one; the default is one below both limits, so the other rules are judged alone.
P="$(mktemp -d)"
trap 'rm -rf "$P"' EXIT
io_pressure_of() { sh "$0" io "$1"; }
psi() { printf 'some avg10=%s avg60=20.10 avg300=12.00 total=123456789\nfull avg10=1.00 avg60=1.00 avg300=1.00 total=1234\n' "$2" > "$P/$1"; }
psi calm 0.00
psi light-below 24.99
psi light-at 25.00
psi dec4 38.12
psi host-below 9.99
psi host-at 10.00
export OWNCI_PSI_IO="$P/calm"
rc=0
# expect <what> <0 admitted | 1 refused> <mode> <load> [VAR=value ...]: one admission on a fresh
# queue folder (a bring-up file is put there by the caller through $BRINGUP).
expect() {
  what="$1" want="$2" m="$3" l="$4"
  shift 4
  d="$(mktemp -d)"
  mkdir -p "$d/light" "$d/running" "$d/heavy"
  [ -z "${BRINGUP:-}" ] || echo "$BRINGUP" > "$d/host.bringup"
  env "$@" sh "$0" admit "$d" "$m" "$l" > /dev/null 2>&1
  got=$?
  if [ "$got" != "$want" ]; then
    echo "test-queue: FAILED: $what (admit $got, want $want)"
    rc=1
  fi
  [ "$m" != host ] || [ "$got" != 0 ] || [ -s "$d/host.bringup" ] || {
    echo "test-queue: FAILED: $what: the host admission wrote no bring-up"
    rc=1
  }
  rm -rf "$d"
}
now_ms="$(date +%s%3N)"
expect "light at load 15 of 16 vCPUs" 0 light 15.9
expect "light at load 16 of 16 vCPUs" 1 light 16.2
expect "light at load 20 where the machine allows 32" 1 light 20 OWNCI_MAX_LOAD=32
expect "light at load 3 where the machine allows 2" 1 light 3 OWNCI_MAX_LOAD=2
BRINGUP="$((now_ms + 600000)) $$" expect "light during a host bring-up" 1 light 2
BRINGUP="$((now_ms - 1000)) $$" expect "light after a host bring-up" 0 light 2
BRINGUP="$((now_ms + 600000)) 999999999" expect "light beside the bring-up of a host workflow that ended" 0 light 2
expect "host at load 7 of 16 vCPUs" 0 host 7.9
expect "host at load 8 of 16 vCPUs" 1 host 8.0
expect "host at load 21 of 16 vCPUs (4 December: the mesh test started at 21.7)" 1 host 21.7
expect "host at load 7 where the machine asks for 4" 1 host 7 OWNCI_HOST_MAX_LOAD=4
expect "host at load 9 where the machine asks for 12 (it can only lower the limit)" 1 host 9 OWNCI_HOST_MAX_LOAD=12
expect "host at load 12 after 30 minutes in the queue" 0 host 12.5 waited=1800
expect "host at load 12 after 29 minutes in the queue" 1 host 12.5 waited=1740
expect "host at load 16 of 16 vCPUs after 30 minutes in the queue" 1 host 16.1 waited=1800
expect "light at an io pressure of 24.99" 0 light 2 OWNCI_PSI_IO="$P/light-below"
expect "light at an io pressure of 25.00" 1 light 2 OWNCI_PSI_IO="$P/light-at"
expect "light at an io pressure of 38.12 (4 December, load 34 on 2 busy cores)" 1 light 2 OWNCI_PSI_IO="$P/dec4"
expect "light at an io pressure of 38.12 where the machine allows 40" 0 light 2 OWNCI_PSI_IO="$P/dec4" OWNCI_MAX_IO_PRESSURE=40
expect "light with no pressure file: the load rule alone" 0 light 2 OWNCI_PSI_IO="$P/none"
expect "light with no pressure file at load 16 of 16 vCPUs" 1 light 16.2 OWNCI_PSI_IO="$P/none"
expect "host at an io pressure of 9.99" 0 host 2 OWNCI_PSI_IO="$P/host-below"
expect "host at an io pressure of 10.00" 1 host 2 OWNCI_PSI_IO="$P/host-at"
expect "host at an io pressure of 24.99 (under the light limit)" 1 host 2 OWNCI_PSI_IO="$P/light-below"
expect "host at an io pressure of 24.99 after 30 minutes in the queue (the light limit)" 0 host 2 OWNCI_PSI_IO="$P/light-below" waited=1800
expect "host at an io pressure of 24.99 after 29 minutes in the queue" 1 host 2 OWNCI_PSI_IO="$P/light-below" waited=1740
expect "host at an io pressure of 25.00 after 30 minutes in the queue" 1 host 2 OWNCI_PSI_IO="$P/light-at" waited=1800
expect "host with no pressure file: the load rule alone" 0 host 2 OWNCI_PSI_IO="$P/none"
expect "host with no pressure file at load 8 of 16 vCPUs" 1 host 8.0 OWNCI_PSI_IO="$P/none"
[ "$(io_pressure_of "$P/dec4")" = 38 ] || { echo "test-queue: FAILED: io_pressure of the 4 December fixture is $(io_pressure_of "$P/dec4"), want 38"; rc=1; }
[ "$(io_pressure_of "$P/none")" = unknown ] || { echo "test-queue: FAILED: io_pressure with no file is $(io_pressure_of "$P/none"), want unknown"; rc=1; }
# The log says once, not at every turn of the queue, that the file cannot be read.
d="$(mktemp -d)"
mkdir -p "$d/light" "$d/running" "$d/heavy"
said="$(OWNCI_PSI_IO="$P/none" sh "$0" twice "$d" light 2 2> /dev/null | grep -c "cannot be read: the load rule alone decides")" || true
[ "$said" = 1 ] || { echo "test-queue: FAILED: with no pressure file the log said so $said times in two admissions, want once"; rc=1; }
# A refusal names its rule (wait_turn logs it every 5 minutes).
why="$(OWNCI_PSI_IO="$P/host-at" sh "$0" admit "$d" host 2 2> /dev/null)" || true
case "$why" in *"io pressure 10 %, limit 10 %"*) ;; *) echo "test-queue: FAILED: a host refused at an io pressure of 10 said \"$why\", want the io rule named"; rc=1 ;; esac
why="$(sh "$0" admit "$d" light 16.2 2> /dev/null)" || true
case "$why" in *"load 16, limit 16"*) ;; *) echo "test-queue: FAILED: a light refused at load 16 said \"$why\", want the load rule named"; rc=1 ;; esac
rm -rf "$d"
[ "$rc" -eq 0 ] && echo "test-queue: light under the vCPUs and not in a host bring-up; host under half the vCPUs, under the vCPUs after 30 minutes in the queue; neither at an io pressure of 25 (host: 10 until 30 minutes in the queue) or more, the load rule alone when it cannot be read; a refusal names its rule"
[ "${1:-}" = rules ] && exit "$rc"

check() { # <queue folder> <what>
  awk '{print $1, $3}' "$1/admitted.log" | sort -n | awk -v gap="$gap" -v what="$2" '
    { printf "%s: start %s at +%.3f s\n", what, $2, (NR == 1 ? 0 : ($1 - t0) / 1000) }
    NR == 1 { t0 = $1 }
    NR > 1 && $1 - prev < gap * 1000 { bad = 1; printf "  %s started %.3f s after the one before it\n", $2, ($1 - prev) / 1000 }
    { prev = $1; n++ }
    END { if (n != 10) { print "only " n " of 10 started"; exit 1 } exit bad }'
}
export OWNCI_LIGHT_GAP="$gap" OWNCI_MAX_LOAD=100000 OWNCI_MAX_LIGHT=100
for how in order race; do
  QD="$(mktemp -d)"
  mkdir -p "$QD/light" "$QD/running" "$QD/heavy"
  echo "0.00 0.00 0.00 1/100 1" > "$QD/loadavg"
  export OWNCI_LOADAVG="$QD/loadavg"
  i=0
  while [ "$i" -lt 10 ]; do
    i=$((i + 1))
    sh "$0" ask "$QD" "$i" "$how" 2> /dev/null &
  done
  wait
  check "$QD" "$how" || rc=1
  rm -rf "$QD"
done
[ "$rc" -eq 0 ] && echo "test-queue: 10 starts each way, each at least $gap s after the one before it" || echo "test-queue: FAILED"
exit "$rc"
