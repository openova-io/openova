#!/usr/bin/env bash
# bp-catalyst-platform — catalyst-api reads Organizations and writes none (CTL-209).
#
# Stage organizations of the intent lock is deny: Git owns every Organization
# and Flux writes it. catalyst-api creates, suspends, resumes and deletes one
# by a commit to the fleet repository, and gate check CTL-G04 refuses a
# Sovereign whose catalyst-api account may create, update, patch or delete
# the kind. This gate renders that account's ClusterRole and asserts it keeps
# get, list and watch on organizations and holds no write verb, deletecollection
# included, as the UNION of all rules. It is a RENDER assertion, not a grep of the template source: a
# `{{- if }}` can gate a rule on or off while the source string stays.
#
# Least privilege is asserted too — see the NOT-GRANTED section: the Flux
# teardown of a deleted Organization (per_org_flux.go teardownPerOrgFlux)
# runs under the organization-controller SA, which already carries delete on
# kustomizations + gitrepositories
# (templates/controllers/organization-controller-clusterrole.yaml). The
# catalyst-api SA must NOT be widened to those.
#
# Usage: bash tests/cutover-driver-organization-delete-rbac.sh [CHART_DIR]

set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
# The chart depends on platform/secrets-lib (SEC-216): build it into charts/ before the first render.
helm dependency build --skip-refresh "$CHART_DIR" > /dev/null
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

cd "$CHART_DIR"

TEMPLATE="templates/clusterrole-cutover-driver.yaml"

helm template rbacgate . --show-only "${TEMPLATE}" > "$TMP/cr.yaml"

# Vacuity check — a render that produced nothing would make every
# "verb is granted" assertion below trivially unfalsifiable in the
# other direction, and every "verb is NOT granted" assertion pass on air.
if ! grep -q "kind: ClusterRole" "$TMP/cr.yaml"; then
  echo "FAIL: ${TEMPLATE} rendered no ClusterRole — the gate would be testing nothing."
  exit 1
fi
RULE_COUNT=$(grep -c '^\s*- apiGroups:' "$TMP/cr.yaml" || true)
if [ "${RULE_COUNT:-0}" -lt 20 ]; then
  echo "FAIL: rendered ClusterRole has only ${RULE_COUNT} rules — render looks truncated."
  exit 1
fi

# ── verbs_for <apiGroup> <resource> ───────────────────────────────────
# Prints one verb per line for every rule in the rendered ClusterRole
# that covers <apiGroup>/<resource>. RBAC rules merge additively, so the
# effective grant is the UNION across rules — which is exactly why a
# source grep for a single block is not evidence.
verbs_for() {
  local group="$1" resource="$2"
  python3 - "$TMP/cr.yaml" "$group" "$resource" <<'PY'
import sys, yaml
path, group, resource = sys.argv[1], sys.argv[2], sys.argv[3]
verbs = set()
for doc in yaml.safe_load_all(open(path)):
    if not doc or doc.get("kind") != "ClusterRole":
        continue
    for rule in doc.get("rules") or []:
        groups = rule.get("apiGroups") or []
        resources = rule.get("resources") or []
        if group not in groups and "*" not in groups:
            continue
        if resource not in resources and "*" not in resources:
            continue
        verbs.update(rule.get("verbs") or [])
for v in sorted(verbs):
    print(v)
PY
}

fail=0

assert_granted() {
  local group="$1" resource="$2" verb="$3" why="${4:-read by the Organizations pages and the delete path}"
  if verbs_for "$group" "$resource" | grep -x "$verb" >/dev/null; then
    echo "PASS: ${group}/${resource} grants '${verb}'"
  else
    echo "FAIL: ${group}/${resource} does NOT grant '${verb}' — ${why}"
    echo "      granted verbs: $(verbs_for "$group" "$resource" | tr '\n' ' ')"
    fail=1
  fi
}

assert_not_granted() {
  local group="$1" resource="$2" verb="$3" why="${4:-not needed by any catalyst-api code path}"
  if verbs_for "$group" "$resource" | grep -x "$verb" >/dev/null; then
    echo "FAIL: ${group}/${resource} grants '${verb}' — ${why}"
    fail=1
  else
    echo "PASS: ${group}/${resource} correctly withholds '${verb}'"
  fi
}

echo "── GRANTED — the reads of the Organizations pages and the delete path ──"
# Asserted so a role that drops every rule on organizations, which would
# also hold no write verb, still fails.
assert_granted orgs.openova.io organizations get
assert_granted orgs.openova.io organizations list
assert_granted orgs.openova.io organizations watch

echo "── NOT GRANTED — Git owns every Organization (CTL-209), least privilege ──"
for verb in create update patch delete deletecollection; do
  assert_not_granted orgs.openova.io organizations "$verb" \
    "stage organizations of the intent lock is deny: an Organization is written through Git, never by catalyst-api (CTL-G04 refuses create, update, patch and delete)."
done
# Bolting delete onto the Flux kinds would pass every assertion above.
assert_not_granted kustomize.toolkit.fluxcd.io kustomizations delete \
  "the per-Org Flux teardown runs under the organization-controller SA, which already carries this verb; catalyst-api never deletes a Kustomization."
assert_not_granted source.toolkit.fluxcd.io gitrepositories delete \
  "same — organization-controller-clusterrole.yaml already grants it; catalyst-api never deletes a GitRepository."
assert_not_granted orgs.openova.io organizations '*' \
  "wildcard verbs on the tenancy root are never least privilege."

if [ "$fail" -ne 0 ]; then
  echo
  echo "cutover-driver-organization-delete-rbac: FAILED"
  exit 1
fi
echo
echo "cutover-driver-organization-delete-rbac: all assertions passed"
