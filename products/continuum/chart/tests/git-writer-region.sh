#!/usr/bin/env bash
# bp-continuum — the controller knows in which region the Git server lies that
# every region's Continuum commits to. A writer waits for its peer only where
# that commit can still be made with the peer's region gone; without the
# reading no writer waits.
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>`.
set -euo pipefail
CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
fail() { echo "FAIL: $1" >&2; exit 1; }

region() {
  helm template continuum "$CHART_DIR" --namespace catalyst-system --set continuum.enabled=true --set continuum.region=region-a "$@" \
    --show-only templates/deployment.yaml \
    | yq -o=json -I=0 '[.spec.template.spec.containers[].env[] | select(.name == "GIT_WRITER_REGION_ID") | .value]'
}

echo "[git-writer-region] the controller gets the region named in the values"
got="$(region --set continuum.git.writerRegionID=region-b)"
[ "$got" = '["region-b"]' ] || fail "GIT_WRITER_REGION_ID: got $got, want region-b once"

echo "[git-writer-region] and an empty value where none is named"
got="$(region)"
[ "$got" = '[""]' ] || fail "GIT_WRITER_REGION_ID: got $got, want it empty"

echo "PASS: the controller knows the region of the Git server it commits to"
