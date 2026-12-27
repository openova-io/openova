#!/usr/bin/env bash
# bp-catalyst-platform — only the Organization gateway reaches catalyst-api,
# only on 8080, for the state stream of an Organization (CTL-710), and the
# gateway holds the token it presents there. baseline-default-deny selects
# every pod of catalyst-system and its ingress list does not name
# org-services, so baseline-allow-gateway-org-stream carries the flow. Each
# case below fails on a render whose rule is widened to the namespace, whose
# port changed, that has no such policy, or whose gateway has no token at the
# path it reads. yq v4.44.3, as in CI.
set -euo pipefail

chart_dir="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
helm dependency build --skip-refresh "$chart_dir" > /dev/null

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

fail() { echo "FAIL: $1" >&2; exit 1; }

helm template smoke "$chart_dir" --show-only templates/network-policies/gateway-org-stream-ingress.yaml > "$tmp/cnp.yaml" 2> "$tmp/err" \
  || fail "the template renders no policy: $(tail -1 "$tmp/err")"

is() { [ "$(yq "$2" "$tmp/$4")" = "$3" ] || fail "$1: got '$(yq "$2" "$tmp/$4")', want '$3'"; }

echo "[gateway-org-stream] Case 1: the policy selects the catalyst-api pods only"
is "kind" '.kind' "CiliumNetworkPolicy" cnp.yaml
is "name" '.metadata.name' "baseline-allow-gateway-org-stream" cnp.yaml
is "namespace" '.metadata.namespace' "catalyst-system" cnp.yaml
is "endpointSelector" '.spec.endpointSelector | to_json(0)' '{"matchLabels":{"app.kubernetes.io/name":"catalyst-api"}}' cnp.yaml
is "egress rules" '.spec.egress | length' "0" cnp.yaml

echo "[gateway-org-stream] Case 2: one peer, the gateway pods of org-services"
is "ingress rules" '.spec.ingress | length' "1" cnp.yaml
is "peers" '.spec.ingress[0].fromEndpoints | length' "1" cnp.yaml
is "peer labels" '.spec.ingress[0].fromEndpoints[0].matchLabels | to_json(0)' '{"k8s:io.kubernetes.pod.namespace":"org-services","k8s:app":"org-gateway"}' cnp.yaml
is "peer cluster key" '.spec.ingress[0].fromEndpoints[0].matchExpressions | to_json(0)' '[{"key":"io.cilium.k8s.policy.cluster","operator":"Exists"}]' cnp.yaml
is "other peer kinds" '.spec.ingress[0] | keys | to_json(0)' '["fromEndpoints","toPorts"]' cnp.yaml

echo "[gateway-org-stream] Case 3: TCP 8080 only"
is "ports" '.spec.ingress[0].toPorts | to_json(0)' '[{"ports":[{"port":"8080","protocol":"TCP"}]}]' cnp.yaml

echo "[gateway-org-stream] Case 4: the gateway pods carry the label"
helm template smoke "$chart_dir" --show-only templates/org-services/gateway.yaml --set ingress.marketplace.enabled=true > "$tmp/all.yaml"
yq 'select(.kind == "Deployment" and .metadata.name == "gateway")' "$tmp/all.yaml" > "$tmp/gw.yaml"
is "pod label" '.spec.template.metadata.labels.app' "org-gateway" gw.yaml

echo "[gateway-org-stream] Case 5: the gateway holds its token at the file it reads"
pod='.spec.template.spec'
ctr='.spec.template.spec.containers[0]'
is "ServiceAccount" "$pod.serviceAccountName" "gateway" gw.yaml
is "automount" "$pod.automountServiceAccountToken" "false" gw.yaml
is "volumes" "$pod.volumes | to_json(0)" '[{"name":"catalyst-api-token","projected":{"sources":[{"serviceAccountToken":{"path":"token","expirationSeconds":3600}}]}}]' gw.yaml
is "container" "$ctr.name" "gateway" gw.yaml
is "mounts" "$ctr.volumeMounts | to_json(0)" '[{"name":"catalyst-api-token","mountPath":"/var/run/secrets/catalyst-api","readOnly":true}]' gw.yaml
is "token file" "$ctr.env[] | select(.name == \"CATALYST_API_TOKEN_FILE\") | .value" "/var/run/secrets/catalyst-api/token" gw.yaml
is "catalyst-api" "$ctr.env[] | select(.name == \"CATALYST_API_URL\") | .value" "http://catalyst-api.catalyst-system.svc.cluster.local:8080" gw.yaml

echo "[gateway-org-stream] Case 6: the proxy of every region is believed about the client's address"
# Region i has the pod range 10.(42+i).0.0/16 (infra/providers). A proxy outside
# the list counts as the client itself: all customers would share one limit.
is "trusted proxies" "$ctr.env[] | select(.name == \"GATEWAY_TRUSTED_PROXIES\") | .value" "10.40.0.0/13" gw.yaml

echo "PASS: only the gateway pods of org-services reach catalyst-api, on TCP 8080 only, with the token they read"
