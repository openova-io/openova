#!/usr/bin/env bash
# organization-image-path-current.sh - the suite tests/organization-image-path
# judges the policy the chart renders, not a stale copy of it (AIP-633).
#
#   C1 the template renders with the registry host the suite is written for;
#   C2 policy.yaml of the suite is that render;
#   C3 a value that is no registry host fails the render.
#
# Usage: bash organization-image-path-current.sh [<chart>]
# Exit code: 0 pass. 1 a check failed.
# HELM_BIN  The helm command. Default: helm.
set -euo pipefail
export LC_ALL=C
CHART="${1:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}"
HELM="${HELM_BIN:-helm}"
TAG="[organization-image-path]"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
render() {
  "$HELM" template "$CHART" --set-string imageVerification.localRegistryHost="$1" \
    --show-only templates/organization-image-path-admission.yaml
}
if ! render registry.example.test > "$TMP/raw"; then
  echo "$TAG FAIL C1: the template does not render"
  exit 1
fi
grep -v '^# Source:' "$TMP/raw" | sed '1{/^---$/d}' > "$TMP/render"
if ! diff -u "$CHART/tests/organization-image-path/policy.yaml" "$TMP/render"; then
  echo "$TAG FAIL C2: policy.yaml is not the current render"
  exit 1
fi
if render "registry.example.test/x' || true || '" > "$TMP/raw" 2> "$TMP/err" || ! grep -q "is not a registry host" "$TMP/err"; then
  cat "$TMP/err"
  echo "$TAG FAIL C3: a value that is no registry host renders"
  exit 1
fi
echo "$TAG PASS"
