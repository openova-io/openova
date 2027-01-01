#!/usr/bin/env bash
# Render tests of bp-kagent (AIP-203): the chart of the agent runtime in its two
# modes, the Organization release (cluster false) and the three cluster releases
# (cluster true: substrate-crds, substrate, substrate-atelet).
#
#   R1  What each release renders. The Organization release renders exactly its
#       objects, in its namespace; each cluster release renders its part, in
#       ate-system, and nothing of an Organization. No release renders a Secret
#       in plain (the Substrate writes three from the store, R6),
#       an Ingress or route, a Namespace, a node port or a LoadBalancer; every
#       image comes through the Harbor proxy, the Organization's by digest but
#       the platform's own one; the Organization release names no Secret but the
#       registry login ghcr-pull and holds no ClusterRole.
#   R2  Every refusal of _helpers.tpl. The combination table of the cluster
#       parts (each accepted row renders its part under its one name and refuses
#       any other), every value of the Organization release out of its range,
#       and the boundaries that are accepted. Every refusal message of
#       _helpers.tpl has a case here.
#   R3  The Organization release's values reach its objects: the controller's
#       configuration, the database URLs without a password, the Pod
#       Certificate volumes, the images, the ModelConfigs and the RemoteMCPServer
#       with the caller's token passed through, and the probe. The controller and
#       the agent runtimes export traces, and no other signal, over OTLP gRPC to
#       telemetry.tracesURL (AIP-280).
#   R4  The fence: the controller's and the workers' CiliumNetworkPolicies follow
#       the values. Port 8083 admits the workers of the release's own namespace
#       (the namespace label beside the worker-pool key: never a worker of
#       another Organization's namespace), each listed caller (none by default)
#       and, in trusted-proxy mode, the verifier auth.trustedProxy by exactly its
#       selector; with no verifier named no such rule (fail closed); ate-system
#       only with auth.mode insecure (R7). The controller and the workers reach
#       the collector of telemetry.tracesURL by its namespace and port, with no
#       cluster term (the local one). networkPolicy.enabled false renders
#       neither.
#   R5  RBAC: Roles only, Secrets read-only, every binding to the controller's
#       own ServiceAccount; workerPool.replicas reaches the WorkerPool.
#   R6  The cluster release: one bootstrap owner, the one of the values; no
#       router entry of any Organization; the node agent reads the object
#       store's key from the Secret the values name. The Job that makes the
#       signer's CA pools has another name whenever its pod template differs,
#       so no upgrade changes an immutable field, and the same name otherwise.
#   R7  Every CRD is kept when its release is uninstalled
#       (helm.sh/resource-policy: keep). The controller's API mode is
#       trusted-proxy unless auth.mode says insecure, and only insecure admits
#       the Pods of ate-system.
#   R8  The vendored CRDs are scripts/regenerate.sh's output: files/crds/
#       SHA256SUMS lists exactly the files and holds each (sha256sum -c,
#       offline); each has the keep annotation once; a definition that lost it,
#       or that has two top-level annotation blocks, is refused by
#       templates/crds.yaml. No row prints a vendored file.
#   R9  The Organization release as the organization controller installs it
#       (workerPool.namespace ate-system, database.create true): its objects in
#       ate-system carry the Organization's name and two Organizations share
#       none; the workers reach DNS and the Substrate's egress gateway alone;
#       port 8083 is denied to the Pods of the Organization's namespace; the
#       database is the Organization's own and knows its own authority alone.
#   R10 The snapshots of an Organization's workers lie under a path of its own:
#       the Harness names s3://ate-snapshots/kagent/<namespace>/, the three
#       programs of the Substrate have the gate that honours it, and the
#       admission rule agent-snapshot-location is rendered once, by the release
#       of the Substrate. The rule itself is evaluated by core/cmd/
#       cert-manager-dynadot-webhook/remotekeyscope.
#
# Run: bash platform/kagent/chart/tests/render.sh [chart dir]. CI runs every
# chart/tests/*.sh as `bash <script> <chart dir>` under yq v4.44.3, which has no
# array slice, reads "*" in == as a pattern, and prints a literal even for an
# empty selection: an expression on one object runs on that object alone (get),
# and no expression here starts with a literal.
set -euo pipefail
export LC_ALL=C

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
REPO="$(cd "$CHART_DIR/../../.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
V="$CHART_DIR/values.yaml"
NS=acme

FAIL=0
fail() { echo "  FAIL  $1"; FAIL=1; }
pass() { echo "  ok    $1"; }
die() { echo "FAIL: $1" >&2; exit 1; }
is() { if [ "$2" = "$3" ]; then pass "$1"; else fail "$1: got '$2', want '$3'"; fi; }

if ! ls "$CHART_DIR"/charts/*.tgz >/dev/null 2>&1; then
  had_lock=0; [ ! -e "$CHART_DIR/Chart.lock" ] || had_lock=1
  bash "$REPO/scripts/helm-dep.sh" build "$CHART_DIR" >/dev/null
  [ "$had_lock" = 1 ] || rm -f "$CHART_DIR/Chart.lock"
fi

render() { local rel="$1" ns="$2"; shift 2; helm template "$rel" "$CHART_DIR" --namespace "$ns" "$@"; }
# doc <file> <kind> [name]: the documents of that kind (and name).
doc() { K="$2" N="${3:-}" yq 'select(.kind == strenv(K) and (strenv(N) == "" or .metadata.name == strenv(N)))' "$1"; }
# get <file> <kind> <name> <expression>: the expression on that one document.
get() { doc "$1" "$2" "$3" > "$TMP/one.yaml"; yq -N "$4" "$TMP/one.yaml"; }
count() { K="$2" yq -N 'select(.kind == strenv(K)) | .kind' "$1" | grep -c -x -F -- "$2" || true; }
kinds() { yq -N '.kind' "$1" | grep -v -x null | sort | tr '\n' ' '; }
names() { K="$2" yq -N 'select(.kind == strenv(K)) | .metadata.name' "$1" | sort | tr '\n' ' '; }
# images <file>...: every image a Pod of the files runs, by the key image of a
# map (a CRD's schema has a key image too, but its value is a map).
images() { yq -N '.. | select(tag == "!!map" and has("image")) | .image | select(tag == "!!str")' "$@"; }
: > "$TMP/refusals.err"
n_edit=0
edited() { n_edit=$((n_edit + 1)); yq "$1" "$V" > "$TMP/edit-$n_edit.yaml"; echo "$TMP/edit-$n_edit.yaml"; }
# refuses <case> <message> <release> <namespace> [helm args]: the render fails
# with that message.
refuses() {
  local name="$1" want="$2" rel="$3" ns="$4"; shift 4
  if render "$rel" "$ns" "$@" > /dev/null 2> "$TMP/err"; then
    fail "R2 $name: rendered, want the refusal '$want'"
  elif grep -q -F -- "$want" "$TMP/err"; then
    pass "R2 $name"
    cat "$TMP/err" >> "$TMP/refusals.err"
  else
    fail "R2 $name: want '$want', got: $(grep -m 1 -i error "$TMP/err" || head -n 1 "$TMP/err")"
  fi
}
# accepts <case> <release> <namespace> [helm args]: the render succeeds; the
# output is in $TMP/accepted.yaml.
accepts() {
  local name="$1" rel="$2" ns="$3"; shift 3
  if render "$rel" "$ns" "$@" > "$TMP/accepted.yaml" 2> "$TMP/err"; then
    pass "R2 $name"
  else
    fail "R2 $name: refused: $(grep -m 1 -i error "$TMP/err" || head -n 1 "$TMP/err")"
  fi
}

CL=(--set cluster=true)
render org "$NS" > "$TMP/org.yaml" 2> "$TMP/err" || die "the Organization release does not render: $(cat "$TMP/err")"
render substrate-crds ate-system "${CL[@]}" --set clusterSubstrate=false > "$TMP/crds.yaml" 2> "$TMP/err" || die "the release substrate-crds does not render: $(cat "$TMP/err")"
render substrate ate-system "${CL[@]}" --set clusterCRDs=false > "$TMP/sub.yaml" 2> "$TMP/err" || die "the release substrate does not render: $(cat "$TMP/err")"
render substrate-atelet ate-system "${CL[@]}" --set clusterCRDs=false --set clusterSubstrate=false --set clusterAtelet=true > "$TMP/atelet.yaml" 2> "$TMP/err" || die "the release substrate-atelet does not render: $(cat "$TMP/err")"
render substrate ate-system "${CL[@]}" > "$TMP/both.yaml" 2> "$TMP/err" || die "the release substrate with the CRDs does not render: $(cat "$TMP/err")"
ALL="org crds sub atelet both"
CLUSTER="crds sub atelet both"

echo "R1 what each release renders"
is "the Organization release renders exactly its objects" "$(kinds "$TMP/org.yaml")" \
  "Agent AgentTemplate CiliumNetworkPolicy CiliumNetworkPolicy ConfigMap ConfigMap Deployment Harness ModelConfig ModelConfig ModelConfig RemoteMCPServer Role Role Role RoleBinding RoleBinding RoleBinding Service ServiceAccount ServiceAccount WorkerPool "
is "every object of the Organization release is in its namespace" "$(yq -N '.metadata.namespace' "$TMP/org.yaml" | sort -u | tr '\n' ' ')" "$NS "
is "the Organization release names the controller's objects as upstream" \
  "$(names "$TMP/org.yaml" Deployment)$(names "$TMP/org.yaml" Service)$(names "$TMP/org.yaml" ServiceAccount)" \
  "kagent-controller kagent-controller kagent-controller kagent-default "
is "the release substrate-crds renders the 11 kagent and Substrate CRDs, the admission policy of ate-system and nothing else" "$(yq -N '.kind' "$TMP/crds.yaml" | grep -v -x null | sort -u | tr '\n' ' ')/$(count "$TMP/crds.yaml" CustomResourceDefinition)/$(names "$TMP/crds.yaml" ValidatingAdmissionPolicy)$(names "$TMP/crds.yaml" ValidatingAdmissionPolicyBinding)" \
  "CustomResourceDefinition ValidatingAdmissionPolicy ValidatingAdmissionPolicyBinding /11/agent-worker-namespace-only agent-worker-namespace-only "
is "the CRDs are those of api.kagent.dev and ate.dev" "$(yq -N 'select(.kind == "CustomResourceDefinition") | .spec.group' "$TMP/crds.yaml" | sort -u | tr '\n' ' ')" "api.kagent.dev ate.dev "
is "the release substrate renders no CRD" "$(count "$TMP/sub.yaml" CustomResourceDefinition)" "0"
is "the release substrate renders the Substrate's API, controller, identity provider, router, egress gateway, credential provider and object store" \
  "$(names "$TMP/sub.yaml" Deployment)" "ate-api-server ate-controller ate-idp-server atenet-egress atenet-router k8s-credential-provider podcertificate-controller rustfs "
is "the release substrate renders no node agent" "$(count "$TMP/sub.yaml" DaemonSet)" "0"
is "the release substrate with cluster alone renders the CRDs and the Substrate" "$(kinds "$TMP/both.yaml")" "$( (yq -N '.kind' "$TMP/crds.yaml"; yq -N '.kind' "$TMP/sub.yaml") | grep -v -x null | sort | tr '\n' ' ')"
is "the release substrate-atelet renders the node agent alone" \
  "$(yq -N '.kind + "/" + .metadata.name' "$TMP/atelet.yaml" | grep -v -x '/' | sort | tr '\n' ' ')" \
  "ClusterRole/atelet-role ClusterRoleBinding/atelet-binding DaemonSet/atelet ResourceQuota/atelet-critical-pods Role/atelet-endpointslices RoleBinding/atelet-endpointslices ServiceAccount/atelet "
for r in $CLUSTER; do
  is "the cluster release ($r) renders in ate-system or cluster-wide" "$(yq -N '.metadata.namespace' "$TMP/$r.yaml" | grep -v -x -E 'ate-system|null' | sort -u | tr '\n' ' ')" ""
  is "the cluster release ($r) renders nothing of an Organization" \
    "$(yq -N '.kind + "/" + .metadata.name' "$TMP/$r.yaml" | grep -c -E '^(ModelConfig|Agent|AgentTemplate|RemoteMCPServer|WorkerPool|Harness)/|/(kagent-controller|kagent-database|kagent-default|conformance-probe|openova-mcp)$' || true)" "0"
done
for r in $ALL; do
  f="$TMP/$r.yaml"
  if grep -q -x -E 'kind: (Secret|Ingress|HTTPRoute|GRPCRoute|TCPRoute|TLSRoute|Gateway|Namespace)' "$f"; then fail "the release ($r) renders a Secret, an Ingress, a route, a Gateway or a Namespace"; else pass "the release ($r) renders no Secret, Ingress, route, Gateway or Namespace"; fi
  if grep -q -E '^ *nodePort:' "$f"; then fail "the release ($r) sets a node port"; else pass "the release ($r) sets no node port"; fi
  is "every Service of the release ($r) is ClusterIP" "$(yq -N 'select(.kind == "Service") | .spec.type' "$f" | grep -v -x -E 'ClusterIP|null' | sort -u | tr '\n' ' ')" ""
  is "every image of the release ($r) comes through the Harbor proxy" \
    "$(images "$f" | grep -v -E '^harbor\.openova\.io/proxy-(ghcr|dockerhub)/' | sort -u | tr '\n' ' ')" ""
done
is "the cluster releases carry images" "$(images "$TMP/sub.yaml" "$TMP/atelet.yaml" | grep -c . || true)" "17"
get "$TMP/org.yaml" ConfigMap kagent-controller '.data["controller.yaml"]' > "$TMP/harness.yaml"
images "$TMP/org.yaml" > "$TMP/org-images.txt"
get "$TMP/org.yaml" WorkerPool kagent-default '.spec.workerImage' >> "$TMP/org-images.txt"
yq -N '.harnessImages.kagent, .harnessImages.claude, .harnessImages.codex' "$TMP/harness.yaml" >> "$TMP/org-images.txt"
# The platform's own image goes by the tag of its pin, as in the release substrate.
own_image="$(yq -N '."substrate-podcert".image.registry + "/" + .podcertCAPools.image.repository + ":" + .podcertCAPools.image.tag' "$V")"
is "every image of the Organization release is by digest, but the platform's own" \
  "$(grep -v -E '^harbor\.openova\.io/[^@:]+@sha256:[0-9a-f]{64}$' "$TMP/org-images.txt" | tr '\n' ' ')/$(grep -c . "$TMP/org-images.txt" || true)" "$own_image /6"
if grep -q -E 'secretKeyRef|secretRef|apiKeySecret|secretName|^ *secret:|SecretRef' "$TMP/org.yaml"; then
  fail "the Organization release names a Secret: $(grep -m 1 -E 'secretKeyRef|secretRef|apiKeySecret|secretName|^ *secret:|SecretRef' "$TMP/org.yaml")"
else
  pass "the Organization release names no Secret (no secretKeyRef, secretRef, apiKeySecret or secret volume)"
fi
is "its one image pull Secret is the registry login every namespace holds" "$(yq -N '.spec.template.spec.imagePullSecrets[]?.name' "$TMP/org.yaml" | tr '\n' ' ')" "ghcr-pull "
is "the Organization release holds no ClusterRole or ClusterRoleBinding" "$(count "$TMP/org.yaml" ClusterRole)$(count "$TMP/org.yaml" ClusterRoleBinding)" "00"

echo "R2 the cluster parts: the combination table"
# clusterCRDs clusterSubstrate clusterAtelet -> the one release name, or refuse.
# '-' leaves the value unset (it then follows cluster). Each accepted row renders
# the CRDs, the Substrate and the node agent exactly as its columns say.
while read -r crds substrate atelet want; do
  args=("${CL[@]}")
  [ "$crds" = - ] || args+=(--set "clusterCRDs=$crds")
  [ "$substrate" = - ] || args+=(--set "clusterSubstrate=$substrate")
  [ "$atelet" = - ] || args+=(--set "clusterAtelet=$atelet")
  row="clusterCRDs=$crds clusterSubstrate=$substrate clusterAtelet=$atelet"
  if [ "$want" = refuse ]; then
    if [ "$crds$substrate$atelet" = falsefalsefalse ]; then msg="the cluster release would render nothing"; else msg="clusterAtelet renders substrate-atelet alone"; fi
    for rel in substrate substrate-atelet substrate-crds; do refuses "$row as $rel" "$msg" "$rel" ate-system "${args[@]}"; done
    continue
  fi
  accepts "$row as $want" "$want" ate-system "${args[@]}"
  has_crds=$([ "$(count "$TMP/accepted.yaml" CustomResourceDefinition)" = 11 ] && echo true || echo false)
  has_sub=$([ "$(get "$TMP/accepted.yaml" Deployment ate-api-server '.metadata.name')" = ate-api-server ] && echo true || echo false)
  has_atelet=$([ "$(get "$TMP/accepted.yaml" DaemonSet atelet '.metadata.name')" = atelet ] && echo true || echo false)
  want_crds=$([ "$crds" = false ] && echo false || echo true); [ "$atelet" != true ] || want_crds=false
  want_sub=$([ "$substrate" = false ] && echo false || echo true); [ "$atelet" != true ] || want_sub=false
  is "$row renders CRDs $want_crds, Substrate $want_sub, node agent $atelet" "$has_crds $has_sub $has_atelet" "$want_crds $want_sub $atelet"
  refuses "$row under another name" "must be named $want, the name the upstream installer gives it, not \"other\"" other ate-system "${args[@]}"
done <<'EOF'
- - false substrate
true true false substrate
true false false substrate-crds
false true false substrate
false false true substrate-atelet
true true true refuse
true false true refuse
false true true refuse
- - true refuse
false false false refuse
EOF

echo "R2 refusals of the modes"
refuses "cluster not a boolean" 'cluster must be true or false, not "maybe"' org "$NS" --set-string cluster=maybe
refuses "clusterCRDs not a boolean" 'clusterCRDs must be true or false, not "yes"' substrate ate-system "${CL[@]}" --set-string clusterCRDs=yes
refuses "clusterSubstrate not a boolean" 'clusterSubstrate must be true or false, not "no"' substrate-crds ate-system "${CL[@]}" --set-string clusterSubstrate=no
refuses "clusterAtelet not a boolean" 'clusterAtelet must be true or false, not "1"' substrate ate-system "${CL[@]}" --set clusterAtelet=1
refuses "clusterAtelet null" 'clusterAtelet must be true or false' substrate ate-system "${CL[@]}" --set clusterAtelet=null
refuses "clusterCRDs in an Organization release" 'clusterCRDs is a value of the cluster release only: it is true while cluster is false' org "$NS" --set clusterCRDs=true
refuses "clusterSubstrate in an Organization release" 'clusterSubstrate is a value of the cluster release only' org "$NS" --set clusterSubstrate=true
refuses "clusterAtelet in an Organization release" 'clusterAtelet is a value of the cluster release only' org "$NS" --set clusterAtelet=true
accepts "clusterCRDs false in an Organization release" org "$NS" --set clusterCRDs=false --set clusterSubstrate=false
is "an Organization release with the cluster parts false renders only its own objects" "$(kinds "$TMP/accepted.yaml")" "$(kinds "$TMP/org.yaml")"
refuses "the Substrate under the node agent's name" 'the cluster release of the Substrate must be named substrate, the name the upstream installer gives it, not "substrate-atelet"' substrate-atelet ate-system "${CL[@]}" --set clusterCRDs=false
refuses "the node agent under the Substrate's name" 'the cluster release of the node agent must be named substrate-atelet, the name the upstream installer gives it, not "substrate"' substrate ate-system "${CL[@]}" --set clusterCRDs=false --set clusterSubstrate=false --set clusterAtelet=true
refuses "the CRDs under the Substrate's name" 'the cluster release of the CRDs alone must be named substrate-crds' substrate ate-system "${CL[@]}" --set clusterSubstrate=false
refuses "the node agent naming another Substrate release" 'substrate-atelet.substrateReleaseName must be substrate, the release whose object names the node agent uses, not "ate"' substrate-atelet ate-system "${CL[@]}" --set clusterCRDs=false --set clusterSubstrate=false --set clusterAtelet=true --set substrate-atelet.substrateReleaseName=ate
refuses "a cluster release outside ate-system" 'the cluster release must be in the namespace ate-system, not "kube-system"' substrate kube-system "${CL[@]}"
refuses "a node agent release outside ate-system" 'the cluster release must be in the namespace ate-system, not "acme"' substrate-atelet "$NS" "${CL[@]}" --set clusterCRDs=false --set clusterSubstrate=false --set clusterAtelet=true
refuses "an Organization release in ate-system" "an Organization release cannot be in ate-system, the namespace of the shared Substrate: install it in the Organization's namespace" org ate-system

echo "R2 refusals of the Organization's values"
for img in controller.image harnessImages.kagent harnessImages.claude harnessImages.codex workerPool.image; do
  refuses "$img not a map" "$img must be {repository, digest}" org "$NS" --set-string "$img=harbor.openova.io/proxy-ghcr/x"
  refuses "$img with a tag" "$img.repository must be <registry>/<path>, with no tag or digest, not \"harbor.openova.io/proxy-ghcr/x:1.0\"" org "$NS" --set "$img.repository=harbor.openova.io/proxy-ghcr/x:1.0"
  refuses "$img without a registry" "$img.repository must be <registry>/<path>" org "$NS" --set "$img.repository=controller"
  refuses "$img with a digest in the repository" "$img.repository must be <registry>/<path>" org "$NS" --set "$img.repository=harbor.openova.io/x@sha256:5d1c898971de419384144894c5406faaf88bcb34fdfd7698d071e9a757136318"
  refuses "$img by a short digest" "$img.digest must be sha256:<64 hex digits>, not \"sha256:5d1c\"" org "$NS" --set "$img.digest=sha256:5d1c"
  refuses "$img without a digest" "$img.digest must be sha256:<64 hex digits>" org "$NS" --set "$img.digest=null"
done
accepts "an image repository with a registry port" org "$NS" --set controller.image.repository=harbor.openova.io:5000/proxy-ghcr/kagent-dev/kagent/controller
refuses "database.service with capitals" 'database.service must be the name of a Service, not "Postgres-RW"' org "$NS" --set database.service=Postgres-RW
refuses "database.service empty" 'database.service must be the name of a Service, not ""' org "$NS" --set-string database.service=
refuses "database.namespace not a name" 'database.namespace must be a namespace name or empty, not "db.ns"' org "$NS" --set database.namespace=db.ns
refuses "database.port 0" 'database.port must be a port number, not "0"' org "$NS" --set database.port=0
refuses "database.port 65536" 'database.port must be a port number, not "65536"' org "$NS" --set database.port=65536
refuses "database.port a word" 'database.port must be a port number, not "pg"' org "$NS" --set database.port=pg
accepts "database.port 65535" org "$NS" --set database.port=65535
refuses "database.name with a dash" 'database.name must be a database name of ^[a-z_][a-z0-9_]{0,62}$, not "kagent-db"' org "$NS" --set database.name=kagent-db
refuses "database.name of 64 characters" 'database.name must be a database name' org "$NS" --set "database.name=k$(printf 'a%.0s' $(seq 1 63))"
accepts "database.name of 63 characters" org "$NS" --set "database.name=k$(printf 'a%.0s' $(seq 1 62))"
refuses "modelGateway.url over https" 'modelGateway.url must be http://<service>.<namespace>.svc.cluster.local:<port>/<path>, not "https://model-gateway.model-gateway.svc.cluster.local:8080/v1"' org "$NS" --set modelGateway.url=https://model-gateway.model-gateway.svc.cluster.local:8080/v1
refuses "modelGateway.url outside the cluster" 'modelGateway.url must be http://' org "$NS" --set modelGateway.url=http://api.example.com:8080/v1
refuses "modelGateway.url without a port" 'modelGateway.url must be http://' org "$NS" --set modelGateway.url=http://model-gateway.model-gateway.svc.cluster.local/v1
refuses "modelGateway.url without a path" 'modelGateway.url must be http://' org "$NS" --set modelGateway.url=http://model-gateway.model-gateway.svc.cluster.local:8080
refuses "toolServer.url not a Service" 'toolServer.url must be http://<service>.<namespace>.svc.cluster.local:<port>/<path>, not "http://mcp:8080/mcp"' org "$NS" --set toolServer.url=http://mcp:8080/mcp
refuses "toolServer.podLabels empty" "toolServer.podLabels must name at least one label of the tool server's Pods: the controller's egress admits those Pods only" org "$NS" -f "$(edited '.toolServer.podLabels = {}')" --set toolServer.podLabels.app\\.kubernetes\\.io/instance=null
refuses "toolServer.podLabels a string" "toolServer.podLabels must name at least one label" org "$NS" --set-string toolServer.podLabels=openova-mcp
TR="telemetry.tracesURL must be http://<service>.<namespace>.svc.cluster.local:<port> of the cluster's OpenTelemetry collector, with no path, not"
refuses "telemetry.tracesURL over https" "$TR \"https://opentelemetry-opentelemetry-collector.opentelemetry.svc.cluster.local:4317\"" org "$NS" --set telemetry.tracesURL=https://opentelemetry-opentelemetry-collector.opentelemetry.svc.cluster.local:4317
refuses "telemetry.tracesURL by the short Service name" "$TR \"http://opentelemetry-opentelemetry-collector.opentelemetry.svc:4317\"" org "$NS" --set telemetry.tracesURL=http://opentelemetry-opentelemetry-collector.opentelemetry.svc:4317
refuses "telemetry.tracesURL with a path" "$TR \"http://opentelemetry-opentelemetry-collector.opentelemetry.svc.cluster.local:4318/v1/traces\"" org "$NS" --set telemetry.tracesURL=http://opentelemetry-opentelemetry-collector.opentelemetry.svc.cluster.local:4318/v1/traces
refuses "telemetry.tracesURL without a port" "$TR \"http://opentelemetry-opentelemetry-collector.opentelemetry.svc.cluster.local\"" org "$NS" --set telemetry.tracesURL=http://opentelemetry-opentelemetry-collector.opentelemetry.svc.cluster.local
refuses "telemetry.tracesURL on port 0" "$TR \"http://otel.obs.svc.cluster.local:0\"" org "$NS" --set telemetry.tracesURL=http://otel.obs.svc.cluster.local:0
refuses "telemetry.tracesURL on port 65536" "$TR \"http://otel.obs.svc.cluster.local:65536\"" org "$NS" --set telemetry.tracesURL=http://otel.obs.svc.cluster.local:65536
refuses "telemetry.tracesURL empty" "$TR \"\"" org "$NS" --set-string telemetry.tracesURL=
refuses "telemetry removed" "$TR \"\"" org "$NS" -f "$(edited '.telemetry = null')"
refuses "telemetry a string" "$TR \"\"" org "$NS" --set-string telemetry=otel
accepts "telemetry.tracesURL on port 65535" org "$NS" --set telemetry.tracesURL=http://otel.obs.svc.cluster.local:65535
is "port 65535 reaches the traces of the controller and of the runtimes" \
  "$(get "$TMP/accepted.yaml" ConfigMap kagent-controller '.data["controller.yaml"]' | yq -N '.telemetry.traces.endpoint + " " + .runtimeDefaults.telemetry.traces.endpoint')" \
  "http://otel.obs.svc.cluster.local:65535 http://otel.obs.svc.cluster.local:65535"
refuses "aliases empty" 'aliases must list 1 to 16 model aliases' org "$NS" -f "$(edited '.aliases = []')"
refuses "aliases a string" 'aliases must list 1 to 16 model aliases' org "$NS" --set-string aliases=agent-default
refuses "17 aliases" 'aliases must list 1 to 16 model aliases' org "$NS" -f "$(edited '.aliases = ["a00","a01","a02","a03","a04","a05","a06","a07","a08","a09","a10","a11","a12","a13","a14","a15","a16"] | .conformanceProbe.alias = "a00"')"
accepts "16 aliases" org "$NS" -f "$(edited '.aliases = ["a00","a01","a02","a03","a04","a05","a06","a07","a08","a09","a10","a11","a12","a13","a14","a15"] | .conformanceProbe.alias = "a00"')"
is "16 aliases give 16 ModelConfigs" "$(count "$TMP/accepted.yaml" ModelConfig)" "16"
refuses "an alias with capitals" 'aliases: the name "Agent-default" does not match ^[a-z][a-z0-9-]{0,30}[a-z0-9]$' org "$NS" -f "$(edited '.aliases[0] = "Agent-default"')"
refuses "an alias ending in a dash" 'aliases: the name "agent-" does not match' org "$NS" -f "$(edited '.aliases[0] = "agent-"')"
refuses "an alias of one character" 'aliases: the name "a" does not match' org "$NS" -f "$(edited '.aliases[0] = "a"')"
refuses "an alias of 33 characters" "aliases: the name \"a$(printf 'b%.0s' $(seq 1 32))\" does not match" org "$NS" -f "$(edited ".aliases[0] = \"a$(printf 'b%.0s' $(seq 1 32))\"")"
accepts "an alias of 32 characters" org "$NS" -f "$(edited ".aliases[0] = \"a$(printf 'b%.0s' $(seq 1 31))\"")"
refuses "an alias that is a number" 'aliases: the name "7" does not match' org "$NS" -f "$(edited '.aliases[0] = 7')"
refuses "an alias listed twice" 'aliases: agent-fast is listed twice' org "$NS" -f "$(edited '.aliases[0] = "agent-fast"')"
refuses "the probe's alias not an alias" 'conformanceProbe.alias must be one of aliases, not "agent-slow"' org "$NS" --set conformanceProbe.alias=agent-slow
refuses "the probe's alias removed from aliases" 'conformanceProbe.alias must be one of aliases, not "conformance-echo"' org "$NS" -f "$(edited '.aliases = ["agent-default"]')"
refuses "callers a map" 'callers must be a list of {namespace, podLabels}' org "$NS" -f "$(edited '.callers = {"namespace": "catalyst-system"}')"
refuses "a caller without labels" 'callers: every entry must be {namespace, podLabels} with a namespace name and at least one label, not {"namespace":"catalyst-system"}' org "$NS" -f "$(edited '.callers = [{"namespace": "catalyst-system"}]')"
refuses "a caller with empty labels" 'callers: every entry must be {namespace, podLabels}' org "$NS" -f "$(edited '.callers = [{"namespace": "catalyst-system", "podLabels": {}}]')"
refuses "a caller without a namespace" 'callers: every entry must be {namespace, podLabels}' org "$NS" -f "$(edited '.callers = [{"podLabels": {"app": "x"}}]')"
refuses "a caller with a bad namespace" 'callers: every entry must be {namespace, podLabels}' org "$NS" -f "$(edited '.callers = [{"namespace": "Catalyst_System", "podLabels": {"app": "x"}}]')"
refuses "a caller that is a string" 'callers: every entry must be {namespace, podLabels}' org "$NS" -f "$(edited '.callers = ["catalyst-system"]')"
refuses "a caller with another field" 'callers: ports is not a field of a caller (namespace, podLabels)' org "$NS" -f "$(edited '.callers = [{"namespace": "catalyst-system", "podLabels": {"app": "x"}, "ports": [8083]}]')"
accepts "no caller" org "$NS" -f "$(edited '.callers = []')"
is "with no caller the controller admits its workers only" "$(get "$TMP/accepted.yaml" CiliumNetworkPolicy kagent-controller '.spec.ingress | length')" "1"
refuses "auth.mode open" 'auth.mode must be trusted-proxy or insecure, not "open"' org "$NS" --set auth.mode=open
refuses "auth not a map" 'auth must be {mode, trustedProxy}, not "x"' org "$NS" --set auth=x
refuses "auth.trustedProxy a string" 'auth.trustedProxy must be {namespace, podLabels} or {}, not "x"' org "$NS" --set auth.trustedProxy=x
refuses "auth.trustedProxy with auth.mode insecure" 'auth.trustedProxy applies to auth.mode trusted-proxy only' org "$NS" --set auth.mode=insecure --set auth.trustedProxy.namespace=proxy --set auth.trustedProxy.podLabels.app=verifier
refuses "auth.trustedProxy without labels" 'auth.trustedProxy must name the verifier as {namespace, podLabels} with a namespace name and at least one label, not {"namespace":"proxy"}' org "$NS" --set auth.trustedProxy.namespace=proxy
refuses "auth.trustedProxy with a bad namespace" 'auth.trustedProxy must name the verifier as {namespace, podLabels}' org "$NS" --set auth.trustedProxy.namespace=Bad_Ns --set auth.trustedProxy.podLabels.app=verifier
refuses "auth.trustedProxy with another field" 'auth.trustedProxy: ports is not a field of the verifier (namespace, podLabels)' org "$NS" -f "$(edited '.auth.trustedProxy = {"namespace": "proxy", "podLabels": {"app": "verifier"}, "ports": [8083]}')"
refuses "database.create a word" 'database.create must be true or false, not "yes"' org "$NS" --set-string database.create=yes
refuses "database.create with a namespace" "database.create makes the database in the Organization's namespace on port 5432" org "$NS" --set database.create=true --set database.namespace=db
refuses "database.create with another port" "database.create makes the database in the Organization's namespace on port 5432" org "$NS" --set database.create=true --set database.port=6432
refuses "database.cluster.image without a path" 'database.cluster.image must be {repository, tag} with a path under the registry and a tag, not' org "$NS" --set database.cluster.image.repository=postgresql
refuses "database.cluster.image with a registry" 'database.cluster.image must be {repository, tag} with a path under the registry and a tag, not' org "$NS" --set database.cluster.image.repository=registry.example/a/b
refuses "global.imageRegistry with a path" 'global.imageRegistry must be a registry host or empty, not' org "$NS" --set global.imageRegistry=registry.example/x
refuses "database.cluster.instances 0" 'database.cluster.instances must be a whole number from 1 to 9, not "0"' org "$NS" --set database.cluster.instances=0
refuses "database.cluster.storage without a unit" 'database.cluster.storage must be a size such as 5Gi, not "5"' org "$NS" --set-string database.cluster.storage=5
refuses "controller.resources empty" 'controller.resources must state the requests of the container' org "$NS" -f "$(edited '.controller.resources = null')"
refuses "workerPool.namespace another namespace" "workerPool.namespace must be empty (the Organization's namespace) or ate-system, not \"other\"" org "$NS" --set workerPool.namespace=other
refuses "workerPool.replicas 0" 'workerPool.replicas must be a whole number from 1 to 10, not "0"' org "$NS" --set workerPool.replicas=0
refuses "workerPool.replicas 11" 'workerPool.replicas must be a whole number from 1 to 10, not "11"' org "$NS" --set workerPool.replicas=11
refuses "workerPool.replicas a fraction" 'workerPool.replicas must be a whole number from 1 to 10, not "1.5"' org "$NS" --set workerPool.replicas=1.5
refuses "workerPool.replicas a word" 'workerPool.replicas must be a whole number from 1 to 10, not "two"' org "$NS" --set workerPool.replicas=two
refuses "networkPolicy.enabled not a boolean" 'networkPolicy.enabled must be true or false, not "yes"' org "$NS" --set-string networkPolicy.enabled=yes

NA=(substrate-crds ate-system --set cluster=true --set clusterSubstrate=false --set)
refuses "namespaceAdmission.ownRegistryHost with a path" 'namespaceAdmission.ownRegistryHost must be a registry host with an optional port, not "registry.example/x"' "${NA[@]}" namespaceAdmission.ownRegistryHost=registry.example/x
refuses "an earlier worker image by a tag" 'the digest of a worker image must be sha256:<64 hex digits>, not "v1.0.0"' "${NA[@]}" 'namespaceAdmission.previousWorkerDigests={v1.0.0}'
refuses "the worker image by no digest in the policy" 'the digest of a worker image must be sha256:<64 hex digits>, not "latest"' "${NA[@]}" workerPool.image.digest=latest
refuses "the worker image with a tag in the policy" 'workerPool.image.repository must be <registry>/<path>, with no tag or digest, not "registry.example/x:1"' "${NA[@]}" workerPool.image.repository=registry.example/x:1
refuses "a part's image without a registry in the policy" 'of rustfs names no registry and repository' "${NA[@]}" substrate.images.rustfs=rustfs

# Every refusal of _helpers.tpl has a case above: the longest fixed part of each
# message must appear in the collected errors.
sed -n -e 's/^.*{{- fail (printf "\([^"]*\)".*$/\1/p' -e 's/^.*{{- fail "\([^"]*\)".*$/\1/p' "$CHART_DIR/templates/_helpers.tpl" > "$TMP/formats.txt"
is "every refusal of _helpers.tpl is read as one message" "$(wc -l < "$TMP/formats.txt" | tr -d ' ')" "$(grep -c -F '{{- fail ' "$CHART_DIR/templates/_helpers.tpl")"
awk -F '%[sqd]' '{ best = ""; for (i = 1; i <= NF; i++) if (length($i) > length(best)) best = $i; print best }' "$TMP/formats.txt" > "$TMP/parts.txt"
untested=0
while IFS= read -r part; do
  if ! grep -q -F -- "$part" "$TMP/refusals.err"; then fail "the refusal of _helpers.tpl with '$part' has no case in R2"; untested=1; fi
done < "$TMP/parts.txt"
[ "$untested" = 1 ] || pass "each of the $(wc -l < "$TMP/formats.txt" | tr -d ' ') refusals of _helpers.tpl has a case in R2"

echo "R3 the Organization's values reach its objects"
O="$TMP/org.yaml"
get "$O" ConfigMap kagent-controller '.data["controller.yaml"]' > "$TMP/controller.yaml"
cfg() { yq -N "$1" "$TMP/controller.yaml"; }
is "the controller watches its own namespace only" "$(cfg '.kubernetes.namespace')/$(cfg '.kubernetes.watchNamespaces | length')/$(cfg '.kubernetes.watchNamespaces[0]')" "$NS/1/$NS"
is "the controller's database URLs are files of the ConfigMap kagent-database" "$(cfg '.database.owner.urlFile') $(cfg '.database.readWrite.urlFile')" "/etc/kagent-database/owner-url /etc/kagent-database/readwrite-url"
is "the controller's address is its Service in the Organization's namespace" "$(cfg '.gateway.publicUrl') $(cfg '.push.issuer') $(cfg '.runtimeDefaults.controlPlaneUrl')" \
  "http://kagent-controller.$NS.svc.cluster.local:8083 http://kagent-controller.$NS.svc.cluster.local:8083 http://kagent-controller.$NS.svc.cluster.local:8083"
is "the kagent harness's built-in tools are off" "$(cfg '.runtimeDefaults.builtinTools.disableBash') $(cfg '.runtimeDefaults.builtinTools.disableFileSearch') $(cfg '.runtimeDefaults.builtinTools.disableAskUser')" "true true true"
# The collector is the Service of kit slot 20 (bp-opentelemetry), OTLP gRPC on 4317.
otel="$(yq -N 'select(.kind == "HelmRelease") | "http://" + .spec.releaseName + "-opentelemetry-collector." + .spec.targetNamespace + ".svc.cluster.local:4317"' "$REPO/clusters/_template/bootstrap-kit/20-opentelemetry.yaml")"
is "kit slot 20 installs the collector as opentelemetry in the namespace opentelemetry" "$otel" "http://opentelemetry-opentelemetry-collector.opentelemetry.svc.cluster.local:4317"
is "the controller and the agent runtimes export their traces over OTLP gRPC to that collector" \
  "$(cfg '.telemetry.traces.endpoint + " " + .telemetry.traces.protocol + " " + .runtimeDefaults.telemetry.traces.endpoint + " " + .runtimeDefaults.telemetry.traces.protocol')" "$otel grpc $otel grpc"
is "traces are the one signal, with an endpoint and a protocol only" \
  "$(cfg '[.telemetry, .runtimeDefaults.telemetry] | .[] | keys | join(",")' | tr '\n' ' ')$(cfg '[.telemetry.traces, .runtimeDefaults.telemetry.traces] | .[] | keys | join(",")' | tr '\n' ' ')" \
  "traces traces endpoint,protocol endpoint,protocol "
for h in kagent claude codex; do
  is "harnessImages.$h reaches the controller" "$(cfg ".harnessImages.$h")" "$(yq -N ".harnessImages.$h.repository + \"@\" + .harnessImages.$h.digest" "$V")"
done
pg="/run/postgres.podcert.ate.dev"
for u in owner readwrite; do
  is "the $u URL is the user's, by Pod Certificate, with no password" "$(get "$O" ConfigMap kagent-database ".data[\"$u-url\"]")" \
    "postgres://kagent_${u}_user@postgres-rw.$NS.svc.cluster.local:5432/kagent?sslmode=verify-full&sslcert=$pg/kagent_${u}_user.pem&sslkey=$pg/kagent_${u}_user.pem&sslrootcert=$pg/trust-bundle.pem"
done
accepts "another database" org "$NS" --set database.service=pg-rw --set database.namespace=db --set database.port=6432 --set database.name=sessions
is "the database values reach the URL" "$(get "$TMP/accepted.yaml" ConfigMap kagent-database '.data["readwrite-url"]')" \
  "postgres://kagent_readwrite_user@pg-rw.db.svc.cluster.local:6432/sessions?sslmode=verify-full&sslcert=$pg/kagent_readwrite_user.pem&sslkey=$pg/kagent_readwrite_user.pem&sslrootcert=$pg/trust-bundle.pem"
cp "$TMP/accepted.yaml" "$TMP/db.yaml"
pod() { get "$O" Deployment kagent-controller ".spec.template.spec | $1"; }
is "the controller runs its image by digest" "$(pod '.containers[0].image')" "$(yq -N '.controller.image.repository + "@" + .controller.image.digest' "$V")"
is "the controller runs one container, with one sidecar" "$(pod '.containers | length')/$(pod '.initContainers | length')/$(pod '.initContainers[0].name')/$(pod '.initContainers[0].restartPolicy')" "1/1/api-without-secrets/Always"
is "the controller's environment is its kubeconfig and the Pod's own fields only" "$(pod '.containers[0].env[].name' | tr '\n' ' ')/$(pod '.containers[0].env[] | select(has("valueFrom")) | .valueFrom.fieldRef.fieldPath' | grep -c . || true)/$(pod '.containers[0].envFrom | length')" "KUBECONFIG K8S_POD_NAME K8S_POD_UID K8S_NODE_NAME /3/0"
# The controller reaches the Kubernetes API through its sidecar alone: the file
# KUBECONFIG names is a key of the ConfigMap it mounts, and its one server is the
# address the sidecar listens on.
get "$O" ConfigMap kagent-controller '.data["kubeconfig"]' > "$TMP/kubeconfig.yaml"
is "KUBECONFIG is the key kubeconfig of the controller's ConfigMap" "$(pod '.containers[0].env[] | select(.name == "KUBECONFIG") | .value')" "/etc/kagent/kubeconfig"
api="$(yq -N '.clusters[0].cluster.server' "$TMP/kubeconfig.yaml")"
is "the controller's kubeconfig names the sidecar's loopback address, the release's namespace and no credential" \
  "$api $(yq -N '(.clusters | length | tostring) + "/" + .["current-context"] + "/" + .contexts[0].name + "/" + .contexts[0].context.namespace + "/" + (has("users") | tostring)' "$TMP/kubeconfig.yaml")" "http://127.0.0.1:8001 1/pod/pod/$NS/false"
is "the sidecar serves that address and its health on its own port" "$(pod '.initContainers[0].args | join(" ")') $(pod '.initContainers[0].startupProbe.httpGet | .path + ":" + .port') $(pod '.initContainers[0].ports[0] | .name + "=" + (.containerPort | tostring)')" \
  "api-without-secrets --listen=${api#http://} --health=:8002 /healthz:api-health api-health=8002"
is "the sidecar runs the platform's own image and mounts nothing" "$(pod '.initContainers[0].image') $(pod '.initContainers[0].volumeMounts | length') $(pod '.initContainers[0].env | length')" "$own_image 0 0"
is "the sidecar runs with no privilege" "$(pod '.initContainers[0].securityContext | (.allowPrivilegeEscalation | tostring) + " " + (.readOnlyRootFilesystem | tostring) + " " + .capabilities.drop[0]')" "false true ALL"
is "the database credential is one Pod Certificate per user" \
  "$(pod '.volumes[] | select(.name == "postgres-client-certificate") | .projected.sources[] | select(has("podCertificate")) | .podCertificate | .signerName + " " + .userAnnotations["postgres.podcert.ate.dev/username"] + " " + .credentialBundlePath' | tr '\n' ';')" \
  "postgres.podcert.ate.dev/identity kagent_owner_user kagent_owner_user.pem;postgres.podcert.ate.dev/identity kagent_readwrite_user kagent_readwrite_user.pem;"
is "the database server is checked against the service-DNS trust bundle" \
  "$(pod '.volumes[] | select(.name == "postgres-client-certificate") | .projected.sources[] | select(has("clusterTrustBundle")) | .clusterTrustBundle | .signerName + " " + .path')" "servicedns.podcert.ate.dev/identity trust-bundle.pem"
is "the controller reaches the Substrate with its own Pod Certificate" "$(pod '.volumes[] | select(.name == "substrate-podidentity") | .projected.sources[0].podCertificate.signerName')" "podidentity.podcert.ate.dev/identity"
is "the controller's volumes are ConfigMaps and projected certificates only" "$(pod '.volumes[] | keys | .[]' | grep -v -x -E 'name|configMap|projected' | sort -u | tr '\n' ' ')" ""
is "every mount of the controller is read-only" "$(pod '.containers[0].volumeMounts[] | .mountPath + "=" + (.readOnly | tostring)' | tr '\n' ' ')" \
  "/etc/kagent=true /etc/kagent-database=true /run/postgres.podcert.ate.dev=true /run/substrate-servicedns=true /run/substrate-podidentity=true "
is "the controller runs as non-root with no privilege" "$(pod '.securityContext.runAsNonRoot') $(pod '.containers[0].securityContext.allowPrivilegeEscalation') $(pod '.containers[0].securityContext.readOnlyRootFilesystem') $(pod '.containers[0].securityContext.capabilities.drop[0]')" "true false true ALL"
is "the controller's ServiceAccount is kagent-controller" "$(pod '.serviceAccountName')" "kagent-controller"
is "the Service selects the controller's Pods" "$(get "$O" Service kagent-controller '.spec.selector | to_entries | .[] | .key + "=" + .value' | tr '\n' ' ')" \
  "$(get "$O" Deployment kagent-controller '.spec.template.metadata.labels | to_entries | .[] | select(.key != "policy.cilium.io/enforced" and .key != "catalyst.openova.io/blueprint") | .key + "=" + .value' | tr '\n' ' ')"
is "the Service is ClusterIP on 8083 alone" "$(get "$O" Service kagent-controller '.spec.type + " " + (.spec.ports | length | tostring) + " " + (.spec.ports[0].port | tostring)')" "ClusterIP 1 8083"
is "one ModelConfig per alias, of the same name" "$(names "$O" ModelConfig)" "$(yq -N '.aliases[]' "$V" | sort | tr '\n' ' ')"
is "every ModelConfig names its alias, on the model gateway, with the caller's token" \
  "$(yq -N 'select(.kind == "ModelConfig") | (.metadata.name == .spec.model | tostring) + " " + .spec.provider + " " + .spec.openAI.baseUrl + " " + (.spec.tokenPassthrough | tostring)' "$O" | sort -u)" \
  "true OpenAI $(yq -N '.modelGateway.url' "$V") true"
is "the RemoteMCPServer is the tool server, with the caller's token and no discovery" \
  "$(get "$O" RemoteMCPServer openova-mcp '.spec.url + " " + (.spec.tokenPassthrough | tostring) + " " + .metadata.labels["kagent.dev/discovery"]')" "$(yq -N '.toolServer.url' "$V") true disabled"
accepts "other aliases, gateway and tool server" org "$NS" -f "$(edited '.aliases = ["agent-x", "conformance-echo"] | .modelGateway.url = "http://mg.models.svc.cluster.local:9090/v1" | .toolServer.url = "http://mcp.tools.svc.cluster.local:7000/mcp" | .toolServer.podLabels = {"app": "mcp"}')" --set toolServer.podLabels.app\\.kubernetes\\.io/instance=null
cp "$TMP/accepted.yaml" "$TMP/moved.yaml"
is "the ModelConfigs follow aliases and modelGateway.url" "$(yq -N 'select(.kind == "ModelConfig") | .metadata.name + "=" + .spec.openAI.baseUrl' "$TMP/moved.yaml" | sort | tr '\n' ' ')" \
  "agent-x=http://mg.models.svc.cluster.local:9090/v1 conformance-echo=http://mg.models.svc.cluster.local:9090/v1 "
is "the RemoteMCPServer follows toolServer.url" "$(get "$TMP/moved.yaml" RemoteMCPServer openova-mcp '.spec.url')" "http://mcp.tools.svc.cluster.local:7000/mcp"
is "the probe runs on the Harness kagent-default with the probe's alias and the one tool list_applications" \
  "$(get "$O" Agent conformance-probe '.spec.harnessRef.name + " " + .spec.template.ref.name') $(get "$O" AgentTemplate conformance-probe '.spec.modelConfig.name + " " + .spec.tools[0].mcp.server.kind + "/" + .spec.tools[0].mcp.server.name + " " + (.spec.tools | length | tostring) + " " + (.spec.tools[0].mcp.tools | join(","))')" \
  "kagent-default conformance-probe conformance-echo RemoteMCPServer/openova-mcp 1 list_applications"
accepts "the probe on another alias" org "$NS" --set conformanceProbe.alias=agent-fast
is "the probe follows conformanceProbe.alias" "$(get "$TMP/accepted.yaml" AgentTemplate conformance-probe '.spec.modelConfig.name')" "agent-fast"
is "the Harness runs its workers in the WorkerPool kagent-default" "$(get "$O" Harness kagent-default '.spec.substrate.workerPoolRef.name')" "kagent-default"
is "the WorkerPool runs the worker image by digest, in gVisor" "$(get "$O" WorkerPool kagent-default '.spec.workerImage + " " + ([.spec[] | select(tag == "!!seq") | .[] | select(has("configRef")) | .name] | .[0]) + " " + .spec.template.serviceAccountName')" \
  "$(yq -N '.workerPool.image.repository + "@" + .workerPool.image.digest' "$V") gvisor kagent-default"

echo "R4 the fence"
cnp() { get "$1" CiliumNetworkPolicy "$2" "$3"; }
is "the controller's policy selects the controller's Pods" "$(cnp "$O" kagent-controller '.spec.endpointSelector.matchLabels | to_entries | .[] | .key + "=" + .value' | tr '\n' ' ')" \
  "$(get "$O" Service kagent-controller '.spec.selector | to_entries | .[] | .key + "=" + .value' | tr '\n' ' ')"
# admits <file>: every selector of the controller's ingress, in order.
admits() { cnp "$1" kagent-controller '.spec.ingress[].fromEndpoints[] | ((select(has("matchLabels")) | .matchLabels | to_entries | .[] | .key + "=" + .value), (select(has("matchExpressions")) | .matchExpressions[] | .key + " " + .operator))' | tr '\n' ' '; }
WORKERS="k8s:io.kubernetes.pod.namespace=$NS k8s:ate.dev/worker-pool Exists "
is "callers is empty and no verifier is named by default" "$(yq -N '.callers | length' "$V")/$(yq -N '.auth.trustedProxy | length' "$V")" "0/0"
is "by default the controller admits the workers of its own namespace alone" "$(admits "$O")" "$WORKERS"
is "the controller admits port 8083 alone" "$(cnp "$O" kagent-controller '.spec.ingress[].toPorts[].ports[] | .port + "/" + .protocol' | sort -u | tr '\n' ' ')" "8083/TCP "
is "every ingress rule names its ports" "$(cnp "$O" kagent-controller '[.spec.ingress[] | select(has("toPorts"))] | length')/$(cnp "$O" kagent-controller '.spec.ingress | length')" "1/1"
accepts "a verifier named" org "$NS" --set auth.trustedProxy.namespace=proxy --set auth.trustedProxy.podLabels.app=verifier
is "a named verifier is admitted on 8083 by exactly its selector, beside the workers" "$(admits "$TMP/accepted.yaml")/$(cnp "$TMP/accepted.yaml" kagent-controller '[.spec.ingress[] | select(.toPorts[0].ports[0].port == "8083")] | length')" \
  "k8s:io.kubernetes.pod.namespace=proxy k8s:app=verifier $WORKERS/2"
accepts "a caller listed" org "$NS" -f "$(edited '.callers = [{"namespace": "catalyst-system", "podLabels": {"app.kubernetes.io/name": "catalyst-api"}}]')"
is "a listed caller is admitted by its selector, and no verifier when none is named" "$(admits "$TMP/accepted.yaml")" \
  "k8s:io.kubernetes.pod.namespace=catalyst-system k8s:app.kubernetes.io/name=catalyst-api $WORKERS"
accepts "the Organization release in another namespace" org other
is "another Organization's controller admits its own namespace's workers alone, never acme's" "$(admits "$TMP/accepted.yaml")" "k8s:io.kubernetes.pod.namespace=other k8s:ate.dev/worker-pool Exists "
is "the controller dials DNS, the API, the Substrate, the database, the gateway, the tool server and the collector" \
  "$(cnp "$O" kagent-controller '.spec.egress[] | ((.toEndpoints[0].matchLabels["k8s:io.kubernetes.pod.namespace"] // .toEntities[0]) + ":" + ([.toPorts[].ports[].port] | join(",")))' | tr '\n' ' ')" \
  "kube-system:53,53 kube-apiserver:443,6443 ate-system:443 ate-system:8443 $NS:5432 model-gateway:8080 catalyst-system:8080 opentelemetry:4317 "
is "the controller's egress has no CIDR, FQDN, Service or entity rule beyond the API server" \
  "$(cnp "$O" kagent-controller '.spec.egress[] | keys | .[]' | grep -v -x -E 'toEndpoints|toPorts|toEntities' | sort -u | tr '\n' ' ')$(cnp "$O" kagent-controller '.spec.egress[].toEntities[]')" "kube-apiserver"
is "the gateway and the tool server are admitted in any cluster of the mesh, by Pod label" \
  "$(for i in 5 6; do cnp "$O" kagent-controller ".spec.egress[$i].toEndpoints[] | ((select(has(\"matchLabels\")) | .matchLabels | to_entries | .[] | select(.key != \"k8s:io.kubernetes.pod.namespace\") | .key + \"=\" + .value), (select(has(\"matchExpressions\")) | .matchExpressions[] | .key + \" \" + .operator))"; done | tr '\n' ' ')$(cnp "$O" kagent-controller '.spec.egress | length')" \
  "k8s:catalyst.openova.io/model-plane=gateway io.cilium.k8s.policy.cluster Exists k8s:app.kubernetes.io/instance=openova-mcp io.cilium.k8s.policy.cluster Exists 8"
is "the database egress follows the database values" "$(cnp "$TMP/db.yaml" kagent-controller '.spec.egress[4] | .toEndpoints[0].matchLabels["k8s:io.kubernetes.pod.namespace"] + ":" + .toPorts[0].ports[0].port')" "db:6432"
is "the gateway and tool-server egress follow their URLs and labels" \
  "$(cnp "$TMP/moved.yaml" kagent-controller '.spec.egress[5,6] | .toEndpoints[0].matchLabels["k8s:io.kubernetes.pod.namespace"] + ":" + .toPorts[0].ports[0].port' | tr '\n' ' ')$(cnp "$TMP/moved.yaml" kagent-controller '.spec.egress[6].toEndpoints[0].matchLabels | to_entries | .[1] | .key + "=" + .value')" \
  "models:9090 tools:7000 k8s:app=mcp"
is "the workers' policy selects the workers" "$(cnp "$O" kagent-workers '.spec.endpointSelector.matchExpressions[] | .key + " " + .operator')" "ate.dev/worker-pool Exists"
is "the workers admit the Substrate's router on 8443 alone" "$(cnp "$O" kagent-workers '.spec.ingress[] | .fromEndpoints[0].matchLabels["k8s:io.kubernetes.pod.namespace"] + "/" + .fromEndpoints[0].matchLabels["k8s:app"] + ":" + .toPorts[0].ports[0].port' | tr '\n' ' ')" "ate-system/atenet-router:8443 "
is "the workers dial DNS, the egress gateway, the controller and the collector" "$(cnp "$O" kagent-workers '.spec.egress[] | (.toEndpoints[0].matchLabels["k8s:app"] // .toEndpoints[0].matchLabels["k8s:k8s-app"] // .toEndpoints[0].matchLabels["app.kubernetes.io/component"] // .toEndpoints[0].matchLabels["k8s:io.kubernetes.pod.namespace"]) + ":" + ([.toPorts[].ports[].port] | join(","))' | tr '\n' ' ')" \
  "kube-dns:53,53 atenet-egress:8443 controller:8083 opentelemetry:4317 "
# collector <file>: the controller's and the workers' rule to the collector, as
# selectors/keys of the selector/labels/ports.
collector() { for p in kagent-controller:7 kagent-workers:3; do cnp "$1" "${p%:*}" ".spec.egress[${p#*:}] | (.toEndpoints | length | tostring) + \"/\" + (.toEndpoints[0] | keys | join(\",\")) + \"/\" + (.toEndpoints[0].matchLabels | to_entries | .[] | .key + \"=\" + .value) + \"/\" + ([.toPorts[].ports[] | .port + \"/\" + .protocol] | join(\",\"))"; done | tr '\n' ' '; }
is "the collector is reached by its namespace alone, on its port, with no cluster term (the local collector)" "$(collector "$O")" \
  "1/matchLabels/k8s:io.kubernetes.pod.namespace=opentelemetry/4317/TCP 1/matchLabels/k8s:io.kubernetes.pod.namespace=opentelemetry/4317/TCP "
accepts "the collector elsewhere" org "$NS" --set telemetry.tracesURL=http://otel.obs.svc.cluster.local:14317
is "the collector's rules follow telemetry.tracesURL" "$(collector "$TMP/accepted.yaml")" \
  "1/matchLabels/k8s:io.kubernetes.pod.namespace=obs/14317/TCP 1/matchLabels/k8s:io.kubernetes.pod.namespace=obs/14317/TCP "
is "the traces of the controller and of the runtimes follow telemetry.tracesURL" \
  "$(get "$TMP/accepted.yaml" ConfigMap kagent-controller '.data["controller.yaml"]' | yq -N '.telemetry.traces.endpoint + " " + .runtimeDefaults.telemetry.traces.endpoint')" \
  "http://otel.obs.svc.cluster.local:14317 http://otel.obs.svc.cluster.local:14317"
is "the controller's Pods and the workers are enforced" "$(get "$O" Deployment kagent-controller '.spec.template.metadata.labels["policy.cilium.io/enforced"]') $(get "$O" WorkerPool kagent-default '.spec.template.labels["policy.cilium.io/enforced"]')" "true true"
accepts "networkPolicy.enabled false" org "$NS" --set networkPolicy.enabled=false
is "networkPolicy.enabled false renders no policy" "$(count "$TMP/accepted.yaml" CiliumNetworkPolicy)" "0"

echo "R5 RBAC"
is "the Organization release's Roles" "$(names "$O" Role)" "kagent-leader-election-role kagent-management-role kagent-reconciliation-role "
is "no Role names Secrets" "$(yq -N 'select(.kind == "Role") | .rules[].resources[]' "$O" | grep -c '^secrets' || true)" "0"
is "the reconciliation Role reads the ConfigMaps and Services the controller watches" "$(get "$O" Role kagent-reconciliation-role '.rules[] | select(.apiGroups[0] == "") | (.resources | join(",")) + ":" + (.verbs | join(","))')" "configmaps,services:get,list,watch"
is "no Role holds a wildcard" "$(yq -N 'select(.kind == "Role") | .rules[] | (.verbs[], .resources[], .apiGroups[])' "$O" | grep -c -F '*' || true)" "0"
is "every RoleBinding binds a Role of this release to the controller's ServiceAccount" \
  "$(yq -N 'select(.kind == "RoleBinding") | .roleRef.kind + " " + (.subjects | length | tostring) + " " + .subjects[0].kind + "/" + .subjects[0].namespace + "/" + .subjects[0].name' "$O" | sort -u)" "Role 1 ServiceAccount/$NS/kagent-controller"
is "the bound Roles are the release's" "$(yq -N 'select(.kind == "RoleBinding") | .roleRef.name' "$O" | sort | tr '\n' ' ')" "$(names "$O" Role)"
accepts "workerPool.replicas 10" org "$NS" --set workerPool.replicas=10
is "workerPool.replicas reaches the WorkerPool" "$(get "$TMP/accepted.yaml" WorkerPool kagent-default '.spec.replicas')" "10"

echo "R9 the release an Organization of the platform gets: its own database, its workers in the Substrate's namespace"
HOSTED=(--set workerPool.namespace=ate-system --set database.create=true)
accepts "the workers in ate-system, the database created" bp-kagent-acme "$NS" "${HOSTED[@]}"
H="$TMP/hosted.yaml"; cp "$TMP/accepted.yaml" "$H"
accepts "the same for another Organization" bp-kagent-other other "${HOSTED[@]}"
OTHER="$TMP/other.yaml"; cp "$TMP/accepted.yaml" "$OTHER"
accepts "the registry of the installation" bp-kagent-acme "$NS" "${HOSTED[@]}" --set global.imageRegistry=registry.example
{ images "$TMP/accepted.yaml"
  yq -N 'select(.kind == "WorkerPool") | .spec.workerImage' "$TMP/accepted.yaml"
  yq -N 'select(.kind == "Cluster") | .spec.imageName' "$TMP/accepted.yaml"
  yq -N 'select(.kind == "ConfigMap") | .data[]' "$TMP/accepted.yaml" | grep -E '^ *(claude|codex|kagent): .*@sha256:' | sed 's/^ *[a-z]*: //'
} | sort -u > "$TMP/registry-images.txt"
# The platform's own image is not in that list: the release substrate runs the
# same pin, so a release copies it with the kit's images.
is "the platform's own image is on that registry too" "$(grep -c -x -F "registry.example/${own_image#*/}" "$TMP/registry-images.txt")" "1"
is "with global.imageRegistry every image is on that registry, and the images Chart.yaml lists for a release are these" \
  "$(grep -v -x -F "registry.example/${own_image#*/}" "$TMP/registry-images.txt" | sed 's/^registry\.example\/proxy-ghcr\//ghcr.io\//' | tr '\n' ' ')" \
  "$(yq -N '.annotations["artifacthub.io/images"] | from_yaml | .[].image' "$CHART_DIR/Chart.yaml" | sort -u | tr '\n' ' ')"
is "what is in ate-system is the Organization's pool, its identity and its fence, and each name carries the Organization" \
  "$(yq -N 'select(.metadata.namespace == "ate-system") | .kind + "/" + .metadata.name' "$H" | sort | tr '\n' ' ')" \
  "CiliumNetworkPolicy/kagent-workers-acme ServiceAccount/agents-acme WorkerPool/agents-acme "
is "two Organizations share no object" "$(for f in "$H" "$OTHER"; do yq -N 'select(.kind != null) | .kind + "/" + .metadata.namespace + "/" + .metadata.name' "$f"; done | sort | uniq -d | tr '\n' ' ')" ""
is "the pool the Harness names has no worker and no placement label" \
  "$(get "$H" WorkerPool kagent-default '(.spec.replicas | tostring) + "/" + ([.metadata.labels | keys | .[] | select(test("^kagent.dev/"))] | length | tostring)')" "0/0"
is "the pool in ate-system takes the agents of this Organization alone" \
  "$(get "$H" WorkerPool agents-acme '.spec.replicas, .metadata.labels["kagent.dev/worker-pool-namespace"], .metadata.labels["kagent.dev/worker-pool-name"], .spec.template.serviceAccountName, .spec.template.labels["policy.cilium.io/enforced"]' | tr '\n' ' ')" \
  "1 acme kagent-default agents-acme true "
is "the workers' identity holds no token and no Role names it" \
  "$(get "$H" ServiceAccount agents-acme '.automountServiceAccountToken')/$(yq -N 'select(.kind == "RoleBinding") | .subjects[].name' "$H" | grep -c -x agents-acme || true)" "false/0"
is "the fence in ate-system selects this Organization's workers alone" "$(cnp "$H" kagent-workers-acme '.spec.endpointSelector | (.matchLabels["ate.dev/worker-pool"] + "/" + (.matchLabels | length | tostring) + "/" + (has("matchExpressions") | tostring))')" "agents-acme/1/false"
is "the workers admit the router on 8443 alone" "$(cnp "$H" kagent-workers-acme '.spec.ingress[] | .fromEndpoints[].matchLabels["k8s:app"] + ":" + .toPorts[].ports[].port' | tr '\n' ' ')" "atenet-router:8443 "
is "the workers dial DNS and the egress gateway alone: no controller, no other Organization" \
  "$(cnp "$H" kagent-workers-acme '.spec.egress[] | (.toEndpoints[0].matchLabels["k8s:app"] // .toEndpoints[0].matchLabels["k8s:k8s-app"]) + ":" + ([.toPorts[].ports[].port] | join(","))' | tr '\n' ' ')" \
  "kube-dns:53,53 atenet-egress:8443 "
is "port 8083 admits the Substrate's egress gateway and no worker" "$(admits "$H")" "k8s:io.kubernetes.pod.namespace=ate-system k8s:app=atenet-egress "
is "port 8083 is denied to the ingress gateway, the other nodes and every Pod of the Organization's namespace, whatever another policy admits" \
  "$(cnp "$H" kagent-controller '.spec.ingressDeny[] | ((.fromEntities // []) + ([.fromEndpoints[]?.matchLabels["k8s:io.kubernetes.pod.namespace"]]) | join(",")) + ":" + ([.toPorts[].ports[].port] | join(","))' | tr '\n' ' ')" \
  "ingress,remote-node:8083 acme:8083 "
is "the release with its workers beside it denies nothing" "$(cnp "$O" kagent-controller '.spec | has("ingressDeny")')" "false"
is "the database is this Organization's own, of one instance" "$(get "$H" Cluster bp-kagent-postgres '.metadata.namespace + "/" + (.spec.instances | tostring) + "/" + .spec.bootstrap.initdb.database')" "acme/1/kagent"
is "the database admits two users by certificate and refuses every other login" "$(get "$H" Cluster bp-kagent-postgres '.spec.postgresql.pg_hba | join(";")')" \
  "hostssl kagent kagent_owner_user,kagent_readwrite_user all cert;host all all all reject"
is "the database's ports are open to its controller, its operator and the platform's collector, each to one" \
  "$(get "$H" NetworkPolicy bp-kagent-postgres '.spec.ingress[] | (.from[0].podSelector.matchLabels["app.kubernetes.io/component"] // .from[0].namespaceSelector.matchLabels["kubernetes.io/metadata.name"]) + ":" + ([.ports[].port] | join(","))' | tr '\n' ' ')" \
  "controller:5432 cnpg-system:8000 opentelemetry:9187 "
is "the database knows the Organization's own authority alone" \
  "$(get "$H" Cluster bp-kagent-postgres '.spec.certificates.clientCASecret')/$(get "$H" Issuer bp-kagent-postgres-client-ca '.metadata.namespace + "/" + .spec.ca.secretName')" \
  "bp-kagent-postgres-client-ca/acme/bp-kagent-postgres-client-ca"
is "each certificate names its one user" "$(yq -N 'select(.kind == "Certificate" and .spec.isCA != true) | .spec.secretName + "=" + .spec.commonName + "@" + .spec.issuerRef.name' "$H" | sort | tr '\n' ' ')" \
  "bp-kagent-postgres-owner-client=kagent_owner_user@bp-kagent-postgres-client-ca bp-kagent-postgres-readwrite-client=kagent_readwrite_user@bp-kagent-postgres-client-ca bp-kagent-postgres-replication-client=streaming_replica@bp-kagent-postgres-client-ca "
is "the controller mounts its two sign-ins and the server authority's certificate, never an authority's key" \
  "$(get "$H" Deployment kagent-controller '.spec.template.spec.volumes[] | select(.name == "postgres-client-certificate") | .projected.sources[] | .secret | .name + "=" + ([.items[].key] | join(","))' | tr '\n' ' ')" \
  "bp-kagent-postgres-owner-client=tls.crt,tls.key bp-kagent-postgres-readwrite-client=tls.crt,tls.key bp-kagent-postgres-ca=ca.crt "
is "the database URLs carry no password and read the mounted files" "$(get "$H" ConfigMap kagent-database '.data["owner-url"]')" \
  "postgres://kagent_owner_user@bp-kagent-postgres-rw.acme.svc.cluster.local:5432/kagent?sslmode=verify-full&sslcert=/run/kagent-database/kagent_owner_user.crt&sslkey=/run/kagent-database/kagent_owner_user.key&sslrootcert=/run/kagent-database/ca.crt"
is "the certificates are mounted where the URLs read them" "$(get "$H" Deployment kagent-controller '.spec.template.spec.containers[0].volumeMounts[] | select(.name == "postgres-client-certificate") | .mountPath')" "/run/kagent-database"
is "the Organization's database release renders no Secret, Namespace or route" "$(kinds "$H" | tr ' ' '\n' | grep -c -x -E 'Secret|Namespace|Ingress|HTTPRoute|Gateway' || true)" "0"
is "the platform's own workloads carry the runtime's label: the controller's Pods and, by the operator, the database's" \
  "$(get "$H" Deployment kagent-controller '.spec.template.metadata.labels["catalyst.openova.io/blueprint"]')/$(get "$H" Cluster bp-kagent-postgres '.spec.inheritedMetadata.labels["catalyst.openova.io/blueprint"]')" "bp-kagent/bp-kagent"

echo "R6 the cluster release"
S="$TMP/sub.yaml"
owners="$(grep -h -o -- '--authz-bootstrap-owners=[^"]*' "$S" "$TMP/both.yaml" || true)"
is "the Substrate API has one bootstrap owner, the platform principal of the values" "$owners" \
  "--authz-bootstrap-owners=$(yq -N '.substrate.ateApi.authorization.bootstrapOwners | join(",")' "$V")
--authz-bootstrap-owners=$(yq -N '.substrate.ateApi.authorization.bootstrapOwners | join(",")' "$V")"
is "the bootstrap owner is no Organization's controller" "$(yq -N '.substrate.ateApi.authorization.bootstrapOwners | length' "$V") $(yq -N '.substrate.ateApi.authorization.bootstrapOwners[0]' "$V")" "1 spiffe://cluster.local/ns/catalyst-system/sa/substrate-admin"
is "the router admits no Organization's identity" "$(grep -c -F 'source.spiffeId in []' "$S" || true)" "1"
is "no Organization has a credential policy" "$(grep -c -E 'kagent-controller|/ns/acme/' "$S" || true)" "0"
is "the node agent reads the object store's key from the Secret of the values" "$(grep -h -o -E 'name: kagent-rustfs-credentials$' "$TMP/atelet.yaml" | sort -u)" "name: kagent-rustfs-credentials"
accepts "the node agent with another Secret" substrate-atelet ate-system "${CL[@]}" --set clusterCRDs=false --set clusterSubstrate=false --set clusterAtelet=true --set substrate-atelet.objectStore.credentialsSecret=store-key
is "the object store's Secret follows the value" "$(grep -c -E 'name: store-key$' "$TMP/accepted.yaml" || true)/$(grep -c -F kagent-rustfs-credentials "$TMP/accepted.yaml" || true)" "2/0"
accepts "another bootstrap owner" substrate ate-system "${CL[@]}" --set clusterCRDs=false --set 'substrate.ateApi.authorization.bootstrapOwners[0]=spiffe://cluster.local/ns/catalyst-system/sa/other-admin'
is "the bootstrap owner follows the value" "$(grep -h -o -- '--authz-bootstrap-owners=[^"]*' "$TMP/accepted.yaml")" "--authz-bootstrap-owners=spiffe://cluster.local/ns/catalyst-system/sa/other-admin"

# The entry the signer's SecretProviderClass reads has its writer in the same
# release: without it the signer, and every Pod behind it, never starts.
for f in sub both; do
  F="$TMP/$f.yaml"
  get "$F" SecretProviderClass podcertificate-controller-ca-pools '.spec.parameters.objects' > "$TMP/objects.yaml"
  job="$(names "$F" Job | tr ' ' '\n' | grep -E '^podcert-ca-pools-[0-9a-f]{10}$' || true)"
  is "R6 $f: one Job makes the signer's CA pools" "$(printf '%s' "$job" | grep -c . || true)" "1"
  get "$F" Job "${job:-none}" '.spec' > "$TMP/job.yaml"
  is "R6 $f: the Job writes the path the signer's class reads" \
    "mounted/data/$(yq -N '.template.spec.containers[0].env[] | select(.name == "CA_POOLS_PATH") | .value' "$TMP/job.yaml")" \
    "$(yq -N '.[].secretPath' "$TMP/objects.yaml" | sort -u)"
  is "R6 $f: the Job makes the pools the class reads" \
    "$(yq -N '.template.spec.containers[0].args[]' "$TMP/job.yaml" | sort | tr '\n' ' ')" \
    "$( (echo ca-pools; yq -N '.[].secretKey' "$TMP/objects.yaml") | sort | tr '\n' ' ')"
  is "R6 $f: the Job logs in as a birth Job and waits without a deadline" \
    "$(yq -N '.template.spec.serviceAccountName' "$TMP/job.yaml") $(yq -N '.template.spec.containers[0].env[] | select(.name == "BAO_ROLE") | .value' "$TMP/job.yaml") $(yq -N '.activeDeadlineSeconds' "$TMP/job.yaml")" \
    "substrate-secrets-birth secrets-birth null"
done
# What the Pods of the Substrate read beside them is made by the same release:
# the actors' pools by one Job, three Secrets from the store, one ConfigMap, and
# the database of the API server with the authority its clients are checked by.
for f in sub both; do
  F="$TMP/$f.yaml"
  job="$(names "$F" Job | tr ' ' '\n' | grep -E '^actor-pools-[0-9a-f]{8}$' || true)"
  is "R6 $f: one Job makes the actors' pools" "$(printf '%s' "$job" | grep -c . || true)" "1"
  get "$F" Job "${job:-none}" '.spec' > "$TMP/job.yaml"
  is "R6 $f: that Job logs in as a birth Job and waits without a deadline" \
    "$(yq -N '.template.spec.serviceAccountName' "$TMP/job.yaml") $(yq -N '.template.spec.containers[0].env[] | select(.name == "BAO_ROLE") | .value' "$TMP/job.yaml") $(yq -N '.activeDeadlineSeconds' "$TMP/job.yaml")" \
    "substrate-secrets-birth secrets-birth null"
  for c in ate-api-server/ate-api-server-actor-id-jwt-pool ate-api-server/ate-api-server-actor-id-ca-pool ate-idp-server/ate-idp-server-actor-id-jwt-pool atenet-egress/atenet-egress-mitm atenet-egress/atenet-egress-actor-id-ca-certs; do
    get "$F" SecretProviderClass "${c#*/}" '.spec.parameters.objects' > "$TMP/objects.yaml"
    is "R6 $f: ${c#*/} reads the subtree of ${c%%/*}" "$(yq -N '.[].secretPath' "$TMP/objects.yaml" | sort -u)" "mounted/data/ate-system/sa/${c%%/*}/actor-pools"
  done
  # The key that removes an Organization's snapshots: its Job, what it writes and
  # the store's door for it.
  job="$(names "$F" Job | tr ' ' '\n' | grep -E '^agent-snapshot-key-[0-9a-f]{8}$' || true)"
  is "R6 $f: one Job makes the key that removes snapshots" "$(printf '%s' "$job" | grep -c . || true)" "1"
  get "$F" Job "${job:-none}" '.spec' > "$TMP/job.yaml"
  is "R6 $f: that Job logs in as a birth Job and waits without a deadline" \
    "$(yq -N '.template.spec.serviceAccountName' "$TMP/job.yaml") $(yq -N '.template.spec.containers[0].env[] | select(.name == "BAO_ROLE") | .value' "$TMP/job.yaml") $(yq -N '.activeDeadlineSeconds' "$TMP/job.yaml")" \
    "substrate-secrets-birth secrets-birth null"
  is "R6 $f: that Job copies the key in the one role that may, to the one path the producer of bp-openbao names" \
    "$(yq -N '.template.spec.containers[0].env[] | select(.name == "BAO_COPY_ROLE") | .value' "$TMP/job.yaml") $(yq -N '.template.spec.containers[0].env[] | select(.name == "READER_PATH") | .value' "$TMP/job.yaml")" \
    "producer-agent-snapshot-key $(yq -N '.producers[] | select(.name == "agent-snapshot-key" and .serviceAccount == "substrate-secrets-birth" and .namespace == "ate-system") | .paths[]' "$REPO/platform/openbao/chart/values.yaml")"
  is "R6 $f: that Job reads the root key where the library's copy lies, and no Secret" \
    "$(yq -N '.template.spec.containers[0].env[] | select(.name == "ROOT_KEY_PATH") | .value' "$TMP/job.yaml") $(grep -c -E 'secretKeyRef|secretName' "$TMP/job.yaml" || true)" \
    "$(yq -N 'select(.kind == "ConfigMap" and .data.plan != null) | .data.plan' "$F" | grep -o -E 'ate-system/sa/substrate-secrets-birth/kagent-rustfs-credentials/e[0-9]+') 0"
  is "R6 $f: that Job's ServiceAccount is rendered once" "$(names "$F" ServiceAccount | tr ' ' '\n' | grep -c -x substrate-secrets-birth || true)" "1"
  is "R6 $f: the store admits that Job on its one port" \
    "$(get "$F" NetworkPolicy rustfs-agent-snapshot-key '(.spec.podSelector.matchLabels.app) + " " + .spec.ingress[].from[].podSelector.matchLabels["catalyst.openova.io/component"] + " " + .spec.ingress[].ports[].port') $(yq -N '.template.metadata.labels["catalyst.openova.io/component"]' "$TMP/job.yaml")" \
    "rustfs agent-snapshot-key api agent-snapshot-key"
  is "R6 $f: the Secrets from the store" "$(names "$F" ExternalSecret)" "egress-mitm-ca-pool kagent-rustfs-credentials substrate-postgres-client-ca "
  job="$(names "$F" Job | tr ' ' '\n' | grep -E '^postgres-client-ca-[0-9a-f]{8}$' || true)"
  is "R6 $f: one Job makes the authority of the database's clients" "$(printf '%s' "$job" | grep -c . || true)" "1"
  get "$F" Job "${job:-none}" '.spec' > "$TMP/job.yaml"
  is "R6 $f: that Job logs in as a birth Job, reads the signer's roots and waits without a deadline" \
    "$(yq -N '.template.spec.serviceAccountName' "$TMP/job.yaml") $(yq -N '.template.spec.containers[0].env[] | select(.name == "BAO_ROLE") | .value' "$TMP/job.yaml") $(yq -N '.template.spec.volumes[].projected.sources[]?.clusterTrustBundle.signerName | select(. != null)' "$TMP/job.yaml") $(yq -N '.activeDeadlineSeconds' "$TMP/job.yaml")" \
    "substrate-secrets-birth secrets-birth postgres.podcert.ate.dev/identity null"
  is "R6 $f: the store's Secret reads the entry that Job writes" \
    "$(get "$F" ExternalSecret substrate-postgres-client-ca '.spec.data[].remoteRef.key' | sort -u)" \
    "openova/apps/ate-system/$(yq -N '.template.spec.containers[0].env[] | select(.name == "ENTRY_NAME") | .value' "$TMP/job.yaml")"
  is "R6 $f: the database checks its clients by that Secret" "$(get "$F" Cluster substrate-postgres '.spec.certificates.clientCASecret')" "$(get "$F" ExternalSecret substrate-postgres-client-ca '.spec.target.name')"
  is "R6 $f: the database answers at the name upstream uses, inside the cluster only" \
    "$(get "$F" Cluster substrate-postgres '.spec.managed.services.additional[] | .selectorType + " " + .serviceTemplate.metadata.name + " " + .serviceTemplate.spec.type') $(get "$F" Cluster substrate-postgres '.spec.certificates.serverAltDNSNames[]' | grep -c -x -F postgres.ate-system.svc || true)" \
    "rw postgres ClusterIP 1"
  is "R6 $f: a client reaches the database by its certificate or not at all" \
    "$(get "$F" Cluster substrate-postgres '.spec.postgresql.pg_hba[]' | tr -s ' ' | tr '\n' ';') $(get "$F" Cluster substrate-postgres '.spec.enableSuperuserAccess')" \
    "hostssl substrate substrate_owner_user,substrate_readwrite_user all cert;host all all all reject; false"
  is "R6 $f: only the API server reaches the database port" \
    "$(get "$F" NetworkPolicy substrate-postgres '.spec.ingress[] | select(.ports[0].port == 5432) | .from[].podSelector.matchLabels.app')" "ate-api-server"
  is "R6 $f: the issuer of the callers' tokens" "$(get "$F" ConfigMap ate-api-authentication '.data["authentication.yaml"]' | yq -N '.jwtProviders[].issuer')" "https://kubernetes.default.svc.cluster.local"
done
refuses "an issuer that is not https" 'apiAuthentication.issuer must be the https URL' substrate ate-system "${CL[@]}" --set clusterCRDs=false --set apiAuthentication.issuer=http://kubernetes.default.svc

# The archive of gVisor: from the public store as upstream names it, from the
# installation's own copy once it consumes its own registry, and never from a
# copy nobody named.
gvisor_urls() { get "$1" SandboxConfig gvisor-platform '.spec.versions[].assets[].gvisor.url' | tr '\n' ' '; }
default_version() { get "$S" SandboxConfig "$1" '.spec.defaultVersion as $d | .spec.versions[] | select(.name == $d) | .name + " " + .assets.amd64.gvisor.url + " " + .assets.amd64.gvisor.sha256 + " " + .assets.arm64.gvisor.url + " " + .assets.arm64.gvisor.sha256'; }
is "R6 the workers run upstream's default version of gVisor, by its address and its sums" "$(default_version gvisor-platform)" "$(default_version gvisor-default)"
is "R6 the version of new workers is one of gVisor with an archive for both architectures" "$(get "$S" SandboxConfig gvisor-platform '.spec.sandboxClass + " " + ([.spec.versions[] | .assets | keys | .[]] | join(","))')" "gvisor amd64,arm64"
is "R6 upstream's configuration stays the class default, the only one" "$(yq -N 'select(.kind == "SandboxConfig" and .metadata.annotations["sandboxconfig.ate.dev/is-class-default"] == "true") | .metadata.name' "$S" | grep -c -x -F gvisor-platform || true)" "0"
is "R6 the pools of an Organization name that configuration" "$(yq -N 'select(.kind == "WorkerPool") | .spec.sandboxClasses[].configRef.name' "$O" "$H" | sort -u | tr '\n' ' ')" "gvisor-platform "
OWN=s3://ate-assets/gvisor/releases/release
SUB=(substrate ate-system "${CL[@]}" --set clusterCRDs=false --set gvisor.archive.ownRegistryHost=registry.example)
PUBLIC_URLS="$(gvisor_urls "$S")"
accepts "an own source before the installation serves itself" "${SUB[@]}" --set gvisor.archive.ownSource="$OWN" --set gvisor.archive.registryHost=ghcr.io
is "R6 before the installation serves itself the archive comes from the public store" "$(gvisor_urls "$TMP/accepted.yaml")" "$PUBLIC_URLS"
accepts "an own source once the installation serves itself" "${SUB[@]}" --set gvisor.archive.ownSource="$OWN" --set gvisor.archive.registryHost=registry.example
is "R6 an installation that serves itself fetches the archive from its own store" "$(gvisor_urls "$TMP/accepted.yaml")" "$OWN/20261102.0/x86_64/gvisor.tar.zstd $OWN/20261102.0/aarch64/gvisor.tar.zstd "
accepts "an installation that serves itself without a copy" "${SUB[@]}" --set gvisor.archive.registryHost=registry.example
is "R6 without a copy of its own the archive comes from the public store" "$(gvisor_urls "$TMP/accepted.yaml")" "$PUBLIC_URLS"
accepts "no host known" substrate ate-system "${CL[@]}" --set clusterCRDs=false --set gvisor.archive.ownSource="$OWN"
is "R6 two empty hosts are not an installation that serves itself" "$(gvisor_urls "$TMP/accepted.yaml")" "$PUBLIC_URLS"
accepts "another store" substrate ate-system "${CL[@]}" --set clusterCRDs=false --set gvisor.archive.source=s3://mirror/gvisor
is "R6 the address follows gvisor.archive.source" "$(gvisor_urls "$TMP/accepted.yaml")" "s3://mirror/gvisor/20261102.0/x86_64/gvisor.tar.zstd s3://mirror/gvisor/20261102.0/aarch64/gvisor.tar.zstd "
refuses "an archive over https" 'gvisor.archive.source must be a gs:// or s3:// address' substrate ate-system "${CL[@]}" --set clusterCRDs=false --set gvisor.archive.source=https://storage.example/gvisor
for own in gs://gvisor/releases/release s3://ate-assets/gvisor/ s3://ate-snapshots s3://ate-snapshots/gvisor; do
  refuses "the own source $own" 'gvisor.archive.ownSource must be empty or an s3:// address' substrate ate-system "${CL[@]}" --set clusterCRDs=false --set gvisor.archive.ownSource="$own"
done
for r in org crds atelet; do
  is "R6 $r: no gVisor configuration" "$(count "$TMP/$r.yaml" SandboxConfig)" "0"
  is "R6 $r: nothing of the actors' pools or the database and no Secret from the store" "$(yq -N '.kind + "/" + .metadata.name' "$TMP/$r.yaml" | grep -c -E '^(Job/actor-pools|Job/agent-snapshot-key|NetworkPolicy/rustfs|Job/postgres-client-ca|Cluster/|NetworkPolicy/substrate-postgres|SecretProviderClass/|ExternalSecret/|PushSecret/|SecretStore/|ConfigMap/ate-api-authentication)' || true)" "0"
  is "R6 $r: no Job of the CA pools" "$(names "$TMP/$r.yaml" Job | grep -c podcert-ca-pools || true)" "0"
done

# A Job's pod template may not change. So an upgrade that changes the Pod needs
# a Job of another name: under the old name the API server refuses it. An
# upgrade that changes nothing keeps the name, and the finished Job stays.
# pools_job <chart dir> [helm args]: "<name> <checksum of its pod template>".
pools_job() {
  local dir="$1" n; shift
  helm template substrate "$dir" --namespace ate-system "${CL[@]}" --set clusterCRDs=false "$@" > "$TMP/run.yaml" 2> "$TMP/err" || { echo "does not render: $(head -n 1 "$TMP/err")"; return; }
  n="$(names "$TMP/run.yaml" Job | tr ' ' '\n' | grep '^podcert-ca-pools-' || true)"
  echo "$n $(get "$TMP/run.yaml" Job "${n:-none}" '.spec.template' | sha256sum | cut -c1-64)"
}
# runs_again <case> <chart dir> [helm args]: another pod template, another name.
runs_again() {
  local name="$1" now; shift
  now="$(pools_job "$@")"
  if ! [[ "$now" =~ ^podcert-ca-pools-[0-9a-f]+\ [0-9a-f]{64}$ ]]; then fail "R6 $name: no one Job of the CA pools: $now"
  elif [ "${now#* }" = "${base#* }" ]; then fail "R6 $name: the pod template did not change, the case proves nothing"
  elif [ "${now%% *}" = "${base%% *}" ]; then fail "R6 $name: the pod template changed under the name ${now%% *}: an upgrade fails, the field is immutable"
  else pass "R6 $name: the Job runs again under a new name"; fi
}
base="$(pools_job "$CHART_DIR")"
is "R6 the same values: the same Job" "$(pools_job "$CHART_DIR")" "$base"
is "R6 a value of another object: the same Job" "$(pools_job "$CHART_DIR" --set 'substrate.ateApi.authorization.bootstrapOwners[0]=spiffe://cluster.local/ns/catalyst-system/sa/other-admin')" "$base"
runs_again "another image" "$CHART_DIR" --set podcertCAPools.image.tag=0000000
runs_again "another registry" "$CHART_DIR" --set substrate-podcert.image.registry=registry.example
runs_again "another address of the store" "$CHART_DIR" --set global.openbaoListenerStage=both-clients-plain
runs_again "another registry login" "$CHART_DIR" --set 'podcertCAPools.imagePullSecrets[0].name=other-pull'
cp -R "$CHART_DIR" "$TMP/next"
yq -i '.version = "99.0.0"' "$TMP/next/Chart.yaml"
runs_again "another version of the chart" "$TMP/next"
is "R6 the Job is no hook: the release does not wait for it" "$(get "$TMP/sub.yaml" Job "$(names "$TMP/sub.yaml" Job | tr ' ' '\n' | grep '^podcert-ca-pools-' || true)" '.metadata.annotations["helm.sh/hook"]')" "null"

echo "R7 the CRDs are kept; the controller's API mode"
for f in crds both; do
  is "every CRD of the $f release is kept on uninstall" "$(yq -N 'select(.kind == "CustomResourceDefinition") | .metadata.annotations["helm.sh/resource-policy"]' "$TMP/$f.yaml" | grep -c -x -F keep || true)" "11"
done
is "the controller's API mode is trusted-proxy by default" "$(cfg '.server.auth.mode')" "trusted-proxy"
is "by default the controller admits no Pod of ate-system" "$(cnp "$O" kagent-controller '.spec.ingress[].fromEndpoints[] | select(has("matchLabels")) | .matchLabels["k8s:io.kubernetes.pod.namespace"]' | grep -c -x -F ate-system || true)" "0"
accepts "auth.mode insecure" org "$NS" --set auth.mode=insecure
get "$TMP/accepted.yaml" ConfigMap kagent-controller '.data["controller.yaml"]' > "$TMP/controller-insecure.yaml"
is "auth.mode insecure reaches the controller" "$(yq -N '.server.auth.mode' "$TMP/controller-insecure.yaml")" "insecure"
is "auth.mode insecure admits the Pods of ate-system on 8083" "$(cnp "$TMP/accepted.yaml" kagent-controller '.spec.ingress[] | select(.fromEndpoints[0].matchLabels["k8s:io.kubernetes.pod.namespace"] == "ate-system") | .toPorts[].ports[] | .port + "/" + .protocol')" "8083/TCP"

echo "R8 the vendored CRDs are the generator's output"
D="$CHART_DIR/files/crds"
if (cd "$D" && sha256sum --quiet --strict -c SHA256SUMS) > "$TMP/sums.out" 2>&1; then
  pass "every vendored CRD matches files/crds/SHA256SUMS (offline)"
else
  fail "files/crds/ differs from SHA256SUMS: $(tr '\n' ' ' < "$TMP/sums.out")"
fi
is "SHA256SUMS lists every vendored CRD, and nothing else" "$(cut -c 67- "$D/SHA256SUMS" | tr '\n' ' ')" "$(cd "$D" && printf '%s ' *.yaml)"
is "each of the 11 vendored CRDs has the keep annotation once" \
  "$(for f in "$D"/*.yaml; do grep -c -x -F '    helm.sh/resource-policy: keep' "$f" || true; done | sort | uniq -c | tr -s ' ' | tr '\n' ';')" " 11 1;"
cp -r "$CHART_DIR" "$TMP/fx"
FX="$TMP/fx/files/crds/ate.dev_workerpools.yaml"
# fixture <case>: the substrate-crds release of the copy is refused by templates/crds.yaml.
fixture() {
  local want="files/crds/ate.dev_workerpools.yaml: a vendored CRD must have one top-level metadata.annotations block that starts with helm.sh/resource-policy: keep"
  if helm template substrate-crds "$TMP/fx" --namespace ate-system "${CL[@]}" --set clusterSubstrate=false > /dev/null 2> "$TMP/err"; then
    fail "R8 $1: rendered, want the refusal of templates/crds.yaml"
  elif grep -q -F -- "$want" "$TMP/err"; then
    pass "R8 $1 is refused"
  else
    fail "R8 $1: want '$want', got: $(grep -m 1 -i error "$TMP/err" || head -n 1 "$TMP/err")"
  fi
}
grep -v -x -F '    helm.sh/resource-policy: keep' "$D/ate.dev_workerpools.yaml" > "$FX" || true
fixture "a CRD without the keep annotation"
{ printf 'metadata:\n  annotations:\n    example.com/other: "x"\n'; cat "$D/ate.dev_workerpools.yaml"; } > "$FX"
fixture "a CRD with two top-level annotation blocks"

echo "R10 every Organization's snapshots have a path of their own"
render org beta > "$TMP/beta.yaml" 2> "$TMP/err" || die "a second Organization release does not render: $(cat "$TMP/err")"
LOC=.spec.substrate.snapshotPolicy.location
is "R10 the Harness names the Organization's path" "$(get "$TMP/org.yaml" Harness kagent-default "$LOC")" "s3://ate-snapshots/kagent/$NS/"
is "R10 another Organization names another path" "$(get "$TMP/beta.yaml" Harness kagent-default "$LOC")" "s3://ate-snapshots/kagent/beta/"
gate() { # <file> <kind> <name>
  is "R10 $3 honours the location of a Harness" \
    "$(get "$1" "$2" "$3" '.spec.template.spec.containers[].args[]' | grep -e '^--preview=' || true)" \
    "--preview=PerTemplateSnapshotLocation,GoldenEgressPolicy"
}
gate "$TMP/sub.yaml" Deployment ate-api-server
gate "$TMP/sub.yaml" Deployment ate-controller
gate "$TMP/atelet.yaml" DaemonSet atelet
for k in ValidatingAdmissionPolicy ValidatingAdmissionPolicyBinding; do
  is "R10 the Substrate's release carries the $k" "$(get "$TMP/sub.yaml" "$k" agent-snapshot-location .metadata.name)" agent-snapshot-location
  for f in org crds atelet; do
    is "R10 the render $f carries no $k of that name" "$(names "$TMP/$f.yaml" "$k" | grep -c -w -F -- agent-snapshot-location || true)" 0
  done
done

if [ "$FAIL" != 0 ]; then echo "FAIL: bp-kagent render test"; exit 1; fi
echo "PASS: bp-kagent render test"
