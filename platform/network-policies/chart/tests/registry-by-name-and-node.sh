#!/usr/bin/env bash
# No policy of this chart admits the region's registry by its name alone.
#
# The cluster's DNS pins the registry's name to the addresses of the region's
# own gateway (ADR-0048). Those addresses are cluster nodes, and Cilium never
# matches a node by a DNS name: a pod whose policy names the registry only in
# toFQDNs gets no answer once the pin is on. So each rule set that names the
# registry also admits the entities host and remote-node on 443.
# The same holds for an address: the origin registry of an installation without a
# parent runs on one of its own nodes and is named by its address (Case 4).
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>`.
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }
cd "$CHART_DIR"

FQDN=sovereign.example
REGISTRY="registry.${FQDN}"
# Every namespace that has an allow file: a file added later is read too.
NAMESPACES="$(grep -l 'network-policies.allow"' templates/allow/*.yaml | sed 's#.*/##; s/\.yaml$//' | sort | paste -sd,)"

render() { # OUT [helm argument...]
  local out="$1"; shift
  helm template network-policies . --namespace catalyst-system \
    --set "enforcedNamespaces={${NAMESPACES}}" "$@" > "$out"
}
# One JSON line per policy allow-<namespace> of FILE. Its .spec selects the
# whole namespace, each entry of .specs some of its pods: Cilium adds them up.
policies() { # FILE
  yq eval-all -o=json -I=0 'select(.kind == "CiliumClusterwideNetworkPolicy" and (.metadata.name | test("^allow-")))' "$1"
}

# The policies of FILE that name HOST; with the word "alone", only those that
# admit no node on 443 to the same pods.
named() { # FILE HOST [alone]
  policies "$1" | jq -r --arg host "$2" --arg only "${3:-}" '
    def on443: any((.toPorts // [])[].ports[]?; .port == "443" and (.protocol // "ANY") != "UDP");
    def names: any((.toFQDNs // [])[]; .matchName == $host
      or ((.matchPattern // "") as $p | $p != "" and
          ($host | test("^" + ($p | gsub("\\."; "\\.") | gsub("\\*+"; "[-a-z0-9_.]*")) + "$"))));
    def nodes: on443 and ((.toEntities // []) as $e
      | (($e | index("host")) != null and ($e | index("remote-node")) != null));
    (.spec.egress // []) as $shared
    | .metadata.name as $name
    | (.spec, (.specs // [])[])
    | (.egress // []) as $own
    | select(any($own[]; names))
    | select($only != "alone" or (any(($own + $shared)[]; nodes) | not))
    | $name' | sort -u
}

echo "[registry-by-name-and-node] Case 1: each policy that names the registry admits the gateway's nodes on 443"
render "$TMP/on.yaml" --set "registryHost=${REGISTRY}" --set "sovereignFQDN=${FQDN}"
named "$TMP/on.yaml" "$REGISTRY" > "$TMP/named.txt"
for ns in trivy-system machine-ops; do
  grep -qx "allow-${ns}" "$TMP/named.txt" || fail "no policy of ${ns} names the registry: this test would prove nothing"
done
named "$TMP/on.yaml" "$REGISTRY" alone > "$TMP/alone.txt"
if [ -s "$TMP/alone.txt" ]; then
  fail "admits the registry by its name alone: $(paste -sd' ' "$TMP/alone.txt")"
fi
sed 's/^/  ok  /' "$TMP/named.txt"

echo "[registry-by-name-and-node] Case 2: the two files without the rule are found (negative control)"
yq eval-all 'del(.spec.egress[] | select(.toEntities[] == "remote-node"))' "$TMP/on.yaml" > "$TMP/mutant.yaml"
named "$TMP/mutant.yaml" "$REGISTRY" alone > "$TMP/mutant.txt"
for ns in trivy-system machine-ops; do
  grep -qx "allow-${ns}" "$TMP/mutant.txt" || fail "the check does not see ${ns} without the rule"
done

echo "[registry-by-name-and-node] Case 3: without a registry host the two files admit no node on 443"
render "$TMP/off.yaml" --set registryHost= --set "sovereignFQDN=${FQDN}"
for ns in trivy-system machine-ops; do
  policies "$TMP/off.yaml" | jq -c --arg name "allow-${ns}" 'select(.metadata.name == $name)' > "$TMP/one.json"
  [ -s "$TMP/one.json" ] || fail "no policy of ${ns} without a registry host: this case would prove nothing"
  n="$(jq '[(.spec, (.specs // [])[]) | (.egress // [])[]
      | select(any((.toPorts // [])[].ports[]?; .port == "443")) | (.toEntities // [])[]
      | select(. == "remote-node" or . == "host")] | length' "$TMP/one.json")"
  [ "$n" = 0 ] || fail "${ns} admits nodes on 443 although no registry host is set"
done

# The rules of allow-harbor of FILE that let a pod out to PORT, as one line each: what they name.
harbor_out() { # FILE PORT
  policies "$1" | jq -r --arg port "$2" '
    select(.metadata.name == "allow-harbor") | (.spec, (.specs // [])[]) | (.egress // [])[]
    | select(any((.toPorts // [])[].ports[]?; .port == $port))
    | "cidr=" + ((.toCIDR // []) | join(",")) + " entities=" + ((.toEntities // []) | join(","))
      + " names=" + ([(.toFQDNs // [])[] | .matchName // .matchPattern] | join(",")) + " protocols="
      + ([.toPorts[].ports[] | .port + "/" + .protocol] | join(","))'
}
echo "[registry-by-name-and-node] Case 4: Harbor reaches an origin registry on a node, named by its address, on its port alone"
render "$TMP/address.yaml" --set-string originRegistry=http://192.0.2.7:5005 --set "sovereignFQDN=${FQDN}"
harbor_out "$TMP/address.yaml" 5005 > "$TMP/got.txt"
printf 'cidr=192.0.2.7/32 entities= names= protocols=5005/TCP\ncidr= entities=host,remote-node names= protocols=5005/TCP\n' > "$TMP/want.txt"
diff "$TMP/want.txt" "$TMP/got.txt" || fail "allow-harbor does not admit the address and the nodes on 5005, and nothing else there"
render "$TMP/name.yaml" --set-string originRegistry=https://origin.example.test:5005 --set "sovereignFQDN=${FQDN}"
harbor_out "$TMP/name.yaml" 5005 > "$TMP/got.txt"
printf 'cidr= entities= names=origin.example.test,*.origin.example.test protocols=5005/TCP\n' > "$TMP/want.txt"
diff "$TMP/want.txt" "$TMP/got.txt" || fail "an origin registry with a name must open no port of the nodes"
render "$TMP/none.yaml" --set-string originRegistry=https:// --set "sovereignFQDN=${FQDN}"
[ -z "$(harbor_out "$TMP/none.yaml" 5005)" ] || fail "allow-harbor names port 5005 without an origin registry"

echo "[registry-by-name-and-node] PASS"
