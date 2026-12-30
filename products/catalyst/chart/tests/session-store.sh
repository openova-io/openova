#!/usr/bin/env bash
# bp-catalyst-platform — catalyst-api of a Sovereign holds the address of the
# record of ended sign-in sessions and may dial it (ACC-617). Without the
# address the API refuses every session; without the egress rule it cannot read
# the record and refuses them too. The parent has no such store: its address is
# empty. The store has no password, so of catalyst-system the catalyst-api pods
# alone may dial it (case 4) and they alone are admitted there
# (platform/network-policies/chart/tests/session-store-flow.sh).
# yq v4.44.3, as in CI.
set -euo pipefail

chart_dir="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
helm dependency build --skip-refresh "$chart_dir" > /dev/null

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

fail() { echo "FAIL: $1" >&2; exit 1; }
is() { [ "$(yq "$2" "$tmp/$4")" = "$3" ] || fail "$1: got '$(yq "$2" "$tmp/$4")', want '$3'"; }
api() { helm template smoke "$chart_dir" --show-only templates/api-deployment.yaml "${@:2}" > "$tmp/all.yaml"
  yq 'select(.kind == "Deployment" and .metadata.name == "catalyst-api")' "$tmp/all.yaml" > "$tmp/$1"; }
addr='.spec.template.spec.containers[] | select(.name == "catalyst-api") | .env[] | select(.name == "CATALYST_SESSION_STORE_ADDR") | .value'

echo "[session-store] Case 1: a Sovereign's API holds the address of the region's Valkey"
api sovereign.yaml --set global.sovereignFQDN=sov.example.test
is "address" "$addr" "valkey-primary.valkey.svc.cluster.local:6379" sovereign.yaml
is "pod label" '.spec.template.metadata.labels."app.kubernetes.io/name"' "catalyst-api" sovereign.yaml

echo "[session-store] Case 2: another address wins"
api other.yaml --set global.sovereignFQDN=sov.example.test --set catalystApi.sessionStoreAddr=store.example.test:6380
is "address" "$addr" "store.example.test:6380" other.yaml

echo "[session-store] Case 3: without a sovereignFQDN the address is empty"
api parent.yaml --set global.sovereignFQDN=
is "address" "$addr" "" parent.yaml

echo "[session-store] Case 4: the catalyst-api pods alone may dial Valkey, on 6379 only"
helm template smoke "$chart_dir" --show-only templates/network-policies/session-store-egress.yaml > "$tmp/cnp.yaml"
is "name" '.metadata.name' "baseline-allow-api-session-store" cnp.yaml
is "namespace" '.metadata.namespace' "catalyst-system" cnp.yaml
is "endpointSelector" '.spec.endpointSelector | to_json(0)' '{"matchLabels":{"app.kubernetes.io/name":"catalyst-api"}}' cnp.yaml
is "ingress rules" '.spec.ingress | length' "0" cnp.yaml
is "egress" '.spec.egress | to_json(0)' \
  '[{"toEndpoints":[{"matchLabels":{"k8s:io.kubernetes.pod.namespace":"valkey"}}],"toPorts":[{"ports":[{"port":"6379","protocol":"TCP"}]}]}]' cnp.yaml

echo "[session-store] Case 5: the baseline of every pod of catalyst-system does not lead to Valkey"
helm template smoke "$chart_dir" --show-only templates/network-policies/baseline-catalyst-system.yaml > "$tmp/all-cnp.yaml"
yq 'select(.metadata.name == "baseline-default-deny" and .metadata.namespace == "catalyst-system")' "$tmp/all-cnp.yaml" > "$tmp/base.yaml"
is "the baseline's name" '.metadata.name' "baseline-default-deny" base.yaml
is "valkey anywhere in the baseline's egress" '[.spec.egress | .. | select(. == "valkey")] | length' "0" base.yaml

echo "PASS: catalyst-api has the record of ended sessions and is the one pod of catalyst-system that may dial it"
