#!/usr/bin/env bash
# bp-catalyst-platform: catalyst-api may ask for the ONE service account that
# the parent signs in with, and for nothing else of that kind (SOV-727).
#
# The report of the parent's access (internal/parentaccess of catalyst-api)
# reads that account by name. Without the rule the read is refused and the
# report says "not read" on every Sovereign, while every unit test passes; a
# wider rule would let the API look at accounts it has no business with.
#
# It asserts on the RENDERED role. helm and yq only.
#
# Usage: bash tests/cutover-driver-parent-account-read-rbac.sh [CHART_DIR]

set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
REPO_ROOT="$(cd "$CHART_DIR/../../.." && pwd)"
bash "$REPO_ROOT/scripts/helm-dep.sh" build "$CHART_DIR" > /dev/null
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
cd "$CHART_DIR"

TEMPLATE="templates/clusterrole-cutover-driver.yaml"
READ_GO="$REPO_ROOT/products/catalyst/bootstrap/api/internal/parentaccess/read.go"

# The name that the code asks for, so that a rename on one side fails here.
ACCOUNT="$(sed -n -E 's/^\taccountName = "([^"]+)"$/\1/p' "$READ_GO")"
if [ -z "$ACCOUNT" ]; then
  echo "FAIL: $READ_GO names no account: the test would compare nothing" >&2
  exit 1
fi

helm template rbacgate . --show-only "$TEMPLATE" > "$TMP/cr.yaml"
RULE_COUNT="$(yq -r 'select(.kind == "ClusterRole") | .rules | length' "$TMP/cr.yaml")"
if [ "${RULE_COUNT:-0}" -lt 20 ]; then
  echo "FAIL: the rendered ClusterRole has only ${RULE_COUNT:-0} rules: the render looks truncated."
  exit 1
fi

# One line "<verbs>|<resourceNames>" for each rule that covers the kind.
GOT="$(yq -r 'select(.kind == "ClusterRole") | .rules[]
  | select(((.apiGroups | contains([""])) or (.apiGroups | contains(["*"])))
    and ((.resources | contains(["serviceaccounts"])) or (.resources | contains(["*"]))))
  | (.verbs | join(",")) + "|" + ((.resourceNames // ["ANY"]) | join(","))' "$TMP/cr.yaml")"
WANT="get|$ACCOUNT"
if [ "$GOT" != "$WANT" ]; then
  echo "FAIL: the rules on service accounts are not the one read by name."
  echo "      wanted: $WANT"
  echo "      got:    ${GOT:-none}"
  exit 1
fi
echo "PASS: the role grants 'get' on the service account $ACCOUNT and nothing else of that kind"
