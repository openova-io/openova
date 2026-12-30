#!/usr/bin/env bash
# bp-powerdns — the name server is the last workload to leave a node short of
# room and starts there without a registry.
#
# Asserts on the render:
#   F1. the name server's pod, its database (the CNPG Cluster) and the
#       Deployment form of dnsdist carry system-cluster-critical: the kubelet
#       never evicts such a pod for room and starts it under disk pressure,
#       where it refuses a pod of any lower class;
#   F2. each tolerates the taint node.kubernetes.io/disk-pressure, without
#       which the scheduler keeps it off the node;
#   F3. no container of the name server's pod, start containers included,
#       names an image its main containers do not, and none is pulled when the
#       node holds it; also after an overlay sets another server image. The
#       same holds for every other long-running workload of the chart;
#   F4. each long-running pod that the scheduler places requests as much of the
#       node's disk as its containers may write logs (50Mi each at the kubelet's
#       default rotation of 5 files of 10Mi) and sets no limit on it; the
#       database requests its scratch volume on top;
#   F5. the upstream chart in vendor/charts/ is the one the render uses and is not in
#       the package twice;
#   F6. the pod template of the DaemonSet form of dnsdist is the recorded one:
#       its pod holds the node's port 53, so a new one starts only after the
#       old one has stopped, and with one DNS node no name is answered between.
#
# Usage: tests/full-node-render.sh [chart_dir]
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
FAIL=0
pass() { echo "  ok    $1"; }
fail() { echo "  FAIL  $1"; FAIL=1; }
want() { # what, got, wanted
  if [ "$2" = "$3" ]; then pass "$1"; else fail "$1: got '$2', want '$3'"; fi
}

cd "$CHART_DIR"
if [ ! -d charts ] || [ -z "$(ls -A charts 2>/dev/null)" ]; then
  helm dependency build >/dev/null
fi
render() { helm template powerdns . --namespace powerdns --api-versions postgresql.cnpg.io/v1 "$@"; }
render > "$TMP/r.yaml"
render --set dnsdist.hostPortMode=true > "$TMP/hostport.yaml"
render --set powerdns.image.repository=registry.example/pdns --set powerdns.image.tag=9 > "$TMP/image.yaml"
render --set dnsdist.hostPortMode=true --set dnsdist.edgeNodesOnly=true > "$TMP/edge.yaml"
render --set postgres.cluster.instances=2 > "$TMP/two.yaml"

q() { yq ea -N "$1" "$2"; }
pod() { echo "select(.kind == \"$1\" and .metadata.name == \"$2\") | .spec.template.spec"; }
pg='select(.kind == "Cluster" and .apiVersion == "postgresql.cnpg.io/v1") | .spec'
taint='.[] | select(.key == "node.kubernetes.io/disk-pressure" and .operator == "Exists" and .effect == "NoSchedule") | .key'
key=node.kubernetes.io/disk-pressure

echo "[bp-powerdns] F1: the priority class"
want "F1 the name server's pod" "$(q "$(pod Deployment powerdns) | .priorityClassName" "$TMP/r.yaml")" system-cluster-critical
want "F1 the database" "$(q "$pg | .priorityClassName" "$TMP/r.yaml")" system-cluster-critical
want "F1 the dnsdist Deployment" "$(q "$(pod Deployment dnsdist) | .priorityClassName" "$TMP/r.yaml")" system-cluster-critical
want "F1 the dnsdist DaemonSet" "$(q "$(pod DaemonSet dnsdist) | .priorityClassName" "$TMP/hostport.yaml")" system-node-critical

echo "[bp-powerdns] F2: the toleration"
want "F2 the name server's pod" "$(q "$(pod Deployment powerdns) | .tolerations | $taint" "$TMP/r.yaml")" "$key"
want "F2 the database, one instance" "$(q "$pg | .affinity.tolerations | $taint" "$TMP/r.yaml")" "$key"
want "F2 the database, two instances" "$(q "$pg | .affinity.tolerations | $taint" "$TMP/two.yaml")" "$key"
want "F2 two instances stay spread by node" "$(q "$pg | .affinity.topologyKey" "$TMP/two.yaml")" kubernetes.io/hostname
want "F2 the dnsdist Deployment" "$(q "$(pod Deployment dnsdist) | .tolerations | $taint" "$TMP/r.yaml")" "$key"

echo "[bp-powerdns] F3: no image but the server's own, none pulled when present"
own_images() { # what, pod query, render
  local main all policy
  main="$(q "$2 | .containers[].image" "$3" | sort -u)"
  all="$(q "$2 | (.containers + (.initContainers // []))[] | .image" "$3" | sort -u)"
  policy="$(q "$2 | (.containers + (.initContainers // []))[] | .imagePullPolicy" "$3" | sort -u)"
  if [ -n "$main" ] && [ "$all" = "$main" ]; then pass "F3 $1: $main"; else fail "F3 $1: its containers name '$(tr '\n' ' ' <<<"$all")', the main ones only '$main'"; fi
  want "F3 $1: pull policy" "$policy" IfNotPresent
}
own_images "the name server's pod" "$(pod Deployment powerdns)" "$TMP/r.yaml"
own_images "the name server's pod with another image" "$(pod Deployment powerdns)" "$TMP/image.yaml"
want "F3 the other image is the one set" "$(q "$(pod Deployment powerdns) | .containers[0].image" "$TMP/image.yaml")" registry.example/pdns:9
own_images "the dnsdist Deployment" "$(pod Deployment dnsdist)" "$TMP/r.yaml"
own_images "the dnsdist DaemonSet" "$(pod DaemonSet dnsdist)" "$TMP/hostport.yaml"
want "F3 the database: pull policy" "$(q "$pg | .imagePullPolicy" "$TMP/r.yaml")" IfNotPresent
# A workload added later is judged here too.
want "F3 the long-running workloads of the chart are those judged above" \
  "$(yq e -N 'select(.kind == "Deployment" or .kind == "DaemonSet" or .kind == "StatefulSet" or .kind == "Cluster") | .kind + "/" + .metadata.name' "$TMP/r.yaml" | sort | tr '\n' ' ')" \
  "Cluster/pdns-pg Deployment/dnsdist Deployment/powerdns "

echo "[bp-powerdns] F4: the request for the node's disk"
mib() { case "$1" in *Gi) echo $((${1%Gi} * 1024)) ;; *Mi) echo "${1%Mi}" ;; *) echo 0 ;; esac; }
disk() { # what, least MiB, requests (one a line), limits
  local sum=0 r
  while read -r r; do sum=$((sum + $(mib "$r"))); done <<<"$3"
  if [ "$sum" -ge "$2" ]; then pass "F4 $1 requests ${sum}Mi, at least $2Mi"; else fail "F4 $1 requests ${sum}Mi of the node's disk, want at least $2Mi"; fi
  want "F4 $1: no limit" "$(tr -d '\n' <<<"$4" | sed 's/null//g')" ""
}
for w in "Deployment powerdns r" "Deployment dnsdist r"; do
  read -r kind name file <<<"$w"
  p="$(pod "$kind" "$name")"
  n="$(q "$p | (.containers + (.initContainers // [])) | length" "$TMP/$file.yaml")"
  disk "$kind $name" $((n * 50)) "$(q "$p | .containers[].resources.requests[\"ephemeral-storage\"]" "$TMP/$file.yaml")" \
    "$(q "$p | (.containers + (.initContainers // []))[] | .resources.limits[\"ephemeral-storage\"]" "$TMP/$file.yaml")"
done
disk "the database" 256 "$(q "$pg | .resources.requests[\"ephemeral-storage\"]" "$TMP/r.yaml")" "$(q "$pg | .resources.limits[\"ephemeral-storage\"]" "$TMP/r.yaml")"

echo "[bp-powerdns] F5: the vendored upstream chart"
version="$(yq '.version' vendor/charts/powerdns/Chart.yaml 2>/dev/null || true)"
want "F5 the dependency is the copy in vendor/charts/" "$(yq '.dependencies[] | select(.name == "powerdns") | .repository + " " + .version' Chart.yaml)" "file://vendor/charts/powerdns $version"
helm package . --destination "$TMP" >/dev/null
tar -tzf "$TMP"/bp-powerdns-*.tgz > "$TMP/files"
want "F5 the package holds its deployment template once" "$(grep -E '/powerdns/templates/deployment.yaml$' "$TMP/files" | tr '\n' ' ')" "bp-powerdns/charts/powerdns/templates/deployment.yaml "
if render --set powerdns.powerdns.zoneName=zone.example. >/dev/null 2>"$TMP/err"; then
  fail "F5 a zoneName, which the copy ignores, renders"
elif grep -q 'zoneName is not supported' "$TMP/err"; then
  pass "F5 a zoneName, which the copy ignores, is refused"
else
  fail "F5 a zoneName: $(tail -1 "$TMP/err")"
fi

echo "[bp-powerdns] F6: the DaemonSet form of dnsdist does not roll"
yq '... comments=""' tests/fixtures/dnsdist-daemonset-pod.yaml > "$TMP/recorded.yaml"
same() { # what, render, what to leave out
  q "select(.kind == \"DaemonSet\" and .metadata.name == \"dnsdist\") | .spec.template | del($3) | ... comments=\"\"" "$TMP/$2.yaml" > "$TMP/pod.yaml"
  if [ -s "$TMP/pod.yaml" ] && diff "$TMP/recorded.yaml" "$TMP/pod.yaml"; then
    pass "F6 $1: the recorded pod template"
  else
    fail "F6 $1: the pod template differs from tests/fixtures/dnsdist-daemonset-pod.yaml. Every installation replaces these pods and closes port 53 of each node meanwhile: record the new one there only if the change is worth it"
  fi
}
same "on every node" hostport .spec.nothing
same "on the edge nodes" edge .spec.nodeSelector
want "F6 the edge form's node selector" "$(q "$(pod DaemonSet dnsdist) | .nodeSelector[\"catalyst.openova.io/node-role\"]" "$TMP/edge.yaml")" edge

if [ "$FAIL" -ne 0 ]; then
  echo "FAIL: the name server does not outlast a full node" >&2
  exit 1
fi
echo "PASS: the name server, its front and its database outlast a full node and start without a registry"
