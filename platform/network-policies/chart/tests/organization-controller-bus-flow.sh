#!/usr/bin/env bash
# bp-network-policies: the organization-controller, a Pod of catalyst-system,
# reaches the bus (SVC-658). It announces there that an Organization is deleted.
#   B1  allow-nats-system admits every Pod of catalyst-system, on 4222 only.
#   B2  allow-catalyst-system lets every Pod of the namespace dial nats-system,
#       on 4222 only.
#
# Usage: bash tests/organization-controller-bus-flow.sh [CHART_DIR]
# Needs: bash, helm, yq v4. No cluster.
export KUBECONFIG=/dev/null
set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
TMP="$(mktemp -d "${TMPDIR:-/tmp}/np-bus.XXXXXX")"
trap 'rm -rf "$TMP"' EXIT

fails=0
same() { # <name> <got> <want>
  if [ "$2" = "$3" ]; then printf 'ok   %s\n' "$1"; else
    printf 'FAIL: %s: got %s, want %s\n' "$1" "$2" "$3"; fails=$((fails + 1)); fi
}

helm template np "$CHART_DIR" --skip-tests --set enabled=true \
  --set 'enforcedNamespaces={nats-system,catalyst-system}' > "$TMP/all.yaml"

port='[[{"ports":[{"port":"4222","protocol":"TCP"}]}]]'

same "B1 allow-nats-system admits catalyst-system whole" \
  "$(yq ea -o=json -I=0 '[select(.metadata.name == "allow-nats-system") | .. | select(tag == "!!map") | select(has("fromEndpoints")) | .fromEndpoints[] | select(.matchLabels."io.kubernetes.pod.namespace" == "catalyst-system")] | sort_keys(..)' "$TMP/all.yaml")" \
  '[{"matchLabels":{"io.kubernetes.pod.namespace":"catalyst-system"}}]'
same "B1 on 4222 only" \
  "$(yq ea -o=json -I=0 '[select(.metadata.name == "allow-nats-system") | .. | select(tag == "!!map") | select(has("fromEndpoints")) | select(.fromEndpoints[].matchLabels."io.kubernetes.pod.namespace" == "catalyst-system") | .toPorts] | sort_keys(..)' "$TMP/all.yaml")" \
  "$port"
# .spec is the rule of the whole namespace, .specs[] are those of named Pods. The
# session label is of the access plane's Pods alone.
same "B2 the rule of allow-catalyst-system is of every Pod of the namespace" \
  "$(yq ea -o=json -I=0 'select(.metadata.name == "allow-catalyst-system") | .spec.endpointSelector | sort_keys(..)' "$TMP/all.yaml")" \
  '{"matchExpressions":[{"key":"access.openova.io/session","operator":"DoesNotExist"}],"matchLabels":{"io.kubernetes.pod.namespace":"catalyst-system"}}'
same "B2 it opens nats-system, on 4222 only" \
  "$(yq ea -o=json -I=0 '[select(.metadata.name == "allow-catalyst-system") | .spec.egress[] | select(.toEndpoints[].matchLabels."io.kubernetes.pod.namespace" == "nats-system") | .toPorts] | sort_keys(..)' "$TMP/all.yaml")" \
  "$port"

[ "$fails" -eq 0 ] || { printf '%d check(s) failed\n' "$fails"; exit 1; }
printf 'all checks passed\n'
