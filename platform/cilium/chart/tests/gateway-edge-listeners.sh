#!/usr/bin/env bash
# bp-cilium: the gateway listeners bind on the edge nodes only (NET-182).
#
# The bootstrap-kit slot 01 sets gatewayAPI.hostNetwork.nodes.matchLabels to
# catalyst.openova.io/node-role=edge, and the tolerations of the agent and of
# cilium-envoy for the edge taint catalyst.openova.io/edge=true:NoSchedule.
# This test takes those three keys and nodeIPAM of the slot's cilium values from the tree,
# substitutes them the way Flux does for ${KEY:=default}, with
# CILIUM_GATEWAY_HOSTNETWORK_ENABLED=true as the packs that bind the host
# ports set it, and renders the chart with them.
#
# Cases:
#   1. The upstream facts the slot relies on, read from the bundled chart:
#      gatewayAPI.hostNetwork.nodes.matchLabels, tolerations and
#      envoy.tolerations are values of the chart.
#   2. ConfigMap cilium-config turns the host network listeners on and
#      selects the edge nodes: gateway-api-hostnetwork-nodelabelselector is
#      catalyst.openova.io/node-role=edge. Node IPAM, which gives those
#      Gateways their address, is on with them.
#   3. The DaemonSets cilium and cilium-envoy tolerate the edge taint by name,
#      and keep the entry that tolerates every taint (an explicit list
#      replaces the chart default, which is that entry).
#   4. cilium-envoy is not limited to the edge nodes: the other nodes keep it
#      for L7 traffic, only the listeners are limited.
#
# Usage:
#   bash gateway-edge-listeners.sh [CHART_DIR]   run the cases (CI runs every chart/tests/*.sh this way)
#   bash gateway-edge-listeners.sh --self-test   prove on broken copies of the slot that the
#                                                cases fail, then run the real slot
# Needs helm, yq (v4) and tar. Exit 0 pass, 1 fail.
set -euo pipefail
# The seven kinds templates/gateway-api-kinds-required.yaml refuses to render without.
GWAPI_V1_KINDS="gateway.networking.k8s.io/v1/GatewayClass,gateway.networking.k8s.io/v1/Gateway,gateway.networking.k8s.io/v1/HTTPRoute,gateway.networking.k8s.io/v1/GRPCRoute,gateway.networking.k8s.io/v1/TLSRoute,gateway.networking.k8s.io/v1/ReferenceGrant,gateway.networking.k8s.io/v1/BackendTLSPolicy"

SELF="$(cd "$(dirname "$0")" && pwd)/$(basename "$0")"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

EDGE_KEY=catalyst.openova.io/edge
SELECTOR=catalyst.openova.io/node-role=edge

# cases <chart dir> <slot file>: runs the four cases in a subshell; exit 0 when all pass.
cases() (
  set -euo pipefail
  fail() { echo "FAIL: $1" >&2; exit 1; }
  out="$(mktemp -d "$TMP/cases.XXXXXX")"
  cd "$1"
  if [ ! -d charts ] || [ -z "$(ls -A charts 2>/dev/null)" ]; then
    bash "$(cd ../../.. && pwd)/scripts/helm-dep.sh" build . >/dev/null
  fi

  echo "[gateway-edge] Case 1: the upstream values the slot sets"
  helm show values charts/cilium-*.tgz > "$out/upstream.yaml"
  [ "$(yq '.gatewayAPI.hostNetwork.nodes | has("matchLabels")' "$out/upstream.yaml")" = true ] \
    || fail "the upstream chart has no gatewayAPI.hostNetwork.nodes.matchLabels"
  [ "$(yq 'has("tolerations")' "$out/upstream.yaml")" = true ] || fail "the upstream chart has no tolerations"
  [ "$(yq '.envoy | has("tolerations")' "$out/upstream.yaml")" = true ] || fail "the upstream chart has no envoy.tolerations"
  echo "  PASS"

  yq 'select(.kind == "HelmRelease") | .spec.values.cilium | with_entries(select(.key == "gatewayAPI" or .key == "nodeIPAM" or .key == "tolerations" or .key == "envoy")) | {"cilium": .}' \
    "$2" > "$out/raw.yaml"
  sed -i 's|\${CILIUM_GATEWAY_HOSTNETWORK_ENABLED:=[^}]*}|true|g' "$out/raw.yaml"
  sed -E 's/\$\{[A-Z_0-9]+:=([^}]*)\}/\1/g' "$out/raw.yaml" > "$out/values.yaml"
  if grep -q '\${' "$out/values.yaml"; then fail "a substitution is left: $(grep '\${' "$out/values.yaml")"; fi
  helm template cilium . --api-versions "$GWAPI_V1_KINDS" --namespace kube-system -f "$out/values.yaml" > "$out/render.yaml"

  echo "[gateway-edge] Case 2: the listeners bind on the edge nodes only"
  config() { yq ea "select(.kind == \"ConfigMap\" and .metadata.name == \"cilium-config\") | .data[\"$1\"]" "$out/render.yaml"; }
  [ "$(config gateway-api-hostnetwork-enabled)" = true ] || fail "gateway-api-hostnetwork-enabled is not true"
  [ "$(config gateway-api-hostnetwork-nodelabelselector)" = "$SELECTOR" ] \
    || fail "gateway-api-hostnetwork-nodelabelselector is \"$(config gateway-api-hostnetwork-nodelabelselector)\", not $SELECTOR"
  [ "$(config enable-node-ipam)" = true ] || fail "enable-node-ipam is not true: the Gateways get no address"
  echo "  PASS"

  echo "[gateway-edge] Case 3: the agent and cilium-envoy tolerate the edge taint"
  for ds in cilium cilium-envoy; do
    tol() { yq ea "[select(.kind == \"DaemonSet\" and .metadata.name == \"$ds\") | .spec.template.spec.tolerations[] | select($1)] | length" "$out/render.yaml"; }
    [ "$(tol ".key == \"$EDGE_KEY\" and .operator == \"Exists\" and .effect == \"NoSchedule\"")" -ge 1 ] \
      || fail "DaemonSet $ds does not tolerate $EDGE_KEY:NoSchedule"
    [ "$(tol '.operator == "Exists" and (.key // "") == "" and (.effect // "") == ""')" -ge 1 ] \
      || fail "DaemonSet $ds no longer tolerates every taint"
  done
  echo "  PASS"

  echo "[gateway-edge] Case 4: cilium-envoy still runs on every node"
  yq ea 'select(.kind == "DaemonSet" and .metadata.name == "cilium-envoy") | .spec.template.spec | {"nodeSelector": .nodeSelector, "affinity": .affinity}' \
    "$out/render.yaml" > "$out/placement.yaml"
  [ -s "$out/placement.yaml" ] || fail "no DaemonSet cilium-envoy is rendered"
  if grep -q -F 'node-role' "$out/placement.yaml"; then fail "cilium-envoy is limited to the edge nodes"; fi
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
  broken no-selector 'del(.gatewayAPI.hostNetwork.nodes)' "gateway-api-hostnetwork-nodelabelselector is"
  broken other-label '.gatewayAPI.hostNetwork.nodes.matchLabels = {"catalyst.openova.io/node-role": "worker"}' \
    "gateway-api-hostnetwork-nodelabelselector is"
  broken no-node-ipam 'del(.nodeIPAM)' "enable-node-ipam is not true"
  broken agent-no-edge 'del(.tolerations[0])' "DaemonSet cilium does not tolerate"
  broken agent-no-default 'del(.tolerations[1])' "DaemonSet cilium no longer tolerates every taint"
  broken envoy-no-edge 'del(.envoy.tolerations[0])' "DaemonSet cilium-envoy does not tolerate"
  broken envoy-no-default 'del(.envoy.tolerations[1])' "DaemonSet cilium-envoy no longer tolerates every taint"
  broken envoy-on-edge-only '.envoy.nodeSelector = {"catalyst.openova.io/node-role": "edge"}' "cilium-envoy is limited to the edge nodes"
  if cases "$CHART" "$SLOT" > "$TMP/real.out" 2>&1; then
    echo "self-test ok: the slot passes the cases"
  else
    echo "self-test FAILED: the slot fails the cases:"; cat "$TMP/real.out"; bad=1
  fi
  [ "$bad" = 0 ] && echo "gateway-edge-listeners: self-test passed"
  exit "$bad"
fi

cases "$CHART" "$SLOT"
