#!/usr/bin/env bash
# bp-sso-bridge — no right in Keycloak's administration realm (#2914, ADR-0069).
#
# #2914 gave this reconciler the password of Keycloak's administrator, so that it
# could create the realm of an Organization. ADR-0069 gives that work to the
# organization-controller. This test holds what replaces the password:
#
#   1. nothing in the render names the administrator's credential, a password
#      grant, the client admin-cli or the endpoint that creates realms;
#   2. the chart renders no reflected Secret and declares no copy of
#      keycloak-admin;
#   3. the Deployment names the OpenBao role that reads this service account's
#      own values, and the script takes a token per realm of an Organization.
#
# app-registration-owner-guard.sh part (11) executes the token per realm.
#
# Refs #2914 #2744.
set -euo pipefail
CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
cd "$CHART_DIR"
helm="${HELM_BIN:-helm}"
fail=0
bad() { echo "FAIL: $*"; fail=1; }

"$helm" template . --set enabled=true >"$TMP/all.yaml"

# (1)
for word in KC_MASTER keycloak-admin catalyst-kc-master-admin-credentials \
  grant_type=password client_id=admin-cli 'admin/realms"' /realms/master; do
  if grep -F -- "$word" "$TMP/all.yaml" >/dev/null; then bad "(1) the render still holds $word"; fi
done

# (2) A ConfigMap is left out: the OpenBao listener CA reaches the namespace as a
# mirrored ConfigMap (SEC-330), never a Secret.
if yq 'select(.kind != "ConfigMap")' "$TMP/all.yaml" | grep "reflector.v1.k8s.emberstack.com" >/dev/null; then
  bad "(2) the chart renders a reflected Secret"
fi
[ "$(yq '.generatedSecrets | has("keycloak-admin")' values.yaml)" = false ] \
  || bad "(2) generatedSecrets still declares keycloak-admin"

# (3)
role="$(yq 'select(.kind == "Deployment") | .spec.template.spec.containers[].env[] | select(.name == "OPENBAO_WORKLOAD_ROLE") | .value' "$TMP/all.yaml")"
[ "$role" = workload ] || bad "(3) OPENBAO_WORKLOAD_ROLE is '$role', want workload"
grep -F 'mint_kc_realm_token() {' "$TMP/all.yaml" >/dev/null || bad "(3) mint_kc_realm_token is missing"

if [ "$fail" -ne 0 ]; then
  echo "=== g117-fu-2914-master-realm-dual-token: FAIL ==="
  exit 1
fi
echo "=== g117-fu-2914-master-realm-dual-token: PASS ==="
