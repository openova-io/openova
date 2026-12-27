#!/usr/bin/env bash
# bp-catalyst-platform — the application-controller may reach its region's
# gateway from inside, and nothing wider is opened for it.
#
# Cases:
#   1. the policy selects the Pods the application-controller Deployment makes
#   2. it opens TCP 443 and 8443 to the nodes, by the entities host and
#      remote-node (Cilium matches a node's address by no name and no CIDR), and
#      TCP 8443 to the entity world (a cloud balancer); nothing else
#   3. with the baseline policies off the chart renders no such policy
#
# yq expressions use plain index access only (chart tests run under yq v4.44.3).

set -euo pipefail

chart_dir="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
helm dependency build --skip-refresh "$chart_dir" > /dev/null

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

fail() { echo "FAIL: $1" >&2; exit 1; }

policy=templates/network-policies/application-controller-gateway-egress.yaml
helm template smoke "$chart_dir" --show-only "$policy" > "$tmp/cnp.yaml"
helm template smoke "$chart_dir" --set controllers.application.enabled=true --show-only templates/controllers/application-controller-deployment.yaml > "$tmp/controller.yaml"

echo "[application-controller-gateway] Case 1: the policy selects the controller's Pods"
for key in app.kubernetes.io/name app.kubernetes.io/component; do
  want="$(yq "select(.kind == \"Deployment\") | .spec.template.metadata.labels[\"$key\"]" "$tmp/controller.yaml")"
  got="$(yq ".spec.endpointSelector.matchLabels[\"$key\"]" "$tmp/cnp.yaml")"
  [ -n "$want" ] && [ "$want" != "null" ] && [ "$got" = "$want" ] || fail "the policy selects $key=$got, the Deployment's Pods carry '$want'"
done
[ "$(yq '.spec.endpointSelector.matchLabels | length' "$tmp/cnp.yaml")" = "2" ] || fail "the selector names a label this test does not compare"

echo "[application-controller-gateway] Case 2: the nodes on 443 and 8443, world on 8443, nothing else"
[ "$(yq -o=json -I=0 '.spec.egress' "$tmp/cnp.yaml")" = '[{"toEntities":["host","remote-node"],"toPorts":[{"ports":[{"port":"443","protocol":"TCP"},{"port":"8443","protocol":"TCP"}]}]},{"toEntities":["world"],"toPorts":[{"ports":[{"port":"8443","protocol":"TCP"}]}]}]' ] || fail "egress is $(yq -o=json -I=0 '.spec.egress' "$tmp/cnp.yaml")"
[ "$(yq '.spec | has("ingress")' "$tmp/cnp.yaml")" = "false" ] || fail "the policy opens a way in"

echo "[application-controller-gateway] Case 3: no policy with the baseline policies off"
if helm template smoke "$chart_dir" --set security.baselineCnp.enabled=false --show-only "$policy" > "$tmp/off.yaml" 2> "$tmp/off.err"; then
  fail "the policy renders although security.baselineCnp.enabled is false"
fi
grep -q 'could not find template' "$tmp/off.err" || fail "the render failed for another reason: $(cat "$tmp/off.err")"

echo "PASS: the application-controller reaches its region's gateway and nothing wider"
