#!/usr/bin/env bash
# bp-keycloak: no realm this chart renders allows the password-reset flow
# (Refs #7087).
#
# The Keycloak release this chart carries has a published fault in that flow
# (GHSA-6qm4-x97f-55fh), and the maker's mitigation is to keep "Forgot
# password" off in every realm. The setting may only be true again in the
# change that carries a Keycloak release which closes the fault.
#
#   Case 1  Sovereign mode (the default): the one realm says false.
#   Case 2  tenant mode (realmConfig.tenant.enabled): the one realm says false.
#
# Not judged: the import of realm master (master-realm.json). It names one client
# and its account and no setting of the realm, which stays Keycloak's own. The
# realm of an Organization is written by the organization-controller, whose tests
# hold the same setting.
#
# Each case also fails when a realm leaves the setting out (the realm import
# would then keep whatever an existing realm holds) and when the number of
# rendered realms is not the expected one, so a renamed template cannot pass
# it by rendering nothing.
#
# Usage: bash tests/reset-password-flow-off.sh [CHART_DIR]

set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
CHART_DIR="$(cd "$CHART_DIR" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

command -v jq >/dev/null || { echo "FAIL: jq is required" >&2; exit 1; }

cd "$CHART_DIR"
if [ -z "$(find charts -name 'secrets-lib*' 2>/dev/null)" ] ||
   [ -z "$(find charts -name 'keycloak*' 2>/dev/null)" ]; then
  helm dependency build >/dev/null
fi

# check_case <name> <expected number of realms> [helm arguments...]
check_case() {
  local name="$1" want="$2" out file got=0 value bad=0
  shift 2
  out="$TMP/$name"
  mkdir -p "$out"
  helm template smoke-kc . "$@" > "$out/render.yaml"
  # Every `<name>.json: |` block of a rendered ConfigMap goes to its own file.
  awk -v dir="$out" '
    /^  [A-Za-z0-9._-]+\.json: \|-?$/ { n++; f = dir "/doc-" n ".json"; next }
    f != "" && (/^    / || /^$/)      { print substr($0, 5) > f; next }
                                      { f = "" }
  ' "$out/render.yaml"
  for file in "$out"/doc-*.json; do
    [ -e "$file" ] || continue
    jq -e . "$file" >/dev/null || { echo "FAIL: $name: $file is not JSON" >&2; exit 1; }
    [ "$(jq -r 'has("realm")' "$file")" = true ] || continue
    [ "$(jq -r .realm "$file")" != master ] || continue
    got=$((got + 1))
    value="$(jq -r 'if has("resetPasswordAllowed") then .resetPasswordAllowed | tostring else "not set" end' "$file")"
    if [ "$value" != false ]; then
      echo "FAIL: $name: realm $(jq -r .realm "$file"): resetPasswordAllowed is $value, must be false" >&2
      bad=1
    fi
  done
  if [ "$got" -ne "$want" ]; then
    echo "FAIL: $name: $got realms rendered, expected $want" >&2
    bad=1
  fi
  [ "$bad" -eq 0 ] || exit 1
  echo "  PASS $name: $got of $want realms say false"
}

echo "[reset-password-flow-off] every rendered realm"
check_case sovereign 1

check_case tenant 1 \
  --set realmConfig.tenant.enabled=true \
  --set realmConfig.tenant.realmName=org-acme \
  --set realmConfig.tenant.parentDomain=omani.homes \
  --set realmConfig.tenant.subdomain=acme \
  --set realmConfig.tenant.adminEmail=admin@acme.example \
  --set sovereignFQDN=acme.omani.homes \
  --set gateway.host=keycloak.acme.omani.homes

echo "[reset-password-flow-off] all cases green"
