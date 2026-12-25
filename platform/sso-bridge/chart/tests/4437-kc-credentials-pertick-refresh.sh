#!/usr/bin/env bash
# bp-sso-bridge — #4437 render test: the reconcile loop re-reads the
# keycloak credentials Secret EACH TICK so a reflected `addr`/`client-secret`
# change is picked up WITHOUT a pod roll.
#
# LIVE RCA (omantel.biz dep 4635277cae4ffed9): grafana 2/3
# CreateContainerConfigError → 503 because `grafana-sso-oidc-credentials`
# never materialised — its chart ExternalSecret reported
# `SecretSyncedError: Secret does not exist` for OpenBao `sso/grafana`, which
# bp-sso-bridge never seeded because it was `skipping tick (no KC token)`
# every tick with `Could not resolve host:
# keycloak-x-keycloak-x-mgmt-vcluster.mgmt.svc`. #4325/#4347 de-vclustered
# keycloak back to host ns `keycloak`; bp-keycloak re-emitted the corrected
# `addr`, but KC_ADDR is a secretKeyRef ENV snapshot that never hot-reloads,
# so the long-lived reconciler kept the stale dead host. The fix re-reads the
# live Secret each tick + re-homes the stale `mgmt` egress NetworkPolicy
# namespaces to the host namespaces.
#
# SEC-224: the credentials are files mounted from this namespace's own
# Secrets (the seed Job of bp-keycloak writes them); the tick re-reads the
# files, which the kubelet refreshes in place.
#
# Pure render test (helm template) — no cluster needed.
set -euo pipefail

CHART_DIR="$(cd "$(dirname "$0")/.." && pwd)"
RENDER="$(helm template sso-bridge "$CHART_DIR" --set enabled=true)"

fail() { echo "[4437-kc-credentials-pertick-refresh] FAIL: $1" >&2; exit 1; }

# Here-strings (<<<), NOT `echo | grep -q` — see 3646 test for the SIGPIPE
# rationale on >64KB renders.

# 1. The reconcile script defines refresh_kc_credentials().
grep -q 'refresh_kc_credentials() {' <<<"$RENDER" \
  || fail "refresh_kc_credentials() function not present in reconcile.sh"

# 2. It is CALLED in the main loop BEFORE mint_kc_token (so the live Secret
#    is re-read before the token mint each tick).
SCRIPT="$(awk '/refresh_kc_credentials$/{print "CALL"} /mint_kc_token \|\| \{ warn "skipping tick/{print "MINT"}' <<<"$RENDER")"
# The first non-definition occurrence must be the bare call, and it must
# precede the loop's mint_kc_token guard.
CALL_LINE="$(grep -n '^      refresh_kc_credentials$' <<<"$RENDER" | sed -n 1p | cut -d: -f1)"
MINT_LINE="$(grep -n 'mint_kc_token || { warn "skipping tick' <<<"$RENDER" | sed -n 1p | cut -d: -f1)"
[ -n "$CALL_LINE" ] || fail "refresh_kc_credentials is never CALLED in the loop"
[ -n "$MINT_LINE" ] || fail "mint_kc_token loop guard not found"
[ "$CALL_LINE" -lt "$MINT_LINE" ] \
  || fail "refresh_kc_credentials must be called BEFORE mint_kc_token (call=$CALL_LINE mint=$MINT_LINE)"

# 3. SEC-224: the refresh reads the two mounted files each tick, and the
#    script reads no Secret through the API.
grep -qF 'csec="$(cat "${KC_SA_CREDENTIAL_FILE}"' <<<"$RENDER" \
  || fail "refresh does not read the client secret from \${KC_SA_CREDENTIAL_FILE}"
grep -qF 'mpass="$(cat "${KC_MASTER_CREDENTIAL_FILE}"' <<<"$RENDER" \
  || fail "refresh does not read the master password from \${KC_MASTER_CREDENTIAL_FILE}"
if grep -qiE 'get secrets? ' <<<"$RENDER"; then
  fail "the reconciler still reads a Secret through the API"
fi

# 4. SEC-224: the Deployment names the file paths, mounts the two Secrets of
#    its own namespace there, and carries no secretKeyRef; the ClusterRole
#    grants no Secret right.
DEPLOY="$(helm template sso-bridge "$CHART_DIR" --set enabled=true --show-only templates/deployment.yaml)"
grep -A1 'name: KC_SA_CREDENTIAL_FILE' <<<"$DEPLOY" | grep -F 'value: /var/run/secrets/catalyst-api-server/client-secret' >/dev/null \
  || fail "KC_SA_CREDENTIAL_FILE does not name the mounted catalyst-api-server file"
grep -A1 'name: KC_MASTER_CREDENTIAL_FILE' <<<"$DEPLOY" | grep -F 'value: /var/run/secrets/keycloak-admin/password' >/dev/null \
  || fail "KC_MASTER_CREDENTIAL_FILE does not name the mounted keycloak-admin file"
for s in catalyst-api-server keycloak-admin; do
  # The mount path of the volume made from Secret ${s}, paired by volume name.
  m="$(S="$s" yq '.spec.template.spec as $p | $p.volumes[] | select(.secret.secretName == strenv(S)) | .name as $v | $p.containers[].volumeMounts[] | select(.name == $v) | .mountPath' <<<"$DEPLOY")"
  [ "$m" = "/var/run/secrets/${s}" ] || fail "the volume from the Secret ${s} is mounted at '${m}', not /var/run/secrets/${s}"
done
if grep -q 'secretKeyRef' <<<"$DEPLOY"; then
  fail "the Deployment still reads a credential through a secretKeyRef env"
fi
RBAC="$(helm template sso-bridge "$CHART_DIR" --set enabled=true --show-only templates/rbac.yaml)"
if grep -q '"secrets"' <<<"$RBAC"; then
  fail "the ClusterRole still grants a Secret right"
fi

# 5. The egress NetworkPolicy targets the DE-VCLUSTERED host namespaces
#    (keycloak / openbao), NOT the dead `mgmt` vCluster namespace — once
#    KC_ADDR is corrected, Cilium egress must allow that namespace or the
#    traffic is policy-dropped.
NP_BLOCK="$(awk '/^kind: NetworkPolicy$/{c=1} c{print} c&&/^---/{c=0}' <<<"$RENDER")"
grep -q 'kubernetes.io/metadata.name: "keycloak"' <<<"$NP_BLOCK" \
  || fail "egress NetworkPolicy does not allow the host ns 'keycloak'"
grep -q 'kubernetes.io/metadata.name: "openbao"' <<<"$NP_BLOCK" \
  || fail "egress NetworkPolicy does not allow the host ns 'openbao'"
if grep -q 'kubernetes.io/metadata.name: "mgmt"' <<<"$NP_BLOCK"; then
  fail "egress NetworkPolicy still targets the dead 'mgmt' vCluster namespace (post-#4325 it must be keycloak/openbao)"
fi

echo "[4437-kc-credentials-pertick-refresh] PASS"
