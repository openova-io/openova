#!/usr/bin/env bash
# bp-cilium: the mesh layer from Git (NET-131).
#
# The mesh is not set by the bootstrap-kit slot 01: it is the values document
# of ConfigMap flux-system/cilium-mesh-values
# (clusters/_template/sovereign-tls/cilium-mesh-values.yaml), which the slot's
# HelmRelease reads through valuesFrom. Three substitution keys fill it, set
# by first boot only on a Sovereign with more than one region. This test takes
# that document from the tree, substitutes it the way Flux does for
# ${KEY:=default} (a key that is set replaces the expression, any other takes
# its default), and renders the chart with it.
#
# Cases:
#   1. No key set (one region): the mesh is off. No mesh API server, no
#      Service, no Secret cilium-clustermesh, no mesh certificate, no host
#      alias. The chart's own default (no layer at all) renders the same.
#   2. The keys of a two-region Sovereign: the mesh API server runs with
#      KVStoreMesh, behind a ClusterIP Service on 2379 with no node port and
#      no externalTrafficPolicy (the API server refuses one there);
#      KVStoreMesh (Secret cilium-kvstoremesh) dials the peer at
#      https://<peer>.mesh.cilium.io:<port>, and its pod gets the host alias of
#      the peer's address; the agents' Secret cilium-clustermesh lists the peer;
#      the four mesh certificates are cert-manager Certificates of the
#      ClusterIssuer sovereign-mesh-ca, and the chart generates no mesh
#      certificate or authority itself; authMode migration turns the cluster
#      users on.
#   3. A peer item without ips, or without a name, fails the render: an item
#      that names only an address with the chart's own message
#      (templates/clustermesh-proxy-daemonset.yaml), the others with the
#      message of the upstream chart, which refuses them first.
#   4. The clustermesh-proxy takes its image from the chart value, through the
#      platform registry mirror, binds hostPort 12379 and forwards to Service
#      clustermesh-apiserver port 2379; an empty image fails the render.
#   5. The upstream facts the layer relies on, read from the bundled chart
#      (cilium 1.20.4): kvstoremesh on, authMode migration, certificate method
#      helm and Service type NodePort by default (so the layer must set the
#      method and the chart the Service type), and a peer item documents ips.
#   6. The slot holds no inline clustermesh key and no postRenderer, and reads
#      the ConfigMap through valuesFrom with optional true; the ConfigMap is in
#      flux-system and carries reconcile.fluxcd.io/watch: Enabled.
#
# Usage:
#   bash mesh-values-layer.sh [CHART_DIR]   run the cases (CI runs every chart/tests/*.sh this way)
# Needs helm, yq (v4) and tar. Exit 0 pass, 1 fail.
set -euo pipefail
# The seven kinds templates/gateway-api-kinds-required.yaml refuses to render without.
GWAPI_V1_KINDS="gateway.networking.k8s.io/v1/GatewayClass,gateway.networking.k8s.io/v1/Gateway,gateway.networking.k8s.io/v1/HTTPRoute,gateway.networking.k8s.io/v1/GRPCRoute,gateway.networking.k8s.io/v1/TLSRoute,gateway.networking.k8s.io/v1/ReferenceGrant,gateway.networking.k8s.io/v1/BackendTLSPolicy"

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
ROOT="$(cd "$CHART_DIR/../../.." && pwd)"
LAYER="$ROOT/clusters/_template/sovereign-tls/cilium-mesh-values.yaml"
SLOT="$ROOT/clusters/_template/bootstrap-kit/01-cilium.yaml"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

PEER=t01-zoneb
PEER_IP=203.0.113.22
PEER_PORT=12379
ISSUER=sovereign-mesh-ca

fail() { echo "FAIL: $1" >&2; exit 1; }

cd "$CHART_DIR"
if [ ! -d charts ] || [ -z "$(ls -A charts 2> /dev/null)" ]; then
  bash "$ROOT/scripts/helm-dep.sh" build . > /dev/null
fi

# layer <file> [KEY=VALUE...]: writes the values document of the ConfigMap,
# substituted as Flux does: each given key replaces ${KEY:=...}, then every
# remaining ${KEY:=default} becomes its default.
layer() {
  local out=$1 kv key val
  shift
  yq '.data["values.yaml"]' "$LAYER" > "$out.raw"
  [ -s "$out.raw" ] || fail "the ConfigMap holds no values.yaml"
  for kv in "$@"; do
    key=${kv%%=*}
    val=${kv#*=}
    sed -i "s|\${$key:=[^}]*}|$val|g" "$out.raw"
  done
  sed -E 's/\$\{[A-Z_]+:=([^}]*)\}/\1/g' "$out.raw" > "$out"
  if grep -q '\${' "$out"; then fail "a substitution is left in the layer: $(grep '\${' "$out")"; fi
}

# render <out> <helm args...>: helm template of the chart into <out>.
render() {
  local out=$1
  shift
  helm template cilium . --api-versions "$GWAPI_V1_KINDS" --namespace kube-system "$@" > "$out"
}

# count <file> <kind> <name>: how many documents of that kind and name.
count() {
  yq ea "[select(.kind == \"$2\" and .metadata.name == \"$3\")] | length" "$1"
}

echo "[mesh-layer] Case 1: no key set, the mesh is off"
layer "$TMP/off.yaml"
[ "$(yq '.cilium.clustermesh.useAPIServer' "$TMP/off.yaml")" = false ] || fail "with no key the layer does not set useAPIServer: false"
render "$TMP/off.out" -f "$TMP/off.yaml"
render "$TMP/default.out"
for f in off default; do
  [ "$(count "$TMP/$f.out" Deployment clustermesh-apiserver)" = 0 ] || fail "$f: the mesh API server is rendered"
  [ "$(count "$TMP/$f.out" Service clustermesh-apiserver)" = 0 ] || fail "$f: the Service clustermesh-apiserver is rendered"
  [ "$(count "$TMP/$f.out" Secret cilium-clustermesh)" = 0 ] || fail "$f: the Secret cilium-clustermesh is rendered"
  [ "$(yq ea '[select(.kind == "Certificate")] | length' "$TMP/$f.out")" = 0 ] || fail "$f: a Certificate is rendered"
  [ "$(yq ea '[select(.kind == "Secret" and (.metadata.name | test("^clustermesh-apiserver-")))] | length' "$TMP/$f.out")" = 0 ] \
    || fail "$f: a mesh certificate Secret is rendered"
  if grep -q 'mesh.cilium.io' "$TMP/$f.out"; then fail "$f: a mesh host alias or endpoint is rendered"; fi
done
echo "  PASS"

echo "[mesh-layer] Case 2: the keys of a two-region Sovereign turn the mesh on"
PEERS="[{\"name\":\"$PEER\",\"port\":$PEER_PORT,\"ips\":[\"$PEER_IP\"]}]"
layer "$TMP/on.yaml" CILIUM_MESH_ENABLED=true "CILIUM_MESH_PEERS_JSON=$PEERS" CILIUM_MESH_AUTH_MODE=migration
render "$TMP/on.out" -f "$TMP/on.yaml" --set cilium.cluster.name=t01-zonea --set cilium.cluster.id=1
o="$TMP/on.out"
[ "$(count "$o" Deployment clustermesh-apiserver)" = 1 ] || fail "the mesh API server is not rendered"
[ "$(yq ea 'select(.kind == "Deployment" and .metadata.name == "clustermesh-apiserver") | [.spec.template.spec.containers[] | select(.name == "kvstoremesh")] | length' "$o")" = 1 ] \
  || fail "the mesh API server has no container kvstoremesh"
[ "$(yq ea 'select(.kind == "Service" and .metadata.name == "clustermesh-apiserver") | .spec.type' "$o")" = ClusterIP ] \
  || fail "the Service clustermesh-apiserver is not ClusterIP"
[ "$(yq ea 'select(.kind == "Service" and .metadata.name == "clustermesh-apiserver") | [.spec.ports[] | select(.port == 2379 and has("nodePort") == false)] | length' "$o")" = 1 ] \
  || fail "the Service clustermesh-apiserver does not serve 2379 without a node port"
[ "$(yq ea 'select(.kind == "Service" and .metadata.name == "clustermesh-apiserver") | .spec | has("externalTrafficPolicy")' "$o")" = false ] \
  || fail "the ClusterIP Service clustermesh-apiserver carries externalTrafficPolicy, which the API server refuses on a ClusterIP Service"
[ "$(yq ea 'select(.kind == "Secret" and .metadata.name == "cilium-clustermesh") | .data | has("'"$PEER"'")' "$o")" = true ] \
  || fail "the Secret cilium-clustermesh has no entry for $PEER"
yq ea 'select(.kind == "Secret" and .metadata.name == "cilium-kvstoremesh") | .data["'"$PEER"'"]' "$o" | base64 -d > "$TMP/peer.cfg" \
  || fail "the Secret cilium-kvstoremesh has no entry for $PEER"
grep -q "^- https://$PEER.mesh.cilium.io:$PEER_PORT\$" "$TMP/peer.cfg" || { cat "$TMP/peer.cfg" >&2; fail "the entry of $PEER does not name https://$PEER.mesh.cilium.io:$PEER_PORT"; }
[ "$(yq ea 'select(.kind == "Deployment" and .metadata.name == "clustermesh-apiserver") | [.spec.template.spec.hostAliases[] | select(.ip == "'"$PEER_IP"'" and (.hostnames | contains(["'"$PEER"'.mesh.cilium.io"])))] | length' "$o")" = 1 ] \
  || fail "the mesh API server (KVStoreMesh) has no host alias $PEER.mesh.cilium.io -> $PEER_IP"
for c in server admin remote local; do
  n=clustermesh-apiserver-$c-cert
  [ "$(count "$o" Certificate "$n")" = 1 ] || fail "the Certificate $n is not rendered"
  [ "$(yq ea 'select(.kind == "Certificate" and .metadata.name == "'"$n"'") | .spec.issuerRef.kind + "/" + .spec.issuerRef.name' "$o")" = "ClusterIssuer/$ISSUER" ] \
    || fail "the Certificate $n is not issued by ClusterIssuer $ISSUER"
  [ "$(count "$o" Secret "$n")" = 0 ] || fail "the chart generates the Secret $n itself"
done
grep -q -- '--cluster-users-enabled' "$o" || fail "authMode migration does not turn the cluster users on"
echo "  PASS"

echo "[mesh-layer] Case 3: a peer item without ips or without a name fails"
# bad <peers> <text>: the render with these peers fails, and its error holds <text>.
bad() {
  layer "$TMP/bad.yaml" CILIUM_MESH_ENABLED=true "CILIUM_MESH_PEERS_JSON=$1" CILIUM_MESH_AUTH_MODE=migration
  if render "$TMP/bad.out" -f "$TMP/bad.yaml" --set cilium.cluster.name=t01-zonea --set cilium.cluster.id=1 2> "$TMP/bad.err"; then
    fail "a render with the peers $1 succeeded"
  fi
  grep -q -F -- "$2" "$TMP/bad.err" || { cat "$TMP/bad.err" >&2; fail "the render with the peers $1 failed without '$2'"; }
}
# An item that names only a DNS address: the upstream chart renders it; the
# chart's own guard refuses it, because a peer is dialled at its addresses.
bad "[{\"name\":\"$PEER\",\"address\":\"$PEER.example.test\",\"port\":$PEER_PORT}]" \
  'bp-cilium: cilium.clustermesh.config.clusters item 0 has no name or no ips'
# No ips and no address, or empty ips: the upstream chart refuses it first.
bad "[{\"name\":\"$PEER\",\"port\":$PEER_PORT}]" 'missing clustermesh.apiserver.config.clusters.address'
bad "[{\"name\":\"$PEER\",\"port\":$PEER_PORT,\"ips\":[]}]" 'missing clustermesh.apiserver.config.clusters.address'
# No name: the upstream chart refuses it first.
bad "[{\"port\":$PEER_PORT,\"ips\":[\"$PEER_IP\"]}]" '"clustermesh-clusters" at <$cluster.name>'
echo "  PASS"

echo "[mesh-layer] Case 4: the clustermesh-proxy image comes from the chart value"
render "$TMP/proxy.out" --set cilium.clustermeshProxy.enabled=true
p='select(.kind == "DaemonSet" and .metadata.name == "clustermesh-proxy") | .spec.template.spec.containers[0]'
want="$(yq '.cilium.clustermeshProxy.image' values.yaml)"
case "$want" in harbor.openova.io/*) ;; *) fail "the chart value cilium.clustermeshProxy.image '$want' is not on the platform registry mirror";; esac
[ "$(yq ea "$p | .image" "$TMP/proxy.out")" = "$want" ] || fail "the proxy image is not the chart value $want"
[ "$(yq ea "$p | .ports[0].hostPort" "$TMP/proxy.out")" = 12379 ] || fail "the proxy does not bind hostPort 12379"
[ "$(yq ea "$p | .args[2]" "$TMP/proxy.out")" = "TCP:clustermesh-apiserver.kube-system.svc.cluster.local:2379" ] \
  || fail "the proxy does not forward to Service clustermesh-apiserver port 2379"
if render "$TMP/noimage.out" --set cilium.clustermeshProxy.enabled=true --set-string cilium.clustermeshProxy.image= 2> "$TMP/noimage.err"; then
  fail "a render of the proxy with an empty image succeeded"
fi
grep -q -F 'bp-cilium: cilium.clustermeshProxy.image is not set' "$TMP/noimage.err" || { cat "$TMP/noimage.err" >&2; fail "the empty image failed without the chart's message"; }
echo "  PASS"

echo "[mesh-layer] Case 5: the upstream facts of the bundled chart"
tar -xzf charts/cilium-*.tgz -C "$TMP" cilium/values.yaml
u="$TMP/cilium/values.yaml"
[ "$(yq '.clustermesh.apiserver.kvstoremesh.enabled' "$u")" = true ] || fail "upstream kvstoremesh.enabled is not true"
[ "$(yq '.clustermesh.apiserver.tls.authMode' "$u")" = migration ] || fail "upstream tls.authMode is not migration"
[ "$(yq '.clustermesh.apiserver.tls.auto.method' "$u")" = helm ] || fail "upstream tls.auto.method is not helm"
[ "$(yq '.clustermesh.apiserver.service.type' "$u")" = NodePort ] || fail "upstream service.type is not NodePort"
grep -q -E '^    #   ips:$' "$u" || fail "upstream clustermesh.config.clusters items document no ips"
grep -q -E '^        # - certmanager: ' "$u" || fail "upstream tls.auto.method documents no certmanager"
echo "  PASS"

echo "[mesh-layer] Case 6: the slot holds no inline clustermesh key and reads the layer"
s='select(.kind == "HelmRelease" and .metadata.name == "bp-cilium")'
[ "$(yq ea "$s | .spec.values.cilium | has(\"clustermesh\")" "$SLOT")" = false ] || fail "the slot sets cilium.clustermesh inline"
[ "$(yq ea "$s | .spec | has(\"postRenderers\")" "$SLOT")" = false ] || fail "the slot still has postRenderers"
[ "$(yq ea "$s | [.spec.valuesFrom[] | select(.kind == \"ConfigMap\" and .name == \"cilium-mesh-values\" and .valuesKey == \"values.yaml\" and .optional == true)] | length" "$SLOT")" = 1 ] \
  || fail "the slot does not read ConfigMap cilium-mesh-values (values.yaml, optional) through valuesFrom"
[ "$(yq '.metadata.namespace + "/" + .metadata.labels["reconcile.fluxcd.io/watch"]' "$LAYER")" = flux-system/Enabled ] \
  || fail "the ConfigMap is not in flux-system with the label reconcile.fluxcd.io/watch: Enabled"
echo "  PASS"

echo "[mesh-layer] all cases passed"
