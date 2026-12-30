#!/usr/bin/env bash
# mounted-inputs.sh — SEC-343: the pods of bp-harbor read the sign-on client
# bundle and the admin password as files that the Secrets Store CSI driver
# mounts from OpenBao; none of them mounts a Secret.
#
# Case 1  one region: the sign-on configurer, the pull-robot,
#         registry-projects and release-sync-login Jobs and the proxy-cache
#         check each run as their own account and mount volume harbor-admin
#         from SecretProviderClass
#         <account>-admin, which reads key password of
#         mounted/data/harbor/sa/<account>/harbor-admin/e1 as the file
#         HARBOR_ADMIN_PASSWORD; the configurer mounts client_id and
#         client_secret of mounted/data/harbor/shared/sso-oidc/e1 (class
#         harbor-sso); the birth Job copies Secret harbor-admin to the five
#         paths, this region only; the only pod that mounts a Secret is that
#         birth Job; no ExternalSecret but harbor-admin, no Role of the
#         configurer. In Cases 1 to 3 the three one-shot readers (pull-robot,
#         registry-projects, release-sync-login) never give up: no deadline,
#         no end to the retries, and one Pod that is restarted; the password
#         they mount can come hours late.
# Case 2  primary of two regions: the copies reach this region only (the
#         PushSecret carries the value to the peer).
# Case 3  follower: the birth Job only copies the five paths, with no
#         deadline; no seed Job; the readers' classes render as in Case 1.
# Case 4  refused: generatedSecrets.harbor-admin.mountedCopies set in values.
#
# Usage: bash tests/mounted-inputs.sh [CHART_DIR]   (helm 3, yq v4)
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
render() {
  out="$1"; shift
  helm template harbor . --namespace harbor --set sso.sovereignFqdn=t01.omani.works \
    --set pullRobot.host=registry.t01.omani.works --set pullRobot.originHost=ghcr.io "$@" > "$TMP/$out.yaml"
}
q() { yq "$1" "$TMP/$2.yaml"; }
count() { yq ea "[$1] | length" "$TMP/$2.yaml"; }
regions() { printf 'secretRegions:\n  selfRegion: "%s"\n  regions: %s\n' "$1" "'[\"r1\",\"r2\"]'" > "$TMP/$2.values"; }
# The kind and name of every document that holds a line of a Secret volume
# naming harbor-admin or the former sign-on Secret.
secret_volumes() {
  awk '/^kind: /{k = $2} /^metadata:/{m = 1} m && /^  name: /{n = $2; m = 0}
       /^ +secretName: (harbor-admin|harbor-sso-oidc-credentials)$/{print k " " n}' "$TMP/$1.yaml" | sort -u
}
PLAN='select(.kind == "ConfigMap" and (.metadata.name | test("-secrets-birth-[0-9a-f]{10}$"))) | .data.plan'
BIRTH='select(.kind == "Job" and (.metadata.name | test("-secrets-birth-[0-9a-f]{10}$")))'
SEED='select(.kind == "Job" and (.metadata.name | test("-secrets-seed-[0-9a-f]{10}$")))'
ONE_SHOT="harbor-pull-robot harbor-registry-projects harbor-release-sync-login"
READERS="harbor-sso-configure harbor-pull-robot harbor-registry-projects harbor-proxy-cache-integrity harbor-release-sync-login"
copy_plan() {
  i=0
  for sa in $READERS; do
    printf 'harbor/sa/%s/harbor-admin/e1 0 0 /etc/secrets-birth/copy-%d/password self\n' "$sa" "$i"
    i=$((i + 1))
  done
}
# spec <account>: the pod spec of the reader that runs as that account.
spec() {
  case "$1" in
    harbor-sso-configure) echo 'select(.kind == "Deployment" and .metadata.name == "harbor-sso-configure") | .spec.template.spec' ;;
    harbor-proxy-cache-integrity) echo 'select(.kind == "CronJob" and .metadata.name == "harbor-proxy-cache-integrity") | .spec.jobTemplate.spec.template.spec' ;;
    *) echo "select(.kind == \"Job\" and (.metadata.name | test(\"^$1-[0-9a-f]{8}\$\"))) | .spec.template.spec" ;;
  esac
}
readers() {
  for sa in $READERS; do
    S="$(spec "$sa")"
    eq "$(count "$S" "$1")" 1 "$1: pods of $sa"
    eq "$(q "$S | .serviceAccountName" "$1")" "$sa" "$1: account of $sa"
    eq "$(q "$S | .volumes[] | select(.name == \"harbor-admin\") | .csi.driver + \" \" + .csi.volumeAttributes.secretProviderClass" "$1")" \
      "secrets-store.csi.k8s.io $sa-admin" "$1: volume harbor-admin of $sa"
    eq "$(q "$S | .volumes[] | select(has(\"secret\")) | .name" "$1")" "" "$1: Secret volumes of $sa"
    C="select(.kind == \"SecretProviderClass\" and .metadata.name == \"$sa-admin\") | .spec"
    eq "$(q "$C | .provider + \" \" + .parameters.roleName + \" \" + .parameters.audience" "$1")" "openbao workload openbao" "$1: class $sa-admin"
    eq "$(q "$C | .parameters.objects" "$1")" \
      "$(printf -- '- objectName: HARBOR_ADMIN_PASSWORD\n  secretPath: mounted/data/harbor/sa/%s/harbor-admin/e1\n  secretKey: password' "$sa")" \
      "$1: objects of class $sa-admin"
  done
  for sa in $ONE_SHOT; do
    J="select(.kind == \"Job\" and (.metadata.name | test(\"^$sa-[0-9a-f]{8}\$\"))) | .spec"
    eq "$(count "$J" "$1")" 1 "$1: Jobs of $sa"
    eq "$(q "$J | .activeDeadlineSeconds" "$1")" null "$1: deadline of the Job of $sa"
    eq "$(q "$J | .template.spec.activeDeadlineSeconds" "$1")" null "$1: deadline of the Pod of $sa"
    eq "$(q "$J | .backoffLimit" "$1")" 2147483647 "$1: retries of the Job of $sa"
    eq "$(q "$J | .template.spec.restartPolicy" "$1")" OnFailure "$1: restart policy of the Job of $sa"
  done
  eq "$(q "$(spec harbor-sso-configure) | .volumes[] | select(.name == \"sso-creds\") | .csi.volumeAttributes.secretProviderClass" "$1")" \
    harbor-sso "$1: volume sso-creds of the configurer"
  eq "$(q 'select(.kind == "SecretProviderClass" and .metadata.name == "harbor-sso") | .spec.parameters.objects' "$1")" \
    "$(printf -- '- objectName: client_id\n  secretPath: mounted/data/harbor/shared/sso-oidc/e1\n  secretKey: client_id\n- objectName: client_secret\n  secretPath: mounted/data/harbor/shared/sso-oidc/e1\n  secretKey: client_secret')" \
    "$1: objects of class harbor-sso"
}

echo "[mounted-inputs] Case 1: one region"
render single
readers single
eq "$(q "$PLAN" single)" "$(copy_plan)" "birth plan"
eq "$(count "$BIRTH" single)" 1 "birth Jobs"
eq "$(secret_volumes single)" "Job $(q "$BIRTH | .metadata.name" single)" "documents with a Secret volume of harbor-admin or the sign-on Secret"
eq "$(q 'select(.kind == "ExternalSecret") | .metadata.name' single)" harbor-admin "ExternalSecrets"
eq "$(count 'select(.kind == "Role" and .metadata.name == "harbor-sso-configure")' single)" 0 "Roles of the configurer"
eq "$(grep -c -F harbor-sso-oidc-credentials "$TMP/single.yaml" || true)" 0 "lines naming harbor-sso-oidc-credentials"
echo "  PASS"

echo "[mounted-inputs] Case 2: primary of two regions"
regions r1 primary
render primary -f "$TMP/primary.values"
readers primary
eq "$(q "$PLAN" primary)" "$(copy_plan)" "birth plan of the primary"
eq "$(yq ea "[$BIRTH | .spec.template.spec.containers[0].env[] | select(.name == \"SELF_REGION\" or .name == \"PEERS\") | .name + \"=\" + .value] | join(\" \")" "$TMP/primary.yaml")" \
  "SELF_REGION=r1 PEERS=" "the primary's birth Job logs in at no peer"
eq "$(q 'select(.kind == "PushSecret") | .metadata.name' primary)" harbor-admin-e1 "PushSecrets of the primary"
echo "  PASS"

echo "[mounted-inputs] Case 3: follower"
regions r2 follower
render follower -f "$TMP/follower.values" --set crossRegion.role=secondary
readers follower
eq "$(q "$PLAN" follower)" "$(copy_plan)" "birth plan of the follower"
eq "$(count "$BIRTH" follower)" 1 "birth Jobs of the follower"
eq "$(q "$BIRTH | .spec.activeDeadlineSeconds" follower)" null "deadline of the follower's birth Job"
eq "$(count "$SEED" follower)" 0 "seed Jobs of the follower"
eq "$(secret_volumes follower)" "Job $(q "$BIRTH | .metadata.name" follower)" "follower: documents with a Secret volume"
echo "  PASS"

echo "[mounted-inputs] Case 4: refused input"
if helm template harbor . --namespace harbor --set 'generatedSecrets.harbor-admin.mountedCopies[0].serviceAccount=other' > "$TMP/refused.out" 2>&1; then
  fail "rendered with generatedSecrets.harbor-admin.mountedCopies set"
fi
grep -qF "generatedSecrets.harbor-admin.mountedCopies is set, but the chart names the copies itself" "$TMP/refused.out" \
  || fail "the refusal does not name mountedCopies: $(cat "$TMP/refused.out")"
echo "  PASS"

echo "[mounted-inputs] ALL CASES PASS"
