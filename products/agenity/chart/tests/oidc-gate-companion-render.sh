#!/usr/bin/env bash
# bp-agenity — #4553/#4556 oidc-gate companion render audit.
#
# Every per-Org agenity install must AUTOMATICALLY get a chart-managed
# bp-oidc-gate companion in front of its host (zero-click SSO + spaTokenSeed
# no-paste landing) — NOT the acme walk's hand-created drift-disabled live
# instance. This test asserts the durable contract:
#
#   1. GATED install (hostname set, oidcGate.enabled default true):
#      - the gate's resource set renders (oauth2-proxy Deployment, Service,
#        AppRegistration ConfigMap, ExternalSecret, HTTPRoute);
#      - the cookie secret arrives via that SAME ExternalSecret bundle and is
#        consumed by the Deployment — never chart-minted, which would generate
#        it independently per region (#5416 / PRINCIPLES.md A16);
#      - the gate's HTTPRoute carries the #4556 spaTokenSeed Exact `/` ->
#        /app/?token=sso 302 redirect, as the FIRST rule and without a scheme
#        (with one the gateway never serves it over HTTPS, AIP-619);
#      - the oauth2-proxy --upstream points at the agenity Service;
#      - the client id derives `agenity-<slug>` from the host;
#      - EXACTLY ONE HTTPRoute renders (the gate's) — the chart's OWN route is
#        SUPPRESSED (two routes on one host is undefined routing);
#      - a gateway-ingress CiliumNetworkPolicy admits the `ingress` entity.
#   2. NON-gated install (oidcGate.enabled=false): NO gate resources; the
#      chart's OWN HTTPRoute renders with the bare-root -> /app/ redirect.
#   3. FAIL-CLOSED (no hostname, no sovereignFqdn): the gate renders nothing
#      (Inviolable Principle #4) — no oidc-gate-* resources.
#   4. clientId override is honoured.

set -euo pipefail

chart_dir="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
helm="${HELM_BIN:-helm}"

HOST=agenity.acme.omani.homes
FQDN=acme.omani.homes

render_gated() {
  "$helm" template agenity "$chart_dir" \
    --set "sovereignFqdn=$FQDN" \
    --set "httpRoute.hostnames[0]=$HOST" \
    --set "oidcGate.allowedGroups[0]=acme" \
    --api-versions "cilium.io/v2" \
    --api-versions "external-secrets.io/v1" \
    "$@" 2>/dev/null
}

# ── Case 1: gated install renders the full companion + suppresses own route ──
echo "[oidc-gate-companion] Case 1: gated per-Org install renders the gate + suppresses chart route"
g="$(render_gated)"

grep -qE 'name: "oidc-gate-agenity-acme"' <<<"$g"                  || { echo "FAIL: no gate Deployment/Service/HTTPRoute oidc-gate-agenity-acme" >&2; echo "$g" >&2; exit 1; }
grep -qE 'kind: Deployment' <<<"$g"                                   || { echo "FAIL: no gate Deployment" >&2; exit 1; }
grep -qE 'name: "oidc-gate-agenity-acme-sso-registration"' <<<"$g" || { echo "FAIL: no AppRegistration ConfigMap" >&2; exit 1; }
grep -qE 'sso.openova.io/app-registration: "agenity-acme"' <<<"$g" || { echo "FAIL: AppRegistration not labelled for bp-sso-bridge" >&2; exit 1; }
grep -qE 'kind: ExternalSecret' <<<"$g"                               || { echo "FAIL: no client-secret ExternalSecret (with external-secrets API)" >&2; exit 1; }
grep -qE 'key: "openova/apps/default/sso/sovereign/agenity-acme"' <<<"$g" || { echo "FAIL: ExternalSecret remoteRef not under the release namespace's own prefix" >&2; exit 1; }
store_ref="$(grep -A4 -E '^ *secretStoreRef:' <<<"$g")" || true
grep -qE 'kind: "?SecretStore"?$' <<<"$store_ref" || { echo "FAIL: ExternalSecret does not name the namespace's own SecretStore" >&2; exit 1; }
if grep -q 'vault-region1' <<<"$g"; then echo "FAIL: the render names the cluster-wide store vault-region1" >&2; exit 1; fi
# #5416 — the cookie secret is NO LONGER a chart-minted Secret. It is carried in
# the SAME bp-sso-bridge/OpenBao bundle as the client secret and delivered by the
# `-oidc` ExternalSecret, because a chart-minted value is generated INDEPENDENTLY
# PER REGION: both regions serve one hostname behind one VIP, so a cookie sealed
# in region A cannot be opened by region B and roughly half of all requests fail.
# That read as "flakiness" for a long time (see PRINCIPLES.md A16).
#
# So assert the WIRING, not a Secret name — it is a strictly stronger check:
#   (a) the `-oidc` ExternalSecret publishes a cookie-secret key,
#   (b) it resolves the shared bundle's cookie_secret property,
#   (c) the oauth2-proxy Deployment actually CONSUMES it from that Secret.
# (c) matters most: an unconsumed key would satisfy (a)+(b) while the Pod still
# read a per-region value — exactly the inert-copy trap hubble was carrying.
grep -qE 'cookie-secret: "\{\{ \.cookie_secret \}\}"' <<<"$g"         || { echo "FAIL: -oidc ExternalSecret template does not publish a cookie-secret key (#5416)" >&2; echo "$g" >&2; exit 1; }
grep -qE 'property: cookie_secret' <<<"$g"                            || { echo "FAIL: -oidc ExternalSecret does not resolve the shared bundle's cookie_secret (#5416)" >&2; exit 1; }
grep -qzE 'secretName: "oidc-gate-agenity-acme-oidc"[[:space:]]+defaultMode: 0440[[:space:]]+items:[[:space:]]+- key: client-secret[[:space:]]+path: client-secret[[:space:]]+- key: cookie-secret[[:space:]]+path: cookie-secret' <<<"$g" \
  || { echo "FAIL: the gate does not mount oidc-gate-agenity-acme-oidc#cookie-secret (#5416)" >&2; echo "$g" >&2; exit 1; }
grep -qE -- '--cookie-secret-file=/var/run/secrets/openova/cookie-secret$' <<<"$g" \
  || { echo "FAIL: the proxy does not read the mounted cookie secret (#5416)" >&2; echo "$g" >&2; exit 1; }
# Regression guard: no chart-minted per-region cookie value may come back.
if grep -qE 'name: "oidc-gate-agenity-acme-cookie"' <<<"$g"; then
  echo "FAIL: a chart-minted cookie Secret rendered — that value is generated per region and breaks ~50% of requests behind the shared VIP (#5416)" >&2; exit 1
fi
grep -qE -- '--client-id=agenity-acme' <<<"$g"                     || { echo "FAIL: oauth2-proxy --client-id not agenity-acme" >&2; exit 1; }
grep -qE -- '--upstream=http://agenity-bp-agenity\..*\.svc\.cluster\.local:8080' <<<"$g" || { echo "FAIL: gate --upstream not the agenity Service" >&2; echo "$g" >&2; exit 1; }
grep -qE -- '--login-url=https://auth\.acme\.omani\.homes/realms/sovereign.*kc_idp_hint=catalyst-pin' <<<"$g" || { echo "FAIL: silent SSO login-url/kc_idp_hint missing" >&2; exit 1; }
echo "  PASS — gate resource set rendered"

# spaTokenSeed redirect present (Exact / -> /app/?token=sso 302)
grep -qE 'replaceFullPath: "/app/\?token=sso"' <<<"$g" || { echo "FAIL: missing spaTokenSeed /app/?token=sso redirect" >&2; echo "$g" >&2; exit 1; }
grep -qE 'statusCode: 302' <<<"$g"                     || { echo "FAIL: spaTokenSeed redirect not 302" >&2; exit 1; }
# AIP-619 — the redirect must be one the gateway SERVES on the HTTPS listener.
# Cilium 1.20 matches a redirect that states a scheme only for requests that did
# not arrive with that scheme, so `scheme: https` makes the rule dead there and
# the visitor gets the marketing page behind the sign-in.
seed="$(awk 'BEGIN{RS="\n---\n"} /kind: HTTPRoute/' <<<"$g")"
grep -qzE 'rules:[[:space:]]+- matches:[[:space:]]+- path:[[:space:]]+type: Exact[[:space:]]+value: /[[:space:]]+filters:[[:space:]]+- type: RequestRedirect[[:space:]]+requestRedirect:' <<<"$seed" \
  || { echo "FAIL: the first rule of the gate's route is not the Exact / redirect" >&2; echo "$seed" >&2; exit 1; }
if grep -qE '^[[:space:]]*scheme:' <<<"$seed"; then
  echo "FAIL: the seed redirect states a scheme: the gateway never serves it over HTTPS (AIP-619)" >&2; echo "$seed" >&2; exit 1
fi
grep -qE '^[[:space:]]*port: 443$' <<<"$seed" || { echo "FAIL: the seed redirect does not state port 443" >&2; echo "$seed" >&2; exit 1; }
echo "  PASS — #4556 spaTokenSeed no-paste redirect present and served over HTTPS"

# EXACTLY ONE HTTPRoute (the gate's) — chart's own route suppressed
n_routes="$(echo "$g" | grep -c 'kind: HTTPRoute' || true)"
[ "$n_routes" -eq 1 ] || { echo "FAIL: expected exactly 1 HTTPRoute (the gate's), got $n_routes — chart's own route not suppressed" >&2; echo "$g" >&2; exit 1; }
# and that ONE route is the gate's, not the chart's
if echo "$g" | awk 'BEGIN{RS="\n---\n"} /kind: HTTPRoute/ && /name: agenity-bp-agenity/{found=1} END{exit !found}'; then
  echo "FAIL: the chart's own HTTPRoute (agenity-bp-agenity) rendered alongside the gate" >&2; echo "$g" >&2; exit 1
fi
echo "  PASS — chart's own HTTPRoute suppressed (gate owns the host)"

# gateway-ingress CNP admits the ingress entity to the gate
grep -qE 'name: "oidc-gate-agenity-acme-gateway-ingress"' <<<"$g" || { echo "FAIL: no gate gateway-ingress CiliumNetworkPolicy" >&2; exit 1; }
grep -qE 'kind: CiliumNetworkPolicy' <<<"$g"                          || { echo "FAIL: no CiliumNetworkPolicy" >&2; exit 1; }
grep -qE 'port: "4180"' <<<"$g"                                       || { echo "FAIL: gate CNP not admitting port 4180" >&2; exit 1; }
echo "  PASS — gateway-entity CNP present"

# ── #5617 — the gate's EGRESS CNP. The per-Org namespace is DEFAULT-DENY and
# the gateway-ingress CNP above is ingress-only, so without an egress
# counterpart the gate cannot resolve DNS or dial the Keycloak token endpoint
# and every OAuth callback 500s AFTER a successful login (live on hw292 Org
# uatco: `lookup keycloak.keycloak.svc.cluster.local on 10.96.0.10:53: i/o
# timeout`, oauthproxy.go:881 — the #4437 sso-bridge class). These values
# mirror the org-gitops emitter's HR values (networkPolicy.enabled=true), so
# this render IS the generated-Org shape.
# Scope every egress assertion to the egress CNP document ONLY — a match that
# leaks in from another doc (e.g. the agenity workload's own egress CNP) would
# pass vacuously while the gate still had no egress.
eg="$(echo "$g" | awk 'BEGIN{RS="\n---\n"} /name: "oidc-gate-agenity-acme-egress"/')"
[ -n "$eg" ] || { echo "FAIL: no gate egress CiliumNetworkPolicy oidc-gate-agenity-acme-egress (#5617) — under per-Org default-deny the OAuth callback 500s on a DNS timeout" >&2; echo "$g" >&2; exit 1; }
# (1) kube-dns :53 UDP+TCP — DNS is load-bearing under default-deny.
grep -qE 'k8s-app: kube-dns' <<<"$eg"                     || { echo "FAIL: egress CNP has no kube-dns rule (#5617)" >&2; echo "$eg" >&2; exit 1; }
grep -qzE 'port: "53"[[:space:]]+protocol: UDP' <<<"$eg"  || { echo "FAIL: egress CNP does not allow :53 UDP (#5617)" >&2; echo "$eg" >&2; exit 1; }
grep -qzE 'port: "53"[[:space:]]+protocol: TCP' <<<"$eg"  || { echo "FAIL: egress CNP does not allow :53 TCP (#5617)" >&2; echo "$eg" >&2; exit 1; }
# (2) the Keycloak backchannel — Service port AND Pod target port 8080 (the
# #4437 port trap: Cilium enforces post-DNAT, allowing only 80 drops it).
grep -qE 'k8s:io.kubernetes.pod.namespace: keycloak' <<<"$eg" || { echo "FAIL: egress CNP has no keycloak-namespace rule (#5617)" >&2; echo "$eg" >&2; exit 1; }
grep -qE 'port: "80"' <<<"$eg"                            || { echo "FAIL: egress CNP does not allow the keycloak Service port 80 (#5617)" >&2; echo "$eg" >&2; exit 1; }
grep -qE 'port: "8080"' <<<"$eg"                          || { echo "FAIL: egress CNP does not allow the keycloak Pod target port 8080 (#4437 port trap)" >&2; echo "$eg" >&2; exit 1; }
# (3) the proxied upstream — the agenity workload in the same namespace.
grep -qzE 'app.kubernetes.io/name: bp-agenity[[:space:]]+app.kubernetes.io/instance: agenity' <<<"$eg" || { echo "FAIL: egress CNP does not allow the proxied agenity upstream (#5617)" >&2; echo "$eg" >&2; exit 1; }
# ClusterMesh guard: identity-based selectors ONLY — an ipBlock/toCIDR NEVER
# matches a ClusterMesh remote pod identity, so a CIDR-shaped allow silently
# re-breaks the region whose Keycloak backend is remote (#4439/#4656 class).
# (YAML keys only — comment lines stripped so the template's own prose about
# the trap cannot trip this guard.)
eg_yaml="$(grep -vE '^[[:space:]]*#' <<<"$eg")"
if grep -qE 'toCIDR|ipBlock' <<<"$eg_yaml"; then
  echo "FAIL: egress CNP uses toCIDR/ipBlock — never matches ClusterMesh remote pod identities (#5617)" >&2; echo "$eg" >&2; exit 1
fi
# keycloakInternalURL is SET by default (#3844 backchannel mode) → the
# world:443 public-discovery fallback must NOT render in the default shape.
if grep -qE 'toEntities' <<<"$eg_yaml"; then
  echo "FAIL: egress CNP carries a toEntities rule while keycloakInternalURL is set — the world fallback must be conditional (#5617)" >&2; echo "$eg" >&2; exit 1
fi
echo "  PASS — #5617 egress CNP present (kube-dns + keycloak 80/8080 + upstream, identity-based only)"

# world:443 discovery fallback renders ONLY when keycloakInternalURL is unset
wg="$(render_gated --set oidcGate.keycloakInternalURL="" | awk 'BEGIN{RS="\n---\n"} /name: "oidc-gate-agenity-acme-egress"/')"
grep -qE '\- world' <<<"$wg"    || { echo "FAIL: keycloakInternalURL unset but egress CNP has no world:443 discovery fallback (#5617)" >&2; echo "$wg" >&2; exit 1; }
grep -qE 'port: "443"' <<<"$wg" || { echo "FAIL: world discovery fallback not on :443 (#5617)" >&2; echo "$wg" >&2; exit 1; }
echo "  PASS — world:443 fallback renders only in public-discovery mode"

# vacuity check (both directions): networkPolicy.enabled=false → NO egress CNP
npoff="$(render_gated --set networkPolicy.enabled=false)"
if grep -qE 'name: "oidc-gate-agenity-acme-egress"' <<<"$npoff"; then
  echo "FAIL: egress CNP rendered with networkPolicy.enabled=false" >&2; exit 1
fi
echo "  PASS — egress CNP suppressed when networkPolicy.enabled=false"

# ── Case 2: oidcGate.enabled=false → chart's own route, NO gate ──────────────
echo "[oidc-gate-companion] Case 2: oidcGate.enabled=false renders the chart's own route, NO gate"
ng="$("$helm" template agenity "$chart_dir" --set "sovereignFqdn=$FQDN" --set "httpRoute.hostnames[0]=$HOST" --set oidcGate.enabled=false 2>/dev/null)"
if grep -qE 'oidc-gate-' <<<"$ng"; then echo "FAIL: gate resources rendered with oidcGate.enabled=false" >&2; echo "$ng" >&2; exit 1; fi
n2="$(echo "$ng" | grep -c 'kind: HTTPRoute' || true)"
[ "$n2" -eq 1 ] || { echo "FAIL: expected the chart's own HTTPRoute (1), got $n2" >&2; exit 1; }
grep -qE 'replaceFullPath: "/app/"' <<<"$ng" || { echo "FAIL: chart's own bare-root -> /app/ redirect missing" >&2; exit 1; }
own="$(awk 'BEGIN{RS="\n---\n"} /kind: HTTPRoute/' <<<"$ng")"
if grep -qE '^[[:space:]]*scheme:' <<<"$own"; then
  echo "FAIL: the chart's own redirect states a scheme: the gateway never serves it over HTTPS (AIP-619)" >&2; echo "$own" >&2; exit 1
fi
echo "  PASS"

# ── Case 3: fail-closed — no hostname, no fqdn → no gate ─────────────────────
echo "[oidc-gate-companion] Case 3: fail-closed (no hostname, no sovereignFqdn) renders no gate"
fc="$("$helm" template agenity "$chart_dir" --set 'httpRoute.hostnames={}' 2>/dev/null)"
if grep -qE 'oidc-gate-' <<<"$fc"; then echo "FAIL: gate rendered with no hostname (must fail closed, Inviolable #4)" >&2; echo "$fc" >&2; exit 1; fi
echo "  PASS"

# ── Case 4: clientId override honoured ──────────────────────────────────────
echo "[oidc-gate-companion] Case 4: oidcGate.clientId override honoured"
co="$(render_gated --set oidcGate.clientId=agenity-custom)"
grep -qE -- '--client-id=agenity-custom' <<<"$co"        || { echo "FAIL: clientId override not applied to --client-id" >&2; exit 1; }
grep -qE 'name: "oidc-gate-agenity-custom"' <<<"$co"     || { echo "FAIL: gate name did not pick up clientId override" >&2; exit 1; }
grep -qE 'key: "openova/apps/default/sso/sovereign/agenity-custom"' <<<"$co"  || { echo "FAIL: ExternalSecret key did not pick up clientId override" >&2; exit 1; }
echo "  PASS"

# ── Case 5: #6314 — the BROWSER issuer host is separable from sovereignFqdn ──
#
# The per-Org gitops producer sets sovereignFqdn to the ORG zone (<slug>.<pool>)
# so the MCP catalyst-api URL resolves to the Org console. Before #6314 that same
# value also built the gate's front-channel issuer, rendering auth.<slug>.<pool>
# — a host with NO HTTPRoute on any Sovereign (measured hw296 2026-08-14:
# auth.walkthree.omani.trade -> envoy 404, auth.hw296.omani.works -> 200), so the
# User's login dead-ended before Keycloak.
#
# BOTH directions are asserted, because either alone is vacuous: (a) the override
# must reach BOTH front-channel args, and (b) the fallback must still render the
# sovereignFqdn host so no existing values set silently changes. Case 1 above
# already pins the fallback's --login-url; this pins its --oidc-issuer-url too and
# proves the override MOVES both.
echo "[oidc-gate-companion] Case 5: #6314 oidcGate.issuerHost override + fallback"
SOV=hw296.omani.works
io="$(render_gated --set "oidcGate.issuerHost=$SOV")"
grep -qE -- "--oidc-issuer-url=https://auth\.${SOV//./\\.}/realms/sovereign\$" <<<"$io" \
  || { echo "FAIL: issuerHost override did not reach --oidc-issuer-url" >&2; echo "$io" >&2; exit 1; }
grep -qE -- "--login-url=https://auth\.${SOV//./\\.}/realms/sovereign.*kc_idp_hint=catalyst-pin" <<<"$io" \
  || { echo "FAIL: issuerHost override did not reach --login-url" >&2; exit 1; }
# The override must NOT leak into the Org-facing hosts (consumers 2 and 3 of
# sovereignFqdn) — the gate still owns the ORG hostname and redirects back to it.
grep -qE -- "--redirect-url=https://${HOST//./\\.}/oauth2/callback" <<<"$io" \
  || { echo "FAIL: issuerHost override wrongly moved the gate's redirect-url off the Org host" >&2; exit 1; }
# VACUITY CONTROL — unset, the fallback still renders the sovereignFqdn host on
# BOTH args, so this test cannot pass on a chart that ignores the value entirely.
fb="$(render_gated)"
grep -qE -- "--oidc-issuer-url=https://auth\.${FQDN//./\\.}/realms/sovereign\$" <<<"$fb" \
  || { echo "FAIL: issuerHost fallback to sovereignFqdn broken on --oidc-issuer-url" >&2; echo "$fb" >&2; exit 1; }
if grep -qE -- "auth\.${SOV//./\\.}" <<<"$fb"; then
  echo "FAIL: the override host appears with issuerHost UNSET — the assertion above is vacuous" >&2; exit 1
fi
echo "  PASS"

echo "[bp-agenity #4553/#4556/#6314 oidc-gate companion] All cases PASS"
