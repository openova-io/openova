#!/usr/bin/env bash
# bp-catalyst-platform: the retire gate of kit slot 16c names every workload
# of the Organization services that logs in to the shared database (SEC-645).
#
# The Organization services and their document store (FerretDB) run on their own
# Cluster org-pg. The substitutes SOVEREIGN_ORG_PG_HOST, _SECRET and
# _OWN_CLUSTER of slot 13 point them at the shared instance shared-pg-c, as its
# owner `org`. The retire gate (platform/postgres/chart/templates/
# retire-gate.yaml) ends that login; it must know each of these workloads.
#
#   W1  the substitutes as the kit has them: org-pg renders, no workload reads
#       org-database-secret, nothing dials the shared instances.
#   W2  the substitutes set: the workloads that read org-database-secret, or
#       take the database host, are exactly the gate's entries of org-services
#       (retireGate.consumers of slot 16c), each entry with that Secret. A
#       workload that takes the host only for a static role of its own (its pod
#       mounts the SecretProviderClass organizations-db and no org-database-secret)
#       is none of them: the end of the owner login does not touch it.
#   W3  the Organization service and its CronJob that erases old documents log in
#       to the Organizations' database with the static role that slot 16d
#       declares for the service, as the service account of that role.
#
# Usage: bash tests/org-database-retire-gate.sh [CHART_DIR] (helm 3, yq v4).
# No cluster.
export KUBECONFIG=/dev/null LC_ALL=C
set -euo pipefail
chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
kit="$(cd "$chart_dir/../../.." && pwd)/clusters/_template/bootstrap-kit"
# The chart depends on platform/secrets-lib (SEC-216): build it into charts/ before the first render.
helm dependency build --skip-refresh "$chart_dir" > /dev/null
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
FAIL=0
fail() { echo "FAIL: $*" >&2; FAIL=1; }
pass() { echo "PASS: $*"; }
HOST=shared-pg-c-rw.shared-data.svc.cluster.local

# render <out> <host> <secret> <own>: slot 13's orgPostgres with the substitutes.
render() {
  yq 'select(.kind == "HelmRelease" and .metadata.name == "bp-catalyst-platform") | {"orgPostgres": .spec.values.orgPostgres}' "$kit/13-bp-catalyst-platform.yaml" \
    | sed -e "s/\${SOVEREIGN_ORG_PG_HOST:=}/$2/" -e "s/\${SOVEREIGN_ORG_PG_SECRET:=}/$3/" -e "s/\${SOVEREIGN_ORG_PG_OWN_CLUSTER:=true}/$4/" \
      -e 's/\${[A-Z_0-9]*:[=-]\([^}]*\)}/\1/g' > "$1.values"
  helm template catalyst-platform "$chart_dir" --namespace catalyst-system --api-versions postgresql.cnpg.io/v1 \
    --set ingress.marketplace.enabled=true -f "$1.values" > "$1"
}
W='select(.kind == "Deployment" or .kind == "StatefulSet" or .kind == "DaemonSet" or .kind == "Job" or .kind == "CronJob")'
# users <render>: "<namespace> <kind> <name>" of each workload with a reference
# to the shared login, to the host key of ConfigMap org-services-config, or
# with the shared host in a value, but not those that need the host only for a
# login of their own. A pod that also reads the shared login stays in the list.
users() {
  S=org-database-secret H="$HOST" yq ea -N "[$W | select([.. | select(tag == \"!!map\") | select(.name == strenv(S) or .secretName == strenv(S) or .key == \"POSTGRES_HOST\")] + [.. | select(tag == \"!!str\") | select(contains(strenv(H)))] | length > 0) | .metadata.namespace + \" \" + .kind + \" \" + .metadata.name] | .[]" "$1" | sort -u | grep -vxF "$(own_login "$1" | grep -vxF "$(owner_login "$1")" || true)"
}
# owner_login <render>: the workloads that read the shared login.
owner_login() {
  S=org-database-secret yq ea -N "[$W | select([.. | select(tag == \"!!map\") | select(.name == strenv(S) or .secretName == strenv(S))] | length > 0) | .metadata.namespace + \" \" + .kind + \" \" + .metadata.name] | .[]" "$1" | sort -u
}
# own_login <render>: the workloads whose pod mounts the login of the service's own role.
own_login() {
  yq ea -N "[$W | select([.. | select(tag == \"!!map\") | select(.secretProviderClass == \"organizations-db\")] | length > 0) | .metadata.namespace + \" \" + .kind + \" \" + .metadata.name] | .[]" "$1" | sort -u
}

render "$tmp/own.yaml" "" "" true
c="$(yq ea '[select(.kind == "Cluster" and .metadata.name == "org-pg")] | length' "$tmp/own.yaml")"
[ "$c" = 1 ] && pass "W1 the kit's default renders the own Cluster org-pg" || fail "W1 the kit's default renders $c Clusters org-pg"
n="$(yq ea -N "$W" "$tmp/own.yaml" | grep -nE 'org-database-secret|\.shared-data\.' || true)"
[ -z "$n" ] && pass "W1 no workload reads the shared login or names a shared instance" || fail "W1 the kit's default still uses the shared instance: $n"

render "$tmp/shared.yaml" "$HOST" org-database-secret false
got="$(users "$tmp/shared.yaml")"
gate="$(yq 'select(.metadata.name == "bp-postgres-shared-retire") | .spec.values.retireGate.consumers[] | select(.namespace == "org-services") | select(.secrets | contains(["org-database-secret"])) | .namespace + " " + .kind + " " + .name' "$kit/16c-bp-postgres-shared-b.yaml" | sort -u)"
[ -n "$got" ] || fail "W2 no workload uses the shared instance with the substitutes set: nothing was judged"
if [ "$got" = "$gate" ]; then
  pass "W2 the gate names each user: $(printf '%s' "$got" | tr '\n' ';')"
else
  fail "W2 with the substitutes set the users of the shared instance are '$(printf '%s' "$got" | tr '\n' ';')', the retire gate of slot 16c names '$(printf '%s' "$gate" | tr '\n' ';')': the owner login could end while one of them needs it"
fi

mine="$(own_login "$tmp/shared.yaml")"
path="$(yq ea -N 'select(.kind == "SecretProviderClass" and .metadata.name == "organizations-db") | .spec.parameters.objects | from_yaml | .[].secretPath' "$tmp/shared.yaml" | sort -u)"
name="$(yq ea -N 'select(.kind == "Deployment" and .metadata.name == "organizations") | .spec.template.spec.containers[0].env[] | select(.name == "ORGANIZATIONS_DB_NAME") | .value' "$tmp/shared.yaml")"
declared="$(N="$name" yq 'select(.metadata.name == "bp-postgres-shared-c") | .spec.values as $v | $v.databaseCredentials.static[] | select(.database == strenv(N)) | . as $s | $v.databases[] | select(.name == $s.database and .owner == $s.setRole) | "secret/data/openova/apps/shared-data/db.static/" + $s.namespace + "/" + $s.serviceAccount + "/" + $s.database' "$kit/16d-bp-postgres-shared-c.yaml")"
account="$(yq ea -N "[$W | select([.. | select(tag == \"!!map\") | select(.secretProviderClass == \"organizations-db\")] | length > 0) | .. | select(tag == \"!!map\") | select(has(\"serviceAccountName\")) | .serviceAccountName] | .[]" "$tmp/shared.yaml" | sort -u)"
want='org-services CronJob organizations-erase-old-documents
org-services Deployment organizations'
if [ "$mine" = "$want" ] && [ "$account" = organizations ] && [ -n "$path" ] && [ "$path" = "$declared" ]; then
  pass "W3 the Organization service and its CronJob log in to database $name with the static role of slot 16d"
else
  fail "W3 with the substitutes set '$mine' reads the login '$path' as '$account'; slot 16d declares '$declared' for database '$name'"
fi

[ "$FAIL" -eq 0 ] || exit 1
echo "org-database-retire-gate: all checks passed"
