#!/usr/bin/env bash
# Render test of bp-model-gateway (AIP-140): the chart renders what README.md
# says with the values kit slots 81a and 81 give it in each region, and every
# value the chart refuses fails the render with its name. The expected values
# are read from the slot files (Flux's substitutions applied), not from a render.
#
# The chart has never been published, so its slots follow its first release
# (a slot pins only a published version). Until they move to clusters/_template/bootstrap-kit/,
# the two slot files are kept, as they will be there, in tests/kit/ of this
# chart; the move changes the line KIT below and nothing else here.
#
#   R1  the kinds of each part and region; no Secret, route or node port; the
#       CRDs only in the release of 81a, objects of their kinds only in 81
#   R2  the refusals, among them the rule of the model contract section 2: an
#       alias naming a disabled back end, two aliases of one name, auth.issuer
#       empty while secondary is false
#   R3  one model per alias: owned_by (providerOverride) the back-end key, the
#       meter Service of that back end, model renamed to upstreamModel
#   R4  the token policy: issuer, audience, the key set of catalyst-api
#   R5  the identity headers and x-request-id
#   R6  the meter: replicas, spool claim, image, BACKENDS, bus, event source
#   R7  the Services: one meter Service per enabled back end, the stub, and in
#       every other region the global Service model-gateway alone
#   R8  the parameters object and the Gateway
#   R9  the timeouts
#   R10 the CiliumNetworkPolicies
#   R11 the controller part and the two slots
#   R12 the ServiceMonitor only where its kind is served
#   R13 every image by digest, through the Harbor proxy or from openova-io
#
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>` under the yq of
# the release (v4.44.3); only plain selections and index access are used.
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
KIT="$CHART_DIR/tests/kit"
SLOT="$KIT/81-bp-model-gateway.yaml"
SLOT_A="$KIT/81a-bp-model-gateway-controller.yaml"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
FAIL=0
fail() { echo "  FAIL  $1"; FAIL=1; }
pass() { echo "  ok    $1"; }
die() { echo "FAIL: $1" >&2; exit 1; }
# is <what> <got> <want>
is() { if [ "$2" = "$3" ]; then pass "$1"; else fail "$1: got '$2', want '$3'"; fi; }
[ -f "$SLOT" ] && [ -f "$SLOT_A" ] || die "the slot files $SLOT and $SLOT_A must exist"

# The chart needs its dependencies built; a lock this build wrote is removed
# again, so the chart is left as found.
if ! ls "$CHART_DIR"/charts/*.tgz >/dev/null 2>&1; then
  had_lock=0; [ ! -e "$CHART_DIR/Chart.lock" ] || had_lock=1
  helm dependency build "$CHART_DIR" >/dev/null
  [ "$had_lock" = 1 ] || rm -f "$CHART_DIR/Chart.lock"
fi

FQDN=t1.example.org
REGION=region-a
# slot_values <slot file> <secondary>: the values of the slot's HelmRelease as
# Flux substitutes them in a region (SECONDARY_HR_SUSPEND, SOVEREIGN_FQDN,
# SOVEREIGN_REGION_KEY). A variable this test does not set fails it.
slot_values() {
  yq ea 'select(.kind == "HelmRelease") | .spec.values' "$1" \
    | sed -e "s|\${SECONDARY_HR_SUSPEND:=false}|$2|g" -e "s|\${SOVEREIGN_FQDN}|$FQDN|g" \
          -e "s|\${SOVEREIGN_REGION_KEY:-}|$REGION|g"
}
slot_values "$SLOT" false > "$TMP/v-primary.yaml"
slot_values "$SLOT" true > "$TMP/v-secondary.yaml"
slot_values "$SLOT_A" false > "$TMP/v-controller.yaml"
for f in "$TMP"/v-*.yaml; do
  ! grep -q '\${' "$f" || die "$(basename "$f") holds a substitution this test does not set: $(grep '\${' "$f")"
  [ -s "$f" ] || die "$(basename "$f") is empty: the slot has no HelmRelease values"
done
V="$TMP/v-primary.yaml"

render() { helm template "$1" "$CHART_DIR" --namespace model-gateway "${@:2}"; }
render model-gateway-controller -f "$TMP/v-controller.yaml" > "$TMP/ctl.yaml"
render model-gateway -f "$V" > "$TMP/gw.yaml"
render model-gateway -f "$TMP/v-secondary.yaml" > "$TMP/sec.yaml"
render x > "$TMP/default.yaml"
G="$TMP/gw.yaml"
# doc <render> <kind> [<name>]: the objects of that kind (and name), one document each.
doc() { K="$2" N="${3:-}" yq 'select(.kind == strenv(K) and (strenv(N) == "" or .metadata.name == strenv(N)))' "$1"; }
# count <render> <kind>: how many objects of that kind.
count() { K="$2" yq -N 'select(.kind == strenv(K)) | .kind' "$1" | grep -c -x -F -- "$2" || true; }
kinds() { yq -N '.kind' "$1" | grep -v -x null | sort | tr '\n' ' '; }
# refuses <message part> <values file> [<helm args...>]: the gateway part fails and names the reason.
refuses() {
  local want=$1 values=$2
  shift 2
  if render model-gateway -f "$values" "$@" > "$TMP/refused.yaml" 2> "$TMP/refused.err"; then
    fail "the render passed (want a refusal naming: $want)"
  elif grep -q -F -- "$want" "$TMP/refused.err"; then
    pass "refused: $want"
  else
    fail "the refusal does not name '$want': $(cat "$TMP/refused.err")"
  fi
}
# edited <yq expression>: the primary values with one edit, as a file.
n_edit=0
edited() { n_edit=$((n_edit + 1)); yq "$1" "$V" > "$TMP/edit-$n_edit.yaml"; echo "$TMP/edit-$n_edit.yaml"; }

echo "[bp-model-gateway] R1: the kinds of each part and region"
is "slot 81a renders the CRDs, the controller and the Namespace" "$(kinds "$TMP/ctl.yaml")" \
  "ClusterRole ClusterRole ClusterRoleBinding ClusterRoleBinding CustomResourceDefinition CustomResourceDefinition CustomResourceDefinition CustomResourceDefinition Deployment Namespace Role RoleBinding Service ServiceAccount "
is "slot 81 in the primary region renders the gateway, the meter and the stub" "$(kinds "$G")" \
  "AgentgatewayModel AgentgatewayModel AgentgatewayModel AgentgatewayParameters AgentgatewayPolicy AgentgatewayPolicy AgentgatewayPolicy AgentgatewayPolicy CiliumNetworkPolicy CiliumNetworkPolicy CiliumNetworkPolicy Deployment Gateway Service Service Service Service ServiceAccount StatefulSet "
is "slot 81 in every other region renders the Service model-gateway alone" "$(yq -N '.kind + "/" + .metadata.name' "$TMP/sec.yaml" | grep -v -x null | tr '\n' ' ')" "Service/model-gateway "
is "the default values render the part of slot 81a" "$(kinds "$TMP/default.yaml")" "$(kinds "$TMP/ctl.yaml")"
for f in "$TMP/ctl.yaml" "$G" "$TMP/sec.yaml"; do
  if grep -q -x -E 'kind: (Secret|Ingress|HTTPRoute|GRPCRoute)' "$f"; then fail "$(basename "$f") renders a Secret or a route"; fi
  if grep -q -E '^ *nodePort:' "$f"; then fail "$(basename "$f") renders a node port"; fi
  is "every Service of $(basename "$f") is ClusterIP" "$(doc "$f" Service | yq -N '.spec.type' | sort -u | tr '\n' ' ')" "ClusterIP "
done
pass "no render holds a Secret object, a route or a node port"
is "the CRDs are in no render of slot 81" "$(count "$G" CustomResourceDefinition) $(count "$TMP/sec.yaml" CustomResourceDefinition)" "0 0"
is "no object of an agentgateway kind is in the render of slot 81a" "$(yq -N '.apiVersion' "$TMP/ctl.yaml" | grep -c '^agentgateway.dev/' || true)" "0"
is "the CRDs of slot 81a are the four of agentgateway, among them the three kinds slot 81 uses" \
  "$(doc "$TMP/ctl.yaml" CustomResourceDefinition | yq -N '.spec.names.kind' | sort | tr '\n' ' ')" \
  "AgentgatewayBackend AgentgatewayModel AgentgatewayParameters AgentgatewayPolicy "

echo "[bp-model-gateway] R2: the refusals"
refuses "names the disabled back end selfhosted" "$(edited '.aliases[2].backend = "selfhosted"')"
refuses "two aliases are named agent-default" "$(edited '.aliases[1].name = "agent-default"')"
refuses "auth.issuer is required when secondary is false" "$(edited '.auth.issuer = ""')"
if render model-gateway -f "$(edited '.auth.issuer = "" | .secondary = true')" > /dev/null 2> "$TMP/sec-noissuer.err"; then
  pass "an empty auth.issuer renders in every other region (the rule binds the primary region)"
else
  fail "an empty auth.issuer is refused while secondary is true: $(cat "$TMP/sec-noissuer.err")"
fi
refuses "meter.eventSource must be model-gateway/<sovereign-fqdn>/<region-id>" "$(edited ".meter.eventSource = \"model-gateway/$FQDN/\"")"
refuses "backends.other: the keys of backends are simulation, selfhosted and stub" "$(edited '.backends.other = {"url": "http://x.y.svc.cluster.local:1", "enabled": false}')"
refuses "aliases[agent-default].firstByteTimeoutSeconds must be a whole number from 10 to 1800" "$(edited '.aliases[0].firstByteTimeoutSeconds = 5')"
refuses "aliases[agent-fast].requestTimeoutSeconds must be a whole number from 30 to 3600" "$(edited '.aliases[1].requestTimeoutSeconds = 3601')"
refuses "aliases: the name \"Agent\" does not match" "$(edited '.aliases[0].name = "Agent"')"
refuses "aliases[agent-default].tier is not a field of an alias" "$(edited '.aliases[0].tier = "x"')"
refuses "auth.audience is the constant model-gateway" "$(edited '.auth.audience = "other"')"
refuses "meter.replicas must be a whole number from 1 to 5" "$(edited '.meter.replicas = 6')"
refuses "secondary must be true or false" "$(edited '.secondary = "maybe"')"
refuses "crdsAndController must be true or false" "$(edited '.crdsAndController = "maybe"')"

echo "[bp-model-gateway] R3: one model per alias"
n_alias="$(yq '.aliases | length' "$V")"
is "one model per alias of the slot" "$(count "$G" AgentgatewayModel)" "$n_alias"
i=0
while [ "$i" -lt "$n_alias" ]; do
  name="$(yq ".aliases[$i].name" "$V")"
  backend="$(yq ".aliases[$i].backend" "$V")"
  upstream="$(yq ".aliases[$i].upstreamModel" "$V")"
  doc "$G" AgentgatewayModel "$name" > "$TMP/model.yaml"
  is "model $name: owned_by is its back end, through the meter Service of it on 8080" \
    "$(yq '.spec.provider + " " + .spec.custom.providerOverride + " " + .spec.custom.backendRef.name + " " + (.spec.custom.backendRef.port | tostring) + " " + .spec.custom.formats[0].type' "$TMP/model.yaml")" \
    "Custom $backend meter-$backend 8080 Completions"
  is "model $name: model is renamed to $upstream by a final transformation" \
    "$(yq '.spec.policies.finalTransformations[0].field + " " + .spec.policies.finalTransformations[0].expression + " " + (.spec.policies | has("transformations") | tostring)' "$TMP/model.yaml")" \
    "model \"$upstream\" false"
  is "model $name hangs on the listener llm of Gateway model-gateway" \
    "$(yq '.spec.parentRefs[0].name + " " + .spec.parentRefs[0].sectionName' "$TMP/model.yaml")" "model-gateway llm"
  i=$((i + 1))
done

echo "[bp-model-gateway] R4: the token policy"
doc "$G" AgentgatewayPolicy model-auth > "$TMP/auth.yaml"
jw=".spec.traffic.jwtAuthentication"
is "agent tokens of this Sovereign's issuer, with the audience model-gateway, strictly" \
  "$(yq "$jw.mode + \" \" + $jw.providers[0].issuer + \" \" + $jw.providers[0].audiences[0] + \" \" + ($jw.providers | length | tostring)" "$TMP/auth.yaml")" \
  "Strict https://console.$FQDN model-gateway 1"
is "the key set of catalyst-api, through a reference to its Service" \
  "$(yq "$jw.providers[0].jwks.remote.backendRef.kind + \" \" + $jw.providers[0].jwks.remote.backendRef.name + \" \" + $jw.providers[0].jwks.remote.backendRef.namespace + \" \" + ($jw.providers[0].jwks.remote.backendRef.port | tostring) + \" \" + $jw.providers[0].jwks.remote.jwksPath" "$TMP/auth.yaml")" \
  "Service catalyst-api catalyst-system 8080 api/v1/auth/signers.jwks"
is "the policy holds the listener llm and rewrites Host to the meter Service" \
  "$(yq '.spec.targetRefs[0].kind + " " + .spec.targetRefs[0].name + " " + .spec.targetRefs[0].sectionName + " " + .spec.traffic.hostRewrite.mode' "$TMP/auth.yaml")" \
  "Gateway model-gateway llm Auto"

echo "[bp-model-gateway] R5: the identity headers and x-request-id"
hdr() { H="$1" yq '.spec.traffic.transformation.request.set[] | select(.name == strenv(H)) | .value' "$TMP/auth.yaml"; }
is "x-openova-organization from org_id" "$(hdr x-openova-organization)" "jwt.org_id"
is "x-openova-principal from agent" "$(hdr x-openova-principal)" "jwt.agent"
is "x-openova-principal-kind is agent" "$(hdr x-openova-principal-kind)" "'agent'"
is "x-openova-alias is the model the caller named" "$(hdr x-openova-alias)" "default(llm.requestModel, 'unknown')"
rid="$(hdr x-request-id)"
case "$rid" in
  *'matches("^[A-Za-z0-9._-]{8,64}$")'*'request.headers["x-request-id"] : uuid()') pass "x-request-id keeps a valid caller value, else a new one" ;;
  *) fail "x-request-id: $rid" ;;
esac
is "the response carries the same x-request-id" \
  "$(yq '.spec.traffic.transformation.response.set[0].name + " " + .spec.traffic.transformation.response.set[0].value' "$TMP/auth.yaml")" \
  'x-request-id request.headers["x-request-id"]'
is "the request sets exactly these five headers" "$(yq '.spec.traffic.transformation.request.set | length' "$TMP/auth.yaml")" "5"

echo "[bp-model-gateway] R6: the meter"
doc "$G" StatefulSet model-meter > "$TMP/sts.yaml"
c=".spec.template.spec.containers[0]"
envv() { N="$1" yq "$c.env[] | select(.name == strenv(N)) | .value" "$TMP/sts.yaml"; }
is "the meter runs meter.replicas Pods labelled app.kubernetes.io/name=model-meter (the gate checks find them so)" \
  "$(yq '(.spec.replicas | tostring) + " " + .spec.template.metadata.labels["app.kubernetes.io/name"]' "$TMP/sts.yaml")" \
  "$(yq '.meter.replicas' "$V") model-meter"
is "each meter Pod has its own spool claim of meter.spoolSize at /var/lib/model-meter" \
  "$(yq '.spec.volumeClaimTemplates[0].spec.resources.requests.storage + " " + '"$c"'.volumeMounts[0].mountPath + " " + '"$c"'.volumeMounts[0].name + " " + .spec.volumeClaimTemplates[0].metadata.name' "$TMP/sts.yaml")" \
  "$(yq '.meter.spoolSize' "$V") /var/lib/model-meter spool spool"
is "the meter runs the meter image by digest, subcommand serve" \
  "$(yq "$c.image + \" \" + $c.args[0]" "$TMP/sts.yaml")" \
  "$(yq '.meter.image.repository + "@" + .meter.image.digest' "$CHART_DIR/values.yaml") serve"
is "the bus, the spool and the event source of this region" \
  "$(envv NATS_URL) $(envv SPOOL_DIR) $(envv EVENT_SOURCE) $(envv LISTEN_ADDR) $(envv ADMIN_ADDR)" \
  "$(yq '.meter.natsURL' "$V") /var/lib/model-meter/spool model-gateway/$FQDN/$REGION :8080 :9090"
envv BACKENDS | yq -p json -o json '.' > "$TMP/backends.json"
got_backends="$(yq -p json -o yaml '. | to_entries | .[] | .key + " " + .value.backend + " " + .value.url' "$TMP/backends.json" | sort | tr '\n' ';')"
want_backends="$(yq '.backends | to_entries | .[] | select(.value.enabled == true) | "meter-" + .key + ".model-gateway.svc.cluster.local " + .key + " " + .value.url' "$V" | sort | tr '\n' ';')"
is "BACKENDS maps the Host of each enabled back end's meter Service to it" "$got_backends" "$want_backends"
is "the meter is probed on its admin port" \
  "$(yq "$c.livenessProbe.httpGet.path + \" \" + $c.livenessProbe.httpGet.port + \" \" + $c.readinessProbe.httpGet.path + \" \" + $c.readinessProbe.httpGet.port" "$TMP/sts.yaml")" \
  "/healthz admin /readyz admin"
is "the meter's root filesystem is read-only and it runs as no root" \
  "$(yq "($c.securityContext.readOnlyRootFilesystem | tostring) + \" \" + (.spec.template.spec.securityContext.runAsNonRoot | tostring)" "$TMP/sts.yaml")" "true true"

echo "[bp-model-gateway] R7: the Services"
want_meter_svcs="$(yq '.backends | to_entries | .[] | select(.value.enabled == true) | "meter-" + .key' "$V" | sort | tr '\n' ' ')"
is "one meter Service per enabled back end" \
  "$(doc "$G" Service | yq -N 'select(.metadata.name | test("^meter-")) | .metadata.name' | sort | tr '\n' ' ')" "$want_meter_svcs"
for s in $want_meter_svcs; do
  is "$s selects the meter Pods on port 8080" \
    "$(doc "$G" Service "$s" | yq '.spec.selector["app.kubernetes.io/name"] + " " + (.spec.ports[0].port | tostring) + " " + .spec.ports[0].targetPort')" \
    "model-meter 8080 proxy"
done
stub_url="$(yq '.backends.stub.url' "$V")"
is "the Service model-stub is the address of the back end stub" \
  "$(doc "$G" Service model-stub | yq '"http://" + .metadata.name + "." + .metadata.namespace + ".svc.cluster.local:" + (.spec.ports[0].port | tostring) + " " + .spec.selector["app.kubernetes.io/name"]')" \
  "$stub_url model-stub"
is "the stub runs the meter image, subcommand stub" \
  "$(doc "$G" Deployment model-stub | yq '.spec.template.spec.containers[0].image + " " + .spec.template.spec.containers[0].args[0]')" \
  "$(yq '.meter.image.repository + "@" + .meter.image.digest' "$CHART_DIR/values.yaml") stub"
is "every other region: the Service model-gateway on 8080, published to the mesh" \
  "$(doc "$TMP/sec.yaml" Service model-gateway | yq '(.spec.ports[0].port | tostring) + " " + .metadata.annotations["service.cilium.io/global"]')" "8080 true"

echo "[bp-model-gateway] R8: the parameters object and the Gateway"
doc "$G" AgentgatewayParameters model-gateway > "$TMP/params.yaml"
is "the proxy's Service is ClusterIP and published to the mesh" \
  "$(yq '.spec.service.spec.type + " " + .spec.service.metadata.annotations["service.cilium.io/global"]' "$TMP/params.yaml")" "ClusterIP true"
want_flux="$(yq ea 'select(.kind == "HelmRelease") | .metadata.name + " " + .metadata.namespace' "$SLOT")"
is "the proxy's Deployment carries the Flux labels of slot 81's HelmRelease" \
  "$(yq '.spec.deployment.metadata.labels["helm.toolkit.fluxcd.io/name"] + " " + .spec.deployment.metadata.labels["helm.toolkit.fluxcd.io/namespace"]' "$TMP/params.yaml")" "$want_flux"
is "so does the proxy's Service" \
  "$(yq '.spec.service.metadata.labels["helm.toolkit.fluxcd.io/name"] + " " + .spec.service.metadata.labels["helm.toolkit.fluxcd.io/namespace"]' "$TMP/params.yaml")" "$want_flux"
agw_version="$(yq '.dependencies[] | select(.name == "agentgateway") | .version' "$CHART_DIR/Chart.yaml")"
is "the proxy image is the dependency's version, by digest" \
  "$(yq '.spec.image.tag + " " + .spec.image.digest' "$TMP/params.yaml")" \
  "$agw_version $(yq '.proxy.image.digest' "$CHART_DIR/values.yaml")"
is "the proxy Pods carry the label the meter admits, and are live-probed" \
  "$(yq '.spec.deployment.spec.template.metadata.labels["catalyst.openova.io/model-plane"] + " " + .spec.deployment.spec.template.metadata.labels["policy.cilium.io/enforced"] + " " + (.spec.deployment.spec.template.spec.containers[0].livenessProbe.tcpSocket.port | tostring)' "$TMP/params.yaml")" \
  "gateway true 15021"
doc "$G" Gateway model-gateway > "$TMP/gateway.yaml"
is "the Gateway: class agentgateway, the parameters object, one listener llm on 8080" \
  "$(yq '.spec.gatewayClassName + " " + .spec.infrastructure.parametersRef.kind + "/" + .spec.infrastructure.parametersRef.name + " " + (.spec.listeners | length | tostring) + " " + .spec.listeners[0].name + " " + (.spec.listeners[0].port | tostring) + " " + .spec.listeners[0].allowedRoutes.kinds[0].kind' "$TMP/gateway.yaml")" \
  "agentgateway AgentgatewayParameters/model-gateway 1 llm 8080 AgentgatewayModel"

echo "[bp-model-gateway] R9: the timeouts"
maxof() { sort -n | tail -n 1; }
is "until the headers the largest first-byte time-out, between frames the largest request time-out" \
  "$(doc "$G" AgentgatewayPolicy model-timeouts | yq '.spec.traffic.timeouts.request + " " + .spec.traffic.timeouts.responseIdle')" \
  "$(yq '.aliases[].firstByteTimeoutSeconds' "$V" | maxof)s $(yq '.aliases[].requestTimeoutSeconds' "$V" | maxof)s"
for b in $(yq '.backends | to_entries | .[] | select(.value.enabled == true) | .key' "$V"); do
  is "back end $b: the largest request time-out of its aliases, on its meter Service" \
    "$(doc "$G" AgentgatewayPolicy "backend-timeout-$b" | yq '.spec.targetRefs[0].kind + "/" + .spec.targetRefs[0].name + " " + .spec.backend.http.requestTimeout')" \
    "Service/meter-$b $(B="$b" yq '.aliases[] | select(.backend == strenv(B)) | .requestTimeoutSeconds' "$V" | maxof)s"
done

echo "[bp-model-gateway] R10: the CiliumNetworkPolicies"
doc "$G" CiliumNetworkPolicy model-gateway > "$TMP/cnp-gw.yaml"
is "the gateway: port 8080 from every Pod of every cluster of the mesh, and nothing else" \
  "$(yq '.spec.endpointSelector.matchLabels["catalyst.openova.io/model-plane"] + " " + (.spec.ingress | length | tostring) + " " + .spec.ingress[0].fromEndpoints[0].matchExpressions[0].key + "=" + .spec.ingress[0].fromEndpoints[0].matchExpressions[0].operator + " " + .spec.ingress[0].fromEndpoints[0].matchExpressions[1].key + "=" + .spec.ingress[0].fromEndpoints[0].matchExpressions[1].operator + " " + .spec.ingress[0].toPorts[0].ports[0].port + " " + (.spec.ingress[0].toPorts[0].ports | length | tostring)' "$TMP/cnp-gw.yaml")" \
  "gateway 1 k8s:io.kubernetes.pod.namespace=Exists io.cilium.k8s.policy.cluster=Exists 8080 1"
doc "$G" CiliumNetworkPolicy model-meter > "$TMP/cnp-meter.yaml"
is "the meter: port 8080 from the gateway's Pods only, 9090 from Prometheus only" \
  "$(yq '.spec.endpointSelector.matchLabels["app.kubernetes.io/name"] + " " + (.spec.ingress | length | tostring) + " " + .spec.ingress[0].fromEndpoints[0].matchLabels["catalyst.openova.io/model-plane"] + ":" + .spec.ingress[0].toPorts[0].ports[0].port + " " + .spec.ingress[1].fromEndpoints[0].matchLabels["k8s:app.kubernetes.io/name"] + ":" + .spec.ingress[1].toPorts[0].ports[0].port' "$TMP/cnp-meter.yaml")" \
  "model-meter 2 gateway:8080 prometheus:9090"
is "the label the meter admits is the label the proxy Pods carry" \
  "$(yq '.spec.ingress[0].fromEndpoints[0].matchLabels["catalyst.openova.io/model-plane"]' "$TMP/cnp-meter.yaml")" \
  "$(yq '.spec.deployment.spec.template.metadata.labels["catalyst.openova.io/model-plane"]' "$TMP/params.yaml")"
got_egress="$(yq '.spec.egress[] | .toEndpoints[0].matchLabels["k8s:io.kubernetes.pod.namespace"] + ":" + .toPorts[0].ports[0].port' "$TMP/cnp-meter.yaml" | sort | tr '\n' ' ')"
want_egress="$( { echo "kube-system:53"; yq '.backends | to_entries | .[] | select(.value.enabled == true) | .value.url' "$V" | sed -E 's|^http://[^.]+\.([^.]+)\.svc\.cluster\.local:([0-9]+)$|\1:\2|'; yq '.meter.natsURL' "$V" | sed -E 's|^nats://[^.]+\.([^.]+)\.svc\.cluster\.local:([0-9]+)$|\1:\2|'; } | sort | tr '\n' ' ')"
is "the meter dials DNS, the namespace and port of each enabled back end, and the bus, nothing else" "$got_egress" "$want_egress"
is "the stub: port 8081 from the meter Pods only" \
  "$(doc "$G" CiliumNetworkPolicy model-stub | yq '.spec.endpointSelector.matchLabels["app.kubernetes.io/name"] + " " + .spec.ingress[0].fromEndpoints[0].matchLabels["app.kubernetes.io/name"] + ":" + .spec.ingress[0].toPorts[0].ports[0].port + " " + (.spec.ingress | length | tostring)')" \
  "model-stub model-meter:8081 1"

echo "[bp-model-gateway] R11: the controller part and the two slots"
doc "$TMP/ctl.yaml" Deployment > "$TMP/ctl-dep.yaml"
patch_target="$(yq ea 'select(.kind == "HelmRelease") | .spec.postRenderers[0].kustomize.patches[0].target.kind + "/" + .spec.postRenderers[0].kustomize.patches[0].target.name' "$SLOT_A")"
is "slot 81a's liveness patch targets the controller Deployment the chart renders" "$patch_target" "Deployment/$(yq '.metadata.name' "$TMP/ctl-dep.yaml")"
is "the controller has one container, which the patch path names" "$(yq '.spec.template.spec.containers | length' "$TMP/ctl-dep.yaml")" "1"
is "the controller image is the dependency's version, by digest, through the Harbor proxy" \
  "$(yq '.spec.template.spec.containers[0].image' "$TMP/ctl-dep.yaml")" \
  "$(yq '.agentgateway.image.registry + "/" + .agentgateway.controller.image.repository' "$CHART_DIR/values.yaml"):$agw_version@$(yq '.agentgateway.controller.image.tag' "$CHART_DIR/values.yaml" | sed 's/^.*@//')"
is "the controller Pods carry the Cilium label of the L7 policy" "$(yq '.spec.template.metadata.labels["policy.cilium.io/enforced"]' "$TMP/ctl-dep.yaml")" "true"
is "the Namespace model-gateway, baseline enforced" \
  "$(doc "$TMP/ctl.yaml" Namespace | yq '.metadata.name + " " + .metadata.labels["pod-security.kubernetes.io/enforce"]')" "model-gateway baseline"
is "slot 81 depends on slot 81a" \
  "$(A="$(yq ea 'select(.kind == "HelmRelease") | .metadata.name' "$SLOT_A")" yq ea 'select(.kind == "HelmRelease") | .spec.dependsOn[] | select(.name == strenv(A)) | .name' "$SLOT")" \
  "$(yq ea 'select(.kind == "HelmRelease") | .metadata.name' "$SLOT_A")"
chart_name="$(yq '.name' "$CHART_DIR/Chart.yaml")"
is "both slots install this chart, into model-gateway" \
  "$(yq ea 'select(.kind == "HelmRelease") | .spec.chart.spec.chart + " " + .spec.targetNamespace' "$SLOT_A") $(yq ea 'select(.kind == "HelmRelease") | .spec.chart.spec.chart + " " + .spec.targetNamespace' "$SLOT")" \
  "$chart_name model-gateway $chart_name model-gateway"
is "slot 81a installs the controller part, slot 81 the gateway part" \
  "$(yq '.crdsAndController' "$TMP/v-controller.yaml") $(yq '.crdsAndController' "$V")" "true false"
is "slot 81 carries the three aliases of the contract, simulation and stub enabled, selfhosted disabled" \
  "$(yq '[.aliases[].name] | join(",")' "$V") $(yq '.backends.simulation.enabled' "$V") $(yq '.backends.stub.enabled' "$V") $(yq '.backends.selfhosted.enabled' "$V")" \
  "agent-default,agent-fast,conformance-echo true true false"

echo "[bp-model-gateway] R12: the ServiceMonitor only where its kind is served"
is "no ServiceMonitor without the kind" "$(count "$G" ServiceMonitor)" "0"
render model-gateway -f "$V" --api-versions monitoring.coreos.com/v1/ServiceMonitor > "$TMP/gw-sm.yaml"
is "the ServiceMonitor scrapes the admin port of the meter's Service" \
  "$(doc "$TMP/gw-sm.yaml" ServiceMonitor model-meter | yq '.spec.selector.matchLabels["app.kubernetes.io/name"] + " " + .spec.endpoints[0].port + " " + .spec.endpoints[0].path')" \
  "model-meter admin /metrics"
is "the Service it selects has the admin port" "$(doc "$G" Service model-meter | yq '.spec.ports[0].name + " " + (.spec.ports[0].port | tostring) + " " + .spec.clusterIP')" "admin 9090 None"

echo "[bp-model-gateway] R13: every image by digest, through the Harbor proxy or from openova-io"
images="$( { yq -N '.. | select(has("image")) | .image | select(kind == "scalar")' "$TMP/ctl.yaml" "$G"; yq '.spec.image.registry + "/" + .spec.image.repository + "@" + .spec.image.digest' "$TMP/params.yaml"; } | grep -v -x null | sort -u)"
n_images=0
for img in $images; do
  n_images=$((n_images + 1))
  case "$img" in
    */proxy-*/*@sha256:*|*/openova-io/*@sha256:*) pass "image $img" ;;
    *) fail "image $img is neither by digest nor through the Harbor proxy or openova-io" ;;
  esac
done
is "the renders hold the three images: controller, proxy, meter" "$n_images" "3"

if [ "$FAIL" != 0 ]; then
  echo "FAIL: bp-model-gateway render test"
  exit 1
fi
echo "PASS: bp-model-gateway render test"
