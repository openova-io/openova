#!/usr/bin/env bash
# bp-cnpg-pair render gate (slice C-DB-1, #1101; chart 0.2.0 split-side).
#
# Asserts the chart's load-bearing rules:
#   1. Default render (cnpgPair.enabled=false) → ZERO resources, on
#      BOTH sides (side=primary and side=replica) — byte-identical
#      empty renders.
#   2. Enabled side=primary render → 4 non-test resources (primary
#      Cluster CR + audit-config ConfigMap + replication-ingress
#      NetworkPolicy + the #5245 `-replica-mesh` Service stub) + 5
#      helm-test resources. NO replica Cluster, NO failover-readiness
#      Deployment (those live on cluster-B — chart 0.2.0: a 2-region
#      Sovereign is two SEPARATE clusters joined by ClusterMesh;
#      region-B-pinned workloads can never schedule on cluster-A,
#      hw126 FailedScheduling).
#   3. Enabled side=replica render → 5 non-test resources (replica
#      Cluster CR + `-primary-mesh` global Service stub + failover-
#      readiness Deployment + 2 probe NetworkPolicies) + 0 helm-test.
#      NO primary Cluster, NO audit-config (bp-continuum's prerequisite
#      probe reads it on the primary cluster).
#   4. `side: secondary` is accepted as an alias for replica (the
#      bootstrap-kit substitutes SOVEREIGN_REGION_ROLE verbatim, whose
#      domain is primary|secondary); any other value fails the render.
#   5. Enabled with empty image.tag → fails with documented error
#      (both sides).
#   6. Enabled with same primary/replica region → fails with
#      documented error (both sides — validateRegions runs on each).
#   7. ClusterMesh disabled → primary side carries no
#      `managed.services.additional` block; replica side renders no
#      Service stub (no global Service published across the mesh).
#   8. `hot_standby` is NOT set in either Cluster CR's postgresql
#      parameters (PG16 hard-pins it; CNPG rejects explicit set).
#   9. Replica Cluster carries `bootstrap.pg_basebackup` referencing
#      the primary externalCluster (replica cannot bootstrap without),
#      and its externalCluster.host targets the `-primary-mesh` global
#      Service the local stub + ClusterMesh resolve.
#  10. (chart 0.1.3 #3195) Synchronous replication is declared via the
#      CNPG-native `spec.postgresql.synchronous` block (method=first +
#      dataDurability=required), NOT a raw `synchronous_standby_names`
#      parameter — the latter is a FIXED parameter CNPG ≥1.24 rejects
#      at admission (verified live CNPG 1.29.0 / hw124).
#  11. (chart 0.1.3 #3195) continuum.enabled seeds exactly one Continuum
#      CR with the canonical 4-segment region labels, gated on BOTH
#      cnpgPair.enabled AND continuum.enabled, fail-fast on empty
#      regions — and (0.2.0) ONLY on side=primary, where the continuum-
#      controller runs.
#
# Usage: bash tests/cnpg-pair-render.sh [CHART_DIR]
#
# CI consumes this via blueprint-release.yaml's `tests/*.sh` gate.

set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

cd "$CHART_DIR"

# ── Case 1: default render (disabled) — both sides ───────────────
echo "[render] Case 1: default render (cnpgPair.enabled=false) emits ZERO resources on BOTH sides"
helm template smoke-cnpg-pair . > "$TMP/disabled-primary.yaml" 2> "$TMP/disabled-primary.err" || {
  echo "FAIL: default-disabled (side=primary) render errored:" >&2
  cat "$TMP/disabled-primary.err" >&2
  exit 1
}
helm template smoke-cnpg-pair . --set cnpgPair.side=replica \
  > "$TMP/disabled-replica.yaml" 2> "$TMP/disabled-replica.err" || {
  echo "FAIL: default-disabled (side=replica) render errored:" >&2
  cat "$TMP/disabled-replica.err" >&2
  exit 1
}
for f in disabled-primary disabled-replica; do
  KINDS=$(grep -cE "^kind: " "$TMP/$f.yaml" || true)
  if [ "$KINDS" -ne 0 ]; then
    echo "FAIL: $f render produced $KINDS resource(s); expected 0." >&2
    grep -E "^kind: " "$TMP/$f.yaml" >&2
    exit 1
  fi
done
echo "  PASS"

# ── Case 2: side=primary enabled render ──────────────────────────
echo "[render] Case 2: enabled side=primary render emits the primary half only"
helm template smoke-cnpg-pair . \
  --set cnpgPair.enabled=true \
  --set cnpgPair.primary.region=hz-fsn-rtz-prod \
  --set cnpgPair.replica.region=hz-hel-rtz-prod \
  --set cnpgPair.image.tag=16.3-23 \
  > "$TMP/primary.yaml" 2> "$TMP/primary.err" || {
  echo "FAIL: side=primary render errored:" >&2
  cat "$TMP/primary.err" >&2
  exit 1
}

# Expect 1×Cluster (primary) + 1×ConfigMap (audit) + 1×NetworkPolicy
# (replication ingress) + 1×Service (#5245 `-replica-mesh` stub — the
# zero-backend local anchor for the reverse-direction global-service
# merge) + 1×Service (#6874 D2 `-primary-mesh-any` — the ALL-INSTANCES
# liveness alias, real local backends here) = 5 non-test kinds; helm-test
# Pod + SA + Role + RoleBinding + NetworkPolicy = 5 test kinds. The replication Service
# is CNPG-managed via the primary Cluster's
# spec.managed.services.additional, so it is NOT a kind in the rendered
# manifest.
count_resources() {
  python3 - "$1" <<'PYEOF'
import sys, yaml
docs = list(yaml.safe_load_all(open(sys.argv[1])))
docs = [d for d in docs if d]
test = [d for d in docs if 'helm.sh/hook' in (d.get('metadata',{}).get('annotations') or {})]
nontest = [d for d in docs if d not in test]
print(f"NONTEST={len(nontest)}")
print(f"TEST={len(test)}")
PYEOF
}
count_resources "$TMP/primary.yaml" > "$TMP/primary-counts" || {
  echo "FAIL: side=primary output failed to parse as YAML" >&2
  exit 1
}
NONTEST=$(grep -E '^NONTEST=' "$TMP/primary-counts" | cut -d= -f2)
TEST=$(grep -E '^TEST=' "$TMP/primary-counts" | cut -d= -f2)
if [ "$NONTEST" -ne 5 ] || [ "$TEST" -ne 5 ]; then
  echo "FAIL: side=primary expected 5 non-test + 5 test resources, got $NONTEST + $TEST." >&2
  grep -E "^kind: " "$TMP/primary.yaml" >&2
  exit 1
fi

grep -q "openova.io/cnpg-role: primary" "$TMP/primary.yaml" || {
  echo "FAIL: primary Cluster CR missing openova.io/cnpg-role=primary label." >&2
  exit 1
}
if grep -q "openova.io/cnpg-role: replica" "$TMP/primary.yaml"; then
  echo "FAIL: side=primary rendered the replica Cluster CR — it must apply on cluster-B only (split-side 0.2.0)." >&2
  exit 1
fi
if grep -q "^kind: Deployment" "$TMP/primary.yaml"; then
  echo "FAIL: side=primary rendered the failover-readiness Deployment — its region-B affinity can never schedule on cluster-A (hw126)." >&2
  exit 1
fi
# The Cilium global annotation is nested INSIDE the primary Cluster's
# spec.managed.services.additional[*].serviceTemplate.
grep -q 'service.cilium.io/global: "true"' "$TMP/primary.yaml" || {
  echo "FAIL: primary Cluster CR missing managed.services.additional service.cilium.io/global=true annotation." >&2
  exit 1
}
# #3740 (the missing half of 0.2.5): the cross-region replication-source
# Service MUST use selectorType: rw (PRIMARY only), NOT r (ALL instances).
# With `r` the replica's WAL receiver round-robins onto a LOCAL STANDBY and
# CASCADES off it; a cascaded standby can never be a synchronous standby of
# the primary, so synchronous_standby_names stays unsatisfiable and
# dataDurability:required BLOCKS WRITES (caught live on omantel.biz kom4dc).
grep -qE '^\s+- selectorType: rw' "$TMP/primary.yaml" || {
  echo "FAIL: primary Cluster CR managed.services.additional uses the wrong selectorType — must be 'rw' (primary-only) so the cross-region replica streams directly from the primary's walsender and sync engages (RPO=0). See #3740." >&2
  grep -nE 'selectorType:' "$TMP/primary.yaml" >&2
  exit 1
}
if grep -qE '^\s+- selectorType: r$' "$TMP/primary.yaml"; then
  echo "FAIL: primary Cluster CR managed.services.additional uses selectorType: r (all instances) — the cross-region replica would cascade off a local standby and never be a synchronous standby of the primary. See #3740." >&2
  exit 1
fi
grep -q "kind: ConfigMap" "$TMP/primary.yaml" || {
  echo "FAIL: audit-config ConfigMap not rendered on side=primary (bp-continuum prerequisite probe reads it there)." >&2
  exit 1
}
grep -q "audit.subject:" "$TMP/primary.yaml" || {
  echo "FAIL: audit-config ConfigMap missing audit.subject key." >&2
  exit 1
}
# Bug-fix #3 from Phase-2 incidents: hot_standby MUST NOT be present
# (PG16 fixed-param, CNPG rejects).
if grep -q 'hot_standby:' "$TMP/primary.yaml"; then
  echo "FAIL: hot_standby parameter present in side=primary manifest — PG16 fixed-param, CNPG rejects." >&2
  exit 1
fi
# Pillar 3 (chart 0.1.2): synchronous replication MUST be the default.
grep -q 'synchronous_commit: "remote_apply"' "$TMP/primary.yaml" || {
  echo "FAIL: primary Cluster CR missing synchronous_commit=remote_apply (Pillar 3 zero-tx-loss default)." >&2
  exit 1
}
# Native synchronous block — method=first + number + dataDurability=required
# (raw synchronous_standby_names is a FIXED parameter CNPG rejects).
grep -qE '^\s+method: first' "$TMP/primary.yaml" || {
  echo "FAIL: primary Cluster CR missing spec.postgresql.synchronous.method=first (CNPG-native sync quorum)." >&2
  exit 1
}
grep -qE '^\s+dataDurability: required' "$TMP/primary.yaml" || {
  echo "FAIL: primary Cluster CR missing spec.postgresql.synchronous.dataDurability=required (zero-tx-loss enforcement)." >&2
  exit 1
}
# #3740: the CROSS-REGION replica MUST be the synchronous target, not a
# local HA peer. Without maxStandbyNamesFromCluster:0 CNPG fills
# synchronous_standby_names from local pods only → cross-region replica
# streams async → RPO>0 on region-kill (caught live on hw158).
grep -qE '^\s+maxStandbyNamesFromCluster: 0' "$TMP/primary.yaml" || {
  echo "FAIL: primary Cluster CR missing spec.postgresql.synchronous.maxStandbyNamesFromCluster=0 — local HA peers would be acked as sync, leaving the cross-region replica async (RPO>0). See #3740." >&2
  exit 1
}
# standbyNamesPre must name the cross-region replica Cluster CR (its
# externalCluster streaming application_name) so it leads FIRST N (...).
grep -qE '^\s+- "smoke-cnpg-pair-bp-cnpg-pair-replica"' "$TMP/primary.yaml" || {
  echo "FAIL: primary Cluster CR missing spec.postgresql.synchronous.standbyNamesPre=[<replicaName>] — the cross-region replica is not pinned as the synchronous standby. See #3740." >&2
  exit 1
}
if grep -qE '^\s*synchronous_standby_names:\s' "$TMP/primary.yaml"; then
  echo "FAIL: primary Cluster CR sets synchronous_standby_names as a raw parameter — CNPG rejects this fixed parameter at admission." >&2
  exit 1
fi
# 0.2.1 (#3236): the Ingress-only allow-replication-to-primary policy must
# also admit the CNPG operator (cnpg-system) to the instance status (8000)
# + metrics (9187) ports, or the operator's status probe is default-denied
# and the Cluster phase stalls at "Instance Status Extraction Error" (hw126).
grep -q 'kubernetes.io/metadata.name: cnpg-system' "$TMP/primary.yaml" || {
  echo "FAIL: primary-side NetworkPolicy missing the cnpg-system operator carve-out — operator status probe will be default-denied." >&2
  exit 1
}
grep -qE '^\s+- port: 8000' "$TMP/primary.yaml" || {
  echo "FAIL: primary-side NetworkPolicy missing the operator status port (8000)." >&2
  exit 1
}
grep -qE '^\s+- port: 9187' "$TMP/primary.yaml" || {
  echo "FAIL: primary-side NetworkPolicy missing the operator metrics port (9187)." >&2
  exit 1
}
out="$(grep -A3 'kubernetes.io/metadata.name: opentelemetry' "$TMP/primary.yaml" || true)"
grep -qE '^\s+- port: 9187' <<<"$out" || {
  echo "FAIL: primary-side NetworkPolicy does not admit the metrics collector to the metrics port (9187): no alert would see a database that stopped archiving." >&2
  exit 1
}
# 0.2.22 (#5311): the primary-side NetworkPolicy must ALSO admit the
# continuum-controller (catalyst-system) to 5432, or its standby probe's
# connection to the primary -rw is default-denied → the probe errors every
# tick → status.standbyAvailable stays UNSET on a TRUE 2-region topology (the
# residual after the #5335 Secret-RBAC fix; hw287 live-proven false-green).
grep -q 'kubernetes.io/metadata.name: catalyst-system' "$TMP/primary.yaml" || {
  echo "FAIL: #5311 primary-side NetworkPolicy missing the continuum-controller namespace carve-out (catalyst-system) — the standby probe's connect to primary -rw:5432 will be default-denied and standbyAvailable stays UNSET." >&2
  exit 1
}
grep -q 'app.kubernetes.io/name: continuum-controller' "$TMP/primary.yaml" || {
  echo "FAIL: #5311 primary-side NetworkPolicy missing the continuum-controller podSelector label — the carve-out must AND namespaceSelector+podSelector to the controller Pod alone." >&2
  exit 1
}
echo "  PASS (5 non-test + 5 test resources)"

# ── Case 3: side=replica enabled render ──────────────────────────
echo "[render] Case 3: enabled side=replica render emits the replica half only"
helm template smoke-cnpg-pair . \
  --set cnpgPair.enabled=true \
  --set cnpgPair.side=replica \
  --set cnpgPair.primary.region=hz-fsn-rtz-prod \
  --set cnpgPair.replica.region=hz-hel-rtz-prod \
  --set cnpgPair.image.tag=16.3-23 \
  > "$TMP/replica.yaml" 2> "$TMP/replica.err" || {
  echo "FAIL: side=replica render errored:" >&2
  cat "$TMP/replica.err" >&2
  exit 1
}
count_resources "$TMP/replica.yaml" > "$TMP/replica-counts" || {
  echo "FAIL: side=replica output failed to parse as YAML" >&2
  exit 1
}
NONTEST=$(grep -E '^NONTEST=' "$TMP/replica-counts" | cut -d= -f2)
TEST=$(grep -E '^TEST=' "$TMP/replica-counts" | cut -d= -f2)
# 1×Cluster (replica) + 1×Service (mesh stub) + 1×Service (#6874 D2
# `-primary-mesh-any` stub, zero local backends) + 1×Deployment (probe)
# + 2×NetworkPolicy = 6 non-test (the #5137 dr-promoter set is deleted,
# CTL-810); helm-test renders on primary only.
if [ "$NONTEST" -ne 6 ] || [ "$TEST" -ne 0 ]; then
  echo "FAIL: side=replica expected 6 non-test + 0 test resources, got $NONTEST + $TEST." >&2
  grep -E "^kind: " "$TMP/replica.yaml" >&2
  exit 1
fi
grep -q "openova.io/cnpg-role: replica" "$TMP/replica.yaml" || {
  echo "FAIL: replica Cluster CR missing openova.io/cnpg-role=replica label." >&2
  exit 1
}
if grep -q "openova.io/cnpg-role: primary" "$TMP/replica.yaml"; then
  echo "FAIL: side=replica rendered the primary Cluster CR — it must apply on cluster-A only (split-side 0.2.0)." >&2
  exit 1
fi
grep -q "^kind: Deployment" "$TMP/replica.yaml" || {
  echo "FAIL: side=replica missing the failover-readiness Deployment — it runs ON cluster-B where its region-B affinity matches." >&2
  exit 1
}
# The probe Deployment pins the REPLICA region (it now schedules,
# because cluster-B's nodes carry that label).
grep -q 'values: \["hz-hel-rtz-prod"\]' "$TMP/replica.yaml" || {
  echo "FAIL: side=replica workloads do not pin the replica region label." >&2
  exit 1
}
# Bug-fix #2: replica Cluster MUST carry bootstrap.pg_basebackup
# (otherwise the replica phase sticks at "Setting up primary").
grep -q 'pg_basebackup:' "$TMP/replica.yaml" || {
  echo "FAIL: replica Cluster CR missing bootstrap.pg_basebackup stanza." >&2
  exit 1
}
# Replica's externalCluster.host points at the `-primary-mesh` global
# Service; the local stub Service of the SAME NAME must be rendered
# (Cilium merges global services by name+namespace — without the local
# object the host is NXDOMAIN on cluster-B).
grep -qE 'host: .*-primary-mesh$' "$TMP/replica.yaml" || {
  echo "FAIL: replica externalCluster does not reference the -primary-mesh global Service." >&2
  grep -nE 'host:' "$TMP/replica.yaml" >&2
  exit 1
}
grep -q "^kind: Service" "$TMP/replica.yaml" || {
  echo "FAIL: side=replica missing the -primary-mesh Service stub (ClusterMesh global-service name+namespace merge)." >&2
  exit 1
}
grep -q 'service.cilium.io/global: "true"' "$TMP/replica.yaml" || {
  echo "FAIL: replica-side mesh Service stub missing service.cilium.io/global=true annotation." >&2
  exit 1
}
if grep -q "kind: ConfigMap" "$TMP/replica.yaml"; then
  echo "FAIL: side=replica rendered the audit-config ConfigMap — bp-continuum probes it on the PRIMARY cluster." >&2
  exit 1
fi
if grep -q 'hot_standby:' "$TMP/replica.yaml"; then
  echo "FAIL: hot_standby parameter present in side=replica manifest — PG16 fixed-param, CNPG rejects." >&2
  exit 1
fi
# 0.2.1 (#3236): the replica side selects its own instance CR Pods in its
# Ingress-only allow-probe-to-replica policy, so it needs the same operator
# (cnpg-system) status (8000) + metrics (9187) carve-out or the replica
# Cluster phase stalls at "Instance Status Extraction Error" too.
grep -q 'kubernetes.io/metadata.name: cnpg-system' "$TMP/replica.yaml" || {
  echo "FAIL: replica-side NetworkPolicy missing the cnpg-system operator carve-out — operator status probe will be default-denied." >&2
  exit 1
}
grep -qE '^\s+- port: 8000' "$TMP/replica.yaml" || {
  echo "FAIL: replica-side NetworkPolicy missing the operator status port (8000)." >&2
  exit 1
}
grep -qE '^\s+- port: 9187' "$TMP/replica.yaml" || {
  echo "FAIL: replica-side NetworkPolicy missing the operator metrics port (9187)." >&2
  exit 1
}
out="$(grep -A3 'kubernetes.io/metadata.name: opentelemetry' "$TMP/replica.yaml" || true)"
grep -qE '^\s+- port: 9187' <<<"$out" || {
  echo "FAIL: replica-side NetworkPolicy does not admit the metrics collector to the metrics port (9187): no alert would see a database that stopped archiving." >&2
  exit 1
}
echo "  PASS (6 non-test resources — the replica half, no dr-promoter)"

# ── Case 3b: the instances of one cluster reach each other's status port ──
# The operator's primary isolation check: the liveness probe of a primary that
# does not reach the API server asks the instance managers of its own cluster
# on 8000 (/failsafe). A policy that admits only the operator there turns each
# short slowness of the API server into a restart of a healthy primary.
# The peers of 8000 are EXACTLY the operator and the own cluster.
echo "[render] Case 3b: status port 8000 admits the own cluster's instances and the operator, nobody else"
# The checker reads the one policy as JSON and answers 0 only when the peers of
# 8000 are the wanted ones. A rule without ports, a range and a named port count
# as open; a rule without a peer counts as open to ANY.
STATUS_PORT_JQ='
def own($n): {podSelector: {matchLabels: {"cnpg.io/cluster": $n}}};
def operator: {namespaceSelector: {matchLabels: {"kubernetes.io/metadata.name": "cnpg-system"}}};
def admits: (.ports // []) == [] or any(.ports[]; (.protocol // "TCP") == "TCP"
  and ((.port | type) != "number" or (.port <= 8000 and (.endPort // .port) >= 8000)));
def peers: [.spec.ingress[]? | select(admits) | if (.from // []) == [] then "ANY" else .from[] end] | unique;
def want: [operator] + (if $shape == "peers" then [own($cluster)] else [] end) | unique;
def right: .spec.podSelector == own($cluster).podSelector and peers == want;
def without_own: .spec.ingress |= map(select(any(.from[]?; . == own($cluster)) | not));
def with_other: .spec.ingress += [{from: [own("another-pg")], ports: [{port: 8000, protocol: "TCP"}]}];
map(select(.kind? == "NetworkPolicy" and .metadata.name == $name)) |
if length != 1 then "\(length) NetworkPolicies named \($name)"
else .[0] |
  (if right then empty else "\($name): 8000 is open to \(peers | tojson), wanted \(want | tojson)" end),
  (if $shape == "peers" and (without_own | right) then "CONTROL: \($name) passes without the own-cluster rule" else empty end),
  (if with_other | right then "CONTROL: \($name) passes with another cluster admitted" else empty end)
end'
status_port() { # <render> <policy> <cluster> <peers|single>
  local said
  said=$(yq -o=json '.' "$1" | jq -rs --arg name "$2" --arg cluster "$3" --arg shape "$4" "$STATUS_PORT_JQ") \
    || { echo "  FAIL: $2: the render could not be read" >&2; return 1; }
  [ -z "$said" ] || { printf '  FAIL: %s\n' "$said" >&2; return 1; }
}
for c in \
  "primary allow-replication-to-primary" \
  "replica allow-probe-to-replica"; do
  read -r side policy <<<"$c"
  status_port "$TMP/$side.yaml" "smoke-cnpg-pair-bp-cnpg-pair-$policy" "smoke-cnpg-pair-bp-cnpg-pair-$side" peers || {
    echo "FAIL: the status port is not open to exactly the operator and the own cluster's instances." >&2
    exit 1
  }
done
echo "  PASS (primary and replica)"

# ── Case 4: side normalization + invalid side fail-fast ──────────
echo "[render] Case 4: side=secondary aliases replica; invalid side fails fast"
helm template smoke-cnpg-pair . \
  --set cnpgPair.enabled=true \
  --set cnpgPair.side=secondary \
  --set cnpgPair.primary.region=hz-fsn-rtz-prod \
  --set cnpgPair.replica.region=hz-hel-rtz-prod \
  --set cnpgPair.image.tag=16.3-23 \
  > "$TMP/secondary.yaml" 2> "$TMP/secondary.err" || {
  echo "FAIL: side=secondary render errored (must alias replica):" >&2
  cat "$TMP/secondary.err" >&2
  exit 1
}
if ! diff -q "$TMP/secondary.yaml" "$TMP/replica.yaml" >/dev/null; then
  echo "FAIL: side=secondary render differs from side=replica — the alias must be byte-identical." >&2
  exit 1
fi
if helm template smoke-cnpg-pair . \
     --set cnpgPair.enabled=true \
     --set cnpgPair.side=bogus \
     --set cnpgPair.primary.region=hz-fsn-rtz-prod \
     --set cnpgPair.replica.region=hz-hel-rtz-prod \
     --set cnpgPair.image.tag=16.3-23 \
     > /dev/null 2> "$TMP/badside.err"; then
  echo "FAIL: render succeeded with cnpgPair.side=bogus — should have failed fast." >&2
  exit 1
fi
grep -q "cnpgPair.side must be one of" "$TMP/badside.err" || {
  echo "FAIL: expected fail-fast error mentioning cnpgPair.side:" >&2
  cat "$TMP/badside.err" >&2
  exit 1
}
echo "  PASS"

# ── Case 5: missing image.tag fails fast (both sides) ────────────
echo "[render] Case 5: empty image.tag triggers fail-fast on both sides"
for side in primary replica; do
  if helm template smoke-cnpg-pair . \
       --set cnpgPair.enabled=true \
       --set cnpgPair.side="$side" \
       --set cnpgPair.primary.region=hz-fsn-rtz-prod \
       --set cnpgPair.replica.region=hz-hel-rtz-prod \
       > "$TMP/notag-$side.yaml" 2> "$TMP/notag-$side.err"; then
    echo "FAIL: side=$side render succeeded with empty cnpgPair.image.tag — should have failed fast." >&2
    exit 1
  fi
  grep -q "cnpgPair.image.tag is REQUIRED" "$TMP/notag-$side.err" || {
    echo "FAIL: side=$side expected fail-fast error mentioning cnpgPair.image.tag is REQUIRED:" >&2
    cat "$TMP/notag-$side.err" >&2
    exit 1
  }
done
echo "  PASS"

# ── Case 6: same primary/replica region fails fast (both sides) ──
echo "[render] Case 6: same primary/replica region triggers fail-fast on both sides"
for side in primary replica; do
  if helm template smoke-cnpg-pair . \
       --set cnpgPair.enabled=true \
       --set cnpgPair.side="$side" \
       --set cnpgPair.primary.region=hz-fsn-rtz-prod \
       --set cnpgPair.replica.region=hz-fsn-rtz-prod \
       --set cnpgPair.image.tag=16.3-23 \
       > "$TMP/sameregion-$side.yaml" 2> "$TMP/sameregion-$side.err"; then
    echo "FAIL: side=$side render succeeded with primary.region == replica.region — should have failed fast." >&2
    exit 1
  fi
  grep -q "MUST NOT equal" "$TMP/sameregion-$side.err" || {
    echo "FAIL: side=$side expected fail-fast error mentioning regions MUST NOT equal:" >&2
    cat "$TMP/sameregion-$side.err" >&2
    exit 1
  }
done
echo "  PASS"

# ── Case 7: ClusterMesh disabled — no global Service either side ─
echo "[render] Case 7: clusterMesh.enabled=false omits the global Service on both sides"
helm template smoke-cnpg-pair . \
  --set cnpgPair.enabled=true \
  --set cnpgPair.primary.region=hz-fsn-rtz-prod \
  --set cnpgPair.replica.region=hz-hel-rtz-prod \
  --set cnpgPair.image.tag=16.3-23 \
  --set cnpgPair.clusterMesh.enabled=false \
  > "$TMP/nomesh-primary.yaml" 2>&1 || {
  echo "FAIL: nomesh side=primary render errored:" >&2
  cat "$TMP/nomesh-primary.yaml" >&2
  exit 1
}
# Strip comment lines + helm-test resources before checking for the
# annotation; the helm-test Pod's command body contains the literal
# string "service.cilium.io/global" as part of an assertion message.
python3 - "$TMP/nomesh-primary.yaml" > "$TMP/nomesh-primary-nontest.yaml" <<'PYEOF'
import sys, yaml
docs = list(yaml.safe_load_all(open(sys.argv[1])))
nontest = [d for d in docs if d and 'helm.sh/hook' not in (d.get('metadata',{}).get('annotations') or {})]
print(yaml.safe_dump_all(nontest))
PYEOF
if grep -q 'service\.cilium\.io/global' <<<"$(sed 's/#.*//' "$TMP/nomesh-primary-nontest.yaml")"; then
  echo "FAIL: clusterMesh disabled but side=primary still renders service.cilium.io/global." >&2
  exit 1
fi
helm template smoke-cnpg-pair . \
  --set cnpgPair.enabled=true \
  --set cnpgPair.side=replica \
  --set cnpgPair.primary.region=hz-fsn-rtz-prod \
  --set cnpgPair.replica.region=hz-hel-rtz-prod \
  --set cnpgPair.image.tag=16.3-23 \
  --set cnpgPair.clusterMesh.enabled=false \
  > "$TMP/nomesh-replica.yaml" 2>&1 || {
  echo "FAIL: nomesh side=replica render errored:" >&2
  cat "$TMP/nomesh-replica.yaml" >&2
  exit 1
}
SERVICES=$(grep -cE '^kind: Service$' "$TMP/nomesh-replica.yaml" || true)
if [ "$SERVICES" -ne 0 ]; then
  echo "FAIL: clusterMesh disabled but side=replica still renders the mesh Service stub." >&2
  exit 1
fi
echo "  PASS"

# ── Case 8: replication.mode=async omits synchronous_* parameters ─
echo "[render] Case 8: replication.mode=async omits synchronous_* parameters"
helm template smoke-cnpg-pair . \
  --set cnpgPair.enabled=true \
  --set cnpgPair.primary.region=hz-fsn-rtz-prod \
  --set cnpgPair.replica.region=hz-hel-rtz-prod \
  --set cnpgPair.image.tag=16.3-23 \
  --set cnpgPair.replication.mode=async \
  > "$TMP/async.yaml" 2> "$TMP/async.err" || {
  echo "FAIL: async-mode render errored:" >&2
  cat "$TMP/async.err" >&2
  exit 1
}
if grep -qE '^\s*synchronous_commit:\s' "$TMP/async.yaml" \
   || grep -qE '^\s*synchronous_standby_names:\s' "$TMP/async.yaml" \
   || grep -qE '^\s*synchronous:\s*$' "$TMP/async.yaml"; then
  echo "FAIL: replication.mode=async leaked synchronous replication config into the manifest." >&2
  grep -nE '^\s*synchronous(_commit|_standby_names)?:\s' "$TMP/async.yaml" >&2
  exit 1
fi
echo "  PASS"

# ── Case 9: continuum.enabled seeds a Continuum CR on side=primary ─
echo "[render] Case 9: continuum.enabled renders the Continuum CR (primary side only)"
helm template smoke-cnpg-pair . \
  --set cnpgPair.enabled=true \
  --set cnpgPair.primary.region=hw-me-east-215-a-rtz-prod \
  --set cnpgPair.replica.region=hw-me-east-215-b-rtz-prod \
  --set cnpgPair.image.tag=16.3-23 \
  --set cnpgPair.continuum.enabled=true \
  --set cnpgPair.continuum.primaryRegion=hz-fsn-rtz-prod \
  --set cnpgPair.continuum.hotStandbyRegion=hz-hel-rtz-prod \
  > "$TMP/continuum.yaml" 2> "$TMP/continuum.err" || {
  echo "FAIL: continuum-enabled render errored:" >&2
  cat "$TMP/continuum.err" >&2
  exit 1
}
CONT=$(grep -cE '^kind: Continuum$' "$TMP/continuum.yaml" || true)
if [ "$CONT" -ne 1 ]; then
  echo "FAIL: expected exactly 1 Continuum CR on side=primary, got $CONT." >&2
  exit 1
fi
# Isolate the Continuum doc for region-specific assertions.
helm template smoke-cnpg-pair . \
  --set cnpgPair.enabled=true \
  --set cnpgPair.primary.region=hw-me-east-215-a-rtz-prod \
  --set cnpgPair.replica.region=hw-me-east-215-b-rtz-prod \
  --set cnpgPair.image.tag=16.3-23 \
  --set cnpgPair.continuum.enabled=true \
  --set cnpgPair.continuum.primaryRegion=hz-fsn-rtz-prod \
  --set cnpgPair.continuum.hotStandbyRegion=hz-hel-rtz-prod \
  --show-only templates/continuum.yaml > "$TMP/continuum-only.yaml" 2>/dev/null
grep -qE '^\s+primaryRegion: "hz-fsn-rtz-prod"' "$TMP/continuum-only.yaml" || {
  echo "FAIL: Continuum CR primaryRegion is not the canonical 4-segment label." >&2
  grep -nE 'primaryRegion:' "$TMP/continuum-only.yaml" >&2
  exit 1
}
if grep -qE '^\s+(primaryRegion|hotStandbyRegions|- ).*hw-me-east-215' "$TMP/continuum-only.yaml"; then
  echo "FAIL: Continuum CR leaked the cnpg-pair node-region label into a region field (fails the CRD 4-segment pattern)." >&2
  exit 1
fi
# Side gate: the replica cluster must NOT receive the Continuum CR
# (the continuum-controller runs on the primary cluster only).
helm template smoke-cnpg-pair . \
  --set cnpgPair.enabled=true \
  --set cnpgPair.side=replica \
  --set cnpgPair.primary.region=hw-me-east-215-a-rtz-prod \
  --set cnpgPair.replica.region=hw-me-east-215-b-rtz-prod \
  --set cnpgPair.image.tag=16.3-23 \
  --set cnpgPair.continuum.enabled=true \
  --set cnpgPair.continuum.primaryRegion=hz-fsn-rtz-prod \
  --set cnpgPair.continuum.hotStandbyRegion=hz-hel-rtz-prod \
  > "$TMP/continuum-replica.yaml" 2>/dev/null || {
  echo "FAIL: continuum-enabled side=replica render errored." >&2
  exit 1
}
CONT_R=$(grep -cE '^kind: Continuum$' "$TMP/continuum-replica.yaml" || true)
if [ "$CONT_R" -ne 0 ]; then
  echo "FAIL: side=replica rendered $CONT_R Continuum CR(s); expected 0 (controller runs on primary)." >&2
  exit 1
fi
echo "  PASS (1 Continuum CR, primary side only)"

# ── Case 10: continuum.enabled without regions fails fast ────────
echo "[render] Case 10: continuum.enabled with empty regions triggers fail-fast"
if helm template smoke-cnpg-pair . \
  --set cnpgPair.enabled=true \
  --set cnpgPair.primary.region=hz-fsn-rtz-prod \
  --set cnpgPair.replica.region=hz-hel-rtz-prod \
  --set cnpgPair.image.tag=16.3-23 \
  --set cnpgPair.continuum.enabled=true \
  > "$TMP/cont-noregion.yaml" 2> "$TMP/cont-noregion.err"; then
  echo "FAIL: continuum.enabled with empty continuum.primaryRegion should have failed render." >&2
  exit 1
fi
grep -q "continuum.primaryRegion is REQUIRED" "$TMP/cont-noregion.err" || {
  echo "FAIL: continuum empty-region fail-fast message not found." >&2
  cat "$TMP/cont-noregion.err" >&2
  exit 1
}
echo "  PASS"

# ── Case 11: cnpgPair.enabled=false suppresses the Continuum CR even
#             when continuum.enabled=true (gated on BOTH) ─────────
echo "[render] Case 11: continuum CR gated on cnpgPair.enabled too"
helm template smoke-cnpg-pair . \
  --set cnpgPair.enabled=false \
  --set cnpgPair.continuum.enabled=true \
  > "$TMP/cont-pairoff.yaml" 2>/dev/null || true
PAIROFF=$(grep -cE '^kind: ' "$TMP/cont-pairoff.yaml" || true)
if [ "$PAIROFF" -ne 0 ]; then
  echo "FAIL: cnpgPair.enabled=false must render ZERO resources even with continuum.enabled=true, got $PAIROFF." >&2
  exit 1
fi
echo "  PASS"

# ── Case 12: #4846 — crossRegionPeerClusters → identity-based CNP, NO ipBlock ─
# Cross-region DR admission is an identity-based CiliumNetworkPolicy selecting
# the peer cluster(s) by io.cilium.k8s.policy.cluster. A k8s-netpol ipBlock (the
# reverted #4846 first attempt) is INERT for ClusterMesh remote endpoints (proven
# hw228) and MUST NOT render. Assert one CNP per side + zero ipBlock; and that
# empty crossRegionPeerClusters (Case 2/3 default) renders ZERO CNP.
echo "[render] Case 12: #4846 crossRegionPeerClusters → per-side CiliumNetworkPolicy (identity In-list), NO ipBlock"
helm template smoke-cnpg-pair . \
  --set cnpgPair.enabled=true \
  --set cnpgPair.primary.region=hz-fsn-rtz-prod \
  --set cnpgPair.replica.region=hz-hel-rtz-prod \
  --set cnpgPair.image.tag=16.3-23 \
  --set 'cnpgPair.networkPolicy.crossRegionPeerClusters={hw228-me-east-b}' \
  > "$TMP/cnp-primary.yaml" 2> "$TMP/cnp-primary.err" || {
  echo "FAIL: #4846 side=primary CNP render errored:" >&2; cat "$TMP/cnp-primary.err" >&2; exit 1; }
# side=primary carries 1 CNP when peers are set — the #4846
# crossregion-dr-primary ingress admit (the #5245 dr-failback-egress went
# with the failback actor, CTL-810).
if [ "$(grep -cE '^kind: CiliumNetworkPolicy$' "$TMP/cnp-primary.yaml")" != "1" ]; then
  echo "FAIL: #4846 side=primary expected exactly 1 CiliumNetworkPolicy (crossregion-dr-primary)." >&2; exit 1; fi
grep -qE '^  name: smoke-cnpg-pair-bp-cnpg-pair-crossregion-dr-primary$' "$TMP/cnp-primary.yaml" || {
  echo "FAIL: #4846 primary CNP name != smoke-cnpg-pair-bp-cnpg-pair-crossregion-dr-primary." >&2; exit 1; }
grep -qE '^      cnpg.io/cluster: smoke-cnpg-pair-bp-cnpg-pair-primary$' "$TMP/cnp-primary.yaml" || {
  echo "FAIL: #4846 primary CNP endpointSelector must select the primary Cluster Pods." >&2; exit 1; }
grep -q 'key: io.cilium.k8s.policy.cluster' "$TMP/cnp-primary.yaml" || {
  echo "FAIL: #4846 primary CNP missing io.cilium.k8s.policy.cluster identity match." >&2; exit 1; }
grep -q 'operator: In' "$TMP/cnp-primary.yaml" || {
  echo "FAIL: #4846 primary CNP not using an In-list of peer clusters." >&2; exit 1; }
grep -q '"hw228-me-east-b"' "$TMP/cnp-primary.yaml" || {
  echo "FAIL: #4846 primary CNP missing the peer cluster name in the In-list." >&2; exit 1; }
if grep -qE '^[[:space:]]*-?[[:space:]]*ipBlock:' "$TMP/cnp-primary.yaml"; then
  echo "FAIL: #4846 primary render leaked an ipBlock rule (inert for ClusterMesh)." >&2; exit 1; fi
grep -q 'allow-replication-to-primary' "$TMP/cnp-primary.yaml" || {
  echo "FAIL: #4846 primary render dropped the k8s allow-replication-to-primary NetworkPolicy." >&2; exit 1; }
# Replica side.
helm template smoke-cnpg-pair . \
  --set cnpgPair.enabled=true \
  --set cnpgPair.side=replica \
  --set cnpgPair.primary.region=hz-fsn-rtz-prod \
  --set cnpgPair.replica.region=hz-hel-rtz-prod \
  --set cnpgPair.image.tag=16.3-23 \
  --set 'cnpgPair.networkPolicy.crossRegionPeerClusters={hw228-mesh}' \
  > "$TMP/cnp-replica.yaml" 2> "$TMP/cnp-replica.err" || {
  echo "FAIL: #4846 side=replica CNP render errored:" >&2; cat "$TMP/cnp-replica.err" >&2; exit 1; }
# side=replica carries 1 CNP when peers are set — the #4846
# crossregion-dr-replica ingress admit (the #5137 dr-promoter-egress went
# with the promoter, CTL-810).
if [ "$(grep -cE '^kind: CiliumNetworkPolicy$' "$TMP/cnp-replica.yaml")" != "1" ]; then
  echo "FAIL: #4846 side=replica expected exactly 1 CiliumNetworkPolicy (crossregion-dr-replica)." >&2; exit 1; fi
grep -qE '^  name: smoke-cnpg-pair-bp-cnpg-pair-crossregion-dr-replica$' "$TMP/cnp-replica.yaml" || {
  echo "FAIL: #4846 replica CNP name != smoke-cnpg-pair-bp-cnpg-pair-crossregion-dr-replica." >&2; exit 1; }
grep -qE '^      cnpg.io/cluster: smoke-cnpg-pair-bp-cnpg-pair-replica$' "$TMP/cnp-replica.yaml" || {
  echo "FAIL: #4846 replica CNP endpointSelector must select the replica Cluster Pods." >&2; exit 1; }
grep -q '"hw228-mesh"' "$TMP/cnp-replica.yaml" || {
  echo "FAIL: #4846 replica CNP missing the primary mesh name in the In-list." >&2; exit 1; }
if grep -qE '^[[:space:]]*-?[[:space:]]*ipBlock:' "$TMP/cnp-replica.yaml"; then
  echo "FAIL: #4846 replica render leaked an ipBlock rule." >&2; exit 1; fi
# Empty crossRegionPeerClusters (Case 2/3 default renders) → ZERO CNP on
# either side (no always-on dr-promoter-egress any more, CTL-810).
if grep -q 'CiliumNetworkPolicy' "$TMP/primary.yaml"; then
  echo "FAIL: #4846 primary render WITHOUT crossRegionPeerClusters must emit ZERO CiliumNetworkPolicy." >&2; exit 1; fi
if grep -q 'CiliumNetworkPolicy' "$TMP/replica.yaml"; then
  echo "FAIL: #4846 replica render WITHOUT crossRegionPeerClusters must emit ZERO CiliumNetworkPolicy." >&2; exit 1; fi
echo "  PASS (1 CNP per side, identity In-list, no ipBlock; empty peers → zero crossregion CNP)"

# ── Case 13: #5133 — failover-readiness probe auth + lag measure ─
# The probe on hw260 reported `lag=999999 … NOT promotable` on a byte-caught-up
# SYNCHRONOUS standby and stayed 0/1 Ready, which would block region-kill DR
# promotion (Pillar 3). Root cause: it connected as the `postgres` superuser
# (DISABLED by enableSuperuserAccess:false → auth fails → `|| echo 999999`
# sentinel) and measured `now() - pg_last_xact_replay_timestamp()` (a
# replay-recency clock that false-lags on an idle-but-caught-up standby). The
# 0.2.11 probe authenticates as streaming_replica via the CNPG-issued client
# cert and measures apply lag via LSN receive-vs-replay (idle- + region-kill-
# safe). Assert the rendered side=replica probe on all four counts.
echo "[render] Case 13: #5133 failover-readiness probe authenticates as streaming_replica + measures LSN apply-lag"
# 1. Authenticates as streaming_replica — NEVER the disabled postgres superuser.
grep -q 'user=streaming_replica' "$TMP/replica.yaml" || {
  echo "FAIL: #5133 failover-readiness probe does not authenticate as streaming_replica." >&2
  exit 1
}
if grep -q 'user=postgres' "$TMP/replica.yaml"; then
  echo "FAIL: #5133 failover-readiness probe still connects as the postgres superuser — enableSuperuserAccess:false makes that auth fail on every poll (the 999999 sentinel root cause)." >&2
  grep -nE 'user=postgres' "$TMP/replica.yaml" >&2
  exit 1
fi
# 2. Idle-safe + region-kill-safe LSN apply-lag: replay_lsn caught up to
#    receive_lsn → 0 (promotable), NOT the old clock-skew measure.
grep -qF 'pg_last_wal_replay_lsn() >= pg_last_wal_receive_lsn()' "$TMP/replica.yaml" || {
  echo "FAIL: #5133 failover-readiness probe missing the LSN receive-vs-replay caught-up check (a caught-up SYNCHRONOUS standby must read 0 lag → promotable)." >&2
  grep -nE 'pg_last_wal' "$TMP/replica.yaml" >&2
  exit 1
}
# 3. Mounts THIS replica cluster's own streaming_replica client cert Secret.
grep -q 'secretName: smoke-cnpg-pair-bp-cnpg-pair-replica-replication' "$TMP/replica.yaml" || {
  echo "FAIL: #5133 failover-readiness probe does not mount the <replica>-replication client cert Secret." >&2
  exit 1
}
# 4. Targets the replica cluster's -rw Service (the designated primary CNPG
#    would promote), not the round-robin -r endpoint.
grep -q 'REPLICA_HOST="smoke-cnpg-pair-bp-cnpg-pair-replica-rw"' "$TMP/replica.yaml" || {
  echo "FAIL: #5133 failover-readiness probe does not target the replica cluster's -rw (designated-primary) Service." >&2
  grep -nE 'REPLICA_HOST=' "$TMP/replica.yaml" >&2
  exit 1
}
echo "  PASS (streaming_replica cert auth, LSN apply-lag, -rw target)"

# ── Case 14: #5125 Defect-1 — replica.enabled is driven by the promoted VALUE ─
# DR failover must flip the HelmRelease desired state (spec.values.cnpgPair.
# replica.promoted=true), not a live-object patch flux drift-correction reverts.
echo "[render] Case 14: #5125 replica.enabled follows the promoted value (default replica, promoted→primary)"
helm template smoke-cnpg-pair . \
  --set cnpgPair.enabled=true \
  --set cnpgPair.side=replica \
  --set cnpgPair.primary.region=hz-fsn-rtz-prod \
  --set cnpgPair.replica.region=hz-hel-rtz-prod \
  --set cnpgPair.image.tag=16.3-23 \
  --show-only templates/replica-cluster.yaml > "$TMP/replica-default.yaml" 2>"$TMP/replica-default.err" || {
  echo "FAIL: #5125 default replica render errored:" >&2; cat "$TMP/replica-default.err" >&2; exit 1
}
# Default (promoted unset) → replica mode: replica.enabled: true.
grep -qE '^  replica:' "$TMP/replica-default.yaml" && grep -A1 -E '^  replica:' "$TMP/replica-default.yaml" | grep -E '^    enabled: true' >/dev/null || {
  echo "FAIL: #5125 default (promoted unset) must render 'replica.enabled: true' (normal replica mode)." >&2
  grep -nE '^  replica:|^    enabled:' "$TMP/replica-default.yaml" >&2; exit 1
}
helm template smoke-cnpg-pair . \
  --set cnpgPair.enabled=true \
  --set cnpgPair.side=replica \
  --set cnpgPair.primary.region=hz-fsn-rtz-prod \
  --set cnpgPair.replica.region=hz-hel-rtz-prod \
  --set cnpgPair.image.tag=16.3-23 \
  --set cnpgPair.replica.promoted=true \
  --show-only templates/replica-cluster.yaml > "$TMP/replica-promoted.yaml" 2>"$TMP/replica-promoted.err" || {
  echo "FAIL: #5125 promoted replica render errored:" >&2; cat "$TMP/replica-promoted.err" >&2; exit 1
}
# Promoted → CNPG primary: replica.enabled: false (the failed-over desired state).
grep -A1 -E '^  replica:' "$TMP/replica-promoted.yaml" | grep -E '^    enabled: false' >/dev/null || {
  echo "FAIL: #5125 promoted=true must render 'replica.enabled: false' (promote to writable primary) — this IS the failover desired state flux drift-correction re-affirms." >&2
  grep -nE '^  replica:|^    enabled:' "$TMP/replica-promoted.yaml" >&2; exit 1
}
# The bootstrap source stanza is preserved either way (ignored post-bootstrap).
grep -q 'source: smoke-cnpg-pair-bp-cnpg-pair-primary' "$TMP/replica-promoted.yaml" || {
  echo "FAIL: #5125 promoted render dropped the replica source (CNPG needs it stable across the promote)." >&2; exit 1
}
echo "  PASS (promoted=false→enabled:true replica · promoted=true→enabled:false primary)"

# ── Case 15: ADR-0027 R5 — no DR actor renders on either side (CTL-810) ─
# The region-B dr-promoter and the region-A dr-failback (Deployments plus their
# ServiceAccounts, Roles, RoleBindings, egress CNPs and the write-guard
# ConfigMap) are deleted: the Continuum moves the pair as desired state
# (ADR-0027 R5). No render, default or with the peer clusters wired, on either
# side, may carry an actor by role label or by name. Each render must carry its
# CNPG Cluster, or the absence checks would pass on an empty render.
echo "[render] Case 15: ADR-0027 R5 — no dr-promoter / dr-failback actor on either side"
for f in primary replica cnp-primary cnp-replica; do
  grep -qE '^kind: Cluster$' "$TMP/$f.yaml" || {
    echo "FAIL: CTL-810 $f render carries no CNPG Cluster — the no-actor verdict below would be vacuous." >&2; exit 1; }
  if grep -qE 'catalyst\.openova\.io/role: "?dr-(promoter|failback)' "$TMP/$f.yaml"; then
    echo "FAIL: CTL-810 $f render carries a dr-promoter/dr-failback role label (ADR-0027 R5: the Continuum moves the pair, the chart runs no actor of its own)." >&2
    grep -nE 'catalyst\.openova\.io/role: "?dr-' "$TMP/$f.yaml" >&2; exit 1
  fi
  if grep -qE '^[[:space:]-]*name: .*-dr-(promoter|failback)' "$TMP/$f.yaml"; then
    echo "FAIL: CTL-810 $f render names a -dr-promoter/-dr-failback object." >&2
    grep -nE '^[[:space:]-]*name: .*-dr-(promoter|failback)' "$TMP/$f.yaml" >&2; exit 1
  fi
done
echo "  PASS (4 renders: a Cluster each, no actor by role label or by name)"

# ── Case 16: #6874 D2 — the -primary-mesh-any alias renders on both sides ─
# Kept from the retired Case 24 (a): the alias template stays, so its shape
# stays asserted. Its name is read from the primary Cluster's managed
# selectorType rw `-primary-mesh` alias, since the deleted promoter's env no
# longer names it.
echo "[render] Case 16: #6874 D2 -primary-mesh-any alias both sides (cluster-only selector), none with the mesh off"
python3 - "$TMP/primary.yaml" "$TMP/replica.yaml" "$TMP/nomesh-primary.yaml" "$TMP/nomesh-replica.yaml" <<'PY' || { echo "FAIL: #6874 D2 -primary-mesh-any structural assertions failed." >&2; exit 1; }
import sys, yaml
pri, rep, nomesh_pri, nomesh_rep = sys.argv[1:5]
def load(p): return [d for d in yaml.safe_load_all(open(p)) if isinstance(d, dict)]
def sel(s): return ((s or {}).get("spec") or {}).get("selector") or {}
# CONTROL — the primary Cluster's managed -primary-mesh alias is selectorType rw
# (primary only); the role-free -any alias is the contrast checked below.
cl = [d for d in load(pri) if d.get("kind") == "Cluster"][0]
add = ((cl["spec"].get("managed") or {}).get("services") or {}).get("additional") or []
rw = [a["serviceTemplate"]["metadata"]["name"] for a in add
      if a.get("selectorType") == "rw" and a["serviceTemplate"]["metadata"]["name"].endswith("-primary-mesh")]
if len(rw) != 1:
    sys.stderr.write(f"  FAIL #6874 D2: CONTROL FAILED: expected one managed selectorType rw -primary-mesh alias, got {rw}\n")
    sys.exit(1)
PRIMARY = rw[0]
ANY = PRIMARY + "-any"
CLUSTER = PRIMARY[:-len("-mesh")]  # <fullname>-primary
fails = []
for label, path in (("side=primary", pri), ("side=replica", rep)):
    ds = load(path)
    ss = [d for d in ds if d.get("kind") == "Service" and d["metadata"]["name"] == ANY]
    if len(ss) != 1:
        fails.append(f"{label}: expected exactly one Service {ANY}, got {len(ss)}"); continue
    s = ss[0]; sl = sel(s)
    if sl != {"cnpg.io/cluster": CLUSTER}:
        fails.append(f"{label}: {ANY} selector {sl} != cluster-only {{'cnpg.io/cluster': {CLUSTER!r}}} (a role term is the defect)")
    ann = (s.get("metadata") or {}).get("annotations") or {}
    if ann.get("service.cilium.io/global") != "true" or ann.get("service.cilium.io/affinity") != "local":
        fails.append(f"{label}: {ANY} missing the ClusterMesh global/affinity annotations: {ann}")
    ports = ((s.get("spec") or {}).get("ports") or [])
    if [(p.get("port"), p.get("targetPort")) for p in ports] != [(5432, 5432)]:
        fails.append(f"{label}: {ANY} ports {ports} != a single 5432/5432")
    if "helm.sh/hook" in ann:
        fails.append(f"{label}: {ANY} must not be a helm-test resource")
for label, path in (("clusterMesh=off primary", nomesh_pri), ("clusterMesh=off replica", nomesh_rep)):
    if any(d.get("kind") == "Service" and d["metadata"]["name"] == ANY for d in load(path)):
        fails.append(f"{label}: {ANY} rendered with the mesh off (no mesh, no global alias)")
if fails:
    for f in fails: sys.stderr.write("  FAIL #6874 D2: " + f + "\n")
    sys.exit(1)
print(f"  ok: {ANY} renders on both sides (cluster-only selector, global+affinity, 5432), none with the mesh off; control sees selectorType rw on {PRIMARY}")
PY
echo "  PASS"

# ── Case 16b: #5245 — the kept rejoin and reverse-direction shapes ───────
# Kept from the retired Cases 19 (g), 19 (h) and 20 (a): the templates they
# assert stay (primary-cluster.yaml, replica-cluster.yaml,
# peer-mesh-service.yaml), so their shapes stay asserted:
#   - side=primary renders the `-replica-mesh` stub Service (the merge anchor
#     of the reverse-direction global Service);
#   - primary.demoted=true re-clones region A as a replica of region B over
#     `-replica-mesh` with region A's own `-primary-replication` client cert
#     and no synchronous block;
#   - the replica pins its client CA to `-primary-ca` and publishes its rw
#     as the managed global `-replica-mesh` Service;
#   - hw278 lock: the rejoin stream carries NO sslRootCert (region A holds no
#     `-replica-ca`), the forward stream keeps sslRootCert `-primary-ca`.
# One document at a time with the yq of the release (v4.44.3), plain selections
# and index access only.
echo "[render] Case 16b: #5245 -replica-mesh stub · demoted rejoin shape · replica client CA + rw global · hw278 root-cert lock"
FN16=smoke-cnpg-pair-bp-cnpg-pair
# cl16 <file> <path>: one field of the render's Cluster ("null" when absent).
cl16() { yq e -N "select(.kind == \"Cluster\") | $2" "$1"; }
# n16 <file> <test>: how many Clusters of the render pass <test> (a comparison
# piped after select() is evaluated on every document, so it goes inside it).
n16() { yq e -N "select(.kind == \"Cluster\" and ($2)) | .metadata.name" "$1" | grep -c .; }
# want16 <label> <got> <want>: fail unless the field reads exactly <want>.
want16() { [ "$2" = "$3" ] || { echo "FAIL: #5245 $1: got '$2', want '$3'." >&2; exit 1; }; }
grep -qE "^  name: ${FN16}-replica-mesh$" "$TMP/primary.yaml" || {
  echo "FAIL: #5245 side=primary missing the -replica-mesh stub Service (reverse-direction global-service merge anchor)." >&2; exit 1; }
helm template smoke-cnpg-pair . \
  --set cnpgPair.enabled=true \
  --set cnpgPair.primary.region=hz-fsn-rtz-prod \
  --set cnpgPair.replica.region=hz-hel-rtz-prod \
  --set cnpgPair.image.tag=16.3-23 \
  --set cnpgPair.primary.demoted=true \
  > "$TMP/demoted.yaml" 2> "$TMP/demoted.err" || {
  echo "FAIL: #5245 demoted render errored:" >&2; cat "$TMP/demoted.err" >&2; exit 1; }
for f in primary replica demoted; do
  want16 "$f render Cluster count" "$(yq e -N 'select(.kind == "Cluster") | .metadata.name' "$TMP/$f.yaml" | grep -c .)" 1
done
# CONTROL — the non-demoted primary is the initdb source with the sync fence,
# so the absences asserted on the demoted render are real contrasts.
want16 "control primary bootstrap.initdb present" "$(n16 "$TMP/primary.yaml" '.spec.bootstrap.initdb != null')" 1
want16 "control primary postgresql.synchronous present" "$(n16 "$TMP/primary.yaml" '.spec.postgresql.synchronous != null')" 1
# (g) the demoted rejoin shape.
want16 "demoted replica.enabled" "$(cl16 "$TMP/demoted.yaml" '.spec.replica.enabled')" true
want16 "demoted bootstrap.pg_basebackup present" "$(n16 "$TMP/demoted.yaml" '.spec.bootstrap.pg_basebackup != null')" 1
want16 "demoted bootstrap.initdb absent" "$(n16 "$TMP/demoted.yaml" '.spec.bootstrap.initdb == null')" 1
want16 "demoted externalClusters[0] host" "$(cl16 "$TMP/demoted.yaml" '.spec.externalClusters[0].connectionParameters.host')" "${FN16}-replica-mesh"
want16 "demoted externalClusters[0] sslCert" "$(cl16 "$TMP/demoted.yaml" '.spec.externalClusters[0].sslCert.name')" "${FN16}-primary-replication"
want16 "demoted postgresql.synchronous absent" "$(n16 "$TMP/demoted.yaml" '.spec.postgresql.synchronous == null')" 1
want16 "demoted synchronous_commit absent" "$(n16 "$TMP/demoted.yaml" '.spec.postgresql.parameters.synchronous_commit == null')" 1
# (h) the replica's client CA and its managed rw global -replica-mesh Service.
want16 "replica certificates.clientCASecret" "$(cl16 "$TMP/replica.yaml" '.spec.certificates.clientCASecret')" "${FN16}-primary-ca"
want16 "replica managed -replica-mesh count" "$(N="${FN16}-replica-mesh" yq e -N 'select(.kind == "Cluster") | .spec.managed.services.additional[] | select(.serviceTemplate.metadata.name == strenv(N)) | .selectorType' "$TMP/replica.yaml" | grep -c .)" 1
want16 "replica managed -replica-mesh selectorType" "$(N="${FN16}-replica-mesh" yq e -N 'select(.kind == "Cluster") | .spec.managed.services.additional[] | select(.serviceTemplate.metadata.name == strenv(N)) | .selectorType' "$TMP/replica.yaml")" rw
want16 "replica managed -replica-mesh global" "$(N="${FN16}-replica-mesh" yq e -N 'select(.kind == "Cluster") | .spec.managed.services.additional[] | select(.serviceTemplate.metadata.name == strenv(N)) | .serviceTemplate.metadata.annotations["service.cilium.io/global"]' "$TMP/replica.yaml")" true
# (20 a) hw278 lock: no root pin on the rejoin stream, the forward stream keeps it.
want16 "demoted externalClusters[0] sslRootCert absent" "$(n16 "$TMP/demoted.yaml" '.spec.externalClusters[0].sslRootCert == null')" 1
want16 "demoted externalClusters[0] sslmode" "$(cl16 "$TMP/demoted.yaml" '.spec.externalClusters[0].connectionParameters.sslmode')" require
want16 "replica externalClusters[0] sslRootCert" "$(cl16 "$TMP/replica.yaml" '.spec.externalClusters[0].sslRootCert.name')" "${FN16}-primary-ca"
echo "  PASS (-replica-mesh stub on side=primary · demoted = pg_basebackup over -replica-mesh, own -primary-replication cert, no sync · replica clientCASecret -primary-ca + rw global -replica-mesh · no sslRootCert on the rejoin, -primary-ca on the forward stream)"

# Cases 17-25 (the dr-promoter / dr-failback actor scripts, signals and scripted
# scenarios) were retired with the actors (CTL-810, ADR-0027 R5); Case 16b keeps
# their checks of the templates that stay.

# ── Case 26: 0.2.29 CNPG distributed topology (planned cross-region switchover)
# The continuum-controller drives a LOSSLESS planned switchover between two
# API servers through the bootstrap-kit substitutes ACTIVE_PRIMARY +
# PROMOTION_TOKEN. Assert the rendered shapes per (side, active primary),
# that the DR seams (demoted / promoted) still win with the legacy shapes,
# that the sync fence follows the planned primary, that a typo'd primary
# fails the render, and that default-off renders carry no distributed field.
echo "[render] Case 26: CNPG distributed topology — planned cross-region switchover shapes"
D26="--set cnpgPair.enabled=true --set cnpgPair.image.tag=16.3-23 --set cnpgPair.primary.region=hw-a-rtz-prod --set cnpgPair.replica.region=hw-b-rtz-prod --set cnpgPair.clusterMesh.enabled=true --set cnpgPair.networkPolicy.crossRegionPeerClusters={peer-mesh}"
P26=cnpg-pair-bp-cnpg-pair-primary
R26=cnpg-pair-bp-cnpg-pair-replica
render26() { # $1=out $2...=extra args
  local out="$1"; shift
  # shellcheck disable=SC2086
  helm template cnpg-pair . --namespace cnpg $D26 "$@" > "$TMP/$out.yaml" 2> "$TMP/$out.err" || {
    echo "FAIL: Case 26 render $out errored:" >&2; cat "$TMP/$out.err" >&2; exit 1; }
}
render26 d26-off-a
render26 d26-off-b --set cnpgPair.side=replica
render26 d26-a --set cnpgPair.distributed.enabled=true
render26 d26-b --set cnpgPair.distributed.enabled=true --set cnpgPair.side=replica
render26 d26-a-demoted --set cnpgPair.distributed.enabled=true --set cnpgPair.distributed.primary=$R26
render26 d26-b-promoted --set cnpgPair.distributed.enabled=true --set cnpgPair.side=replica --set cnpgPair.distributed.primary=$R26 --set cnpgPair.distributed.promotionToken=TOK26
render26 d26-a-switchback --set cnpgPair.distributed.enabled=true --set cnpgPair.distributed.primary=$P26 --set cnpgPair.distributed.promotionToken=TOK27
render26 d26-a-dr --set cnpgPair.distributed.enabled=true --set cnpgPair.distributed.primary=$R26 --set cnpgPair.primary.demoted=true
render26 d26-b-dr --set cnpgPair.distributed.enabled=true --set cnpgPair.side=replica --set cnpgPair.replica.promoted=true
python3 - "$TMP" "$P26" "$R26" <<'PYEOF' || { echo "FAIL: Case 26 distributed-topology assertions failed." >&2; exit 1; }
import sys, yaml
tmp, P, R = sys.argv[1:4]
def cluster(name):
    docs = [d for d in yaml.safe_load_all(open(f"{tmp}/{name}.yaml")) if d]
    cs = [d for d in docs if d.get('kind') == 'Cluster']
    assert len(cs) == 1, (name, len(cs))
    return cs[0]['spec']
def check(name, replica, ext, sync_to):
    s = cluster(name)
    assert s['replica'] == replica, (name, s['replica'], replica)
    got_ext = [e['name'] for e in s.get('externalClusters', [])]
    assert got_ext == ext, (name, got_ext, ext)
    syn = s['postgresql'].get('synchronous')
    commit = s['postgresql']['parameters'].get('synchronous_commit')
    if sync_to is None:
        assert syn is None and commit is None, (name, 'sync fence must be absent', syn, commit)
    else:
        assert syn and syn['standbyNamesPre'] == [sync_to] and syn['dataDurability'] == 'required', (name, syn)
        assert commit == 'remote_apply', (name, commit)
# default-off: legacy forms, no distributed field anywhere.
for n in ('d26-off-a', 'd26-off-b'):
    s = cluster(n)
    assert 'primary' not in (s.get('replica') or {}) and 'self' not in (s.get('replica') or {}), (n, s.get('replica'))
check('d26-a', {'self': P, 'primary': P, 'source': R}, [P, R], R)
check('d26-b', {'self': R, 'primary': P, 'source': P}, [P, R], None)
check('d26-a-demoted', {'self': P, 'primary': R, 'source': R}, [P, R], None)
check('d26-b-promoted', {'self': R, 'primary': R, 'source': P, 'promotionToken': 'TOK26'}, [P, R], P)
check('d26-a-switchback', {'self': P, 'primary': P, 'source': R, 'promotionToken': 'TOK27'}, [P, R], R)
# DR seams WIN: the demoted / promoted values keep their legacy shapes.
check('d26-a-dr', {'enabled': True, 'source': R}, [R], None)
check('d26-b-dr', {'enabled': False, 'source': P}, [P], None)
assert 'pg_basebackup' in cluster('d26-a-dr')['bootstrap'] and 'initdb' in cluster('d26-a-demoted')['bootstrap']
# replica.enabled and replica.primary are never rendered together (CNPG rejects it).
for n in ('d26-a', 'd26-b', 'd26-a-demoted', 'd26-b-promoted', 'd26-a-switchback', 'd26-a-dr', 'd26-b-dr'):
    r = cluster(n)['replica']
    assert not ('enabled' in r and 'primary' in r), (n, r)
PYEOF
# A typo'd active primary must fail the render (both halves replicas = write outage).
# shellcheck disable=SC2086
if helm template cnpg-pair . --namespace cnpg $D26 --set cnpgPair.distributed.enabled=true --set cnpgPair.distributed.primary=typo > /dev/null 2> "$TMP/d26-typo.err"; then
  echo "FAIL: Case 26 distributed.primary=typo rendered — must fail." >&2; exit 1
fi
grep -q 'cnpgPair.distributed.primary must name one of the pair halves' "$TMP/d26-typo.err" || { cat "$TMP/d26-typo.err" >&2; echo "FAIL: Case 26 typo error message." >&2; exit 1; }
echo "  PASS (default-off legacy forms · A/B planned roles + promotionToken on the promoted half only · sync fence follows the planned primary · DR seams win with legacy shapes · enabled+primary never together · typo fails)"

# ── Case 27: 0.2.32 ADR-0015 D8 — the openova.topology contract ──────────
# Slot 16b merges the region file's carrier ConfigMap through valuesFrom, so
# the contract arrives ALONGSIDE the slot's legacy substitutes (side, the
# pre-D8 distributed.* knobs). Assert, per (self, primary):
#   - self picks the half; member names stay pinned per region (adoption of the
#     live hw307 pair renames nothing) — the legacy `side` substitute is ignored;
#   - primary maps to that region's member; promotionToken rides only on the
#     member being promoted; the sync fence follows the primary;
#   - the applied primary is stamped on the Cluster (openova.io/topology-primary);
#   - the imperative seams are OFF: no dr-promoter / dr-failback actor, the
#     demoted/promoted substitutes cannot reshape it, and no chart Continuum;
#   - a region outside the pinned pair fails the render.
echo "[render] Case 27: openova.topology contract — Git-delivered per-region topology (ADR-0015 D8)"
A27=hw-a-rtz-prod
B27=hw-b-rtz-prod
# Slot-shaped legacy values that must NOT steer a contract render: side
# substitute says primary in both regions, the pre-D8 substitutes say B,
# and the DR seams are set.
L27="--set cnpgPair.side=primary --set cnpgPair.distributed.enabled=true --set cnpgPair.distributed.primary=$R26 --set cnpgPair.distributed.promotionToken=STALE --set cnpgPair.primary.demoted=true --set cnpgPair.replica.promoted=true --set cnpgPair.continuum.enabled=true --set cnpgPair.continuum.primaryRegion=$A27 --set cnpgPair.continuum.hotStandbyRegion=$B27"
render27() { # $1=out $2=self $3=primary [$4=token]
  local out="$1" self="$2" prim="$3" tok="${4:-}" peer="$A27"
  [ "$self" = "$A27" ] && peer="$B27"
  local extra=()
  [ -n "$tok" ] && extra=(--set "database.topology.promotionToken=$tok")
  # shellcheck disable=SC2086
  helm template cnpg-pair . --namespace cnpg $D26 $L27 \
    --set openova.topology.mode=active-hot-standby --set "openova.topology.self=$self" \
    --set "openova.topology.primary=$prim" --set "openova.topology.peers={$peer}" "${extra[@]}" \
    > "$TMP/$out.yaml" 2> "$TMP/$out.err" || { echo "FAIL: Case 27 render $out errored:" >&2; cat "$TMP/$out.err" >&2; exit 1; }
}
render27 c27-a-primary  "$A27" "$A27"
render27 c27-b-standby  "$B27" "$A27"
render27 c27-a-demoting "$A27" "$B27"
render27 c27-b-promote  "$B27" "$B27" TOK-A
render27 c27-a-back     "$A27" "$A27" TOK-B
python3 - "$TMP" "$P26" "$R26" "$A27" "$B27" <<'PYEOF' || { echo "FAIL: Case 27 contract assertions failed." >&2; exit 1; }
import sys, yaml
tmp, P, R, A, B = sys.argv[1:6]
def docs(n):
    return [d for d in yaml.safe_load_all(open(f"{tmp}/{n}.yaml")) if d]
def cluster(n):
    cs = [d for d in docs(n) if d.get('kind') == 'Cluster']
    assert len(cs) == 1, (n, [c['metadata']['name'] for c in cs])
    return cs[0]
def check(n, name, replica, sync_to, applied):
    c = cluster(n)
    assert c['metadata']['name'] == name, (n, 'member name must stay pinned', c['metadata']['name'], name)
    assert c['metadata']['annotations'].get('openova.io/topology-primary') == applied, (n, c['metadata']['annotations'])
    s = c['spec']
    assert s['replica'] == replica, (n, s['replica'], replica)
    assert [e['name'] for e in s['externalClusters']] == [P, R], (n, s['externalClusters'])
    assert 'initdb' in s['bootstrap'] or 'pg_basebackup' in s['bootstrap'], n
    syn = s['postgresql'].get('synchronous')
    if sync_to is None:
        assert syn is None, (n, syn)
    else:
        assert syn['dataDurability'] == 'required' and s['replica']['source'] == sync_to, (n, syn)
    kinds = {(d['kind'], d['metadata']['name']) for d in docs(n)}
    for k, nm in kinds:
        assert k != 'Continuum', (n, 'the region file carries the Continuum; the chart renders none')
        assert 'dr-promoter' not in nm and 'dr-failback' not in nm, (n, 'imperative actor rendered under the contract', nm)
check('c27-a-primary',  P, {'self': P, 'primary': P, 'source': R}, R, A)
check('c27-b-standby',  R, {'self': R, 'primary': P, 'source': P}, None, A)
check('c27-a-demoting', P, {'self': P, 'primary': R, 'source': R}, None, B)
check('c27-b-promote',  R, {'self': R, 'primary': R, 'source': P, 'promotionToken': 'TOK-A'}, P, B)
check('c27-a-back',     P, {'self': P, 'primary': P, 'source': R, 'promotionToken': 'TOK-B'}, R, A)
# The stale pre-D8 token substitute never reaches a contract render.
for n in ('c27-a-primary', 'c27-b-standby', 'c27-a-demoting', 'c27-b-promote', 'c27-a-back'):
    assert 'STALE' not in open(f"{tmp}/{n}.yaml").read(), n
PYEOF
# A region outside the pinned pair fails (it would render both halves replicas).
# shellcheck disable=SC2086
if helm template cnpg-pair . --namespace cnpg $D26 --set openova.topology.mode=active-hot-standby \
  --set openova.topology.self=$A27 --set openova.topology.primary=hw-c-rtz-prod --set "openova.topology.peers={hw-c-rtz-prod}" > /dev/null 2> "$TMP/c27-typo.err"; then
  echo "FAIL: Case 27 a primary outside the pinned pair rendered — must fail." >&2; exit 1
fi
grep -q 'neither cnpgPair.primary.region' "$TMP/c27-typo.err" || { cat "$TMP/c27-typo.err" >&2; echo "FAIL: Case 27 error message." >&2; exit 1; }
echo "  PASS (self picks the pinned half · primary→member, token only on the promoted member · sync fence follows the primary · applied-primary annotation · no actors, no DR seams, no chart Continuum · outside region fails)"

# ── Case 27b: CTL-828 ADR-0054 — where a write is confirmed ─────────────
# Under the contract Continuum's mark database.topology.peerStandby decides
# whether a write also waits for the other region. Assert, from both sides:
#   - no mark (the first start, and after a recorded loss): one more instance of
#     the own region confirms, level remote_apply, the other region is not named;
#   - mark: the other region AND one more own instance, level on; the name is the
#     one Continuum checks (spec.replica.source);
#   - one instance: nothing without the mark, the other region alone with it;
#   - two instances: the fence from before, whatever the mark, and no rule;
#   - async: no fence and no rule; a standby never renders a fence;
#   - both halves let the continuum-controller read 9187 (the first half keeps
#     its rule for 5432, the older streaming probe).
echo "[render] Case 27b: ADR-0054 — the other region and one more own instance confirm a write"
MK="--set database.topology.peerStandby=true"
one="--set cnpgPair.primary.instances=1 --set cnpgPair.replica.instances=1"
two="--set cnpgPair.primary.instances=2 --set cnpgPair.replica.instances=2"
D27="$D26"
D26="$D27 $MK";                 render27 c27b-a-marked "$A27" "$A27"; render27 c27b-b-marked "$B27" "$B27" TOK-A
                                render27 c27b-b-standby "$B27" "$A27"
D26="$D27 $one";                render27 c27b-one "$A27" "$A27"
D26="$D27 $one $MK";            render27 c27b-one-marked "$A27" "$A27"
D26="$D27 $two";                render27 c27b-two "$A27" "$A27"
D26="$D27 $two $MK";            render27 c27b-two-marked "$A27" "$A27"
D26="$D27 $MK --set cnpgPair.replication.mode=async"; render27 c27b-async "$A27" "$A27"
D26="$D27"
# The fence of the one Cluster in a render, its commit level, the rule annotation,
# and whether the name it waits for is the one Continuum checks.
fence27() { # $1=render $2=want synchronous $3=want synchronous_commit $4=want annotation
  local got want
  got="$(yq -o=json -I=0 'select(.kind == "Cluster")' "$TMP/$1.yaml" | jq -cS '.spec.replica.source as $s | .spec.postgresql as $p
    | [$p.synchronous, $p.parameters.synchronous_commit, .metadata.annotations["openova.io/peer-standby-rule"], ($p.synchronous.standbyNamesPre // [$s]) == [$s]]')"
  want="$(jq -ncS "[$2, $3, $4, true]")"
  [ "$got" = "$want" ] || { echo "FAIL: Case 27b $1: got $got, want $want" >&2; exit 1; }
}
# The rule that lets the continuum-controller in, with the ports it opens.
reads27() { # $1=render $2=want ports
  local cluster got want
  cluster="$(yq -N 'select(.kind == "Cluster") | .metadata.name' "$TMP/$1.yaml")"
  got="$(yq -o=json -I=0 'select(.kind == "NetworkPolicy")' "$TMP/$1.yaml" | jq -ncS --arg c "$cluster" '[inputs
    | select(.spec.podSelector == {matchLabels: {"cnpg.io/cluster": $c}}) | .spec.ingress[]? | select(tostring | contains("continuum-controller"))]')"
  want="$(jq -ncS --argjson p "$2" '[{from: [{namespaceSelector: {matchLabels: {"kubernetes.io/metadata.name": "catalyst-system"}},
    podSelector: {matchLabels: {"app.kubernetes.io/name": "continuum-controller"}}}], ports: [$p[] | {port: ., protocol: "TCP"}]}]')"
  [ "$got" = "$want" ] || { echo "FAIL: Case 27b $1: Continuum's rule: got $got, want $want" >&2; exit 1; }
}
own='{method: "first", number: 1, dataDurability: "required"}'
both() { echo "{method: \"first\", number: 2, dataDurability: \"required\", failoverQuorum: true, maxStandbyNamesFromCluster: 1, standbyNamesPre: [\"$1\"]}"; }
peer="{method: \"first\", number: 1, dataDurability: \"required\", maxStandbyNamesFromCluster: 0, standbyNamesPre: [\"$R26\"]}"
fence27 c27-a-primary   "$own"            '"remote_apply"' '"true"'
fence27 c27-b-promote   "$own"            '"remote_apply"' '"true"'
fence27 c27b-a-marked   "$(both "$R26")"  '"on"'           '"true"'
fence27 c27b-b-marked   "$(both "$P26")"  '"on"'           '"true"'
fence27 c27b-one        null              null             '"true"'
fence27 c27b-one-marked "$peer"           '"on"'           '"true"'
fence27 c27b-two        "$peer"           '"remote_apply"' null
fence27 c27b-two-marked "$peer"           '"remote_apply"' null
fence27 c27b-async      null              null             null
for n in c27-b-standby c27b-b-standby; do
  [ "$(yq -o=json -I=0 'select(.kind == "Cluster")' "$TMP/$n.yaml" | jq -c '.spec.postgresql | [.synchronous, .parameters.synchronous_commit]')" = '[null,null]' ] \
    || { echo "FAIL: Case 27b $n: a standby renders a fence" >&2; exit 1; }
done
reads27 c27b-a-marked  '[5432, 9187]'
reads27 c27b-b-marked  '[9187]'
reads27 c27b-b-standby '[9187]'
echo "  PASS (first start and recorded loss: own region · marked: other region + one own instance, level on · one instance · two instances and async keep the shape from before · Continuum reads 9187)"

# ── Case 28: CTL-810 — no DR actor under the openova.topology contract ───
# The contract is the production shape: slots 16a-16d merge the region file's
# carrier ConfigMap through valuesFrom. Case 15 scans the legacy-values
# renders; this case scans the five contract renders of Case 27 (each region
# primary and standby, both directions, with the promotion token) by role
# label and by name, on objects of any kind. Vacuity control: each render
# must carry its CNPG Cluster.
echo "[render] Case 28: CTL-810 no DR actor under the openova.topology contract"
for f in c27-a-primary c27-b-standby c27-a-demoting c27-b-promote c27-a-back; do
  grep -qE '^kind: Cluster$' "$TMP/$f.yaml" || {
    echo "FAIL: CTL-810 contract render $f carries no CNPG Cluster — the no-actor verdict below would be vacuous." >&2; exit 1; }
  if grep -qE 'catalyst\.openova\.io/role: "?dr-(promoter|failback)' "$TMP/$f.yaml"; then
    echo "FAIL: CTL-810 contract render $f carries a dr-promoter/dr-failback role label (ADR-0027 R5)." >&2
    grep -nE 'catalyst\.openova\.io/role: "?dr-' "$TMP/$f.yaml" >&2; exit 1
  fi
  if grep -qE '^[[:space:]-]*name: .*-dr-(promoter|failback)' "$TMP/$f.yaml"; then
    echo "FAIL: CTL-810 contract render $f names a -dr-promoter/-dr-failback object." >&2
    grep -nE '^[[:space:]-]*name: .*-dr-(promoter|failback)' "$TMP/$f.yaml" >&2; exit 1
  fi
done
echo "  PASS (5 contract renders: a Cluster each, no actor by role label or by name)"

echo "[render] All bp-cnpg-pair render gates green."
