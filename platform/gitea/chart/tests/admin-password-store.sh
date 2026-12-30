#!/usr/bin/env bash
# bp-gitea — the admin credential is a value of the store (SEC-233).
#
# The chart generates and reads back no value: Secret gitea-admin-secret is
# written by ExternalSecret gitea-admin-secret from
# openova/apps/gitea/gitea-admin-secret/e1, which the seed Job of
# platform/secrets-lib seeds from that Secret's key password (a new random
# value only when it does not exist). The value is one in every region
# (CTL-801): the primary seeds it in its own store, its PushSecret carries it
# to each peer's store, a secondary seeds nothing (pushToPeers).
#
#   A1  one region: no Secret document gitea-admin-secret; the ExternalSecret
#       (register id gitea-admin, SecretStore openbao, the path above, key
#       password) writes keys username gitea_admin and password; the seed
#       Job's plan seeds that path from gitea-admin-secret/password, this
#       region only; no PushSecret; no Secret and no sync Job of
#       gitea-database-secret.
#   A2  every Job and CronJob that mounts the admin credential mounts the
#       Secret the ExternalSecret writes.
#   A3  the primary of two regions (hw-a, hw-b): PushSecret gitea-admin-secret-e1 writes
#       key password into ClusterSecretStore vault-hw-b at the same path,
#       IfNotExists; the seed Job still reaches this region only, so no Job
#       logs in at a peer.
#   A4  a secondary: the same ExternalSecret, no line of the admin credential
#       in the birth Job (whose plan holds the reader copy of
#       provider-pack-reader, provider-pack-reader.sh), no PushSecret.
#   A5  refused renders: selfRegion none of two region ids; selfRegion empty
#       with region ids; giteaAdmin.secretName that no generatedSecrets key
#       names.
#
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>` under the yq
# of the release (v4.44.3); only plain selections and index access are used.
set -euo pipefail

chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
FAIL=0
fail() { echo "  FAIL  $1"; FAIL=1; }
pass() { echo "  ok    $1"; }
die() { echo "FAIL: $1" >&2; exit 1; }
want() { if [ "$2" = "$3" ]; then pass "$1"; else fail "$1: want '$2', got '$3'"; fi; }

cd "$chart_dir"
if [ ! -e charts/secrets-lib-0.1.0.tgz ] || [ ! -e charts/gitea-10.5.0.tgz ]; then
  helm dependency build . >/dev/null
fi
render() { local out="$1"; shift; helm template gitea . --namespace gitea "$@" > "$out" || die "render $out failed"; }
two='["hw-a","hw-b"]'
printf 'secretRegions:\n  selfRegion: hw-a\n  regions: %s\n' "'$two'" > "$tmp/primary-values.yaml"
printf 'secretRegions:\n  selfRegion: hw-b\n  regions: %s\n  regionRole: secondary\n' "'$two'" > "$tmp/secondary-values.yaml"
render "$tmp/one.yaml"
render "$tmp/primary.yaml" -f "$tmp/primary-values.yaml"
render "$tmp/secondary.yaml" -f "$tmp/secondary-values.yaml"
q() { yq -N "$1" "$2"; }
count() { yq -N "$1" "$2" | grep -c . || true; }
es='select(.kind == "ExternalSecret" and .metadata.name == "gitea-admin-secret")'
seedcm='select(.kind == "ConfigMap" and .metadata.labels["app.kubernetes.io/name"] == "secrets-birth") | .data.plan'
# The plan's lines of the admin credential: the plan holds one of each value.
admin_plan() { q "$seedcm" "$1" | grep -F "$path " || true; }
path=openova/apps/gitea/gitea-admin-secret/e1

echo "[admin-password-store] A1 one region"
want "A1 no Secret document gitea-admin-secret" 0 "$(count 'select(.kind == "Secret" and .metadata.name == "gitea-admin-secret") | .metadata.name' "$tmp/one.yaml")"
want "A1 register id" gitea-admin "$(q "$es | .metadata.annotations[\"secrets.openova.io/register-id\"]" "$tmp/one.yaml")"
want "A1 store" SecretStore/openbao "$(q "$es | .spec.secretStoreRef.kind + \"/\" + .spec.secretStoreRef.name" "$tmp/one.yaml")"
want "A1 remote key" "$path password" "$(q "$es | .spec.data[0].remoteRef.key + \" \" + .spec.data[0].remoteRef.property" "$tmp/one.yaml")"
want "A1 target" "gitea-admin-secret Owner" "$(q "$es | .spec.target.name + \" \" + .spec.target.creationPolicy" "$tmp/one.yaml")"
want "A1 username" gitea_admin "$(q "$es | .spec.target.template.data.username" "$tmp/one.yaml")"
want "A1 password" '{{ .password }}' "$(q "$es | .spec.target.template.data.password" "$tmp/one.yaml")"
want "A1 seed plan" "$path 32 0 seed:gitea-admin-secret/password self" "$(admin_plan "$tmp/one.yaml")"
want "A1 no PushSecret" 0 "$(count 'select(.kind == "PushSecret") | .metadata.name' "$tmp/one.yaml")"
want "A1 no Secret gitea-database-secret" 0 "$(count 'select(.kind == "Secret" and .metadata.name == "gitea-database-secret") | .metadata.name' "$tmp/one.yaml")"
want "A1 no sync Job" 0 "$(count 'select(.metadata.name == "gitea-database-secret-sync") | .kind' "$tmp/one.yaml")"

echo "[admin-password-store] A2 the Jobs mount the Secret the ExternalSecret writes"
render "$tmp/jobs.yaml" --set mirror.followers=hw-b --set platformRepos.regionId=hw-a --set platformRepos.writerRegionId=hw-a \
  --set gitBundle.objectStore.bucket=b --set gitBundle.objectStore.endpoint=e --set gitBundle.objectStore.secretName=s
mounts="$(yq -N 'select(.kind == "Job" or .kind == "CronJob") | (.spec.template.spec.volumes, .spec.jobTemplate.spec.template.spec.volumes) | select(. != null) | .[] | select(.name == "gitea-admin") | .secret.secretName' "$tmp/jobs.yaml" | sort | uniq -c | tr -s ' ')"
want "A2 three Jobs mount gitea-admin-secret" " 3 gitea-admin-secret" "$mounts"

echo "[admin-password-store] A3 the primary of two regions"
ps='select(.kind == "PushSecret" and .metadata.name == "gitea-admin-secret-e1")'
want "A3 PushSecret store" ClusterSecretStore/vault-hw-b "$(q "$ps | .spec.secretStoreRefs[0].kind + \"/\" + .spec.secretStoreRefs[0].name" "$tmp/primary.yaml")"
want "A3 PushSecret source" gitea-admin-secret "$(q "$ps | .spec.selector.secret.name" "$tmp/primary.yaml")"
want "A3 PushSecret data" "password $path password" "$(q "$ps | .spec.data[0].match.secretKey + \" \" + .spec.data[0].match.remoteRef.remoteKey + \" \" + .spec.data[0].match.remoteRef.property" "$tmp/primary.yaml")"
want "A3 PushSecret policy" "IfNotExists None" "$(q "$ps | .spec.updatePolicy + \" \" + .spec.deletionPolicy" "$tmp/primary.yaml")"
want "A3 seed plan reaches this region only" "$path 32 0 seed:gitea-admin-secret/password self" "$(admin_plan "$tmp/primary.yaml")"

echo "[admin-password-store] A4 a secondary"
want "A4 remote key" "$path password" "$(q "$es | .spec.data[0].remoteRef.key + \" \" + .spec.data[0].remoteRef.property" "$tmp/secondary.yaml")"
want "A4 no line of the admin credential" "" "$(admin_plan "$tmp/secondary.yaml")"
want "A4 no PushSecret" 0 "$(count 'select(.kind == "PushSecret") | .metadata.name' "$tmp/secondary.yaml")"

echo "[admin-password-store] A5 refused renders"
refused() {
  local label="$1" text="$2"; shift 2
  if helm template gitea . --namespace gitea "$@" > "$tmp/refused.yaml" 2> "$tmp/refused.err"; then
    fail "$label: the render passed"
  elif grep -q -F "$text" "$tmp/refused.err"; then
    pass "$label"
  else
    fail "$label: refused for another reason: $(cat "$tmp/refused.err")"
  fi
}
printf 'secretRegions:\n  selfRegion: hw-c\n  regions: %s\n' "'$two'" > "$tmp/stranger.yaml"
refused "A5 selfRegion none of the ids" 'secretRegions.selfRegion "hw-c" is none of the region ids hw-a, hw-b' -f "$tmp/stranger.yaml"
printf 'secretRegions:\n  selfRegion: ""\n  regions: %s\n' "'$two'" > "$tmp/noself.yaml"
refused "A5 selfRegion empty" 'secretRegions.selfRegion is empty while secretRegions.regions holds the region ids hw-a, hw-b' -f "$tmp/noself.yaml"
refused "A5 secretName no key" 'giteaAdmin.secretName "other" is no key of generatedSecrets' --set giteaAdmin.secretName=other

[ "$FAIL" = 0 ] || die "admin-password-store: a case failed"
echo "PASS: admin-password-store"
