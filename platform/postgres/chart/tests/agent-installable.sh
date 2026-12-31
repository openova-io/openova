#!/usr/bin/env bash
# bp-postgres carries `agentInstallable: true`: an AI agent that is limited to one
# project may install it beside the Applications of others. This proves that the
# chart still calls every object after its Application, in the shapes in which
# catalyst-api installs it: the server is called after the Application
# (instance.name), and with a placement in two regions the parameters carry the
# mode and the primary region. See scripts/check-agent-installable.sh.
#
# Usage: bash tests/agent-installable.sh [CHART_DIR]
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "${BASH_SOURCE[0]}")/..}" && pwd)"
check="$CHART_DIR/../../../scripts/check-agent-installable.sh"

bash "$check" "$CHART_DIR" --set instance.name=zzagent
bash "$check" "$CHART_DIR" --set instance.name=zzagent --set topology.instances=3
bash "$check" "$CHART_DIR" --set instance.name=zzagent --set topology.mode=active-hot-standby --set topology.primary.region=r1

# The check itself: each thing it forbids is refused, for the reason it gives.
broken="$(mktemp -d)"
trap 'rm -rf "$broken"' EXIT
cp -r "$CHART_DIR" "$broken/chart"
cp "$CHART_DIR/../blueprint.yaml" "$broken/blueprint.yaml"
refuses() {
  printf '%s\n' "$2" >"$broken/chart/templates/zz-broken.yaml"
  if out="$(bash "$check" "$broken/chart" --set instance.name=zzagent 2>&1)"; then
    echo "FAIL: the check passes a chart with $1"
    exit 1
  fi
  case "$out" in *"$3"*) ;; *) echo "FAIL: $1 is refused for another reason: $out"; exit 1 ;; esac
}
refuses "a fixed name" "$(printf 'apiVersion: v1\nkind: Secret\nmetadata: {name: shared-login}')" "Secret <the release>/shared-login: the name is not"
refuses "the Organization's namespace" "$(printf 'apiVersion: v1\nkind: Namespace\nmetadata: {name: zzagent-x}')" "v1/Namespace is not a kind"
refuses "a cluster-wide role" "$(printf 'apiVersion: rbac.authorization.k8s.io/v1\nkind: ClusterRole\nmetadata: {name: zzagent-x}')" "ClusterRole is not a kind"
refuses "an object elsewhere" "$(printf 'apiVersion: v1\nkind: ConfigMap\nmetadata: {name: zzagent-x, namespace: other}')" "in another namespace"
refuses "a Secret copied out" "$(printf 'apiVersion: v1\nkind: Secret\nmetadata: {name: zzagent-x, annotations: {reflector.v1.k8s.emberstack.com/reflection-auto-namespaces: other}}')" "is copied into other namespaces (other)"
refuses "a Secret that may be copied out" "$(printf 'apiVersion: v1\nkind: Secret\nmetadata: {name: zzagent-x, annotations: {reflector.v1.k8s.emberstack.com/reflection-allowed-namespaces: other}}')" "is copied into other namespaces (other)"
refuses "a RoleBinding to a cluster-wide role" "$(printf 'apiVersion: rbac.authorization.k8s.io/v1\nkind: RoleBinding\nmetadata: {name: zzagent-x}\nroleRef: {kind: ClusterRole, name: admin}\nsubjects: []')" "binds ClusterRole admin"
refuses "a RoleBinding of an account elsewhere" "$(printf 'apiVersion: rbac.authorization.k8s.io/v1\nkind: RoleBinding\nmetadata: {name: zzagent-x}\nroleRef: {kind: Role, name: zzagent-x}\nsubjects: [{kind: ServiceAccount, name: robot, namespace: other}]')" "binds other/robot"
refuses "a Secret written by an ExternalSecret" "$(printf 'apiVersion: external-secrets.io/v1\nkind: ExternalSecret\nmetadata: {name: zzagent-x}\nspec: {target: {name: shared-login}}')" "writes Secret shared-login"
refuses "a Secret written by a Certificate" "$(printf 'apiVersion: cert-manager.io/v1\nkind: Certificate\nmetadata: {name: zzagent-x}\nspec: {secretName: shared-tls}')" "writes Secret shared-tls"
refuses "a route at a fixed address" "$(printf 'apiVersion: gateway.networking.k8s.io/v1\nkind: HTTPRoute\nmetadata: {name: zzagent-x}\nspec: {hostnames: [mail.example.test]}')" "answers at mail.example.test"
refuses "a route at every address" "$(printf 'apiVersion: gateway.networking.k8s.io/v1\nkind: HTTPRoute\nmetadata: {name: zzagent-x}\nspec: {rules: []}')" "answers at every address"
refuses "an Ingress at a fixed address" "$(printf 'apiVersion: networking.k8s.io/v1\nkind: Ingress\nmetadata: {name: zzagent-x}\nspec: {rules: [{host: zzagent.example.test}, {host: mail.example.test}]}')" "answers at mail.example.test"
refuses "an Ingress at every address" "$(printf 'apiVersion: networking.k8s.io/v1\nkind: Ingress\nmetadata: {name: zzagent-x}\nspec: {rules: [{http: {paths: []}}]}')" "answers at every address"
refuses "a Service on a port of every node" "$(printf 'apiVersion: v1\nkind: Service\nmetadata: {name: zzagent-x}\nspec: {type: NodePort, ports: [{port: 80}]}')" "is reached past the gateway"
refuses "a Service with an address of its own" "$(printf 'apiVersion: v1\nkind: Service\nmetadata: {name: zzagent-x}\nspec: {type: LoadBalancer, ports: [{port: 80}]}')" "is reached past the gateway"
refuses "a Service at an address of the network" "$(printf 'apiVersion: v1\nkind: Service\nmetadata: {name: zzagent-x}\nspec: {externalIPs: [192.0.2.10], ports: [{port: 80}]}')" "is reached past the gateway"
refuses "a Pod on a port of its host" "$(printf 'apiVersion: apps/v1\nkind: Deployment\nmetadata: {name: zzagent-x}\nspec: {template: {spec: {containers: [{name: x, ports: [{containerPort: 80, hostPort: 80}]}]}}}')" "reaches the host"
refuses "a Pod on the host's network" "$(printf 'apiVersion: apps/v1\nkind: Deployment\nmetadata: {name: zzagent-x}\nspec: {template: {spec: {hostNetwork: true, containers: []}}}')" "reaches the host"

# A yq that reads one object and then breaks off proves nothing.
rm "$broken/chart/templates/zz-broken.yaml"
mkdir "$broken/bin"
yq="$(command -v yq)"
printf '#!/bin/sh\ncase "$*" in *out.yaml) ;; *) exec "%s" "$@" ;; esac\n"%s" "$@" >"%s/facts"\nsed -n 1p "%s/facts"\necho "yq broke off" >&2\nexit 1\n' "$yq" "$yq" "$broken" "$broken" >"$broken/bin/yq"
chmod +x "$broken/bin/yq"
if out="$(PATH="$broken/bin:$PATH" bash "$check" "$broken/chart" --set instance.name=zzagent 2>&1)"; then
  echo "FAIL: the check passes on objects that yq did not read"
  exit 1
fi
case "$out" in *"cannot be read: yq broke off"*) ;; *) echo "FAIL: a yq that breaks off is refused for another reason: $out"; exit 1 ;; esac
echo "PASS: bp-postgres agent-installable"
