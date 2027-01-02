#!/usr/bin/env bash
# bp-object-bucket chart test: bash platform/object-bucket/chart/tests/render.sh <chart dir>
#
# R  The render (helm template, yq, jq). One Context renders one Job and no Secret; the Job's bucket,
#    identity and binding path are the values the chart's rule gives, computed here independently;
#    every entry that is not a Context of object-storage v1 of its own consumer is refused.
# S  The rendered script (files/context.sh) of the rendered Job, run with stubs of weed and curl
#    that keep the state of SeaweedFS and OpenBao in files: what it makes, keeps and deletes.
#    helm template has no cluster, so R12 gives the live list as .Values.previousContexts and S13
#    runs the removal Job it renders. The weed stub refuses what weed 4.59 refuses
#    (-collection on a /buckets/ prefix, a ttl outside 1-255) and can lose a write of the rule
#    file to another Job (S9). The curl stub refuses a write with cas 0 on a path that holds a
#    binding, as OpenBao's KV v2 does, so a binding is never written over (S10, S11).
set -euo pipefail
CHART=${1:?usage: render.sh <chart dir>}
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
export LC_ALL=C
FAIL=0
pass() { echo "  PASS  $1"; }
check() { if "${@:2}"; then pass "$1"; else echo "  FAIL  $1"; FAIL=1; fi; }
fails() { ! "$@"; }   # fails <command...>: true when the command fails

ctx() {  # ctx <namespace> <name> <alias> [extra JSON fields] -> one canonical Context entry
  printf '{"name":"%s","capability":"object-storage","contract":"v1","alias":"%s","consumer":{"blueprint":"bp-capability-probe","application":"%s","namespace":"%s","mode":"shared"},"binding":{"path":"mounted/data/%s/shared/binding-%s/e1"}%s}' \
    "$2" "$3" "$2" "$1" "$1" "$3" "${4:-}"
}
render() {  # render <out> <buckets JSON> [helm flags]
  local out=$1 buckets=$2
  shift 2
  helm template ob "$CHART" --namespace seaweedfs --set-json "buckets=$buckets" "$@" >"$out"
}
refused() {  # refused <message> <buckets JSON> [helm flags]
  local msg=$1 buckets=$2
  shift 2
  ! helm template ob "$CHART" --namespace seaweedfs --set-json "buckets=$buckets" "$@" >/dev/null 2>"$TMP/err" &&
    grep -q -F -- "$msg" "$TMP/err"
}
q() { yq ea "[$1] | .[]" "$2"; }   # q <expression> <render>: every result, one document read as one list
count() { yq ea "[select(.kind == \"$2\")] | length" "$1"; }
jobenv() { q "select(.kind == \"Job\") | .spec.template.spec.containers[0].env[] | select(.name == \"$2\") | .value" "$1"; }
expected_bucket() {  # the chart's rule: <name cut to 54>-<first 8 hex of sha256 of ns/name/alias, with /locked under objectLock>
  local digest
  digest=$(printf '%s/%s/%s%s' "$1" "$2" "$3" "${4:-}" | sha256sum | cut -c1-8)
  printf '%s-%s' "$(printf '%s' "$2" | cut -c1-54 | sed 's/-$//')" "$digest"
}

echo "R  render"
SLOT=$(cd "$CHART/../../.." && pwd)/clusters/_template/bootstrap-kit/63-bp-object-bucket.yaml
B1=$(expected_bucket acme probe objects)
BL=$(expected_bucket acme probe objects /locked)
render "$TMP/one.yaml" "[$(ctx acme probe objects)]"
check "R1 one Context renders exactly one Job" test "$(count "$TMP/one.yaml" Job)" = 1
check "R1 and no Secret object" test "$(count "$TMP/one.yaml" Secret)" = 0
check "R1 the Job makes bucket $B1, the chart's name for acme/probe/objects" test "$(jobenv "$TMP/one.yaml" BUCKET)" = "$B1"
check "R1 its identity has the bucket's name" test "$(jobenv "$TMP/one.yaml" USER_NAME)" = "$B1"
check "R1 it writes the Context's own binding path" test "$(jobenv "$TMP/one.yaml" BINDING_PATH)" = mounted/data/acme/shared/binding-objects/e1
check "R1 mode create, versioning false, retention 0" test "$(jobenv "$TMP/one.yaml" MODE),$(jobenv "$TMP/one.yaml" VERSIONING),$(jobenv "$TMP/one.yaml" RETENTION_DAYS)" = create,false,0
check "R1 it runs as service account object-bucket, the identity producer binding binds, with an openbao-audience token" \
  test "$(q 'select(.kind == "Job") | .spec.template.spec.serviceAccountName + " " + (.spec.template.spec.volumes[] | select(.name == "openbao-token") | .projected.sources[0].serviceAccountToken.audience)' "$TMP/one.yaml")" = "object-bucket openbao"
check "R1 the list of Contexts names that bucket and path" \
  test "$(q "select(.kind == \"ConfigMap\" and .metadata.name == \"ob-contexts\") | .data[\"$B1\"]" "$TMP/one.yaml" | jq -r '.bucket + " " + .path + " " + .key')" = "$B1 mounted/data/acme/shared/binding-objects/e1 acme/probe/objects"

check "R1 its Job never gives up: the kubelet restarts the script, with no last try and no deadline" \
  test "$(yq ea -o=json -I=0 '[select(.kind == "Job")] | .[0].spec | [.template.spec.restartPolicy, .backoffLimit, .activeDeadlineSeconds, .template.spec.containers[0].terminationMessagePolicy]' "$TMP/one.yaml")" = '["OnFailure",2147483647,null,"FallbackToLogsOnError"]'
check "R1 its name is not the one of the chart that gave up after 4 tries, so an upgrade replaces such a Failed Job" \
  grep -q -F '|until-done" (toJson $ctx) $settings $script)' "$CHART/templates/jobs.yaml"
check "R1 slot 63 tries a failed upgrade (its removal Job) again without an end, with a rollback that waits for no workload" \
  test "$(yq ea -o=json -I=0 '[select(.kind == "HelmRelease")] | .[0].spec | [.upgrade.remediation, .rollback]' "$SLOT")" = '[{"retries":-1},{"disableWait":true}]'

render "$TMP/two.yaml" "[$(ctx acme probe objects),$(ctx beta probe objects)]"
B2=$(expected_bucket beta probe objects)
check "R2 two Contexts of one name in two namespaces render two Jobs and two buckets" \
  test "$(count "$TMP/two.yaml" Job) $(jobenv "$TMP/two.yaml" BUCKET | sort | tr '\n' ' ')" = "2 $(printf '%s\n%s\n' "$B1" "$B2" | sort | tr '\n' ' ')"
render "$TMP/versioned.yaml" "[$(ctx acme probe objects ',"versioning":true,"retentionDays":7')]"
check "R3 a changed Context runs a new Job (its name changes) on the same bucket" \
  test "$(q 'select(.kind == "Job") | .metadata.name' "$TMP/one.yaml") $B1" != "$(q 'select(.kind == "Job") | .metadata.name' "$TMP/versioned.yaml") $(jobenv "$TMP/versioned.yaml" BUCKET)" \
  -a "$(jobenv "$TMP/versioned.yaml" BUCKET),$(jobenv "$TMP/versioned.yaml" VERSIONING),$(jobenv "$TMP/versioned.yaml" RETENTION_DAYS)" = "$B1,true,7"
render "$TMP/locked.yaml" "[$(ctx acme probe objects ',"versioning":true,"objectLock":true')]"
check "R3 objectLock true reaches the Job, and is false when the Context does not ask for it" \
  test "$(jobenv "$TMP/locked.yaml" BUCKET),$(jobenv "$TMP/locked.yaml" VERSIONING),$(jobenv "$TMP/locked.yaml" OBJECT_LOCK),$(jobenv "$TMP/one.yaml" OBJECT_LOCK)" = "$BL,true,true,false"
check "R3 a locked bucket has a name of its own, so the one made without the lock is never taken for it" \
  test "$(jobenv "$TMP/locked.yaml" BUCKET)" != "$(jobenv "$TMP/one.yaml" BUCKET)" \
  -a "$(jobenv "$TMP/locked.yaml" USER_NAME) $(jobenv "$TMP/locked.yaml" BINDING_PATH)" = "$BL $(jobenv "$TMP/one.yaml" BINDING_PATH)"
LONG=a-very-long-application-name-that-runs-past-fifty-four-c
render "$TMP/long.yaml" "[$(ctx acme "$LONG" objects)]"
check "R4 a long name is cut, the bucket name stays within 63 characters" \
  test "$(jobenv "$TMP/long.yaml" BUCKET)" = "$(expected_bucket acme "$LONG" objects)" -a "$(jobenv "$TMP/long.yaml" BUCKET | tr -d '\n' | wc -c)" -le 63
render "$TMP/none.yaml" "[]"
check "R5 no Context: no Job, the service account and an empty list" \
  test "$(count "$TMP/none.yaml" Job) $(count "$TMP/none.yaml" ServiceAccount) $(q 'select(.kind == "ConfigMap") | .data | length' "$TMP/none.yaml")" = "0 1 0"

check "R6 refuses another capability" refused 'capability "postgres", want object-storage' \
  "[$(ctx acme probe objects | sed 's/"object-storage"/"postgres"/')]"
check "R6 refuses another contract version" refused 'contract "v2", want v1' "[$(ctx acme probe objects | sed 's/"v1"/"v2"/')]"
check "R6 refuses a binding path of another namespace" \
  refused 'binding.path "mounted/data/other/shared/binding-objects/e1" is not mounted/data/acme/shared/binding-objects/e<N>' \
  "[$(ctx acme probe objects | sed 's#mounted/data/acme#mounted/data/other#')]"
check "R6 refuses a binding path of another alias" \
  refused 'is not mounted/data/acme/shared/binding-objects/e<N>' "[$(ctx acme probe objects | sed 's#binding-objects#binding-logs#')]"
check "R6 refuses a name that is not an Application name" refused 'name "Probe_1" is not an Application name' "[$(ctx acme Probe_1 objects)]"
check "R6 refuses an alias that is not an alias" refused 'alias "9x" is not an alias' "[$(ctx acme probe 9x)]"
check "R6 refuses a Context listed twice" refused 'the Context acme/probe/objects is listed twice' "[$(ctx acme probe objects),$(ctx acme probe objects)]"
check "R6 refuses versioning that is not a boolean" refused 'versioning yes is not true or false' "[$(ctx acme probe objects ',"versioning":"yes"')]"
check "R6 refuses a negative retention" refused 'retentionDays -1 is not a whole number of days, 0 or more' "[$(ctx acme probe objects ',"retentionDays":-1')]"
check "R6 refuses a fractional retention" refused 'retentionDays 1.5 is not a whole number of days, 0 or more' "[$(ctx acme probe objects ',"retentionDays":1.5')]"
check "R6 refuses a retention above 255 days, the most a SeaweedFS time to live takes" \
  refused 'retentionDays 256 is more than 255, the most the in-cluster implementation offers' "[$(ctx acme probe objects ',"retentionDays":256')]"
render "$TMP/r255.yaml" "[$(ctx acme probe objects ',"retentionDays":255')]"
check "R6 and renders a retention of 255 days" test "$(jobenv "$TMP/r255.yaml" RETENTION_DAYS)" = 255
check "R6 refuses a release with Contexts outside the SeaweedFS namespace" \
  bash -c '! helm template ob "$1" --namespace acme --set-json "buckets=[$2]" >/dev/null 2>"$3" && grep -q -F "a release with Contexts runs in namespace seaweedfs (seaweedfs.namespace), not acme" "$3"' \
  _ "$CHART" "$(ctx acme probe objects)" "$TMP/err"

echo "R8 the Organizations' sections (organizationContexts) beside slot 63's inline buckets"
yq '.spec.values' "$SLOT" | sed 's|\${OPENBAO_LISTENER_STAGE:=both-clients-plain}||g' >"$TMP/slot-values.yaml"
printf '{"organizationContexts":{"acme":{"acme-prod":[%s]}}}' "$(ctx acme-prod probe objects)" >"$TMP/section.json"
# Flux applies valuesFrom (the ConfigMap's values.yaml) first and the slot's values over it.
helm template ob "$CHART" --namespace seaweedfs -f "$TMP/section.json" -f "$TMP/slot-values.yaml" >"$TMP/merged.yaml"
check "R8 the slot's three Contexts and the section's one render four Jobs" test "$(count "$TMP/merged.yaml" Job)" = 4
check "R8 the section's Context writes its own binding path" \
  bash -c 'grep -qx "mounted/data/acme-prod/shared/binding-objects/e1" <<<"$1"' _ "$(jobenv "$TMP/merged.yaml" BINDING_PATH)"
check "R8 the slot's Contexts stay" \
  bash -c 'grep -qx "mounted/data/machine-ops/shared/binding-evidence/e1" <<<"$1"' _ "$(jobenv "$TMP/merged.yaml" BINDING_PATH)"
# The writer of the recordings puts every object with a compliance lock (core/controllers/access/internal/recording/store.go).
check "R8 the slot asks for an object lock on the recordings bucket, and on no other" \
  test "$(q 'select(.kind == "Job") | .spec.template.spec.containers[0].env | map(select(.name == "CONTEXT" or .name == "VERSIONING" or .name == "OBJECT_LOCK") | .value) | join(" ")' "$TMP/merged.yaml" | sort | tr '\n' ',')" \
  = "acme-prod/probe/objects false false,guacamole/guacamole/frames false false,guacamole/guacamole/recordings true true,machine-ops/machine-operations/evidence false false,"
check "R8 refuses a section entry of another namespace" refused "consumer.namespace \"acme\" is not the section's namespace other" '[]' \
  --set-json "organizationContexts={\"o\":{\"other\":[$(ctx acme probe objects)]}}"
check "R8 refuses a Context in buckets and in a section" refused 'the Context acme/probe/objects is listed twice' "[$(ctx acme probe objects)]" \
  --set-json "organizationContexts={\"o\":{\"acme\":[$(ctx acme probe objects)]}}"
check "R8 refuses a section that is not a list" refused 'organizationContexts.o.acme is not a list' '[]' \
  --set-json 'organizationContexts={"o":{"acme":{"name":"x"}}}'
check "R8 refuses a section entry whose path lies outside its namespace key" \
  refused 'binding.path "mounted/data/other/shared/binding-objects/e1" is not mounted/data/acme/shared/binding-objects/e<N>' '[]' \
  --set-json "organizationContexts={\"o\":{\"acme\":[$(ctx acme probe objects | sed 's#mounted/data/acme#mounted/data/other#')]}}"
check "R8 slot 63 reads the sections from the optional ConfigMap's values.yaml" test \
  "$(yq -o=json -I=0 '.spec.valuesFrom[0] | [.kind, .name, .valuesKey, .optional]' "$SLOT")" = '["ConfigMap","bp-object-bucket-organization-contexts","values.yaml",true]'

# R9 The cases the install route's Go check reads too (tests/contexts.json): the same verdict, the same message.
CASES=$(dirname "$0")/contexts.json
for i in $(seq 0 $(($(jq '.cases | length' "$CASES") - 1))); do
  name=$(jq -r ".cases[$i].case" "$CASES")
  want=$(jq -r ".cases[$i][\"bp-object-bucket\"]" "$CASES")
  entry=$(jq -c ".base * .cases[$i].set" "$CASES")
  if [ -z "$want" ]; then check "R9 renders $name" render "$TMP/case.yaml" "[$entry]"
  else check "R9 refuses $name" refused ": $want" "[$entry]"; fi
done

# R10 The whole documents of tests/contexts.json (documents), which the API's CheckDocument reads too: the
#     shape, the section's namespace, a Context listed twice, the release.
DOCUMENT='.base as $b | .documents[$i] as $d
  | ($d.document | if type == "object" then with_entries(.value |= (if type == "object" then with_entries(.value |=
      (if type == "array" then map(if type == "object" then $b * . else . end) else . end)) else . end)) else . end) as $doc
  | reduce (($d.fill // {}) | to_entries[]) as $f ($doc; .[$f.key][$f.key] += [range(1; $f.value + 1) | $b * {name: "c\(.)",
      alias: "a\(.)", consumer: {namespace: $f.key}, binding: {path: "mounted/data/\($f.key)/shared/binding-a\(.)/e1"}}])'
for i in $(seq 0 $(($(jq '.documents | length' "$CASES") - 1))); do
  name=$(jq -r ".documents[$i].case" "$CASES")
  want=$(jq -r ".documents[$i][\"bp-object-bucket\"]" "$CASES")
  doc=$(jq -c --argjson i "$i" "$DOCUMENT" "$CASES")
  release=(--namespace "$(jq -r ".documents[$i].release // \"seaweedfs\"" "$CASES")")
  if [ -z "$want" ]; then check "R10 renders $name" render "$TMP/doc.yaml" '[]' --set-json "organizationContexts=$doc" "${release[@]}"
  else check "R10 refuses $name" refused "bp-object-bucket: $want" '[]' --set-json "organizationContexts=$doc" "${release[@]}"; fi
done

# R11 Every document the API projects for a case of the shared file, tests/projected.json (written and checked by
#     the API's Go test TestProjectedDocumentsAreCommitted), renders: a document the API writes, the chart accepts.
PROJECTED=$(dirname "$0")/projected.json
for i in $(seq 0 $(($(jq '.documents | length' "$PROJECTED") - 1))); do
  doc=$(jq -c ".documents[$i].organizationContexts" "$PROJECTED")
  check "R11 renders the projection of $(jq -r ".documents[$i].case" "$PROJECTED")" render "$TMP/doc.yaml" '[]' \
    --set-json "organizationContexts=$doc" --namespace seaweedfs
done

# R12 The list the cluster holds (previousContexts) and the Organizations' sections: what an upgrade removes.
with_id() { sed "s/\"mode\":\"shared\"/\"mode\":\"shared\",\"organizationId\":\"$1\"/"; }  # a Context of an Organization with this id
list_of() { q 'select(.kind == "ConfigMap" and .metadata.name == "ob-contexts") | .data' "$1" | yq -o=json -I=0; }   # list_of <render>
gone() {  # gone <out> <render before> <organizationContexts JSON> [buckets JSON]: the next revision after <render before>
  render "$1" "${4:-[]}" --set-json "previousContexts=$(list_of "$2")" --set-json "organizationContexts=$3"
}
# jq maps the Jobs, not yq: with no Job in the render the yq of the release workflow (v4.44.3) lets `//` give one entry.
removal() { yq ea -o=json -I=0 '[select(.kind == "Job")]' "$1" | jq -c 'map([.metadata.annotations["helm.sh/hook"] // "", (.spec.template.spec.containers[0].env | map(select(.name == "MODE" or .name == "DELETE_BUCKET" or .name == "BUCKET") | .value) | join(" "))])'; }
names_of() { q 'select(.kind == "ConfigMap" and .metadata.name == "ob-contexts") | .metadata.annotations["catalyst.openova.io/context-namespaces"]' "$1"; }
render "$TMP/before.yaml" '[]' --set-json "organizationContexts={\"acme\":{\"acme\":[$(ctx acme probe objects)]}}"
check "R12 the list's annotation names the Organization that holds a bucket" test "$(names_of "$TMP/before.yaml")" = acme
gone "$TMP/uninstalled.yaml" "$TMP/before.yaml" '{}'
check "R12 an uninstalled Application: its Job deletes the key and the binding, never the bucket" \
  test "$(removal "$TMP/uninstalled.yaml")" = "[[\"pre-upgrade\",\"remove $B1\"]]"
check "R12 the kept bucket stays in the list, with its Organization" \
  test "$(list_of "$TMP/uninstalled.yaml" | jq -r ".[\"$B1\"]" | jq -c '[.bucket, .kept]') $(names_of "$TMP/uninstalled.yaml")" = "[\"$B1\",true] acme"
gone "$TMP/still.yaml" "$TMP/uninstalled.yaml" '{}'
check "R12 the next upgrade keeps it with no second Job, and the same list" \
  test "$(removal "$TMP/still.yaml") $(list_of "$TMP/still.yaml")" = "[] $(list_of "$TMP/uninstalled.yaml")"
gone "$TMP/back.yaml" "$TMP/uninstalled.yaml" "{\"acme\":{\"acme\":[$(ctx acme probe objects)]}}"
check "R12 the Application installed again has its bucket again, no longer marked as kept" \
  test "$(removal "$TMP/back.yaml") $(list_of "$TMP/back.yaml")" = "[[\"\",\"create $B1\"]] $(list_of "$TMP/before.yaml")"
for from in before uninstalled; do
  gone "$TMP/removed-$from.yaml" "$TMP/$from.yaml" '{"acme":{}}'
  check "R12 a removed Organization (list $from): one Job deletes the bucket too, and the list is empty" \
    test "$(removal "$TMP/removed-$from.yaml") $(list_of "$TMP/removed-$from.yaml") $(names_of "$TMP/removed-$from.yaml")" = "[[\"pre-upgrade\",\"remove true $B1\"]] null "
done
gone "$TMP/other.yaml" "$TMP/before.yaml" "{\"beta\":{},\"acme\":{\"acme\":[$(ctx acme probe objects)]}}"
check "R12 the removal of another Organization changes nothing for this one" \
  test "$(removal "$TMP/other.yaml") $(list_of "$TMP/other.yaml")" = "[[\"\",\"create $B1\"]] $(list_of "$TMP/before.yaml")"
gone "$TMP/platform.yaml" "$TMP/before.yaml" '{"acme":{}}' "[$(ctx acme other logs)]"
check "R12 a namespace of the release's own buckets is no removed Organization: its bucket is kept" \
  bash -c 'grep -q -F "\"remove $2\"" <<<"$1" && ! grep -q -F "remove true" <<<"$1"' _ "$(removal "$TMP/platform.yaml")" "$B1"
gone "$TMP/lockgone.yaml" "$TMP/locked.yaml" '{"acme":{}}'
check "R12 a bucket with an object lock is never deleted" \
  test "$(removal "$TMP/lockgone.yaml") $(names_of "$TMP/lockgone.yaml")" = "[[\"pre-upgrade\",\"remove $BL\"]] acme"
render "$TMP/first.yaml" "[$(ctx acme probe objects | with_id first)]"
render "$TMP/second.yaml" "[$(ctx acme probe objects | with_id second)]"
check "R12 an Organization's id is in the bucket's name: a second Organization of the name has another bucket" \
  test "$(jobenv "$TMP/first.yaml" BUCKET) $(jobenv "$TMP/second.yaml" BUCKET)" = "$(expected_bucket acme probe objects /first) $(expected_bucket acme probe objects /second)"
# R13 A second key of a bucket (bucketOf, writePrefix).
SECOND=$(ctx acme probe pictures ',"bucketOf":"objects","writePrefix":"pictures/"')
LOCKED=$(ctx acme probe objects ',"versioning":true,"objectLock":true')
render "$TMP/pair.yaml" "[$LOCKED,$SECOND]"
render "$TMP/pair-turned.yaml" "[$SECOND,$LOCKED]"
q 'select(.kind == "Job") | select(.spec.template.spec.containers[0].env[] | select(.name == "CONTEXT") | .value == "acme/probe/pictures")' \
  "$TMP/pair.yaml" >"$TMP/second.yaml"
U2=probe-$(printf 'acme/probe/pictures/%s/pictures/' "$BL" | sha256sum | cut -c1-8)
check "R13 the second key's Job names the other Context's bucket, an identity of its own, its path and its prefix" \
  test "$(for v in BUCKET USER_NAME BINDING_PATH WRITE_PREFIX VERSIONING OBJECT_LOCK; do jobenv "$TMP/second.yaml" $v; done | tr '\n' ' ')" \
  = "$BL $U2 mounted/data/acme/shared/binding-pictures/e1 pictures/ false false "
check "R13 the Context that makes the bucket renders the Job it renders alone" \
  bash -c 'helm template ob "$1" --namespace seaweedfs --set-json "buckets=[$2]" | grep "^  name: ob-[0-9a-f]\{16\}$" >"$3.name" && [ "$(wc -l <"$3.name")" = 1 ] && grep -q -x -F -f "$3.name" "$3"' \
  _ "$CHART" "$LOCKED" "$TMP/pair.yaml"
check "R13 the order of the two entries changes no Job" test "$(q 'select(.kind == "Job") | .metadata.name' "$TMP/pair.yaml" | sort | tr '\n' ' ')" \
  = "$(q 'select(.kind == "Job") | .metadata.name' "$TMP/pair-turned.yaml" | sort | tr '\n' ' ')"
check "R13 the list of Contexts names both, one per identity" \
  test "$(q 'select(.kind == "ConfigMap" and .metadata.name == "ob-contexts") | .data | keys | .[]' "$TMP/pair.yaml" | sort | tr '\n' ' ')" \
  = "$(printf '%s\n%s\n' "$BL" "$U2" | sort | tr '\n' ' ')"
check "R13 refuses a second key of a bucket nobody makes" refused 'no Context acme/probe/objects makes a bucket in this release' "[$SECOND]"
check "R13 refuses a second key of another namespace's bucket" refused 'no Context acme/probe/objects makes a bucket in this release' \
  "[$(ctx beta probe objects),$SECOND]"
check "R13 refuses a second key of a second key" refused 'no Context acme/probe/pictures makes a bucket in this release' \
  "[$LOCKED,$SECOND,$(ctx acme probe third ',"bucketOf":"pictures","writePrefix":"third/"')]"
for bad in '"bucketOf":"objects"|is not a name that ends with /' '"writePrefix":"pictures/"|is not an alias' \
  '"bucketOf":"objects","writePrefix":"/"|is not a name that ends with /' '"bucketOf":"objects","writePrefix":"*/"|is not a name that ends with /' \
  '"bucketOf":"objects","writePrefix":"pictures/","objectLock":true|belongs to the Context that makes the bucket' \
  '"bucketOf":"objects","writePrefix":"pictures/","versioning":true|belongs to the Context that makes the bucket' \
  '"bucketOf":"objects","writePrefix":"pictures/","retentionDays":7|belongs to the Context that makes the bucket'; do
  check "R13 refuses ${bad%%|*}" refused "${bad#*|}" "[$LOCKED,$(ctx acme probe pictures ",${bad%%|*}")]"
done
# The prefix the frame renderer writes its index under (core/controllers/access/internal/frame/index.go).
check "R13 the slot gives the frame renderer a key that writes only frames/ of the recordings bucket" \
  test "$(q 'select(.kind == "Job") | .spec.template.spec.containers[0].env | map(select(.name == "CONTEXT" or .name == "WRITE_PREFIX") | .value) | join(" ")' "$TMP/merged.yaml" | grep '^guacamole/' | sort | tr '\n' ',')" \
  = "guacamole/guacamole/frames frames/,guacamole/guacamole/recordings ,"
render "$TMP/pair-gone.yaml" "[$LOCKED]" --set-json "previousContexts=$(list_of "$TMP/pair.yaml")"
check "R13 a second key that is gone: its Job deletes the key and the binding, never the bucket, and it leaves the list" \
  test "$(removal "$TMP/pair-gone.yaml" | jq -c 'map(select(.[0] == "pre-upgrade"))') $(list_of "$TMP/pair-gone.yaml" | jq -c keys)" = "[[\"pre-upgrade\",\"remove $BL\"]] [\"$BL\"]"
check "R13 the removal of a second key names its own identity" \
  test "$(q 'select(.metadata.annotations["helm.sh/hook"] == "pre-upgrade") | .spec.template.spec.containers[0].env[] | select(.name == "USER_NAME") | .value' "$TMP/pair-gone.yaml")" = "$U2"
OBJECTS=$(ctx acme probe objects)
render "$TMP/org-pair.yaml" '[]' --set-json "organizationContexts={\"acme\":{\"acme\":[$OBJECTS,$SECOND]}}"
gone "$TMP/org-pair-gone.yaml" "$TMP/org-pair.yaml" '{"acme":{}}'
check "R13 a removed Organization: the bucket goes with its own Context alone, the second key's Job deletes the key" \
  test "$(removal "$TMP/org-pair-gone.yaml" | jq -c 'map(.[1]) | sort') $(list_of "$TMP/org-pair-gone.yaml")" = "[\"remove $B1\",\"remove true $B1\"] null"

# R14 The key of the consumer's own part of the replicated bucket (replicated: true).
PART=$(ctx acme probe media ',"replicated":true')
render "$TMP/part.yaml" "[$PART]"
UP=probe-$(printf 'acme/probe/media/replicated' | sha256sum | cut -c1-8)
check "R14 the Job names the replicated bucket, an identity of its own, its path and the consumer's own part" \
  test "$(for v in BUCKET USER_NAME BINDING_PATH OWN_PREFIX VERSIONING OBJECT_LOCK; do jobenv "$TMP/part.yaml" $v; done | tr '\n' ' ')" \
  = "replicated $UP mounted/data/acme/shared/binding-media/e1 acme/probe/ false false "
render "$TMP/parts.yaml" "[$PART,$(ctx acme site media ',"replicated":true'),$(ctx beta probe media ',"replicated":true')]"
check "R14 three consumers have three identities and three parts" \
  test "$(q 'select(.kind == "Job") | .spec.template.spec.containers[0].env[] | select(.name == "USER_NAME" or .name == "OWN_PREFIX") | .value' "$TMP/parts.yaml" | sort -u | wc -l | tr -d ' ')" = 6
render "$TMP/part-gone.yaml" '[]' --set-json 'organizationContexts={"acme":{}}' --set-json "previousContexts=$(list_of "$TMP/part.yaml")"
check "R14 a removed Organization: the Job deletes the key, never the replicated bucket, and the entry leaves the list" \
  test "$(removal "$TMP/part-gone.yaml" | jq -c 'map(.[1])') $(list_of "$TMP/part-gone.yaml")" = '["remove replicated"] null'
# A release before this field reads the same entry as a bucket of the consumer's own, at the same binding path.
BM=$(expected_bucket acme probe media)
render "$TMP/part-before.yaml" "[$(ctx acme probe media)]"
render "$TMP/part-after.yaml" "[$PART]" --set-json "previousContexts=$(list_of "$TMP/part-before.yaml")"
check "R14 after a release that knew no part: its key and binding go first, then the part's own are made, its bucket is kept" \
  test "$(removal "$TMP/part-after.yaml" | jq -c sort) $(list_of "$TMP/part-after.yaml" | jq -c "[.[\"$BM\"], .[\"$UP\"] | fromjson | .kept // false]")" \
  = "[[\"\",\"create replicated\"],[\"pre-upgrade\",\"remove $BM\"]] [true,false]"
check "R14 and both Jobs are on the one binding path" test "$(jobenv "$TMP/part-after.yaml" BINDING_PATH | sort -u)" = mounted/data/acme/shared/binding-media/e1

echo "S  the rendered script against stubs of weed and curl"
STUB=$TMP/stub
mkdir -p "$STUB/bin"
cat >"$STUB/bin/weed" <<'EOF'
#!/usr/bin/env bash
# Stub of weed shell: one command line on stdin, the state of SeaweedFS under $STATE. As weed 4.59, a
# command that fails prints "error: ..." and exits 1; without a master it exits 1 with another line.
[ -e "$STATE/no-master" ] && { echo "cannot connect to master m within 30s" >&2; exit 1; }
read -r cmd rest
echo "$cmd $rest" >>"$STATE/weed.log"
flag() { sed -n "s/.* -$1[= ]\([^ ]*\).*/\1/p" <<<" $rest"; }
[ -e "$STATE/fail-$cmd" ] && { echo "error: stub refuses $cmd" >&2; exit 1; }
case $cmd in
s3.bucket.list) for b in "$STATE"/buckets/*; do [ -e "$b" ] && printf '  %s\tsize:0\tchunk:0\n' "$(basename "$b")"; done ;;
s3.bucket.create)
  # As weed 4.59 (weed/shell/command_s3_bucket_create.go): -withLock sets the lock and versioning,
  # and a bucket that exists is refused.
  b=$(flag name)
  [ -e "$STATE/buckets/$b" ] && { echo "error: bucket $b already exists" >&2; exit 1; }
  touch "$STATE/buckets/$b"
  case " $rest " in *" -withLock "*) touch "$STATE/locks/$b" "$STATE/versioning/$b" ;; esac ;;
s3.bucket.delete)
  # As weed 4.59 (weed/shell/command_s3_bucket_delete.go): the bucket goes with its objects; one that
  # is not there is an error.
  b=$(flag name)
  [ -e "$STATE/buckets/$b" ] || { echo "error: bucket not found: filer: no entry is found in filer store" >&2; exit 1; }
  [ -e "$STATE/ignore-delete" ] || rm -f "$STATE/buckets/$b" "$STATE/versioning/$b" ;;
s3.bucket.lock)
  # As weed 4.59 (weed/shell/command_s3_bucket_lock.go): -enable locks an existing bucket too, with
  # versioning, and never unlocks; no -enable prints the state in these lines, the same in weed 4.22.
  # The file lock-answer replaces what the read prints; the exit code stays 0.
  b=$(flag name)
  [ -e "$STATE/buckets/$b" ] || { echo "error: lookup bucket $b: filer: no entry is found in filer store" >&2; exit 1; }
  case " $rest " in
  *" -enable "*) touch "$STATE/locks/$b" "$STATE/versioning/$b"; echo "Object Lock enabled successfully." ;;
  *)
    [ -e "$STATE/lock-answer" ] && { cat "$STATE/lock-answer"; exit 0; }
    printf 'Bucket: %s\nPath: /buckets/%s\n' "$b" "$b"
    if [ -e "$STATE/versioning/$b" ]; then echo "Versioning: Enabled"; else echo "Versioning: Disabled"; fi
    if [ -e "$STATE/locks/$b" ]; then echo "Object Lock: Enabled"
    else printf 'Object Lock: Disabled\n\nTo enable Object Lock, run:\n  s3.bucket.lock -name %s -enable\n' "$b"; fi ;;
  esac ;;
fs.configure)
  # As weed 4.59 (weed/shell/command_fs_configure.go): an unknown flag is an error and changes
  # nothing; -collection on a /buckets/ prefix and a ttl outside 1-255 of one unit are errors; a
  # rule keeps the ttl and growth it is not given; no flag prints the rules as indented JSON.
  for f in $rest; do
    case ${f%%=*} in
    -locationPrefix | -collection | -replication | -ttl | -disk | -fsync | -readOnly | -volumeGrowthCount | -delete | -apply) ;;
    *) echo "error: flag provided but not defined: ${f%%=*}" >&2; exit 1 ;;
    esac
  done
  p=$(flag locationPrefix) t=$(flag ttl) g=$(flag volumeGrowthCount)
  if [ -z "$p" ]; then
    printf '{\n  "version":  0,\n  "locations":  ['
    sep=
    for r in "$STATE"/rules/*; do
      [ -e "$r" ] || continue
      read -r rg rt <"$r" || true
      printf '%s\n    {\n      "locationPrefix":  "/buckets/%s/",\n      "collection":  "",\n      "ttl":  "%s",\n      "volumeGrowthCount":  %s,\n      "readOnly":  false\n    }' \
        "$sep" "$(basename "$r")" "${rt:-}" "$rg"
      sep=,
    done
    printf '\n  ]\n}\n'
    exit 0
  fi
  if [ -n "$(flag collection)" ] && [[ $p == /buckets/* ]]; then
    echo "error: one s3 bucket goes to one collection and not customizable" >&2; exit 1
  fi
  if [ -n "$t" ] && ! [[ $t =~ ^(25[0-5]|2[0-4][0-9]|[01]?[0-9][0-9]?)[mhdwMy]$ ]]; then
    echo "error: ttl should be of the following format [1 to 255][unit] (e.g., 5m, 2h, 180d, 1w, 2y)" >&2; exit 1
  fi
  case " $rest " in *" -apply "*) ;; *) exit 0 ;; esac
  # lose-writes holds how many writes another Job's write of the same file replaces next.
  n=$(cat "$STATE/lose-writes" 2>/dev/null || echo 0)
  [ "$n" -gt 0 ] && { echo $((n - 1)) >"$STATE/lose-writes"; exit 0; }
  r=$STATE/rules/$(basename "$p")
  case " $rest " in
  *" -delete "*) rm -f "$r" ;;
  *)
    og=0 ot=
    [ -e "$r" ] && read -r og ot <"$r"
    echo "${g:-$og} ${t:-$ot}" >"$r" ;;
  esac ;;
s3.bucket.versioning)
  b=$(flag name)
  case " $rest " in
  *" -enable "*) touch "$STATE/versioning/$b" ;;
  *" -suspend "*)
    [ -e "$STATE/locks/$b" ] && { echo "error: cannot suspend versioning on bucket $b: Object Lock is enabled" >&2; exit 1; }
    rm -f "$STATE/versioning/$b" ;;
  *) if [ -e "$STATE/versioning/$b" ]; then echo "Versioning: Enabled"; else echo "Versioning: Unconfigured"; fi ;;
  esac ;;
s3.user.show) [ -e "$STATE/users/$(flag name)" ] || { echo "error: rpc error: code = NotFound desc = not found" >&2; exit 1; }
  acts=
  while read -r ub ua _; do acts+="\"${ua//,/:$ub\",\"}:$ub\","; done <"$STATE/users/$(flag name)"
  printf '{"name":"x","actions":[%s]}\n' "${acts%,}" ;;
s3.configure)
  u=$(flag user)
  case " $rest " in
  *" -delete "*) rm -f "$STATE/users/$u" ;;
  *" -access_key="*) printf '%s %s %s %s\n' "$(flag buckets)" "$(flag actions)" "$(flag access_key)" "$(flag secret_key)" >>"$STATE/users/$u" ;;
  *)
    # As weed 4.59 (weed/shell/command_s3_configure.go): without a key the actions join the identity's own,
    # each with the -buckets of its call. A line of the file is one -buckets with its actions and the key.
    [ -e "$STATE/drop-actions" ] && exit 0
    new='' joined='' key=''
    while read -r ub ua uk us; do
      key="$uk $us"
      [ "$ub" = "$(flag buckets)" ] && { ua=$ua,$(flag actions); joined=yes; }
      new+="$ub $ua $key"$'\n'
    done <"$STATE/users/$u"
    [ -n "$joined" ] || new+="$(flag buckets) $(flag actions) $key"$'\n'
    printf '%s' "$new" >"$STATE/users/$u" ;;
  esac ;;
*) echo "unknown command: $cmd" >&2; exit 1 ;;
esac
exit 0
EOF
cat >"$STUB/bin/curl" <<'EOF'
#!/usr/bin/env bash
# Stub of curl against OpenBao: the KV state under $STATE/kv, one token tok-1 for the producer.
out=/dev/null method=GET body= header= url=
while [ $# -gt 0 ]; do
  case $1 in
  -o) out=$2; shift ;;
  -X) method=$2; shift ;;
  --data-binary) body=${2#@}; shift ;;
  -H) case $2 in @*) header=${2#@} ;; esac; shift ;;
  -w|--max-time) shift ;;
  -*) ;;
  *) url=$1 ;;
  esac
  shift
done
case $url in
"http://$SEAWEEDFS_FILER/buckets/"*)
  # The filer, as 4.59 answers: the first write of a bucket takes a place on the volume servers.
  echo "$method ${url#"http://$SEAWEEDFS_FILER"}" >>"$STATE/filer.log"
  [ "$method" = PUT ] || { [ -e "$STATE/fail-filer-delete" ] && printf 500 || printf 204; exit 0; }
  if [ -e "$STATE/no-place" ]; then
    echo '{"error":"rpc error: code = Unknown desc = failed to find writable volumes for collection:b replication:000 ttl: error: No writable volumes and no free volumes left for {}"}' >"$out"; printf 500
  else printf 201; fi
  exit 0 ;;
esac
path=${url#"$OPENBAO_ADDR"/v1/}
echo "$method $path" >>"$STATE/curl.log"
if [ "$path" = auth/kubernetes/login ]; then
  if grep -q -F "\"role\":\"$WANT_ROLE\",\"jwt\":\"$(cat "$TOKEN_FILE")\"" "$body"; then
    echo '{"auth":{"client_token":"tok-1","policies":["producer-binding"]}}' >"$out"; printf 200
  else printf 403; fi
  exit 0
fi
grep -q -x 'X-Vault-Token: tok-1' "$header" || { printf 403; exit 0; }
case $method/$path in
GET/mounted/metadata/*) [ -e "$STATE/kv/${path#mounted/metadata/}" ] && printf 200 || printf 404 ;;
POST/mounted/data/*)
  f=$STATE/kv/${path#mounted/data/}
  mkdir -p "$(dirname "$f")"
  # Another writer writes the path between the run's read of the metadata and its write.
  [ -e "$STATE/write-between" ] && echo '{"data":{"access-key-id":"FOREIGN"}}' >"$f"
  # KV v2 check-and-set: cas 0 is refused on a path that holds a version; no cas overwrites.
  if [ -e "$f" ] && [ "$(jq -r '.options.cas // "none"' "$body")" = 0 ]; then
    echo '{"errors":["check-and-set parameter did not match the current version"]}' >"$out"; printf 400; exit 0
  fi
  cp "$body" "$f"; printf 200 ;;
DELETE/mounted/metadata/*) if [ -e "$STATE/kv/${path#mounted/metadata/}" ]; then rm "$STATE/kv/${path#mounted/metadata/}"; printf 204; else printf 404; fi ;;
*) printf 405 ;;
esac
EOF
chmod +x "$STUB/bin/weed" "$STUB/bin/curl"

# The rendered Job's script and environment.
q 'select(.kind == "Job") | .spec.template.spec.containers[0].args[0]' "$TMP/one.yaml" >"$STUB/context.sh"
check "S0 the Job runs files/context.sh as it is in the chart" test "$(cat "$STUB/context.sh")" = "$(cat "$CHART/files/context.sh")"
jobvars() {  # jobvars <render> -> export lines of the Job's environment
  q 'select(.kind == "Job") | .spec.template.spec.containers[0].env[] | "export " + .name + "='"'"'" + .value + "'"'"'"' "$1"
}
STATE=$TMP/state
reset_state() { rm -rf "$STATE" "$TMP/work"; mkdir -p "$STATE/buckets" "$STATE/rules" "$STATE/versioning" "$STATE/locks" "$STATE/users" "$STATE/kv"; : >"$STATE/weed.log"; : >"$STATE/curl.log"; }
runs() {  # runs <render> <out> [VAR=value...] -> exit code of the script
  local r=$1 o=$2
  shift 2
  set +e
  (
    eval "$(jobvars "$r")"
    export STATE PATH="$STUB/bin:$PATH" TOKEN_FILE="$STUB/token" WORK_DIR="$TMP/work" WANT_ROLE=producer-binding RULE_SETTLE_SECONDS=0
    for kv in "$@"; do export "${kv?}"; done
    sh "$STUB/context.sh"
  ) >"$o" 2>&1
  local rc=$?
  set -e
  return $rc
}
printf 'jwt-of-object-bucket' >"$STUB/token"
P=mounted/data/acme/shared/binding-objects/e1
KV=$STATE/kv/acme/shared/binding-objects/e1

reset_state
check "S1 create on a fresh SeaweedFS exits 0" runs "$TMP/one.yaml" "$TMP/s1.out"
check "S1 its last line says bucket, key and binding were made" \
  test "$(tail -n 1 "$TMP/s1.out")" = "OBJECT-BUCKET pass acme/probe/objects bucket $B1 made, key of $B1 made, binding $P"
check "S1 the bucket exists and the filer holds its storage rule: one volume per growth, no time to live" \
  test -e "$STATE/buckets/$B1" -a "$(cat "$STATE/rules/$B1" 2>/dev/null)" = "1 "
check "S1 the rule is written once, with no -collection (weed refuses it on a /buckets/ prefix)" \
  test "$(grep -c -x -F "fs.configure -locationPrefix=/buckets/$B1/ -volumeGrowthCount=1 -apply" "$STATE/weed.log") $(grep -c -F -e -collection "$STATE/weed.log")" = "1 0"
ubucket='' uactions='' ukey='' usecret=''
read -r ubucket uactions ukey usecret <"$STATE/users/$B1" || true
check "S1 the identity may act on its bucket only: Read, Write, List, Tagging" test "$ubucket $uactions" = "$B1 Read,Write,List,Tagging"
check "S1 a fresh key: 20 characters A-Z0-9 and a 40-character secret" \
  bash -c '[[ $1 =~ ^[A-Z0-9]{20}$ && $2 =~ ^[A-Za-z0-9]{40}$ ]]' _ "$ukey" "$usecret"
check "S1 the binding holds exactly the nine keys of object-storage v1, with that key" \
  test "$(jq -c -S .data "$KV" 2>/dev/null)" = "$(jq -c -S -n --arg b "$B1" --arg k "$ukey" --arg s "$usecret" \
    '{type:"s3",provider:"bp-object-bucket",endpoint:"http://seaweedfs-s3.seaweedfs.svc.cluster.local:8333",region:"us-east-1",bucket:$b,"path-style":"true","access-key-id":$k,"secret-access-key":$s,"ca.crt":""}')"
check "S1 no key value is printed" bash -c '! grep -q -F -e "$1" -e "$2" "$3"' _ "$ukey" "$usecret" "$TMP/s1.out"
check "S1 no request reads a value of OpenBao" bash -c '! grep -q "^GET mounted/data/" "$1"' _ "$STATE/curl.log"
check "S1 the binding is written only where none is: cas 0" test "$(jq -c .options "$KV" 2>/dev/null)" = '{"cas":0}'

check "S2 a second run exits 0" runs "$TMP/one.yaml" "$TMP/s2.out"
check "S2 it keeps the bucket and the key whose binding exists" \
  test "$(tail -n 1 "$TMP/s2.out")" = "OBJECT-BUCKET pass acme/probe/objects bucket $B1 kept, key of $B1 kept, binding $P"
check "S2 the identity still holds the one key of the binding" \
  test "$(cat "$STATE/users/$B1")" = "$B1 Read,Write,List,Tagging $ukey $usecret" -a "$(jq -r '.data["access-key-id"]' "$KV")" = "$ukey"
check "S2 the filer holds the rule, so the run writes no rule" test "$(grep -c -F 'fs.configure -locationPrefix=' "$STATE/weed.log")" = 1

rm -f "$KV"
check "S3 a binding gone while the identity exists: the run exits 0" runs "$TMP/one.yaml" "$TMP/s3.out"
nkey='' nsecret=''
read -r _ _ nkey nsecret <"$STATE/users/$B1" || true
check "S3 it makes a new key, the identity holds that key only, and the binding has it" \
  test "$(wc -l <"$STATE/users/$B1" | tr -d ' ') $(jq -r '.data["access-key-id"]' "$KV")" = "1 $nkey" -a "$nkey" != "$ukey" -a -n "$nsecret"

reset_state
check "S4 versioning true: the run exits 0" runs "$TMP/one.yaml" "$TMP/s4.out" VERSIONING=true
check "S4 it enables versioning" test -e "$STATE/versioning/$B1"
check "S4 versioning false on a versioned bucket: the run suspends it" runs "$TMP/one.yaml" "$TMP/s4b.out" VERSIONING=false
check "S4 and the bucket is no longer versioned" test ! -e "$STATE/versioning/$B1"

reset_state
check "S12 objectLock true: the run exits 0" runs "$TMP/locked.yaml" "$TMP/s12.out"
check "S12 the bucket is made with its lock and versioning, before the key and the binding" \
  test -e "$STATE/locks/$BL" -a -e "$STATE/versioning/$BL" -a -e "$KV" \
  -a "$(grep -E '^s3\.(bucket\.(create|lock)|configure)' "$STATE/weed.log" | cut -d' ' -f1-4 | tr '\n' ',')" \
  = "s3.bucket.create -name $BL -withLock,s3.bucket.lock -name $BL -enable,s3.bucket.lock -name $BL,s3.configure -user=$BL -buckets=$BL -actions=Read,Write,List,Tagging,PutObjectRetention,"
lactions='' lkey='' lsecret=''
read -r _ lactions lkey lsecret <"$STATE/users/$BL" || true
check "S12 the key of a locked bucket may set the retention of its objects" test "$lactions" = Read,Write,List,Tagging,PutObjectRetention
check "S12 a second run keeps the locked bucket and its key" runs "$TMP/locked.yaml" "$TMP/s12b.out"
check "S12 and says so, with no second lock" \
  test "$(tail -n 1 "$TMP/s12b.out") $(grep -c -e '-enable' "$STATE/weed.log")" = "OBJECT-BUCKET pass acme/probe/objects bucket $BL kept, key of $BL kept, binding $P 1"
check "S12 and writes the identity no second time" test "$(grep -c '^s3.configure ' "$STATE/weed.log")" = 1
# A key made before the action was given: the binding and the key stay, the action is added.
echo "$BL Read,Write,List,Tagging $lkey $lsecret" >"$STATE/users/$BL"
cp "$KV" "$TMP/binding.before"
check "S12 a kept key without the action: the run exits 0" runs "$TMP/locked.yaml" "$TMP/s12k.out"
check "S12 the key gets the action and stays the key of the binding" \
  test "$(cat "$STATE/users/$BL")" = "$BL Read,Write,List,Tagging,PutObjectRetention $lkey $lsecret" -a "$(cat "$KV")" = "$(cat "$TMP/binding.before")"
check "S12 its last line says so, and no key value is printed" \
  test "$(tail -n 1 "$TMP/s12k.out") $(grep -c -F -e "$lkey" -e "$lsecret" "$TMP/s12k.out")" = "OBJECT-BUCKET pass acme/probe/objects bucket $BL kept, key of $BL kept and given PutObjectRetention, binding $P 0"
echo "$BL Read,Write,List,Tagging $lkey $lsecret" >"$STATE/users/$BL"
touch "$STATE/drop-actions"
check "S12 an action that is not there after it was given: the run fails" fails runs "$TMP/locked.yaml" "$TMP/s12l.out"
rm -f "$STATE/drop-actions"
touch "$STATE/fail-s3.configure"
check "S12 an action that weed refuses: the run fails" fails runs "$TMP/locked.yaml" "$TMP/s12m.out"
check "S12 it names the action" \
  test "$(tail -n 1 "$TMP/s12m.out")" = "OBJECT-BUCKET fail acme/probe/objects give user $BL the action PutObjectRetention: error: stub refuses s3.configure "
reset_state
runs "$TMP/one.yaml" "$TMP/s12c.out" VERSIONING=true || true
check "S12 a bucket without a lock takes none: no Context but one with objectLock gets it" test -e "$STATE/buckets/$B1" -a ! -e "$STATE/locks/$B1"
# The upgrade of a Sovereign that has the bucket without a lock: first the removal of the Context that
# is gone from the list, then the Job of the Context with the lock, on the same binding path.
check "S12 upgrade: the removal of the unlocked Context exits 0" runs "$TMP/one.yaml" "$TMP/s12g.out" MODE=remove
check "S12 upgrade: the run with the lock exits 0" runs "$TMP/locked.yaml" "$TMP/s12h.out"
check "S12 upgrade: a new bucket holds the lock; the old one is kept, with no lock and no key" \
  test -e "$STATE/locks/$BL" -a -e "$STATE/buckets/$B1" -a ! -e "$STATE/locks/$B1" -a ! -e "$STATE/users/$B1" -a -e "$STATE/users/$BL"
check "S12 upgrade: the binding at the same path names the new bucket" \
  test "$(jq -r '(.data // .).bucket' "$KV")" = "$BL"
# A bucket of the locked name that somebody made without the lock is not taken for a locked one.
reset_state
runs "$TMP/one.yaml" "$TMP/s12i.out" BUCKET="$BL" VERSIONING=true || true
rm -f "$KV"
check "S12 objectLock true on a kept bucket that has no lock: the run fails" fails runs "$TMP/locked.yaml" "$TMP/s12d.out"
check "S12 it says the bucket must be made again, locks nothing and writes no binding" \
  test "$(tail -n 1 "$TMP/s12d.out")" = "OBJECT-BUCKET fail acme/probe/objects bucket $BL exists without object lock: the objects in it are not locked, it must be deleted and made again" \
  -a ! -e "$STATE/locks/$BL" -a ! -e "$KV"
for bad in ',"objectLock":true|true needs versioning true: a lock holds one version of an object' \
  ',"versioning":true,"objectLock":"yes"|yes is not true or false'; do
  reset_state
  render "$TMP/badlock.yaml" "[$(ctx acme probe objects "${bad%%|*}")]"
  check "S12 a Context with ${bad%%|*}: the run fails" fails runs "$TMP/badlock.yaml" "$TMP/s12f.out"
  check "S12 it says why and makes no bucket" \
    test "$(tail -n 1 "$TMP/s12f.out")" = "OBJECT-BUCKET fail acme/probe/objects objectLock ${bad#*|}" -a -z "$(ls -A "$STATE/buckets")"
done
reset_state
touch "$STATE/fail-s3.bucket.lock"
check "S12 a lock that weed refuses: the run fails" fails runs "$TMP/locked.yaml" "$TMP/s12e.out"
check "S12 it names the lock and writes no binding" \
  test "$(tail -n 1 "$TMP/s12e.out")" = "OBJECT-BUCKET fail acme/probe/objects lock bucket $BL: error: stub refuses s3.bucket.lock " -a ! -e "$KV"

reset_state
check "S5 retentionDays 7: the run exits 0" runs "$TMP/one.yaml" "$TMP/s5.out" RETENTION_DAYS=7
check "S5 the storage rule expires objects after 7 days" \
  test "$(cat "$STATE/rules/$B1" 2>/dev/null)" = "1 7d" -a "$(grep -c -x -F "fs.configure -locationPrefix=/buckets/$B1/ -volumeGrowthCount=1 -ttl=7d -apply" "$STATE/weed.log")" = 1
check "S5 retentionDays back to 0: the run exits 0" runs "$TMP/one.yaml" "$TMP/s5c.out"
check "S5 it drops the rule and writes it again with no time to live (a rule keeps a ttl it is not given)" \
  test "$(cat "$STATE/rules/$B1" 2>/dev/null)" = "1 " -a "$(grep -c -x -F "fs.configure -locationPrefix=/buckets/$B1/ -delete -apply" "$STATE/weed.log")" = 1
reset_state
check "S5 retentionDays 256: weed refuses the time to live, the run fails (the render refuses it, R6)" \
  fails runs "$TMP/one.yaml" "$TMP/s5d.out" RETENTION_DAYS=256
check "S5 it names the rule and writes no binding" \
  test "$(tail -n 1 "$TMP/s5d.out")" = "OBJECT-BUCKET fail acme/probe/objects storage rule of bucket $B1: error: ttl should be of the following format [1 to 255][unit] (e.g., 5m, 2h, 180d, 1w, 2y) " -a ! -e "$KV"
reset_state
check "S5 retentionDays with versioning: the run fails" fails runs "$TMP/one.yaml" "$TMP/s5b.out" RETENTION_DAYS=7 VERSIONING=true
check "S5 it says why and makes no bucket" \
  test "$(tail -n 1 "$TMP/s5b.out")" = "OBJECT-BUCKET fail acme/probe/objects retentionDays 7 with versioning true is not offered by the in-cluster implementation" -a ! -e "$STATE/buckets/$B1"

reset_state
check "S6 a refused login: the run fails" fails runs "$TMP/one.yaml" "$TMP/s6.out" WANT_ROLE=someone-else
check "S6 it names the login and its HTTP code, and calls no weed command" \
  test "$(tail -n 1 "$TMP/s6.out")" = "OBJECT-BUCKET fail acme/probe/objects OpenBao login as producer-binding at https://openbao.openbao.svc.cluster.local:8202: HTTP 403 " -a ! -s "$STATE/weed.log"
check "S6 the cause is gone: the next run of the same container exits 0 and the binding is there" \
  test "$(runs "$TMP/one.yaml" "$TMP/s6b.out"; echo $?),$(test -e "$KV" && echo binding)" = 0,binding

reset_state
touch "$STATE/fail-s3.bucket.create"
check "S7 a weed command that prints an error: the run fails" fails runs "$TMP/one.yaml" "$TMP/s7.out"
check "S7 it names the command, and writes no binding" \
  test "$(tail -n 1 "$TMP/s7.out")" = "OBJECT-BUCKET fail acme/probe/objects create bucket $B1: error: stub refuses s3.bucket.create " -a ! -e "$KV"
rm "$STATE/fail-s3.bucket.create"
check "S7 the cause is gone: the next run of the same container exits 0 and the binding is there" \
  test "$(runs "$TMP/one.yaml" "$TMP/s7b.out"; echo $?),$(test -e "$KV" && echo binding)" = 0,binding

reset_state
runs "$TMP/one.yaml" "$TMP/s8a.out" || true
touch "$STATE/no-master"
check "S7 weed shell reaches no master: the run fails" fails runs "$TMP/one.yaml" "$TMP/s7m.out"
check "S7 and says the shell did not finish" grep -q 'fail acme/probe/objects weed shell .* did not finish: cannot connect to master' "$TMP/s7m.out"
rm -f "$STATE/no-master"
check "S8 remove exits 0" runs "$TMP/one.yaml" "$TMP/s8.out" MODE=remove
check "S8 it deletes the key and the binding and keeps the bucket" \
  test "$(tail -n 1 "$TMP/s8.out")" = "OBJECT-BUCKET pass acme/probe/objects key of $B1 deleted, binding $P deleted, bucket $B1 kept" \
  -a ! -e "$STATE/users/$B1" -a ! -e "$KV" -a -e "$STATE/buckets/$B1"
check "S8 the binding is deleted through its metadata, the producer's only delete" grep -q -x "DELETE mounted/metadata/acme/shared/binding-objects/e1" "$STATE/curl.log"

# S13 The Organization is removed (the Job R12 renders for it), then its name is given again.
reset_state
runs "$TMP/one.yaml" "$TMP/s13a.out" || true
echo "object of the first" >"$STATE/buckets/$B1"
echo 1 >"$STATE/lose-writes"
check "S13 the removal of an Organization exits 0" runs "$TMP/removed-before.yaml" "$TMP/s13.out"
check "S13 it deletes the key, the binding, the bucket with its objects and its storage rule" \
  test "$(tail -n 1 "$TMP/s13.out")" = "OBJECT-BUCKET pass acme/probe/objects key of $B1 deleted, binding $P deleted, bucket $B1 deleted with its objects" \
  -a -z "$(ls -A "$STATE/buckets" "$STATE/rules" "$STATE/users" | grep -v -e ':$' -e '^$')" -a ! -e "$KV"
check "S13 a second run finds nothing and exits 0" runs "$TMP/removed-before.yaml" "$TMP/s13b.out"
check "S13 and says so" test "$(tail -n 1 "$TMP/s13b.out")" = "OBJECT-BUCKET pass acme/probe/objects key of $B1 absent, binding $P absent, bucket $B1 absent"
check "S13 the next Organization of the name gets an empty bucket" \
  test "$(runs "$TMP/one.yaml" "$TMP/s13c.out"; echo $?),$(test -e "$STATE/buckets/$B1" -a ! -s "$STATE/buckets/$B1" && echo empty)" = 0,empty
reset_state
runs "$TMP/one.yaml" "$TMP/s13d.out" || true
runs "$TMP/one.yaml" "$TMP/s13e.out" MODE=remove || true
check "S13 a bucket kept from an uninstalled Application goes with the Organization too" \
  test "$(runs "$TMP/removed-uninstalled.yaml" "$TMP/s13f.out"; echo $?),$(test ! -e "$STATE/buckets/$B1" && echo gone)" = 0,gone
for stop in fail-s3.bucket.delete ignore-delete; do
  reset_state
  runs "$TMP/one.yaml" "$TMP/s13g.out" || true
  touch "$STATE/$stop"
  check "S13 a bucket that is not deleted ($stop): the run fails" fails runs "$TMP/removed-before.yaml" "$TMP/s13h-$stop.out"
  check "S13 and names the bucket" bash -c 'grep -q -F "OBJECT-BUCKET fail acme/probe/objects delete bucket $2: " "$1"' _ "$TMP/s13h-$stop.out" "$B1"
done

reset_state
echo 2 >"$STATE/lose-writes"
check "S9 two writes of the rule replaced by another Job's write: the run exits 0" runs "$TMP/one.yaml" "$TMP/s9.out"
check "S9 it reads the rule back and writes it until the filer holds it, then writes the binding" \
  test "$(grep -c -x -F "fs.configure -locationPrefix=/buckets/$B1/ -volumeGrowthCount=1 -apply" "$STATE/weed.log") $(cat "$STATE/rules/$B1" 2>/dev/null)" = "3 1 " -a -e "$KV"
reset_state
echo 9 >"$STATE/lose-writes"
check "S9 a rule the filer never holds: the run fails" fails runs "$TMP/one.yaml" "$TMP/s9b.out"
check "S9 it says so after 5 writes, and makes no key and no binding" \
  test "$(tail -n 1 "$TMP/s9b.out")" = "OBJECT-BUCKET fail acme/probe/objects storage rule of bucket $B1: not held by the filer after 5 writes" -a ! -e "$STATE/users/$B1" -a ! -e "$KV"
check "S9 the stub refuses -collection on a /buckets/ prefix, as weed 4.59 does" \
  test "$(printf 'fs.configure -locationPrefix=/buckets/x/ -collection=x -apply\n' | STATE=$STATE "$STUB/bin/weed" shell 2>&1 >/dev/null)" = "error: one s3 bucket goes to one collection and not customizable"

# One writer per binding path: a binding is never written over.
reset_state
mkdir -p "$(dirname "$KV")"
echo '{"data":{"access-key-id":"FOREIGN"}}' >"$KV"
check "S10 a binding at the path and no identity of this Context: the run fails" fails runs "$TMP/one.yaml" "$TMP/s10.out"
check "S10 it says the binding is never written over, makes no key and leaves the binding" \
  test "$(tail -n 1 "$TMP/s10.out")" = "OBJECT-BUCKET fail acme/probe/objects binding $P exists but user $B1 does not: a binding is never written over, a new key needs a new binding path" \
  -a ! -e "$STATE/users/$B1" -a "$(jq -r '.data["access-key-id"]' "$KV")" = FOREIGN
reset_state
touch "$STATE/write-between"
check "S11 another writer writes the path between the read and the write: the run fails" fails runs "$TMP/one.yaml" "$TMP/s11.out"
check "S11 the store refuses the write (cas 0) and the other writer's binding stays" \
  test "$(tail -n 1 "$TMP/s11.out")" = "OBJECT-BUCKET fail acme/probe/objects write binding $P: refused, the path already holds a binding (cas 0), nothing is written over" \
  -a "$(jq -r '.data["access-key-id"]' "$KV")" = FOREIGN

# A second key of a bucket: it changes nothing on the bucket, reads it and writes under its prefix.
KV2=$STATE/kv/acme/shared/binding-pictures/e1
reset_state
check "S13 the bucket is not made yet: the run of the second key fails" fails runs "$TMP/second.yaml" "$TMP/s13.out"
check "S13 it says so and makes no bucket, no key and no binding" \
  test "$(tail -n 1 "$TMP/s13.out")" = "OBJECT-BUCKET fail acme/probe/pictures bucket $BL is not made yet: the Context that owns it makes it" \
  -a -z "$(ls -A "$STATE/buckets" "$STATE/users" | grep -v :)" -a ! -e "$KV2"
runs "$TMP/locked.yaml" "$TMP/s13b.out" || true
cp "$STATE/users/$BL" "$TMP/first-key"
: >"$STATE/weed.log"
check "S13 with the bucket there the run exits 0" runs "$TMP/second.yaml" "$TMP/s13c.out"
check "S13 its last line says what the key may do" \
  test "$(tail -n 1 "$TMP/s13c.out")" = "OBJECT-BUCKET pass acme/probe/pictures bucket $BL read, written under pictures/, key of $U2 made, binding mounted/data/acme/shared/binding-pictures/e1"
check "S13 the identity reads and lists the bucket, and writes and sets a retention only under its prefix" \
  test "$(cut -d' ' -f1,2 "$STATE/users/$U2" | tr '\n' ',')" = "$BL Read,List,$BL/pictures/* Write,PutObjectRetention,"
check "S13 no call changes the bucket: no create, lock, rule or versioning" \
  bash -c '! grep -q -E "^(s3\.bucket\.(create|versioning)|s3\.bucket\.lock .*-enable|fs\.configure)" "$1"' _ "$STATE/weed.log"
check "S13 the binding names the bucket and the second key, and the first key is as it was" \
  test "$(jq -r '.data.bucket + " " + .data["access-key-id"]' "$KV2")" = "$BL $(head -n 1 "$STATE/users/$U2" | cut -d' ' -f3)" \
  -a "$(cat "$STATE/users/$BL")" = "$(cat "$TMP/first-key")"
check "S13 a second run keeps the key" test "$(runs "$TMP/second.yaml" "$TMP/s13d.out"; echo $?) $(wc -l <"$STATE/users/$U2" | tr -d ' ')" = "0 2"
check "S13 and writes the identity no second time" test "$(grep -c '^s3.configure ' "$STATE/weed.log")" = 2
# A second key made before the action was given: the binding and the key stay, the action is added.
read -r _ _ skey ssecret <"$STATE/users/$U2" || true
printf '%s\n' "$BL Read,List $skey $ssecret" "$BL/pictures/* Write $skey $ssecret" >"$TMP/second-before"
cp "$TMP/second-before" "$STATE/users/$U2"
cp "$KV2" "$TMP/binding2.before"
check "S13 a kept second key without the action: the run exits 0" runs "$TMP/second.yaml" "$TMP/s13k.out"
check "S13 the key gets the action under its prefix only and stays the key of the binding" \
  test "$(cat "$STATE/users/$U2")" = "$BL Read,List $skey $ssecret
$BL/pictures/* Write,PutObjectRetention $skey $ssecret" -a "$(cat "$KV2")" = "$(cat "$TMP/binding2.before")"
check "S13 its last line says so, and no key value is printed" \
  test "$(tail -n 1 "$TMP/s13k.out") $(grep -c -F -e "$skey" -e "$ssecret" "$TMP/s13k.out")" \
  = "OBJECT-BUCKET pass acme/probe/pictures bucket $BL read, written under pictures/, key of $U2 kept and given PutObjectRetention, binding mounted/data/acme/shared/binding-pictures/e1 0"
cp "$TMP/second-before" "$STATE/users/$U2"
touch "$STATE/drop-actions"
check "S13 an action that is not there after it was given: the run fails" fails runs "$TMP/second.yaml" "$TMP/s13l.out"
rm -f "$STATE/drop-actions"
check "S13 remove deletes the second key and its binding; the bucket, the first key and its binding stay" \
  test "$(runs "$TMP/second.yaml" "$TMP/s13e.out" MODE=remove; echo $?)" = 0 -a ! -e "$STATE/users/$U2" -a ! -e "$KV2" \
  -a -e "$STATE/buckets/$BL" -a -e "$STATE/users/$BL" -a -e "$KV"
# The second key of a bucket without a lock.
reset_state
render "$TMP/pair-open.yaml" "[$OBJECTS,$SECOND]"
q 'select(.kind == "Job") | select(.spec.template.spec.containers[0].env[] | select(.name == "CONTEXT") | .value == "acme/probe/pictures")' \
  "$TMP/pair-open.yaml" >"$TMP/second-open.yaml"
runs "$TMP/one.yaml" "$TMP/s13o.out" || true
check "S13 a second key of a bucket without a lock: two runs exit 0" \
  test "$(runs "$TMP/second-open.yaml" "$TMP/s13p.out"; echo $?) $(runs "$TMP/second-open.yaml" "$TMP/s13q.out"; echo $?)" = "0 0"
check "S13 and the key writes under its prefix and sets no retention" \
  test "$(cut -d' ' -f1,2 "$STATE/users/$(jobenv "$TMP/second-open.yaml" USER_NAME)" | tr '\n' ',')" = "$B1 Read,List,$B1/pictures/* Write,"

# S16 A part of the replicated bucket: nothing changes on the bucket, the key acts under its part alone.
KVP=$STATE/kv/acme/shared/binding-media/e1
reset_state
check "S16 the replicated bucket is not made yet: the run fails" fails runs "$TMP/part.yaml" "$TMP/s16.out"
check "S16 it says so and makes no bucket, no key and no binding" \
  test "$(tail -n 1 "$TMP/s16.out")" = "OBJECT-BUCKET fail acme/probe/media bucket replicated is not made yet: bp-seaweedfs makes it" \
  -a -z "$(ls -A "$STATE/buckets" "$STATE/users" | grep -v :)" -a ! -e "$KVP"
touch "$STATE/buckets/replicated"
: >"$STATE/weed.log"
check "S16 with the bucket there two runs exit 0" \
  test "$(runs "$TMP/part.yaml" "$TMP/s16a.out"; echo $?) $(runs "$TMP/part.yaml" "$TMP/s16b.out"; echo $?)" = "0 0"
# WriteAcp: an uploader that names an access list with each write is refused by weed 4.59 without it.
check "S16 the identity holds its five actions under its part and no right anywhere else" \
  test "$(cut -d' ' -f1,2 "$STATE/users/$UP" | tr '\n' ',')" = "replicated/acme/probe/* Read,Write,List,Tagging,WriteAcp,"
check "S16 the access list is named in one call, on the part and never on the bucket" \
  test "$(grep -F WriteAcp "$STATE/weed.log" | grep -o -e '-buckets=[^ ]*')" = "-buckets=replicated/acme/probe/*"
check "S16 no call changes the bucket, and the key is made once" \
  bash -c '! grep -q -E "^(s3\.bucket\.(create|versioning|delete)|s3\.bucket\.lock|fs\.configure)" "$1" && [ "$(grep -c "^s3.configure " "$1")" = 1 ]' _ "$STATE/weed.log"
check "S16 the binding names the replicated bucket and this key" \
  test "$(jq -r '.data.bucket + " " + .data["access-key-id"]' "$KVP")" = "replicated $(head -n 1 "$STATE/users/$UP" | cut -d' ' -f3)"
check "S16 a removal that asks for the bucket too is refused before it changes anything" fails runs "$TMP/part.yaml" "$TMP/s16c.out" MODE=remove DELETE_BUCKET=true
check "S16 and the bucket, the key and the binding stay" test -e "$STATE/buckets/replicated" -a -e "$STATE/users/$UP" -a -e "$KVP"
check "S16 remove deletes the key and the binding and keeps the bucket" \
  test "$(runs "$TMP/part.yaml" "$TMP/s16d.out" MODE=remove; echo $?)" = 0 -a ! -e "$STATE/users/$UP" -a ! -e "$KVP" -a -e "$STATE/buckets/replicated"

# S17 A store with no place for volumes left accepts a bucket and refuses its first write: the run fails and says so.
reset_state
touch "$STATE/no-place"
check "S17 the store has no place left: the run fails" fails runs "$TMP/one.yaml" "$TMP/s17.out"
check "S17 it names the bucket, the cause and the setting" \
  grep -q -x -F -e "OBJECT-BUCKET fail acme/probe/objects bucket $B1 cannot be written: the object store has no place for volumes left (SEAWEEDFS_VOLUMES_PER_SERVER): $(printf '%s' '{"error":"rpc error: code = Unknown desc = failed to find writable volumes for collection:b replication:000 ttl: error: No writable volumes and no free volumes left for {}"} ')" "$TMP/s17.out"
check "S17 and no key and no binding is made" test -z "$(ls -A "$STATE/users")" -a ! -e "$KV"
rm -f "$STATE/no-place"
: >"$STATE/filer.log"
check "S17 places were added: the next run exits 0 and makes the binding" \
  test "$(runs "$TMP/one.yaml" "$TMP/s17a.out"; echo $?)" = 0 -a -e "$KV"
check "S17 it wrote one object in the bucket and deleted it" \
  test "$(tr '\n' ',' <"$STATE/filer.log")" = "PUT /buckets/$B1/.place,DELETE /buckets/$B1/.place,"
touch "$STATE/no-place"
check "S17 a kept bucket that can no longer be written: the run fails" fails runs "$TMP/one.yaml" "$TMP/s17b.out"
rm -f "$STATE/no-place"
touch "$STATE/fail-filer-delete"
check "S17 the object is not deleted: the run fails" fails runs "$TMP/one.yaml" "$TMP/s17c.out"
rm -f "$STATE/fail-filer-delete"
: >"$STATE/filer.log"
touch "$STATE/buckets/replicated"
runs "$TMP/part.yaml" "$TMP/s17d.out" || true
check "S17 a part of the replicated bucket writes nothing in it" test ! -s "$STATE/filer.log"

# S14 The lock of a bucket is what weed says in its own words about this bucket: enabled or disabled. A
# read that fails, or that answers anything else, is neither, and the run stops before it makes a key.
state_of() { (cd "$STATE" && cat users/* kv/acme/shared/*/* 2>/dev/null) || :; }
reset_state
runs "$TMP/locked.yaml" "$TMP/s14a.out" || true
state_of >"$TMP/s14.before"
touch "$STATE/fail-s3.bucket.lock"
check "S14 a second key, the lock cannot be read: the run fails" fails runs "$TMP/second.yaml" "$TMP/s14b.out"
check "S14 it names the lock and the error of weed" \
  test "$(tail -n 1 "$TMP/s14b.out")" = "OBJECT-BUCKET fail acme/probe/pictures object lock of bucket $BL: error: stub refuses s3.bucket.lock "
check "S14 and makes no second key and no binding" test "$(state_of)" = "$(cat "$TMP/s14.before")"
check "S14 a kept bucket's own key, the lock cannot be read: the run fails" fails runs "$TMP/locked.yaml" "$TMP/s14c.out"
check "S14 it names the lock and the error of weed too" \
  test "$(tail -n 1 "$TMP/s14c.out")" = "OBJECT-BUCKET fail acme/probe/objects object lock of bucket $BL: error: stub refuses s3.bucket.lock "
rm -f "$STATE/fail-s3.bucket.lock"
unread() {  # unread <what> <answer>: neither run takes the answer as a lock or as no lock
  printf '%b' "$2" >"$STATE/lock-answer"
  local r c
  for r in second:pictures locked:objects; do
    c=${r#*:} r=${r%:*}
    check "S14 the key of $c, $1: the run fails" fails runs "$TMP/$r.yaml" "$TMP/s14u-$r.out"
    check "S14 the key of $c, $1: it says that the answer is neither, and no key or binding changes" \
      test "$(tail -n 1 "$TMP/s14u-$r.out" | cut -d: -f1)" = "OBJECT-BUCKET fail acme/probe/$c object lock of bucket $BL" \
      -a "$(grep -c -F 'the answer says neither enabled nor disabled' "$TMP/s14u-$r.out")" = 1 -a "$(state_of)" = "$(cat "$TMP/s14.before")"
  done
  rm -f "$STATE/lock-answer"
}
unread "an empty answer" ''
unread "a page of a proxy" '<html><body><h1>502 Bad Gateway</h1>\nObject Lock: Enabled</body></html>\n'
unread "an answer that stops before the lock" "Bucket: $BL\nPath: /buckets/$BL\nVersioning: Enabled\n"
unread "another word for the state" "Bucket: $BL\nObject Lock: Suspended\n"
unread "no word for the state" "Bucket: $BL\nObject Lock: \n"
unread "a line that only begins with enabled" "Bucket: $BL\nObject Lock: Enabled (pending)\n"
unread "a line that only begins with disabled" "Bucket: $BL\nObject Lock: Disabled for new objects\n"
unread "a line that only ends with enabled" "Bucket: $BL\nDefault Object Lock: Enabled\n"
unread "enabled in small letters" "Bucket: $BL\nobject lock: enabled\n"
unread "both states" "Bucket: $BL\nObject Lock: Enabled\nObject Lock: Disabled\n"
unread "the answer about another bucket" "Bucket: $BL-2\nObject Lock: Enabled\n"
unread "an answer that names no bucket" 'Object Lock: Enabled\n'
unread "an answer about two buckets" "Bucket: $BL-2\nObject Lock: Enabled\nBucket: $BL\nObject Lock: Disabled\n"
check "S14 the cause is gone: the next run makes the second key with the right to set a retention" \
  test "$(runs "$TMP/second.yaml" "$TMP/s14d.out"; echo $?) $(cut -d' ' -f1,2 "$STATE/users/$U2" | tail -n 1)" = "0 $BL/pictures/* Write,PutObjectRetention"

# S15 The right on another key is not the right on this one: a kept key that holds only that gets its own.
read -r _ _ skey ssecret <"$STATE/users/$U2" || true
printf '%s\n' "$BL Read,List $skey $ssecret" "$BL/pictures/* Write $skey $ssecret" "$BL/other/* PutObjectRetention $skey $ssecret" >"$STATE/users/$U2"
check "S15 a kept second key with the right under another prefix only: the run exits 0" runs "$TMP/second.yaml" "$TMP/s15a.out"
check "S15 it gets the right under its own prefix, and what it held stays" \
  test "$(cut -d' ' -f1,2 "$STATE/users/$U2" | tr '\n' ',')" = "$BL Read,List,$BL/pictures/* Write,PutObjectRetention,$BL/other/* PutObjectRetention,"
read -r _ _ lkey lsecret <"$STATE/users/$BL" || true
printf '%s\n' "$BL Read,Write,List,Tagging $lkey $lsecret" "$BL-2 PutObjectRetention $lkey $lsecret" >"$STATE/users/$BL"
check "S15 a kept key of the bucket with the right on a bucket whose name goes on: the run exits 0" runs "$TMP/locked.yaml" "$TMP/s15b.out"
check "S15 it gets the right on its own bucket, and what it held stays" \
  test "$(cut -d' ' -f1,2 "$STATE/users/$BL" | tr '\n' ',')" = "$BL Read,Write,List,Tagging,PutObjectRetention,$BL-2 PutObjectRetention,"

if [ "$FAIL" -ne 0 ]; then
  for o in "$TMP"/s*.out; do echo "── $(basename "$o")"; cat "$o"; done
  echo "bp-object-bucket chart test: FAIL"
  exit 1
fi
echo "bp-object-bucket chart test: PASS"
