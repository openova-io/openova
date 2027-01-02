#!/usr/bin/env bash
# bp-opentelemetry — the one collector of a cluster and its three pipelines
# (docs/adr/0035-observability-pipeline.md O1, O2, O3, O5; FND-203).
#
#   C1  the collector renders as one DaemonSet, and no Deployment or StatefulSet (O2);
#   C2  exactly three pipelines, metrics, logs and traces, each with the processors
#       memory_limiter then batch, the receivers of the record and one writer (O3).
#       The logs pipeline marks the refused database logins between the two and
#       hands them to a count, whose pipeline metrics/database_logins ends at the
#       same metric store (SOV-663; tests/refused-logins.sh runs it);
#   C3  the writers are the store endpoints of the record, each sending
#       X-Scope-OrgID anonymous; no other exporter is defined: debug left (O3);
#   C4  the receivers: OTLP, the node's container logs, the node's kubelet (cAdvisor),
#       the API's pods, the provisioning service's and the database instances on the node, the platform's with
#       all their series and an Organization's with the ones an alert reads, the
#       object store's volume servers on the node with their places, the
#       collector's own metrics; no jaeger, no zipkin.
#       Each pod scrapes its own node only: the kubelet target is the pod's host IP
#       and each pod discovery selects the pod's node (O2, O3);
#   C5  the Service keeps its name and exactly the OTLP ports 4317 and 4318, type
#       ClusterIP, internalTrafficPolicy Local; no container port binds the node, and
#       the values say so with 0: a null is kept as the upstream default by the Helm 4
#       of Flux, while this test may run with Helm 3; the default Instrumentation of
#       slot 19c names this Service (O5);
#   C6  the chart renders no network policy of its own, with cilium.io/v2 or without:
#       the collector's flows, the kubelet of its node on 10250/TCP among them, are
#       the allow file of bp-network-policies
#       (platform/network-policies/chart/templates/allow/opentelemetry.yaml);
#   C7  the ClusterRole holds nodes/metrics get and pods get, list, watch, nothing else;
#   C8  each check can fail: renders with one value changed are refused.
#
# The expected values are the record's, written here; none is read from the render.
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>` under the yq of the
# release (v4.44.3); only plain selections, index access and join are used.
set -euo pipefail

chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
repo="$(cd "$chart_dir/../../.." && pwd)"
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
svc=opentelemetry-opentelemetry-collector

# render <out> [helm args]: the chart as kit slot 20 installs it (release opentelemetry).
render() {
  local out="$1"; shift
  helm template opentelemetry "$chart_dir" --namespace opentelemetry --api-versions cilium.io/v2 "$@" > "$out" 2>"$out.err" \
    || die "helm template failed: $(cat "$out.err")"
}
# relay <render> <out>: the collector configuration the DaemonSet mounts.
relay() { yq ea -N "select(.kind == \"ConfigMap\" and .metadata.name == \"$ds\") | .data.relay" "$1" > "$2"; }

c1() {
  local got
  got="$(yq ea -N 'select(.kind == "DaemonSet" or .kind == "Deployment" or .kind == "StatefulSet") | .kind + "/" + .metadata.name' "$1" | tr '\n' ' ')"
  [ "$got" = "DaemonSet/$ds " ] || { echo "    workloads: '$got'"; return 1; }
}

c2() {
  local r="$1" bad=0 got want p
  got="$(yq '.service.pipelines | keys | sort | join(",")' "$r")"
  [ "$got" = "logs,metrics,metrics/database_logins,traces" ] || { echo "    pipelines: '$got'"; bad=1; }
  for want in \
    "metrics|otlp,prometheus,prometheus/kubelet,prometheus/catalyst-api,prometheus/cnpg,prometheus/continuum,prometheus/provisioning,prometheus/seaweedfs|memory_limiter,batch|otlp_http/mimir" \
    "logs|otlp,filelog|memory_limiter,transform/database_logins,batch|otlp_http/loki,count/database_logins" \
    "metrics/database_logins|count/database_logins|memory_limiter,deltatocumulative/database_logins,batch|otlp_http/mimir" \
    "traces|otlp|memory_limiter,batch|otlp_grpc/tempo"; do
    p="${want%%|*}"
    got="$p|$(yq ".service.pipelines[\"$p\"].receivers | join(\",\")" "$r")|$(yq ".service.pipelines[\"$p\"].processors | join(\",\")" "$r")|$(yq ".service.pipelines[\"$p\"].exporters | join(\",\")" "$r")"
    [ "$got" = "$want" ] || { echo "    pipeline: want '$want', got '$got'"; bad=1; }
  done
  return "$bad"
}

c3() {
  local r="$1" bad=0 got want e
  got="$(yq '.exporters | keys | sort | join(",")' "$r")"
  [ "$got" = "otlp_grpc/tempo,otlp_http/loki,otlp_http/mimir" ] || { echo "    exporters: '$got'"; bad=1; }
  for want in \
    "otlp_http/mimir|http://mimir-gateway.mimir.svc.cluster.local:80/otlp|anonymous" \
    "otlp_http/loki|http://loki.loki.svc.cluster.local:3100/otlp|anonymous" \
    "otlp_grpc/tempo|tempo.tempo.svc.cluster.local:4317|anonymous"; do
    e="${want%%|*}"
    got="$e|$(yq ".exporters[\"$e\"].endpoint" "$r")|$(yq ".exporters[\"$e\"].headers[\"X-Scope-OrgID\"]" "$r")"
    [ "$got" = "$want" ] || { echo "    writer: want '$want', got '$got'"; bad=1; }
  done
  return "$bad"
}

c4() {
  local r="$1" rd="$2" bad=0 got
  got="$(yq '.receivers | keys | sort | join(",")' "$r")"
  [ "$got" = "filelog,otlp,prometheus,prometheus/catalyst-api,prometheus/cnpg,prometheus/continuum,prometheus/kubelet,prometheus/provisioning,prometheus/seaweedfs" ] || { echo "    receivers: '$got'"; bad=1; }
  got="$(yq '.receivers.otlp.protocols.grpc.endpoint + " " + .receivers.otlp.protocols.http.endpoint + " " + (.receivers.filelog.include | join(","))' "$r")"
  [ "$got" = '${env:MY_POD_IP}:4317 ${env:MY_POD_IP}:4318 /var/log/pods/*/*/*.log' ] || { echo "    otlp and filelog: '$got'"; bad=1; }
  got="$(yq '.receivers["prometheus/kubelet"].config.scrape_configs[0] | .scheme + " " + .metrics_path + " " + (.static_configs[0].targets | join(","))' "$r")"
  [ "$got" = 'https /metrics/cadvisor ${env:OTEL_K8S_NODE_IP}:10250' ] || { echo "    kubelet scrape: '$got'"; bad=1; }
  got="$(yq '.receivers["prometheus/catalyst-api"].config.scrape_configs[0] | (.kubernetes_sd_configs[0].namespaces.names | join(",")) + " " + .kubernetes_sd_configs[0].selectors[0].field + " " + .kubernetes_sd_configs[0].selectors[0].label + " " + .relabel_configs[0].action + ":" + .relabel_configs[0].regex' "$r")"
  [ "$got" = 'catalyst-system spec.nodeName=${env:OTEL_K8S_NODE_NAME} app.kubernetes.io/name=catalyst-api keep:8080' ] || { echo "    API scrape: '$got'"; bad=1; }
  got="$(yq '.receivers["prometheus/continuum"].config.scrape_configs[0] | (.kubernetes_sd_configs[0].namespaces.names | join(",")) + " " + .kubernetes_sd_configs[0].selectors[0].field + " " + .kubernetes_sd_configs[0].selectors[0].label + " " + .relabel_configs[0].action + ":" + .relabel_configs[0].regex + " " + .metric_relabel_configs[0].action + ":" + .metric_relabel_configs[0].regex' "$r")"
  [ "$got" = 'catalyst-system spec.nodeName=${env:OTEL_K8S_NODE_NAME} app.kubernetes.io/name=continuum-controller keep:9090 keep:continuum_region_loss_uncovered|continuum_lease_commits_today|continuum_lease_renewals_today|continuum_lease_commits_bound' ] || { echo "    continuum scrape: '$got'"; bad=1; }
  got="$(yq '.receivers["prometheus/provisioning"].config.scrape_configs[0] | (.kubernetes_sd_configs[0].namespaces.names | join(",")) + " " + .kubernetes_sd_configs[0].selectors[0].field + " " + .kubernetes_sd_configs[0].selectors[0].label + " " + .relabel_configs[0].action + ":" + .relabel_configs[0].regex + " " + .metrics_path' "$r")"
  [ "$got" = 'org-services spec.nodeName=${env:OTEL_K8S_NODE_NAME} app=org-provisioning keep:8084 /metrics' ] || { echo "    provisioning scrape: '$got'"; bad=1; }
  got="$(yq '.receivers["prometheus/seaweedfs"].config.scrape_configs[0] | (.kubernetes_sd_configs[0].namespaces.names | join(",")) + " " + .kubernetes_sd_configs[0].selectors[0].field + " " + .kubernetes_sd_configs[0].selectors[0].label + " " + .relabel_configs[0].action + ":" + .relabel_configs[0].regex + " " + .metric_relabel_configs[0].action + ":" + .metric_relabel_configs[0].regex' "$r")"
  [ "$got" = 'seaweedfs spec.nodeName=${env:OTEL_K8S_NODE_NAME} app.kubernetes.io/component=volume keep:9327 keep:SeaweedFS_volumeServer_max_volumes|SeaweedFS_volumeServer_volumes' ] || { echo "    object store scrape: '$got'"; bad=1; }
  got="$(yq '.receivers["prometheus/cnpg"].config.scrape_configs[0] | ((.kubernetes_sd_configs[0].namespaces.names // ["any"]) | join(",")) + " " + .kubernetes_sd_configs[0].selectors[0].field + " " + .kubernetes_sd_configs[0].selectors[0].label + " " + (.relabel_configs | map(select(has("action")) | .action + ":" + .source_labels[0] + "=" + .regex) | join(" "))' "$r")"
  [ "$got" = 'any spec.nodeName=${env:OTEL_K8S_NODE_NAME} cnpg.io/podRole=instance keep:__meta_kubernetes_pod_container_port_number=9187 drop:__meta_kubernetes_pod_labelpresent_vcluster_loft_sh_managed_by=true' ] || { echo "    database scrape: '$got'"; bad=1; }
  got="$(yq '.receivers["prometheus/cnpg"].config.scrape_configs[0].metric_relabel_configs | map(.action + ":" + (.source_labels | join(",")) + "=" + .regex) | join(" ")' "$r")"
  [ "$got" = 'keep:namespace,__name__=(ate-system|chargeback|cnpg|gitea|harbor|newapi|notification|ops-records|org-services|powerdns|powerdns-admin|shared-data);.+|.+;(cnpg_pg_stat_archiver_.+|cnpg_collector_pg_wal_archive_status|cnpg_collector_last_available_backup_timestamp|cnpg_outbox_.+)' ] || { echo "    series of the database scrape: '$got'"; bad=1; }
  got="$(yq '.receivers["prometheus/cnpg"].config.scrape_configs[0].relabel_configs | map(select(has("target_label")) | .target_label) | join(",")' "$r")"
  [ "$got" = 'namespace,pod,cluster' ] || { echo "    labels of the database scrape: '$got'"; bad=1; }
  got="$(yq ea -N "select(.kind == \"DaemonSet\" and .metadata.name == \"$ds\") | .spec.template.spec.containers[0].env[] | select(.name == \"OTEL_K8S_NODE_IP\" or .name == \"OTEL_K8S_NODE_NAME\") | .name + \"=\" + .valueFrom.fieldRef.fieldPath" "$rd" | tr '\n' ' ')"
  [ "$got" = "OTEL_K8S_NODE_NAME=spec.nodeName OTEL_K8S_NODE_IP=status.hostIP " ] || { echo "    node of the pod: '$got'"; bad=1; }
  return "$bad"
}

c5() {
  local rd="$1" bad=0 got
  got="$(yq ea -N 'select(.kind == "Service") | .metadata.name + " " + .spec.type + " " + .spec.internalTrafficPolicy + " " + (.spec.ports | map(.name + ":" + (.port | tostring)) | join(","))' "$rd" | tr '\n' ' ')"
  [ "$got" = "$svc ClusterIP Local otlp:4317,otlp-http:4318 " ] || { echo "    services: '$got'"; bad=1; }
  got="$(yq ea -N "select(.kind == \"DaemonSet\") | .spec.template.spec.containers[].ports[] | select(has(\"hostPort\")) | .name" "$rd" | tr '\n' ' ')"
  [ -z "$got" ] || { echo "    ports bound on the node: '$got'"; bad=1; }
  return "$bad"
}

# c5_values <values.yaml>: the two host ports are the number 0.
c5_values() {
  local got
  got="$(yq '.["opentelemetry-collector"].ports | [.otlp.hostPort, .["otlp-http"].hostPort] | map(tostring) | join(",")' "$1")"
  [ "$got" = "0,0" ] || { echo "    host ports in the values: '$got'"; return 1; }
}

c6() {
  local rd="$1" bad=0 got
  got="$(yq ea -N 'select(.kind == "CiliumNetworkPolicy" or .kind == "CiliumClusterwideNetworkPolicy" or .kind == "NetworkPolicy") | .kind + "/" + .metadata.name' "$rd" | tr '\n' ' ')"
  [ -z "$got" ] || { echo "    network policies: '$got'"; bad=1; }
  return "$bad"
}

c7() {
  local got
  got="$(yq ea -N 'select(.kind == "ClusterRole") | .rules[] | (.apiGroups | join(",")) + "|" + (.resources | join(",")) + "|" + (.verbs | join(","))' "$1" | tr '\n' ' ')"
  [ "$got" = "|nodes/metrics|get |pods|get,list,watch " ] || { echo "    rules: '$got'"; return 1; }
}

render "$tmp/r.yaml"
relay "$tmp/r.yaml" "$tmp/relay.yaml"
[ -s "$tmp/relay.yaml" ] || die "no ConfigMap $ds with a collector configuration in the render"

echo "[bp-opentelemetry] C1: one DaemonSet"
c1 "$tmp/r.yaml" && pass "the collector is DaemonSet $ds, the only workload" || fail "C1"
echo "[bp-opentelemetry] C2: three pipelines"
c2 "$tmp/relay.yaml" && pass "metrics, logs and traces, memory_limiter then batch, one writer each; the refused database logins are counted on the way" || fail "C2"
echo "[bp-opentelemetry] C3: the writers"
c3 "$tmp/relay.yaml" && pass "mimir, loki and tempo at the record's endpoints with X-Scope-OrgID anonymous; no debug" || fail "C3"
echo "[bp-opentelemetry] C4: the receivers"
c4 "$tmp/relay.yaml" "$tmp/r.yaml" && pass "OTLP, container logs, kubelet cAdvisor, the API's pods and the database instances of the pod's own node, self-scrape" || fail "C4"
echo "[bp-opentelemetry] C5: the endpoint for workloads"
c5 "$tmp/r.yaml" && pass "Service $svc, ClusterIP, Local, OTLP 4317 and 4318 only; no hostPort" || fail "C5"
c5_values "$chart_dir/values.yaml" && pass "the values name host port 0 for both, never null" || fail "C5, the values"
inst="$(yq '.defaultInstrumentation.exporterEndpoint' "$repo/platform/opentelemetry-operator/chart/values.yaml")"
[ "$inst" = "http://$svc.opentelemetry.svc:4317" ] && pass "the default Instrumentation sends to $svc:4317" || fail "the default Instrumentation names '$inst'"
echo "[bp-opentelemetry] C6: no network policy of its own"
c6 "$tmp/r.yaml" && pass "no network policy with cilium.io/v2: the collector's flows are the allow file of bp-network-policies" || fail "C6"
helm template opentelemetry "$chart_dir" --namespace opentelemetry > "$tmp/plain.yaml" 2>/dev/null || die "helm template without cilium.io/v2 failed"
c6 "$tmp/plain.yaml" && pass "no network policy without cilium.io/v2" || fail "C6 without cilium.io/v2"
echo "[bp-opentelemetry] C7: the ClusterRole"
c7 "$tmp/r.yaml" && pass "nodes/metrics get; pods get, list, watch" || fail "C7"

echo "[bp-opentelemetry] C8: each check can fail"
k=opentelemetry-collector
render "$tmp/m1.yaml" --set "$k.mode=deployment"
if c1 "$tmp/m1.yaml" >/dev/null; then fail "C1 accepts mode deployment"; else pass "C1 refuses mode deployment"; fi
render "$tmp/m2.yaml" --set "$k.config.service.pipelines.metrics.exporters={debug}"
relay "$tmp/m2.yaml" "$tmp/m2-relay.yaml"
if c2 "$tmp/m2-relay.yaml" >/dev/null; then fail "C2 accepts metrics written to debug"; else pass "C2 refuses metrics written to debug"; fi
render "$tmp/m3.yaml" --set "$k.config.exporters.otlp_http/mimir.headers.X-Scope-OrgID=other"
relay "$tmp/m3.yaml" "$tmp/m3-relay.yaml"
if c3 "$tmp/m3-relay.yaml" >/dev/null; then fail "C3 accepts another tenant"; else pass "C3 refuses another tenant"; fi
cat > "$tmp/m4-values.yaml" <<'EOF'
opentelemetry-collector:
  config:
    receivers:
      prometheus/kubelet:
        config:
          scrape_configs:
            - job_name: kubelet-cadvisor
              scrape_interval: 30s
              scheme: https
              metrics_path: /metrics/cadvisor
              static_configs:
                - targets: ["kubernetes.default.svc:443"]
EOF
render "$tmp/m4.yaml" -f "$tmp/m4-values.yaml"
relay "$tmp/m4.yaml" "$tmp/m4-relay.yaml"
if c4 "$tmp/m4-relay.yaml" "$tmp/m4.yaml" >/dev/null; then fail "C4 accepts a kubelet that is not the pod's node"; else pass "C4 refuses a kubelet that is not the pod's node"; fi
yq '.receivers["prometheus/cnpg"].config.scrape_configs[0].kubernetes_sd_configs[0].namespaces.names = ["shared-data"]' "$tmp/relay.yaml" > "$tmp/m4b-relay.yaml"
if c4 "$tmp/m4b-relay.yaml" "$tmp/r.yaml" >/dev/null; then fail "C4 accepts a scrape that leaves databases out"; else pass "C4 refuses a scrape that leaves databases out"; fi
yq 'del(.receivers["prometheus/cnpg"].config.scrape_configs[0].metric_relabel_configs)' "$tmp/relay.yaml" > "$tmp/m4d-relay.yaml"
if c4 "$tmp/m4d-relay.yaml" "$tmp/r.yaml" >/dev/null; then fail "C4 accepts every series of an Organization's database"; else pass "C4 refuses every series of an Organization's database"; fi
yq '.receivers["prometheus/seaweedfs"].config.scrape_configs[0].kubernetes_sd_configs[0].selectors[0].label = "app.kubernetes.io/name=seaweedfs"' "$tmp/relay.yaml" > "$tmp/m4e-relay.yaml"
if c4 "$tmp/m4e-relay.yaml" "$tmp/r.yaml" >/dev/null; then fail "C4 accepts a scrape of every process of the object store"; else pass "C4 refuses a scrape of every process of the object store"; fi
for name in continuum_lease_commits_today continuum_lease_renewals_today; do
  name="$name" yq '(.receivers["prometheus/continuum"].config.scrape_configs[0].metric_relabel_configs[0].regex) |= (split("|") | map(select(. != strenv(name))) | join("|"))' "$tmp/relay.yaml" > "$tmp/m4c-relay.yaml"
  if c4 "$tmp/m4c-relay.yaml" "$tmp/r.yaml" > "$tmp/m4c.out"; then fail "C4 accepts a collector that drops $name"
  elif [ "$(wc -l < "$tmp/m4c.out")" = 1 ] && grep -q '^    continuum scrape: ' "$tmp/m4c.out"; then pass "C4 refuses a collector that drops $name"
  else fail "C4 refuses a collector that drops $name for another reason: $(cat "$tmp/m4c.out")"; fi
done
render "$tmp/m5.yaml" --set "$k.ports.otlp.hostPort=4317"
if c5 "$tmp/m5.yaml" >/dev/null; then fail "C5 accepts a hostPort"; else pass "C5 refuses a hostPort"; fi
yq '.["opentelemetry-collector"].ports.otlp.hostPort = null' "$chart_dir/values.yaml" > "$tmp/m5-values.yaml"
if c5_values "$tmp/m5-values.yaml" >/dev/null; then fail "C5 accepts a null in the values"; else pass "C5 refuses a null in the values"; fi
render "$tmp/m6.yaml" --set "$k.networkPolicy.enabled=true"
if c6 "$tmp/m6.yaml" >/dev/null; then fail "C6 accepts the collector chart's own NetworkPolicy"; else pass "C6 refuses the collector chart's own NetworkPolicy"; fi
cat > "$tmp/m7-values.yaml" <<'EOF'
opentelemetry-collector:
  clusterRole:
    rules:
      - apiGroups: [""]
        resources: ["nodes/proxy"]
        verbs: ["get"]
      - apiGroups: [""]
        resources: ["pods"]
        verbs: ["get", "list", "watch"]
EOF
render "$tmp/m7.yaml" -f "$tmp/m7-values.yaml"
if c7 "$tmp/m7.yaml" >/dev/null; then fail "C7 accepts nodes/proxy"; else pass "C7 refuses nodes/proxy"; fi

[ "$FAIL" = 0 ] || die "bp-opentelemetry: the collector does not render as ADR-0035 records it"
echo "bp-opentelemetry: the one collector renders its three pipelines (C1-C8)"
