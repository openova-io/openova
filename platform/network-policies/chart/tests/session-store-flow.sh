#!/usr/bin/env bash
# bp-network-policies: catalyst-api and the catalog service, and no other pod of
# their namespace, reach Valkey for the record of ended sign-in sessions (ACC-617). A pod that writes
# there can delete an entry and so revive a session that was signed out.
#   S1  allow-valkey names namespace catalyst-system in one peer, the
#       catalyst-api and catalyst-catalog pods, on 6379 only.
#   S2  allow-catalyst-system lets the pods of these two, and no other pod of
#       the namespace, dial namespace valkey, on 6379 only.
#
# Usage: bash tests/session-store-flow.sh [CHART_DIR]
# Needs: bash, helm, yq v4. No cluster.
export KUBECONFIG=/dev/null
set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
TMP="$(mktemp -d "${TMPDIR:-/tmp}/np-session-store.XXXXXX")"
trap 'rm -rf "$TMP"' EXIT

fails=0
same() { # <name> <got> <want>
  if [ "$2" = "$3" ]; then printf 'ok   %s\n' "$1"; else
    printf 'FAIL: %s: got %s, want %s\n' "$1" "$2" "$3"; fails=$((fails + 1)); fi
}

helm template np "$CHART_DIR" --skip-tests --set enabled=true \
  --set 'enforcedNamespaces={valkey,catalyst-system}' > "$TMP/all.yaml"

port='[{"ports":[{"port":"6379","protocol":"TCP"}]}]'

same "S1 allow-valkey admits of catalyst-system the pods of catalyst-api and the catalog service alone" \
  "$(yq ea -o=json -I=0 '[select(.metadata.name == "allow-valkey") | .. | select(tag == "!!map") | select(has("fromEndpoints")) | .fromEndpoints[] | select(.matchLabels."io.kubernetes.pod.namespace" == "catalyst-system")] | sort_keys(..)' "$TMP/all.yaml")" \
  '[{"matchExpressions":[{"key":"app.kubernetes.io/name","operator":"In","values":["catalyst-api","catalyst-catalog"]}],"matchLabels":{"io.kubernetes.pod.namespace":"catalyst-system"}}]'
same "S1 on 6379 only" \
  "$(yq ea -o=json -I=0 '[select(.metadata.name == "allow-valkey") | .. | select(tag == "!!map") | select(has("fromEndpoints")) | select(.fromEndpoints[].matchLabels."io.kubernetes.pod.namespace" == "catalyst-system") | .toPorts] | .[0] | sort_keys(..)' "$TMP/all.yaml")" \
  "$port"

same "S2 allow-catalyst-system names namespace valkey in two peers" \
  "$(yq ea '[select(.metadata.name == "allow-catalyst-system") | .. | select(tag == "!!map") | select(has("toEndpoints")) | .toEndpoints[] | select(.matchLabels."io.kubernetes.pod.namespace" == "valkey")] | length' "$TMP/all.yaml")" \
  "2"
export app
for app in catalyst-api catalyst-catalog; do
same "S2 in the rules of the $app pods, on 6379 only" \
  "$(yq ea -o=json -I=0 '[select(.metadata.name == "allow-catalyst-system") | .specs[] | select(.endpointSelector.matchLabels."app.kubernetes.io/name" == strenv(app)) | .egress[] | select(.toEndpoints[].matchLabels."io.kubernetes.pod.namespace" == "valkey") | .toPorts] | .[0] | sort_keys(..)' "$TMP/all.yaml")" \
  "$port"
done

[ "$fails" -eq 0 ] || { printf '%d check(s) failed\n' "$fails"; exit 1; }
printf 'all checks passed\n'
