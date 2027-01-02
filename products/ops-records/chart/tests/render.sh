#!/usr/bin/env bash
# Render tests of bp-ops-records (AIP-226): the chart of the operations records
# of the agent plane (products/ops-records).
#
#   R1  What the release renders: exactly its objects, in its namespace. No
#       Secret, Ingress, route, Gateway or Namespace; no node port; every
#       Service ClusterIP. The program's image is the openova-io repository at
#       the chart's appVersion, pulled with the ghcr-pull login; every other
#       image comes through the Harbor proxy, and global.imageRegistry pivots
#       both.
#       The chart renders at its defaults offline with no API given, as the
#       guards render charts, and that render holds the fence and the Cluster.
#   R2  Every refusal of _helpers.tpl (ops-records.validate) and the
#       boundaries that are accepted: the chart renders at its defaults;
#       the issuer (tokenIssuer, else https://console.<global.sovereignFQDN>)
#       is an https origin with no path; the operations Organization is one
#       slug, never "*"; a judge is named; the agent runtime is a Service of the
#       cluster; the database name is one the binder accepts; the fence is on;
#       catalyst-api's namespace and labels and each caller's namespace are
#       set; a cluster that does not serve Cilium's or CloudNativePG's API is
#       refused.
#   R3  The values reach the program: the variables (the database address
#       with no credential, the credentials directory the CSI volume is mounted
#       at, the issuer, catalyst-api, the policy file), the policy file equal to
#       the values' policy, a policy change rolling the pod, one replica
#       replaced by Recreate, and the database user OpenBao holds for the
#       program's service account (the binder's entry and the
#       SecretProviderClass paths).
#   R4  The fence of the program's pod: the console port admits catalyst-api's
#       pods alone; the tool port admits the operations Organization's
#       namespace and each listed caller; the egress is DNS, the Cluster on
#       5432, catalyst-api on its URL's port and kagent's controller in the
#       namespace and on the port of the agent runtime's URL template; each
#       rule is compared whole (its keys, its selectors and its ports).
#   R5  The CloudNativePG cluster: kept on uninstall, no superuser, the owner
#       without login, the program's role a member of it, requests set, the PDB
#       and anti-affinity following the instance count.
#   R6  OpenBao admits the binder Job: the Job runs in the release's
#       namespace, and the openbao-default-deny NetworkPolicy that the kit's
#       plane-isolation (slot 26b, with that slot's values) renders admits
#       that namespace on every port.
#
# Run: bash products/ops-records/chart/tests/render.sh [chart dir]. CI runs
# every chart/tests/*.sh as `bash <script> <chart dir>` under yq v4.44.3, which
# has no array slice and prints a literal even for an empty selection: an
# expression on one object runs on that object alone (get), and no expression
# here starts with a literal.
set -euo pipefail
export LC_ALL=C

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
REPO="$(cd "$CHART_DIR/../../.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
V="$CHART_DIR/values.yaml"
NS=ops-records
FQDN=t01.example
ISS="https://console.$FQDN"
APP="$(yq -N '.appVersion' "$CHART_DIR/Chart.yaml")"

FAIL=0
fail() { echo "  FAIL  $1"; FAIL=1; }
pass() { echo "  ok    $1"; }
die() { echo "FAIL: $1" >&2; exit 1; }
is() { if [ "$2" = "$3" ]; then pass "$1"; else fail "$1: got '$2', want '$3'"; fi; }

if ! ls "$CHART_DIR"/charts/*.tgz >/dev/null 2>&1; then
  had_lock=0; [ ! -e "$CHART_DIR/Chart.lock" ] || had_lock=1
  bash "$REPO/scripts/helm-dep.sh" build "$CHART_DIR" >/dev/null
  [ "$had_lock" = 1 ] || rm -f "$CHART_DIR/Chart.lock"
fi

# apps/v1/Deployment: the render knows the cluster's kinds, as an install does.
APIS=(--api-versions apps/v1/Deployment --api-versions postgresql.cnpg.io/v1 --api-versions cilium.io/v2)
render() { helm template ops-records "$CHART_DIR" --namespace "$NS" "$@"; }
# doc <file> <kind> [name]: the documents of that kind (and name).
doc() { K="$2" N="${3:-}" yq 'select(.kind == strenv(K) and (strenv(N) == "" or .metadata.name == strenv(N)))' "$1"; }
# get <file> <kind> <name> <expression>: the expression on that one document.
get() { doc "$1" "$2" "$3" > "$TMP/one.yaml"; yq -N "$4" "$TMP/one.yaml"; }
kinds() { yq -N '.kind' "$1" | grep -v -x null | sort | tr '\n' ' '; }
images() { yq -N '.. | select(tag == "!!map" and has("image")) | .image | select(tag == "!!str")' "$1"; }
env() { get "$1" Deployment ops-records '.spec.template.spec.containers[0].env[] | select(.name == "'"$2"'") | .value'; }
# out <name> [helm args]: render with the Sovereign's FQDN and the APIs into $TMP/<name>.yaml.
out() { local n="$1"; shift; render --set "global.sovereignFQDN=$FQDN" "${APIS[@]}" "$@" > "$TMP/$n.yaml" 2> "$TMP/err" || die "the render $n fails: $(cat "$TMP/err")"; }
: > "$TMP/refusals.err"
# refuses <case> <message> [helm args]: the render with the APIs is refused
# with that message; refusal: with exactly the args given.
refuses() { local name="$1" want="$2"; shift 2; refusal "$name" "$want" "${APIS[@]}" "$@"; }
refusal() {
  local name="$1" want="$2"; shift 2
  if render "$@" > /dev/null 2> "$TMP/err"; then
    fail "R2 $name: rendered, want the refusal '$want'"
  elif grep -q -F -- "$want" "$TMP/err"; then
    pass "R2 $name"
    cat "$TMP/err" >> "$TMP/refusals.err"
  else
    fail "R2 $name: want '$want', got: $(grep -m 1 -i error "$TMP/err" || head -n 1 "$TMP/err")"
  fi
}
accepts() {
  local name="$1"; shift
  if render "${APIS[@]}" "$@" > /dev/null 2> "$TMP/err"; then pass "R2 $name"; else fail "R2 $name: refused: $(grep -m 1 -i error "$TMP/err" || head -n 1 "$TMP/err")"; fi
}

out base
F="$TMP/base.yaml"

echo "R1 what the release renders"
# The fourth ConfigMap is the mirror of the OpenBao listener CA the binder Job trusts (SEC-330).
# The second CiliumNetworkPolicy is the binder's: it lets OpenBao reach the Cluster on 5432.
# The CronJob and one ConfigMap are the rotator's: two logins take turns (SOV-664).
is "the release renders exactly its objects" "$(kinds "$F")" \
  "CiliumNetworkPolicy CiliumNetworkPolicy Cluster ConfigMap ConfigMap ConfigMap ConfigMap ConfigMap CronJob Deployment Job Role RoleBinding SecretProviderClass Service ServiceAccount ServiceAccount "
is "every object is in the release's namespace" "$(yq -N '.metadata.namespace' "$F" | sort -u | tr '\n' ' ')" "$NS "
if grep -q -x -E 'kind: (Secret|ExternalSecret|Ingress|HTTPRoute|GRPCRoute|TCPRoute|TLSRoute|Gateway|Namespace)' "$F"; then fail "the release renders a Secret, an Ingress, a route, a Gateway or a Namespace"; else pass "the release renders no Secret, Ingress, route, Gateway or Namespace"; fi
if grep -q -E '^ *nodePort:' "$F"; then fail "the release sets a node port"; else pass "the release sets no node port"; fi
is "the Service is ClusterIP with the tool and console ports" "$(get "$F" Service ops-records '.spec.type + " " + (.spec.ports | map(.name + ":" + (.port | tostring)) | join(","))')" "ClusterIP http:8080,console:8081"
is "the program's image is the openova-io repository at the appVersion" "$(get "$F" Deployment ops-records '.spec.template.spec.containers[0].image')" "ghcr.io/openova-io/ops-records:$APP"
is "the pod pulls that private image with the ghcr-pull login" "$(get "$F" Deployment ops-records '.spec.template.spec.imagePullSecrets | map(.name) | join(",")')" "ghcr-pull"
is "every other image comes through the Harbor proxy" \
  "$( (images "$F"; get "$F" Cluster ops-records-pg '.spec.imageName') | grep -v -x -F "ghcr.io/openova-io/ops-records:$APP" | grep -v -E '^harbor\.openova\.io/proxy-(ghcr|dockerhub)/' | sort -u | tr '\n' ' ')" ""
out pivot --set global.imageRegistry=registry.t01.example
is "global.imageRegistry pivots the program's image" "$(get "$TMP/pivot.yaml" Deployment ops-records '.spec.template.spec.containers[0].image')" "registry.t01.example/openova-io/ops-records:$APP"
is "global.imageRegistry pivots the Cluster's image" "$(get "$TMP/pivot.yaml" Cluster ops-records-pg '.spec.imageName')" "registry.t01.example/proxy-ghcr/cloudnative-pg/postgresql:16.4"
render > "$TMP/offline.yaml" 2> "$TMP/err" || die "the offline render at the defaults fails: $(cat "$TMP/err")"
# The binder renders its rule only where the cluster serves cilium.io/v2 (platform/secrets-lib).
is "the offline render at the defaults, no API given, holds every object but the binder's rule" \
  "$(kinds "$TMP/offline.yaml")ops-records-pg-openbao-db-engine" \
  "$(kinds "$F" | sed 's/^CiliumNetworkPolicy //')$(get "$F" CiliumNetworkPolicy ops-records-pg-openbao-db-engine '.metadata.name')"

echo "R2 refusals"
accepts "the chart's defaults"
refuses "no tokenIssuer and no FQDN" "tokenIssuer is required" --set tokenIssuer= --set global.sovereignFQDN=
refuses "an http tokenIssuer" 'tokenIssuer "http://console.t01.example" is not an https origin' --set tokenIssuer=http://console.t01.example
refuses "a tokenIssuer with a path" 'is not an https origin with no path' --set tokenIssuer=https://console.t01.example/
refuses "an FQDN that makes an issuer with a path" 'tokenIssuer "https://console.t01.example/x" is not an https origin' --set global.sovereignFQDN=t01.example/x
refuses "an Organization starting with a digit" 'policy.operationsOrganization "1ops" is not' --set policy.operationsOrganization=1ops
refuses "a database name starting with a digit" 'cnpg.database "1db" is not' --set cnpg.database=1db
refuses "the fence off" "networkPolicy.enabled=false is not supported" --set networkPolicy.enabled=false
refuses "no catalyst-api namespace" 'catalystApi.namespace "" is not a namespace name' --set catalystApi.namespace=
refuses "no catalyst-api pod label" "catalystApi.podLabels names no label" --set catalystApi.podLabels=null
refuses "a caller with no namespace" 'networkPolicy.mcpCallers[0].namespace "" is not' --set 'networkPolicy.mcpCallers[0].podLabels.app=runner'
refusal "a cluster without Cilium's API" "the cluster does not serve cilium.io/v2" --api-versions apps/v1/Deployment --api-versions postgresql.cnpg.io/v1
refusal "a cluster without CloudNativePG's API" "the cluster does not serve postgresql.cnpg.io/v1" --api-versions apps/v1/Deployment --api-versions cilium.io/v2
refuses "an agent runtime outside the cluster" 'does not name a Service of the cluster' --set-string 'policy.agentRuntime.urlTemplate=http://kagent.example.com/agents/{organization}/{agent}'
refuses "the wildcard Organization" 'is not an Organization slug' --set-string 'policy.operationsOrganization=*'
refuses "an Organization in capitals" 'policy.operationsOrganization "Operations" is not an Organization slug' --set policy.operationsOrganization=Operations
refuses "an Organization of two characters" 'policy.operationsOrganization "op" is not' --set policy.operationsOrganization=op
refuses "an Organization of 33 characters" 'is not an Organization slug' --set policy.operationsOrganization=o12345678901234567890123456789012
refuses "an empty Organization" 'policy.operationsOrganization "" is not' --set policy.operationsOrganization=
refuses "no judge" "policy.judges names no judge" --set policy.judges=null
refuses "a database name with a hyphen" 'cnpg.database "ops-records" is not' --set cnpg.database=ops-records
refuses "a database name of 47 characters" 'is not [a-z_][a-z0-9_]* of at most 46 characters' --set cnpg.database=d1234567890123456789012345678901234567890123456
accepts "an Organization of three characters" --set policy.operationsOrganization=ops
accepts "an Organization of 32 characters" --set policy.operationsOrganization=o1234567890123456789012345678901
accepts "a database name of 46 characters" --set cnpg.database=d123456789012345678901234567890123456789012345
is "every refusal message of _helpers.tpl has a case" \
  "$(grep -c -E '\{\{- fail ' "$CHART_DIR/templates/_helpers.tpl")" \
  "$(grep -o -E 'tokenIssuer is required|is not an https origin|is not an Organization slug|names no judge|does not name a Service of the cluster|of at most 46 characters|networkPolicy.enabled=false is not supported|catalystApi.namespace "|podLabels names no label|mcpCallers\[[0-9]+\]\.namespace|does not serve cilium.io/v2|does not serve postgresql.cnpg.io/v1' "$TMP/refusals.err" | sort -u | grep -c .)"

echo "R3 the values reach the program"
is "the database address carries no credential" "$(env "$F" OPS_RECORDS_DATABASE_URL)" \
  "postgres://ops-records-pg-rw.ops-records.svc.cluster.local:5432/ops_records?sslmode=require"
is "no variable names or holds a password" "$(get "$F" Deployment ops-records '.spec.template.spec.containers[0].env[] | (.name + "=" + (.value // ""))' | grep -c -i -E 'passw|secret|@' || true)" "0"
is "the variables" "$(get "$F" Deployment ops-records '.spec.template.spec.containers[0].env | map(.name) | join(" ")')" \
  "OPS_RECORDS_DATABASE_URL OPS_RECORDS_DATABASE_CREDENTIALS_DIR OPS_RECORDS_LISTEN OPS_RECORDS_CONSOLE_LISTEN OPS_RECORDS_CATALYST_API_URL OPS_RECORDS_TOKEN_ISSUER OPS_RECORDS_JUDGE_POLICY"
is "the listeners are the Service's ports" "$(env "$F" OPS_RECORDS_LISTEN) $(env "$F" OPS_RECORDS_CONSOLE_LISTEN)" ":8080 :8081"
is "the issuer from the Sovereign's FQDN and catalyst-api" "$(env "$F" OPS_RECORDS_TOKEN_ISSUER) $(env "$F" OPS_RECORDS_CATALYST_API_URL)" "$ISS http://catalyst-api.catalyst-system.svc.cluster.local:8080"
out iss --set tokenIssuer=https://console.t02.example
is "a tokenIssuer set wins over the FQDN" "$(env "$TMP/iss.yaml" OPS_RECORDS_TOKEN_ISSUER)" "https://console.t02.example"
is "the credentials directory is the CSI volume's mount" \
  "$(get "$F" Deployment ops-records '.spec.template.spec.containers[0].volumeMounts[] | select(.name == "openova-secrets") | .mountPath')" "$(env "$F" OPS_RECORDS_DATABASE_CREDENTIALS_DIR)"
is "the CSI volume is the program's SecretProviderClass" \
  "$(get "$F" Deployment ops-records '.spec.template.spec.volumes[] | select(.name == "openova-secrets") | .csi.volumeAttributes.secretProviderClass')" "$(yq -N 'select(.kind == "SecretProviderClass") | .metadata.name' "$F")"
is "the policy file is under the policy volume's mount" \
  "$(get "$F" Deployment ops-records '.spec.template.spec.containers[0].volumeMounts[] | select(.name == "policy") | .mountPath')/policy.json" "$(env "$F" OPS_RECORDS_JUDGE_POLICY)"
is "the policy volume is the policy ConfigMap" "$(get "$F" Deployment ops-records '.spec.template.spec.volumes[] | select(.name == "policy") | .configMap.name')" "ops-records-policy"
get "$F" ConfigMap ops-records-policy '.data["policy.json"]' > "$TMP/policy.json"
is "the policy file is the values' policy" "$(yq -p json -o json -I0 'sort_keys(..)' "$TMP/policy.json")" "$(yq -o json -I0 '.policy | sort_keys(..)' "$V")"
is "the policy names the operations Organization" "$(yq -p json -o yaml -N '.operationsOrganization' "$TMP/policy.json")" "operations"
out rolled --set policy.batchSeconds=30
is "a policy change rolls the pod" "$( [ "$(get "$F" Deployment ops-records '.spec.template.metadata.annotations["checksum/policy"]')" != "$(get "$TMP/rolled.yaml" Deployment ops-records '.spec.template.metadata.annotations["checksum/policy"]')" ] && echo yes || echo no)" "yes"
is "one replica, replaced by Recreate" "$(get "$F" Deployment ops-records '(.spec.replicas | tostring) + " " + .spec.strategy.type')" "1 Recreate"
is "the pod mounts no ordinary token of its service account" "$(get "$F" Deployment ops-records '.spec.template.spec.serviceAccountName + " " + (.spec.template.spec.automountServiceAccountToken | tostring)')" "ops-records false"
is "the judge's caller token is made for the agent-token route alone" \
  "$(get "$F" Deployment ops-records '.spec.template.spec.volumes[] | select(.name == "caller-token") | .projected.sources[0].serviceAccountToken | .audience + " " + .path')" "catalyst-agent-tokens token"
is "it stands where the judge reads it, read only" \
  "$(get "$F" Deployment ops-records '.spec.template.spec.containers[0].volumeMounts[] | select(.name == "caller-token") | .mountPath + "/token " + (.readOnly | tostring)')" \
  "$(sed -n 's/^const DefaultServiceAccountFile = "\(.*\)"$/\1/p' "$CHART_DIR/../internal/judge/token.go") true"
is "the pod carries the label of Cilium's enforcement" "$(get "$F" Deployment ops-records '.spec.template.metadata.labels["policy.cilium.io/enforced"]')" "true"
is "the binder holds the program's role for its service account" \
  "$(get "$F" ConfigMap ops-records-pg-openbao-db-roles '.data["ops-records.ops-records.ops_records"]' | yq -p json -o yaml -N '.serviceAccount + " " + .database + " " + .role + " " + .setRole')" "ops-records ops_records ops_records_app ops_records"
is "the SecretProviderClass reads that role's static credentials" \
  "$(get "$F" SecretProviderClass ops-records '.spec.parameters.objects' | yq -N '.[] | .objectName + "=" + .secretPath' | tr '\n' ' ')" \
  "username=db/static-creds/ops-records.ops-records.ops_records password=db/static-creds/ops-records.ops-records.ops_records "

echo "R4 the fence"
cnp() { get "$1" CiliumNetworkPolicy ops-records "$2"; }
# whole <file> <rule>: the rule as JSON with sorted keys, every key it holds
# (an added fromEntities, fromCIDR or toEntities makes it differ).
whole() { cnp "$1" ".spec.$2" | yq -p yaml -o json -I0 'sort_keys(..)'; }
ep() { printf '{"matchLabels":{%s}}' "$1"; }
ns() { printf '"k8s:io.kubernetes.pod.namespace":"%s"' "$1"; }
tcp() { printf '{"port":"%s","protocol":"TCP"}' "$1"; }
want() { printf '{"%s":[%s],"toPorts":[{"ports":[%s]}]}' "$1" "$2" "$3"; }
API_EP="$(ep "\"k8s:app.kubernetes.io/name\":\"catalyst-api\",$(ns catalyst-system)")"
kagent() { ep "\"k8s:app.kubernetes.io/component\":\"controller\",\"k8s:app.kubernetes.io/name\":\"kagent\",$(ns "$1")"; }
is "the policy selects the program's pod" "$(cnp "$F" '.spec.endpointSelector.matchLabels | to_entries | map(.key + "=" + .value) | join(",")')" \
  "k8s:app.kubernetes.io/instance=ops-records,k8s:app.kubernetes.io/name=ops-records"
is "the policy holds ingress and egress alone" "$(cnp "$F" '.spec | keys | sort | join(",")')" "egress,endpointSelector,ingress"
is "two ingress rules, four egress rules" "$(cnp "$F" '(.spec.ingress | length | tostring) + " " + (.spec.egress | length | tostring)')" "2 4"
is "the console port admits catalyst-api's pods alone" "$(whole "$F" 'ingress[0]')" "$(want fromEndpoints "$API_EP" "$(tcp 8081)")"
is "the tool port admits the operations Organization's namespace alone" "$(whole "$F" 'ingress[1]')" "$(want fromEndpoints "$(ep "$(ns operations)")" "$(tcp 8080)")"
is "the DNS egress reaches kube-dns alone" "$(whole "$F" 'egress[0]')" \
  "$(want toEndpoints "$(ep "$(ns kube-system),\"k8s:k8s-app\":\"kube-dns\"")" '{"port":"53","protocol":"UDP"},{"port":"53","protocol":"TCP"}')"
is "the database egress reaches the Cluster's instances alone" "$(whole "$F" 'egress[1]')" \
  "$(want toEndpoints "$(ep "\"k8s:cnpg.io/cluster\":\"ops-records-pg\",$(ns ops-records)")" "$(tcp 5432)")"
is "the catalyst-api egress reaches catalyst-api's pods alone" "$(whole "$F" 'egress[2]')" "$(want toEndpoints "$API_EP" "$(tcp 8080)")"
is "the agent egress reaches kagent's controller on the URL template's namespace and port" "$(whole "$F" 'egress[3]')" "$(want toEndpoints "$(kagent operations)" "$(tcp 8083)")"
out org --set policy.operationsOrganization=platform-ops --set 'networkPolicy.mcpCallers[0].namespace=agents' --set 'networkPolicy.mcpCallers[0].podLabels.app=runner'
is "another operations Organization and a caller move the tool port's callers" "$(whole "$TMP/org.yaml" 'ingress[1]')" \
  "$(want fromEndpoints "$(ep "$(ns platform-ops)"),$(ep "\"k8s:app\":\"runner\",$(ns agents)")" "$(tcp 8080)")"
is "another operations Organization moves the agent egress" "$(whole "$TMP/org.yaml" 'egress[3]')" "$(want toEndpoints "$(kagent platform-ops)" "$(tcp 8083)")"
out rt --set-string 'policy.agentRuntime.urlTemplate=http://agents.runtime.svc.cluster.local:9090/a/{organization}/{agent}'
is "the agent egress follows the URL template's namespace and port" "$(whole "$TMP/rt.yaml" 'egress[3]')" "$(want toEndpoints "$(kagent runtime)" "$(tcp 9090)")"
out rt80 --set-string 'policy.agentRuntime.urlTemplate=http://kagent-controller.{organization}.svc.cluster.local/agents/{organization}/{agent}'
is "an http URL template without a port takes port 80" "$(whole "$TMP/rt80.yaml" 'egress[3]')" "$(want toEndpoints "$(kagent operations)" "$(tcp 80)")"
out rt443 --set-string 'policy.agentRuntime.urlTemplate=https://kagent-controller.{organization}.svc/agents/{organization}/{agent}'
is "an https URL template without a port takes port 443" "$(whole "$TMP/rt443.yaml" 'egress[3]')" "$(want toEndpoints "$(kagent operations)" "$(tcp 443)")"
out tls --set catalystApi.url=https://catalyst-api.catalyst-system.svc.cluster.local
is "a catalyst-api URL without a port takes its scheme's port" "$(whole "$TMP/tls.yaml" 'egress[2]')" "$(want toEndpoints "$API_EP" "$(tcp 443)")"
out http --set catalystApi.url=http://catalyst-api.catalyst-system.svc.cluster.local
is "an http catalyst-api URL without a port takes port 80" "$(whole "$TMP/http.yaml" 'egress[2]')" "$(want toEndpoints "$API_EP" "$(tcp 80)")"

echo "R5 the CloudNativePG cluster"
is "the Cluster is kept on uninstall" "$(get "$F" Cluster ops-records-pg '.metadata.annotations["helm.sh/resource-policy"]')" "keep"
is "the Cluster has no superuser" "$(get "$F" Cluster ops-records-pg '.spec.enableSuperuserAccess')" "false"
is "the owner has no login, the program's role is a member of it" \
  "$(get "$F" Cluster ops-records-pg '.spec.managed.roles | map(.name + ":" + (.login | tostring) + ":" + ((.inRoles // []) | join(","))) | join(" ")')" "ops_records:false: ops_records_app:true:ops_records"
is "the database and its owner" "$(get "$F" Cluster ops-records-pg '.spec.bootstrap.initdb.database + " " + .spec.bootstrap.initdb.owner')" "ops_records ops_records"
is "the instances request resources" "$(get "$F" Cluster ops-records-pg '.spec.resources.requests.cpu + " " + .spec.resources.requests.memory')" "100m 256Mi"
is "one instance: no PDB, no anti-affinity" "$(get "$F" Cluster ops-records-pg '(.spec.instances | tostring) + " " + (.spec.enablePDB | tostring) + " " + (has("affinity") | tostring)')" "1 false false"
out three --set cnpg.cluster.instances=3
is "three instances: the PDB and anti-affinity" "$(get "$TMP/three.yaml" Cluster ops-records-pg '(.spec.instances | tostring) + " " + (.spec | has("enablePDB") | tostring) + " " + (.spec.affinity.enablePodAntiAffinity | tostring)')" "3 false true"

echo "R6 OpenBao admits the binder Job"
is "the binder Job runs in the release's namespace" "$(yq -N 'select(.kind == "Job") | .metadata.namespace' "$F")" "$NS"
PI="$REPO/platform/plane-isolation/chart"
if ! ls "$PI"/charts/*.tgz >/dev/null 2>&1; then
  had_lock=0; [ ! -e "$PI/Chart.lock" ] || had_lock=1
  bash "$REPO/scripts/helm-dep.sh" build "$PI" >/dev/null
  [ "$had_lock" = 1 ] || rm -f "$PI/Chart.lock"
fi
# The listener stage as Flux substitutes it when the kit key is unset (SEC-330).
yq ea -N 'select(.kind == "HelmRelease" and .metadata.name == "bp-plane-isolation") | .spec.values' \
  "$REPO/clusters/_template/bootstrap-kit/26b-bp-plane-isolation.yaml" | sed 's|\${OPENBAO_LISTENER_STAGE:=both-clients-plain}||g' > "$TMP/pi-values.yaml"
helm template plane-isolation "$PI" --api-versions cilium.io/v2 --skip-tests -f "$TMP/pi-values.yaml" > "$TMP/pi.yaml" 2> "$TMP/err" \
  || die "the plane-isolation render fails: $(cat "$TMP/err")"
is "openbao-default-deny of the kit's plane-isolation admits the release's namespace" \
  "$(yq ea -N 'select(.kind == "NetworkPolicy" and .metadata.name == "openbao-default-deny" and .metadata.namespace == "openbao") | .spec.ingress[] | select(.ports == null) | .from[] | .namespaceSelector.matchLabels["kubernetes.io/metadata.name"]' "$TMP/pi.yaml" | grep -c -x -F "$NS" || true)" "1"

if [ "$FAIL" != 0 ]; then echo "FAIL: bp-ops-records render test"; exit 1; fi
echo "PASS: bp-ops-records render test"
