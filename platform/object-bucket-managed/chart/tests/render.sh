#!/usr/bin/env bash
# bp-object-bucket-managed chart test: bash platform/object-bucket-managed/chart/tests/render.sh [chart dir, default: this chart]
#
# R  The render (helm template, yq). One Context renders one ObjectBucket and nothing else; its name,
#    namespace and spec are the values the chart's rule gives, computed here independently; no label,
#    annotation or field of it names a provider or selects one, so the definition's default chooses; every
#    entry that is not a Context of object-storage v1 of its own consumer, or that the definition
#    ObjectBucket would refuse at admission, is refused at the render. The values the NodePort guard
#    switches the chart on with render the one ObjectBucket.
set -euo pipefail
CHART=${1:-$(cd "$(dirname "$0")/.." && pwd)}
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
export LC_ALL=C
FAIL=0
check() { if "${@:2}"; then echo "  PASS  $1"; else echo "  FAIL  $1"; FAIL=1; fi; }

ctx() {  # ctx <namespace> <name> <alias> [extra JSON fields] -> one canonical Context entry
  printf '{"name":"%s","capability":"object-storage","contract":"v1","alias":"%s","consumer":{"blueprint":"bp-capability-probe","application":"%s","namespace":"%s","mode":"shared"},"binding":{"path":"mounted/data/%s/shared/binding-%s/e1"}%s}' \
    "$2" "$3" "$2" "$1" "$1" "$3" "${4:-}"
}
render() {  # render <out> <buckets JSON> [helm flags]
  local out=$1 buckets=$2
  shift 2
  helm template ob "$CHART" --namespace catalyst-infra --set-json "buckets=$buckets" "$@" >"$out"
}
refused() {  # refused <message> <buckets JSON> [helm flags]
  local msg=$1 buckets=$2
  shift 2
  ! helm template ob "$CHART" --namespace catalyst-infra --set-json "buckets=$buckets" "$@" >/dev/null 2>"$TMP/err" &&
    grep -q -F -- "$msg" "$TMP/err"
}
q() { yq ea "[$1] | .[]" "$2"; }   # q <expression> <render>: every result, one document read as one list
docs() { yq ea '[select(. != null)] | length' "$1"; }
expected_object() {  # the chart's rule: ob-<name cut to 51>-<first 8 hex of sha256 of ns/name/alias>
  local digest
  digest=$(printf '%s/%s/%s' "$1" "$2" "$3" | sha256sum | cut -c1-8)
  printf 'ob-%s-%s' "$(printf '%s' "$2" | cut -c1-51 | sed 's/-$//')" "$digest"
}

echo "R  render"
O1=$(expected_object acme probe objects)
render "$TMP/one.yaml" "[$(ctx acme probe objects)]"
check "R1 one Context renders exactly one object, an ObjectBucket of compose.openova.io/v1alpha1" \
  test "$(docs "$TMP/one.yaml") $(q '.apiVersion + " " + .kind' "$TMP/one.yaml")" = "1 compose.openova.io/v1alpha1 ObjectBucket"
check "R1 its name is $O1, the chart's name for acme/probe/objects, in catalyst-infra" \
  test "$(q '.metadata.name + " " + .metadata.namespace' "$TMP/one.yaml")" = "$O1 catalyst-infra"
check "R1 its spec is the binding path, versioning false and retention 0, nothing else" \
  test "$(q '.spec | to_json(0)' "$TMP/one.yaml")" = '{"binding":{"path":"mounted/data/acme/shared/binding-objects/e1"},"versioning":false,"retentionDays":0}'
check "R1 it is labelled with its consumer's namespace and alias" \
  test "$(q '.metadata.labels["catalyst.openova.io/context-namespace"] + " " + .metadata.labels["catalyst.openova.io/context-alias"]' "$TMP/one.yaml")" = "acme objects"
check "R1 it names no Composition and no provider: the definition's default chooses the pack" \
  test "$(q '.spec | has("crossplane") or has("compositionRef") or has("compositionSelector")' "$TMP/one.yaml")" = false
check "R1 no label or annotation of it names a provider, in its key or its value" \
  test "$(q '[((.metadata.labels // {}) * (.metadata.annotations // {})) | to_entries | .[] | select((.key + " " + .value) | test("(?i)provider|huawei|aws|azure|gcp|hetzner"))] | length' "$TMP/one.yaml")" = 0
check "R1 no field of it, at any depth, is a selector or a reference to a Composition" \
  test "$(q '[.. | select(tag == "!!map") | keys | .[] | select(test("(?i)selector|compositionref|matchlabels"))] | length' "$TMP/one.yaml")" = 0

render "$TMP/two.yaml" "[$(ctx acme probe objects),$(ctx beta probe objects)]"
O2=$(expected_object beta probe objects)
render "$TMP/id.yaml" "[$(ctx acme probe objects | sed 's/"mode":"shared"/"mode":"shared","organizationId":"second"/')]"
check "R2 an Organization's id is in the name: a second Organization of the name has another bucket" \
  test "$(q '.metadata.name' "$TMP/id.yaml")" = "$(expected_object acme probe objects/second)"
check "R2 two Contexts of one name in two namespaces render two ObjectBuckets of two names" \
  test "$(q '.metadata.name' "$TMP/two.yaml" | sort | tr '\n' ' ')" = "$(printf '%s\n%s\n' "$O1" "$O2" | sort | tr '\n' ' ')"
render "$TMP/e2.yaml" "[$(ctx acme probe objects | sed 's#/e1"#/e2"#')]"
check "R3 a new epoch keeps the object's name and moves its binding path only" \
  test "$(q '.metadata.name + " " + .spec.binding.path' "$TMP/e2.yaml")" = "$O1 mounted/data/acme/shared/binding-objects/e2"
LONG=a-very-long-application-name-that-runs-past-fifty-one-chars-x
render "$TMP/long.yaml" "[$(ctx acme "$LONG" objects)]"
check "R4 a long name is cut, the object's name stays a DNS label within 63 characters" \
  test "$(q '.metadata.name' "$TMP/long.yaml")" = "$(expected_object acme "$LONG" objects)" -a "$(q '.metadata.name | length' "$TMP/long.yaml")" -le 63
render "$TMP/none.yaml" "[]"
check "R5 no Context renders nothing" test "$(docs "$TMP/none.yaml")" = 0
helm template ob "$CHART" --namespace acme >"$TMP/none-elsewhere.yaml"
check "R5 and a release without a Context may run in any namespace" test "$(docs "$TMP/none-elsewhere.yaml")" = 0
render "$TMP/v.yaml" "[$(ctx acme probe objects ',"versioning":true')]"
check "R5 versioning true renders, with retention 0" test "$(q '.spec.versioning + " " + (.spec.retentionDays | tostring)' "$TMP/v.yaml")" = "true 0"
render "$TMP/r255.yaml" "[$(ctx acme probe objects ',"retentionDays":255')]"
check "R5 a retention of 255 days renders as the integer 255" test "$(q '.spec.retentionDays | tag + " " + tostring' "$TMP/r255.yaml")" = "!!int 255"

check "R6 refuses another capability" refused 'capability "postgres", want object-storage' \
  "[$(ctx acme probe objects | sed 's/"object-storage"/"postgres"/')]"
check "R6 refuses another contract version" refused 'contract "v2", want v1' "[$(ctx acme probe objects | sed 's/"v1"/"v2"/')]"
check "R6 refuses a binding path of another namespace" \
  refused 'binding.path "mounted/data/other/shared/binding-objects/e1" is not mounted/data/acme/shared/binding-objects/e<N>' \
  "[$(ctx acme probe objects | sed 's#mounted/data/acme#mounted/data/other#')]"
check "R6 refuses a binding path of another alias" \
  refused 'is not mounted/data/acme/shared/binding-objects/e<N>' "[$(ctx acme probe objects | sed 's#binding-objects#binding-logs#')]"
check "R6 refuses an epoch 0" refused 'is not mounted/data/acme/shared/binding-objects/e<N>' "[$(ctx acme probe objects | sed 's#/e1"#/e0"#')]"
check "R6 refuses a name that is not an Application name" refused 'name "Probe_1" is not an Application name' "[$(ctx acme Probe_1 objects)]"
check "R6 refuses an alias that is not an alias" refused 'alias "9x" is not an alias' "[$(ctx acme probe 9x)]"
check "R6 refuses a Context listed twice" refused 'the Context acme/probe/objects is listed twice' "[$(ctx acme probe objects),$(ctx acme probe objects)]"
check "R6 refuses versioning that is not a boolean" refused 'versioning yes is not true or false' "[$(ctx acme probe objects ',"versioning":"yes"')]"
check "R6 refuses a negative retention" refused 'retentionDays -1 is not a whole number of days, 0 or more' "[$(ctx acme probe objects ',"retentionDays":-1')]"
check "R6 refuses a fractional retention" refused 'retentionDays 1.5 is not a whole number of days, 0 or more' "[$(ctx acme probe objects ',"retentionDays":1.5')]"
check "R6 refuses a retention above 255 days, as the definition does" \
  refused 'retentionDays 256 is more than 255, the most a Context may move with to the in-cluster implementation' "[$(ctx acme probe objects ',"retentionDays":256')]"
check "R6 refuses versioning with a retention, as the definition's rule does" \
  refused 'versioning true with retentionDays 7 is not offered' "[$(ctx acme probe objects ',"versioning":true,"retentionDays":7')]"
check "R6 refuses a release with Contexts outside catalyst-infra" \
  bash -c '! helm template ob "$1" --namespace acme --set-json "buckets=[$2]" >/dev/null 2>"$3" && grep -q -F "a release with Contexts runs in namespace catalyst-infra (namespace), not acme" "$3"' \
  _ "$CHART" "$(ctx acme probe objects)" "$TMP/err"

echo "R8 the Organizations' sections (organizationContexts) beside buckets"
render "$TMP/merged.yaml" "[$(ctx acme probe objects)]" --set-json "organizationContexts={\"o\":{\"acme-prod\":[$(ctx acme-prod probe objects)]}}"
check "R8 one Context of buckets and one of a section render two ObjectBuckets" \
  test "$(q 'select(.kind == "ObjectBucket") | .metadata.name' "$TMP/merged.yaml" | sort | tr '\n' ' ')" = "$(printf '%s\n' "$(expected_object acme probe objects)" "$(expected_object acme-prod probe objects)" | sort | tr '\n' ' ')"
check "R8 refuses a section entry of another namespace" refused "consumer.namespace \"acme\" is not the section's namespace other" '[]' \
  --set-json "organizationContexts={\"o\":{\"other\":[$(ctx acme probe objects)]}}"
check "R8 refuses a Context in buckets and in a section" refused 'the Context acme/probe/objects is listed twice' "[$(ctx acme probe objects)]" \
  --set-json "organizationContexts={\"o\":{\"acme\":[$(ctx acme probe objects)]}}"
check "R8 refuses a section that is not a list" refused 'organizationContexts.o.acme is not a list' '[]' \
  --set-json 'organizationContexts={"o":{"acme":{"name":"x"}}}'

# R9 The cases the install route's Go check reads too (object-bucket/chart/tests/contexts.json): the same verdict,
# the same message.
CASES=$(dirname "$0")/../../../object-bucket/chart/tests/contexts.json
for i in $(seq 0 $(($(jq '.cases | length' "$CASES") - 1))); do
  name=$(jq -r ".cases[$i].case" "$CASES")
  want=$(jq -r ".cases[$i][\"bp-object-bucket-managed\"]" "$CASES")
  entry=$(jq -c ".base * .cases[$i].set" "$CASES")
  if [ -z "$want" ]; then check "R9 renders $name" render "$TMP/case.yaml" "[$entry]"
  else check "R9 refuses $name" refused ": $want" "[$entry]"; fi
done

# R10 The whole documents of object-bucket/chart/tests/contexts.json (documents), which the API's CheckDocument
#     reads too: the shape, the section's namespace, a Context listed twice, the release.
DOCUMENT='.base as $b | .documents[$i] as $d
  | ($d.document | if type == "object" then with_entries(.value |= (if type == "object" then with_entries(.value |=
      (if type == "array" then map(if type == "object" then $b * . else . end) else . end)) else . end)) else . end) as $doc
  | reduce (($d.fill // {}) | to_entries[]) as $f ($doc; .[$f.key][$f.key] += [range(1; $f.value + 1) | $b * {name: "c\(.)",
      alias: "a\(.)", consumer: {namespace: $f.key}, binding: {path: "mounted/data/\($f.key)/shared/binding-a\(.)/e1"}}])'
for i in $(seq 0 $(($(jq '.documents | length' "$CASES") - 1))); do
  name=$(jq -r ".documents[$i].case" "$CASES")
  want=$(jq -r ".documents[$i][\"bp-object-bucket-managed\"]" "$CASES")
  doc=$(jq -c --argjson i "$i" "$DOCUMENT" "$CASES")
  release=(--namespace "$(jq -r ".documents[$i].release // \"catalyst-infra\"" "$CASES")")
  if [ -z "$want" ]; then check "R10 renders $name" render "$TMP/doc.yaml" '[]' --set-json "organizationContexts=$doc" "${release[@]}"
  else check "R10 refuses $name" refused "bp-object-bucket-managed: $want" '[]' --set-json "organizationContexts=$doc" "${release[@]}"; fi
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
helm template ob "$CHART" --include-crds -f "$CHART/ci/nodeport-render-values.yaml" >"$TMP/guard.yaml"
check "R7 the NodePort guard's values render one ObjectBucket, $O1, in namespace default" \
  test "$(docs "$TMP/guard.yaml") $(q '.kind + " " + .metadata.name + " " + .metadata.namespace' "$TMP/guard.yaml")" = "1 ObjectBucket $O1 default"

if [ "$FAIL" -ne 0 ]; then
  echo "bp-object-bucket-managed chart test: FAIL"
  exit 1
fi
echo "bp-object-bucket-managed chart test: PASS"
