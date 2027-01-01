#!/usr/bin/env bash
# bp-postgres render gate (ADR-0010, #3188; chart 0.1.0).
#
# Asserts the chart's load-bearing rules:
#   1. Default render WITHOUT the CNPG CRD registered → ZERO resources
#      (the Capabilities gate skips the Cluster + Database CRs on a cold
#      install before bp-cnpg reconciles).
#   2. Shared render (two bindings, CRD present) → ONE Cluster + TWO
#      Database CRs + TWO reflected Secrets, with TWO managed.roles on the
#      single Cluster. This is the reuse proof: 2 consumers, 1 engine.
#   3. The Database CRs each carry the binding owner + the shared cluster
#      name, proving logical isolation on one engine.
#   3b. (#3283 deadlock fix) Every reflected connection Secret lands in the
#      RELEASE namespace (shared-data) — NONE targets gitea/harbor directly
#      (those namespaces don't exist when bp-postgres-shared installs). Each
#      hub Secret carries reflection-auto-namespaces naming the consumer ns
#      so bp-reflector push-copies it in once the namespace appears.
#   4. active-hot-standby + sync → the Cluster carries
#      synchronous_commit + synchronous_standby_names (ADR-0004 Pillar-3).
#   5. singleton → the Cluster carries NEITHER sync GUC.
#
# Usage: bash tests/postgres-render.sh [CHART_DIR]
# CI consumes this via blueprint-release.yaml's `tests/*.sh` gate.

set -euo pipefail

# Canonicalize to an ABSOLUTE path: CI invokes this as
# `bash postgres-render.sh platform/postgres/chart` (a RELATIVE arg), and the
# `cd "$CHART_DIR"` below would otherwise make the later `$CHART_DIR/../blueprint.yaml`
# (Case 12) resolve against the post-cd cwd → blueprint.yaml-not-found, silently
# gating the bp-postgres helm-push (no 0.2.3/0.2.4 ever published). Absolute-izing
# here makes every `$CHART_DIR/...` reference stable regardless of the cd.
CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
# The repository root, so that a read outside the chart is written from it and
# the trigger-reads guard and the suite selection see it.
REPO_ROOT="$(cd "$(dirname "$0")/../../../.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

cd "$CHART_DIR"

fail() { echo "FAIL: $1" >&2; exit 1; }

# SEC-231: no document of kind Secret renders; every role and hub Secret is the
# target of an ExternalSecret of platform/secrets-lib (templates/role-secrets.yaml,
# its own cases in tests/role-passwords-store.sh). These read a render one
# document at a time with the yq of the release (v4.44.3), plain selections only.
# es_names <file>: the names of the ExternalSecrets, one per line.
es_names() { yq e -N 'select(.kind == "ExternalSecret") | .metadata.name' "$1"; }
# es_count <file>: how many ExternalSecrets the render holds.
es_count() { local n; n="$(es_names "$1")" || return 1; printf '%s\n' "$n" | grep -c . || true; }
# births <file> <kind>...: whether the render holds a document of one of the kinds
# or a Job other than the function test (a helm test hook, in every render).
births() {
  local f="$1" jobs; shift
  jobs="$(yq e -N 'select(.kind == "Job") | .metadata.name' "$f")" || fail "the Jobs of $f cannot be read"
  grep -qvE '^$|-function-test$' <<<"$jobs" && return 0
  grep -qE "^kind: ($(IFS='|'; echo "$*"))\$" "$f"
}
# es_get <file> <name> <path>: one field of ExternalSecret <name> ("null" when absent).
es_get() { N="$2" yq e -N "select(.kind == \"ExternalSecret\" and .metadata.name == strenv(N)) | $3" "$1"; }
# es_types <file>: the target type of each ExternalSecret, one per line.
es_types() { yq e -N 'select(.kind == "ExternalSecret") | .spec.target.template.type' "$1"; }
# es_where <file> <path> <value>: how many ExternalSecrets have <path> equal to <value>.
es_where() { local v; v="$(V="$3" yq e -N "select(.kind == \"ExternalSecret\" and $2 == strenv(V)) | .metadata.name" "$1")" || return 1; printf '%s\n' "$v" | grep -c . || true; }
PW='{{ .password }}'

# ── Case 1: cold install (no CRD) → zero resources ───────────────
echo "[render] Case 1: no CNPG CRD → ZERO resources (Capabilities gate)"
helm template smoke . > "$TMP/cold.yaml" 2> "$TMP/cold.err" || {
  cat "$TMP/cold.err" >&2; fail "cold render errored"; }
if grep -qE '^(kind: Cluster|kind: Database)$' "$TMP/cold.yaml"; then
  fail "cold render emitted a Cluster/Database without the CRD registered"
fi

# ── Case 2: shared render — 1 Cluster, 2 Databases, 2 Secrets ────
echo "[render] Case 2: shared render → 1 Cluster + 2 Databases + 2 Secrets + 2 roles"
cat > "$TMP/shared.values.yaml" <<'YAML'
instance:
  name: shared-pg
  namespace: shared-data
topology:
  mode: singleton
  instances: 1
databases:
  - name: registry
    owner: harbor
    consumer: { blueprint: bp-harbor, mode: shared }
    reflect: { secretName: harbor-database-secret, namespaces: [harbor] }
  - name: gitea
    owner: gitea
    consumer: { blueprint: bp-gitea, mode: shared }
    reflect: { secretName: gitea-database-secret, namespaces: [gitea] }
YAML
helm template shared-pg . -f "$TMP/shared.values.yaml" --namespace shared-data \
  --api-versions postgresql.cnpg.io/v1 > "$TMP/shared.yaml" 2> "$TMP/shared.err" || {
  cat "$TMP/shared.err" >&2; fail "shared render errored"; }

cluster_count=$(grep -cE '^kind: Cluster$' "$TMP/shared.yaml" || true)
db_count=$(grep -cE '^kind: Database$' "$TMP/shared.yaml" || true)
secret_count=$(grep -cE '^kind: Secret$' "$TMP/shared.yaml" || true)
role_count=$(grep -cE '^      - name: "(harbor|gitea)"$' "$TMP/shared.yaml" || true)

[ "$cluster_count" -eq 1 ] || fail "expected 1 Cluster, got $cluster_count"
[ "$db_count" -eq 2 ]      || fail "expected 2 Databases, got $db_count"
# 0.1.3 (#3285): 2 hub connection Secrets + 2 role-password Secrets (CNPG
# never creates managed-role secrets — proven live hw130). SEC-231: each is
# the target of an ExternalSecret; no Secret document renders.
[ "$secret_count" -eq 0 ]  || fail "SEC-231: expected no Secret document (each is written by an ExternalSecret), got $secret_count"
es_total=$(es_count "$TMP/shared.yaml")
[ "$es_total" -eq 4 ]      || fail "expected 4 ExternalSecrets (2 hub + 2 role-password), got $es_total"
types=$(es_types "$TMP/shared.yaml")
basic_auth_count=$(printf '%s\n' "$types" | grep -cxF 'kubernetes.io/basic-auth' || true)
[ "$basic_auth_count" -eq 2 ] || fail "expected 2 basic-auth role Secrets, got $basic_auth_count"
[ "$role_count" -eq 2 ]    || fail "expected 2 managed roles, got $role_count"

# ── Case 3: both Databases reference the SAME shared cluster ──────
echo "[render] Case 3: both Database CRs reference the shared cluster"
shared_refs=$(grep -cE '^    name: shared-pg$' "$TMP/shared.yaml" || true)
# 1 in cluster.metadata path is name: shared-pg at root indent; the
# Database spec.cluster.name lives at 4-space indent. Count those.
[ "$shared_refs" -ge 2 ] || fail "expected both Database CRs to point at shared-pg (got $shared_refs)"
grep -q 'owner: "harbor"' "$TMP/shared.yaml" || fail "harbor owner missing"
grep -q 'owner: "gitea"'  "$TMP/shared.yaml" || fail "gitea owner missing"

# ── Case 3b: #3283 — connection Secrets land in shared-data, NOT the ──
# consumer namespaces (which don't exist when bp-postgres-shared installs).
# This is the deadlock regression-lock: the SOURCE-side reflector pattern.
echo "[render] Case 3b: #3283 — every reflected Secret in shared-data (push-source), none in gitea/harbor"
# Extract the namespace of every Secret. The shared.values namespace is
# shared-data; assert all reflected connection Secrets carry it.
# 0.1.4: namespaces render quoted; 4 Secrets live in shared-data (2 role-password
# + 2 hub). SEC-231: their ExternalSecrets, each writing its Secret in its own namespace.
secret_ns_in_shared=$(es_where "$TMP/shared.yaml" '.metadata.namespace' shared-data)
[ "$secret_ns_in_shared" -eq 4 ] || fail "#3283: expected 4 Secrets in shared-data (2 role + 2 hub), got $secret_ns_in_shared"
# NO Secret may target the consumer namespaces directly — that is the bug.
if grep -E '^  namespace: "?(gitea|harbor)"?$' "$TMP/shared.yaml" | grep . >/dev/null; then
  fail "#3283 REGRESSION: a Secret targets a consumer namespace (gitea/harbor) directly — re-introduces the deadlock"
fi
# Each hub Secret must carry the push-source annotations naming its
# consumer namespace so reflector auto-copies it once the ns appears
# (SEC-231: on the Secret its ExternalSecret writes, target.template.metadata).
for hub in harbor gitea; do
  for k in reflection-allowed reflection-auto-enabled; do
    v=$(es_get "$TMP/shared.yaml" "$hub-database-secret" ".spec.target.template.metadata.annotations[\"reflector.v1.k8s.emberstack.com/$k\"]")
    [ "$v" = true ] || fail "#3283: $hub hub Secret $k is '$v', expected true"
  done
  for k in reflection-auto-namespaces reflection-allowed-namespaces; do
    v=$(es_get "$TMP/shared.yaml" "$hub-database-secret" ".spec.target.template.metadata.annotations[\"reflector.v1.k8s.emberstack.com/$k\"]")
    [ "$v" = "$hub" ] || fail "#3283: $hub hub Secret $k is '$v', expected $hub"
  done
done
# And each still PULLS from the CNPG role Secret in shared-data (hop 1).
# 0.1.4 (#3285): the `reflects:` PULL is gone (two reflector limitations
# killed it live on hw130 — no retry for late sources; mirrors can't be
# push sources). The hub now renders its data DIRECTLY; assert the
# password is present and matches the role Secret's contract instead.
# A ConfigMap is left out: the OpenBao listener CA reaches a namespace as a
# mirrored ConfigMap (SEC-330), never a Secret.
yq 'select(.kind != "ConfigMap")' "$TMP/shared.yaml" | grep 'reflector.v1.k8s.emberstack.com/reflects:' >/dev/null \
  && fail "#3285 REGRESSION: a reflects: pull annotation re-appeared — that pattern is dead (see role-secrets.yaml header)"
# SEC-231: the password is the owner's value from the store, the same in every
# copy: each Secret's template writes it, and each hub reads its owner's key.
hub_pw_count=$(es_where "$TMP/shared.yaml" '.spec.target.template.data.password' "$PW")
[ "$hub_pw_count" -eq 4 ] || fail "#3285: expected password rendered in 2 role + 2 hub Secrets, got $hub_pw_count"
for b in harbor:harbor-database-secret gitea:gitea-database-secret; do
  role_key=$(es_get "$TMP/shared.yaml" "shared-pg-${b%%:*}" '.spec.data[0].remoteRef.key')
  hub_key=$(es_get "$TMP/shared.yaml" "${b#*:}" '.spec.data[0].remoteRef.key')
  [ "$role_key" = "openova/apps/shared-data/shared-pg-${b%%:*}/e1" ] && [ "$hub_key" = "$role_key" ] \
    || fail "#3285: hub ${b#*:} reads '$hub_key', its role Secret shared-pg-${b%%:*} reads '$role_key': one value per owner"
done
hub_host_count=$(es_where "$TMP/shared.yaml" '.spec.target.template.data.host' shared-pg-rw.shared-data.svc.cluster.local)
[ "$hub_host_count" -eq 2 ] || fail "#3285: expected 2 hub Secrets with the shared-pg-rw host, got $hub_host_count"

# ── Case 4: active-hot-standby PRIMARY side → cnpg-pair primary shape ─────
# (#3375/#3571) active-hot-standby renders the bp-cnpg-pair SPLIT-SIDE shape,
# NOT a single multi-instance Cluster with region antiAffinity (the hw126
# fallacy). The PRIMARY half: a Cluster that KEEPS the instance name (so the
# consumer host `<instance>-rw` is unchanged) + region node-affinity + the
# CNPG-NATIVE `synchronous` block (NOT a raw synchronous_standby_names
# parameter — the CNPG webhook rejects that as a fixed param, the #3195 trap)
# + the ClusterMesh-global `<instance>-mesh` Service via
# managed.services.additional. The Database CRs/roles still render here.
echo "[render] Case 4: active-hot-standby PRIMARY → named primary Cluster + native sync block + -mesh global Service"
cat > "$TMP/ahs.values.yaml" <<'YAML'
instance: { name: shared-pg }
topology:
  mode: active-hot-standby
  side: primary
  instances: 3
  primary: { region: hz-fsn-rtz-prod }
  replica: { region: hz-hel-rtz-prod }
  replication: { mode: sync, sync: { commit: remote_apply, numSync: 1 } }
databases:
  - name: registry
    owner: harbor
    reflect: { secretName: harbor-database-secret, namespaces: [harbor] }
YAML
helm template shared-pg . -f "$TMP/ahs.values.yaml" --namespace shared-data \
  --api-versions postgresql.cnpg.io/v1 > "$TMP/ahs.yaml" 2>&1 || fail "ahs primary render errored"
# The named primary Cluster (consumer host <instance>-rw resolves to it).
grep -qE '^  name: shared-pg$' "$TMP/ahs.yaml" || fail "ahs primary: named primary Cluster shared-pg missing"
# No replica follower on the primary side (it lives on cluster-B).
if grep -qE '^  name: shared-pg-replica$' "$TMP/ahs.yaml"; then
  fail "ahs primary side leaked the replica Cluster (must be replica-side only)"
fi
# synchronous_commit raw GUC (settable) present; synchronous_standby_names
# MUST NOT be a raw parameter (CNPG-fixed → webhook reject).
grep -q 'synchronous_commit: "remote_apply"' "$TMP/ahs.yaml" \
  || fail "ahs primary missing synchronous_commit"
# synchronous_standby_names must NOT be a rendered raw PARAMETER (CNPG-fixed →
# webhook reject). Match only an actual GUC line (key: value), not the `#` doc
# comment that names the field while explaining the native-block rationale.
if grep -qE '^      synchronous_standby_names:' "$TMP/ahs.yaml"; then
  fail "ahs primary leaked synchronous_standby_names as a raw parameter (#3195 fixed-param trap)"
fi
# CNPG-native synchronous block (the operator derives standby_names from it).
grep -qE '^    synchronous:$' "$TMP/ahs.yaml" || fail "ahs primary missing native spec.postgresql.synchronous block"
grep -q 'method: first' "$TMP/ahs.yaml" || fail "ahs primary synchronous.method != first"
grep -q 'dataDurability: required' "$TMP/ahs.yaml" || fail "ahs primary synchronous.dataDurability != required"
# ClusterMesh-global -mesh Service via managed.services.additional.
grep -q 'name: shared-pg-mesh' "$TMP/ahs.yaml" || fail "ahs primary missing -mesh global Service"
grep -q 'service.cilium.io/global: "true"' "$TMP/ahs.yaml" || fail "ahs primary -mesh Service missing global annotation"
grep -qE '^      additional:$' "$TMP/ahs.yaml" || fail "ahs primary mesh Service not under managed.services.additional"
# #3629: the ClusterMesh-global WRITE alias -mesh-rw (selectorType: rw) so the
# cross-region consumer host resolves in BOTH regions + routes writes to the
# current primary. Must sit alongside the read -mesh service.
grep -q 'name: shared-pg-mesh-rw' "$TMP/ahs.yaml" || fail "#3629: ahs primary missing -mesh-rw global WRITE Service"
grep -qE '^        - selectorType: rw$' "$TMP/ahs.yaml" || fail "#3629: ahs primary -mesh-rw not selectorType rw"
grep -q 'role: write-endpoint' "$TMP/ahs.yaml" || fail "#3629: ahs primary -mesh-rw missing write-endpoint role label"
# #3629: the consumer hub host/uri must point at the -mesh-rw alias (NOT the
# region-local -rw) under active-hot-standby so the replica region resolves it.
[ "$(es_get "$TMP/ahs.yaml" harbor-database-secret '.spec.target.template.data.host')" = shared-pg-mesh-rw.shared-data.svc.cluster.local ] \
  || fail "#3629: ahs primary hub Secret host != shared-pg-mesh-rw (region-local -rw would NXDOMAIN in region-B)"
grep -qF '@shared-pg-mesh-rw.shared-data.svc.cluster.local:5432/' <<<"$(es_get "$TMP/ahs.yaml" harbor-database-secret '.spec.target.template.data.uri')" \
  || fail "#3629: ahs primary hub Secret uri not on the -mesh-rw write alias"
# Region node-affinity (NOT the old topologyKey antiAffinity).
grep -q 'key: openova.io/region' "$TMP/ahs.yaml" || fail "ahs primary missing region node-affinity"
if grep -q 'topologyKey: topology.kubernetes.io/region' "$TMP/ahs.yaml"; then
  fail "ahs primary leaked the old stretched-cluster topologyKey antiAffinity (hw126 fallacy)"
fi
# Database CR + role still render on the primary side.
grep -cE '^kind: Database$' "$TMP/ahs.yaml" | grep '^1$' >/dev/null || fail "ahs primary expected 1 Database CR"
# NetworkPolicy carve-out renders (replication path + own-cluster + operator).
grep -q 'allow-replication-to-primary' "$TMP/ahs.yaml" || fail "ahs primary missing replication NetworkPolicy"

# ── Case 4b: active-hot-standby REPLICA side → follower Cluster + mesh stub ──
# The REPLICA half (side=replica): a `<instance>-replica` follower Cluster
# (replica.enabled + pg_basebackup + externalClusters streaming from the
# named primary over the -mesh Service) + the local -mesh Service stub. NO
# Database CRs / roles / hub Secrets (the replica inherits the catalog via WAL).
echo "[render] Case 4b: active-hot-standby REPLICA → follower Cluster + -mesh stub, NO Database/role Secrets"
helm template shared-pg . -f "$TMP/ahs.values.yaml" --namespace shared-data \
  --set topology.side=secondary \
  --api-versions postgresql.cnpg.io/v1 > "$TMP/ahs-replica.yaml" 2>&1 || fail "ahs replica render errored"
grep -qE '^  name: shared-pg-replica$' "$TMP/ahs-replica.yaml" || fail "ahs replica: follower Cluster shared-pg-replica missing"
# The primary/singleton Cluster MUST NOT render on the replica side.
if grep -qE '^kind: Cluster$' "$TMP/ahs-replica.yaml" && grep -qE '^  name: shared-pg$' "$TMP/ahs-replica.yaml"; then
  fail "ahs replica side leaked the primary Cluster shared-pg (must be primary-side only)"
fi
replica_clusters=$(grep -cE '^kind: Cluster$' "$TMP/ahs-replica.yaml" || true)
[ "$replica_clusters" -eq 1 ] || fail "ahs replica expected EXACTLY 1 (follower) Cluster, got $replica_clusters"
grep -q 'replica:' "$TMP/ahs-replica.yaml" || fail "ahs replica missing spec.replica block"
grep -q 'pg_basebackup:' "$TMP/ahs-replica.yaml" || fail "ahs replica missing bootstrap.pg_basebackup"
grep -q 'user: streaming_replica' "$TMP/ahs-replica.yaml" || fail "ahs replica missing streaming_replica externalCluster"
grep -q 'host: shared-pg-mesh' "$TMP/ahs-replica.yaml" || fail "ahs replica externalCluster host != shared-pg-mesh"
grep -q 'name: shared-pg-replication' "$TMP/ahs-replica.yaml" || fail "ahs replica missing primary -replication TLS ref"
grep -q 'name: shared-pg-ca' "$TMP/ahs-replica.yaml" || fail "ahs replica missing primary -ca TLS ref"
# The -mesh Service STUB renders on the replica side (same name, NXDOMAIN guard).
grep -qE '^kind: Service$' "$TMP/ahs-replica.yaml" || fail "ahs replica missing -mesh Service stub"
grep -q 'name: shared-pg-mesh' "$TMP/ahs-replica.yaml" || fail "ahs replica -mesh stub name mismatch"
# #3629: the -mesh-rw WRITE stub also renders on the replica side so the
# cross-region consumer write host resolves on cluster-B (zero local backends →
# traffic crosses the mesh to the primary).
grep -q 'name: shared-pg-mesh-rw' "$TMP/ahs-replica.yaml" || fail "#3629: ahs replica missing -mesh-rw WRITE stub"
grep -q 'cnpg.io/instanceRole: primary' "$TMP/ahs-replica.yaml" || fail "#3629: ahs replica -mesh-rw stub missing primary-role selector"
# NO Database CRs / role-password / hub Secrets on the replica side. SEC-231:
# without a peer region (no secretRegions here) not even the ExternalSecrets
# that would read the primary's values; the primary render (Case 4) has them.
if grep -qE '^kind: Database$' "$TMP/ahs-replica.yaml"; then
  fail "ahs replica side leaked a Database CR (primary-side only)"
fi
[ "$(es_count "$TMP/ahs.yaml")" -ge 2 ] || fail "SEC-231 control: the ahs primary renders no ExternalSecret of its role and hub Secrets"
[ "$(es_count "$TMP/ahs-replica.yaml")" -eq 0 ] || fail "ahs replica side without a peer rendered the role or hub Secret's ExternalSecret (primary-side only)"
if births "$TMP/ahs-replica.yaml" Secret PushSecret Password; then
  fail "ahs replica side leaked a role-password Secret or what births one (primary-side only)"
fi
# Replica-side NetworkPolicy carve-out (own-cluster join + operator).
grep -q 'allow-replication-to-replica' "$TMP/ahs-replica.yaml" || fail "ahs replica missing replication NetworkPolicy"

# ── Case 4j: #6627 — the REPLICA-side netpol admits SAME-REGION consumers on :5432 ─
# After a #6149 promote the `<instance>-replica` Cluster is the writable primary
# and the `-mesh-rw` alias (#6753) resolves to its LOCAL Pod, so the promoted
# region's own consumers (keycloak first) dial a Pod the replica-side netpol
# selects. That policy admitted only the DR actors, the replica's own instances
# and (via the -crossregion-dr-replica CNP) PEER-region identities — never a
# same-region consumer. hw307 2026-11-05: region-B keycloak-0 5,168 restarts,
# Hubble `keycloak/keycloak-0 → shared-pg-replica-1:5432 Policy denied DROPPED`.
# The rule is UNCONDITIONAL on the replica side (a region-kill survivor may not
# be able to re-render), so it must be present in the steady replica render AND
# the promoted one, and the primary side's existing rule is the positive control.
# SEC-621: the rule names the namespaces the bindings name, never every one.
echo "[render] Case 4j: #6627 replica-side netpol carries the :5432 rule of the bound consumers (steady + promoted); primary-side rule = control"
helm template shared-pg . -f "$TMP/ahs.values.yaml" --namespace shared-data \
  --set topology.side=secondary --set topology.promoted=true \
  --api-versions postgresql.cnpg.io/v1 > "$TMP/ahs-replica-promoted.yaml" 2>&1 \
  || fail "#6627 promoted replica render errored"
python3 - "$TMP/ahs-replica.yaml" "$TMP/ahs-replica-promoted.yaml" "$TMP/ahs.yaml" <<'PY' \
  || { echo "FAIL: #6627 replica-side consumer-rule assertions failed." >&2; exit 1; }
import sys, yaml
steady, promoted, primary = sys.argv[1:4]

def load(p):
    return [d for d in yaml.safe_load_all(open(p)) if isinstance(d, dict)]

def netpol(docs, name):
    for d in docs:
        if d.get("kind") == "NetworkPolicy" and (d.get("metadata") or {}).get("name") == name:
            return d
    return None

def has_local_consumer_rule(np):
    """True iff an ingress rule admits the bound namespace harbor whole (no
    podSelector) on TCP 5432, and no peer of it admits every namespace."""
    for rule in ((np or {}).get("spec") or {}).get("ingress") or []:
        froms = rule.get("from") or []
        ports = rule.get("ports") or []
        if {"namespaceSelector": {"matchExpressions": [{"key": "kubernetes.io/metadata.name", "operator": "In", "values": ["harbor"]}]}} in froms and {"namespaceSelector": {}} not in froms \
           and any(p.get("port") == 5432 and p.get("protocol", "TCP") == "TCP" for p in ports):
            return True
    return False

fails = []
# CONTROL (positive) — the primary side has carried this rule since #3577; if the
# checker cannot see it there, the assertions below prove nothing.
pri = netpol(load(primary), "shared-pg-allow-replication-to-primary")
if pri is None:
    fails.append("CONTROL: primary render lacks shared-pg-allow-replication-to-primary")
elif not has_local_consumer_rule(pri):
    fails.append("CONTROL FAILED: the checker does not see the primary side's :5432 rule of the bound consumers (#3577) — checker blind")
# CONTROL (negative) — the checker must be able to say NO: a rule-set with only
# the DR-actor / own-cluster / operator carve-outs is NOT a consumer rule.
without = {"spec": {"ingress": [
    {"from": [{"podSelector": {"matchLabels": {"cnpg.io/cluster": "shared-pg-replica"}}}], "ports": [{"port": 5432, "protocol": "TCP"}]},
    {"from": [{"namespaceSelector": {"matchLabels": {"kubernetes.io/metadata.name": "cnpg-system"}}}], "ports": [{"port": 8000, "protocol": "TCP"}]},
    {"from": [{"namespaceSelector": {}, "podSelector": {"matchLabels": {"x": "y"}}}], "ports": [{"port": 5432, "protocol": "TCP"}]},
]}}
if has_local_consumer_rule(without) or has_local_consumer_rule({"spec": {"ingress": [{"from": [{"namespaceSelector": {}}], "ports": [{"port": 5432, "protocol": "TCP"}]}]}}):
    fails.append("CONTROL FAILED: the checker accepts a rule-set with NO consumer rule, or one that admits every namespace (SEC-621)")
# THE FIX — present on the replica side in BOTH the steady and the promoted render.
for label, path in (("steady replica", steady), ("promoted replica", promoted)):
    np = netpol(load(path), "shared-pg-allow-replication-to-replica")
    if np is None:
        fails.append(f"{label}: shared-pg-allow-replication-to-replica missing"); continue
    sel = ((np.get("spec") or {}).get("podSelector") or {}).get("matchLabels") or {}
    if sel.get("cnpg.io/cluster") != "shared-pg-replica":
        fails.append(f"{label}: netpol podSelector {sel} does not select the replica Cluster")
    if not has_local_consumer_rule(np):
        fails.append(f"{label}: replica-side netpol has NO :5432 rule of the bound consumers — a promoted region's own keycloak is default-denied (hw307 region-B 5,168 restarts)")
    # The pre-existing carve-outs survive (purely additive).
    text = yaml.safe_dump(np)
    for needle in ("cnpg.io/cluster: shared-pg-replica", "kubernetes.io/metadata.name: cnpg-system"):
        if needle not in text:
            fails.append(f"{label}: replica-side netpol lost its existing carve-out containing {needle!r}")
for f in fails:
    print("  FAIL:", f)
sys.exit(1 if fails else 0)
PY

# ── Case 4k: the instances of one cluster reach each other's status port ──────
# The operator's primary isolation check: the liveness probe of a primary that
# does not reach the API server asks the instance managers of its own cluster
# on 8000 (/failsafe). A policy that admits only the operator there turns each
# short slowness of the API server into a restart of a healthy primary.
# The peers of 8000 are EXACTLY the operator and the own cluster.
echo "[render] Case 4k: status port 8000 admits the own cluster's instances and the operator, nobody else"
helm template shared-pg . -f "$TMP/shared.values.yaml" --namespace shared-data \
  --set topology.instances=3 \
  --api-versions postgresql.cnpg.io/v1 > "$TMP/singleton-3.yaml" 2>&1 \
  || fail "singleton render with three instances errored"
helm template shared-pg . -f "$TMP/shared.values.yaml" --namespace shared-data \
  --set topology.instances=1 \
  --api-versions postgresql.cnpg.io/v1 > "$TMP/singleton-1.yaml" 2>&1 \
  || fail "singleton render with one instance errored"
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
  "ahs shared-pg-allow-replication-to-primary shared-pg peers" \
  "ahs-replica shared-pg-allow-replication-to-replica shared-pg-replica peers" \
  "ahs-replica-promoted shared-pg-allow-replication-to-replica shared-pg-replica peers" \
  "singleton-3 shared-pg-allow-cnpg-operator-probe shared-pg peers" \
  "singleton-1 shared-pg-allow-cnpg-operator-probe shared-pg single"; do
  read -r render policy cluster shape <<<"$c"
  status_port "$TMP/$render.yaml" "$policy" "$cluster" "$shape" \
    || fail "the status port is not open to exactly the operator and the own cluster's instances"
done
echo "  PASS (primary, replica, promoted replica, three-instance singleton; one instance: operator only)"

# ── Case 4c: crossRegion boolean (the SLOT wiring) → same pair shape ──────
# The bootstrap-kit slots leave mode=singleton and flip topology.crossRegion to
# ${SOVEREIGN_ENABLE_CNPG_PAIR}. Prove the boolean alone (mode still singleton)
# renders the cnpg-pair PRIMARY shape — same as mode=active-hot-standby — so the
# slot does NOT need to turn the bool into the mode STRING (impossible in
# envsubst). And prove side=secondary + crossRegion=true renders the follower.
echo "[render] Case 4c: topology.crossRegion=true (slot signal) → cnpg-pair shape with mode=singleton"
cat > "$TMP/xr.values.yaml" <<'YAML'
instance: { name: shared-pg }
topology:
  mode: singleton
  crossRegion: true
  side: primary
  instances: 3
  primary: { region: hz-fsn-rtz-prod }
  replica: { region: hz-hel-rtz-prod }
  replication: { mode: sync, sync: { commit: remote_apply, numSync: 1 } }
databases:
  - { name: registry, owner: harbor, reflect: { secretName: harbor-database-secret, namespaces: [harbor] } }
YAML
helm template shared-pg . -f "$TMP/xr.values.yaml" --namespace shared-data \
  --api-versions postgresql.cnpg.io/v1 > "$TMP/xr.yaml" 2>&1 || fail "crossRegion primary render errored"
grep -qE '^    synchronous:$' "$TMP/xr.yaml" || fail "crossRegion=true (mode singleton) did NOT activate the synchronous block"
grep -q 'name: shared-pg-mesh' "$TMP/xr.yaml" || fail "crossRegion=true did NOT render the -mesh Service"
grep -q 'key: openova.io/region' "$TMP/xr.yaml" || fail "crossRegion=true did NOT render region node-affinity"
# Replica half via crossRegion + side=secondary.
helm template shared-pg . -f "$TMP/xr.values.yaml" --namespace shared-data \
  --set topology.side=secondary \
  --api-versions postgresql.cnpg.io/v1 > "$TMP/xr-replica.yaml" 2>&1 || fail "crossRegion replica render errored"
grep -qE '^  name: shared-pg-replica$' "$TMP/xr-replica.yaml" || fail "crossRegion=true + side=secondary did NOT render the follower Cluster"

# ── Case 4d: #4460 — PRE-FLIP multi-region → mesh aliases DECOUPLED from $ahs ──
# A 2-region prov bakes the secondary's keycloak/gitea/harbor host to
# `shared-pg-mesh-rw` at cloud-init (cloudinit-control-plane.tftpl) + #4439
# re-stamps it — REGARDLESS of the cnpg-pair flip. But the cnpg-pair flip
# (crossRegion=true → $ahs) lands LATE (post-mesh-convergence). So the
# `-mesh`/`-mesh-rw` global Service aliases MUST render the moment the mesh is
# enabled + the prov is multi-region (both primary/replica regions stamped),
# NOT only after crossRegion flips. The pre-flip topology is mode=singleton,
# crossRegion=false (NOT yet flipped), but BOTH regions ARE stamped.
#
# Multi-region signal = primary.region AND replica.region both non-empty
# (cloud-init stamps both on every region at boot). A TRUE singleton leaves
# replica.region empty → no aliases (Case 5 lock).
echo "[render] Case 4d: #4460 PRE-FLIP multi-region (singleton + regions stamped) → -mesh/-mesh-rw aliases render WITHOUT the cnpg-pair flip"
cat > "$TMP/preflip.values.yaml" <<'YAML'
instance: { name: shared-pg }
topology:
  mode: singleton
  crossRegion: false
  side: primary
  instances: 1
  primary: { region: hz-fsn-rtz-prod }
  replica: { region: hz-hel-rtz-prod }
databases:
  - { name: registry, owner: harbor, reflect: { secretName: harbor-database-secret, namespaces: [harbor] } }
YAML
# Primary side (pre-flip): the singleton Cluster (instances:1, NO $ahs sync
# block) PLUS the -mesh/-mesh-rw managed Service aliases (real local backends).
helm template shared-pg . -f "$TMP/preflip.values.yaml" --namespace shared-data \
  --api-versions postgresql.cnpg.io/v1 > "$TMP/preflip-primary.yaml" 2>&1 || fail "#4460 pre-flip primary render errored"
grep -qE '^  instances: 1$' "$TMP/preflip-primary.yaml" || fail "#4460 pre-flip primary expected the SINGLETON Cluster (instances: 1), not the \$ahs 3-instance"
if grep -qE '^    synchronous:$' "$TMP/preflip-primary.yaml"; then
  fail "#4460 pre-flip primary leaked the \$ahs synchronous block (crossRegion is still false — replication must NOT be active pre-flip)"
fi
grep -q 'name: shared-pg-mesh-rw' "$TMP/preflip-primary.yaml" \
  || fail "#4460 pre-flip primary MISSING the -mesh-rw WRITE alias (the secondary's baked host would NXDOMAIN)"
grep -q 'name: shared-pg-mesh' "$TMP/preflip-primary.yaml" || fail "#4460 pre-flip primary missing the -mesh read alias"
grep -q 'service.cilium.io/global: "true"' "$TMP/preflip-primary.yaml" || fail "#4460 pre-flip primary -mesh alias missing the global annotation"
grep -qE '^        - selectorType: rw$' "$TMP/preflip-primary.yaml" || fail "#4460 pre-flip primary -mesh-rw not selectorType rw (real backends)"
# Secondary side (pre-flip): renders NO Cluster of its own (SOV-649) and the
# -mesh/-mesh-rw STUB owns the global names (zero-backend cross-mesh), so the
# secondary's writes cross the mesh to region-A, never to a database here.
helm template shared-pg . -f "$TMP/preflip.values.yaml" --namespace shared-data \
  --set topology.side=secondary \
  --api-versions postgresql.cnpg.io/v1 > "$TMP/preflip-secondary.yaml" 2>&1 || fail "#4460 pre-flip secondary render errored"
grep -q 'name: shared-pg-mesh-rw' "$TMP/preflip-secondary.yaml" \
  || fail "#4460 pre-flip SECONDARY MISSING the -mesh-rw stub (root-cause NXDOMAIN: keycloak/gitea/harbor host baked to -mesh-rw resolves nothing)"
grep -q 'name: shared-pg-mesh' "$TMP/preflip-secondary.yaml" || fail "#4460 pre-flip secondary missing the -mesh stub"
# SOV-649: the secondary renders no ordinary Cluster before the flip, nor any
# object that needs one: CNPG would issue it an authority `shared-pg-ca`, the
# very name the primary region's authority is copied to for the replica. Every
# switch that adds such an object is on here; the primary with the same switches
# is the control, and the flipped secondary renders the replica Cluster alone.
cat > "$TMP/sov649.values.yaml" <<'YAML'
backup:
  region: region-a
  objectStore: { bucket: sov-bucket, endpoint: "https://s3.example.test" }
bootstrapOwned: { enabled: true }
databaseCredentials:
  dynamic:
    - { serviceAccount: app, database: registry, mode: ro }
YAML
sov649_kinds() { # <values of topology...>: the Cluster-bound objects, kind/name
  helm template shared-pg . -f "$TMP/preflip.values.yaml" -f "$TMP/sov649.values.yaml" --namespace shared-data \
    --api-versions postgresql.cnpg.io/v1 --api-versions apps.openova.io/v1 "$@" > "$TMP/sov649.yaml" 2> "$TMP/sov649.err" \
    || fail "SOV-649 render errored ($*): $(tail -n 3 "$TMP/sov649.err")"
  yq -N 'select(.kind != null) | .kind + "/" + .metadata.name' "$TMP/sov649.yaml" > "$TMP/sov649.objects" \
    || fail "SOV-649: yq could not read the render"
  sed -nE 's#^(Cluster|Database|ScheduledBackup|Application)/.*#\1#p
    s#^Job/openbao-db-bind-.*#binder#p
    s#^NetworkPolicy/shared-pg-allow-cnpg-operator-probe$#probe#p' "$TMP/sov649.objects" | LC_ALL=C sort -u | paste -sd' ' -
}
got="$(sov649_kinds)"
[ "$got" = "Application Cluster Database ScheduledBackup binder probe" ] \
  || fail "SOV-649 CONTROL: the pre-flip primary renders '$got', so an empty secondary proves nothing"
got="$(sov649_kinds --set topology.side=secondary)"
[ -z "$got" ] \
  || fail "SOV-649: the pre-flip SECONDARY renders '$got': an ordinary Cluster here is issued an authority the flip replaces under running instances, and the operator then trusts none of them"
got="$(sov649_kinds --set topology.side=secondary --set topology.mode=active-hot-standby --set topology.crossRegion=true --set secretRegions.selfRegion=rb --set-string 'secretRegions.regions=["ra"\,"rb"]')"
case " $got " in *" Cluster "*) ;; *) fail "SOV-649: the flipped secondary renders no Cluster ('$got')" ;; esac
[ "$(yq ea '[select(.kind == "Cluster") | .metadata.name] | join(",")' "$TMP/sov649.yaml")" = shared-pg-replica ] \
  || fail "SOV-649: the flipped secondary does not render exactly the Cluster shared-pg-replica"
grep -q 'catalyst.openova.io/role: write-endpoint' "$TMP/preflip-secondary.yaml" || fail "#4460 pre-flip secondary -mesh-rw stub missing write-endpoint label"
# The secondary's -mesh-rw must be the zero-backend STUB, NOT a managed Service
# under the local Cluster's managed.services.additional (which would bind local
# backends and shadow region-A).
if grep -qE '^      additional:$' "$TMP/preflip-secondary.yaml"; then
  fail "#4460 pre-flip secondary leaked the managed.services.additional aliases (local backends would shadow region-A — must be the zero-backend stub)"
fi
grep -q 'cnpg.io/instanceRole: primary' "$TMP/preflip-secondary.yaml" || fail "#4460 pre-flip secondary -mesh-rw stub missing primary-role selector"

# ── Case 4g: #5224 — PRE-FLIP SECONDARY must mint ZERO Secrets ────────────────
# The hw273 harbor 28P01 lockout regression. role-secrets.yaml used to be gated
# on renderReplicaHalf (= activeHotStandby AND side=replica); activeHotStandby
# rides crossRegion (SOVEREIGN_ENABLE_CNPG_PAIR), which flips LATE — so the
# secondary region's PRE-FLIP renders (side=secondary, crossRegion=false, the
# exact Case-4d secondary shape above) passed the gate and MINTED their own
# randAlphaNum role passwords, frozen forever by `helm.sh/resource-policy:
# keep` → a permanently DIVERGENT per-region password set (region-b
# shared-pg-harbor sha 59fd1fef… vs region-a 26f87b29…). A DR promote/failback
# actor asserting a role password from the replica region's local set against
# the shared `-mesh-rw` write endpoint then clobbers the primary's canonical
# password, and CNPG cannot self-heal (drift is detected ONLY via the
# passwordSecret resourceVersion). The gate is now the region ROLE alone
# (isReplicaSide): a side=secondary/replica region NEVER mints role or hub
# Secrets — pre-flip OR post-flip. SEC-231: it births no value either; with a
# peer region its ExternalSecrets read the values the primary pushes into its
# store (tests/role-passwords-store.sh), and without one (this fixture, no
# secretRegions) it renders none of it.
echo "[render] Case 4g: #5224 pre-flip SECONDARY (side=secondary, crossRegion=false) → ZERO Secrets (no divergent mint)"
if births "$TMP/preflip-secondary.yaml" Secret PushSecret Password ExternalSecret; then
  fail "#5224: pre-flip SECONDARY minted a Secret — the divergent role/hub password mint is back (hw273 harbor 28P01 lockout shape)"
fi
# STRUCTURAL, not a bare substring (#6114). The assertion is "the secondary
# never CREATES this object", and it is checked by parsing the render and
# looking at what each document actually IS. The former `grep -q
# 'harbor-database-secret'` could not tell an object from a mention, so it went
# red the moment the replica-hub sentinel began naming the Secrets it WATCHES
# FOR in an env value — a workload that exists precisely because the replica
# must not mint them. Object-identity is the property this case is about; the
# substring never was. Strength is unchanged: any rendered Secret at all is
# already fatal two lines above, and this adds that NO document of any kind may
# be NAMED for the hub Secret.
python3 - "$TMP/preflip-secondary.yaml" <<'PY' || exit 1
import sys, yaml
bad = []
for d in yaml.safe_load_all(open(sys.argv[1])):
    if not isinstance(d, dict):
        continue
    if (d.get("metadata") or {}).get("name") == "harbor-database-secret":
        bad.append(d.get("kind"))
if bad:
    sys.stderr.write(
        "FAIL: #5224 pre-flip SECONDARY rendered an object NAMED for the hub "
        "connection Secret (kinds: %s) — it must be primary-side only\n" % bad)
    sys.exit(1)
PY
# The pre-flip PRIMARY must still mint the full set (the authoritative source):
# the ExternalSecrets of its role and hub Secrets, and the seed Job that births
# the values (SEC-231).
[ "$(es_get "$TMP/preflip-primary.yaml" shared-pg-harbor '.spec.target.template.type')" = kubernetes.io/basic-auth ] \
  || fail "#5224: pre-flip PRIMARY lost its role-password Secret (the gate must only exclude the replica side)"
[ "$(es_get "$TMP/preflip-primary.yaml" harbor-database-secret '.spec.target.name')" = harbor-database-secret ] \
  || fail "#5224: pre-flip PRIMARY lost its hub connection Secret"
grep -qE '^  name: [a-z0-9-]+-secrets-seed-[0-9a-f]+$' "$TMP/preflip-primary.yaml" \
  || fail "#5224: pre-flip PRIMARY renders no seed Job: nothing births its role passwords"
# And the replica-spelling alias must behave identically to `secondary`.
helm template shared-pg . -f "$TMP/preflip.values.yaml" --namespace shared-data \
  --set topology.side=replica \
  --api-versions postgresql.cnpg.io/v1 > "$TMP/preflip-replica-alias.yaml" 2>&1 || fail "#5224 pre-flip side=replica render errored"
if births "$TMP/preflip-replica-alias.yaml" Secret PushSecret Password ExternalSecret; then
  fail "#5224: pre-flip side=replica minted a Secret (alias must match side=secondary)"
fi

# ── Case 4h: #6016 — the render must not REFERENCE a role Secret it does not MINT ─
#
# Case 4g above pins the MINT half of the #5224 side-gate ("the secondary
# renders ZERO Secrets") and passes. The defect lived in the other half: a
# DIFFERENT template referencing, by name, the object 4g just proved absent.
# Asserting only the absence is the "guard tested a surface that cannot fail"
# shape — 4g can never go red on a dangling reference, because it never looks
# at references at all.
#
# THE CONTRADICTION (#6016, chart 0.2.18): cluster.yaml's
# `bootstrap.initdb.secret.name` resolves to bp-postgres.roleSecretName, whose
# ONLY producer is role-secrets.yaml — gated `not isReplicaSide`. On the
# pre-flip secondary (side=secondary AND activeHotStandby=false, where this
# template rendered a placeholder Cluster until SOV-649) the
# reference was emitted and the Secret was not. CNPG projects that name into
# the initdb Job as `APP_USERNAME <- secretKeyRef{key: username}` with
# `optional: false`, so the Pod cannot be configured — a POD-FATAL dangle,
# unlike managed.roles[].passwordSecret which is a controller-level reconcile
# that merely reports pending (deliberate, documented in role-secrets.yaml).
#
# Live (hw293 dep a0077ba47e3720e5, region me-east-215-b): all three shared
# instances' initdb Pods in CreateContainerConfigError for 139m, region-B
# shared-data holding 14 Secrets to region-A's 36, surfacing four hops later as
# keycloak-0 Init:0/1 and 8 non-Ready HelmReleases (65-8=57).
#
# The check is STRUCTURAL, not a token grep: it parses the rendered stream,
# collects the Secret names the render DEFINES (a Secret, or since SEC-231 the
# target of an ExternalSecret), collects the names it REFERENCES from a
# pod-fatal position, and reports the difference.
echo "[render] Case 4h: #6016 pre-flip SECONDARY → no pod-fatal reference to an unrendered role Secret"

# Emits "<clusters> <initdb_refs> <dangling>"; names the dangling pairs on stderr.
sharedpg_dangle_report() {
  python3 - "$1" <<'PY'
import sys, yaml
docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if isinstance(d, dict)]
defined = {d.get("metadata", {}).get("name")
           for d in docs if d.get("kind") in ("Secret", "ExternalSecret")}
clusters = [d for d in docs if d.get("kind") == "Cluster"]
refs, dangling = 0, []
for c in clusters:
    spec = c.get("spec") or {}
    initdb = ((spec.get("bootstrap") or {}).get("initdb") or {})
    name = ((initdb.get("secret") or {}).get("name"))
    if not name:
        continue
    refs += 1
    if name not in defined:
        dangling.append("%s -> %s" % (c.get("metadata", {}).get("name"), name))
for d in dangling:
    sys.stderr.write("  DANGLING bootstrap.initdb.secret: %s\n" % d)
print(len(clusters), refs, len(dangling))
PY
}

read -r pf_clusters pf_refs pf_dangling < <(sharedpg_dangle_report "$TMP/preflip-secondary.yaml") \
  || fail "#6016: dangle report failed on the pre-flip secondary render"
# SOV-649: no Cluster renders here at all, so there is no initdb Job to wedge.
# The primary control below keeps the extractor honest.
[ "${pf_clusters:-1}" -eq 0 ] \
  || fail "SOV-649: pre-flip secondary rendered $pf_clusters Cluster(s) — it must render none before the pair is switched on"
[ "${pf_dangling:-0}" -eq 0 ] \
  || fail "#6016: pre-flip SECONDARY references $pf_dangling role Secret(s) it never renders — CNPG projects these into the initdb Job with optional:false, so the Pod wedges in CreateContainerConfigError (hw293 region-B, 139m, 8 HelmReleases behind it)"

# ── The vacuity CONTROL for the check above ───────────────────────────────
# A dangle report that always returned 0 would satisfy the secondary assertion
# no matter what the chart did. The pre-flip PRIMARY is the same code path with
# the OPPOSITE expectation: it MUST both reference the role Secret (#5507 — the
# initdb owner is born holding its managed-role credential) AND define it. So a
# reference count of >= 1 here proves the extractor genuinely finds references,
# and 0 dangling proves it distinguishes a satisfied one from a dangling one.
read -r pp_clusters pp_refs pp_dangling < <(sharedpg_dangle_report "$TMP/preflip-primary.yaml") \
  || fail "#6016: dangle report failed on the pre-flip primary render"
[ "${pp_refs:-0}" -ge 1 ] \
  || fail "#6016 CONTROL FAILED: the pre-flip PRIMARY carries NO bootstrap.initdb.secret reference — either #5507 regressed or the extractor is blind (in which case the secondary assertion above proves nothing)"
[ "${pp_dangling:-0}" -eq 0 ] \
  || fail "#5507/#6016: the pre-flip PRIMARY references a role Secret it does not mint — the side-gate has been over-applied to the minting side"

# ── Case 4e: #4846 — crossRegionPeerClusters → identity-based CNP, NO ipBlock ─
# The cross-region DR admission is an identity-based CiliumNetworkPolicy that
# selects the peer cluster(s) by io.cilium.k8s.policy.cluster. A k8s-netpol
# ipBlock (the reverted #4846 first attempt) is INERT for ClusterMesh remote
# endpoints (proven hw228) and MUST NOT render. Assert one CNP per side that
# selects THIS side's Cluster Pods and lists the peer cluster name(s) in the
# io.cilium.k8s.policy.cluster In-set — and that ZERO ipBlock rules remain.
echo "[render] Case 4e: #4846 crossRegionPeerClusters → per-side CiliumNetworkPolicy (identity In-list), NO ipBlock"
cat > "$TMP/cnp.values.yaml" <<'YAML'
instance: { name: shared-pg }
topology:
  mode: active-hot-standby
  side: primary
  instances: 3
  primary: { region: hz-fsn-rtz-prod }
  replica: { region: hz-hel-rtz-prod }
  networkPolicy:
    crossRegionPeerClusters: [hw228-me-east-b]
databases:
  - name: registry
    owner: harbor
    reflect: { secretName: harbor-database-secret, namespaces: [harbor] }
YAML
helm template shared-pg . -f "$TMP/cnp.values.yaml" --namespace shared-data \
  --api-versions postgresql.cnpg.io/v1 > "$TMP/cnp-primary.yaml" 2>&1 || fail "#4846 CNP primary render errored"
# Exactly ONE CiliumNetworkPolicy on the primary side, named -crossregion-dr-primary.
[ "$(grep -cE '^kind: CiliumNetworkPolicy$' "$TMP/cnp-primary.yaml")" = "1" ] \
  || fail "#4846 primary side expected exactly 1 CiliumNetworkPolicy"
grep -qE '^  name: shared-pg-crossregion-dr-primary$' "$TMP/cnp-primary.yaml" \
  || fail "#4846 primary CNP name != shared-pg-crossregion-dr-primary"
# It selects the PRIMARY Cluster's Pods (endpointSelector), never the replica.
grep -qE '^      cnpg.io/cluster: shared-pg$' "$TMP/cnp-primary.yaml" \
  || fail "#4846 primary CNP endpointSelector must select cnpg.io/cluster: shared-pg (the primary Cluster)"
# It admits the peer cluster by IDENTITY (io.cilium.k8s.policy.cluster In-list).
grep -q 'key: io.cilium.k8s.policy.cluster' "$TMP/cnp-primary.yaml" \
  || fail "#4846 primary CNP missing io.cilium.k8s.policy.cluster identity match"
grep -q 'operator: In' "$TMP/cnp-primary.yaml" || fail "#4846 primary CNP not using an In-list of peer clusters"
grep -q '"hw228-me-east-b"' "$TMP/cnp-primary.yaml" || fail "#4846 primary CNP missing the peer cluster name in the In-list"
# NO ipBlock rule anywhere (the inert #4846 first attempt is gone). Match only a
# real `ipBlock:` YAML key, not the prose comment that names it.
if grep -qE '^[[:space:]]*-?[[:space:]]*ipBlock:' "$TMP/cnp-primary.yaml"; then
  fail "#4846 primary render leaked an ipBlock rule (inert for ClusterMesh — must be an identity CNP)"
fi
# The k8s-NetworkPolicy carve-outs (consumer / own-cluster / operator) are intact.
grep -q 'allow-replication-to-primary' "$TMP/cnp-primary.yaml" \
  || fail "#4846 primary render dropped the k8s allow-replication-to-primary NetworkPolicy"
# Replica side: the CNP selects the REPLICA Cluster's Pods + lists the primary mesh.
cat > "$TMP/cnp-replica.values.yaml" <<'YAML'
instance: { name: shared-pg }
topology:
  mode: active-hot-standby
  side: replica
  instances: 3
  primary: { region: hz-fsn-rtz-prod }
  replica: { region: hz-hel-rtz-prod }
  networkPolicy:
    crossRegionPeerClusters: [hw228-mesh]
# Isolate this case to the #4846 crossregion admission (#6114): the replica-hub
# sentinel is default-ON on the replica side and carries its OWN -egress
# CiliumNetworkPolicy (it must
# reach the kube-apiserver through the shared-data default-deny). Its CNP is
# asserted separately in Case 21 below, so it is disabled here to keep the
# "exactly 1 CNP" crossregion-dr assertion focused rather than loosened.
replicaHubSentinel: { enabled: false }
databases:
  - name: registry
    owner: harbor
    reflect: { secretName: harbor-database-secret, namespaces: [harbor] }
YAML
helm template shared-pg . -f "$TMP/cnp-replica.values.yaml" --namespace shared-data \
  --api-versions postgresql.cnpg.io/v1 > "$TMP/cnp-replica.yaml" 2>&1 || fail "#4846 CNP replica render errored"
[ "$(grep -cE '^kind: CiliumNetworkPolicy$' "$TMP/cnp-replica.yaml")" = "1" ] \
  || fail "#4846 replica side expected exactly 1 CiliumNetworkPolicy"
grep -qE '^  name: shared-pg-crossregion-dr-replica$' "$TMP/cnp-replica.yaml" \
  || fail "#4846 replica CNP name != shared-pg-crossregion-dr-replica"
grep -qE '^      cnpg.io/cluster: shared-pg-replica$' "$TMP/cnp-replica.yaml" \
  || fail "#4846 replica CNP endpointSelector must select cnpg.io/cluster: shared-pg-replica"
grep -q '"hw228-mesh"' "$TMP/cnp-replica.yaml" || fail "#4846 replica CNP missing the primary mesh name in the In-list"
if grep -qE '^[[:space:]]*-?[[:space:]]*ipBlock:' "$TMP/cnp-replica.yaml"; then
  fail "#4846 replica render leaked an ipBlock rule"
fi

# ── Case 4f: #4846 — EMPTY crossRegionPeerClusters → ZERO CNP (default) ──────
# The default (single-region / singleton, and every AHS render before the
# post-mesh peer-name stamp) carries an empty crossRegionPeerClusters, which
# MUST render NO CiliumNetworkPolicy while the k8s-netpol carve-outs stay.
echo "[render] Case 4f: #4846 empty crossRegionPeerClusters → ZERO CiliumNetworkPolicy, k8s netpol intact"
grep -q 'CiliumNetworkPolicy' "$TMP/ahs.yaml" \
  && fail "#4846 AHS render WITHOUT crossRegionPeerClusters must emit ZERO CiliumNetworkPolicy" || true
grep -q 'allow-replication-to-primary' "$TMP/ahs.yaml" \
  || fail "#4846 AHS render lost the k8s allow-replication-to-primary NetworkPolicy"

# ── Case 5: singleton → byte-identical (NO sync, NO mesh, NO netpol) ──────
echo "[render] Case 5: singleton → no synchronous block, no -mesh Service, only the CNPG-operator status-probe NetworkPolicy (no AHS replication carve-out)"
if grep -q 'synchronous_commit' "$TMP/shared.yaml"; then
  fail "singleton render leaked synchronous_commit"
fi
if grep -qE '^    synchronous:$' "$TMP/shared.yaml"; then
  fail "singleton render leaked the native synchronous block"
fi
# Match an actual -mesh Service object (metadata.name / service host), not the
# prose comments (singleton render emits neither).
if grep -qE '^  name: [a-z0-9-]+-mesh$|^        host: [a-z0-9-]+-mesh$' "$TMP/shared.yaml"; then
  fail "singleton render leaked a -mesh ClusterMesh Service (active-hot-standby only)"
fi
# #3629: the -mesh-rw WRITE alias is ALSO active-hot-standby-only; singleton
# must not leak it, and the singleton consumer host must stay the region-local
# -rw (byte-identical to pre-0.2.2).
if grep -qE '^  name: [a-z0-9-]+-mesh-rw$' "$TMP/shared.yaml"; then
  fail "#3629: singleton render leaked the -mesh-rw WRITE Service (active-hot-standby only)"
fi
[ "$(es_where "$TMP/shared.yaml" '.spec.target.template.data.host' shared-pg-rw.shared-data.svc.cluster.local)" -eq 2 ] \
  || fail "#3629: singleton consumer host changed away from shared-pg-rw (must stay byte-identical)"
if grep -q 'service.cilium.io/global' "$TMP/shared.yaml"; then
  fail "singleton render leaked the ClusterMesh global annotation (active-hot-standby only)"
fi
# #4282/#4403: singleton MUST NOT leak the active-hot-standby replication
# carve-outs, BUT it MUST render the CNPG-operator status-probe NetworkPolicy
# (networkpolicy-singleton-operator-probe.yaml) — #4398 lands a per-Org
# singleton Cluster host-side into a default-deny per-Org namespace where the
# cross-namespace cnpg-system operator probe would otherwise be denied (the
# Cluster stalls Ready=False at "Instance Status Extraction Error").
if grep -qE 'allow-replication-to-(primary|replica)' "$TMP/shared.yaml"; then
  fail "singleton render leaked an AHS replication NetworkPolicy (active-hot-standby only)"
fi
# #4846: singleton must NOT leak the cross-region DR CiliumNetworkPolicy.
if grep -q 'CiliumNetworkPolicy' "$TMP/shared.yaml"; then
  fail "#4846: singleton render leaked a cross-region DR CiliumNetworkPolicy (active-hot-standby only)"
fi
grep -qE '^  name: shared-pg-allow-cnpg-operator-probe$' "$TMP/shared.yaml" \
  || fail "#4282: singleton render missing the CNPG-operator status-probe NetworkPolicy"
if grep -qE '^kind: Cluster$' "$TMP/shared.yaml" && grep -qE '^  name: shared-pg-replica$' "$TMP/shared.yaml"; then
  fail "singleton render leaked a replica follower Cluster"
fi
# The singleton Cluster is single-instance (instances: 1), no node-affinity.
grep -qE '^  instances: 1$' "$TMP/shared.yaml" || fail "singleton expected instances: 1"
if grep -q 'key: openova.io/region' "$TMP/shared.yaml"; then
  fail "singleton render leaked region node-affinity (active-hot-standby only)"
fi

# ── Case 5b: #6627 — sharedConsumers singleton → cross-region consumer CNP ─────
# The singleton operator-probe netpol opens :5432 to the bound consumers via a
# k8s-netpol peer, which a k8s-NetworkPolicy resolves to LOCAL-cluster
# identities only. On a 2-region Sovereign a region-B keycloak reaches THIS
# region-A singleton primary over ClusterMesh with a REMOTE-cluster identity the
# k8s-netpol cannot match → DROP → JDBC acquisition timeout → ~50% of per-app SSO
# /auth 500 (measured hw304). The fix is the singleton mirror of Case 4e's #4846
# identity CNP: admit :5432 from ANY cluster + the BOUND namespaces by identity. Gated on
# sharedConsumers + the cilium.io/v2 capability.
echo "[render] Case 5b: #6627 sharedConsumers singleton + cilium.io/v2 → identity CNP admitting cross-region :5432 consumers, NO ipBlock"
cat > "$TMP/sc.values.yaml" <<'YAML'
instance: { name: shared-pg, namespace: shared-data }
topology:
  mode: singleton
  instances: 1
  networkPolicy:
    sharedConsumers: true
databases:
  - name: registry
    owner: harbor
    reflect: { secretName: harbor-database-secret, namespaces: [harbor] }
YAML
helm template shared-pg . -f "$TMP/sc.values.yaml" --namespace shared-data \
  --api-versions postgresql.cnpg.io/v1 --api-versions cilium.io/v2 > "$TMP/sc.yaml" 2>&1 \
  || fail "#6627 sharedConsumers singleton render errored"
# Exactly TWO CiliumNetworkPolicies: -crossregion-shared-consumers and SEC-621's
# -bound-consumers-only (tests/bound-consumers-render.sh judges the second).
[ "$(grep -cE '^kind: CiliumNetworkPolicy$' "$TMP/sc.yaml")" = "2" ] \
  || fail "#6627 expected exactly 2 CiliumNetworkPolicies on the sharedConsumers singleton"
grep -qE '^  name: shared-pg-crossregion-shared-consumers$' "$TMP/sc.yaml" \
  || fail "#6627 CNP name != shared-pg-crossregion-shared-consumers"
# It selects the singleton primary Cluster's Pods (endpointSelector).
grep -qE '^      cnpg.io/cluster: shared-pg$' "$TMP/sc.yaml" \
  || fail "#6627 CNP endpointSelector must select cnpg.io/cluster: shared-pg"
# Identity-based admission matching BOTH the local cluster and every peer:
# io.cilium.k8s.policy.cluster Exists (NOT an In-list — a singleton is never
# stamped a peer ClusterMesh name), + the namespaces the bindings name (the
# cross-cluster mirror of the k8s rule).
grep -q 'key: io.cilium.k8s.policy.cluster' "$TMP/sc.yaml" \
  || fail "#6627 CNP missing the io.cilium.k8s.policy.cluster identity match"
grep -q 'operator: Exists' "$TMP/sc.yaml" \
  || fail "#6627 CNP must use operator: Exists (local + every peer), not an In-list"
grep -qE '^ +- port: "5432"$' "$TMP/sc.yaml" \
  || fail "#6627 CNP must admit port 5432 (identity, cross-cluster)"
# NEVER an ipBlock — inert for ClusterMesh remote endpoints (the reverted #4846
# first attempt). Match a real `ipBlock:` YAML key, not the prose comment.
if grep -qE '^[[:space:]]*-?[[:space:]]*ipBlock:' "$TMP/sc.yaml"; then
  fail "#6627 render leaked an ipBlock rule (inert for ClusterMesh — must be identity CNP)"
fi
# The k8s operator-probe netpol AND its LOCAL :5432 carve-out remain intact
# (the CNP is purely additive — it does not replace the local half).
grep -qE '^  name: shared-pg-allow-cnpg-operator-probe$' "$TMP/sc.yaml" \
  || fail "#6627 must not drop the CNPG-operator status-probe NetworkPolicy"
grep -qE '^ +- port: 5432$' "$TMP/sc.yaml" \
  || fail "#6627 must keep the local k8s :5432 rule of the bound consumers"
# VACUITY 1 — no cilium.io/v2 capability (kind CI): the CNP MUST NOT render so a
# CRD-less cluster still installs (#2988/#3102); the k8s netpol still does.
helm template shared-pg . -f "$TMP/sc.values.yaml" --namespace shared-data \
  --api-versions postgresql.cnpg.io/v1 > "$TMP/sc-nocilium.yaml" 2>&1 \
  || fail "#6627 sharedConsumers singleton (no cilium cap) render errored"
if grep -q 'CiliumNetworkPolicy' "$TMP/sc-nocilium.yaml"; then
  fail "#6627 CNP rendered without the cilium.io/v2 capability (breaks CRD-less kind CI)"
fi
grep -qE '^  name: shared-pg-allow-cnpg-operator-probe$' "$TMP/sc-nocilium.yaml" \
  || fail "#6627 k8s operator-probe netpol must still render on a CRD-less cluster"
# VACUITY 2 — sharedConsumers UNSET (per-Org singleton) + cilium.io/v2: NO
# cross-region CNP.
# The cross-region admission is for the shared-data HOST instances only; a per-Org
# singleton keeps no broad rule (Case 5 pins the default-render side).
helm template shared-pg . --set instance.name=shared-pg --set topology.mode=singleton \
  --namespace shared-data --api-versions postgresql.cnpg.io/v1 --api-versions cilium.io/v2 \
  > "$TMP/sc-perorg.yaml" 2>&1 || fail "#6627 per-Org singleton render errored"
if grep -q 'crossregion-shared-consumers' "$TMP/sc-perorg.yaml"; then
  fail "#6627 CNP rendered for a per-Org singleton (sharedConsumers=false) — must be host-instance only"
fi

# ── Case 6: master gate OFF → ZERO resources (#3188 safe-by-default) ──
# `enabled=false` must render an EMPTY release even with the CNPG CRD
# present and bindings declared — so the bootstrap-kit slot 16a HR is a
# Ready (but empty) release that satisfies the bp-gitea / bp-harbor
# dependsOn WITHOUT deploying an unused shared-pg Cluster. This is the
# regression-lock for the #3191 / hw124 wedge fix.
echo "[render] Case 6: enabled=false → ZERO resources (master gate, even with CRD + bindings)"
helm template shared-pg . -f "$TMP/shared.values.yaml" --set enabled=false \
  --api-versions postgresql.cnpg.io/v1 > "$TMP/off.yaml" 2> "$TMP/off.err" || {
  cat "$TMP/off.err" >&2; fail "gated-off render errored"; }
if grep -qE '^kind:' "$TMP/off.yaml"; then
  fail "enabled=false render emitted resources (expected an empty release)"
fi

# ── Case 7: enabled=true explicit → identical to the default render ──
# Guards against a `toString` regression where the gate misfires on the
# truthy path (Sprig default-bool trap, memory feedback_sprig_default_
# bool_unsafe).
echo "[render] Case 7: enabled=true explicit → full reuse-proof render (1 Cluster + 2 Databases + 2 Secrets)"
helm template shared-pg . -f "$TMP/shared.values.yaml" --set enabled=true \
  --api-versions postgresql.cnpg.io/v1 > "$TMP/on.yaml" 2> "$TMP/on.err" || {
  cat "$TMP/on.err" >&2; fail "gated-on render errored"; }
on_cluster=$(grep -cE '^kind: Cluster$' "$TMP/on.yaml" || true)
on_db=$(grep -cE '^kind: Database$' "$TMP/on.yaml" || true)
on_secret=$(es_count "$TMP/on.yaml")
[ "$on_cluster" -eq 1 ] || fail "enabled=true expected 1 Cluster, got $on_cluster"
[ "$on_db" -eq 2 ]      || fail "enabled=true expected 2 Databases, got $on_db"
[ "$on_secret" -eq 4 ]  || fail "enabled=true expected 4 Secrets (2 hub + 2 role ExternalSecrets), got $on_secret"

# ── Case 8: instance-B shape (#3188 three-instance model) ────────────
# grafana binding with extraData (static GF_DATABASE_* env keys) +
# passwordAliases (GF_DATABASE_PASSWORD) + ready-to-adopt pdns + pda
# bindings. Locks: the env-style hub contract, the `uri` key
# (powerdns-admin #3189 A3 adoption contract), 3 Databases on ONE
# shared-pg-b Cluster.
echo "[render] Case 8: instance-B shape → grafana env-style hub + uri key + 3 Databases on shared-pg-b"
cat > "$TMP/shared-b.values.yaml" <<'YAML'
instance:
  name: shared-pg-b
  namespace: shared-data
topology:
  mode: singleton
  instances: 1
databases:
  - name: grafana
    owner: grafana
    consumer: { blueprint: bp-grafana, mode: shared }
    reflect:
      secretName: grafana-database-env
      namespaces: [grafana]
      extraData:
        GF_DATABASE_TYPE: postgres
        GF_DATABASE_NAME: grafana
        GF_DATABASE_USER: grafana
        GF_DATABASE_SSL_MODE: disable
      # #3629: GF_DATABASE_HOST is now a hostPortKey (topology-aware host:port)
      # not a static extraData literal — mirrors the real slot 16c.
      hostPortKeys: [GF_DATABASE_HOST]
      passwordAliases: [GF_DATABASE_PASSWORD]
  - name: pdns
    owner: pdns
    consumer: { blueprint: bp-powerdns, mode: shared }
    reflect: { secretName: pdns-database-secret, namespaces: [powerdns] }
  - name: pda
    owner: pda
    consumer: { blueprint: bp-powerdns-admin, mode: shared }
    reflect: { secretName: pda-shared-database-secret, namespaces: [powerdns-admin] }
YAML
helm template shared-pg-b . -f "$TMP/shared-b.values.yaml" --namespace shared-data \
  --api-versions postgresql.cnpg.io/v1 > "$TMP/shared-b.yaml" 2> "$TMP/shared-b.err" || {
  cat "$TMP/shared-b.err" >&2; fail "instance-B render errored"; }
b_cluster=$(grep -cE '^kind: Cluster$' "$TMP/shared-b.yaml" || true)
b_db=$(grep -cE '^kind: Database$' "$TMP/shared-b.yaml" || true)
b_secret=$(es_count "$TMP/shared-b.yaml")
[ "$b_cluster" -eq 1 ] || fail "instance-B expected 1 Cluster, got $b_cluster"
[ "$b_db" -eq 3 ]      || fail "instance-B expected 3 Databases, got $b_db"
[ "$b_secret" -eq 6 ]  || fail "instance-B expected 6 Secrets (3 role + 3 hub ExternalSecrets), got $b_secret"
gf() { es_get "$TMP/shared-b.yaml" grafana-database-env ".spec.target.template.data.$1"; }
[ "$(gf GF_DATABASE_TYPE)" = postgres ] \
  || fail "instance-B grafana hub missing GF_DATABASE_TYPE extraData"
# #3629: GF_DATABASE_HOST now comes from hostPortKeys (host:port). In singleton
# it renders the region-local shared-pg-b-rw — byte-identical to the old
# extraData literal. Under active-hot-standby it would render shared-pg-b-mesh-rw.
[ "$(gf GF_DATABASE_HOST)" = shared-pg-b-rw.shared-data.svc.cluster.local:5432 ] \
  || fail "instance-B grafana hub missing GF_DATABASE_HOST hostPortKey (singleton host:port)"
[ "$(gf GF_DATABASE_PASSWORD)" = "$PW" ] \
  || fail "instance-B grafana hub missing GF_DATABASE_PASSWORD alias"
# The alias must carry the SAME password as the grafana role Secret: the
# grafana hub and the role Secret read one store key (SEC-231).
grafana_role_key=$(es_get "$TMP/shared-b.yaml" shared-pg-b-grafana '.spec.data[0].remoteRef.key')
grafana_alias_key=$(es_get "$TMP/shared-b.yaml" grafana-database-env '.spec.data[0].remoteRef.key')
[ "$grafana_role_key" = openova/apps/shared-data/shared-pg-b-grafana/e1 ] && [ "$grafana_role_key" = "$grafana_alias_key" ] \
  && [ "$(es_get "$TMP/shared-b.yaml" shared-pg-b-grafana '.spec.target.template.data.password')" = "$PW" ] \
  || fail "instance-B GF_DATABASE_PASSWORD alias drifted from the grafana role password"
uris=$(yq e -N 'select(.kind == "ExternalSecret") | .spec.target.template.data.uri' "$TMP/shared-b.yaml")
uri_count=$(printf '%s\n' "$uris" | grep -c '^postgresql://' || true)
[ "$uri_count" -eq 3 ] || fail "instance-B expected 3 hub uri keys (#3189 A3 contract), got $uri_count"
grep -q '^postgresql://pda:' <<<"$uris" \
  || fail "instance-B pda hub uri missing/owner-mismatched"

# ── Case 9: instance-C shape — same-owner bindings (SME mesh) ─────────
# THREE databases (sme_auth, sme_billing, sme_documents) owned by ONE
# role `sme`. Locks the 0.1.5 dedupe (1 managed role, 1 role Secret)
# and the underscore sanitize on Database CR k8s names.
echo "[render] Case 9: instance-C shape → 3 same-owner Databases, 1 role, sanitized CR names"
cat > "$TMP/shared-c.values.yaml" <<'YAML'
instance:
  name: shared-pg-c
  namespace: shared-data
topology:
  mode: singleton
  instances: 1
databases:
  - name: sme_auth
    owner: sme
    consumer: { blueprint: bp-catalyst-platform, mode: shared }
    reflect: { secretName: sme-database-secret, namespaces: [sme] }
  - name: sme_billing
    owner: sme
    consumer: { blueprint: bp-catalyst-platform, mode: shared }
  - name: sme_documents
    owner: sme
    consumer: { blueprint: bp-catalyst-platform, mode: shared }
YAML
helm template shared-pg-c . -f "$TMP/shared-c.values.yaml" --namespace shared-data \
  --api-versions postgresql.cnpg.io/v1 > "$TMP/shared-c.yaml" 2> "$TMP/shared-c.err" || {
  cat "$TMP/shared-c.err" >&2; fail "instance-C render errored"; }
c_db=$(grep -cE '^kind: Database$' "$TMP/shared-c.yaml" || true)
c_role=$(grep -cE '^      - name: "sme"$' "$TMP/shared-c.yaml" || true)
c_types=$(es_types "$TMP/shared-c.yaml")
c_basic=$(printf '%s\n' "$c_types" | grep -cxF 'kubernetes.io/basic-auth' || true)
c_secret=$(es_count "$TMP/shared-c.yaml")
[ "$c_db" -eq 3 ]    || fail "instance-C expected 3 Databases, got $c_db"
[ "$c_role" -eq 1 ]  || fail "instance-C expected EXACTLY 1 managed role sme (dedupe), got $c_role"
[ "$c_basic" -eq 1 ] || fail "instance-C expected EXACTLY 1 role-password Secret (dedupe), got $c_basic"
[ "$c_secret" -eq 2 ] || fail "instance-C expected 2 Secrets (1 role + 1 hub), got $c_secret"
# Sanitized k8s names; verbatim Postgres names.
grep -q 'name: shared-pg-c-sme-auth' "$TMP/shared-c.yaml" \
  || fail "instance-C Database CR name not underscore-sanitized"
if grep -qE '^  name: shared-pg-c-sme_' "$TMP/shared-c.yaml"; then
  fail "instance-C Database CR k8s name leaked an underscore"
fi
grep -q 'name: "sme_auth"' "$TMP/shared-c.yaml" || fail "instance-C spec.name sme_auth missing"
grep -q 'name: "sme_billing"' "$TMP/shared-c.yaml" || fail "instance-C spec.name sme_billing missing"
grep -q 'name: "sme_documents"' "$TMP/shared-c.yaml" || fail "instance-C spec.name sme_documents missing"

# ── Case 10: #3370 bootstrap self-registration (Application CR) ───────
# (a) bootstrapOwned.enabled + Application CRD registered → EXACTLY ONE
#     apps.openova.io/v1 Application CR, marked spec.bootstrap=true,
#     carrying the owning HelmRelease ref + the databases[] Context
#     declarations in spec.parameters.
# (b) bootstrapOwned.enabled but CRD NOT registered (first bootstrap:
#     slot 16a installs before bp-catalyst-platform ships the CRD) →
#     NO Application CR and NO render error (Capabilities gate).
# (c) default (bootstrapOwned off) → NO Application CR even with the
#     CRD present — console-created instances already carry a
#     controller-created CR ("N instances ⇒ exactly N cards").
echo "[render] Case 10: #3370 bootstrapOwned → Application CR self-registration"
helm template shared-pg . -f "$TMP/shared.values.yaml" --namespace shared-data \
  --set bootstrapOwned.enabled=true \
  --set bootstrapOwned.helmRelease.name=bp-postgres-shared \
  --api-versions postgresql.cnpg.io/v1 \
  --api-versions apps.openova.io/v1 > "$TMP/appcr.yaml" 2> "$TMP/appcr.err" || {
  cat "$TMP/appcr.err" >&2; fail "bootstrapOwned render errored"; }
appcr_count=$(grep -cE '^kind: Application$' "$TMP/appcr.yaml" || true)
[ "$appcr_count" -eq 1 ] || fail "#3370: expected EXACTLY 1 Application CR, got $appcr_count"
grep -q '^  bootstrap: true$' "$TMP/appcr.yaml" \
  || fail "#3370: Application CR missing spec.bootstrap=true (adoption marker)"
grep -q 'apps.openova.io/bootstrap-owned: "true"' "$TMP/appcr.yaml" \
  || fail "#3370: Application CR missing the bootstrap-owned label"
grep -q 'name: "bp-postgres-shared"' "$TMP/appcr.yaml" \
  || fail "#3370: Application CR missing spec.helmRelease.name (owning HR ref)"
# #3375 / #3768 follow-up — ONE canonical vocabulary on the wire. The
# bootstrap-owned Application CR's spec.placement scalar must emit the
# CANONICAL token `singleton` for the singleton topology (the legacy
# `single-region` spelling — what the hw158 #3375 walk caught — is retired;
# the backend canonicalizeTopology still folds it, but the source is canonical).
grep -qE '^  placement: singleton$' "$TMP/appcr.yaml" \
  || fail "#3375: Application CR placement must be the canonical 'singleton' (not the banned 'single-region')"
if grep -qE '^  placement: single-region$' "$TMP/appcr.yaml"; then
  fail "#3375 REGRESSION: Application CR re-introduced the banned 'single-region' placement spelling"
fi
# Context declarations ride spec.parameters.databases verbatim.
awk '/^kind: Application$/{s=1} s' "$TMP/appcr.yaml" > "$TMP/appcr-only.yaml"
grep -q 'name: registry' "$TMP/appcr-only.yaml" \
  || fail "#3370: Application CR parameters missing the registry Context"
grep -q 'blueprint: bp-gitea' "$TMP/appcr-only.yaml" \
  || fail "#3370: Application CR parameters missing the gitea consumer"
grep -q 'secretName: harbor-database-secret' "$TMP/appcr-only.yaml" \
  || fail "#3370: Application CR parameters missing the harbor credential secret"
# (b) no CRD → benign skip (the bp-catalyst-platform ordering gate).
helm template shared-pg . -f "$TMP/shared.values.yaml" --namespace shared-data \
  --set bootstrapOwned.enabled=true \
  --api-versions postgresql.cnpg.io/v1 > "$TMP/appcr-nocrd.yaml" 2> "$TMP/appcr-nocrd.err" || {
  cat "$TMP/appcr-nocrd.err" >&2; fail "bootstrapOwned-without-CRD render errored"; }
if grep -qE '^kind: Application$' "$TMP/appcr-nocrd.yaml"; then
  fail "#3370: Application CR rendered WITHOUT the apps.openova.io/v1 CRD registered"
fi
# (c) default off → no Application CR even with the CRD present.
helm template shared-pg . -f "$TMP/shared.values.yaml" --namespace shared-data \
  --api-versions postgresql.cnpg.io/v1 \
  --api-versions apps.openova.io/v1 > "$TMP/appcr-off.yaml" 2>&1 || fail "default render with app CRD errored"
if grep -qE '^kind: Application$' "$TMP/appcr-off.yaml"; then
  fail "#3370: Application CR rendered with bootstrapOwned OFF (would duplicate the controller-created CR)"
fi

# ── Case 11: #3375 — underscore OWNER → sanitized role-Secret name ────
# An owner with a legal-Postgres underscore (openova_flow) must render the
# RFC-1123-valid role-Secret name `shared-pg-c-openova-flow` AND the CNPG
# managed.roles[].passwordSecret.name must reference the SAME sanitized
# name (cluster.yaml + role-secrets.yaml share the roleSecretName helper).
# The PG role + username keep the verbatim underscore'd identifier. Locks
# the hw133 shared-pg-c Stalled fix (Secret "…-openova_flow" was invalid).
echo "[render] Case 11: underscore owner → sanitized role-Secret name (#3375)"
cat > "$TMP/uscore.values.yaml" <<'YAML'
instance:
  name: shared-pg-c
  namespace: shared-data
topology:
  mode: singleton
  instances: 1
databases:
  - name: openova_flow
    owner: openova_flow
    consumer: { blueprint: bp-openova-flow, mode: shared }
    reflect: { namespaces: [catalyst-system] }
YAML
helm template shared-pg-c . -f "$TMP/uscore.values.yaml" --namespace shared-data \
  --api-versions postgresql.cnpg.io/v1 > "$TMP/uscore.yaml" 2> "$TMP/uscore.err" || {
  cat "$TMP/uscore.err" >&2; fail "underscore-owner render errored"; }
# The role-password Secret name (Secret metadata.name, 2-space indent) is sanitized.
grep -qE '^  name: "?shared-pg-c-openova-flow"?$' "$TMP/uscore.yaml" \
  || fail "#3375: role Secret name not sanitized (expected shared-pg-c-openova-flow)"
# The CNPG managed role references the SAME sanitized Secret name (10-space
# indent under managed.roles[].passwordSecret) — proves the cluster.yaml +
# role-secrets.yaml lockstep via the shared roleSecretName helper.
grep -qE '^          name: "?shared-pg-c-openova-flow"?$' "$TMP/uscore.yaml" \
  || fail "#3375: managed.roles passwordSecret.name not sanitized / not in lockstep"
# The Database CR's OWN metadata.name (2-space indent) is sanitized too
# (0.1.5 contract); no k8s object name carries the underscore.
if grep -qE '^  name: "?shared-pg-c-[a-z0-9-]*_' "$TMP/uscore.yaml"; then
  fail "#3375: a k8s resource name leaked an underscore"
fi
# The PG role + username + Database spec.name keep the verbatim underscore'd
# identifier (Postgres permits it; only the k8s OBJECT names are sanitized).
grep -qE '^      - name: "openova_flow"$' "$TMP/uscore.yaml" \
  || fail "#3375: managed role name should keep the verbatim openova_flow identifier"
[ "$(es_get "$TMP/uscore.yaml" shared-pg-c-openova-flow '.spec.target.template.data.username')" = openova_flow ] \
  || fail "#3375: role Secret username should keep the verbatim openova_flow identifier"

# ── Case 12: #3375 / #3768 — ONE canonical placement vocabulary on the wire ──
# (a) The bootstrap-owned Application CR's spec.placement scalar emits the
#     CANONICAL token under BOTH topologies (singleton → `singleton`,
#     active-hot-standby → `active-hot-standby`) — NEVER the banned legacy
#     dialect (`single-region` / `active-hotstandby`). The catalog instances
#     table `topology` chip + the AppDetail topology strip read this scalar.
# (b) The sibling blueprint.yaml `spec.placementSchema.modes` (served verbatim
#     in the catalog-item-version endpoint `raw`; the New-instance picker +
#     the inline-edit topology checkboxes read `placementSchema.modes`) lists
#     ONLY the four canonical classes — this is the exact source the hw158
#     #3375 walk caught serving `single-region` / `active-active`.
echo "[render] Case 12: #3375/#3768 — placement scalar + placementSchema.modes are canonical (no banned dialect)"
# (a) active-hot-standby bootstrap-owned CR → canonical active-hot-standby scalar.
helm template shared-pg . -f "$TMP/ahs.values.yaml" --namespace shared-data \
  --set bootstrapOwned.enabled=true \
  --set bootstrapOwned.helmRelease.name=bp-postgres-shared \
  --api-versions postgresql.cnpg.io/v1 \
  --api-versions apps.openova.io/v1 > "$TMP/ahs-appcr.yaml" 2> "$TMP/ahs-appcr.err" || {
  cat "$TMP/ahs-appcr.err" >&2; fail "ahs bootstrapOwned render errored"; }
grep -qE '^  placement: active-hot-standby$' "$TMP/ahs-appcr.yaml" \
  || fail "#3375: active-hot-standby Application CR placement must be the canonical 'active-hot-standby'"
if grep -qE '^  placement: active-hotstandby$' "$TMP/ahs-appcr.yaml"; then
  fail "#3375 REGRESSION: Application CR re-introduced the banned 'active-hotstandby' placement spelling"
fi
# (b) blueprint.yaml placementSchema.modes — canonical 4-mode set, no legacy.
BP_YAML="$REPO_ROOT/platform/postgres/blueprint.yaml"
[ -f "$BP_YAML" ] || fail "#3375: blueprint.yaml not found at $BP_YAML"
modes_line=$(grep -E '^[[:space:]]*modes:[[:space:]]*\[' "$BP_YAML" | sed -n 1p)
[ -n "$modes_line" ] || fail "#3375: placementSchema.modes line not found in blueprint.yaml"
for canon in singleton active-active active-hot-standby active-passive; do
  grep -qw "$canon" <<<"$modes_line" \
    || fail "#3375: placementSchema.modes missing canonical mode '$canon' (got: $modes_line)"
done
# The banned legacy spellings must NOT appear as placementSchema modes.
if grep -qE '\bsingle-region\b' <<<"$modes_line"; then
  fail "#3375 REGRESSION: placementSchema.modes lists the banned 'single-region' (use canonical 'singleton')"
fi
if grep -qE '\bactive-hotstandby\b' <<<"$modes_line"; then
  fail "#3375 REGRESSION: placementSchema.modes lists the banned 'active-hotstandby' (use canonical 'active-hot-standby')"
fi
default_line=$(grep -E '^[[:space:]]*default:[[:space:]]' "$BP_YAML" | sed -n 1p)
if grep -qE '\bsingle-region\b' <<<"$default_line"; then
  fail "#3375 REGRESSION: placementSchema.default is the banned 'single-region' (use canonical 'singleton')"
fi

# ── Case 13: #3878 — reflect.mangledTarget vc-mgmt native DB-secret delivery ─
# Companion to #3876. A binding declaring reflect.mangledTarget emits a SECOND
# hub Secret named `<secretName>-x-<vclusterNamespace>-x-<vcluster>` (default
# vcluster `mgmt-vcluster`) that auto-pushes (reflection-auto-namespaces) into
# the vCluster's host ns (default `mgmt`) — the exact object an in-vc-mgmt pod
# mounts in single-namespace mode. Its data MUST be byte-identical to the plain
# consumer-namespace copy. A binding WITHOUT mangledTarget emits NO mangled copy
# (additive — pre-0.2.4 bindings render unchanged).
echo "[render] Case 13: #3878 — reflect.mangledTarget → mangled vc-mgmt copy w/ identical data; no-mangle binding unchanged"
cat > "$TMP/mangled.values.yaml" <<'YAML'
enabled: true
instance: { name: shared-pg, namespace: shared-data }
topology: { mode: singleton, instances: 1 }
databases:
  - name: keycloak
    owner: keycloak
    consumer: { blueprint: bp-keycloak, mode: shared }
    reflect:
      secretName: keycloak-database-secret
      namespaces: [keycloak]
      mangledTarget: { vclusterNamespace: keycloak }
  - name: gitea
    owner: gitea
    consumer: { blueprint: bp-gitea, mode: shared }
    reflect: { secretName: gitea-database-secret, namespaces: [gitea] }
YAML
helm template shared-pg . -f "$TMP/mangled.values.yaml" --namespace shared-data \
  --api-versions postgresql.cnpg.io/v1 \
  --show-only templates/role-secrets.yaml > "$TMP/mangled.yaml" 2> "$TMP/mangled.err" || {
  cat "$TMP/mangled.err" >&2; fail "mangledTarget render errored"; }
# (a) the mangled copy exists with the canonical syncer name.
grep -qE '^  name: "keycloak-database-secret-x-keycloak-x-mgmt-vcluster"$' "$TMP/mangled.yaml" \
  || fail "#3878: keycloak mangled hub Secret 'keycloak-database-secret-x-keycloak-x-mgmt-vcluster' not rendered"
# (b) the mangled copy auto-pushes into the vc-mgmt host ns 'mgmt'.
[ "$(es_get "$TMP/mangled.yaml" keycloak-database-secret-x-keycloak-x-mgmt-vcluster '.spec.target.template.metadata.annotations["reflector.v1.k8s.emberstack.com/reflection-auto-namespaces"]')" = mgmt ] \
  || fail "#3878: mangled keycloak Secret must reflection-auto-namespaces into 'mgmt'"
# (c) data parity — the mangled copy carries the SAME password as the plain copy
#     (so the in-vc pod gets a credential that matches the host CNPG role).
#     SEC-231: the whole data template of both copies is one $data, and both
#     read the owner's one store key.
plain_data=$(es_get "$TMP/mangled.yaml" keycloak-database-secret '.spec.target.template.data')
mangled_data=$(es_get "$TMP/mangled.yaml" keycloak-database-secret-x-keycloak-x-mgmt-vcluster '.spec.target.template.data')
plain_key=$(es_get "$TMP/mangled.yaml" keycloak-database-secret '.spec.data[0].remoteRef.key')
mangled_key=$(es_get "$TMP/mangled.yaml" keycloak-database-secret-x-keycloak-x-mgmt-vcluster '.spec.data[0].remoteRef.key')
[ "$(es_get "$TMP/mangled.yaml" keycloak-database-secret '.spec.target.template.data.password')" = "$PW" ] \
  || fail "#3878: plain keycloak hub Secret password not found"
[ "$plain_data" = "$mangled_data" ] && [ "$plain_key" = openova/apps/shared-data/shared-pg-keycloak/e1 ] && [ "$plain_key" = "$mangled_key" ] \
  || fail "#3878: mangled copy ($mangled_key) MUST carry the plain copy's data and value ($plain_key) — a drift hands the pod a wrong credential"
# (d) the no-mangle binding (gitea here) emits NO mangled copy — additive.
if grep -qE 'gitea-database-secret-x-' "$TMP/mangled.yaml"; then
  fail "#3878 REGRESSION: a binding WITHOUT reflect.mangledTarget must NOT emit a mangled copy"
fi

# ── Case #4986: per-app Continuum DR contract (dr-<instance>) ────
# active-hot-standby PRIMARY 2-region → the CR the console Topology DR panel
# polls renders so catalyst-api resolves source:live (it discovers the CNPG
# pair by the catalyst.openova.io/cnpg-pair label). Proven live on hw239:
# without dr-shared-pg the panel 404'd/hid; with it the panel rendered
# ● LIVE primary/standby + WAL lag + armed Switchover.
echo "[render] Case #4986: AHS primary 2-region → dr-<instance> Continuum CR renders"
helm template shared-pg . \
  --set enabled=true --set instance.name=shared-pg --set instance.namespace=shared-data \
  --set topology.mode=active-hot-standby --set topology.side=primary \
  --set topology.primary.region=hw-me-east-215-a-rtz-prod \
  --set topology.replica.region=hw-me-east-215-b-rtz-prod \
  --api-versions dr.openova.io/v1 \
  --show-only templates/continuum.yaml > "$TMP/cont.yaml" 2>&1 || { cat "$TMP/cont.yaml" >&2; fail "#4986 continuum render errored"; }
grep -qE '^kind: Continuum$'                          "$TMP/cont.yaml" || fail "#4986: Continuum CR not rendered on AHS primary"
grep -qE '^  name: dr-shared-pg$'                     "$TMP/cont.yaml" || fail "#4986: CR must be named dr-<instance> (dr-shared-pg) — the name TopologyTab.tsx polls"
grep -qE 'catalyst.openova.io/cnpg-pair: "shared-pg"' "$TMP/cont.yaml" || fail "#4986: CR must carry the cnpg-pair label catalyst-api discovers the pair by"
grep -qE 'applicationRef: "shared-data/shared-pg"'    "$TMP/cont.yaml" || fail "#4986: applicationRef missing/wrong"
grep -qE 'primaryRegion: "hw-me-east-215-a-rtz-prod"' "$TMP/cont.yaml" || fail "#4986: primaryRegion missing"
grep -qE '"hw-me-east-215-b-rtz-prod"'                "$TMP/cont.yaml" || fail "#4986: hotStandbyRegions must carry the replica region"
grep -qE 'mechanism: cnpg-pair'                       "$TMP/cont.yaml" || fail "#4986: switchover.mechanism must be cnpg-pair"
# #5311: spec.cnpgPair MUST be populated (name=instance, namespace=cluster ns)
# so the continuum-controller observe gate (continuum_controller.go:420,
# `spec.CNPGPair != ""`) engages the pg_stat_replication standby probe on the
# true 2-region topology → standbyAvailable surfaces. Label-only was NOT enough.
grep -qE '^  cnpgPair:$'                              "$TMP/cont.yaml" || fail "#5311: spec.cnpgPair block missing — standby observe gate stays skipped, standbyAvailable never surfaces"
grep -qE '^    name: "shared-pg"$'                    "$TMP/cont.yaml" || fail "#5311: spec.cnpgPair.name must equal instanceName (the FindPair label value)"
grep -qE '^    namespace: "shared-data"$'             "$TMP/cont.yaml" || fail "#5311: spec.cnpgPair.namespace must equal the Cluster namespace"
grep -qE 'kind: "k8s-lease"'                          "$TMP/cont.yaml" || fail "#4986: leaseClient.kind must default k8s-lease (air-gappable, self-sovereign)"
grep -qE 'openova.io/scope: application'              "$TMP/cont.yaml" || fail "#4986: scope=application distinguishes the per-app producer from the cnpg-pair chart's platform CR"

# ── Case #4986b: the DR contract is HONESTLY ABSENT where there is no live
# pair — singleton, replica side, single-region (empty replica.region),
# operator-disabled, and CRD-absent — so we never mint a phantom DR panel
# against a region that isn't there (row 58).
echo "[render] Case #4986b: Continuum ABSENT for singleton / replica / single-region / disabled / CRD-absent"
assert_no_continuum() { # $1=label ; rest=helm --set flags (+ implicit --api-versions dr.openova.io/v1)
  local label="$1"; shift
  local out
  out=$(helm template shared-pg . "$@" --api-versions dr.openova.io/v1 --show-only templates/continuum.yaml 2>&1 || true)
  if grep -qE '^kind: Continuum$' <<<"$out"; then fail "#4986: Continuum MUST be absent — $label"; fi
}
assert_no_continuum "singleton" \
  --set enabled=true --set instance.name=shared-pg --set topology.mode=singleton
assert_no_continuum "AHS replica side" \
  --set enabled=true --set instance.name=shared-pg --set topology.mode=active-hot-standby --set topology.side=replica \
  --set topology.primary.region=hw-me-east-215-a-rtz-prod --set topology.replica.region=hw-me-east-215-b-rtz-prod
assert_no_continuum "single-region (empty replica.region)" \
  --set enabled=true --set instance.name=shared-pg --set topology.mode=active-hot-standby --set topology.side=primary \
  --set topology.primary.region=hw-me-east-215-a-rtz-prod
assert_no_continuum "continuum.enabled=false opt-out" \
  --set enabled=true --set instance.name=shared-pg --set topology.mode=active-hot-standby --set topology.side=primary \
  --set topology.primary.region=hw-me-east-215-a-rtz-prod --set topology.replica.region=hw-me-east-215-b-rtz-prod \
  --set continuum.enabled=false
# CRD-absent: the SAME AHS-primary flags but WITHOUT the dr.openova.io/v1
# capability → a cold pre-CRD reconcile is a no-op, not an apply failure.
cont_nocrd=$(helm template shared-pg . \
  --set enabled=true --set instance.name=shared-pg --set topology.mode=active-hot-standby --set topology.side=primary \
  --set topology.primary.region=hw-me-east-215-a-rtz-prod --set topology.replica.region=hw-me-east-215-b-rtz-prod \
  --show-only templates/continuum.yaml 2>&1 || true)
if grep -qE '^kind: Continuum$' <<<"$cont_nocrd"; then fail "#4986: Continuum MUST be absent when the dr.openova.io/v1 CRD is not registered"; fi

echo "[render] PASS — bp-postgres render gate green (reuse proof: 1 Cluster, 2 Databases, 2 roles, 2 Secrets; master gate OFF → empty; 3-instance shapes locked; #3370 Application-CR self-registration locked; #3375 underscore-owner role-Secret sanitization locked; #3375/#3768 ONE canonical placement vocabulary locked; #3878 reflect.mangledTarget vc-mgmt native DB-secret delivery locked; #4986 per-app Continuum DR contract renders on AHS-primary + absent for singleton/replica/single-region/disabled/CRD-absent)"

# ── #5473 — the replication SOURCE must select the PRIMARY, not all instances ──
# CNPG expands `selectorType: r` to {cnpg.io/cluster, cnpg.io/podRole: instance}
# — every instance, standbys included. On hw291 that made all three
# shared-pg*-mesh Services resolve to 3 endpoints, and 2 of 3 cross-region DR
# pairs replicated through a STANDBY (non-deterministic per reconnect, RPO not
# primary-anchored, severable by killing an ordinary standby pod). bp-cnpg-pair
# has always used `rw` for the same role; this chart drifted. Assert the
# replication-source Service is declared `rw`, so the two charts cannot part
# again — and assert the read alias is NOT silently promoted along with it.
echo "[render] Case #5473: replication-source Service selects the PRIMARY (selectorType: rw)"
repl_sel=$(helm template shared-pg . \
  --set enabled=true --set instance.name=shared-pg \
  --set topology.mode=active-hot-standby --set topology.side=primary \
  --set topology.primary.region=hw-me-east-215-a-rtz-prod \
  --set topology.replica.region=hw-me-east-215-b-rtz-prod \
  --set topology.clusterMesh.enabled=true \
  --api-versions postgresql.cnpg.io/v1 2>/dev/null)
# Every `additional` service in the managed block must be selectorType rw:
# the replication source (this fix) and the write alias (#3629) alike.
if grep -qE 'selectorType:[[:space:]]*r[[:space:]]*$' <<<"${repl_sel}"; then
  echo "FAIL (#5473): a managed additional Service still declares 'selectorType: r'." >&2
  echo "  The cross-region replication SOURCE must be the primary ('rw'); 'r' selects every" >&2
  echo "  instance and lets a region-b replica cascade off a standby (live: hw291 2026-07-29)." >&2
  exit 1
fi
if ! grep -q 'catalyst.openova.io/role: replication-source' <<<"${repl_sel}"; then
  echo "FAIL (#5473): the replication-source Service did not render — the assertion is vacuous." >&2
  exit 1
fi
echo "  PASS (no 'selectorType: r' in the managed services block; replication-source present)"

# ── #5504 — the initdb OWNER must be born holding the managed-role Secret ──
# The first binding's owner is declared in TWO places: bootstrap.initdb.owner
# (CNPG mints it during initdb) and managed.roles[] (passwordSecret). Without
# bootstrap.initdb.secret, initdb mints the role with CNPG's auto-generated
# `<cluster>-app` credential and that is the password Postgres KEEPS — so every
# consumer, which is handed the roleSecret, gets SQLSTATE 28P01 while CNPG
# reports the role `managedRolesStatus.byStatus.reconciled` over a password that
# never took effect. Proven live on hw291: shared-pg-harbor (len 32) REJECTED as
# user harbor, shared-pg-app (len 64) AUTHENTICATED; gitea + keycloak (same
# chart, same managed.roles shape, NOT the initdb owner) both authenticated.
# Harbor down took cutover step-02/03 with it and parked the chain at 9%.
echo "[render] Case #5504: initdb owner Secret == its managed-role passwordSecret"
seed_out=$(helm template shared-pg . \
  --set enabled=true --set instance.name=shared-pg \
  --set 'databases[0].name=registry' --set 'databases[0].owner=harbor' \
  --set 'databases[1].name=gitea'    --set 'databases[1].owner=gitea' \
  --api-versions postgresql.cnpg.io/v1 2>/dev/null)

# VACUITY FIRST: a grep for a missing key "passes" trivially on an empty render.
if ! grep -q '^kind: Cluster' <<<"${seed_out}"; then
  echo "FAIL (#5504): no Cluster CR rendered — every assertion below is vacuous." >&2
  exit 2
fi
if ! grep -qE '^      owner: "harbor"' <<<"${seed_out}"; then
  echo "FAIL (#5504): initdb owner did not render — assertion vacuous." >&2
  exit 2
fi

# The initdb block must carry a `secret:` naming the owner's role Secret.
initdb_secret=$(awk '/^      secret:/{f=1;next} f&&/name:/{print $2;exit}' <<<"$(awk '/^  bootstrap:/,/^  managed:/' <<<"${seed_out}")")
role_secret=$(awk '/^    roles:/{f=1} f&&/- name: "harbor"/{g=1} g&&/name:/&&!/- name:/{print $2;exit}' <<<"${seed_out}")

if [ -z "${initdb_secret}" ]; then
  echo "FAIL (#5504): bootstrap.initdb has no 'secret:' — the owner will be minted with the" >&2
  echo "  auto-generated <cluster>-app credential and every consumer will get 28P01." >&2
  exit 1
fi
if [ "${initdb_secret}" != "${role_secret}" ]; then
  echo "FAIL (#5504): initdb secret ${initdb_secret} != managed-role passwordSecret ${role_secret}." >&2
  echo "  Two credentials for one role; CNPG ranks initdb and reports the other reconciled." >&2
  exit 1
fi
echo "  PASS (initdb secret == managed-role passwordSecret == ${initdb_secret})"

# Guard the no-bindings fallback: with zero databases there is no owner Secret to
# name, so initdb must NOT emit a dangling `secret:` (CNPG would fail to find it).
nobind_vals="$(mktemp)"
printf 'enabled: true\ninstance:\n  name: shared-pg\ndatabases: []\n' > "${nobind_vals}"
empty_out=$(helm template shared-pg . -f "${nobind_vals}" \
  --api-versions postgresql.cnpg.io/v1 2>/dev/null || true)
rm -f "${nobind_vals}"
if [ -z "${empty_out}" ]; then
  echo "FAIL (#5504): the no-bindings render produced nothing — cannot assert the fallback." >&2
  exit 2
fi
if grep -qE '^      secret:' <<<"$(awk '/^  bootstrap:/,/^  managed:/' <<<"${empty_out}")"; then
  echo "FAIL (#5504): initdb emitted a 'secret:' with no bindings declared — it would name a" >&2
  echo "  Secret nothing creates. The block must be guarded on the first binding existing." >&2
  exit 1
fi
echo "  PASS (no-bindings fallback emits no dangling initdb secret)"

# ── Case #5639: FAIL CLOSED on an unresolvable region — BOTH directions ──
#
# The defect (live on hw292, 2026-08-03): cluster.yaml + replica-cluster.yaml
# read `.Values.topology.{primary,replica}.region` directly, and values.yaml
# defaults both to the EMPTY STRING. An active-hot-standby install that never
# set the key rendered `openova.io/region In [""]` — a required nodeAffinity no
# node can EVER satisfy. The per-Org Cluster hw292-omani-works/postgres sat at
# phase="Setting up primary" for 7+ hours with
#   FailedScheduling: 0/4 nodes are available: 4 node(s) didn't match Pod's
#                     node affinity/selector
# while all four nodes carried openova.io/region=hw-me-east-215-a-rtz-prod. The
# HelmRelease reported `install succeeded` the entire time.
#
# BOTH DIRECTIONS OR THE GUARD IS VACUOUS. The pre-existing Case-4 assertion
# `grep -q 'key: openova.io/region'` passed on the BROKEN render too — the KEY is
# present whether or not the VALUE is. So:
#   (+) with the region set, assert the real region VALUE in the label AND in the
#       nodeAffinity values list — the key alone proves nothing;
#   (-) with the region absent, assert the render FAILS and that the error names
#       the missing key.
echo "[render] Case #5639: region fail-closed — value present when set, render FAILS when absent"

pos_vals="$(mktemp)"
cat > "${pos_vals}" <<'YAML'
instance: { name: shared-pg }
topology:
  mode: active-hot-standby
  side: primary
  haInstances: 3
  primary: { region: hz-fsn-rtz-prod }
  replica: { region: hz-hel-rtz-prod }
databases:
  - { name: registry, owner: harbor }
YAML

# (+) PRIMARY half carries the REAL region in both sites.
pos_out=$(helm template shared-pg . -f "${pos_vals}" --namespace shared-data \
  --api-versions postgresql.cnpg.io/v1 2>&1) \
  || { echo "FAIL (#5639): the region-BEARING render errored — the guard must not reject a valid install:" >&2
       printf '%s\n' "${pos_out}" >&2; exit 1; }

grep -qE '^kind: Cluster$' <<<"${pos_out}" \
  || { echo "FAIL (#5639): no Cluster rendered — every assertion below is vacuous." >&2; exit 2; }
grep -qE '^    openova\.io/region: "hz-fsn-rtz-prod"$' <<<"${pos_out}" \
  || { echo "FAIL (#5639): primary Cluster LABEL is not the real region (empty label = the defect)." >&2; exit 1; }
grep -qE '^                values: \["hz-fsn-rtz-prod"\]$' <<<"${pos_out}" \
  || { echo "FAIL (#5639): primary nodeAffinity values[] is not [hz-fsn-rtz-prod]." >&2; exit 1; }
if grep -qE 'values: \[""\]' <<<"${pos_out}"; then
  echo "FAIL (#5639): the render still emits an EMPTY nodeAffinity selector." >&2; exit 1
fi
echo "  PASS (+ primary: label + nodeAffinity both carry hz-fsn-rtz-prod)"

# (+) REPLICA half likewise, on the side that renders the follower.
pos_replica=$(helm template shared-pg . -f "${pos_vals}" --namespace shared-data \
  --set topology.side=secondary --api-versions postgresql.cnpg.io/v1 2>&1) \
  || { echo "FAIL (#5639): the region-bearing REPLICA render errored:" >&2
       printf '%s\n' "${pos_replica}" >&2; exit 1; }
grep -qE '^    openova\.io/region: "hz-hel-rtz-prod"$' <<<"${pos_replica}" \
  || { echo "FAIL (#5639): replica Cluster LABEL is not the real replica region." >&2; exit 1; }
grep -qE '^                values: \["hz-hel-rtz-prod"\]$' <<<"${pos_replica}" \
  || { echo "FAIL (#5639): replica nodeAffinity values[] is not [hz-hel-rtz-prod]." >&2; exit 1; }
echo "  PASS (+ replica: label + nodeAffinity both carry hz-hel-rtz-prod)"

rm -f "${pos_vals}"

# (-) PRIMARY with NO region — the hw292 values shape verbatim. The render MUST
#     fail, and the message MUST name the key.
neg_vals="$(mktemp)"
cat > "${neg_vals}" <<'YAML'
instance: { name: postgres }
topology:
  mode: active-hot-standby
YAML
if neg_out=$(helm template postgres . -f "${neg_vals}" --namespace hw292-omani-works \
      --api-versions postgresql.cnpg.io/v1 2>&1); then
  echo "FAIL (#5639): active-hot-standby WITHOUT topology.primary.region still rendered." >&2
  echo "  That is the hw292 defect: an empty selector Helm and the apiserver both accept," >&2
  echo "  and a HelmRelease that reports install succeeded over a Pod that never schedules." >&2
  printf '%s\n' "${neg_out}" | grep -E 'openova\.io/region|values: \[' >&2
  rm -f "${neg_vals}"; exit 1
fi
grep -q 'topology.primary.region' <<<"${neg_out}" \
  || { echo "FAIL (#5639): the render failed but the error does NOT name topology.primary.region:" >&2
       printf '%s\n' "${neg_out}" >&2; rm -f "${neg_vals}"; exit 1; }
echo "  PASS (- primary: render REFUSED, error names topology.primary.region)"

# (-) REPLICA half with a primary region but NO replica region.
neg_replica_vals="$(mktemp)"
cat > "${neg_replica_vals}" <<'YAML'
instance: { name: postgres }
topology:
  mode: active-hot-standby
  side: secondary
  primary: { region: hz-fsn-rtz-prod }
YAML
if neg_replica_out=$(helm template postgres . -f "${neg_replica_vals}" --namespace shared-data \
      --api-versions postgresql.cnpg.io/v1 2>&1); then
  echo "FAIL (#5639): the REPLICA half rendered without topology.replica.region." >&2
  printf '%s\n' "${neg_replica_out}" | grep -E 'openova\.io/region|values: \[' >&2
  rm -f "${neg_vals}" "${neg_replica_vals}"; exit 1
fi
grep -q 'topology.replica.region' <<<"${neg_replica_out}" \
  || { echo "FAIL (#5639): the replica render failed but the error does NOT name topology.replica.region:" >&2
       printf '%s\n' "${neg_replica_out}" >&2; rm -f "${neg_vals}" "${neg_replica_vals}"; exit 1; }
echo "  PASS (- replica: render REFUSED, error names topology.replica.region)"

# (=) NO REGRESSION: a SINGLETON install consumes no region, so it must still
#     render cleanly with the key absent — the guard is scoped to the
#     active-hot-standby shape, not applied to every install.
singleton_vals="$(mktemp)"
printf 'instance: { name: postgres }\ntopology:\n  mode: singleton\n' > "${singleton_vals}"
sing_out=$(helm template postgres . -f "${singleton_vals}" --namespace org-acme \
  --api-versions postgresql.cnpg.io/v1 2>&1) \
  || { echo "FAIL (#5639): the SINGLETON render was broken by the region guard:" >&2
       printf '%s\n' "${sing_out}" >&2; rm -f "${neg_vals}" "${neg_replica_vals}" "${singleton_vals}"; exit 1; }
grep -qE '^kind: Cluster$' <<<"${sing_out}" \
  || { echo "FAIL (#5639): singleton render emitted no Cluster." >&2
       rm -f "${neg_vals}" "${neg_replica_vals}" "${singleton_vals}"; exit 1; }
if grep -q 'openova.io/region' <<<"${sing_out}"; then
  echo "FAIL (#5639): the singleton render grew a region pin — it must stay byte-identical." >&2
  rm -f "${neg_vals}" "${neg_replica_vals}" "${singleton_vals}"; exit 1
fi
echo "  PASS (= singleton renders with NO region key and NO region pin)"

rm -f "${neg_vals}" "${neg_replica_vals}" "${singleton_vals}"

# ── Case 20a: CTL-810 — no DR actor renders on either half of a pair ──────────
# ADR-0027 R5: the Continuum moves every group as desired state. The region-B
# dr-promoter, its failover-readiness probe and the region-A dr-failback were the
# legacy in-chart actors, and CTL-810 deleted their templates. This case holds
# that no render brings one back: not the replica half, not the primary half,
# not the singleton. Vacuity control: every render must carry a CNPG Cluster, so
# an empty or errored render cannot pass. The primary-half render also turns the
# backup schedule on, so the optional ScheduledBackup is scanned too. The
# replica-half render is also the input of Cases 20d and 20e.
echo "[render] Case 20a: CTL-810 no DR actor (promoter / failback / readiness probe) on either half or the singleton"
cat > "$TMP/drpair-replica.values.yaml" <<'YAML'
instance: { name: shared-pg, namespace: shared-data }
topology:
  mode: active-hot-standby
  side: secondary
  instances: 1
  primary: { region: hz-fsn-rtz-prod }
  replica: { region: hz-hel-rtz-prod }
  networkPolicy:
    crossRegionPeerClusters: [peer-mesh-a]
YAML
helm template shared-pg . -f "$TMP/drpair-replica.values.yaml" --namespace shared-data \
  --api-versions postgresql.cnpg.io/v1 > "$TMP/drpair-replica.yaml" 2>"$TMP/drpair-replica.err" \
  || { cat "$TMP/drpair-replica.err" >&2; fail "CTL-810 replica-half render errored"; }
helm template shared-pg . -f "$TMP/drpair-replica.values.yaml" --set topology.side=primary \
  --set backup.region=region-a --set backup.objectStore.bucket=sov-bucket --set backup.objectStore.endpoint=https://s3.example.test \
  --namespace shared-data --api-versions postgresql.cnpg.io/v1 > "$TMP/drpair-primary.yaml" 2>"$TMP/drpair-primary.err" \
  || { cat "$TMP/drpair-primary.err" >&2; fail "CTL-810 primary-half render errored"; }
grep -q '^kind: ScheduledBackup$' "$TMP/drpair-primary.yaml" \
  || fail "CTL-810 primary-half render with a bucket has no ScheduledBackup — the backup template would go unscanned"
for r in drpair-replica drpair-primary shared; do
  grep -q '^kind: Cluster$' "$TMP/$r.yaml" \
    || fail "CTL-810 $r render has no CNPG Cluster — the absence checks below would prove nothing"
  if grep -qE 'catalyst\.openova\.io/role: "?(dr-promoter|dr-failback|failover-readiness-probe)' "$TMP/$r.yaml"; then
    fail "CTL-810 $r render emits a legacy DR actor by role label — ADR-0027 R5 gives the move to the Continuum"; fi
  if grep -qE '^[[:space:]-]*name: .*-(dr-promoter|dr-failback|probe-egress|failover-readiness)' "$TMP/$r.yaml"; then
    fail "CTL-810 $r render emits a legacy DR actor object by name"; fi
  if grep -q 'NodePort' "$TMP/$r.yaml"; then fail "CTL-810 $r render leaked a NodePort (ABSOLUTELY FORBIDDEN)"; fi
done
echo "  PASS (3 renders: a Cluster each, no promoter / failback / readiness probe by role label or by name, no NodePort)"

# ── Case 20d: #5623 — the promoted VALUE drives replica.enabled (both directions) ─
echo "[render] Case 20d: #5623 replica.enabled follows topology.promoted (default replica, promoted->primary)"
awk '/^kind: Cluster$/{c=1} c&&/^  name: shared-pg-replica$/{r=1} r&&/^    enabled: /{print; exit}' "$TMP/drpair-replica.yaml" | grep 'enabled: true' >/dev/null \
  || fail "#5623 default (promoted absent/false) replica half must render replica.enabled: true"
helm template shared-pg . -f "$TMP/drpair-replica.values.yaml" --set topology.promoted=true \
  --namespace shared-data --api-versions postgresql.cnpg.io/v1 > "$TMP/prom-promoted.yaml" 2>&1 || fail "#5623 promoted render errored"
awk '/^kind: Cluster$/{c=1} c&&/^  name: shared-pg-replica$/{r=1} r&&/^    enabled: /{print; exit}' "$TMP/prom-promoted.yaml" | grep 'enabled: false' >/dev/null \
  || fail "#5623 topology.promoted=true must render replica.enabled: false (CNPG promotes the survivor)"
echo "  PASS (promoted:false -> replica.enabled:true; promoted:true -> replica.enabled:false)"

# ── Case 21: #6114 — the replica-side hub sentinel (it reports, deletes nothing) ─
#
# TWO defects, one workload. role-secrets.yaml births nothing on the replica
# side DELIBERATELY (#5224) — so the replica depends ENTIRELY on another writer
# (since SEC-231 its ExternalSecrets reading the values the primary pushes; before,
# catalyst-api's cross-mesh syncSharedPGConsumerHubSecrets). hw293 showed both
# ways that goes wrong silently:
#
#   (1) #6016 repaired cluster.yaml's dangling bootstrap.initdb.secret, and the
#       cluster STILL did not heal. A Job's pod template is IMMUTABLE and CNPG
#       does not replace a stale bootstrap Job, so the generation-1
#       shared-pg-1-initdb Pod stayed in CreateContainerConfigError for 12h
#       against an already-correct generation-2 spec, and nothing named it.
#   (2) Region-B's shared-data held ZERO of region-A's 14 consumer hub Secrets
#       and reported success anyway.
#
# Case 4h pins the RENDER half of (1) — no dangling reference. It cannot see a
# waiting Job, because a render test has no cluster. This case pins the workload
# that names it; replica-hub-sentinel-api-access.sh runs its script.
echo "[render] Case 21: #6114 replica-hub sentinel — waiting bootstrap + loud absence, no delete, primary CONTROL, readiness must NOT gate on sync"
cat > "$TMP/sentinel.values.yaml" <<'YAML'
instance: { name: shared-pg, namespace: shared-data }
topology:
  mode: singleton
  side: secondary
  instances: 1
  primary: { region: hz-fsn-rtz-prod }
  replica: { region: hz-hel-rtz-prod }
databases:
  - name: registry
    owner: harbor
    reflect: { secretName: harbor-database-secret, namespaces: [harbor] }
  - name: gitea
    owner: gitea
    reflect: { secretName: gitea-database-secret, namespaces: [gitea] }
YAML
helm template shared-pg . -f "$TMP/sentinel.values.yaml" --namespace shared-data \
  --api-versions postgresql.cnpg.io/v1 > "$TMP/sentinel-replica.yaml" 2>&1 \
  || fail "#6114 sentinel replica render errored"

# 21a — the sentinel renders on the replica side, with the RBAC + egress it
# needs. shared-data is default-deny (bp-network-policies) and the kube-apiserver
# is a reserved Cilium entity a vanilla NetworkPolicy cannot express (#4428), so
# without its own CNP the reconciler is inert — a silent failure of the very
# thing that exists to end silent failures.
grep -qE '^  name: "shared-pg-replica-hub-sentinel"$' "$TMP/sentinel-replica.yaml" \
  || fail "#6114 replica render is missing the hub sentinel"
for k in ServiceAccount Role RoleBinding Deployment CiliumNetworkPolicy; do
  grep -qE "^kind: ${k}\$" "$TMP/sentinel-replica.yaml" \
    || fail "#6114 sentinel missing a ${k} (it cannot reach the apiserver / act without all five)"
done
grep -qE '^  name: "shared-pg-replica-hub-sentinel-egress"$' "$TMP/sentinel-replica.yaml" \
  || fail "#6114 sentinel has no -egress CiliumNetworkPolicy — under shared-data default-deny it would be inert"
grep -q 'kube-apiserver' "$TMP/sentinel-replica.yaml" \
  || fail "#6114 sentinel egress CNP must admit the kube-apiserver entity"

# 21b — the sentinel DELETES NOTHING, by its Role and by its script: CNPG does
# not create a deleted initdb Job again (its volume still counts as an
# instance), so a delete would leave the Cluster without a bootstrap for ever.
# It names a waiting Job from the Job's OWN pod template, never a complete one.
# (replica-hub-sentinel-api-access.sh reads the same Role as YAML and runs the script.)
sentinel_doc() {
  awk -v kind="kind: $1" '
    function flush() { if (k && n) printf "%s", doc; doc = ""; k = 0; n = 0 }
    /^---/ { flush(); next }
    $0 == kind { k = 1 }
    /^  name: "shared-pg-replica-hub-sentinel"$/ { n = 1 }
    !/^[[:space:]]*#/ { doc = doc $0 "\n" }
    END { flush() }' "$TMP/sentinel-replica.yaml"
}
sentinel_doc Role > "$TMP/sentinel-role.txt"
sentinel_doc Deployment > "$TMP/sentinel-deployment.txt"
[ "$(grep -A1 'resources: \[jobs\]' "$TMP/sentinel-role.txt" | grep 'verbs:' | tr -d ' ')" = "verbs:[get,list]" ] \
  || fail "#6114 the sentinel's Role must hold exactly get and list on Jobs"
if grep -qE 'delete|\*' "$TMP/sentinel-role.txt"; then
  fail "#6114 the sentinel's Role can delete"
fi
for part in report_waiting_initdb_jobs .status.succeeded secretKeyRef secretRef .optional; do
  grep -qF -- "$part" "$TMP/sentinel-deployment.txt" || fail "#6114 the sentinel's script does not read $part"
done
if grep -qw 'delete' "$TMP/sentinel-deployment.txt"; then
  fail "#6114 the sentinel's script holds a delete"
fi

# 21c — the loud half asserts on the VALUE, not the key (the #5639 lesson): the
# watch-list must name BOTH the hub Secrets and the role Secrets, because
# role-secrets.yaml births neither on this side (without a peer, as in this
# fixture, it renders nothing; with one, ExternalSecrets that wait for the
# primary's values).
sentinel_expected="$(awk '/name: EXPECTED_SECRETS/{getline; sub(/^[[:space:]]*value: /,""); gsub(/"/,""); print; exit}' "$TMP/sentinel-replica.yaml")"
for s in harbor-database-secret gitea-database-secret shared-pg-harbor shared-pg-gitea; do
  case " ${sentinel_expected} " in
    *" ${s} "*) ;;
    *) fail "#6114 EXPECTED_SECRETS omits ${s} — got '${sentinel_expected}'. An absence that is not watched for is an absence that stays silent." ;;
  esac
done

# 21d — READINESS MUST NOT GATE ON THE SYNCED STATE. Slot 16a keeps Helm wait
# with `install.remediation.retries: -1`, so a probe that waits for the Secrets
# would turn the LEGITIMATE pre-sync window into an infinite install-remediation
# loop on every fresh 2-region prov — trading a silent wedge for a self-inflicted
# outage. The probe may only report that the loop is alive.
awk '/readinessProbe:/{f=1} f&&/command:/{print; exit}' "$TMP/sentinel-replica.yaml" | grep 'test -f /tmp/alive' >/dev/null \
  || fail "#6114 readiness probe must test only loop liveness (test -f /tmp/alive)"
if awk '/readinessProbe:/{f=1} f&&/command:/{print; exit}' "$TMP/sentinel-replica.yaml" | grep -E 'get secret|EXPECTED_SECRETS' >/dev/null; then
  fail "#6114 readiness probe gates on Secret presence — with install.remediation.retries:-1 that is an INFINITE install-remediation loop, not a guard"
fi

# 21e — CONTROL. Same chart, same bindings, same databases: only the side
# differs. The PRIMARY mints its own Secrets and has nothing to wait for, so the
# sentinel must be ABSENT there. Without this control, 21a would pass on a
# template that rendered unconditionally.
helm template shared-pg . -f "$TMP/sentinel.values.yaml" --set topology.side=primary \
  --namespace shared-data --api-versions postgresql.cnpg.io/v1 > "$TMP/sentinel-primary.yaml" 2>&1 \
  || fail "#6114 sentinel primary render errored"
if grep -q 'replica-hub-sentinel' "$TMP/sentinel-primary.yaml"; then
  fail "#6114 CONTROL FAILED: the sentinel rendered on the PRIMARY side, which mints its own Secrets — the side gate is not being applied"
fi
# ...and the control is non-vacuous: the primary render is a real render that
# DOES mint the role Secrets whose absence the replica sentinel watches for
# (SEC-231: the ExternalSecrets that write them, and the seed Job).
[ "$(es_get "$TMP/sentinel-primary.yaml" harbor-database-secret '.spec.target.name')" = harbor-database-secret ] \
  && grep -qE '^  name: [a-z0-9-]+-secrets-seed-[0-9a-f]+$' "$TMP/sentinel-primary.yaml" \
  || fail "#6114 CONTROL VACUOUS: the primary fixture minted no hub Secret, so 'sentinel absent here' proves nothing"

# 21f — the gate is isReplicaSide, NOT renderReplicaHalf. The hw293 wedge lived
# in the PRE-FLIP window (side=secondary AND activeHotStandby=false), where
# renderReplicaHalf is still false and a region of an older chart still runs
# the placeholder Cluster.
# A sentinel gated on the flip would not exist during the outage it reports.
grep -qE '^  name: "shared-pg-replica-hub-sentinel"$' "$TMP/preflip-secondary.yaml" \
  || fail "#6114 the sentinel is ABSENT from the pre-flip secondary render — that is precisely the window the initdb wedge lives in (#4460 placeholder)"

# 21g — explicit opt-out renders ZERO sentinel resources. Guarded because
# `$sentinel.enabled | default true` would silently ignore `enabled: false`
# (sprig's `default` treats boolean false as EMPTY); the template uses `dig`.
helm template shared-pg . -f "$TMP/sentinel.values.yaml" --set replicaHubSentinel.enabled=false \
  --namespace shared-data --api-versions postgresql.cnpg.io/v1 > "$TMP/sentinel-off.yaml" 2>&1 \
  || fail "#6114 sentinel opt-out render errored"
if grep -q 'replica-hub-sentinel' "$TMP/sentinel-off.yaml"; then
  fail "#6114 replicaHubSentinel.enabled=false still rendered the sentinel (sprig 'default' swallowing boolean false?)"
fi
# 21h — RUNTIME-SHAPE assertions, each copied from the dr-promoter's `actor`
# container (deleted by CTL-810), which ran the SAME alpine/k8s image in THIS
# chart. Every one of
# these was initially written wrong from memory and corrected only by reading
# the proven template, so they are pinned rather than trusted:
#   * kyverno cilium-l7-mtls (Enforce) DENIES a Pod template without the
#     policy.cilium.io/enforced label (#3238) — the Deployment would never
#     be admitted at all.
#   * alpine/k8s is Alpine: /bin/bash is not the interpreter to assume.
#   * HOME=/tmp is load-bearing under readOnlyRootFilesystem — kubectl writes
#     its discovery cache under $HOME.
grep -q 'policy.cilium.io/enforced: "true"' "$TMP/sentinel-replica.yaml" \
  || fail "#6114 sentinel Pod template lacks policy.cilium.io/enforced — kyverno cilium-l7-mtls (Enforce) DENIES it at admission (#3238)"
grep -q 'runAsUser: 65534' "$TMP/sentinel-replica.yaml" \
  || fail "#6114 sentinel must run as 65534, the non-root UID of this alpine/k8s image"
awk '/name: HOME/{getline; print; exit}' "$TMP/sentinel-replica.yaml" | grep '/tmp' >/dev/null \
  || fail "#6114 sentinel needs HOME=/tmp — kubectl writes its cache under \$HOME and the rootfs is read-only"
grep -q '"/bin/bash"' "$TMP/sentinel-replica.yaml" \
  && fail "#6114 sentinel invokes /bin/bash, but alpine/k8s is Alpine — use /bin/sh"
# #6079: a single-replica Deployment on the DEFAULT RollingUpdate can never roll
# on a full node — maxSurge 25% ceils to 1 but maxUnavailable 25% floors to 0, so
# the old Pod may never be evicted to make room for the new one. A reconciler
# that cannot be rolled out is stuck on whatever image it first got, which for
# THIS workload means the report silently stops updating.
# (scripts/check-single-replica-rollout.py is the
# repo-wide gate; this pins it at the point of use.)
awk '/^kind: Deployment$/{d=1} d&&/replica-hub-sentinel/{n=1} n&&/type: Recreate/{f=1} END{exit f?0:1}' "$TMP/sentinel-replica.yaml" \
  || fail "#6114/#6079 sentinel Deployment has no strategy.type: Recreate — a single-replica default RollingUpdate can NEVER roll (maxUnavailable floors to 0)"

# 21i — the rendered loop must actually PARSE as POSIX sh. A bashism here is
# invisible to every assertion above (they all match text) and would surface
# only as a CrashLoopBackOff on the replica, which is the failure mode this
# whole file exists to end. `sh` is dash on Debian/Ubuntu runners.
python3 - "$TMP/sentinel-replica.yaml" > "$TMP/sentinel-script.sh" <<'PY'
import sys, yaml
for d in yaml.safe_load_all(open(sys.argv[1])):
    if isinstance(d, dict) and d.get("kind") == "Deployment" \
       and "replica-hub-sentinel" in (d.get("metadata") or {}).get("name", ""):
        print(d["spec"]["template"]["spec"]["containers"][0]["args"][0])
PY
[ -s "$TMP/sentinel-script.sh" ] \
  || fail "#6114 VACUOUS: extracted an EMPTY sentinel script — the shape check below would pass on nothing"
sh -n "$TMP/sentinel-script.sh" \
  || fail "#6114 the sentinel loop is not valid POSIX sh — it would CrashLoopBackOff on the Alpine-based image"

echo "  PASS (sentinel on replica + pre-flip; no delete in Role or script; watch-list names hub AND role Secrets; readiness cannot wedge Helm wait; absent on primary CONTROL; opt-out clean; admission label + UID + HOME + POSIX-sh parse pinned)"
# ── Case 21a: the primary half of a pair with a reflected keycloak database ───
# This render is the input of Cases 21b, 21c, 21j, 21k, 4i and 22a; it keeps its
# historical file name. CTL-810 deleted the region-A dr-failback (ADR-0027 R5:
# the Continuum moves the group), so the primary half renders its named Cluster
# and no failback.
echo "[render] Case 21a: primary half of a pair — the shared-pg Cluster renders, no dr-failback (CTL-810)"
cat > "$TMP/failback.values.yaml" <<'YAML'
instance: { name: shared-pg, namespace: shared-data }
topology:
  mode: active-hot-standby
  side: primary
  instances: 3
  primary: { region: hz-fsn-rtz-prod }
  replica: { region: hz-hel-rtz-prod }
  networkPolicy:
    crossRegionPeerClusters: [hw228-me-east-b]
databases:
  - name: keycloak
    owner: keycloak
    reflect: { secretName: keycloak-database-secret, namespaces: [keycloak] }
YAML
helm template shared-pg . -f "$TMP/failback.values.yaml" --namespace shared-data \
  --api-versions postgresql.cnpg.io/v1 > "$TMP/failback.yaml" 2>&1 || fail "CTL-810 primary-half render errored"
awk '/^---/{k=""} /^kind: /{k=$2} k=="Cluster"&&/^  name: shared-pg$/{f=1} END{exit f?0:1}' "$TMP/failback.yaml" \
  || fail "CTL-810 primary-half render has no Cluster named shared-pg — the absence check below would prove nothing"
if grep -qE 'catalyst\.openova\.io/role: "?dr-failback|^[[:space:]-]*name: shared-pg-dr-failback' "$TMP/failback.yaml"; then
  fail "CTL-810 the primary half still renders a dr-failback — ADR-0027 R5 gives the move to the Continuum"; fi
if grep -q 'NodePort' "$TMP/failback.yaml"; then fail "CTL-810 render leaked a NodePort (ABSOLUTELY FORBIDDEN)"; fi
echo "  PASS (shared-pg Cluster on the primary half; no dr-failback; no NodePort)"

echo "[render] Case 21b: #6149 the reverse-direction -replica-mesh alias exists on BOTH sides"
# Cilium merges global services BY NAME+NAMESPACE. Without a same-named object on
# cluster-A the rejoin stream NXDOMAINs — the
# probe ladder reports that case by name precisely because it is the structural
# way this breaks.
grep -q 'name: shared-pg-replica-mesh' "$TMP/failback.yaml" \
  || fail "#6149 primary side missing the -replica-mesh stub Service (peer host would be NXDOMAIN on cluster-A)"
grep -q 'cnpg.io/cluster: shared-pg-replica' "$TMP/failback.yaml" \
  || fail "#6149 -replica-mesh stub must select the REPLICA Cluster (zero local backends on cluster-A -> traffic crosses the mesh)"
helm template shared-pg . -f "$TMP/failback.values.yaml" --set topology.side=replica \
  --namespace shared-data --api-versions postgresql.cnpg.io/v1 > "$TMP/failback-replica.yaml" 2>&1 || fail "#6149 replica render errored"
grep -q 'name: shared-pg-replica-mesh' "$TMP/failback-replica.yaml" \
  || fail "#6149 replica side must publish -replica-mesh via the replica Cluster's managed.services"
awk '/name: shared-pg-replica-mesh/{found=1} /selectorType: rw/{rw=1} END{exit (found&&rw)?0:1}' "$TMP/failback-replica.yaml" \
  || fail "#6149 -replica-mesh must be selectorType rw (#5473: r matches every instance, so a STANDBY could serve as the failback source)"
# The shared client CA is what lets region-A's own cert authenticate against
# region-B — the precondition of the whole reverse direction.
grep -q 'clientCASecret: shared-pg-ca' "$TMP/failback-replica.yaml" \
  || fail "#6149 replica Cluster must pin clientCASecret to the shared shared-pg-ca, else region-A's rejoin stream is rejected"
echo "  PASS (-replica-mesh published rw on the replica side + stubbed on the primary side; shared client CA pinned)"

echo "[render] Case 21c: #6149 topology.demoted renders the REJOIN shape (replica of region-B)"
helm template shared-pg . -f "$TMP/failback.values.yaml" --set topology.demoted=true \
  --namespace shared-data --api-versions postgresql.cnpg.io/v1 > "$TMP/failback-demoted.yaml" 2>&1 || fail "#6149 demoted render errored"
awk '/^kind: Cluster$/{c=1} c&&/^  name: shared-pg$/{r=1} r&&/^    enabled: /{print; exit}' "$TMP/failback-demoted.yaml" | grep 'enabled: true' >/dev/null \
  || fail "#6149 topology.demoted=true must render replica.enabled: true on the primary Cluster (the region-A rejoin)"
grep -q 'pg_basebackup:' "$TMP/failback-demoted.yaml" \
  || fail "#6149 the demoted shape must bootstrap by pg_basebackup — a TL-N line cannot follow a TL-M source, so the stale timeline has to be discarded"
grep -q 'host: shared-pg-replica-mesh' "$TMP/failback-demoted.yaml" \
  || fail "#6149 the rejoin externalCluster must dial the reverse-direction -replica-mesh alias"
# #5245 hw278: libpq/pgx upgrade sslmode=require to verify-ca semantics the moment
# a root cert is supplied, and region-B's server chain is signed by a CA cluster-A
# does not hold. Pinning one here FATAL-loops the re-clone on x509 for hours.
if awk '/name: shared-pg-replica$/{e=1} e&&/sslRootCert:/{f=1} END{exit f?0:1}' "$TMP/failback-demoted.yaml"; then
  fail "#6149 the rejoin externalCluster must carry NO sslRootCert (#5245 hw278 x509 unknown-authority FATAL-loop)"; fi
# A standby carries no sync fence and can never reconcile CREATE/ALTER ROLE.
if grep -q 'dataDurability: required' "$TMP/failback-demoted.yaml"; then
  fail "#6149 the demoted shape must omit the synchronous block (a standby has no sync standby of its own)"; fi
if grep -qE '^    roles:$' "$TMP/failback-demoted.yaml"; then
  fail "#6149 the demoted shape must omit managed.roles — a read-only standby can never reconcile them"; fi
if grep -q '^kind: Database$' "$TMP/failback-demoted.yaml"; then
  fail "#6149 the demoted shape must omit Database CRs — CREATE DATABASE against a standby can never succeed"; fi
# The mesh aliases stay: the switchback needs those names to keep resolving.
grep -q 'name: shared-pg-mesh-rw' "$TMP/failback-demoted.yaml" \
  || fail "#6149 the demoted shape dropped the -mesh-rw consumer alias"
echo "  PASS (rejoin: replica.enabled + pg_basebackup off -replica-mesh, no sslRootCert, no sync fence, no managed roles, no Database CRs, mesh aliases intact)"

# ── Case 21j: #6753 — the consumer -mesh/-mesh-rw aliases FOLLOW a #6149 promote ─
#
# The #6149 automatic path does NOT switch the pair in place; it PROMOTES the
# SEPARATE `<instance>-replica` Cluster (region B) and DEMOTES the named
# `<instance>` Cluster (region A). The consumer aliases `<instance>-mesh`/
# `-mesh-rw` were hard-bound to `cnpg.io/cluster: <instance>` on BOTH sides
# (cluster.yaml managed.services on the primary side; replica-mesh-service.yaml
# stubs on the replica side), so after a promote the global service had ZERO
# backends mesh-wide AND vanished from region A entirely when the demoted named
# Cluster was deleted for the rejoin re-clone. Live on hw305 (dep b2b00ce4,
# 2026-08-31): shared-pg-b region-A grafana + powerdns-admin CrashLoopBackOff
# (2000+ restarts) on `could not translate host name "shared-pg-b-mesh-rw..."`,
# while region-B's promoted shared-pg-b-replica-1 was writable and reachable via
# the (working, promotion-tracking) reverse alias shared-pg-b-replica-mesh.
#
# The fix makes these two aliases track the promotion exactly as -replica-mesh
# already does: their selector names bp-postgres.consumerAliasCluster —
# `<instance>` in steady state, `<instance>-replica` once failed over — so the
# promoted region contributes REAL backends and the demoted region a zero-backend
# stub that routes cross-mesh to it. STRUCTURAL parse (not a token grep): the
# selector's cnpg.io/cluster value is the whole point.
echo "[render] Case 21j: #6753 consumer -mesh/-mesh-rw follow a #6149 promote (demoted stub -> replica; steady byte-identical)"

# The promoted REPLICA half (region B): the local promoted <instance>-replica.
helm template shared-pg . -f "$TMP/failback.values.yaml" --set topology.side=replica --set topology.promoted=true \
  --namespace shared-data --api-versions postgresql.cnpg.io/v1 > "$TMP/failback-promoted.yaml" 2>&1 || fail "#6753 promoted-replica render errored"

# demoted-primary = $TMP/failback-demoted.yaml (Case 21c), steady-primary =
# $TMP/failback.yaml (Case 21a), steady-replica = $TMP/failback-replica.yaml (Case 21b).
python3 - \
  "$TMP/failback-demoted.yaml" \
  "$TMP/failback-promoted.yaml" \
  "$TMP/failback.yaml" \
  "$TMP/failback-replica.yaml" <<'PY' || { echo "FAIL: #6753 consumer-alias-follows-promotion assertions failed." >&2; exit 1; }
import sys, yaml
demoted, promoted, steady_pri, steady_rep = sys.argv[1:5]

def load(p):
    return [d for d in yaml.safe_load_all(open(p)) if isinstance(d, dict)]

def svc_selector_cluster(docs, name):
    """cnpg.io/cluster on the STANDALONE Service `name` (None if the object is
    absent). Only kind: Service — never a managed.services.additional template
    nested in a Cluster CR."""
    for d in docs:
        if d.get("kind") == "Service" and (d.get("metadata") or {}).get("name") == name:
            return ((d.get("spec") or {}).get("selector") or {}).get("cnpg.io/cluster")
    return None

def standalone_svc_count(docs, name):
    return sum(1 for d in docs
               if d.get("kind") == "Service" and (d.get("metadata") or {}).get("name") == name)

def managed_alias_names(docs):
    """Every managed.services.additional Service name across all Cluster CRs."""
    out = []
    for d in docs:
        if d.get("kind") != "Cluster":
            continue
        add = (((d.get("spec") or {}).get("managed") or {}).get("services") or {}).get("additional") or []
        for a in add:
            nm = (((a or {}).get("serviceTemplate") or {}).get("metadata") or {}).get("name")
            if nm:
                out.append(nm)
    return out

fails = []

# (1) DEMOTED primary: -mesh/-mesh-rw are STANDALONE stubs selecting the promoted
#     replica cluster, and the demoted Cluster CR carries NO managed alias for
#     them (a managed -mesh-rw off the local read-only standby would send writes
#     nowhere and collide with the stub).
dd = load(demoted)
for nm in ("shared-pg-mesh", "shared-pg-mesh-rw"):
    n = standalone_svc_count(dd, nm)
    if n != 1:
        fails.append(f"demoted: expected exactly 1 standalone Service {nm}, got {n}")
    sel = svc_selector_cluster(dd, nm)
    if sel != "shared-pg-replica":
        fails.append(f"demoted: {nm} selector cnpg.io/cluster={sel!r}, expected 'shared-pg-replica' "
                     f"(the promoted region-B cluster — it must NOT stay pinned to the demoted 'shared-pg')")
mgd = managed_alias_names(dd)
for nm in ("shared-pg-mesh", "shared-pg-mesh-rw"):
    if nm in mgd:
        fails.append(f"demoted: {nm} is still a managed.services.additional alias off the demoted Cluster "
                     f"(must be suppressed — it would point consumer writes at the local read-only standby)")

# (2) PROMOTED replica (region B): the stub selects the LOCAL promoted replica
#     cluster's primary → REAL backends, so the global -mesh-rw is actually backed.
pd = load(promoted)
if svc_selector_cluster(pd, "shared-pg-mesh-rw") != "shared-pg-replica":
    fails.append("promoted-replica: -mesh-rw stub does not select 'shared-pg-replica' (the local promoted "
                 "primary) — the global write alias would have ZERO backends mesh-wide")
if svc_selector_cluster(pd, "shared-pg-mesh") != "shared-pg-replica":
    fails.append("promoted-replica: -mesh read stub does not select 'shared-pg-replica'")

# (3) REGRESSION LOCK — steady state is byte-identical (selects the named cluster).
sr = load(steady_rep)
if svc_selector_cluster(sr, "shared-pg-mesh-rw") != "shared-pg":
    fails.append("steady replica (promoted absent): -mesh-rw stub selector drifted off 'shared-pg' — "
                 "the non-failed-over render MUST be byte-identical to pre-0.2.25")
sp = load(steady_pri)
# steady primary: the demoted stub must NOT render; the alias is managed (real
# local backends off the named primary), not a standalone stub.
if standalone_svc_count(sp, "shared-pg-mesh-rw") != 0:
    fails.append("steady primary (demoted absent): a STANDALONE shared-pg-mesh-rw stub rendered — the "
                 "primary-demoted stub must fire ONLY when topology.demoted is set")
if "shared-pg-mesh-rw" not in managed_alias_names(sp):
    fails.append("steady primary: the CNPG-managed -mesh-rw alias (real local backends) disappeared")

if fails:
    for f in fails:
        sys.stderr.write("  FAIL #6753: " + f + "\n")
    sys.exit(1)
print("  PASS (demoted primary -> stub selects shared-pg-replica, managed alias suppressed; "
      "promoted replica -> real local backends; steady primary+replica byte-identical)")
PY

# ── Case 21k: #6874 D3 — the consumer hub host FOLLOWS the write alias, in every shape that renders it ─
#
# role-secrets.yaml rendered the hub Secrets' `host`/`uri` as the region-LOCAL
# `<instance>-rw` unless bp-postgres.activeHotStandby (the LATE crossRegion
# flip) was true — while the ClusterMesh-global `<instance>-mesh-rw` write alias
# has rendered on the DECOUPLED meshGlobalServices signal since #4460. hw307
# (2026-09-07 07:26-07:55Z): after the dr-failback actor demoted region A, the
# local `shared-pg-rw` was a read-only standby and region-A consumers holding
# that host logged `cannot execute ... in a read-only transaction` (gitea 45/5min,
# keycloak 28/5min) until a manual switchback. The global write alias never
# changes name and always follows the writable side (CNPG-managed on the steady
# primary, the primary-demoted stub after a demotion), so the hub host names it
# whenever THIS render publishes it: activeHotStandby OR meshGlobalServices.
#
# STRUCTURAL parse + a vacuity control per shape: the host must equal the expected
# name AND the expected name must be an object THIS render emits (a standalone
# Service or a managed.services.additional alias) — the plain singleton is the
# one shape whose `-rw` is CNPG-auto-created, so there the control is the named
# Cluster CR plus the ABSENCE of any `-mesh-rw` object.
echo "[render] Case 21k: #6874 D3 consumer hub host names the -mesh-rw write alias in every multi-region shape (pre-flip / slot / demoted / ahs); plain singleton keeps -rw"
# The slot shape (mode=singleton + crossRegion=true, Case 4c values) DEMOTED —
# region A after a #6149 promote, the exact hw307 state.
helm template shared-pg . -f "$TMP/xr.values.yaml" --set topology.demoted=true \
  --namespace shared-data --api-versions postgresql.cnpg.io/v1 > "$TMP/xr-demoted.yaml" 2>&1 || fail "#6874 D3 slot-shape demoted render errored"
# meshGlobalServices opt-out (clusterMesh.enabled=false) on the pre-flip shape:
# NO alias renders, so the host must fall back to `-rw` — the host may never
# name a Service the render does not emit.
helm template shared-pg . -f "$TMP/preflip.values.yaml" --set topology.clusterMesh.enabled=false \
  --namespace shared-data --api-versions postgresql.cnpg.io/v1 > "$TMP/preflip-nomesh.yaml" 2>&1 || fail "#6874 D3 pre-flip no-mesh render errored"
python3 - \
  "plain-singleton|$TMP/shared.yaml|shared-pg-rw" \
  "preflip-nomesh|$TMP/preflip-nomesh.yaml|shared-pg-rw" \
  "preflip-primary|$TMP/preflip-primary.yaml|shared-pg-mesh-rw" \
  "slot-crossRegion|$TMP/xr.yaml|shared-pg-mesh-rw" \
  "slot-demoted|$TMP/xr-demoted.yaml|shared-pg-mesh-rw" \
  "ahs-primary|$TMP/ahs.yaml|shared-pg-mesh-rw" \
  "ahs-demoted|$TMP/failback-demoted.yaml|shared-pg-mesh-rw" <<'PY' || { echo "FAIL: #6874 D3 consumer-host-follows-write-alias assertions failed." >&2; exit 1; }
import sys, yaml
NS = "shared-data"

def load(p):
    return [d for d in yaml.safe_load_all(open(p)) if isinstance(d, dict)]

def hub_secrets(docs):
    return [d for d in docs if d.get("kind") == "ExternalSecret"
            and "catalyst.openova.io/binding-secret" in ((((d.get("spec") or {}).get("target") or {}).get("template") or {}).get("metadata") or {}).get("labels", {})]

def rendered_names(docs):
    """Every Service name this render emits: standalone kind: Service objects
    PLUS managed.services.additional serviceTemplate names on Cluster CRs."""
    out = set()
    for d in docs:
        if d.get("kind") == "Service":
            out.add((d.get("metadata") or {}).get("name"))
        if d.get("kind") == "Cluster":
            add = (((d.get("spec") or {}).get("managed") or {}).get("services") or {}).get("additional") or []
            for a in add:
                nm = (((a or {}).get("serviceTemplate") or {}).get("metadata") or {}).get("name")
                if nm:
                    out.add(nm)
    return out

def cluster_names(docs):
    return {(d.get("metadata") or {}).get("name") for d in docs if d.get("kind") == "Cluster"}

fails = []
for spec in sys.argv[1:]:
    label, path, expected = spec.split("|")
    docs = load(path)
    hubs = hub_secrets(docs)
    if not hubs:
        fails.append(f"{label}: VACUOUS — no hub Secret (binding-secret label) in the render; the host assertion would pass on nothing")
        continue
    fqdn = f"{expected}.{NS}.svc.cluster.local"
    other = "shared-pg-rw." if expected.endswith("-mesh-rw") else "shared-pg-mesh-rw."
    for s in hubs:
        nm = (s.get("metadata") or {}).get("name")
        sd = (((s.get("spec") or {}).get("target") or {}).get("template") or {}).get("data") or {}
        if sd.get("host") != fqdn:
            fails.append(f"{label}: hub Secret {nm} host={sd.get('host')!r}, expected {fqdn!r}")
        if f"@{fqdn}:5432/" not in (sd.get("uri") or ""):
            fails.append(f"{label}: hub Secret {nm} uri does not dial {fqdn}: {sd.get('uri')!r}")
        # No key of the contract (hostKeys / hostPortKeys / extraData / uri) may
        # smuggle the OTHER host in — the contract is assembled once ($data).
        leak = [k for k, v in sd.items() if isinstance(v, str) and other in v]
        if leak:
            fails.append(f"{label}: hub Secret {nm} keys {leak} still carry a '{other}' host")
    names = rendered_names(docs)
    if expected.endswith("-mesh-rw"):
        # CONTROL: the alias the host names is emitted by THIS render.
        if expected not in names:
            fails.append(f"{label}: host names {expected} but the render emits no such Service/managed alias — "
                         f"a consumer would NXDOMAIN (rendered: {sorted(n for n in names if n)})")
    else:
        # CONTROL: `-rw` is CNPG-auto-created off the named Cluster; the render
        # must carry that Cluster and must NOT emit any -mesh-rw object (else the
        # host should have named it).
        if "shared-pg" not in cluster_names(docs):
            fails.append(f"{label}: expected the named Cluster shared-pg (CNPG creates shared-pg-rw off it)")
        if "shared-pg-mesh-rw" in names:
            fails.append(f"{label}: render emits shared-pg-mesh-rw yet the hub host stayed on -rw (the alias exists — the host must follow it)")
        if expected in names:
            fails.append(f"{label}: render emits a standalone {expected} Service — that name is CNPG-reserved")

# The demoted slot shape: the alias the host names must be the STANDALONE stub
# selecting the promoted replica (primary-demoted-mesh-service.yaml), never a
# managed alias off the demoted read-only Cluster — that is the read-only-
# transaction trap by another name.
dd = load(sys.argv[5].split("|")[1])
stub = [d for d in dd if d.get("kind") == "Service" and (d.get("metadata") or {}).get("name") == "shared-pg-mesh-rw"]
if len(stub) != 1:
    fails.append(f"slot-demoted: expected exactly 1 standalone shared-pg-mesh-rw stub, got {len(stub)}")
elif (((stub[0].get("spec") or {}).get("selector") or {}).get("cnpg.io/cluster")) != "shared-pg-replica":
    fails.append("slot-demoted: the shared-pg-mesh-rw stub does not select the promoted shared-pg-replica")

if fails:
    for f in fails:
        sys.stderr.write("  FAIL #6874 D3: " + f + "\n")
    sys.exit(1)
print("  PASS (pre-flip / slot / slot-demoted / ahs / ahs-demoted hubs -> shared-pg-mesh-rw, each name emitted by its own render; "
      "plain singleton + mesh opt-out -> shared-pg-rw with no -mesh-rw object; demoted stub selects shared-pg-replica)")
PY

# ── Case 4i: #6796 — the PRE-FLIP secondary stub must select ZERO local Pods ──────
#
# Case 4d pins that the pre-flip secondary renders the -mesh/-mesh-rw STUBS and
# not the managed aliases. It never asked whether the stub's selector can be
# satisfied by a Pod that exists on that same cluster — and it can: the selector
# (`cnpg.io/cluster: <instance>` + `cnpg.io/instanceRole: primary`) is CNPG's own
# `-rw` selector, and the #4460 placeholder singleton `<instance>` Cluster that
# cluster.yaml renders on the secondary in this exact window has a primary Pod
# carrying exactly those labels. Measured live on hw307 (dep 9a1f230f, 2026-09-02):
# region-B `shared-pg-mesh-rw` endpoints = 10.43.6.197 (the local placeholder
# shared-pg-1), `affinity: local` preferred it, and keycloak-0 CrashLooped on
# `FATAL: password authentication failed for user "keycloak"` — the placeholder's
# roles were reconciled off Secrets #5224 never mints there. The guard tested a
# surface that cannot fail.
#
# Contract: in the pre-flip window (bp-postgres.preFlipSecondary) the stub's
# selector must NOT be satisfiable by the placeholder primary's Pod label set.
# Structural check with a CONTROL that shares the suspect property: the same
# checker applied to the #6753 PROMOTED replica render (where the stub MUST
# select the local promoted primary) has to report a match, or the "no match"
# verdict above proves nothing. Renders reused: preflip-secondary/-primary (4d),
# ahs-replica (4b, post-flip steady), failback-promoted (21j).
echo "[render] Case 4i: #6796 pre-flip SECONDARY -mesh/-mesh-rw stubs select ZERO local Pods (placeholder primary label set must NOT satisfy the selector; promoted render as control)"
python3 - \
  "$TMP/preflip-secondary.yaml" \
  "$TMP/preflip-primary.yaml" \
  "$TMP/ahs-replica.yaml" \
  "$TMP/failback-promoted.yaml" <<'PY' || { echo "FAIL: #6796 pre-flip stub selector assertions failed." >&2; exit 1; }
import sys, yaml
preflip_sec, preflip_pri, steady_rep, promoted = sys.argv[1:5]
TERM = "catalyst.openova.io/mesh-backends"

def load(p):
    return [d for d in yaml.safe_load_all(open(p)) if isinstance(d, dict)]

def svc(docs, name):
    for d in docs:
        if d.get("kind") == "Service" and (d.get("metadata") or {}).get("name") == name:
            return d
    return None

def selector(s):
    return ((s or {}).get("spec") or {}).get("selector") or {}

def cnpg_primary_pod_labels(cluster):
    """The label set CNPG (1.29, live on hw307) stamps on a Cluster's PRIMARY
    instance Pod — what a Service selector on that cluster is evaluated against."""
    return {"cnpg.io/cluster": cluster, "cnpg.io/instanceRole": "primary",
            "cnpg.io/podRole": "instance", "cnpg.io/instanceName": cluster + "-1"}

def matches(sel, labels):
    return bool(sel) and all(labels.get(k) == v for k, v in sel.items())

fails = []

# (0) The pre-flip secondary renders no Cluster (SOV-649). (1) still judges the
#     selectors against the Pod labels of a placeholder an older chart left.
sd = load(preflip_sec)
names = [d["metadata"]["name"] for d in sd if d.get("kind") == "Cluster"]
if names:
    fails.append(f"expected no Cluster on the pre-flip secondary, got {names}")

# (1) THE FIX — neither stub selector is satisfiable by the placeholder primary Pod.
for nm in ("shared-pg-mesh", "shared-pg-mesh-rw"):
    s = svc(sd, nm)
    if s is None:
        fails.append(f"pre-flip secondary: Service {nm} absent"); continue
    sel = selector(s)
    if not sel:
        fails.append(f"pre-flip secondary: {nm} has NO selector — the proven idiom is a selector that matches zero Pods, not a selector-less Service")
    if matches(sel, cnpg_primary_pod_labels("shared-pg")):
        fails.append(f"pre-flip secondary: {nm} selector {sel} MATCHES the local placeholder primary Pod — a local backend shadows region A (hw307 keycloak 28P01)")
    if sel.get("cnpg.io/cluster") != "shared-pg":
        fails.append(f"pre-flip secondary: {nm} selector cnpg.io/cluster={sel.get('cnpg.io/cluster')!r}, expected 'shared-pg' (the term is ADDED, the #6753 alias cluster is unchanged)")
    ann = (s.get("metadata") or {}).get("annotations") or {}
    if ann.get("service.cilium.io/global") != "true" or ann.get("service.cilium.io/affinity") != "local":
        fails.append(f"pre-flip secondary: {nm} lost its ClusterMesh global/affinity annotations: {ann}")
rw = selector(svc(sd, "shared-pg-mesh-rw"))
if rw.get("cnpg.io/instanceRole") != "primary":
    fails.append("pre-flip secondary: -mesh-rw stub dropped the primary-role selector term (Case 4d/#3629 contract)")

# (2) CONTROL — the checker must be able to say MATCH: the #6753 promoted replica's
#     stub selects the LOCAL promoted `shared-pg-replica` primary (real backends).
pd = load(promoted)
psel = selector(svc(pd, "shared-pg-mesh-rw"))
if not matches(psel, cnpg_primary_pod_labels("shared-pg-replica")):
    fails.append(f"CONTROL FAILED: promoted replica -mesh-rw selector {psel} does not match the promoted shared-pg-replica primary Pod — either #6753 regressed or the checker is blind (then assertion (1) proves nothing)")
if TERM in psel or TERM in selector(svc(pd, "shared-pg-mesh")):
    fails.append("promoted replica: the pre-flip-only term leaked into the post-flip promoted render (would empty the REAL local backends #6753 restored)")

# (3) REGRESSION LOCKS — byte-identical outside the window.
sr = load(steady_rep)
for nm in ("shared-pg-mesh", "shared-pg-mesh-rw"):
    sel = selector(svc(sr, nm))
    if TERM in sel:
        fails.append(f"post-flip steady replica: {nm} carries the pre-flip-only term — the post-flip render must be byte-identical to 0.2.25")
    if sel.get("cnpg.io/cluster") != "shared-pg":
        fails.append(f"post-flip steady replica: {nm} selector drifted off 'shared-pg' ({sel})")
pp = load(preflip_pri)
for d in pp:
    if d.get("kind") == "Service" and TERM in selector(d):
        fails.append(f"pre-flip PRIMARY: Service {d['metadata']['name']} carries the secondary-only term")
if any(d.get("kind") == "Service" and (d.get("metadata") or {}).get("name") == "shared-pg-mesh-rw" for d in pp):
    fails.append("pre-flip PRIMARY: a STANDALONE shared-pg-mesh-rw stub rendered — on the primary the alias is CNPG-managed with real local backends")

if fails:
    for f in fails:
        sys.stderr.write("  FAIL #6796: " + f + "\n")
    sys.exit(1)
print("  PASS (pre-flip secondary stubs unsatisfiable by the placeholder primary Pod; promoted control MATCHES; primary + post-flip steady byte-identical)")
PY

# ── Case 20e: #6874 — the -mesh-any alias in every multi-region shape ─────────
# 0.2.28 added the all-instances alias `<instance>-mesh-any` (cnpg.io/cluster
# only, NO role term). CTL-810 deleted the region-B promoter that probed it
# (ADR-0027 R5); the alias template stays, so its shape stays held here: it
# renders wherever `-mesh` renders, with the cluster-only selector and the
# ClusterMesh global annotation; the pre-flip secondary adds the #6796
# remote-only term; a singleton renders nothing. CONTROL: the same checker sees
# the role term on `-mesh-rw`, so "no role term" is a real verdict.
echo "[render] Case 20e: #6874 -mesh-any alias in every multi-region shape (cluster-only selector, global, 5432); singleton clean"
python3 - \
  "$TMP/drpair-replica.yaml" "$TMP/ahs.yaml" "$TMP/ahs-replica.yaml" \
  "$TMP/failback-demoted.yaml" "$TMP/failback-promoted.yaml" \
  "$TMP/preflip-primary.yaml" "$TMP/preflip-secondary.yaml" "$TMP/shared.yaml" <<'PY' || fail "#6874 -mesh-any structural assertions failed"
import sys, yaml
replica_pair, ahs_pri, ahs_rep, demoted, promoted, preflip_pri, preflip_sec, singleton = sys.argv[1:9]
TERM = "catalyst.openova.io/mesh-backends"
NAME = "shared-pg-mesh-any"
def load(p): return [d for d in yaml.safe_load_all(open(p)) if isinstance(d, dict)]
def svc(docs, name):
    for d in docs:
        if d.get("kind") == "Service" and (d.get("metadata") or {}).get("name") == name:
            return d
def sel(s): return ((s or {}).get("spec") or {}).get("selector") or {}
fails = []
shapes = {"replica half (side=secondary, peers)": (replica_pair, False), "ahs primary": (ahs_pri, False),
          "ahs replica": (ahs_rep, False), "demoted primary": (demoted, False),
          "promoted replica": (promoted, False), "pre-flip primary": (preflip_pri, False),
          "pre-flip secondary": (preflip_sec, True)}
for label, (path, want_term) in shapes.items():
    docs = load(path)
    s = svc(docs, NAME)
    if s is None:
        fails.append(f"{label}: Service {NAME} ABSENT — the alias template the chart ships did not render in a multi-region shape"); continue
    if [d for d in docs if d.get("kind") == "Service" and (d.get("metadata") or {}).get("name") == NAME] != [s]:
        fails.append(f"{label}: {NAME} rendered more than once")
    sl = sel(s)
    if sl.get("cnpg.io/cluster") != "shared-pg":
        fails.append(f"{label}: {NAME} selector cnpg.io/cluster={sl.get('cnpg.io/cluster')!r}, expected 'shared-pg' — it answers for region A and must NOT follow consumerAliasCluster")
    if "cnpg.io/instanceRole" in sl or "cnpg.io/podRole" in sl:
        fails.append(f"{label}: {NAME} selector {sl} carries a role term — a role-scoped alias goes dark with no elected primary")
    if (TERM in sl) != want_term:
        fails.append(f"{label}: {NAME} remote-only term present={TERM in sl}, expected {want_term}")
    expected_keys = {"cnpg.io/cluster"} | ({TERM} if want_term else set())
    if set(sl) != expected_keys:
        fails.append(f"{label}: {NAME} selector keys {sorted(sl)} != {sorted(expected_keys)} (cluster-only selector)")
    ann = (s.get("metadata") or {}).get("annotations") or {}
    if ann.get("service.cilium.io/global") != "true" or ann.get("service.cilium.io/affinity") != "local":
        fails.append(f"{label}: {NAME} missing the ClusterMesh global/affinity annotations: {ann}")
    ports = ((s.get("spec") or {}).get("ports") or [])
    if [(p.get("port"), p.get("targetPort")) for p in ports] != [(5432, 5432)]:
        fails.append(f"{label}: {NAME} ports {ports} != a single 5432/5432")
    if (s.get("spec") or {}).get("type") not in (None, "ClusterIP"):
        fails.append(f"{label}: {NAME} must be ClusterIP, got {s['spec'].get('type')}")
    lbl = (s.get("metadata") or {}).get("labels") or {}
    if lbl.get("catalyst.openova.io/cnpg-pair") != "shared-pg":
        fails.append(f"{label}: {NAME} missing the cnpg-pair label")
# CONTROL — the checker can SEE a role term: the replica-side -mesh-rw stub has one.
if sel(svc(load(replica_pair), "shared-pg-mesh-rw")).get("cnpg.io/instanceRole") != "primary":
    fails.append("CONTROL FAILED: -mesh-rw stub has no instanceRole=primary term — the 'no role term' verdict above proves nothing")
# NEGATIVE — a singleton renders no alias at all.
if svc(load(singleton), NAME) is not None:
    fails.append("singleton render leaked the -mesh-any alias (multi-region meshGlobalServices only)")
# The alias must be a STANDALONE Service, never a managed.services.additional entry
# (its selector is static; only the rw aliases need CNPG to follow the primary).
for label, (path, _) in shapes.items():
    txt = open(path).read()
    if f"name: {NAME}\n" in txt and "selectorType" in txt:
        idx = txt.find(f"name: {NAME}\n")
        block = txt[max(0, idx-400):idx]
        if "serviceTemplate:" in block:
            fails.append(f"{label}: {NAME} is declared under managed.services.additional — must be standalone")
if fails:
    for f in fails: sys.stderr.write("  FAIL #6874: " + f + "\n")
    sys.exit(1)
print("  PASS (-mesh-any renders in all 7 multi-region shapes: cluster-only selector, global+affinity, 5432; pre-flip secondary carries remote-only; singleton clean; control sees the role term on -mesh-rw)")
PY

# ── Case 22a: a PROMOTION must never re-key the bootstrap owner (hw307 2026-09-13) ──
#
# CNPG treats `pg_basebackup.database/owner` as an application-database
# declaration that is dormant while the Cluster is a replica and ACTIVE the
# moment it is promoted (ShouldPgBaseBackupCreateApplicationDatabase, v1.29.0).
# With no `secret` named, the operator mints `<replica>-app` with a random
# password on the promotion tick and the instance manager ALTERs the owner to
# it. On hw307 that re-keyed harbor / grafana / org for 52 days while every
# consumer held the canonical hub Secret. The fix is ONE credential name for
# the owner across both halves and every bootstrap shape: the replica follower
# and the #6149 demoted rejoin shape name the PRIMARY's application Secret —
# the same object cluster.yaml's initdb.secret and managed.roles[] name. Absent
# on the replica side (#5224; without a peer region) it is a NotFound no-op, so
# the WAL-streamed hash survives; present on the primary side, and since SEC-231
# on a replica side with a peer (written from the primary's pushed value), it
# is the canonical value.
#
# Asserted on the PARSED objects (a grep for `secret:` would also match the
# externalClusters TLS refs). Vacuity guards first.
echo "[render] Case 22a: promotion never re-keys the owner — replica + demoted pg_basebackup name the PRIMARY's app Secret (== initdb.secret == managed.roles passwordSecret)"
helm template shared-pg . -f "$TMP/ahs.values.yaml" --namespace shared-data \
  --set topology.side=secondary --set topology.promoted=true \
  --api-versions postgresql.cnpg.io/v1 > "$TMP/ahs-replica-promoted.yaml" 2>&1 || fail "Case 22a promoted replica render errored"
cat > "$TMP/nobind-replica.values.yaml" <<'YAML'
instance: { name: shared-pg }
topology:
  mode: active-hot-standby
  side: secondary
  primary: { region: hz-fsn-rtz-prod }
  replica: { region: hz-hel-rtz-prod }
  replication: { mode: sync }
databases: []
YAML
helm template shared-pg . -f "$TMP/nobind-replica.values.yaml" --namespace shared-data \
  --api-versions postgresql.cnpg.io/v1 > "$TMP/ahs-replica-nobind.yaml" 2>&1 || fail "Case 22a no-binding replica render errored"
python3 - "$TMP/ahs.yaml" "$TMP/ahs-replica.yaml" "$TMP/ahs-replica-promoted.yaml" "$TMP/failback-demoted.yaml" "$TMP/ahs-replica-nobind.yaml" "$TMP/failback.yaml" <<'PYEOF' || { echo "FAIL: Case 22a owner re-key assertions failed." >&2; exit 1; }
import sys, yaml
def docs(p): return [d for d in yaml.safe_load_all(open(p)) if isinstance(d, dict)]
def cluster(p, name):
    cs=[d for d in docs(p) if d.get('kind')=='Cluster' and d['metadata']['name']==name]
    assert len(cs)==1, f"{p}: expected exactly one Cluster {name}, got {len(cs)} (vacuity guard)"
    return cs[0]
primary, replica, promoted, demoted, nobind, steady_fb = sys.argv[1:7]

# The primary half's single credential name (#5504 already pins initdb == roles).
p = cluster(primary, 'shared-pg')
initdb = p['spec']['bootstrap']['initdb']
assert initdb.get('owner')=='harbor', "vacuity: primary initdb owner must be harbor"
canon = initdb['secret']['name']
roles = {r['name']: r['passwordSecret']['name'] for r in p['spec']['managed']['roles']}
assert roles.get('harbor')==canon, f"#5504 control: managed.roles harbor -> {roles.get('harbor')} != initdb.secret {canon}"
assert canon=='shared-pg-harbor', f"expected the canonical role Secret shared-pg-harbor, got {canon}"

# (1) replica follower: pg_basebackup names THE SAME Secret.
r = cluster(replica, 'shared-pg-replica')
pb = r['spec']['bootstrap']['pg_basebackup']
assert pb.get('owner')=='harbor' and pb.get('database')=='registry', "vacuity: replica pg_basebackup owner/database must render"
assert r['spec']['replica']['enabled'] is True, "vacuity: the steady replica must be replica.enabled=true"
assert pb.get('secret',{}).get('name')==canon, \
    f"replica pg_basebackup.secret must name the primary's app Secret {canon}, got {pb.get('secret')} — without it CNPG mints shared-pg-replica-app on promotion and re-keys harbor (hw307 52-day outage)"

# (2) the promoted shape keeps it (the exact tick the operator would otherwise mint).
pr = cluster(promoted, 'shared-pg-replica')
assert pr['spec']['replica']['enabled'] is False, "vacuity: promoted render must flip replica.enabled=false"
assert pr['spec']['bootstrap']['pg_basebackup'].get('secret',{}).get('name')==canon, \
    "promoted replica must still name the primary's app Secret"

# (3) the #6149 demoted rejoin shape on the primary side names it too — the
#     SAME Secret that fixture's steady primary render (Case 21a, owner
#     keycloak) names in initdb.secret, so demote → switchback never changes
#     the owner's credential object.
sfb = cluster(steady_fb, 'shared-pg')
canon_fb = sfb['spec']['bootstrap']['initdb']['secret']['name']
assert canon_fb=='shared-pg-keycloak', f"vacuity: the failback fixture's steady initdb.secret should be shared-pg-keycloak, got {canon_fb}"
d = cluster(demoted, 'shared-pg')
assert d['spec']['replica']['enabled'] is True and 'pg_basebackup' in d['spec']['bootstrap'], "vacuity: demoted shape must be the pg_basebackup rejoin"
assert d['spec']['bootstrap']['pg_basebackup'].get('secret',{}).get('name')==canon_fb, \
    f"demoted rejoin pg_basebackup.secret must name the canonical role Secret {canon_fb}, got {d['spec']['bootstrap']['pg_basebackup'].get('secret')}"

# (4) no bindings: the neutral `app` owner is keyed from CNPG's own primary
#     default `<instance>-app`, never `<instance>-replica-app`.
n = cluster(nobind, 'shared-pg-replica')
npb = n['spec']['bootstrap']['pg_basebackup']
assert npb.get('owner')=='app', "vacuity: no-binding replica owner must default to app"
assert npb.get('secret',{}).get('name')=='shared-pg-app', f"no-binding replica must name shared-pg-app, got {npb.get('secret')}"

# (5) the replica side still MINTS nothing (#5224) — the name is a reference,
#     not a second credential.
for p_ in (replica, promoted):
    assert not [x for x in docs(p_) if x.get('kind') in ('Secret', 'ExternalSecret', 'PushSecret', 'Password')], \
        f"{p_}: the replica side must not mint a role Secret (#5224)"
print("  PASS (replica / promoted / demoted / no-binding pg_basebackup.secret == %s == initdb.secret == managed.roles passwordSecret; replica side mints nothing)" % canon)
PYEOF

# ── Case 22b: the REPLICA-side NetworkPolicy admits local consumers on 5432 (hw307 2026-09-13) ──
#
# `-allow-replication-to-replica` selects every replica-CR Pod and default-
# denies what it does not list. After a #6149 promotion the ClusterMesh-global
# `-mesh-rw` alias re-homes onto the promoted replica (#6753, real LOCAL
# backends), so region-B's own consumers dial it in-region — and were DROPPED:
# region-B keycloak `Trying to connect to PostgreSQL server shared-pg-mesh-rw
# ... timeout` while region-A consumers (peer-identity CNP) reached the same
# Pods. The replica side must carry the SAME :5432 rule of the bound consumers
# the primary side carries (#3577, SEC-621), unconditionally — a standby has to be
# consumer-reachable the instant it is promoted, not one helm render later.
echo "[render] Case 22b: replica-side NetworkPolicy admits the bound LOCAL consumers (:5432) — same rule as the primary side"
python3 - "$TMP/ahs.yaml" "$TMP/ahs-replica.yaml" "$TMP/ahs-replica-promoted.yaml" <<'PYEOF' || { echo "FAIL: Case 22b replica consumer-ingress assertions failed." >&2; exit 1; }
import sys, yaml
def docs(p): return [d for d in yaml.safe_load_all(open(p)) if isinstance(d, dict)]
def netpol(p, name):
    ps=[d for d in docs(p) if d.get('kind')=='NetworkPolicy' and d['metadata']['name']==name]
    assert len(ps)==1, f"{p}: expected exactly one NetworkPolicy {name}, got {len(ps)} (vacuity guard)"
    return ps[0]
def consumer_rules(np):
    out=[]
    for rule in np['spec'].get('ingress') or []:
        froms=rule.get('from') or []
        ports=[(pp.get('port'), pp.get('protocol','TCP')) for pp in rule.get('ports') or []]
        if {'namespaceSelector': {'matchExpressions': [{'key': 'kubernetes.io/metadata.name', 'operator': 'In', 'values': ['harbor']}]}} in froms and {'namespaceSelector': {}} not in froms and (5432,'TCP') in ports:
            out.append(rule)
    return out
primary, replica, promoted = sys.argv[1:4]
# control: the primary side's #3577 rule
pn = netpol(primary, 'shared-pg-allow-replication-to-primary')
assert consumer_rules(pn), "control: primary netpol must carry the :5432 rule of the bound consumers (#3577)"
for p_ in (replica, promoted):
    rn = netpol(p_, 'shared-pg-allow-replication-to-replica')
    assert rn['spec']['podSelector']['matchLabels'].get('cnpg.io/cluster')=='shared-pg-replica', "vacuity: replica netpol must select the replica Cluster's Pods"
    assert 'Ingress' in rn['spec'].get('policyTypes', []), "vacuity: replica netpol must be an Ingress policy (it default-denies)"
    rules=consumer_rules(rn)
    assert len(rules)==1, f"{p_}: replica netpol must carry exactly one :5432 rule of the bound consumers, got {len(rules)} — region-B consumers are dropped by the promoted primary without it (hw307)"
    # the rule is a plain ingress allow, scoped to the one port
    assert len(rules[0]['ports'])==1, "the consumer rule must open ONE port (5432) only"
print("  PASS (replica netpol admits the bound consumers on :5432 in the steady AND promoted shapes; primary control holds)")
PYEOF

# ── Case 23: 0.2.33 ADR-0015 D8 — the openova.topology contract ──────────────
#
# Slots 16a/16c/16d merge the region file's carrier ConfigMap through
# valuesFrom, so the contract arrives ALONGSIDE the slot's legacy values
# (side, crossRegion, demoted). Per (self, primary) assert:
#   - self picks the pinned member — `shared-pg` in topology.primary.region,
#     `shared-pg-replica` in topology.replica.region — names never change;
#   - CNPG distributed topology on BOTH halves (replica.{self,primary,source},
#     both members in externalClusters), promotionToken only on the member
#     being promoted, the sync fence / managed roles / managed write aliases
#     only on the writer;
#   - without the mark peerStandby the fence is the one from before the rule:
#     only a Continuum that can take the mark back sets it;
#   - with it the fence names the OTHER region's member first and leaves exactly
#     one more name to CNPG, a local instance, and both must confirm: a confirmed
#     write survives the loss of either region and of the primary's node. One
#     instance per region: the other member alone, and no fence without the mark;
#     two instances, numSync 2 and mode=async declare no rule and ignore the mark;
#     without the contract, and on one region, the render keeps its shape;
#   - the consumer aliases `shared-pg-mesh` / `-mesh-rw` follow the primary:
#     the non-writer region publishes a zero-local-backend stub selecting the
#     writer's member, so consumer writes and DNS move with the render;
#   - openova.io/topology-primary carries what Helm applied;
#   - no dr-promoter / dr-failback actor, no chart Continuum, and the legacy
#     demoted seam cannot reshape it;
#   - without the member pins (a per-Org instance) the contract changes nothing.
echo "[render] Case 23: openova.topology contract — Git-delivered per-region topology (ADR-0015 D8)"
A23=hw-me-east-215-a-rtz-prod
B23=hw-me-east-215-b-rtz-prod
cat > "$TMP/c23-slot.yaml" <<YAML
enabled: true
bootstrapOwned:
  enabled: true
  helmRelease: {name: bp-postgres-shared, namespace: flux-system}
instance: {name: shared-pg, namespace: shared-data, storageSize: 10Gi}
topology:
  mode: singleton
  crossRegion: true
  side: primary
  instances: 1
  demoted: true
  primary: {region: $A23}
  replica: {region: $B23}
  networkPolicy: {sharedConsumers: true, crossRegionPeerClusters: [peer-mesh]}
databases:
  - {name: registry, owner: harbor, consumer: {blueprint: bp-harbor, mode: shared}}
  - {name: gitea, owner: gitea, consumer: {blueprint: bp-gitea, mode: shared}}
YAML
render23() { # $1=out $2=self $3=primary [$4=token] [$5=one more --set]
  local out="$1" self="$2" prim="$3" tok="${4:-}" peer="$A23"
  [ "$self" = "$A23" ] && peer="$B23"
  local extra=()
  [ -n "$tok" ] && extra=(--set "database.topology.promotionToken=$tok")
  [ -n "${5:-}" ] && extra+=(--set "$5")
  helm template shared-pg . --namespace shared-data -f "$TMP/c23-slot.yaml" \
    --api-versions postgresql.cnpg.io/v1 --api-versions dr.openova.io/v1 --api-versions apps.openova.io/v1 \
    --set openova.topology.mode=active-hot-standby --set "openova.topology.self=$self" \
    --set "openova.topology.primary=$prim" --set "openova.topology.peers={$peer}" "${extra[@]}" \
    > "$TMP/$out.yaml" 2> "$TMP/$out.err" || { echo "FAIL: Case 23 render $out errored:" >&2; cat "$TMP/$out.err" >&2; exit 1; }
}
render23 c23-a-primary  "$A23" "$A23"
render23 c23-b-standby  "$B23" "$A23"
render23 c23-a-demoting "$A23" "$B23"
render23 c23-b-promote  "$B23" "$B23" TOK-A
render23 c23-a-back     "$A23" "$A23" TOK-B
PS23=database.topology.peerStandby=true
render23 c23-a-pinned   "$A23" "$A23" "" "$PS23"
render23 c23-b-pinned   "$B23" "$B23" "" "$PS23"
render23 c23-b-notprim  "$B23" "$A23" "" "$PS23"
# A promotion delivers the demotion token and the mark in one commit.
render23 c23-a-tokpin   "$A23" "$A23" TOK-B "$PS23"
render23 c23-b-tokpin   "$B23" "$B23" TOK-A "$PS23"
render23 c23-a-unpinned "$A23" "$A23" "" database.topology.peerStandby=false
render23 c23-a-one      "$A23" "$A23" "" topology.haInstances=1
render23 c23-b-one      "$B23" "$B23" "" topology.haInstances=1
render23 c23-a-onepin   "$A23" "$A23" "" "$PS23,topology.haInstances=1"
render23 c23-b-onepin   "$B23" "$B23" "" "$PS23,topology.haInstances=1"
# The shapes that declare no rule: with the mark they render as without it.
for shape in "async topology.replication.mode=async" "pairof2 topology.haInstances=2" "two topology.replication.sync.numSync=2"; do
  render23 "c23-a-${shape%% *}"     "$A23" "$A23" "" "${shape#* }"
  render23 "c23-a-${shape%% *}-pin" "$A23" "$A23" "" "${shape#* },$PS23"
  cmp -s "$TMP/c23-a-${shape%% *}.yaml" "$TMP/c23-a-${shape%% *}-pin.yaml" || { echo "FAIL: Case 23 ${shape#* }: the mark changed a render that declares no rule." >&2; exit 1; }
  if grep -q 'peer-standby-rule' "$TMP/c23-a-${shape%% *}-pin.yaml"; then echo "FAIL: Case 23 ${shape#* } declares the rule." >&2; exit 1; fi
done
render23 c23-b-async    "$B23" "$B23" "" topology.replication.mode=async
# One region: the slot values as a single-region Sovereign renders them. The
# mark must not change a render that has no contract.
helm template shared-pg . --namespace shared-data -f "$TMP/c23-slot.yaml" --set topology.demoted=false --set topology.crossRegion=false \
  --api-versions postgresql.cnpg.io/v1 > "$TMP/c23-one.yaml"
helm template shared-pg . --namespace shared-data -f "$TMP/c23-slot.yaml" --set topology.demoted=false --set topology.crossRegion=false \
  --set "$PS23" --api-versions postgresql.cnpg.io/v1 > "$TMP/c23-one-pin.yaml"
cmp -s "$TMP/c23-one.yaml" "$TMP/c23-one-pin.yaml" || { echo "FAIL: Case 23 the mark changed a one-region render." >&2; exit 1; }
if grep -q 'peer-standby-rule' "$TMP/c23-one.yaml"; then echo "FAIL: Case 23 a one-region render declares the rule." >&2; exit 1; fi
# Control: the same slot values WITHOUT the contract render the legacy chart
# (incl. its own Continuum) — so "no Continuum" below is not vacuous.
helm template shared-pg . --namespace shared-data -f "$TMP/c23-slot.yaml" --set topology.demoted=false \
  --api-versions postgresql.cnpg.io/v1 --api-versions dr.openova.io/v1 --api-versions apps.openova.io/v1 > "$TMP/c23-legacy.yaml"
# Per-Org shape: contract present, member pins absent => byte-identical.
helm template org-pg . --namespace acme --set instance.name=org-pg --set instance.namespace=acme \
  --api-versions postgresql.cnpg.io/v1 > "$TMP/c23-org-nocontract.yaml"
helm template org-pg . --namespace acme --set instance.name=org-pg --set instance.namespace=acme \
  --api-versions postgresql.cnpg.io/v1 --set openova.topology.mode=active-hot-standby \
  --set openova.topology.self=$A23 --set openova.topology.primary=$A23 --set "openova.topology.peers={$B23}" > "$TMP/c23-org-contract.yaml"
cmp -s "$TMP/c23-org-nocontract.yaml" "$TMP/c23-org-contract.yaml" || {
  diff "$TMP/c23-org-nocontract.yaml" "$TMP/c23-org-contract.yaml" | sed -n '1,20p' >&2
  echo "FAIL: Case 23 a contract without member pins changed the render." >&2; exit 1; }
python3 - "$TMP" "$A23" "$B23" <<'PYEOF' || { echo "FAIL: Case 23 contract assertions failed." >&2; exit 1; }
import sys, yaml
tmp, A, B = sys.argv[1:4]
P, R = 'shared-pg', 'shared-pg-replica'
def docs(n): return [d for d in yaml.safe_load_all(open(f"{tmp}/{n}.yaml")) if isinstance(d, dict)]
def cluster(n):
    cs = [d for d in docs(n) if d.get('kind') == 'Cluster']
    assert len(cs) == 1, (n, [c['metadata']['name'] for c in cs])
    return cs[0]
def svc(n, name):
    ss = [d for d in docs(n) if d.get('kind') == 'Service' and d['metadata']['name'] == name]
    return ss[0] if ss else None
assert any(d.get('kind') == 'Continuum' for d in docs('c23-legacy')), 'control: the legacy render carries the chart Continuum'
def check(n, name, replica, writer, applied, alias_to):
    c = cluster(n)
    assert c['metadata']['name'] == name, (n, 'member name must stay pinned', c['metadata']['name'])
    assert [(c['metadata'].get('annotations') or {}).get('openova.io/' + a) for a in ('topology-primary', 'peer-standby-rule')] == [applied, 'true'], (n, c['metadata'].get('annotations'))
    s = c['spec']
    assert s['replica'] == replica, (n, s['replica'], replica)
    assert [e['name'] for e in s['externalClusters']] == [P, R], (n, [e['name'] for e in s['externalClusters']])
    syn = s.get('postgresql', {}).get('synchronous')
    assert bool(syn) == writer, (n, 'sync fence only on the writer', syn)
    if writer:
        assert syn['dataDurability'] == 'required', (n, syn)
    mg = s.get('managed') or {}
    if name == P:
        assert bool(mg.get('roles')) == writer, (n, 'managed roles only on the writer', mg.get('roles'))
        managed_svcs = [a['serviceTemplate']['metadata']['name'] for a in (mg.get('services') or {}).get('additional', [])]
        assert ('shared-pg-mesh-rw' in managed_svcs) == writer, (n, 'managed write alias only on the writer', managed_svcs)
    # Consumer write alias: on a non-writer region it is a plain stub that
    # selects the WRITER's member (zero local backends there); on the
    # writer it is CNPG-managed (A) or a stub with REAL local backends (B).
    st = svc(n, 'shared-pg-mesh-rw')
    if name == P and writer:
        assert st is None, (n, 'A writer: the write alias is CNPG-managed, no stub')
    else:
        assert st is not None and st['spec']['selector'].get('cnpg.io/cluster') == alias_to, (n, st and st['spec'].get('selector'))
    for d in docs(n):
        assert d.get('kind') != 'Continuum', (n, 'the region file carries the Continuum; the chart renders none')
        assert 'dr-promoter' not in d['metadata']['name'] and 'dr-failback' not in d['metadata']['name'], (n, d['metadata']['name'])
    assert 'pg_basebackup' not in s['bootstrap'] or name == R, (n, 'the legacy demoted re-clone shape must not render')
check('c23-a-primary',  P, {'self': P, 'primary': P, 'source': R}, True,  A, P)
check('c23-b-standby',  R, {'self': R, 'primary': P, 'source': P}, False, A, P)
check('c23-a-demoting', P, {'self': P, 'primary': R, 'source': R}, False, B, R)
check('c23-b-promote',  R, {'self': R, 'primary': R, 'source': P, 'promotionToken': 'TOK-A'}, True, B, R)
check('c23-a-back',     P, {'self': P, 'primary': P, 'source': R, 'promotionToken': 'TOK-B'}, True, A, P)
print("  PASS (pinned members · distributed topology both halves · token only on the promoted member · fence/roles/write alias on the writer only · consumer aliases follow the primary · applied annotation · no actors, no chart Continuum, no demoted re-clone · no pins = no change)")
PYEOF
# The standbys a confirmed write waits for, per render. <who>: `both <name>` = the
# other region's member AND the one local instance CNPG names; `peer <name>` = the
# other member alone; `before` = the fence from before the rule: one of the
# writer's own instances, after its replay; `none` = no fence.
fence23() { # <render> <member name> <more than one instance: true|false> <who> [peer name]
  local n="$1" want got sync='null' commit='null'
  case "$4" in
    both)  sync='{"dataDurability":"required","failoverQuorum":true,"maxStandbyNamesFromCluster":1,"method":"first","number":2,"standbyNamesPre":["'"$5"'"]}'; commit='"on"' ;;
    peer)  sync='{"dataDurability":"required","maxStandbyNamesFromCluster":0,"method":"first","number":1,"standbyNamesPre":["'"$5"'"]}'; commit='"on"' ;;
    before) sync='{"dataDurability":"required","method":"first","number":1}'; commit='"remote_apply"' ;;
  esac
  want="[\"$2\",true,$3,$sync,$commit]"
  got="$(yq -o=json 'select(.kind == "Cluster")' "$TMP/$n.yaml" | jq -Sc '[.metadata.name,
    ((.spec.replica.primary // .metadata.name) == .metadata.name), (.spec.instances > 1),
    .spec.postgresql.synchronous, .spec.postgresql.parameters.synchronous_commit]')"
  [ "$got" = "$want" ] || { printf 'FAIL: Case 23 %s: [member, writes, several instances, synchronous, synchronous_commit]\n  want %s\n  got  %s\n' "$n" "$want" "$got" >&2; exit 1; }
}
# This chart under a Continuum that does not know the mark: as before the rule.
fence23 c23-a-primary  shared-pg         true  before
fence23 c23-b-promote  shared-pg-replica true  before
fence23 c23-a-back     shared-pg         true  before
# The mark: the other region's member and one local instance.
fence23 c23-a-pinned   shared-pg         true  both shared-pg-replica
fence23 c23-b-pinned   shared-pg-replica true  both shared-pg
# The token and the mark together: the render with the token alone, but for the
# fence; and the render with the mark alone, but for the token.
fence23 c23-a-tokpin   shared-pg         true  both shared-pg-replica
fence23 c23-b-tokpin   shared-pg-replica true  both shared-pg
same23() { # <render> <render> <yq path that may differ>...
  local x="$1" y="$2" p; shift 2
  local del='.'
  for p in "$@"; do del="$del | del($p)"; done
  yq "$del" "$TMP/$x.yaml" > "$TMP/same-x.yaml"; yq "$del" "$TMP/$y.yaml" > "$TMP/same-y.yaml"
  cmp -s "$TMP/$x.yaml" "$TMP/$y.yaml" && { echo "FAIL: Case 23 $x and $y are the same render." >&2; exit 1; }
  diff "$TMP/same-x.yaml" "$TMP/same-y.yaml" >&2 || { echo "FAIL: Case 23 $x and $y differ in more than $*." >&2; exit 1; }
}
for pair in "a back" "b promote"; do
  m="${pair% *}"
  same23 "c23-$m-tokpin" "c23-$m-${pair#* }" .spec.postgresql.synchronous .spec.postgresql.parameters.synchronous_commit
  same23 "c23-$m-tokpin" "c23-$m-pinned" .spec.replica.promotionToken
done
# One instance per region: the other member alone, or no fence.
fence23 c23-a-onepin   shared-pg         false peer shared-pg-replica
fence23 c23-b-onepin   shared-pg-replica false peer shared-pg
fence23 c23-a-one      shared-pg         false none
fence23 c23-b-one      shared-pg-replica false none
fence23 c23-a-async    shared-pg         true  none
fence23 c23-b-async    shared-pg-replica true  none
fence23 c23-a-pairof2  shared-pg         true  before
# No contract: nobody could take the mark back, so there is none.
fence23 c23-legacy     shared-pg         true  before
fence23 c23-one        shared-pg         false none
cmp -s "$TMP/c23-a-primary.yaml" "$TMP/c23-a-unpinned.yaml" || { echo "FAIL: Case 23 peerStandby=false differs from the mark's absence." >&2; exit 1; }
cmp -s "$TMP/c23-b-standby.yaml" "$TMP/c23-b-notprim.yaml" || { echo "FAIL: Case 23 the mark changed a member that does not write." >&2; exit 1; }
echo "  PASS (without the mark the fence from before the rule; with it the other region's member and one local instance, or that member alone with one instance per region; no effect on async, two instances, numSync 2, one region or a member that does not write)"

# Continuum reads the writer's own view of that standby on the metrics port, so
# either member admits its controller pods there: each can be the writer.
echo "[render] Case 23c: both members admit Continuum to the metrics port and to nothing else"
for n in c23-a-primary c23-b-standby c23-b-promote; do
  got="$(yq -o=json "$TMP/$n.yaml" | jq -Sc 'select(.kind == "NetworkPolicy") | .spec.podSelector.matchLabels["cnpg.io/cluster"] as $c
    | .spec.ingress[] | select(any(.from[]?; .podSelector.matchLabels["app.kubernetes.io/name"] == "continuum-controller")) | [$c, .from, .ports]')"
  case "$n" in c23-a-*) member=shared-pg ;; *) member=shared-pg-replica ;; esac
  want='["'"$member"'",[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"catalyst-system"}},"podSelector":{"matchLabels":{"app.kubernetes.io/name":"continuum-controller"}}}],[{"port":9187,"protocol":"TCP"}]]'
  [ "$got" = "$want" ] || { printf 'FAIL: Case 23c %s\n  want %s\n  got  %s\n' "$n" "$want" "$got" >&2; exit 1; }
done
echo "  PASS (each member's policy opens 9187 to the continuum controller)"

# ── Case 23b: CTL-810 — no DR actor under the openova.topology contract ──────
# The contract is the production shape of slots 16a/16c/16d (valuesFrom of the
# region file's carrier ConfigMap). Case 20a scans the legacy-values renders;
# this case scans the five contract renders of Case 23 (each region primary
# and standby, both directions, with the promotion token) for the deleted
# promoter, failback and readiness probe by role label and by name, on objects
# of any kind, and for a NodePort. Vacuity control: each render must carry its
# CNPG Cluster.
echo "[render] Case 23b: CTL-810 no DR actor (promoter / failback / readiness probe) under the openova.topology contract"
for r in c23-a-primary c23-b-standby c23-a-demoting c23-b-promote c23-a-back; do
  grep -q '^kind: Cluster$' "$TMP/$r.yaml" \
    || fail "CTL-810 contract render $r has no CNPG Cluster — the absence checks below would prove nothing"
  if grep -qE 'catalyst\.openova\.io/role: "?(dr-promoter|dr-failback|failover-readiness-probe)' "$TMP/$r.yaml"; then
    fail "CTL-810 contract render $r emits a legacy DR actor by role label — ADR-0027 R5 gives the move to the Continuum"; fi
  if grep -qE '^[[:space:]-]*name: .*-(dr-promoter|dr-failback|probe-egress|failover-readiness)' "$TMP/$r.yaml"; then
    fail "CTL-810 contract render $r emits a legacy DR actor object by name"; fi
  if grep -q 'NodePort' "$TMP/$r.yaml"; then fail "CTL-810 contract render $r leaked a NodePort (ABSOLUTELY FORBIDDEN)"; fi
done
echo "  PASS (5 contract renders: a Cluster each, no promoter / failback / readiness probe by role label or by name, no NodePort)"

# ── Case 24: two orders in one namespace share no object ─────────────────────
# The platform writes the name of the Application into instance.name of every
# new order. Two orders of one Organization lie in one namespace, so each object
# the chart renders must carry the name of its own server.
echo "[render] Case 24: two ordered servers in one namespace share no object name"
for r in shop-db crm-db; do
  helm template "$r" "$CHART_DIR" --namespace shared-data --api-versions postgresql.cnpg.io/v1 \
    --set "instance.name=$r" > "$TMP/c24-$r.yaml"
  yq ea -N 'select(.kind) | .kind + "/" + .metadata.name' "$TMP/c24-$r.yaml" | sort -u > "$TMP/c24-$r.names"
  grep -qx "Cluster/$r" "$TMP/c24-$r.names" || fail "the order $r has no Cluster of its own name: $(tr '\n' ' ' < "$TMP/c24-$r.names")"
done
both="$(comm -12 "$TMP/c24-shop-db.names" "$TMP/c24-crm-db.names")"
[ -z "$both" ] || fail "two orders in one namespace both render: $both"
# A release installed without a name keeps the server it has.
helm template old-order "$CHART_DIR" --namespace shared-data --api-versions postgresql.cnpg.io/v1 > "$TMP/c24-old.yaml"
old_name="$(yq ea -N 'select(.kind == "Cluster") | .metadata.name' "$TMP/c24-old.yaml")"
grep -qx postgres <<<"$old_name" \
  || fail "a release without instance.name no longer renders the Cluster postgres: an upgrade would replace a running server by an empty one"
echo "  PASS (no kind/name in common; a release without a name keeps the Cluster postgres)"

# ── Case 25: the server's own credentials are never mirrored ─────────────────
# CNPG copies spec.inheritedMetadata onto the Secrets it generates, among them
# <instance>-superuser. "true" without a list of namespaces makes bp-reflector
# copy them into EVERY namespace. An absent annotation fails too: CNPG merges
# and never removes, so an installed server would keep "true" and its copies.
# The -replica Cluster never carried the annotations: absent is right there.
# Shapes: the platform's shared server (single region, two regions, the
# topology contract) and the install of a single Organization.
echo "[render] Case 25: the superuser and app Secrets of a server are never mirrored to another namespace"
no_mirror() { # $1 render, $2 shape
  local rows name allowed auto
  rows="$(yq ea -N 'select(.kind == "Cluster") | [.metadata.name, .spec.inheritedMetadata.annotations["reflector.v1.k8s.emberstack.com/reflection-allowed"] // "absent", .spec.inheritedMetadata.annotations["reflector.v1.k8s.emberstack.com/reflection-auto-enabled"] // "absent"] | join(" ")' "$1")"
  [ -n "$rows" ] || fail "$2: no Cluster in the render, the check would prove nothing"
  while read -r name allowed auto; do
    case "$name:$allowed:$auto" in
      *:false:false|*-replica:absent:absent) ;;
      *) fail "$2: Cluster $name hands its credential Secrets to the mirroring controller (reflection-allowed=$allowed reflection-auto-enabled=$auto, want false and false): the superuser password lands in every namespace" ;;
    esac
  done <<<"$rows"
}
for r in shared ahs c23-a-primary c23-b-standby c23-a-demoting c23-b-promote c23-a-back c23-legacy; do
  no_mirror "$TMP/$r.yaml" "shared server ($r)"
done
for r in c23-org-nocontract c23-org-contract c24-shop-db c24-old; do
  no_mirror "$TMP/$r.yaml" "server of a single Organization ($r)"
done
echo "  PASS (8 renders of the shared server, 4 of a single Organization: no credential Secret of a server is mirrored)"

# ── Case 26: a password CNPG generated opens no shared server ────────────────
# Case 25 removes the copies; this case holds that the values themselves are
# worth nothing.
#   superuser: enableSuperuserAccess must be false on EVERY Cluster. CNPG
#     v1.29.0 then deletes the generated <cluster>-superuser Secret
#     (internal/controller/cluster_create.go reconcileSuperuserSecret) and runs
#     ALTER ROLE postgres WITH PASSWORD NULL once, on the primary only
#     (pkg/management/postgres/utils/roles.go DisableSuperuserPassword).
#   application owner: on a shared server the bootstrap owner either takes its
#     password from the consumer's role Secret in both places CNPG reads
#     (bootstrap and managed.roles), or it is retired and must not log in. The
#     generated <cluster>-app is then no key in either state.
echo "[render] Case 26: no password generated by CNPG opens a shared server"
for r in shared ahs c23-a-primary c23-b-standby c23-a-demoting c23-b-promote c23-a-back c23-legacy \
         c23-org-nocontract c23-org-contract c24-shop-db c24-old; do
  rows="$(yq ea -N 'select(.kind == "Cluster") | .metadata.name + " " + (.spec.enableSuperuserAccess | tostring) + " " + (.spec | has("superuserSecret") | tostring)' "$TMP/$r.yaml")"
  [ -n "$rows" ] || fail "$r: no Cluster in the render, the check would prove nothing"
  while read -r name access named; do
    [ "$access:$named" = "false:false" ] \
      || fail "$r: Cluster $name keeps a superuser password (enableSuperuserAccess=$access, superuserSecret named=$named): one that was handed out before the repair still opens the server"
  done <<<"$rows"
done
helm template shared-pg . --namespace shared-data -f "$TMP/c23-slot.yaml" --set rolePasswords.retired=true \
  --set topology.crossRegion=false --set topology.demoted=false \
  --api-versions postgresql.cnpg.io/v1 > "$TMP/c26-retired.yaml"
owner_key() { # prints "<owner> <bootstrap Secret> <login> <managed.roles Secret>" of each Cluster in $1
  yq ea -N 'select(.kind == "Cluster") | (.spec.bootstrap.initdb // .spec.bootstrap.pg_basebackup) as $b
    | (([.spec.managed.roles[] | select(.name == $b.owner)] | .[0]) // {"login": "undeclared"}) as $m
    | $b.owner + " " + ($b.secret.name // "generated") + " " + ($m.login | tostring) + " " + ($m.passwordSecret.name // "none")' "$1"
}
for want in \
  "shared|harbor shared-pg-harbor true shared-pg-harbor" \
  "c23-a-primary|harbor shared-pg-harbor true shared-pg-harbor" \
  "c23-a-back|harbor shared-pg-harbor true shared-pg-harbor" \
  "c23-b-promote|harbor shared-pg-harbor undeclared none" \
  "c26-retired|harbor generated false none"; do
  got="$(owner_key "$TMP/${want%%|*}.yaml")"
  [ "$got" = "${want#*|}" ] || fail "${want%%|*}: the bootstrap owner is keyed '$got', want '${want#*|}': the generated <cluster>-app password would open the server"
done
echo "  PASS (12 renders: no superuser password; the bootstrap owner takes the consumer's Secret or cannot log in)"

# ── Case 27: the age of an event that does not leave its outbox is measured ──
# With a database named in instance.monitoring.eventOutboxDatabases the Cluster of
# either half hands the metrics exporter the query, for that database alone.
# Without one nothing renders.
echo "[render] Case 27: the outbox query of the metrics exporter"
c27() { helm template c27 "$CHART_DIR" --namespace shared-data --api-versions postgresql.cnpg.io/v1 --set instance.name=shared-pg-c "$@"; }
OUTBOX=(--set 'instance.monitoring.eventOutboxDatabases={org_billing}')
c27 > "$TMP/c27-off.yaml"
if grep -qE 'customQueriesConfigMap|event-outbox' "$TMP/c27-off.yaml"; then fail "an instance without an outbox renders the outbox query"; fi
c27 "${OUTBOX[@]}" > "$TMP/c27-primary.yaml"
c27 "${OUTBOX[@]}" -f "$TMP/ahs.values.yaml" --set topology.side=secondary > "$TMP/c27-replica.yaml"
grep -qE '^  name: shared-pg-c-replica$' "$TMP/c27-replica.yaml" || fail "the replica half renders no follower Cluster: nothing was judged"
for half in primary replica; do
  f="$TMP/c27-$half.yaml"
  ref="$(yq ea -N 'select(.kind == "Cluster") | .spec.monitoring.customQueriesConfigMap[] | .name + "/" + .key' "$f")"
  [ "$ref" = "shared-pg-c-event-outbox/queries" ] || fail "$half: the Cluster takes its queries from '$ref'"
  yq ea -N 'select(.kind == "ConfigMap" and .metadata.name == "shared-pg-c-event-outbox") | .data.queries' "$f" > "$TMP/c27-queries.yaml"
  got="$(yq -N '.outbox_oldest_unsent | [.primary, (.target_databases | join(",")), (.metrics | length), (.query | contains("event_outbox")), (.predicate_query | contains("has_column_privilege"))] | join(" ")' "$TMP/c27-queries.yaml")"
  [ "$got" = "true org_billing 3 true true" ] || fail "$half: the outbox query is '$got'"
  reload="$(yq ea -N 'select(.kind == "ConfigMap" and .metadata.name == "shared-pg-c-event-outbox") | .metadata.labels."cnpg.io/reload"' "$f")"
  [ "$reload" = "true" ] || fail "$half: a changed query would wait for a restart of the instance"
done
echo "  PASS (none by default; both halves name the query, for the named database alone)"
