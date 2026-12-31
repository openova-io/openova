#!/usr/bin/env bash
# bp-cortex chart test: bash products/cortex/chart/tests/render.sh [<chart dir>]
# Without an argument it tests the chart it lives in.
#
# U  The chart's defaults (nothing bound): the four ServiceAccounts, the release fence and the fetch
#    Jobs' fence, whole, and the fetch Jobs' Cilium deny where cilium.io/v2 is served.
# B  The values the application controller writes (ci/render-values.yaml, namespace default): every
#    kind once as listed; one SecretProviderClass per alias whose objects are the keys of the
#    contract file in its order, each read from the binding's path; the model key from the shared
#    tier; no Secret, no secretKeyRef, no secretObjects, no Job but the function test, no ClusterRole (the A3 count);
#    one ClusterIP Service on 8080 that selects the query process alone and no NodePort; the
#    arguments of both processes, the agent-token issuer and Organization named from the realm or
#    set, and in the realm sovereign without one no --organization (POST /mcp answers 503 there);
#    the members' group of the shared realm sovereign is the one the controller names, else nobody;
#    the key set's port in the fence taken from its address; probes on every container; the Role
#    reads its definitions only
#    and only the index pod mounts an API token;
#    the sign-on client is public with PKCE, the audience cortex and one exact callback; the route;
#    the egress policy compared whole with the expected document FENCE.
# S  A scheduled git or web source (bound): one CronJob each, named after the source's id, its
#    schedule in UTC, one POST to the source's schedule route with a projected token of the
#    schedule ServiceAccount and no API token, the Job labelled managed-by flux; the schedule
#    pods' fence whole (SFENCE), the other fences unchanged; unbound, nothing more renders; a
#    release name of 36 characters fits and one of 37 is refused.
# R  The render refuses a partial binding, a wrong contract, a path or mount path elsewhere, an
#    empty tag, no or out-of-range embedding, an http issuer, a model key that is not a name, an
#    agent-token issuer it cannot name, an Organization or a member group that is not a slug, a key set that is
#    not an http address, a schedule on an upload source, a schedule that is not five numeric
#    fields in range, a range that starts past its end, and a scheduled source whose id is not
#    one or is named twice. A missing Organization is never refused.
# L  helm lint passes for the defaults, for the bound values with scheduled sources, and for the same
#    with the fetch Jobs' Cilium deny; there every network rule renders once. helm template cuts its
#    output at each separator, also at one with text behind it, so only the lint shows that text.
# G  Without a realm no sign-on client renders; without a host neither the client nor the route.
set -euo pipefail
CHART=${1:-$(cd "$(dirname "$0")/.." && pwd)}
CAPS=$CHART/../../../platform/_capabilities
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
FAIL=0
check() { if "${@:2}"; then echo "  PASS  $1"; else echo "  FAIL  $1"; FAIL=1; fi; }
q() { yq ea "[$1] | .[]" "$2"; }   # q <expression> <render>: every result over all documents
kinds() { yq ea '[.kind] | sort | join(" ")' "$1"; }
# fence <render>: every NetworkPolicy of the render, whole but its labels (they carry the chart's
# version), keys sorted, as one line of JSON. FENCE is the two policies expected, every rule, peer
# and port exactly: a rule, a peer, a port or a field added, removed or changed fails U1 and B12.
# The release's (every Pod but the fetch Jobs' and the schedule pods'): cluster DNS, the object store's port, catalyst-api's
# pods in any cluster of the mesh (io.cilium.k8s.policy.cluster Exists) on 8080, the port of the
# default key set address. The fetch Jobs': cluster DNS, the outside on 443, the result route.
fence() { yq ea -o=json -I=0 '[select(.kind == "NetworkPolicy") | del(.metadata.labels)] | sort_keys(..)' "$1"; }
FENCE='[{"apiVersion":"networking.k8s.io/v1","kind":"NetworkPolicy","metadata":{"name":"x-egress","namespace":"default"},"spec":{"egress":[{"ports":[{"port":53,"protocol":"UDP"},{"port":53,"protocol":"TCP"}],"to":[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"kube-system"}},"podSelector":{"matchLabels":{"k8s-app":"kube-dns"}}}]},{"ports":[{"port":8333,"protocol":"TCP"}],"to":[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"seaweedfs"}}}]},{"ports":[{"port":8080,"protocol":"TCP"}],"to":[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"catalyst-system"}},"podSelector":{"matchExpressions":[{"key":"io.cilium.k8s.policy.cluster","operator":"Exists"}],"matchLabels":{"app.kubernetes.io/name":"catalyst-api"}}}]}],"podSelector":{"matchExpressions":[{"key":"cortex.openova.io/role","operator":"DoesNotExist"}],"matchLabels":{"app.kubernetes.io/instance":"x","app.kubernetes.io/name":"bp-cortex"}},"policyTypes":["Egress"]}},{"apiVersion":"networking.k8s.io/v1","kind":"NetworkPolicy","metadata":{"name":"x-fetch","namespace":"default"},"spec":{"egress":[{"ports":[{"port":53,"protocol":"UDP"},{"port":53,"protocol":"TCP"}],"to":[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"kube-system"}},"podSelector":{"matchLabels":{"k8s-app":"kube-dns"}}}]},{"ports":[{"port":443,"protocol":"TCP"}],"to":[{"ipBlock":{"cidr":"0.0.0.0/0","except":["10.0.0.0/8","172.16.0.0/12","192.168.0.0/16","169.254.0.0/16","100.64.0.0/10","127.0.0.0/8"]}}]},{"ports":[{"port":9091,"protocol":"TCP"}],"to":[{"podSelector":{"matchLabels":{"app.kubernetes.io/component":"index","app.kubernetes.io/instance":"x","app.kubernetes.io/name":"bp-cortex"}}}]}],"ingress":[],"podSelector":{"matchLabels":{"app.kubernetes.io/instance":"x","app.kubernetes.io/name":"bp-cortex","cortex.openova.io/role":"fetch"}},"policyTypes":["Ingress","Egress"]}}]'
keysport() { q 'select(.kind == "NetworkPolicy" and .metadata.name == "x-egress") | .spec.egress[2].ports[0].port' "$1"; }
# The Cilium deny of the fetch Jobs, rendered where cilium.io/v2 is served: every rule exactly. Each
# endpoint selector names every cluster of the mesh (io.cilium.k8s.policy.cluster Exists).
CL='{"key":"io.cilium.k8s.policy.cluster","operator":"Exists"}'
DENY='[{"toEntities":["kube-apiserver","host","remote-node"]},{"toEndpoints":[{"matchExpressions":[{"key":"k8s:io.kubernetes.pod.namespace","operator":"NotIn","values":["default","kube-system"]},'$CL']},{"matchExpressions":[{"key":"k8s:k8s-app","operator":"NotIn","values":["kube-dns"]},'$CL'],"matchLabels":{"k8s:io.kubernetes.pod.namespace":"kube-system"}},{"matchExpressions":[{"key":"k8s:app.kubernetes.io/instance","operator":"NotIn","values":["x"]},'$CL']},{"matchExpressions":[{"key":"k8s:app.kubernetes.io/component","operator":"NotIn","values":["index"]},'$CL']}]},{"toEndpoints":[{"matchLabels":{"app.kubernetes.io/component":"index","app.kubernetes.io/instance":"x","app.kubernetes.io/name":"bp-cortex"}}],"toPorts":[{"ports":[{"port":"9090","protocol":"TCP"}]}]},{"toCIDRSet":[{"cidr":"10.0.0.0/8"},{"cidr":"172.16.0.0/12"},{"cidr":"192.168.0.0/16"},{"cidr":"169.254.0.0/16"},{"cidr":"100.64.0.0/10"},{"cidr":"127.0.0.0/8"}]}]'
CI=$CHART/ci/render-values.yaml
refused() {  # refused <message> [helm flags]: the ci render with these flags fails with <message>
  local msg=$1
  shift
  ! helm template x "$CHART" -f "$CI" "$@" >/dev/null 2>"$TMP/err" && grep -q -F -- "$msg" "$TMP/err"
}

echo "U  defaults"
helm template x "$CHART" >"$TMP/off.yaml"
check "U1 only the four ServiceAccounts, the release fence and the fetch Jobs' fence render" \
  test "$(kinds "$TMP/off.yaml")" = "NetworkPolicy NetworkPolicy ServiceAccount ServiceAccount ServiceAccount ServiceAccount"
check "U1 the fences of an unbound release are the whole expected policies: the release's DNS, bucket and catalyst-api; the fetch Jobs' DNS, the outside on 443 and the result route" \
  test "$(fence "$TMP/off.yaml")" = "$FENCE"
check "U1 networkPolicy.enabled=false renders the fetch Jobs' fence alone" \
  test "$(helm template x "$CHART" --set networkPolicy.enabled=false | yq ea '[select(.kind == "NetworkPolicy") | .metadata.name] | join(" ")')" = "x-fetch"
check "U1 named query, index, function-test and fetch; only index mounts an API token" \
  test "$(q 'select(.kind == "ServiceAccount") | .metadata.name + "=" + (.automountServiceAccountToken | tostring)' "$TMP/off.yaml" | tr '\n' ' ')" = "x-query=false x-index=true x-function-test=false x-fetch=false "
check "U1 without cilium.io/v2 no CiliumNetworkPolicy renders" \
  test "$(grep -c -x -F 'kind: CiliumNetworkPolicy' "$TMP/off.yaml" || true)" = 0
helm template x "$CHART" --api-versions cilium.io/v2 >"$TMP/cilium.yaml"
check "U1 with cilium.io/v2 the fetch Jobs' deny is every rule expected, and it only denies" \
  test "$(yq ea -o=json -I=0 'select(.kind == "CiliumNetworkPolicy" and .metadata.name == "x-fetch-deny") | [.spec.enableDefaultDeny, .spec.egressDeny, has("egress"), has("ingress")] | sort_keys(..)' "$TMP/cilium.yaml")" = "[{\"egress\":false,\"ingress\":false},$DENY,false,false]"
check "U1 every endpoint selector of the fetch Jobs' deny names every cluster of the mesh" \
  test "$(q 'select(.kind == "CiliumNetworkPolicy") | .spec.egressDeny[1].toEndpoints[] | .matchExpressions | map(select(.key == "io.cilium.k8s.policy.cluster" and .operator == "Exists")) | length' "$TMP/cilium.yaml" | tr '\n' ' ')" = "1 1 1 1 "

echo "B  bound"
helm template x "$CHART" -f "$CI" >"$TMP/on.yaml"
check "B1 the kinds of one Application" \
  test "$(kinds "$TMP/on.yaml")" = "ConfigMap ConfigMap Deployment Deployment HTTPRoute Job NetworkPolicy NetworkPolicy Role RoleBinding SecretProviderClass SecretProviderClass SecretProviderClass SecretProviderClass Service Service ServiceAccount ServiceAccount ServiceAccount ServiceAccount"
for pair in db:postgres originals:object-storage; do
  alias=${pair%%:*} cap=${pair#*:}
  want=$(yq '.spec.contracts[] | select(.version == "v1") | .keys[].name' "$CAPS/$cap.yaml" | tr '\n' ' ')
  q "select(.kind == \"SecretProviderClass\" and .metadata.name == \"x-$alias\") | .spec.parameters.objects" "$TMP/on.yaml" >"$TMP/$alias.yaml"
  check "B2 $alias: the objects are the keys of $cap v1 in the contract file's order" \
    test "$(yq '.[].objectName' "$TMP/$alias.yaml" | tr '\n' ' ')" = "$want" -a -n "$want"
  check "B2 $alias: each object reads its own key from mounted/data/default/shared/binding-$alias/e1" \
    test "$(yq "[.[] | select(.secretPath == \"mounted/data/default/shared/binding-$alias/e1\" and .secretKey == .objectName)] | length" "$TMP/$alias.yaml")" = "$(yq '. | length' "$TMP/$alias.yaml")"
done
check "B3 the model key comes from the shared tier, key key, file model-key" \
  test "$(q 'select(.metadata.name == "x-model-key") | .spec.parameters.objects' "$TMP/on.yaml" | yq '.[0].objectName + " " + .[0].secretPath + " " + .[0].secretKey')" = "model-key mounted/data/default/shared/model-key-cortex/e1 key"
check "B3 every SecretProviderClass is openbao's, role workload, audience openbao" \
  test "$(q 'select(.kind == "SecretProviderClass") | .spec.provider + "/" + .spec.parameters.roleName + "/" + .spec.parameters.audience' "$TMP/on.yaml" | sort -u)" = "openbao/workload/openbao"
helm template x "$CHART" -f "$CI" --skip-tests >"$TMP/untested.yaml"
check "B4 A3: no Secret, ClusterRole, CronJob, secretKeyRef or secretObjects, and no Job but the function test" \
  test "$(grep -h -c -E '^kind: (Secret|ClusterRole|CronJob)$|secretKeyRef|secretObjects' "$TMP/on.yaml" || true) $(grep -c '^kind: Job$' "$TMP/untested.yaml" || true)" = "0 0"
check "B5 two Services with the blueprint label, each ClusterIP without a nodePort: x on 8080, x-results on 9091" \
  test "$(q 'select(.kind == "Service" and .metadata.labels."catalyst.openova.io/blueprint" == "bp-cortex") | .metadata.name + " " + .spec.type + " " + (.spec.ports | map(.port | tostring) | join(",")) + " " + (.spec.ports | map(has("nodePort")) | any | tostring)' "$TMP/on.yaml" | tr '\n' ' ')" = "x ClusterIP 8080 false x-results ClusterIP 9091 false "
check "B5 the result Service selects the index process alone, never a fetch Job" \
  test "$(q 'select(.kind == "Service" and .metadata.name == "x-results") | .spec.selector | to_entries | map(.key + "=" + .value) | join(",")' "$TMP/on.yaml")" = "app.kubernetes.io/name=bp-cortex,app.kubernetes.io/instance=x,app.kubernetes.io/component=index"
check "B5 the credential of a source is mounted from its OpenBao entry, key value, by one SecretProviderClass per name" \
  test "$(q 'select(.metadata.name == "x-credential-docs-reader") | .spec.parameters.objects' "$TMP/on.yaml" | yq '.[0].objectName + " " + .[0].secretPath + " " + .[0].secretKey')" = "value mounted/data/default/shared/user-docs-reader/e1 value"
sel=$(q 'select(.kind == "Service" and .metadata.name == "x") | .spec.selector | to_entries | map(.key + "=" + .value) | join(",")' "$TMP/on.yaml")
pods() { q "select(.kind == \"$1\") | (.spec.template.metadata.labels // .metadata.labels) | to_entries | map(.key + \"=\" + .value) | join(\",\")" "$TMP/on.yaml"; }
selects() { local l; l=",$1,"; for kv in ${sel//,/ }; do [[ $l == *",$kv,"* ]] || return 1; done; }
check "B5 the Service selects the query Pods" selects "$(pods Deployment | sed -n 1p)"
skips() { ! selects "$1"; }
check "B5 the Service does not select the index Pods" skips "$(pods Deployment | tail -n 1)"
check "B5 the Service does not select the function test" skips "$(pods Pod)"
check "B5 no NodePort anywhere" test "$(grep -c -E 'NodePort|nodePort' "$TMP/on.yaml" || true)" = 0
KEYS=http://catalyst-api.catalyst-system.svc.cluster.local:8080/api/v1/auth/signers.jwks
AGENT="--agent-issuer=https://console.t01.omani.works --organization=acme --agent-keys-url=$KEYS"
MODEL="--database-dir=/bindings/db --originals-dir=/bindings/originals --embed-alias=embed-small --embed-dimensions=768 --model-gateway-url=http://model-gateway.model-gateway.svc.cluster.local:8080/v1 --model-key-file=/var/run/secrets/openova/model-key"
check "B6 the query process's arguments" \
  test "$(q 'select(.metadata.name == "x-query" and .kind == "Deployment") | .spec.template.spec.containers[0].args | join(" ")' "$TMP/on.yaml")" = "query --listen=:8080 --health-listen=:9090 $MODEL --issuer=https://auth.t01.omani.works/realms/acme $AGENT --definitions-file=/etc/cortex/definitions.yaml --max-upload-mb=25 --rerank-alias=rerank-small"
qargs() { q 'select(.metadata.name == "x-query" and .kind == "Deployment") | .spec.template.spec.containers[0].args[] | select(test("^--(agent-issuer|organization|agent-keys-url)="))' "$1" | tr '\n' ' '; }
helm template x "$CHART" -f "$CI" --set agentTokens.issuer=https://console.other.example --set agentTokens.organization=ops \
  --set agentTokens.keySetURL=https://keys.other.example/jwks >"$TMP/set.yaml"
check "B6 agentTokens.issuer, organization and keySetURL win over what the realm names" \
  test "$(qargs "$TMP/set.yaml")" = "--agent-issuer=https://console.other.example --organization=ops --agent-keys-url=https://keys.other.example/jwks "
check "B6 an https key set without a port: the fence admits catalyst-api on 443" test "$(keysport "$TMP/set.yaml")" = 443
check "B6 a key set with a port: the fence admits catalyst-api on that port" \
  test "$(helm template x "$CHART" -f "$CI" --set agentTokens.keySetURL=http://catalyst-api.catalyst-system.svc:9443/jwks >"$TMP/port.yaml" && keysport "$TMP/port.yaml")" = 9443
check "B6 an http key set without a port: the fence admits catalyst-api on 80" \
  test "$(helm template x "$CHART" -f "$CI" --set agentTokens.keySetURL=http://catalyst-api.catalyst-system.svc/jwks >"$TMP/http.yaml" && keysport "$TMP/http.yaml")" = 80
helm template x "$CHART" -f "$CI" --set openova.identity.realm=sovereign --set openova.identity.issuerURL=https://auth.t02.omani.works/realms/sovereign \
  --set agentTokens.organization=operations >"$TMP/own.yaml"
check "B6 the realm sovereign with agentTokens.organization (configSchema): the issuer from the realm's domain, the Organization set" \
  test "$(qargs "$TMP/own.yaml")" = "--agent-issuer=https://console.t02.omani.works --organization=operations --agent-keys-url=$KEYS "
helm template x "$CHART" -f "$CI" --set openova.identity.realm=sovereign --set openova.identity.issuerURL=https://auth.t02.omani.works/realms/sovereign >"$TMP/hub.yaml"
members() { q 'select(.metadata.name == "x-query" and .kind == "Deployment") | .spec.template.spec.containers[0].args[] | select(test("^--member-groups"))' "$1"; }
helm template x "$CHART" -f "$CI" --set openova.identity.realm=sovereign --set openova.identity.issuerURL=https://auth.t02.omani.works/realms/sovereign \
  --set openova.identity.memberGroup=operations --set agentTokens.organization=acme >"$TMP/group.yaml"
check "B6 the realm sovereign: the members are the group the controller names, not agentTokens.organization" \
  test "$(members "$TMP/group.yaml")" = "--member-groups=operations"
check "B6 the realm sovereign without a named group: nobody is a member, also with agentTokens.organization" \
  test "$(members "$TMP/hub.yaml") $(members "$TMP/own.yaml")" = "--member-groups= --member-groups="
helm template x "$CHART" -f "$CI" --set identity.issuerURL=https://auth.t02.omani.works/realms/sovereign >"$TMP/byhand.yaml"
check "B6 the shared realm set by hand: nobody is a member" test "$(members "$TMP/byhand.yaml")" = "--member-groups="
check "B6 a realm of the Organization's own: the process's default groups" test "$(members "$TMP/on.yaml")" = ""
check "B6 the realm sovereign without an Organization renders the hub whole, with no --organization: POST /mcp answers 503" \
  test "$(kinds "$TMP/hub.yaml") | $(qargs "$TMP/hub.yaml")" = "$(kinds "$TMP/on.yaml") | --agent-issuer=https://console.t02.omani.works --agent-keys-url=$KEYS "
helm template x "$CHART" -f "$CI" --set openova.identity.realm= >"$TMP/noorg.yaml"
check "B6 no realm and no Organization renders, with no --organization" \
  test "$(qargs "$TMP/noorg.yaml")" = "--agent-issuer=https://console.t01.omani.works --agent-keys-url=$KEYS "
check "B6 the index process's arguments" \
  test "$(q 'select(.metadata.name == "x-index" and .kind == "Deployment") | .spec.template.spec.containers[0].args | join(" ")' "$TMP/on.yaml")" = "index --health-listen=:9090 $MODEL --definitions-configmap=x-definitions --results-listen=:9091 --release=x --fetch-image=ghcr.io/openova-io/openova/cortex:0000000 --fetch-results-url=http://x-results.default.svc:9091/internal/v1/fetch-results --fetch-issuer=https://kubernetes.default.svc.cluster.local --fetch-deadline=10m --fetch-max-items=2000 --fetch-max-item-bytes=1048576 --fetch-max-bytes=67108864 --fetch-cpu=500m --fetch-memory=256Mi --fetch-cluster-cidrs= --fetch-pull-secrets=ghcr-pull"
check "B6 both Deployments roll with Recreate, one replica" \
  test "$(q 'select(.kind == "Deployment") | .spec.strategy.type + "/" + (.spec.replicas | tostring)' "$TMP/on.yaml" | tr '\n' ' ')" = "Recreate/1 Recreate/1 "
check "B7 every Deployment container has /healthz liveness and /readyz readiness on port health" \
  test "$(q 'select(.kind == "Deployment") | .spec.template.spec.containers[] | .livenessProbe.httpGet.path + .readinessProbe.httpGet.path + .readinessProbe.httpGet.port' "$TMP/on.yaml" | tr '\n' ' ')" = "/healthz/readyzhealth /healthz/readyzhealth "
check "B7 all three containers run as non-root, read-only root, no privilege escalation" \
  test "$(q 'select((.kind == "Deployment") or (.kind == "Job")) | .spec.template.spec.containers | .[] | .securityContext | (.runAsNonRoot | tostring) + "/" + (.readOnlyRootFilesystem | tostring) + "/" + (.allowPrivilegeEscalation | tostring)' "$TMP/on.yaml" | tr '\n' ' ')" = "true/true/false true/true/false true/true/false "
check "B8 the Role reads the definitions ConfigMap and creates and ends Jobs, nothing else" \
  test "$(q 'select(.kind == "Role") | .rules | to_json(0)' "$TMP/on.yaml")" = '[{"apiGroups":[""],"resources":["configmaps"],"resourceNames":["x-definitions"],"verbs":["get","list","watch"]},{"apiGroups":["batch"],"resources":["jobs"],"verbs":["create","get","list","watch","delete"]}]'
check "B8 the RoleBinding gives it to the index ServiceAccount alone" \
  test "$(q 'select(.kind == "RoleBinding") | .roleRef.name + " " + (.subjects | map(.name) | join(","))' "$TMP/on.yaml")" = "x-index x-index"
check "B8 of the three pods only the index pod mounts an API token, each under its own ServiceAccount" \
  test "$(q 'select((.kind == "Deployment") or (.kind == "Job")) | .spec.template.spec | .serviceAccountName + "=" + (.automountServiceAccountToken | tostring)' "$TMP/on.yaml" | tr '\n' ' ')" = "x-query=false x-index=true x-function-test=false "
q 'select(.metadata.name == "x-definitions") | .data."definitions.yaml"' "$TMP/on.yaml" >"$TMP/defs.yaml"
check "B9 the definitions carry the embedding, the policy and the upload source" \
  test "$(yq '.models.embed.alias + " " + (.models.embed.dimensions | tostring) + " " + (.policy.maxUploadMb | tostring) + " " + .sources[0].id + " " + .sources[0].connector.type' "$TMP/defs.yaml")" = "embed-small 768 25 handbook upload"
q 'select(.metadata.name == "x-sso-registration") | .data."client.json"' "$TMP/on.yaml" >"$TMP/client.json"
check "B10 the registration names client cortex in realm acme" \
  test "$(q 'select(.metadata.name == "x-sso-registration") | .metadata.labels."sso.openova.io/app-registration" + " " + .data.realm' "$TMP/on.yaml")" = "cortex acme"
check "B10 the client is public, code flow with PKCE S256 only" \
  test "$(yq -p json -o yaml '.clientId + " " + (.publicClient | tostring) + " " + (.standardFlowEnabled | tostring) + (.directAccessGrantsEnabled | tostring) + (.implicitFlowEnabled | tostring) + (.serviceAccountsEnabled | tostring) + " " + .attributes."pkce.code.challenge.method"' "$TMP/client.json")" = "cortex true truefalsefalsefalse S256"
check "B10 the one redirect is the exact callback of the screens and the one web origin the launch host" \
  test "$(yq -p json -o json -I0 '[.redirectUris, .webOrigins]' "$TMP/client.json")" = '[["https://knowledge.acme.omani.homes/"],["https://knowledge.acme.omani.homes"]]'
check "B10 no redirect or web origin carries a wildcard" \
  test "$(yq -p json -o yaml '[.redirectUris[], .webOrigins[]] | map(select(test("[*+]"))) | length' "$TMP/client.json")" = "0"
check "B10 the access token carries the audience cortex" \
  test "$(yq -p json -o yaml '[.protocolMappers[] | select(.protocolMapper == "oidc-audience-mapper") | .config."included.client.audience" + "/" + .config."access.token.claim"] | join(",")' "$TMP/client.json")" = "cortex/true"
check "B11 the route sends the launch host to Service x on 8080 through the console gateway" \
  test "$(q 'select(.kind == "HTTPRoute") | .spec.hostnames[0] + " " + .spec.parentRefs[0].name + "/" + .spec.parentRefs[0].namespace + " " + .spec.rules[0].backendRefs[0].name + ":" + (.spec.rules[0].backendRefs[0].port | tostring)' "$TMP/on.yaml")" = "knowledge.acme.omani.homes cilium-gateway-console/kube-system x:8080"
check "B12 the bound fences are the whole expected policies: the release's and the fetch Jobs'" \
  test "$(fence "$TMP/on.yaml")" = "$FENCE"

echo "S  scheduled syncs"
# An upload source, a web source every minute and a git source on work days at 03:00. A CronJob is
# named x-sync- and the first 10 hex digits of the SHA-256 of its source's id: docs 46b42b4229,
# runbooks b2de2480c3 (the index process's schedule route admits a pod by that name).
SRC='[{"id":"handbook","connector":{"type":"upload"}},{"id":"docs","connector":{"type":"web","web":{"urls":["https://docs.example.org/"]},"schedule":"* * * * *"}},{"id":"runbooks","connector":{"type":"git","git":{"url":"https://git.example.org/acme/runbooks.git","ref":"main"},"credential":"docs-reader","schedule":"0 3 * * 1-5"}}]'
helm template x "$CHART" -f "$CI" --set-json "sources=$SRC" >"$TMP/sched.yaml"
cronjobs() { q "select(.kind == \"CronJob\") | $1" "$TMP/sched.yaml" | tr '\n' '|'; }
check "S1 the scheduled sources add one CronJob each, the schedule ServiceAccount and its fence, nothing else" \
  test "$(kinds "$TMP/sched.yaml")" = "ConfigMap ConfigMap CronJob CronJob Deployment Deployment HTTPRoute Job NetworkPolicy NetworkPolicy NetworkPolicy Role RoleBinding SecretProviderClass SecretProviderClass SecretProviderClass SecretProviderClass Service Service ServiceAccount ServiceAccount ServiceAccount ServiceAccount ServiceAccount"
check "S1 each CronJob is named after its source and runs its schedule in UTC, one Job at a time" \
  test "$(cronjobs '.metadata.name + " " + .metadata.labels."cortex.openova.io/source" + " " + .spec.schedule + " " + .spec.timeZone + " " + .spec.concurrencyPolicy')" = "x-sync-46b42b4229 docs * * * * * Etc/UTC Forbid|x-sync-b2de2480c3 runbooks 0 3 * * 1-5 Etc/UTC Forbid|"
check "S1 a missed run starts within 300 s or not at all; one succeeded and three failed Jobs are kept; a Job runs at most 120 s" \
  test "$(cronjobs '(.spec.startingDeadlineSeconds | tostring) + " " + (.spec.successfulJobsHistoryLimit | tostring) + "/" + (.spec.failedJobsHistoryLimit | tostring) + " " + (.spec.jobTemplate.spec.activeDeadlineSeconds | tostring)')" = "300 1/3 120|300 1/3 120|"
check "S2 the container's resources are resources.schedule" \
  test "$(cronjobs '.spec.jobTemplate.spec.template.spec.containers[0].resources | sort_keys(..) | to_json(0)')" = '{"limits":{"memory":"64Mi"},"requests":{"cpu":"10m","memory":"16Mi"}}|{"limits":{"memory":"64Mi"},"requests":{"cpu":"10m","memory":"16Mi"}}|'
check "S2 a changed resources.schedule reaches the container" \
  test "$(helm template x "$CHART" -f "$CI" --set-json "sources=$SRC" --set resources.schedule.limits.memory=96Mi | yq ea '[select(.kind == "CronJob") | .spec.jobTemplate.spec.template.spec.containers[0].resources.limits.memory] | join(" ")')" = "96Mi 96Mi"
check "S2 the pod posts once to its source's schedule route on the result Service, with its projected token" \
  test "$(cronjobs '.spec.jobTemplate.spec.template.spec.containers[0].args | join(" ")')" = "request-sync --url=http://x-results.default.svc:9091/internal/v1/sources/docs/sync --token-file=/var/run/cortex/token/token|request-sync --url=http://x-results.default.svc:9091/internal/v1/sources/runbooks/sync --token-file=/var/run/cortex/token/token|"
check "S2 the token is the schedule ServiceAccount's for cortex-internal, ten minutes, read-only; no API token is mounted" \
  test "$(cronjobs '.spec.jobTemplate.spec.template.spec | .serviceAccountName + "=" + (.automountServiceAccountToken | tostring) + " " + (.volumes[0].projected.sources[0].serviceAccountToken | .audience + "/" + (.expirationSeconds | tostring) + "/" + .path) + " " + .containers[0].volumeMounts[0].mountPath + "/" + (.containers[0].volumeMounts[0].readOnly | tostring)')" = "x-schedule=false cortex-internal/600/token /var/run/cortex/token/true|x-schedule=false cortex-internal/600/token /var/run/cortex/token/true|"
check "S2 the schedule ServiceAccount mounts no API token" \
  test "$(q 'select(.kind == "ServiceAccount" and .metadata.name == "x-schedule") | .automountServiceAccountToken' "$TMP/sched.yaml")" = false
check "S2 the container runs as non-root, read-only root, no privilege escalation, never restarted, no retry" \
  test "$(cronjobs '(.spec.jobTemplate.spec.template.spec.containers[0].securityContext | (.runAsNonRoot | tostring) + "/" + (.readOnlyRootFilesystem | tostring) + "/" + (.allowPrivilegeEscalation | tostring)) + " " + .spec.jobTemplate.spec.template.spec.restartPolicy + " " + (.spec.jobTemplate.spec.backoffLimit | tostring)')" = "true/true/false Never 0|true/true/false Never 0|"
check "S3 the Job carries managed-by flux (it is no object of the release) and the pod the role schedule" \
  test "$(cronjobs '.spec.jobTemplate.metadata.labels."app.kubernetes.io/managed-by" + " " + .spec.jobTemplate.spec.template.metadata.labels."cortex.openova.io/role" + " " + .spec.jobTemplate.spec.template.metadata.labels."app.kubernetes.io/instance"')" = "flux schedule x|flux schedule x|"
SFENCE='{"apiVersion":"networking.k8s.io/v1","kind":"NetworkPolicy","metadata":{"name":"x-schedule","namespace":"default"},"spec":{"egress":[{"ports":[{"port":53,"protocol":"UDP"},{"port":53,"protocol":"TCP"}],"to":[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"kube-system"}},"podSelector":{"matchLabels":{"k8s-app":"kube-dns"}}}]},{"ports":[{"port":9091,"protocol":"TCP"}],"to":[{"podSelector":{"matchLabels":{"app.kubernetes.io/component":"index","app.kubernetes.io/instance":"x","app.kubernetes.io/name":"bp-cortex"}}}]}],"ingress":[],"podSelector":{"matchLabels":{"app.kubernetes.io/instance":"x","app.kubernetes.io/name":"bp-cortex","cortex.openova.io/role":"schedule"}},"policyTypes":["Ingress","Egress"]}}'
np() { yq ea -o=json -I=0 "[select(.kind == \"NetworkPolicy\" and $1) | del(.metadata.labels)] | sort_keys(..)" "$2"; }
check "S4 the schedule pods' fence is the whole expected policy: cluster DNS and the index pod on 9091" \
  test "$(np '.metadata.name == "x-schedule"' "$TMP/sched.yaml")" = "[$SFENCE]"
check "S4 the release's fence and the fetch Jobs' are unchanged; the release's skips the schedule pods by their role" \
  test "$(np '.metadata.name != "x-schedule"' "$TMP/sched.yaml")" = "$FENCE"
check "S4 networkPolicy.enabled=false keeps the schedule pods' fence and the fetch Jobs'" \
  test "$(helm template x "$CHART" -f "$CI" --set-json "sources=$SRC" --set networkPolicy.enabled=false | yq ea '[select(.kind == "NetworkPolicy") | .metadata.name] | sort | join(" ")')" = "x-fetch x-schedule"
check "S5 unbound, a scheduled source renders nothing more: there is no index process to call" \
  test "$(helm template x "$CHART" --set-json "sources=$SRC" | yq ea '[.kind] | sort | join(" ")')" = "$(kinds "$TMP/off.yaml")"
check "S5 the numeric forms of a schedule render as written" \
  test "$(helm template x "$CHART" -f "$CI" --set-json 'sources=[{"id":"docs","connector":{"type":"web","schedule":"*/15 0-6,22-23 1,15,31 */2 0-6/2"}}]' | yq ea '[select(.kind == "CronJob") | .spec.schedule] | join(" ")')" = "*/15 0-6,22-23 1,15,31 */2 0-6/2"
R36=xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx
check "S6 a release name of 36 characters fits: the CronJob name is 52" \
  test "$(helm template "$R36" "$CHART" -f "$CI" --set-json "sources=$SRC" | yq ea '[select(.kind == "CronJob") | .metadata.name | length] | join(" ")')" = "52 52"
long() { ! helm template "${R36}x" "$CHART" -f "$CI" --set-json "sources=$SRC" >/dev/null 2>"$TMP/err" && grep -q -F "$1" "$TMP/err"; }
check "S6 a release name of 37 characters is refused" long "is longer than 52 characters; a release name of at most 36 fits"

echo "L  lint"
lints() { helm lint "$@" >"$TMP/lint" 2>&1 || { cat "$TMP/lint"; return 1; }; }
check "L1 the defaults" lints "$CHART"
check "L2 bound, with scheduled sources" lints "$CHART" -f "$CI" --set-json "sources=$SRC"
# helm lint takes no --api-versions: a copy of the chart answers the one question for cilium.io/v2 with yes.
cp -R "$CHART" "$TMP/served"
sed -i 's|\.Capabilities\.APIVersions\.Has "cilium\.io/v2"|true|' "$TMP/served/templates/networkpolicy.yaml"
check "L3 the copy renders the Cilium deny" \
  test "$(helm template x "$TMP/served" | yq ea '[select(.kind == "CiliumNetworkPolicy") | .metadata.name] | join(" ")')" = "x-fetch-deny"
check "L3 bound, with scheduled sources and the Cilium deny" lints "$TMP/served" -f "$CI" --set-json "sources=$SRC"
check "L4 every network rule of that release renders once" \
  test "$(helm template x "$CHART" -f "$CI" --set-json "sources=$SRC" --api-versions cilium.io/v2 | yq ea '[select(.kind == "NetworkPolicy" or .kind == "CiliumNetworkPolicy") | .metadata.name] | sort | join(" ")')" = "x-egress x-fetch x-fetch-deny x-schedule"

echo "R  refusals"
check "R1 one alias bound alone" refused "bindings.originals is missing or not a map" --set bindings.originals=null
check "R2 an alias the Blueprint does not require" refused "requires no alias cache" --set bindings.cache.capability=postgres
check "R3 a wrong contract" refused 'bindings.db is "object-storage/v1", want postgres/v1' --set bindings.db.capability=object-storage
check "R4 a path in another namespace" refused "path \"mounted/data/other/shared/binding-db/e1\" is not" --set bindings.db.path=mounted/data/other/shared/binding-db/e1
check "R4 a path of another alias" refused "is not mounted/data/default/shared/binding-db/e<N>" --set bindings.db.path=mounted/data/default/shared/binding-originals/e1
check "R5 a mount path elsewhere" refused 'mountPath "/data", want /bindings/db' --set bindings.db.mountPath=/data
check "R6 an empty image tag" refused "image.tag is empty" --set image.tag=
check "R7 no embedding alias" refused "models.embed.alias is empty" --set models.embed.alias=
check "R7 dimensions 63" refused "dimensions 63 is not 64 to 4096" --set models.embed.dimensions=63
check "R7 dimensions 4097" refused "dimensions 4097 is not 64 to 4096" --set models.embed.dimensions=4097
check "R8 an http issuer" refused 'the issuer "http://auth.t01.omani.works/realms/acme" is not an https' --set openova.identity.issuerURL=http://auth.t01.omani.works/realms/acme
check "R8 identity.issuerURL wins over the controller's issuer" refused 'the issuer "http://x"' --set identity.issuerURL=http://x
check "R9 a model key that is not a name" refused 'modelKey.name "Cortex_Key"' --set modelKey.name=Cortex_Key
check "R10 a realm issuer not on auth.<domain>: no agent-token issuer is named" \
  refused 'the agent-token issuer "" is not an https host; set agentTokens.issuer' --set identity.issuerURL=https://idp.t01.omani.works/realms/acme
check "R10 an http agent-token issuer" refused 'the agent-token issuer "http://console.t01.omani.works" is not' --set agentTokens.issuer=http://console.t01.omani.works
check "R10 an agent-token issuer with a path" refused 'the agent-token issuer "https://console.t01.omani.works/x" is not' --set agentTokens.issuer=https://console.t01.omani.works/x
check "R11 an Organization that is not a slug" refused 'the Organization "Acme" of the agent tokens is not a slug' --set agentTokens.organization=Acme
check "R11 a member group that is not a slug" refused 'openova.identity.memberGroup "a,b" is not a slug' \
  --set openova.identity.issuerURL=https://auth.t02.omani.works/realms/sovereign --set 'openova.identity.memberGroup=a\,b'
check "R12 a key set over ftp" refused 'agentTokens.keySetURL "ftp://catalyst-api/jwks" is not an http' --set agentTokens.keySetURL=ftp://catalyst-api/jwks
check "R13 a source credential that is not a name" refused 'sources[].connector.credential "../x"' --set 'sources[1].connector.credential=../x'
sched() { printf '[{"id":"%s","connector":{"type":"%s","schedule":"%s"}}]' "$1" "$2" "$3"; }
check "R14 a schedule on an upload source" refused "source handbook: connector.schedule is for a git or web source, not upload" --set-json "sources=$(sched handbook upload '* * * * *')"
check "R15 four fields" refused 'connector.schedule "* * * *" is not five fields' --set-json "sources=$(sched docs web '* * * *')"
check "R15 two spaces between fields" refused 'connector.schedule "0  3 * * *" is not five fields' --set-json "sources=$(sched docs web '0  3 * * *')"
check "R15 an @ form" refused 'connector.schedule "@daily" is not five fields' --set-json "sources=$(sched docs web '@daily')"
check "R15 minute 60" refused 'the minute field "60" of connector.schedule' --set-json "sources=$(sched docs web '60 * * * *')"
check "R15 hour 24" refused 'the hour field "24" of connector.schedule' --set-json "sources=$(sched docs web '0 24 * * *')"
check "R15 day of the month 0" refused 'the day of the month field "0" of connector.schedule' --set-json "sources=$(sched docs web '0 3 0 * *')"
check "R15 month 13" refused 'the month field "13" of connector.schedule' --set-json "sources=$(sched docs web '0 3 * 13 *')"
check "R15 day of the week 7" refused 'the day of the week field "7" of connector.schedule' --set-json "sources=$(sched docs web '0 3 * * 7')"
check "R15 a day name" refused 'the day of the week field "mon" of connector.schedule' --set-json "sources=$(sched docs web '0 3 * * mon')"
check "R15 a step of 0" refused 'the minute field "*/0" of connector.schedule' --set-json "sources=$(sched docs web '*/0 * * * *')"
check "R16 a range that starts past its end" refused "the hour range 5-3 of connector.schedule starts past its end" --set-json "sources=$(sched docs web '0 5-3 * * *')"
check "R17 a scheduled source whose id is not one" refused 'sources[].id "Docs" is not a source id' --set-json "sources=$(sched Docs web '* * * * *')"
check "R17 a scheduled source named twice" refused "source docs is defined twice" \
  --set-json 'sources=[{"id":"docs","connector":{"type":"web","schedule":"* * * * *"}},{"id":"docs","connector":{"type":"git","schedule":"0 3 * * *"}}]'

echo "G  gaps"
helm template x "$CHART" -f "$CI" --set openova.identity.realm= --set agentTokens.organization=acme >"$TMP/norealm.yaml"
check "G1 without a realm: no sign-on client, the route stays" \
  test "$(q 'select(.kind == "ConfigMap" or .kind == "HTTPRoute") | .kind + "/" + .metadata.name' "$TMP/norealm.yaml" | tr '\n' ' ')" = "ConfigMap/x-definitions HTTPRoute/x "
helm template x "$CHART" -f "$CI" --set-json 'openova.endpoints=[]' >"$TMP/nohost.yaml"
check "G2 without a host: neither the client nor the route" \
  test "$(q 'select(.kind == "ConfigMap" or .kind == "HTTPRoute") | .kind + "/" + .metadata.name' "$TMP/nohost.yaml" | tr '\n' ' ')" = "ConfigMap/x-definitions "
helm template x "$CHART" -f "$CI" --set-json 'openova.endpoints=[{"name":"api","hostname":"api.acme.omani.homes"},{"name":"ui","hostname":"knowledge.acme.omani.homes","launchDefault":true}]' >"$TMP/two.yaml"
check "G3 the launch endpoint's host wins over the first one" \
  test "$(q 'select(.kind == "HTTPRoute") | .spec.hostnames[0]' "$TMP/two.yaml")" = "knowledge.acme.omani.homes"

[ "$FAIL" = 0 ] || { echo "render: FAILED" >&2; exit 1; }
echo "render: all checks passed"
