#!/usr/bin/env bash
# bp-harbor — ADR-0010 SHARED-PG consumer wiring gate (#3285, #3188).
#
# #3284 broke the bp-postgres-shared ⟲ bp-gitea/bp-harbor deadlock by
# reflecting a populated `harbor-database-secret` into the harbor namespace.
# #3285 is the remaining piece: in SHARED mode harbor must actually CONSUME
# the shared engine — drop its bundled CNPG Cluster, skip the sync Job that
# polls a non-existent `harbor-pg-app`, and read its DB password from the
# reflected `harbor-database-secret` (key `password`, via the upstream
# chart's database.external.existingSecret) while its DB host points at the
# shared engine's -rw Service.
#
# harbor's externalDatabase already reads `harbor-database-secret` in BOTH
# modes (the umbrella default), so the consumer-side delta is small:
#   - skip the bundled CNPG Cluster (postgres.cluster.enabled gate, already
#     on cnpg-cluster.yaml)
#   - skip the un-gated sync Job (the #3285 change)
#   - flip the DB host via the slot-19 SOVEREIGN_HARBOR_PG_HOST seam.
#
# Cases:
#   1. own-cluster (default): bundled CNPG Cluster present; sync Job present;
#      POSTGRESQL_PASSWORD reads harbor-database-secret; host harbor-pg-rw.harbor.
#   2. SHARED (postgres.cluster.enabled=false + slot host seam): NO bundled
#      CNPG Cluster; NO sync Job; NO placeholder harbor-database-secret;
#      POSTGRESQL_PASSWORD reads harbor-database-secret; host shared-pg-rw.shared-data.
#
# Usage: bash tests/shared-pg-consumer-wiring.sh [CHART_DIR]

set -euo pipefail

chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
helm="${HELM_BIN:-helm}"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

"$helm" dependency build "$chart_dir" >/dev/null 2>&1 || true

fail() { echo "FAIL: $1" >&2; exit 1; }

# ── Case 1: own-cluster (default) ───────────────────────────────────────
echo "[shared-pg] Case 1: own-cluster default → bundled CNPG + sync Job + harbor-pg-rw host"
"$helm" template smoke "$chart_dir" --api-versions postgresql.cnpg.io/v1 \
  > "$tmp/own.yaml" 2> "$tmp/own.err" || { cat "$tmp/own.err" >&2; fail "own-cluster render errored"; }

[ "$(grep -cE '^kind: Cluster$' "$tmp/own.yaml")" -eq 1 ] \
  || fail "own-cluster: expected 1 bundled CNPG Cluster"
grep -q 'name: harbor-database-secret-sync$' "$tmp/own.yaml" \
  || fail "own-cluster: sync Job missing"
grep -A4 'name: POSTGRESQL_PASSWORD' "$tmp/own.yaml" | grep 'name: harbor-database-secret' >/dev/null \
  || fail "own-cluster: POSTGRESQL_PASSWORD must read harbor-database-secret"
grep -q 'POSTGRESQL_HOST: "harbor-pg-rw.harbor.svc.cluster.local"' "$tmp/own.yaml" \
  || fail "own-cluster: DB host must be harbor-pg-rw.harbor"
echo "  PASS"

# ── Case 2: TRUE shared-pg mode ─────────────────────────────────────────
# bp-postgres mints harbor-database-secret directly; there is NO harbor-pg-app
# to rename, so BOTH the bundled Cluster AND the rename bridge must be OFF.
# #4059: the true-shared-pg overlay flips databaseSecretSync.enabled=false
# alongside postgres.cluster.enabled=false (SOVEREIGN_HARBOR_PG_OWN_CLUSTER=false).
echo "[shared-pg] Case 2: TRUE shared-pg → no bundled Cluster, no sync Job, reads reflected harbor-database-secret"
"$helm" template smoke "$chart_dir" \
  --set postgres.cluster.enabled=false \
  --set postgres.databaseSecretSync.enabled=false \
  --set 'harbor.database.external.host=shared-pg-rw.shared-data.svc.cluster.local' \
  --api-versions postgresql.cnpg.io/v1 \
  > "$tmp/shared.yaml" 2> "$tmp/shared.err" || { cat "$tmp/shared.err" >&2; fail "shared render errored"; }

[ "$(grep -cE '^kind: Cluster$' "$tmp/shared.yaml")" -eq 0 ] \
  || fail "SHARED: bundled CNPG Cluster must NOT render"
grep -q 'name: harbor-database-secret-sync$' "$tmp/shared.yaml" \
  && fail "SHARED: sync Job must NOT render (no harbor-pg-app to poll)" || true
# placeholder harbor-database-secret Secret resource must NOT render in SHARED.
if awk '/^kind: Secret$/{k=1;next} k&&/^  name: harbor-database-secret$/{print "x"} /^---$/{k=0}' "$tmp/shared.yaml" | grep x >/dev/null; then
  fail "SHARED: placeholder harbor-database-secret Secret must NOT render"
fi
grep -A4 'name: POSTGRESQL_PASSWORD' "$tmp/shared.yaml" | grep 'name: harbor-database-secret' >/dev/null \
  || fail "SHARED: POSTGRESQL_PASSWORD must read the reflected harbor-database-secret"
grep -A4 'name: POSTGRESQL_PASSWORD' "$tmp/shared.yaml" | grep 'key: password' >/dev/null \
  || fail "SHARED: POSTGRESQL_PASSWORD key must be 'password'"
grep -q 'POSTGRESQL_HOST: "shared-pg-rw.shared-data.svc.cluster.local"' "$tmp/shared.yaml" \
  || fail "SHARED: DB host must point at the shared engine -rw Service"
echo "  PASS"

# ── Case 3: #3642 host-bridge mode (#4059 regression guard) ─────────────
# Harbor runs INSIDE the mgmt vCluster; the harbor-pg Cluster CR is
# HOST-rendered (placement.yaml hostBridge) so the in-vc chart sets
# postgres.cluster.enabled=false — BUT harbor STILL owns harbor-pg, so the
# CNPG-minted harbor-pg-app MUST be renamed → harbor-database-secret by the
# in-vc sync Job. databaseSecretSync.enabled stays true (own cluster). The
# renamer being skipped here was the hw172/hw173 harbor-core
# CreateContainerConfigError → registry 502 / harbor 404. This case locks it:
# Cluster CR OFF (host renders it) but the renamer Job MUST render. SEC-234:
# the chart renders no placeholder Secret; the Job creates harbor-database-secret
# (tests/admin-password-store.sh Case 5 runs its script).
echo "[shared-pg] Case 3: host-bridge → no in-vc Cluster CR, renamer Job PRESENT (#4059), no placeholder Secret (SEC-234)"
"$helm" template smoke "$chart_dir" \
  --set postgres.cluster.enabled=false \
  --set postgres.databaseSecretSync.enabled=true \
  --api-versions postgresql.cnpg.io/v1 \
  > "$tmp/hostbridge.yaml" 2> "$tmp/hostbridge.err" || { cat "$tmp/hostbridge.err" >&2; fail "host-bridge render errored"; }

[ "$(grep -cE '^kind: Cluster$' "$tmp/hostbridge.yaml")" -eq 0 ] \
  || fail "host-bridge: in-vc Cluster CR must NOT render (host placement renders it)"
grep -q 'name: harbor-database-secret-sync$' "$tmp/hostbridge.yaml" \
  || fail "host-bridge: renamer sync Job MUST render (#4059 — harbor-pg-app→harbor-database-secret)"
grep -q 'value: "harbor-pg-app"' "$tmp/hostbridge.yaml" \
  || fail "host-bridge: sync Job SOURCE_SECRET must be harbor-pg-app"
# SEC-234: the Job is the one writer of harbor-database-secret; no placeholder.
if awk '/^kind: Secret$/{k=1;next} k&&/^  name: harbor-database-secret$/{print "x"} /^---$/{k=0}' "$tmp/hostbridge.yaml" | grep x >/dev/null; then
  fail "host-bridge: the chart renders a Secret harbor-database-secret; since SEC-234 the sync Job creates it"
fi
echo "  PASS"

# ADR-0048: a second region's own database publishes its credentials under a
# name of its own, because the shared engine's Secret harbor-database-secret is
# reflected into the same namespace.
echo "[shared-pg] Case 4: a second region's own database → its Secret name reaches the renamer Job and Harbor alike"
"$helm" template smoke "$chart_dir" --api-versions postgresql.cnpg.io/v1 \
  --set harbor.database.external.existingSecret=harbor-region-database-secret \
  > "$tmp/region.yaml" 2> "$tmp/region.err" || { cat "$tmp/region.err" >&2; fail "region render errored"; }
dest="$(grep -A1 'name: DEST_SECRET' "$tmp/region.yaml" || true)"
grep -q 'value: "harbor-region-database-secret"' <<<"$dest" \
  || fail "region: the sync Job does not write harbor-region-database-secret"
grep -qE '^ +name: harbor-region-database-secret$' "$tmp/region.yaml" \
  || fail "region: Harbor does not read its password from harbor-region-database-secret"
if grep -E '^ +name: harbor-database-secret$' "$tmp/region.yaml" >/dev/null; then
  fail "region: an object still names the shared engine's Secret harbor-database-secret"
fi
dest="$(grep -A1 'name: DEST_SECRET' "$tmp/own.yaml" || true)"
grep -q 'value: "harbor-database-secret"' <<<"$dest" \
  || fail "default: the sync Job no longer writes harbor-database-secret"
echo "  PASS"

echo
echo "[shared-pg-consumer-wiring] ALL CASES PASS"
