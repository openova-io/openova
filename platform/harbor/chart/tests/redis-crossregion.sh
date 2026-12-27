#!/usr/bin/env bash
# bp-harbor — cross-region session/queue/cache store wiring guard (#5406).
#
# Harbor keeps its OIDC session in Redis db 0 (`_REDIS_URL_CORE`), its
# jobservice work queue in db 1 and its registry blob-descriptor cache in db 2.
# On a 2-region Sovereign ONE shared wildcard VIP fans registry.<fqdn> at BOTH
# regions' envoys, so both regions' harbor-core serve — but upstream's default
# `redis.type: internal` gave each region its OWN redis StatefulSet, so the
# session minted by whichever region handled /c/oidc/callback was invisible to
# the other and every request that landed on the other region 401'd. Measured
# live on hw290 (dep 31106b6aa4a7e8e7, 2026-07-26 21:13:44Z): region-A
# /api/v2.0/users/current 200 and region-B /api/v2.0/users/current 401 in the
# SAME second, one page-load.
#
# The fix anchors Redis in the ACTIVE region and reaches it from the standby
# over Cilium ClusterMesh — the openbao `openbao-active-mesh` /
# bp-cnpg-pair `*-primary-mesh` idiom, and the same shape Harbor's Postgres
# already uses (`shared-pg-mesh-rw`).
#
# Cases:
#   1. GUARD: default (single-region) render emits NO mesh Service and NO
#      CiliumNetworkPolicy — byte-identical to pre-#5406.
#   2. PRIMARY: mesh Service renders, exports its backends
#      (service.cilium.io/shared=true), selects the local redis Pod.
#   3. SECONDARY: mesh Service renders under the SAME name (Cilium merges
#      global services by name+namespace) but does NOT export
#      (service.cilium.io/shared=false) — the standby must never land a
#      session of its own that the active region could pick up.
#   4. SECONDARY: `harbor.redis.type: external` at the mesh Service removes the
#      duplicate redis StatefulSet AND repoints every consumer's _REDIS_URL_*
#      at it. This is what the bootstrap-kit slot wires from
#      SOVEREIGN_HARBOR_REDIS_{TYPE,ADDR}.
#   5. Cross-region CiliumNetworkPolicies render ONLY when peerClusters is
#      non-empty, and carry the peer-cluster identity selector on 6379.
#      (A k8s NetworkPolicy can never admit a ClusterMesh peer — Cilium
#      AND-injects the LOCAL cluster label into every selector it derives, so
#      the harbor-default-deny cannot express this. Same class as #4846/#4854.)
#   6. A registry per region (ADR-0048, crossRegion.regionLocal): in both
#      roles no global Service, no policy towards the peer, a session store
#      of the region's own, and the registry's name answered from the region's
#      own gateway by its load balancer addresses, never by a ClusterIP.
#      Without the value nothing of it renders.

set -euo pipefail

# #5406 follow-up — SIGPIPE-proof matching. `has "$big" -q PAT` is
# unsafe under `set -o pipefail`: grep -q exits the instant it matches, closing
# the pipe while echo is still writing a multi-KB helm render. echo then takes
# SIGPIPE/EPIPE, pipefail promotes that to a script failure, and the test FAILS
# even though the assertion PASSED. That is exactly what happened on merge
# commit 87aab2a66 — CI reported
#   redis-crossregion.sh: line 106: echo: write error: Broken pipe
#   FAIL: harbor-core's _REDIS_URL_CORE ... does not point at the mesh Service
# for a chart whose wiring was correct, which left bp-harbor 1.2.45 unpublished
# and both regions' HelmRelease stuck on a hollow pin.
#
# Same defect class as the openbao eso-push-policy-render.sh fix (#5370). The
# cure is to remove the pipe entirely: write once to a temp file, grep the file.
_m_tmp="$(mktemp)"; trap 'rm -f "$_m_tmp"' EXIT
# has <text> <grep-args...> — true when the pattern matches, no pipe involved.
has() { local text="$1"; shift; printf '%s\n' "$text" > "$_m_tmp"; grep "$@" "$_m_tmp"; }

chart_dir="$(cd "$(dirname "$0")/.." && pwd)"
helm="${HELM_BIN:-helm}"
svc_tpl="templates/redis-mesh-service.yaml"
cnp_tpl="templates/redis-crossregion-netpol.yaml"

"$helm" dependency build "$chart_dir" >/dev/null 2>&1 || true

render() { "$helm" template smoke "$chart_dir" "$@" 2>/dev/null; }

# `helm template --show-only <f>` EXITS NON-ZERO when the template renders
# nothing, so absence is asserted via the exit code, not an empty string.
renders_nothing() {
  local tpl="$1"; shift
  ! "$helm" template smoke "$chart_dir" --show-only "$tpl" "$@" >/dev/null 2>&1
}

# ── Case 1: default render is inert ───────────────────────────────────
echo "[bp-harbor] Case 1: default (single-region) → NO mesh Service, NO cross-region CNP"
if ! renders_nothing "$svc_tpl"; then
  echo "FAIL: the ClusterMesh redis Service rendered on a DEFAULT (single-region) render."
  echo "crossRegion.enabled must gate it — a single-region Sovereign has no peer to mesh with."
  exit 1
fi
if ! renders_nothing "$cnp_tpl"; then
  echo "FAIL: the cross-region CiliumNetworkPolicies rendered on a DEFAULT render."
  exit 1
fi
echo "[bp-harbor] Case 1: PASS"

# ── Case 2: primary exports its redis to the mesh ─────────────────────
echo "[bp-harbor] Case 2: crossRegion.role=primary → mesh Service exports backends"
primary_svc=$(render --set crossRegion.enabled=true --set crossRegion.role=primary \
                --show-only "$svc_tpl")
has "$primary_svc" -q 'name: "harbor-redis-mesh"' || {
  echo "FAIL: mesh Service is not named harbor-redis-mesh (Cilium merges global services by NAME+namespace)"; exit 1; }
has "$primary_svc" -q 'service.cilium.io/global: "true"' || {
  echo "FAIL: mesh Service is missing service.cilium.io/global — Cilium will not publish it across the mesh"; exit 1; }
has "$primary_svc" -q 'service.cilium.io/shared: "true"' || {
  echo "FAIL: the ACTIVE region must EXPORT its redis backends (service.cilium.io/shared=true) or the standby has nothing to reach"; exit 1; }
has "$primary_svc" -q 'component: redis' || {
  echo "FAIL: mesh Service does not select the upstream redis Pod (app/release/component: redis)"; exit 1; }
has "$primary_svc" -qE 'port: 6379' || {
  echo "FAIL: mesh Service does not publish 6379"; exit 1; }
echo "[bp-harbor] Case 2: PASS"

# ── Case 3: secondary renders the same name but never exports ─────────
echo "[bp-harbor] Case 3: crossRegion.role=secondary → same Service name, shared=false"
secondary_svc=$(render --set crossRegion.enabled=true --set crossRegion.role=secondary \
                  --show-only "$svc_tpl")
has "$secondary_svc" -q 'name: "harbor-redis-mesh"' || {
  echo "FAIL: the secondary must render the SAME Service name or Cilium cannot merge the two into one global service"; exit 1; }
has "$secondary_svc" -q 'service.cilium.io/shared: "false"' || {
  echo "FAIL: the STANDBY must NOT export redis backends — otherwise the active region can land a session in the standby, re-creating the split"; exit 1; }
echo "[bp-harbor] Case 3: PASS"

# ── Case 4: the secondary's external flip removes its duplicate redis ──
echo "[bp-harbor] Case 4: harbor.redis.type=external → no local redis, consumers dial the mesh"
sec_full=$(render \
  --set crossRegion.enabled=true --set crossRegion.role=secondary \
  --set harbor.redis.type=external \
  --set harbor.redis.external.addr=harbor-redis-mesh.harbor.svc.cluster.local:6379)
if has "$sec_full" -qE '^kind: StatefulSet' && has "$sec_full" -q 'name: harbor-redis$'; then
  echo "FAIL: the secondary still renders its OWN harbor-redis StatefulSet — the session store is still split."
  exit 1
fi
has "$sec_full" -q 'redis://harbor-redis-mesh.harbor.svc.cluster.local:6379/0' || {
  echo "FAIL: harbor-core's _REDIS_URL_CORE (db 0 — the OIDC SESSION store) does not point at the mesh Service."
  echo "This is the exact wire whose absence 401s every cross-region request (#5406)."
  exit 1; }
has "$sec_full" -q 'redis://harbor-redis-mesh.harbor.svc.cluster.local:6379/2' || {
  echo "FAIL: the registry blob-descriptor cache (db 2) does not point at the mesh Service"; exit 1; }
echo "[bp-harbor] Case 4: PASS"

# ── Case 5: cross-region CNPs are peer-gated + identity-based ──────────
echo "[bp-harbor] Case 5: peerClusters → identity-based CiliumNetworkPolicies on 6379"
if ! renders_nothing "$cnp_tpl" --set crossRegion.enabled=true; then
  echo "FAIL: the cross-region CNPs rendered with an EMPTY peerClusters list —"
  echo "there is no peer identity to admit, so the policy would be inert at best."
  exit 1
fi
cnp=$(render --set crossRegion.enabled=true \
        --set crossRegion.peerClusters[0]=hw290-me-east-b \
        --api-versions cilium.io/v2 --show-only "$cnp_tpl")
has "$cnp" -q 'name: harbor-crossregion-redis-ingress' || {
  echo "FAIL: the INGRESS carve-out is missing — the active region's harbor-default-deny drops the peer's redis SYN"; exit 1; }
has "$cnp" -q 'name: harbor-crossregion-redis-egress' || {
  echo "FAIL: the EGRESS carve-out is missing — the standby's dial is dropped before it leaves"; exit 1; }
has "$cnp" -q 'key: io.cilium.k8s.policy.cluster' || {
  echo "FAIL: the CNPs do not select the peer by ClusterMesh cluster identity."
  echo "A CIDR/ipBlock rule can NEVER match a ClusterMesh remote Pod (it is a known endpoint"
  echo "with its own identity, not a CIDR identity) — proven on hw228 (#4846/#4854)."
  exit 1; }
has "$cnp" -q 'hw290-me-east-b' || {
  echo "FAIL: the peer cluster name did not reach the rendered policy"; exit 1; }
has "$cnp" -q 'port: "6379"' || {
  echo "FAIL: the CNPs do not scope to 6379 — either the port is wrong or the surface is too wide"; exit 1; }
# The namespace key must be referenced with Exists so Cilium does NOT AND-inject
# `namespace=harbor` and silently narrow the rule (#4854 row 67 L2).
has "$cnp" -q 'key: k8s:io.kubernetes.pod.namespace' || {
  echo "FAIL: the namespace key is not referenced — Cilium will AND-inject namespace=harbor and narrow the rule"; exit 1; }
echo "[bp-harbor] Case 5: PASS"

echo "[bp-harbor] Case 6: a registry per region shares nothing across the regions and pins its name at its own gateway"
for role in primary secondary; do
  all=$(render --set crossRegion.enabled=true --set crossRegion.role=$role --set crossRegion.regionLocal=true \
          --set crossRegion.peerClusters[0]=peer-b --set gateway.host=registry.example.test --api-versions cilium.io/v2)
  if has "$all" -qE 'harbor-redis-mesh|harbor-crossregion-redis|service\.cilium\.io/(global|shared): *"?true'; then
    echo "FAIL: $role: a region with a registry of its own renders a global Service or a policy towards the peer"; exit 1; fi
  has "$all" -qE '^  name: "?smoke-harbor-redis"?$' || { echo "FAIL: $role: no session store of the region's own"; exit 1; }
  pin=$(render --set crossRegion.regionLocal=true --set crossRegion.role=$role --set gateway.host=registry.example.test \
          --show-only templates/registry-name-pin.yaml)
  for want in 'name: coredns-custom' 'namespace: kube-system' 'cutover-registry-pin.server:' 'registry.example.test:53 {' \
    'rewrite name exact registry.example.test cilium-gateway-cilium-gateway.kube-system.gateway.internal' \
    'k8s_external gateway.internal' 'helm.sh/resource-policy: keep'; do
    has "$pin" -qF "$want" || { echo "FAIL: $role: the pin of the registry's name has no line: $want"; exit 1; }
  done
  # A gateway on the host network answers behind its ClusterIP only on the
  # node that carries it. The name of a Service under svc.cluster.local, or a
  # literal address, would be that answer.
  if has "$pin" -qE 'svc\.cluster\.local|hosts \{|[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+'; then
    echo "FAIL: $role: the pin names a Service of the cluster or a fixed address"; exit 1; fi
done
if has "$(render --set crossRegion.enabled=true --set crossRegion.role=secondary --set gateway.host=registry.example.test)" -q 'coredns-custom'; then
  echo "FAIL: the pin renders without crossRegion.regionLocal"; exit 1; fi
echo "[bp-harbor] Case 6: PASS"

echo "[bp-harbor] All cross-region redis wiring cases PASS"
