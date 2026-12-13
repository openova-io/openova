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
#   T5  Coverage rule 14, exactly where the source cloud-account renders. With
#       sources.cloudAccount.enabled and provider.inventory: the render holds
#       the source, passes check-function-test.py, the Role of catalyst-infra
#       reads the sources nodes and cloud-account, and one ClusterRole grants
#       get on the ClusterProviderConfig cloud only. With
#       sources.cloudAccount.enabled and provider.inventory at its default: no
#       source, and the function test is the one of T2, without rule 14. The
#       rendered script, run against a stand-in curl that answers by URL (the
#       discovery path of opentofu.m.upbound.io/v1beta1, the status of the
#       object's path), fails "not judged" where that type is not served,
#       passes where the object is absent (404) or the source says
#       Complete=True, and fails where the source is absent, says
#       Complete=False, or the object is unreadable. Without the setting the
#       same script passes with the type not served and the source absent.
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

cover=(--set sources.cloudAccount.enabled=true --set provider.inventory=true --set sources.cloudAccount.provider=example
       --set sources.cloudAccount.cloudRegion=example-1 --set sources.cloudAccount.credentialFile=example_key)
helm template machine-operations . --namespace machine-ops "${on[@]}" "${cover[@]}" > "$TMP/cover.yaml"
python3 "$CHECK" --chart bp-machine-operations --release machine-operations < "$TMP/cover.yaml" || fail "T5: with rule 14 the function test breaks a rule of check-function-test.py"
helm template machine-operations . --namespace machine-ops "${on[@]}" "${cover[@]}" --show-only templates/tests/function-test.yaml > "$TMP/t5.yaml"
grants="$(yq ea '[select(.kind == "Role" or .kind == "ClusterRole") | .kind + ":" + (.metadata.namespace // "-") + ":" + .rules[0].apiGroups[0] + "/" + .rules[0].resources[0] + ":" + (.rules[0].resourceNames | join(",")) + ":" + (.rules[0].verbs | join(",")) + ":" + (.rules | length | tostring)] | join(" ")' "$TMP/t5.yaml")"
[ "$grants" = "ClusterRole:-:opentofu.m.upbound.io/clusterproviderconfigs:cloud:get:1 Role:machine-ops:apps/deployments:machine-controller-inventory,machine-controller-operations:get:1 Role:catalyst-infra:machines.openova.io/machinesources:nodes,cloud-account:get:1" ] \
  || fail "T5: with rule 14 the test grants '$grants'"
[ "$(yq ea '[select(.kind == "ClusterRoleBinding") | .roleRef.kind + "/" + .roleRef.name + ":" + ([.subjects[] | .kind + "/" + .namespace + "/" + .name] | join(","))] | join(" ")' "$TMP/t5.yaml")" = "ClusterRole/machine-operations-function-test:ServiceAccount/machine-ops/machine-operations-function-test" ] \
  || fail "T5: the ClusterRoleBinding does not bind only the test's service account to its ClusterRole"
nocap=(--set sources.cloudAccount.enabled=true --set sources.cloudAccount.provider=example
       --set sources.cloudAccount.cloudRegion=example-1 --set sources.cloudAccount.credentialFile=example_key)
helm template machine-operations . --namespace machine-ops "${on[@]}" "${nocap[@]}" > "$TMP/nocap.yaml"
helm template machine-operations . --namespace machine-ops "${on[@]}" "${nocap[@]}" --show-only templates/tests/function-test.yaml > "$TMP/t5-nocap.yaml"
src='[select(.kind == "MachineSource" and .metadata.name == "cloud-account")] | length'
[ "$(yq ea "$src" "$TMP/cover.yaml")" = 1 ] || fail "T5: with sources.cloudAccount.enabled and provider.inventory the render holds no source cloud-account"
[ "$(yq ea "$src" "$TMP/nocap.yaml")" = 0 ] || fail "T5: with sources.cloudAccount.enabled and no inventory capability the render holds the source cloud-account"
cmp -s "$TMP/test.yaml" "$TMP/t5-nocap.yaml" || fail "T5: with sources.cloudAccount.enabled and no inventory capability the function test is not the one of T2: rule 14 renders without the source"

# The stand-in curl answers by URL. For a status read (-w) the HTTP status
# FAKE_CPC of the ClusterProviderConfig cloud and 000 for any other path. For a
# body read the discovery document of opentofu.m.upbound.io/v1beta1 by FAKE_GRP
# (served: clusterproviderconfigs among its resources; other: the group without
# it; absent: not found), and the conditions of each object of its namespace,
# the source by FAKE_SRC; any other path is not found.
mkdir "$TMP/bin"
printf '%s\n' '#!/usr/bin/env bash' 'url="${*: -1}"' \
  'case " $* " in *" -w "*) [ "$url" = https://api.example:443/apis/opentofu.m.upbound.io/v1beta1/clusterproviderconfigs/cloud ] && printf "%s" "$FAKE_CPC" || printf 000; exit 0 ;; esac' \
  'if [ "$url" = https://api.example:443/apis/opentofu.m.upbound.io/v1beta1 ]; then case "$FAKE_GRP" in' \
  '  served) printf "{\"resources\":[{\"name\":\"providerconfigs\"},{\"name\":\"clusterproviderconfigs\"}]}\n" ;; other) printf "{\"resources\":[{\"name\":\"providerconfigs\"}]}\n" ;; *) exit 22 ;; esac; exit 0; fi' \
  'cond() { printf "{\"status\":{\"conditions\":[{\"type\":\"%s\",\"status\":\"%s\"}]}}\n" "$1" "$2"; }' \
  'case "$url" in */namespaces/machine-ops/deployments/*) cond Available True ;; */namespaces/catalyst-infra/machinesources/nodes) cond Ready True ;;' \
  '  */namespaces/catalyst-infra/machinesources/cloud-account) [ "$FAKE_SRC" = absent ] && exit 22; cond Complete "$FAKE_SRC" ;; *) exit 22 ;; esac' > "$TMP/bin/curl"
chmod +x "$TMP/bin/curl"
# run <render> <FAKE_GRP> <FAKE_CPC> <FAKE_SRC>: the output of the rendered script, with T 60 (no wait).
run() {
  yq ea 'select(.kind == "Pod") | .spec.containers[0].args[0]' "$1" > "$TMP/script.sh"
  PATH="$TMP/bin:$PATH" KUBERNETES_SERVICE_HOST=api.example KUBERNETES_SERVICE_PORT=443 FAKE_GRP="$2" FAKE_CPC="$3" FAKE_SRC="$4" \
    bash "$TMP/script.sh" 2> /dev/null || true
}
helm template machine-operations . --namespace machine-ops "${on[@]}" "${cover[@]}" --set functionTest.timeoutSeconds=60 --show-only templates/tests/function-test.yaml > "$TMP/run-on.yaml"
helm template machine-operations . --namespace machine-ops "${on[@]}" --set functionTest.timeoutSeconds=60 --show-only templates/tests/function-test.yaml > "$TMP/run-off.yaml"
for want in "run-on served 404 absent pass" "run-on served 200 True pass" "run-on served 200 False fail:Complete is False" \
            "run-on served 200 absent fail:Complete is absent or unreadable" "run-on served 403 True fail:unreadable (HTTP 403)" \
            "run-on other 404 absent fail:rule 14 not judged" "run-on absent 200 True fail:rule 14 not judged" "run-off absent 200 absent pass"; do
  read -r render grp cpc src expect <<< "$want"
  out="$(run "$TMP/$render.yaml" "$grp" "$cpc" "$src")"
  case "$expect" in
    pass) [[ "$out" == "FUNCTION-TEST pass "* ]] || fail "T5: $render with the type $grp, the object $cpc and the source $src does not pass: $out" ;;
    fail:*) [[ "$out" == "FUNCTION-TEST fail "*"${expect#fail:}"* ]] || fail "T5: $render with the type $grp, the object $cpc and the source $src does not fail with '${expect#fail:}': $out" ;;
  esac
done
echo "function-test render: T1 to T5 hold"
