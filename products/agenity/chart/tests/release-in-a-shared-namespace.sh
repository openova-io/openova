#!/usr/bin/env bash
# bp-agenity — a release that shares its namespace with products of others.
#
#   1. with oidcGate.name every object bears the release's name in front, and
#      the workspace's policy lets through the gate of that name, no other;
#   2. with initResources every container states requests equal to limits, and
#      the init containers state these;
#   3. with a listener named, the route joins that listener only;
#   4. with denyCluster the workspace's policy for calls out also denies every
#      Pod but the cluster DNS, the Kubernetes API and, without the tool server,
#      the machines and the gateway, and changes nothing else. The whole deny is
#      compared: a word more or less can open it. Where that policy is not
#      rendered, the render stops;
#   5. with livenessProbe the workspace's probe states these two, nothing else;
#   6. a misspelt, removed or senseless setting stops the render: what a value
#      closes must not stay open because of its spelling;
#   7. without these values nothing of it is there.
#
# What Cilium does with the policy is not proven here: this reads the render.
# Needs helm, yq and bash; no cluster.
set -euo pipefail

chart_dir="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
helm="${HELM_BIN:-helm}"

fail() { echo "FAIL: $*" >&2; exit 1; }
is() { [ "$2" = "$3" ] || fail "$1: got '$2', want '$3'"; echo "  PASS $1"; }

render() {
  "$helm" template agenity "$chart_dir" --namespace acme \
    --set sovereignFqdn=acme.example.com \
    --set "httpRoute.hostnames[0]=agenity.acme.example.com" \
    --set "oidcGate.allowedGroups[0]=acme" \
    --api-versions cilium.io/v2 \
    --api-versions external-secrets.io/v1 "$@" || fail "the chart does not render"
}
size='{"limits":{"cpu":"100m","memory":"128Mi"},"requests":{"cpu":"100m","memory":"128Mi"}}'
shared="$(render --set oidcGate.name=agenity-gate --set-json "initResources=$size" \
  --set httpRoute.parentRef.sectionName=https-acme --set networkPolicy.egress.denyCluster=true)"
plain="$(render)"

# The policies with a rule of the kind $2 in the render $1, as JSON lines.
policies() { kind="$2" yq -N -o json -I 0 'select(.kind == "CiliumNetworkPolicy" and (.spec | has(strenv(kind))))' <<<"$1"; }

echo "[shared-namespace] Case 1: the names, and the gate the workspace lets through"
[ "$(yq ea '[select(.kind != null)] | length' <<<"$shared")" -ge 10 ] || fail "fewer than ten objects rendered, the test proves nothing"
is "objects without the release's name in front" "$(yq -N 'select(.metadata.name != "agenity" and (.metadata.name | test("^agenity-") | not)) | .kind + "/" + .metadata.name' <<<"$shared")" ""
is "the Secret the gate mounts is the one the store fills" \
  "$(yq -N 'select(.kind == "Deployment") | .spec.template.spec.volumes[] | select(has("secret")) | .secret.secretName' <<<"$shared")" \
  "$(yq -N 'select(.kind == "ExternalSecret") | .spec.target.name' <<<"$shared")"
gate="$(yq -N 'select(.kind == "Deployment") | .spec.template.metadata.labels["catalyst.openova.io/component"]' <<<"$shared")"
is "the gate's label" "$gate" agenity-gate
is "the one Pod that is not denied" "$(policies "$shared" ingressDeny | yq -p json -o json -I 0 '[.spec.ingressDeny[].fromEndpoints[].matchExpressions[] | select(.key == "catalyst.openova.io/component")]')" \
  '[{"key":"catalyst.openova.io/component","operator":"NotIn","values":["agenity-gate"]}]'
is "the gate's Service, route and policies mean that gate" \
  "$(yq ea -N '[select(.kind == "Service" and .metadata.name == "agenity-gate") | .spec.selector["catalyst.openova.io/component"], select(.kind == "HTTPRoute") | .spec.rules[].backendRefs[].name, select(.kind == "CiliumNetworkPolicy" and .spec.endpointSelector.matchLabels["app.kubernetes.io/name"] == "bp-oidc-gate") | .spec.endpointSelector.matchLabels["catalyst.openova.io/component"]] | join(" ")' <<<"$shared")" \
  "agenity-gate agenity-gate agenity-gate agenity-gate"

echo "[shared-namespace] Case 2: every container states its size"
is "containers without requests equal to limits" "$(yq -N 'select(.kind == "StatefulSet" or .kind == "Deployment") | .spec.template.spec | ((.initContainers // []) + .containers)[] | select(.resources.requests.cpu == null or .resources.requests.memory == null or .resources.requests.cpu != .resources.limits.cpu or .resources.requests.memory != .resources.limits.memory) | .name' <<<"$shared")" ""
is "the init containers" "$(yq -N -o json -I 0 'select(.kind == "StatefulSet") | .spec.template.spec.initContainers | map(.resources)' <<<"$shared")" "[$size,$size]"

echo "[shared-namespace] Case 3: one listener"
is "the route's parents" "$(yq -N -o json -I 0 'select(.kind == "HTTPRoute") | .spec.parentRefs' <<<"$shared")" \
  '[{"name":"cilium-gateway-console","namespace":"kube-system","sectionName":"https-acme"}]'
is "without the gate too" "$(render --set oidcGate.enabled=false --set httpRoute.parentRef.sectionName=https-acme | yq -N 'select(.kind == "HTTPRoute") | .spec.parentRefs[].sectionName')" https-acme

echo "[shared-namespace] Case 4: the workspace does not reach the cluster"
labels="$(yq -N -o json -I 0 'select(.kind == "StatefulSet") | .spec.selector.matchLabels' <<<"$shared")"
# The policy of the render $2 is that of the render $1 and a deny; $3 are the
# entities denied beside the Pods.
denies() {
  want="$(yq -o json 'sort_keys(..)' <<EOF
endpointSelector: {matchLabels: $labels}
egress: $(policies "$1" egress | yq -p json -o json -I 0 'select(.metadata.name == "agenity-bp-agenity-external-egress") | .spec.egress')
egressDeny:
  - toEndpoints:
      - matchExpressions:
          - {key: "k8s:io.kubernetes.pod.namespace", operator: Exists}
          - {key: io.cilium.k8s.policy.cluster, operator: Exists}
          - {key: "k8s:io.kubernetes.pod.namespace", operator: NotIn, values: [kube-system]}
      - matchExpressions:
          - {key: "k8s:io.kubernetes.pod.namespace", operator: In, values: [kube-system]}
          - {key: io.cilium.k8s.policy.cluster, operator: Exists}
          - {key: k8s-app, operator: NotIn, values: [kube-dns]}
  - toEntities: [$3]
EOF
)"
  got="$(policies "$2" egressDeny)"
  [ -n "$got" ] && [ "$(wc -l <<<"$got")" = 1 ] || fail "expected one policy that denies calls out, got: '${got:-none}'"
  diff <(echo "$want") <(yq -p json -o json '.spec | sort_keys(..)' <<<"$got") >&2 || fail "the rule is not the expected one, see the lines above"
}
denies "$plain" "$shared" "kube-apiserver, health, init, unmanaged"
echo "  PASS the rule, with the tool server"
denies "$(render --set openovaMCP.enabled=false)" "$(render --set openovaMCP.enabled=false --set networkPolicy.egress.denyCluster=true)" \
  "kube-apiserver, health, init, unmanaged, host, remote-node, ingress"
echo "  PASS the rule, without the tool server"
got="$(render --set networkPolicy.egress.denyCluster=true --set networkPolicy.egress.allowExternalHttps=true)"
is "also beside allowExternalHttps" "$(policies "$got" egressDeny | wc -l)" 1
# The render with the arguments $3... has to stop, and to say $2.
stops() {
  what="$1" why="$2"; shift 2
  if got="$(render "$@" 2>&1)"; then fail "$what: the chart renders"; fi
  grep -qF -- "$why" <<<"$got" || fail "$what: the render stops for another reason: $got"
  echo "  PASS stops: $what"
}
for off in networkPolicy.egress.allowExternalHttps=false networkPolicy.enabled=false; do
  stops "$off" 'denyCluster needs the egress policy' --set networkPolicy.egress.denyCluster=true --set "$off"
done
if got="$("$helm" template agenity "$chart_dir" -n acme --set 'oidcGate.allowedGroups[0]=acme' --set networkPolicy.egress.denyCluster=true 2>&1)"; then
  fail "without Cilium nothing denies, and the chart renders"
fi
grep -q 'denyCluster needs the egress policy' <<<"$got" || fail "without Cilium the render stops for another reason: $got"
echo "  PASS stops: a cluster without cilium.io/v2"

echo "[shared-namespace] Case 5: the liveness probe"
probe() { yq -N -o json -I 0 'select(.kind == "StatefulSet") | .spec.template.spec.containers[] | select(.name == "chepherd") | .livenessProbe' <<<"$1"; }
is "the two settings and nothing else" "$(probe "$(render --set livenessProbe.timeoutSeconds=5 --set livenessProbe.failureThreshold=8)")" \
  "$(probe "$plain" | yq -p json -o json -I 0 '. + {"timeoutSeconds": 5, "failureThreshold": 8}')"

echo "[shared-namespace] Case 6: a setting that is not one"
egress=networkPolicy.egress
for name in denycluster DenyCluster denyClusters deny; do stops "$egress.$name" "$name" --set "$egress.$name=true"; done
stops "$egress.denyCluster removed" denyCluster --set "$egress.denyCluster=null"
stops "$egress.denyCluster a word" denyCluster --set-string "$egress.denyCluster=false"
stops "a gate's name in capitals" oidcGate --set-string "oidcGate.name=Agenity Gate"
stops "a probe's setting misspelt" timeoutseconds --set livenessProbe.timeoutseconds=5
stops "a size misspelt" request --set initResources.request.cpu=100m
is "a host of a person's own passes" "$(render --set "$egress.extraHosts[0]=deny.example.com" --set "$egress.other=1" | grep -c 'matchName: "deny.example.com"')" 1

echo "[shared-namespace] Case 7: without these values"
is "the gate's name" "$(yq -N 'select(.kind == "Deployment") | .metadata.name' <<<"$plain")" oidc-gate-agenity-acme
is "sizes of init containers" "$(yq -N 'select(.kind == "StatefulSet") | .spec.template.spec.initContainers[] | select(has("resources")) | .name' <<<"$plain")" ""
is "a listener" "$(yq -N 'select(.kind == "HTTPRoute") | .spec.parentRefs[] | select(has("sectionName")) | .name' <<<"$plain")" ""
is "a rule that denies calls out" "$(policies "$plain" egressDeny)" ""
is "limits of the liveness probe" "$(probe "$plain" | yq -p json -o json -I 0 "keys - [\"httpGet\", \"initialDelaySeconds\", \"periodSeconds\"]")" "[]"

echo "[bp-agenity shared-namespace] All cases PASS"
