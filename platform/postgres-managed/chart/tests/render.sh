#!/usr/bin/env bash
# bp-postgres-managed chart test: bash platform/postgres-managed/chart/tests/render.sh [chart dir, default: this chart]
#
# R  The render (helm template, yq). A release with Contexts renders one PostgresInstance and nothing
#    else; its name, namespace and spec are the values the chart's rule gives, computed here
#    independently: one database per Context, named and owned by the Context's role, bound at the
#    Context's path. No label, annotation or field of it names a provider or selects one, so the
#    definition's default chooses. Every entry that is not a Context of postgres v1 of its own
#    consumer, and every server value the definition PostgresInstance would refuse at admission, is
#    refused at the render. The values the NodePort guard switches the chart on with render the one
#    PostgresInstance.
set -euo pipefail
CHART=${1:-$(cd "$(dirname "$0")/.." && pwd)}
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
export LC_ALL=C
FAIL=0
check() { if "${@:2}"; then echo "  PASS  $1"; else echo "  FAIL  $1"; FAIL=1; fi; }

ctx() {  # ctx <namespace> <name> <alias> [extra JSON fields] -> one canonical Context entry
  printf '{"name":"%s","capability":"postgres","contract":"v1","alias":"%s","consumer":{"blueprint":"bp-capability-probe","application":"%s","namespace":"%s","mode":"shared"},"binding":{"path":"mounted/data/%s/shared/binding-%s/e1"}%s}' \
    "$2" "$3" "$2" "$1" "$1" "$3" "${4:-}"
}
render() {  # render <out> <databases JSON> [helm flags]
  local out=$1 dbs=$2
  shift 2
  helm template pm "$CHART" --namespace catalyst-infra --set-json "databases=$dbs" "$@" >"$out"
}
refused() {  # refused <message> <databases JSON> [helm flags]
  local msg=$1 dbs=$2
  shift 2
  ! helm template pm "$CHART" --namespace catalyst-infra --set-json "databases=$dbs" "$@" >/dev/null 2>"$TMP/err" &&
    grep -q -F -- "$msg" "$TMP/err"
}
q() { yq ea "[$1] | .[]" "$2"; }   # q <expression> <render>: every result, one document read as one list
docs() { yq ea '[select(. != null)] | length' "$1"; }
expected_instance() {  # the chart's rule: pg-<release name cut to 51>-<first 8 hex of sha256 of the release name>
  printf 'pg-%s-%s' "$(printf '%s' "$1" | cut -c1-51 | sed 's/-$//')" "$(printf '%s' "$1" | sha256sum | cut -c1-8)"
}
expected_role() {  # the chart's rule: <name cut to 52, dashes as underscores>_<first 8 hex of sha256 of ns/name/alias>, c_ before a digit or pg
  local digest role
  digest=$(printf '%s/%s/%s' "$1" "$2" "$3" | sha256sum | cut -c1-8)
  role="$(printf '%s' "$2" | cut -c1-52 | sed 's/-$//' | tr '-' '_')_$digest"
  case $role in [0-9]* | pg*) role="c_$role" ;; esac
  printf '%s' "$role"
}
db() {  # db <namespace> <name> <alias> [epoch] -> the spec.databases entry the chart must render, as JSON
  local role
  role=$(expected_role "$1" "$2" "$3")
  printf '{"name":"%s","owner":"%s","binding":{"path":"mounted/data/%s/shared/binding-%s/e%s"}}' "$role" "$role" "$1" "$3" "${4:-1}"
}
DEFAULTS='"version":"17","size":"small","storageGiB":40,"highAvailability":false,"backupRetentionDays":7,"region":""'

echo "R  render"
I1=$(expected_instance pm)
render "$TMP/one.yaml" "[$(ctx acme probe database)]"
check "R1 one Context renders exactly one object, a PostgresInstance of compose.openova.io/v1alpha1" \
  test "$(docs "$TMP/one.yaml") $(q '.apiVersion + " " + .kind' "$TMP/one.yaml")" = "1 compose.openova.io/v1alpha1 PostgresInstance"
check "R1 its name is $I1, the chart's name for the release pm, in catalyst-infra" \
  test "$(q '.metadata.name + " " + .metadata.namespace' "$TMP/one.yaml")" = "$I1 catalyst-infra"
check "R1 its spec is the server's defaults and one database, named and owned by the Context's role, bound at its path" \
  test "$(q '.spec | to_json(0)' "$TMP/one.yaml")" = "{$DEFAULTS,\"databases\":[$(db acme probe database)]}"
check "R1 it carries the Blueprint's four labels and no other" \
  test "$(q '.metadata.labels | to_json(0)' "$TMP/one.yaml")" = '{"app.kubernetes.io/name":"bp-postgres-managed","app.kubernetes.io/instance":"pm","app.kubernetes.io/managed-by":"Helm","catalyst.openova.io/blueprint":"bp-postgres-managed"}'
check "R1 it names no Composition and no provider: the definition's default chooses the pack" \
  test "$(q '.spec | has("crossplane") or has("compositionRef") or has("compositionSelector")' "$TMP/one.yaml")" = false
check "R1 no label or annotation of it names a provider, in its key or its value" \
  test "$(q '[((.metadata.labels // {}) * (.metadata.annotations // {})) | to_entries | .[] | select((.key + " " + .value) | test("(?i)provider|huawei|aws|azure|gcp|hetzner"))] | length' "$TMP/one.yaml")" = 0
check "R1 no field of it, at any depth, is a selector or a reference to a Composition" \
  test "$(q '[.. | select(tag == "!!map") | keys | .[] | select(test("(?i)selector|compositionref|matchlabels"))] | length' "$TMP/one.yaml")" = 0

render "$TMP/two.yaml" "[$(ctx acme probe database),$(ctx beta probe database)]"
check "R2 two Contexts of one name in two namespaces render one PostgresInstance with two databases of two roles" \
  test "$(docs "$TMP/two.yaml") $(q '.spec.databases | to_json(0)' "$TMP/two.yaml")" = "1 [$(db acme probe database),$(db beta probe database)]"
render "$TMP/aliases.yaml" "[$(ctx acme probe database),$(ctx acme probe audit)]"
check "R2 two aliases of one consumer render two databases of two roles" \
  test "$(q '.spec.databases | to_json(0)' "$TMP/aliases.yaml")" = "[$(db acme probe database),$(db acme probe audit)]"
render "$TMP/e2.yaml" "[$(ctx acme probe database | sed 's#/e1"#/e2"#')]"
check "R3 a new epoch keeps the server and the role and moves the binding path only" \
  test "$(q '.metadata.name + " " + (.spec.databases | to_json(0))' "$TMP/e2.yaml")" = "$I1 [$(db acme probe database 2)]"
LONG=a-very-long-application-name-that-runs-past-fifty-two-chars-xy
render "$TMP/long.yaml" "[$(ctx acme "$LONG" database)]"
check "R4 a long name is cut, the role stays within 63 characters" \
  test "$(q '.spec.databases[0].name' "$TMP/long.yaml")" = "$(expected_role acme "$LONG" database)" -a "$(q '.spec.databases[0].name | length' "$TMP/long.yaml")" -le 63
N51="$(printf 'n%.0s' $(seq 1 51))"
CUT="$N51-tail"   # its 52nd character is a dash
render "$TMP/cut.yaml" "[$(ctx acme "$CUT" database)]"
check "R4 a name cut at a dash drops the dash: the role is the 51 characters, one underscore and the digest, never two underscores" \
  test "$(q '.spec.databases[0].name' "$TMP/cut.yaml")" = "${N51}_$(printf 'acme/%s/database' "$CUT" | sha256sum | cut -c1-8)"
LONGREL="$(printf 'r%.0s' $(seq 1 50))-ab"   # 53 characters, the longest release name helm takes; its 51st is a dash
helm template "$LONGREL" "$CHART" --namespace catalyst-infra --set-json "databases=[$(ctx acme probe database)]" >"$TMP/longrel.yaml"
check "R4 the longest release name is cut at a dash, the server's name stays a DNS label of 62 characters" \
  test "$(q '.metadata.name' "$TMP/longrel.yaml") $(q '.metadata.name | length' "$TMP/longrel.yaml")" = "$(expected_instance "$LONGREL") 62"
render "$TMP/prefix.yaml" "[$(ctx acme pgadmin database),$(ctx acme 9lives audit),$(ctx acme pg-sync logs),$(ctx acme pager mail)]"
check "R4 a role that would start with pg or a digit gets c_, as the definition refuses a pg start; another name does not" \
  test "$(q '.spec.databases[].name' "$TMP/prefix.yaml" | tr '\n' ' ')" = "c_pgadmin_$(printf 'acme/pgadmin/database' | sha256sum | cut -c1-8) c_9lives_$(printf 'acme/9lives/audit' | sha256sum | cut -c1-8) c_pg_sync_$(printf 'acme/pg-sync/logs' | sha256sum | cut -c1-8) pager_$(printf 'acme/pager/mail' | sha256sum | cut -c1-8) "
render "$TMP/none.yaml" "[]"
check "R5 no Context renders nothing" test "$(docs "$TMP/none.yaml")" = 0
helm template pm "$CHART" --namespace acme >"$TMP/none-elsewhere.yaml"
check "R5 and a release without a Context may run in any namespace" test "$(docs "$TMP/none-elsewhere.yaml")" = 0
MANY=""
for n in $(seq 1 64); do MANY="$MANY${MANY:+,}$(ctx "n$n" probe database)"; done
render "$TMP/many.yaml" "[$MANY]"
check "R5 64 Contexts render one PostgresInstance with 64 databases" test "$(docs "$TMP/many.yaml") $(q '.spec.databases | length' "$TMP/many.yaml")" = "1 64"
check "R6 refuses 65 Contexts, more than the definition holds" \
  refused 'databases and organizationContexts have 65 Contexts, more than 64, the most one PostgresInstance holds' "[$MANY,$(ctx n65 probe database)]"

# The server values, one row each: <label> | <server JSON> | ok <the spec fields but databases, as JSON> or refused <message>.
while IFS='|' read -r label server want; do
  [ -n "$label" ] || continue
  label=$(echo "$label" | sed 's/^ *//;s/ *$//') server=$(echo "$server" | sed 's/^ *//;s/ *$//') want=$(echo "$want" | sed 's/^ *//;s/ *$//')
  case $want in
    ok\ *)
      render "$TMP/server.yaml" "[$(ctx acme probe database)]" --set-json "server=$server"
      check "R5 server $label renders" test "$(q '.spec | del(.databases) | to_json(0)' "$TMP/server.yaml")" = "${want#ok }" ;;
    refused\ *)
      check "R6 server $label is refused" refused "${want#refused }" "[$(ctx acme probe database)]" --set-json "server=$server" ;;
  esac
done <<'ROWS'
every field set            | {"version":"15","size":"large","storageGiB":4000,"highAvailability":true,"backupRetentionDays":35,"region":"me-east-215-a"} | ok {"version":"15","size":"large","storageGiB":4000,"highAvailability":true,"backupRetentionDays":35,"region":"me-east-215-a"}
the low ends               | {"version":"16","size":"medium","storageGiB":10,"backupRetentionDays":1}                                                    | ok {"version":"16","size":"medium","storageGiB":10,"highAvailability":false,"backupRetentionDays":1,"region":""}
a version as a number      | {"version":17}                                                                                                              | ok {"version":"17","size":"small","storageGiB":40,"highAvailability":false,"backupRetentionDays":7,"region":""}
an empty server            | {}                                                                                                                          | ok {"version":"17","size":"small","storageGiB":40,"highAvailability":false,"backupRetentionDays":7,"region":""}
version 14                 | {"version":"14"}                                                                                                            | refused server.version "14" is not 15, 16 or 17
size xlarge                | {"size":"xlarge"}                                                                                                           | refused server.size "xlarge" is not small, medium or large
storage 9                  | {"storageGiB":9}                                                                                                            | refused server.storageGiB 9 is not a whole number from 10 to 4000
storage 4001               | {"storageGiB":4001}                                                                                                         | refused server.storageGiB 4001 is not a whole number from 10 to 4000
storage 40.5               | {"storageGiB":40.5}                                                                                                         | refused server.storageGiB 40.5 is not a whole number from 10 to 4000
storage as a string        | {"storageGiB":"40"}                                                                                                         | refused server.storageGiB 40 is not a number
retention 0                | {"backupRetentionDays":0}                                                                                                   | refused server.backupRetentionDays 0 is not a whole number from 1 to 35
retention 36               | {"backupRetentionDays":36}                                                                                                  | refused server.backupRetentionDays 36 is not a whole number from 1 to 35
high availability yes      | {"highAvailability":"yes"}                                                                                                  | refused server.highAvailability yes is not true or false
a region not a code        | {"region":"Me_East"}                                                                                                        | refused server.region "Me_East" is not a region code
a server not a map         | "small"                                                                                                                     | refused server is not a map
ROWS

check "R6 refuses an entry that is not a map" refused 'databases[0] is not a map' '["probe"]'
check "R6 refuses another capability" refused 'capability "object-storage", want postgres' \
  "[$(ctx acme probe database | sed 's/"postgres"/"object-storage"/')]"
check "R6 refuses another contract version" refused 'contract "v2", want v1' "[$(ctx acme probe database | sed 's/"v1"/"v2"/')]"
check "R6 refuses a consumer that is not a map" refused 'databases[0]: consumer is not a map' \
  "[$(ctx acme probe database | sed 's/"consumer":{[^}]*}/"consumer":"acme"/')]"
check "R6 refuses a consumer namespace that is not a namespace" refused 'consumer.namespace "Acme" is not a namespace' "[$(ctx Acme probe database)]"
check "R6 refuses a binding that is not a map" refused 'databases[0]: binding is not a map' \
  "[$(ctx acme probe database | sed 's/"binding":{[^}]*}/"binding":"e1"/')]"
check "R6 refuses a binding path of another namespace" \
  refused 'binding.path "mounted/data/other/shared/binding-database/e1" is not mounted/data/acme/shared/binding-database/e<N>' \
  "[$(ctx acme probe database | sed 's#mounted/data/acme#mounted/data/other#')]"
check "R6 refuses a binding path of another alias" \
  refused 'is not mounted/data/acme/shared/binding-database/e<N>' "[$(ctx acme probe database | sed 's#binding-database#binding-audit#')]"
check "R6 refuses an epoch 0" refused 'is not mounted/data/acme/shared/binding-database/e<N>' "[$(ctx acme probe database | sed 's#/e1"#/e0"#')]"
check "R6 refuses a name that is not an Application name" refused 'name "Probe_1" is not an Application name' "[$(ctx acme Probe_1 database)]"
check "R6 refuses an alias that is not an alias" refused 'alias "9x" is not an alias' "[$(ctx acme probe 9x)]"
check "R6 refuses a Context listed twice" refused 'the Context acme/probe/database is listed twice' "[$(ctx acme probe database),$(ctx acme probe database)]"
check "R6 refuses two Contexts of one namespace and alias, one binding path" \
  refused 'the Context acme/other/database is bound to mounted/data/acme/shared/binding-database, the binding of the Context acme/probe/database' \
  "[$(ctx acme probe database),$(ctx acme other database)]"
check "R6 refuses a release with Contexts outside catalyst-infra" \
  bash -c '! helm template pm "$1" --namespace acme --set-json "databases=[$2]" >/dev/null 2>"$3" && grep -q -F "a release with Contexts runs in namespace catalyst-infra (namespace), not acme" "$3"' \
  _ "$CHART" "$(ctx acme probe database)" "$TMP/err"

echo "R8 the Organizations' sections (organizationContexts) beside databases"
render "$TMP/merged.yaml" "[$(ctx acme probe database)]" --set-json "organizationContexts={\"o\":{\"acme-prod\":[$(ctx acme-prod probe database)]}}"
check "R8 one Context of databases and one of a section render one PostgresInstance with two databases, in that order" \
  test "$(docs "$TMP/merged.yaml") $(q '.spec.databases | to_json(0)' "$TMP/merged.yaml")" = "1 [$(db acme probe database),$(db acme-prod probe database)]"
check "R8 refuses a section entry of another namespace" refused "consumer.namespace \"acme\" is not the section's namespace other" '[]' \
  --set-json "organizationContexts={\"o\":{\"other\":[$(ctx acme probe database)]}}"
check "R8 refuses a Context in databases and in a section" refused 'the Context acme/probe/database is listed twice' "[$(ctx acme probe database)]" \
  --set-json "organizationContexts={\"o\":{\"acme\":[$(ctx acme probe database)]}}"
check "R8 refuses a section that is not a list" refused 'organizationContexts.o.acme is not a list' '[]' \
  --set-json 'organizationContexts={"o":{"acme":{"name":"x"}}}'
check "R8 refuses 65 Contexts of databases and sections together" \
  refused 'databases and organizationContexts have 65 Contexts, more than 64' "[$MANY]" \
  --set-json "organizationContexts={\"o\":{\"n65\":[$(ctx n65 probe database)]}}"

# R9 The cases the install route's Go check reads too (tests/contexts.json): the same verdict, the same message.
CASES=$(dirname "$0")/contexts.json
for i in $(seq 0 $(($(jq '.cases | length' "$CASES") - 1))); do
  name=$(jq -r ".cases[$i].case" "$CASES")
  want=$(jq -r ".cases[$i][\"bp-postgres-managed\"]" "$CASES")
  entry=$(jq -c ".base * .cases[$i].set" "$CASES")
  if [ -z "$want" ]; then check "R9 renders $name" render "$TMP/case.yaml" "[$entry]"
  else check "R9 refuses $name" refused ": $want" "[$entry]"; fi
done

# R10 The whole documents of tests/contexts.json (documents), which the API's CheckDocument reads too: the
#     shape, the most Contexts, the section's namespace, a Context listed twice, one binding path, the release.
DOCUMENT='.base as $b | .documents[$i] as $d
  | ($d.document | if type == "object" then with_entries(.value |= (if type == "object" then with_entries(.value |=
      (if type == "array" then map(if type == "object" then $b * . else . end) else . end)) else . end)) else . end) as $doc
  | reduce (($d.fill // {}) | to_entries[]) as $f ($doc; .[$f.key][$f.key] += [range(1; $f.value + 1) | $b * {name: "c\(.)",
      alias: "a\(.)", consumer: {namespace: $f.key}, binding: {path: "mounted/data/\($f.key)/shared/binding-a\(.)/e1"}}])'
for i in $(seq 0 $(($(jq '.documents | length' "$CASES") - 1))); do
  name=$(jq -r ".documents[$i].case" "$CASES")
  want=$(jq -r ".documents[$i][\"bp-postgres-managed\"]" "$CASES")
  doc=$(jq -c --argjson i "$i" "$DOCUMENT" "$CASES")
  release=(--namespace "$(jq -r ".documents[$i].release // \"catalyst-infra\"" "$CASES")")
  if [ -z "$want" ]; then check "R10 renders $name" render "$TMP/doc.yaml" '[]' --set-json "organizationContexts=$doc" "${release[@]}"
  else check "R10 refuses $name" refused "bp-postgres-managed: $want" '[]' --set-json "organizationContexts=$doc" "${release[@]}"; fi
done

# R11 Every document the API projects for a case of the shared file, tests/projected.json (written and checked by
#     the API's Go test TestProjectedDocumentsAreCommitted), renders: a document the API writes, the chart accepts.
PROJECTED=$(dirname "$0")/projected.json
for i in $(seq 0 $(($(jq '.documents | length' "$PROJECTED") - 1))); do
  doc=$(jq -c ".documents[$i].organizationContexts" "$PROJECTED")
  check "R11 renders the projection of $(jq -r ".documents[$i].case" "$PROJECTED")" render "$TMP/doc.yaml" '[]' \
    --set-json "organizationContexts=$doc" --namespace catalyst-infra
done

# The values the NodePort guard renders the chart with, as it renders it: no --namespace, so default.
helm template pm "$CHART" --include-crds -f "$CHART/ci/nodeport-render-values.yaml" >"$TMP/guard.yaml"
check "R7 the NodePort guard's values render one PostgresInstance, $I1, in namespace default" \
  test "$(docs "$TMP/guard.yaml") $(q '.kind + " " + .metadata.name + " " + .metadata.namespace' "$TMP/guard.yaml")" = "1 PostgresInstance $I1 default"

if [ "$FAIL" -ne 0 ]; then
  echo "bp-postgres-managed chart test: FAIL"
  exit 1
fi
echo "bp-postgres-managed chart test: PASS"
