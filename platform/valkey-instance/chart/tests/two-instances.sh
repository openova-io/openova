#!/usr/bin/env bash
# bp-valkey-instance: two instances in one namespace share no object, no
# address, no password and no client.
# Usage: bash chart/tests/two-instances.sh [chart dir]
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
  bad="$(jq -rn --argjson one "$(objects "$1")" --argjson two "$(objects "$2")" '
    def names: map("\(.kind)/\(.metadata.name)") | unique;
    # The path of the password, out of the YAML text of the SecretProviderClass.
    def path: first(.[] | select(.kind == "SecretProviderClass")).spec.parameters.objects
      | capture("secretPath: *(?<path>[^\\n]+)").path;
    def pods: map(if .kind == "Pod" then .metadata.labels
                  elif .kind == "StatefulSet" or .kind == "Job" then .spec.template.metadata.labels
                  else empty end);
    def selects_one_of($pods): . as $want
      | any($pods[]; . as $have | all($want | to_entries[]; $have[.key] == .value));
    if ($one | names | length) < 8 then "fewer than eight objects rendered: the check would prove nothing" else
      ($one | names | . - (. - ($two | names)) | .[] | "both render \(.)"),
      (($one | path) as $path | select($path == ($two | path)) | "both read the password at \($path)"),
      ([$one, $two], [$two, $one] | . as [$a, $b] | ($b | pods) as $pods
        | $a[]
        | "\(.kind)/\(.metadata.name)" as $who
        | (select(.kind == "NetworkPolicy") | .spec.ingress[]?.from[].podSelector.matchLabels
            | select(selects_one_of($pods)) | "\($who) admits a client of the other instance"),
          (if .kind == "Service" then .spec.selector
           elif .kind == "StatefulSet" then .spec.selector.matchLabels
           elif .kind == "NetworkPolicy" then .spec.podSelector.matchLabels
           else empty end
            | select(selects_one_of($pods)) | "\($who) selects a pod of the other instance"))
    end
  ')" || { echo "the check crashed" >&2; return 1; }
  if [ -n "$bad" ]; then echo "$bad" >&2; return 1; fi
}

both() { # both <chart dir> <profile>
  helm template one "$1" --namespace org --set profile="$2" > "$TMP/one.yaml"
  helm template two "$1" --namespace org --set profile="$2" > "$TMP/two.yaml"
}

for profile in cache durable; do
  both "$CHART_DIR" $profile
  check "$TMP/one.yaml" "$TMP/two.yaml" || fail "profile $profile"
  echo "PASS two instances of profile $profile share nothing"
done

# broken <what> <sed expression> <file>: the check must refuse the change.
broken() {
  rm -rf "$TMP/chart"
  cp -r "$CHART_DIR" "$TMP/chart"
  sed -i "$2" "$TMP/chart/templates/$3"
  cmp -s "$CHART_DIR/templates/$3" "$TMP/chart/templates/$3" && fail "the case '$1' changed nothing"
  both "$TMP/chart" cache
  if check "$TMP/one.yaml" "$TMP/two.yaml" 2> "$TMP/why"; then fail "not found: $1"; fi
  if grep -q "the check crashed" "$TMP/why"; then fail "the check crashed on: $1: $(tail -1 "$TMP/why")"; fi
  echo "PASS refused: $1 ($(head -1 "$TMP/why"))"
}
broken "a fixed object name" 's/printf "%s-valkey" .Release.Name/print "valkey"/' _helpers.tpl
broken "a selector without the release" '/^app.kubernetes.io\/instance:/d' _helpers.tpl
broken "one client label for all" 's/printf "%s-client" (include "valkey-instance.name" .)/print "valkey-client"/' _helpers.tpl

# A name that would have to be cut is refused, because two cut names can be equal.
long=$(printf 'a%.0s' $(seq 46))
if helm template "$long" "$CHART_DIR" --namespace org > /dev/null 2> "$TMP/why"; then
  fail "a release name of 46 characters was accepted"
fi
grep -q 'has more than 45 characters' "$TMP/why" || fail "a long release name failed for another reason: $(cat "$TMP/why")"
helm template "${long%a}" "$CHART_DIR" --namespace org > /dev/null || fail "a release name of 45 characters was refused"
echo "PASS a release name of 46 characters fails the render, 45 are accepted"
