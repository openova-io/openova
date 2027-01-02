#!/usr/bin/env bash
# bp-mimir — the store's volumes are sized for what its limits admit, and a
# volume that fills is seen before it is full.
#
#   H1  the ingester's claim holds what the limits admit until it is cut: 5 GB
#       for each 300,000 series (Mimir's capacity planning) and 2 bytes for
#       each sample of the local retention and one block range, twice over;
#   H2  the object store's claim holds the retention at the admitted rate, at
#       2 bytes a sample, 1.5 times over; nothing is kept without an end;
#   H3  the limits admit 32 machines of 65 samples a second and 1,300 series
#       (platform/opentelemetry/chart/values.yaml) three times over;
#   H4  MetricStoreVolumeFilling compares the used with the available bytes of
#       this namespace's volumes, below 80 percent, and names the claim;
#   H5  the collector forwards the two series the alert reads;
#   H6  without the PrometheusRule kind the chart renders without the alert;
#   H7  each check can fail.
#
# Usage: tests/store-holds-its-load.sh [chart_dir]. Plain yq selections and
# index access only (the release runs yq v4.44.3).
set -euo pipefail

chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
root="$(cd "$chart_dir/../../.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

slot="$root/clusters/_template/bootstrap-kit/23-mimir.yaml"
vars="$root/tests/fixtures/variables/today.env"
otel_values="$root/platform/opentelemetry/chart/values.yaml"
for f in "$slot" "$vars" "$otel_values"; do
  [ -s "$f" ] || fail "$f is missing or empty"
done
KIND=monitoring.coreos.com/v1/PrometheusRule
MACHINES=32

# ── the release as slot 23 installs it ───────────────────────────────────
yq ea 'select(.kind == "HelmRelease" and .metadata.name == "bp-mimir")' "$slot" > "$TMP/hr.yaml"
[ -s "$TMP/hr.yaml" ] || fail "slot 23 holds no HelmRelease bp-mimir"
release="$(yq '.spec.releaseName' "$TMP/hr.yaml")"
ns="$(yq '.spec.targetNamespace' "$TMP/hr.yaml")"
while IFS='=' read -r k v; do
  case "$k" in ''|'#'*) continue ;; esac
  sed -i "s|\${$k}|$v|g" "$TMP/hr.yaml"
done < "$vars"
yq '.spec.values' "$TMP/hr.yaml" \
  | sed -e 's|\${OPENBAO_LISTENER_STAGE:=\([^{}]*\)}|\1|g' > "$TMP/slot-values.yaml"
if grep -q '\${' "$TMP/slot-values.yaml"; then
  fail "slot 23 passes a placeholder the fixture does not fill"
fi

cd "$chart_dir"
if ! ls charts/*.tgz >/dev/null 2>&1; then
  bash "$root/scripts/helm-dep.sh" build "$chart_dir" >/dev/null
fi
# render <out> [helm args]: the release, and the store's own configuration in <out>.cfg.
render() {
  local out="$1"; shift
  helm template "$release" . --namespace "$ns" -f "$TMP/slot-values.yaml" "$@" > "$out" 2> "$out.err" \
    || fail "helm template failed: $(cat "$out.err")"
  yq ea 'select(.kind == "ConfigMap" and .metadata.name == "mimir-config") | .data["mimir.yaml"]' "$out" > "$out.cfg"
  [ -s "$out.cfg" ] || fail "no ConfigMap mimir-config with a mimir.yaml in the render"
}

# gib <quantity>, hours <duration>: whole numbers, or nothing.
gib() { [[ "$1" =~ ^([0-9]+)Gi$ ]] && echo "${BASH_REMATCH[1]}"; }
hours() {
  if [[ "$1" =~ ^([0-9]+)h$ ]]; then echo "${BASH_REMATCH[1]}"
  elif [[ "$1" =~ ^([0-9]+)d$ ]]; then echo $((BASH_REMATCH[1] * 24)); fi
}
# num <render> <path>: a whole number above 0 of the store's configuration.
num() {
  local v; v="$(yq "$2" "$1.cfg")"
  [[ "$v" =~ ^[1-9][0-9]*$ ]] || { echo "$2 is '$v', want a number above 0" >&2; return 1; }
  echo "$v"
}

h1() {
  local size keep series rate need
  size="$(gib "$(yq ea 'select(.kind == "StatefulSet" and .metadata.name == "mimir-ingester") | .spec.volumeClaimTemplates[0].spec.resources.requests.storage' "$1")")" \
    || { echo "the ingester's claim is not a number of Gi"; return 1; }
  keep="$(hours "$(yq '.blocks_storage.tsdb.retention_period' "$1.cfg")")"
  [ -n "$keep" ] || { echo "no local retention"; return 1; }
  series="$(num "$1" .limits.max_global_series_per_user)" || return 1
  rate="$(num "$1" .limits.ingestion_rate)" || return 1
  need=$(( series * 5000000000 / 300000 + rate * 2 * (keep + 2) * 3600 ))
  [ $(( size * 1073741824 )) -ge $(( need * 2 )) ] \
    || { echo "the ingester has ${size}Gi, the limits admit $(( need / 1000000 )) MB"; return 1; }
}
h2() {
  local size keep rate need
  size="$(gib "$(yq ea 'select(.kind == "PersistentVolumeClaim" and .metadata.name == "mimir-minio") | .spec.resources.requests.storage' "$1")")" \
    || { echo "the object store's claim is not a number of Gi"; return 1; }
  keep="$(hours "$(yq '.limits.compactor_blocks_retention_period' "$1.cfg")")"
  [ -n "$keep" ] && [ "$keep" -gt 24 ] || { echo "blocks are kept for '$keep' hours, want an end above 24"; return 1; }
  rate="$(num "$1" .limits.ingestion_rate)" || return 1
  need=$(( rate * 2 * keep * 3600 ))
  [ $(( size * 1073741824 * 2 )) -ge $(( need * 3 )) ] \
    || { echo "the object store has ${size}Gi, the limits admit $(( need / 1000000 )) MB"; return 1; }
}
h3() {
  local rate series burst
  rate="$(num "$1" .limits.ingestion_rate)" || return 1
  burst="$(num "$1" .limits.ingestion_burst_size)" || return 1
  series="$(num "$1" .limits.max_global_series_per_user)" || return 1
  [ "$rate" -ge $(( MACHINES * 65 * 3 )) ] || { echo "$rate samples a second"; return 1; }
  [ "$series" -ge $(( MACHINES * 1300 * 3 )) ] || { echo "$series series"; return 1; }
  [ "$burst" -ge $(( rate * 10 )) ] || { echo "a burst of $burst"; return 1; }
}
h4() {
  local rule="$1.rule" expr at
  yq ea 'select(.kind == "PrometheusRule") | .spec.groups[].rules[] | select(.alert == "MetricStoreVolumeFilling")' "$1" > "$rule"
  [ -s "$rule" ] || { echo "no alert MetricStoreVolumeFilling"; return 1; }
  expr="$(yq '.expr' "$rule" | tr -s ' \n' ' ')"
  [[ "$expr" =~ ^max\ by\ \(namespace,\ persistentvolumeclaim\)\ \(\ kubelet_volume_stats_used_bytes\{namespace=\"$ns\"\}\ /\ kubelet_volume_stats_capacity_bytes\{namespace=\"$ns\"\}\ \)\ \>\ 0\.([0-9])[0-9]*\ ?$ ]] \
    || { echo "the expression is '$expr'"; return 1; }
  at="${BASH_REMATCH[1]}"
  [ "$at" -ge 5 ] && [ "$at" -lt 8 ] || { echo "it fires at 0.$at, want 0.5 to below 0.8"; return 1; }
  [ "$(yq '.labels.entity_kind' "$rule")" = PersistentVolumeClaim ] || { echo "no entity_kind"; return 1; }
  [ "$(yq '.labels.entity_name' "$rule")" = '{{ $labels.persistentvolumeclaim }}' ] || { echo "entity_name is '$(yq '.labels.entity_name' "$rule")'"; return 1; }
  [ "$(yq '.labels.severity' "$rule")" = warning ] || { echo "no severity"; return 1; }
}
# h5 <collector values>
h5() {
  local re m
  re="$(yq '.["opentelemetry-collector"].config.receivers["prometheus/kubelet"].config.scrape_configs[] | select(.job_name == "kubelet-volumes") | .metric_relabel_configs[0].regex' "$1")"
  [ -n "$re" ] && [ "$re" != null ] || { echo "the collector has no job kubelet-volumes with a keep rule"; return 1; }
  for m in kubelet_volume_stats_used_bytes kubelet_volume_stats_capacity_bytes; do
    [[ "$m" =~ ^($re)$ ]] || { echo "the collector drops $m"; return 1; }
  done
}

render "$TMP/r.yaml" --api-versions "$KIND"
for c in h1 h2 h3 h4; do
  "$c" "$TMP/r.yaml" > "$TMP/why" 2>&1 || fail "${c^^}: $(cat "$TMP/why")"
  echo "  ok    ${c^^}"
done
h5 "$otel_values" > "$TMP/why" || fail "H5: $(cat "$TMP/why")"
echo "  ok    H5"
render "$TMP/nokind.yaml"
if grep -q MetricStoreVolumeFilling "$TMP/nokind.yaml"; then fail "H6: the alert is rendered without its kind"; fi
echo "  ok    H6"

# refuse <check> <what> <helm args>: the check refuses the changed render.
refuse() {
  local c="$1" what="$2"; shift 2
  render "$TMP/m.yaml" --api-versions "$KIND" "$@"
  if "$c" "$TMP/m.yaml" > "$TMP/why" 2>&1; then fail "H7: ${c^^} accepts $what"; fi
  echo "  ok    H7 ${c^^} refuses $what: $(tr '\n' ' ' < "$TMP/why")"
}
L=mimir-distributed.mimir.structuredConfig.limits
refuse h1 "an ingester of 2Gi" --set mimir-distributed.ingester.persistentVolume.size=2Gi
refuse h1 "three times the series on the same volume" --set "$L.max_global_series_per_user=450000"
refuse h2 "an object store of 5Gi" --set mimir-distributed.minio.persistence.size=5Gi
refuse h2 "blocks without an end" --set-string "$L.compactor_blocks_retention_period=0"
refuse h3 "a rate of 2,000 samples a second" --set "$L.ingestion_rate=2000"
refuse h4 "an alert at 95 percent" --set storeVolumeRules.threshold=0.95
refuse h4 "no alert" --set storeVolumeRules.enabled=false
sed 's/kubelet_volume_stats_(used|capacity)_bytes/kubelet_volume_stats_used_bytes/' "$otel_values" > "$TMP/otel.yaml"
if h5 "$TMP/otel.yaml" >/dev/null; then fail "H7: H5 accepts a collector that drops the capacity"; fi
echo "  ok    H7 H5 refuses a collector that drops the capacity"

echo "bp-mimir: the volumes hold what the limits admit, and a filling volume is seen (H1-H7)"
