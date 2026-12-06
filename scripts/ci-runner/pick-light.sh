#!/bin/sh
# pick-light.sh: prints the name of the machine (/etc/ownci/machines) with the most room for one
# more light workflow: the lowest 1-minute load per core, then the fewest light workflows
# running and waiting there. This machine wins a tie, and is the answer when no other machine
# answers within 5 seconds. A machine whose host workflow is in its bring-up (queue.sh,
# host.bringup), where no light workflow starts, comes after every other one that answers; one
# whose Docker does not list its job containers counts 99 of them, never none.
# run-pr.sh asks it before each light workflow, so the
# light workflows of a head spread over the three machines and none sits idle while one waits.
me="$(hostname)"
key=/root/.ssh/ownci_workers
probe='l=$(awk "{print int(\$1 * 100 / $(nproc))}" /proc/loadavg); if j=$(docker ps -q --filter name=^act- 2> /dev/null); then j=$(printf "%s" "$j" | grep -c .); else j=99; fi; w=$(ls /var/lib/ci/queue/light 2> /dev/null | wc -l); set -- $(cat /var/lib/ci/queue/host.bringup 2> /dev/null); test -n "$2" && kill -0 "$2" 2> /dev/null && test "$(date +%s%3N)" -lt "$1" && l=99998; test -f /var/lib/ci/.installed || l=99999; test -e /var/lib/ci/queue/drain && l=99999; echo $((l * 1000 + j * 10 + w))'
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
