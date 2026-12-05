#!/usr/bin/env bash
# bp-catalyst-platform: no role of the chart writes a kind the intent lock
# denies (CTL-178).
#
# The lock (templates/intent-lock/) refuses a create, a delete and a change of
# spec of a kind at deny to every account but the Flux writers. A role that
# keeps such a verb holds a grant the lock refuses, and the account of the API
# holds none at all: the API commits a change to Git and Flux applies it.
#   0. The judge refuses exactly the cells of its table (every combination of
#      verb, account, group and resource), so each rule below can fail.
# Render cases (helm and yq, no cluster), on one render with every switch that
# renders a Role or a ClusterRole turned on:
#   1. Every template that holds a Role or a ClusterRole renders, except
#      templates/catalyst-gitea-token-secret.yaml, which renders only when a
#      lookup on a cluster finds the Gitea admin Secret (its Roles name
#      Secrets only).
#   2. The kinds at deny are read from the rendered bindings of the lock whose
#      actions hold Deny; they are exactly the kinds of the stages that
#      values.yaml sets to deny (intentLock.resources of each).
#   3. No Role or ClusterRole grants create, delete, deletecollection or * on
#      a kind at deny; a wildcard group or resource matches every kind.
#   4. No role bound to the service account of Deployment catalyst-api grants
#      update or patch on a kind at deny either. Another role may keep them:
#      the lock admits a write that leaves spec unchanged, and the application
#      controller adds and removes its finalizer with an update. Every role
#      bound to that account is rendered by the chart, so its rules are judged.
#
# Usage: bash tests/intent-lock-rbac.sh [CHART_DIR]
set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
"$(dirname "$0")/../../../../scripts/helm-dep.sh" build --skip-refresh "$CHART_DIR" > /dev/null
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
cd "$CHART_DIR"
fail() { echo "FAIL: $*" >&2; exit 1; }

# judge DENY API RULES: one line per refused grant. DENY holds group|resource,
# API kind|name of the roles bound to the API, RULES kind|name|group|resource|verb.
judge() {
  awk -F'|' '
    FILENAME == ARGV[1] { deny[++n] = $0; next }
    FILENAME == ARGV[2] { api[$0] = 1; next }
    {
      for (i = 1; i <= n; i++) {
        split(deny[i], k, "|")
        if (($3 != k[1] && $3 != "*") || ($4 != k[2] && $4 != "*")) continue
        if ($5 == "create" || $5 == "delete" || $5 == "deletecollection" || $5 == "*")
          print $1 " " $2 " grants " $5 " on " k[2] "." k[1] ", a kind at deny"
        else if (($5 == "update" || $5 == "patch") && (($1 "|" $2) in api))
          print $1 " " $2 ", bound to the account of the API, grants " $5 " on " k[2] "." k[1] ", a kind at deny"
      }
    }' "$1" "$2" "$3"
}

echo "[intent-lock-rbac] case 0: the judge refuses exactly the cells of its table"
echo 'apps.openova.io|applications' > "$TMP/t-deny.txt"
echo 'ClusterRole|api' > "$TMP/t-api.txt"
# verb, account (api: bound to the API), then one cell per group (apps.openova.io, *, other.io)
# times resource (applications, *, applications/status, others): R refused, - admitted.
while read -r verb role want; do
  got=""
  for g in apps.openova.io '*' other.io; do
    for r in applications '*' applications/status others; do
      echo "ClusterRole|$role|$g|$r|$verb" > "$TMP/t-rules.txt"
      if [ -n "$(judge "$TMP/t-deny.txt" "$TMP/t-api.txt" "$TMP/t-rules.txt")" ]; then got="${got}R"; else got="${got}-"; fi
    done
  done
  [ "$got" = "$want" ] || fail "judge: $verb by $role gives $got, want $want"
done <<'TABLE'
get api ------------
get other ------------
update api RR--RR------
update other ------------
patch api RR--RR------
patch other ------------
create api RR--RR------
create other RR--RR------
delete api RR--RR------
delete other RR--RR------
deletecollection api RR--RR------
deletecollection other RR--RR------
* api RR--RR------
* other RR--RR------
TABLE
echo "  PASS (14 rows of 12 cells)"

helm template lock . --set qaFixtures.enabled=true --set qaFixtures.cnpgPrimaryRegion=region-a \
  --set migrations.applicationsInstanceId.enabled=true --set ingress.marketplace.enabled=true \
  --set global.sovereignFQDN=t01.omani.works --set services.catalog.enabled=true --set services.projector.enabled=true \
  --set controllers.application.enabled=true --set controllers.environment.enabled=true \
  --set controllers.organization.enabled=true --set controllers.useraccess.enabled=true > "$TMP/all.yaml"

echo "[intent-lock-rbac] case 1: every template with a role renders"
grep -r -l -E '^kind: (Cluster)?Role$' templates | sort > "$TMP/templates.txt"
while read -r t; do
  [ "$t" = templates/catalyst-gitea-token-secret.yaml ] && continue
  grep -q -x -F "# Source: bp-catalyst-platform/$t" "$TMP/all.yaml" || fail "$t renders nothing with the switches of this test"
done < "$TMP/templates.txt"
echo "  PASS ($(wc -l < "$TMP/templates.txt") templates)"

echo "[intent-lock-rbac] case 2: the kinds at deny, from the rendered bindings"
yq e -N 'select(.kind == "ValidatingAdmissionPolicyBinding") | select(.spec.validationActions[] == "Deny") | .spec.matchResources.resourceRules[] | .apiGroups[] as $g | .resources[] | $g + "|" + .' "$TMP/all.yaml" > "$TMP/kinds.txt"
sort -u -o "$TMP/deny.txt" "$TMP/kinds.txt"
[ -s "$TMP/deny.txt" ] || fail "no binding of the lock carries Deny"
yq e -N '.intentLock as $l | $l.stages | to_entries | .[] | select(.value == "deny") | .key as $s | $l.resources[$s][] | .apiGroup as $g | .resources[] | $g + "|" + .' values.yaml | sort -u > "$TMP/want.txt"
[ -s "$TMP/want.txt" ] || fail "values.yaml sets no stage with a kind to deny"
cmp -s "$TMP/want.txt" "$TMP/deny.txt" || fail "the bindings at Deny match $(tr '\n' ' ' < "$TMP/deny.txt")but the stages at deny in values.yaml name $(tr '\n' ' ' < "$TMP/want.txt")"
echo "  PASS ($(tr '\n' ' ' < "$TMP/deny.txt"))"

echo "[intent-lock-rbac] cases 3 and 4: no role writes a kind at deny beyond what the lock admits"
SA="$(yq e -N 'select(.kind == "Deployment" and .metadata.name == "catalyst-api") | .spec.template.spec.serviceAccountName' "$TMP/all.yaml")"
[ -n "$SA" ] || fail "no Deployment catalyst-api with a service account in the render"
yq e -N 'select(.kind == "ClusterRoleBinding" or .kind == "RoleBinding") | .roleRef as $r | .subjects[] | select(.kind == "ServiceAccount") | .name + "|" + $r.kind + "|" + $r.name' "$TMP/all.yaml" > "$TMP/bound.txt"
awk -F'|' -v sa="$SA" '$1 == sa { print $2 "|" $3 }' "$TMP/bound.txt" > "$TMP/api.txt"
[ -s "$TMP/api.txt" ] || fail "no role is bound to the service account $SA"
yq e -N 'select(.kind == "ClusterRole" or .kind == "Role") | .kind as $k | .metadata.name as $n | .rules[] | .verbs[] as $v | .apiGroups[] as $g | .resources[] | $k + "|" + $n + "|" + $g + "|" + . + "|" + $v' "$TMP/all.yaml" > "$TMP/rules.txt"
[ -s "$TMP/rules.txt" ] || fail "the render holds no rule of a Role or a ClusterRole"
yq e -N 'select(.kind == "ClusterRole" or .kind == "Role") | .kind + "|" + .metadata.name' "$TMP/all.yaml" > "$TMP/roles.txt"
out="$(awk 'FILENAME == ARGV[1] { have[$0] = 1; next } !($0 in have) { print "the account of the API is bound to " $0 ", a role the chart does not render, so its rules cannot be judged" }' "$TMP/roles.txt" "$TMP/api.txt")"
[ -z "$out" ] || fail "$out"
out="$(judge "$TMP/deny.txt" "$TMP/api.txt" "$TMP/rules.txt")"
[ -z "$out" ] || fail "$out"
echo "  PASS ($(cut -d'|' -f1,2 "$TMP/rules.txt" | sort -u | wc -l) roles; the account of the API is $SA)"
echo "[intent-lock-rbac] all cases passed"
