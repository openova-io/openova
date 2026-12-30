#!/usr/bin/env bash
# org-realm-profile-rbac.sh — the organization-controller reads the realm
# profile ConfigMap the Keycloak chart renders, and only that.
#
#   1. The Role in the namespace keycloak grants `get` on configmaps, by name,
#      for every realm profile the Keycloak chart renders
#      (platform/keycloak/chart/templates/fapi-realm-profile.yaml), and nothing
#      else. The controller reads the ConfigMap keycloak/realm-profile-<name>
#      (per_org_realm.go); a name missing here passes every unit test (the
#      fake client grants everything) and is refused on a cluster.
#   2. The RoleBinding binds the Role to the organization-controller's
#      ServiceAccount in the release namespace.
#   3. No ClusterRole bound to that ServiceAccount, by a ClusterRoleBinding or
#      a RoleBinding, in any template of the chart, grants anything on
#      configmaps or on "*" in the core API group: the cluster-wide configmaps
#      rule was removed on purpose, the Role is the grant. The one exception is
#      the rule $GIT_CLIENTS of the controller's own ClusterRole, to the letter:
#      it finds the Git clients products declare (SVC-638), and only with
#      controllers.organization.gitClients.enabled. A bound ClusterRole
#      the chart does not render (a built-in such as `view`) cannot be judged
#      and fails.
#   4. Vacuity: the case-1 assertion fails on a render whose resourceNames lost
#      the profile.
#   5. Vacuity: the case-3 assertion fails on a render with `resources: ["*"]`
#      in the controller's ClusterRole, on one with a configmaps grant in a
#      second ClusterRole bound by its own ClusterRoleBinding, on one with a
#      RoleBinding to the built-in `view`, and on one whose exception of case 3
#      has a write verb.
#
# helm and yq only.
set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
REPO_ROOT="$(cd "$CHART_DIR/../../.." && pwd)"
bash "$REPO_ROOT/scripts/helm-dep.sh" build "$CHART_DIR" > /dev/null
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
cd "$CHART_DIR"

ROLE="templates/controllers/organization-controller-realm-profile-role.yaml"
KC_PROFILE="$REPO_ROOT/platform/keycloak/chart/templates/fapi-realm-profile.yaml"

helm template prd511 . --namespace catalyst-system --show-only "$ROLE" > "$TMP/role.yaml"
# With the Git clients on, the one exception of case 3 is in the render; the
# default (off) is judged as well and holds none.
helm template prd511 . --namespace catalyst-system > "$TMP/default.yaml"
helm template prd511 . --namespace catalyst-system --set controllers.organization.gitClients.enabled=true > "$TMP/all.yaml"
yq 'select(.kind == "Role")' "$TMP/role.yaml" > "$TMP/r.yaml"
yq 'select(.kind == "RoleBinding")' "$TMP/role.yaml" > "$TMP/rb.yaml"

# The name of the ConfigMap the Keycloak chart renders: the body of its
# `if keycloak.fapi.enabled` block, with the release namespace filled in.
sed -n '/^{{- if .Values.keycloak.fapi.enabled }}$/,/^{{- end }}$/p' "$KC_PROFILE" |
  sed -e '1d' -e '$d' -e 's/{{ .Release.Namespace }}/keycloak/' > "$TMP/kc-cm.yaml"
KC_NAME="$(yq -r '.metadata.name' "$TMP/kc-cm.yaml")"
case "$KC_NAME" in
  realm-profile-?*) ;;
  *) echo "FAIL: the Keycloak chart's realm profile ConfigMap is named '$KC_NAME', not realm-profile-<name>: the test would compare nothing" >&2
     exit 1 ;;
esac

fail=0
# role_grants <rendered Role>: 0 when the Role is the namespaced get of $KC_NAME.
role_grants() {
  local file="$1"
  if [ "$(yq -r '.metadata.namespace' "$file")" != "keycloak" ]; then
    echo "FAIL: the Role is in the namespace '$(yq -r '.metadata.namespace' "$file")', the controller reads keycloak"
    fail=1
  fi
  if [ "$(yq -r '.rules | length' "$file")" != "1" ]; then
    echo "FAIL: the Role holds $(yq -r '.rules | length' "$file") rules, want exactly the one configmaps get"
    fail=1
  fi
  if [ "$(yq -r '.rules[0].apiGroups | join(",")' "$file")" != "" ] ||
     [ "$(yq -r '.rules[0].resources | join(",")' "$file")" != "configmaps" ] ||
     [ "$(yq -r '.rules[0].verbs | join(",")' "$file")" != "get" ]; then
    echo "FAIL: the Role's rule is not core configmaps get: $(yq -o=json -I=0 '.rules[0]' "$file")"
    fail=1
  fi
  if ! yq -r '.rules[0].resourceNames[]' "$file" | grep -x -- "$KC_NAME" >/dev/null; then
    echo "FAIL: the Role does not name $KC_NAME, the ConfigMap the Keycloak chart renders: the controller's read is refused"
    fail=1
  fi
}

# The one cluster-wide grant on configmaps: finding the declared Git clients.
GIT_CLIENTS='{"apiGroups":[""],"resources":["configmaps"],"verbs":["list","watch"]}'

# cluster_grants <full render>: 0 when no ClusterRole bound to the controller's
# ServiceAccount grants configmaps or "*" in the core API group, $GIT_CLIENTS of
# its own ClusterRole aside.
cluster_grants() {
  local file="$1" names n rules
  # -N: without it yq prints a "---" between results from two documents,
  # read here as a ClusterRole's name.
  names="$(yq -N -r 'select(.kind == "ClusterRoleBinding" or .kind == "RoleBinding") | select(.roleRef.kind == "ClusterRole") | select((.subjects // []) | any_c(.kind == "ServiceAccount" and .namespace == "catalyst-system" and .name == "catalyst-organization-controller")) | .roleRef.name' "$file" | sort -u)"
  if [ -z "$names" ]; then
    echo "FAIL: no ClusterRole is bound to catalyst-system/catalyst-organization-controller: the case would test nothing"
    fail=1
    return
  fi
  for n in $names; do
    if [ "$(n="$n" yq -N -r 'select(.kind == "ClusterRole" and .metadata.name == strenv(n)) | .metadata.name' "$file")" != "$n" ]; then
      echo "FAIL: the ClusterRole $n is bound to the controller and the chart does not render it: its rules cannot be judged"
      fail=1
      continue
    fi
    # A regular expression, not ==: yq's == reads "*" as a wildcard that
    # matches every string.
    rules="$(n="$n" yq -N -o=json -I=0 'select(.kind == "ClusterRole" and .metadata.name == strenv(n)) | .rules[] | select((.apiGroups // []) | any_c(test("^(|\\*)$"))) | select((.resources // []) | any_c(test("^(configmaps|\\*)$")))' "$file")"
    if [ "$n" = "catalyst-organization-controller" ]; then
      rules="$(grep -vxF -- "$GIT_CLIENTS" <<<"$rules" || true)"
    fi
    if [ -n "$rules" ]; then
      echo "FAIL: the ClusterRole $n, bound to the controller, grants configmaps cluster-wide: $rules; the namespaced Role is the grant"
      fail=1
    else
      echo "  judged: ClusterRole $n"
    fi
  done
}

echo "[org-realm-profile-rbac] Case 1: the Role grants get on $KC_NAME in keycloak, nothing else"
role_grants "$TMP/r.yaml"

echo "[org-realm-profile-rbac] Case 2: the RoleBinding binds the organization-controller's ServiceAccount"
if [ "$(yq -r '.metadata.namespace' "$TMP/rb.yaml")" != "keycloak" ] ||
   [ "$(yq -r '.roleRef.kind + "/" + .roleRef.name' "$TMP/rb.yaml")" != "Role/$(yq -r '.metadata.name' "$TMP/r.yaml")" ] ||
   [ "$(yq -r '.subjects | length' "$TMP/rb.yaml")" != "1" ] ||
   [ "$(yq -r '.subjects[0].kind + " " + .subjects[0].namespace + "/" + .subjects[0].name' "$TMP/rb.yaml")" != "ServiceAccount catalyst-system/catalyst-organization-controller" ]; then
  echo "FAIL: the RoleBinding does not bind the Role to catalyst-system/catalyst-organization-controller: $(yq -o=json -I=0 '.' "$TMP/rb.yaml")"
  fail=1
fi

echo "[org-realm-profile-rbac] Case 3: no ClusterRole bound to the controller grants configmaps or \"*\", the list and watch of declared Git clients aside"
cluster_grants "$TMP/all.yaml"
cluster_grants "$TMP/default.yaml"
got="$(yq -N -o=json -I=0 'select(.kind == "ClusterRole" and .metadata.name == "catalyst-organization-controller") | [.rules[] | select((.resources // []) | any_c(. == "configmaps"))]' "$TMP/default.yaml")"
if [ "$got" != "[]" ]; then
  echo "FAIL: with the Git clients off the controller's ClusterRole grants configmaps: $got"
  fail=1
fi

if [ "$fail" -ne 0 ]; then
  echo "org-realm-profile-rbac: FAILED"
  exit 1
fi

echo "[org-realm-profile-rbac] Case 4: vacuity, the case-1 assertion fails without the profile's name"
yq '.rules[0].resourceNames = ["realm-profile-other"]' "$TMP/r.yaml" > "$TMP/stripped.yaml"
role_grants "$TMP/stripped.yaml" > "$TMP/vacuity.txt"
if [ "$fail" -eq 0 ]; then
  echo "FAIL: the case-1 assertion passed on a Role that does not name $KC_NAME: it cannot fail" >&2
  exit 1
fi

echo "[org-realm-profile-rbac] Case 5: vacuity, the case-3 assertion fails on each wider grant"
# must_fail <what> <render> <message>: the case-3 assertion must fail on the
# render, and for the reason named, not for another one.
must_fail() {
  fail=0
  cluster_grants "$2" > "$TMP/vacuity.txt"
  if [ "$fail" -eq 0 ]; then
    echo "FAIL: the case-3 assertion passed on a render with $1: it cannot fail" >&2
    exit 1
  fi
  if ! grep -qF -- "$3" "$TMP/vacuity.txt"; then
    echo "FAIL: the case-3 assertion failed on a render with $1 for another reason: $(cat "$TMP/vacuity.txt")" >&2
    exit 1
  fi
  echo "  fails on: $1"
}
SA_SUBJECT='[{"kind": "ServiceAccount", "name": "catalyst-organization-controller", "namespace": "catalyst-system"}]'
yq '(select(.kind == "ClusterRole" and .metadata.name == "catalyst-organization-controller") | .rules) += [{"apiGroups": [""], "resources": ["*"], "verbs": ["get"]}]' \
  "$TMP/all.yaml" > "$TMP/star.yaml"
must_fail 'resources: ["*"] in the controller'"'"'s ClusterRole' "$TMP/star.yaml" \
  'ClusterRole catalyst-organization-controller, bound to the controller, grants configmaps cluster-wide: {"apiGroups":[""],"resources":["*"]'
yq '(select(.kind == "ClusterRole" and .metadata.name == "catalyst-organization-controller") | .rules[] | select(.resources[0] == "configmaps") | .verbs) += ["create"]' \
  "$TMP/all.yaml" > "$TMP/write.yaml"
must_fail 'a write verb in the rule that finds the declared Git clients' "$TMP/write.yaml" \
  'grants configmaps cluster-wide: {"apiGroups":[""],"resources":["configmaps"],"verbs":["list","watch","create"]}'
cat "$TMP/all.yaml" - > "$TMP/other.yaml" <<EOF
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: catalyst-organization-controller-extra
rules:
  - apiGroups: [""]
    resources: ["configmaps"]
    verbs: ["get"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: catalyst-organization-controller-extra
roleRef: {"apiGroup": "rbac.authorization.k8s.io", "kind": "ClusterRole", "name": "catalyst-organization-controller-extra"}
subjects: $SA_SUBJECT
EOF
must_fail "a configmaps grant in a second ClusterRole bound by its own ClusterRoleBinding" "$TMP/other.yaml" \
  'ClusterRole catalyst-organization-controller-extra, bound to the controller, grants configmaps cluster-wide'
cat "$TMP/all.yaml" - > "$TMP/view.yaml" <<EOF
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: catalyst-organization-controller-view
  namespace: keycloak
roleRef: {"apiGroup": "rbac.authorization.k8s.io", "kind": "ClusterRole", "name": "view"}
subjects: $SA_SUBJECT
EOF
must_fail "a RoleBinding to the built-in view ClusterRole" "$TMP/view.yaml" \
  'ClusterRole view is bound to the controller and the chart does not render it'
echo "org-realm-profile-rbac: PASS"
