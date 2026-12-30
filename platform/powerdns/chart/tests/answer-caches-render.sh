#!/usr/bin/env bash
# bp-powerdns: the name server keeps no answer. Every Pod has caches of its own
# and a change empties only those of the Pod that took it, so with a cache a
# region that holds copies can read the old serial right after it was told of a
# change, and does not transfer the zone.
#
#   A1 the rendered configuration sets the packet cache and both caches of
#      database answers to 0, each once.
#
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>`.
set -euo pipefail

chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
helm="${HELM_BIN:-helm}"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }

if [ -z "$(ls -A "$chart_dir/charts" 2>/dev/null)" ]; then
  lock=0
  [ ! -f "$chart_dir/Chart.lock" ] || lock=1
  "$helm" dependency build "$chart_dir" >/dev/null
  [ "$lock" = 1 ] || rm -f "$chart_dir/Chart.lock"
fi

"$helm" template powerdns "$chart_dir" -n powerdns > "$tmp/render.yaml"
yq -N 'select(.kind == "ConfigMap") | .data["4-additional.conf.j2"] | select(. != null)' "$tmp/render.yaml" > "$tmp/additional.conf"
grep -q '^secondary=yes$' "$tmp/additional.conf" || fail "A1 the server's additional configuration is not in the render"
for k in cache-ttl query-cache-ttl negquery-cache-ttl; do
  got="$(sed -n "s/^ *$k *= *//p" "$tmp/additional.conf" | tr '\n' ' ')"
  [ "$got" = "0 " ] || fail "A1 $k is '$got' in the rendered configuration, want one line with 0"
done
echo "PASS: A1 the name server keeps no answer"
