#!/bin/sh
# pick-light.sh: prints the name of the machine (/etc/ownci/machines) with the most room for one
# more light workflow: the lowest 1-minute load per core, then the fewest light workflows
# running and waiting there. This machine wins a tie, and is the answer when no other machine
# answers within 5 seconds. light-run.sh asks it for a workflow that goes its round's own way: the
# common line of all machines (ownci turn) is away, or this machine takes no part in it.
#
# pick-light.sh -probe: this machine's own room, asked by the common line for a light workflow
# that waits: "room <places> <heavy> <running> <waiting> <load per core x 100> <numbers>", or
# nothing when it takes none (not installed, kept free by queue/drain, the machine that holds the login
# that publishes, /etc/ownci/ghcr-push.token, less than OWNCI_MIN_DISK_GB
# of free disk).
#   places   light workflows its queue would admit now, by the queue's own rule (queue.sh, room)
#   heavy    1 when a workflow of heavy-workflows.txt runs or waits here
#   waiting  light workflows in its own queue: while one waits, nothing more is sent
#   numbers  the workflows that arrived from the common line in the last ten minutes, or "-"
# Read in this order: the numbers, the queue, what runs. A workflow that moves on between two of
# them is then counted twice for a moment, never missed.
if [ "${1:-}" = -probe ]; then
  here="$(cd "$(dirname "$0")" && pwd)"
  CI="${OWNCI_CI:-/var/lib/ci}"
  QD="$CI/queue"
  # shellcheck source=/dev/null
  if [ -f "${OWNCI_MACHINE_ENV:-/etc/ownci/machine.env}" ]; then . "${OWNCI_MACHINE_ENV:-/etc/ownci/machine.env}"; fi
  [ -f "$CI/.installed" ] || exit 0
  [ ! -e "$QD/drain" ] || exit 0
  [ ! -e "${OWNCI_PUSH_LOGIN:-/etc/ownci/ghcr-push.token}" ] || exit 0
  # An answer that is no number (df failed) is no reason to pass the machine over.
  disk_gb="$(df --output=avail -B1G "$CI" 2> /dev/null | tail -n 1 | tr -d ' ')"
  case "$disk_gb" in
    "" | *[!0-9]*) ;;
    *) [ "$disk_gb" -ge "${OWNCI_MIN_DISK_GB:-40}" ] || exit 0 ;;
  esac
  mkdir -p "$QD/turns" "$QD/light" "$QD/running" "$QD/heavy"
  find "$QD/turns" -type f -mmin +10 -delete 2> /dev/null
  # shellcheck disable=SC2012 # the names are numbers
  numbers="$(ls "$QD/turns" | paste -s -d, -)"
  heavy=0
  waiting=0
  for t in "$QD/light/"*; do
    [ -e "$t" ] || continue
    f="${t##*/}"
    kill -0 "$(printf '%s' "$f" | cut -d_ -f3)" 2> /dev/null || continue
    waiting=$((waiting + 1))
    s="$(printf '%s' "$f" | cut -d_ -f4-)"
    ! awk -v s="$s" '$1 !~ /^#/ && NF >= 2 {sub(/\.ya?ml$/, "", $1); if ($1 == s) f = 1} END {exit !f}' "$here/heavy-workflows.txt" 2> /dev/null || heavy=1
  done
  for h in "$QD/heavy/"*; do
    [ ! -e "$h" ] || ! kill -0 "${h##*/}" 2> /dev/null || heavy=1
  done
  runs=0
  for f in "$QD/running/"*; do
    [ ! -e "$f" ] || ! kill -0 "${f##*/}" 2> /dev/null || runs=$((runs + 1))
  done
  # queue.sh reads these.
  # shellcheck disable=SC2034
  mode=light PR=0 wf=probe EVENT=pull_request heavy_others="" q="$QD/light" ticket="" HOST_LOCK="$CI/host.lock" probe=1
  # shellcheck source=queue.sh
  . "$here/queue.sh"
  places=0
  if room; then
    places=$((max_light - running))
  else
    # A light workflow waits and finds no room here: it goes before an install (queue.sh, 30 s).
    : > "$QD/light.waits"
  fi
  echo "room $places $heavy $runs $waiting $(awk -v c="$(nproc)" '{print int($1 * 100 / c)}' /proc/loadavg) ${numbers:--}"
  exit 0
fi

me="$(hostname)"
key=/root/.ssh/ownci_workers
probe='l=$(awk "{print int(\$1 * 100 / $(nproc))}" /proc/loadavg); j=$(docker ps -q --filter name=^act- 2> /dev/null | wc -l); w=$(ls /var/lib/ci/queue/light 2> /dev/null | wc -l); test -f /var/lib/ci/.installed || l=99999; test -e /var/lib/ci/queue/drain && l=99999; test -e /etc/ownci/ghcr-push.token && l=99999; echo $((l * 1000 + j * 10 + w))'
best="$me"
bestn="$(sh -c "$probe")"
[ -s /etc/ownci/machines ] || { echo "$best"; exit 0; }
while read -r m a _; do
  case "$m" in "" | "#"*) continue ;; esac
  [ "$m" = "$me" ] && continue
  n="$(timeout 5 ssh -i "$key" -o BatchMode=yes -o ConnectTimeout=3 "root@$a" "$probe" < /dev/null 2> /dev/null)"
  case "$n" in "" | *[!0-9]*) continue ;; esac
  if [ "$n" -lt "$bestn" ]; then best="$m"; bestn="$n"; fi
done < /etc/ownci/machines
echo "$best"
