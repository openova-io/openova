#!/usr/bin/env bash
# Render test of bp-model-gateway (AIP-140): the chart renders what README.md
# says with the values kit slots 81a and 81 give it in each region, and every
# value the chart refuses fails the render with its name. The expected values
# are read from the slot files (Flux's substitutions applied), not from a render.
#
# The two slot files are those of the kit, clusters/_template/bootstrap-kit/
# (AIP-141), which lists and places both.
#
#   R1  the kinds of each part and region; no Secret, route or node port; the
#       CRDs only in the release of 81a, objects of their kinds only in 81
#   R2  the refusals, every one of templates/_helpers.tpl (the test fails when
#       one has no case here), among them the rule of the model contract
#       section 2: an alias naming a disabled chat back end, two aliases of
#       one name, auth.issuer empty while secondary is false; the back end
#       upstream on a meter build older than it; the route's values
#   R3  one model per alias: owned_by (providerOverride) the back-end key, the
#       meter Service of that back end, the one format Completions, model
#       renamed to upstreamModel
#   R4  the credential policy: the agent token's issuer, audience and the key
#       set of catalyst-api; the virtual key (AIP-270) from the labelled
#       registry ConfigMaps, asked only when no token verified
#   R5  the identity headers of either credential and x-request-id; no
#       made-up alias; no credential reaches a meter
#   R6  the meter: replicas, spool claim, image, BACKENDS, bus, event source,
#       and its token and ClusterRole for the Organization objects (AIP-275)
#   R7  the Services: one meter Service per enabled back end, the stub, and in
#       every other region the global Service model-gateway alone
#   R8  the parameters object and the Gateway
#   R9  the timeouts
#   R10 the CiliumNetworkPolicies, and the render the DNS guard makes of them
#   R11 the controller part and the two slots: each slot waits only for
#       releases of the kit that are Ready in every region; the kit lists and
#       places both; slot 81 waits for the secrets-store driver, sets the
#       back end upstream from the parent's endpoint keys of the variables
#       document (empty and off unless set) and keeps the route off
#   R12 the ServiceMonitor only where its kind is served
#   R13 every image by digest, through the Harbor proxy or from openova-io
#   R14 the task routes (AIP-145): the back ends embedding, rerank and
#       transcription, disabled by default and enabled by the substitution
#       their slot line carries; an alias of a disabled one is skipped, not
#       refused; each served one a model of its route behind the same token
#       policy, its meter Service, its BACKENDS entry, fence rule and deadline
#   R15 the back end upstream (AIP-320), the model gateway of a parent
#       Sovereign: off by default and in slot 81 while the variables document
#       carries no parent endpoint, so nothing of it renders; switched on, it
#       renders its models, meter Service, BACKENDS entry with the credential
#       file, the CSI mount of the parent's virtual key from OpenBao (no Secret
#       object), the fence rule by DNS name on 443 and its deadline, behind the
#       same token policy
#   R16 a child that holds no sign-in (AIP-321): slot 81 with the parent's
#       endpoint keys set serves its simulation aliases from the parent under
#       their own names; the Job that writes the parent's key into OpenBao, at
#       the path the meter mounts, as the producer openbao's values name; the
#       route that publishes the gateway to the children, off by default, and
#       the one fence rule it opens; the table of an alias's back end against
#       upstream and simulation
#   R17 the traces (AIP-280): the policy model-tracing on the Gateway sends the
#       trace of every request over OTLP gRPC to tracing.url, the collector kit
#       slot 20 installs, sampling the requests that carry no traceparent; it
#       is in the primary region's render alone and follows an edited url
#
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>` under the yq of
# the release (v4.44.3); only plain selections and index access are used.
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
REPO="$(cd "$CHART_DIR/../../.." && pwd)"
# The kit the slots join: R11 reads every HelmRelease of it.
KIT_DIR="$REPO/clusters/_template/bootstrap-kit"
SLOT="$KIT_DIR/81-bp-model-gateway.yaml"
SLOT_A="$KIT_DIR/81a-bp-model-gateway-controller.yaml"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
FAIL=0
fail() { echo "  FAIL  $1"; FAIL=1; }
pass() { echo "  ok    $1"; }
die() { echo "FAIL: $1" >&2; exit 1; }
# is <what> <got> <want>
is() { if [ "$2" = "$3" ]; then pass "$1"; else fail "$1: got '$2', want '$3'"; fi; }
[ -f "$SLOT" ] && [ -f "$SLOT_A" ] || die "the slot files $SLOT and $SLOT_A must exist"
[ -f "$KIT_DIR/kustomization.yaml" ] || die "the kit $KIT_DIR must exist"

# The chart needs its dependencies built; a lock this build wrote is removed
# again, so the chart is left as found.
if ! ls "$CHART_DIR"/charts/*.tgz >/dev/null 2>&1; then
  had_lock=0; [ ! -e "$CHART_DIR/Chart.lock" ] || had_lock=1
  helm dependency build "$CHART_DIR" >/dev/null
  [ "$had_lock" = 1 ] || rm -f "$CHART_DIR/Chart.lock"
fi

FQDN=t1.example.org
REGION=region-a
# slot_values <slot file> <secondary> [<MODEL_PLANE_EMBEDDINGS> [<MODEL_PLANE_TRANSCRIPTION>
#   [<ORIGIN_PARENT_MODEL_URL> [<ORIGIN_PARENT_MODEL_UPSTREAM> [<MODEL_PLANE_OFFER>]]]]]:
# the values of the slot's HelmRelease as Flux substitutes them in a region
# (SECONDARY_HR_SUSPEND, SOVEREIGN_FQDN, SOVEREIGN_REGION_KEY, the kit keys
# of slot 42, which switches the task back ends embedding and rerank, and of
# slot 85, which switches transcription, the parent's model endpoint of the
# variables document, which switches the back end upstream, and the offer to the
# own children, which switches the route publish; each key unset by
# default so that its default, false or empty, applies). A variable this test
# does not set fails it.
slot_values() {
  local e="${3:-}" t="${4:-}" u="${5:-}" up="${6:-}" o="${7:-}"
  yq ea 'select(.kind == "HelmRelease") | .spec.values' "$1" \
    | sed -e "s|\${SECONDARY_HR_SUSPEND:=false}|$2|g" -e "s|\${SOVEREIGN_FQDN}|$FQDN|g" \
          -e "s|\${SOVEREIGN_REGION_KEY:-}|$REGION|g" -e "s|\${MODEL_PLANE_EMBEDDINGS:=false}|${e:-false}|g" \
          -e "s|\${MODEL_PLANE_TRANSCRIPTION:=false}|${t:-false}|g" \
          -e "s|\${ORIGIN_PARENT_MODEL_URL:=}|$u|g" -e "s|\${ORIGIN_PARENT_MODEL_UPSTREAM:=false}|${up:-false}|g" \
          -e "s|\${MODEL_PLANE_OFFER:=false}|${o:-false}|g" \
          -e "s|\${OPENBAO_LISTENER_STAGE:=both-clients-plain}||g"
}
slot_values "$SLOT" false > "$TMP/v-primary.yaml"
slot_values "$SLOT" true > "$TMP/v-secondary.yaml"
slot_values "$SLOT_A" false > "$TMP/v-controller.yaml"
for f in "$TMP"/v-*.yaml; do
  ! grep -q '\${' "$f" || die "$(basename "$f") holds a substitution this test does not set: $(grep '\${' "$f")"
  [ -s "$f" ] || die "$(basename "$f") is empty: the slot has no HelmRelease values"
done
V="$TMP/v-primary.yaml"

# The release's own objects: function-test-render.sh holds the hooks of the function test.
render() { helm template "$1" "$CHART_DIR" --namespace model-gateway --skip-tests "${@:2}"; }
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
# Every refusal seen is kept in refusals.err, where R2 looks up each refusal of _helpers.tpl.
: > "$TMP/refusals.err"
refuses() {
  local want=$1 values=$2
  shift 2
  if render model-gateway -f "$values" "$@" > "$TMP/refused.yaml" 2> "$TMP/refused.err"; then
    fail "the render passed (want a refusal naming: $want)"
  elif grep -q -F -- "$want" "$TMP/refused.err"; then
    pass "refused: $want"
    cat "$TMP/refused.err" >> "$TMP/refusals.err"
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
is "slot 81 in the primary region renders the gateway, the meter with its read of the Organization objects, and the stub" "$(kinds "$G")" \
  "AgentgatewayModel AgentgatewayModel AgentgatewayModel AgentgatewayModel AgentgatewayModel AgentgatewayModel AgentgatewayModel AgentgatewayParameters AgentgatewayPolicy AgentgatewayPolicy AgentgatewayPolicy AgentgatewayPolicy AgentgatewayPolicy AgentgatewayPolicy CiliumNetworkPolicy CiliumNetworkPolicy CiliumNetworkPolicy ClusterRole ClusterRoleBinding Deployment Gateway SecretProviderClass Service Service Service Service ServiceAccount StatefulSet "
is "slot 81 in every other region renders the Service model-gateway alone" "$(yq -N '.kind + "/" + .metadata.name' "$TMP/sec.yaml" | grep -v -x null | tr '\n' ' ')" "Service/model-gateway "
is "the default values render the part of slot 81a" "$(kinds "$TMP/default.yaml")" "$(kinds "$TMP/ctl.yaml")"
exposed=0
for f in "$TMP/ctl.yaml" "$G" "$TMP/sec.yaml"; do
  if grep -q -x -E 'kind: (Secret|Ingress|HTTPRoute|GRPCRoute)' "$f"; then fail "$(basename "$f") renders a Secret or a route"; exposed=1; fi
  if grep -q -E '^ *nodePort:' "$f"; then fail "$(basename "$f") renders a node port"; exposed=1; fi
  is "every Service of $(basename "$f") is ClusterIP" "$(doc "$f" Service | yq -N '.spec.type' | sort -u | tr '\n' ' ')" "ClusterIP "
done
[ "$exposed" = 1 ] || pass "no render holds a Secret object, a route or a node port"
is "the CRDs are in no render of slot 81" "$(count "$G" CustomResourceDefinition) $(count "$TMP/sec.yaml" CustomResourceDefinition)" "0 0"
is "no object of an agentgateway kind is in the render of slot 81a" "$(yq -N '.apiVersion' "$TMP/ctl.yaml" | grep -c '^agentgateway.dev/' || true)" "0"
is "the CRDs of slot 81a are the four of agentgateway, among them the three kinds slot 81 uses" \
  "$(doc "$TMP/ctl.yaml" CustomResourceDefinition | yq -N '.spec.names.kind' | sort | tr '\n' ' ')" \
  "AgentgatewayBackend AgentgatewayModel AgentgatewayParameters AgentgatewayPolicy "

echo "[bp-model-gateway] R2: the refusals"
# Every image by digest: the two digests the gateway part reads.
refuses "meter.image.digest must be sha256:<64 hex digits>, not \"sha256:abc\"" "$(edited '.meter.image.digest = "sha256:abc"')"
refuses "meter.image.digest must be sha256:<64 hex digits>, not \"\"" "$(edited '.meter.image.digest = ""')"
refuses "proxy.image.digest must be sha256:<64 hex digits>, not \"v1.7.0\"" "$(edited '.proxy.image.digest = "v1.7.0"')"
refuses "meter.image.repository is required" "$(edited '.meter.image.repository = ""')"
refuses "names the disabled back end selfhosted" "$(edited '.aliases[2].backend = "selfhosted"')"
refuses "two aliases are named agent-default" "$(edited '.aliases[1].name = "agent-default"')"
refuses "auth.issuer is required when secondary is false" "$(edited '.auth.issuer = ""')"
if render model-gateway -f "$(edited '.auth.issuer = "" | .secondary = true')" > /dev/null 2> "$TMP/sec-noissuer.err"; then
  pass "an empty auth.issuer renders in every other region (the rule binds the primary region)"
else
  fail "an empty auth.issuer is refused while secondary is true: $(cat "$TMP/sec-noissuer.err")"
fi
refuses "meter.eventSource must be model-gateway/<sovereign-fqdn>/<region-id>" "$(edited ".meter.eventSource = \"model-gateway/$FQDN/\"")"
refuses "backends.other: the keys of backends are simulation, selfhosted, stub, upstream, embedding, rerank and transcription" "$(edited '.backends.other = {"url": "http://x.y.svc.cluster.local:1", "enabled": false}')"
refuses "aliases[agent-default].firstByteTimeoutSeconds must be a whole number from 10 to 1800" "$(edited '.aliases[0].firstByteTimeoutSeconds = 5')"
refuses "aliases[agent-fast].requestTimeoutSeconds must be a whole number from 30 to 3600" "$(edited '.aliases[1].requestTimeoutSeconds = 3601')"
refuses "aliases: the name \"Agent\" does not match" "$(edited '.aliases[0].name = "Agent"')"
refuses "aliases[agent-default].tier is not a field of an alias" "$(edited '.aliases[0].tier = "x"')"
refuses "auth.audience is the constant model-gateway" "$(edited '.auth.audience = "other"')"
refuses "meter.replicas must be a whole number from 1 to 5" "$(edited '.meter.replicas = 6')"
refuses "secondary must be true or false" "$(edited '.secondary = "maybe"')"
refuses "crdsAndController must be true or false" "$(edited '.crdsAndController = "maybe"')"
refuses "auth.issuer must be https://<host>, not \"http://console.$FQDN\"" "$(edited ".auth.issuer = \"http://console.$FQDN\"")"
refuses "auth.jwksURL must be http://<service>.<namespace>.svc.cluster.local:<port>/<path>, not \"https://catalyst-api/jwks\"" "$(edited '.auth.jwksURL = "https://catalyst-api/jwks"')"
refuses "backends must map simulation, selfhosted, stub, upstream, embedding, rerank and transcription to a back end" "$(edited '.backends = null')"
refuses "backends must map simulation, selfhosted, stub, upstream, embedding, rerank and transcription to a back end" "$(edited '.backends.stub = null')"
refuses "backends must map simulation, selfhosted, stub, upstream, embedding, rerank and transcription to a back end" "$(edited '.backends.rerank = null')"
refuses "backends.stub must be {url, enabled}" "$(edited '.backends.stub = "model-stub"')"
refuses "backends.stub.port is not a field of a back end (url, enabled)" "$(edited '.backends.stub.port = 8081')"
refuses "backends.simulation.enabled must be true or false" "$(edited '.backends.simulation.enabled = "maybe"')"
refuses "backends.simulation.url must be http://<service>.<namespace>.svc.cluster.local:<port>, not \"http://axon:3000\"" "$(edited '.backends.simulation.url = "http://axon:3000"')"
refuses "backends.stub.url must be http://model-stub.<namespace>.svc.cluster.local:8081, the Service and port of the stub this chart renders, not \"http://model-stub.model-gateway.svc.cluster.local:9000\"" "$(edited '.backends.stub.url = "http://model-stub.model-gateway.svc.cluster.local:9000"')"
refuses "aliases must list 1 to 16 aliases" "$(edited '.aliases = []')"
refuses "aliases must list 1 to 16 aliases" "$(edited '.aliases = .aliases + .aliases + .aliases + .aliases + .aliases + .aliases')"
refuses "aliases: every entry must be {name, backend, upstreamModel, firstByteTimeoutSeconds, requestTimeoutSeconds}" "$(edited '.aliases[0] = "agent-default"')"
refuses "aliases: the name \"agent-\" does not match" "$(edited '.aliases[0].name = "agent-"')"
refuses "aliases[agent-default].backend \"other\" is not a back end (simulation, selfhosted, stub, upstream, embedding, rerank, transcription)" "$(edited '.aliases[0].backend = "other"')"
# A quote character in upstreamModel would end the quoted CEL string of models.yaml: refused by name.
refuses "aliases[agent-default].upstreamModel must be a model name of ^[A-Za-z0-9][-A-Za-z0-9._:/@+]{0,127}\$ (no quote, backslash or space), not \"sim'default\"" "$(edited ".aliases[0].upstreamModel = \"sim'default\"")"
refuses "aliases[agent-fast].upstreamModel must be a model name" "$(edited '.aliases[1].upstreamModel = "sim\"fast"')"
refuses "aliases[agent-fast].upstreamModel must be a model name" "$(edited '.aliases[1].upstreamModel = "sim\\fast"')"
refuses "aliases[conformance-echo].upstreamModel must be a model name" "$(edited '.aliases[2].upstreamModel = ""')"
refuses "meter.spoolSize must be a quantity in Mi or Gi, not \"1G\"" "$(edited '.meter.spoolSize = "1G"')"
refuses "meter.natsURL must be nats://<service>.<namespace>.svc.cluster.local:<port>, not \"nats://nats:4222\"" "$(edited '.meter.natsURL = "nats://nats:4222"')"
refuses "imagePullSecrets must name at least one pull secret" "$(edited '.imagePullSecrets = []')"
refuses "fluxRelease.name and fluxRelease.namespace name the HelmRelease of slot 81" "$(edited '.fluxRelease.name = ""')"
# The back end upstream (AIP-320): a chat back end, off by default, so an alias of it is refused
# until a value switches it on; its url is the https host of the parent's gateway, nothing else.
refuses "aliases[agent-default] names the disabled back end upstream" "$(edited '.aliases[0].backend = "upstream"')"
refuses "backends.upstream.url is required when backends.upstream.enabled is true: https://<host> of the parent's model gateway" "$(edited '.backends.upstream.enabled = true')"
refuses "backends.upstream.url must be https://<host> of the parent's model gateway, with no port or path, not \"http://models.parent.example.org\"" "$(edited '.backends.upstream.url = "http://models.parent.example.org"')"
refuses "backends.upstream.url must be https://<host> of the parent's model gateway, with no port or path, not \"https://models.parent.example.org:8443\"" "$(edited '.backends.upstream = {"url": "https://models.parent.example.org:8443", "enabled": true}')"
refuses "backends.upstream.url must be https://<host> of the parent's model gateway, with no port or path, not \"https://models.parent.example.org/v1\"" "$(edited '.backends.upstream = {"url": "https://models.parent.example.org/v1", "enabled": true}')"
refuses "openbao.address must be http(s)://<service>.<namespace>.svc.cluster.local:<port> when backends.upstream.enabled is true, not \"https://openbao:8200\"" "$(edited '.backends.upstream = {"url": "https://models.parent.example.org", "enabled": true} | .openbao.address = "https://openbao:8200"')"
# A meter built before the back end upstream and its subcommand upstream-key (AIP-321) cannot
# serve it: upstream on a digest of that list is refused. The digest is named here, not read
# from values.yaml, so the case holds after CI writes a later build there.
OLDDIGEST=sha256:23698cf723447ff5b147b7e0d2c5ec7036327e8ac212b1895df2c42f55142662
refuses "meter.image.digest $OLDDIGEST is a build of the meter older than its back end upstream and its subcommand upstream-key; backends.upstream.enabled needs a later build" \
  "$(edited ".backends.upstream = {\"url\": \"https://models.parent.example.org\", \"enabled\": true} | .meter.image.digest = \"$OLDDIGEST\"")"
refuses "meter.image.digest sha256:307fffedd7294853189cca48dfca40f3d4c5dcf54fd2245533e1b0713936ae60 is a build of the meter older" \
  "$(edited '.backends.upstream = {"url": "https://models.parent.example.org", "enabled": true} | .meter.image.digest = "sha256:307fffedd7294853189cca48dfca40f3d4c5dcf54fd2245533e1b0713936ae60"')"
# The route that publishes the gateway to this Sovereign's children (AIP-321).
refuses "publish.enabled must be true or false" "$(edited '.publish.enabled = "true" | .publish.enabled style="double"')"
refuses "publish.enabled must be true or false" "$(edited '.publish.enabled = 1')"
refuses "publish.enabled must be true or false" "$(edited '.publish = null')"
refuses "publish.enabled must be true or false" "$(edited '.publish = "models.t1.example.org"')"
refuses "publish.hostname must be the host name the shared Gateway serves the model gateway at to this Sovereign's children, models.<sovereign-fqdn>, when publish.enabled is true, not \"\"" "$(edited '.publish = {"enabled": true, "hostname": ""}')"
refuses "publish.hostname must be the host name the shared Gateway serves the model gateway at to this Sovereign's children, models.<sovereign-fqdn>, when publish.enabled is true, not \"Models.t1.example.org\"" "$(edited '.publish.enabled = true | .publish.hostname = "Models.t1.example.org"')"
refuses "publish.hostname must be the host name the shared Gateway serves the model gateway at to this Sovereign's children, models.<sovereign-fqdn>, when publish.enabled is true, not \"*.t1.example.org\"" "$(edited '.publish.enabled = true | .publish.hostname = "*.t1.example.org"')"
refuses "publish.hostname must be the host name the shared Gateway serves the model gateway at to this Sovereign's children, models.<sovereign-fqdn>, when publish.enabled is true, not \"models\"" "$(edited '.publish.enabled = true | .publish.hostname = "models"')"
# The traces (AIP-280): tracing.url is the gRPC address of the cluster's collector, host and port only.
TR="tracing.url must be http://<service>.<namespace>.svc.cluster.local:<port> of the cluster's OpenTelemetry collector, with no path, not"
refuses "$TR \"https://otel.obs.svc.cluster.local:4317\"" "$(edited '.tracing.url = "https://otel.obs.svc.cluster.local:4317"')"
refuses "$TR \"http://otel.obs.svc:4317\"" "$(edited '.tracing.url = "http://otel.obs.svc:4317"')"
refuses "$TR \"http://otel.obs.svc.cluster.local:4318/v1/traces\"" "$(edited '.tracing.url = "http://otel.obs.svc.cluster.local:4318/v1/traces"')"
refuses "$TR \"http://otel.obs.svc.cluster.local\"" "$(edited '.tracing.url = "http://otel.obs.svc.cluster.local"')"
refuses "$TR \"http://otel.obs.svc.cluster.local:0\"" "$(edited '.tracing.url = "http://otel.obs.svc.cluster.local:0"')"
refuses "$TR \"http://otel.obs.svc.cluster.local:65536\"" "$(edited '.tracing.url = "http://otel.obs.svc.cluster.local:65536"')"
refuses "$TR \"\"" "$(edited '.tracing.url = ""')"
refuses "$TR \"\"" "$(edited '.tracing = null')"
refuses "$TR \"\"" "$(edited '.tracing = "otel"')"
is "tracing.url on port 65535 renders, and model-tracing sends to it" \
  "$(render model-gateway -f "$(edited '.tracing.url = "http://otel.obs.svc.cluster.local:65535"')" | yq -N 'select(.kind == "AgentgatewayPolicy" and .metadata.name == "model-tracing") | .spec.frontend.tracing.url')" \
  "http://otel.obs.svc.cluster.local:65535"
# Every refusal of _helpers.tpl has a case above: the longest literal part of its message is in a refusal seen.
sed -n -e 's/^.*{{- fail (printf "\([^"]*\)".*$/\1/p' -e 's/^.*{{- fail "\([^"]*\)".*$/\1/p' "$CHART_DIR/templates/_helpers.tpl" > "$TMP/formats.txt"
is "every refusal of _helpers.tpl is read as one message" "$(wc -l < "$TMP/formats.txt" | tr -d ' ')" "$(grep -c -F '{{- fail ' "$CHART_DIR/templates/_helpers.tpl")"
awk -F '%[sqd]' '{ best = ""; for (i = 1; i <= NF; i++) if (length($i) > length(best)) best = $i; print best }' "$TMP/formats.txt" > "$TMP/parts.txt"
untested=0
while IFS= read -r part; do
  if ! grep -q -F -- "$part" "$TMP/refusals.err"; then fail "the refusal of _helpers.tpl with '$part' has no case in R2"; untested=1; fi
done < "$TMP/parts.txt"
[ "$untested" = 1 ] || pass "each of the $(wc -l < "$TMP/formats.txt" | tr -d ' ') refusals of _helpers.tpl has a case in R2"

echo "[bp-model-gateway] R3: one model per alias"
# The chat aliases of the slot. Its task aliases (embed-default, rerank-default) are skipped in
# this render, whose kit key of slot 42 is unset; R14 holds them.
chat='[.aliases[] | select(.backend != "embedding" and .backend != "rerank" and .backend != "transcription")]'
n_alias="$(yq "$chat | length" "$V")"
is "one model per chat alias of the slot, none for a task alias whose back end is off" "$(count "$G" AgentgatewayModel)" "$n_alias"
i=0
while [ "$i" -lt "$n_alias" ]; do
  name="$(yq "$chat | .[$i].name" "$V")"
  backend="$(yq "$chat | .[$i].backend" "$V")"
  upstream="$(yq "$chat | .[$i].upstreamModel" "$V")"
  doc "$G" AgentgatewayModel "$name" > "$TMP/model.yaml"
  is "model $name: owned_by is its back end, through the meter Service of it on 8080, one format Completions (no Anthropic Messages)" \
    "$(yq '.spec.provider + " " + .spec.custom.providerOverride + " " + .spec.custom.backendRef.name + " " + (.spec.custom.backendRef.port | tostring) + " " + (.spec.custom.formats | length | tostring) + " " + .spec.custom.formats[0].type' "$TMP/model.yaml")" \
    "Custom $backend meter-$backend 8080 1 Completions"
  is "model $name: model is renamed to $upstream by a final transformation" \
    "$(yq '.spec.policies.finalTransformations[0].field + " " + .spec.policies.finalTransformations[0].expression + " " + (.spec.policies | has("transformations") | tostring)' "$TMP/model.yaml")" \
    "model \"$upstream\" false"
  is "model $name hangs on the listener llm of Gateway model-gateway" \
    "$(yq '.spec.parentRefs[0].name + " " + .spec.parentRefs[0].sectionName' "$TMP/model.yaml")" "model-gateway llm"
  i=$((i + 1))
done

echo "[bp-model-gateway] R4: the credential policy"
doc "$G" AgentgatewayPolicy model-auth > "$TMP/auth.yaml"
jw=".spec.traffic.jwtAuthentication"
# Permissive: a token that does not verify leaves jwt null, and the key policy below then refuses
# the request, so no request passes without one valid credential.
is "agent tokens of this Sovereign's issuer, with the audience model-gateway; one that does not verify goes on to the key" \
  "$(yq "$jw.mode + \" \" + $jw.providers[0].issuer + \" \" + $jw.providers[0].audiences[0] + \" \" + ($jw.providers | length | tostring) + \" \" + ($jw | has(\"location\") | tostring)" "$TMP/auth.yaml")" \
  "Permissive https://console.$FQDN model-gateway 1 false"
is "the key set of catalyst-api, through a reference to its Service" \
  "$(yq "$jw.providers[0].jwks.remote.backendRef.kind + \" \" + $jw.providers[0].jwks.remote.backendRef.name + \" \" + $jw.providers[0].jwks.remote.backendRef.namespace + \" \" + ($jw.providers[0].jwks.remote.backendRef.port | tostring) + \" \" + $jw.providers[0].jwks.remote.jwksPath" "$TMP/auth.yaml")" \
  "Service catalyst-api catalyst-system 8080 api/v1/auth/signers.jwks"
is "the policy holds the listener llm and rewrites Host to the meter Service" \
  "$(yq '.spec.targetRefs[0].kind + " " + .spec.targetRefs[0].name + " " + .spec.targetRefs[0].sectionName + " " + .spec.traffic.hostRewrite.mode' "$TMP/auth.yaml")" \
  "Gateway model-gateway llm Auto"
# credential-proxy.sh proves what the proxy does with it.
is "a token that acts for a person is asked about at catalyst-api, the Service of the key set, with GET; no answer refuses" \
  "$(yq -o json -I0 '.spec.traffic.extAuth' "$TMP/auth.yaml") $(yq "$jw.preserveToken" "$TMP/auth.yaml")" \
  '{"conditional":[{"condition":"jwt != null && has(jwt.acting_person)","policy":{"url":"http://catalyst-api.catalyst-system.svc.cluster.local:8080/api/v1/org/self/agent-standing","failureMode":"FailClosed","http":{"addRequestHeaders":{":method":"\"GET\""}}}}]} true'
is "the proxy's log line carries the token's identifier" \
  "$(doc "$G" AgentgatewayPolicy model-access-log | yq -o json -I0 '.spec')" \
  '{"targetRefs":[{"group":"gateway.networking.k8s.io","kind":"Gateway","name":"model-gateway"}],"frontend":{"accessLog":{"attributes":{"add":[{"name":"tokenId","expression":"jwt.jti"}]}}}}'
ak=".spec.traffic.apiKeyAuthentication"
# The selector names the label catalyst-api gives every registry ConfigMap (internal/modelkeys);
# the gateway reads ConfigMaps of the policy's own namespace only.
is "virtual keys from the ConfigMaps labelled agentgateway.dev/apikey=true, checked when present" \
  "$(yq "$ak.mode + \" \" + ($ak.configMapSelector.matchLabels | to_entries | .[0].key) + \"=\" + $ak.configMapSelector.matchLabels[\"agentgateway.dev/apikey\"] + \" \" + ($ak.configMapSelector.matchLabels | length | tostring) + \" \" + ($ak | has(\"secretRef\") | tostring) + \" \" + ($ak | has(\"secretSelector\") | tostring)" "$TMP/auth.yaml")" \
  "Optional agentgateway.dev/apikey=true 1 false false"
# The key is asked for only when no token verified, and then it is never absent: the value after
# "Bearer " in any letter case, or "" without such a header, which is no key. Optional refuses a
# present key that is not registered with 401.
is "the key is the bearer value when jwt is null, \"\" without one, and none when a token verified" \
  "$(yq "$ak.location.expression" "$TMP/auth.yaml")" \
  'jwt == null ? (("authorization" in request.headers && request.headers["authorization"].lowerAscii().startsWith("bearer ")) ? request.headers["authorization"].substring(7) : "") : null'

echo "[bp-model-gateway] R5: the identity headers, x-request-id and no credential to a meter"
hdr() { H="$1" yq '.spec.traffic.transformation.request.set[] | select(.name == strenv(H)) | .value' "$TMP/auth.yaml"; }
is "x-openova-organization from org_id, or from the key's metadata organization" "$(hdr x-openova-organization)" "jwt == null ? apiKey.organization : jwt.org_id"
is "x-openova-principal from agent, or from the key's metadata name" "$(hdr x-openova-principal)" "jwt == null ? apiKey.name : jwt.agent"
is "x-openova-principal-kind is agent for a token, application for a key" "$(hdr x-openova-principal-kind)" "jwt == null ? 'application' : 'agent'"
# No made-up alias: a request that names no model gets an empty header, which the meter refuses
# (core/services/model-meter/meter/meter_test.go, TestEmptyIdentityHeaderGets400).
is "x-openova-alias is the model the caller named, else empty" "$(hdr x-openova-alias)" "default(llm.requestModel, '')"
rid="$(hdr x-request-id)"
case "$rid" in
  *'matches("^[A-Za-z0-9._-]{8,64}$")'*'request.headers["x-request-id"] : uuid()') pass "x-request-id keeps a valid caller value, else a new one" ;;
  *) fail "x-request-id: $rid" ;;
esac
is "the response carries the same x-request-id" \
  "$(yq '.spec.traffic.transformation.response.set[0].name + " " + .spec.traffic.transformation.response.set[0].value' "$TMP/auth.yaml")" \
  'x-request-id request.headers["x-request-id"]'
is "the request sets exactly these five headers" "$(yq '.spec.traffic.transformation.request.set | length' "$TMP/auth.yaml")" "5"
is "the Authorization header is removed, so no credential reaches a meter" \
  "$(yq '(.spec.traffic.transformation.request.remove | length | tostring) + " " + .spec.traffic.transformation.request.remove[0]' "$TMP/auth.yaml")" "1 authorization"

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
is "the meter signs in to the bus with the account model-meter, by its mounted password" \
  "$(envv NATS_USER) $(envv NATS_SIGNIN_FILE) $(yq '.spec.template.spec.volumes[] | select(.name == "bus-password") | .csi.volumeAttributes.secretProviderClass' "$TMP/sts.yaml") $(doc "$G" SecretProviderClass model-meter-bus-e1 | yq '.spec.parameters.objects' | yq '.[0].secretPath')" \
  "model-meter /var/run/secrets/openova-bus/password model-meter-bus-e1 mounted/data/nats-system/sa/nats-jetstream/for/model-gateway/model-meter/bus-model-meter/e1"
envv BACKENDS | yq -p json -o json '.' > "$TMP/backends.json"
got_backends="$(yq -p json -o yaml '. | to_entries | .[] | .key + " " + .value.backend + " " + .value.url' "$TMP/backends.json" | sort | tr '\n' ';')"
want_backends="$(yq '.backends | to_entries | .[] | select(.value.enabled == true) | "meter-" + .key + ".model-gateway.svc.cluster.local " + .key + " " + .value.url' "$V" | sort | tr '\n' ';')"
is "BACKENDS maps the Host of each enabled back end's meter Service to it" "$got_backends" "$want_backends"
is "the meter is probed on its admin port" \
  "$(yq "$c.livenessProbe.httpGet.path + \" \" + $c.livenessProbe.httpGet.port + \" \" + $c.readinessProbe.httpGet.path + \" \" + $c.readinessProbe.httpGet.port" "$TMP/sts.yaml")" \
  "/healthz admin /readyz admin"
is "the meter's root filesystem is read-only and it runs as no root" \
  "$(yq "($c.securityContext.readOnlyRootFilesystem | tostring) + \" \" + (.spec.template.spec.securityContext.runAsNonRoot | tostring)" "$TMP/sts.yaml")" "true true"
is "the meter Pods mount the token of ServiceAccount model-meter, the stub Pods do not" \
  "$(yq '.spec.template.spec.serviceAccountName + " " + (.spec.template.spec.automountServiceAccountToken | tostring)' "$TMP/sts.yaml") $(doc "$G" Deployment model-stub | yq '.spec.template.spec.automountServiceAccountToken')" \
  "model-meter true false"
is "ServiceAccount model-meter may list and watch the Organization objects and nothing else (AIP-275)" \
  "$(doc "$G" ClusterRoleBinding model-meter-organizations | yq '.roleRef.kind + "/" + .roleRef.name + " " + (.subjects | length | tostring) + " " + .subjects[0].kind + "/" + .subjects[0].namespace + "/" + .subjects[0].name') $(doc "$G" ClusterRole model-meter-organizations | yq '(.rules | length | tostring) + " " + (.rules[0].apiGroups | join(",")) + " " + (.rules[0].resources | join(",")) + " " + (.rules[0].verbs | join(","))')" \
  "ClusterRole/model-meter-organizations 1 ServiceAccount/model-gateway/model-meter 1 orgs.openova.io organizations list,watch"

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
is "one value each for the whole gateway: until the headers the largest first-byte time-out of all aliases, between frames the largest request time-out" \
  "$(doc "$G" AgentgatewayPolicy model-timeouts | yq '.spec.targetRefs[0].kind + "/" + .spec.targetRefs[0].name + " " + (.spec.targetRefs[0] | has("sectionName") | tostring) + " " + (.spec.targetRefs | length | tostring) + " " + .spec.traffic.timeouts.request + " " + .spec.traffic.timeouts.responseIdle')" \
  "Gateway/model-gateway false 1 $(yq '.aliases[].firstByteTimeoutSeconds' "$V" | maxof)s $(yq '.aliases[].requestTimeoutSeconds' "$V" | maxof)s"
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
got_egress="$(yq '.spec.egress[] | select(has("toEndpoints")) | .toEndpoints[0].matchLabels["k8s:io.kubernetes.pod.namespace"] + ":" + .toPorts[0].ports[0].port' "$TMP/cnp-meter.yaml" | sort | tr '\n' ' ')"
want_egress="$( { echo "kube-system:53"; yq '.backends | to_entries | .[] | select(.value.enabled == true) | .value.url' "$V" | sed -E 's|^http://[^.]+\.([^.]+)\.svc\.cluster\.local:([0-9]+)$|\1:\2|'; yq '.meter.natsURL' "$V" | sed -E 's|^nats://[^.]+\.([^.]+)\.svc\.cluster\.local:([0-9]+)$|\1:\2|'; } | sort | tr '\n' ' ')"
is "the meter dials by Pod DNS, the namespace and port of each enabled back end, and the bus, nothing else" "$got_egress" "$want_egress"
is "beside them the meter dials the Kubernetes API alone, on 443 and 6443, where it watches the Organization objects" \
  "$(yq '[.spec.egress[] | select(has("toEndpoints") | not)] | (length | tostring) + " " + (.[0].toEntities | join(",")) + " " + (.[0].toPorts[0].ports | map(.port) | join(","))' "$TMP/cnp-meter.yaml")" \
  "1 kube-apiserver 443,6443"
is "the stub: port 8081 from the meter Pods only" \
  "$(doc "$G" CiliumNetworkPolicy model-stub | yq '.spec.endpointSelector.matchLabels["app.kubernetes.io/name"] + " " + .spec.ingress[0].fromEndpoints[0].matchLabels["app.kubernetes.io/name"] + ":" + .spec.ingress[0].toPorts[0].ports[0].port + " " + (.spec.ingress | length | tostring)')" \
  "model-stub model-meter:8081 1"
# The DNS guard (scripts/check-netpol-egress-completeness.py) renders the chart with three values over
# the defaults, the `set` of its entry in scripts/netpol-render-inputs.json; with them the chart renders
# what slot 81 gives the primary region.
inputs="$REPO/scripts/netpol-render-inputs.json"
is "the DNS guard renders this chart with crdsAndController, auth.issuer and meter.eventSource" \
  "$(yq -p json -o yaml -N '.["platform/model-gateway/chart"].set | join(" ")' "$inputs" || true)" \
  "crdsAndController=false auth.issuer=https://console.t99.omani.works meter.eventSource=model-gateway/t99.omani.works/rtz-a"
render model-gateway --set crdsAndController=false --set "auth.issuer=https://console.$FQDN" \
  --set "meter.eventSource=model-gateway/$FQDN/$REGION" > "$TMP/gw-guard.yaml"
if cmp -s "$G" "$TMP/gw-guard.yaml"; then
  pass "with those three values the chart renders the policies of slot 81 in the primary region, and all else of it"
else
  fail "the three values of the DNS guard do not render what slot 81 renders: $(diff "$G" "$TMP/gw-guard.yaml" | sed -n '1,5p')"
fi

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
# Each slot is installed in every region, so it may wait only for releases that are Ready in every
# region: none the kit suspends anywhere (suspend set, SECONDARY_HR_SUSPEND among the values: such a
# release is never Ready where it is suspended), and none the kit does not hold; directly or through
# another release. One form is let through: a dependency whose readyExpr is exactly SUSPENDED_OR_READY,
# which passes where the kit suspends the release and asks for Ready of its current generation where it
# does not. The storage driver that the provider pack names (STORAGE_DRIVER_RELEASE) is no release of
# the kit; tests/e2e/bootstrap-kit/storage_places_sov642_test.go judges it in every pack.
# releases <files...>: one line per HelmRelease, "<name> <suspended> <dependency,...>".
SUSPENDED_OR_READY="(has(dep.spec.suspend) && dep.spec.suspend) || (has(dep.status.observedGeneration) && dep.status.observedGeneration == dep.metadata.generation && has(dep.status.conditions) && dep.status.conditions.exists(c, c.type == 'Ready' && c.status == 'True'))"
releases() {
  E="$SUSPENDED_OR_READY" yq -N 'select(.kind == "HelmRelease") | .metadata.name + " " + ((.spec.suspend // false) != false | tostring) + " " + ([.spec.dependsOn[] | select((.readyExpr // "") != strenv(E)) | .name | select(test("^\\$\\{STORAGE_DRIVER_RELEASE:=") | not)] | join(","))' "$@" | sort -u
}
# unready <release> <releases file>: every release it waits for that is not Ready in every region, with the reason.
unready() {
  local seen=" " queue d row
  queue="$(awk -v n="$1" '$1 == n { gsub(",", " ", $3); print $3 }' "$2")"
  while [ -n "$(echo $queue)" ]; do
    queue="$(echo $queue)"
    d="${queue%% *}"
    [ "$d" = "$queue" ] && queue="" || queue="${queue#* }"
    case "$seen" in *" $d "*) continue ;; esac
    seen="$seen$d "
    row="$(awk -v n="$d" '$1 == n' "$2")"
    if [ -z "$row" ]; then echo "$d (not a HelmRelease of the kit)"; continue; fi
    [ "$(echo "$row" | awk '{ print $2 }')" != true ] || echo "$d (suspended in some region)"
    queue="$queue $(echo "$row" | awk '{ gsub(",", " ", $3); print $3 }')"
  done
}
releases "$KIT_DIR"/*.yaml > "$TMP/releases.txt"
is "the kit names its releases suspended in some region, bp-catalyst-platform among them" \
  "$(awk '$1 == "bp-catalyst-platform" { print $2 }' "$TMP/releases.txt")" "true"
for s in "$SLOT" "$SLOT_A"; do
  name="$(yq ea 'select(.kind == "HelmRelease") | .metadata.name' "$s")"
  is "$name waits only for releases of the kit that are Ready in every region" "$(unready "$name" "$TMP/releases.txt" | tr '\n' ';')" ""
done
# The check sees the trap of 13d-bp-openova-mcp.yaml: slot 81 waiting for bp-catalyst-platform by
# Flux's own check, without the expression.
yq 'del(select(.kind == "HelmRelease") | .spec.dependsOn[] | select(.name == "bp-catalyst-platform") | .readyExpr)' "$SLOT" > "$TMP/slot-trap.yaml"
kit_trap=()
for f in "$KIT_DIR"/*.yaml; do [ "$f" = "$SLOT" ] || kit_trap+=("$f"); done
releases "${kit_trap[@]}" "$TMP/slot-trap.yaml" > "$TMP/releases-trap.txt"
is "a slot 81 that waits for bp-catalyst-platform by a plain dependency is refused" \
  "$(unready bp-model-gateway "$TMP/releases-trap.txt" | grep -c -x -F 'bp-catalyst-platform (suspended in some region)' || true)" "1"
chart_name="$(yq '.name' "$CHART_DIR/Chart.yaml")"
is "both slots install this chart, into model-gateway" \
  "$(yq ea 'select(.kind == "HelmRelease") | .spec.chart.spec.chart + " " + .spec.targetNamespace' "$SLOT_A") $(yq ea 'select(.kind == "HelmRelease") | .spec.chart.spec.chart + " " + .spec.targetNamespace' "$SLOT")" \
  "$chart_name model-gateway $chart_name model-gateway"
is "slot 81a installs the controller part, slot 81 the gateway part" \
  "$(yq '.crdsAndController' "$TMP/v-controller.yaml") $(yq '.crdsAndController' "$V")" "true false"
is "slot 81 carries the three aliases of the contract, the two task aliases of slot 42, the one of slot 85 and the four named models, simulation and stub enabled, selfhosted disabled" \
  "$(yq '[.aliases[].name] | join(",")' "$V") $(yq '.backends.simulation.enabled' "$V") $(yq '.backends.stub.enabled' "$V") $(yq '.backends.selfhosted.enabled' "$V")" \
  "agent-default,agent-fast,conformance-echo,embed-default,rerank-default,transcribe-default,opus,fable,sonnet,haiku true true false"
is "the kit lists both slots" \
  "$(yq '.resources[]' "$KIT_DIR/kustomization.yaml" | grep -x -E '81a?-bp-model-gateway(-controller)?\.yaml' | LC_ALL=C sort | tr '\n' ' ' || true)" \
  "81-bp-model-gateway.yaml 81a-bp-model-gateway-controller.yaml "
is "the placement puts both on the host, into namespace model-gateway" \
  "$(yq '.spec.slots[] | select(.file == "81-bp-model-gateway.yaml" or .file == "81a-bp-model-gateway-controller.yaml") | .hr + " " + .vcluster + " " + .namespace' "$KIT_DIR/placement.yaml" | LC_ALL=C sort | tr '\n' ';')" \
  "bp-model-gateway host model-gateway;bp-model-gateway-controller host model-gateway;"
is "slot 81 waits for the secrets-store driver (slot 15b), which mounts the key of the back end upstream" \
  "$(yq ea 'select(.kind == "HelmRelease") | .spec.dependsOn[] | select(.name == "bp-secrets-store-csi") | .namespace' "$SLOT")" "flux-system"
is "slot 81 sets the back end upstream from the parent's endpoint of the variables document, empty and off unless set" \
  "$(yq ea 'select(.kind == "HelmRelease") | .spec.values.backends.upstream | .url + " " + (.enabled | tostring)' "$SLOT")" \
  '${ORIGIN_PARENT_MODEL_URL:=} ${ORIGIN_PARENT_MODEL_UPSTREAM:=false}'
is "slot 81 with those keys unset: upstream empty and off" \
  "$(yq '"[" + .backends.upstream.url + "] " + (.backends.upstream.enabled | tostring)' "$V")" "[] false"
is "slot 81 keeps the route that publishes the gateway to the children off, on the host models.<sovereign-fqdn>" \
  "$(yq '(.publish.enabled | tostring) + " " + .publish.hostname' "$V")" "false models.$FQDN"
is "slot 81 with MODEL_PLANE_OFFER true (ADR-0055): the route is on, as a boolean the chart accepts, on the same host" \
  "$(slot_values "$SLOT" false "" "" "" "" true | yq '(.publish.enabled | tag) + " " + (.publish.enabled | tostring) + " " + .publish.hostname' -)" "!!bool true models.$FQDN"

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

echo "[bp-model-gateway] R14: the task routes and their back ends"
is "the task back ends embedding, rerank and transcription are disabled by default" \
  "$(yq '(.backends.embedding.enabled | tostring) + " " + (.backends.rerank.enabled | tostring) + " " + (.backends.transcription.enabled | tostring)' "$CHART_DIR/values.yaml")" \
  "false false false"
# The back ends embedding and rerank with the aliases embed-default and rerank-default (PRD-208),
# and the back end transcription with the alias transcribe-default (PRD-306), are the slot's own
# lines, switched by the kit keys MODEL_PLANE_EMBEDDINGS of slot 42 and MODEL_PLANE_TRANSCRIPTION
# of slot 85.
is "slot 81: the back end transcription is the Service of slot 85, off unless its kit key is true" \
  "$(yq '.backends.transcription.url + " " + (.backends.transcription.enabled | tostring)' "$V")" \
  "http://speech-bp-speech.model-serving.svc.cluster.local:8000 false"
is "slot 81: the alias transcribe-default asks the back end transcription for the servedName of slot 85" \
  "$(yq '.aliases[] | select(.name == "transcribe-default") | .backend + " " + .upstreamModel' "$V")" \
  "transcription whisper-large-v3-turbo"
# task_values <case> [<MODEL_PLANE_EMBEDDINGS> [<MODEL_PLANE_TRANSCRIPTION>]]: the slot's values in
# the primary region (v-tasks-<case>.yaml), as Flux substitutes them; a key not given is unset, so
# its default false applies. This test raises transcribe-default's time-outs above every alias of
# the slot, so an alias that is skipped but still counted shows in the time-outs of the gateway.
task_values() {
  slot_values "$SLOT" false "${2:-}" "${3:-}" \
    | yq '(.aliases[] | select(.name == "transcribe-default")) |= (.firstByteTimeoutSeconds = 1800 | .requestTimeoutSeconds = 3600)' - \
    > "$TMP/v-tasks-$1.yaml"
  ! grep -q '\${' "$TMP/v-tasks-$1.yaml" || die "the values of case $1 hold a substitution this test does not set"
}
task_values off
task_values on true true
task_values mixed true
for c in off on mixed; do
  if render model-gateway -f "$TMP/v-tasks-$c.yaml" > "$TMP/task-$c.yaml" 2> "$TMP/task-$c.err"; then
    pass "task back ends $c: the render passes"
  else
    fail "task back ends $c: the render is refused: $(cat "$TMP/task-$c.err")"
  fi
done
if cmp -s "$G" "$TMP/task-off.yaml"; then
  pass "an alias of a disabled task back end is skipped, not refused: the render is the slot's, byte for byte"
else
  fail "the task aliases of disabled back ends change the render: $(diff "$G" "$TMP/task-off.yaml" | sed -n '1,5p')"
fi
T="$TMP/task-on.yaml"
models() { doc "$1" AgentgatewayModel | yq -N '.metadata.name' | sort | tr '\n' ' '; }
is "every task back end enabled: one model per alias" "$(models "$T")" \
  "agent-default agent-fast conformance-echo embed-default fable haiku opus rerank-default sonnet transcribe-default "
custom_model() { doc "$T" AgentgatewayModel "$1" | yq '.spec.provider + " " + .spec.custom.providerOverride + " " + .spec.custom.backendRef.name + " " + (.spec.custom.backendRef.port | tostring) + " " + (.spec.custom.formats | length | tostring) + " " + .spec.custom.formats[0].type + " " + .spec.policies.finalTransformations[0].field + "=" + .spec.policies.finalTransformations[0].expression + " " + .spec.parentRefs[0].name + "/" + .spec.parentRefs[0].sectionName'; }
is "embed-default: owned_by embedding, through meter-embedding, the one format Embeddings, renamed, on the listener llm" \
  "$(custom_model embed-default)" 'Custom embedding meter-embedding 8080 1 Embeddings model="granite-embedding-107m-multilingual" model-gateway/llm'
is "rerank-default: owned_by rerank, through meter-rerank, the one format Rerank, renamed, on the listener llm" \
  "$(custom_model rerank-default)" 'Custom rerank meter-rerank 8080 1 Rerank model="mmarco-mminilmv2-l12-h384-v1" model-gateway/llm'
is "transcribe-default: provider OpenAI with meter-transcription as base URL, renamed, on the listener llm" \
  "$(doc "$T" AgentgatewayModel transcribe-default | yq '.spec.provider + " " + .spec.baseURL + " " + (.spec | has("custom") | tostring) + " " + .spec.policies.transformations[0].field + "=" + .spec.policies.transformations[0].expression + " " + (.spec.policies | has("finalTransformations") | tostring) + " " + .spec.parentRefs[0].name + "/" + .spec.parentRefs[0].sectionName')" \
  'OpenAI http://meter-transcription.model-gateway.svc.cluster.local:8080/v1 false model="whisper-large-v3-turbo" false model-gateway/llm'
doc "$T" AgentgatewayPolicy model-auth > "$TMP/task-auth.yaml"
if cmp -s "$TMP/auth.yaml" "$TMP/task-auth.yaml"; then
  pass "the task models are behind the same token check and identity headers as the chat models: model-auth is unchanged"
else
  fail "model-auth differs with the task back ends: $(diff "$TMP/auth.yaml" "$TMP/task-auth.yaml" | sed -n '1,5p')"
fi
is "one meter Service per enabled back end, the three task back ends among them" \
  "$(doc "$T" Service | yq -N 'select(.metadata.name | test("^meter-")) | .metadata.name' | sort | tr '\n' ' ')" \
  "meter-embedding meter-rerank meter-simulation meter-stub meter-transcription "
doc "$T" StatefulSet model-meter | yq '.spec.template.spec.containers[0].env[] | select(.name == "BACKENDS") | .value' | yq -p json -o json '.' > "$TMP/task-backends.json"
is "BACKENDS maps the Host of each task back end's meter Service to its url" \
  "$(yq -p json -o yaml '. | to_entries | .[] | select(.value.backend == "embedding" or .value.backend == "rerank" or .value.backend == "transcription") | .key + " " + .value.backend + " " + .value.url' "$TMP/task-backends.json" | sort | tr '\n' ';')" \
  "meter-embedding.model-gateway.svc.cluster.local embedding http://bge-bp-bge.model-serving.svc.cluster.local:7997;meter-rerank.model-gateway.svc.cluster.local rerank http://bge-bp-bge.model-serving.svc.cluster.local:7997;meter-transcription.model-gateway.svc.cluster.local transcription http://speech-bp-speech.model-serving.svc.cluster.local:8000;"
is "the meter dials the namespace and port of each task back end too, nothing else" \
  "$(doc "$T" CiliumNetworkPolicy model-meter | yq '.spec.egress[] | select(has("toEndpoints")) | .toEndpoints[0].matchLabels["k8s:io.kubernetes.pod.namespace"] + ":" + .toPorts[0].ports[0].port' | sort | tr '\n' ' ')" \
  "axon:3000 kube-system:53 model-gateway:8081 model-serving:7997 model-serving:7997 model-serving:8000 nats-system:4222 "
deadline() { doc "$1" AgentgatewayPolicy "backend-timeout-$2" | yq '.spec.targetRefs[0].name + " " + .spec.backend.http.requestTimeout'; }
is "each task back end's deadline is the largest request time-out of its aliases, on its meter Service" \
  "$(deadline "$T" embedding); $(deadline "$T" rerank); $(deadline "$T" transcription)" \
  "meter-embedding 120s; meter-rerank 60s; meter-transcription 3600s"
gw_timeouts() { doc "$1" AgentgatewayPolicy model-timeouts | yq '.spec.traffic.timeouts.request + " " + .spec.traffic.timeouts.responseIdle'; }
is "the gateway's time-outs count the served task aliases" "$(gw_timeouts "$T")" "1800s 3600s"
M="$TMP/task-mixed.yaml"
is "embeddings on, transcription off: transcribe-default is skipped" "$(models "$M")" \
  "agent-default agent-fast conformance-echo embed-default fable haiku opus rerank-default sonnet "
is "embeddings on, transcription off: no meter Service, deadline or BACKENDS entry of transcription" \
  "$(count "$M" Service) $(doc "$M" AgentgatewayPolicy backend-timeout-transcription | grep -c . || true) $(grep -c 'meter-transcription' "$M" || true)" \
  "$(( $(count "$G" Service) + 2 )) 0 0"
is "embeddings on, transcription off: the gateway's time-outs leave the skipped alias out, agent-default's 600 and 1800 seconds remain the largest" "$(gw_timeouts "$M")" "600s 1800s"

echo "[bp-model-gateway] R15: the back end upstream, the model gateway of a parent Sovereign"
PARENT=models.parent.example.org
KEYFILE=/var/run/secrets/openova/upstream/key
# A meter build that carries the back end upstream: the digest values.yaml pins may be one of
# the older builds the chart refuses it on (R2), so every render with upstream on names this one.
NEWDIGEST=sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
is "upstream is off by default, with no url" \
  "$(yq '(.backends.upstream.enabled | tostring) + " [" + .backends.upstream.url + "]"' "$CHART_DIR/values.yaml")" "false []"
is "slot 81 does not switch it on while the variables document carries no parent endpoint" \
  "$(yq '"[" + .backends.upstream.url + "] " + (.backends.upstream.enabled | tostring)' "$V")" "[] false"
is "off: no meter Service, BACKENDS entry, deadline, CSI mount or rule by DNS name of upstream" \
  "$(grep -c -E 'meter-upstream|backend-timeout-upstream|toFQDNs|upstream-credential' "$G" || true) $(yq '.spec.template.spec.volumes | map(.name) | join(",")' "$TMP/sts.yaml") $(yq '.spec.egress[0].toPorts[0] | has("rules")' "$TMP/cnp-meter.yaml")" \
  "0 bus-password false"
# A child that holds no sign-in: its two agent aliases sent to the parent's gateway under the
# parent's alias names, by the explicit value that switches upstream on.
yq ".backends.upstream = {\"url\": \"https://$PARENT\", \"enabled\": true} | .aliases[0].backend = \"upstream\" | .aliases[0].upstreamModel = \"agent-default\" | .aliases[1].backend = \"upstream\" | .aliases[1].upstreamModel = \"agent-fast\" | .meter.image.digest = \"$NEWDIGEST\"" "$V" > "$TMP/v-upstream.yaml"
U="$TMP/up.yaml"
if render model-gateway -f "$TMP/v-upstream.yaml" > "$U" 2> "$TMP/up.err"; then
  pass "upstream on: the render passes"
else
  fail "upstream on: the render is refused: $(cat "$TMP/up.err")"
fi
up_model() { doc "$U" AgentgatewayModel "$1" | yq '.spec.provider + " " + .spec.custom.providerOverride + " " + .spec.custom.backendRef.name + " " + (.spec.custom.backendRef.port | tostring) + " " + (.spec.custom.formats | length | tostring) + " " + .spec.custom.formats[0].type + " " + .spec.policies.finalTransformations[0].field + "=" + .spec.policies.finalTransformations[0].expression'; }
is "agent-default: owned_by upstream, through meter-upstream, format Completions, renamed to the parent's alias" \
  "$(up_model agent-default)" 'Custom upstream meter-upstream 8080 1 Completions model="agent-default"'
is "agent-fast: the same, renamed to the parent's alias agent-fast" \
  "$(up_model agent-fast)" 'Custom upstream meter-upstream 8080 1 Completions model="agent-fast"'
doc "$U" AgentgatewayPolicy model-auth > "$TMP/up-auth.yaml"
if cmp -s "$TMP/auth.yaml" "$TMP/up-auth.yaml"; then
  pass "the upstream models are behind the same token check and identity headers: model-auth is unchanged"
else
  fail "model-auth differs with upstream on: $(diff "$TMP/auth.yaml" "$TMP/up-auth.yaml" | sed -n '1,5p')"
fi
is "meter-upstream selects the meter Pods on port 8080" \
  "$(doc "$U" Service meter-upstream | yq '.spec.selector["app.kubernetes.io/name"] + " " + (.spec.ports[0].port | tostring) + " " + .spec.ports[0].targetPort + " " + .spec.type')" \
  "model-meter 8080 proxy ClusterIP"
doc "$U" StatefulSet model-meter > "$TMP/up-sts.yaml"
# R14's loop took the name c; the meter's container path is ctr here.
ctr=".spec.template.spec.containers[0]"
yq "$ctr.env[] | select(.name == \"BACKENDS\") | .value" "$TMP/up-sts.yaml" | yq -p json -o json '.' > "$TMP/up-backends.json"
is "BACKENDS sends the Host of meter-upstream to the parent's https url with the credential file" \
  "$(yq -p json -o yaml '.["meter-upstream.model-gateway.svc.cluster.local"] | .backend + " " + .url + " " + .credentialFile' "$TMP/up-backends.json")" \
  "upstream https://$PARENT $KEYFILE"
is "no other BACKENDS entry has a credential file" \
  "$(yq -p json -o yaml '[.[] | select(has("credentialFile"))] | length' "$TMP/up-backends.json")" "1"
doc "$U" SecretProviderClass model-meter-upstream > "$TMP/up-spc.yaml"
is "the SecretProviderClass reads OpenBao with the role of a Pod's own subtree, and makes no Secret" \
  "$(yq '.spec.provider + " " + .spec.parameters.roleName + " " + .spec.parameters.audience + " " + .spec.parameters.openbaoAddress + " " + (.spec | has("secretObjects") | tostring)' "$TMP/up-spc.yaml")" \
  "openbao workload openbao https://openbao.openbao.svc.cluster.local:8202 false"
yq '.spec.parameters.objects' "$TMP/up-spc.yaml" > "$TMP/up-objects.yaml"
is "its one object is key \"key\" of the meter's own path for the parent's virtual key" \
  "$(yq '(length | tostring) + " " + .[0].objectName + " " + .[0].secretPath + " " + .[0].secretKey' "$TMP/up-objects.yaml")" \
  "1 key mounted/data/model-gateway/sa/model-meter/upstream-key/e1 key"
is "the meter Pods have that class through the CSI driver, read-only, beside the bus password" \
  "$(yq '(.spec.template.spec.volumes | length | tostring) + " " + .spec.template.spec.volumes[1].name + " " + .spec.template.spec.volumes[1].csi.driver + " " + (.spec.template.spec.volumes[1].csi.readOnly | tostring) + " " + .spec.template.spec.volumes[1].csi.volumeAttributes.secretProviderClass' "$TMP/up-sts.yaml")" \
  "2 upstream-credential secrets-store.csi.k8s.io true model-meter-upstream"
is "the meter mounts it read-only where the object's file is the file BACKENDS names" \
  "$(yq "$ctr.volumeMounts[] | select(.name == \"upstream-credential\") | (.readOnly | tostring) + \" \" + .mountPath" "$TMP/up-sts.yaml")/$(yq '.[0].objectName' "$TMP/up-objects.yaml")" \
  "true $KEYFILE"
is "upstream on renders no Secret object" "$(count "$U" Secret)" "0"
doc "$U" CiliumNetworkPolicy model-meter > "$TMP/up-cnp.yaml"
is "the meter dials the parent's host by DNS name on 443 and no other name" \
  "$(yq '[.spec.egress[] | select(has("toFQDNs"))] | (length | tostring) + " " + (.[0].toFQDNs | length | tostring) + " " + .[0].toFQDNs[0].matchName + " " + .[0].toPorts[0].ports[0].port + "/" + .[0].toPorts[0].ports[0].protocol + " " + (.[0].toPorts[0].ports | length | tostring)' "$TMP/up-cnp.yaml")" \
  "1 1 $PARENT 443/TCP 1"
is "its DNS rule goes through Cilium's DNS proxy, which a rule by name needs" \
  "$(yq '.spec.egress[0].toEndpoints[0].matchLabels["k8s:k8s-app"] + " " + .spec.egress[0].toPorts[0].rules.dns[0].matchPattern' "$TMP/up-cnp.yaml")" "kube-dns *"
is "the meter's other egress rules are those of the slot, unchanged" \
  "$(yq '.spec.egress[] | select(has("toEndpoints")) | .toEndpoints[0].matchLabels["k8s:io.kubernetes.pod.namespace"] + ":" + .toPorts[0].ports[0].port' "$TMP/up-cnp.yaml" | sort | tr '\n' ' ')" "$got_egress"
is "upstream's deadline is the largest request time-out of its aliases, on meter-upstream" \
  "$(deadline "$U" upstream)" "meter-upstream $(yq '.aliases[0].requestTimeoutSeconds, .aliases[1].requestTimeoutSeconds' "$V" | maxof)s"
up_sec="$(render model-gateway -f "$TMP/v-secondary.yaml" -f "$TMP/v-upstream.yaml" --set secondary=true | yq -N '.kind + "/" + .metadata.name' | grep -v -x null | tr '\n' ' ')"
is "upstream on, every other region: the Service model-gateway alone" "$up_sec" "Service/model-gateway "

echo "[bp-model-gateway] R16: a child that holds no sign-in, the key's Job, the route and the alias table"
# A child that holds no sign-in: slot 81 as Flux substitutes it where the variables document
# carries the parent's endpoint and the key the parent issued, on a meter build that carries the
# back end upstream. The aliases are the slot's own, unedited.
slot_values "$SLOT" false "" "" "https://$PARENT" true | yq ".meter.image.digest = \"$NEWDIGEST\"" - > "$TMP/v-child.yaml"
! grep -q '\${' "$TMP/v-child.yaml" || die "the child's values hold a substitution this test does not set"
is "the slot's two keys switch upstream on with the parent's endpoint" \
  "$(yq '.backends.upstream.url + " " + (.backends.upstream.enabled | tag) + " " + (.backends.upstream.enabled | tostring)' "$TMP/v-child.yaml")" "https://$PARENT !!bool true"
C="$TMP/child.yaml"
if render model-gateway -f "$TMP/v-child.yaml" > "$C" 2> "$TMP/child.err"; then
  pass "the child: the render passes"
else
  fail "the child: the render is refused: $(cat "$TMP/child.err")"
fi
child_model() { doc "$C" AgentgatewayModel "$1" | yq '.spec.provider + " " + .spec.custom.providerOverride + " " + .spec.custom.backendRef.name + " " + (.spec.custom.backendRef.port | tostring) + " " + (.spec.custom.formats | length | tostring) + " " + .spec.custom.formats[0].type + " " + .spec.policies.finalTransformations[0].field + "=" + .spec.policies.finalTransformations[0].expression + " " + .spec.parentRefs[0].name + "/" + .spec.parentRefs[0].sectionName'; }
is "the child serves the slot's aliases of the served back ends, no more" "$(models "$C")" "$(models "$G")"
is "agent-default of the back end simulation is served by the parent under its own name" \
  "$(child_model agent-default)" 'Custom upstream meter-upstream 8080 1 Completions model="agent-default" model-gateway/llm'
is "agent-fast too, under its own name" \
  "$(child_model agent-fast)" 'Custom upstream meter-upstream 8080 1 Completions model="agent-fast" model-gateway/llm'
is "conformance-echo of the back end stub is served as the slot writes it" \
  "$(child_model conformance-echo)" "$(doc "$G" AgentgatewayModel conformance-echo | yq '.spec.provider + " " + .spec.custom.providerOverride + " " + .spec.custom.backendRef.name + " " + (.spec.custom.backendRef.port | tostring) + " " + (.spec.custom.formats | length | tostring) + " " + .spec.custom.formats[0].type + " " + .spec.policies.finalTransformations[0].field + "=" + .spec.policies.finalTransformations[0].expression + " " + .spec.parentRefs[0].name + "/" + .spec.parentRefs[0].sectionName')"
is "conformance-echo: still the stub, renamed to echo" "$(child_model conformance-echo | cut -d ' ' -f 2,3,7)" 'stub meter-stub model="echo"'
is "upstream's deadline is agent-default's 1800 seconds, on meter-upstream; no deadline of simulation, whose aliases the parent serves" \
  "$(deadline "$C" upstream); $(doc "$C" AgentgatewayPolicy backend-timeout-simulation | grep -c . || true)" "meter-upstream 1800s; 0"
is "the gateway's time-outs are those of the slot's aliases, 600 and 1800 seconds" "$(gw_timeouts "$C")" "600s 1800s"
doc "$C" StatefulSet model-meter | yq "$ctr.env[] | select(.name == \"BACKENDS\") | .value" | yq -p json -o json '.' > "$TMP/child-backends.json"
is "BACKENDS sends meter-upstream to the parent's endpoint with the file of the parent's key" \
  "$(yq -p json -o yaml '.["meter-upstream.model-gateway.svc.cluster.local"] | .backend + " " + .url + " " + .credentialFile' "$TMP/child-backends.json")" \
  "upstream https://$PARENT $KEYFILE"
doc "$C" AgentgatewayPolicy model-auth > "$TMP/child-auth.yaml"
if cmp -s "$TMP/auth.yaml" "$TMP/child-auth.yaml"; then
  pass "the child's models are behind the same token check and identity headers: model-auth is unchanged"
else
  fail "model-auth differs in the child: $(diff "$TMP/auth.yaml" "$TMP/child-auth.yaml" | sed -n '1,5p')"
fi
names() { yq -N '.kind + "/" + .metadata.name' "$1" | grep -v -x null | LC_ALL=C sort; }
names "$G" > "$TMP/names-gw.txt"
names "$C" > "$TMP/names-child.txt"
is "the child adds the meter's upstream objects and the Job that writes the parent's key" \
  "$(LC_ALL=C comm -13 "$TMP/names-gw.txt" "$TMP/names-child.txt" | tr '\n' ' ')" \
  "AgentgatewayPolicy/backend-timeout-upstream Job/model-meter-upstream-key SecretProviderClass/model-meter-upstream Service/meter-upstream ServiceAccount/model-meter-upstream-key "
is "the child drops only the deadline of simulation" \
  "$(LC_ALL=C comm -23 "$TMP/names-gw.txt" "$TMP/names-child.txt" | tr '\n' ' ')" "AgentgatewayPolicy/backend-timeout-simulation "
is "the child renders no Secret object and no route" "$(count "$C" Secret) $(count "$C" HTTPRoute)" "0 0"
# The parent's endpoint without a key (no virtual key issued): upstream stays off.
slot_values "$SLOT" false "" "" "https://$PARENT" > "$TMP/v-endpoint-only.yaml"
if render model-gateway -f "$TMP/v-endpoint-only.yaml" > "$TMP/endpoint-only.yaml" 2> "$TMP/endpoint-only.err" && cmp -s "$G" "$TMP/endpoint-only.yaml"; then
  pass "the parent's endpoint with ORIGIN_PARENT_MODEL_UPSTREAM unset leaves upstream off: the render is the slot's, byte for byte"
else
  fail "the parent's endpoint alone changes the render: $(cat "$TMP/endpoint-only.err") $(diff "$G" "$TMP/endpoint-only.yaml" | sed -n '1,5p')"
fi
slot_values "$SLOT" false "" "" "" true | yq ".meter.image.digest = \"$NEWDIGEST\"" - > "$TMP/v-key-only.yaml"
refuses "backends.upstream.url is required when backends.upstream.enabled is true" "$TMP/v-key-only.yaml"
# The slot on the chart's own meter digest: refused while that digest is a build older than upstream.
slot_values "$SLOT" false "" "" "https://$PARENT" true > "$TMP/v-child-old.yaml"
if grep -q -x -F -- "$(yq '.meter.image.digest' "$CHART_DIR/values.yaml")" <(echo "$OLDDIGEST"); then
  refuses "is a build of the meter older than its back end upstream and its subcommand upstream-key" "$TMP/v-child-old.yaml"
else
  pass "the chart's meter digest is a build that carries upstream"
fi

# The Job that writes the parent's key into OpenBao, at the path the meter mounts.
doc "$C" Job model-meter-upstream-key > "$TMP/job.yaml"
doc "$C" ServiceAccount model-meter-upstream-key > "$TMP/job-sa.yaml"
hook() { yq '.metadata.annotations["helm.sh/hook"] + " " + .metadata.annotations["helm.sh/hook-weight"] + " " + .metadata.annotations["helm.sh/hook-delete-policy"]' "$1"; }
is "its ServiceAccount: a hook before install and upgrade, made before the Job, no token mounted" \
  "$(hook "$TMP/job-sa.yaml") $(yq '.automountServiceAccountToken | tostring' "$TMP/job-sa.yaml")" "pre-install,pre-upgrade -20 before-hook-creation false"
is "the Job: a hook before install and upgrade, after its ServiceAccount, removed once it succeeds, 4 retries" \
  "$(hook "$TMP/job.yaml") $(yq '.spec.backoffLimit' "$TMP/job.yaml")" "pre-install,pre-upgrade -10 before-hook-creation,hook-succeeded 4"
js=".spec.template.spec"
is "its Pod: that ServiceAccount, no token or Service links mounted, never restarted" \
  "$(yq "$js.serviceAccountName + \" \" + ($js.automountServiceAccountToken | tostring) + \" \" + ($js.enableServiceLinks | tostring) + \" \" + $js.restartPolicy" "$TMP/job.yaml")" \
  "$(yq '.metadata.name' "$TMP/job-sa.yaml") false false Never"
is "its Pod pulls with the meter's pull secrets" \
  "$(yq -o json -I0 "$js.imagePullSecrets" "$TMP/job.yaml")" "$(doc "$C" StatefulSet model-meter | yq -o json -I0 "$js.imagePullSecrets")"
is "its Pod runs as nobody, non-root, with the runtime's seccomp profile" \
  "$(yq "$js.securityContext | (.runAsNonRoot | tostring) + \" \" + (.runAsUser | tostring) + \" \" + (.runAsGroup | tostring) + \" \" + (.fsGroup | tostring) + \" \" + .seccompProfile.type" "$TMP/job.yaml")" \
  "true 65534 65534 65534 RuntimeDefault"
jc="$js.containers[0]"
is "one container: the meter image by digest, its subcommand upstream-key" \
  "$(yq "($js.containers | length | tostring) + \" \" + $jc.image + \" \" + $jc.imagePullPolicy + \" \" + ($jc.args | join(\",\")) + \" \" + ($jc | has(\"command\") | tostring)" "$TMP/job.yaml")" \
  "1 $(yq '.meter.image.repository' "$CHART_DIR/values.yaml")@$NEWDIGEST IfNotPresent upstream-key false"
is "the container cannot escalate, writes no root file system and drops every capability" \
  "$(yq "$jc.securityContext | (.allowPrivilegeEscalation | tostring) + \" \" + (.readOnlyRootFilesystem | tostring) + \" \" + (.capabilities.drop | join(\",\"))" "$TMP/job.yaml")" "false true ALL"
is "the container's requests and limits" \
  "$(yq "$jc.resources | .requests.cpu + \" \" + .requests.memory + \" \" + .limits.cpu + \" \" + .limits.memory" "$TMP/job.yaml")" "10m 16Mi 200m 64Mi"
jenv() { N="$1" yq "$jc.env[] | select(.name == strenv(N)) | .value" "$TMP/job.yaml"; }
is "its environment: the key file, OpenBao's address, listener CA, role, token file and path, nothing else" \
  "$(yq "$jc.env[].name" "$TMP/job.yaml" | sort | tr '\n' ' ')" "OPENBAO_ADDR OPENBAO_CA_FILE OPENBAO_PATH OPENBAO_ROLE OPENBAO_TOKEN_FILE UPSTREAM_KEY_FILE "
is "OPENBAO_ADDR is the OpenBao the meter's class reads" "$(jenv OPENBAO_ADDR)" "$(yq '.spec.parameters.openbaoAddress' "$TMP/up-spc.yaml")"
is "the path the Job writes is the path the meter's class mounts, below the mount's data" \
  "mounted/data/$(jenv OPENBAO_PATH)" "$(doc "$C" SecretProviderClass model-meter-upstream | yq '.spec.parameters.objects' | yq '.[0].secretPath')"
is "the key's field the Job writes is the one the meter's class reads" \
  "key" "$(doc "$C" SecretProviderClass model-meter-upstream | yq '.spec.parameters.objects' | yq '.[0].secretKey')"
vol() { N="$1" yq "$js.volumes[] | select(.name == strenv(N))" "$TMP/job.yaml"; }
mnt() { N="$1" yq "$jc.volumeMounts[] | select(.name == strenv(N)) | (.readOnly | tostring) + \" \" + .mountPath" "$TMP/job.yaml"; }
is "three volumes and three mounts, all read-only" \
  "$(yq "($js.volumes | length | tostring) + \" \" + ($jc.volumeMounts | length | tostring)" "$TMP/job.yaml") $(mnt upstream-key | cut -d ' ' -f 1) $(mnt openbao-token | cut -d ' ' -f 1) $(mnt openbao-listener-ca | cut -d ' ' -f 1)" "3 3 true true true"
is "OPENBAO_CA_FILE is the CA of the listener, from the ConfigMap the kit copies (SEC-330)" \
  "$(mnt openbao-listener-ca | cut -d ' ' -f 2)/ca.crt $(vol openbao-listener-ca | yq '.configMap.name')" "$(jenv OPENBAO_CA_FILE) openbao-listener-ca"
is "UPSTREAM_KEY_FILE is the file of the key in the mounted Secret" \
  "$(mnt upstream-key | cut -d ' ' -f 2)/$(vol upstream-key | yq '.secret.items[0].path')" "$(jenv UPSTREAM_KEY_FILE)"
is "OPENBAO_TOKEN_FILE is the Pod's token for OpenBao, an hour long" \
  "$(mnt openbao-token | cut -d ' ' -f 2)/$(vol openbao-token | yq '.projected.sources[0].serviceAccountToken.path') $(vol openbao-token | yq '(.projected.sources | length | tostring) + " " + .projected.sources[0].serviceAccountToken.audience + " " + (.projected.sources[0].serviceAccountToken.expirationSeconds | tostring)')" \
  "$(jenv OPENBAO_TOKEN_FILE) 1 openbao 3600"
# The producer of openbao that lets the Job write: its ServiceAccount, namespace and path are the Job's.
PRODUCER="$(yq -o json -I0 '.producers[] | select(.name == "model-upstream-key")' "$REPO/platform/openbao/chart/values.yaml")"
[ -n "$PRODUCER" ] || fail "platform/openbao/chart/values.yaml has no producer model-upstream-key"
is "openbao's producer model-upstream-key binds the Job's ServiceAccount in the release namespace to the one path the Job writes, as the role the Job logs in with" \
  "$(echo "$PRODUCER" | yq -p json '.serviceAccount + " " + .namespace + " " + (.paths | length | tostring) + " " + .paths[0] + " producer-" + .name')" \
  "$(yq '.metadata.name + " " + .metadata.namespace' "$TMP/job-sa.yaml") 1 $(jenv OPENBAO_PATH) $(jenv OPENBAO_ROLE)"
# The bootstrap Secret the Job reads: the key cloud-init seeds, reflected into this namespace only.
BOOT="$REPO/clusters/_template/bootstrap-secrets/model-upstream-key.yaml"
is "the Job mounts the bootstrap Secret model-upstream-key, key \"key\"" \
  "$(vol upstream-key | yq '.secret.secretName + " " + (.secret.items | length | tostring) + " " + .secret.items[0].key')" \
  "$(yq '.metadata.name' "$BOOT") 1 $(yq '.data | keys | join(",")' "$BOOT")"
is "the bootstrap Secret is reflected into the release namespace alone" \
  "$(yq '.metadata.annotations["reflector.v1.k8s.emberstack.com/reflection-allowed-namespaces"] + " " + .metadata.annotations["reflector.v1.k8s.emberstack.com/reflection-auto-namespaces"]' "$BOOT")" \
  "model-gateway model-gateway"
is "the bootstrap kustomization lists it" \
  "$(yq '.resources[] | select(. == "model-upstream-key.yaml")' "$REPO/clusters/_template/bootstrap-secrets/kustomization.yaml")" "model-upstream-key.yaml"
render model-gateway-controller -f "$TMP/v-controller.yaml" --set backends.upstream.enabled=true --set "backends.upstream.url=https://$PARENT" \
  --set "meter.image.digest=$NEWDIGEST" --set publish.enabled=true --set "publish.hostname=models.$FQDN" > "$TMP/ctl-on.yaml"
is "upstream and the route on: slot 81a renders the same kinds, no Job or route" "$(kinds "$TMP/ctl-on.yaml")" "$(kinds "$TMP/ctl.yaml")"
is "upstream on, every other region: no Job" "$(render model-gateway -f "$TMP/v-secondary.yaml" -f "$TMP/v-child.yaml" --set secondary=true | yq -N '.kind + "/" + .metadata.name' | grep -v -x null | tr '\n' ' ')" "Service/model-gateway "

# The route that publishes the gateway to this Sovereign's children.
is "the route is off by default" "$(yq '(.publish.enabled | tostring) + " [" + .publish.hostname + "]"' "$CHART_DIR/values.yaml")" "false []"
is "publish off: nothing is reachable from outside: no route, Ingress or Service other than ClusterIP, no policy model-auth-children; the proxy's Service is ClusterIP" \
  "$(yq -N 'select(.kind == "HTTPRoute" or .kind == "Ingress" or .kind == "GRPCRoute" or .kind == "TLSRoute" or .kind == "TCPRoute" or (.kind == "Service" and (.spec.type // "ClusterIP") != "ClusterIP") or (.kind == "AgentgatewayPolicy" and .metadata.name == "model-auth-children")) | .kind' "$G" | grep -c . || true) $(doc "$G" AgentgatewayParameters model-gateway | yq '.spec.service.spec.type')" \
  "0 ClusterIP"
is "publish off: the Gateway's one listener is llm on 8080 and every model is on it alone" \
  "$(doc "$G" Gateway model-gateway | yq '[.spec.listeners[] | .name + ":" + (.port | tostring)] | join(" ")') $(yq -N 'select(.kind == "AgentgatewayModel") | [.spec.parentRefs[] | .sectionName] | join(",")' "$G" | grep -v -x '' | sort -u | tr '\n' ' ')" \
  "llm:8080 llm "
is "publish off: the fence admits no entity and no port 8081" \
  "$(yq '(.spec.ingress | length | tostring) + " " + ([.spec.ingress[] | select(has("fromEntities"))] | length | tostring) + " " + ([.. | select(. == "8081")] | length | tostring)' "$TMP/cnp-gw.yaml")" "1 0 0"
yq '.publish.enabled = true' "$V" > "$TMP/v-publish.yaml"
P="$TMP/publish.yaml"
if render model-gateway -f "$TMP/v-publish.yaml" > "$P" 2> "$TMP/publish.err"; then
  pass "publish on: the render passes"
else
  fail "publish on: the render is refused: $(cat "$TMP/publish.err")"
fi
is "publish on: one route, no Secret, no node port" "$(count "$P" HTTPRoute) $(count "$P" Secret) $(grep -c -E '^ *nodePort:' "$P" || true)" "1 0 0"
is "the route sends models.<sovereign-fqdn>/ on the shared Gateway, by host name, to the gateway's Service on 8081, the listener children" \
  "$(doc "$P" HTTPRoute model-gateway | yq '.metadata.namespace + " " + (.spec.parentRefs | length | tostring) + " " + .spec.parentRefs[0].name + "/" + .spec.parentRefs[0].namespace + " " + (.spec.parentRefs[0] | has("sectionName") | tostring) + " " + (.spec.hostnames | join(",")) + " " + (.spec.rules | length | tostring) + " " + (.spec.rules[0].matches | length | tostring) + " " + .spec.rules[0].matches[0].path.type + " " + .spec.rules[0].matches[0].path.value + " " + (.spec.rules[0].backendRefs | length | tostring) + " " + .spec.rules[0].backendRefs[0].name + ":" + (.spec.rules[0].backendRefs[0].port | tostring)')" \
  "model-gateway 1 cilium-gateway/kube-system false models.$FQDN 1 1 PathPrefix / 1 model-gateway:8081"
is "publish on: the Gateway's listeners are llm on 8080 and children on 8081 (the route's port, whose Service port the controller makes), both for this namespace's models" \
  "$(doc "$P" Gateway model-gateway | yq '[.spec.listeners[] | .name + ":" + (.port | tostring) + ":" + .protocol + ":" + .allowedRoutes.namespaces.from + ":" + .allowedRoutes.kinds[0].group + "/" + .allowedRoutes.kinds[0].kind + ":" + (.allowedRoutes.kinds | length | tostring)] | join(" ")')" \
  "llm:8080:HTTP:Same:agentgateway.dev/AgentgatewayModel:1 children:8081:HTTP:Same:agentgateway.dev/AgentgatewayModel:1"
is "publish on: every model is on both listeners, llm and children" \
  "$(yq -N 'select(.kind == "AgentgatewayModel") | [.spec.parentRefs[] | .kind + "/" + .name + "/" + .sectionName] | join(",")' "$P" | grep -v -x '' | sort -u | tr '\n' ' ')" \
  "Gateway/model-gateway/llm,Gateway/model-gateway/children "
doc "$P" AgentgatewayPolicy model-auth > "$TMP/pub-auth.yaml"
if cmp -s "$TMP/auth.yaml" "$TMP/pub-auth.yaml"; then
  pass "the route is behind the same token check: model-auth is unchanged"
else
  fail "model-auth differs with the route on: $(diff "$TMP/auth.yaml" "$TMP/pub-auth.yaml" | sed -n '1,5p')"
fi
is "model-auth stands on the listener llm alone and checks a virtual key of the registered ConfigMaps" \
  "$(yq '(.spec.targetRefs | length | tostring) + " " + .spec.targetRefs[0].kind + "/" + .spec.targetRefs[0].name + "/" + .spec.targetRefs[0].sectionName + " " + .spec.traffic.apiKeyAuthentication.configMapSelector.matchLabels["agentgateway.dev/apikey"]' "$TMP/pub-auth.yaml")" \
  "1 Gateway/model-gateway/llm true"
# The listener children admits a child Sovereign's key and nothing else (AIP-321).
doc "$P" AgentgatewayPolicy model-auth-children > "$TMP/pub-children.yaml"
is "publish on: model-auth-children stands on the listener children alone" \
  "$(yq '(.spec.targetRefs | length | tostring) + " " + .spec.targetRefs[0].group + " " + .spec.targetRefs[0].kind + "/" + .spec.targetRefs[0].name + "/" + .spec.targetRefs[0].sectionName' "$TMP/pub-children.yaml")" \
  "1 gateway.networking.k8s.io Gateway/model-gateway/children"
is "model-auth-children verifies no agent token, so a token of this Sovereign is a bearer value that matches no key there" \
  "$(yq '.spec.traffic | (has("jwtAuthentication") | tostring) + " " + (keys | join(","))' "$TMP/pub-children.yaml")" "false apiKeyAuthentication,hostRewrite,transformation"
is "model-auth-children requires a key: mode Strict, so no key or an unregistered one is 401" \
  "$(yq '.spec.traffic.apiKeyAuthentication.mode' "$TMP/pub-children.yaml")" "Strict"
is "model-auth-children takes the bearer value as model-auth does, with no token in front of it" \
  "jwt == null ? ($(yq '.spec.traffic.apiKeyAuthentication.location.expression' "$TMP/pub-children.yaml")) : null" \
  "$(yq '.spec.traffic.apiKeyAuthentication.location.expression' "$TMP/auth.yaml")"
CHILD_LABEL="$(sed -n 's/^[[:space:]]*ChildLabel[[:space:]]*=[[:space:]]*"\([^"]*\)".*/\1/p' "$REPO/products/catalyst/bootstrap/api/internal/modelkeys/modelkeys.go")"
is "model-auth-children reads only the registries with the label catalyst-api sets on a child Sovereign's registry alone, so the key of an ordinary Organization is not registered there" \
  "$(yq '.spec.traffic.apiKeyAuthentication | (.configMapSelector | keys | join(",")) + " " + (.configMapSelector.matchLabels | to_entries | map(.key + "=" + .value) | join(",")) + " " + ((has("secretRef") or has("secretSelector")) | tostring)' "$TMP/pub-children.yaml")" \
  "matchLabels agentgateway.dev/apikey=true,$CHILD_LABEL=true false"
is "model-auth-children sets the identity from the key's metadata, principal kind application" \
  "$(yq '[.spec.traffic.transformation.request.set[] | select(.name | test("^x-openova-(organization|principal|principal-kind)$")) | .name + "=" + .value] | join(" ")' "$TMP/pub-children.yaml")" \
  "x-openova-organization=apiKey.organization x-openova-principal=apiKey.name x-openova-principal-kind='application'"
auth_rest() { yq -o json -I0 '.spec.traffic | del(.jwtAuthentication) | del(.apiKeyAuthentication) | del(.extAuth) | del(.transformation.request.set[] | select(.name | test("^x-openova-(organization|principal|principal-kind)$")))' "$1"; }
is "model-auth-children rewrites the host, sets the alias and the request id and removes Authorization as model-auth does" \
  "$(auth_rest "$TMP/pub-children.yaml")" "$(auth_rest "$TMP/auth.yaml")"
doc "$P" CiliumNetworkPolicy model-gateway > "$TMP/pub-cnp.yaml"
is "the fence opens one rule: the shared Gateway's envoy (ingress, host, remote-node) on 8081/TCP, the listener children, alone" \
  "$(yq '(.spec.ingress | length | tostring) + " " + (.spec.ingress[1].fromEntities | join(" ")) + " " + (.spec.ingress[1] | keys | join(",")) + " " + (.spec.ingress[1].toPorts | length | tostring) + " " + (.spec.ingress[1].toPorts[0].ports | length | tostring) + " " + .spec.ingress[1].toPorts[0].ports[0].port + "/" + .spec.ingress[1].toPorts[0].ports[0].protocol' "$TMP/pub-cnp.yaml")" \
  "2 ingress host remote-node fromEntities,toPorts 1 1 8081/TCP"
is "the fence's first rule is the slot's, unchanged" \
  "$(yq -o json -I0 '.spec.ingress[0]' "$TMP/pub-cnp.yaml")" "$(yq -o json -I0 '.spec.ingress[0]' "$TMP/cnp-gw.yaml")"
same_but() {
  yq 'select((.kind == "HTTPRoute" or (.kind == "CiliumNetworkPolicy" and .metadata.name == "model-gateway") or (.kind == "AgentgatewayPolicy" and .metadata.name == "model-auth-children")) | not)
    | ((select(.kind == "Gateway") | .spec.listeners) |= [.[0]])
    | ((select(.kind == "AgentgatewayModel") | .spec.parentRefs) |= [.[0]])' "$1"
}
same_but "$G" > "$TMP/gw-rest.yaml"
same_but "$P" > "$TMP/pub-rest.yaml"
if cmp -s "$TMP/gw-rest.yaml" "$TMP/pub-rest.yaml"; then
  pass "the route changes nothing else: the rest of the render is the slot's, byte for byte (the route, the fence, model-auth-children, the listener children and each model's second parent aside)"
else
  fail "the route changes more than the route and the fence: $(diff "$TMP/gw-rest.yaml" "$TMP/pub-rest.yaml" | sed -n '1,5p')"
fi
# A request to models.<sovereign-fqdn> may enter at the edge of any region (AIP-623): every
# other region renders the same route, onto the listener children of the primary region's
# gateway through the global Service.
PS="$TMP/publish-sec.yaml"
render model-gateway -f "$TMP/v-secondary.yaml" --set publish.enabled=true --set "publish.hostname=models.$FQDN" > "$PS"
is "publish on, every other region: the Service model-gateway and the route, nothing else" \
  "$(yq -N '.kind + "/" + .metadata.name' "$PS" | grep -v -x null | sort | tr '\n' ' ')" "HTTPRoute/model-gateway Service/model-gateway "
is "publish on, every other region: the route is the primary region's" \
  "$(doc "$PS" HTTPRoute model-gateway | yq -o json -I0 '.')" "$(doc "$P" HTTPRoute model-gateway | yq -o json -I0 '.')"
is "publish on, every other region: the global Service carries llm on 8080 and children on 8081, ClusterIP" \
  "$(doc "$PS" Service model-gateway | yq '([.spec.ports[] | .name + ":" + (.port | tostring) + ":" + (.targetPort | tostring)] | join(" ")) + " " + .metadata.annotations["service.cilium.io/global"] + " " + (.spec.type // "ClusterIP")')" \
  "llm:8080:8080 children:8081:8081 true ClusterIP"
is "publish off, every other region: the global Service carries port 8080 alone" \
  "$(doc "$TMP/sec.yaml" Service model-gateway | yq '[.spec.ports[].port] | join(" ")')" "8080"

# The table of an alias's back end against the back ends upstream and simulation. The other
# aliases of simulation are dropped so that only agent-default varies; a cell that is not
# decided is refused.
cell() {
  local up=$1 sim=$2 backend=$3 f="$TMP/v-cell-$1-$2-$3.yaml" out
  yq ".meter.image.digest = \"$NEWDIGEST\" | .aliases |= map(select(.name == \"agent-default\" or .backend != \"simulation\")) | .backends.simulation.enabled = $sim | .aliases[0].backend = \"$backend\"" "$V" > "$f"
  if [ "$up" = on ]; then yq -i ".backends.upstream = {\"url\": \"https://$PARENT\", \"enabled\": true}" "$f"; fi
  if out="$(render model-gateway -f "$f" 2> "$TMP/cell.err")"; then
    echo "$out" | yq 'select(.kind == "AgentgatewayModel" and .metadata.name == "agent-default") | .spec.custom.providerOverride + " " + .spec.policies.finalTransformations[0].expression'
  else
    echo "refused: $(sed -n 's/.*\(names the disabled back end [a-z]*\).*/\1/p' "$TMP/cell.err" | sed -n 1p)"
  fi
}
table=""
for up in off on; do
  for sim in true false; do
    for backend in simulation stub upstream; do
      table="$table$up/$sim/$backend: $(cell "$up" "$sim" "$backend"); "
    done
  done
done
is "the alias table: upstream on takes over the aliases of simulation, every other alias is served as written, a disabled back end is refused" "$table" \
  'off/true/simulation: simulation "sim-default"; off/true/stub: stub "sim-default"; off/true/upstream: refused: names the disabled back end upstream; off/false/simulation: refused: names the disabled back end simulation; off/false/stub: stub "sim-default"; off/false/upstream: refused: names the disabled back end upstream; on/true/simulation: upstream "agent-default"; on/true/stub: stub "sim-default"; on/true/upstream: upstream "sim-default"; on/false/simulation: refused: names the disabled back end simulation; on/false/stub: stub "sim-default"; on/false/upstream: upstream "sim-default"; '

echo "[bp-model-gateway] R17: the traces (AIP-280)"
# The collector is the HelmRelease of kit slot 20: its Service is <releaseName>-opentelemetry-collector
# in its target namespace, OTLP gRPC on 4317.
otel="$(yq -N 'select(.kind == "HelmRelease") | "http://" + .spec.releaseName + "-opentelemetry-collector." + .spec.targetNamespace + ".svc.cluster.local:4317"' "$KIT_DIR/20-opentelemetry.yaml")"
is "kit slot 20 installs the collector as opentelemetry in the namespace opentelemetry" "$otel" "http://opentelemetry-opentelemetry-collector.opentelemetry.svc.cluster.local:4317"
tracing() { yq -N -o json -I0 'select(.kind == "AgentgatewayPolicy" and .metadata.name == "model-tracing") | .spec' "$1"; }
is "slot 81 in the primary region: model-tracing on the whole Gateway sends every request's trace over OTLP gRPC to that collector, sampling a request with no traceparent" \
  "$(tracing "$G")" \
  "{\"targetRefs\":[{\"group\":\"gateway.networking.k8s.io\",\"kind\":\"Gateway\",\"name\":\"model-gateway\"}],\"frontend\":{\"tracing\":{\"url\":\"$otel\",\"protocol\":\"GRPC\",\"randomSampling\":\"true\"}}}"
is "model-tracing is in the render of the primary region alone (not in slot 81a, nor in another region, where no Gateway is)" \
  "$(tracing "$G" | wc -l | tr -d ' ') $(tracing "$TMP/ctl.yaml" | wc -l | tr -d ' ') $(tracing "$TMP/sec.yaml" | wc -l | tr -d ' ')" "1 0 0"
is "the traces follow tracing.url" \
  "$(render model-gateway -f "$V" --set tracing.url=http://otel.obs.svc.cluster.local:14317 > "$TMP/traced.yaml" && tracing "$TMP/traced.yaml" | yq -N '.frontend.tracing.url')" \
  "http://otel.obs.svc.cluster.local:14317"

if [ "$FAIL" != 0 ]; then
  echo "FAIL: bp-model-gateway render test"
  exit 1
fi
echo "PASS: bp-model-gateway render test"
