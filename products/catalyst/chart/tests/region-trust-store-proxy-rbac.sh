#!/usr/bin/env bash
# bp-catalyst-platform: catalyst-api may read the secret store through the API
# server's service proxy, and nothing else through it.
#
# The region trust step of catalyst-api (internal/regiontrust) reads the public
# certificate of a region's store with a GET through the service proxy. Without
# a rule the API server refuses the read. Given by a ClusterRole it would be an
# HTTP path to every Service of the Sovereign. So:
#
#   1. no ClusterRole this chart renders names services/proxy (or a wildcard
#      that covers it) for the core API group;
#   2. the only objects that name it are one Role in the store's namespace with
#      the single verb `get` on the one proxied name, bound there to the
#      ServiceAccount of catalyst-api in the release namespace;
#   3. namespace and name are the ones the reader asks for.
#
# Each rule is proven able to fail on a changed copy of the render.
#
# Usage: bash tests/region-trust-store-proxy-rbac.sh [CHART_DIR]
set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
CHART_DIR="$(cd "$CHART_DIR" && pwd)"
REPO_ROOT="${REPO_ROOT:-$(cd "$CHART_DIR/../../.." && pwd)}"
# The chart depends on platform/secrets-lib (SEC-216): build it into charts/ before the first render.
bash "$REPO_ROOT/scripts/helm-dep.sh" build "$CHART_DIR" > /dev/null
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

cd "$CHART_DIR"
helm template rbacgate . --namespace catalyst-system > "$TMP/render.yaml" 2> "$TMP/render.err" || {
  echo "FAIL: helm template errored:"; tail -n 5 "$TMP/render.err"; exit 1
}

# What the reader asks for.
READER="$REPO_ROOT/products/catalyst/bootstrap/api/internal/regiontrust/regiontrust.go"
constant() { sed -n "s/^[[:space:]]*$1[[:space:]]*=[[:space:]]*\"\([^\"]*\)\".*/\1/p" "$READER" | sed -n 1p; }
STORE_NS="$(constant namespace)"
PROXIED="$(constant proxiedService)"
if [ -z "$STORE_NS" ] || [ -z "$PROXIED" ]; then
  echo "FAIL: the namespace or the proxied name of the store cannot be read from regiontrust.go."; exit 1
fi

# The judge: prints one line per broken rule. The render is read as one JSON list.
yq -o=json -I=0 '.' "$TMP/render.yaml" | jq -s '[.[] | select(type == "object")]' > "$TMP/render.json"
cat > "$TMP/judge.jq" <<'JQ'
"catalyst-api-cutover-driver" as $sa
| def names_proxy: any(.rules[]?;
    any(.apiGroups[]?; . == "" or . == "*")
    and any(.resources[]?; IN("services/proxy", "*", "services/*", "*/proxy")));
  {apiGroups: [""], resources: ["services/proxy"], resourceNames: [$proxied], verbs: ["get"]} as $want
| . as $docs
| [.[] | select(.kind == "ClusterRole")] as $cluster
| [.[] | select(.kind == "Role" and names_proxy)] as $roles
| (if any($cluster[]; .metadata.name == $sa) then empty
   else "the render has no ClusterRole \($sa): the test would judge nothing" end),
  ($cluster[] | select(names_proxy)
   | "ClusterRole \(.metadata.name) names services/proxy: an HTTP path to every Service of the Sovereign"),
  (if ($roles | length) == 1 then empty
   else "\($roles | length) Roles name services/proxy, want exactly one: \($roles | map([.metadata.namespace, .metadata.name]))" end),
  ($roles[] | .metadata.namespace as $ns | .metadata.name as $name
   | (if $ns == $store then empty
      else "Role \($ns)/\($name) is outside the namespace of the store (\($store))" end),
     (if .rules == [$want] then empty
      else "Role \($ns)/\($name) has the rules \(.rules), want only \($want)" end),
     ([$docs[] | select(.kind == "RoleBinding" and .roleRef.kind == "Role" and .roleRef.name == $name
                        and .metadata.namespace == $ns)] as $binds
      | (if ($binds | length) == 1 then empty
         else "Role \($ns)/\($name) has \($binds | length) RoleBindings in its namespace, want one" end),
        ($binds[] | select(.subjects != [{kind: "ServiceAccount", name: $sa, namespace: $release}])
         | "RoleBinding \($ns)/\(.metadata.name) binds \(.subjects), want only ServiceAccount \($release)/\($sa)")))
JQ
judge() { # <render as JSON> <output>
  jq -r --arg store "$STORE_NS" --arg proxied "$PROXIED" --arg release catalyst-system \
    -f "$TMP/judge.jq" "$1" > "$2" || { echo "FAIL: the judge itself did not run on $1."; exit 1; }
}

judge "$TMP/render.json" "$TMP/out.txt"
if [ -s "$TMP/out.txt" ]; then
  echo "FAIL:"; sed 's/^/  /' "$TMP/out.txt"; exit 1
fi
echo "  ok   — no ClusterRole of the render names services/proxy; one Role in ${STORE_NS} gives get on ${PROXIED} to catalyst-system/catalyst-api-cutover-driver"

# Every rule can fail.
SELECTORS='def named($k; $n): .[] | select(.kind == $k and .metadata.name == $n);
def role: named("Role"; "catalyst-api-region-trust-store-proxy");
def bind: named("RoleBinding"; "catalyst-api-region-trust-store-proxy");
def driver: named("ClusterRole"; "catalyst-api-cutover-driver");'
mutant() { # <label> <expected text> <jq edit of the list>
  jq "$SELECTORS $3" "$TMP/render.json" > "$TMP/mutant.json" || { echo "FAIL: mutant '$1' could not be made."; exit 1; }
  if cmp -s <(jq -c . "$TMP/render.json") <(jq -c . "$TMP/mutant.json"); then
    echo "FAIL: mutant '$1' changed nothing."; exit 1
  fi
  judge "$TMP/mutant.json" "$TMP/mout.txt"
  if [ ! -s "$TMP/mout.txt" ]; then
    echo "FAIL: the test passes a render where $1."; exit 1
  fi
  grep -qF "$2" "$TMP/mout.txt" || { echo "FAIL: mutant '$1' failed for another reason: $(cat "$TMP/mout.txt")"; exit 1; }
  echo "  ok   — fails when $1"
}
mutant "the ClusterRole of catalyst-api names services/proxy" "ClusterRole catalyst-api-cutover-driver names services/proxy" \
  'driver.rules += [{apiGroups: [""], resources: ["services/proxy"], verbs: ["get"]}]'
mutant "the ClusterRole covers it by a wildcard" "ClusterRole catalyst-api-cutover-driver names services/proxy" \
  'driver.rules += [{apiGroups: [""], resources: ["*"], verbs: ["get"]}]'
mutant "the Role is in another namespace" "is outside the namespace of the store" \
  '(role, bind).metadata.namespace = "kube-system"'
mutant "the Role names no one Service" "want only" 'del(role.rules[0].resourceNames)'
mutant "the Role names another Service" "want only" 'role.rules[0].resourceNames = ["https:openbao:8200"]'
mutant "the Role gives another verb" "want only" 'role.rules[0].verbs += ["create"]'
mutant "the binding has a second subject" "want only ServiceAccount" \
  'bind.subjects += [{kind: "Group", name: "system:serviceaccounts"}]'
mutant "the binding is gone" "has 0 RoleBindings" 'del(bind)'
mutant "the Role is gone" "0 Roles name services/proxy" 'del(role)'

echo "PASS: catalyst-api may read ${PROXIED} in ${STORE_NS} through the service proxy, and nothing else"
