#!/bin/sh
# test-queue.sh: ten light workflows ask the queue of one machine at the same moment (queue.sh,
# with a scratch queue folder and a stand-in for docker); they must start one at a time, at least
# OWNCI_LIGHT_GAP (10) seconds apart: the starts the queue records ($QD/admitted.log, under its
# admission lock). Twice: through the queue's order (wait_turn), and with every asker calling
# admit at once, as if each took itself for the first (only the lock keeps them apart). Prints
# each start; exits 1 when two starts are closer. Takes about twenty gaps. Run it on a machine of
# the runner (it needs flock and GNU date).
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
check() { # <queue folder> <what>
  awk '{print $1, $3}' "$1/admitted.log" | sort -n | awk -v gap="$gap" -v what="$2" '
    { printf "%s: start %s at +%.3f s\n", what, $2, (NR == 1 ? 0 : ($1 - t0) / 1000) }
    NR == 1 { t0 = $1 }
    NR > 1 && $1 - prev < gap * 1000 { bad = 1; printf "  %s started %.3f s after the one before it\n", $2, ($1 - prev) / 1000 }
    { prev = $1; n++ }
    END { if (n != 10) { print "only " n " of 10 started"; exit 1 } exit bad }'
}
export OWNCI_LIGHT_GAP="$gap" OWNCI_MAX_LOAD=100000 OWNCI_MIN_FREE_GB=0 OWNCI_MAX_LIGHT=100 OWNCI_MAX_JOBS=100000
rc=0
for how in order race; do
  QD="$(mktemp -d)"
  mkdir -p "$QD/light" "$QD/running" "$QD/heavy"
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
