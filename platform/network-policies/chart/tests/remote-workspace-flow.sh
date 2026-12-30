#!/usr/bin/env bash
# bp-network-policies: a Workspace of source Remote gets everything it needs
# (SOV-716).
#
# The provider pod (label pkg.crossplane.io/provider=provider-opentofu) clones
# the module from the Sovereign's own Git server, installs the OpenTofu
# providers from the registry, encrypts the state with OpenBao's key, keeps it
# in the object storage and calls the cloud's API. A place that no rule names is
# a Workspace that waits for a connection until it times out.
#
#   P1  Out: the pod may dial each of those places, by the rules that select it
#       (allow-crossplane-system and the namespace's own specs).
#   P2  In: allow-gitea admits exactly the provider pod of crossplane-system on
#       3000, no other pod of that namespace, also with crossplane-system not
#       enforced (gitea is enforced first).
#   P3  No other pod of crossplane-system may dial the Git server.
#
# The Git server's namespace and port come from the login the kit gives the
# provider (clusters/_template/infrastructure/base/provider-pack-reader.yaml).
#
# Usage: bash tests/remote-workspace-flow.sh [CHART_DIR]
# Needs: bash, helm, jq, yq v4. No cluster.
export KUBECONFIG=/dev/null
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
REPO="$(cd "$CHART_DIR/../../.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fails=0
fail() { printf 'FAIL: %s\n' "$*"; fails=$((fails + 1)); }
pass() { printf 'ok   %s\n' "$*"; }

render() { # OUT NAMESPACES
  helm template np "$CHART_DIR" --skip-tests --set enabled=true --set "enforcedNamespaces={$2}" \
    --set sovereignFQDN=sovereign.example --set-string objectStorageEndpoint=https://s3.example.test:9443 \
    --set 'cloudApiNames={api.cloud.example}' \
    | yq ea -o=json -I=0 'select(.kind == "CiliumClusterwideNetworkPolicy")' > "$1"
}
render "$TMP/both.json" "gitea,crossplane-system"
render "$TMP/gitea.json" "gitea"

# The Git server's address: from the kit once it is written there, and the
# address every other reader in the cluster uses until then.
login="$REPO/clusters/_template/infrastructure/base/provider-pack-reader.yaml"
host=gitea-http.gitea.svc.cluster.local:3000
if [ -f "$login" ]; then
  host="$(yq -N 'select(.kind == "ExternalSecret") | .spec.target.template.data[".git-credentials"]' "$login" | sed 's/.*@//')"
fi
git_ns="$(printf '%s' "$host" | cut -d. -f2)"
git_port="${host##*:}"

# The egress rules of the pod of crossplane-system with LABELS (a JSON object).
egress() { # FILE LABELS
  jq -c --argjson pod "$2" '
    select(.metadata.name == "allow-crossplane-system")
    | (.spec, (.specs // [])[]) | select(. != null)
    | select((.endpointSelector.matchLabels // {}) | to_entries
        | all(.key as $k | .value == ($pod + {"io.kubernetes.pod.namespace": "crossplane-system"})[$k | sub("^k8s:"; "")]))
    | .egress[]?' "$1"
}
# reach NAME PORT JQ-FILTER: one of the pod's rules admits the place on PORT.
reach() {
  if jq -e -s --arg port "$2" "any(.[]; ([.toPorts[]?.ports[]?.port] | index(\$port) != null) and ($3))" "$TMP/provider.json" > /dev/null; then
    pass "P1 the provider pod may dial $1 on $2"
  else
    fail "P1 no rule lets the provider pod dial $1 on $2"
  fi
}
egress "$TMP/both.json" '{"pkg.crossplane.io/provider": "provider-opentofu"}' > "$TMP/provider.json"
[ -s "$TMP/provider.json" ] || fail "P1 no rule selects the provider pod"
ns() { printf 'any(.toEndpoints[]?; .matchLabels["io.kubernetes.pod.namespace"] == "%s")' "$1"; }
name() { printf 'any(.toFQDNs[]?; .matchName == "%s")' "$1"; }
entity() { printf '(.toEntities // []) | index("%s") != null' "$1"; }
reach "the Git server of the modules" "$git_port" "$(ns "$git_ns")"
reach "OpenBao, the key of the state" 8200 "$(ns openbao)"
reach "OpenBao's listener with TLS" 8202 "$(ns openbao)"
reach "the object storage of the state" 9443 "$(name s3.example.test)"
reach "the registry before the cutover" 443 "$(name ghcr.io)"
reach "the blobs of that registry" 443 "$(name pkg-containers.githubusercontent.com)"
reach "the Sovereign's own registry" 443 "$(name registry.sovereign.example)"
reach "the gateway that serves it" 443 "$(entity ingress)"
reach "the gateway's own node" 443 "$(entity host)"
reach "the gateway on another node" 443 "$(entity remote-node)"
reach "the cloud's API that cloudApiNames names" 443 "$(name api.cloud.example)"

want='[{"fromEndpoints":[{"matchLabels":{"io.kubernetes.pod.namespace":"crossplane-system","pkg.crossplane.io/provider":"provider-opentofu"}}],"toPorts":[{"ports":[{"port":"'"$git_port"'","protocol":"TCP"}]}]}]'
for f in both gitea; do
  got="$(jq -c -S -s '[.[] | select(.metadata.name == "allow-gitea") | (.spec, (.specs // [])[]) | select(. != null) | .ingress[]?
    | select(any(.fromEndpoints[]?; .matchLabels["io.kubernetes.pod.namespace"] == "crossplane-system"))]' "$TMP/$f.json")"
  if [ "$got" = "$want" ]; then
    pass "P2 allow-gitea admits exactly the provider pod on $git_port (render $f)"
  else
    fail "P2 allow-gitea admits $got from crossplane-system, want $want (render $f)"
  fi
done

egress "$TMP/both.json" '{"app": "crossplane"}' > "$TMP/other.json"
if [ ! -s "$TMP/other.json" ]; then
  fail "P3 no rule selects the pod of Crossplane: this check would prove nothing"
elif jq -e -s "any(.[]; $(ns "$git_ns"))" "$TMP/other.json" > /dev/null; then
  fail "P3 the pod of Crossplane may dial the Git server"
else
  pass "P3 no other pod of crossplane-system may dial the Git server"
fi

if [ "$fails" -ne 0 ]; then
  printf '%d check(s) failed: a Workspace of source Remote does not get everything it needs\n' "$fails"
  exit 1
fi
printf 'all checks passed\n'
