#!/usr/bin/env bash
# org-commerce-offer-rbac.sh — the organization-controller watches the
# committed commerce offer ConfigMap, and only that.
#
#   1. The Role grants get, list and watch on configmaps, by name, for the
#      ConfigMap the controller reads, in the namespace it reads it from, and
#      nothing else. The name and the namespace are read from the controller's
#      own source (core/controllers/pkg/offer/offer.go, ConfigMapName and
#      ConfigMapNamespace), not typed here: a renamed ConfigMap passes every
#      unit test (the fake client grants everything) and is refused on a
#      cluster, where the informer never syncs and every Organization stays
#      Ready=False with OfferUnknown.
#   2. The RoleBinding binds the Role to the organization-controller's
#      ServiceAccount in the release namespace.
#   3. Vacuity: the case-1 assertion fails on a render whose resourceNames lost
#      the name, on one without `watch`, and on one in another namespace.
#
# That no ClusterRole bound to the controller grants more on configmaps than the
# list and watch of the declared Git clients is held by
# org-realm-profile-rbac.sh, case 3.
#
# helm and yq only.
set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
REPO_ROOT="$(cd "$CHART_DIR/../../.." && pwd)"
bash "$REPO_ROOT/scripts/helm-dep.sh" build "$CHART_DIR" > /dev/null
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
cd "$CHART_DIR"

ROLE="templates/controllers/organization-controller-offer-role.yaml"
OFFER_GO="$REPO_ROOT/core/controllers/pkg/offer/offer.go"

# go_const <name>: the string value of the constant <name> in offer.go.
go_const() {
  sed -n -E "s/^[[:space:]]+$1[[:space:]]+= \"([^\"]+)\"$/\\1/p" "$OFFER_GO"
}
CM_NAME="$(go_const ConfigMapName)"
CM_NS="$(go_const ConfigMapNamespace)"
if [ -z "$CM_NAME" ] || [ -z "$CM_NS" ]; then
  echo "FAIL: ConfigMapName or ConfigMapNamespace not found in $OFFER_GO: the test would compare nothing" >&2
  exit 1
fi

helm template bss103 . --namespace catalyst-system --show-only "$ROLE" > "$TMP/role.yaml"
yq 'select(.kind == "Role")' "$TMP/role.yaml" > "$TMP/r.yaml"
yq 'select(.kind == "RoleBinding")' "$TMP/role.yaml" > "$TMP/rb.yaml"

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

echo "[org-commerce-offer-rbac] Case 1: the Role grants get, list, watch on $CM_NS/$CM_NAME, nothing else"
role_grants "$TMP/r.yaml"

echo "[org-commerce-offer-rbac] Case 2: the RoleBinding binds the organization-controller's ServiceAccount"
if [ "$(yq -r '.metadata.namespace' "$TMP/rb.yaml")" != "$CM_NS" ] ||
   [ "$(yq -r '.roleRef.kind + "/" + .roleRef.name' "$TMP/rb.yaml")" != "Role/$(yq -r '.metadata.name' "$TMP/r.yaml")" ] ||
   [ "$(yq -r '.subjects | length' "$TMP/rb.yaml")" != "1" ] ||
   [ "$(yq -r '.subjects[0].kind + " " + .subjects[0].namespace + "/" + .subjects[0].name' "$TMP/rb.yaml")" != "ServiceAccount catalyst-system/catalyst-organization-controller" ]; then
  echo "FAIL: the RoleBinding does not bind the Role to catalyst-system/catalyst-organization-controller: $(yq -o=json -I=0 '.' "$TMP/rb.yaml")"
  fail=1
fi

if [ "$fail" -ne 0 ]; then
  echo "org-commerce-offer-rbac: FAILED"
  exit 1
fi

echo "[org-commerce-offer-rbac] Case 3: vacuity, the case-1 assertion fails on each narrower or misplaced grant"
# must_fail <what> <yq edit> <message>: the case-1 assertion must fail on the
# edited Role, and for the reason named.
must_fail() {
  fail=0
  yq "$2" "$TMP/r.yaml" > "$TMP/edited.yaml"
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
must_fail "another ConfigMap's name" '.rules[0].resourceNames = ["commerce-offer-old"]' "want exactly $CM_NAME"
must_fail "no resourceNames" 'del(.rules[0].resourceNames)' "want exactly $CM_NAME"
must_fail "get and list only" '.rules[0].verbs = ["get", "list"]' "is not core configmaps get, list, watch"
must_fail "another namespace" '.metadata.namespace = "flux-system"' "the controller reads $CM_NS"
echo "org-commerce-offer-rbac: PASS"
