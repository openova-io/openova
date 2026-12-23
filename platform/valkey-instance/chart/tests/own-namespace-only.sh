#!/usr/bin/env bash
# bp-valkey-instance: who reaches the server. The check decides for a given
# client pod what the rendered NetworkPolicies decide, instead of comparing text.
# Usage: bash chart/tests/own-namespace-only.sh [chart dir]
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
server = next(d for d in docs if d["kind"] == "StatefulSet")
tester = next(d for d in docs if d["kind"] == "Pod")
home = server["metadata"]["namespace"]
labels = server["spec"]["template"]["metadata"]["labels"]

def selects(selector, have):
    if selector.get("matchExpressions"):
        sys.exit("the check does not read matchExpressions")
    return all(have.get(k) == v for k, v in (selector.get("matchLabels") or {}).items())

policies = [d for d in docs if d["kind"] == "NetworkPolicy"
            and d["metadata"]["namespace"] == home
            and "Ingress" in d["spec"]["policyTypes"]
            and selects(d["spec"]["podSelector"], labels)]
if not policies:
    sys.exit("no NetworkPolicy closes the ingress of the server")

def admitted(namespace, have, port):
    for policy in policies:
        for rule in policy["spec"].get("ingress") or []:
            if rule.get("ports") and port not in [p.get("port") for p in rule["ports"]]:
                continue
            if not rule.get("from"):
                return True
            for peer in rule["from"]:
                if "ipBlock" in peer:
                    return True
                if "namespaceSelector" in peer:
                    ns = {"kubernetes.io/metadata.name": namespace}
                    if not selects(peer["namespaceSelector"], ns):
                        continue
                elif namespace != home:
                    continue
                if selects(peer.get("podSelector", {}), have):
                    return True
    return False

client = tester["metadata"]["labels"]
other = {k: v for k, v in client.items() if not k.endswith("-client")}
bad = []
for what, want, got in [
    ("a client of the own namespace", True, admitted(home, client, 6379)),
    ("a client of another namespace", False, admitted("elsewhere", client, 6379)),
    ("a pod of the own namespace without the client label", False, admitted(home, other, 6379)),
    ("a client on another port", False, admitted(home, client, 16379)),
]:
    if want != got:
        bad.append(f'{what} is {"admitted" if got else "refused"}')
# The server reaches the cluster's DNS on port 53 and nothing else.
dns = {"namespaceSelector": {"matchLabels": {"kubernetes.io/metadata.name": "kube-system"}},
       "podSelector": {"matchLabels": {"k8s-app": "kube-dns"}}}
for policy in policies:
    if "Egress" not in policy["spec"]["policyTypes"]:
        bad.append("the egress of the server is not closed")
    rules = policy["spec"].get("egress") or []
    if any(rule.get("to") != [dns] for rule in rules):
        bad.append("the server reaches more than the cluster's DNS")
    ports = sorted((p["protocol"], p["port"]) for rule in rules for p in rule.get("ports") or [])
    if ports != [("TCP", 53), ("UDP", 53)]:
        bad.append(f"the egress ports are {ports}, not 53 over UDP and TCP")
if bad:
    sys.exit("\n".join(bad))
PY
}

for profile in cache durable; do
  helm template vk "$CHART_DIR" --namespace org --set profile=$profile > "$TMP/$profile.yaml"
  check "$TMP/$profile.yaml" || fail "profile $profile"
  echo "PASS profile $profile admits the labelled pods of its own namespace on 6379 and lets the server reach DNS only"
done

# broken <what> <sed expression>: the check must refuse the change.
broken() {
  rm -rf "$TMP/chart"
  cp -r "$CHART_DIR" "$TMP/chart"
  sed -i "$2" "$TMP/chart/templates/networkpolicy.yaml"
  cmp -s "$CHART_DIR/templates/networkpolicy.yaml" "$TMP/chart/templates/networkpolicy.yaml" && fail "the case '$1' changed nothing"
  helm template vk "$TMP/chart" --namespace org > "$TMP/broken.yaml"
  if check "$TMP/broken.yaml" 2> "$TMP/why"; then fail "not found: $1"; fi
  if grep -q Traceback "$TMP/why"; then fail "the check crashed on: $1: $(tail -1 "$TMP/why")"; fi
  echo "PASS refused: $1 ($(head -1 "$TMP/why"))"
}
broken "every namespace admitted" 's/^        - podSelector:/        - namespaceSelector: {}\n          podSelector:/'
broken "every pod of the namespace admitted" '/^  ingress:/,/^  egress:/{/^            matchLabels:/d; s/^              {{ include .*clientLabel.*/            matchLabels: {}/}'
broken "a policy that does not select the server" 's/^    matchLabels:/    matchLabels:\n      app: other/'
broken "the server reaches every pod of kube-system" '/^          podSelector:/,/k8s-app: kube-dns/d'
broken "the egress left open" '/^    - Egress/d'
