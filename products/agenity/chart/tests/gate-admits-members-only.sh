#!/usr/bin/env bash
# bp-agenity — the sign-in gate admits only members of the Organization the
# workspace belongs to.
#
# Every workspace gate of a Sovereign signs in against ONE shared Keycloak
# realm, and every mailbox owner who completes a PIN sign-in gets an account in
# it. The workspace daemon behind the gate checks no identity of its own. So
# the gate's own group restriction is the only thing between an account of one
# Organization and the workspace of another.
#
#   1. The rendered oauth2-proxy arguments carry --allowed-group for exactly
#      the groups the install passes, no more and no fewer.
#   2. A gate without a group, or with an empty one, does not render at all.
#   3. An install without a gate needs no group.

set -euo pipefail

chart_dir="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
helm="${HELM_BIN:-helm}"

render() {
  "$helm" template agenity "$chart_dir" \
    --set "sovereignFqdn=acme.example.com" \
    --set "httpRoute.hostnames[0]=agenity.acme.example.com" \
    --set "oidcGate.issuerHost=sovereign.example.com" \
    --api-versions "cilium.io/v2" \
    --api-versions "external-secrets.io/v1" \
    "$@" 2>&1
}

fail() {
  echo "FAIL: $1" >&2
  exit 1
}

groups_of() {
  grep -E '^ +- "?--allowed-group' <<<"$1" | sed -E 's/^ +- "?//; s/"$//' || true
}

echo "[gate-admits-members-only] Case 1: the gate admits exactly the groups the install passes"
one="$(render --set "oidcGate.allowedGroups[0]=acme")" || fail "a gate with a group does not render: $one"
grep -qE '^ +- --provider=keycloak-oidc' <<<"$one" || fail "no gate rendered, the case proves nothing"
got="$(groups_of "$one")"
[ "$got" = "--allowed-group=acme" ] \
  || fail "the gate of Organization acme is not restricted to the group acme; its group arguments are: '${got:-none}'"

two="$(render --set "oidcGate.allowedGroups[0]=acme" --set "oidcGate.allowedGroups[1]=auditors")" \
  || fail "a gate with two groups does not render: $two"
[ "$(groups_of "$two")" = "--allowed-group=acme
--allowed-group=auditors" ] || fail "two groups passed, rendered: '$(groups_of "$two")'"

echo "[gate-admits-members-only] Case 2: a gate without a group does not render"
if out="$(render)"; then
  fail "the gate rendered without any group: every account of the realm would pass"
fi
grep -q 'oidcGate.allowedGroups' <<<"$out" || fail "the refusal does not name oidcGate.allowedGroups: $out"
if out="$(render --set "oidcGate.allowedGroups[0]=")"; then
  fail "the gate rendered with an empty group name"
fi
grep -q 'oidcGate.allowedGroups' <<<"$out" || fail "the refusal does not name oidcGate.allowedGroups: $out"

echo "[gate-admits-members-only] Case 3: an install without a gate needs no group"
off="$(render --set "oidcGate.enabled=false")" || fail "an install without a gate does not render: $off"
[ -z "$(groups_of "$off")" ] || fail "an install without a gate carries a group argument"

echo "[gate-admits-members-only] PASS"
