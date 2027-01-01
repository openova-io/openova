#!/usr/bin/env bash
# bp-network-policies: the senders of traces reach the collector (AIP-280).
#
# The model gateway's proxy (namespace model-gateway, its policy model-tracing)
# and the kagent controller and agent runtimes of the Organizations (namespaces
# labelled openova.io/tier) send their traces over OTLP gRPC to the collector of
# kit slot 20, at tracing.url of platform/model-gateway/chart/values.yaml and
# telemetry.tracesURL of platform/kagent/chart/values.yaml. Under default deny
# allow-opentelemetry admits them:
#   F1  The peers admitted on 4317 are exactly three: namespace catalyst-system
#       (the caller admitted before AIP-280), namespace model-gateway, and the
#       namespaces whose label openova.io/tier is org or corporate.
#   F2  The model gateway's rule and the Organizations' rule open 4317/TCP and
#       no other port.
#   F3  The senders send there: both values name the Service kit slot 20
#       installs, in the namespace allow-opentelemetry selects, on a port F2
#       opens; the Organization's Namespace carries the label the rule reads.
#   F4  With opentelemetry not enforced, allow-opentelemetry is not rendered.
#   F5  The collector reads the metrics port of the continuum controller, from
#       which the alert on a region whose loss is not covered is made: one rule
#       out on 9090/TCP, to that controller alone, and one rule in, on that
#       controller alone, from the collector's namespace.
#
# Usage: bash tests/collector-otlp-flow.sh [CHART_DIR]
# Needs: bash, helm, yq v4. No cluster.
export KUBECONFIG=/dev/null
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
REPO="$(cd "$CHART_DIR/../../.." && pwd)"
SCRATCH="${TMPDIR:-/tmp}"
TMP="$(mktemp -d "$SCRATCH/np-otlp-flow.XXXXXX")"
trap 'rm -rf "$TMP"' EXIT

fails=0
fail() { printf 'FAIL: %s\n' "$*"; fails=$((fails + 1)); }
pass() { printf 'ok   %s\n' "$*"; }
# is <what> <got> <want>
is() { if [ "$2" = "$3" ]; then pass "$1"; else fail "$1: got '$2', want '$3'"; fi; }
# same <what> <got json> <want json>: equal with the keys of every map sorted.
same() {
  is "$1" "$(printf '%s' "$2" | yq -p=json -o=json -I=0 'sort_keys(..)')" "$(printf '%s' "$3" | yq -p=json -o=json -I=0 'sort_keys(..)')"
}

render() {
  if ! helm template np "$CHART_DIR" --skip-tests --set enabled=true \
      --set "enforcedNamespaces={$1}" > "$2" 2> "$2.err"; then
    printf 'FAIL: the chart does not render with enforcedNamespaces={%s}: %s\n' "$1" "$(tail -3 "$2.err")"
    exit 1
  fi
}

render "opentelemetry" "$TMP/otel.yaml"
yq 'select(.kind == "CiliumClusterwideNetworkPolicy" and .metadata.name == "allow-opentelemetry")' "$TMP/otel.yaml" > "$TMP/allow.yaml"
is "allow-opentelemetry is rendered once with opentelemetry enforced" "$(yq -N '.metadata.name' "$TMP/allow.yaml" | grep -c -x allow-opentelemetry || true)" "1"

# The expected peers and ports, written out here: never read from the render.
tier='{"matchExpressions":[{"key":"io.cilium.k8s.namespace.labels.openova.io/tier","operator":"In","values":["org","corporate"]}]}'
gateway='{"matchLabels":{"io.kubernetes.pod.namespace":"model-gateway"}}'
grpc='[{"ports":[{"port":"4317","protocol":"TCP"}]}]'

# F1 — exactly three peers on 4317.
same "F1 the peers admitted on 4317 are catalyst-system, model-gateway and the Organizations' namespaces, no other" \
  "$(yq -o=json -I=0 '[.spec.ingress[] | select(.toPorts[].ports[].port == "4317") | .fromEndpoints // .fromEntities]' "$TMP/allow.yaml")" \
  "[[{\"matchLabels\":{\"io.kubernetes.pod.namespace\":\"catalyst-system\"}}],[$gateway],[$tier]]"

# F2 — the two rules of the senders of traces, whole: 4317/TCP and no other port.
same "F2 namespace model-gateway is admitted by one rule, on 4317/TCP alone" \
  "$(yq -o=json -I=0 '[.spec.ingress[] | select(has("fromEndpoints")) | select(.fromEndpoints[].matchLabels."io.kubernetes.pod.namespace" == "model-gateway")]' "$TMP/allow.yaml")" \
  "[{\"fromEndpoints\":[$gateway],\"toPorts\":$grpc}]"
same "F2 the Organizations' namespaces (openova.io/tier org or corporate) are admitted by one rule, on 4317/TCP alone" \
  "$(yq -o=json -I=0 '[.spec.ingress[] | select(has("fromEndpoints")) | select(.fromEndpoints[] | has("matchExpressions")) | select(.fromEndpoints[].matchExpressions[].key == "io.cilium.k8s.namespace.labels.openova.io/tier")]' "$TMP/allow.yaml")" \
  "[{\"fromEndpoints\":[$tier],\"toPorts\":$grpc}]"

# F3 — the second writers: the senders' values, the collector's slot and the Organization's Namespace.
selected="$(yq -N '.spec.endpointSelector.matchLabels."io.kubernetes.pod.namespace"' "$TMP/allow.yaml")"
collector="$(yq -N 'select(.kind == "HelmRelease") | .spec.releaseName + "-opentelemetry-collector." + .spec.targetNamespace' "$REPO/clusters/_template/bootstrap-kit/20-opentelemetry.yaml")"
is "F3 kit slot 20 installs the collector in the namespace allow-opentelemetry selects" "$collector" "opentelemetry-opentelemetry-collector.$selected"
# address <url>: <host> <port> of http://<host>:<port>, or the url itself when it is not of that form.
address() { printf '%s\n' "$1" | sed -E 's|^http://([^:/]+)\.svc\.cluster\.local:([0-9]+)$|\1 \2|'; }
is "F3 the model gateway's tracing.url is that Service on 4317" \
  "$(address "$(yq -N '.tracing.url' "$REPO/platform/model-gateway/chart/values.yaml")")" "$collector 4317"
is "F3 kagent's telemetry.tracesURL is that Service on 4317" \
  "$(address "$(yq -N '.telemetry.tracesURL' "$REPO/platform/kagent/chart/values.yaml")")" "$collector 4317"
is "F3 the Namespace of an Organization carries the label openova.io/tier the rule reads" \
  "$(sed -n '/^const namespaceTemplate = `/,/^`/p' "$REPO/core/controllers/organization/internal/gitops/manifests.go" | grep -c -x -F '    openova.io/tier: {{ .Tier }}' || true)" "1"

# F4 — not rendered unless enforced.
render "catalyst-system" "$TMP/other.yaml"
is "F4 with opentelemetry not enforced, allow-opentelemetry is not rendered" \
  "$(yq -N 'select(.metadata.name == "allow-opentelemetry") | .metadata.name' "$TMP/other.yaml" | grep -c -x allow-opentelemetry || true)" "0"
is "F4 that render holds the policy of the namespace it enforces, allow-catalyst-system" \
  "$(yq -N 'select(.kind == "CiliumClusterwideNetworkPolicy") | .metadata.name' "$TMP/other.yaml" | grep -c -x allow-catalyst-system || true)" "1"

# F5 — both ends of the read, whole.
metrics='[{"ports":[{"port":"9090","protocol":"TCP"}]}]'
same "F5 the collector may reach 9090/TCP of the continuum controller and of nothing else" \
  "$(yq -o=json -I=0 '[.spec.egress[] | select(.toPorts[].ports[].port == "9090")]' "$TMP/allow.yaml")" \
  "[{\"toEndpoints\":[{\"matchLabels\":{\"io.kubernetes.pod.namespace\":\"catalyst-system\",\"app.kubernetes.io/name\":\"continuum-controller\"}}],\"toPorts\":$metrics}]"
yq ea -o=json -I=0 '[select(.kind == "CiliumClusterwideNetworkPolicy") | (.spec, .specs[]) | .endpointSelector.matchLabels as $on | .ingress[] | select(.toPorts[].ports[].port == "9090") | {"on": $on, "in": .}]' "$TMP/other.yaml" > "$TMP/in.json"
same "F5 in namespace catalyst-system 9090/TCP is open on the continuum controller alone, from the collector's namespace alone" \
  "$(cat "$TMP/in.json")" \
  "[{\"on\":{\"io.kubernetes.pod.namespace\":\"catalyst-system\",\"app.kubernetes.io/name\":\"continuum-controller\"},\"in\":{\"fromEndpoints\":[{\"matchLabels\":{\"io.kubernetes.pod.namespace\":\"$selected\"}}],\"toPorts\":$metrics}}]"

if [ "$fails" -ne 0 ]; then
  printf '%d check(s) failed\n' "$fails"
  exit 1
fi
echo "all checks passed"
