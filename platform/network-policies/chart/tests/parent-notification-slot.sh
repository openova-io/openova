#!/usr/bin/env bash
# bp-network-policies: kit slot 26 opens the way to the parent's notification
# service (ADR-0045). tests/render.sh holds what the chart does with
# parentNotifyURL; this test holds that the kit gives it. The slot is filled as
# Flux fills it, and its values are rendered with catalyst-system enforced:
#   S1  With the parent's address, the pods of catalyst-api have one rule to that
#       host, by its exact name, on 443/TCP, and no other pods have one.
#   S2  Without the address there is no such rule.
#
# Usage: bash tests/parent-notification-slot.sh [CHART_DIR]
# Needs: bash, helm, yq v4. No cluster.
export KUBECONFIG=/dev/null
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
REPO="$(cd "$CHART_DIR/../../.." && pwd)"
SLOT="$REPO/clusters/_template/bootstrap-kit/26-network-policies.yaml"
SCRATCH="${TMPDIR:-/tmp}"
TMP="$(mktemp -d "$SCRATCH/np-parent-slot.XXXXXX")"
trap 'rm -rf "$TMP"' EXIT

fails=0
is() { # WHAT GOT WANT
  if [ "$2" = "$3" ]; then printf 'ok   %s\n' "$1"
  else printf "FAIL: %s: got '%s', want '%s'\n" "$1" "$2" "$3"; fails=$((fails + 1)); fi
}

# rules <address>: one line per rule of allow-catalyst-system that names the
# parent's host: the pods it is for, its names and its ports.
rules() {
  sed -e "s|\${ORIGIN_PARENT_NOTIFY_URL:=}|$1|g" -e 's|${SOVEREIGN_FQDN}|t01.example.org|g' \
    -e 's/${[A-Z0-9_]*:[=-]\([^{}]*\)}/\1/g' "$SLOT" > "$TMP/slot.yaml"
  yq 'select(.kind == "HelmRelease") | .spec.values' "$TMP/slot.yaml" > "$TMP/values.yaml"
  helm template np "$CHART_DIR" --skip-tests -f "$TMP/values.yaml" --set 'enforcedNamespaces={catalyst-system}' > "$TMP/out.yaml"
  yq 'select(.kind == "CiliumClusterwideNetworkPolicy" and .metadata.name == "allow-catalyst-system")' "$TMP/out.yaml" > "$TMP/allow.yaml"
  [ -s "$TMP/allow.yaml" ] || { echo "allow-catalyst-system is not rendered"; return 0; }
  yq -N -o=json -I=0 '(.spec, .specs[]) | .endpointSelector.matchLabels as $pods | .egress[] | select(.toFQDNs[].matchName == "notices.example.org") |
    [$pods, .toFQDNs, .toPorts] | select(length > 0)' "$TMP/allow.yaml"
}

want='[{"app.kubernetes.io/name":"catalyst-api","io.kubernetes.pod.namespace":"catalyst-system"},[{"matchName":"notices.example.org"}],[{"ports":[{"port":"443","protocol":"TCP"}]}]]'
is "S1 slot 26 lets the pods of catalyst-api, and no others, reach the parent's host on 443" \
  "$(rules https://notices.example.org | yq -p=json -o=json -I=0 'sort_keys(..)')" "$want"
is "S2 slot 26 without a parent's address opens no way to it" "$(rules "")" ""

[ "$fails" -eq 0 ] || { printf '%s check(s) failed\n' "$fails"; exit 1; }
