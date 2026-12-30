#!/usr/bin/env bash
# application-dns-items-rbac.sh — the two controllers that share the names of
# the Applications read their one ConfigMap each, and nothing else (CTL-824).
#
#   1. application-controller: get on the network registry; a refused read
#      leaves every Application of two regions without an address.
#   2. organization-controller: get, list, watch on the DNS items; a refused
#      read stops the names of every Organization (DNSItemsUnknown).
#   Each Role is bound to its controller's ServiceAccount, in flux-system.
#   3. Vacuity: the assertion fails on a narrower grant.
#
# The ConfigMap names are read from the controllers' own source, not typed
# here: the fake clients of the unit tests grant everything.
#
# helm and yq only.
set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
REPO_ROOT="$(cd "$CHART_DIR/../../.." && pwd)"
bash "$REPO_ROOT/scripts/helm-dep.sh" build "$CHART_DIR" > /dev/null
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
cd "$CHART_DIR"

# go_const <file> <name>: the string value of the constant.
go_const() {
  local value
  value="$(sed -n -E "s/^[[:space:]]+$2[[:space:]]+= \"([^\"]+)\"$/\\1/p" "$REPO_ROOT/core/controllers/$1")"
  if [ -z "$value" ]; then
    echo "FAIL: $2 not found in $1: the test would compare nothing" >&2
    exit 1
  fi
  printf '%s' "$value"
}

# grant <rendered file>: the Role and its binding on one line.
grant() {
  yq -r -N 'select(.kind == "Role") | .metadata.namespace + " " + (.rules | length | tostring) + " [" + (.rules[0].apiGroups | join(",")) + "] " + (.rules[0].resources | join(",")) + "/" + ((.rules[0].resourceNames // []) | join(",")) + " " + (.rules[0].verbs | sort | join(","))' "$1"
  yq -r -N 'select(.kind == "RoleBinding") | .metadata.namespace + " " + .roleRef.kind + "/" + .roleRef.name + " " + (.subjects | length | tostring) + " " + .subjects[0].kind + " " + .subjects[0].namespace + "/" + .subjects[0].name' "$1"
}

# want <controller> <role suffix> <ConfigMap> <verbs>
want() {
  echo "flux-system 1 [] configmaps/$3 $4"
  echo "flux-system Role/catalyst-$1-controller-$2 1 ServiceAccount catalyst-system/catalyst-$1-controller"
}

# check <controller> <role suffix> <ConfigMap> <verbs>
check() {
  local file="$TMP/$1.yaml"
  helm template ctl824 . --namespace catalyst-system --show-only "templates/controllers/$1-controller-$2-role.yaml" > "$file"
  if [ "$(grant "$file")" != "$(want "$@")" ]; then
    echo "FAIL: $1-controller is granted:"; grant "$file"
    echo "want:"; want "$@"
    exit 1
  fi
  for edit in 'del(.rules[0].resourceNames)' '.rules[0].verbs = ["list"]' '.metadata.namespace = "default"'; do
    yq "(select(.kind == \"Role\")) |= ($edit)" "$file" > "$TMP/edited.yaml"
    if [ "$(grant "$TMP/edited.yaml")" = "$(want "$@")" ]; then
      echo "FAIL: the assertion passed on a Role with $edit: it cannot fail" >&2
      exit 1
    fi
  done
  echo "  $1-controller: $4 on flux-system/$3, and nothing else"
}

APP=application/internal/controller/dns_items.go
ORG=organization/internal/controller/tenant_dns_items.go
if [ "$(go_const "$ORG" dnsItemsName)" != "$(go_const "$APP" dnsItemsConfigMap)" ]; then
  echo "FAIL: the organization-controller does not read the ConfigMap the application-controller writes" >&2
  exit 1
fi
check application network-registry "$(go_const "$APP" networkRegistryConfigMap)" get
check organization dns-items "$(go_const "$ORG" dnsItemsName)" get,list,watch
echo "application-dns-items-rbac: PASS"
