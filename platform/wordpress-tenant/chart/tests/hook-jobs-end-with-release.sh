#!/usr/bin/env bash
# bp-wordpress-tenant — the hook Jobs of a two-region Application, for either
# region as the Primary.
#
# Measured on a live install of two regions: the Primary moved to a region
# where the Secret of the sign-in hook was missing. The upgrade waited for a
# Pod that could not start, and the Job was still there after the uninstall:
# Helm does not own a hook Job once its release is gone.
#
# Cases, for each Primary and each region:
#   H1  the hook Jobs render in the Primary's region only.
#   H2  every hook Job ends by itself inside the release's 15 minutes
#       (activeDeadlineSeconds) and is removed when it failed (hook-failed, TTL).
#   H3  the registration that asks bp-sso-bridge for the Secret renders in BOTH
#       regions and names exactly the Secret that the sign-in hook reads, so a
#       Standby has it before it becomes the Primary.
# Vacuity: H2's and H3's bodies fail on a render without what they look for.
#
# Usage: bash tests/hook-jobs-end-with-release.sh [CHART_DIR]
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
cd "$CHART_DIR"
if [ ! -d charts ] || [ -z "$(ls -A charts 2>/dev/null)" ]; then helm dependency build >/dev/null; fi

fails=0
pass() { printf '  PASS  %s\n' "$1"; }
fail() { printf '  FAIL  %s\n' "$1"; fails=$((fails + 1)); }

cat > "$TMP/values.yaml" <<'V'
openova:
  topology: {mode: active-hot-standby}
  application: {name: blog, namespace: acme}
  endpoints: [{name: web, hostname: blog.acme.example.works, port: 443, tls: true, launchDefault: true}]
  identity: {realm: sovereign, issuerURL: "https://auth.example.works/realms/sovereign", idpHint: catalyst-pin}
database: {topology: {promotion: {mechanism: continuum}}}
adminUser: {email: owner@example.com}
V

render() {  # $1 self, $2 primary, $3 peer: the same release name in both regions
  helm template blog . -n acme -f "$TMP/values.yaml" \
    --api-versions postgresql.cnpg.io/v1 --api-versions cilium.io/v2 \
    --set openova.topology.self="$1" --set openova.topology.primary="$2" --set "openova.topology.peers={$3}" \
    | yq ea -o=json -I=0 '[select(. != null)]' -
}
hooks='[.[] | select(.kind == "Job" and .metadata.annotations["helm.sh/hook"] != null)]'

ends_fault() {  # $1 render; the names of the hook Jobs that can stay behind
  jq -r "$hooks"' | .[] | select(
    ((.metadata.annotations["helm.sh/hook-delete-policy"] // "" | split(",") | contains(["hook-failed", "before-hook-creation"])) | not)
    or ((.spec.activeDeadlineSeconds // 0) as $d | $d <= 0 or $d >= 900)
    or .spec.ttlSecondsAfterFinished == null) | .metadata.name' "$1"
}
delivered() {  # $1 render; the Secret that the registration asks for
  jq -r '.[] | select(.kind == "ConfigMap" and .data["externalSecret.json"] != null) | .data["externalSecret.json"] | fromjson | .name' "$1"
}
wanted() {  # $1 render; the Secret that the sign-in hook reads
  jq -r "$hooks"' | [.[].spec.template.spec | (.containers + (.initContainers // []))[] | .env // [] | .[]
    | select(.name == "KC_CLIENT_SECRET") | .valueFrom.secretKeyRef.name] | unique | .[]' "$1"
}

for primary in ra rb; do
  standby=rb; [ "$primary" = rb ] && standby=ra
  render "$primary" "$primary" "$standby" > "$TMP/p-$primary.json"
  render "$standby" "$primary" "$primary" > "$TMP/s-$primary.json"
  p="$(jq "$hooks | length" "$TMP/p-$primary.json")"
  s="$(jq "$hooks | length" "$TMP/s-$primary.json")"
  if [ "$p" -ge 2 ] && [ "$s" = 0 ]; then pass "H1 Primary $primary: $p hook Jobs there, none in the Standby"; else fail "H1 Primary $primary: $p hook Jobs there, $s in the Standby"; fi
  f="$(ends_fault "$TMP/p-$primary.json")"
  if [ "$p" -ge 2 ] && [ -z "$f" ]; then pass "H2 Primary $primary: every hook Job ends and is removed"; else fail "H2 Primary $primary: can stay behind: $f"; fi
  w="$(wanted "$TMP/p-$primary.json")"
  if [ -n "$w" ] && [ "$(delivered "$TMP/p-$primary.json")" = "$w" ] && [ "$(delivered "$TMP/s-$primary.json")" = "$w" ]; then
    pass "H3 Primary $primary: both regions ask for $w"
  else
    fail "H3 Primary $primary: the hook reads '$w', the Primary asks for '$(delivered "$TMP/p-$primary.json")', the Standby for '$(delivered "$TMP/s-$primary.json")'"
  fi
done

# The media migration is a hook Job as well; its template must hold the same,
# whatever values turn it on.
for t in templates/*-job.yaml; do
  grep -q '"helm.sh/hook":' "$t" || continue
  if grep -q '"helm.sh/hook-delete-policy": ".*hook-failed' "$t" && grep -q '^  activeDeadlineSeconds: ' "$t"; then
    pass "H2 $t"
  else
    fail "H2 $t: no hook-failed or no activeDeadlineSeconds"
  fi
done

jq 'map(if .kind == "Job" then del(.spec.activeDeadlineSeconds) else . end)' "$TMP/p-ra.json" > "$TMP/v2.json"
if [ -n "$(ends_fault "$TMP/v2.json")" ]; then pass "H2 vacuity: a Job without a deadline is found"; else fail "H2 vacuity: a Job without a deadline passes"; fi
jq 'map(select(.data["externalSecret.json"]? == null))' "$TMP/s-ra.json" > "$TMP/v3.json"
if [ -z "$(delivered "$TMP/v3.json")" ]; then pass "H3 vacuity: a Standby without the registration is found"; else fail "H3 vacuity"; fi

if [ "$fails" -gt 0 ]; then
  echo "hook-jobs-end-with-release: $fails failure(s)"
  exit 1
fi
echo "hook-jobs-end-with-release: all cases pass"
