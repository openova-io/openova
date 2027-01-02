#!/usr/bin/env bash
# bp-valkey-instance: what each profile renders, and the values that must fail
# the render.
# Usage: bash chart/tests/profiles.sh [chart dir]
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL $1" >&2; exit 1; }

[ -d "$CHART_DIR/charts" ] || helm dependency build "$CHART_DIR" >/dev/null

# objects <file>: the rendered objects as one JSON list.
objects() { yq -o=json -I=0 'explode(.)' "$1" | jq -s 'map(select(type == "object"))'; }

check() { # check <cache|durable> <file>
  local bad
  bad="$(objects "$2" | jq -r --arg profile "$1" '
    first(.[] | select(.kind == "StatefulSet")).spec as $server
    | $server.template.spec.containers[0] as $box
    | (first(.[] | select(.kind == "ConfigMap")).data["valkey.conf"] | split("\n")
        | map(select(. != "") | capture("^(?<key>[^ ]+) (?<value>.*)$")) | from_entries) as $conf
    | { cache: {append: "no", policy: "allkeys-lru", maxmemory: "192mb", volumes: 0, data: false,
          resources: {requests: {cpu: "100m", memory: "128Mi"}, limits: {cpu: "100m", memory: "256Mi"}}},
        durable: {append: "yes", policy: "noeviction", maxmemory: "1024mb", volumes: 1, data: true,
          resources: {requests: {cpu: "100m", memory: "1024Mi"}, limits: {cpu: "250m", memory: "2048Mi"}}}
      }[$profile] as $want
    | {append: $conf.appendonly, policy: $conf["maxmemory-policy"], maxmemory: $conf.maxmemory,
       volumes: ($server.volumeClaimTemplates // [] | length),
       data: any($box.volumeMounts[]; .mountPath == $conf.dir),
       resources: $box.resources} as $got
    | ($want | keys[] | select($got[.] != $want[.]) | "\(.) is \($got[.]), not \($want[.])"),
      (select($profile == "durable" and $conf.appendfsync != "everysec") | "the append-only file is not written each second"),
      (select($server.replicas != 1) | "more than one server")
  ')" || { echo "the check crashed" >&2; return 1; }
  if [ -n "$bad" ]; then echo "$bad" >&2; return 1; fi
}

helm template vk "$CHART_DIR" --namespace org > "$TMP/cache.yaml"
helm template vk "$CHART_DIR" --namespace org -f "$CHART_DIR/ci/render-values.yaml" > "$TMP/durable.yaml"
check cache "$TMP/cache.yaml" || fail "profile cache"
echo "PASS profile cache: no append-only file, no volume, keys evicted"
check durable "$TMP/durable.yaml" || fail "profile durable"
echo "PASS profile durable: append-only file each second, one volume, writes refused when full"
if check durable "$TMP/cache.yaml" 2> /dev/null; then fail "profile cache passed as durable"; fi
if check cache "$TMP/durable.yaml" 2> /dev/null; then fail "profile durable passed as cache"; fi
echo "PASS the check tells the two profiles apart"

# refused <what> <words of the message> <helm arguments>
refused() {
  local what="$1" words="$2"
  shift 2
  if helm template vk "$CHART_DIR" --namespace org "$@" > /dev/null 2> "$TMP/why"; then
    fail "rendered: $what"
  fi
  grep -qF "$words" "$TMP/why" || fail "$what failed for another reason: $(cat "$TMP/why")"
  echo "PASS the render fails: $what"
}
refused "no declaration of the password" "generatedSecrets.password is required" --set generatedSecrets.password=null
refused "no declared secrets at all" "generatedSecrets.password is required" --set generatedSecrets=null
refused "no epoch" "epoch" --set generatedSecrets.password.epoch=null
refused "a password copied from a Secret that somebody wrote" "epoch only, not seedFrom" --set generatedSecrets.password.seedFrom.name=mine,generatedSecrets.password.seedFrom.key=weak
refused "an empty password" "epoch only, not placeholder" --set generatedSecrets.password.placeholder=true
refused "a short password" "epoch only, not length" --set generatedSecrets.password.length=8
refused "a password with symbols" "epoch only, not symbols" --set generatedSecrets.password.symbols=4
refused "another key" "epoch only, not key" --set generatedSecrets.password.key=token
refused "a second secret beside the password" "the entry password only, not other" --set generatedSecrets.other.delivery=mounted,generatedSecrets.other.scope=shared,generatedSecrets.other.epoch=1,generatedSecrets.other.seedFrom.name=mine,generatedSecrets.other.seedFrom.key=weak
refused "a password in a Secret object" "must have delivery mounted" --set generatedSecrets.password.delivery=synced
refused "a password that two instances share" "perRelease true" --set generatedSecrets.password.perRelease=false
refused "an unknown profile" "neither cache nor durable" --set profile=both
refused "too little memory" "is less than 48" --set maxmemoryMiB=10
refused "a volume size that is no quantity" "is not a whole number of Gi from 1Gi to 999Gi" --set profile=durable --set-string volume.size=5GB
refused "a volume size that adds a line" "is not a whole number of Gi from 1Gi to 999Gi" --set profile=durable --set-string 'volume.size=5Gi
x: y'
