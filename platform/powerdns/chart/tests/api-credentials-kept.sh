#!/usr/bin/env bash
# api-credentials-kept.sh - SEC-235: this chart renders no Secret
# powerdns-api-credentials; over bp-powerdns 1.2.35 (the first release with
# helm.sh/resource-policy: keep on it, SEC-239) Helm keeps the live Secret, and
# its ExternalSecret, fed by the seed Job from that Secret's two keys, writes
# the same two values back; over 1.2.33 and 1.2.34 (no keep) Helm deletes it.
# Runs the case TestPowerDNSCredentialsKeptOverDeployed of tools/chart-upgrade
# (Helm v3.18.4's step for an object that leaves the manifest). Usage: bash
# api-credentials-kept.sh [chart_dir]. Exit 0 pass, 1 fail. Needs go, helm 3,
# git with the full history and the dependencies' chart repository.
set -euo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
CHART="$(cd "${1:-$here/..}" && pwd)"
out="$(mktemp)"
trap 'rm -f "$out"' EXIT
cd "$(git -C "$here" rev-parse --show-toplevel)/tools/chart-upgrade"
rc=0
NO_COLOR=1 UPGRADE_CHART="$CHART" UPGRADE_PROOF=required go test -count=1 -v -run '^TestPowerDNSCredentialsKeptOverDeployed$' ./... > "$out" 2>&1 || rc=$?
cat "$out"
[ "$rc" -eq 0 ] || { echo "FAIL: go test exited $rc" >&2; exit 1; }
# A -run pattern that matches no test passes with "no tests to run".
grep -q '^--- PASS: TestPowerDNSCredentialsKeptOverDeployed ' "$out" || { echo "FAIL: the case did not run" >&2; exit 1; }
