#!/usr/bin/env bash
# organization-upgrade-over-deployed.sh - Deployment organizations of the chart
# applies over the release before it, which stated no strategy.
#
# The API server had filled in the default there (RollingUpdate, 25%/25%), and a
# server-side apply leaves a field that its manager did not apply before. The
# case TestOrganizationsAppliesOverTheDefaultStrategy of tools/chart-upgrade
# renders that release from the history of the repository and the chart under
# test, merges the one over the other with the API server's own merge code
# (the field manager of k8s.io/apimachinery) and judges the strategy that
# results by the rules of the API server's validation. No API server runs.
#
# Usage:
#   bash organization-upgrade-over-deployed.sh           the chart above this file
#   bash organization-upgrade-over-deployed.sh <chart>   that chart directory
#
# Exit code: 0 pass, 1 fail. Needs go, helm 3 and git with the full history (a
# shallow checkout fails it).
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
CHART="$(cd "${1:-$here/..}" && pwd)"
root="$(git -C "$here" rev-parse --show-toplevel)"
cd "$root/tools/chart-upgrade"
UPGRADE_CHART="$CHART" UPGRADE_PROOF=required go test -count=1 -v -run '^TestOrganizationsAppliesOverTheDefaultStrategy$' ./...
