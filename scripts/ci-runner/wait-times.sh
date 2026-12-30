#!/bin/sh
# wait-times.sh [hours]: how long the workflows of pull requests waited from ready to started, on all
# check machines (/etc/ownci/machines) in the last hours (24): how many, the median, and the time
# within which 90 % started, for light and for host workflows. A workflow is ready when its round
# hands it out (light-run.sh, run-pr.sh: OWNCI_READY, OWNCI_HOST_SINCE) and has started when a machine's queue
# admitted it (queue.sh, admitted.log), wherever it waited in between and however often it moved.
# It only reads. Exits 1 when a machine did not answer: its workflows are missing then.
set -u
hours="${1:-24}"
case "$hours" in "" | *[!0-9]*) echo "usage: wait-times.sh [hours]" >&2; exit 2 ;; esac
since=$((($(date +%s) - hours * 3600) * 1000))
me="$(hostname)"
key=/root/.ssh/ownci_workers
starts='cat /var/lib/ci/queue/admitted.log'
all="$(mktemp)"
trap 'rm -f "$all"' EXIT
silent=""
while read -r m a _; do
  case "$m" in "" | "#"*) continue ;; esac
  if [ "$m" = "$me" ]; then
    sh -c "$starts" >> "$all" 2> /dev/null || silent="$silent $m"
  else
    timeout 20 ssh -i "$key" -o BatchMode=yes -o ConnectTimeout=5 "root@$a" "$starts" < /dev/null >> "$all" 2> /dev/null || silent="$silent $m"
  fi
done < /etc/ownci/machines
for mode in light host; do
  # The rank of a value: the first that at least half, or 90 %, are not over.
  # "back": the workflow gave the place of its last line up before anything of it ran (run-workflow.sh).
  awk -v m="$mode" -v since="$since" '$2 != m || $1 < since {next}
    $5 ~ /^[0-9]+$/ {w[NR] = $5; at[$3 " " $4] = NR}
    $5 == "back" {delete w[at[$3 " " $4]]}
    END {for (i in w) print w[i]}' "$all" | sort -n | awk -v m="$mode" '
    {v[NR] = $1}
    END {
      if (NR == 0) print m ": none"
      else printf "%s: %d started, ready to started: median %d s, 90 %% within %d s\n", m, NR, v[int((NR + 1) / 2)], v[int((NR * 9 + 9) / 10)]
    }'
done
[ -z "$silent" ] || { echo "no answer from$silent"; exit 1; }
