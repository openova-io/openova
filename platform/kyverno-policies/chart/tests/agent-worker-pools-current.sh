#!/usr/bin/env bash
# agent-worker-pools-current.sh - the suite tests/agent-worker-pools-admitted
# judges the PolicyException the chart renders, not a stale copy of it (AIP-622).
#
#   C1 the template renders;
#   C2 exception.yaml of the suite is that render.
#
# Usage: bash agent-worker-pools-current.sh [<chart>]
# Exit code: 0 pass. 1 a check failed.
# HELM_BIN  The helm command. Default: helm.
set -euo pipefail
export LC_ALL=C
CHART="${1:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}"
HELM="${HELM_BIN:-helm}"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
if ! "$HELM" template "$CHART" --show-only templates/exceptions/agent-worker-pools.yaml > "$TMP/raw"; then
  echo "[agent-worker-pools] FAIL C1: the template does not render"
  exit 1
fi
grep -v '^# Source:' "$TMP/raw" | sed '1{/^---$/d}' > "$TMP/render"
if ! diff -u "$CHART/tests/agent-worker-pools-admitted/exception.yaml" "$TMP/render"; then
  echo "[agent-worker-pools] FAIL C2: exception.yaml is not the current render"
  exit 1
fi
echo "[agent-worker-pools] PASS"
