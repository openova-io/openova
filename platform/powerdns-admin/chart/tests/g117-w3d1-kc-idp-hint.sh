#!/usr/bin/env bash
# bp-powerdns-admin — G117.5 W3.D1 #2744 kc_idp_hint chart-local override.
#
# Verifies that OIDC_OAUTH_AUTHORIZE_URL of the PowerDNS-Admin container
# carries the `?kc_idp_hint=catalyst-pin` query suffix. Pre-this-fix, PDA's
# OIDC_OAUTH_AUTO_CONFIGURE=True silently consumed the discovery doc and never
# injected the hint — fresh-prov logins still bounced to KC's
# username/password form when the realm-side IDR defaultProvider was not yet
# bound or had drifted. Since SEC-345 the URL is a plain value of the
# Deployment (no Secret holds the sign-on settings), derived from
# sso.sovereignFqdn, sso.realm and sso.idpHint.

set -euo pipefail

chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
helm="${HELM_BIN:-helm}"

# The chart's one dependency, the library platform/secrets-lib (SEC-236), is
# built into charts/ by the caller first (CI: chart-tests-pr.yaml step "Helm
# dependency build"), as for every chart that declares dependencies.

ctr='[select(.kind == "Deployment")] | .[0].spec.template.spec.containers[] | select(.name == "powerdns-admin")'
oidc="https://auth.smoke.example.com/realms/sovereign/protocol/openid-connect"

# Render with sso.enabled=true (default in values.yaml).
out=$("$helm" template smoke "$chart_dir" \
  --set sso.sovereignFqdn=smoke.example.com \
  --set gateway.host=pdns-admin.smoke.example.com)

# ── Case 1: OIDC_OAUTH_AUTHORIZE_URL carries kc_idp_hint=catalyst-pin ────
echo "[g117-w3d1-kc-idp-hint] Case 1: OIDC_OAUTH_AUTHORIZE_URL appends ?kc_idp_hint=catalyst-pin"
got="$(yq ea "${ctr}"' | [.env[] | select(.name == "OIDC_OAUTH_AUTHORIZE_URL") | .value] | to_json(0)' - <<<"$out")"
want="[\"${oidc}/auth?kc_idp_hint=catalyst-pin\"]"
if [ "$got" != "$want" ]; then
  echo "FAIL: OIDC_OAUTH_AUTHORIZE_URL is $got, want $want" >&2
  exit 1
fi
echo "  PASS"

# ── Case 2: the hint is the value sso.idpHint (regression guard) ─────────
echo "[g117-w3d1-kc-idp-hint] Case 2: sso.idpHint sets the hint; empty sets none"
other=$("$helm" template smoke "$chart_dir" \
  --set sso.sovereignFqdn=smoke.example.com --set sso.idpHint=other-idp)
none=$("$helm" template smoke "$chart_dir" \
  --set sso.sovereignFqdn=smoke.example.com --set sso.idpHint=)
got="$(yq ea "${ctr}"' | .env[] | select(.name == "OIDC_OAUTH_AUTHORIZE_URL") | .value' - <<<"$other") $(yq ea "${ctr}"' | .env[] | select(.name == "OIDC_OAUTH_AUTHORIZE_URL") | .value' - <<<"$none")"
want="${oidc}/auth?kc_idp_hint=other-idp ${oidc}/auth"
if [ "$got" != "$want" ]; then
  echo "FAIL: the authorize URLs are [$got], want [$want]" >&2
  exit 1
fi
echo "  PASS"

echo "[bp-powerdns-admin G117.5 W3.D1 kc_idp_hint] All cases PASS"
