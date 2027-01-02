#!/usr/bin/env bash
# bp-network-policies: the collector reads how long the answers of the provisioning
# service wait (SVC-676), and nobody else of its namespace is opened for that.
#   M1  allow-org-services admits namespace opentelemetry on 8084 at the pods of
#       the provisioning service alone.
#   M2  allow-opentelemetry dials in org-services on 8084 those pods alone.
#
# Usage: bash tests/provisioning-metrics-flow.sh [CHART_DIR]
# Needs: bash, helm, yq v4. No cluster.
export KUBECONFIG=/dev/null
set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
TMP="$(mktemp -d "${TMPDIR:-/tmp}/np-provisioning-metrics.XXXXXX")"
trap 'rm -rf "$TMP"' EXIT

fails=0
same() { # <name> <got> <want>
  if [ "$2" = "$3" ]; then printf 'ok   %s\n' "$1"; else
    printf 'FAIL: %s: got %s, want %s\n' "$1" "$2" "$3"; fails=$((fails + 1)); fi
}

helm template np "$CHART_DIR" --skip-tests --set enabled=true \
  --set 'enforcedNamespaces={org-services,opentelemetry}' > "$TMP/all.yaml"

same "M1 the collector reaches 8084 of the provisioning pods alone" \
  "$(yq ea -o=json -I=0 '[select(.metadata.name == "allow-org-services") | .specs[] | select([.ingress[]? | select(.fromEndpoints[]?.matchLabels."io.kubernetes.pod.namespace" == "opentelemetry") | .toPorts[].ports[].port] | contains(["8084"])) | .endpointSelector.matchLabels] | sort_keys(..)' "$TMP/all.yaml")" \
  '[{"app":"org-provisioning","io.kubernetes.pod.namespace":"org-services"}]'
same "M2 the collector dials in org-services on 8084 the provisioning pods alone" \
  "$(yq ea -o=json -I=0 '[select(.metadata.name == "allow-opentelemetry") | .. | select(tag == "!!map") | select(has("toEndpoints")) | select(.toPorts[0].ports[0].port == "8084")] | sort_keys(..)' "$TMP/all.yaml")" \
  '[{"toEndpoints":[{"matchLabels":{"app":"org-provisioning","io.kubernetes.pod.namespace":"org-services"}}],"toPorts":[{"ports":[{"port":"8084","protocol":"TCP"}]}]}]'

[ "$fails" -eq 0 ] || { printf '%d check(s) failed\n' "$fails"; exit 1; }
printf 'all checks passed\n'
