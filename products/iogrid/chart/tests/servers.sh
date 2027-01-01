#!/usr/bin/env bash
# bp-iogrid chart test: bash products/iogrid/chart/tests/servers.sh [<chart dir>]
#
# The cache and the event server that are ordered before ioGrid. ../../README.md has the three orders. Here the two
# servers are rendered from their own charts, under the names that the platform's own function gives their releases, and
# everything that the order of ioGrid says of them is compared with what is there. The same names stand in ci/*.yaml,
# in scripts/netpol-render-inputs.json and in the commands of the README. And the card depends on both, because the
# platform closes the way to every release of the namespace that an Application does not depend on. ioGrid's own release
# gets its name in the same way: the card has to name its cluster, and the longest name of an order has to fit.
# Needs go, helm, yq (mikefarah) and jq.
set -euo pipefail

CHART="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
ROOT="$(cd "$CHART/../../.." && pwd)"
README="$CHART/../README.md"
CARD="$CHART/../blueprint.yaml"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
bad=0
same() { if [ "$2" = "$3" ]; then echo "ok   $1"; else echo "FAIL $1" >&2; diff <(printf '%s\n' "$2") <(printf '%s\n' "$3") | sed 's/^/     /' >&2 || true; bad=1; fi; }

# HRNameFor names the release of an order on a cluster. Its package is internal to the controllers' module, so a
# program of three lines is laid over that module; nothing is written into the tree.
grep -q "^func HRNameFor(app, cluster string) string" "$ROOT/core/controllers/application/internal/render/fanout.go"
CONTROLLERS="$ROOT/core/controllers"
cat > "$TMP/main.go" <<'END'
package main

import (
	"fmt"
	"os"

	"github.com/openova-io/openova/core/controllers/application/internal/render"
)

func main() { fmt.Println(render.HRNameFor(os.Args[1], os.Args[2])) }
END
jq -n --arg at "$CONTROLLERS/application/cmd/release-name/main.go" --arg from "$TMP/main.go" '{Replace: {($at): $from}}' > "$TMP/overlay.json"
(cd "$CONTROLLERS" && GOWORK=off go build -overlay "$TMP/overlay.json" -o "$TMP/release-name" ./application/cmd/release-name)

sed -n '/^```json$/,/^```$/p' "$README" | grep -v '^```' | jq -s '.' > "$TMP/orders.json"
same "the README has three orders, the two servers before ioGrid" "bp-valkey-instance bp-nats-jetstream bp-iogrid" "$(jq -r 'map(.blueprint) | join(" ")' "$TMP/orders.json")"
same "all in one Organization and Environment" 1 "$(jq 'map([.org, .environment]) | unique | length' "$TMP/orders.json")"
same "the card depends on both Blueprints" "bp-nats-jetstream bp-valkey-instance" "$(yq '[.spec.depends[].blueprint] | sort | join(" ")' "$CARD")"
order() { jq -r --arg b "$1" ".[] | select(.blueprint == \$b) | $2" "$TMP/orders.json"; }
NAMESPACE="$(order bp-iogrid .org)"

# placed <blueprint> <its card>: $release, the name that the platform gives the release of the README's order
placed() {
  local topology cluster
  topology="$(order "$1" '.topology // ""')"
  [ -n "$topology" ] || topology="$(yq '.spec.topology.defaults["single-region"]' "$2")" # as the order route does
  same "$1: its card is the one of this name, and offers the topology" "$1 true" "$(T="$topology" yq '.metadata.name + " " + ([.spec.topology.supported[] == strenv(T)] | any | tostring)' "$2")"
  # Without a cluster in the card the platform neither waits for the servers nor runs the function test.
  cluster="$(T="$topology" yq '.spec.topology.perTopology[strenv(T)].placement.clusters // [] | join(" ")' "$2")"
  same "$1: its card names the cluster" "A" "$cluster"
  release="$("$TMP/release-name" "$(order "$1" .name)" "$cluster")"
}

echo "== ioGrid itself"
placed bp-iogrid "$CARD"
same "its release has the cluster in its name, and the README says so" "grid-rtz-a true" "$release $(grep -qF "the order \`$(order bp-iogrid .name)\` makes the release \`$release\`" "$README" && echo true)"
# The order route takes names by this expression (instances/create.go): 40 characters between the first and the last one.
same "an order has a name of at most 42 characters" 1 "$(grep -cF 'NameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,40}[a-z0-9]$`)' "$ROOT/products/catalyst/bootstrap/api/internal/instances/create.go")"
LONGEST="$("$TMP/release-name" a23456789-123456789-123456789-123456789-1z A)"
same "and its release is one that the chart takes" "a23456789-123456789-123456789-123456789-1z-rtz-a yes" "$LONGEST $(helm template "$LONGEST" "$CHART" -n "$NAMESPACE" -f "$CHART/ci/render-values.yaml" > /dev/null 2> "$TMP/err" && echo yes || cat "$TMP/err")"

library="$TMP/platform/secrets-lib/chart"
mkdir -p "${library%/*}"; cp -r "$ROOT/platform/secrets-lib/chart" "$library"
# serve <blueprint> <its chart> <its card>: $release, and $TMP/<blueprint>.json with what it installs
serve() {
  local at="$TMP/platform/$1/chart"
  placed "$1" "$3"
  # A copy, beside one of the library that both charts name as ../../secrets-lib/chart.
  mkdir -p "$TMP/platform/$1"; cp -r "$2" "$at"
  "$ROOT/scripts/helm-dep.sh" build "$at" > "$TMP/dep" 2>&1 || { tail -n 5 "$TMP/dep" >&2; exit 1; }
  # The values of the card, and over them those of the order: a key of the order replaces the whole key of the card.
  yq -o=json '.spec.manifests.values // {}' "$3" > "$TMP/card.json"
  order "$1" .values > "$TMP/order.json"
  jq -s '.[0] + .[1]' "$TMP/card.json" "$TMP/order.json" > "$TMP/values.json"
  helm template "$release" "$at" -n "$NAMESPACE" -f "$TMP/values.json" > "$TMP/raw.yaml" 2> "$TMP/err" || { cat "$TMP/err" >&2; exit 1; }
  yq -o=json -I=0 '.' "$TMP/raw.yaml" | jq -s 'map(select(. != null))' > "$TMP/$1.json"
}
# compare <blueprint> <cache or events>: what ioGrid is told, against what $release installs
compare() {
  local f="$TMP/$1.json" told
  told="$(order bp-iogrid ".values.$2")"
  same "$2: a Service of that name has the port" "$(jq -r '.host' <<< "$told") $(yq ".$2.port" "$CHART/values.yaml")" \
    "$(jq -r --arg h "$(jq -r .host <<< "$told")" '.[] | select(.kind == "Service" and .metadata.name == $h) | "\(.metadata.name) \(.spec.ports[] | .port)"' "$f")"
  same "$2: the class brings the password as the file that ioGrid reads" "$(jq -r .passwordClass <<< "$told") password" \
    "$(jq -r '.[] | select(.kind == "SecretProviderClass") | "\(.metadata.name) \(.spec.parameters.objects | scan("objectName: \"?([a-z.-]+)")[0])"' "$f")"
  # the pods that the Service sends its callers to, and nobody else in this release
  same "$2: the labels are those of its pods" "StatefulSet $(jq -cS .podLabels <<< "$told")" \
    "$(jq -r --arg h "$(jq -r .host <<< "$told")" --argjson l "$(jq -c .podLabels <<< "$told")" '(.[] | select(.kind == "Service" and .metadata.name == $h) | .spec.selector) as $to
      | .[] | select(.kind == "StatefulSet" or .kind == "Deployment") | .spec.template.metadata.labels as $have | select($to | to_entries | all($have[.key] == .value))
      | "\(.kind) \($l | with_entries(.value = $have[.key]) | to_entries | sort_by(.key) | from_entries | tojson)"' "$f")"
  same "$2: they name the release" "$release" "$(jq -r '.podLabels["app.kubernetes.io/instance"]' <<< "$told")"
  same "$2: the labels of its callers are those that its network policy admits" "$(jq -cS '.clientLabels // {}' <<< "$told")" \
    "$(jq -cS '[.[] | select(.kind == "NetworkPolicy") | .spec.ingress[]? | select(.ports[]? | .port == 6379 or .port == 4222 or .port == "nats" or .port == "valkey") | .from[]? | .podSelector.matchLabels // {}] | unique | if length == 1 then .[0] else . end' "$f")"
  for ci in "$CHART"/ci/*.yaml; do same "$2: ${ci##*/} says the same" "$(jq -cS . <<< "$told")" "$(yq -o=json -I=0 ".$2" "$ci" | jq -cS .)"; done
  same "$2: and so do the inputs of the network check" "$(jq -r --arg s "$2" '. as $o | ["host", "username", "passwordClass"][] | select($o[.]) | "\($s).\(.)=\($o[.])"' <<< "$told")
$2.podLabels.app\\.kubernetes\\.io/instance=$release$(jq -r --arg s "$2" '.clientLabels // {} | to_entries[] | "\n\($s).clientLabels.\(.key)=\(.value)"' <<< "$told")" \
    "$(jq -r --arg s "$2" '.["products/iogrid/chart"].set[] | split(",")[] | select(startswith($s + "."))' "$ROOT/scripts/netpol-render-inputs.json")"
  same "$2: the README names the release" "true" "$(grep -qF "\`$release\`" "$README" && echo true)"
}

echo "== the cache"
serve bp-valkey-instance "$ROOT/platform/valkey-instance/chart" "$ROOT/platform/valkey-instance/blueprint.yaml"
compare bp-valkey-instance cache
same "cache: usage of the proxy outlives a restart, and is not thrown away when it is full" "noeviction appendonly 1 volume" \
  "$(jq -r '([.[] | select(.kind == "ConfigMap") | .data[]?] | join("\n")) as $c | "\($c | scan("maxmemory-policy ([a-z-]+)")[0]) \($c | if test("appendonly yes") then "appendonly" else "in memory" end) \([.[] | select(.kind == "StatefulSet") | .spec.volumeClaimTemplates[]?] | length) volume"' "$TMP/bp-valkey-instance.json")"

echo "== the event server"
serve bp-nats-jetstream "$ROOT/platform/nats-jetstream/chart" "$ROOT/platform/nats-jetstream/blueprint.yaml"
compare bp-nats-jetstream events
E="$TMP/bp-nats-jetstream.json"
same "events: the user is the one that the server knows" "$(order bp-iogrid .values.events.username)" "$(jq -r '.[] | select(.kind == "ConfigMap") | .data["nats.conf"] // empty | scan("user: ([a-z]+)")[0]' "$E")"
same "events: its volume has room for 90 days" "10Gi" "$(jq -r '.[] | select(.kind == "StatefulSet") | .spec.volumeClaimTemplates[].spec.resources.requests.storage' "$E")"
# "Move from an installation with its own servers" asks the pod for the password of the user
same "events: the commands of the README meet its pod, its container and the file" "NEW=$release $release-nats nats /var/run/secrets/openova/password" \
  "$(grep -oE "NEW=[a-z0-9-]+" "$README") $(jq -r '.[] | select(.kind == "StatefulSet") | "\(.metadata.name) \(.spec.template.spec.containers[] | select(.name == "nats") | .name as $n | .volumeMounts[] | select(.name == "credential") | "\($n) \(.mountPath)")"' "$E")/$(grep -oE "cat /var/run/secrets/openova/[a-z-]+" "$README" | sed 's,.*/,,')"

[ "$bad" = 0 ] || { echo "servers: FAILED" >&2; exit 1; }
echo "servers: all cases passed"
