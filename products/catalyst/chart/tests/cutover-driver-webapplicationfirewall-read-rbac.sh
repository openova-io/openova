#!/usr/bin/env bash
# bp-catalyst-platform — catalyst-api MUST be able to READ the
# WebApplicationFirewall objects (NET-259, ADR-0038).
#
# The firewall routes (internal/handler/gatewayfirewall) and the Firewalls page
# of the sovereign-admin console read the WebApplicationFirewalls
# (compose.openova.io) through the cache: the k8scache kind
# webapplicationfirewall (internal/k8scache/kinds.go) runs an informer under
# the ServiceAccount catalyst-api-cutover-driver. Without a get/list/watch rule
# on the ClusterRole the informer is refused, every Gateway reads "no web
# application firewall in the path" and every write answers "not synced",
# while every unit test passes.
#
# This gate renders the ClusterRole and asserts the rule set grants the read
# verbs on the group and resource the informer watches (read from kinds.go,
# so a rename on one side fails here), and withholds every write verb: a
# choice of firewall is one Git commit that Flux applies, never a write by
# catalyst-api on the object. It is a RENDER assertion, not a grep of the
# template source: a `{{- if }}` that gated the rule off would leave the
# source string present and the live SA refused.
#
# helm and yq only.
#
# Usage: bash tests/cutover-driver-webapplicationfirewall-read-rbac.sh [CHART_DIR]

set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
REPO_ROOT="$(cd "$CHART_DIR/../../.." && pwd)"
bash "$REPO_ROOT/scripts/helm-dep.sh" build "$CHART_DIR" > /dev/null
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
cd "$CHART_DIR"

TEMPLATE="templates/clusterrole-cutover-driver.yaml"
KINDS_GO="$REPO_ROOT/products/catalyst/bootstrap/api/internal/k8scache/kinds.go"

# The group and resource the informer of the kind webapplicationfirewall watches.
GVR_LINE="$(grep -E 'Name: KindWebApplicationFirewall,' "$KINDS_GO" || true)"
GROUP="$(sed -n -E 's/.*Group: "([^"]+)".*/\1/p' <<< "$GVR_LINE")"
RESOURCE="$(sed -n -E 's/.*Resource: "([^"]+)".*/\1/p' <<< "$GVR_LINE")"
if [ -z "$GROUP" ] || [ -z "$RESOURCE" ]; then
  echo "FAIL: the kind webapplicationfirewall of $KINDS_GO names no group or resource: the test would compare nothing" >&2
  exit 1
fi

helm template rbacgate . --show-only "$TEMPLATE" > "$TMP/cr.yaml"

# Vacuity check: a render that produced nothing would let every
# "verb is NOT granted" assertion below pass on air.
if [ "$(yq -r 'select(.kind == "ClusterRole") | .kind' "$TMP/cr.yaml")" != "ClusterRole" ]; then
  echo "FAIL: $TEMPLATE rendered no ClusterRole: the gate would be testing nothing."
  exit 1
fi
RULE_COUNT="$(yq -r 'select(.kind == "ClusterRole") | .rules | length' "$TMP/cr.yaml")"
if [ "${RULE_COUNT:-0}" -lt 20 ]; then
  echo "FAIL: the rendered ClusterRole has only ${RULE_COUNT} rules: the render looks truncated."
  exit 1
fi

# verbs_for: one verb per line, the union over every rule that covers
# $GROUP/$RESOURCE (RBAC rules add up, so one block is not the evidence).
verbs_for() {
  # One line "<group>|<resource>|<verb>" per triple a rule grants.
  yq -r 'select(.kind == "ClusterRole") | .rules[] | . as $r
    | .apiGroups[] as $g | $r.resources[] as $s | $r.verbs[] as $v
    | $g + "|" + $s + "|" + $v' "$TMP/cr.yaml" |
    awk -F'|' -v g="$GROUP" -v r="$RESOURCE" '($1 == g || $1 == "*") && ($2 == r || $2 == "*") { print $3 }' |
    sort -u
}

fail=0
# Read once into a variable: each assertion then reads a here-string, never a
# pipe that grep -q could close early under pipefail.
VERBS="$(verbs_for)"

assert_granted() {
  local verb="$1"
  if grep -qxF -- "$verb" <<< "$VERBS"; then
    echo "PASS: ${GROUP}/${RESOURCE} grants '${verb}'"
  else
    echo "FAIL: ${GROUP}/${RESOURCE} does NOT grant '${verb}': the informer of the kind webapplicationfirewall is refused and the Firewalls page shows no firewall"
    echo "      granted verbs: $(tr '\n' ' ' <<< "$VERBS")"
    fail=1
  fi
}

assert_not_granted() {
  local verb="$1"
  if grep -qxF -- "$verb" <<< "$VERBS"; then
    echo "FAIL: ${GROUP}/${RESOURCE} grants '${verb}': catalyst-api never writes a WebApplicationFirewall (a choice is one Git commit and Flux applies it)"
    fail=1
  else
    echo "PASS: ${GROUP}/${RESOURCE} correctly withholds '${verb}'"
  fi
}

echo "── GRANTED — the verbs the informer needs ──"
assert_granted get
assert_granted list
assert_granted watch

echo "── NOT GRANTED — least privilege ──"
for verb in create update patch delete deletecollection '*'; do
  assert_not_granted "$verb"
done

if [ "$fail" -ne 0 ]; then
  echo
  echo "cutover-driver-webapplicationfirewall-read-rbac: FAILED"
  exit 1
fi
echo
echo "cutover-driver-webapplicationfirewall-read-rbac: all assertions passed"
