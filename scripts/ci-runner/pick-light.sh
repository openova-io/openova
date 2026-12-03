#!/bin/sh
# pick-light.sh: prints the name of the machine (/etc/ownci/machines) with the most room for one
# more light workflow: the fewest light workflows running and waiting there, an install counting
# as 4 (it leaves 6 places instead of 10). This machine wins a tie, and is the answer when no
# other machine answers within 5 seconds. run-pr.sh asks it before each light workflow, so the
# light workflows of a head spread over the three machines and none sits idle while one waits.
me="$(hostname)"
key=/root/.ssh/ownci_workers
probe='r=$(ls /var/lib/ci/queue/running 2> /dev/null | wc -l); w=$(ls /var/lib/ci/queue/light 2> /dev/null | wc -l); h=0; [ -n "$(ls /var/lib/ci/queue/host 2> /dev/null)" ] && h=4; flock -n /var/lib/ci/host.lock true 2> /dev/null || h=4; test -f /var/lib/ci/.installed || r=999; echo $((r + w + h))'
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
