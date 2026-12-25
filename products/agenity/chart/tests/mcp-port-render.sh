#!/usr/bin/env bash
# bp-agenity — port 9090 is the daemon's MCP server, the agents' tools, and is
# named for it. It was called `metrics`, so a collector that selects a port by
# that name would have scraped the tool server; the workspace serves no metrics.
#
#   1. the Service and the workspace container name the port `mcp`, the Service
#      reaches the container by that name, and nothing is named `metrics`;
#   2. service.mcpPort moves both numbers;
#   3. service.metricsPort, the earlier name of the key, still moves both.
set -euo pipefail

chart_dir="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
helm="${HELM_BIN:-helm}"

fail() { echo "FAIL: $*" >&2; exit 1; }

render() {
  "$helm" template agenity "$chart_dir" --namespace acme \
    --set sovereignFqdn=acme.example.com \
    --set "httpRoute.hostnames[0]=agenity.acme.example.com" \
    --set "oidcGate.allowedGroups[0]=acme" \
    --api-versions cilium.io/v2 \
    --api-versions external-secrets.io/v1 \
    "$@"
}

# ports: "<Service name>:<port>:<target> <container port name>:<port>" of
# everything beside http, from a render on stdin.
ports() {
  local all svc pod
  all="$(cat)"
  svc="$(yq -N 'select(.kind == "Service" and .metadata.name == "agenity-bp-agenity") | .spec.ports[] | select(.name != "http") | .name + ":" + (.port | tostring) + ":" + (.targetPort | tostring)' - <<<"$all")"
  pod="$(yq -N 'select(.kind == "StatefulSet") | .spec.template.spec.containers[].ports[] | select(.name != "http") | .name + ":" + (.containerPort | tostring)' - <<<"$all")"
  echo "$svc $pod"
}

echo "[mcp-port] Case 1: the port is named mcp, end to end"
r="$(render)"
got="$(ports <<<"$r")"
[ "$got" = "mcp:9090:mcp mcp:9090" ] || fail "want mcp:9090:mcp mcp:9090, got $got"
named="$(yq -N '.. | select(tag == "!!map" and .name == "metrics") | .name' - <<<"$r")"
[ -z "$named" ] || fail "something is still named metrics"
echo "  PASS"

echo "[mcp-port] Case 2: service.mcpPort moves both numbers"
got="$(render --set service.mcpPort=9191 | ports)"
[ "$got" = "mcp:9191:mcp mcp:9191" ] || fail "got $got"
echo "  PASS"

echo "[mcp-port] Case 3: the earlier key service.metricsPort is still read"
got="$(render --set service.metricsPort=9292 | ports)"
[ "$got" = "mcp:9292:mcp mcp:9292" ] || fail "got $got"
echo "  PASS"

echo "[bp-agenity mcp-port] All cases PASS"
