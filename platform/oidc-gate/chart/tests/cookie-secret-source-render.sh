#!/usr/bin/env bash
# bp-oidc-gate — the source of the cookie secret (SEC-223).
#
# Per instance, the cookie secret and the client secret come from the sign-on
# bundle sso/<realm>/<clientId> of bp-sso-bridge (cookie_secret is drawn once
# per client and kept in Keycloak, SEC-222), through the one ExternalSecret
# oidc-gate-<name>-oidc, which names register entry oidc-gate-oidc; the gate
# reads both from that Secret. The chart renders no Secret of its own. Two
# instances render together, one with its own clientId, so a value that leaks
# between them fails too.
set -euo pipefail

chart_dir="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
cat >"$tmp/values.yaml" <<'YAML'
sovereignFQDN: smoke.example.com
instances:
  - name: alpha
    upstream: http://alpha.default.svc.cluster.local:80
  - name: beta
    clientId: beta-client
    upstream: http://beta.default.svc.cluster.local:80
YAML
"${HELM_BIN:-helm}" template oidc-gate "$chart_dir" --namespace oidc-gate \
  -a external-secrets.io/v1beta1 -f "$tmp/values.yaml" >"$tmp/render.yaml"

# doc <kind> <name>: that document of the render.
doc() {
  awk -v kind="$1" -v want="$2" '
    function flush() { if (k && hit) printf "%s", buf; buf = ""; k = 0; hit = 0 }
    /^---/ { flush(); next }
    { buf = buf $0 "\n" }
    $0 == "kind: " kind { k = 1 }
    /^  name: / { n = $2; gsub(/"/, "", n); if (n == want) hit = 1 }
    END { flush() }
  ' "$tmp/render.yaml"
}

fails=0
check() { if [ "$2" = ok ]; then echo "  PASS $1"; else echo "  FAIL $1"; fails=$((fails + 1)); fi; }

n="$(grep -c '^kind: Secret$' "$tmp/render.yaml" || true)"
[ "$n" = 0 ] && r=ok || r=no
check "the chart renders no Secret of its own (got ${n})" "$r"

for pair in alpha:alpha beta:beta-client; do
  name="${pair%%:*}" cid="${pair#*:}"
  es="$(doc ExternalSecret "oidc-gate-${name}-oidc")"
  ann="$(grep -c -x -F '    secrets.openova.io/register-id: "oidc-gate-oidc"' <<<"$es" || true)"
  [ "$ann" = 1 ] && r=ok || r=no
  check "${name}: the ExternalSecret names register entry oidc-gate-oidc" "$r"
  got="$(awk '/^    - secretKey: / { s = $3 } /^        key: / { k = $2 } /^        property: / { print s "|" k "|" $2 }' <<<"$es" | tr '\n' ' ')"
  want="client_secret|\"sso/sovereign/${cid}\"|client_secret cookie_secret|\"sso/sovereign/${cid}\"|cookie_secret "
  [ "$got" = "$want" ] && r=ok || r=no
  check "${name}: both values read bundle sso/sovereign/${cid} (got: ${got})" "$r"
  tpl="$(grep -c -x -F -e '        client-secret: "{{ .client_secret }}"' -e '        cookie-secret: "{{ .cookie_secret }}"' <<<"$es" || true)"
  [ "$tpl" = 2 ] && r=ok || r=no
  check "${name}: the Secret's keys client-secret and cookie-secret hold those values" "$r"
  dep="$(doc Deployment "oidc-gate-${name}")"
  env="$(awk '/^            - name: OAUTH2_PROXY_/ { v = $3 } /^                  name: / { s = $2 } /^                  key: / { print v "|" s "|" $2 }' <<<"$dep" | tr '\n' ' ')"
  want="OAUTH2_PROXY_CLIENT_SECRET|\"oidc-gate-${name}-oidc\"|client-secret OAUTH2_PROXY_COOKIE_SECRET|\"oidc-gate-${name}-oidc\"|cookie-secret "
  [ "$env" = "$want" ] && r=ok || r=no
  check "${name}: the gate reads both from Secret oidc-gate-${name}-oidc (got: ${env})" "$r"
done

if [ "$fails" -ne 0 ]; then
  echo "[bp-oidc-gate SEC-223 cookie secret] FAIL"
  exit 1
fi
echo "[bp-oidc-gate SEC-223 cookie secret] All cases PASS"
