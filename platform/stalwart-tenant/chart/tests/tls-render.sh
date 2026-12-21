#!/usr/bin/env bash
# bp-stalwart-tenant: the mail server's certificate comes from cert-manager (SEC-249).
#
#   T1  With a tenant domain and no cert-manager API visible to the render, the
#       chart renders exactly one Certificate, stalwart-tenant-bp-stalwart-tenant-tls,
#       into Secret stalwart-tls, for mail.<domain> and <domain>, signed by
#       ClusterIssuer letsencrypt-dns01-prod-own-zone (the issuer the
#       Sovereign's own PowerDNS answers for; the parent's -powerdns pair is
#       not rendered on a Sovereign, SOV-311), and no Secret stalwart-tls
#       and no Secret of type kubernetes.io/tls of its own.
#   T2  The render with the cert-manager API visible is byte for byte the render
#       without it, the Certificate included: what the chart renders does not
#       depend on that API.
#   T3  The StatefulSet's tls volume reads the Secret the Certificate writes, also
#       with stalwart.tls.secretName set to another name.
#   T4  With stalwart.tls.certificate.enabled=false there is no Certificate and no
#       Secret stalwart-tls; the StatefulSet still mounts stalwart-tls (the Secret
#       the sovereign-admin brings).
#   T5  No template of the chart calls a key or certificate generator.
#
# Usage: tests/tls-render.sh [chart_dir]. CI runs it under the yq of the
# release (v4.44.3); only plain selections, `yq e` one document at a time.
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
FAIL=0
pass() { echo "  ok    $1"; }
fail() { echo "  FAIL  $1"; FAIL=1; }

cd "$CHART_DIR"
if [ ! -f charts/secrets-lib-0.1.0.tgz ] || [ ! -f charts/common-0.1.3.tgz ]; then
  helm dependency build >/dev/null
fi
render() { helm template stalwart-tenant . --namespace acme --set domain.primary=acme.example.test "$@"; }
q() { yq e -N "$1" "$2"; }
CERT='select(.kind == "Certificate")'
TLSVOL='select(.kind == "StatefulSet") | .spec.template.spec.volumes[] | select(.name == "tls") | .secret.secretName'

render > "$TMP/t1.yaml"
# T2 leaves out the OIDC client secret fallback: it is a new random value on
# every render (oidc-client-secret.yaml, removed by SEC-221).
render --set keycloak.oidcAutoProvision.enabled=false > "$TMP/t2a.yaml"
render --set keycloak.oidcAutoProvision.enabled=false --api-versions cert-manager.io/v1/Certificate > "$TMP/t2b.yaml"
render --set stalwart.tls.secretName=acme-mail-tls > "$TMP/t3.yaml"
render --set stalwart.tls.certificate.enabled=false > "$TMP/t4.yaml"

echo "[bp-stalwart-tenant] T1: one Certificate, no Secret of the chart's own"
got="$(q "$CERT | .metadata.name + \" \" + .spec.secretName + \" \" + .spec.issuerRef.kind + \"/\" + .spec.issuerRef.name" "$TMP/t1.yaml")"
[ "$got" = "stalwart-tenant-bp-stalwart-tenant-tls stalwart-tls ClusterIssuer/letsencrypt-dns01-prod-own-zone" ] \
  && pass "T1 Certificate stalwart-tenant-bp-stalwart-tenant-tls writes Secret stalwart-tls, issuer ClusterIssuer/letsencrypt-dns01-prod-own-zone" \
  || fail "T1 Certificate: '$got'"
got="$(q "$CERT | .spec.dnsNames | length" "$TMP/t1.yaml") $(q "$CERT | .spec.dnsNames[0] + \" \" + .spec.dnsNames[1]" "$TMP/t1.yaml")"
[ "$got" = "2 mail.acme.example.test acme.example.test" ] && pass "T1 the Certificate names mail.acme.example.test and acme.example.test" || fail "T1 dnsNames: '$got'"
got="$(q 'select(.kind == "Secret" and (.metadata.name == "stalwart-tls" or .type == "kubernetes.io/tls")) | .metadata.name' "$TMP/t1.yaml")"
[ -z "$got" ] && pass "T1 no Secret stalwart-tls and no Secret of type kubernetes.io/tls" || fail "T1 the chart renders: $got"

echo "[bp-stalwart-tenant] T2: the render does not depend on the cert-manager API"
got="$(q "$CERT | .metadata.name" "$TMP/t2a.yaml")"
if [ "$got" = "stalwart-tenant-bp-stalwart-tenant-tls" ] && cmp -s "$TMP/t2a.yaml" "$TMP/t2b.yaml"; then
  pass "T2 the render with cert-manager.io/v1/Certificate is the render without it, Certificate included"
else fail "T2 Certificate '$got'; the renders differ: $(diff "$TMP/t2a.yaml" "$TMP/t2b.yaml" | sed -n '1,5p' | tr '\n' ' ')"; fi

echo "[bp-stalwart-tenant] T3: the reader and the writer name one Secret"
got="$(q "$TLSVOL" "$TMP/t1.yaml") $(q "$CERT | .spec.secretName" "$TMP/t3.yaml") $(q "$TLSVOL" "$TMP/t3.yaml")"
[ "$got" = "stalwart-tls acme-mail-tls acme-mail-tls" ] && pass "T3 the tls volume reads the Secret the Certificate writes, also when it is named acme-mail-tls" || fail "T3 volume, Certificate, volume: '$got'"

echo "[bp-stalwart-tenant] T4: certificate.enabled=false"
got="$(q "$CERT | .metadata.name" "$TMP/t4.yaml")$(q 'select(.kind == "Secret" and .metadata.name == "stalwart-tls") | .metadata.name' "$TMP/t4.yaml")|$(q "$TLSVOL" "$TMP/t4.yaml")"
[ "$got" = "|stalwart-tls" ] && pass "T4 no Certificate and no Secret stalwart-tls; the tls volume still reads stalwart-tls" || fail "T4 Certificate+Secret|volume: '$got'"

echo "[bp-stalwart-tenant] T5: no generator in the templates"
set +e
got="$(grep -l -E '\bgen(CA|CAWithKey|SelfSignedCert|SelfSignedCertWithKey|SignedCert|SignedCertWithKey|PrivateKey)\b' templates/*.yaml templates/*.tpl)"
rc=$?
set -e
[ "$rc" = 1 ] && [ -z "$got" ] && pass "T5 no template calls genCA, genSelfSignedCert, genSignedCert or genPrivateKey" || fail "T5 grep exit $rc: $got"

[ "$FAIL" = 0 ] && echo "[bp-stalwart-tenant] tls-render: all checks passed" || { echo "[bp-stalwart-tenant] tls-render: FAILED"; exit 1; }
