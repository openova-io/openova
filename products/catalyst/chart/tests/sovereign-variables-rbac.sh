#!/usr/bin/env bash
# sovereign-variables-rbac.sh — the organization-controller and the
# application-controller watch the Sovereign's variables document, and only
# that, and both are given the same origin registry.
#
#   1. The Role of each grants get, list and watch on configmaps, by name, for
#      the document the controller reads, in its namespace, and nothing else.
#      The name and the namespace are read from the controllers' own source
#      (core/controllers/pkg/upstream/upstream.go, Name and Namespace). Without
#      the watch the informer never syncs: every Organization and every
#      Application is held with RegistryUnknown and nothing is rendered.
#   2. The RoleBinding binds the Role to the controller's ServiceAccount in the
#      release namespace.
#   3. Both Deployments carry CATALYST_VCLUSTER_IMAGE_REGISTRY from the one
#      value controllers.organization.vclusterImageRegistry.
#   4. Vacuity: the case-1 assertion fails on each narrower or misplaced grant.
#
# helm and yq only.
set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
REPO_ROOT="$(cd "$CHART_DIR/../../.." && pwd)"
bash "$REPO_ROOT/scripts/helm-dep.sh" build "$CHART_DIR" > /dev/null
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
cd "$CHART_DIR"

UPSTREAM_GO="$REPO_ROOT/core/controllers/pkg/upstream/upstream.go"
# go_const <name>: the string value of the constant <name> in upstream.go.
go_const() {
  sed -n -E "s/^[[:space:]]+$1[[:space:]]+= \"([^\"]+)\"$/\\1/p" "$UPSTREAM_GO"
}
CM_NAME="$(go_const Name)"
CM_NS="$(go_const Namespace)"
if [ -z "$CM_NAME" ] || [ -z "$CM_NS" ]; then
  echo "FAIL: Name or Namespace not found in $UPSTREAM_GO: the test would compare nothing" >&2
  exit 1
fi

fail=0
# role_grants <rendered Role>: fail=0 when the Role is the namespaced read of
# $CM_NS/$CM_NAME and nothing else.
role_grants() {
  local file="$1"
  if [ "$(yq -r '.metadata.namespace' "$file")" != "$CM_NS" ]; then
    echo "FAIL: the Role is in the namespace '$(yq -r '.metadata.namespace' "$file")', the controller reads $CM_NS"
    fail=1
  fi
  if [ "$(yq -r '.rules | length' "$file")" != "1" ]; then
    echo "FAIL: the Role holds $(yq -r '.rules | length' "$file") rules, want exactly the one configmaps read"
    fail=1
  fi
  if [ "$(yq -r '(.rules[0].apiGroups // []) | join(",")' "$file")" != "" ] ||
     [ "$(yq -r '(.rules[0].resources // []) | join(",")' "$file")" != "configmaps" ] ||
     [ "$(yq -r '(.rules[0].verbs // []) | sort | join(",")' "$file")" != "get,list,watch" ]; then
    echo "FAIL: the Role's rule is not core configmaps get, list, watch: $(yq -o=json -I=0 '.rules[0]' "$file")"
    fail=1
  fi
  if [ "$(yq -r '(.rules[0].resourceNames // []) | join(",")' "$file")" != "$CM_NAME" ]; then
    echo "FAIL: the Role names '$(yq -r '(.rules[0].resourceNames // []) | join(",")' "$file")', want exactly $CM_NAME, the ConfigMap the controller watches"
    fail=1
  fi
}

for name in organization application; do
  helm template vars . --namespace catalyst-system \
    --show-only "templates/controllers/$name-controller-sovereign-variables-role.yaml" > "$TMP/$name.yaml"
  yq 'select(.kind == "Role")' "$TMP/$name.yaml" > "$TMP/$name-r.yaml"
  yq 'select(.kind == "RoleBinding")' "$TMP/$name.yaml" > "$TMP/$name-rb.yaml"

  echo "[sovereign-variables-rbac] Case 1, $name-controller: the Role grants get, list, watch on $CM_NS/$CM_NAME, nothing else"
  role_grants "$TMP/$name-r.yaml"

  echo "[sovereign-variables-rbac] Case 2, $name-controller: the RoleBinding binds the controller's ServiceAccount"
  if [ "$(yq -r '.metadata.namespace' "$TMP/$name-rb.yaml")" != "$CM_NS" ] ||
     [ "$(yq -r '.roleRef.kind + "/" + .roleRef.name' "$TMP/$name-rb.yaml")" != "Role/$(yq -r '.metadata.name' "$TMP/$name-r.yaml")" ] ||
     [ "$(yq -r '.subjects | length' "$TMP/$name-rb.yaml")" != "1" ] ||
     [ "$(yq -r '.subjects[0].kind + " " + .subjects[0].namespace + "/" + .subjects[0].name' "$TMP/$name-rb.yaml")" != "ServiceAccount catalyst-system/catalyst-$name-controller" ]; then
    echo "FAIL: the RoleBinding does not bind the Role to catalyst-system/catalyst-$name-controller: $(yq -o=json -I=0 '.' "$TMP/$name-rb.yaml")"
    fail=1
  fi

  echo "[sovereign-variables-rbac] Case 3, $name-controller: the origin registry is the one value"
  helm template vars . --namespace catalyst-system \
    --set controllers.organization.vclusterImageRegistry=origin.example.org \
    --show-only "templates/controllers/$name-controller-deployment.yaml" > "$TMP/$name-d.yaml"
  got="$(yq -r 'select(.kind == "Deployment") | .spec.template.spec.containers[0].env[] | select(.name == "CATALYST_VCLUSTER_IMAGE_REGISTRY") | .value' "$TMP/$name-d.yaml")"
  if [ "$got" != "origin.example.org" ]; then
    echo "FAIL: CATALYST_VCLUSTER_IMAGE_REGISTRY of $name-controller is '$got', want the value of controllers.organization.vclusterImageRegistry"
    fail=1
  fi
done

if [ "$fail" -ne 0 ]; then
  echo "sovereign-variables-rbac: FAILED"
  exit 1
fi

echo "[sovereign-variables-rbac] Case 4: vacuity, the case-1 assertion fails on each narrower or misplaced grant"
# must_fail <what> <yq edit> <message>: the case-1 assertion must fail on the
# edited Role, and for the reason named.
must_fail() {
  fail=0
  yq "$2" "$TMP/organization-r.yaml" > "$TMP/edited.yaml"
  role_grants "$TMP/edited.yaml" > "$TMP/vacuity.txt"
  if [ "$fail" -eq 0 ]; then
    echo "FAIL: the case-1 assertion passed on a Role with $1: it cannot fail" >&2
    exit 1
  fi
  if ! grep -qF -- "$3" "$TMP/vacuity.txt"; then
    echo "FAIL: the case-1 assertion failed on a Role with $1 for another reason: $(cat "$TMP/vacuity.txt")" >&2
    exit 1
  fi
  echo "  fails on: $1"
}
must_fail "another ConfigMap's name" '.rules[0].resourceNames = ["variables-old"]' "want exactly $CM_NAME"
must_fail "no resourceNames" 'del(.rules[0].resourceNames)' "want exactly $CM_NAME"
must_fail "get only" '.rules[0].verbs = ["get"]' "is not core configmaps get, list, watch"
must_fail "another namespace" '.metadata.namespace = "catalyst-system"' "the controller reads $CM_NS"
echo "sovereign-variables-rbac: PASS"
