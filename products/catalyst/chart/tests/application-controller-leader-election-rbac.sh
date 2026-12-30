#!/usr/bin/env bash
# bp-catalyst-platform — the application-controller's replicas can elect their
# one writer.
#
# The controller runs on controller-runtime with leader election on: every
# replica tries to get, create and update the coordination.k8s.io Lease
# `application-controller.apps.openova.io` in the namespace LEADER_ELECT_NS
# names (the Pod's own namespace), and only the holder reconciles. Without one
# of the three verbs in that namespace the Lease API answers Forbidden, no
# replica ever becomes the writer and no Application is reconciled — a defect
# that passes every unit test and shows only on a cluster. So this gate renders
# the chart and asserts the effective grant:
#   1. a Role in the release namespace grants get, create and update on leases;
#   2. a RoleBinding binds that Role to the controller's ServiceAccount there;
#   3. the Deployment runs in that namespace as that ServiceAccount, passes
#      --leader-elect=true and sets LEADER_ELECT_NS from metadata.namespace.
# Case 4 runs the same checks on renders with one verb removed, the binding
# pointed at another ServiceAccount, LEADER_ELECT_NS fixed to another
# namespace, and on an empty render: each must fail, so the checks cannot
# pass vacuously.
#
# Usage: bash tests/application-controller-leader-election-rbac.sh [CHART_DIR]
set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
# The chart depends on platform/secrets-lib (SEC-216): build it into charts/ before the first render.
helm dependency build --skip-refresh "$CHART_DIR" > /dev/null
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

NS=catalyst-system
SA=catalyst-application-controller
ROLE=catalyst-application-controller-leader-election

cd "$CHART_DIR"
helm template le . --namespace "$NS" \
  --show-only templates/controllers/application-controller-leader-election-role.yaml > "$TMP/rbac.yaml"
helm template le . --namespace "$NS" \
  --show-only templates/controllers/application-controller-deployment.yaml > "$TMP/deploy.yaml"

check() { # <rbac yaml> <deployment yaml> -> 0 when the replicas can elect, else 1 with the reason on stderr
  local rbac="$1" deploy="$2" verbs want args
  yq ea 'select(.kind == "Role")' "$rbac" > "$TMP/role.yaml"
  yq ea 'select(.kind == "RoleBinding")' "$rbac" > "$TMP/binding.yaml"
  yq ea 'select(.kind == "Deployment")' "$deploy" > "$TMP/d.yaml"
  [ -s "$TMP/role.yaml" ] || { echo "the render holds no Role" >&2; return 1; }
  [ "$(yq '.metadata.name' "$TMP/role.yaml")" = "$ROLE" ] || { echo "the Role is not named $ROLE" >&2; return 1; }
  [ "$(yq '.metadata.namespace' "$TMP/role.yaml")" = "$NS" ] || { echo "the Role is not in the release namespace $NS" >&2; return 1; }
  verbs="$(yq '.rules[] | select(.apiGroups[] == "coordination.k8s.io") | select(.resources[] == "leases") | .verbs[]' "$TMP/role.yaml")"
  for want in get create update; do
    grep -qx "$want" <<<"$verbs" || { echo "the Role does not grant '$want' on coordination.k8s.io/leases (granted: $(tr '\n' ' ' <<<"$verbs"))" >&2; return 1; }
  done
  [ -s "$TMP/binding.yaml" ] || { echo "the render holds no RoleBinding" >&2; return 1; }
  [ "$(yq '.metadata.namespace' "$TMP/binding.yaml")" = "$NS" ] || { echo "the RoleBinding is not in $NS" >&2; return 1; }
  [ "$(yq '.roleRef.kind' "$TMP/binding.yaml")/$(yq '.roleRef.name' "$TMP/binding.yaml")" = "Role/$ROLE" ] || { echo "the RoleBinding does not bind the Role $ROLE" >&2; return 1; }
  [ "$(yq '.subjects[0].kind' "$TMP/binding.yaml")/$(yq '.subjects[0].namespace' "$TMP/binding.yaml")/$(yq '.subjects[0].name' "$TMP/binding.yaml")" = "ServiceAccount/$NS/$SA" ] \
    || { echo "the RoleBinding does not bind the ServiceAccount $NS/$SA" >&2; return 1; }
  [ -s "$TMP/d.yaml" ] || { echo "the render holds no Deployment" >&2; return 1; }
  [ "$(yq '.metadata.namespace' "$TMP/d.yaml")" = "$NS" ] || { echo "the Deployment is not in $NS" >&2; return 1; }
  [ "$(yq '.spec.template.spec.serviceAccountName' "$TMP/d.yaml")" = "$SA" ] || { echo "the Deployment does not run as $SA" >&2; return 1; }
  # Read the args into a variable first: `yq | grep -q` under pipefail fails
  # by chance when grep exits before yq has written everything (SIGPIPE).
  args="$(yq '.spec.template.spec.containers[] | select(.name == "controller") | .args[]' "$TMP/d.yaml")"
  grep -qx -- '--leader-elect=true' <<<"$args" || { echo "the controller does not run with --leader-elect=true" >&2; return 1; }
  [ "$(yq '.spec.template.spec.containers[] | select(.name == "controller") | .env[] | select(.name == "LEADER_ELECT_NS") | .valueFrom.fieldRef.fieldPath' "$TMP/d.yaml")" = metadata.namespace ] \
    || { echo "LEADER_ELECT_NS is not the Pod's own namespace: the Lease would live where the Role grants nothing" >&2; return 1; }
}

echo "[application-controller-leader-election] Cases 1-3: Role, RoleBinding and Deployment let the replicas elect one writer"
check "$TMP/rbac.yaml" "$TMP/deploy.yaml" || fail "the application-controller replicas cannot hold their Lease"

echo "[application-controller-leader-election] Case 4: the checks fail on a missing verb, another ServiceAccount, another Lease namespace and an empty render"
for verb in get create update; do
  yq ea "(select(.kind == \"Role\") | .rules[0].verbs) |= map(select(. != \"$verb\"))" "$TMP/rbac.yaml" > "$TMP/no-$verb.yaml"
  if check "$TMP/no-$verb.yaml" "$TMP/deploy.yaml" 2>/dev/null; then fail "the checks accept a Role without '$verb'"; fi
done
yq ea '(select(.kind == "RoleBinding") | .subjects[0].name) = "default"' "$TMP/rbac.yaml" > "$TMP/other-sa.yaml"
if check "$TMP/other-sa.yaml" "$TMP/deploy.yaml" 2>/dev/null; then fail "the checks accept a binding to another ServiceAccount"; fi
yq '(.spec.template.spec.containers[] | select(.name == "controller") | .env[] | select(.name == "LEADER_ELECT_NS")) = {"name": "LEADER_ELECT_NS", "value": "kube-system"}' "$TMP/deploy.yaml" > "$TMP/other-ns.yaml"
if check "$TMP/rbac.yaml" "$TMP/other-ns.yaml" 2>/dev/null; then fail "the checks accept a Lease namespace the Role does not cover"; fi
: > "$TMP/empty.yaml"
if check "$TMP/empty.yaml" "$TMP/deploy.yaml" 2>/dev/null; then fail "the checks accept an empty render"; fi

echo "[application-controller-leader-election] PASS"
