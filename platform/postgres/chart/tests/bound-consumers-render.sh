#!/usr/bin/env bash
# SEC-621: an instance answers on 5432 to the applications bound to it, and to
# no other Pod. The cases TestBoundConsumers* of tests/e2e/bootstrap-kit
# (bound_consumers_sec621_test.go) render the chart, read its network policies
# the way the network does and ask of one Pod after the other whether it gets a
# connection: an instance of an Organization in one region and as both halves of
# a pair, the platform databases with the values of their kit slots, and the
# names of an Application's releases.
#
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>`. Needs helm and go.
export KUBECONFIG=/dev/null LC_ALL=C
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
ROOT="$(cd "$(dirname "$0")/../../../.." && pwd)"
if [ ! -d "$CHART_DIR/charts" ] || [ -z "$(ls -A "$CHART_DIR/charts" 2>/dev/null)" ]; then
  helm dependency build "$CHART_DIR" >/dev/null
fi
cd "$ROOT/tests/e2e/bootstrap-kit"
BOUND_CONSUMERS_CHART="$CHART_DIR" go test -count=1 -v -run '^TestBoundConsumers_' .
