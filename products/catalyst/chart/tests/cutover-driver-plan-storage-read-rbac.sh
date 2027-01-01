#!/usr/bin/env bash
# catalyst-api may read the one quota that holds an Organization's storage
# (SVC-672): internal/planstorage compares an order of storage with what the
# plan has left. Without the rule every install and change of a website is
# answered 503. It may read no other quota, list none and write none.
#
# helm and yq only.
#
# Usage: bash tests/cutover-driver-plan-storage-read-rbac.sh [CHART_DIR]

set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
REPO_ROOT="$(cd "$CHART_DIR/../../.." && pwd)"
bash "$REPO_ROOT/scripts/helm-dep.sh" build "$CHART_DIR" > /dev/null
NAME="$(sed -n -E 's/^const QuotaName = "([^"]+)"$/\1/p' "$REPO_ROOT/products/catalyst/bootstrap/api/internal/planstorage/planstorage.go")"
[ -n "$NAME" ] || { echo "FAIL: internal/planstorage names no quota: the test would compare nothing" >&2; exit 1; }

RENDER="$(helm template rbacgate "$CHART_DIR" --show-only templates/clusterrole-cutover-driver.yaml)"
# One line "<groups>|<resource>|<names>|<verbs>" per resource of a rule.
ALL="$(yq -r 'select(.kind == "ClusterRole") | .rules[] | . as $r | $r.resources[] as $s
  | ($r.apiGroups | join(",")) + "|" + $s + "|" + (($r.resourceNames // []) | join(",")) + "|" + ($r.verbs | join(","))' <<< "$RENDER")"
GOT="$(awk -F'|' '$2 == "resourcequotas" || $2 == "*"' <<< "$ALL")"
if [ "$GOT" != "|resourcequotas|$NAME|get" ]; then
  echo "FAIL: the rules on resourcequotas are '$GOT', want one: get of $NAME alone"
  exit 1
fi
echo "PASS: catalyst-api may get the quota $NAME, and no other"
