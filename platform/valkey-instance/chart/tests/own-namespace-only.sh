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

# objects <file>: the rendered objects as one JSON list.
objects() { yq -o=json -I=0 'explode(.)' "$1" | jq -s 'map(select(type == "object"))'; }

check() {
  local bad
  bad="$(objects "$1" | jq -r '
    def selects($have):
      if (.matchExpressions // []) != [] then error("the check does not read matchExpressions")
      else all((.matchLabels // {}) | to_entries[]; $have[.key] == .value) end;
    # The labels and the port of a client in a namespace, against the policies
    # that select the server.
    def admitted($home; $namespace; $have; $port):
      any(.[].spec.ingress[]?;
        ((.ports // []) == [] or any(.ports[]; .port == $port))
        and ((.from // []) == [] or any(.from[];
          has("ipBlock")
          or ((if has("namespaceSelector")
               then (.namespaceSelector | selects({"kubernetes.io/metadata.name": $namespace}))
               else $namespace == $home end)
              and ((.podSelector // {}) | selects($have))))));
    first(.[] | select(.kind == "StatefulSet")) as $server
    | first(.[] | select(.kind == "Job" and .metadata.labels["catalyst.openova.io/function-test"] == "true")).spec.template.metadata.labels as $client
    | ($client | with_entries(select(.key | endswith("-client") | not))) as $other
    | $server.metadata.namespace as $home
    | $server.spec.template.metadata.labels as $labels
    | map(select(.kind == "NetworkPolicy" and .metadata.namespace == $home
        and any(.spec.policyTypes[]; . == "Ingress")
        and (.spec.podSelector | selects($labels)))) as $policies
    # The server reaches the DNS of the cluster on port 53 and nothing else.
    | {namespaceSelector: {matchLabels: {"kubernetes.io/metadata.name": "kube-system"}},
       podSelector: {matchLabels: {"k8s-app": "kube-dns"}}} as $dns
    | if $policies == [] then "no NetworkPolicy closes the ingress of the server" else
        ( ["a client of the own namespace", true, $home, $client, 6379],
          ["a client of another namespace", false, "elsewhere", $client, 6379],
          ["a pod of the own namespace without the client label", false, $home, $other, 6379],
          ["a client on another port", false, $home, $client, 16379]
          | . as [$what, $want, $namespace, $have, $port]
          | ($policies | admitted($home; $namespace; $have; $port)) as $got
          | select($got != $want)
          | "\($what) is \(if $got then "admitted" else "refused" end)"),
        ( $policies[].spec
          | (select(any(.policyTypes[]; . == "Egress") | not) | "the egress of the server is not closed"),
            (select(any(.egress[]?; .to != [$dns])) | "the server reaches more than the DNS of the cluster"),
            ([.egress[]?.ports[]? | "\(.protocol) \(.port)"] | sort
              | select(. != ["TCP 53", "UDP 53"])
              | "the egress ports are \(.), not 53 over UDP and TCP"))
      end
  ')" || { echo "the check crashed" >&2; return 1; }
  if [ -n "$bad" ]; then echo "$bad" >&2; return 1; fi
}

for profile in cache durable; do
  helm template vk "$CHART_DIR" --namespace org --set profile=$profile > "$TMP/$profile.yaml"
  check "$TMP/$profile.yaml" || fail "profile $profile"
  echo "PASS profile $profile admits the labelled pods of its own namespace on 6379 and lets the server reach DNS only"
done

# Network policies add up. An Organization's namespace also has the policy
# allow-same-org (core/controllers/organization/internal/gitops/manifests.go),
# which admits every pod of that namespace. With it the client label no longer
# decides, the password does; a pod of another namespace stays refused, also one
# that carries every label of a client.
cat "$TMP/cache.yaml" - > "$TMP/with-org.yaml" <<'EOF'
---
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: allow-same-org, namespace: org}
spec:
  podSelector: {}
  policyTypes: [Ingress]
  ingress:
    - from:
        - podSelector: {}
EOF
if check "$TMP/with-org.yaml" 2> "$TMP/why"; then fail "allow-same-org changed nothing: the case proves nothing"; fi
grep -q "a pod of the own namespace without the client label is admitted" "$TMP/why" || fail "allow-same-org: $(cat "$TMP/why")"
if grep -q "another namespace is admitted" "$TMP/why"; then fail "allow-same-org admits another namespace"; fi
echo "PASS beside allow-same-org a pod of another namespace is still refused"

# broken <what> <sed expression>: the check must refuse the change.
broken() {
  rm -rf "$TMP/chart"
  cp -r "$CHART_DIR" "$TMP/chart"
  sed -i "$2" "$TMP/chart/templates/networkpolicy.yaml"
  cmp -s "$CHART_DIR/templates/networkpolicy.yaml" "$TMP/chart/templates/networkpolicy.yaml" && fail "the case '$1' changed nothing"
  helm template vk "$TMP/chart" --namespace org > "$TMP/broken.yaml"
  if check "$TMP/broken.yaml" 2> "$TMP/why"; then fail "not found: $1"; fi
  if grep -q "the check crashed" "$TMP/why"; then fail "the check crashed on: $1: $(tail -1 "$TMP/why")"; fi
  echo "PASS refused: $1 ($(head -1 "$TMP/why"))"
}
broken "every namespace admitted" 's/^        - podSelector:/        - namespaceSelector: {}\n          podSelector:/'
broken "every pod of the namespace admitted" '/^  ingress:/,/^  egress:/{/^            matchLabels:/d; s/^              {{ include .*clientLabel.*/            matchLabels: {}/}'
broken "a policy that does not select the server" 's/^    matchLabels:/    matchLabels:\n      app: other/'
broken "the server reaches every pod of kube-system" '/^          podSelector:/,/k8s-app: kube-dns/d'
broken "the egress left open" '/^    - Egress/d'
