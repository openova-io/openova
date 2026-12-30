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

# The check itself: a name of its own, a namespace, a cluster-wide role and a
# foreign namespace are each refused.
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
refuses "a Pod on the host's network" "$(printf 'apiVersion: apps/v1\nkind: Deployment\nmetadata: {name: zzagent-x}\nspec: {template: {spec: {hostNetwork: true, containers: []}}}')" "reaches the host"
echo "PASS: bp-postgres agent-installable"
