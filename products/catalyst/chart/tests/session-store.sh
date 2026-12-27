#!/usr/bin/env bash
# bp-catalyst-platform — catalyst-api of a Sovereign holds the address of the
# record of ended sign-in sessions and may dial it (ACC-617). Without the
# address the API refuses every session; without the egress rule it cannot read
# the record and refuses them too. The parent has no such store: its address is
# empty. That of catalyst-system the catalyst-api pods alone are admitted is
# held at the store: platform/network-policies/chart/tests/session-store-flow.sh.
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

echo "[session-store] Case 4: one egress rule of catalyst-system leads to Valkey, on 6379 only"
helm template smoke "$chart_dir" --show-only templates/network-policies/baseline-catalyst-system.yaml > "$tmp/all-cnp.yaml"
yq 'select(.metadata.name == "baseline-default-deny" and .metadata.namespace == "catalyst-system")' "$tmp/all-cnp.yaml" > "$tmp/cnp.yaml"
is "egress to valkey" '[.spec.egress[] | select(.toEndpoints[].matchLabels."k8s:io.kubernetes.pod.namespace" == "valkey")] | to_json(0)' \
  '[{"toEndpoints":[{"matchLabels":{"k8s:io.kubernetes.pod.namespace":"valkey"}}],"toPorts":[{"ports":[{"port":"6379","protocol":"TCP"}]}]}]' cnp.yaml
is "valkey in the list that opens every port" \
  '[.spec.egress[].toEndpoints[].matchExpressions[] | select(.key == "k8s:io.kubernetes.pod.namespace") | .values[] | select(. == "valkey")] | length' "0" cnp.yaml

echo "PASS: catalyst-api has the record of ended sessions and may dial it on 6379 only"
