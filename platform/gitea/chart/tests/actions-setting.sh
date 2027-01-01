#!/usr/bin/env bash
# Gitea Actions is one setting, gitea.gitea.config.actions.ENABLED, off by
# default (ADR-0064). CI runs every chart/tests/*.sh as `bash <script> <chart
# dir>`. It needs helm and yq.
#
# Cases:
#   1. a default render writes ENABLED=false into app.ini [actions]: without the
#      key Gitea 1.27 switches Actions on by itself
#   2. the setting switches Actions on, for the workflow files of .gitea/workflows
#   3. on and off differ in that section and nothing else: beside it only the
#      checksum annotation changes, which restarts Gitea
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }

cd "$CHART_DIR"
if ! ls charts/*.tgz >/dev/null 2>&1; then
  helm dependency build >/dev/null
fi
# render <file> [helm flags]
render() {
  local out="$1"; shift
  helm template gitea . --namespace gitea \
    --set gitea.gitea.config.server.DOMAIN=gitea.example.test \
    --set gitea.gitea.config.server.ROOT_URL=https://gitea.example.test \
    "$@" > "$out"
}
# section <render>: the lines of app.ini [actions], sorted, on one line.
section() {
  yq 'select(.kind == "Secret" and .metadata.name == "gitea-inline-config") | .stringData.actions' "$1" | sort | tr '\n' ' '
}
render "$TMP/default.yaml"
render "$TMP/on.yaml" --set gitea.gitea.config.actions.ENABLED=true

echo "[actions] Case 1: off by default, said in app.ini"
got=$(section "$TMP/default.yaml")
[ "$got" = "ENABLED=false WORKFLOW_DIRS=.gitea/workflows " ] || fail "app.ini [actions] of a default render holds: $got"

echo "[actions] Case 2: the setting switches it on"
got=$(section "$TMP/on.yaml")
[ "$got" = "ENABLED=true WORKFLOW_DIRS=.gitea/workflows " ] || fail "app.ini [actions] with the setting on holds: $got"

echo "[actions] Case 3: nothing else changes"
# rest <render>: every document without that section and the checksum over it.
rest() {
  yq 'del(select(.kind == "Secret" and .metadata.name == "gitea-inline-config") | .stringData.actions)
    | del(select(.kind == "Deployment" and .metadata.name == "gitea") | .spec.template.metadata.annotations["checksum/config"])' "$1"
}
rest "$TMP/default.yaml" > "$TMP/default.rest"
rest "$TMP/on.yaml" > "$TMP/on.rest"
grep -q ALLOW_ONLY_EXTERNAL_REGISTRATION "$TMP/default.rest" || fail "the comparison leaves out the rest of app.ini"
diff "$TMP/default.rest" "$TMP/on.rest" || fail "the setting changes more than app.ini [actions]"
sum() { yq 'select(.kind == "Deployment" and .metadata.name == "gitea") | .spec.template.metadata.annotations["checksum/config"]' "$1"; }
[ "$(sum "$TMP/default.yaml")" != "$(sum "$TMP/on.yaml")" ] || fail "a change of the setting does not restart Gitea"

echo "PASS: Gitea Actions is one setting, off by default"
