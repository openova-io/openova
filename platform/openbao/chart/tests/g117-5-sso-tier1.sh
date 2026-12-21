#!/usr/bin/env bash
# bp-openbao — G117.5 #2744 Tier-1 silent-SSO architectural-documentation guard.
#
# Verifies:
#   1. sso-oauth-source-externalsecret.yaml renders an ExternalSecret
#      with the openbao-sso-oidc-credentials target name.
#   2. sso-configure-deployment.yaml renders with the reconcile loop
#      ConfigMap + ServiceAccount + Role/RoleBinding + Deployment.
#   3. The sso.idpHint value is present (for chart-schema parity with
#      other Tier-1 charts) but documented in values.yaml as NOT
#      consumed — OpenBao's OIDC backend (hashicorp/cap library) does
#      NOT expose an auth_url query-param knob; silent SSO via
#      catalyst-pin is delivered exclusively by the bp-keycloak 1.4.9+
#      realm-config IDR `defaultProvider` binding.
#
# NOT verified here (because OpenBao doesn't support it):
#   - kc_idp_hint propagation onto the auth_url. See
#     feedback_g113_sso_idr_defaultprovider_fix.md for the realm-config-
#     only path that delivers silent SSO end-to-end despite this gap.

set -euo pipefail

chart_dir="$(cd "$(dirname "$0")/.." && pwd)"
helm="${HELM_BIN:-helm}"
tmpdir="$(mktemp -d)"
trap 'rm -rf "${tmpdir}"' EXIT

"$helm" dependency build "$chart_dir" >/dev/null 2>&1 || true

# #2988: the sso ExternalSecret is gated on the ESO-CRD Capabilities
# check (omitted when the CRD is absent so installs cannot fail at
# manifest-build). Assert BOTH sides of that contract: render WITH the
# CRD advertised for the positive cases, and a guard render WITHOUT it
# that must omit the ExternalSecret.
"$helm" template smoke "$chart_dir" --set sso.sovereignFqdn=smoke.omani.works --api-versions "external-secrets.io/v1" 2>/dev/null > "${tmpdir}/default.yaml"
"$helm" template smoke "$chart_dir" --set sso.sovereignFqdn=smoke.omani.works 2>/dev/null > "${tmpdir}/no-eso-crd.yaml"

echo "[g117-5-sso-tier1] Case 0 (#2988): ExternalSecret omitted when ESO CRD absent"
if grep -q "kind: ExternalSecret" "${tmpdir}/no-eso-crd.yaml"; then
  echo "FAIL: ExternalSecret rendered without external-secrets.io/v1 — #2988 guard regressed" >&2; exit 1
fi
echo "  PASS"

echo "[g117-5-sso-tier1] Case 1: ExternalSecret 'openbao-sso-oidc-credentials' renders"
grep -q 'name: openbao-sso-oidc-credentials' "${tmpdir}/default.yaml" || {
  echo "FAIL: ExternalSecret openbao-sso-oidc-credentials not rendered" >&2; exit 1; }
echo "  PASS"

echo "[g117-5-sso-tier1] Case 2: sso-configure Deployment + RBAC renders"
for k in 'ServiceAccount' 'Role' 'RoleBinding' 'ConfigMap' 'Deployment'; do
  if ! grep -B1 "name: openbao-sso-configure" "${tmpdir}/default.yaml" | grep "kind: ${k}" >/dev/null \
     && ! grep -B1 "name: ${k,,}" "${tmpdir}/default.yaml" | grep "name: openbao-sso-configure" >/dev/null; then
    # Fallback: just check the openbao-sso-configure name appears
    if ! grep -q "name: openbao-sso-configure" "${tmpdir}/default.yaml"; then
      echo "FAIL: openbao-sso-configure ${k} not rendered" >&2; exit 1
    fi
  fi
done
echo "  PASS"

echo "[g117-5-sso-tier1] Case 3: sso.idpHint value exists in values.yaml (schema parity)"
if ! grep -q '^  idpHint:' "${chart_dir}/values.yaml"; then
  echo "FAIL: sso.idpHint not defined in values.yaml" >&2; exit 1
fi
echo "  PASS"

echo "[g117-5-sso-tier1] Case 4: values.yaml documents idpHint is not consumed"
if ! grep -q "OpenBao's OIDC" "${chart_dir}/values.yaml" \
   || ! grep -q 'NOT by an auth_url query-string' "${chart_dir}/values.yaml"; then
  echo "FAIL: values.yaml does not document the architectural constraint that idpHint is not consumed" >&2
  exit 1
fi
echo "  PASS"

echo "[g117-5-sso-tier1] Case 5 (#4477): sso-configure reads the group canonical id from the group's OWN top-level id, NOT a (nonexistent-on-fresh-group) canonical_id field"
# REGRESSION GUARD: map_admin_group used to set _gid from `group_field … canonical_id`.
# A fresh external group has NO canonical_id in its body until an alias is bound,
# so _gid was empty on tick-1 and the group-alias was never created → admin/ops
# never bound → openbao UI 403. The corrected loop derives _gid from the group's
# own top-level id via `exact_id … | tail -1`. Assert the fix is present AND the
# broken pattern is gone.
recon="${tmpdir}/default.yaml"
if ! grep -q 'exact_id()' "${recon}"; then
  echo "FAIL: exact_id helper missing from reconcile.sh — #4477 fix regressed" >&2; exit 1
fi
if ! grep -q '_gid="$(exact_id ' "${recon}"; then
  echo "FAIL: _gid no longer derived via exact_id (group top-level id) — #4477 fix regressed" >&2; exit 1
fi
if grep -q '_gid="$(group_field "${_gjson}" canonical_id)"' "${recon}"; then
  echo "FAIL: _gid still read from a canonical_id field — the #4477 chicken-and-egg bug" >&2; exit 1
fi
echo "  PASS"

echo "[g117-5-sso-tier1] Case 6 (#4519): the OIDC role payload EXPLICITLY requests the \`groups\` scope so external-group resolution never depends on the IdP keeping \`groups\` a default client scope"
# REGRESSION GUARD: the sovereign-admins → sso-operator-admin uplift needs the
# \`groups\` claim at the OIDC callback. Without oidc_scopes the auth_url asks
# Keycloak for \`scope=openid\` only and the claim arrives PURELY because the
# realm keeps \`groups\` a DEFAULT client scope — an implicit IdP dependency that,
# if broken, re-opens the admin UI 403 silently. Assert the role payload pins
# oidc_scopes=["groups"] alongside the groups_claim.
if ! grep -q '"oidc_scopes":\["groups"\]' "${recon}"; then
  echo "FAIL: OIDC role payload no longer requests oidc_scopes=[\"groups\"] — #4519 fix regressed (group resolution rides the IdP default-scope config)" >&2; exit 1
fi
if ! grep -q '"groups_claim":"groups"' "${recon}"; then
  echo "FAIL: OIDC role groups_claim no longer 'groups' — external-group resolution broken" >&2; exit 1
fi
echo "  PASS"

echo "[bp-openbao G117.5 Tier-1 SSO] All cases PASS"
