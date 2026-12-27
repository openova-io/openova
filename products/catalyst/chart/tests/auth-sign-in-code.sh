#!/usr/bin/env bash
# bp-catalyst-platform: the storefront's sign-in code leaves through the parent
# where the parent carries the console's codes (SVC-621, ADR-0049).
#   1. with a parent's address, or in the mail mode parent: auth has the address
#      of catalyst-api, a token file and a token where it reads it, and the
#      network policy admits the pods of auth, on TCP 8080 only;
#   2. else (no offer, mode relay, an own offer): auth has none of it and the
#      policy admits the Organization gateway alone.
# Usage: bash tests/auth-sign-in-code.sh [CHART_DIR]
set -euo pipefail

chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
helm dependency build --skip-refresh "$chart_dir" > /dev/null
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
fail=0

is() { # LABEL FILE EXPR WANT
  local got
  got="$(yq "$3" "$tmp/$2")"
  if [ "$got" = "$4" ]; then echo "  PASS $1"; else echo "FAIL: $1: '$got', want '$4'" >&2; fail=1; fi
}
render() { # the auth Deployment and the policy
  helm template smoke "$chart_dir" --set ingress.marketplace.enabled=true --set global.sovereignFQDN=t01.example.org \
    --set global.sovereignSelfDeploymentId=d1 --show-only templates/org-services/auth.yaml \
    --show-only templates/network-policies/gateway-org-stream-ingress.yaml "$@" > "$tmp/all.yaml"
  yq 'select(.kind == "Deployment")' "$tmp/all.yaml" > "$tmp/auth.yaml"
  yq 'select(.kind == "CiliumNetworkPolicy")' "$tmp/all.yaml" > "$tmp/cnp.yaml"
}
pod='.spec.template.spec'
ctr="$pod.containers[0]"
env="[$ctr.env[] | select(.name == \"CATALYST_API*\") | .name + \"=\" + .value] | join(\" \")"
mount="[$ctr.volumeMounts[] | select(.name == \"catalyst-api-token\")] | to_json(0)"
volume="[$pod.volumes[] | select(.name == \"catalyst-api-token\")] | to_json(0)"

wired() {
  echo "[auth-sign-in-code] $1"
  render "${@:2}"
  is "address and token file" auth.yaml "$env" "CATALYST_API_URL=http://catalyst-api.catalyst-system.svc.cluster.local:8080 CATALYST_API_TOKEN_FILE=/var/run/secrets/catalyst-api/token"
  is "mount" auth.yaml "$mount" '[{"name":"catalyst-api-token","mountPath":"/var/run/secrets/catalyst-api","readOnly":true}]'
  is "token" auth.yaml "$volume" '[{"name":"catalyst-api-token","projected":{"sources":[{"serviceAccountToken":{"path":"token","audience":"sign-in-codes","expirationSeconds":3600}}]}}]'
  is "account" auth.yaml "$pod.serviceAccountName" auth
  is "pod label" auth.yaml '.spec.template.metadata.labels.app' org-auth
  is "policy rules" cnp.yaml '.spec.ingress | length' 2
  is "policy peer" cnp.yaml '.spec.ingress[1].fromEndpoints | to_json(0)' '[{"matchLabels":{"k8s:io.kubernetes.pod.namespace":"org-services","k8s:app":"org-auth"},"matchExpressions":[{"key":"io.cilium.k8s.policy.cluster","operator":"Exists"}]}]'
  is "policy port" cnp.yaml '.spec.ingress[1].toPorts | to_json(0)' '[{"ports":[{"port":"8080","protocol":"TCP"}]}]'
}
bare() {
  echo "[auth-sign-in-code] $1"
  render "${@:2}"
  is "no address" auth.yaml "$env" ""
  is "no mount" auth.yaml "$mount" "[]"
  is "no token" auth.yaml "$volume" "[]"
  is "policy rules" cnp.yaml '.spec.ingress | length' 1
}

parent=(--set catalystApi.notification.parentURL=https://notification.parent.example.org)
wired "a parent's address" "${parent[@]}"
wired "mail mode parent" --set catalystApi.notification.mailMode=parent
bare "no parent"
bare "mail mode relay" "${parent[@]}" --set catalystApi.notification.mailMode=relay
bare "an own offer" "${parent[@]}" --set catalystApi.notification.offerDomain=notify.example.org

exit "$fail"
