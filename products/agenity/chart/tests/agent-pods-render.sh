#!/usr/bin/env bash
# bp-agenity — agents in Pods of their own (agentPods.enabled).
#
#   1. Off, which is the default, renders nothing of it.
#   2. On adds these objects and no other: no right beyond the namespace, no
#      Secret, no admission rule, no port on a node.
#   3. The right is exactly five verbs on Pods, and one account has it: that of
#      the program that creates the Pods, never the workspace's.
#   4. That program runs restricted, asks for as much as its limit and for no
#      more than 500m, and takes orders from the workspace's account alone.
#      The agents' image is fetched with the workspace's pull secrets.
#   5. Both images come through the platform's registry when it is set.
#   6. The workspace gets the addresses and a token that is good for this
#      program only, in no other container. It listens to other Pods on the port
#      that the agents are told, and only while agents have Pods.
#   7. A value that would open a limit or pin no version stops the render, and
#      so does a cluster or a value that leaves the network rules out.
#   8. The workspace may call the Organization's Git server, and with the switch
#      off it may not.
#   9. On a cluster the install stops while the platform's admission rule is
#      missing, does not refuse or means another account, and while its network
#      rule is missing.
#  10. What the cluster keeps for an agent is said to the program only when it is
#      set, and never above 500m or above the most.
#  11. With the sign-ins of Claude on claims the program gets three verbs on
#      claims, without delete, and three arguments, and the workspace one word.
#      Nothing else changes, and with the switch off nothing at all.
#
# The network rules between the three are in agent-pods-network.sh.
#
# Usage: agent-pods-render.sh [chart dir]
# Needs helm, yq, jq and bash; no cluster.

set -euo pipefail

chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
helm="${HELM_BIN:-helm}"
name=agenity-bp-agenity
# The whole name the platform's admission policy knows, for every release.
account=bp-agenity-pods
pods="$name-pods"

fail() {
  echo "FAIL: $1" >&2
  exit 1
}
# is <what> <got> <want>
is() { [ "$2" = "$3" ] || fail "$1: '$2', expected '$3'"; }

render() {
  "$helm" template agenity "$chart_dir" --namespace acme \
    --set "sovereignFqdn=acme.example.com" \
    --set "httpRoute.hostnames[0]=agenity.acme.example.com" \
    --set "oidcGate.issuerHost=example.com" \
    --set "oidcGate.allowedGroups[0]=acme" \
    --api-versions "cilium.io/v2" \
    --api-versions "external-secrets.io/v1" "$@"
}
on() { render --set agentPods.enabled=true --set agentPods.image.tag=v0.18.1 "$@"; }

# objects <render>: kind and name of each object, sorted.
objects() { yq -N 'select(.kind) | .kind + "/" + .metadata.name' <<<"$1" | sort; }
# pick <render> <kind> <name> <expression>: a part of one object, as JSON.
pick() { yq -N -o json -I 0 "select(.kind == \"$2\" and .metadata.name == \"$3\")" <<<"$1" | yq -p json -o json -I 0 "$4"; }

without="$(render)" || fail "the chart does not render"
with="$(on)" || fail "the chart does not render with agentPods.enabled"

echo "[agent-pods] Case 1: off renders nothing of it"
got="$(grep -inE "agent-pod|agenity-pods|$pods|AGENITY_PODS|AGENITY_LINE|MCP_LISTEN|agenity-agent|signal\.|gitea\." <<<"$without" || true)"
is "lines about it" "$got" ""
is "with the switch off by name" "$(render --set agentPods.enabled=false)" "$without"

echo "[agent-pods] Case 2: on adds these objects and no other"
got="$(comm -13 <(objects "$without") <(objects "$with") | tr '\n' ' ')"
is "the new objects" "$got" "CiliumNetworkPolicy/$pods CiliumNetworkPolicy/$pods-and-the-workspace Deployment/$pods Role/$pods RoleBinding/$pods Service/$pods ServiceAccount/$account "
is "the objects that are gone" "$(comm -23 <(objects "$without") <(objects "$with"))" ""
is "the Service" "$(pick "$with" Service "$pods" '.spec')" \
  '{"type":"ClusterIP","selector":{"app.kubernetes.io/name":"bp-agenity-pods","app.kubernetes.io/instance":"agenity"},"ports":[{"name":"orders","port":9091,"targetPort":"orders"}]}'

echo "[agent-pods] Case 3: the right, and who has it"
is "the rules of every Role" "$(yq -N -o json -I 0 'select(.kind == "Role" or .kind == "ClusterRole") | .rules' <<<"$with")" \
  '[{"apiGroups":[""],"resources":["pods"],"verbs":["create","get","list","watch","delete"]}]'
is "every binding" "$(yq -N -o json -I 0 '.' <<<"$with" | jq -c 'select(.kind == "RoleBinding" or .kind == "ClusterRoleBinding") | [.kind, .roleRef.kind, .roleRef.name, .subjects]')" \
  "[\"RoleBinding\",\"Role\",\"$pods\",[{\"kind\":\"ServiceAccount\",\"name\":\"$account\",\"namespace\":\"acme\"}]]"
is "the Pods that run as this account" "$(yq -N "select(.spec.template.spec.serviceAccountName == \"$account\") | .kind + \"/\" + .metadata.name" <<<"$with")" "Deployment/$pods"
is "the workspace's token for the Kubernetes API" "$(pick "$with" StatefulSet "$name" '.spec.template.spec.automountServiceAccountToken')" false
is "the token of the account itself" "$(pick "$with" ServiceAccount "$account" '.automountServiceAccountToken')" false

echo "[agent-pods] Case 4: the program that creates the Pods"
program="$(pick "$with" Deployment "$pods" '.spec.template')"
is "its labels" "$(yq -p json -o json -I 0 '.metadata.labels' <<<"$program")" \
  '{"app.kubernetes.io/name":"bp-agenity-pods","app.kubernetes.io/instance":"agenity","catalyst.openova.io/blueprint":"bp-agenity"}'
is "its Pod" "$(yq -p json -o json -I 0 '.spec | del(.containers) | del(.imagePullSecrets)' <<<"$program")" \
  "{\"serviceAccountName\":\"$account\",\"automountServiceAccountToken\":true,\"securityContext\":{\"runAsNonRoot\":true}}"
is "what it pulls its image with is the workspace's" "$(yq -p json -o json -I 0 '.spec.imagePullSecrets' <<<"$program")" \
  "$(pick "$with" StatefulSet "$name" '.spec.template.spec.imagePullSecrets')"
is "its containers" "$(yq -p json '.spec.containers | length' <<<"$program")" 1
box="$(yq -p json -o json -I 0 '.spec.containers[0]' <<<"$program")"
part() { yq -p json -o json -I 0 "$1" <<<"$box"; }
workspace_image="$(pick "$with" StatefulSet "$name" '.spec.template.spec.containers[0].image')"
is "its image is the workspace's" "$(part .image)" "$workspace_image"
is "its command" "$(part .command)" '["/usr/local/bin/agenity"]'
is "its arguments" "$(part .args)" \
  "[\"pods\",\"--listen=:9091\",\"--from=system:serviceaccount:acme:$(yq '.toolIdentity.serviceAccount' "$chart_dir/values.yaml")\",\"--owner=$name\",\"--agent-image=ghcr.io/agenity-org/agenity-agent:v0.18.1\",\"--most-cpus=2\",\"--most-memory=8192\",\"--most-disk=10Gi\",\"--most-pods=20\",\"--pull-secret=ghcr-pull\"]"
secrets() { yq -N "select(.kind == \"Deployment\" and .metadata.name == \"$pods\") | .spec.template.spec.containers[0].args[] | select(test(\"pull-secret\"))" <<<"$1" | paste -sd' '; }
two="$(on --set "imagePullSecrets[0].name=one" --set "imagePullSecrets[1].name=two")" || fail "the chart does not render with two pull secrets"
is "an agent's image is fetched with the workspace's pull secrets" "$(secrets "$two")" "--pull-secret=one --pull-secret=two"
none="$(on --set-json 'imagePullSecrets=[]')" || fail "the chart does not render without a pull secret"
is "no pull secret, no word of it" "$(secrets "$none")" ""
is "the workspace runs as the account it hears" "$(pick "$with" StatefulSet "$name" '.spec.template.spec.serviceAccountName')" \
  "\"$(yq '.toolIdentity.serviceAccount' "$chart_dir/values.yaml")\""
is "its security" "$(part .securityContext)" \
  '{"runAsUser":1000,"runAsGroup":1000,"allowPrivilegeEscalation":false,"readOnlyRootFilesystem":true,"capabilities":{"drop":["ALL"]},"seccompProfile":{"type":"RuntimeDefault"}}'
is "its resources" "$(part .resources)" '{"limits":{"cpu":"50m","memory":"64Mi"},"requests":{"cpu":"50m","memory":"64Mi"}}'
is "its probes" "$(part '[has("readinessProbe"), has("livenessProbe")]')" '[true,true]'

echo "[agent-pods] Case 5: both images through the platform's registry"
out="$(on --set global.imageRegistry=registry.example.com)" || fail "the chart does not render with a registry"
got="$(yq -N "select(.kind == \"Deployment\" and .metadata.name == \"$pods\") | .spec.template.spec.containers[0] | [.image, .args[]] | .[]" <<<"$out")"
grep -qx "registry.example.com/proxy-ghcr/.*" <<<"$got" || fail "the program's image does not come through the registry: $got"
grep -qx -- "--agent-image=registry.example.com/proxy-ghcr/agenity-org/agenity-agent:v0.18.1" <<<"$got" || fail "the agent's image does not come through the registry: $got"
if grep -q "ghcr\.io/" <<<"$got"; then fail "an image still comes from outside: $got"; fi

echo "[agent-pods] Case 6: what the workspace gets"
is "its addresses" "$(pick "$with" StatefulSet "$name" '.spec.template.spec.containers[0].env | map(select(.name == "AGENITY_PODS_*" or .name == "AGENITY_LINE_URL"))')" \
  "[{\"name\":\"AGENITY_PODS_URL\",\"value\":\"http://$pods.acme.svc:9091\"},{\"name\":\"AGENITY_PODS_TOKEN_FILE\",\"value\":\"/var/run/agenity/pods/token\"},{\"name\":\"AGENITY_LINE_URL\",\"value\":\"ws://$name.acme.svc:9090/line\"}]"
# listens <render>: where the agents' tools listen, and the address the agents get.
listens() { pick "$1" StatefulSet "$name" '[.spec.template.spec.containers[0].env[] | select(.name == "CHEPHERD_MCP_LISTEN" or .name == "AGENITY_LINE_URL") | .value]'; }
is "where it listens to the agents" "$(listens "$with")" "[\"0.0.0.0:9090\",\"ws://$name.acme.svc:9090/line\"]"
out="$(on --set service.mcpPort=9191)" || fail "the chart does not render with another port"
is "where it listens with another port" "$(listens "$out")" "[\"0.0.0.0:9191\",\"ws://$name.acme.svc:9191/line\"]"
is "its token" "$(pick "$with" StatefulSet "$name" '.spec.template.spec.volumes[] | select(.name == "pods-token")')" \
  '{"name":"pods-token","projected":{"sources":[{"serviceAccountToken":{"path":"token","audience":"agenity-pods","expirationSeconds":600}}]}}'
is "the containers that hold the token" "$(yq -N -o json -I 0 '.' <<<"$with" | jq -c '.spec.template.spec | select(.) | ((.initContainers // []) + .containers)[] | .name as $box | (.volumeMounts // [])[] | select(.name == "pods-token") | [$box, .mountPath, .readOnly]')" \
  "[\"$(pick "$with" StatefulSet "$name" '.spec.template.spec.containers[0].name' | tr -d '"')\",\"/var/run/agenity/pods\",true]"

echo "[agent-pods] Case 7: what stops the render"
# refused <part of the message> <helm arguments...>
refused() {
  local want="$1" said
  shift
  if said="$(on "$@" 2>&1)"; then fail "it renders with $*"; fi
  grep -qF "$want" <<<"$said" || fail "with $* it stops for another reason: $said"
}
refused "agentPods.image.tag is \"\"" --set agentPods.image.tag=
refused "agentPods.image.tag is \"latest\"" --set agentPods.image.tag=latest
refused "agentPods.most.cpus is 0" --set agentPods.most.cpus=0
refused "agentPods.most.cpus is 3" --set agentPods.most.cpus=3
refused "agentPods.most.memoryMiB is 0" --set agentPods.most.memoryMiB=0
refused "agentPods.most.pods is 0" --set agentPods.most.pods=0
refused "agentPods.most.disk" --set agentPods.most.disk=
refused "pod" --set agentPods.most.pod=1
refused "agentPods" --set-string "agentPods.name=Agenity Pods"
refused "agentPods.enabled needs networkPolicy.enabled" --set networkPolicy.enabled=false
if said="$("$helm" template agenity "$chart_dir" --namespace acme --set oidcGate.allowedGroups[0]=acme --set sovereignFqdn=acme.example.com \
  --set agentPods.enabled=true --set agentPods.image.tag=v0.18.1 2>&1)"; then fail "it renders on a cluster without Cilium"; fi
grep -qF "a cluster with Cilium" <<<"$said" || fail "without Cilium it stops for another reason: $said"

echo "[agent-pods] Case 8: the hosts the workspace may call for these agents"
# names <render>: the hosts of the workspace's egress rule.
names() { pick "$1" CiliumNetworkPolicy "$name-external-egress" '[.spec.egress[] | select(has("toFQDNs")) | .toFQDNs[] | (.matchName // .matchPattern)]' | yq -p json '.[]' | sort; }
more="$(comm -13 <(names "$without") <(names "$with") | tr '\n' ' ')"
is "the hosts it gets" "$more" "gitea.example.com "
is "the hosts it loses" "$(comm -23 <(names "$without") <(names "$with"))" ""
out="$(on --set oidcGate.enabled=false --set oidcGate.issuerHost= --set sovereignFqdn=)" || fail "the chart does not render without a domain"
if grep "gitea" <<<"$(names "$out")"; then fail "a Git server without a domain"; fi
# The Git server lies behind the platform's own gateway, which has no name.
out="$(on --set openovaMCP.enabled=false)" || fail "the chart does not render without the tool server"
is "the gateway without the tool server" "$(pick "$out" CiliumNetworkPolicy "$name-external-egress" '[.spec.egress[] | select(has("toEntities")) | .toEntities[]]')" '["ingress","host","remote-node"]'
out="$(render --set openovaMCP.enabled=false)" || fail "the chart does not render without the tool server"
is "the gateway without either" "$(pick "$out" CiliumNetworkPolicy "$name-external-egress" '[.spec.egress[] | select(has("toEntities"))]')" '[]'

echo "[agent-pods] Case 9: the platform's rules, on a cluster"
# helm reads a cluster only in an install, so the question is put to the helper
# itself, in a copy of the chart: one answer for each state of a cluster.
copy="$(mktemp -d)"
trap 'rm -rf "$copy"' EXIT
cp -r "$chart_dir" "$copy/chart"
cat > "$copy/chart/templates/zz-asked.yaml" <<'EOF'
apiVersion: v1
kind: ConfigMap
metadata:
  name: asked
data:
  {{- range $state, $has := .Values.asked }}
  {{ $state }}: {{ include "agenity.agentPodsUnheld" $has | quote }}
  {{- end }}
EOF
# The platform's own rule is one of them: its words and the helper's have to fit.
# Its one dependency lies beside it in the repository; the copy holds it unpacked.
platform="$chart_dir/../../../platform"
cp -r "$platform/kyverno-policies/chart" "$copy/policies"
rm -rf "$copy/policies/charts"
mkdir "$copy/policies/charts"
cp -r "$platform/kube-access-lib/chart" "$copy/policies/charts/kube-access-lib"
"$helm" template policies "$copy/policies" --show-only templates/agent-pod-admission.yaml |
  yq -o json 'select(.kind == "ValidatingAdmissionPolicy")' > "$copy/platform.json"
is "the platform's rule" "$(jq -r .metadata.name "$copy/platform.json")" agent-pods
jq -n --slurpfile platform "$copy/platform.json" '
  {spec: {failurePolicy: "Fail", matchConditions: [{expression: "request.userInfo.?username.orValue('"'"''"'"').matches('"'"'^system:serviceaccount:[^:]+:bp-agenity-pods$'"'"')"}]}} as $policy
  | {spec: {policyName: "agent-pods", validationActions: ["Deny"]}} as $binding
  | {account: "bp-agenity-pods", policy: $policy, binding: $binding, fence: {spec: {}}} as $all
  | {asked: {
      all: $all,
      nothing: ($all + {policy: {}, binding: {}, fence: {}}),
      nopolicy: ($all + {policy: {}}),
      ignores: ($all + {policy: ($policy * {spec: {failurePolicy: "Ignore"}})}),
      nobinding: ($all + {binding: {}}),
      foreign: ($all + {binding: ($binding * {spec: {policyName: "another"}})}),
      warns: ($all + {binding: ($binding * {spec: {validationActions: ["Warn", "Audit"]}})}),
      platform: ($all + {policy: $platform[0]}),
      ends: ($all + {policy: ($policy * {spec: {matchConditions: [{expression: "request.userInfo.username.endsWith('"'"':bp-agenity-pods'"'"')"}]}})}),
      another: ($all + {account: "acme-bp-agenity-pods"}),
      tail: ($all + {account: "agenity-pods"}),
      begins: ($all + {account: "bp-agenity"}),
      nofence: ($all + {fence: {}})}}' > "$copy/asked.json"
asked="$("$helm" template agenity "$copy/chart" --namespace acme --set "oidcGate.allowedGroups[0]=acme" -f "$copy/asked.json" --show-only templates/zz-asked.yaml)" ||
  fail "the copy of the chart does not render"
said() { yq ".data.$1" <<<"$asked"; }
is "all there" "$(said all)" ""
is "the platform's own rule" "$(said platform)" ""
is "a rule without a pattern" "$(said ends)" ""
for state in nothing nopolicy ignores nobinding foreign warns; do
  is "$state" "$(said "$state")" "the platform's admission rule agent-pods is not on this cluster, or does not refuse"
done
for state in another tail begins; do
  grep -q "does not name the account" <<<"$(said "$state")" || fail "$state: '$(said "$state")'"
done
is "nofence" "$(said nofence)" "the platform's network rule agent-pod-fence is not in this namespace"
# A name is that of the objects. The account stays the one the platform knows.
out="$(on --set agentPods.name=agenity-pods)" || fail "the chart does not render with a name"
is "the objects of the program" "$(comm -13 <(objects "$without") <(objects "$out") | tr '\n' ' ')" \
  "CiliumNetworkPolicy/agenity-pods CiliumNetworkPolicy/agenity-pods-and-the-workspace Deployment/agenity-pods Role/agenity-pods RoleBinding/agenity-pods Service/agenity-pods ServiceAccount/$account "
is "its account" "$(pick "$out" Deployment agenity-pods '.spec.template.spec.serviceAccountName')" "\"$account\""
is "the address the workspace has" "$(pick "$out" StatefulSet "$name" '.spec.template.spec.containers[0].env[] | select(.name == "AGENITY_PODS_URL") | .value')" '"http://agenity-pods.acme.svc:9091"'

echo "[agent-pods] Case 10: what the cluster keeps for an agent"
# args <render>: the arguments of the program, one a line.
args() { yq -N "select(.kind == \"Deployment\" and .metadata.name == \"$pods\") | .spec.template.spec.containers[0].args[]" <<<"$1"; }
# more <render> <render>: the lines that only the second one has, and that only the first one has.
more() { diff <(printf '%s\n' "$1") <(printf '%s\n' "$2") | grep '^[<>]' | sed 's/  */ /g' || true; }
is "a word of it by itself" "$(args "$with" | grep -- --ask || true)" ""
out="$(on --set agentPods.ask.cpu=250m --set agentPods.ask.memoryMiB=768)" || fail "the chart does not render with agentPods.ask"
is "what changes with it" "$(more "$with" "$out")" "> - --ask-cpu=250m
> - --ask-memory=768"
is "500m is allowed" "$(args "$(on --set agentPods.ask.cpu=500m)" | grep -- --ask)" "--ask-cpu=500m"
refused "agentPods.ask.cpu is 501m" --set agentPods.ask.cpu=501m
refused "agentPods.ask.memoryMiB is 8193" --set agentPods.ask.memoryMiB=8193
refused "ask" --set-string agentPods.ask.cpu=1
refused "ask" --set agentPods.ask.memory=1Gi

echo "[agent-pods] Case 11: a claim for the sign-in of each Claude account"
is "with the switch off by name" "$(on --set agentPods.signIns.enabled=false)" "$with"
is "without agents in Pods" "$(render --set agentPods.signIns.enabled=true)" "$without"
claims="$(on --set agentPods.signIns.enabled=true)" || fail "the chart does not render with agentPods.signIns"
is "the objects" "$(objects "$claims")" "$(objects "$with")"
is "the rules of every Role" "$(yq -N -o json -I 0 'select(.kind == "Role" or .kind == "ClusterRole") | .rules' <<<"$claims")" \
  '[{"apiGroups":[""],"resources":["pods"],"verbs":["create","get","list","watch","delete"]},{"apiGroups":[""],"resources":["persistentvolumeclaims"],"verbs":["create","get","list"]}]'
is "the arguments that are new" "$(comm -13 <(args "$with" | sort) <(args "$claims" | sort) | tr '\n' ' ')" "--account-claims --account-class=gp3 --account-size=1Gi "
is "the arguments that are gone" "$(comm -23 <(args "$with" | sort) <(args "$claims" | sort))" ""
# env <render>: the variables of the workspace.
env_of() { pick "$1" StatefulSet "$name" '.spec.template.spec.containers[0].env[]'; }
is "the variables that are new" "$(comm -13 <(env_of "$with" | sort) <(env_of "$claims" | sort))" '{"name":"AGENITY_PODS_SIGN_INS","value":"account"}'
is "how many lines change in all, and none goes" "$(more "$with" "$claims" | grep -v '^> #' | cut -c1 | sort | uniq -c | tr -s ' ')" " 8 >"
out="$(on --set agentPods.signIns.enabled=true --set agentPods.signIns.storageClass= --set agentPods.signIns.size=2Gi)" || fail "the chart does not render with the cluster's own class"
is "the cluster's own class, and another size" "$(args "$out" | grep -- --account | tr '\n' ' ')" "--account-claims --account-size=2Gi "
refused "size" --set agentPods.signIns.enabled=true --set agentPods.signIns.size=
refused "signIns" --set agentPods.signIns.enable=true

echo "[agent-pods] PASS"
