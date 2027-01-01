#!/usr/bin/env bash
# bp-wordpress-tenant — SSO from the platform identity contract (ADR-0015 D2,
# Refs #7067).
#
# With `openova.identity` rendered by the application-controller:
#   1. the AppRegistration registers in THAT realm (not the `default`
#      placeholder bp-sso-bridge waited on forever, hw307 walk-wp2);
#   2. the client id is per instance (<namespace>-<app>) — every instance used
#      to register the same `wordpress` client and overwrite the others;
#   3. bp-sso-bridge delivers the secret: the ConfigMap declares the
#      ExternalSecret, the chart renders NO generated secret, and the
#      oidc-config hook reads the delivered one;
#   4. the hook gets the realm's issuer and the realm's broker hint.
# Without it, the legacy rendering is unchanged.
set -euo pipefail
CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
TMP="$(mktemp -d)"; trap 'rm -rf "$TMP"' EXIT
cd "$CHART_DIR"
# The chart-test runners pass the chart as a path relative to the repository
# root; the copies below (cp -R "$CHART_DIR") run after this cd, so hold it absolute.
CHART_DIR="$(pwd)"
if [ ! -d charts ] || [ -z "$(ls -A charts 2>/dev/null)" ]; then helm dependency build >/dev/null; fi
fail() { echo "FAIL: $*"; exit 1; }

cat > "$TMP/id.yaml" <<'V'
openova:
  topology: {mode: active-hot-standby, self: ra, primary: ra, peers: [rb]}
  application: {name: blog, namespace: acme}
  endpoints: [{name: web, hostname: blog.acme.example.works, port: 443, tls: true, launchDefault: true}]
  identity: {realm: sovereign, issuerURL: "https://auth.example.works/realms/sovereign", idpHint: catalyst-pin}
database: {topology: {promotion: {mechanism: continuum}}}
adminUser: {email: owner@example.com}
V
helm template blog-rtz-a . -n acme -f "$TMP/id.yaml" > "$TMP/id.out"
grep -q '^  realm: "sovereign"' "$TMP/id.out" || fail "AppRegistration realm is not the contract realm"
grep -q '"clientId": "acme-blog"' "$TMP/id.out" || fail "client id is not per instance"
grep -q '"name": "blog-bp-wordpress-tenant-oidc", "namespace": "acme", "secretKey": "client-secret", "property": "client_secret"' "$TMP/id.out" \
  || fail "AppRegistration does not declare the delivered client secret"
grep -q 'catalyst.openova.io/sso-client-secret' "$TMP/id.out" && fail "chart still generates a client secret Keycloak never learns"
grep -A3 'name: KC_CLIENT_SECRET' "$TMP/id.out" | grep 'name: blog-bp-wordpress-tenant-oidc' >/dev/null || fail "oidc-config hook does not read the delivered secret"
grep -A1 'name: OIDC_ISSUER_URL\|name: KC_ISSUER\|name: OIDC_ISSUER' "$TMP/id.out" | grep 'https://auth.example.works/realms/sovereign' >/dev/null \
  || grep -q 'value: "https://auth.example.works/realms/sovereign"' "$TMP/id.out" || fail "hook issuer is not the contract issuer"
grep -q 'value: "catalyst-pin"' "$TMP/id.out" || fail "hook idp hint is not the realm broker"
# The plugin derives the expected `iss` from endpoint_login's scheme+host only
# (no /realms/<realm>), so without an explicit issuer every SSO login ended in
# "ERROR (invalid-iss)". The hook must write issuer + JWKS explicitly.
grep -q '"issuer": *"${ISSUER}"' "$TMP/id.out" || fail "hook does not write the plugin issuer"
grep -q '"endpoint_jwks": *"${ISSUER}/protocol/openid-connect/certs"' "$TMP/id.out" || fail "hook does not write the JWKS endpoint"
# Every baked must-use plugin reaches the runtime (pinned-updates stops the
# information_schema update check that fatals wp-admin under pg4wp).
grep -q 'for f in "${WP_ARTIFACTS}"/mu-plugins/\*.php' "$TMP/id.out" || fail "runtime does not install every baked mu-plugin"

# Legacy: no identity contract → unchanged (placeholder realm `default`,
# shared client id, chart-generated secret).
helm template wordpress . -n acme --set adminUser.email=owner@example.com > "$TMP/legacy.out"
grep -q '^  realm: "default"' "$TMP/legacy.out" || fail "legacy realm changed"
grep -q '"clientId": "wordpress"' "$TMP/legacy.out" || fail "legacy client id changed"
grep -q 'externalSecret.json' "$TMP/legacy.out" && fail "legacy render declares an ExternalSecret"
grep -q 'catalyst.openova.io/sso-client-secret' "$TMP/legacy.out" || fail "legacy chart-generated secret missing"
grep -q 'name: KC_CLIENT_SECRET' "$TMP/legacy.out" || fail "legacy oidc-config hook missing"

# Legacy in two regions (#5480, A16): each region's lookup-or-mint would give
# different bytes and the primary's hook would write its own into the
# replicated options, so in two regions the chart never mints.
# Against a cluster with no Secret to keep (a fresh install) the render
# REFUSES and names what is missing, in every region; it never installs
# without sign-on in silence. helm template has no cluster, so a copy of the
# chart lists one Node in place of the Node lookup (clusterReadable), as the
# install's own lookup would. Offline, an empty lookup proves no absence: the
# render succeeds and holds no sign-on Secret (system-upgrade-controller
# renders its Plans offline the same way, SOV-720). (A release installed
# before this rule keeps its Secret: the upgrade case below.)
cp -R "$CHART_DIR" "$TMP/cluster"
sed -e 's/lookup[[:space:]]\{1,\}"v1"[[:space:]]\{1,\}"Node"[[:space:]]\{1,\}""[[:space:]]\{1,\}""/(dict "items" (list (dict "metadata" (dict "name" "node-1"))))/' \
  templates/_helpers.tpl > "$TMP/cluster/templates/_helpers.tpl"
grep -qF '"node-1"' "$TMP/cluster/templates/_helpers.tpl" || fail "cluster: no Node lookup to replace with a listed Node"
# A single region against a cluster still mints its own secret, as before.
helm template wordpress "$TMP/cluster" -n acme --set adminUser.email=owner@example.com > "$TMP/legacy-cluster.out"
grep -q 'catalyst.openova.io/sso-client-secret' "$TMP/legacy-cluster.out" || fail "single region, cluster: chart-generated secret missing"
for r in ra rb; do
  cat > "$TMP/legacy2-$r.yaml" <<V
openova:
  topology: {mode: active-hot-standby, self: $r, primary: ra, peers: [$([ "$r" = ra ] && echo rb || echo ra)]}
  application: {name: blog, namespace: acme}
database: {topology: {promotion: {mechanism: continuum}}}
adminUser: {email: owner@example.com}
V
  if helm template "blog-rtz-$r" "$TMP/cluster" -n acme -f "$TMP/legacy2-$r.yaml" > "$TMP/legacy2-$r-cl.out" 2> "$TMP/legacy2-$r-cl.err"; then
    fail "two regions ($r), cluster: renders without the identity contract and without a kept Secret"
  fi
  grep -qF 'a multi-region WordPress takes its sign-on client secret from the identity contract, which this release lacks: set openova.identity.realm and openova.identity.issuerURL' "$TMP/legacy2-$r-cl.err" \
    || fail "two regions ($r), cluster: the refusal does not name what is missing: $(cat "$TMP/legacy2-$r-cl.err")"
  # Offline: the render succeeds, and mints nothing.
  helm template "blog-rtz-$r" . -n acme -f "$TMP/legacy2-$r.yaml" > "$TMP/legacy2-$r.out" 2> "$TMP/legacy2-$r.err" \
    || fail "two regions ($r), offline: the render fails: $(cat "$TMP/legacy2-$r.err")"
  grep -q 'catalyst.openova.io/sso-client-secret' "$TMP/legacy2-$r.out" && fail "two regions ($r), offline: chart mints a sign-on secret"
  # Sign-on switched off: no refusal, no chart-minted secret, no hook.
  helm template "blog-rtz-$r" "$TMP/cluster" -n acme -f "$TMP/legacy2-$r.yaml" --set oidc.enabled=false > "$TMP/legacy2-$r-off.out"
  grep -q 'catalyst.openova.io/sso-client-secret' "$TMP/legacy2-$r-off.out" && fail "two regions ($r), oidc off: chart mints a sign-on secret"
  grep -q 'name: KC_CLIENT_SECRET' "$TMP/legacy2-$r-off.out" && fail "two regions ($r), oidc off: oidc-config hook rendered"
done
# The Organization's own Keycloak (#5480): the signup funnel passes its issuer,
# https://keycloak.<slug>.<pool>/realms/org-<slug>, and that Keycloak runs in
# one region. Every region, the Keycloak's region and any third one included,
# reads the client secret from its own store at the key bp-keycloak publishes it
# to (the same key is asserted in platform/keycloak/chart/tests/
# tenant-realm-oidc-clients.sh), and mints nothing. The chart refused the
# install here before.
ORG_ISSUER="https://keycloak.acme.example.works/realms/org-acme"
for r in ra rb rc; do
  peers="$(printf '%s\n' ra rb rc | grep -vx "$r" | paste -sd, -)"
  sed -e "s/self: ra/self: $r/" -e "s/peers: \[rb\]/peers: [$peers]/" "$TMP/legacy2-ra.yaml" > "$TMP/org-$r.yaml"
  grep -qF "self: $r, primary: ra, peers: [$peers]" "$TMP/org-$r.yaml" || fail "own Keycloak ($r): the test values name the wrong regions"
  helm template "blog-rtz-$r" "$TMP/cluster" -n acme -f "$TMP/org-$r.yaml" --set oidc.issuerURL="$ORG_ISSUER" > "$TMP/org-$r.out" 2> "$TMP/org-$r.err" \
    || fail "own Keycloak ($r): the install is refused: $(cat "$TMP/org-$r.err")"
  [ "$(yq ea -o=json -I=0 '[select(.kind == "ExternalSecret" and .metadata.name == "blog-bp-wordpress-tenant-oidc") | {"ns": .metadata.namespace, "store": .spec.secretStoreRef, "target": .spec.target.name, "data": .spec.data}]' "$TMP/org-$r.out")" \
    = '[{"ns":"acme","store":{"kind":"SecretStore","name":"openbao"},"target":"blog-bp-wordpress-tenant-oidc","data":[{"secretKey":"client-secret","remoteRef":{"key":"openova/apps/acme/oidc/wordpress","property":"client-secret"}}]}]' ] \
    || fail "own Keycloak ($r): no ExternalSecret reads the client secret the Organization's Keycloak publishes"
  grep -q 'catalyst.openova.io/sso-client-secret' "$TMP/org-$r.out" && fail "own Keycloak ($r): chart mints a sign-on secret"
  # An identity contract beside it: issuer, client and secret stay those of one Keycloak.
  helm template "blog-rtz-$r" "$TMP/cluster" -n acme -f "$TMP/org-$r.yaml" --set oidc.issuerURL="$ORG_ISSUER" \
    --set openova.identity.realm=acme --set openova.identity.issuerURL=https://auth.example.works/realms/acme > "$TMP/org-$r-id.out"
  grep -q 'key: "openova/apps/acme/oidc/wordpress"' "$TMP/org-$r-id.out" || fail "own Keycloak ($r), identity contract: the client secret is another Keycloak's"
done
[ "$(yq ea '[select(.kind == "Job") | .. | select(tag == "!!map" and .name == "KC_CLIENT_ID") | .value] | unique | join(",")' "$TMP/org-ra-id.out")" = wordpress ] \
  || fail "own Keycloak, identity contract: the client is another Keycloak's"
grep -A3 'name: KC_CLIENT_SECRET' "$TMP/org-ra.out" | grep 'name: blog-bp-wordpress-tenant-oidc' >/dev/null || fail "own Keycloak: the primary's hook does not read the delivered secret"
grep -qF "value: \"$ORG_ISSUER\"" "$TMP/org-ra.out" || fail "own Keycloak: the primary's hook does not use the Organization's issuer"
# The issuer of another Organization's Keycloak is not this Organization's: refused as before.
if helm template blog-rtz-ra "$TMP/cluster" -n acme -f "$TMP/org-ra.yaml" --set oidc.issuerURL=https://keycloak.beta.example.works/realms/org-beta > /dev/null 2>&1; then
  fail "own Keycloak: another Organization's issuer is taken for this one's"
fi
# One region: the Secret bp-keycloak renders beside it is read directly, as before.
helm template wordpress "$TMP/cluster" -n acme --set adminUser.email=owner@example.com --set oidc.issuerURL="$ORG_ISSUER" > "$TMP/org-one.out"
grep -A3 'name: KC_CLIENT_SECRET' "$TMP/org-one.out" | grep 'name: wordpress-oidc-client-secret' >/dev/null || fail "own Keycloak, one region: the hook does not read bp-keycloak's Secret"
grep -q 'openova/apps/acme/oidc' "$TMP/org-one.out" && fail "own Keycloak, one region: reads the store"
# The registration asks the Sovereign's shared Keycloak for a client. It is
# rendered for a sign-in there, and not for the Organization's own Keycloak,
# whose realm import holds the client already: every Organization would ask the
# shared one for the same id, and the second would be refused.
registrations() { yq ea '[select(.kind == "ConfigMap" and (.metadata.labels | has("sso.openova.io/app-registration"))) | .metadata.labels["sso.openova.io/app-registration"]] | join(",")' "$1"; }
[ "$(registrations "$TMP/id.out")" = acme-blog ] || fail "shared Keycloak, identity contract: not exactly one registration, of the instance's client"
[ "$(registrations "$TMP/legacy.out")" = wordpress ] || fail "shared Keycloak, legacy: not exactly one registration"
for o in org-ra org-rb org-rc org-ra-id org-rb-id org-rc-id org-one; do
  [ -z "$(registrations "$TMP/$o.out")" ] || fail "own Keycloak ($o): registers a client in the shared Keycloak"
done

# Offline, NOTES.txt says no secret was rendered (probe ConfigMap, as below).
cp -R "$CHART_DIR" "$TMP/off"
{ printf 'apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: notes-probe\ndata:\n  notes: |\n'; sed 's/^/    /' templates/NOTES.txt; } \
  > "$TMP/off/templates/notes-probe.yaml"
helm template blog-rtz-ra "$TMP/off" -n acme -f "$TMP/legacy2-ra.yaml" > "$TMP/off-ra.out"
grep -qF 'No sign-on client secret was rendered: this render could not read the cluster' "$TMP/off-ra.out" \
  || fail "offline: NOTES.txt does not say that no sign-on secret was rendered"

# Upgrade in place (#5480): a two-region release installed before this rule
# holds the Secret its region minted. helm template has no cluster, so a copy
# of the chart that lists a Node (as above) gets that live Secret in place of
# the lookup (the precedent of uninstall-owned-secrets.sh U2). The render must
# re-emit the live value (no
# mint, no refusal, still kept), keep the hook on the primary, and say in
# NOTES.txt what the release lacks. Helm does not print NOTES.txt from
# `helm template`, so the copy renders it into a probe ConfigMap.
LIVE="bGl2ZS1jbGllbnQtc2VjcmV0"   # base64 "live-client-secret"
LIVE_SED="s/lookup[[:space:]]\{1,\}\"v1\"[[:space:]]\{1,\}\"Secret\"[^}]*/(dict \"data\" (dict \"client-secret\" \"$LIVE\")) /"
cp -R "$TMP/cluster" "$TMP/live"
sed -e "$LIVE_SED" templates/sso-secret.yaml > "$TMP/live/templates/sso-secret.yaml"
grep -qF "$LIVE" "$TMP/live/templates/sso-secret.yaml" || fail "upgrade: no lookup of the sign-on Secret to replace with live data"
{ printf 'apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: notes-probe\ndata:\n  notes: |\n'; sed -e "$LIVE_SED" -e 's/^/    /' templates/NOTES.txt; } \
  > "$TMP/live/templates/notes-probe.yaml"
grep -qF "$LIVE" "$TMP/live/templates/notes-probe.yaml" || fail "upgrade: NOTES.txt has no lookup of the sign-on Secret to replace with live data"
for r in ra rb; do
  helm template "blog-rtz-$r" "$TMP/live" -n acme -f "$TMP/legacy2-$r.yaml" > "$TMP/up-$r.out" 2> "$TMP/up-$r.err" \
    || fail "upgrade ($r): the render of a release holding its Secret failed: $(cat "$TMP/up-$r.err")"
  [ "$(yq ea '[select(.kind == "Secret" and .metadata.labels["catalyst.openova.io/sso-client-secret"] == "true")] | .[0].stringData["client-secret"]' "$TMP/up-$r.out")" = "live-client-secret" ] \
    || fail "upgrade ($r): the Secret does not carry the live value"
  [ "$(yq ea '[select(.kind == "Secret" and .metadata.labels["catalyst.openova.io/sso-client-secret"] == "true")] | .[0].metadata.annotations["helm.sh/resource-policy"]' "$TMP/up-$r.out")" = "keep" ] \
    || fail "upgrade ($r): the Secret lost helm.sh/resource-policy: keep"
  grep -qF 'Sign-on: a multi-region WordPress takes its sign-on client secret from the identity contract, which this release lacks' "$TMP/up-$r.out" \
    || fail "upgrade ($r): NOTES.txt does not say what the release lacks"
  grep -qF 'This release was installed before that rule: it keeps the Secret wordpress-oidc-client-secret' "$TMP/up-$r.out" \
    || fail "upgrade ($r): NOTES.txt does not name the kept Secret"
done
grep -A3 'name: KC_CLIENT_SECRET' "$TMP/up-ra.out" | grep 'name: wordpress-oidc-client-secret' >/dev/null || fail "upgrade: the primary's hook does not read the kept Secret"
grep -q 'name: KC_CLIENT_SECRET' "$TMP/up-rb.out" && fail "upgrade: the replica renders the oidc-config hook"
# NOTES.txt stays quiet for a release with the identity contract.
helm template blog-rtz-a "$TMP/live" -n acme -f "$TMP/id.yaml" > "$TMP/id-live.out"
grep -qF 'Sign-on:' "$TMP/id-live.out" && fail "NOTES.txt reports a lack on a release with the identity contract"
echo "PASS: sso-identity-7067"
