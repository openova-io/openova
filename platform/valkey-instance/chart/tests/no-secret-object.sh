#!/usr/bin/env bash
# bp-valkey-instance: the password is in no Secret object, no environment
# variable and no argument, also not of a probe (ADR-0018 S11, S12). Read from the rendered objects.
# Usage: bash chart/tests/no-secret-object.sh [chart dir]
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
    # The pods that hold the password: the server and its function test. The
    # Job that generates the password belongs to platform/secrets-lib.
    def tests: .kind == "Job" and .metadata.labels["catalyst.openova.io/function-test"] == "true";
    def pod: if .kind == "StatefulSet" or tests then .spec.template.spec else null end;
    # Every command the container runs: its own and those of its probes.
    def commands: .command, .args, (.readinessProbe, .livenessProbe, .startupProbe | .exec.command) | select(. != null);
    map(select(.kind == "SecretProviderClass")) as $classes
    | map(select(.kind == "StatefulSet")) as $servers
    | if ($classes | length) != 1 or ($servers | length) != 1 or (map(select(tests)) | length) != 1 then
        "expected one SecretProviderClass, one StatefulSet and one function test"
      else
        .[]
        | "\(.kind)/\(.metadata.name)" as $who
        | (select(.kind == "Secret" or .kind == "ExternalSecret") | "\($who) makes a Secret object"),
          (select(.kind == "SecretProviderClass" and (.spec.secretObjects // []) != [])
            | "\($who) makes a Secret object through secretObjects"),
          (pod | select(. != null)
            | (select([.volumes[] | select(has("csi")) | .csi.volumeAttributes.secretProviderClass] != [$classes[0].metadata.name])
                | "\($who) does not mount the SecretProviderClass of the password"),
              (select(any(.volumes[]; has("secret"))) | "\($who) mounts a Secret object"),
              (.volumes[] | select(.name == "run" and .emptyDir.medium != "Memory") | "\($who) writes the password to a disk"),
              (.containers[], .initContainers[]?
                | .name as $box
                | (select((.envFrom // []) != [] or any(.env[]?; .valueFrom.secretKeyRef != null))
                    | "\($who) \($box) takes a Secret object into its environment"),
                  (.env[]? | select((.name | test("PASSWORD|TOKEN|SECRET|(^|_)KEY(_|$)"; "i")) and (.value // "") != "")
                    | "\($who) \($box) has a value in the variable \(.name)"),
                  ([commands | .[]] | join(" ")
                    | select(contains("REDISCLI_AUTH") or any(splits("\\s+"); . == "--requirepass" or . == "-a" or . == "--pass"))
                    | "\($who) \($box) hands the password over in an argument or a variable")))
      end
  ')" || { echo "the check crashed" >&2; return 1; }
  if [ -n "$bad" ]; then echo "$bad" >&2; return 1; fi
}

for profile in cache durable; do
  helm template vk "$CHART_DIR" --namespace org --set profile=$profile > "$TMP/$profile.yaml"
  check "$TMP/$profile.yaml" || fail "profile $profile"
  echo "PASS profile $profile renders no Secret object and mounts the password"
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
broken "the delivery through a synced Secret object" 's/^  provider: openbao$/  provider: openbao\n  secretObjects: [{secretName: x, type: Opaque}]/' password.yaml
broken "the password in an argument" 's|"/run/valkey/valkey.conf"\]|"/run/valkey/valkey.conf", "--requirepass", "x"]|' statefulset.yaml
broken "the configuration with the password on a disk" 's/medium: Memory/medium: ""/' statefulset.yaml
broken "the password as the value of a variable" 's|^          command: \["valkey-server"|          env: [{name: VALKEY_PASSWORD, value: x}]\n&|' statefulset.yaml
broken "the password in an argument of a probe" 's|--askpass PING < /mnt/valkey-password/password|-a "$(cat /mnt/valkey-password/password)" PING|' statefulset.yaml
