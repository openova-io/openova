#!/usr/bin/env bash
# bp-machine-operations: render test of the function test
# (templates/tests/function-test.yaml, docs/RUNBOOKS.md section 4.5).
#
#   T1  Switched on, the render passes scripts/check-function-test.py.
#   T2  The test reads the two controller Deployments of the release namespace
#       and the source catalyst-infra/nodes, with the verb get on exactly those
#       objects, and grants nothing outside the two namespaces.
#   T3  At the defaults, and with sources.nodes.enabled false, the test renders
#       nothing (check-function-test.py --absent).
#   T4  The bound T: the Pod's activeDeadlineSeconds is functionTest.timeoutSeconds,
#       300 without it, and the wait ends 60 seconds before T.
# Usage: bash tests/function-test-render.sh [CHART_DIR]. Exit 0 = pass.
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
CHECK="$(cd "$CHART_DIR/../../.." && pwd)/scripts/check-function-test.py"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }
on=(--set enabled=true --set image=registry.example/catalyst-api:test --set runner.image=registry.example/machine-runner@sha256:0
    --set evidence.endpoint=https://objects.example --set evidence.region=example-1)

cd "$CHART_DIR"
helm template machine-operations . --namespace machine-ops "${on[@]}" > "$TMP/on.yaml"
python3 "$CHECK" --chart bp-machine-operations --release machine-operations < "$TMP/on.yaml" || fail "T1: the function test breaks a rule of check-function-test.py"

helm template machine-operations . --namespace machine-ops "${on[@]}" --show-only templates/tests/function-test.yaml > "$TMP/test.yaml"
grants="$(yq ea '[select(.kind == "Role") | .metadata.namespace + ":" + .rules[0].apiGroups[0] + "/" + .rules[0].resources[0] + ":" + (.rules[0].resourceNames | join(",")) + ":" + (.rules[0].verbs | join(",")) + ":" + (.rules | length | tostring)] | join(" ")' "$TMP/test.yaml")"
[ "$grants" = "machine-ops:apps/deployments:machine-controller-inventory,machine-controller-operations:get:1 catalyst-infra:machines.openova.io/machinesources:nodes:get:1" ] \
  || fail "T2: the test Roles grant '$grants'"
[ "$(yq ea '[select(.kind == "RoleBinding") | .metadata.namespace + ":" + .subjects[0].namespace + "/" + .subjects[0].name] | join(" ")' "$TMP/test.yaml")" = "machine-ops:machine-ops/machine-operations-function-test catalyst-infra:machine-ops/machine-operations-function-test" ] \
  || fail "T2: the RoleBindings do not bind the test's service account in the two namespaces"
[ "$(yq ea '[select(.kind == "ClusterRole" or .kind == "ClusterRoleBinding")] | length' "$TMP/test.yaml")" = 0 ] || fail "T2: the test grants a cluster-wide right"
for path in /apis/apps/v1/namespaces/machine-ops/deployments/ /apis/machines.openova.io/v1alpha1/namespaces/catalyst-infra/machinesources/nodes; do
  grep -q -F "$path" "$TMP/test.yaml" || fail "T2: the test does not read $path"
done

helm template machine-operations . --namespace machine-ops > "$TMP/default.yaml"
python3 "$CHECK" --chart bp-machine-operations --release machine-operations --absent < "$TMP/default.yaml" || fail "T3: the test renders at the defaults"
helm template machine-operations . --namespace machine-ops "${on[@]}" --set sources.nodes.enabled=false > "$TMP/nosource.yaml"
python3 "$CHECK" --chart bp-machine-operations --release machine-operations --absent < "$TMP/nosource.yaml" || fail "T3: the test renders without the source nodes"
for bound in default:300 600:600; do
  set_t=(); [ "${bound%%:*}" = default ] || set_t=(--set "functionTest.timeoutSeconds=${bound%%:*}")
  T="${bound#*:}"
  helm template machine-operations . --namespace machine-ops "${on[@]}" "${set_t[@]}" --show-only templates/tests/function-test.yaml > "$TMP/t4.yaml"
  [ "$(yq ea 'select(.kind == "Pod") | .spec.activeDeadlineSeconds' "$TMP/t4.yaml")" = "$T" ] || fail "T4: with T $T the Pod's activeDeadlineSeconds is not $T"
  grep -q -F "deadline=\$(( \$(date +%s) + $((T - 60)) ))" "$TMP/t4.yaml" || fail "T4: with T $T the wait does not end at second $((T - 60))"
done
echo "function-test render: T1 to T4 hold"
