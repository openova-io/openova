#!/usr/bin/env bash
# bp-catalyst-platform (SOV-330): the one switch of the writers of Organization
# names (global.orgDNS, kit key ORG_DNS), the pool set of the org services and
# the pool-domain manager only on a parent. Cases:
#   1. The default render gives both writers exactly CATALYST_ORG_DNS=central
#      (a mode the controller refuses to write in since SOV-311), no
#      issuer, the controller no key mount, and catalyst-api no
#      POOL_DOMAIN_MANAGER_URL, but the optional mount of
#      powerdns-org-dns-api-key: it writes the mail records with that key
#      in every mode (SVC-623).
#   2. orgDNS=local gives both CATALYST_ORG_DNS=local and the optional mount of
#      powerdns-org-dns-api-key, and the controller the issuer of the own zone.
#   3. orgDNS=local without global.wildcardCertIssuer fails the render.
#   4. sovereignMode=mothership renders POOL_DOMAIN_MANAGER_URL and the
#      manager's login from the optional Secret pdm-basicauth; any other render
#      reads no login of the manager (SOV-331).
#   5. One list of domains (catalyst.orgPoolDomains) reaches the storefront,
#      the three org services that judge an address and catalyst-api (the
#      console's Create Organization form): the org-pool entry, then
#      global.orgPoolDomains; without either the own zone on a local render and
#      nothing on a central or a mothership one. No other template reads the
#      values of that list; the parent's Kustomize install names its own set.
#   6. Kit slot 13 passes the kit keys ORG_DNS, WILDCARD_CERT_ISSUER,
#      SOVEREIGN_MODE and ORG_POOL_DOMAINS to those values.
#   7. No render (default, local, mothership) hands a writer the parent's
#      PowerDNS: no CATALYST_POOL_POWERDNS_* env, no pool-powerdns Secret, no
#      Secret that mirrors cert-manager/powerdns-api-credentials, and the
#      parent's host pdns.openova.io nowhere in the render (SOV-311).
#   8. The org-pool wildcard Certificates name the own-zone issuer pair:
#      letsencrypt-dns01-prod-own-zone, and -staging-own-zone with
#      wildcardCert.useStaging; no render names the parent's -powerdns pair,
#      which a Sovereign does not render (SOV-311).
# Usage: bash org-dns-switch.sh [CHART_DIR]. Needs helm and yq (v4); plain
# selections and index access only. Exit 0 pass.
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
ROOT="$(cd "$CHART_DIR/../../.." && pwd)"
SLOT="$ROOT/clusters/_template/bootstrap-kit/13-bp-catalyst-platform.yaml"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

fail() { echo "FAIL: $1" >&2; exit 1; }

cd "$CHART_DIR"
if [ ! -d charts ] || [ -z "$(ls -A charts 2> /dev/null)" ]; then
  bash "$ROOT/scripts/helm-dep.sh" build . > /dev/null
fi

render() {
  helm template smoke . --set global.sovereignFQDN=t1.omani.works --set ingress.marketplace.enabled=true "$@" > "$TMP/r.yaml"
}

# envs <deployment> <container>: NAME=VALUE of every env entry with a value, one per line.
envs() {
  yq ea "select(.kind == \"Deployment\" and .metadata.name == \"$1\") | .spec.template.spec.containers[] | select(.name == \"$2\") | .env[] | select(has(\"value\")) | .name + \"=\" + .value" "$TMP/r.yaml"
}
# env <deployment> <container> <name>: the values of env <name>, one per line.
env() {
  yq ea "select(.kind == \"Deployment\" and .metadata.name == \"$1\") | .spec.template.spec.containers[] | select(.name == \"$2\") | .env[] | select(.name == \"$3\") | .value" "$TMP/r.yaml"
}
# login: "<name> <secret> <key> <optional>" of each catalyst-api env entry that
# reads the pool-domain manager's login or the Secret pdm-basicauth, one per line.
login() {
  yq ea 'select(.kind == "Deployment" and .metadata.name == "catalyst-api") | .spec.template.spec.containers[] | select(.name == "catalyst-api") | .env[] | select((.name | test("PDM_BASIC_AUTH")) or .valueFrom.secretKeyRef.name == "pdm-basicauth") | .name + " " + .valueFrom.secretKeyRef.name + " " + .valueFrom.secretKeyRef.key + " " + (.valueFrom.secretKeyRef.optional | tostring)' "$TMP/r.yaml"
}
# mount <deployment> <container>: "<mountPath>|<secret> <optional>" of the volume org-dns.
mount() {
  local path secret
  path="$(yq ea "select(.kind == \"Deployment\" and .metadata.name == \"$1\") | .spec.template.spec.containers[] | select(.name == \"$2\") | .volumeMounts[] | select(.name == \"org-dns\") | .mountPath" "$TMP/r.yaml")"
  secret="$(yq ea "select(.kind == \"Deployment\" and .metadata.name == \"$1\") | .spec.template.spec.volumes[] | select(.name == \"org-dns\") | .secret.secretName + \" \" + (.secret.optional | tostring)" "$TMP/r.yaml")"
  echo "$path|$secret"
}

API="catalyst-api catalyst-api"
CTL_NAME="$(yq ea 'select(.kind == "Deployment") | .metadata.name' <(helm template smoke . --set global.sovereignFQDN=t1.omani.works --show-only templates/controllers/organization-controller-deployment.yaml))"
CTL="$CTL_NAME $(yq ea 'select(.kind == "Deployment") | .spec.template.spec.containers[0].name' <(helm template smoke . --set global.sovereignFQDN=t1.omani.works --show-only templates/controllers/organization-controller-deployment.yaml))"

echo "[org-dns-switch] Case 1: the default render names central (refused by the controller) and no pool-domain manager"
render
for d in "$API" "$CTL"; do
  # shellcheck disable=SC2086
  got="$(envs $d | grep -E '^(CATALYST_ORG_DNS[A-Z_]*|CATALYST_CONSOLE_TLS_CLUSTER_ISSUER|POOL_DOMAIN_MANAGER_URL)=' || true)"
  [ "$got" = "CATALYST_ORG_DNS=central" ] || fail "default render of $d holds: '$got', want exactly CATALYST_ORG_DNS=central"
done
# shellcheck disable=SC2086
[ "$(mount $CTL)" = "|" ] || fail "default render of $CTL mounts org-dns: '$(mount $CTL)'"
# shellcheck disable=SC2086
[ "$(mount $API)" = "/var/run/secrets/org-dns|powerdns-org-dns-api-key true" ] || fail "default render of $API does not mount the key its mail records are written with: '$(mount $API)'"
echo "  PASS"

echo "[org-dns-switch] Case 2: orgDNS local switches both writers to the Sovereign's own PowerDNS"
render --set global.orgDNS=local --set global.wildcardCertIssuer=letsencrypt-dns01-prod-own-zone
want="CATALYST_ORG_DNS=local"
for d in "$API" "$CTL"; do
  # shellcheck disable=SC2086
  got="$(envs $d | grep -E '^CATALYST_ORG_DNS[A-Z_]*=')"
  [ "$got" = "$want" ] || fail "$d: '$got', want '$want'"
  # shellcheck disable=SC2086
  [ "$(mount $d)" = "/var/run/secrets/org-dns|powerdns-org-dns-api-key true" ] || fail "$d mounts '$(mount $d)'"
done
# shellcheck disable=SC2086
[ "$(env $CTL CATALYST_CONSOLE_TLS_CLUSTER_ISSUER)" = letsencrypt-dns01-prod-own-zone ] || fail "the controller's issuer is '$(env $CTL CATALYST_CONSOLE_TLS_CLUSTER_ISSUER)'"
# shellcheck disable=SC2086
[ -z "$(env $API POOL_DOMAIN_MANAGER_URL)" ] || fail "catalyst-api of a Sovereign names the pool-domain manager"
echo "  PASS"

echo "[org-dns-switch] Case 3: orgDNS local without the issuer of the own zone fails the render"
if helm template smoke . --set global.sovereignFQDN=t1.omani.works --set global.orgDNS=local > /dev/null 2> "$TMP/err"; then
  fail "the render passed without global.wildcardCertIssuer"
fi
grep -q "global.wildcardCertIssuer (the issuer of the own zone) is required" "$TMP/err" || fail "the render failed for another reason: $(cat "$TMP/err")"
echo "  PASS"

echo "[org-dns-switch] Case 4: only a mothership names the pool-domain manager and reads its login"
render --set global.sovereignMode=mothership
# shellcheck disable=SC2086
[ "$(env $API POOL_DOMAIN_MANAGER_URL)" = "https://pool.openova.io" ] || fail "mothership: POOL_DOMAIN_MANAGER_URL is '$(env $API POOL_DOMAIN_MANAGER_URL)'"
want="CATALYST_PDM_BASIC_AUTH_USER pdm-basicauth username true
CATALYST_PDM_BASIC_AUTH_PASS pdm-basicauth password true"
[ "$(login)" = "$want" ] || fail "mothership: the manager's login is read as '$(login)', want '$want'"
for mode in "" "--set global.sovereignMode=sovereign" "--set global.orgDNS=local --set global.wildcardCertIssuer=letsencrypt-dns01-prod-own-zone"; do
  # shellcheck disable=SC2086
  render $mode
  [ -z "$(login)" ] || fail "a child Sovereign ($mode) reads the manager's login: '$(login)'"
done
echo "  PASS"

echo "[org-dns-switch] Case 5: the org services serve the pool domains the parent recorded"
# offered <want>: the file the storefront serves to its address step holds
# exactly these domains, the default first, and the storefront mounts it.
offered() {
  local got
  got="$(yq ea 'select(.kind == "ConfigMap" and .metadata.name == "marketplace-order-domains") | .data["order-domains.json"]' "$TMP/r.yaml")"
  [ "$got" = "{\"domains\":$1}" ] || fail "the storefront offers '$got', want the domains $1"
  got="$(yq ea 'select(.kind == "Deployment" and .metadata.name == "marketplace") | .spec.template.spec | .volumes[0].configMap.name + " " + .containers[0].volumeMounts[0].mountPath' "$TMP/r.yaml")"
  [ "$got" = "marketplace-order-domains /etc/storefront" ] || fail "the storefront mounts '$got'"
}
# pool <comma-separated want> <helm flag>...: every reader of that render holds
# exactly these domains, the first as the default; "" is no domain at all.
pool() {
  local want="$1" json='[]' d name
  shift
  render "$@"
  [ -z "$want" ] || json="[\"${want//,/\",\"}\"]"
  offered "$json"
  for d in organizations provisioning domain; do
    # The names are asserted too: an entry that is missing would read as empty.
    name="$(envs $d $d | grep -cE '^TENANT_(PARENT_DOMAIN|POOL_DOMAINS)=' || true)"
    [ "$name" = 2 ] || fail "$d ($*): $name of the two entries of the pool, want each once"
    [ "$(env $d $d TENANT_POOL_DOMAINS)" = "$want" ] || fail "$d ($*): TENANT_POOL_DOMAINS is '$(env $d $d TENANT_POOL_DOMAINS)', want '$want'"
    [ "$(env $d $d TENANT_PARENT_DOMAIN)" = "${want%%,*}" ] || fail "$d ($*): TENANT_PARENT_DOMAIN is '$(env $d $d TENANT_PARENT_DOMAIN)', want '${want%%,*}'"
  done
  # shellcheck disable=SC2086
  [ "$(env $API CATALYST_ORG_POOL_DOMAINS)" = "$want" ] || fail "catalyst-api ($*): CATALYST_ORG_POOL_DOMAINS is '$(env $API CATALYST_ORG_POOL_DOMAINS)', want '$want'"
}
LOCAL="--set global.orgDNS=local --set global.wildcardCertIssuer=letsencrypt-dns01-prod-own-zone"
SET='global.orgPoolDomains=omani.rest\,omani.homes'
APPS=orgServices.provisioning.tenantParentDomain
pool omani.rest,omani.homes --set "$SET"
pool omani.homes,omani.rest --set "$SET" --set $APPS=omani.homes
pool omani.homes --set $APPS=omani.homes
pool omani.rest,omani.homes --set 'global.orgPoolDomains= .Omani.Rest\,\,omani.homes\,omani.rest'
# shellcheck disable=SC2086
pool omani.rest,omani.homes $LOCAL --set "$SET"
# shellcheck disable=SC2086
pool t1.omani.works $LOCAL
# An installation that was given no domain offers none.
pool ""
pool "" --set global.sovereignMode=mothership
got="$(grep -rlE 'orgPoolDomains \||tenantParentDomain \||seededPoolDomains' templates values.yaml || true)"
[ "$got" = templates/org-services/_org-pool-helpers.tpl ] || fail "the list of domains is defined in: $got; want _org-pool-helpers.tpl alone"
got="$(yq ea 'select(.kind == "Deployment" and .metadata.name == "catalyst-api") | .spec.template.spec.containers[] | select(.name == "catalyst-api") | .env[] | select(.name == "CATALYST_ORG_POOL_DOMAINS") | .value' templates/api-deployment-kustomize.yaml)"
[ "$got" = "omani.homes,omani.rest,omani.trade,omani.works" ] || fail "the parent's Kustomize install: CATALYST_ORG_POOL_DOMAINS is '$got', want its own set"
echo "  PASS"

echo "[org-dns-switch] Case 6: kit slot 13 passes the kit keys"
got="$(yq ea 'select(.kind == "HelmRelease") | [.spec.values.global.orgDNS, .spec.values.global.wildcardCertIssuer, .spec.values.global.sovereignMode, .spec.values.global.orgPoolDomains] | join(" ")' "$SLOT")"
want='${ORG_DNS:=central} ${WILDCARD_CERT_ISSUER:=} ${SOVEREIGN_MODE:=sovereign} ${ORG_POOL_DOMAINS:=}'
[ "$got" = "$want" ] || fail "slot 13 passes '$got', want '$want'"
echo "  PASS"

echo "[org-dns-switch] Case 7: no render hands a writer the parent's PowerDNS"
PARENT_PDNS=pdns.openova.io
for mode in "" "--set global.orgDNS=local --set global.wildcardCertIssuer=letsencrypt-dns01-prod-own-zone" "--set global.sovereignMode=mothership"; do
  # shellcheck disable=SC2086
  render $mode
  for d in "$API" "$CTL"; do
    got="$(yq ea "select(.kind == \"Deployment\" and .metadata.name == \"${d%% *}\") | .spec.template.spec.containers[] | select(.name == \"${d##* }\") | .env[] | select((.name | test(\"POOL_POWERDNS\")) or ((.valueFrom.secretKeyRef.name // \"\") | test(\"pool-powerdns\"))) | .name" "$TMP/r.yaml")"
    [ -z "$got" ] || fail "$d ($mode) reads the parent's PowerDNS: '$got'"
  done
  got="$(yq ea 'select(.kind == "Secret" and ((.metadata.name | test("pool-powerdns")) or (.metadata.annotations["reflector.v1.k8s.emberstack.com/reflects"] // "" | test("powerdns-api-credentials")))) | .metadata.namespace + "/" + .metadata.name' "$TMP/r.yaml")"
  [ -z "$got" ] || fail "the render ($mode) holds a Secret of the parent's PowerDNS key: '$got'"
  got="$(grep -nF "$PARENT_PDNS" "$TMP/r.yaml" || true)"
  [ -z "$got" ] || fail "the render ($mode) names the parent's PowerDNS $PARENT_PDNS: '$got'"
done
echo "  PASS"

echo "[org-dns-switch] Case 8: the org-pool wildcard Certificates name the own-zone issuer pair"
POOL="--set parentZones[0].name=omani.homes --set parentZones[0].role=org-pool --set parentZones[1].name=t1.omani.works --set parentZones[1].role=primary"
issuers() {
  yq ea 'select(.kind == "Certificate" and (.metadata.name | test("^sovereign-wildcard-tls-"))) | .metadata.name + " " + .spec.issuerRef.kind + "/" + .spec.issuerRef.name' "$TMP/r.yaml"
}
# shellcheck disable=SC2086
render $POOL
[ "$(issuers)" = "sovereign-wildcard-tls-omani-homes ClusterIssuer/letsencrypt-dns01-prod-own-zone" ] || fail "prod: the org-pool wildcard Certificates are '$(issuers)'"
# shellcheck disable=SC2086
render $POOL --set wildcardCert.useStaging=true
[ "$(issuers)" = "sovereign-wildcard-tls-omani-homes ClusterIssuer/letsencrypt-dns01-staging-own-zone" ] || fail "staging: the org-pool wildcard Certificates are '$(issuers)'"
for mode in "" "--set wildcardCert.useStaging=true" "--set global.orgDNS=local --set global.wildcardCertIssuer=letsencrypt-dns01-prod-own-zone" "--set global.sovereignMode=mothership"; do
  # shellcheck disable=SC2086
  render $POOL $mode
  got="$(grep -nE 'letsencrypt-dns01-(prod|staging)-powerdns' "$TMP/r.yaml" || true)"
  [ -z "$got" ] || fail "the render ($mode) names the parent's issuer pair: '$got'"
done
echo "  PASS"

echo "[org-dns-switch] all cases passed"
