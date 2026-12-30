#!/usr/bin/env bash
# bp-catalyst-platform: one process writes the records of the domains.
#
# The domain service (core/services/domain) lets the changes of one domain wait
# for each other inside its own process, because its document database does not
# hold a condition when two changes overlap (store/domain_lock.go). That holds only while there is ONE such process:
#   1. Deployment domain states replicas: 1;
#   2. its strategy is RollingUpdate with maxSurge: 0 and maxUnavailable: 1, both
#      stated: with one replica the old Pod is told to end before the new one is
#      made. Recreate is refused here, because an installation that already runs
#      the Deployment cannot take it: the live object holds a rollingUpdate that
#      the API server filled in, a server-side apply leaves it there, and the API
#      server forbids it beside Recreate, so the whole upgrade fails;
#   3. nothing in the chart scales it (HorizontalPodAutoscaler, ScaledObject).
# Case 4 runs the same checks on renders that break each of them, and on an
# empty render: all must fail, so the checks cannot pass vacuously.
#
# Usage: bash tests/domain-one-writer.sh [CHART_DIR]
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
  yq ea 'select(.kind == "Deployment" and .metadata.name == "domain")' "$r" > "$d"
  [ -s "$d" ] || { echo "the render holds no Deployment domain" >&2; return 1; }
  [ "$(yq '.spec.replicas' "$d")" = 1 ] || { echo "Deployment domain does not state replicas: 1" >&2; return 1; }
  [ "$(yq '.spec.strategy.type' "$d")" = RollingUpdate ] || { echo "the strategy of Deployment domain is not RollingUpdate" >&2; return 1; }
  [ "$(yq '.spec.strategy.rollingUpdate.maxSurge' "$d")" = 0 ] || { echo "Deployment domain does not state maxSurge: 0" >&2; return 1; }
  [ "$(yq '.spec.strategy.rollingUpdate.maxUnavailable' "$d")" = 1 ] || { echo "Deployment domain does not state maxUnavailable: 1" >&2; return 1; }
  scalers="$(yq ea 'select((.kind == "HorizontalPodAutoscaler" or .kind == "ScaledObject") and .spec.scaleTargetRef.name == "domain") | .kind' "$r")"
  [ -z "$scalers" ] || { echo "$scalers scales Deployment domain" >&2; return 1; }
}

refused() { # <render> <what it breaks>
  if check "$1" 2>/dev/null; then fail "the checks accept $2"; fi
}

echo "[domain-one-writer] Cases 1-3: one replica, no second Pod in a roll, nothing scales it"
check "$TMP/all.yaml" || fail "more than one process can write the records of the domains"

echo "[domain-one-writer] Case 4: the checks refuse a render that breaks one of them"
select_domain='(select(.kind == "Deployment" and .metadata.name == "domain")'
yq "$select_domain | .spec.replicas) = 2" "$TMP/all.yaml" > "$TMP/two.yaml"
refused "$TMP/two.yaml" "two replicas"
yq "$select_domain | .spec.strategy) = {\"type\": \"RollingUpdate\"}" "$TMP/all.yaml" > "$TMP/roll.yaml"
refused "$TMP/roll.yaml" "a rolling update with the default surge"
yq "$select_domain | .spec.strategy.rollingUpdate.maxSurge) = 1" "$TMP/all.yaml" > "$TMP/surge.yaml"
refused "$TMP/surge.yaml" "a surge of one Pod"
yq "$select_domain | .spec.strategy) = {\"type\": \"Recreate\"}" "$TMP/all.yaml" > "$TMP/recreate.yaml"
refused "$TMP/recreate.yaml" "Recreate"
yq "del($select_domain | .spec.strategy))" "$TMP/all.yaml" > "$TMP/default.yaml"
refused "$TMP/default.yaml" "the default strategy"
for kind in HorizontalPodAutoscaler ScaledObject; do
  cp "$TMP/all.yaml" "$TMP/scaled.yaml"
  printf -- '---\nkind: %s\nspec:\n  scaleTargetRef:\n    name: domain\n' "$kind" >> "$TMP/scaled.yaml"
  refused "$TMP/scaled.yaml" "a $kind"
done
: > "$TMP/empty.yaml"
refused "$TMP/empty.yaml" "an empty render"

echo "domain-one-writer: all cases passed"
