#!/usr/bin/env bash
# bp-mimir — alerts leave the metric store as events on the bus (FND-204,
# ADR-0035 O4, O6 and O8).
#
# Renders the chart the way kit slot 23 installs it: its releaseName, its
# targetNamespace and its spec.values, the placeholders filled from the render
# fixture tests/fixtures/variables/today.env. Then asserts on values:
#   1. the Alertmanager fallback configuration (the configuration of the tenant
#      anonymous) routes to one receiver, alert-relay, grouped by every label
#      ('...'), whose one integration is a webhook with send_resolved true to
#      the rendered relay Service (<name>.<namespace>.svc.cluster.local:<port>)
#      at the relay's webhook path (WebhookPath in
#      core/services/alert-relay/relay/relay.go);
#   2. the Mimir config loads that file (alertmanager.fallback_config_file) and
#      the Alertmanager container mounts the ConfigMap at its folder;
#   3. the relay: one replica of the image services-build.yaml builds
#      (IMAGE_BASE + "-alert-relay", a service of its matrix) by digest, its
#      env names the slot's Sovereign and region and the bus of the kit, its
#      port is the Service's target; the Service is ClusterIP without a node
#      port and selects the relay's Pods and no other workload; the region's
#      variable is one cloud-init writes on every control plane, not only with
#      the region Kustomization (render_region_kustomization, false on Hetzner);
#   4. the ingester replication factor equals the ingester replicas (O4);
#   5. the job pin-alert-relay of services-build.yaml writes this chart's
#      values file and the image of the chart's alertRelay.image.repository.
#
# Usage: tests/alert-relay.sh [chart_dir]
set -euo pipefail

chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
root="$(cd "$chart_dir/../../.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

slot="$root/clusters/_template/bootstrap-kit/23-mimir.yaml"
vars="$root/tests/fixtures/variables/today.env"
workflow="$root/.github/workflows/services-build.yaml"
relay_go="$root/core/services/alert-relay/relay/relay.go"
for f in "$slot" "$vars" "$workflow" "$relay_go"; do
  [ -s "$f" ] || fail "$f is missing or empty"
done

fixture() { # name -> its value in the render fixture
  local v
  v="$(sed -n "s/^$1=//p" "$vars")"
  [ -n "$v" ] || fail "$vars has no value for $1"
  printf '%s' "$v"
}
fqdn="$(fixture SOVEREIGN_FQDN)"
region_var=SOVEREIGN_REGION_CANONICAL_LABEL
region="$(fixture "$region_var")"

# ── the region's variable exists on every control plane ──────────────────
# The kit substitutes only from ConfigMap sovereign-variables, which the
# shared cloud-init template writes. A variable written only inside its
# render_region_kustomization block is unset on Hetzner (the flag is false
# there), Flux turns it into the empty text, and the relay refuses to start.
tftpl="$root/infra/providers/_shared/cloudinit-control-plane.tftpl"
[ -s "$tftpl" ] || fail "$tftpl is missing or empty"
written="$(awk -v v="$region_var" '
  /^%\{ if render_region_kustomization / { inside = 1; next }
  inside && /^%\{ endif / { inside = 0; next }
  !inside && $1 == v ":" && $2 == "\"${region_canonical_label}\"" { n++ }
  END { print n + 0 }' "$tftpl")"
[ "$written" = "1" ] \
  || fail "cloud-init writes $region_var: \"\${region_canonical_label}\" outside render_region_kustomization $written times, want 1"

# ── the release as slot 23 installs it ───────────────────────────────────
yq ea 'select(.kind == "HelmRelease" and .metadata.name == "bp-mimir")' "$slot" > "$TMP/hr.yaml"
[ -s "$TMP/hr.yaml" ] || fail "slot 23 holds no HelmRelease bp-mimir"
release="$(yq '.spec.releaseName' "$TMP/hr.yaml")"
ns="$(yq '.spec.targetNamespace' "$TMP/hr.yaml")"
yq '.spec.values' "$TMP/hr.yaml" \
  | sed -e "s|\${SOVEREIGN_FQDN}|$fqdn|g" -e "s|\${$region_var}|$region|g" \
    -e 's|\${OPENBAO_LISTENER_STAGE:=\([^{}]*\)}|\1|g' > "$TMP/slot-values.yaml"
if grep -q '\${' "$TMP/slot-values.yaml"; then
  fail "slot 23 passes a placeholder this test does not fill: $(grep '\${' "$TMP/slot-values.yaml")"
fi
[ "$(yq '.alertRelay.sovereignFQDN' "$TMP/slot-values.yaml")" = "$fqdn" ] \
  || fail "slot 23 does not pass alertRelay.sovereignFQDN as \${SOVEREIGN_FQDN}"
[ "$(yq '.alertRelay.regionId' "$TMP/slot-values.yaml")" = "$region" ] \
  || fail "slot 23 does not pass alertRelay.regionId as \${$region_var}"

cd "$chart_dir"
if ! ls charts/*.tgz >/dev/null 2>&1; then
  helm dependency build "$chart_dir" >/dev/null
fi
helm template "$release" . --namespace "$ns" -f "$TMP/slot-values.yaml" > "$TMP/r.yaml"

obj() { # kind name file -> the one rendered object
  yq ea "select(.kind == \"$1\" and .metadata.name == \"$2\")" "$TMP/r.yaml" > "$TMP/$3"
  [ -s "$TMP/$3" ] || fail "$1/$2 is not rendered"
  [ "$(yq ea '[.] | length' "$TMP/$3")" = "1" ] || fail "$1/$2 is rendered more than once"
}
fallback_cm="$release-alertmanager-fallback-config"
obj Service alert-relay svc.yaml
obj Deployment alert-relay deploy.yaml
obj ConfigMap "$fallback_cm" fallback-cm.yaml
obj ConfigMap "$release-config" config-cm.yaml
obj StatefulSet "$release-alertmanager" am.yaml
obj StatefulSet "$release-ingester" ingester.yaml

# ── 1. one receiver: the relay's webhook ─────────────────────────────────
key=alertmanager_fallback_config.yaml
yq ".data[\"$key\"]" "$TMP/fallback-cm.yaml" > "$TMP/am.cfg"
am() { yq "$1" "$TMP/am.cfg"; }
[ "$(am '.route.receiver')" = "alert-relay" ] || fail "the route goes to '$(am '.route.receiver')', want alert-relay"
[ "$(am '.route.group_by | length')" = "1" ] && [ "$(am '.route.group_by[0]')" = "..." ] \
  || fail "the route groups by $(yq -o=json -I=0 '.route.group_by' "$TMP/am.cfg"), want ['...'] (one alert per notification)"
[ "$(am '.route.routes | length')" = "0" ] || fail "the route has child routes"
[ "$(am '.receivers | length')" = "1" ] || fail "$(am '.receivers | length') receivers, want 1"
[ "$(am '.receivers[0].name')" = "alert-relay" ] || fail "the receiver is '$(am '.receivers[0].name')', want alert-relay"
[ "$(am '.receivers[0] | keys | length')" = "2" ] \
  || fail "the receiver has integrations beside the webhook: $(yq -o=json -I=0 '.receivers[0] | keys' "$TMP/am.cfg")"
[ "$(am '.receivers[0].webhook_configs | length')" = "1" ] || fail "the receiver has $(am '.receivers[0].webhook_configs | length') webhooks, want 1"
[ "$(am '.receivers[0].webhook_configs[0].send_resolved')" = "true" ] || fail "send_resolved is not true: a resolution would not leave the cluster"
port="$(yq '.spec.ports[] | select(.name == "http") | .port' "$TMP/svc.yaml")"
path="$(sed -n 's/^const WebhookPath = "\(.*\)"$/\1/p' "$relay_go")"
[ -n "$port" ] || fail "the Service alert-relay has no port named http"
[ -n "$path" ] || fail "no WebhookPath constant in $relay_go"
want_url="http://$(yq '.metadata.name' "$TMP/svc.yaml").$(yq '.metadata.namespace' "$TMP/svc.yaml").svc.cluster.local:$port$path"
got_url="$(am '.receivers[0].webhook_configs[0].url')"
[ "$got_url" = "$want_url" ] || fail "the webhook posts to $got_url, want the relay at $want_url"

# ── 2. the Alertmanager loads it ─────────────────────────────────────────
yq '.data["mimir.yaml"]' "$TMP/config-cm.yaml" > "$TMP/mimir.yaml"
file="$(yq '.alertmanager.fallback_config_file' "$TMP/mimir.yaml")"
[ "$file" = "/configs/$key" ] || fail "alertmanager.fallback_config_file is '$file', want /configs/$key"
vol="$(yq ".spec.template.spec.volumes[] | select(.configMap.name == \"$fallback_cm\") | .name" "$TMP/am.yaml")"
[ -n "$vol" ] || fail "the Alertmanager has no volume of the ConfigMap $fallback_cm"
mount="$(yq ".spec.template.spec.containers[] | select(.name == \"alertmanager\") | .volumeMounts[] | select(.name == \"$vol\") | .mountPath" "$TMP/am.yaml")"
[ "${mount%/}" = "/configs" ] || fail "the Alertmanager mounts $fallback_cm at '$mount', want /configs"

# ── 3. the relay ─────────────────────────────────────────────────────────
dep() { yq "$1" "$TMP/deploy.yaml"; }
[ "$(dep '.spec.replicas')" = "1" ] || fail "the relay runs $(dep '.spec.replicas') replicas, want 1"
[ "$(dep '.spec.template.spec.containers | length')" = "1" ] || fail "the relay Pod has more than one container"
yq '.jobs.build.strategy.matrix.service[]' "$workflow" | grep -x 'alert-relay' >/dev/null \
  || fail "services-build.yaml does not build alert-relay"
want_repo="$(yq '.env.IMAGE_BASE' "$workflow")-alert-relay"
image="$(dep '.spec.template.spec.containers[0].image')"
[[ "$image" =~ ^(.+)@(sha256:[0-9a-f]{64})$ ]] || fail "the relay image '$image' is not <repository>@sha256:<64 hex>"
[ "${BASH_REMATCH[1]}" = "$want_repo" ] || fail "the relay runs ${BASH_REMATCH[1]}, want the image services-build.yaml builds, $want_repo"
envv() { dep ".spec.template.spec.containers[0].env[] | select(.name == \"$1\") | .value"; }
[ "$(envv SOVEREIGN_FQDN)" = "$fqdn" ] || fail "SOVEREIGN_FQDN is '$(envv SOVEREIGN_FQDN)', want $fqdn"
[ "$(envv REGION_ID)" = "$region" ] || fail "REGION_ID is '$(envv REGION_ID)', want $region"
[ "$(envv NATS_URL)" = "nats://nats-jetstream.nats-system.svc.cluster.local:4222" ] \
  || fail "NATS_URL is '$(envv NATS_URL)', want the bus of the kit (slot 07)"
cport="$(dep '.spec.template.spec.containers[0].ports[] | select(.name == "http") | .containerPort')"
[ "$(envv LISTEN_ADDR)" = ":$cport" ] || fail "the relay listens on '$(envv LISTEN_ADDR)', its port http is $cport"
[ "$(yq '.spec.ports[] | select(.name == "http") | .targetPort' "$TMP/svc.yaml")" = "http" ] || fail "the Service does not target the port http"
[ "$(yq '.spec.type' "$TMP/svc.yaml")" = "ClusterIP" ] || fail "the Service alert-relay is $(yq '.spec.type' "$TMP/svc.yaml"), want ClusterIP"
[ "$(yq '[.spec.ports[] | select(has("nodePort"))] | length' "$TMP/svc.yaml")" = "0" ] || fail "the Service alert-relay names a node port"
[ "$(yq '.spec.selector | length' "$TMP/svc.yaml")" -ge 1 ] || fail "the Service alert-relay has no selector"
for k in $(yq '.spec.selector | keys | .[]' "$TMP/svc.yaml"); do
  [ "$(dep ".spec.template.metadata.labels[\"$k\"]")" = "$(yq ".spec.selector[\"$k\"]" "$TMP/svc.yaml")" ] \
    || fail "the relay Pod does not carry the selector label $k of its Service"
done
matches=0
for kind in Deployment StatefulSet DaemonSet; do
  for name in $(yq ea "[select(.kind == \"$kind\") | .metadata.name] | .[]" "$TMP/r.yaml"); do
    yq ea "select(.kind == \"$kind\" and .metadata.name == \"$name\") | .spec.template.metadata.labels" "$TMP/r.yaml" > "$TMP/labels.yaml"
    all=1
    for k in $(yq '.spec.selector | keys | .[]' "$TMP/svc.yaml"); do
      [ "$(yq ".[\"$k\"]" "$TMP/labels.yaml")" = "$(yq ".spec.selector[\"$k\"]" "$TMP/svc.yaml")" ] || all=0
    done
    matches=$((matches + all))
  done
done
[ "$matches" = "1" ] || fail "the Service alert-relay selects the Pods of $matches workloads, want 1"

# ── 4. the replication factor of the ingesters ───────────────────────────
rf="$(yq '.ingester.ring.replication_factor' "$TMP/mimir.yaml")"
ingesters="$(yq '.spec.replicas' "$TMP/ingester.yaml")"
[ "$rf" = "$ingesters" ] || fail "ingester replication factor $rf with $ingesters ingesters: the store refuses every query and write"

# ── 5. the writer of the digest ──────────────────────────────────────────
pin='.jobs["pin-alert-relay"]'
[ "$(yq "$pin.env.VALUES" "$workflow")" = "${chart_dir#"$root"/}/values.yaml" ] \
  || fail "the job pin-alert-relay writes '$(yq "$pin.env.VALUES" "$workflow")', want ${chart_dir#"$root"/}/values.yaml"
[ "$(yq "$pin.env.IMAGE" "$workflow")" = "$(yq '.alertRelay.image.repository' "$chart_dir/values.yaml")" ] \
  || fail "the job pin-alert-relay reads the digest of '$(yq "$pin.env.IMAGE" "$workflow")', the chart runs $(yq '.alertRelay.image.repository' "$chart_dir/values.yaml")"
[ "$(yq '.alertRelay.image.repository' "$chart_dir/values.yaml")" = "$want_repo" ] || fail "alertRelay.image.repository is not $want_repo"

echo "PASS: every alert leaves the Alertmanager through one webhook to the alert relay, which runs the built image and publishes to the bus of its region"
