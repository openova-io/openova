#!/usr/bin/env bash
# organization-ends.sh — the end of an Organization has a place to wait for the
# message bus, and an erasure awaits the services that are installed (SVC-673).
#
#   1. The ConfigMap the organization-controller writes its events into has the
#      name core/controllers/pkg/orgend reads, no `data` (an upgrade would take
#      the waiting entries back) and stays at an uninstall.
#   2. A Role lets the controller's ServiceAccount read and update this one
#      ConfigMap and nothing else, in the namespace the controller runs in.
#   3. Billing's Deployment names the two services a Sovereign may run without,
#      each with the host of a Service: the names its code accepts.
#
# helm and yq (plain index access) only.
set -euo pipefail

chart_dir="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
repo_root="$(cd "$chart_dir/../../.." && pwd)"
bash "$repo_root/scripts/helm-dep.sh" build "$chart_dir" > /dev/null

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

fail() { echo "FAIL: $1" >&2; exit 1; }
render() { local t="$1"; shift; helm template smoke "$chart_dir" --namespace catalyst-system --show-only "templates/$t" "$@"; }

render controllers/organization-controller-ends.yaml > "$tmp/ends.yaml"
render controllers/organization-controller-deployment.yaml | yq 'select(.kind == "Deployment")' > "$tmp/deploy.yaml"

echo "[organization-ends] Case 1: the outbox is there under the name the controller reads, without data"
want="$(sed -n 's/^.*ConfigMapName = "\(.*\)"$/\1/p' "$repo_root/core/controllers/pkg/orgend/orgend.go")"
[ -n "$want" ] || fail "orgend.go names no ConfigMapName: the case would compare nothing"
yq 'select(.kind == "ConfigMap")' "$tmp/ends.yaml" > "$tmp/cm.yaml"
[ "$(yq -r '.metadata.name' "$tmp/cm.yaml")" = "$want" ] || fail "the ConfigMap is not named $want"
[ "$(yq '.data' "$tmp/cm.yaml")" = "null" ] || fail "the ConfigMap is rendered with data: an upgrade would undo the entries"
[ "$(yq -r '.metadata.annotations["helm.sh/resource-policy"]' "$tmp/cm.yaml")" = "keep" ] || fail "an uninstall would delete the entries"

echo "[organization-ends] Case 2: the controller may read and update this one ConfigMap"
yq 'select(.kind == "Role")' "$tmp/ends.yaml" > "$tmp/role.yaml"
got="$(yq -o=json -I=0 '.rules' "$tmp/role.yaml")"
[ "$got" = "[{\"apiGroups\":[\"\"],\"resources\":[\"configmaps\"],\"resourceNames\":[\"$want\"],\"verbs\":[\"get\",\"list\",\"watch\",\"update\"]}]" ] || fail "the Role's rules are $got"
yq 'select(.kind == "RoleBinding")' "$tmp/ends.yaml" > "$tmp/binding.yaml"
[ "$(yq -r '.roleRef.name' "$tmp/binding.yaml")" = "$(yq -r '.metadata.name' "$tmp/role.yaml")" ] || fail "the binding names another Role"
[ "$(yq -r '.subjects[0].name' "$tmp/binding.yaml")" = "$(yq -r '.spec.template.spec.serviceAccountName' "$tmp/deploy.yaml")" ] || fail "the binding is not for the controller's ServiceAccount"
for f in cm role binding deploy; do
  [ "$(yq -r '.metadata.namespace' "$tmp/$f.yaml")" = "catalyst-system" ] || fail "$f lies outside the controller's namespace"
done

echo "[organization-ends] Case 3: billing knows which services of an erasure a Sovereign may lack"
got="$(render org-services/billing.yaml --set ingress.marketplace.enabled=true | yq -r 'select(.kind == "Deployment") | .spec.template.spec.containers[0].env[] | select(.name == "ERASURE_OPTIONAL_SERVICES") | .value')"
[ "$got" = "chargeback=chargeback.chargeback.svc.cluster.local,notification=notification.notification.svc.cluster.local" ] || fail "ERASURE_OPTIONAL_SERVICES is '$got'"

echo "organization-ends: PASS"
