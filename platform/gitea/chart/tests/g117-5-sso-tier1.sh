#!/usr/bin/env bash
# bp-gitea — G117.5 #2744 Tier-1 silent-SSO wiring of the sign-on reconciler.
#
# Verifies:
#   1. The reconcile script keeps the --auto-discover-url codepath, public
#      discovery URL first (#3150).
#   2. The reconciler resolves the live gitea Pod by label selector, never the
#      hard-coded pod/gitea-0 (#2818).
#
# SEC-342 removed the ExternalSecret gitea-oauth-source-credentials and the
# sso.idpHint it carried in its authorize_url key, which the reconciler never
# read (gitea's openidConnect provider builds the authorize URL from the
# discovery document; the realm's defaultProvider binding gives silent SSO).
# How the client id and secret reach the reconciler is asserted by
# sso-mounted-render.sh.

set -euo pipefail

chart_dir="$(cd "$(dirname "$0")/.." && pwd)"
helm="${HELM_BIN:-helm}"
tmpdir="$(mktemp -d)"
trap 'rm -rf "${tmpdir}"' EXIT

"$helm" dependency build "$chart_dir" >/dev/null 2>&1 || true

"$helm" template smoke "$chart_dir" --set sso.sovereignFqdn=smoke.omani.works 2>/dev/null > "${tmpdir}/default.yaml"
grep -q "^kind: Deployment" "${tmpdir}/default.yaml" || { echo "FAIL: the render is empty" >&2; exit 1; }

echo "[g117-5-sso-tier1] Case 1: the reconciler renders the public-first --auto-discover-url codepath"
if ! grep -q 'auto-discover-url' "${tmpdir}/default.yaml"; then
  echo "FAIL: the reconciler does not render the --auto-discover-url codepath" >&2
  exit 1
fi
if ! grep -q 'value: "https://auth.smoke.omani.works/realms/sovereign/.well-known/openid-configuration"' "${tmpdir}/default.yaml"; then
  echo "FAIL: PUBLIC_DISCOVER_URL is not the public discovery URL of the sovereign realm" >&2
  exit 1
fi
echo "  PASS"

# Case 2 (G117.E2E-B1 #2818): post-upgrade hook must NOT hard-code
# pod/gitea-0 — upstream gitea 10.5.0 renders a Deployment, not a
# StatefulSet, so the index-name lookup never matches and the hook
# times out. Job must instead resolve the live Pod by label selector.
echo "[g117-5-sso-tier1] Case 2: sso-configure reconciler does not hard-code pod/gitea-0"
if grep -q 'pod/gitea-0\|exec.*gitea-0' "${tmpdir}/default.yaml"; then
  echo "FAIL: sso-configure reconciler still references the hard-coded pod/gitea-0 name." >&2
  echo "  upstream gitea 10.5.0 renders a Deployment; pod is gitea-<rs-hash>-<id>." >&2
  exit 1
fi
if ! grep -q 'name: POD_SELECTOR' "${tmpdir}/default.yaml"; then
  echo "FAIL: configure-oauth Job missing POD_SELECTOR env var (label-based discovery)." >&2
  exit 1
fi
if ! grep -q 'app.kubernetes.io/name=gitea,app.kubernetes.io/instance=' "${tmpdir}/default.yaml"; then
  echo "FAIL: POD_SELECTOR does not carry the canonical gitea label selector." >&2
  exit 1
fi
echo "  PASS"

# Case 3 (ACC-639): a sign-in never takes over an existing local account
# without that account's own password.
echo "[g117-5-sso-tier1] Case 3: account linking asks for the account's password"
if ! grep -q 'ACCOUNT_LINKING=login' "${tmpdir}/default.yaml"; then
  echo "FAIL: oauth2_client.ACCOUNT_LINKING is not login." >&2
  exit 1
fi
echo "  PASS"

echo "[bp-gitea G117.5 Tier-1 SSO] All cases PASS"
