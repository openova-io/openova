#!/usr/bin/env bash
# bp-keycloak — the realm hands the name of the Organization's console on to
# the sign-in bridge.
#
# A member of an Organization has the console session on the Organization's own
# console host. The gate of an application names that host to Keycloak in the
# query parameter openova_console. Keycloak drops every parameter it does not
# know, unless the identity provider lists it in forwardParameters. Without it
# the bridge asks the Sovereign's console alone, where the member has no
# session, and the member sees a second sign-in page.
#
# So the identity provider catalyst-pin forwards openova_console, and nothing
# else. The tests of the workspace's gate and of the bridge state the same name.

set -euo pipefail

chart_dir="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
helm="${HELM_BIN:-helm}"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

fail() {
  echo "FAIL: $1" >&2
  exit 1
}

echo "[catalyst-pin-organization-console] the realm forwards openova_console"
"$helm" template keycloak "$chart_dir" --namespace keycloak \
  --set sovereignFQDN=sovereign.example.com \
  --show-only templates/configmap-sovereign-realm.yaml >"$tmp/realm.yaml" || fail "the realm does not render"
yq -r '.data["sovereign-realm.json"]' "$tmp/realm.yaml" >"$tmp/realm.json"
forwarded="$(jq -r '.identityProviders[] | select(.alias == "catalyst-pin") | .config.forwardParameters' "$tmp/realm.json")"
[ "$forwarded" = "openova_console" ] || fail "catalyst-pin forwards '$forwarded', not openova_console"

echo "[catalyst-pin-organization-console] PASS"
