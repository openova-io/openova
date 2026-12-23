#!/usr/bin/env bash
# bp-valkey-instance: every Service is a ClusterIP without a node port, and no
# pod opens a port of its node.
# Usage: bash chart/tests/no-nodeport.sh [chart dir]
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL $1" >&2; exit 1; }

[ -d "$CHART_DIR/charts" ] || helm dependency build "$CHART_DIR" >/dev/null

check() {
  python3 - "$1" <<'PY'
import sys, yaml
docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if d]
services = [d for d in docs if d["kind"] == "Service"]
if len(services) != 2:
    sys.exit(f"expected two Services, found {len(services)}")
bad = []
for s in services:
    name = s["metadata"]["name"]
    if s["spec"].get("type", "ClusterIP") != "ClusterIP":
        bad.append(f'Service {name} is of type {s["spec"]["type"]}')
    if any(p.get("nodePort") for p in s["spec"]["ports"]):
        bad.append(f"Service {name} asks for a node port")
    if s["spec"].get("externalIPs"):
        bad.append(f"Service {name} has external addresses")
for d in docs:
    pod = d["spec"] if d["kind"] == "Pod" else d.get("spec", {}).get("template", {}).get("spec")
    if not pod:
        continue
    if pod.get("hostNetwork") or any(p.get("hostPort") for c in pod["containers"] for p in c.get("ports", [])):
        bad.append(f'{d["kind"]} {d["metadata"]["name"]} opens a port of its node')
if bad:
    sys.exit("\n".join(bad))
PY
}

for profile in cache durable; do
  helm template vk "$CHART_DIR" --namespace org --set profile=$profile > "$TMP/$profile.yaml"
  check "$TMP/$profile.yaml" || fail "profile $profile"
  echo "PASS profile $profile has two ClusterIP Services and no port of a node"
done

# broken <what> <sed expression> <template>: the check must refuse the change.
broken() {
  rm -rf "$TMP/chart"
  cp -r "$CHART_DIR" "$TMP/chart"
  sed -i "$2" "$TMP/chart/templates/$3"
  cmp -s "$CHART_DIR/templates/$3" "$TMP/chart/templates/$3" && fail "the case '$1' changed nothing"
  helm template vk "$TMP/chart" --namespace org > "$TMP/broken.yaml"
  if check "$TMP/broken.yaml" 2> "$TMP/why"; then fail "not found: $1"; fi
  if grep -q Traceback "$TMP/why"; then fail "the check crashed on: $1: $(tail -1 "$TMP/why")"; fi
  echo "PASS refused: $1 ($(head -1 "$TMP/why"))"
}
broken "a Service that is reached from outside the cluster" 's/type: ClusterIP/type: LoadBalancer/' service.yaml
broken "a port of the node" 's/containerPort: 6379/containerPort: 6379\n              hostPort: 6379/' statefulset.yaml
