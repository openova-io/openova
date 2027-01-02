#!/usr/bin/env bash
# bp-catalyst-platform — only the provisioning pods and the organizations pods
# reach catalyst-api, only on 8080, for the Organization create (CTL-205) and
# the change of a team (ACC-630).
#
# The provisioning service (Deployment provisioning of org-services, pod label
# app=org-provisioning) POSTs /api/v1/internal/organizations on
# catalyst-api.catalyst-system:8080, and the organizations service (Deployment
# organizations, pod label app=org-organizations) POSTs the member routes of the
# same path there. baseline-default-deny selects every pod of
# catalyst-system and its ingress list does not name org-services, so the
# policy baseline-allow-provisioning-org-create carries both flows.
#
# Cases:
#   1. the policy selects the catalyst-api pods, by the label the Service and
#      the Deployment use, and nothing wider
#   2. it has two ingress rules with one peer each: the pods of namespace
#      org-services WITH the label app=org-provisioning, and those WITH the
#      label app=org-organizations, in any cluster of the mesh
#   3. each rule opens TCP 8080 and nothing else
#   4. the two Deployments still give their pods these labels
#   5. the token of the provisioning pods is made for these routes alone
#   6. the organizations pods hold the projected token that identifies them to
#      catalyst-api where the service reads it, and no default token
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

echo "[provisioning-org-create] Case 2: two peers, the provisioning and the organizations pods of org-services"
is "ingress rules" '.spec.ingress | length' "2"
rule=0
for app in org-provisioning org-organizations; do
  is "$app: peers" ".spec.ingress[$rule].fromEndpoints | length" "1"
  is "$app: peer labels" ".spec.ingress[$rule].fromEndpoints[0].matchLabels | to_json(0)" "{\"k8s:io.kubernetes.pod.namespace\":\"org-services\",\"k8s:app\":\"$app\"}"
  is "$app: peer cluster key" ".spec.ingress[$rule].fromEndpoints[0].matchExpressions | to_json(0)" '[{"key":"io.cilium.k8s.policy.cluster","operator":"Exists"}]'
  is "$app: other peer kinds" ".spec.ingress[$rule] | keys | to_json(0)" '["fromEndpoints","toPorts"]'
  rule=$((rule + 1))
done

echo "[provisioning-org-create] Case 3: TCP 8080 only"
for rule in 0 1; do
  is "ports of rule $rule" ".spec.ingress[$rule].toPorts | to_json(0)" '[{"ports":[{"port":"8080","protocol":"TCP"}]}]'
done

echo "[provisioning-org-create] Case 4: the pods carry the labels"
helm template smoke "$chart_dir" --show-only templates/org-services/provisioning.yaml --set ingress.marketplace.enabled=true > "$tmp/prov.yaml"
[ "$(yq ea 'select(.kind == "Deployment" and .metadata.name == "provisioning") | .spec.template.metadata.labels.app' "$tmp/prov.yaml")" = "org-provisioning" ] \
  || fail "Deployment provisioning no longer gives its pods app=org-provisioning, the label the policy admits"
helm template smoke "$chart_dir" --show-only templates/org-services/organization.yaml --set ingress.marketplace.enabled=true > "$tmp/org.yaml"
org() { yq ea "select(.kind == \"Deployment\" and .metadata.name == \"organizations\") | .spec.template.$1" "$tmp/org.yaml"; }
[ "$(org metadata.labels.app)" = "org-organizations" ] \
  || fail "Deployment organizations no longer gives its pods app=org-organizations, the label the policy admits"

echo "[provisioning-org-create] Case 5: the token it shows is made for this route alone"
prov() { yq ea -o json -I0 "select(.kind == \"Deployment\" and .metadata.name == \"provisioning\") | .spec.template.spec | $1" "$tmp/prov.yaml"; }
same() { [ "$2" = "$3" ] || fail "$1: got '$2', want '$3'"; }
same "volumes" "$(prov .volumes)" '[{"name":"bus-password","csi":{"driver":"secrets-store.csi.k8s.io","readOnly":true,"volumeAttributes":{"secretProviderClass":"provisioning-bus-e1"}}},{"name":"catalyst-api-token","projected":{"sources":[{"serviceAccountToken":{"audience":"catalyst-organizations","path":"token","expirationSeconds":3600}}]}}]'
same "mounts" "$(prov '.containers[0].volumeMounts')" '[{"name":"bus-password","mountPath":"/var/run/secrets/openova-bus","readOnly":true},{"name":"catalyst-api-token","mountPath":"/var/run/secrets/catalyst-api","readOnly":true}]'
same "token file" "$(prov '.containers[0].env[] | select(.name == "CATALYST_API_TOKEN_FILE") | .value')" '"/var/run/secrets/catalyst-api/token"'

echo "[provisioning-org-create] Case 6: the organizations pods identify themselves to catalyst-api"
[ "$(org spec.serviceAccountName)" = "organizations" ] \
  || fail "Deployment organizations does not run as the ServiceAccount organizations, the one the member routes admit"
[ "$(org spec.automountServiceAccountToken)" = "false" ] || fail "Deployment organizations mounts the default ServiceAccount token"
[ "$(org 'spec.volumes[] | select(.name == "catalyst-api-token") | .projected.sources | to_json(0)')" = '[{"serviceAccountToken":{"audience":"catalyst-organizations","path":"token","expirationSeconds":3600}}]' ] \
  || fail "Deployment organizations has no projected token of its own ServiceAccount"
[ "$(org 'spec.containers[0].volumeMounts[] | select(.name == "catalyst-api-token") | .mountPath')" = "/var/run/secrets/catalyst-api" ] \
  || fail "the container organizations does not mount the projected token"
[ "$(org 'spec.containers[0].env[] | select(.name == "CATALYST_API_TOKEN_FILE") | .value')" = "/var/run/secrets/catalyst-api/token" ] \
  || fail "CATALYST_API_TOKEN_FILE is not the file of the projected token"
[ "$(org 'spec.containers[0].env[] | select(.name == "CATALYST_API_URL") | .value')" = "http://catalyst-api.catalyst-system.svc.cluster.local:8080" ] \
  || fail "CATALYST_API_URL is not the Service the policy admits the pods to"

echo "PASS: only the provisioning and the organizations pods of org-services reach catalyst-api, on TCP 8080 only, each with a token made for the route"
