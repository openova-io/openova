#!/usr/bin/env bash
# bp-catalyst-platform: one process writes the records of the Organizations.
#
# The organizations service (core/services/tenant) lets the changes of one
# Organization wait for each other inside its own process
# (store/organization_lock.go). Two processes that overlap are held apart by a
# claim in the database (store/organization_change.go); the chart keeps that the
# exception, the grace time of an old Pod:
#   1. Deployment organizations states replicas: 1;
#   2. its strategy is RollingUpdate with maxSurge 0 and maxUnavailable 1: the
#      old Pod is taken down before the new one starts. Not Recreate, which the
#      API server refuses over an installation with the default strategy
#      (organization-upgrade-over-deployed.sh);
#   3. nothing in the chart scales it (HorizontalPodAutoscaler, ScaledObject).
# Case 4 runs the same checks on renders that break each of them, and on an
# empty render: all must fail, so the checks cannot pass vacuously.
#
# Usage: bash tests/organization-one-writer.sh [CHART_DIR]
set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
# The chart depends on platform/secrets-lib: build it into charts/ before the first render.
helm dependency build --skip-refresh "$CHART_DIR" > /dev/null
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

cd "$CHART_DIR"
helm template smoke . \
  --set global.sovereignFQDN=example.com \
  --set ingress.marketplace.enabled=true \
  --set 'ingress.hosts.marketplace.host=marketplace.example.com' > "$TMP/all.yaml"

check() { # <render> -> 0 when one process writes, else 1 with the reason on stderr
  local r="$1" d="$TMP/deployment.yaml" scalers
  yq ea 'select(.kind == "Deployment" and .metadata.name == "organizations")' "$r" > "$d"
  [ -s "$d" ] || { echo "the render holds no Deployment organizations" >&2; return 1; }
  [ "$(yq '.spec.replicas' "$d")" = 1 ] || { echo "Deployment organizations does not state replicas: 1" >&2; return 1; }
  [ "$(yq '.spec.strategy.type' "$d")" = RollingUpdate ] || { echo "the strategy of Deployment organizations is not RollingUpdate" >&2; return 1; }
  [ "$(yq '.spec.strategy.rollingUpdate.maxSurge' "$d")" = 0 ] || { echo "Deployment organizations does not state maxSurge: 0" >&2; return 1; }
  [ "$(yq '.spec.strategy.rollingUpdate.maxUnavailable' "$d")" = 1 ] || { echo "Deployment organizations does not state maxUnavailable: 1" >&2; return 1; }
  scalers="$(yq ea 'select((.kind == "HorizontalPodAutoscaler" or .kind == "ScaledObject") and .spec.scaleTargetRef.name == "organizations") | .kind' "$r")"
  [ -z "$scalers" ] || { echo "$scalers scales Deployment organizations" >&2; return 1; }
}

refused() { # <render> <what it breaks>
  if check "$1" 2>/dev/null; then fail "the checks accept $2"; fi
}

echo "[organization-one-writer] Cases 1-3: one replica, no Pod beside it in a roll, nothing scales it"
check "$TMP/all.yaml" || fail "more than one process can write the records of the Organizations"

echo "[organization-one-writer] Case 4: the checks refuse a render that breaks one of them"
select_org='(select(.kind == "Deployment" and .metadata.name == "organizations")'
yq "$select_org | .spec.replicas) = 2" "$TMP/all.yaml" > "$TMP/two.yaml"
refused "$TMP/two.yaml" "two replicas"
yq "$select_org | .spec.strategy) = {\"type\": \"RollingUpdate\"}" "$TMP/all.yaml" > "$TMP/roll.yaml"
refused "$TMP/roll.yaml" "a rolling update that states no maxSurge"
yq "$select_org | .spec.strategy.rollingUpdate.maxSurge) = 1" "$TMP/all.yaml" > "$TMP/surge.yaml"
refused "$TMP/surge.yaml" "a new Pod beside the old one"
yq "$select_org | .spec.strategy) = {\"type\": \"Recreate\"}" "$TMP/all.yaml" > "$TMP/recreate.yaml"
refused "$TMP/recreate.yaml" "Recreate"
yq "del($select_org | .spec.strategy))" "$TMP/all.yaml" > "$TMP/default.yaml"
refused "$TMP/default.yaml" "the default strategy"
for kind in HorizontalPodAutoscaler ScaledObject; do
  cp "$TMP/all.yaml" "$TMP/scaled.yaml"
  printf -- '---\nkind: %s\nspec:\n  scaleTargetRef:\n    name: organizations\n' "$kind" >> "$TMP/scaled.yaml"
  refused "$TMP/scaled.yaml" "a $kind"
done
: > "$TMP/empty.yaml"
refused "$TMP/empty.yaml" "an empty render"

echo "organization-one-writer: all cases passed"
