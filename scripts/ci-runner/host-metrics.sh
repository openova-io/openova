#!/bin/sh
# host-metrics.sh <out dir> - samples the machine while a host workflow runs, until killed:
#   metrics.tsv  every 10 s: time, bytes received and sent by the network interface of the
#                default route since the last sample, the 1-minute load, the share of CPU busy;
#   events-<machine>.txt  every 60 s, from each machine of the local pack: the image events of
#                its cluster (Pulling, Pulled, Failed with their times and messages: "Successfully
#                pulled image X in Ns (Ms including waiting). Image size: B bytes").
set -u
out="$1"
mkdir -p "$out"
nic="$(ip -4 route show default | awk '{print $5; exit}')"
rx() { awk -v n="$nic:" '$1 == n {print $2}' /proc/net/dev; }
tx() { awk -v n="$nic:" '$1 == n {print $10}' /proc/net/dev; }
cpu() { awk '$1 == "cpu" {print $2 + $3 + $4 + $6 + $7 + $8, $5}' /proc/stat; }
printf 'time\trx_bytes\ttx_bytes\tload1\tcpu_busy_pct\n' > "$out/metrics.tsv"
r0="$(rx)"; t0="$(tx)"
# shellcheck disable=SC2046 # two numbers
set -- $(cpu); b0="$1"; i0="$2"
n=0
while :; do
  sleep 10
  r1="$(rx)"; t1="$(tx)"
  # shellcheck disable=SC2046 # two numbers
  set -- $(cpu); b1="$1"; i1="$2"
  busy=$(( (b1 - b0) * 100 / ((b1 - b0) + (i1 - i0) + 1) ))
  printf '%s\t%s\t%s\t%s\t%s\n' "$(date -u +%H:%M:%S)" $((r1 - r0)) $((t1 - t0)) "$(cut -d' ' -f1 /proc/loadavg)" "$busy" >> "$out/metrics.tsv"
  r0="$r1"; t0="$t1"; b0="$b1"; i0="$i1"
  n=$((n + 1))
  if [ $((n % 6)) -eq 0 ]; then
    for m in $(docker ps --format '{{.Names}}' | grep '^catalyst-sov-.*-cp1$'); do
      docker exec "$m" /usr/local/bin/k3s kubectl get events -A --field-selector involvedObject.kind=Pod \
        -o custom-columns='FIRST:.firstTimestamp,LAST:.lastTimestamp,REASON:.reason,OBJ:.involvedObject.name,NS:.involvedObject.namespace,MSG:.message' \
        2> /dev/null | grep -E ' (Pulling|Pulled|Failed|BackOff|ErrImagePull) ' > "$out/events-$m.tmp" && mv "$out/events-$m.tmp" "$out/events-$m.txt"
    done
  fi
done
