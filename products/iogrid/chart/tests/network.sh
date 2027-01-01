#!/usr/bin/env bash
# bp-iogrid chart test: bash products/iogrid/chart/tests/network.sh [<chart dir>]
#
# Who may reach whom. CALLS below is written by hand from the services' code, not taken from the chart.
# Each NetworkPolicy must open exactly these ways, on both ends; with Cilium the deny rules must leave
# exactly the same ones and the public gateway must reach the public workloads only.
# Needs helm, yq (mikefarah) and jq.
set -euo pipefail

CHART="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
CI="$CHART/ci/render-values.yaml"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
bad=0
same() { if [ "$2" = "$3" ]; then echo "ok   $1"; else echo "FAIL $1" >&2; diff <(printf '%s\n' "$2") <(printf '%s\n' "$3") | sed 's/^/     /' >&2 || true; bad=1; fi; }
render() {
  local to="$1"; shift
  helm template grid "$CHART" -n default -f "$CI" --api-versions cilium.io/v2 "$@" > "$TMP/raw.yaml"
  yq -o=json -I=0 '.' "$TMP/raw.yaml" | jq -s 'map(select(. != null))' > "$to"
}

# `cache` and `events` are the pods of the two servers of the sample.
CALLS="admin gateway-bff:8080 postgres providers-svc:8080
antiabuse-svc cache:6379 events:4222 internet:443 opentelemetry/:4317 postgres
billing-svc events:4222 opentelemetry/:4317 postgres
build-gateway billing-svc:8080 events:4222 identity-svc:8080 internet:443 opentelemetry/:4317 postgres providers-svc:8080 workloads-svc:8080
gateway-bff antiabuse-svc:8080 billing-svc:8080 build-gateway:8080 identity-svc:8080 opentelemetry/:4317 providers-svc:8080 vpn-gateway:8080 vpn-svc:8080 workloads-svc:8080
identity-svc cache:6379 opentelemetry/:4317 postgres
providers-svc events:4222 opentelemetry/:4317 postgres
proxy-gateway antiabuse-svc:8080 billing-svc:8080 cache:6379 events:4222 opentelemetry/:4317 workloads-svc:8080 workloads-svc:9091
vpn-gateway opentelemetry/:4317
vpn-svc billing-svc:8080 events:4222 opentelemetry/:4317 postgres providers-svc:8080
web gateway-bff:8080 identity-svc:8080 postgres
workloads-svc build-gateway:8080 opentelemetry/:4317 postgres providers-svc:8080"
# These read the keys of the cluster from the API server.
READERS="billing-svc
build-gateway
gateway-bff
identity-svc
workloads-svc"
PUBLIC="admin:3000 gateway-bff:8080 identity-svc:8080 providers-svc:8080 vpn-svc:8080 web:3000 workloads-svc:8080"

# The internet is what is left without the private ranges, the address where a cloud hands out its credentials
# (169.254.169.254), the range of carriers, which clouds use inside too, and the machine itself. Written by hand:
# one range less in the policy is another peer.
POLICIES='def name: ltrimstr("grid-");
  def policies: .[] | select(.kind == "NetworkPolicy" and (.metadata.name | test("function-test|secrets-birth") | not));
  def inside: ["10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12", "192.168.0.0/16"];
  def peer: if .ipBlock then (if .ipBlock.cidr == "0.0.0.0/0" and ((.ipBlock.except // []) | sort) == inside then "internet"
      else "cidr \(.ipBlock.cidr)" + (if .ipBlock.except then " without \(.ipBlock.except | join(","))" else "" end) end)
    elif .namespaceSelector then "\(.namespaceSelector.matchLabels["kubernetes.io/metadata.name"])/\(.podSelector.matchLabels // {} | to_entries | map("\(.key)=\(.value)") | join(","))"
      | {"default/app.kubernetes.io/instance=grid-cache-rtz-a": "cache", "default/app.kubernetes.io/instance=grid-events-rtz-a": "events"}[.] // .
    elif .podSelector.matchLabels == {"cnpg.io/podRole": "instance"} then "postgres"
    elif .podSelector.matchLabels["app.kubernetes.io/instance"] == "grid" and .podSelector.matchLabels["app.kubernetes.io/name"] == "bp-iogrid" then .podSelector.matchLabels["app.kubernetes.io/component"]
    else "anybody" end;
  def ways($side; $key): [.spec[$side] // [] | .[] | .[$key] as $peers | .ports[] as $p | (if $peers then $peers[] | peer else "anybody" end)
    | if . == "postgres" and $p.port == 5432 then . elif . == "kube-system/k8s-app=kube-dns" and $p.port == 53 then empty else "\(.):\($p.port)" end] | unique;
'
out() { jq -r "$POLICIES"'[policies | (.metadata.name | name) + " " + (ways("egress"; "to") | join(" ")) | rtrimstr(" ")] | sort[]' "$1"; }
in_() { jq -r "$POLICIES"'[policies | (.metadata.name | name) as $me | ways("ingress"; "from")[] | "\(split(":")[0]) \($me):\(split(":")[1])"] | sort[]' "$1"; }

echo "== NetworkPolicies"
render "$TMP/ci.json"
same "every workload calls exactly these" "$CALLS" "$(out "$TMP/ci.json")"
same "and exactly these may call it" "$(printf '%s\n' "$CALLS" | awk '{for (i = 2; i <= NF; i++) if ($i ~ /:/ && $i !~ /^(internet|opentelemetry|cache|events)/) print $1, $i}' | sort)" "$(in_ "$TMP/ci.json" | sort)"
render "$TMP/ports.json" --set cache.port=6390 --set events.port=4333
same "another port of the two servers opens the way to that one" "$(sed 's/cache:6379/cache:6390/; s/events:4222/events:4333/' <<<"$CALLS")" "$(out "$TMP/ports.json")"
same "every policy closes both directions and selects one workload" "" "$(jq -r "$POLICIES"'policies
  | select(.spec.policyTypes != ["Ingress", "Egress"] or .spec.podSelector.matchLabels["app.kubernetes.io/component"] != (.metadata.name | name)) | .metadata.name' "$TMP/ci.json")"
same "every pod is selected by a policy" "" "$(jq -r '[.[] | select(.kind == "NetworkPolicy") | .spec.podSelector.matchLabels["app.kubernetes.io/component"]] as $have
  | .[] | select(.kind == "Deployment") | .spec.template.metadata.labels["app.kubernetes.io/component"] | select(. as $c | $have | index($c) | not)' "$TMP/ci.json")"

echo "== with mail, Google, databases outside, and another cache"
render "$TMP/more.json" --set mail.host=mail.example.org --set google.clientId=c --set google.credential=g \
  --set-json 'databaseRanges=["192.0.2.0/24"]' --set cache.host=c.other.svc --set cache.namespace=other --set-json 'cache.podLabels={"app":"cache"}' \
  --set cache.passwordClass= --set cache.credential=c
of() { out "$1" | grep "^$2 "; }
same "identity-svc" "identity-svc cidr 192.0.2.0/24:5432 internet:443 internet:587 opentelemetry/:4317 other/app=cache:6379 postgres" "$(of "$TMP/more.json" identity-svc)"
same "web" "web cidr 192.0.2.0/24:5432 gateway-bff:8080 identity-svc:8080 internet:443 internet:587 postgres" "$(of "$TMP/more.json" web)"
same "billing-svc" "billing-svc cidr 192.0.2.0/24:5432 events:4222 opentelemetry/:4317 postgres" "$(of "$TMP/more.json" billing-svc)"
same "gateway-bff" "gateway-bff antiabuse-svc:8080 billing-svc:8080 build-gateway:8080 identity-svc:8080 opentelemetry/:4317 providers-svc:8080 vpn-gateway:8080 vpn-svc:8080 workloads-svc:8080" "$(of "$TMP/more.json" gateway-bff)"

render "$TMP/alarms.json" --set mail.host=mail.example.org --set alarms.email=alarms@example.org
same "billing-svc reaches the mail server once somebody wants to hear of alarms" "billing-svc events:4222 internet:587 opentelemetry/:4317 postgres" "$(of "$TMP/alarms.json" billing-svc)"
render "$TMP/quiet.json" --set telemetry.enabled=false
same "without telemetry nobody reaches the collector, and nothing else changes" "$(printf '%s\n' "$CALLS" | sed 's| opentelemetry/:4317||')" "$(out "$TMP/quiet.json")"

echo "== Cilium"
CNP='.[] | select(.kind == "CiliumNetworkPolicy") | (.metadata.name | ltrimstr("grid-")) as $me | .spec'
same "the gateway reaches the public workloads" "$PUBLIC" "$(jq -r "[$CNP | .ingress // [] | .[] | select(.fromEntities == [\"ingress\", \"remote-node\"]) | \"\(\$me):\(.toPorts[0].ports[0].port)\"] | sort | join(\" \")" "$TMP/ci.json")"
same "and is kept from every other one" "$(printf '%s\n' "$CALLS" | awk '{print $1}' | grep -vE '^(admin|gateway-bff|identity-svc|providers-svc|vpn-svc|web|workloads-svc)$' | sort | tr '\n' ' ')" \
  "$(jq -r "$CNP | select(.ingressDeny // [] | any(.fromEntities == [\"ingress\", \"remote-node\"])) | \$me" "$TMP/ci.json" | sort | tr '\n' ' ')"
same "no policy of Cilium closes more than it names" "" "$(jq -r "$CNP | select(.enableDefaultDeny != {ingress: false, egress: false}) | \$me" "$TMP/ci.json")"
same "every selector of a deny is about pods of clusters" "" "$(jq -r "$CNP | (.ingressDeny[]?.fromEndpoints[]?, .egressDeny[]?.toEndpoints[]?)
  | select(.matchExpressions | any(. == {key: \"io.cilium.k8s.policy.cluster\", operator: \"Exists\"}) | not) | \$me" "$TMP/ci.json")"
same "every other workload is kept from the API server" "$(printf '%s\n' "$CALLS" | awk '{print $1}' | grep -vxF "$READERS")" \
  "$(jq -r "[$CNP | select(any(.egressDeny[]?; .toEntities == [\"kube-apiserver\"])) | \$me] | sort[]" "$TMP/ci.json")"
# What the deny rules leave, for every pod of the release and its neighbours, both ends together.
cat > "$TMP/left.jq" <<'END'
def norm: ltrimstr("k8s:");
def matches($labels):
  ((.matchLabels // {}) | to_entries | all(.key as $k | .value as $v | $labels[$k | norm] == $v))
  and ((.matchExpressions // []) | all(.key as $k | .values as $v | .operator as $o | $labels[$k | norm] as $have
    | if $o == "Exists" then $have != null elif $o == "NotIn" then ($have == null or ($v | index($have)) == null) elif $o == "In" then ($have != null and ($v | index($have)) != null) else error("operator \($o)") end));
def pod($c): {"app.kubernetes.io/name": "bp-iogrid", "app.kubernetes.io/instance": "grid", "app.kubernetes.io/component": $c, "io.kubernetes.pod.namespace": "default", "io.cilium.k8s.policy.cluster": "c"};
([.[] | select(.kind == "CiliumNetworkPolicy") | {key: .spec.endpointSelector.matchLabels["app.kubernetes.io/component"], value: .spec}] | from_entries) as $p
| ([$p | keys[] | {key: ., value: pod(.)}] | from_entries) as $pods
| ($pods + {
    "database": {"cnpg.io/podRole": "instance", "io.kubernetes.pod.namespace": "default", "io.cilium.k8s.policy.cluster": "c"},
    "cache": {"app.kubernetes.io/name": "x", "app.kubernetes.io/instance": "grid-cache-rtz-a", "io.kubernetes.pod.namespace": "default", "io.cilium.k8s.policy.cluster": "c"},
    "events": {"app.kubernetes.io/name": "x", "app.kubernetes.io/instance": "grid-events-rtz-a", "io.kubernetes.pod.namespace": "default", "io.cilium.k8s.policy.cluster": "c"},
    "dns": {"k8s-app": "kube-dns", "io.kubernetes.pod.namespace": "kube-system", "io.cilium.k8s.policy.cluster": "c"},
    "collector": {"app.kubernetes.io/name": "x", "io.kubernetes.pod.namespace": "opentelemetry", "io.cilium.k8s.policy.cluster": "c"},
    "neighbour": {"app.kubernetes.io/name": "x", "app.kubernetes.io/instance": "x", "io.kubernetes.pod.namespace": "default", "io.cilium.k8s.policy.cluster": "c"},
    "twin": (pod("gateway-bff") + {"app.kubernetes.io/instance": "other"}),
    "stranger": (pod("gateway-bff") + {"io.kubernetes.pod.namespace": "other"}),
    "system": {"k8s-app": "x", "io.kubernetes.pod.namespace": "kube-system", "io.cilium.k8s.policy.cluster": "c"}}) as $all
| $all | to_entries[] as $from | ($all | to_entries[]) as $to
| select($from.key != $to.key and ($p[$from.key] or $p[$to.key]))
| select([$p[$from.key].egressDeny[]?.toEndpoints[]? | matches($to.value)] | any | not)
| select([$p[$to.key].ingressDeny[]?.fromEndpoints[]? | matches($from.value)] | any | not)
| "\($from.key) \($to.key)"
END
want() {
  printf '%s\n' "$CALLS" | awk '{print $1, "dns"; for (i = 2; i <= NF; i++) { sub(/:.*/, "", $i); if ($i == "postgres") print $1, "database"; else if ($i == "opentelemetry/") print $1, "collector"; else if ($i != "internet") print $1, $i } }' | sort -u
}
same "the deny rules leave exactly the same ways" "$(want)" "$(jq -r -f "$TMP/left.jq" "$TMP/ci.json" | sort -u)"

render "$TMP/open.json" --set networkPolicy.denyOthers=false
same "denyOthers off: only the ways of the gateway and to the API server" "9 0" "$(jq -r "[$CNP] | \"\(length) \(map(select(.ingressDeny or .egressDeny)) | length)\"" "$TMP/open.json")"
helm template grid "$CHART" -n default -f "$CI" > "$TMP/raw.yaml"
same "without Cilium in the cluster none of its objects" "0" "$(yq -N '.kind' "$TMP/raw.yaml" | grep -c Cilium || true)"
yq -o=json -I=0 '.' "$TMP/raw.yaml" | jq -s 'map(select(. != null))' > "$TMP/no-cilium.json"
same "there the readers of the keys reach port 6443" "$READERS" "$(out "$TMP/no-cilium.json" | grep -F ' cidr 0.0.0.0/0:6443' | cut -d' ' -f1)"
same "and nothing else changes" "$CALLS" "$(out "$TMP/no-cilium.json" | sed 's|cidr 0.0.0.0/0:6443 ||')"
helm template grid "$CHART" -n default -f "$CI" --set networkPolicy.kubernetesApi.port=443 --set-json 'networkPolicy.kubernetesApi.ranges=["192.0.2.10/32"]' > "$TMP/raw.yaml"
yq -o=json -I=0 '.' "$TMP/raw.yaml" | jq -s 'map(select(. != null))' > "$TMP/named.json"
same "and alone the one that is named" "$READERS" "$(out "$TMP/named.json" | grep -F ' cidr 192.0.2.10/32:443' | grep -v '0.0.0.0/0' | cut -d' ' -f1)"

echo "== sign-in at the platform"
SIGN_IN=(--set signIn.issuer=https://auth.example.org/realms/acme --set signIn.name=Acme --set signIn.enabled=true)
# <render>: what Cilium opens to whom outside the release
opens() { jq -r "[$CNP | .egress // [] | .[] | [(.toFQDNs[]? | .matchName // .matchPattern), (.toEntities[]? | \"the \" + .), (.toEndpoints[]? | .matchLabels | map_values(tostring) | join(\"/\"))] as \$to
  | \"\(\$me) \(\$to | join(\"+\")):\([.toPorts[].ports[] | .port] | join(\",\"))\"] | sort[]" "$1"; }
API="$(sed 's/$/ the kube-apiserver:443,6443/' <<<"$READERS")"
same "without it only the readers of the keys have a way out beside the list, to the API server" "$API" "$(opens "$TMP/ci.json")"
render "$TMP/sign-in.json" "${SIGN_IN[@]}"
same "web and admin reach the issuer by its name, the gateway of the cluster and the DNS server" "admin auth.example.org:443
admin kube-system/kube-dns:53
admin the ingress:443
$(head -4 <<<"$API")
web auth.example.org:443
web kube-system/kube-dns:53
web the ingress:443
$(tail -1 <<<"$API")" "$(opens "$TMP/sign-in.json")"
same "and not the rest of the internet" "$(out "$TMP/ci.json")" "$(out "$TMP/sign-in.json")"
same "nothing else opens" "$(jq -r -f "$TMP/left.jq" "$TMP/ci.json" | sort -u)" "$(jq -r -f "$TMP/left.jq" "$TMP/sign-in.json" | sort -u)"
REALM=(--set openova.identity.realm=acme --set openova.identity.issuerURL=https://auth.example.org/realms/acme)
render "$TMP/ordered.json" "${REALM[@]}"
same "the realm that the platform writes for an order opens the same" "$(opens "$TMP/sign-in.json")" "$(opens "$TMP/ordered.json")"
render "$TMP/sign-in-open.json" "${SIGN_IN[@]}" --set networkPolicy.denyOthers=false
same "also when the neighbours are not denied" "$(opens "$TMP/sign-in.json")" "$(opens "$TMP/sign-in-open.json")"
helm template grid "$CHART" -n default -f "$CI" "${SIGN_IN[@]}" > "$TMP/raw.yaml"
yq -o=json -I=0 '.' "$TMP/raw.yaml" | jq -s 'map(select(. != null))' > "$TMP/plain.json"
helm template grid "$CHART" -n default -f "$CI" "${REALM[@]}" > "$TMP/raw.yaml"
yq -o=json -I=0 '.' "$TMP/raw.yaml" | jq -s 'map(select(. != null))' > "$TMP/plain-ordered.json"
same "also for an order" "$(out "$TMP/plain.json")" "$(out "$TMP/plain-ordered.json")"
same "without Cilium the two reach port 443 of the internet, for no policy can name a host" "admin gateway-bff:8080 internet:443 postgres providers-svc:8080
web gateway-bff:8080 identity-svc:8080 internet:443 postgres" "$(out "$TMP/plain.json" | grep internet: | grep -v antiabuse-svc | grep -v build-gateway)"

echo "== the checks themselves"
sees() { # <what> <out|in|left> <jq change>
  jq "$3" "$TMP/ci.json" > "$TMP/changed.json"
  local now was
  case "$2" in
    out) was="$(out "$TMP/ci.json")"; now="$(out "$TMP/changed.json")" ;;
    in) was="$(in_ "$TMP/ci.json")"; now="$(in_ "$TMP/changed.json")" ;;
    left) was="$(jq -r -f "$TMP/left.jq" "$TMP/ci.json")"; now="$(jq -r -f "$TMP/left.jq" "$TMP/changed.json")" ;;
  esac
  if [ "$was" != "$now" ]; then echo "ok   seen: $1"; else echo "FAIL not seen: $1" >&2; bad=1; fi
}
NP='(.[] | select(.kind == "NetworkPolicy" and .metadata.name == "grid-billing-svc"))'
sees "a policy that admits the whole namespace" in "$NP.spec.ingress += [{from: [{podSelector: {}}], ports: [{port: 8080}]}]"
sees "a policy without a list of callers" in "$NP.spec.ingress += [{ports: [{port: 8080}]}]"
sees "a call to the internet" out "$NP.spec.egress += [{to: [{ipBlock: {cidr: \"0.0.0.0/0\"}}], ports: [{port: 443}]}]"
sees "a deny that forgets a workload" left '(.[] | select(.kind == "CiliumNetworkPolicy" and .metadata.name == "grid-billing-svc")) |= del(.spec.ingressDeny)'

[ "$bad" = 0 ] || { echo "network: FAILED" >&2; exit 1; }
echo "network: all cases passed"
