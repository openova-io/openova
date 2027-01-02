#!/usr/bin/env bash
# admin-password-store.sh — SEC-234: the Harbor admin password is a value of
# the secret store (platform/secrets-lib, templates/generated-secrets.yaml),
# not a Secret this chart makes, and the chart renders no Secret of its own
# for the database login either.
#
# Case 1  one region: no Secret harbor-admin of the chart; ExternalSecret
#         harbor-admin writes HARBOR_ADMIN_PASSWORD and password from
#         openova/apps/harbor/harbor-admin/e1, with the register id and the
#         reflector annotations to namespace catalyst; the seed plan seeds it
#         from Secret harbor-admin, this region only; no PushSecret; the
#         upstream core reads it.
# Case 2  primary of two regions: PushSecret harbor-admin-e1 into vault-r2
#         only; the seed Job logs in at no peer.
# Case 3  follower: the ExternalSecret only; no seed Job, no PushSecret.
# Case 4  refused: harborAdmin.password, harborAdmin.reflectionAllowedNamespaces,
#         another harborAdmin.secretName, a self that is none of two region
#         ids, region ids with an empty self.
# Case 5  own database cluster: no Secret harbor-database-secret of the chart;
#         the copy Job's script, run against a stub of the Kubernetes API,
#         creates the Secret when it is absent, patches it when it is present,
#         and fails when the create is refused.
#
# Usage: bash tests/admin-password-store.sh [CHART_DIR]   (helm 3, yq v4)
set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
cd "$CHART_DIR"
if ! ls charts/secrets-lib-*.tgz charts/harbor-*.tgz >/dev/null 2>&1; then
  helm dependency build >/dev/null
fi

fail() { echo "FAIL: $*" >&2; exit 1; }
eq() { [ "$1" = "$2" ] || fail "$3: got [$1], want [$2]"; }
render() { out="$1"; shift; helm template harbor . --namespace harbor "$@" > "$TMP/$out.yaml"; }
q() { yq "$1" "$TMP/$2.yaml"; }
count() { yq ea "[$1] | length" "$TMP/$2.yaml"; }
refuse() {
  msg="$1"; shift
  if helm template harbor . --namespace harbor "$@" > "$TMP/refused.out" 2>&1; then fail "rendered with $*"; fi
  grep -qF "$msg" "$TMP/refused.out" || fail "the refusal of $* does not say: $msg"
}
regions() { printf 'secretRegions:\n  selfRegion: "%s"\n  regions: %s\n' "$1" "'[\"r1\",\"r2\"]'" > "$TMP/$2.values"; }

ES='select(.kind == "ExternalSecret" and .metadata.name == "harbor-admin")'
PS='select(.kind == "PushSecret")'
SEED='select(.kind == "Job" and (.metadata.name | test("-secrets-seed-[0-9a-f]{10}$")))'
REF='.spec.target.template.metadata.annotations["reflector.v1.k8s.emberstack.com/'
KEY=openova/apps/harbor/harbor-admin/e1

echo "[admin-password-store] Case 1: one region"
render single
eq "$(count 'select(.kind == "Secret" and .metadata.name == "harbor-admin")' single)" 0 "Secrets harbor-admin rendered"
eq "$(count "$ES" single)" 1 "ExternalSecrets harbor-admin"
eq "$(q "$ES | .metadata.annotations[\"secrets.openova.io/register-id\"]" single)" harbor-admin "register id"
eq "$(q "$ES | .spec.target.name" single)" harbor-admin "target Secret"
eq "$(q "$ES | .spec.data[0].remoteRef.key" single)" "$KEY" "remote key"
eq "$(q "$ES | .spec.target.template.data.HARBOR_ADMIN_PASSWORD" single)" '{{ .password }}' "key HARBOR_ADMIN_PASSWORD"
eq "$(q "$ES | .spec.target.template.data.password" single)" '{{ .password }}' "key password"
eq "$(q "$ES | ${REF}reflection-allowed-namespaces\"]" single)" catalyst "reflection-allowed-namespaces"
eq "$(q "$ES | ${REF}reflection-auto-namespaces\"]" single)" catalyst "reflection-auto-namespaces"
eq "$(q 'select(.kind == "ConfigMap" and (.metadata.name | test("-secrets-seed-[0-9a-f]{10}$"))) | .data.plan' single)" \
  "$KEY 32 0 seed:harbor-admin/HARBOR_ADMIN_PASSWORD self" "seed plan"
eq "$(count "$PS" single)" 0 "PushSecrets in one region"
eq "$(q 'select(.kind == "Deployment" and .metadata.name == "harbor-core") | .spec.template.spec.containers[0].env[] | select(.name == "HARBOR_ADMIN_PASSWORD") | .valueFrom.secretKeyRef.name + "/" + .valueFrom.secretKeyRef.key' single)" \
  harbor-admin/HARBOR_ADMIN_PASSWORD "harbor-core's admin password"
echo "  PASS"

echo "[admin-password-store] Case 2: primary of two regions"
regions r1 primary
render primary -f "$TMP/primary.values"
eq "$(count "$PS" primary)" 1 "PushSecrets of the primary"
eq "$(q "$PS | .metadata.name" primary)" harbor-admin-e1 "PushSecret name"
eq "$(q "$PS | .spec.secretStoreRefs | length" primary)" 1 "PushSecret stores"
eq "$(q "$PS | .spec.secretStoreRefs[0].kind + \"/\" + .spec.secretStoreRefs[0].name" primary)" ClusterSecretStore/vault-r2 "PushSecret store"
eq "$(q "$PS | .spec.selector.secret.name" primary)" harbor-admin "PushSecret source"
eq "$(q "$PS | .spec.data[0].match.secretKey + \" \" + .spec.data[0].match.remoteRef.remoteKey" primary)" "password $KEY" "PushSecret key"
eq "$(q "$PS | .spec.updatePolicy" primary)" IfNotExists "PushSecret policy"
eq "$(count "$SEED" primary)" 1 "seed Jobs of the primary"
eq "$(q "$SEED | .spec.template.spec.containers[0].env[] | select(.name == \"SELF_REGION\" or .name == \"PEERS\") | .name + \"=\" + .value" primary | tr '\n' ' ')" \
  "SELF_REGION=r1 PEERS= " "seed Job regions"
echo "  PASS"

echo "[admin-password-store] Case 3: follower"
regions r2 follower
render follower -f "$TMP/follower.values" --set crossRegion.role=secondary
eq "$(count "$ES" follower)" 1 "ExternalSecrets harbor-admin of the follower"
eq "$(q "$ES | .spec.data[0].remoteRef.key" follower)" "$KEY" "follower remote key"
eq "$(count "$SEED" follower)" 0 "seed Jobs of the follower"
eq "$(count "$PS" follower)" 0 "PushSecrets of the follower"
echo "  PASS"

echo "[admin-password-store] Case 3b: a region added after the hand-over births its own"
render added -f "$TMP/follower.values" --set crossRegion.role=secondary --set crossRegion.regionLocal=true --set crossRegion.fill=true
eq "$(count "$SEED" added)" 1 "seed Jobs of the added region"
eq "$(count "$PS" added)" 0 "PushSecrets of the added region"
eq "$(q "$SEED | .spec.template.spec.containers[0].env[] | select(.name == \"SELF_REGION\" or .name == \"PEERS\") | .name + \"=\" + .value" added | tr '\n' ' ')" \
  "SELF_REGION=r2 PEERS= " "seed Job regions of the added region"
echo "  PASS"

echo "[admin-password-store] Case 4: refused inputs"
refuse "harborAdmin.password is set" --set harborAdmin.password=x
refuse "harborAdmin.reflectionAllowedNamespaces is set" --set harborAdmin.reflectionAllowedNamespaces=catalyst
refuse 'harborAdmin.secretName is "other"' --set harborAdmin.secretName=other
regions r3 stranger
refuse 'secretRegions.selfRegion "r3" is none of the region ids r1, r2' -f "$TMP/stranger.values"
regions "" noself
refuse "secretRegions.selfRegion is empty while secretRegions.regions holds the region ids r1, r2" -f "$TMP/noself.values"
echo "  PASS"

echo "[admin-password-store] Case 5: own database cluster, the copy Job"
JOB='select(.kind == "Job" and .metadata.name == "harbor-database-secret-sync")'
eq "$(count 'select(.kind == "Secret" and .metadata.name == "harbor-database-secret")' single)" 0 "Secrets harbor-database-secret rendered"
eq "$(count "$JOB" single)" 1 "copy Jobs"
env_of() { q "$JOB | .spec.template.spec.containers[0].env[] | select(.name == \"$1\") | .value" single; }
mkdir -p "$TMP/bin" "$TMP/sa" "$TMP/run"
printf 'token' > "$TMP/sa/token"; : > "$TMP/sa/ca.crt"
q "$JOB | .spec.template.spec.containers[0].command[2]" single \
  | sed -e "s#/tmp/#$TMP/run/#g" -e "s#/var/run/secrets/kubernetes.io/serviceaccount/#$TMP/sa/#g" > "$TMP/sync.sh"
# The stub answers the Job's three calls by method and URL and logs each.
cat > "$TMP/bin/curl" <<'STUB'
#!/bin/sh
o=/dev/null; m=GET; d=""; u=""
while [ $# -gt 0 ]; do
  case "$1" in
    -o) o="$2"; shift 2 ;;
    -X) m="$2"; shift 2 ;;
    --data) d="$2"; shift 2 ;;
    -w|-H|--cacert) shift 2 ;;
    -s) shift ;;
    *) u="$1"; shift ;;
  esac
done
printf '%s %s %s\n' "$m" "$u" "$d" >> "$STUB_LOG"
case "$m $u" in
  "GET "*/secrets/harbor-pg-app) printf '{"data":{"password":"%s","username":"aGFyYm9y"}}' "$SRC_B64" > "$o"; code=200 ;;
  "PATCH "*/secrets/harbor-database-secret) code="$PATCH_CODE"; printf '{}' > "$o" ;;
  "POST "*/namespaces/harbor/secrets) code="$POST_CODE"; printf '{}' > "$o" ;;
  *) code=500; printf '{}' > "$o" ;;
esac
printf '%s' "$code"
STUB
chmod +x "$TMP/bin/curl"
SRC_B64="$(printf 'db-pass-7' | base64)"
run_sync() {
  : > "$TMP/calls"
  env PATH="$TMP/bin:$PATH" STUB_LOG="$TMP/calls" SRC_B64="$SRC_B64" PATCH_CODE="$1" POST_CODE="$2" \
    SOURCE_SECRET="$(env_of SOURCE_SECRET)" DEST_SECRET="$(env_of DEST_SECRET)" NAMESPACE="$(env_of NAMESPACE)" \
    sh "$TMP/sync.sh" > "$TMP/sync.out" 2>&1
}
run_sync 404 201 || { cat "$TMP/sync.out" >&2; fail "absent Secret: the Job failed"; }
eq "$(grep -c '^POST ' "$TMP/calls")" 1 "absent Secret: creates"
grep '^POST ' "$TMP/calls" | cut -d' ' -f3- > "$TMP/body.json"
eq "$(yq -p json -oy '.metadata.namespace + "/" + .metadata.name + " " + .type' "$TMP/body.json")" "harbor/harbor-database-secret Opaque" "created Secret"
eq "$(yq -p json -oy '.data.password + " " + .data.HARBOR_DATABASE_PASSWORD' "$TMP/body.json")" "$SRC_B64 $SRC_B64" "created Secret's keys"
run_sync 200 500 || { cat "$TMP/sync.out" >&2; fail "present Secret: the Job failed"; }
eq "$(cut -d' ' -f1 "$TMP/calls" | tr '\n' ' ')" "GET PATCH " "present Secret: patches only"
if run_sync 404 403; then fail "a refused create passed"; fi
echo "  PASS"

echo "[admin-password-store] ALL CASES PASS"
