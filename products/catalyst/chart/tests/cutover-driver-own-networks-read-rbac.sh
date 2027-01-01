#!/usr/bin/env bash
# bp-catalyst-platform — catalyst-api MUST be able to READ the networks of its
# own cluster.
#
# internal/providers/outbound of catalyst-api connects to an address that a
# person gives, and never to one of this installation: it reads the nodes (their
# addresses and Pod ranges) and the ranges of the Services under the
# ServiceAccount catalyst-api-cutover-driver, and refuses every connection when
# it cannot read them. Without the rules below every installation on a given
# server is refused, while every unit test passes.
#
# It renders the ClusterRole and asserts the verb list on each resource; the
# ranges of the Services are never written. A RENDER assertion, not a grep of
# the template source.
#
# helm and yq only.
#
# Usage: bash tests/cutover-driver-own-networks-read-rbac.sh [CHART_DIR]

set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
REPO_ROOT="$(cd "$CHART_DIR/../../.." && pwd)"
bash "$REPO_ROOT/scripts/helm-dep.sh" build "$CHART_DIR" > /dev/null
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
cd "$CHART_DIR"

helm template rbacgate . --show-only templates/clusterrole-cutover-driver.yaml > "$TMP/cr.yaml"
if [ "$(yq -r 'select(.kind == "ClusterRole") | .kind' "$TMP/cr.yaml")" != "ClusterRole" ]; then
  echo "FAIL: the template rendered no ClusterRole: the gate would be testing nothing."
  exit 1
fi

# One line "<group>|<resource>|<verb>" per triple a rule without names grants.
yq -r 'select(.kind == "ClusterRole") | .rules[] | select(has("resourceNames") | not) | . as $r
  | .apiGroups[] as $g | $r.resources[] as $s | $r.verbs[] as $v
  | $g + "|" + $s + "|" + $v' "$TMP/cr.yaml" | sort -u > "$TMP/granted"

fail=0
for want in "|nodes|list" "|services|list" "networking.k8s.io|servicecidrs|list"; do
  if grep -qxF -- "$want" "$TMP/granted"; then
    echo "PASS: granted: $want"
  else
    echo "FAIL: not granted: $want"
    fail=1
  fi
done
if grep -E '^networking\.k8s\.io\|servicecidrs\|(create|update|patch|delete|deletecollection|\*)$' "$TMP/granted"; then
  echo "FAIL: the ranges of the Services can be written"
  fail=1
else
  echo "PASS: the ranges of the Services are only read"
fi

[ "$fail" -eq 0 ] || { echo "cutover-driver-own-networks-read-rbac: FAILED"; exit 1; }
echo "cutover-driver-own-networks-read-rbac: all assertions passed"
