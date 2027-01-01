#!/usr/bin/env bash
# bp-valkey-instance: a setting takes effect or fails the render, never neither
# (SVC-669). A: every setting of the order form at its default, its smallest and
# its largest value. B: what is refused. C: the volume of an instance that
# exists. D: the password the server starts with.
# Usage: bash chart/tests/settings-hold.sh [chart dir]
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL $1" >&2; exit 1; }

[ -d "$CHART_DIR/charts" ] || helm dependency build "$CHART_DIR" >/dev/null

# --- A. What is taken takes effect ------------------------------------------
# holds <what> <maxmemory policy memory-limit volume class password-epoch> <helm arguments>
holds() {
  local what="$1" want="$2" got
  shift 2
  helm template vk "$CHART_DIR" --namespace org "$@" > "$TMP/out.yaml" || fail "not rendered: $what"
  got="$(yq -o=json -I=0 'explode(.)' "$TMP/out.yaml" | jq -rs '
    map(select(type == "object"))
    | first(.[] | select(.kind == "StatefulSet")).spec as $server
    | (first(.[] | select(.kind == "ConfigMap")).data["valkey.conf"] | split("\n")
        | map(select(. != "") | capture("^(?<key>[^ ]+) (?<value>.*)$")) | from_entries) as $conf
    | ($server.volumeClaimTemplates // [] | first) as $claim
    | (first(.[] | select(.kind == "SecretProviderClass")).spec.parameters.objects
        | capture("/e(?<n>[0-9]+)\n").n) as $epoch
    | [$conf.maxmemory, $conf["maxmemory-policy"], $server.template.spec.containers[0].resources.limits.memory,
       ($claim.spec.resources.requests.storage // "none"), ($claim.spec.storageClassName // "default"),
       (if $server.template.metadata.annotations["catalyst.openova.io/password-epoch"] == $epoch then $epoch else "two epochs" end)]
    | join(" ")')"
  [ "$got" = "$want" ] || fail "$what: rendered '$got', not '$want'"
  echo "PASS $what: $got"
}
D=(--set profile=durable)
holds "nothing set" "192mb allkeys-lru 256Mi none default 1"
holds "profile durable" "1024mb noeviction 2048Mi 5Gi default 1" "${D[@]}"
holds "cache, smallest memory" "48mb allkeys-lru 64Mi none default 1" --set maxmemoryMiB=48
holds "cache, largest memory" "65536mb allkeys-lru 87381Mi none default 1" --set maxmemoryMiB=65536
holds "durable, smallest memory and volume" "48mb noeviction 96Mi 1Gi default 1" "${D[@]}" --set maxmemoryMiB=48,volume.size=1Gi
holds "durable, largest memory and its smallest volume" "65536mb noeviction 131072Mi 192Gi default 1" "${D[@]}" --set maxmemoryMiB=65536,volume.size=192Gi
holds "largest volume" "1024mb noeviction 2048Mi 999Gi default 1" "${D[@]}" --set volume.size=999Gi
holds "the most memory the default volume carries" "1706mb noeviction 3412Mi 5Gi default 1" "${D[@]}" --set maxmemoryMiB=1706
holds "a storage class" "1024mb noeviction 2048Mi 5Gi fast.ssd-1 1" "${D[@]}" --set volume.storageClass=fast.ssd-1
holds "largest epoch" "192mb allkeys-lru 256Mi none default 9999" --set generatedSecrets.password.epoch=9999
# What the order form fills in by itself, and what the platform adds.
printf '%s\n' 'profile: cache' 'maxmemoryMiB: 0' 'volume: {size: "", storageClass: ""}' \
  'generatedSecrets: {password: {epoch: 1}}' 'global: {imageRegistry: registry.example/proxy-dockerhub}' \
  'openova: {topology: {mode: singleton, self: a}, application: {name: vk}}' 'bindings: []' > "$TMP/form.yaml"
holds "the order form as it opens, with the values of the platform" "192mb allkeys-lru 256Mi none default 1" -f "$TMP/form.yaml"

# Every field of the order form is a value of the chart with the same default.
if [ -f "$CHART_DIR/../blueprint.yaml" ]; then
  yq -o=json '.spec.configSchema' "$CHART_DIR/../blueprint.yaml" | jq '
    def fields($at): if .properties then .properties | to_entries[] | .key as $k | .value | fields($at + [$k])
      else {key: ($at | join(".")), value: .default} end;
    [fields([])] | from_entries' > "$TMP/form.json"
  yq -o=json '.' "$CHART_DIR/values.yaml" > "$TMP/values.json"
  [ "$(jq length "$TMP/form.json")" -ge 5 ] || fail "fewer than five fields found in the order form"
  differ="$(jq -r --slurpfile values "$TMP/values.json" '
    to_entries[] | . as $f | ($values[0] | getpath($f.key | split("."))) as $v
    | select($v == null or $v != $f.value) | "\($f.key): form \($f.value), chart \($v)"' "$TMP/form.json")"
  [ -z "$differ" ] || fail "the order form and the chart differ: $differ"
  echo "PASS every field of the order form is a value of the chart, with its default"
fi

# --- B. What is refused, and the words that say why -------------------------
# refused <what> <words of the message> <helm arguments>
refused() {
  local what="$1" words="$2"
  shift 2
  if helm template vk "$CHART_DIR" --namespace org "$@" > /dev/null 2> "$TMP/why"; then
    fail "rendered: $what"
  fi
  grep -qF -- "$words" "$TMP/why" || fail "$what failed for another reason: $(cat "$TMP/why")"
  echo "PASS refused: $what"
}
refused "a volume for profile cache" 'volume.size "5Gi" has no effect with profile cache' --set volume.size=5Gi
refused "a storage class for profile cache" 'volume.storageClass "fast" has no effect with profile cache' --set volume.storageClass=fast
refused "a volume below three times the memory" "volume.size 2Gi is too small for maxmemoryMiB 1024: give it at least 3Gi" "${D[@]}" --set volume.size=2Gi
refused "more memory than the default volume carries" "volume.size 5Gi is too small for maxmemoryMiB 1707: give it at least 6Gi" "${D[@]}" --set maxmemoryMiB=1707
refused "too much memory" "maxmemoryMiB 65537 is more than 65536" --set maxmemoryMiB=65537
refused "a negative memory" 'maxmemoryMiB "-5" is not a whole number' --set maxmemoryMiB=-5
refused "memory of 47" "maxmemoryMiB 47 is less than 48" --set maxmemoryMiB=47
refused "a broken number of memory" "maxmemoryMiB" --set-json maxmemoryMiB=100.5
refused "memory as a word" "maxmemoryMiB" --set-string maxmemoryMiB=plenty
refused "a volume in Mi" 'volume.size "5120Mi" is not a whole number of Gi' "${D[@]}" --set volume.size=5120Mi
refused "a volume of 0" 'volume.size "0Gi" is not a whole number of Gi' "${D[@]}" --set volume.size=0Gi
refused "a volume of 1000Gi" 'volume.size "1000Gi" is not a whole number of Gi' "${D[@]}" --set volume.size=1000Gi
refused "a volume without a unit" "size" "${D[@]}" --set volume.size=5
refused "a storage class that is no name" 'volume.storageClass "Fast_SSD" is not the name of a storage class' "${D[@]}" --set volume.storageClass=Fast_SSD
refused "a password epoch of 0" "generatedSecrets.password.epoch 0 is not from 1 to 9999" --set generatedSecrets.password.epoch=0
refused "a password epoch of 10000" "generatedSecrets.password.epoch 10000 is not from 1 to 9999" --set generatedSecrets.password.epoch=10000
refused "a password epoch that is a word" "epoch" --set-string generatedSecrets.password.epoch=new
refused "a misspelled value" "maxmemoryMib" --set maxmemoryMib=512
refused "a misspelled value of the volume" "storageclass" "${D[@]}" --set volume.storageclass=fast
refused "an eviction rule, which the profile sets" "maxmemoryPolicy" --set maxmemoryPolicy=allkeys-lfu
refused "an image without a digest" "digest" --set image.digest=
refused "a function test that cannot wait" "timeoutSeconds" --set functionTest.timeoutSeconds=60

# --- C. An instance that exists ---------------------------------------------
# `helm template` asks no cluster, so a copy of the chart reads the StatefulSet
# that runs, and the volume an earlier instance left, from files in place of the
# two lookups.
cp -r "$CHART_DIR" "$TMP/chart"
sts="$TMP/chart/templates/statefulset.yaml"
grep -qF 'lookup "apps/v1" "StatefulSet" .Release.Namespace (include "valkey-instance.name" .)' "$sts" \
  || fail "the chart does not read the StatefulSet that runs"
sed -i 's|lookup "apps/v1" "StatefulSet" .Release.Namespace (include "valkey-instance.name" .)|(.Files.Get "live.yaml" \| fromYaml)|' "$sts"
grep -qF 'lookup "v1" "PersistentVolumeClaim" .Release.Namespace (printf "data-%s-0" (include "valkey-instance.name" .))' "$sts" \
  || fail "the chart does not read the volume that an earlier instance left"
sed -i 's|lookup "v1" "PersistentVolumeClaim" .Release.Namespace (printf "data-%s-0" (include "valkey-instance.name" .))|(.Files.Get "left.yaml" \| fromYaml)|' "$sts"
CHART_LIVE="$TMP/chart"
# running <helm arguments>: the instance that runs was installed with these.
running() {
  helm template vk "$CHART_DIR" --namespace org "$@" --show-only templates/statefulset.yaml > "$TMP/live.yaml"
  cp "$TMP/live.yaml" "$CHART_LIVE/live.yaml"
}
kept() { # kept <what> <helm arguments>
  local what="$1"
  shift
  helm template vk "$CHART_LIVE" --namespace org "$@" > /dev/null || fail "refused: $what"
  echo "PASS taken: $what"
}
changed() { # changed <what> <words> <helm arguments>
  local own="$CHART_DIR"
  CHART_DIR="$CHART_LIVE"
  refused "$@"
  CHART_DIR="$own"
}
running
kept "cache, more memory and a new password" --set maxmemoryMiB=512,generatedSecrets.password.epoch=2
changed "cache to durable" "profile durable cannot be set on this instance" "${D[@]}"
running "${D[@]}"
kept "durable, the same values" "${D[@]}"
kept "durable, the default size written out and more memory" "${D[@]}" --set volume.size=5Gi,maxmemoryMiB=1500
changed "durable to cache" "profile cache cannot be set on this instance" --set profile=cache
changed "a larger volume" 'volume.size "10Gi" cannot be set on this instance: its volume was made with "5Gi"' "${D[@]}" --set volume.size=10Gi
changed "another storage class" 'volume.storageClass "fast" cannot be set on this instance: its volume was made with ""' "${D[@]}" --set volume.storageClass=fast
running "${D[@]}" --set volume.storageClass=fast
kept "durable with its storage class" "${D[@]}" --set volume.storageClass=fast
# An earlier instance of the name was removed; its volume is still there.
rm "$CHART_LIVE/live.yaml"
printf '%s\n' 'metadata: {name: data-vk-valkey-0}' \
  'spec: {storageClassName: standard, resources: {requests: {storage: 8Gi}}}' > "$CHART_LIVE/left.yaml"
kept "the same size as the volume that was left" "${D[@]}" --set volume.size=8Gi
kept "profile cache beside a volume that was left" --set profile=cache
changed "another size than the volume that was left" 'volume.size "5Gi" has no effect: the volume data-vk-valkey-0 of an earlier instance of this name has "8Gi"' "${D[@]}"
changed "another class than the volume that was left" 'volume.storageClass "fast" has no effect' "${D[@]}" --set volume.size=8Gi,volume.storageClass=fast

# --- D. The password the server starts with ---------------------------------
# The init container's own script, with its three paths in a folder here.
helm template vk "$CHART_DIR" --namespace org --show-only templates/statefulset.yaml > "$TMP/server.yaml"
mkdir -p "$TMP/mnt" "$TMP/etc" "$TMP/run"
yq -r '.spec.template.spec.initContainers[0].command[2]' "$TMP/server.yaml" \
  | sed -e "s|/mnt/valkey-password|$TMP/mnt|g" -e "s|/etc/valkey|$TMP/etc|g" -e "s|/run/valkey|$TMP/run|g" > "$TMP/init.sh"
echo "port 6379" > "$TMP/etc/valkey.conf"
starts() { rm -f "$TMP/run/valkey.conf"; printf '%s' "$1" > "$TMP/mnt/password"; sh "$TMP/init.sh" 2> "$TMP/why"; }
stops() { # stops <what> <password> <words>
  if starts "$2"; then fail "the server starts with $1"; fi
  grep -qF "$3" "$TMP/why" || fail "$1 stopped for another reason: $(cat "$TMP/why")"
  [ ! -e "$TMP/run/valkey.conf" ] || fail "$1 left a configuration"
  echo "PASS the server does not start with $1"
}
good=0123456789abcdefghijABCDEFGHIJxy
starts "$good" || fail "a password of 32 letters and digits was refused: $(cat "$TMP/why")"
[ "$(tail -n 1 "$TMP/run/valkey.conf")" = "requirepass $good" ] || fail "the configuration does not carry the password"
echo "PASS the server starts with 32 letters and digits"
stops "a password of 31 characters" "${good%y}" "fewer than 32 characters"
stops "no password" "" "is empty"
stops "a password with a space" "$good $good" "a character that the configuration file does not take"
