#!/usr/bin/env bash
# scripts/check-agent-installable.sh <chart folder> [helm arguments]
#
# The proof behind `spec.agentInstallable: true` of a Blueprint (docs/RUNBOOKS.md
# 3.4): an AI agent that is limited to one project may install it beside the
# Applications of other projects, in the one namespace of its Organization.
# Helm gives a release every live object of the name it renders, whoever made
# it, and removes it with the release. So the chart is rendered as an
# Application called "zzagent" in Organization "zzorg", once in each topology
# its Blueprint supports and in each region of it, and every object must be
#
#   - of a kind of the list below: namespaced, and no Namespace, no
#     cluster-wide role, no resource definition and no webhook. A kind that is
#     not on the list is refused, also a harmless one: add it with its scope.
#   - in the release's own namespace;
#   - called after the Application: "zzagent", or "zzagent-" and more. A
#     release is called so too (zzagent-rtz-a), so a name made of either is
#     free for this Application alone. The same holds for the Secret that an
#     ExternalSecret or a Certificate writes.
#   - without a hand in another namespace or in the cluster's roles: no Secret
#     that reflector copies out, no RoleBinding to a ClusterRole, no account of
#     another namespace in a RoleBinding;
#   - without a Pod that uses the network, a port, the processes or the files of
#     its host;
#   - without a Service that is reached past the gateway: no NodePort, no
#     LoadBalancer, no external address;
#   - without an address that is not the Application's own. A route that names no
#     host takes every host of its gateway.
#
# A chart renders the rest of its objects only where their APIs exist, so every
# API the templates ask for is declared. The arguments after the folder are
# given to helm in each render: what catalyst-api itself sets for an install.
#
# Each marked Blueprint has a chart test that runs this script
# (chart/tests/agent-installable.sh), so a later change of the chart is checked
# before it merges; TestInstallableBlueprints of catalyst-api refuses a mark
# without one.
#
# Exit 0: every render holds only such objects. 1: one does not, or a render
# failed or was empty.
set -euo pipefail

chart="${1:?usage: check-agent-installable.sh <chart folder> [helm arguments]}"
shift
chart="$(cd "$chart" && pwd)"
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
blueprint="$chart/../blueprint.yaml"
app=zzagent
org=zzorg

kinds=" v1/ConfigMap v1/Secret v1/Service v1/ServiceAccount v1/PersistentVolumeClaim
apps/v1/Deployment apps/v1/StatefulSet batch/v1/Job batch/v1/CronJob
rbac.authorization.k8s.io/v1/Role rbac.authorization.k8s.io/v1/RoleBinding
networking.k8s.io/v1/NetworkPolicy cilium.io/v2/CiliumNetworkPolicy
networking.k8s.io/v1/Ingress gateway.networking.k8s.io/v1/HTTPRoute
policy/v1/PodDisruptionBudget autoscaling/v2/HorizontalPodAutoscaler
external-secrets.io/v1/ExternalSecret external-secrets.io/v1alpha1/PushSecret
cert-manager.io/v1/Certificate
postgresql.cnpg.io/v1/Cluster postgresql.cnpg.io/v1/Database postgresql.cnpg.io/v1/ScheduledBackup barmancloud.cnpg.io/v1/ObjectStore
monitoring.coreos.com/v1/ServiceMonitor monitoring.coreos.com/v1/PodMonitor monitoring.coreos.com/v1/PrometheusRule "
kinds="${kinds//$'\n'/ }"

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

if grep -q '^dependencies:' "$chart/Chart.yaml"; then
  if [ ! -d "$chart/charts" ]; then
    bash "$here/helm-dep.sh" build "$chart" >"$work/dependencies" 2>&1 || { cat "$work/dependencies"; echo "FAIL: the dependencies of $chart cannot be built"; exit 1; }
  fi
fi

apis=()
while read -r api; do apis+=(--api-versions "$api"); done < <(
  grep -rhoE 'APIVersions\.Has "[^"]+"' "$chart/templates" "$chart/charts" 2>/dev/null | cut -d'"' -f2 | sort -u)

failed=0
objects=0
say() { echo "FAIL [$shape] $*"; failed=1; }
own() { case "$1" in "$app" | "$app"-*) return 0 ;; esac; return 1; }

# The facts of one object, a line of eleven fields: see judge.
facts='select(.kind != null) | [
  .apiVersion, .kind, (.metadata.namespace // ""), .metadata.name,
  (select(.kind == "ExternalSecret") | .spec.target.name) // (select(.kind == "Certificate") | .spec.secretName) // "",
  (.metadata.annotations["reflector.v1.k8s.emberstack.com/reflection-auto-namespaces"] // .metadata.annotations["reflector.v1.k8s.emberstack.com/reflection-allowed-namespaces"] // ""),
  (select(.kind == "RoleBinding" and .roleRef.kind != "Role") | .roleRef.kind + " " + .roleRef.name) // (select(.kind == "RoleBinding") | [.subjects[] | select((.namespace // "'"$org"'") != "'"$org"'") | .namespace + "/" + .name] | join(" ")) // "",
  ([.. | select(tag == "!!map") | select(.hostNetwork == true or .hostPID == true or .hostIPC == true or has("hostPath") or .privileged == true or (.hostPort // 0) != 0)] | length > 0),
  ([.. | select(tag == "!!map") | select(.type == "NodePort" or .type == "LoadBalancer" or (.nodePort // 0) != 0 or has("externalIPs"))] | length > 0),
  (((.kind == "HTTPRoute") and (((.spec.hostnames // []) | length) == 0)) or ((.kind == "Ingress") and (([(.spec.rules // [{}])[] | select(has("host") | not)] | length) > 0))),
  ([(.spec.hostnames // [])[], ((.spec.rules // [])[] | select(tag == "!!map" and has("host")) | .host)] | map(select(test("^'"$app"'\\.") | not)) | join(" "))
] | join("|")'

# judge <manifest>: every object of one render. The whole answer of yq is read
# before the first object is judged: one that breaks off has said nothing.
judge() {
  local api kind ns name writes reflects binds host exposed everywhere address line
  if ! yq -r "$facts" "$1" >"$work/facts" 2>"$work/err"; then
    say "the objects of the render cannot be read: $(tail -n 3 "$work/err")"
    return
  fi
  while IFS='|' read -r api kind ns name writes reflects binds host exposed everywhere address; do
    [ -n "$kind" ] || continue
    objects=$((objects + 1))
    line="$kind ${ns:-<the release>}/$name"
    case "$kinds" in *" $api/$kind "*) ;; *) say "$line: $api/$kind is not a kind an agent's release may hold" ;; esac
    [ -z "$ns" ] || [ "$ns" = "$org" ] || say "$line: in another namespace"
    own "$name" || say "$line: the name is not made of the Application's, so two Applications share it"
    [ -z "$writes" ] || own "$writes" || say "$line: writes Secret $writes, whose name is not made of the Application's"
    [ -z "$reflects" ] || say "$line: is copied into other namespaces ($reflects)"
    [ -z "$binds" ] || say "$line: binds $binds"
    [ "$host" = false ] || say "$line: a Pod of it reaches the host"
    [ "$exposed" = false ] || say "$line: a Service of it is reached past the gateway (NodePort, LoadBalancer or an external address)"
    [ "$everywhere" = false ] || say "$line: names no host, so it answers at every address of its gateway"
    [ -z "$address" ] || say "$line: answers at $address, not the Application's own address"
  done <"$work/facts"
}

# render <topology> <this region> [the other region]
render() {
  shape="$1 in $2"
  {
    echo "openova:"
    echo "  topology: {mode: $1, self: $2, primary: r1, peers: [${3:-}]}"
    echo "  application: {name: $app, namespace: $org}"
    echo "  endpoints: [{name: web, hostname: $app.example.test, port: 443, tls: true, launchDefault: true}]"
  } >"$work/values.yaml"
  if ! helm template "$app-rtz-a" "$chart" --namespace "$org" --include-crds "${apis[@]}" -f "$work/values.yaml" "${extra[@]}" >"$work/out.yaml" 2>"$work/err"; then
    say "the render failed: $(tail -n 3 "$work/err")"
    return
  fi
  objects=0
  judge "$work/out.yaml"
  [ "$objects" -gt 0 ] || say "the render is empty, so it proves nothing"
  echo "[$shape] $objects objects"
}

extra=("$@")
modes="$(yq -r '.spec.topology.supported[]' "$blueprint")"
[ -n "$modes" ] || { echo "FAIL: $blueprint names no supported topology"; exit 1; }
for mode in $modes; do
  if [ "$mode" = singleton ]; then
    render "$mode" r1
  else
    render "$mode" r1 r2
    render "$mode" r2 r1
  fi
done
[ "$failed" = 0 ] || exit 1
echo "PASS: an agent of one project may install $(basename "$(dirname "$chart")")"
