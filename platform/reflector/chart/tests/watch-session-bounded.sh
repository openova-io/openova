#!/usr/bin/env bash
# bp-reflector: a copy the copier missed comes within minutes (SOV-656).
#
# Reflector compares every source with every namespace when its Secret (or
# ConfigMap) watch session starts. In 10.0.81 a copy that is gone before the
# copier deletes it still stops its handling of Secrets until the session ends
# (test L3 of copier-live), and without a timeout a session lasts one hour.
#
#   W1  the copier's Deployment sets ES_Reflector__Watcher__Timeout once, to a
#       whole number of seconds from 60 to 300, with the chart's defaults;
#   W2  the same with the values the kit's slot 05a gives the release.
#
# Below 60 seconds the copier would list all Secrets nearly without a pause.
#
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>` after `helm
# dependency build` (chart-tests-pr.yaml).
set -euo pipefail

chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
repo="$(cd "$chart_dir/../../.." && pwd)"
slot="$repo/clusters/_template/bootstrap-kit/05a-reflector.yaml"
helm="${HELM_BIN:-helm}"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
FAIL=0

# bounded <name> <rendered file>
bounded() {
  local got
  got="$(yq e -N 'select(.kind == "Deployment") | .spec.template.spec.containers[].env[] | select(.name == "ES_Reflector__Watcher__Timeout") | .value' "$2")"
  if [[ "$got" =~ ^[1-9][0-9]{1,2}$ ]] && [ "$got" -ge 60 ] && [ "$got" -le 300 ]; then
    echo "  ok    $1: a watch session ends after $got seconds"
  else
    echo "  FAIL  $1: want one watch timeout from 60 to 300 seconds, got '$got'"
    FAIL=1
  fi
}

"$helm" template reflector "$chart_dir" --namespace reflector > "$tmp/default.yaml"
bounded "W1 the chart's defaults" "$tmp/default.yaml"

yq e -N 'select(.kind == "HelmRelease") | .spec.values // {}' "$slot" > "$tmp/slot-values.yaml"
"$helm" template reflector "$chart_dir" --namespace reflector -f "$tmp/slot-values.yaml" > "$tmp/slot.yaml"
bounded "W2 the values of slot 05a" "$tmp/slot.yaml"

[ "$FAIL" = 0 ] || exit 1
echo "[bp-reflector] watch-session-bounded: PASS"
