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
cat >"$TMP/check.py" <<'EOF'
import json, sys

mode, path = sys.argv[1:]
text = open(path, encoding="utf-8").read()
own = "$(file:UTF-8:/var/run/secrets/openova/"
if text.count("$(") != text.count(own):
    bad = [l.strip()[:120] for l in text.splitlines() if l.count("$(") != l.count(own)]
    sys.exit("FAIL: %s: %d lines do not hold the value as typed, the first: %s" % (mode, len(bad), bad[0]))
realm = json.loads(text)
name = '%s $(x) $$(y) ${z} "Söhne" <Bau> & \\Co$'


def want(what, got, value):
    if got != value:
        sys.exit("FAIL: %s: %s is %r, want %r" % (mode, what, got, value))


if mode == "organization":
    name = name % "Acme"
    want("the realm's name", realm["displayName"], name)
    want("the mail sender's name", realm["smtpServer"]["fromDisplayName"], name)
    want("the mail sender", realm["smtpServer"]["from"], "noreply@$(x).example")
    owner = [u for u in realm["users"] if u.get("email")]
    want("the owner's address", [u["email"] for u in owner], ["owner+$(x)@acme.example"])
    want("the owner's last name", owner[0]["lastName"], "org-acme")
    if "https://*.acme$(x).$(x).example/*" not in json.dumps(realm):
        sys.exit("FAIL: organization: the domain is not in the console's addresses")
elif mode == "platform":
    want("the realm's name", realm["displayName"], name % "Sky")
    want("the mail sender", realm["smtpServer"]["from"], "noreply@$(x).example")
    owner = [u for u in realm["users"] if u.get("email")]
    want("the owner's address", [u["email"] for u in owner], ["owner+$(x)@sky.example"])
    if text.count(own) == 0:
        sys.exit("FAIL: platform: the chart's own secret references are gone")
elif mode == "ordinary":
    name = "Müller-Bau's Söhne, 2."
    want("the realm's name", realm["displayName"], name)
    want("the owner's last name", [u["lastName"] for u in realm["users"] if u.get("email")], [name])
elif mode == "rare-signs":
    want("the realm's name", realm["displayName"], "A\u0080\ufeff\ufffe\uffffB")
else:
    want("the realm's name", realm["displayName"], name % "Acme")
    if "https://auth.sky.example/realms/sovereign" not in json.dumps(realm):
        sys.exit("FAIL: per-organization: the domain is not in the broker's addresses")
print("  PASS (%s)" % mode)
EOF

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
  python3 -I "$TMP/check.py" "$mode" "$TMP/$mode.json" || rc=1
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
