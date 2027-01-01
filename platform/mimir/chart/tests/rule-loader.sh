#!/usr/bin/env bash
# bp-mimir — the ruler evaluates every PrometheusRule of its region (FND-209,
# ADR-0035 O6 and O9, its open point "the rule loader").
#
# Renders the chart the way kit slot 23 installs it: its releaseName, its
# targetNamespace and its spec.values, the placeholders filled from the render
# fixture tests/fixtures/variables/today.env. Then asserts on values:
#   L1  the loader: one replica of the image services-build.yaml builds
#       (IMAGE_BASE + "-rule-loader", a service of its matrix) by digest,
#       recreated, never two at once; probes on /readyz and /healthz of the
#       port it listens on;
#   L2  it writes to the ruler of this release: RULER_URL is the rendered
#       Service <release>-ruler (<name>.<namespace>.svc.cluster.local:<port of
#       http-metrics>), which selects the Pods of the one workload that runs
#       -target=ruler; the ruler's rule API is on and under the prefix the
#       loader's RulesPath names; the ruler sends its alerts to the
#       Alertmanager of this release (O6);
#   L3  as the tenant the collector writes to (X-Scope-OrgID of its writer to
#       the metric store, platform/opentelemetry/chart/values.yaml, O3);
#   L4  its rights: its own ServiceAccount, mounted; one ClusterRole with get
#       and list on prometheusrules of monitoring.coreos.com and nothing else,
#       bound to that ServiceAccount only; no Service selects its Pods;
#   L5  the CRD prometheusrules.monitoring.coreos.com has one writer, the
#       region's sovereign-observability folder: this chart renders none;
#   L6  the job pin-rule-loader of services-build.yaml writes this chart's
#       values file and the image of ruleLoader.image.repository, after
#       pin-alert-relay;
#   L7  each check can fail: renders changed in one value are refused.
#
# The expected values are the record's or another file's, never the render's.
# Usage: tests/rule-loader.sh [chart_dir]. Plain yq selections and index access
# only (the release runs yq v4.44.3).
set -euo pipefail

chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
root="$(cd "$chart_dir/../../.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

slot="$root/clusters/_template/bootstrap-kit/23-mimir.yaml"
vars="$root/tests/fixtures/variables/today.env"
workflow="$root/.github/workflows/services-build.yaml"
clients_go="$root/core/services/rule-loader/loader/clients.go"
otel_values="$root/platform/opentelemetry/chart/values.yaml"
crd_file="$root/clusters/_template/sovereign-region/observability/crds/prometheusrules.yaml"
for f in "$slot" "$vars" "$workflow" "$clients_go" "$otel_values" "$crd_file"; do
  [ -s "$f" ] || fail "$f is missing or empty"
done

# ── the release as slot 23 installs it ───────────────────────────────────
yq ea 'select(.kind == "HelmRelease" and .metadata.name == "bp-mimir")' "$slot" > "$TMP/hr.yaml"
[ -s "$TMP/hr.yaml" ] || fail "slot 23 holds no HelmRelease bp-mimir"
release="$(yq '.spec.releaseName' "$TMP/hr.yaml")"
ns="$(yq '.spec.targetNamespace' "$TMP/hr.yaml")"
cp "$TMP/hr.yaml" "$TMP/hr-filled.yaml"
while IFS='=' read -r k v; do
  case "$k" in ''|'#'*) continue ;; esac
  sed -i "s|\${$k}|$v|g" "$TMP/hr-filled.yaml"
done < "$vars"
yq '.spec.values' "$TMP/hr-filled.yaml" \
  | sed -e 's|\${OPENBAO_LISTENER_STAGE:=\([^{}]*\)}|\1|g' > "$TMP/slot-values.yaml"
if grep -q '\${' "$TMP/slot-values.yaml"; then
  fail "slot 23 passes a placeholder the fixture does not fill: $(grep '\${' "$TMP/slot-values.yaml")"
fi

cd "$chart_dir"
if ! ls charts/*.tgz >/dev/null 2>&1; then
  bash "$root/scripts/helm-dep.sh" build "$chart_dir" >/dev/null
fi
helm template "$release" . --namespace "$ns" -f "$TMP/slot-values.yaml" > "$TMP/r.yaml"

# Expected values from other files than the render.
want_repo="$(yq '.env.IMAGE_BASE' "$workflow")-rule-loader"
rules_path="$(sed -n 's/^const RulesPath = "\(.*\)"$/\1/p' "$clients_go")"
[ -n "$rules_path" ] || fail "no RulesPath constant in $clients_go"
tenant_written="$(yq '.["opentelemetry-collector"].config.exporters["otlp_http/mimir"].headers["X-Scope-OrgID"]' "$otel_values")"
[ -n "$tenant_written" ] && [ "$tenant_written" != "null" ] || fail "the collector's writer to the metric store names no tenant in $otel_values"

# one <kind> <name> <render> <out>: the one object of that kind and name.
one() {
  yq ea "select(.kind == \"$1\" and .metadata.name == \"$2\")" "$3" > "$4"
  [ -s "$4" ] || { echo "$1/$2 is not rendered"; return 1; }
  [ "$(yq ea '[.] | length' "$4")" = "1" ] || { echo "$1/$2 is rendered more than once"; return 1; }
}

# L1 <render>
l1() {
  local d="$1.deploy" image
  one Deployment rule-loader "$1" "$d" || return 1
  [ "$(yq '.spec.replicas' "$d")" = "1" ] || { echo "the loader runs $(yq '.spec.replicas' "$d") replicas, want 1"; return 1; }
  [ "$(yq '.spec.strategy.type' "$d")" = "Recreate" ] || { echo "the loader rolls with '$(yq '.spec.strategy.type' "$d")', want Recreate (never two writers)"; return 1; }
  [ "$(yq '.spec.template.spec.containers | length' "$d")" = "1" ] || { echo "the loader Pod has more than one container"; return 1; }
  grep -qx 'rule-loader' <<<"$(yq '.jobs.build.strategy.matrix.service[]' "$workflow")" || { echo "services-build.yaml does not build rule-loader"; return 1; }
  image="$(yq '.spec.template.spec.containers[0].image' "$d")"
  [[ "$image" =~ ^(.+)@(sha256:[0-9a-f]{64})$ ]] || { echo "the loader image '$image' is not <repository>@sha256:<64 hex>"; return 1; }
  [ "${BASH_REMATCH[1]}" = "$want_repo" ] || { echo "the loader runs ${BASH_REMATCH[1]}, want the image services-build.yaml builds, $want_repo"; return 1; }
  local port listen
  port="$(yq '.spec.template.spec.containers[0].ports[] | select(.name == "http") | .containerPort' "$d")"
  listen="$(yq '.spec.template.spec.containers[0].env[] | select(.name == "LISTEN_ADDR") | .value' "$d")"
  [ -n "$port" ] && [ "$listen" = ":$port" ] || { echo "the loader listens on '$listen', its port http is '$port'"; return 1; }
  [ "$(yq '.spec.template.spec.containers[0].readinessProbe.httpGet.path' "$d")" = "/readyz" ] || { echo "the readiness probe is not /readyz"; return 1; }
  [ "$(yq '.spec.template.spec.containers[0].livenessProbe.httpGet.path' "$d")" = "/healthz" ] || { echo "the liveness probe is not /healthz"; return 1; }
}

# L2 <render>
l2() {
  local d="$1.deploy" s="$1.ruler-svc" w="$1.ruler-workloads" cfg="$1.mimir.yaml" port want got n
  one Deployment rule-loader "$1" "$d" || return 1
  one Service "$release-ruler" "$1" "$s" || return 1
  port="$(yq '.spec.ports[] | select(.name == "http-metrics") | .port' "$s")"
  [ -n "$port" ] || { echo "the Service $release-ruler has no port http-metrics"; return 1; }
  want="http://$(yq '.metadata.name' "$s").$(yq '.metadata.namespace' "$s").svc.cluster.local:$port"
  got="$(yq '.spec.template.spec.containers[0].env[] | select(.name == "RULER_URL") | .value' "$d")"
  [ "$got" = "$want" ] || { echo "the loader writes to '$got', want the ruler at $want"; return 1; }
  # The workloads whose Pods the ruler Service selects: exactly one, and it runs the ruler.
  n=0
  for kind in Deployment StatefulSet; do
    for name in $(yq ea "[select(.kind == \"$kind\") | .metadata.name] | .[]" "$1"); do
      yq ea "select(.kind == \"$kind\" and .metadata.name == \"$name\")" "$1" > "$w"
      local all=1 k
      for k in $(yq '.spec.selector | keys | .[]' "$s"); do
        [ "$(yq ".spec.template.metadata.labels[\"$k\"]" "$w")" = "$(yq ".spec.selector[\"$k\"]" "$s")" ] || all=0
      done
      [ "$all" = 1 ] || continue
      n=$((n + 1))
      grep -qx -- '-target=ruler' <<<"$(yq '.spec.template.spec.containers[0].args[]' "$w")" \
        || { echo "the Service $release-ruler selects $kind/$name, which does not run -target=ruler"; return 1; }
    done
  done
  [ "$n" = "1" ] || { echo "the Service $release-ruler selects the Pods of $n workloads, want 1"; return 1; }
  yq ea "select(.kind == \"ConfigMap\" and .metadata.name == \"$release-config\") | .data[\"mimir.yaml\"]" "$1" > "$cfg"
  [ -s "$cfg" ] || { echo "ConfigMap $release-config holds no mimir.yaml"; return 1; }
  [ "$(yq '.ruler.enable_api' "$cfg")" = "true" ] || { echo "the ruler's rule API is not on (ruler.enable_api '$(yq '.ruler.enable_api' "$cfg")')"; return 1; }
  # The prefix of Mimir's Prometheus API is /prometheus unless api.prometheus_http_prefix sets another.
  local prefix
  prefix="$(yq '.api.prometheus_http_prefix' "$cfg")"
  [ "$prefix" = "null" ] && prefix=/prometheus
  [ "$rules_path" = "$prefix/config/v1/rules" ] || { echo "the loader writes to $rules_path, the ruler serves $prefix/config/v1/rules"; return 1; }
  case "$(yq '.ruler.alertmanager_url' "$cfg")" in
    *"//_http-metrics._tcp.$release-alertmanager-headless.$ns.svc.cluster.local./alertmanager") ;;
    *) echo "the ruler sends its alerts to '$(yq '.ruler.alertmanager_url' "$cfg")', not to the Alertmanager of $release"; return 1 ;;
  esac
}

# L3 <render>
l3() {
  local d="$1.deploy" got
  one Deployment rule-loader "$1" "$d" || return 1
  got="$(yq '.spec.template.spec.containers[0].env[] | select(.name == "TENANT") | .value' "$d")"
  [ "$got" = "$tenant_written" ] || { echo "the loader writes the rules of tenant '$got', the collector writes to $tenant_written"; return 1; }
}

# L4 <render>
l4() {
  local d="$1.deploy" sa="$1.sa" cr="$1.cr" crb="$1.crb" k
  one Deployment rule-loader "$1" "$d" || return 1
  one ServiceAccount rule-loader "$1" "$sa" || return 1
  one ClusterRole "$release-rule-loader" "$1" "$cr" || return 1
  one ClusterRoleBinding "$release-rule-loader" "$1" "$crb" || return 1
  [ "$(yq '.spec.template.spec.serviceAccountName' "$d")" = "rule-loader" ] || { echo "the loader runs as '$(yq '.spec.template.spec.serviceAccountName' "$d")', want rule-loader"; return 1; }
  [ "$(yq '.spec.template.spec.automountServiceAccountToken' "$d")" = "true" ] || { echo "the loader's token is not mounted: it cannot list the objects"; return 1; }
  [ "$(yq -o=json -I=0 '.rules' "$cr")" = '[{"apiGroups":["monitoring.coreos.com"],"resources":["prometheusrules"],"verbs":["get","list"]}]' ] \
    || { echo "the ClusterRole grants $(yq -o=json -I=0 '.rules' "$cr"), want get and list on prometheusrules only"; return 1; }
  [ "$(yq -o=json -I=0 '.roleRef' "$crb")" = "{\"apiGroup\":\"rbac.authorization.k8s.io\",\"kind\":\"ClusterRole\",\"name\":\"$release-rule-loader\"}" ] \
    || { echo "the ClusterRoleBinding binds $(yq -o=json -I=0 '.roleRef' "$crb")"; return 1; }
  [ "$(yq -o=json -I=0 '.subjects' "$crb")" = "[{\"kind\":\"ServiceAccount\",\"name\":\"rule-loader\",\"namespace\":\"$ns\"}]" ] \
    || { echo "the ClusterRoleBinding binds $(yq -o=json -I=0 '.subjects' "$crb"), want the ServiceAccount $ns/rule-loader only"; return 1; }
  # No Service selects the loader's Pods.
  for svc in $(yq ea '[select(.kind == "Service") | .metadata.name] | .[]' "$1"); do
    yq ea "select(.kind == \"Service\" and .metadata.name == \"$svc\") | .spec.selector" "$1" > "$1.sel"
    [ "$(yq 'length' "$1.sel")" -ge 1 ] || continue
    local all=1
    for k in $(yq 'keys | .[]' "$1.sel"); do
      [ "$(yq ".spec.template.metadata.labels[\"$k\"]" "$d")" = "$(yq ".[\"$k\"]" "$1.sel")" ] || all=0
    done
    [ "$all" = 0 ] || { echo "the Service $svc selects the loader's Pods"; return 1; }
  done
}

# L5 <render>
l5() {
  [ "$(yq ea '[select(.kind == "CustomResourceDefinition")] | length' "$1")" = "0" ] \
    || { echo "the chart renders a CRD; prometheusrules.monitoring.coreos.com has one writer, $crd_file"; return 1; }
  [ "$(yq '.metadata.name' "$crd_file")" = "prometheusrules.monitoring.coreos.com" ] \
    || { echo "$crd_file is not the CRD of PrometheusRule"; return 1; }
}

# L6 (the workflow)
l6() {
  local pin='.jobs["pin-rule-loader"]' wf="${2:-$workflow}"
  [ "$(yq "$pin.env.VALUES" "$wf")" = "${chart_dir#"$root"/}/values.yaml" ] \
    || { echo "the job pin-rule-loader writes '$(yq "$pin.env.VALUES" "$wf")', want ${chart_dir#"$root"/}/values.yaml"; return 1; }
  [ "$(yq "$pin.env.IMAGE" "$wf")" = "$(yq '.ruleLoader.image.repository' "$chart_dir/values.yaml")" ] \
    || { echo "the job pin-rule-loader reads the digest of '$(yq "$pin.env.IMAGE" "$wf")', the chart runs $(yq '.ruleLoader.image.repository' "$chart_dir/values.yaml")"; return 1; }
  [ "$(yq '.ruleLoader.image.repository' "$chart_dir/values.yaml")" = "$want_repo" ] || { echo "ruleLoader.image.repository is not $want_repo"; return 1; }
  grep -qF "yq '.ruleLoader.image.digest'" <<<"$(yq "$pin.steps[].run" "$wf")" || { echo "the job pin-rule-loader does not write ruleLoader.image.digest"; return 1; }
  grep -qx 'pin-alert-relay' <<<"$(yq "$pin.needs[]" "$wf")" || { echo "the job pin-rule-loader can race pin-alert-relay on the values file"; return 1; }
}

check_all() { # <render> -> 0 when L1 to L6 hold, else the first failure on stdout
  l1 "$1" && l2 "$1" && l3 "$1" && l4 "$1" && l5 "$1" && l6 "$1"
}

if ! out="$(check_all "$TMP/r.yaml")"; then
  fail "$out"
fi
echo "ok    L1 to L6 on the render of slot 23"

# ── L7: each check can fail ──────────────────────────────────────────────
refused() { # <what> <render or -> <check> [workflow]: the check must fail
  local what="$1" r="$2" c="$3" out
  if out="$($c "$r" ${4:+"$4"})"; then
    fail "L7: $what passes $c"
  fi
  echo "ok    L7 $what is refused: $out"
}
mutate() { # <sed expression> -> a render changed by it
  sed -e "$1" "$TMP/r.yaml" > "$TMP/m.yaml"
  cmp -s "$TMP/r.yaml" "$TMP/m.yaml" && fail "L7: '$1' changes nothing in the render"
  echo "$TMP/m.yaml"
}
helm template "$release" . --namespace "$ns" -f "$TMP/slot-values.yaml" --set ruleLoader.image.repository=ghcr.io/example/other > "$TMP/m1.yaml"
refused "another image" "$TMP/m1.yaml" l1
helm template "$release" . --namespace "$ns" -f "$TMP/slot-values.yaml" --set ruleLoader.tenant=other > "$TMP/m2.yaml"
refused "another tenant" "$TMP/m2.yaml" l3
refused "a second replica" "$(mutate '/^  name: rule-loader$/,/^---/ s/^  replicas: 1$/  replicas: 2/')" l1
refused "another ruler" "$(mutate "s|value: \"http://$release-ruler\.|value: \"http://$release-querier.|")" l2
refused "the rule API off" "$(mutate 's/^      enable_api: true$/      enable_api: false/')" l2
refused "a right to write" "$(mutate '/^  name: '"$release"'-rule-loader$/,/^---/ s/verbs: \["get", "list"\]/verbs: ["get", "list", "create"]/')" l4
one Deployment rule-loader "$TMP/r.yaml" "$TMP/loader.yaml" >/dev/null
{ cat "$TMP/r.yaml"; printf -- '---\napiVersion: v1\nkind: Service\nmetadata:\n  name: rule-loader\nspec:\n  selector:\n'; yq '.spec.template.metadata.labels' "$TMP/loader.yaml" | sed 's/^/    /'; } > "$TMP/m3.yaml"
refused "a Service of the loader" "$TMP/m3.yaml" l4
sed -e 's|^  pin-rule-loader:$|  pin-rule-loader-x:|' "$workflow" > "$TMP/wf.yaml"
refused "no pin job" "$TMP/r.yaml" l6 "$TMP/wf.yaml"

echo "PASS: the rule loader writes every PrometheusRule of its region into the ruler of this release, as the tenant the collector writes to, with read rights on the rule objects only"
