#!/usr/bin/env bash
# bp-network-policies: the secret store admits every caller it has (NET-627).
#
# Two charts hold the ingress rules of namespace openbao while the move to
# this chart lasts: bp-plane-isolation, whose rule is in force today, and
# allow-openbao of this chart, which is in force once openbao stands in
# enforcedNamespaces. A caller that only the first one names loses the store
# on the day of the change, and its Jobs wait without an end.
#
#   C1  allow-openbao admits every namespace of the list below, on 8200 and
#       8202 and on no other port, in exactly one peer, and that peer asks for
#       no label of the Pod.
#   C2  The openbao entry of bp-plane-isolation names no namespace that is
#       missing from the list, but the ones of C3, and admits namespaces by a
#       label exactly as C4 has it. Once that chart is gone, C2 has nothing to
#       compare and says so; the list stays.
#   C3  cnpg-system stands in that entry for a use nobody has made: its own
#       allow file lets no Pod out to namespace openbao, so a rule for it
#       would open the store to a namespace that does not call. The test is
#       red once that file lets one out.
#   C4  The Organizations' namespaces are admitted by the label
#       openova.io/tier, values org and corporate.
#   C5  C1 can fail: without the agent platform's peer it is refused.
#
# Usage: bash tests/openbao-callers.sh [CHART_DIR]
# Needs: bash, helm, yq v4, jq. No cluster.
export KUBECONFIG=/dev/null
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
OLD_VALUES="$CHART_DIR/../../plane-isolation/chart/values.yaml"
TMP="$(mktemp -d "${TMPDIR:-/tmp}/np-bao-callers.XXXXXX")"
trap 'rm -rf "$TMP"' EXIT

fails=0
fail() { printf 'FAIL: %s\n' "$*"; fails=$((fails + 1)); }
pass() { printf 'ok   %s\n' "$*"; }

# The callers, written out here: never read from the render. ate-system is the
# agent platform (kit slot 86).
callers="ate-system axon catalyst-system cert-manager chargeback crossplane-system
external-secrets-system gitea guacamole harbor keycloak machine-ops model-gateway nats-system notification
ops-records org-services platform powerdns powerdns-admin seaweedfs shared-data sso-bridge"
unused="cnpg-system"

if ! helm template np "$CHART_DIR" --skip-tests --set enabled=true \
    --set 'enforcedNamespaces={openbao,cnpg-system}' > "$TMP/render.yaml" 2> "$TMP/render.err"; then
  printf 'FAIL: the chart does not render: %s\n' "$(tail -3 "$TMP/render.err")"
  exit 1
fi
yq ea -o=json -I=0 'select(.metadata.name == "allow-openbao")' "$TMP/render.yaml" > "$TMP/openbao.json"
yq ea -o=json -I=0 'select(.metadata.name == "allow-cnpg-system")' "$TMP/render.yaml" > "$TMP/cnpg-system.json"
[ -s "$TMP/openbao.json" ] && [ -s "$TMP/cnpg-system.json" ] || { echo "FAIL: the render lacks allow-openbao or allow-cnpg-system"; exit 1; }

# peers <file>: one line per ingress peer that names a namespace and asks for
# nothing else of the Pod: "<namespace> <ports of its rule>".
peers() {
  jq -r '(.spec, .specs[]?) | .ingress[]?
    | ([.toPorts[]?.ports[] | .port + "/" + .protocol] | join(",")) as $ports
    | .fromEndpoints[]?
    | select((.matchLabels // {} | keys) == ["io.kubernetes.pod.namespace"])
    | select([.matchExpressions[]? | select(.key != "io.cilium.k8s.policy.cluster")] == [])
    | .matchLabels["io.kubernetes.pod.namespace"] + " " + $ports' "$1"
}

# refused <peers file>: the callers that C1 does not find admitted.
refused() {
  local ns
  for ns in $callers; do
    [ "$(grep "^$ns " "$1" || true)" = "$ns 8200/TCP,8202/TCP" ] || printf '%s ' "$ns"
  done
}

peers "$TMP/openbao.json" > "$TMP/peers.txt"
got="$(refused "$TMP/peers.txt")"
if [ -z "$got" ]; then
  pass "C1 allow-openbao admits each of its $(echo "$callers" | wc -w) callers on 8200 and 8202 alone"
else
  fail "C1 allow-openbao does not admit, on 8200 and 8202 alone and in one peer: $got"
fi

if [ -e "$OLD_VALUES" ]; then
  yq '.components[] | select(.namespace == "openbao") | .allowIngressFrom[]' "$OLD_VALUES" > "$TMP/old.txt"
  if [ ! -s "$TMP/old.txt" ]; then
    fail "C2 the openbao entry of bp-plane-isolation names no caller: this test no longer reads it"
  fi
  got=""
  while read -r ns; do
    case " $(echo $callers $unused) " in *" $ns "*) ;; *) got="$got$ns " ;; esac
  done < "$TMP/old.txt"
  [ -z "$got" ] && pass "C2 bp-plane-isolation names no caller of the store that this list lacks" \
    || fail "C2 bp-plane-isolation admits to the store, and this list lacks: $got"
  got="$(yq '.components[] | select(.namespace == "openbao") | .allowIngressFromLabelledNamespaces | .key + " " + (.values | join(","))' "$OLD_VALUES")"
  want="openova.io/tier org,corporate"
  [ "$got" = "$want" ] \
    && pass "C2 bp-plane-isolation admits by a label the Organizations' namespaces alone" \
    || fail "C2 bp-plane-isolation admits by a label $got, want $want"
else
  echo "note C2 bp-plane-isolation is not in the tree: nothing to compare"
fi

n="$(jq '[(.spec, .specs[]?) | .egress[]?.toEndpoints[]? | select(.matchLabels["io.kubernetes.pod.namespace"]? == "openbao")] | length' "$TMP/cnpg-system.json")"
if [ "$n" = 0 ] && ! grep -q '^cnpg-system ' "$TMP/peers.txt"; then
  pass "C3 cnpg-system does not call the store and is not admitted"
else
  fail "C3 cnpg-system has $n peers out to the store, or the store admits it: a caller belongs in the list"
fi

n="$(jq '[(.spec, .specs[]?) | .ingress[]?.fromEndpoints[]? | select(has("matchLabels") | not)
  | select([.matchExpressions[]? | select(.key != "io.cilium.k8s.policy.cluster")]
    == [{key: "io.cilium.k8s.namespace.labels.openova.io/tier", operator: "In", values: ["org", "corporate"]}])] | length' "$TMP/openbao.json")"
[ "$n" = 1 ] && pass "C4 allow-openbao admits the Organizations' namespaces by their label" \
  || fail "C4 allow-openbao admits the Organizations' namespaces by their label in $n peers, want 1"

grep -v '^ate-system ' "$TMP/peers.txt" > "$TMP/without.txt"
[ "$(refused "$TMP/without.txt" | grep -c -w ate-system)" = 1 ] \
  && pass "C5 without the agent platform's peer C1 is refused" \
  || fail "C5 without the agent platform's peer C1 still passes"

if [ "$fails" -ne 0 ]; then
  printf '%d check(s) failed: a caller of the secret store would lose it\n' "$fails"
  exit 1
fi
printf 'all checks passed\n'
