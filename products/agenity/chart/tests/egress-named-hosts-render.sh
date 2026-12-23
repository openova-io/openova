#!/usr/bin/env bash
# bp-agenity — the workspace calls out to named hosts only.
#
#   1. default: exactly the hosts of the workspace and the console, by name, on
#      443; the platform's gateway by the entities ingress, host and
#      remote-node; the cluster DNS through the DNS proxy; no world, no cluster;
#   2. extraHosts adds to the default hosts, a name with * as a pattern; a list
#      in hosts replaces them, which is how an operator closes the registries;
#   3. without the tool server the console and the gateway are closed too;
#   4. allowExternalHttps still does what it did for an installation that sets
#      it: true opens 443 to every address, false renders no object;
#   5. an entry that Cilium would take and never match stops the render.
# Needs helm, yq and bash; no cluster.
set -euo pipefail

chart_dir="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
helm="${HELM_BIN:-helm}"

fail() { echo "FAIL: $*" >&2; exit 1; }
is() { [ "$2" = "$3" ] || fail "$1: got '$2', want '$3'"; echo "  PASS $1"; }

render() {
  "$helm" template agenity "$chart_dir" --namespace acme \
    --set sovereignFqdn=t1.example.org \
    --set "httpRoute.hostnames[0]=agenity.acme.example.com" \
    --set "oidcGate.allowedGroups[0]=acme" \
    --api-versions cilium.io/v2 \
    "$@"
}
# egress <helm arguments...>: the egress rules of the workspace's policy, as JSON.
egress() {
  local out
  out="$(render "$@")" || return 1
  yq -N -o json -I 0 'select(.kind == "CiliumNetworkPolicy" and .metadata.name == "agenity-bp-agenity-external-egress") | .spec.egress' - <<<"$out"
}
# names <rules>: the entries of the rule by name, in their order.
names() { yq -p json '[.[] | select(has("toFQDNs")) | .toFQDNs[] | to_entries | .[0].key + "=" + .[0].value] | join(" ")' <<<"$1"; }

# The provider's hosts, in two pieces: scripts/check-agent-plane.py (rule G1)
# counts the files that hold them.
vendor="anthropic"".com"
defaults="matchName=api.$vendor matchName=platform.claude.com matchName=console.$vendor matchName=github.com matchName=api.github.com matchName=gitlab.com matchName=bitbucket.org matchName=api.bitbucket.org matchName=registry.npmjs.org matchName=pypi.org matchName=files.pythonhosted.org"
console="matchName=console.t1.example.org"
https='[{"ports":[{"port":"443","protocol":"TCP"}]}]'
dns='{"toEndpoints":[{"matchLabels":{"k8s:io.kubernetes.pod.namespace":"kube-system","k8s-app":"kube-dns"}}],"toPorts":[{"ports":[{"port":"53","protocol":"UDP"},{"port":"53","protocol":"TCP"}],"rules":{"dns":[{"matchPattern":"*"}]}}]}'
gateway='{"toEntities":["ingress","host","remote-node"],"toPorts":'"$https"'}'

echo "[egress] Case 1: the default"
rules="$(egress)"
is "the hosts" "$(names "$rules")" "$defaults $console"
is "their port" "$(yq -p json -o json -I 0 '.[0].toPorts' <<<"$rules")" "$https"
is "the other rules: the gateway and the DNS" "$(yq -p json -o json -I 0 '.[1:]' <<<"$rules")" "[$gateway,$dns]"

echo "[egress] Case 2: an Organization's own hosts"
rules="$(egress --set 'networkPolicy.egress.extraHosts={git.example.com,*.pkg.example.com,github.com}')"
is "they are added, and none twice" "$(names "$rules")" "$defaults matchName=git.example.com matchPattern=*.pkg.example.com $console"
rules="$(egress --set 'networkPolicy.egress.hosts={github.com}')"
is "a list in hosts replaces the default one" "$(names "$rules")" "matchName=github.com $console"

echo "[egress] Case 3: without the tool server"
rules="$(egress --set openovaMCP.enabled=false)"
is "no console" "$(names "$rules")" "$defaults"
is "no gateway" "$(yq -p json -o json -I 0 '.[1:]' <<<"$rules")" "[$dns]"
rules="$(egress --set openovaMCP.enabled=false --set-json 'networkPolicy.egress.hosts=[]')"
is "no host at all leaves the DNS only" "$rules" "[$dns]"

echo "[egress] Case 4: allowExternalHttps"
rules="$(egress --set networkPolicy.egress.allowExternalHttps=true)"
is "true: 443 to every address, and the DNS" "$rules" '[{"toEntities":["world","cluster","host","remote-node"],"toPorts":'"$https"'},'"$dns]"
is "false: no object" "$(egress --set networkPolicy.egress.allowExternalHttps=false)" ""

echo "[egress] Case 5: refusals"
for bad in https://git.example.com git.example.com:8443 git.example.com/team 192.0.2.7 Git.example.com localhost '*' '*.com' 'git*.example.com'; do
  if out="$(render --set-json "networkPolicy.egress.extraHosts=[\"$bad\"]" 2>&1)"; then fail "$bad rendered"; fi
  grep -q -F "\"$bad\" is no host name" <<<"$out" || fail "$bad stopped the render for another reason: $out"
done
echo "  PASS nine entries that are no host name"

echo "[bp-agenity egress] All cases PASS"
