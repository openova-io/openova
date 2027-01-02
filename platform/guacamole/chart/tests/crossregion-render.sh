#!/usr/bin/env bash
# bp-guacamole — cross-region render test (#5358, ACC-250). Every region runs
# its own access controller, which opens the sessions of its own region's
# targets; the Service access-controller is local in each (no ClusterMesh
# annotation). With access.crossRegion on, the controller is told the broker
# of each region (--regional-hostnames) and the audience of its own region's
# gate (--token-region-audience). On a pair of regions the controller's pods
# carry the label access.openova.io/region and three ClusterMesh global
# Services stand beside the local one, each selecting one region's pods:
# access-controller-global (the writer region, the common host) and
# access-controller-<region id>, shared only in the region they select.
# Only the primary self-registers the Application. The chart renders no
# network policy of its own.
# Every case has the cilium.io/v2 and apps.openova.io/v1 APIs, the slot's
# bootstrapOwned values and a digest, and compares the full list of objects:
#   1. primary + a peer, regions as objects, no writer: controller, Service,
#      Application, the global Services of the writer (itself) and of both
#      regions; the brokers of both regions, this region's audience
#   2. secondary + a peer, regions as ids, a host override, writer region-a:
#      controller and Services, no Application; its own audience and the
#      overridden host; only its own region's Service is shared; apart from
#      the regional arguments and label its controller is the primary's, so
#      it stores and removes the recordings of its own region
#   3. crossRegion off, role secondary, a peer: controller, Application, no
#      regional argument, no global Service, no region label
#   4. primary, no peer, no regions: this region's broker only, no global
#      Service, no region label
#   5. role standby: the render fails and names the role
#   6. a region id that is not a DNS label: the render fails and names it
#   7. a promotion, writer region-b: in region-a the common host's Service
#      selects region-b and is not shared; in region-b it is shared
#   8. a writer that is not one of the regions, and a secondary with no
#      writer: the render fails and names it

set -euo pipefail

chart_dir="$(cd "$(dirname "$0")/.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

fail() { echo "FAIL: $*"; exit 1; }
same() {
  [ "$2" = "$3" ] || fail "$1 is [$2], want [$3]"
  echo "PASS: $1 is [$3]"
}

if [ -z "$(ls -A "$chart_dir/charts" 2>/dev/null)" ]; then
  helm dependency build "$chart_dir" > /dev/null || fail "helm dependency build failed: nothing was rendered"
fi

base=(
  --namespace guacamole
  --api-versions cilium.io/v2
  --api-versions apps.openova.io/v1
  --set bootstrapOwned.enabled=true
  --set bootstrapOwned.helmRelease.name=bp-guacamole
  --set access.sovereignFQDN=t1.omani.works
  --set "access.controller.image.digest=sha256:$(printf '0123456789abcdef%.0s' 1 2 3 4)"
  --set access.frameRenderer.image.digest= # the renderer's digest the build writes is pinned empty, as render.sh does
)
CONTROLLER="$(printf '%s\n' "ClusterRole /bp-guacamole-access-controller" "ClusterRoleBinding /bp-guacamole-access-controller" \
  "Deployment guacamole/access-controller" "Role guacamole/access-controller-leader-election" \
  "RoleBinding guacamole/access-controller-leader-election" "ServiceAccount guacamole/access-controller" \
  "SecretProviderClass guacamole/access-controller-bus-e1" "SecretProviderClass guacamole/access-recordings" "ConfigMap guacamole/access-review-rules" "ConfigMap guacamole/access-rdp-accounts")"
ALWAYS="$(printf '%s\n' "Service guacamole/access-controller" "ValidatingAdmissionPolicy /access-kinds-writers" \
  "ValidatingAdmissionPolicyBinding /access-kinds-writers" "CiliumClusterwideNetworkPolicy /access-session-base" \
  "ValidatingAdmissionPolicy /access-session-pods" "ValidatingAdmissionPolicyBinding /access-session-pods" \
  "ValidatingAdmissionPolicy /access-session-token" "ValidatingAdmissionPolicyBinding /access-session-token")"
APP="Application guacamole/guacamole"
MESH="$(printf '%s\n' "Service guacamole/access-controller-global" "Service guacamole/access-controller-region-a" \
  "Service guacamole/access-controller-region-b")"

# The regions as slot 52 stamps them: a JSON array string.
printf '%s\n' "access:" "  crossRegion:" "    regions: '[{\"cloudRegion\":\"region-a\"},{\"cloudRegion\":\"region-b\"}]'" > "$TMP/objects.yaml"
printf '%s\n' "access:" "  crossRegion:" "    regions: '[\"region-b\", \"region-a\", \"region-b\"]'" \
  "    regionalHostnames: {region-a: access-a.t1.omani.works}" > "$TMP/ids.yaml"

# render <case> <want objects> <helm args...>: the full sorted list of objects
# is <want>, and the local Service access-controller carries no annotation.
render() {
  local name="$1" want="$2"
  shift 2
  helm template guacamole "$chart_dir" "${base[@]}" "$@" > "$TMP/$name.yaml"
  same "the objects of $name" "$(yq -N '.kind + " " + (.metadata.namespace // "") + "/" + .metadata.name' "$TMP/$name.yaml" | LC_ALL=C sort)" \
    "$(printf '%s\n' "$want" | LC_ALL=C sort)"
  same "the Service annotations of $name" "$(yq -N -o=json -I=0 'select(.kind == "Service" and .metadata.name == "access-controller") | .metadata.annotations' "$TMP/$name.yaml")" "null"
}
# regional <case>: the controller's regional arguments, one a line.
regional() {
  yq -N 'select(.kind == "Deployment") | .spec.template.spec.containers[0].args[] | select(test("^--(regional-hostnames|token-region-audience)="))' "$TMP/$1.yaml"
}
# controller <case>: the controller's Deployment without the regional arguments
# and label, and the binding of the recordings bucket it mounts.
controller() {
  yq -N -o=json -I=0 'select((.kind == "Deployment" or .kind == "SecretProviderClass") and .metadata.namespace == "guacamole")
    | del(.spec.template.metadata.labels["access.openova.io/region"])
    | del(.spec.template.spec.containers[]?.args[] | select(test("^--(region-id|regional-hostnames|token-region-audience)=")))' "$TMP/$1.yaml"
}
# mesh <case>: each global Service, its annotations, its region selector and
# its ports, one a line, sorted by name.
mesh() {
  yq -N 'select(.kind == "Service" and .metadata.name != "access-controller") | .metadata.name
    + " global=" + .metadata.annotations["service.cilium.io/global"]
    + " shared=" + .metadata.annotations["service.cilium.io/shared"]
    + " region=" + .spec.selector["access.openova.io/region"]
    + " name=" + .spec.selector["app.kubernetes.io/name"]
    + " ports=" + ([.spec.ports[] | .name + ":" + (.port | tostring)] | join(","))' "$TMP/$1.yaml" | LC_ALL=C sort
}
# podregion <case>: the region label of the controller's pods.
podregion() {
  yq -N 'select(.kind == "Deployment" and .metadata.name == "access-controller") | .spec.template.metadata.labels["access.openova.io/region"]' "$TMP/$1.yaml"
}
# meshline <name> <shared> <region>: one line of mesh.
meshline() {
  printf '%s global=true shared=%s region=%s name=access-controller ports=http:8080\n' "$1" "$2" "$3"
}

render primary "$(printf '%s\n' "$CONTROLLER" "$ALWAYS" "$APP" "$MESH")" -f "$TMP/objects.yaml" --set access.regionID=region-a \
  --set access.crossRegion.enabled=true --set access.crossRegion.role=primary --set 'access.crossRegion.peerClusters={peer-mesh-b}'
same "the regional arguments of the primary" "$(regional primary)" "$(printf '%s\n' \
  "--regional-hostnames=region-a=guacamole-region-a.t1.omani.works,region-b=guacamole-region-b.t1.omani.works" \
  "--token-region-audience=guacamole-gate-region-a")"
same "the global Services of the primary, no writer named" "$(mesh primary)" "$(meshline access-controller-global true region-a
  meshline access-controller-region-a true region-a
  meshline access-controller-region-b false region-b)"
same "the region label of the primary's controller" "$(podregion primary)" "region-a"

render secondary "$(printf '%s\n' "$CONTROLLER" "$ALWAYS" "$MESH")" -f "$TMP/ids.yaml" --set access.regionID=region-b \
  --set access.crossRegion.enabled=true --set access.crossRegion.role=secondary --set 'access.crossRegion.peerClusters={peer-mesh-a}' \
  --set access.crossRegion.writerRegion=region-a
same "the regional arguments of the secondary" "$(regional secondary)" "$(printf '%s\n' \
  "--regional-hostnames=region-a=access-a.t1.omani.works,region-b=guacamole-region-b.t1.omani.works" \
  "--token-region-audience=guacamole-gate-region-b")"
same "the global Services of the secondary, writer region-a" "$(mesh secondary)" "$(meshline access-controller-global false region-a
  meshline access-controller-region-a false region-a
  meshline access-controller-region-b true region-b)"
same "the region label of the secondary's controller" "$(podregion secondary)" "region-b"
secondary="$(controller secondary)"
[[ "$secondary" == *--recording-binding-dir=* ]] || fail "the secondary's controller has no recordings bucket"
[ "$secondary" = "$(controller primary)" ] || fail "the secondary's controller differs from the primary's in more than the region: $(diff <(controller primary | yq -P) <(controller secondary | yq -P))"
echo "PASS: the secondary's controller stores and removes recordings as the primary's does"

# 7. A promotion: the ConfigMap sovereign-writer names region-b; the roles stay.
render promoted-a "$(printf '%s\n' "$CONTROLLER" "$ALWAYS" "$APP" "$MESH")" -f "$TMP/objects.yaml" --set access.regionID=region-a \
  --set access.crossRegion.enabled=true --set access.crossRegion.role=primary --set 'access.crossRegion.peerClusters={peer-mesh-b}' \
  --set access.crossRegion.writerRegion=region-b
same "the global Services of region-a after a promotion of region-b" "$(mesh promoted-a)" "$(meshline access-controller-global false region-b
  meshline access-controller-region-a true region-a
  meshline access-controller-region-b false region-b)"
render promoted-b "$(printf '%s\n' "$CONTROLLER" "$ALWAYS" "$MESH")" -f "$TMP/objects.yaml" --set access.regionID=region-b \
  --set access.crossRegion.enabled=true --set access.crossRegion.role=secondary --set 'access.crossRegion.peerClusters={peer-mesh-a}' \
  --set access.crossRegion.writerRegion=region-b
same "the global Services of region-b after its promotion" "$(mesh promoted-b)" "$(meshline access-controller-global true region-b
  meshline access-controller-region-a false region-a
  meshline access-controller-region-b true region-b)"

render disabled "$(printf '%s\n' "$CONTROLLER" "$ALWAYS" "$APP")" -f "$TMP/objects.yaml" --set access.regionID=region-a \
  --set access.crossRegion.enabled=false --set access.crossRegion.role=secondary --set 'access.crossRegion.peerClusters={peer-mesh-a}'
same "the regional arguments with crossRegion off" "$(regional disabled)" ""
same "the region label with crossRegion off" "$(podregion disabled)" "null"

render no-peer "$(printf '%s\n' "$CONTROLLER" "$ALWAYS" "$APP")" --set access.regionID=region-a \
  --set access.crossRegion.enabled=true --set access.crossRegion.role=primary
same "the regional arguments with no regions" "$(regional no-peer)" "$(printf '%s\n' \
  "--regional-hostnames=region-a=guacamole-region-a.t1.omani.works" "--token-region-audience=guacamole-gate-region-a")"
same "the region label with no regions" "$(podregion no-peer)" "null"

# 5. An unknown role fails the render and names it.
if helm template guacamole "$chart_dir" "${base[@]}" \
    --set access.crossRegion.enabled=true --set access.crossRegion.role=standby > /dev/null 2> "$TMP/standby.err"; then
  fail "case 5, access.crossRegion.role=standby rendered instead of failing"
fi
grep -qF 'invalid access.crossRegion.role "standby"' "$TMP/standby.err" || fail "case 5, the render failed without naming the role: $(cat "$TMP/standby.err")"
echo "PASS: case 5, access.crossRegion.role=standby fails the render and names the role"

# 6. A region id that is not a DNS label fails the render and names it.
if helm template guacamole "$chart_dir" "${base[@]}" --set access.regionID=region-a \
    --set access.crossRegion.enabled=true --set-string 'access.crossRegion.regions=["Region_B"]' > /dev/null 2> "$TMP/label.err"; then
  fail "case 6, the region id Region_B rendered instead of failing"
fi
grep -qF 'region id "Region_B" is not a DNS label' "$TMP/label.err" || fail "case 6, the render failed without naming the id: $(cat "$TMP/label.err")"
echo "PASS: case 6, the region id Region_B fails the render and names it"

# 8. A writer that is not one of the regions, and a secondary with no writer.
if helm template guacamole "$chart_dir" "${base[@]}" -f "$TMP/objects.yaml" --set access.regionID=region-a \
    --set access.crossRegion.enabled=true --set access.crossRegion.writerRegion=region-c > /dev/null 2> "$TMP/writer.err"; then
  fail "case 8, the writer region-c rendered instead of failing"
fi
grep -qF 'writerRegion "region-c" is not one of the regions region-a,region-b' "$TMP/writer.err" || fail "case 8, the render failed without naming the writer: $(cat "$TMP/writer.err")"
echo "PASS: case 8, the writer region-c fails the render and names it"
if helm template guacamole "$chart_dir" "${base[@]}" -f "$TMP/objects.yaml" --set access.regionID=region-b \
    --set access.crossRegion.enabled=true --set access.crossRegion.role=secondary > /dev/null 2> "$TMP/nowriter.err"; then
  fail "case 8, a secondary with no writer rendered instead of failing"
fi
grep -qF 'writerRegion is empty in the secondary region "region-b"' "$TMP/nowriter.err" || fail "case 8, the render failed without naming the region: $(cat "$TMP/nowriter.err")"
echo "PASS: case 8, a secondary with no writer fails the render and names its region"

echo "[bp-guacamole] cross-region render test: ALL PASS"
