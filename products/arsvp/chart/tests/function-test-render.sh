#!/usr/bin/env bash
# The function test has the shape the platform runs, at the defaults and in an Organization.
# CI calls this as: bash function-test-render.sh <chart folder>
set -euo pipefail
CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
CHECK="$(cd "$CHART_DIR/../../.." && pwd)/scripts/check-function-test.py"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

helm template arsvp "$CHART_DIR" > "$TMP/default.yaml"
python3 "$CHECK" --chart bp-arsvp --release arsvp < "$TMP/default.yaml"

helm template arsvp "$CHART_DIR" -f "$CHART_DIR/ci/render-values.yaml" > "$TMP/full.yaml"
python3 "$CHECK" --chart bp-arsvp --release arsvp < "$TMP/full.yaml"
