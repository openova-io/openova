#!/usr/bin/env bash
# bp-opentelemetry — the collector runs on every node, so a target that is not
# on its own node would be scraped once per node (docs/adr/0035 O2, O3).
#
#   N1  every scrape config finds its targets on the collector's own node: a
#       static target is the node's or the pod's own address, a discovery is of
#       role pod and selects spec.nodeName = the collector's node, and no other
#       discovery is used;
#   N2  no two jobs read the same path of the same target: the same static
#       address, or by discovery the same pods (label, namespace) on the port
#       the job keeps; a job that names no namespace reads those of every one;
#   N3  the kubelet jobs forward the families the platform reads and no other:
#       the metric store's limits are sized for them
#       (platform/mimir/chart/values.yaml);
#   N4  each check can fail.
#
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>` under the yq of
# the release (v4.44.3).
set -euo pipefail

chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
FAIL=0
fail() { echo "  FAIL  $1"; FAIL=1; }
pass() { echo "  ok    $1"; }
die() { echo "FAIL: $1" >&2; exit 1; }
if ! ls "$chart_dir"/charts/*.tgz >/dev/null 2>&1; then
  had_lock=0; [ ! -e "$chart_dir/Chart.lock" ] || had_lock=1
  helm dependency build "$chart_dir" >/dev/null
  [ "$had_lock" = 1 ] || rm -f "$chart_dir/Chart.lock"
fi

ds=opentelemetry-opentelemetry-collector-agent
jobs='.receivers[] | select(has("config")) | .config.scrape_configs[]'

# relay <out> [helm args]: the collector configuration of the render.
relay() {
  local out="$1"; shift
  helm template opentelemetry "$chart_dir" --namespace opentelemetry "$@" > "$out.all" 2>"$out.err" \
    || die "helm template failed: $(cat "$out.err")"
  yq ea -N "select(.kind == \"ConfigMap\" and .metadata.name == \"$ds\") | .data.relay" "$out.all" > "$out"
  [ -s "$out" ] || die "no ConfigMap $ds with a collector configuration in the render"
}

n1() {
  local r="$1" bad=0 line n
  n="$(yq -N "$jobs | .job_name" "$r" | wc -l)"
  [ "$n" -ge 4 ] || { echo "    only $n scrape jobs read"; bad=1; }
  while read -r line; do
    case "$line" in
      ""|static_configs|kubernetes_sd_configs) ;;
      *) echo "    discovery '$line'"; bad=1 ;;
    esac
  done < <(yq -N "$jobs | keys | .[] | select(test(\"(static|_sd)_configs\$\"))" "$r")
  while read -r line; do
    case "$line" in
      ""|'${env:OTEL_K8S_NODE_IP}:'*|'${env:MY_POD_IP}:'*) ;;
      *) echo "    static target '$line'"; bad=1 ;;
    esac
  done < <(yq -N "$jobs | .static_configs[] | .targets[]" "$r")
  while read -r line; do
    case "$line" in
      ""|'pod spec.nodeName=${env:OTEL_K8S_NODE_NAME}') ;;
      *) echo "    discovery without the collector's node: '$line'"; bad=1 ;;
    esac
  done < <(yq -N "$jobs | .kubernetes_sd_configs[] | .role + \" \" + ((.selectors // []) | map(select(.role == \"pod\") | .field // \"none\") | join(\",\"))" "$r")
  return "$bad"
}

n2() {
  local got
  got="$({
    yq -N "$jobs | select(has(\"static_configs\")) | (.metrics_path // \"/metrics\") + \" \" + (.static_configs[] | .targets[])" "$1"
    yq -N "$jobs | select(has(\"kubernetes_sd_configs\")) | (.metrics_path // \"/metrics\") + \" \" + ((.relabel_configs // []) | map(select(.action == \"keep\") | .regex) | join(\",\")) + \" \" + (.kubernetes_sd_configs[] | ((.selectors // []) | map(.label // \"any\") | join(\",\")) + \" \" + ((.namespaces.names // [\"any\"]) | .[]))" "$1"
  } | sort | awk '{ ns = $NF; k = $0; sub(/ [^ ]*$/, "", k)
      if (seen[$0]++ || (k in any) || (ns == "any" && (k in some))) print
      if (ns == "any") any[k]; some[k] }')"
  [ -z "$got" ] || { echo "    read by two jobs: '$got'"; return 1; }
}

# keeps <render> <job> <labels joined by ;>: the job's keep rule lets it through.
keeps() {
  local re
  re="$(yq -N "$jobs | select(.job_name == \"$2\") | .metric_relabel_configs[] | select(.action == \"keep\") | .regex" "$1")"
  [ -z "$re" ] || [[ "$3" =~ ^($re)$ ]]
}
n3() {
  local r="$1" bad=0 got s
  got="$(yq -N "$jobs | select(.job_name | test(\"^kubelet-\")) | .job_name + \" \" + (.metric_relabel_configs[0].source_labels | join(\",\"))" "$r" | tr '\n' ' ')"
  [ "$got" = "kubelet-cadvisor __name__,pod kubelet-volumes __name__ " ] || { echo "    keep rules on: '$got'"; bad=1; }
  for s in 'container_memory_working_set_bytes;web-0' 'container_cpu_usage_seconds_total;web-0'; do
    keeps "$r" kubelet-cadvisor "$s" || { echo "    dropped: $s"; bad=1; }
  done
  for s in 'container_memory_working_set_bytes;' 'container_network_receive_bytes_total;web-0' \
           'container_fs_writes_total;web-0' 'container_tasks_state;web-0' 'container_blkio_device_usage_total;web-0'; do
    ! keeps "$r" kubelet-cadvisor "$s" || { echo "    forwarded: $s"; bad=1; }
  done
  for s in kubelet_volume_stats_used_bytes kubelet_volume_stats_capacity_bytes; do
    keeps "$r" kubelet-volumes "$s" || { echo "    dropped: $s"; bad=1; }
  done
  for s in kubelet_runtime_operations_duration_seconds_bucket kubelet_volume_stats_inodes; do
    ! keeps "$r" kubelet-volumes "$s" || { echo "    forwarded: $s"; bad=1; }
  done
  return "$bad"
}

relay "$tmp/r.yaml"
echo "[bp-opentelemetry] N1: targets of the own node"
n1 "$tmp/r.yaml" && pass "every target is on the collector's own node" || fail "N1"
echo "[bp-opentelemetry] N2: each target once"
n2 "$tmp/r.yaml" && pass "no path of a target is read by two jobs" || fail "N2"
echo "[bp-opentelemetry] N3: the kubelet's families"
n3 "$tmp/r.yaml" && pass "working set and CPU time of pods, fill of volumes, nothing else" || fail "N3"

echo "[bp-opentelemetry] N4: each check can fail"
# mutate <name> <check> <what>: the check refuses the render with values $tmp/<name>-v.yaml.
mutate() {
  relay "$tmp/$1.yaml" -f "$tmp/$1-v.yaml"
  if "$2" "$tmp/$1.yaml" >/dev/null; then fail "$2 accepts $3"; else pass "$2 refuses $3"; fi
}
# job <name>: a values file whose receiver prometheus/extra has the job on stdin.
job() {
  { printf 'opentelemetry-collector:\n  config:\n    receivers:\n      prometheus/extra:\n        config:\n          scrape_configs:\n            - job_name: extra\n'
    sed 's/^/              /'; } > "$tmp/$1-v.yaml"
}
job a <<'EOF'
kubernetes_sd_configs:
  - role: pod
EOF
mutate a n1 "the discovery of every pod of the cluster"
job b <<'EOF'
kubernetes_sd_configs:
  - role: endpoints
    selectors:
      - role: pod
        field: "spec.nodeName=${env:OTEL_K8S_NODE_NAME}"
EOF
mutate b n1 "the discovery of endpoints"
job c <<'EOF'
static_configs:
  - targets: ["hubble-metrics.kube-system.svc:9965"]
EOF
mutate c n1 "a Service as a static target"
job d <<'EOF'
dns_sd_configs:
  - names: ["hubble-metrics.kube-system.svc"]
EOF
mutate d n1 "another discovery"
job e <<'EOF'
metrics_path: /metrics/cadvisor
static_configs:
  - targets: ["${env:OTEL_K8S_NODE_IP}:10250"]
EOF
mutate e n2 "a second job on the kubelet's container metrics"
job g <<'EOF'
metrics_path: /metrics
kubernetes_sd_configs:
  - role: pod
    namespaces:
      names: [org-services, gitea]
    selectors:
      - role: pod
        field: "spec.nodeName=${env:OTEL_K8S_NODE_NAME}"
        label: "cnpg.io/podRole=instance"
relabel_configs:
  - source_labels: [__meta_kubernetes_pod_container_port_number]
    regex: "9187"
    action: keep
EOF
mutate g n2 "a second job on the pods of a discovery"
cat > "$tmp/f-v.yaml" <<'EOF'
opentelemetry-collector:
  config:
    receivers:
      prometheus/kubelet:
        config:
          scrape_configs:
            - job_name: kubelet-cadvisor
              metrics_path: /metrics/cadvisor
              static_configs:
                - targets: ["${env:OTEL_K8S_NODE_IP}:10250"]
EOF
mutate f n3 "the kubelet's container metrics without a keep rule"

[ "$FAIL" = 0 ] || die "bp-opentelemetry: the collector's scrapes are not bounded to its own node and the families read"
echo "bp-opentelemetry: each target is scraped once, by the collector of its node (N1-N4)"
