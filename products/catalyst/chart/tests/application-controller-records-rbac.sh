#!/usr/bin/env bash
# bp-catalyst-platform: the application-controller can read the records of the
# Applications (ADR-0078), and only read them, in the namespace catalyst-api
# keeps them in.
#   1. one Role in the release namespace grants exactly get on configmaps;
#   2. a RoleBinding binds it to the controller's ServiceAccount there;
#   3. the controller looks in its own namespace, and catalyst-api writes in
#      its own: both are the release namespace.
# Case 4: the same checks fail on a render without the verb, with a further
# one, bound to another ServiceAccount, and on an empty one.
#
# Usage: bash tests/application-controller-records-rbac.sh [CHART_DIR]
set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
helm dependency build --skip-refresh "$CHART_DIR" > /dev/null
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

NS=catalyst-system
SA=catalyst-application-controller
ROLE=catalyst-application-controller-application-records

cd "$CHART_DIR"
helm template r . --namespace "$NS" --show-only templates/controllers/application-controller-application-records-role.yaml > "$TMP/rbac.yaml"
helm template r . --namespace "$NS" --show-only templates/controllers/application-controller-deployment.yaml > "$TMP/controller.yaml"
helm template r . --namespace "$NS" --show-only templates/api-deployment.yaml > "$TMP/api.yaml"

check() { # <rbac yaml> -> 0 when the grant is the one wanted
  local role binding
  role="$(yq ea 'select(.kind == "Role") | [.metadata.namespace, .metadata.name, (.rules | length), .rules[0].apiGroups[0], (.rules[0].resources | join("+")), (.rules[0].verbs | join("+"))] | join("/")' "$1")"
  [ "$role" = "$NS/$ROLE/1//configmaps/get" ] || { echo "the Role is '$role'" >&2; return 1; }
  binding="$(yq ea 'select(.kind == "RoleBinding") | [.metadata.namespace, .roleRef.kind, .roleRef.name, (.subjects | length), .subjects[0].kind, .subjects[0].namespace, .subjects[0].name] | join("/")' "$1")"
  [ "$binding" = "$NS/Role/$ROLE/1/ServiceAccount/$NS/$SA" ] || { echo "the RoleBinding is '$binding'" >&2; return 1; }
}

own() { # <deployment yaml> <env name> -> the namespace field the variable is read from
  yq ea "select(.kind == \"Deployment\") | .spec.template.spec.containers[].env[] | select(.name == \"$2\") | .valueFrom.fieldRef.fieldPath" "$1"
}

echo "[application-records] Cases 1-2: the controller may read the records and nothing more"
check "$TMP/rbac.yaml" || fail "the application-controller cannot read the records of the Applications, or may do more"

echo "[application-records] Case 3: both sides mean the release namespace"
[ "$(own "$TMP/controller.yaml" LEADER_ELECT_NS)" = metadata.namespace ] || fail "the controller does not look in its own namespace"
[ "$(own "$TMP/api.yaml" CATALYST_INSTALL_VAULT_NAMESPACE)" = metadata.namespace ] || fail "catalyst-api does not write in its own namespace"
for f in controller api; do # a Deployment that names none goes into the release namespace
  [ "$(yq ea "select(.kind == \"Deployment\") | .metadata.namespace // \"$NS\"" "$TMP/$f.yaml")" = "$NS" ] || fail "the Deployment of $f is not in $NS"
done

echo "[application-records] Case 4: the checks fail on another grant"
yq ea '(select(.kind == "Role") | .rules[0].verbs) = []' "$TMP/rbac.yaml" > "$TMP/none.yaml"
yq ea '(select(.kind == "Role") | .rules[0].verbs) = ["get", "update"]' "$TMP/rbac.yaml" > "$TMP/more.yaml"
yq ea '(select(.kind == "RoleBinding") | .subjects[0].name) = "default"' "$TMP/rbac.yaml" > "$TMP/other.yaml"
: > "$TMP/empty.yaml"
for f in none more other empty; do
  if check "$TMP/$f.yaml" 2>/dev/null; then fail "the checks accept the render '$f'"; fi
done

echo "[application-records] PASS"
