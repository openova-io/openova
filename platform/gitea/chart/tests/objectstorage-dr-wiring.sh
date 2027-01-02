#!/usr/bin/env bash
# bp-gitea — DR-7 (#3375) Git-blob object storage on SeaweedFS S3 +
# cross-region mirror gate.
#
# Per docs/sessions/2026-06-02-per-blueprint-topology-audit.md (bp-gitea row,
# the LAW): "Git blobs land on SeaweedFS S3 mirrored cross-region (async,
# ~seconds lag)". The PG half (bp-cnpg-pair sync + bp-continuum demote/
# promote) is already proven (hw128); this gate guards the blob half:
#   - objectstorage-secret.yaml  — reflected key of the bucket gitea-blobs
#   - objectstorage-config.yaml  — GITEA__storage__* env block (STORAGE_TYPE
#                                  =minio @ seaweedfs-s3:8333)
#   - objectstorage-mirror.yaml  — primary-only weed filer.remote.sync mirror
#
# DEFAULT-OFF / byte-identical: objectStorage.enabled defaults false → all
# three templates render NOTHING, so a single-region install keeps Git blobs
# on the local RWO PVC.
#
# Cases:
#   1. default: NO object-storage env, NO reflected Secret, NO config ConfigMap,
#      NO mirror Deployment.
#   2. enabled (objectStorage.enabled=true): config ConfigMap has
#      STORAGE_TYPE=minio pointing at the rtz-vCluster synced
#      seaweedfs-s3-x-seaweedfs-x-rtz-vcluster.rtz.svc:8333 (#3373 Batch A) +
#      reflected Secret renders; mirror still OFF (its own gate).
#   3. enabled + mirror (primary side, remoteEndpoint set): mirror Deployment
#      renders with weed filer.remote.sync.
#   4. enabled + mirror on secondary side: mirror Deployment must NOT render.
#
# Usage: bash tests/objectstorage-dr-wiring.sh [CHART_DIR]

set -euo pipefail

chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
helm="${HELM_BIN:-helm}"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

"$helm" dependency build "$chart_dir" >/dev/null 2>&1 || true

fail() { echo "FAIL: $1" >&2; exit 1; }

# ── Case 1: default (object storage OFF) ────────────────────────────────
echo "[objectstorage-dr] Case 1: default → no S3 env, no reflected Secret, no mirror"
"$helm" template smoke "$chart_dir" --api-versions postgresql.cnpg.io/v1 \
  > "$tmp/default.yaml" 2> "$tmp/default.err" || { cat "$tmp/default.err" >&2; fail "default render errored"; }

grep -q 'GITEA__storage__STORAGE_TYPE' "$tmp/default.yaml" \
  && fail "default: GITEA__storage__ env must NOT render" || true
grep -q 'name: gitea-objectstorage-s3-secret' "$tmp/default.yaml" \
  && fail "default: reflected S3 Secret must NOT render" || true
grep -q 'name: gitea-objectstorage-config' "$tmp/default.yaml" \
  && fail "default: object-storage ConfigMap must NOT render" || true
grep -q 'name: gitea-objectstorage-mirror' "$tmp/default.yaml" \
  && fail "default: mirror Deployment must NOT render" || true
echo "  PASS"

# ── Case 2: object storage ENABLED (mirror still off) ───────────────────
# #3373 Batch A: seaweedfs moved INTO the rtz vCluster, so the canonical S3
# endpoint is the syncer-mangled host Service name.
echo "[objectstorage-dr] Case 2: enabled → STORAGE_TYPE=minio @ rtz-vCluster synced seaweedfs-s3:8333 + reflected Secret"
"$helm" template smoke "$chart_dir" \
  --set objectStorage.enabled=true \
  --api-versions postgresql.cnpg.io/v1 \
  > "$tmp/on.yaml" 2> "$tmp/on.err" || { cat "$tmp/on.err" >&2; fail "enabled render errored"; }

# config ConfigMap: STORAGE_TYPE=minio pointing at the canonical S3 endpoint
grep -q 'GITEA__storage__STORAGE_TYPE: "minio"' "$tmp/on.yaml" \
  || fail "enabled: STORAGE_TYPE must be minio"
grep -q 'GITEA__storage__MINIO_ENDPOINT: "seaweedfs-s3.seaweedfs.svc.cluster.local:8333"' "$tmp/on.yaml" \
  || fail "enabled: MINIO_ENDPOINT must be the host-native seaweedfs-s3:8333 Service (#4325 de-vcluster)"
grep -q 'GITEA__storage__MINIO_BUCKET: "gitea-blobs"' "$tmp/on.yaml" \
  || fail "enabled: MINIO_BUCKET must be gitea-blobs"
# reflected Secret bridges the key of the bucket, which bp-seaweedfs makes
grep -q 'name: gitea-objectstorage-s3-secret' "$tmp/on.yaml" \
  || fail "enabled: reflected S3 Secret must render"
grep -q 'reflector.v1.k8s.emberstack.com/reflects: "seaweedfs/object-storage-gitea-blobs"' "$tmp/on.yaml" \
  || fail "enabled: reflected Secret must point reflects at seaweedfs/object-storage-gitea-blobs"
grep -q '_accessKeySecretRef: "gitea-objectstorage-s3-secret:s3-access-key"' "$tmp/on.yaml" \
  || fail "enabled: the config must name the access key id of the reflected Secret"
# An upgrade writes back what is live: helm template has no cluster, so a copy
# of the template gets live data in place of its lookup.
live() { # <pairs of a template dict> <want id> <want secret>
  mkdir -p "$tmp/live/templates"
  printf 'apiVersion: v2\nname: live\nversion: 0.0.0\n' > "$tmp/live/Chart.yaml"
  cp "$chart_dir/values.yaml" "$tmp/live/values.yaml"
  sed -e "s/lookup \"v1\" \"Secret\"[^}]*/(dict \"data\" (dict $1)) /" \
    "$chart_dir/templates/objectstorage-secret.yaml" > "$tmp/live/templates/secret.yaml"
  grep -q '(dict "data" (dict' "$tmp/live/templates/secret.yaml" || fail "no lookup to replace"
  "$helm" template smoke "$tmp/live" --set objectStorage.enabled=true > "$tmp/live.yaml"
  grep -qxF "  s3-access-key: \"$2\"" "$tmp/live.yaml" && grep -qxF "  s3-secret-key: \"$3\"" "$tmp/live.yaml" \
    || { cat "$tmp/live.yaml" >&2; fail "upgrade: the live pair ($1) must be written back"; }
}
live '"s3-access-key" "TkVX" "s3-secret-key" "TkVXUw=="' TkVX TkVXUw==
live '"admin_access_key_id" "T0xE" "admin_secret_access_key" "T0xEUw=="' T0xE T0xEUw==
live '"admin_access_key_id" "T0xE" "admin_secret_access_key" "T0xEUw==" "s3-access-key" "TkVX"' T0xE T0xEUw==
live '"other" "eA=="' "" ""
# The Secret holds the keys s3-access-key and s3-secret-key. A release that names
# another pair would leave the Pod waiting for a key that never comes, so the
# render refuses it in one sentence that names the two.
refused() { # <what> <helm args>
  local what="$1"; shift
  if "$helm" template smoke "$chart_dir" --set objectStorage.enabled=true \
    --api-versions postgresql.cnpg.io/v1 "$@" > /dev/null 2> "$tmp/refused.err"; then
    fail "$what: a key that the Secret does not hold must stop the render"
  fi
  grep -q 'name s3-access-key and s3-secret-key' "$tmp/refused.err" \
    || { cat "$tmp/refused.err" >&2; fail "$what: the refusal must name the two key names"; }
}
for k in admin_access_key_id admin_secret_access_key; do
  entry="[{\"name\":\"PLAIN\",\"value\":\"x\"},{\"name\":\"E\",\"valueFrom\":{\"secretKeyRef\":{\"name\":\"gitea-objectstorage-s3-secret\",\"key\":\"$k\"}}}]"
  refused "an environment entry with $k" --set-json "gitea.gitea.additionalConfigFromEnvs=$entry"
  refused "an entry of the deployment with $k" --set-json "gitea.deployment.env=$entry"
done
refused "sourceSecret.accessKeyIdKey" --set objectStorage.sourceSecret.accessKeyIdKey=admin_access_key_id
refused "sourceSecret.secretAccessKeyKey" --set objectStorage.sourceSecret.secretAccessKeyKey=admin_secret_access_key
# The two key names of the Secret render, and so does another Secret with its own.
"$helm" template smoke "$chart_dir" --set objectStorage.enabled=true --api-versions postgresql.cnpg.io/v1 \
  --set-json 'gitea.gitea.additionalConfigFromEnvs=[{"name":"A","valueFrom":{"secretKeyRef":{"name":"gitea-objectstorage-s3-secret","key":"s3-access-key"}}},{"name":"B","valueFrom":{"secretKeyRef":{"name":"gitea-objectstorage-s3-secret","key":"s3-secret-key"}}},{"name":"C","valueFrom":{"secretKeyRef":{"name":"another","key":"admin_access_key_id"}}}]' \
  > /dev/null 2> "$tmp/new.err" || { cat "$tmp/new.err" >&2; fail "the two key names must render"; }
# mirror still OFF (its own gate)
grep -q 'name: gitea-objectstorage-mirror' "$tmp/on.yaml" \
  && fail "enabled (mirror off): mirror Deployment must NOT render" || true
echo "  PASS"

# ── Case 3: enabled + mirror (primary side) ─────────────────────────────
echo "[objectstorage-dr] Case 3: mirror enabled, primary side → weed filer.remote.sync Deployment"
"$helm" template smoke "$chart_dir" \
  --set objectStorage.enabled=true \
  --set objectStorage.mirror.enabled=true \
  --set objectStorage.mirror.side=primary \
  --set objectStorage.mirror.remoteEndpoint=seaweedfs-s3-secondary.seaweedfs.svc.clustermesh.local:8333 \
  --api-versions postgresql.cnpg.io/v1 \
  > "$tmp/mirror.yaml" 2> "$tmp/mirror.err" || { cat "$tmp/mirror.err" >&2; fail "mirror render errored"; }

grep -q 'name: gitea-objectstorage-mirror' "$tmp/mirror.yaml" \
  || fail "mirror: Deployment must render on primary side"
grep -q 'weed filer.remote.sync' "$tmp/mirror.yaml" \
  || fail "mirror: must run weed filer.remote.sync (the cross-region async push)"
grep -q 'weed filer.remote.configure' "$tmp/mirror.yaml" \
  || fail "mirror: must configure the remote storage target"
echo "  PASS"

# ── Case 4: enabled + mirror on SECONDARY side (must NOT render) ─────────
echo "[objectstorage-dr] Case 4: mirror on secondary side → renders nothing (no bidirectional push)"
"$helm" template smoke "$chart_dir" \
  --set objectStorage.enabled=true \
  --set objectStorage.mirror.enabled=true \
  --set objectStorage.mirror.side=secondary \
  --api-versions postgresql.cnpg.io/v1 \
  > "$tmp/sec.yaml" 2> "$tmp/sec.err" || { cat "$tmp/sec.err" >&2; fail "secondary render errored"; }

grep -q 'name: gitea-objectstorage-mirror' "$tmp/sec.yaml" \
  && fail "secondary: mirror Deployment must NOT render" || true
echo "  PASS"

echo
echo "[objectstorage-dr-wiring] ALL CASES PASS"
