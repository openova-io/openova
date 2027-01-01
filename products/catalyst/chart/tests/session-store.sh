#!/usr/bin/env bash
# bp-catalyst-platform — catalyst-api of a Sovereign holds the address of the
# record of ended sign-in sessions and may dial it (ACC-617), and so does the
# catalog service, which checks sessions by the document catalyst-api publishes
# (case 6). Without the address they refuse every session; without the egress
# rule they cannot read the record and refuse them too. The parent has no such store: its address is
# empty and it keeps the record in a directory of its volume (ACC-625). Every
# service of the Organizations that takes the access token has the address
# (case 7). The store has no password, so of catalyst-system the pods of these two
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
dir="${addr/STORE_ADDR/STORE_DIR}"
volume='.spec.template.spec as $p | $p.containers[] | select(.name == "catalyst-api") | .volumeMounts[] | select(.mountPath == "/var/lib/catalyst") | .name as $n | $p.volumes[] | select(.name == $n) | .persistentVolumeClaim.claimName'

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
is "a Sovereign's directory" "$dir" "" sovereign.yaml
yq 'select(.kind == "Deployment")' "$chart_dir/templates/api-deployment-kustomize.yaml" > "$tmp/kustomize.yaml"
for f in parent.yaml kustomize.yaml; do
  is "the parent's directory" "$dir" "/var/lib/catalyst/ended-sessions" "$f"
  is "the volume under it" "$volume" "catalyst-api-deployments" "$f"
  is "one writer: replicas" '.spec.replicas' "1" "$f"
  is "one writer: strategy" '.spec.strategy.type' "Recreate" "$f"
done

echo "[session-store] Case 4: the catalyst-api and catalyst-catalog pods alone may dial Valkey, on 6379 only"
helm template smoke "$chart_dir" --show-only templates/network-policies/session-store-egress.yaml > "$tmp/cnp.yaml"
is "name" '.metadata.name' "baseline-allow-api-session-store" cnp.yaml
is "namespace" '.metadata.namespace' "catalyst-system" cnp.yaml
is "endpointSelector" '.spec.endpointSelector | to_json(0)' '{"matchExpressions":[{"key":"app.kubernetes.io/name","operator":"In","values":["catalyst-api","catalyst-catalog"]}]}' cnp.yaml
is "ingress rules" '.spec.ingress | length' "0" cnp.yaml
is "egress" '.spec.egress | to_json(0)' \
  '[{"toEndpoints":[{"matchLabels":{"k8s:io.kubernetes.pod.namespace":"valkey"}}],"toPorts":[{"ports":[{"port":"6379","protocol":"TCP"}]}]}]' cnp.yaml

echo "[session-store] Case 5: the baseline of every pod of catalyst-system does not lead to Valkey"
helm template smoke "$chart_dir" --show-only templates/network-policies/baseline-catalyst-system.yaml > "$tmp/all-cnp.yaml"
yq 'select(.metadata.name == "baseline-default-deny" and .metadata.namespace == "catalyst-system")' "$tmp/all-cnp.yaml" > "$tmp/base.yaml"
is "the baseline's name" '.metadata.name' "baseline-default-deny" base.yaml
is "valkey anywhere in the baseline's egress" '[.spec.egress | .. | select(. == "valkey")] | length' "0" base.yaml

echo "[session-store] Case 6: the catalog service checks a session with the API's document and record"
catalog() { helm template smoke "$chart_dir" --show-only templates/services/catalog/deployment.yaml "${@:2}" > "$tmp/$1"; }
entry='.spec.template.spec.containers[0].env[] | select(.name == "CATALYST_SESSION_STORE_ADDR") | .value'
catalog catalog.yaml --set global.sovereignFQDN=sov.example.test
is "address" "$entry" "valkey-primary.valkey.svc.cluster.local:6379" catalog.yaml
is "pod label" '.spec.template.metadata.labels."app.kubernetes.io/name"' "catalyst-catalog" catalog.yaml
is "file" '.spec.template.spec.containers[0].env[] | select(.name == "CATALOG_SESSION_CHECK_FILE") | .value' "/etc/catalyst/session-check/session-check.json" catalog.yaml
helm template smoke "$chart_dir" --namespace catalyst-system --show-only templates/services/catalog/deployment.yaml > "$tmp/catalog-api.yaml"
is "address asked for an agent's person" '.spec.template.spec.containers[0].env[] | select(.name == "CATALYST_API_URL") | .value' "http://catalyst-api.catalyst-system.svc.cluster.local:8080" catalog-api.yaml
is "mount" '.spec.template.spec.containers[0].volumeMounts | to_json(0)' \
  '[{"name":"session-check","mountPath":"/etc/catalyst/session-check","readOnly":true}]' catalog.yaml
is "volume" '.spec.template.spec.volumes | to_json(0)' \
  '[{"name":"session-check","secret":{"secretName":"catalyst-handover-jwt-public","optional":true,"items":[{"key":"session-check.json","path":"session-check.json"}]}}]' catalog.yaml
catalog catalog-other.yaml --set global.sovereignFQDN=sov.example.test --set catalystApi.sessionStoreAddr=store.example.test:6380
is "address" "$entry" "store.example.test:6380" catalog-other.yaml

echo "[session-store] Case 7: every service that takes the access token has the record's address (ACC-625)"
for svc in auth billing catalog domain gateway notification organization provisioning; do
  helm template smoke "$chart_dir" --set global.sovereignFQDN=sov.example.test --set ingress.marketplace.enabled=true --show-only "templates/org-services/$svc.yaml" > "$tmp/all-svc.yaml"
  yq 'select(.kind == "Deployment")' "$tmp/all-svc.yaml" > "$tmp/svc.yaml"
  is "$svc: containers with the key and without the address" \
    '[.spec.template.spec.containers[] | select([.env[] | select(.name == "JWT_SECRET")] | length > 0) | select([.env[] | select(.name == "VALKEY_ADDR")] | length == 0)] | length' "0" svc.yaml
  is "$svc: containers with the key" '[.spec.template.spec.containers[] | select([.env[] | select(.name == "JWT_SECRET")] | length > 0)] | length' "1" svc.yaml
done

echo "PASS: catalyst-api, the catalog service and the services of the Organizations have the record of ended sessions, and of catalyst-system catalyst-api and the catalog service alone may dial it"
