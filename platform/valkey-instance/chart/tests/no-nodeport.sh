#!/usr/bin/env bash
# bp-valkey-instance: every Service is a ClusterIP without a node port, and no
# pod opens a port of its node.
# Usage: bash chart/tests/no-nodeport.sh [chart dir]
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL $1" >&2; exit 1; }

[ -d "$CHART_DIR/charts" ] || helm dependency build "$CHART_DIR" >/dev/null

# objects <file>: the rendered objects as one JSON list.
objects() { yq -o=json -I=0 'explode(.)' "$1" | jq -s 'map(select(type == "object"))'; }

check() {
  local bad
  bad="$(objects "$1" | jq -r '
    def pod: if .kind == "Pod" then .spec else .spec.template.spec end;
    (map(select(.kind == "Service")) | length) as $services
    | if $services != 2 then "expected two Services, found \($services)" else
        .[]
        | "\(.kind) \(.metadata.name)" as $who
        | (select(.kind == "Service") | .spec
            | (select((.type // "ClusterIP") != "ClusterIP") | "\($who) is of type \(.type)"),
              (select(any(.ports[]; (.nodePort // 0) != 0)) | "\($who) asks for a node port"),
              (select((.externalIPs // []) != []) | "\($who) has external addresses")),
          (pod | select(. != null)
            | select(.hostNetwork == true or any(.containers[].ports[]?; (.hostPort // 0) != 0))
            | "\($who) opens a port of its node")
      end
  ')" || { echo "the check crashed" >&2; return 1; }
  if [ -n "$bad" ]; then echo "$bad" >&2; return 1; fi
}

for profile in cache durable; do
  helm template vk "$CHART_DIR" --namespace org --set profile=$profile > "$TMP/$profile.yaml"
  check "$TMP/$profile.yaml" || fail "profile $profile"
  echo "PASS profile $profile has two ClusterIP Services and no port of a node"
done

# broken <what> <sed expression> <template>: the check must refuse the change.
broken() {
  rm -rf "$TMP/chart"
  cp -r "$CHART_DIR" "$TMP/chart"
  sed -i "$2" "$TMP/chart/templates/$3"
  cmp -s "$CHART_DIR/templates/$3" "$TMP/chart/templates/$3" && fail "the case '$1' changed nothing"
  helm template vk "$TMP/chart" --namespace org > "$TMP/broken.yaml"
  if check "$TMP/broken.yaml" 2> "$TMP/why"; then fail "not found: $1"; fi
  if grep -q "the check crashed" "$TMP/why"; then fail "the check crashed on: $1: $(tail -1 "$TMP/why")"; fi
  echo "PASS refused: $1 ($(head -1 "$TMP/why"))"
}
broken "a Service that is reached from outside the cluster" 's/type: ClusterIP/type: LoadBalancer/' service.yaml
broken "a port of the node" 's/containerPort: 6379/containerPort: 6379\n              hostPort: 6379/' statefulset.yaml
