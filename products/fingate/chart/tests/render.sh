#!/usr/bin/env bash
# bp-fingate chart test: bash products/fingate/chart/tests/render.sh <chart dir>
#
# U  The chart's defaults (nothing bound): the two ServiceAccounts alone.
# B  The values the application controller and the Organization write (ci/render-values.yaml,
#    namespace default): every kind once as listed; the database binding's objects are the keys of
#    the postgres v1 contract file in its order, each read from the binding's path; the serving
#    certificate issued by pki-partner/issue/fingate-server for the public host and the Service's
#    name under the role fingate-server; no Secret, no secretKeyRef, no secretObjects, no env, no
#    Job, no ClusterRole and no NetworkPolicy; one ClusterIP Service on 8443 and 8081 that selects
#    the API pods alone and no NodePort; the arguments of both processes; the registrar's Role is
#    exactly REGISTRAR_ROLE, which products/fingate/internal/registrar/role_test.go holds equal to
#    registrar.RoleRules(); the API's Role reads the definitions only; the TLS passthrough route of
#    the public host to the Service's 8443. The public host is the hostname of the endpoint api in
#    openova.endpoints (what the application controller passes): the route, the certificate and the
#    definitions ConfigMap carry it even when definitions.host is left out.
# R  The render refuses an alias the Blueprint does not require, a wrong contract, a path or mount
#    path elsewhere, an empty tag, an http or missing issuer, no endpoint api, an endpoint host that
#    is not a name, a definitions.host other than the endpoint's and a host whose second label is
#    not the namespace (the PKI role fingate-server issues for fingate.<namespace>.* only).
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
check "U1 only the two ServiceAccounts render, each mounting an API token" \
  test "$(q 'select(.kind == "ServiceAccount") | .metadata.name + "=" + (.automountServiceAccountToken | tostring)' "$TMP/off.yaml" | tr '\n' ' ')|$(kinds "$TMP/off.yaml")" = "fingate-api=true fingate-registrar=true |ServiceAccount ServiceAccount"

echo "B  bound"
helm template x "$CHART" -f "$CI" >"$TMP/on.yaml"
check "B1 the kinds of one Application" \
  test "$(kinds "$TMP/on.yaml")" = "ConfigMap Deployment Deployment Role Role RoleBinding RoleBinding SecretProviderClass SecretProviderClass Service ServiceAccount ServiceAccount TLSRoute"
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
check "B5 one Service: ClusterIP, ports tls 8443 and authz 8081, no nodePort" \
  test "$(q 'select(.kind == "Service") | .spec.type + " " + (.spec.ports | map(.name + ":" + (.port | tostring) + ":" + (has("nodePort") | tostring)) | join(","))' "$TMP/on.yaml")" = "ClusterIP tls:8443:false,authz:8081:false"
check "B5 no NodePort anywhere" test "$(grep -c -E 'NodePort|nodePort' "$TMP/on.yaml" || true)" = 0
sel=$(q 'select(.kind == "Service") | .spec.selector | to_entries | map(.key + "=" + .value) | join(",")' "$TMP/on.yaml")
pods() { q "select(.kind == \"Deployment\" and .metadata.name == \"$1\") | .spec.template.metadata.labels | to_entries | map(.key + \"=\" + .value) | join(\",\")" "$TMP/on.yaml"; }
selects() { local l; l=",$1,"; for kv in ${sel//,/ }; do [[ $l == *",$kv,"* ]] || return 1; done; }
skips() { ! selects "$1"; }
check "B5 the Service selects the API pods" selects "$(pods x-api)"
check "B5 the Service does not select the registrar pods" skips "$(pods x-registrar)"
args() { q "select(.kind == \"Deployment\" and .metadata.name == \"$1\") | .spec.template.spec.containers[0] | .command[0] + \" \" + (.args | join(\" \"))" "$TMP/on.yaml"; }
check "B6 fingate-api's arguments" \
  test "$(args x-api)" = "/fingate-api --listen=:8443 --authz-listen=:8081 --health-listen=:8080 --cert-file=/tls/tls.crt --key-file=/tls/tls.key --client-ca-file=/tls/ca.crt --ledger-ca-file=/tls/ca.crt --database-dir=/bindings/db --namespace=default --profiles-dir=/profiles --issuer=https://auth.t01.omani.works/realms/acme --jwks-url=https://auth.t01.omani.works/realms/acme/protocol/openid-connect/certs"
check "B6 the registrar's arguments" \
  test "$(args x-registrar)" = "/fingate-registrar --health-listen=:8080 --database-dir=/bindings/db --namespace=default --profiles-dir=/profiles --openbao-url=http://openbao.openbao.svc.cluster.local:8200 --openbao-role=fingate-registrar --openbao-token-file=/var/run/secrets/openbao/token"
check "B6 each Deployment runs as its own ServiceAccount, Recreate, one replica" \
  test "$(q 'select(.kind == "Deployment") | .spec.template.spec.serviceAccountName + "/" + .spec.strategy.type + "/" + (.spec.replicas | tostring)' "$TMP/on.yaml" | tr '\n' ' ')" = "fingate-api/Recreate/1 fingate-registrar/Recreate/1 "
check "B6 the mounts: the API the binding and the certificate, the registrar the binding and its OpenBao token" \
  test "$(q 'select(.kind == "Deployment") | .spec.template.spec.containers[0].volumeMounts | map(.name + "=" + .mountPath) | join(",")' "$TMP/on.yaml" | tr '\n' ' ')" = "binding-db=/bindings/db,tls=/tls binding-db=/bindings/db,openbao-token=/var/run/secrets/openbao "
check "B6 the registrar's OpenBao token is a projected token of audience openbao" \
  test "$(q 'select(.metadata.name == "x-registrar") | .spec.template.spec.volumes[] | select(.name == "openbao-token") | .projected.sources[0].serviceAccountToken | .audience + "/" + (.expirationSeconds | tostring)' "$TMP/on.yaml")" = "openbao/600"
check "B7 every container has /healthz liveness and /readyz readiness on port health" \
  test "$(q 'select(.kind == "Deployment") | .spec.template.spec.containers[] | .livenessProbe.httpGet.path + .readinessProbe.httpGet.path + .readinessProbe.httpGet.port' "$TMP/on.yaml" | tr '\n' ' ')" = "/healthz/readyzhealth /healthz/readyzhealth "
check "B7 both containers run as non-root, read-only root, no privilege escalation" \
  test "$(q 'select(.kind == "Deployment") | .spec.template.spec.containers[0].securityContext | (.runAsNonRoot | tostring) + "/" + (.readOnlyRootFilesystem | tostring) + "/" + (.allowPrivilegeEscalation | tostring)' "$TMP/on.yaml" | tr '\n' ' ')" = "true/true/false true/true/false "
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

[ "$FAIL" = 0 ] || { echo "render: FAILED" >&2; exit 1; }
echo "render: all checks passed"
