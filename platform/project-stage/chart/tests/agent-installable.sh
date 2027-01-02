#!/usr/bin/env bash
# bp-project-stage carries `agentInstallable: true`: an AI agent that is limited to one
# project may install it beside the Applications of others. This proves that the chart
# calls every object after its Application and gives it no address but its own, in the
# shapes an agent can ask for. See scripts/check-agent-installable.sh.
#
# Usage: bash tests/agent-installable.sh [CHART_DIR]
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "${BASH_SOURCE[0]}")/..}" && pwd)"
check="$CHART_DIR/../../../scripts/check-agent-installable.sh"
image="registry.example.test/shop/web@sha256:$(printf 'a%.0s' {1..64})"

bash "$check" "$CHART_DIR" --set-string "image=$image"
bash "$check" "$CHART_DIR" --set-string "image=$image" --set port=9000 --set replicas=3
echo "PASS: bp-project-stage agent-installable"
