#!/usr/bin/env bash
# bp-cilium: the Coraza filter file on every edge node, read by cilium-envoy
# from a read-only host path (NET-254, templates/coraza-filter.yaml).
#
# Cases, on the chart rendered with its own values:
#   1. DaemonSet coraza-filter in kube-system runs on the edge nodes only
#      (nodeSelector catalyst.openova.io/node-role=edge) and tolerates the
#      edge taint catalyst.openova.io/edge:NoSchedule.
#   2. The filter image is the values' image, through the registry mirror
#      (<mirror>/proxy-<name>/...) and pinned by its digest; the placer image
#      is the values' sovereign-ops image, and the pod pulls it with the pull
#      secret ghcr-pull.
#   3. Every pass names the pinned SHA-256: stage-placer copies the program
#      (file-place --self), place and keep-placed run it on /plugin.wasm with
#      --sha256 <values sha256> to <hostPath>/coraza-proxy-wasm-<version>.wasm,
#      keep-placed again every hour. No shell runs.
#   4. cilium-envoy mounts the placed directory read-only, at the path the
#      placer writes; only place and keep-placed mount it writable, at that
#      path, and no other object mounts it.
#   5. No Service of type NodePort in the render.
#   6. The render fails on a broken value: the filter image by tag or by its
#      public name, a sha256 that is not 64 hex digits, the envoy mount
#      missing or writable, cilium-envoy off; enabled false renders no
#      DaemonSet.
#
# Usage: bash coraza-filter.sh [CHART_DIR]   (CI runs every chart/tests/*.sh this way)
# Needs helm and yq (v4). Exit 0 pass, 1 fail.
set -euo pipefail
# The seven kinds templates/gateway-api-kinds-required.yaml refuses to render without.
GWAPI_V1_KINDS="gateway.networking.k8s.io/v1/GatewayClass,gateway.networking.k8s.io/v1/Gateway,gateway.networking.k8s.io/v1/HTTPRoute,gateway.networking.k8s.io/v1/GRPCRoute,gateway.networking.k8s.io/v1/TLSRoute,gateway.networking.k8s.io/v1/ReferenceGrant,gateway.networking.k8s.io/v1/BackendTLSPolicy"

CHART="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }

cd "$CHART"
if [ ! -d charts ] || [ -z "$(ls -A charts 2>/dev/null)" ]; then
  bash "$(cd ../../.. && pwd)/scripts/helm-dep.sh" build . >/dev/null
fi
render() { helm template cilium . --api-versions "$GWAPI_V1_KINDS" --namespace kube-system "$@"; }

render > "$TMP/render.yaml"
yq 'select(.kind == "DaemonSet" and .metadata.name == "coraza-filter")' "$TMP/render.yaml" > "$TMP/ds.yaml"
yq 'select(.kind == "DaemonSet" and .metadata.name == "cilium-envoy")' "$TMP/render.yaml" > "$TMP/envoy.yaml"
IMAGE="$(yq '.catalystOverlay.corazaFilter.image' values.yaml)"
SUM="$(yq '.catalystOverlay.corazaFilter.sha256' values.yaml)"
DIR="$(yq '.catalystOverlay.corazaFilter.hostPath' values.yaml)"
FILE="$DIR/coraza-proxy-wasm-$(yq '.catalystOverlay.corazaFilter.version' values.yaml).wasm"
PLACER="$(yq '.catalystOverlay.corazaFilter.placer.repository + ":" + .catalystOverlay.corazaFilter.placer.tag' values.yaml)"
# c EXPR: EXPR on the pod spec of the coraza-filter DaemonSet.
c() { yq ".spec.template.spec | $1" "$TMP/ds.yaml"; }
# e EXPR: EXPR on the pod spec of the cilium-envoy DaemonSet.
e() { yq ".spec.template.spec | $1" "$TMP/envoy.yaml"; }

echo "[coraza-filter] Case 1: on the edge nodes only"
[ "$(yq '.metadata.namespace' "$TMP/ds.yaml")" = kube-system ] || fail "no DaemonSet coraza-filter in kube-system"
[ "$(c '.nodeSelector["catalyst.openova.io/node-role"]')" = edge ] || fail "the DaemonSet does not select the edge nodes"
[ "$(c '.nodeSelector | length')" = 1 ] || fail "the DaemonSet selects more than the edge label"
[ "$(c '[.tolerations[] | select(.key == "catalyst.openova.io/edge" and .operator == "Exists" and .effect == "NoSchedule")] | length')" = 1 ] \
  || fail "the DaemonSet does not tolerate the edge taint"
echo "  PASS"

echo "[coraza-filter] Case 2: the images"
[[ "$IMAGE" =~ ^[^/@]+/proxy-[^/@]+/[^@]+@sha256:[0-9a-f]{64}$ ]] || fail "the values' filter image $IMAGE is not a mirror name pinned by digest"
[[ "$SUM" =~ ^[0-9a-f]{64}$ ]] || fail "the values' sha256 $SUM is not 64 hex digits"
[ "$(c '.initContainers[] | select(.name == "place") | .image')" = "$IMAGE" ] || fail "place does not run the filter image"
[ "$(c '.containers[] | select(.name == "keep-placed") | .image')" = "$IMAGE" ] || fail "keep-placed does not run the filter image"
[ "$(c '.initContainers[] | select(.name == "stage-placer") | .image')" = "$PLACER" ] || fail "stage-placer does not run $PLACER"
[[ "$PLACER" == */openova-io/* ]] || fail "the placer image $PLACER is not an openova-io image"
[ "$(c '[.imagePullSecrets[] | select(.name == "ghcr-pull")] | length')" = 1 ] \
  || fail "the pod names no pull secret ghcr-pull for the first-party placer image"
echo "  PASS"

echo "[coraza-filter] Case 3: every pass names the pinned SHA-256"
[ "$(c '[.initContainers[].name] | join(" ")')" = "stage-placer place" ] || fail "the init containers are not stage-placer then place"
[ "$(c '[.containers[].name] | join(" ")')" = keep-placed ] || fail "the containers are not keep-placed alone"
[ "$(c '.initContainers[0].args | join(" ")')" = "file-place --self --to /placer/sovereign-ops" ] \
  || fail "stage-placer does not copy the program to the placer volume"
want="file-place --from /plugin.wasm --sha256 $SUM --to $FILE"
[ "$(c '.initContainers[1].args | join(" ")')" = "$want" ] || fail "place does not run: $want"
[ "$(c '.containers[0].args | join(" ")')" = "$want --every 1h" ] || fail "keep-placed does not run: $want --every 1h"
[ "$(c '.initContainers[1].command | join(" ")')" = /placer/sovereign-ops ] || fail "place does not run the staged program"
[ "$(c '.containers[0].command | join(" ")')" = /placer/sovereign-ops ] || fail "keep-placed does not run the staged program"
[ "$(c '[(.initContainers + .containers)[] | ((.command // []) + (.args // []))[] | select(test("(^|/)(ba)?sh$"))] | length')" = 0 ] \
  || fail "a container runs a shell"
echo "  PASS"

echo "[coraza-filter] Case 4: cilium-envoy reads the directory read-only"
[ "$(c '.volumes[] | select(.name == "coraza-filter") | .hostPath.path')" = "$DIR" ] || fail "the placer volume is not $DIR"
vol="$(e ".volumes[] | select(.hostPath.path == \"$DIR\") | .name")"
[ -n "$vol" ] && [ "$(echo "$vol" | wc -l)" = 1 ] || fail "cilium-envoy has no single host path volume $DIR"
[ "$(e "[.containers[].volumeMounts[] | select(.name == \"$vol\")] | length")" -ge 1 ] || fail "cilium-envoy does not mount $DIR"
[ "$(e "[((.initContainers // []) + .containers)[] | (.volumeMounts // [])[] | select(.name == \"$vol\" and (.readOnly != true or .mountPath != \"$DIR\"))] | length")" = 0 ] \
  || fail "cilium-envoy mounts $DIR writable or at another path"
[ "$(yq ea "[.. | select(tag == \"!!map\") | select(.hostPath.path == \"$DIR\")] | length" "$TMP/render.yaml")" = 2 ] \
  || fail "another object than coraza-filter and cilium-envoy mounts $DIR"
[ "$(c '[(.initContainers + .containers)[] | select([.volumeMounts[] | select(.name == "coraza-filter" and .readOnly != true)] | length > 0) | .name] | join(" ")')" = "place keep-placed" ] \
  || fail "other containers than place and keep-placed write $DIR"
[ "$(c "[(.initContainers + .containers)[] | .volumeMounts[] | select(.name == \"coraza-filter\" and .mountPath != \"$DIR\")] | length")" = 0 ] \
  || fail "place or keep-placed mounts the node directory elsewhere than $DIR, where the file is written"
echo "  PASS"

echo "[coraza-filter] Case 5: no NodePort"
[ "$(yq ea '[select(.kind == "Service" and .spec.type == "NodePort")] | length' "$TMP/render.yaml")" = 0 ] || fail "a Service of type NodePort renders"
echo "  PASS"

echo "[coraza-filter] Case 6: the render refuses a broken value"
# refused MESSAGE ARGS...: the render with ARGS fails, saying MESSAGE.
refused() {
  local msg="$1"; shift
  if render "$@" > /dev/null 2> "$TMP/err"; then fail "rendered with $*"; fi
  grep -qF "$msg" "$TMP/err" || fail "$* failed without \"$msg\": $(head -c 300 "$TMP/err")"
}
printf 'cilium:\n  envoy:\n    extraHostPathMounts:\n      - {name: coraza-filter, mountPath: %s, hostPath: %s, readOnly: false}\n' "$DIR" "$DIR" > "$TMP/writable.yaml"
printf 'cilium:\n  envoy:\n    extraHostPathMounts:\n      - {name: coraza-filter, mountPath: /elsewhere, hostPath: %s, readOnly: true}\n' "$DIR" > "$TMP/elsewhere.yaml"
refused "is not <mirror>/proxy-<name>/<repository>@sha256" --set catalystOverlay.corazaFilter.image=harbor.openova.io/proxy-ghcr/corazawaf/coraza-proxy-wasm:0.6.0
refused "is not <mirror>/proxy-<name>/<repository>@sha256" --set catalystOverlay.corazaFilter.image="ghcr.io/corazawaf/coraza-proxy-wasm@sha256:$SUM"
refused "is not 64 lower-case hex digits" --set catalystOverlay.corazaFilter.sha256=abc
refused "cilium-envoy does not mount $DIR" --set cilium.envoy.extraHostPathMounts=null
refused "mounts $DIR writable or at another path" -f "$TMP/writable.yaml"
refused "mounts $DIR writable or at another path" -f "$TMP/elsewhere.yaml"
refused "cilium-envoy does not mount $DIR" --set cilium.envoy.enabled=false
[ "$(render --set catalystOverlay.corazaFilter.enabled=false | yq ea '[select(.metadata.name == "coraza-filter")] | length')" = 0 ] \
  || fail "enabled false still renders coraza-filter"
echo "  PASS"
echo "[coraza-filter] all cases pass"
