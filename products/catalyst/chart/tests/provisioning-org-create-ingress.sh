#!/usr/bin/env bash
# bp-catalyst-platform — only the provisioning pods reach catalyst-api, only on
# 8080, for the Organization create (CTL-205).
#
# The provisioning service (Deployment provisioning of org-services, pod label
# app=org-provisioning) POSTs /api/v1/internal/organizations on
# catalyst-api.catalyst-system:8080. baseline-default-deny selects every pod of
# catalyst-system and its ingress list does not name org-services, so the
# policy baseline-allow-provisioning-org-create carries the flow.
#
# Cases:
#   1. the policy selects the catalyst-api pods, by the label the Service and
#      the Deployment use, and nothing wider
#   2. it has one ingress rule with one peer: the pods of namespace
#      org-services WITH the label app=org-provisioning (the label of
#      templates/org-services/provisioning.yaml), in any cluster of the mesh
#   3. that rule opens TCP 8080 and nothing else
#   4. the Deployment still gives its pods that label
#
# Each case fails on a render whose rule is widened to the namespace, whose
# port changed, or that has no such policy. yq v4.44.3, as in CI.
set -euo pipefail

chart_dir="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
helm dependency build --skip-refresh "$chart_dir" > /dev/null

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

fail() { echo "FAIL: $1" >&2; exit 1; }

helm template smoke "$chart_dir" --show-only templates/network-policies/provisioning-org-create-ingress.yaml > "$tmp/cnp.yaml" 2> "$tmp/err" \
  || fail "the template renders no policy: $(tail -1 "$tmp/err")"

is() { [ "$(yq "$2" "$tmp/cnp.yaml")" = "$3" ] || fail "$1: got '$(yq "$2" "$tmp/cnp.yaml")', want '$3'"; }

echo "[provisioning-org-create] Case 1: the policy selects the catalyst-api pods only"
is "kind" '.kind' "CiliumNetworkPolicy"
is "name" '.metadata.name' "baseline-allow-provisioning-org-create"
is "namespace" '.metadata.namespace' "catalyst-system"
is "endpointSelector" '.spec.endpointSelector | to_json(0)' '{"matchLabels":{"app.kubernetes.io/name":"catalyst-api"}}'
is "egress rules" '.spec.egress | length' "0"

echo "[provisioning-org-create] Case 2: one peer, the provisioning pods of org-services"
is "ingress rules" '.spec.ingress | length' "1"
is "peers" '.spec.ingress[0].fromEndpoints | length' "1"
is "peer labels" '.spec.ingress[0].fromEndpoints[0].matchLabels | to_json(0)' '{"k8s:io.kubernetes.pod.namespace":"org-services","k8s:app":"org-provisioning"}'
is "peer cluster key" '.spec.ingress[0].fromEndpoints[0].matchExpressions | to_json(0)' '[{"key":"io.cilium.k8s.policy.cluster","operator":"Exists"}]'
is "other peer kinds" '.spec.ingress[0] | keys | to_json(0)' '["fromEndpoints","toPorts"]'

echo "[provisioning-org-create] Case 3: TCP 8080 only"
is "ports" '.spec.ingress[0].toPorts | to_json(0)' '[{"ports":[{"port":"8080","protocol":"TCP"}]}]'

echo "[provisioning-org-create] Case 4: the provisioning pods carry the label"
helm template smoke "$chart_dir" --show-only templates/org-services/provisioning.yaml --set ingress.marketplace.enabled=true > "$tmp/prov.yaml"
[ "$(yq ea 'select(.kind == "Deployment" and .metadata.name == "provisioning") | .spec.template.metadata.labels.app' "$tmp/prov.yaml")" = "org-provisioning" ] \
  || fail "Deployment provisioning no longer gives its pods app=org-provisioning, the label the policy admits"

echo "[provisioning-org-create] Case 5: the token it shows is made for this route alone"
prov() { yq ea -o json -I0 "select(.kind == \"Deployment\" and .metadata.name == \"provisioning\") | .spec.template.spec | $1" "$tmp/prov.yaml"; }
same() { [ "$2" = "$3" ] || fail "$1: got '$2', want '$3'"; }
same "volumes" "$(prov .volumes)" '[{"name":"bus-password","csi":{"driver":"secrets-store.csi.k8s.io","readOnly":true,"volumeAttributes":{"secretProviderClass":"provisioning-bus-e1"}}},{"name":"catalyst-api-token","projected":{"sources":[{"serviceAccountToken":{"audience":"catalyst-organizations","path":"token","expirationSeconds":3600}}]}}]'
same "mounts" "$(prov '.containers[0].volumeMounts')" '[{"name":"bus-password","mountPath":"/var/run/secrets/openova-bus","readOnly":true},{"name":"catalyst-api-token","mountPath":"/var/run/secrets/catalyst-api","readOnly":true}]'
same "token file" "$(prov '.containers[0].env[] | select(.name == "CATALYST_API_TOKEN_FILE") | .value')" '"/var/run/secrets/catalyst-api/token"'

echo "PASS: only the provisioning pods of org-services reach catalyst-api, on TCP 8080 only, with a token made for the route"
