#!/usr/bin/env bash
# takes-over-in-place.sh - one Velero chart for every cloud (CLD-143).
#
# Kit slot 34 (HelmRelease bp-velero) serves the cloud that slot 34a (the fork
# bp-velero-hcs) served; both are the Helm release velero in namespace velero.
# The cases TestVelero* of tools/chart-upgrade (velero_test.go) render the
# release a Sovereign holds before the change (each slot and its chart at the
# last commit that had slot 34a) and the chart under test with the values of
# slot 34 and the kit key CLOUD_OBJECT_CHECKSUM_ALGORITHM of each provider
# pack, build Helm 3's patch of every object and judge it: nothing of the
# release is deleted, the Velero Deployment's pod template and the
# BackupStorageLocation do not change where the fork ran, one credentials
# Secret keeps its name and data, and each difference of the two renders is
# one the case names. One table judges every value of the kit key (each pack,
# absent, empty, unknown, the line deleted, unquoted): the value rendered or
# the sentence the chart refuses with. Every image, hooks included, is pulled
# through harbor.openova.io/proxy-*, and every hook Job asks for CPU and
# memory.
#
# Usage:
#   bash takes-over-in-place.sh           the chart above this file
#   bash takes-over-in-place.sh <chart>   that chart directory
#
# Exit code: 0 pass, 1 fail. Needs go, helm 3, git with the full history (a
# shallow checkout fails it) and the chart repository of the dependency.
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
CHART="$(cd "${1:-$here/..}" && pwd)"
root="$(git -C "$here" rev-parse --show-toplevel)"
cd "$root/tools/chart-upgrade"
UPGRADE_CHART="$CHART" UPGRADE_PROOF=required go test -count=1 -v -run '^TestVelero' ./...
