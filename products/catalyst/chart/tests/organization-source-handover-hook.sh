#!/usr/bin/env bash
# bp-catalyst-platform — the retired org-tenants source is handed over before
# the upgrade deletes it (CTL-208).
#
# The chart no longer renders flux-system/org-tenants. When Helm deletes the
# Kustomization the previous release applied, kustomize-controller's finalizer
# deletes every object of its inventory unless the stored spec says prune=false
# or suspend=true. So a pre-upgrade hook must store both and wait before any
# other change of the release. This gate renders the chart and asserts:
#   1. the chart renders no Kustomization org-tenants and no GitRepository
#      openova-org-tenants, even with the marketplace and a Sovereign name set;
#   2. the hook Job is a pre-upgrade hook only (on install there is no source),
#      with the lowest weight of every pre-upgrade hook of the chart except its
#      own three rights objects (4);
#   3. it runs the organization-controller's own image with the subcommand
#      release-org-tenants-source and no command override, restartPolicy Never;
#   4. it runs as a ServiceAccount of its own, and its rights are exactly one
#      Role in flux-system with one rule: get, patch and watch on
#      kustomize.toolkit.fluxcd.io kustomizations, resourceNames [org-tenants];
#      one RoleBinding binds that Role to that ServiceAccount, and no other
#      binding names it; the ServiceAccount, Role and RoleBinding are
#      pre-upgrade hooks of a weight below the Job's, so they exist first.
# Case 5 runs the same checks on renders with the weight raised, pre-install
# added, the subcommand renamed, a verb added, the resourceNames removed, the
# Job put back on the controller's ServiceAccount, a rights hook not below the
# Job, a ClusterRoleBinding added for the hook, the retired Kustomization put
# back, and on an empty render: each must fail, so the checks cannot pass
# vacuously.
#
# Usage: bash tests/organization-source-handover-hook.sh [CHART_DIR]
set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
# The chart depends on platform/secrets-lib (SEC-216): build it into charts/ before the first render.
helm dependency build --skip-refresh "$CHART_DIR" > /dev/null
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

NS=catalyst-system
CTRL=catalyst-organization-controller
JOB=catalyst-organization-controller-source-handover
HOOKSA="$JOB"
WANT_RULES='[{"apiGroups":["kustomize.toolkit.fluxcd.io"],"resources":["kustomizations"],"resourceNames":["org-tenants"],"verbs":["get","patch","watch"]}]'

cd "$CHART_DIR"
helm template sh . --namespace "$NS" \
  --set ingress.marketplace.enabled=true --set global.sovereignFQDN=t07.omani.works > "$TMP/all.yaml"

check() { # <full render> -> 0 when the hand-over holds, else 1 with the reason on stderr
  local r="$1" job="$TMP/job.yaml" ours min img dimg rules n kind w bind subj
  [ -s "$r" ] || { echo "the render is empty" >&2; return 1; }
  [ -z "$(yq ea 'select(.kind == "Kustomization" and .metadata.name == "org-tenants") | .metadata.name' "$r")" ] \
    || { echo "the chart still renders the Kustomization org-tenants" >&2; return 1; }
  [ -z "$(yq ea 'select(.kind == "GitRepository" and .metadata.name == "openova-org-tenants") | .metadata.name' "$r")" ] \
    || { echo "the chart still renders the GitRepository openova-org-tenants" >&2; return 1; }
  yq ea "select(.kind == \"Job\" and .metadata.name == \"$JOB\")" "$r" > "$job"
  [ -s "$job" ] || { echo "the render holds no Job $JOB" >&2; return 1; }
  [ "$(yq '.metadata.annotations["helm.sh/hook"]' "$job")" = "pre-upgrade" ] \
    || { echo "the Job is not a pre-upgrade-only hook (hook: $(yq '.metadata.annotations["helm.sh/hook"]' "$job"))" >&2; return 1; }
  ours="$(yq '.metadata.annotations["helm.sh/hook-weight"]' "$job")"
  min="$(yq ea "select(.metadata.annotations[\"helm.sh/hook\"] | test(\"pre-upgrade\")) | select(.metadata.name != \"$JOB\") | .metadata.annotations[\"helm.sh/hook-weight\"] // \"0\"" "$r" | sort -n | sed -n 1p)"
  [ -n "$min" ] || min=0
  [ "$ours" -lt "$min" ] || { echo "the Job's weight $ours is not below every other pre-upgrade hook (lowest other: $min)" >&2; return 1; }
  [ "$(yq '.spec.template.spec.containers[0].args[0]' "$job")" = "release-org-tenants-source" ] \
    || { echo "the Job does not run the subcommand release-org-tenants-source" >&2; return 1; }
  [ "$(yq '.spec.template.spec.containers[0].command' "$job")" = "null" ] \
    || { echo "the Job overrides the image's entrypoint" >&2; return 1; }
  [ "$(yq '.spec.template.spec.restartPolicy' "$job")" = "Never" ] || { echo "the Job's restartPolicy is not Never" >&2; return 1; }
  img="$(yq '.spec.template.spec.containers[0].image' "$job")"
  dimg="$(yq ea "select(.kind == \"Deployment\" and .metadata.name == \"$CTRL\") | .spec.template.spec.containers[0].image" "$r")"
  [ -n "$img" ] && [ "$img" = "$dimg" ] || { echo "the Job's image '$img' is not the controller's image '$dimg'" >&2; return 1; }
  [ "$(yq '.spec.template.spec.serviceAccountName' "$job")" = "$HOOKSA" ] || { echo "the Job does not run as its own ServiceAccount $HOOKSA" >&2; return 1; }
  # 4. Exactly these rights, and every rights object a hook made before the Job.
  rules="$(yq ea -o=json -I=0 "select(.kind == \"Role\" and .metadata.name == \"$HOOKSA\" and .metadata.namespace == \"flux-system\") | .rules" "$r")"
  [ "$rules" = "$WANT_RULES" ] || { echo "the hook's Role in flux-system grants '$rules', want exactly '$WANT_RULES'" >&2; return 1; }
  bind="$(yq ea -o=json -I=0 "select(.kind == \"RoleBinding\" and .metadata.name == \"$HOOKSA\" and .metadata.namespace == \"flux-system\") | [.roleRef, .subjects]" "$r")"
  [ "$bind" = "[{\"apiGroup\":\"rbac.authorization.k8s.io\",\"kind\":\"Role\",\"name\":\"$HOOKSA\"},[{\"kind\":\"ServiceAccount\",\"name\":\"$HOOKSA\",\"namespace\":\"$NS\"}]]" ] \
    || { echo "the hook's RoleBinding is '$bind', want the Role $HOOKSA bound to $NS/$HOOKSA only" >&2; return 1; }
  n="$(yq ea "[select(.kind == \"RoleBinding\" or .kind == \"ClusterRoleBinding\") | select(.subjects[] | (.kind == \"ServiceAccount\" and .name == \"$HOOKSA\"))] | length" "$r")"
  [ "$n" = "1" ] || { echo "$n bindings name the hook's ServiceAccount, want the one RoleBinding" >&2; return 1; }
  for kind in ServiceAccount Role RoleBinding; do
    subj="select(.kind == \"$kind\" and .metadata.name == \"$HOOKSA\")"
    [ "$(yq ea "$subj | .metadata.annotations[\"helm.sh/hook\"]" "$r")" = "pre-upgrade" ] \
      || { echo "the hook's $kind is not a pre-upgrade hook" >&2; return 1; }
    w="$(yq ea "$subj | .metadata.annotations[\"helm.sh/hook-weight\"] // \"0\"" "$r")"
    [ "$w" -lt "$ours" ] || { echo "the hook's $kind has weight $w, not below the Job's $ours" >&2; return 1; }
  done
  [ "$(yq ea "select(.kind == \"ServiceAccount\" and .metadata.name == \"$HOOKSA\") | .metadata.namespace" "$r")" = "$NS" ] \
    || { echo "the hook's ServiceAccount is not in the release namespace $NS" >&2; return 1; }
  return 0
}

check "$TMP/all.yaml" || fail "the rendered chart does not hand the retired source over (see above)"
echo "ok: the hook $JOB, as $HOOKSA with get/patch/watch on org-tenants only, stores prune=false and suspend=true before the upgrade deletes org-tenants"

# 5. Negative cases: each mutation must make check fail.
sel="select(.kind == \"Job\" and .metadata.name == \"$JOB\")"
role="select(.kind == \"Role\" and .metadata.name == \"$HOOKSA\")"
mutate() { yq ea "$1" "$TMP/all.yaml" > "$TMP/m.yaml"; }
expect_fail() { # <what>
  if check "$TMP/m.yaml" 2> "$TMP/why"; then fail "the check passed on a render where $1"; fi
  echo "ok: caught: $1 ($(cat "$TMP/why"))"
}
mutate "($sel | .metadata.annotations[\"helm.sh/hook-weight\"]) = \"20\""; expect_fail "the hook runs after the other pre-upgrade hooks"
mutate "($sel | .metadata.annotations[\"helm.sh/hook\"]) = \"pre-install,pre-upgrade\""; expect_fail "the hook also runs on install"
mutate "($sel | .spec.template.spec.containers[0].args[0]) = \"release\""; expect_fail "the subcommand is renamed"
mutate "($role | .rules[0].verbs) |= . + [\"list\"]"; expect_fail "the Role grants a verb more"
mutate "($role | .rules[0].verbs) |= map(select(. != \"patch\"))"; expect_fail "the patch verb is gone"
mutate "($role | .rules[0]) |= del(.resourceNames)"; expect_fail "the Role grants every Kustomization"
mutate "($sel | .spec.template.spec.serviceAccountName) = \"$CTRL\""; expect_fail "the Job runs as the controller's ServiceAccount"
mutate "($role | .metadata.annotations[\"helm.sh/hook-weight\"]) = \"-10\""; expect_fail "the Role is not made before the Job"
yq ea '.' "$TMP/all.yaml" > "$TMP/m.yaml"
printf -- '---\napiVersion: rbac.authorization.k8s.io/v1\nkind: ClusterRoleBinding\nmetadata:\n  name: x\nroleRef:\n  apiGroup: rbac.authorization.k8s.io\n  kind: ClusterRole\n  name: cluster-admin\nsubjects:\n  - kind: ServiceAccount\n    name: %s\n    namespace: %s\n' "$HOOKSA" "$NS" >> "$TMP/m.yaml"
expect_fail "a ClusterRoleBinding gives the hook more"
yq ea '.' "$TMP/all.yaml" > "$TMP/m.yaml"
printf -- '---\napiVersion: kustomize.toolkit.fluxcd.io/v1\nkind: Kustomization\nmetadata:\n  name: org-tenants\n  namespace: flux-system\n' >> "$TMP/m.yaml"
expect_fail "the retired Kustomization is rendered again"
: > "$TMP/m.yaml"; expect_fail "the render is empty"
echo "PASS: organization-source-handover-hook"
