#!/usr/bin/env bash
# bp-catalyst-platform: who has the sovereign-admin tier on a parent.
#
# catalyst-api reads CATALYST_PARENT_ADMIN_EMAILS, the mailboxes whose sign-in on
# a parent has the sovereign-admin tier. Cases:
#   1. a Sovereign (the default render) carries no such variable;
#   2. a mothership without the value renders "": nobody;
#   3. a mothership renders global.parentAdminEmails as it is given;
#   4. the literal manifest api-deployment-kustomize.yaml reads the key `emails`
#      of the optional ConfigMap catalyst-parent-admins.
# Every case first finds the catalyst-api container by one variable it must
# carry, so an absent container or env list is a failure, never a pass.
#
# Usage: bash tests/parent-admin-emails.sh [CHART_DIR]

set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
helm dependency build --skip-refresh "$CHART_DIR" > /dev/null
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
cd "$CHART_DIR"
fail=0

expect() { # label got want
  if [ "$2" = "$3" ]; then
    echo "  PASS $1 = $3"
  else
    echo "FAIL: $1 = '$2', want '$3'" >&2
    fail=1
  fi
}

# field FILE NAME PATH: PATH of the env entry NAME of the catalyst-api container.
field() {
  yq "select(.kind == \"Deployment\" and .metadata.name == \"catalyst-api\") | .spec.template.spec.containers[] | select(.name == \"catalyst-api\") | .env[] | select(.name == \"$2\") | $3" "$1"
}

check() { # label file count
  expect "$1: container found" "$(field "$2" OPERATOR_EMAIL .name)" "OPERATOR_EMAIL"
  expect "$1: entries" "$(field "$2" CATALYST_PARENT_ADMIN_EMAILS .name | grep -c . || true)" "$3"
}

T=templates/api-deployment.yaml
helm template smoke . --show-only "$T" > "$TMP/sovereign.yaml"
check "Sovereign" "$TMP/sovereign.yaml" 0

helm template smoke . --show-only "$T" --set global.sovereignMode=mothership > "$TMP/empty.yaml"
check "mothership without a list" "$TMP/empty.yaml" 1
expect "mothership without a list: value" "$(field "$TMP/empty.yaml" CATALYST_PARENT_ADMIN_EMAILS .value)" ""

helm template smoke . --show-only "$T" --set global.sovereignMode=mothership \
  --set-string 'global.parentAdminEmails=one@example.com\,two@example.com' > "$TMP/list.yaml"
check "mothership with a list" "$TMP/list.yaml" 1
expect "mothership with a list: value" "$(field "$TMP/list.yaml" CATALYST_PARENT_ADMIN_EMAILS .value)" "one@example.com,two@example.com"

K=templates/api-deployment-kustomize.yaml
check "literal manifest" "$K" 1
REF=.valueFrom.configMapKeyRef
expect "literal manifest: ConfigMap" "$(field "$K" CATALYST_PARENT_ADMIN_EMAILS "$REF.name")" "catalyst-parent-admins"
expect "literal manifest: key" "$(field "$K" CATALYST_PARENT_ADMIN_EMAILS "$REF.key")" "emails"
expect "literal manifest: optional" "$(field "$K" CATALYST_PARENT_ADMIN_EMAILS "$REF.optional")" "true"

exit "$fail"
