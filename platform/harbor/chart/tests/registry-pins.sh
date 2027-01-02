#!/usr/bin/env bash
# bp-harbor: the two local pins of the registry's name (ADR-0048).
#
# In an installation with a registry per region every client must reach the
# registry of its own region. The Pods resolve with the cluster's DNS
# (templates/registry-name-pin.yaml), the nodes with their own resolvers
# (templates/registry-node-pin-daemonset.yaml).
#
# Cases:
#   1. Without crossRegion.regionLocal neither pin renders.
#   2. With it both render, both name the gateway's Service, and neither reads
#      or writes a ClusterIP.
#   3. The node's pin has no more rights than it needs: `watch` on one Service,
#      no privilege, one file of the node.
#   4. The line the node's pin writes ends with the marker of the cutover's
#      DaemonSet registry-pivot: each replaces the other's line, never adds one.
#   5. The node's pin has both probes: Ready means that the node has its line.
#   7. In a region added later (crossRegion.fill) neither renders until the
#      registry is filled; then both do, as in every other region.
#   6. With the switch and without the registry's name the render fails.
set -euo pipefail

chart="$(cd "$(dirname "$0")/.." && pwd)"
root="$(cd "$chart/../../.." && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

fail() { echo "FAIL: $*" >&2; exit 1; }
expect() { # expect <what> <want> <got>
  [ "$2" = "$3" ] || fail "$1: want '$2', got '$3'"
}

if [ ! -d "$chart/charts" ]; then
  helm dependency build "$chart" >/dev/null
fi

host=registry.sov.example
helm template harbor "$chart" -n harbor --set gateway.host="$host" > "$tmp/off.yaml"
helm template harbor "$chart" -n harbor --set gateway.host="$host" \
  --set crossRegion.regionLocal=true > "$tmp/on.yaml"

echo "Case 1: no pin without the switch"
if grep -n -e 'node-registry-pin' -e 'coredns-custom' "$tmp/off.yaml"; then
  fail "a pin renders without crossRegion.regionLocal"
fi

echo "Case 2: both pins follow the gateway's Service, never a ClusterIP"
yq 'select(.kind == "ConfigMap" and .metadata.name == "coredns-custom")' "$tmp/on.yaml" > "$tmp/dns.yaml"
expect "namespace of the DNS pin" kube-system "$(yq '.metadata.namespace' "$tmp/dns.yaml")"
expect "keys of the DNS pin" cutover-registry-pin.server "$(yq '.data | keys | .[]' "$tmp/dns.yaml")"
yq '.data["cutover-registry-pin.server"]' "$tmp/dns.yaml" > "$tmp/block"
grep -qF "$host:53 {" "$tmp/block" || fail "the server block does not name the registry"
grep -qF "rewrite name exact $host cilium-gateway-cilium-gateway.kube-system.gateway.internal" "$tmp/block" \
  || fail "the DNS pin does not follow the gateway's Service"
grep -qF 'k8s_external gateway.internal' "$tmp/block" \
  || fail "the DNS pin does not answer from the Service's load balancer addresses"
if grep -nE '[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+|svc\.cluster\.local' "$tmp/block"; then
  fail "the DNS pin carries a fixed address or the name that answers the ClusterIP"
fi

yq 'select(.kind == "DaemonSet" and .metadata.name == "harbor-node-registry-pin")' "$tmp/on.yaml" > "$tmp/ds.yaml"
expect "arguments of the node pin" \
  "node-registry-pin --host=$host --service=kube-system/cilium-gateway-cilium-gateway --hosts-file=/host/etc/hosts --health-address=:8080" \
  "$(yq '.spec.template.spec.containers[0].args | join(" ")' "$tmp/ds.yaml")"
expect "the node pin runs on every node" Exists \
  "$(yq '.spec.template.spec.tolerations[] | select(has("key") | not) | .operator' "$tmp/ds.yaml")"

echo "Case 3: the node pin's rights"
yq 'select(.kind == "Role" and .metadata.name == "harbor-node-registry-pin")' "$tmp/on.yaml" > "$tmp/role.yaml"
expect "the Role's namespace" kube-system "$(yq '.metadata.namespace' "$tmp/role.yaml")"
expect "the Role's rules" '[{"apiGroups":[""],"resources":["services"],"resourceNames":["cilium-gateway-cilium-gateway"],"verbs":["watch"]}]' \
  "$(yq -o=json -I=0 '.rules' "$tmp/role.yaml")"
expect "privilege" "false" "$(yq '.spec.template.spec.containers[0].securityContext.privileged // false' "$tmp/ds.yaml")"
expect "capabilities dropped" ALL "$(yq '.spec.template.spec.containers[0].securityContext.capabilities.drop | join(",")' "$tmp/ds.yaml")"
expect "host network" "false" "$(yq '.spec.template.spec.hostNetwork // false' "$tmp/ds.yaml")"
expect "the node's files" '[{"path":"/etc/hosts","type":"File"}]' \
  "$(yq -o=json -I=0 '[.spec.template.spec.volumes[].hostPath]' "$tmp/ds.yaml")"

echo "Case 4: one marker for both writers of the node's line"
program="$(sed -n 's/^const marker = "\(.*\)"$/\1/p' "$root/core/cmd/sovereign-ops/internal/nodehosts/nodehosts.go")"
pivot="$(sed -n 's/^ *pin_marker="\(.*\)"$/\1/p' "$root/platform/self-sovereign-cutover/chart/templates/04-registry-pivot-daemonset.yaml")"
[ -n "$program" ] || fail "no marker found in nodehosts.go"
expect "the marker" "$pivot" "$program"

echo "Case 5: the node pin's probes"
container="$(yq -o=json -I=0 '.spec.template.spec.containers[0]' "$tmp/ds.yaml")"
expect "the port" '[{"name":"health","containerPort":8080}]' "$(jq -c '.ports' <<<"$container")"
expect "liveness" '{"path":"/livez","port":"health"}' "$(jq -c '.livenessProbe.httpGet' <<<"$container")"
expect "readiness" '{"path":"/readyz","port":"health"}' "$(jq -c '.readinessProbe.httpGet' <<<"$container")"

echo "Case 6: the switch needs the registry's name"
if helm template harbor "$chart" -n harbor --set gateway.host= \
  --set crossRegion.regionLocal=true > /dev/null 2> "$tmp/err"; then
  fail "the chart renders a pin without a name"
fi
grep -qF 'gateway.host is required with crossRegion.regionLocal' "$tmp/err" \
  || { cat "$tmp/err" >&2; fail "the render fails for another reason"; }

echo "Case 7: an added region is led to its registry once that is filled"
added=(--set gateway.host="$host" --set crossRegion.regionLocal=true --set crossRegion.fill=true)
helm template harbor "$chart" -n harbor "${added[@]}" > "$tmp/fill.yaml"
if grep -n -e 'node-registry-pin' -e 'coredns-custom' "$tmp/fill.yaml"; then
  fail "a pin leads to a registry that is not filled"
fi
# The text release-sync writes into the ConfigMap registry-filled, read by slot 19.
mark="$(sed -n 's/^\tfilledValues = \(".*"\)$/\1/p' "$root/core/cmd/sovereign-ops/internal/releasesync/fill.go" | tr -d '\t')"
[ -n "$mark" ] || mark="$(sed -n 's/^\tfilledValues *= *\(".*"\)$/\1/p' "$root/core/cmd/sovereign-ops/internal/releasesync/fill.go")"
[ -n "$mark" ] || fail "no mark found in fill.go"
jq -r . <<<"$mark" > "$tmp/mark.yaml"
helm template harbor "$chart" -n harbor -f "$tmp/mark.yaml" "${added[@]}" > "$tmp/filled.yaml"
pins() { yq 'select((.kind == "ConfigMap" and .metadata.name == "coredns-custom") or .metadata.name == "harbor-node-registry-pin")' "$1"; }
[ -n "$(pins "$tmp/filled.yaml")" ] || fail "no pin renders after the mark"
expect "the pins after the mark" "$(pins "$tmp/on.yaml")" "$(pins "$tmp/filled.yaml")"

echo "PASS: registry-pins"
