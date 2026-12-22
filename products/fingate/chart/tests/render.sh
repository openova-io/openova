#!/usr/bin/env bash
# bp-fingate chart test: bash products/fingate/chart/tests/render.sh <chart dir>
#
# U  The chart's defaults (nothing bound): the three ServiceAccounts alone, the portal's mounting
#    no API token.
# B  The values the application controller and the Organization write (ci/render-values.yaml,
#    namespace default): every kind once as listed; the database binding's objects are the keys of
#    the postgres v1 contract file in its order, each read from the binding's path; the serving
#    certificate issued by pki-partner/issue/fingate-server for the public host and the Service's
#    name under the role fingate-server; no Secret, no secretKeyRef, no secretObjects, no env, no
#    Job, no ClusterRole and no NetworkPolicy; two ClusterIP Services, x on 8443 and 8081 selecting
#    the API pods alone and x-portal on 8081 selecting the portal pods alone, and no NodePort; the
#    arguments of the three processes; the registrar's Role is exactly REGISTRAR_ROLE, which
#    products/fingate/internal/registrar/role_test.go holds equal to registrar.RoleRules(); the
#    API's Role reads the definitions only; the TLS passthrough route of the public host to the
#    Service's 8443. The public host is the hostname of the endpoint api in openova.endpoints (what
#    the application controller passes): the route, the certificate and the definitions ConfigMap
#    carry it even when definitions.host is left out. The portal (B11): no API token, the bank-admin
#    arguments only with platformURL and sovereign, the HTTP route of fingate-portal.<namespace>.<domain>
#    by host name to the console Gateway, and the sign-in client bp-sso-bridge registers in the
#    issuer's realm: public, PKCE, one redirect, PS256 access tokens naming the client as audience.
#    Signing (B12): without it fingate-api gets no OpenBao argument and no OpenBao token (B6); with
#    it, the OpenBao address, the role openbao.role, the projected token of audience openbao and
#    transit key <namespace>.fingate-api.<key> with its version, kid, issuer and trust anchor, the
#    version read alike from --set and from a JSON or YAML number.
#    The relay (B13): only with signing and the events family served (no products list serves
#    every released family), fingate-relay runs as fingate-api with no API token, signs with the
#    api's transit key, names events.financialId (else signing.issuer) as the bank, links each event
#    under https://<public host><the basePath of the profile>, the basePath of each profile folder,
#    and no Service selects it.
#    OpenBao (B14): the mounts and the three programs dial the address of the listener stage
#    (global.openbaoListenerStage), and each program trusts the listener by ca.crt of the ConfigMap
#    x-openbao-listener-ca, the reflector's copy of openbao/openbao-listener-ca.
# R  The render refuses an alias the Blueprint does not require, a wrong contract, a path or mount
#    path elsewhere, an empty tag, an http or missing issuer, no endpoint api, an endpoint host that
#    is not a name, a definitions.host other than the endpoint's, a host whose second label is not
#    the namespace (the PKI role fingate-server issues for fingate.<namespace>.* only), and for the
#    portal a client id that is not one, an issuer naming no realm, a profile that is not a folder
#    name, an http trial or platform address, platformURL or sovereign alone and a sovereign that is
#    not a deployment id; and signing (R17) set in part, with a setting it has not, a key that is not
#    a key name, a version that is not a whole number from 1, a kid that is not one and an issuer or
#    trust anchor with a space; and the relay (R18) a setting events has not, a financial id with a
#    space or over 200 characters and a profile without a known base path; and an unknown listener
#    stage (R19).
set -euo pipefail
CHART=${1:?usage: render.sh <chart dir>}
CAPS=$CHART/../../../platform/_capabilities
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
FAIL=0
check() { if "${@:2}"; then echo "  PASS  $1"; else echo "  FAIL  $1"; FAIL=1; fi; }
q() { yq ea "[$1] | .[]" "$2"; }   # q <expression> <render>: every result over all documents
kinds() { yq ea '[.kind] | sort | join(" ")' "$1"; }
REGISTRAR_ROLE='[{"apiGroups":["orgs.openova.io"],"resources":["partnerclients"],"verbs":["create","get","list","watch","update","delete"]},{"apiGroups":[""],"resources":["configmaps"],"resourceNames":["fingate-definitions"],"verbs":["get","watch"]}]'
CI=$CHART/ci/render-values.yaml
refused() {  # refused <message> [helm flags]: the ci render with these flags fails with <message>
  local msg=$1
  shift
  ! helm template x "$CHART" -f "$CI" "$@" >/dev/null 2>"$TMP/err" && grep -q -F -- "$msg" "$TMP/err"
}

echo "U  defaults"
helm template x "$CHART" >"$TMP/off.yaml"
check "U1 only the three ServiceAccounts render, the API's and the registrar's mounting an API token, the portal's none" \
  test "$(q 'select(.kind == "ServiceAccount") | .metadata.name + "=" + (.automountServiceAccountToken | tostring)' "$TMP/off.yaml" | sort | tr '\n' ' ')|$(kinds "$TMP/off.yaml")" = "fingate-api=true fingate-portal=false fingate-registrar=true |ServiceAccount ServiceAccount ServiceAccount"

echo "B  bound"
helm template x "$CHART" -f "$CI" >"$TMP/on.yaml"
check "B1 the kinds of one Application" \
  test "$(kinds "$TMP/on.yaml")" = "ConfigMap ConfigMap ConfigMap Deployment Deployment Deployment HTTPRoute Role Role RoleBinding RoleBinding SecretProviderClass SecretProviderClass Service Service ServiceAccount ServiceAccount ServiceAccount TLSRoute"
want=$(yq '.spec.contracts[] | select(.version == "v1") | .keys[].name' "$CAPS/postgres.yaml" | tr '\n' ' ')
q 'select(.kind == "SecretProviderClass" and .metadata.name == "x-db") | .spec.parameters.objects' "$TMP/on.yaml" >"$TMP/db.yaml"
check "B2 db: the objects are the keys of postgres v1 in the contract file's order" \
  test "$(yq '.[].objectName' "$TMP/db.yaml" | tr '\n' ' ')" = "$want" -a -n "$want"
check "B2 db: each object reads its own key from mounted/data/default/shared/binding-db/e1 under the role workload" \
  test "$(yq '[.[] | select(.secretPath == "mounted/data/default/shared/binding-db/e1" and .secretKey == .objectName)] | length' "$TMP/db.yaml")/$(q 'select(.metadata.name == "x-db") | .spec.parameters.roleName' "$TMP/on.yaml")" = "$(yq '. | length' "$TMP/db.yaml")/workload"
q 'select(.kind == "SecretProviderClass" and .metadata.name == "x-tls") | .spec.parameters.objects' "$TMP/on.yaml" >"$TMP/tls.yaml"
check "B3 the serving certificate: certificate, key and issuing CA of one PUT to pki-partner/issue/fingate-server for the host and the Service" \
  test "$(yq '.[] | .objectName + "=" + .secretKey + " " + .method + " " + .secretPath + " " + .secretArgs.common_name + " " + .secretArgs.alt_names' "$TMP/tls.yaml" | tr '\n' '|')" = "tls.crt=certificate PUT pki-partner/issue/fingate-server fingate.default.omani.homes x.default.svc|tls.key=private_key PUT pki-partner/issue/fingate-server fingate.default.omani.homes x.default.svc|ca.crt=issuing_ca PUT pki-partner/issue/fingate-server fingate.default.omani.homes x.default.svc|"
check "B3 the serving certificate is asked under the role fingate-server, audience openbao" \
  test "$(q 'select(.metadata.name == "x-tls") | .spec.provider + "/" + .spec.parameters.roleName + "/" + .spec.parameters.audience' "$TMP/on.yaml")" = "openbao/fingate-server/openbao"
check "B4 no Secret, ClusterRole, ClusterRoleBinding, Job, CronJob, NetworkPolicy, env, secretKeyRef or secretObjects" \
  test "$(grep -c -E '^kind: (Secret|ClusterRole|ClusterRoleBinding|Job|CronJob|NetworkPolicy)$|secretKeyRef|secretObjects|^ *env:' "$TMP/on.yaml" || true)" = 0
check "B5 two ClusterIP Services: x on tls 8443 and authz 8081, x-portal on http 8081, each to its own named container port, no nodePort" \
  test "$(q 'select(.kind == "Service") | .metadata.name + " " + .spec.type + " " + (.spec.ports | map(.name + ":" + (.port | tostring) + ":" + (.targetPort | tostring) + ":" + (has("nodePort") | tostring)) | join(","))' "$TMP/on.yaml" | sort | tr '\n' '|')" = "x ClusterIP tls:8443:tls:false,authz:8081:authz:false|x-portal ClusterIP http:8081:http:false|"
check "B5 no NodePort anywhere" test "$(grep -c -E 'NodePort|nodePort' "$TMP/on.yaml" || true)" = 0
svc() { q "select(.kind == \"Service\" and .metadata.name == \"$1\") | .spec.selector | to_entries | map(.key + \"=\" + .value) | join(\",\")" "$TMP/on.yaml"; }
pods() { q "select(.kind == \"Deployment\" and .metadata.name == \"$1\") | .spec.template.metadata.labels | to_entries | map(.key + \"=\" + .value) | join(\",\")" "$TMP/on.yaml"; }
selects() { local l sel; sel=$(svc "$1"); l=",$(pods "$2"),"; [ -n "$sel" ] || return 1; for kv in ${sel//,/ }; do [[ $l == *",$kv,"* ]] || return 1; done; }
skips() { ! selects "$@"; }
check "B5 the Service x selects the API pods" selects x x-api
check "B5 the Service x does not select the registrar pods" skips x x-registrar
check "B5 the Service x does not select the portal pods" skips x x-portal
check "B5 the Service x-portal selects the portal pods" selects x-portal x-portal
check "B5 the Service x-portal does not select the API pods" skips x-portal x-api
check "B5 the Service x-portal does not select the registrar pods" skips x-portal x-registrar
args() { q "select(.kind == \"Deployment\" and .metadata.name == \"$1\") | .spec.template.spec.containers[0] | .command[0] + \" \" + (.args | join(\" \"))" "${2:-$TMP/on.yaml}"; }
API="/fingate-api --listen=:8443 --authz-listen=:8081 --health-listen=:8080 --cert-file=/tls/tls.crt --key-file=/tls/tls.key --client-ca-file=/tls/ca.crt --ledger-ca-file=/tls/ca.crt --database-dir=/bindings/db --namespace=default --profiles-dir=/profiles --issuer=https://auth.t01.omani.works/realms/acme --jwks-url=https://auth.t01.omani.works/realms/acme/protocol/openid-connect/certs"
check "B6 fingate-api's arguments, no OpenBao argument without signing" test "$(args x-api)" = "$API"
check "B6 the registrar's arguments" \
  test "$(args x-registrar)" = "/fingate-registrar --health-listen=:8080 --database-dir=/bindings/db --namespace=default --profiles-dir=/profiles --openbao-url=https://openbao.openbao.svc.cluster.local:8202 --openbao-ca-file=/etc/openbao-listener-ca/ca.crt --openbao-role=fingate-registrar --openbao-token-file=/var/run/secrets/openbao/token"
check "B6 each Deployment runs as its own ServiceAccount, Recreate, one replica" \
  test "$(q 'select(.kind == "Deployment") | .metadata.name + ":" + .spec.template.spec.serviceAccountName + "/" + .spec.strategy.type + "/" + (.spec.replicas | tostring)' "$TMP/on.yaml" | sort | tr '\n' ' ')" = "x-api:fingate-api/Recreate/1 x-portal:fingate-portal/Recreate/1 x-registrar:fingate-registrar/Recreate/1 "
check "B6 the mounts: the API the binding and the certificate, the registrar the binding, its OpenBao token and the listener's CA, the portal the binding alone" \
  test "$(q 'select(.kind == "Deployment") | .metadata.name + ":" + (.spec.template.spec.containers[0].volumeMounts | map(.name + "=" + .mountPath) | join(","))' "$TMP/on.yaml" | sort | tr '\n' ' ')" = "x-api:binding-db=/bindings/db,tls=/tls x-portal:binding-db=/bindings/db x-registrar:binding-db=/bindings/db,openbao-token=/var/run/secrets/openbao,openbao-listener-ca=/etc/openbao-listener-ca "
check "B6 the registrar's OpenBao token is a projected token of audience openbao" \
  test "$(q 'select(.metadata.name == "x-registrar") | .spec.template.spec.volumes[] | select(.name == "openbao-token") | .projected.sources[0].serviceAccountToken | .audience + "/" + (.expirationSeconds | tostring)' "$TMP/on.yaml")" = "openbao/600"
check "B7 every container has /healthz liveness and /readyz readiness on port health" \
  test "$(q 'select(.kind == "Deployment") | .spec.template.spec.containers[] | .livenessProbe.httpGet.path + .readinessProbe.httpGet.path + .readinessProbe.httpGet.port' "$TMP/on.yaml" | tr '\n' ' ')" = "/healthz/readyzhealth /healthz/readyzhealth /healthz/readyzhealth "
check "B7 the three containers run as non-root, read-only root, no privilege escalation" \
  test "$(q 'select(.kind == "Deployment") | .spec.template.spec.containers[0].securityContext | (.runAsNonRoot | tostring) + "/" + (.readOnlyRootFilesystem | tostring) + "/" + (.allowPrivilegeEscalation | tostring)' "$TMP/on.yaml" | tr '\n' ' ')" = "true/true/false true/true/false true/true/false "
check "B7 the API pods carry the label the authorisation fence admits Keycloak by" \
  test "$(q 'select(.metadata.name == "x-api") | .spec.template.metadata.labels."fingate.openova.io/listener"' "$TMP/on.yaml")" = "authz"
check "B8 the registrar's Role is exactly registrar.RoleRules()" \
  test "$(q 'select(.kind == "Role" and .metadata.name == "fingate-registrar") | .rules | to_json(0)' "$TMP/on.yaml")" = "$REGISTRAR_ROLE"
check "B8 the API's Role reads the definitions ConfigMap and nothing else" \
  test "$(q 'select(.kind == "Role" and .metadata.name == "fingate-api") | .rules | to_json(0)' "$TMP/on.yaml")" = '[{"apiGroups":[""],"resources":["configmaps"],"resourceNames":["fingate-definitions"],"verbs":["get","watch"]}]'
check "B8 each RoleBinding gives its Role to the ServiceAccount of the same name alone" \
  test "$(q 'select(.kind == "RoleBinding") | .metadata.name + ":" + .roleRef.kind + "/" + .roleRef.name + ":" + (.subjects | map(.name) | join(","))' "$TMP/on.yaml" | tr '\n' ' ')" = "fingate-api:Role/fingate-api:fingate-api fingate-registrar:Role/fingate-registrar:fingate-registrar "
q 'select(.metadata.name == "fingate-definitions") | .data."definitions.yaml"' "$TMP/on.yaml" >"$TMP/defs.yaml"
check "B9 the definitions ConfigMap carries the document written" \
  test "$(yq -o=json -I=0 'sort_keys(..)' "$TMP/defs.yaml")" = "$(yq -o=json -I=0 '.definitions | sort_keys(..)' "$CI")"
helm template x "$CHART" -f "$CI" --set definitions.host= --set 'openova.endpoints[0].hostname=fingate.default.omani.rest' >"$TMP/ep.yaml"
check "B9 with definitions.host left out, the route, the certificate and the ConfigMap carry the host of the endpoint api" \
  test "$(q 'select(.kind == "TLSRoute") | .spec.hostnames[0]' "$TMP/ep.yaml") $(q 'select(.metadata.name == "x-tls") | .spec.parameters.objects' "$TMP/ep.yaml" | yq '[.[].secretArgs.common_name] | unique | join(",")') $(q 'select(.metadata.name == "fingate-definitions") | .data."definitions.yaml"' "$TMP/ep.yaml" | yq '.host')" = "fingate.default.omani.rest fingate.default.omani.rest fingate.default.omani.rest"
check "B10 the route passes the public host through to Service x on 8443 by the console gateway" \
  test "$(q 'select(.kind == "TLSRoute") | .spec.hostnames[0] + " " + .spec.parentRefs[0].name + "/" + .spec.parentRefs[0].namespace + "/" + (.spec.parentRefs[0] | has("sectionName") | tostring) + " " + .spec.rules[0].backendRefs[0].name + ":" + (.spec.rules[0].backendRefs[0].port | tostring)' "$TMP/on.yaml")" = "fingate.default.omani.homes cilium-gateway-console/kube-system/false x:8443"
check "B10 route.parentRef.sectionName names the listener when set" \
  test "$(helm template x "$CHART" -f "$CI" --set route.parentRef.sectionName=console-tls-acme-fingate | yq ea '[select(.kind == "TLSRoute") | .spec.parentRefs[0].sectionName] | .[]')" = "console-tls-acme-fingate"
PORTAL="/fingate-portal --listen=:8081 --health-listen=:8080 --database-dir=/bindings/db --profile-dir=/profiles/rw-4.0.0 --issuer=https://auth.t01.omani.works/realms/acme --jwks-url=https://auth.t01.omani.works/realms/acme/protocol/openid-connect/certs --client-id=fingate-portal"
check "B11 the portal's arguments: no trial and no bank-admin screens unless given" test "$(args x-portal)" = "$PORTAL"
helm template x "$CHART" -f "$CI" --set portal.trialURL=https://sandbox.t01.omani.works/ --set portal.platformURL=https://console.t01.omani.works/ --set portal.sovereign=d3adb33f --set openova.application.name=open-banking --set openova.application.namespace=default >"$TMP/adm.yaml"
check "B11 trialURL, platformURL and sovereign add the trial and the Application route of openova.application" \
  test "$(args x-portal "$TMP/adm.yaml")" = "$PORTAL --trial-url=https://sandbox.t01.omani.works/ --platform-url=https://console.t01.omani.works --sovereign=d3adb33f --application=open-banking --namespace=default"
check "B11 without openova.application the Application is the release in its namespace" \
  test "$(args x-portal <(helm template x "$CHART" -f "$CI" --set portal.platformURL=https://console.t01.omani.works --set portal.sovereign=d3adb33f))" = "$PORTAL --platform-url=https://console.t01.omani.works --sovereign=d3adb33f --application=x --namespace=default"
check "B11 the portal's pods mount no API token" \
  test "$(q 'select(.kind == "Deployment" and .metadata.name == "x-portal") | .spec.template.spec.automountServiceAccountToken' "$TMP/on.yaml")" = "false"
route='select(.kind == "HTTPRoute") | .spec.hostnames[0] + " " + .spec.parentRefs[0].name + "/" + .spec.parentRefs[0].namespace + "/" + (.spec.parentRefs[0] | has("sectionName") | tostring) + " " + .spec.rules[0].matches[0].path.type + ":" + .spec.rules[0].matches[0].path.value + " " + .spec.rules[0].backendRefs[0].name + ":" + (.spec.rules[0].backendRefs[0].port | tostring)'
check "B11 the HTTP route of fingate-portal.default.omani.homes to x-portal on 8081 by the console gateway, by host name" \
  test "$(q "$route" "$TMP/on.yaml")" = "fingate-portal.default.omani.homes cilium-gateway-console/kube-system/false PathPrefix:/ x-portal:8081"
check "B11 the portal's route names no listener when route.parentRef.sectionName names the passthrough one" \
  test "$(q "$route" <(helm template x "$CHART" -f "$CI" --set route.parentRef.sectionName=console-tls-acme-fingate))" = "fingate-portal.default.omani.homes cilium-gateway-console/kube-system/false PathPrefix:/ x-portal:8081"
reg='select(.kind == "ConfigMap" and .metadata.name == "x-portal-sso-registration") | .metadata.labels."sso.openova.io/app-registration" + "/" + .metadata.labels."catalyst.openova.io/org-slug" + "/" + .data.realm'
check "B11 the sign-in client is registered for bp-sso-bridge in the issuer's realm" test "$(q "$reg" "$TMP/on.yaml")" = "fingate-portal/acme/acme"
q 'select(.metadata.name == "x-portal-sso-registration") | .data."client.json"' "$TMP/on.yaml" >"$TMP/client.json"
check "B11 the client is public with the code flow alone" \
  test "$(yq -p=json -oy '[.clientId, .publicClient, .standardFlowEnabled, .directAccessGrantsEnabled, .implicitFlowEnabled, .serviceAccountsEnabled] | map(tostring) | join(" ")' "$TMP/client.json")" = "fingate-portal true true false false false"
check "B11 the client's one redirect is the portal's root and its one web origin the portal" \
  test "$(yq -p=json -oy '(.redirectUris | join(",")) + " " + (.webOrigins | join(","))' "$TMP/client.json")" = "https://fingate-portal.default.omani.homes/ https://fingate-portal.default.omani.homes"
check "B11 the client asks PKCE S256 and signs access tokens PS256" \
  test "$(yq -p=json -oy '.attributes."pkce.code.challenge.method" + " " + .attributes."access.token.signed.response.alg"' "$TMP/client.json")" = "S256 PS256"
check "B11 the access token carries the realm roles and the client as audience, the ID token not" \
  test "$(yq -p=json -oy '(.defaultClientScopes | join(",")) + " " + (.protocolMappers | map(.protocolMapper + ":" + .config."included.client.audience" + ":" + .config."access.token.claim" + ":" + .config."id.token.claim") | join(","))' "$TMP/client.json")" = "web-origins,openid,profile,email,roles oidc-audience-mapper:fingate-portal:true:false"
check "B11 with the endpoint host fingate.default.omani.rest, the portal's route and redirect follow it" \
  test "$(q 'select(.kind == "HTTPRoute") | .spec.hostnames[0]' "$TMP/ep.yaml") $(q 'select(.metadata.name == "x-portal-sso-registration") | .data."client.json"' "$TMP/ep.yaml" | yq -p=json -oy '.redirectUris[0]')" = "fingate-portal.default.omani.rest https://fingate-portal.default.omani.rest/"
helm template x "$CHART" -f "$CI" --set portal.clientId=acme-devs --set openova.identity.issuerURL=https://auth.t01.omani.works/realms/bank-two >"$TMP/cid.yaml"
check "B11 portal.clientId and the issuer's realm name the client, its audience, its realm and the portal's arguments" \
  test "$(q "$reg" "$TMP/cid.yaml") $(q 'select(.metadata.name == "x-portal-sso-registration") | .data."client.json"' "$TMP/cid.yaml" | yq -p=json -oy '.clientId + ":" + .protocolMappers[0].config."included.client.audience"') $(args x-portal "$TMP/cid.yaml" | tr ' ' '\n' | grep -E '^--(client-id|issuer)=' | tr '\n' ' ')" = "acme-devs/bank-two/bank-two acme-devs:acme-devs --issuer=https://auth.t01.omani.works/realms/bank-two --client-id=acme-devs "
SIGN=(--set signing.key=answers --set signing.version=3 --set signing.kid=acme-2026.1 --set signing.issuer=https://fingate.default.omani.homes --set signing.trustAnchor=omani.homes)
SIGNED="$API --openbao-url=https://openbao.openbao.svc.cluster.local:8202 --openbao-ca-file=/etc/openbao-listener-ca/ca.crt --openbao-role=workload --openbao-token-file=/var/run/secrets/openbao/token --signing-key=default.fingate-api.answers --signing-key-version=3 --signing-kid=acme-2026.1 --signing-issuer=https://fingate.default.omani.homes --trust-anchor=omani.homes"
helm template x "$CHART" -f "$CI" "${SIGN[@]}" >"$TMP/sign.yaml"
check "B12 signing gives fingate-api OpenBao, the role openbao.role and transit key <namespace>.fingate-api.<key> with its version, kid, issuer and trust anchor" \
  test "$(args x-api "$TMP/sign.yaml")" = "$SIGNED"
check "B12 signing mounts the OpenBao token in fingate-api, a projected token of audience openbao" \
  test "$(q 'select(.metadata.name == "x-api") | .spec.template.spec | (.containers[0].volumeMounts | map(.name + "=" + .mountPath + "=" + (.readOnly | tostring)) | join(",")) + " " + (.volumes[] | select(.name == "openbao-token") | .projected.sources[0].serviceAccountToken | .audience + "/" + (.expirationSeconds | tostring) + "/" + .path)' "$TMP/sign.yaml")" = "binding-db=/bindings/db=true,tls=/tls=true,openbao-token=/var/run/secrets/openbao=true,openbao-listener-ca=/etc/openbao-listener-ca=true openbao/600/token"
check "B12 a version given as a JSON number signs alike" \
  test "$(args x-api <(helm template x "$CHART" -f "$CI" --set-json 'signing={"key":"answers","version":3,"kid":"acme-2026.1","issuer":"https://fingate.default.omani.homes","trustAnchor":"omani.homes"}'))" = "$SIGNED"
printf 'signing:\n  key: answers\n  version: 3\n  kid: acme-2026.1\n  issuer: https://fingate.default.omani.homes\n  trustAnchor: omani.homes\n' >"$TMP/sign-values.yaml"
check "B12 a version given as a YAML number signs alike" test "$(args x-api <(helm template x "$CHART" -f "$CI" -f "$TMP/sign-values.yaml"))" = "$SIGNED"
check "B12 an issuer with a hash and a colon is one argument" \
  test "$(q 'select(.metadata.name == "x-api") | .spec.template.spec.containers[0].args[] | select(test("^--signing-issuer="))' <(helm template x "$CHART" -f "$CI" "${SIGN[@]}" --set 'signing.issuer=acme:bank#1'))" = "--signing-issuer=acme:bank#1"
EV=(--set-json 'definitions.products=["accounts","events"]')
helm template x "$CHART" -f "$CI" "${SIGN[@]}" "${EV[@]}" >"$TMP/relay.yaml"
RELAY="/fingate-relay --health-listen=:8080 --database-dir=/bindings/db --openbao-url=https://openbao.openbao.svc.cluster.local:8202 --openbao-ca-file=/etc/openbao-listener-ca/ca.crt --openbao-role=workload --openbao-token-file=/var/run/secrets/openbao/token --signing-key=default.fingate-api.answers --signing-key-version=3 --signing-kid=acme-2026.1 --signing-issuer=https://fingate.default.omani.homes --financial-id=https://fingate.default.omani.homes --api-base=https://fingate.default.omani.homes/open-banking/v4.0"
check "B13 with signing and events served, the relay signs with the api's transit key, names the issuer as the bank and links under the public host and the profile's base path" \
  test "$(args x-relay "$TMP/relay.yaml")" = "$RELAY"
check "B13 the relay adds one Deployment and nothing else" \
  test "$(kinds "$TMP/relay.yaml")" = "ConfigMap ConfigMap ConfigMap Deployment Deployment Deployment Deployment HTTPRoute Role Role RoleBinding RoleBinding SecretProviderClass SecretProviderClass Service Service ServiceAccount ServiceAccount ServiceAccount TLSRoute"
check "B13 the relay runs as fingate-api, rolling, one replica, with no API token and a health port alone" \
  test "$(q 'select(.metadata.name == "x-relay") | .spec | .template.spec.serviceAccountName + "/" + (.strategy | .type + ":" + (.rollingUpdate.maxUnavailable | tostring)) + "/" + (.replicas | tostring) + "/" + (.template.spec.automountServiceAccountToken | tostring) + "/" + (.template.spec.containers[0].ports | map(.name + ":" + (.containerPort | tostring)) | join(","))' "$TMP/relay.yaml")" = "fingate-api/RollingUpdate:1/1/false/health:8080"
check "B13 the relay mounts the binding and its OpenBao token, a projected token of audience openbao" \
  test "$(q 'select(.metadata.name == "x-relay") | .spec.template.spec | (.containers[0].volumeMounts | map(.name + "=" + .mountPath + "=" + (.readOnly | tostring)) | join(",")) + " " + (.volumes[] | select(.name == "openbao-token") | .projected.sources[0].serviceAccountToken | .audience + "/" + (.expirationSeconds | tostring) + "/" + .path)' "$TMP/relay.yaml")" = "binding-db=/bindings/db=true,openbao-token=/var/run/secrets/openbao=true,openbao-listener-ca=/etc/openbao-listener-ca=true openbao/600/token"
check "B13 the relay has the probes and the security context of the other processes" \
  test "$(q 'select(.metadata.name == "x-relay") | .spec.template.spec.containers[0] | .livenessProbe.httpGet.path + .readinessProbe.httpGet.path + .readinessProbe.httpGet.port + " " + (.securityContext | (.runAsNonRoot | tostring) + "/" + (.readOnlyRootFilesystem | tostring) + "/" + (.allowPrivilegeEscalation | tostring))' "$TMP/relay.yaml")" = "/healthz/readyzhealth true/true/false"
# B14: OpenBao's address follows the listener stage, and each program trusts its TLS listener.
BAO=openbao.openbao.svc.cluster.local PLAIN=8200
check "B14 the CA of the listener is the reflector's copy of openbao/openbao-listener-ca in the release namespace, without data" \
  test "$(q 'select(.metadata.name == "x-openbao-listener-ca") | .kind + " " + .metadata.namespace + " " + .metadata.annotations."reflector.v1.k8s.emberstack.com/reflects" + " " + (has("data") | tostring)' "$TMP/relay.yaml")" = "ConfigMap default openbao/openbao-listener-ca false"
check "B14 fingate-api, the registrar and the relay wait for the key ca.crt of that ConfigMap, the portal mounts none" \
  test "$(q 'select(.kind == "Deployment") | .metadata.name + ":" + ([.spec.template.spec.volumes[] | select(.name == "openbao-listener-ca") | .configMap | .name + "/" + .items[0].key + ">" + .items[0].path + "/" + (has("optional") | tostring)] | join(","))' "$TMP/relay.yaml" | sort | tr '\n' ' ')" = "x-api:x-openbao-listener-ca/ca.crt>ca.crt/false x-portal: x-registrar:x-openbao-listener-ca/ca.crt>ca.crt/false x-relay:x-openbao-listener-ca/ca.crt>ca.crt/false "
addrs() { q '(select(.kind == "SecretProviderClass") | .spec.parameters.openbaoAddress), (select(.kind == "Deployment") | .spec.template.spec.containers[0].args[] | select(test("^--openbao-url=")) | sub("^--openbao-url="; ""))' "$1" | sort | uniq -c | awk '{print $1, $2}'; }
for at in "=https://$BAO:8202" "tls=https://$BAO:8202" "both-clients-tls=https://$BAO:8202" "both-clients-plain=http://$BAO:$PLAIN"; do
  check "B14 at the listener stage '${at%%=*}' the two mounts and the three programs dial ${at#*=}" \
    test "$(addrs <(helm template x "$CHART" -f "$CI" "${SIGN[@]}" "${EV[@]}" --set "global.openbaoListenerStage=${at%%=*}"))" = "5 ${at#*=}"
done
check "B14 openbao.addr, when given, is the address of all five" \
  test "$(addrs <(helm template x "$CHART" -f "$CI" "${SIGN[@]}" "${EV[@]}" --set openbao.addr=https://bao.example:8202))" = "5 https://bao.example:8202"
misses() {  # misses <service> <deployment> <render>: the Service's selector asks a label the pods lack
  local sel pods
  sel=$(q "select(.kind == \"Service\" and .metadata.name == \"$1\") | .spec.selector | to_entries | .[] | .key + \"=\" + .value" "$3" | sort)
  pods=$(q "select(.kind == \"Deployment\" and .metadata.name == \"$2\") | .spec.template.metadata.labels | to_entries | .[] | .key + \"=\" + .value" "$3" | sort)
  [ -n "$sel" ] && [ -n "$pods" ] && [ -n "$(comm -23 <(echo "$sel") <(echo "$pods"))" ]
}
check "B13 the Service x does not select the relay pods" misses x x-relay "$TMP/relay.yaml"
check "B13 the Service x-portal does not select the relay pods" misses x-portal x-relay "$TMP/relay.yaml"
check "B13 events.financialId names the bank at the partners" \
  test "$(args x-relay <(helm template x "$CHART" -f "$CI" "${SIGN[@]}" "${EV[@]}" --set events.financialId=0015800001041RHAAY) | tr ' ' '\n' | grep -e '^--financial-id=')" = "--financial-id=0015800001041RHAAY"
check "B13 without a products list every released family is served, the relay with them" \
  test "$(args x-relay <(helm template x "$CHART" -f "$CI" "${SIGN[@]}" --set definitions.products=null))" = "$RELAY"
relays() { q 'select(.kind == "Deployment" and .metadata.name == "x-relay") | .metadata.name' "$1" | wc -l; }
check "B13 no relay without signing, though events are served" \
  test "$(relays <(helm template x "$CHART" -f "$CI" "${EV[@]}"))" = 0
check "B13 no relay when the products list lacks events" test "$(relays "$TMP/sign.yaml")" = 0
check "B13 no relay when the products list is empty" \
  test "$(relays <(helm template x "$CHART" -f "$CI" "${SIGN[@]}" --set-json 'definitions.products=[]'))" = 0
for profile in "$CHART"/../profiles/*/profile.yaml; do
  name=$(basename "$(dirname "$profile")")
  check "B13 the relay links the events of profile $name under its basePath $(yq '.basePath' "$profile")" \
    test "$(args x-relay <(helm template x "$CHART" -f "$CI" "${SIGN[@]}" "${EV[@]}" --set definitions.profile="$name") | tr ' ' '\n' | grep -e '^--api-base=')" = "--api-base=https://fingate.default.omani.homes$(yq '.basePath' "$profile")"
done

echo "R  refusals"
check "R1 an alias the Blueprint does not require" refused "requires no alias cache" --set bindings.cache.capability=postgres
check "R2 a wrong contract" refused 'bindings.db is "object-storage/v1", want postgres/v1' --set bindings.db.capability=object-storage
check "R3 a path in another namespace" refused "path \"mounted/data/other/shared/binding-db/e1\" is not" --set bindings.db.path=mounted/data/other/shared/binding-db/e1
check "R4 a mount path elsewhere" refused 'mountPath "/data", want /bindings/db' --set bindings.db.mountPath=/data
check "R5 an empty image tag" refused "image.tag is empty" --set image.tag=
check "R6 an http issuer" refused 'the issuer "http://auth.t01.omani.works/realms/acme" is not an https' --set openova.identity.issuerURL=http://auth.t01.omani.works/realms/acme
check "R6 no issuer" refused 'the issuer "" is not an https' --set openova.identity.issuerURL=
check "R7 no endpoint api" refused "no public host: openova.endpoints has no endpoint api" --set 'openova.endpoints[0].name=web'
check "R7 an endpoint api without a hostname" refused "no public host: openova.endpoints has no endpoint api" --set 'openova.endpoints[0].hostname='
check "R7 an endpoint host that is not a name" refused 'the host "fingate default" of the endpoint api is not a host name' --set 'openova.endpoints[0].hostname=fingate default'
check "R8 a definitions.host other than the endpoint's" refused 'definitions.host "fingate.default.omani.rest" differs from "fingate.default.omani.homes"' --set definitions.host=fingate.default.omani.rest
check "R9 a host whose second label is not the namespace" refused 'the host "fingate.acme.omani.homes" is not fingate.default.<domain>' --set definitions.host= --set 'openova.endpoints[0].hostname=fingate.acme.omani.homes'
check "R10 a portal client id that is not one" refused 'portal.clientId "Fingate_Portal" is not a client id' --set portal.clientId=Fingate_Portal
check "R10 no portal client id" refused 'portal.clientId "" is not a client id' --set portal.clientId=
check "R11 an issuer that names no realm" refused 'the issuer "https://auth.t01.omani.works" names no realm' --set openova.identity.issuerURL=https://auth.t01.omani.works
check "R12 a profile that is not a folder of the image" refused 'definitions.profile "../rw" is not a profile of the image' --set definitions.profile=../rw
check "R12 no profile" refused 'definitions.profile "" is not a profile of the image' --set definitions.profile=
check "R13 an http trial address" refused 'portal.trialURL "http://sandbox.t01.omani.works" is not an https address' --set portal.trialURL=http://sandbox.t01.omani.works
check "R14 platformURL alone" refused "portal.platformURL and portal.sovereign go together" --set portal.platformURL=https://console.t01.omani.works
check "R14 sovereign alone" refused "portal.platformURL and portal.sovereign go together" --set portal.sovereign=d3adb33f
check "R15 an http platform address" refused 'portal.platformURL "http://console.t01.omani.works" is not an https address' --set portal.platformURL=http://console.t01.omani.works --set portal.sovereign=d3adb33f
check "R16 a sovereign that is not a deployment id" refused 'portal.sovereign "d3/adb" is not a deployment id' --set portal.platformURL=https://console.t01.omani.works --set portal.sovereign=d3/adb
check "R17 signing in part" refused "signing.version is missing: key, version, kid, issuer and trustAnchor go together" --set signing.key=answers
check "R17 signing without a trust anchor" refused "signing.trustAnchor is missing" "${SIGN[@]}" --set signing.trustAnchor=
check "R17 a setting signing has not" refused "signing.role is not a setting of signing" "${SIGN[@]}" --set signing.role=workload
check "R17 a key that is not a key name" refused 'signing.key "Answers" is not the name of a transit key' "${SIGN[@]}" --set signing.key=Answers
check "R17 a key that names another service account's key" refused 'signing.key "fingate-ledger.answers" is not the name of a transit key' "${SIGN[@]}" --set signing.key=fingate-ledger.answers
check "R17 version 0" refused 'signing.version "0" is not a version' "${SIGN[@]}" --set signing.version=0
check "R17 a version that is not whole" refused 'signing.version "1.5" is not a version' "${SIGN[@]}" --set signing.version=1.5
check "R17 a version given as text" refused 'signing.version "3" is not a version' "${SIGN[@]}" --set-string signing.version=3
check "R17 a kid that is not one" refused 'signing.kid "acme/2026" is not a kid' "${SIGN[@]}" --set signing.kid=acme/2026
check "R17 an issuer with a space" refused 'signing.issuer "acme bank" has a space' "${SIGN[@]}" --set 'signing.issuer=acme bank'
check "R17 a trust anchor with a space" refused 'signing.trustAnchor "omani homes" has a space' "${SIGN[@]}" --set 'signing.trustAnchor=omani homes'
check "R18 a setting events has not, even with no relay" refused "events.url is not a setting of events (financialId)" --set events.url=https://partner.example
check "R18 a financial id with a space" refused 'events.financialId "acme bank" has a space or is longer than 200' "${SIGN[@]}" "${EV[@]}" --set 'events.financialId=acme bank'
check "R18 a financial id over 200 characters" refused "has a space or is longer than 200" "${SIGN[@]}" "${EV[@]}" --set "events.financialId=$(printf 'a%.0s' $(seq 201))"
check "R18 a profile without a known base path" refused 'the profile "rw-9.9.9" has no base path the chart knows (rw-4.0.0)' "${SIGN[@]}" "${EV[@]}" --set definitions.profile=rw-9.9.9
check "R19 a listener stage that is not one" refused 'global.openbaoListenerStage "plain"' --set global.openbaoListenerStage=plain

[ "$FAIL" = 0 ] || { echo "render: FAILED" >&2; exit 1; }
echo "render: all checks passed"
