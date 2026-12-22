#!/usr/bin/env bash
# bp-catalyst-platform: catalyst-api may impersonate one user, the registered
# owner of the Sovereign, and no other identity.
#
# The console's pod shell is dialed as the signed-in owner
# (internal/execdial), so catalyst-api needs the verb impersonate. RBAC reads a
# rule without resourceNames as every name, and a rule on groups would admit
# system:masters. So, over the whole render:
#
#   1. with an owner, one rule holds impersonate: the user oidc:<owner>, in the
#      ClusterRole catalyst-api-exec-impersonate;
#   2. one ClusterRoleBinding refers to that role, and its one subject is the
#      ServiceAccount of catalyst-api in the release namespace;
#   3. without an owner (empty or blank) no rule holds impersonate;
#   4. an owner whose e-mail is spelled system:masters is still a user of the
#      prefix oidc:.
#
# Each rule is proven able to fail on a changed copy of the render.
#
# Usage: bash tests/exec-impersonate-rbac.sh [CHART_DIR]   (yq v4, helm v3)
set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
# The chart depends on platform/secrets-lib (SEC-216): build it into charts/ before the first render.
helm dependency build --skip-refresh "$CHART_DIR" > /dev/null
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
OWNER=owner@example.test
NAME=catalyst-api-exec-impersonate

render() { # <file> <owner>
  helm template execgate "$CHART_DIR" --namespace catalyst-system --set-string "sovereign.orgEmail=$2" > "$1" 2> "$TMP/err" \
    || { echo "FAIL: helm template errored:"; tail -n 5 "$TMP/err"; exit 1; }
}

# Every rule that holds impersonate (or every verb on an identity), one line each: role, resources, names.
RULES='select(.kind == "ClusterRole" or .kind == "Role") | .metadata.name as $n | .rules[]?
  | select((.verbs // []) | (contains(["impersonate"]) or contains(["*"])))
  | select(((.verbs // []) | contains(["impersonate"])) or ((.resources // []) | (contains(["*"]) or contains(["users"]) or contains(["groups"]) or contains(["serviceaccounts"]))))
  | $n + " " + ((.apiGroups // []) | join(",")) + "/" + ((.resources // []) | join(",")) + " " + ((.verbs // []) | join(",")) + " " + ((.resourceNames // ["ANY"]) | join(","))'
BINDS='select((.kind == "ClusterRoleBinding" or .kind == "RoleBinding") and .roleRef.name == "'"$NAME"'")
  | .kind + " " + ((.subjects // []) | map(.kind + ":" + (.namespace // "") + "/" + .name) | join(","))'
q() { yq -N e "$1" "$2" 2> /dev/null | sed '/^$/d;/^---$/d' || true; }

judge() { # <render> <owner, empty for none>; prints what is wrong
  local rules binds want=""
  rules="$(q "$RULES" "$1")"
  binds="$(q "$BINDS" "$1")"
  [ -z "$2" ] || want="$NAME /users impersonate oidc:$2"
  [ "$rules" = "$want" ] || echo "impersonate is held by [$rules], want [$want]"
  want=""
  [ -z "$2" ] || want="ClusterRoleBinding ServiceAccount:catalyst-system/catalyst-api-cutover-driver"
  [ "$binds" = "$want" ] || echo "the role is bound by [$binds], want [$want]"
}
expect_good() { # <label> <render> <owner>
  local out; out="$(judge "$2" "$3")"
  [ -z "$out" ] || { echo "FAIL: $1: $out"; exit 1; }
  echo "  ok   — $1"
}

render "$TMP/owner.yaml" "$OWNER"
[ "$(q 'select(.kind == "ClusterRole" and .metadata.name == "catalyst-api-cutover-driver") | .metadata.name' "$TMP/owner.yaml")" = catalyst-api-cutover-driver ] \
  || { echo "FAIL: the render has no ClusterRole of catalyst-api: the test would judge nothing"; exit 1; }
expect_good "the one identity catalyst-api may impersonate is the user oidc:$OWNER" "$TMP/owner.yaml" "$OWNER"
render "$TMP/none.yaml" ""
expect_good "no registered owner: nothing may be impersonated" "$TMP/none.yaml" ""
render "$TMP/blank.yaml" "  "
expect_good "a blank owner: nothing may be impersonated" "$TMP/blank.yaml" ""
render "$TMP/system.yaml" "system:masters"
expect_good "an owner spelled system:masters is the user oidc:system:masters, never the group" "$TMP/system.yaml" "system:masters"

mutant() { # <label> <yq edit>
  yq e "$2" "$TMP/owner.yaml" > "$TMP/mutant.yaml"
  [ -n "$(judge "$TMP/mutant.yaml" "$OWNER")" ] || { echo "FAIL: the test passes a render where $1."; exit 1; }
  echo "  ok   — fails when $1"
}
ROLE='select(.kind == "ClusterRole" and .metadata.name == "'"$NAME"'")'
mutant "the names are gone (every user)" "del($ROLE.rules[0].resourceNames)"
mutant "groups are added (system:masters)" "($ROLE.rules[0].resources) += [\"groups\"]"
mutant "a second name is added" "($ROLE.rules[0].resourceNames) += [\"system:admin\"]"
mutant "another role of catalyst-api holds impersonate" \
  '(select(.kind == "ClusterRole" and .metadata.name == "catalyst-api-cutover-driver").rules) += [{"apiGroups": [""], "resources": ["groups"], "verbs": ["impersonate"]}]'
mutant "the binding has a second subject" \
  '(select(.kind == "ClusterRoleBinding" and .metadata.name == "'"$NAME"'").subjects) += [{"kind": "Group", "name": "system:serviceaccounts"}]'

echo "PASS: catalyst-api impersonates the registered owner only"
