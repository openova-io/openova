#!/usr/bin/env bash
# bp-cilium: the gateway offers HTTP/2 to clients and keeps a silent stream open for an hour.
#
# Upstream leaves gatewayAPI.enableAlpn off, so a TLS client is only ever served
# HTTP/1.1 and no gRPC call passes the gateway, and it closes a stream without a
# byte in either direction after 300 seconds (envoy.streamIdleTimeoutDurationSeconds).
# cilium-operator reads both from ConfigMap cilium-config when its process
# starts, so an upgrade that changes only the ConfigMap changes nothing until the
# operator restarts: operator.rollOutPods makes that restart part of the upgrade.
#
# The chart is rendered with its own values and, over them, the cilium values of
# bootstrap-kit slot 01, substituted the way Flux does for ${KEY:=default}: a
# setting lost in the chart and one turned off by the slot both fail here.
#
# Cases:
#   1. The upstream chart still has the values this chart sets, by these names.
#   2. cilium-config turns ALPN and the backend protocol selection on.
#   3. cilium-config carries the idle time of a stream: 3600 seconds.
#   4. Against a render with the upstream settings, the pod template of the
#      operator Deployment differs, so it restarts with the change; those of the
#      DaemonSets cilium and cilium-envoy are equal, so no node loses its agent
#      or its proxy to it.
#
# Usage:
#   bash gateway-http2-clients.sh [CHART_DIR]   run the cases (CI runs every chart/tests/*.sh this way)
#   bash gateway-http2-clients.sh --self-test   prove on broken slot values that the cases fail,
#                                               then run the real ones
# Needs helm, yq (v4) and tar. Exit 0 pass, 1 fail.
set -euo pipefail
# The seven kinds templates/gateway-api-kinds-required.yaml refuses to render without.
GWAPI_V1_KINDS="gateway.networking.k8s.io/v1/GatewayClass,gateway.networking.k8s.io/v1/Gateway,gateway.networking.k8s.io/v1/HTTPRoute,gateway.networking.k8s.io/v1/GRPCRoute,gateway.networking.k8s.io/v1/TLSRoute,gateway.networking.k8s.io/v1/ReferenceGrant,gateway.networking.k8s.io/v1/BackendTLSPolicy"
STREAM_IDLE_SECONDS=3600

SELF="$(cd "$(dirname "$0")" && pwd)/$(basename "$0")"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

# cases <chart dir> <slot file>: runs the four cases in a subshell; exit 0 when all pass.
cases() (
  set -euo pipefail
  fail() { echo "FAIL: $1" >&2; exit 1; }
  out="$(mktemp -d "$TMP/cases.XXXXXX")"
  cd "$1"
  if [ ! -d charts ] || [ -z "$(ls -A charts 2>/dev/null)" ]; then
    bash "$(cd ../../.. && pwd)/scripts/helm-dep.sh" build . >/dev/null
  fi

  echo "[gateway-http2] Case 1: the upstream values this chart sets"
  helm show values charts/cilium-*.tgz > "$out/upstream.yaml"
  for path in gatewayAPI.enableAlpn gatewayAPI.enableAppProtocol envoy.streamIdleTimeoutDurationSeconds operator.rollOutPods; do
    [ "$(yq ".${path%.*} | has(\"${path##*.}\")" "$out/upstream.yaml")" = true ] || fail "the upstream chart has no $path"
  done
  echo "  PASS"

  yq 'select(.kind == "HelmRelease") | .spec.values.cilium | with_entries(select(.key == "gatewayAPI" or .key == "envoy" or .key == "operator" or .key == "rollOutCiliumPods"))| {"cilium": .}' \
    "$2" > "$out/raw.yaml"
  sed -E 's/\$\{[A-Z_0-9]+:=([^}]*)\}/\1/g' "$out/raw.yaml" > "$out/values.yaml"
  if grep -q '\${' "$out/values.yaml"; then fail "a substitution is left: $(grep '\${' "$out/values.yaml")"; fi
  helm template cilium . --api-versions "$GWAPI_V1_KINDS" --namespace kube-system -f "$out/values.yaml" > "$out/render.yaml"
  config() { yq ea "select(.kind == \"ConfigMap\" and .metadata.name == \"cilium-config\") | .data[\"$1\"]" "$out/render.yaml"; }

  echo "[gateway-http2] Case 2: the gateway offers h2, then http/1.1"
  for key in enable-gateway-api-alpn enable-gateway-api-app-protocol; do
    [ "$(config $key)" = true ] || fail "$key is \"$(config $key)\", not true"
  done
  echo "  PASS"

  echo "[gateway-http2] Case 3: a silent stream lives $STREAM_IDLE_SECONDS seconds"
  [ "$(config http-stream-idle-timeout)" = "$STREAM_IDLE_SECONDS" ] \
    || fail "http-stream-idle-timeout is \"$(config http-stream-idle-timeout)\", not $STREAM_IDLE_SECONDS"
  echo "  PASS"

  echo "[gateway-http2] Case 4: the operator restarts with cilium-config, the node DaemonSets do not"
  helm template cilium . --api-versions "$GWAPI_V1_KINDS" --namespace kube-system -f "$out/values.yaml" \
    --set cilium.gatewayAPI.enableAlpn=false --set cilium.gatewayAPI.enableAppProtocol=false \
    --set cilium.envoy.streamIdleTimeoutDurationSeconds=300 > "$out/before.yaml"
  # pods <kind> <name> <render>: the pod template; a change of it is what restarts the pods.
  pods() {
    yq ea "select(.kind == \"$1\" and .metadata.name == \"$2\") | .spec.template" "$3" > "$out/pods.yaml"
    [ "$(yq '.spec.containers | length > 0' "$out/pods.yaml")" = true ] || fail "$1 $2 is not in the render"
    cat "$out/pods.yaml"
  }
  pods Deployment cilium-operator "$out/before.yaml" > "$out/a"
  pods Deployment cilium-operator "$out/render.yaml" > "$out/b"
  if cmp -s "$out/a" "$out/b"; then fail "Deployment cilium-operator does not restart with the change"; fi
  for ds in cilium cilium-envoy; do
    pods DaemonSet $ds "$out/before.yaml" > "$out/a"
    pods DaemonSet $ds "$out/render.yaml" > "$out/b"
    cmp -s "$out/a" "$out/b" || fail "DaemonSet $ds restarts on every node with the change"
  done
  echo "  PASS"
)

CHART_ARG="${1:-}"
[ "$CHART_ARG" = "--self-test" ] && CHART_ARG=""
CHART="$(cd "${CHART_ARG:-$(dirname "$SELF")/..}" && pwd)"
SLOT="$(cd "$CHART/../../.." && pwd)/clusters/_template/bootstrap-kit/01-cilium.yaml"

if [ "${1:-}" = "--self-test" ]; then
  bad=0
  # broken <name> <yq edit of the slot's cilium values> <expected FAIL text>
  broken() {
    yq "with(select(.kind == \"HelmRelease\") | .spec.values.cilium; $2)" "$SLOT" > "$TMP/$1.yaml"
    if cases "$CHART" "$TMP/$1.yaml" > "$TMP/$1.out" 2>&1; then
      echo "self-test FAILED: $1 passed the cases"; bad=1
    elif ! grep -q -F "FAIL: $3" "$TMP/$1.out"; then
      echo "self-test FAILED: $1 failed for another reason:"; cat "$TMP/$1.out"; bad=1
    else
      echo "self-test ok: $1 fails with \"$3\""
    fi
  }
  broken no-alpn '.gatewayAPI.enableAlpn = false' "enable-gateway-api-alpn is"
  broken no-protocol-selection '.gatewayAPI.enableAlpn = false | .gatewayAPI.enableAppProtocol = false' "enable-gateway-api-alpn is"
  broken upstream-idle '.envoy.streamIdleTimeoutDurationSeconds = 300' "http-stream-idle-timeout is"
  broken operator-stays '.operator.rollOutPods = false' "Deployment cilium-operator does not restart"
  broken proxy-restarts '.envoy.rollOutPods = true' "DaemonSet cilium-envoy restarts"
  broken agent-restarts '.rollOutCiliumPods = true' "DaemonSet cilium restarts"
  if cases "$CHART" "$SLOT" > "$TMP/real.out" 2>&1; then
    echo "self-test ok: the chart with the slot passes the cases"
  else
    echo "self-test FAILED: the chart with the slot fails the cases:"; cat "$TMP/real.out"; bad=1
  fi
  [ "$bad" = 0 ] && echo "gateway-http2-clients: self-test passed"
  exit "$bad"
fi

cases "$CHART" "$SLOT"
