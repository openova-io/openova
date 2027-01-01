#!/usr/bin/env bash
# bp-keycloak: how long a token and a session live is one set of numbers in the
# Sovereign's realm, in an Organization's realm of this chart and in the one the
# organization-controller makes. No client of an import may live longer, and no
# client names a sign-out address outside the cluster.

set -euo pipefail

chart_dir="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
root="$(cd "$chart_dir/../../.." && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
cd "$chart_dir"
if [ ! -d charts ] || [ -z "$(ls -A charts 2>/dev/null)" ]; then
  helm dependency build >/dev/null
fi

controller="$root/core/controllers/organization/internal/controller/organization_realm.go"
number() { sed -n "s/^[[:space:]]*\"$1\":[[:space:]]*\([0-9]*\),\$/\1/p" "$controller"; }
want="$(number accessTokenLifespan) $(number ssoSessionIdleTimeout) $(number ssoSessionMaxLifespan)"
[ "$want" = "900 1800 28800" ] || { echo "FAIL: the organization-controller sets '$want'"; exit 1; }

check() {
  # $1 = what, $2 = realm; the rest: helm arguments
  local what="$1" realm="$2" got
  shift 2
  helm template keycloak . --namespace keycloak "$@" >"$tmp/render.yaml"
  yq -o=json -I=0 'select(.kind == "ConfigMap") | .data[] | select(test("^\\s*\\{")) | from_json' "$tmp/render.yaml" |
    jq -c --arg r "$realm" 'select(.realm == $r)' >"$tmp/realm.json"
  [ "$(wc -l <"$tmp/realm.json")" = 1 ] || { echo "FAIL: $what: the render holds $(wc -l <"$tmp/realm.json") imports of realm $realm"; exit 1; }
  got="$(jq -r '"\(.accessTokenLifespan) \(.ssoSessionIdleTimeout) \(.ssoSessionMaxLifespan)"' "$tmp/realm.json")"
  [ "$got" = "$want" ] || { echo "FAIL: $what: token, idle and longest session are '$got' seconds, the organization-controller sets '$want'"; exit 1; }
  got="$(jq -r --argjson max "${want%% *}" '.clients[] | . as $c | (.attributes // {})
    | (select((.["access.token.lifespan"] // "1") | tonumber > $max) | $c.clientId + ": a token of " + .["access.token.lifespan"] + " seconds"),
      (select((.["backchannel.logout.url"] // "") | test("^$|^https?://[a-z0-9.-]+\\.svc(\\.cluster\\.local)?[:/]") | not) | $c.clientId + ": a sign-out address outside the cluster")' "$tmp/realm.json")"
  [ -z "$got" ] || { echo "FAIL: $what: $got"; exit 1; }
  echo "PASS: $what: $want seconds, $(jq '.clients | length' "$tmp/realm.json") clients within them"
}
check "the Sovereign's realm" sovereign --set sovereignFQDN=t1.omani.works
check "an Organization's realm" org-acme --set realmConfig.tenant.enabled=true --set realmConfig.tenant.realmName=org-acme \
  --set realmConfig.tenant.parentDomain=omani.homes --set realmConfig.tenant.subdomain=acme \
  --set gateway.host=keycloak.acme.omani.homes
