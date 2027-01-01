#!/usr/bin/env bash
# bp-network-policies: the store reaches the shared databases (SEC-292).
#
# Keycloak, Harbor, Grafana and PowerDNS-Admin log in to the shared databases
# of namespace shared-data as static roles of OpenBao's database engine. The
# OpenBao server of the region dials the instance pods on 5432
# (platform/secrets-lib/chart/templates/_db-binder.tpl, the connection_url of
# db/config). Under default deny that is one flow, written in two allow files:
#   F1  allow-shared-data admits it: a spec for the pods with label
#       cnpg.io/podRole=instance admits, on 5432 and on no other port, exactly
#       the OpenBao server pods (namespace openbao, app.kubernetes.io/name
#       openbao, component server).
#   F2  allow-openbao lets it out: the spec of the server pods lets them dial,
#       on 5432 and on no other port, exactly the instance pods of namespace
#       shared-data.
#   F3  Neither object admits it any wider: no rule of allow-shared-data
#       admits a peer of namespace openbao that is not the server pods, and
#       no rule of allow-openbao lets a pod dial namespace shared-data other
#       than the server pods' rule of F2.
#   F4  With either namespace not enforced its object is not rendered at all.
#   F5  With shared-data enforced and openbao not, allow-shared-data still
#       admits the server pods on 5432 as in F1: the flow does not depend on
#       the store's namespace being enforced.
#
#   F6  The instance pods, and no other pod of the namespace, may dial the
#       object store of their backups: the host of objectStorageEndpoint on
#       its port and the S3 gateway of SeaweedFS, which admits them. Without
#       an endpoint only the gateway is named.
#   F7  The continuum controller, and no other pod of catalyst-system, may read
#       the metrics of the instance pods on 9187; both sides state that flow.
#
#   F8  The other readers of the Secret object-storage reach that gateway too,
#       each by its own label and none by its namespace: the snapshot and the
#       restore drill of OpenBao, the provider pod of Crossplane, the instance
#       pods of the ops-records database. Both sides are written: the gateway
#       admits them, and the two namespaces with an egress rule let them out.
#   F9  The continuum controller reads the same metrics on the paired databases:
#       in cnpg, which admits it, and in the Organizations' own namespaces.
#
# Usage: bash tests/shared-data-store-flow.sh [CHART_DIR]
# Needs: bash, helm, yq v4. No cluster.
export KUBECONFIG=/dev/null
set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
SCRATCH="${TMPDIR:-/tmp}"
TMP="$(mktemp -d "$SCRATCH/np-store-flow.XXXXXX")"
trap 'rm -rf "$TMP"' EXIT

fails=0
fail() { printf 'FAIL: %s\n' "$*"; fails=$((fails + 1)); }
pass() { printf 'ok   %s\n' "$*"; }

render() {
  if ! helm template np "$CHART_DIR" --skip-tests --set enabled=true \
      --set "enforcedNamespaces={$1}" > "$2" 2> "$2.err"; then
    printf 'FAIL: the chart does not render with enforcedNamespaces={%s}: %s\n' "$1" "$(tail -3 "$2.err")"
    exit 1
  fi
}

render "shared-data,openbao" "$TMP/both.yaml"

# The expected peers, written out here: never read from the render.
server='{"app.kubernetes.io/name":"openbao","component":"server","io.kubernetes.pod.namespace":"openbao"}'
instance='{"cnpg.io/podRole":"instance","io.kubernetes.pod.namespace":"shared-data"}'
ports='[{"port":"5432","protocol":"TCP"}]'

# F1 — the instance pods admit the server pods on 5432.
got="$(yq ea -o=json -I=0 '[select(.metadata.name == "allow-shared-data") | .specs[] | select(.endpointSelector.matchLabels."cnpg.io/podRole" == "instance") | .ingress[] | select(.fromEndpoints[].matchLabels."io.kubernetes.pod.namespace" == "openbao")]' "$TMP/both.yaml")"
want="[{\"fromEndpoints\":[{\"matchLabels\":$server}],\"toPorts\":[{\"ports\":$ports}]}]"
if [ "$(printf '%s' "$got" | yq -o=json -I=0 'sort_keys(..)')" = "$(printf '%s' "$want" | yq -o=json -I=0 'sort_keys(..)')" ]; then
  pass "F1 allow-shared-data admits the OpenBao server pods to the instance pods on 5432"
else
  fail "F1 allow-shared-data does not admit exactly the OpenBao server pods to the instance pods on 5432: got $got, want $want"
fi
sel="$(yq ea -o=json -I=0 '[select(.metadata.name == "allow-shared-data") | .specs[] | select(.endpointSelector.matchLabels."cnpg.io/podRole" == "instance") | .endpointSelector.matchLabels] | .[0] // {}' "$TMP/both.yaml" | yq -o=json -I=0 'sort_keys(.)')"
if [ "$sel" = "$(printf '%s' "$instance" | yq -o=json -I=0 'sort_keys(.)')" ]; then
  pass "F1 that rule selects the instance pods of shared-data and no other pod"
else
  fail "F1 the rule admitting OpenBao selects $sel, not the instance pods of shared-data"
fi

# F2 — the server pods may dial the instance pods on 5432.
got="$(yq ea -o=json -I=0 '[select(.metadata.name == "allow-openbao") | .specs[] | select(.endpointSelector.matchLabels.component == "server") | .egress[] | select(.toEndpoints[].matchLabels."io.kubernetes.pod.namespace" == "shared-data")]' "$TMP/both.yaml")"
want="[{\"toEndpoints\":[{\"matchLabels\":$instance}],\"toPorts\":[{\"ports\":$ports}]}]"
if [ "$(printf '%s' "$got" | yq -o=json -I=0 'sort_keys(..)')" = "$(printf '%s' "$want" | yq -o=json -I=0 'sort_keys(..)')" ]; then
  pass "F2 allow-openbao lets the server pods dial the instance pods of shared-data on 5432"
else
  fail "F2 allow-openbao does not let the server pods dial exactly the instance pods of shared-data on 5432: got $got, want $want"
fi

# F3 — nothing wider: every rule naming the other namespace is the one of F1 / F2.
n="$(yq ea '[select(.metadata.name == "allow-shared-data") | .. | select(tag == "!!map") | select(has("fromEndpoints")) | .fromEndpoints[] | select(.matchLabels."io.kubernetes.pod.namespace" == "openbao")] | length' "$TMP/both.yaml")"
if [ "$n" = "1" ]; then
  pass "F3 allow-shared-data names namespace openbao in one peer only"
else
  fail "F3 allow-shared-data names namespace openbao in $n peers: it must name it once, for the OpenBao server pods only"
fi
n="$(yq ea '[select(.metadata.name == "allow-openbao") | .. | select(tag == "!!map") | select(has("toEndpoints")) | .toEndpoints[] | select(.matchLabels."io.kubernetes.pod.namespace" == "shared-data")] | length' "$TMP/both.yaml")"
if [ "$n" = "1" ]; then
  pass "F3 allow-openbao names namespace shared-data in one peer only"
else
  fail "F3 allow-openbao names namespace shared-data in $n peers: it must name it once, in the rule of the OpenBao server pods only"
fi
# (With F2, which finds that one peer in the spec of the server pods, no rule
# of another spec, the whole namespace's among them, dials shared-data.)

# F4 — not enforced, not rendered.
render "openbao" "$TMP/one.yaml"
if [ "$(yq ea '[select(.metadata.name == "allow-shared-data")] | length' "$TMP/one.yaml")" = "0" ] \
   && [ "$(yq ea '[select(.metadata.name == "allow-openbao")] | length' "$TMP/one.yaml")" = "1" ]; then
  pass "F4 shared-data not enforced: allow-shared-data is not rendered, allow-openbao is"
else
  fail "F4 with only openbao enforced the render does not hold exactly allow-openbao of the two"
fi

# F5 — shared-data enforced, openbao not: allow-shared-data still admits the
# server pods on 5432 exactly as in F1 (the server's egress is open, the
# instances' ingress is not), and allow-openbao is not rendered.
render "shared-data" "$TMP/sd.yaml"
got="$(yq ea -o=json -I=0 '[select(.metadata.name == "allow-shared-data") | .specs[] | select(.endpointSelector.matchLabels."cnpg.io/podRole" == "instance") | .ingress[] | select(.fromEndpoints[].matchLabels."io.kubernetes.pod.namespace" == "openbao")]' "$TMP/sd.yaml")"
want="[{\"fromEndpoints\":[{\"matchLabels\":$server}],\"toPorts\":[{\"ports\":$ports}]}]"
if [ "$(printf '%s' "$got" | yq -o=json -I=0 'sort_keys(..)')" = "$(printf '%s' "$want" | yq -o=json -I=0 'sort_keys(..)')" ] \
   && [ "$(yq ea '[select(.metadata.name == "allow-openbao")] | length' "$TMP/sd.yaml")" = "0" ]; then
  pass "F5 only shared-data enforced: allow-shared-data admits the OpenBao server pods on 5432, allow-openbao is not rendered"
else
  fail "F5 with only shared-data enforced allow-shared-data admits '$got' from namespace openbao (want $want), or allow-openbao renders"
fi

# F6 — the object store of the backups, for the instance pods alone.
ep='https://s3.example.test:9443'
if ! helm template np "$CHART_DIR" --skip-tests --set enabled=true --set 'enforcedNamespaces={shared-data,seaweedfs}' \
    --set-string objectStorageEndpoint="$ep" > "$TMP/s3.yaml" 2> "$TMP/s3.err"; then
  printf 'FAIL: the chart does not render with an object storage endpoint: %s\n' "$(tail -3 "$TMP/s3.err")"
  exit 1
fi
gw='{"toEndpoints":[{"matchLabels":{"io.kubernetes.pod.namespace":"seaweedfs"}}],"toPorts":[{"ports":[{"port":"8333","protocol":"TCP"}]}]}'
s3='{"toFQDNs":[{"matchName":"s3.example.test"},{"matchPattern":"*.s3.example.test"}],"toPorts":[{"ports":[{"port":"9443","protocol":"TCP"}]}]}'
egress='[select(.metadata.name == "allow-shared-data") | .specs[] | select(.endpointSelector.matchLabels."cnpg.io/podRole" == "instance") | .egress[]]'
got="$(yq ea -o=json -I=0 "$egress | sort_keys(..)" "$TMP/s3.yaml")"
want="$(printf '%s' "[$s3,$gw]" | yq -o=json -I=0 'sort_keys(..)')"
[ "$got" = "$want" ] && pass "F6 the instance pods may dial the endpoint's host on its port and the S3 gateway" \
  || fail "F6 the instance pods may dial $got, want $want"
got="$(yq ea -o=json -I=0 "$egress | sort_keys(..)" "$TMP/sd.yaml")"
want="$(printf '%s' "[$gw]" | yq -o=json -I=0 'sort_keys(..)')"
[ "$got" = "$want" ] && pass "F6 without an endpoint the instance pods may dial the S3 gateway only" \
  || fail "F6 without an endpoint the instance pods may dial $got, want $want"
n="$(yq ea '[select(.metadata.name == "allow-shared-data") | .specs[] | select(.endpointSelector.matchLabels."cnpg.io/podRole" != "instance") | .egress[] | select(has("toFQDNs") or (.toEndpoints[].matchLabels."io.kubernetes.pod.namespace" == "seaweedfs"))] | length' "$TMP/s3.yaml")"
[ "$n" = "0" ] && pass "F6 no other pod of shared-data may dial an object store" \
  || fail "F6 $n rules let other pods of shared-data dial an object store"
got="$(yq ea -o=json -I=0 '[select(.metadata.name == "allow-seaweedfs") | (.specs // [.spec])[] | .ingress[] | select(.fromEndpoints[].matchLabels."io.kubernetes.pod.namespace" == "shared-data")] | sort_keys(..)' "$TMP/s3.yaml")"
want="$(printf '%s' "[{\"fromEndpoints\":[{\"matchLabels\":$instance}],\"toPorts\":[{\"ports\":[{\"port\":\"8333\",\"protocol\":\"TCP\"}]}]}]" | yq -o=json -I=0 'sort_keys(..)')"
[ "$got" = "$want" ] && pass "F6 the S3 gateway admits exactly the instance pods of shared-data" \
  || fail "F6 the S3 gateway admits $got from shared-data, want $want"

# F7 — Continuum reads the writer's view of its standby from the instance pods.
render "shared-data,catalyst-system" "$TMP/ctm.yaml"
ctm='{"app.kubernetes.io/name":"continuum-controller","io.kubernetes.pod.namespace":"catalyst-system"}'
m9187='[{"ports":[{"port":"9187","protocol":"TCP"}]}]'
got="$(yq ea -o=json -I=0 '[select(.metadata.name == "allow-shared-data") | .specs[] | {"pods": .endpointSelector.matchLabels, "rule": .ingress[]} | select(.rule.fromEndpoints[].matchLabels."io.kubernetes.pod.namespace" == "catalyst-system")] | sort_keys(..)' "$TMP/ctm.yaml")"
want="$(printf '%s' "[{\"pods\":$instance,\"rule\":{\"fromEndpoints\":[{\"matchLabels\":$ctm}],\"toPorts\":$m9187}}]" | yq -o=json -I=0 'sort_keys(..)')"
[ "$got" = "$want" ] && pass "F7 the instance pods admit exactly the continuum controller of catalyst-system, on 9187" \
  || fail "F7 the instance pods admit $got from catalyst-system, want $want"
got="$(yq ea -o=json -I=0 '[select(.metadata.name == "allow-catalyst-system") | .specs[] | {"pods": .endpointSelector.matchLabels, "rule": .egress[]} | select(.rule.toEndpoints[].matchLabels."io.kubernetes.pod.namespace" == "shared-data")] | sort_keys(..)' "$TMP/ctm.yaml")"
want="$(printf '%s' "[{\"pods\":$ctm,\"rule\":{\"toEndpoints\":[{\"matchLabels\":$instance}],\"toPorts\":$m9187}}]" | yq -o=json -I=0 'sort_keys(..)')"
[ "$got" = "$want" ] && pass "F7 the continuum controller alone may dial the instance pods, on 9187" \
  || fail "F7 catalyst-system may dial $got in shared-data, want $want"

# F8 — the readers that are neither Harbor, Velero nor a shared database.
render "seaweedfs,openbao,crossplane-system" "$TMP/readers.yaml"
gwports='[{"ports":[{"port":"8333","protocol":"TCP"}]}]'
snapshot='{"io.kubernetes.pod.namespace":"openbao","app.kubernetes.io/name":"openbao-backup"}'
drill='{"io.kubernetes.pod.namespace":"openbao","app.kubernetes.io/name":"openbao-restore-drill"}'
state='{"io.kubernetes.pod.namespace":"crossplane-system","pkg.crossplane.io/provider":"provider-opentofu"}'
records='{"io.kubernetes.pod.namespace":"ops-records","cnpg.io/podRole":"instance"}'
got="$(yq ea -o=json -I=0 '[select(.metadata.name == "allow-seaweedfs") | (.specs // [.spec])[] | .ingress[] | select(.toPorts[].ports[].port == "8333") | .fromEndpoints[].matchLabels | select(."io.kubernetes.pod.namespace" == "openbao" or ."io.kubernetes.pod.namespace" == "crossplane-system" or ."io.kubernetes.pod.namespace" == "ops-records")] | sort_keys(..) | sort_by(to_json)' "$TMP/readers.yaml")"
want="$(printf '%s' "[$snapshot,$drill,$state,$records]" | yq -o=json -I=0 'sort_keys(..) | sort_by(to_json)')"
[ "$got" = "$want" ] && pass "F8 the S3 gateway admits the four other readers, each by its label" \
  || fail "F8 the S3 gateway admits $got from openbao, crossplane-system and ops-records, want $want"
dials() { # <allow object> <label key> <label value>: the rules of that pod's own spec that dial the store
  yq ea -o=json -I=0 "[select(.metadata.name == \"$1\") | .specs[] | select(.endpointSelector.matchLabels.\"$2\" == \"$3\") | .egress[] | select(.toEndpoints[].matchLabels.\"io.kubernetes.pod.namespace\" == \"seaweedfs\")] | sort_keys(..)" "$TMP/readers.yaml"
}
want="$(printf '%s' "[{\"toEndpoints\":[{\"matchLabels\":{\"io.kubernetes.pod.namespace\":\"seaweedfs\"}}],\"toPorts\":$gwports}]" | yq -o=json -I=0 'sort_keys(..)')"
for line in "allow-openbao app.kubernetes.io/name openbao-backup" "allow-openbao app.kubernetes.io/name openbao-restore-drill" "allow-crossplane-system pkg.crossplane.io/provider provider-opentofu"; do
  # shellcheck disable=SC2086 # three words on purpose
  got="$(dials $line)"
  [ "$got" = "$want" ] && pass "F8 ${line%% *}: ${line##* } may dial the S3 gateway on 8333" \
    || fail "F8 ${line%% *}: ${line##* } may dial $got at the store, want $want"
done
for line in "allow-openbao 2" "allow-crossplane-system 1"; do
  n="$(yq ea "[select(.metadata.name == \"${line% *}\") | .specs[] | .egress[] | .toEndpoints[] | select(.matchLabels.\"io.kubernetes.pod.namespace\" == \"seaweedfs\")] | length" "$TMP/readers.yaml")"
  [ "$n" = "${line#* }" ] && pass "F8 ${line% *} names the store $n time(s): no other pod of the namespace may dial it" \
    || fail "F8 ${line% *} names the store $n times, want ${line#* }"
done

# F9 — the same read of the paired databases: namespace cnpg, and the
# Organizations' own namespaces (their NetworkPolicy admits it in the chart).
render "cnpg,catalyst-system" "$TMP/ctm2.yaml"
cnpg='{"cnpg.io/podRole":"instance","io.kubernetes.pod.namespace":"cnpg"}'
got="$(yq ea -o=json -I=0 '[select(.metadata.name == "allow-cnpg") | (.specs // [.spec])[] | {"pods": .endpointSelector.matchLabels, "rule": .ingress[]} | select(.rule.fromEndpoints[].matchLabels."io.kubernetes.pod.namespace" == "catalyst-system")] | sort_keys(..)' "$TMP/ctm2.yaml")"
want="$(printf '%s' "[{\"pods\":$cnpg,\"rule\":{\"fromEndpoints\":[{\"matchLabels\":$ctm}],\"toPorts\":$m9187}}]" | yq -o=json -I=0 'sort_keys(..)')"
[ "$got" = "$want" ] && pass "F9 the instance pods of cnpg admit exactly the continuum controller of catalyst-system, on 9187" \
  || fail "F9 the instance pods of cnpg admit $got from catalyst-system, want $want"
orgs='{"matchLabels":{"cnpg.io/podRole":"instance"},"matchExpressions":[{"key":"io.cilium.k8s.namespace.labels.openova.io/tier","operator":"In","values":["org","corporate"]}]}'
got="$(yq ea -o=json -I=0 '[select(.metadata.name == "allow-catalyst-system") | .specs[] | {"pods": .endpointSelector.matchLabels, "rule": .egress[]} | select(.rule.toEndpoints[].matchLabels."cnpg.io/podRole" == "instance") | select(.rule.toEndpoints[].matchLabels."io.kubernetes.pod.namespace" != "shared-data")] | sort_keys(..)' "$TMP/ctm2.yaml")"
want="$(printf '%s' "[{\"pods\":$ctm,\"rule\":{\"toEndpoints\":[{\"matchLabels\":$cnpg}],\"toPorts\":$m9187}},{\"pods\":$ctm,\"rule\":{\"toEndpoints\":[$orgs],\"toPorts\":$m9187}}]" | yq -o=json -I=0 'sort_keys(..)')"
[ "$got" = "$want" ] && pass "F9 the continuum controller alone may dial the instance pods of cnpg and of the Organizations, on 9187" \
  || fail "F9 catalyst-system may dial $got, want $want"

if [ "$fails" -ne 0 ]; then
  printf '%d check(s) failed: a flow to or from the shared databases is missing or wider than stated\n' "$fails"
  exit 1
fi
printf 'all checks passed\n'
