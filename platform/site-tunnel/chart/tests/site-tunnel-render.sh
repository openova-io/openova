#!/usr/bin/env bash
# bp-site-tunnel render tests.
#
#   1. Default values render ZERO objects (a region of one provider).
#   2. Enabled with one tunnel object it renders exactly ServiceAccount,
#      Role, RoleBinding, ConfigMap and DaemonSet; one case per object.
#   3. No Service of any type, no NodePort, no Secret, no container port.
#   4. The golden fixture of the tunnel's one shape (the parent's real output
#      for region A of the two-region pair,
#      products/catalyst/bootstrap/api/internal/sitetunnel/testdata/two-region-pair.json)
#      is the tunnel's value, and the agent's configuration file equals it
#      field for field: the chart translates nothing. A missing required
#      field fails the render by its name.
#   5. The render fails on two tunnel objects and on a missing digest; the
#      image is repository@digest, the chart's pin, never a tag.
#   6. Enabled with no object, the agent still runs (it removes old state).
#   7. The readiness probe is exactly `/site-tunnel probe` with the agent's
#      flags, an exec probe; no liveness or startup probe; no port anywhere.
#   8. ci/nodeport-render-values.yaml (the render the no-nodeports guard
#      scans) renders the five objects and no Service.
#   9. The Pod names the pull Secret ghcr-pull.
#
# Usage: bash tests/site-tunnel-render.sh [chart-dir]
set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT

fail() { echo "FAIL: $*" >&2; exit 1; }

# The chart's own pin (values.yaml, image.digest): the renders below use it.
DIGEST=$(yq '.image.digest' "$CHART_DIR/values.yaml")

# The golden fixture: Helm values {"tunnel": <region A's SITE_TUNNEL_JSON>},
# the parent's real output, read by the parent's test, the agent's test and
# this one (the chart is platform/site-tunnel/chart, three levels below the
# root of the repository).
ROOT="$(cd "$CHART_DIR/../../.." && pwd)"
FIXTURE="$ROOT/products/catalyst/bootstrap/api/internal/sitetunnel/testdata/two-region-pair.json"
[ -f "$FIXTURE" ] || fail "the golden fixture of the tunnel's shape is missing: $FIXTURE"

render() { helm template site-tunnel "$CHART_DIR" --namespace kube-system "$@"; }
count_kind() { yq eval-all -N "select(.kind == \"$2\") | .kind" "$1" | grep -c . || true; }
count_objects() { grep -c '^kind:' "$1" || true; }
config_of() { yq eval-all -N 'select(.kind == "ConfigMap") | .data."config.yaml"' "$1"; }

# The fixture with enabled=true, for the cases that add --set to it.
yq -p=json -o=yaml '.enabled = true' "$FIXTURE" > "$TMP/paired.yaml"

echo "[bp-site-tunnel] case 1: default values render zero objects"
render > "$TMP/default.yaml"
n=$(count_objects "$TMP/default.yaml")
[ "$n" = "0" ] || fail "default render holds $n objects, want 0"
# The fixture without enabled=true still renders nothing.
render -f "$FIXTURE" > "$TMP/off.yaml"
n=$(count_objects "$TMP/off.yaml")
[ "$n" = "0" ] || fail "enabled=false with a tunnel object renders $n objects, want 0"
echo "  PASS"

# The golden fixture file itself is the values; the test sets only enabled.
render -f "$FIXTURE" --set enabled=true > "$TMP/on.yaml"

echo "[bp-site-tunnel] case 2: enabled renders exactly the five objects"
n=$(count_objects "$TMP/on.yaml")
[ "$n" = "5" ] || fail "enabled render holds $n objects, want 5"
for k in ServiceAccount Role RoleBinding ConfigMap DaemonSet; do
  c=$(count_kind "$TMP/on.yaml" "$k")
  [ "$c" = "1" ] || fail "want one $k, got $c"
done
echo "  PASS"

echo "[bp-site-tunnel] case 3: ServiceAccount site-tunnel with its token mounted"
sa=$(yq eval-all -N 'select(.kind == "ServiceAccount") | .metadata.namespace + "/" + .metadata.name + " " + (.automountServiceAccountToken | tostring)' "$TMP/on.yaml")
[ "$sa" = "kube-system/site-tunnel true" ] || fail "ServiceAccount is '$sa'"
echo "  PASS"

echo "[bp-site-tunnel] case 4: Role limited to the one status ConfigMap"
role=$(yq eval-all -N -o=json -I=0 'select(.kind == "Role") | .rules' "$TMP/on.yaml")
want='[{"apiGroups":[""],"resources":["configmaps"],"resourceNames":["site-tunnel-status"],"verbs":["get","update","delete"]},{"apiGroups":[""],"resources":["configmaps"],"verbs":["create"]}]'
[ "$role" = "$want" ] || fail "Role rules are $role"
echo "  PASS"

echo "[bp-site-tunnel] case 5: RoleBinding binds the Role to the ServiceAccount"
rb=$(yq eval-all -N 'select(.kind == "RoleBinding") | .roleRef.kind + "/" + .roleRef.name + " " + .subjects[0].kind + "/" + .subjects[0].namespace + "/" + .subjects[0].name' "$TMP/on.yaml")
[ "$rb" = "Role/site-tunnel ServiceAccount/kube-system/site-tunnel" ] || fail "RoleBinding is '$rb'"
echo "  PASS"

echo "[bp-site-tunnel] case 6: the agent's file equals the golden fixture field for field"
config_of "$TMP/on.yaml" > "$TMP/config.yaml"
[ "$(yq 'keys | join(",")' "$TMP/config.yaml")" = "tunnel" ] || fail "config.yaml has top keys other than tunnel"
# Every leaf, path = value, both sides: the fixture's tunnel and the agent's file.
yq -p=json -o=props '{"tunnel": .tunnel}' "$FIXTURE" | sort > "$TMP/want.props"
yq -o=props '.' "$TMP/config.yaml" | sort > "$TMP/got.props"
n=$(grep -c . "$TMP/want.props" || true)
[ "$n" = "13" ] || fail "the fixture holds $n fields, want 13 (5 on the object, 8 on its one peer)"
diff -u "$TMP/want.props" "$TMP/got.props" > "$TMP/props.diff" || fail "the agent's file differs from the golden fixture: $(cat "$TMP/props.diff")"
# The same as JSON, keys sorted: no field added, none dropped, no type changed.
want=$(yq -p=json -o=json -I=0 '{"tunnel": .tunnel} | sort_keys(..)' "$FIXTURE")
got=$(yq -o=json -I=0 'sort_keys(..)' "$TMP/config.yaml")
[ "$got" = "$want" ] || fail "the agent's file is $got, the fixture is $want"
if grep -q -E 'allowedIPs|persistentKeepalive|probePort' "$TMP/config.yaml"; then fail "a key outside the one shape reaches the agent's file"; fi
echo "  PASS"

echo "[bp-site-tunnel] case 7: DaemonSet on the control-plane nodes, host network"
ds() { yq eval-all -N "select(.kind == \"DaemonSet\") | $1" "$TMP/on.yaml"; }
[ "$(ds '.spec.template.spec.hostNetwork')" = "true" ] || fail "hostNetwork is not true"
[ "$(ds '.spec.template.spec.dnsPolicy')" = "ClusterFirstWithHostNet" ] || fail "dnsPolicy is not ClusterFirstWithHostNet"
[ "$(ds '.spec.template.spec.nodeSelector."node-role.kubernetes.io/control-plane"')" = "true" ] || fail "no control-plane nodeSelector"
[ "$(ds '.spec.template.spec.tolerations | to_json(0)')" = '[{"operator":"Exists"}]' ] || fail "tolerations are not [operator: Exists]"
[ "$(ds '.spec.template.spec.serviceAccountName')" = "site-tunnel" ] || fail "serviceAccountName is not site-tunnel"
[ "$(ds '.spec.template.spec.containers | length')" = "1" ] || fail "want one container"
[ "$(ds '.spec.template.spec.containers[0].image')" = "ghcr.io/openova-io/openova/site-tunnel@$DIGEST" ] || fail "image is not repository@digest"
[ "$(ds '.spec.template.spec.containers[0].env[] | select(.name == "NODE_IP") | .valueFrom.fieldRef.fieldPath')" = "status.hostIP" ] || fail "NODE_IP is not the host address"
args=$(ds '.spec.template.spec.containers[0].args | join(" ")')
[ "$args" = "-config=/etc/site-tunnel/config.yaml -key-file=/var/lib/site-tunnel/private.key -link=wg-site -status-namespace=kube-system -status-name=site-tunnel-status" ] || fail "args are '$args'"
echo "  PASS"

echo "[bp-site-tunnel] case 8: not privileged; the one capability is NET_ADMIN; one host folder"
[ "$(ds '.spec.template.spec.containers[0].securityContext | has("privileged")')" = "false" ] || fail "privileged is set"
[ "$(ds '.spec.template.spec.containers[0].securityContext.capabilities.add | to_json(0)')" = '["NET_ADMIN"]' ] || fail "the added capabilities are not exactly [NET_ADMIN]"
[ "$(ds '.spec.template.spec.containers[0].securityContext.capabilities.drop | to_json(0)')" = '["ALL"]' ] || fail "the other capabilities are not dropped"
sc=$(ds '.spec.template.spec.containers[0].securityContext | to_json(0)')
[ "$sc" = '{"allowPrivilegeEscalation":false,"capabilities":{"add":["NET_ADMIN"],"drop":["ALL"]},"readOnlyRootFilesystem":true}' ] || fail "securityContext is $sc"
[ "$(ds '[.spec.template.spec.volumes[] | select(has("hostPath"))] | length')" = "1" ] || fail "want exactly one hostPath volume"
[ "$(ds '.spec.template.spec | has("securityContext")')" = "false" ] || fail "an unexpected Pod securityContext"
[ "$(ds '[.spec.template.spec.hostPID, .spec.template.spec.hostIPC] | map(select(. == true)) | length')" = "0" ] || fail "hostPID or hostIPC is set"
echo "  PASS"

echo "[bp-site-tunnel] case 9: the private key lives in a host folder, never a Secret"
[ "$(ds '.spec.template.spec.volumes[] | select(.name == "keys") | .hostPath.path + " " + .hostPath.type')" = "/var/lib/site-tunnel DirectoryOrCreate" ] || fail "keys volume is not hostPath /var/lib/site-tunnel"
[ "$(ds '.spec.template.spec.containers[0].volumeMounts[] | select(.name == "keys") | .mountPath')" = "/var/lib/site-tunnel" ] || fail "keys mount path"
[ "$(ds '.spec.template.spec.volumes[] | select(.name == "config") | .configMap.name')" = "site-tunnel-config" ] || fail "config volume"
[ "$(ds '[.spec.template.spec.volumes[] | select(has("secret"))] | length')" = "0" ] || fail "a Secret volume is mounted"
[ "$(count_kind "$TMP/on.yaml" Secret)" = "0" ] || fail "a Secret is rendered"
echo "  PASS"

echo "[bp-site-tunnel] case 10: no Service of any type, no port, no NodePort"
[ "$(count_kind "$TMP/on.yaml" Service)" = "0" ] || fail "a Service is rendered"
[ "$(ds '.spec.template.spec.containers[0] | has("ports")')" = "false" ] || fail "the container declares ports"
[ "$(yq eval-all -N '[.. | select(tag == "!!map" and has("nodePort"))] | length' "$TMP/on.yaml" | grep -cv '^0$' || true)" = "0" ] || fail "a nodePort key is rendered"
if grep -qi 'nodePort' "$TMP/on.yaml"; then fail "the word nodePort appears in the render"; fi
# No port is opened anywhere in the render: no ports list, no container or
# host port, no probe on a port.
ported=$(yq eval-all -N '[.. | select(tag == "!!map" and (has("ports") or has("containerPort") or has("hostPort") or has("port") or has("httpGet") or has("tcpSocket") or has("grpc")))] | length' "$TMP/on.yaml" | grep -cv '^0$' || true)
[ "$ported" = "0" ] || fail "the render opens a port"
echo "  PASS"

echo "[bp-site-tunnel] case 11: a missing required field fails the render by its name; an explicit 0 passes"
for k in nodeAddress tunnelAddress listenPort mtu routeMTU peers; do
  yq -p=json -o=yaml ".enabled = true | del(.tunnel[0].$k)" "$FIXTURE" > "$TMP/miss.yaml"
  if render -f "$TMP/miss.yaml" > /dev/null 2> "$TMP/err11"; then fail "the tunnel without $k rendered"; fi
  grep -qF "tunnel field $k is missing" "$TMP/err11" || fail "the tunnel without $k failed for another reason: $(cat "$TMP/err11")"
done
for k in name publicKey endpoint nodeCIDR podCIDR tunnelAddress gatewayAddress keepalive; do
  yq -p=json -o=yaml ".enabled = true | del(.tunnel[0].peers[0].$k)" "$FIXTURE" > "$TMP/miss.yaml"
  if render -f "$TMP/miss.yaml" > /dev/null 2> "$TMP/err11"; then fail "the peer without $k rendered"; fi
  grep -qF "tunnel peers[0] field $k is missing" "$TMP/err11" || fail "the peer without $k failed for another reason: $(cat "$TMP/err11")"
done
# Presence, not value: routeMTU 0 and a peer keepalive 0 are passed on as 0.
yq -p=json -o=yaml '.enabled = true | .tunnel[0].peers[0].keepalive = 0 | .tunnel[0].mtu = 1380' "$FIXTURE" > "$TMP/zero.yaml"
render -f "$TMP/zero.yaml" > "$TMP/own.yaml"
got=$(config_of "$TMP/own.yaml" | yq -o=json -I=0 '[.tunnel[0].mtu, .tunnel[0].routeMTU, .tunnel[0].peers[0].keepalive]')
[ "$got" = '[1380,0,0]' ] || fail "the object is $got, want [1380,0,0]"
echo "  PASS"

echo "[bp-site-tunnel] case 12: two tunnel objects fail the render"
if render -f "$TMP/paired.yaml" --set-json 'tunnel=[{"nodeAddress":"10.0.1.10"},{"nodeAddress":"10.0.1.11"}]' > /dev/null 2> "$TMP/err2"; then
  fail "two tunnel objects rendered"
fi
grep -q 'at most one' "$TMP/err2" || fail "two objects failed for another reason: $(cat "$TMP/err2")"
echo "  PASS"

echo "[bp-site-tunnel] case 13: enabled without a digest fails the render"
if render -f "$TMP/paired.yaml" --set image.digest="" > /dev/null 2> "$TMP/err3"; then
  fail "an empty digest rendered"
fi
grep -q 'only by digest' "$TMP/err3" || fail "empty digest failed for another reason: $(cat "$TMP/err3")"
if render -f "$TMP/paired.yaml" --set image.digest="latest" > /dev/null 2>&1; then
  fail "a digest that is not sha256:<hex> rendered"
fi
echo "  PASS"

echo "[bp-site-tunnel] case 14: enabled with no object still runs the agent (it removes old state)"
render --set enabled=true --set image.digest="$DIGEST" > "$TMP/empty.yaml"
[ "$(count_kind "$TMP/empty.yaml" DaemonSet)" = "1" ] || fail "no DaemonSet when the list is empty"
config_of "$TMP/empty.yaml" > "$TMP/empty-config.yaml"
[ "$(yq -o=json -I=0 '.' "$TMP/empty-config.yaml")" = '{"tunnel":[]}' ] || fail "empty config is $(cat "$TMP/empty-config.yaml")"
echo "  PASS"

echo "[bp-site-tunnel] case 15: the readiness probe runs 'site-tunnel probe' with the agent's flags; no liveness probe"
probe=$(ds '.spec.template.spec.containers[0].readinessProbe | to_json(0)')
want='{"exec":{"command":["/site-tunnel","probe","-config=/etc/site-tunnel/config.yaml","-key-file=/var/lib/site-tunnel/private.key","-link=wg-site","-status-namespace=kube-system","-status-name=site-tunnel-status"]},"periodSeconds":10,"timeoutSeconds":10,"failureThreshold":3}'
[ "$probe" = "$want" ] || fail "readinessProbe is $probe"
# The flags after `probe` are the agent's own, so the two cannot drift. Both
# lists are read item by item and compared as lists: `[]` iterates on every
# yq v4, where an array slice (`command[2:]`) prints [] on the CI's v4.44.3.
mapfile -t cmd < <(ds '.spec.template.spec.containers[0].readinessProbe.exec.command[]')
mapfile -t args < <(ds '.spec.template.spec.containers[0].args[]')
[ "${#args[@]}" -gt 0 ] || fail "the agent has no flags"
[ "${#cmd[@]}" -eq $(( ${#args[@]} + 2 )) ] || fail "the probe has ${#cmd[@]} items, the agent ${#args[@]} flags"
[ "${cmd[0]} ${cmd[1]}" = "/site-tunnel probe" ] || fail "the probe runs '${cmd[0]} ${cmd[1]}'"
for i in "${!args[@]}"; do
  [ "${cmd[$((i + 2))]}" = "${args[$i]}" ] || fail "the probe's flag $((i + 1)) is '${cmd[$((i + 2))]}', the agent's '${args[$i]}'"
done
[ "$(ds '.spec.template.spec.containers[0] | has("livenessProbe")')" = "false" ] || fail "a liveness probe is set"
[ "$(ds '.spec.template.spec.containers[0] | has("startupProbe")')" = "false" ] || fail "a startup probe is set"
# Period, timeout and threshold are values.
render -f "$TMP/paired.yaml" --set readiness.periodSeconds=20 --set readiness.timeoutSeconds=15 --set readiness.failureThreshold=4 > "$TMP/probe.yaml"
got=$(yq eval-all -N 'select(.kind == "DaemonSet") | .spec.template.spec.containers[0].readinessProbe | [.periodSeconds, .timeoutSeconds, .failureThreshold] | to_json(0)' "$TMP/probe.yaml")
[ "$got" = '[20,15,4]' ] || fail "probe values are $got, want [20,15,4]"
# The probe adds nothing to the privileges: still not privileged, still only NET_ADMIN.
[ "$(ds '.spec.template.spec.containers[0].securityContext | has("privileged")')" = "false" ] || fail "privileged is set"
[ "$(ds '.spec.template.spec.containers[0].securityContext.capabilities.add | to_json(0)')" = '["NET_ADMIN"]' ] || fail "the added capabilities are not exactly [NET_ADMIN]"
# One provider still renders nothing.
[ "$(count_objects "$TMP/default.yaml")" = "0" ] || fail "the default render is no longer empty"
echo "  PASS"

echo "[bp-site-tunnel] case 16: ci/nodeport-render-values.yaml renders the five objects, no Service, no port"
# scripts/check-no-nodeports.sh scans this render, since the default one is empty.
render -f "$CHART_DIR/ci/nodeport-render-values.yaml" > "$TMP/ci.yaml"
n=$(count_objects "$TMP/ci.yaml")
[ "$n" = "5" ] || fail "the ci render holds $n objects, want 5"
for k in ServiceAccount Role RoleBinding ConfigMap DaemonSet; do
  c=$(count_kind "$TMP/ci.yaml" "$k")
  [ "$c" = "1" ] || fail "the ci render: want one $k, got $c"
done
[ "$(count_kind "$TMP/ci.yaml" Service)" = "0" ] || fail "the ci render holds a Service"
if grep -qi 'nodePort' "$TMP/ci.yaml"; then fail "the word nodePort appears in the ci render"; fi
ported=$(yq eval-all -N '[.. | select(tag == "!!map" and (has("ports") or has("containerPort") or has("hostPort") or has("port")))] | length' "$TMP/ci.yaml" | grep -cv '^0$' || true)
[ "$ported" = "0" ] || fail "the ci render opens a port"
echo "  PASS"

echo "[bp-site-tunnel] case 17: the image is by digest (the chart's pin), never a tag"
[[ "$DIGEST" =~ ^sha256:[a-f0-9]{64}$ ]] || fail "values.yaml image.digest is '$DIGEST', not sha256:<64 hex>"
img=$(ds '.spec.template.spec.containers[0].image')
[ "$img" = "ghcr.io/openova-io/openova/site-tunnel@$DIGEST" ] || fail "image is '$img'"
[ "$(yq '.image | has("tag")' "$CHART_DIR/values.yaml")" = "false" ] || fail "values.yaml carries an image tag"
case "${img%@*}" in *:*) fail "the image reference carries a tag: $img" ;; esac
[ "$(yq eval-all -N 'select(.kind == "DaemonSet") | .spec.template.spec.containers[0].image' "$TMP/ci.yaml")" = "$img" ] || fail "the ci render runs another image"
echo "  PASS"

echo "[bp-site-tunnel] case 18: the Pod names the pull Secret ghcr-pull at the chart's defaults"
[ "$(ds '.spec.template.spec.imagePullSecrets | to_json(0)')" = '[{"name":"ghcr-pull"}]' ] || fail "imagePullSecrets is not [ghcr-pull]"
echo "  PASS"

echo "All cases PASS"
