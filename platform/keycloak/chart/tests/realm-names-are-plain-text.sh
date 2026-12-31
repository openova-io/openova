#!/usr/bin/env bash
# A name or an address a person typed stands in every realm file exactly as typed.
# The domain of the installation is a host name, or the chart does not render.
#
# Usage: bash tests/realm-names-are-plain-text.sh [CHART_DIR]

set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

cd "$CHART_DIR"
if [ ! -d charts ] || [ -z "$(ls -A charts 2>/dev/null)" ]; then
  helm dependency build >/dev/null
fi

cat >"$TMP/tenant-values.yaml" <<'EOF'
sovereignRealm:
  enabled: false
smtp:
  host: 'mail.$(x).example'
  from: 'noreply@$(x).example'
  user: 'u$(x)'
gateway:
  host: keycloak.acme.example.works
realmConfig:
  tenant:
    enabled: true
    realmName: org-acme
    displayName: 'Acme $(x) $$(y) ${z} "Söhne" <Bau> & \Co$'
    adminEmail: 'owner+$(x)@acme.example'
    parentDomain: '$(x).example'
    subdomain: 'acme$(x)'
EOF
cat >"$TMP/platform-values.yaml" <<'EOF'
sovereignFQDN: sky.example
sovereignRealm:
  displayName: 'Sky $(x) $$(y) ${z} "Söhne" <Bau> & \Co$'
  ownerEmail: 'owner+$(x)@sky.example'
smtp:
  host: 'mail.$(x).example'
  from: 'noreply@$(x).example'
  user: 'u$(x)'
tenantRealms:
  - slug: acme
    displayName: 'Acme $(x) $$(y) ${z} "Söhne" <Bau> & \Co$'
EOF

# The chart's own references to its mounted secrets are the only $( a realm file may hold.
OWN='$(file:UTF-8:/var/run/secrets/openova/'
# typed <word>: the name the values above give, after its first word
typed() { printf '%s %s' "$1" '$(x) $$(y) ${z} "Söhne" <Bau> & \Co$'; }
# The owners of a realm: its users with an address.
OWNERS='[.users[] | select((.email // "") != "")]'

# want <mode> <file> <what> <jq expression> <value>: the expression gives exactly the value
want() {
  if ! jq -e --arg v "$5" "($4) == \$v" "$2" >/dev/null; then
    echo "FAIL: $1: $3 is $(jq -c "$4" "$2"), want \"$5\"" >&2
    return 1
  fi
}

# holds <mode> <file> <what> <text>: a string of the realm file holds the text
holds() {
  if ! jq -e --arg v "$4" '[.. | strings | select(contains($v))] | length > 0' "$2" >/dev/null; then
    echo "FAIL: $1: $3" >&2
    return 1
  fi
}

# check <mode> <file>: every typed value of the mode stands in the realm file as typed
check() {
  local mode="$1" file="$2" all own bad
  all="$(grep -o -F '$(' "$file" | wc -l)"
  own="$(grep -o -F "$OWN" "$file" | wc -l)"
  if [ "$all" -ne "$own" ]; then
    bad="$(grep -F '$(' "$file" | grep -v -F "$OWN")"
    bad="${bad%%$'\n'*}"
    echo "FAIL: $mode: $((all - own)) values do not stand as typed, the first: ${bad:0:120}" >&2
    return 1
  fi
  jq -e . "$file" >/dev/null || { echo "FAIL: $mode: the realm file is no JSON" >&2; return 1; }
  case "$mode" in
    organization)
      want "$mode" "$file" "the realm's name" .displayName "$(typed Acme)" &&
        want "$mode" "$file" "the mail sender's name" .smtpServer.fromDisplayName "$(typed Acme)" &&
        want "$mode" "$file" "the mail sender" .smtpServer.from 'noreply@$(x).example' &&
        want "$mode" "$file" "the owner's address" "$OWNERS | map(.email) | if length == 1 then .[0] else tostring end" 'owner+$(x)@acme.example' &&
        want "$mode" "$file" "the owner's last name" "$OWNERS | .[0].lastName" org-acme &&
        holds "$mode" "$file" "the domain is not in the console's addresses" 'https://*.acme$(x).$(x).example/*' ;;
    platform)
      want "$mode" "$file" "the realm's name" .displayName "$(typed Sky)" &&
        want "$mode" "$file" "the mail sender" .smtpServer.from 'noreply@$(x).example' &&
        want "$mode" "$file" "the owner's address" "$OWNERS | map(.email) | if length == 1 then .[0] else tostring end" 'owner+$(x)@sky.example' || return 1
      if [ "$own" -eq 0 ]; then
        echo "FAIL: platform: the chart's own secret references are gone" >&2
        return 1
      fi ;;
    ordinary)
      want "$mode" "$file" "the realm's name" .displayName "Müller-Bau's Söhne, 2." &&
        want "$mode" "$file" "the owner's last name" "$OWNERS | map(.lastName) | if length == 1 then .[0] else tostring end" "Müller-Bau's Söhne, 2." ;;
    rare-signs)
      # compared sign by sign, so no reader can stand a replacement sign in for a rare one
      if ! jq -e '(.displayName | explode) == [65, 128, 65279, 65534, 65535, 66]' "$file" >/dev/null; then
        echo "FAIL: rare-signs: the realm's name is $(jq -c '.displayName | explode' "$file"), want the signs [65,128,65279,65534,65535,66]" >&2
        return 1
      fi ;;
    per-organization)
      want "$mode" "$file" "the realm's name" .displayName "$(typed Acme)" &&
        holds "$mode" "$file" "the domain is not in the broker's addresses" 'https://auth.sky.example/realms/sovereign' ;;
  esac || return 1
  echo "  PASS ($mode)"
}

# realm <render> <ConfigMap> <file>: one realm file as the import Job reads it
realm() {
  CM="$2" F="$3" yq -r 'select(.kind == "ConfigMap" and .metadata.name == strenv(CM)) | .data[strenv(F)]' "$1"
}

echo "[realm-names] every typed value stands in every realm file exactly as typed"
helm template smoke-kc . -f "$TMP/tenant-values.yaml" >"$TMP/tenant.yaml"
helm template smoke-kc . -f "$TMP/tenant-values.yaml" \
  --set-string "realmConfig.tenant.displayName=Müller-Bau's Söhne\, 2." >"$TMP/plain.yaml"
printf 'realmConfig: {tenant: {displayName: "A\\u0080\\ufeff\\ufffe\\uffffB"}}\n' >"$TMP/rare-values.yaml"
helm template smoke-kc . -f "$TMP/tenant-values.yaml" -f "$TMP/rare-values.yaml" >"$TMP/rare.yaml"
helm template smoke-kc . -f "$TMP/platform-values.yaml" >"$TMP/platform.yaml"
realm "$TMP/tenant.yaml" smoke-kc-sovereign-realm-config sovereign-realm.json >"$TMP/organization.json"
realm "$TMP/plain.yaml" smoke-kc-sovereign-realm-config sovereign-realm.json >"$TMP/ordinary.json"
realm "$TMP/rare.yaml" smoke-kc-sovereign-realm-config sovereign-realm.json >"$TMP/rare-signs.json"
realm "$TMP/platform.yaml" smoke-kc-sovereign-realm-config sovereign-realm.json >"$TMP/platform.json"
realm "$TMP/platform.yaml" smoke-kc-org-realm-acme-config org-realm.json >"$TMP/per-organization.json"
rc=0
for mode in organization ordinary rare-signs platform per-organization; do
  check "$mode" "$TMP/$mode.json" || rc=1
done

echo "[realm-names] the installation's domain is a host name"
for domain in 'sky.example"' '"sky.example' 'sky example' 'sky..example' '-sky.example' 'https://sky.example' '$(x).example'; do
  if helm template smoke-kc . -f "$TMP/platform-values.yaml" --set-string "sovereignFQDN=$domain" >/dev/null 2>"$TMP/refusal"; then
    echo "FAIL: the domain [$domain] renders" >&2
    rc=1
  elif ! grep -q 'bp-keycloak: sovereignFQDN .* is not a host name' "$TMP/refusal"; then
    echo "FAIL: the domain [$domain] is refused without the plain sentence:" >&2
    tail -2 "$TMP/refusal" >&2
    rc=1
  fi
done
exit "$rc"
