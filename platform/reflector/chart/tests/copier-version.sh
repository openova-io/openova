#!/usr/bin/env bash
# bp-reflector: the copier that ships is one that finishes its pass (SOV-662).
#
# Reflector below 10.0.41 breaks the pass over a new namespace off when a
# Secret ends meanwhile, and its list of pull copies grows with every watch
# session. copier-live/run.sh shows both; it needs downloads, so this script
# holds in every round what the chart must render for them to stay away:
#
#   V1  the Deployment runs the version Chart.yaml pins, 10.0.41 or later, from
#       the registry proxy, so the release lists the image and the
#       installation's own registry holds it; with the chart's defaults and
#       with the values of slot 05a;
#   V2  every probe asks the port that the copier's network policy opens to
#       the kubelet: the port moved from 25080 to 8080 between 7.x and 10.x.
#
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>` after `helm
# dependency build` (chart-tests-pr.yaml).
set -euo pipefail

chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
repo="$(cd "$chart_dir/../../.." && pwd)"
slot="$repo/clusters/_template/bootstrap-kit/05a-reflector.yaml"
policy="$repo/platform/network-policies/chart/templates/allow/reflector.yaml"
helm="${HELM_BIN:-helm}"
floor=10.0.41
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
FAIL=0

# verdict <name> <wanted> <got>
verdict() {
  if [ "$2" = "$3" ]; then
    echo "  ok    $1: $3"
  else
    echo "  FAIL  $1: want '$2', got '$3'"
    FAIL=1
  fi
}

pin="$(yq e '.dependencies[] | select(.name == "reflector") | .version' "$chart_dir/Chart.yaml")"
lowest="$(printf '%s\n' "$floor" "$pin" | sort -V | head -n 1)"
verdict "V1 the lower of the pin $pin and the floor" "$floor" "$lowest"

opened="$(grep -o 'fromEntities: \[host\]' "$policy" | wc -l)"
verdict "V2 rules of the policy for the kubelet" 1 "$opened"
port="$(grep -A1 'fromEntities: \[host\]' "$policy" | grep -oE 'port: "[0-9]+"' | grep -oE '[0-9]+')"

# judge <name> <rendered file>
judge() {
  local containers named
  containers='select(.kind == "Deployment") | .spec.template.spec.containers[]'
  # The path in the registry; its host is another one on each installation.
  verdict "V1 $1: image" "proxy-dockerhub/emberstack/kubernetes-reflector:$pin" \
    "$(yq e -N "$containers | .image" "$2" | cut -d/ -f2-)"
  # Each probe asks the port by its name; the name must be the opened port.
  named="$(yq e -N "$containers | [.startupProbe, .livenessProbe, .readinessProbe] | .[].httpGet.port" "$2" | sort -u)"
  verdict "V2 $1: port of the probes" "$port" \
    "$(yq e -N "$containers | .ports[] | select(.name == \"$named\") | .containerPort" "$2")"
}

"$helm" template reflector "$chart_dir" --namespace reflector > "$tmp/default.yaml"
judge "the chart's defaults" "$tmp/default.yaml"

yq e -N 'select(.kind == "HelmRelease") | .spec.values // {}' "$slot" > "$tmp/slot-values.yaml"
"$helm" template reflector "$chart_dir" --namespace reflector -f "$tmp/slot-values.yaml" > "$tmp/slot.yaml"
judge "the values of slot 05a" "$tmp/slot.yaml"

[ "$FAIL" = 0 ] || exit 1
echo "[bp-reflector] copier-version: PASS"
