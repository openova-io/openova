#!/usr/bin/env bash
# bp-seaweedfs chart test: bash platform/seaweedfs/chart/tests/purpose-keys.sh [chart dir]
#
# R  What renders, and where: one key, one bucket and one Secret for each purpose where the platform's
#    store is this one, and none of them beside another store.
# A  The buckets that Applications hold in this store, whatever store the platform uses.
# S  The rendered Job's script against a stub of weed that keeps the store in files: the rights each key
#    ends with, second runs, runs that stopped half way, a store that refuses, what is never touched.
# X  The judge of the rights is red when a key is given a second bucket or one more right, and the chart
#    refuses such a value.
set -euo pipefail
CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
CHART_DIR="$(cd "$CHART_DIR" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
FAILED=0
check() { # check <what> <command...>
  local what=$1
  shift
  if "$@" >"$TMP/check.out" 2>&1; then echo "  PASS $what"; else echo "  FAIL $what"; sed 's/^/    /' "$TMP/check.out"; FAILED=1; fi
}
fails() { ! "$@"; }
same() { diff "$1" - <<<"$2"; }

OWN=http://seaweedfs-s3.seaweedfs.svc.cluster.local:8333
render() { # render <out> <chart> [helm flags]
  local o=$1 c=$2
  shift 2
  helm template seaweedfs "$c" -n seaweedfs "$@" >"$o" 2>"$TMP/helm.err" || { cat "$TMP/helm.err"; return 1; }
}
render "$TMP/own.yaml" "$CHART_DIR" --set "purposeKeys.platformEndpoint=$OWN"
render "$TMP/none.yaml" "$CHART_DIR"
q() { yq ea -N -r "$1" "$TMP/own.yaml"; }
PURPOSES="cluster-backups database-archives infrastructure-state registry repository-bundles secret-store-snapshots"
APPS="gitea-blobs replicated"
KIT="kit-cluster-backups kit-database-archives kit-infrastructure-state kit-registry kit-repository-bundles kit-secret-store-snapshots"
BUCKETS="$KIT $APPS"
JOB='select(.kind == "Job" and (.metadata.name | test("-purpose-keys-")))'
ES='select(.kind == "ExternalSecret")'

# ids <yaml>: the objects of a render as sorted "<kind> <name>" lines. Document by document: with "yq ea" a
# sum of two fields pairs every kind with every name.
ids() { yq e -N -r 'select(.kind != null) | .kind + " " + .metadata.name' "$1" | sort; }
ids "$TMP/own.yaml" >"$TMP/own.ids"
ids "$TMP/none.yaml" >"$TMP/none.ids"
comm -13 "$TMP/none.ids" "$TMP/own.ids" >"$TMP/added"
comm -23 "$TMP/none.ids" "$TMP/own.ids" >"$TMP/gone"
check "R1 the store's own objects stay, but for the Job, whose name is a digest" \
  test "$(sed 's/-[0-9a-f]*$//' "$TMP/gone")" = "Job seaweedfs-purpose-keys"
check "R1 six purposes: one ExternalSecret, Password and PushSecret each" \
  test "$(cut -d' ' -f1 "$TMP/added" | sort | uniq -c | tr -s ' ' | tr '\n' ';')" = " 6 ExternalSecret; 1 Job; 6 Password; 6 PushSecret;"
check "R1 the release manifest holds no Secret of a purpose" fails grep -q '^Secret object-storage' "$TMP/own.ids"
n=0
for e in https://s3.eu-west-1.example.test "" "$OWN.example.test" http://other-s3.seaweedfs.svc.cluster.local:8333 \
  http://seaweedfs-s3.other.svc.cluster.local:8333 "https://example.test/$OWN" http://seaweedfs-s3xseaweedfs.svc:8333; do
  n=$((n + 1))
  render "$TMP/other.yaml" "$CHART_DIR" --set-string "purposeKeys.platformEndpoint=$e"
  ids "$TMP/other.yaml" >"$TMP/other.ids"
  check "R2.$n beside the store '$e' no purpose of the platform renders" cmp "$TMP/none.ids" "$TMP/other.ids"
done
for e in "$OWN/" seaweedfs-s3.seaweedfs.svc:8333 seaweedfs-s3.seaweedfs:8333 https://seaweedfs-s3.seaweedfs.svc.cluster.local; do
  render "$TMP/other.yaml" "$CHART_DIR" --set-string "purposeKeys.platformEndpoint=$e"
  check "R2 '$e' is this store" test "$(grep -c '^kind: ExternalSecret$' "$TMP/other.yaml")" = 8
done
render "$TMP/nos3.yaml" "$CHART_DIR" --set "purposeKeys.platformEndpoint=$OWN" --set seaweedfs.s3.enabled=false
check "R2 without an S3 gateway no purpose and no application bucket renders" fails grep -q 'purpose-keys\|object-storage-' "$TMP/nos3.yaml"

check "R3 the Secrets are the ones of the purposes and the application buckets" \
  test "$(q "$ES | .spec.target.name" | sort | tr '\n' ' ')" = "$(printf 'object-storage-%s\n' $PURPOSES $APPS | sort | tr '\n' ' ')"
note() { q "$ES | select(.spec.target.name == \"object-storage-$1\") | .spec.target.template.metadata.annotations.\"reflector.v1.k8s.emberstack.com/$2\""; }
allowed() { note "$1" reflection-allowed-namespaces; }
for p in $PURPOSES; do
  T="$ES | select(.spec.target.name == \"object-storage-$p\") | .spec.target.template"
  id=$(tr -d - <<<"kit$p" | tr a-z A-Z)
  check "R3 $p: its bucket and its access key id, in both spellings" \
    test "$(q "$T | .data | [.bucket, .\"s3-bucket\", .\"access-key\", .\"s3-access-key\", .endpoint, .\"s3-endpoint\"] | join(\" \")")" = "kit-$p kit-$p $id $id $OWN $OWN"
  check "R3 $p: every key a reader of object-storage takes" \
    test "$(q "$T | .data | keys | .[]" | grep -E -x 'endpoint|region|bucket|s3-endpoint|s3-region|s3-bucket|s3-access-key|s3-secret-key|access-key|secret-key' | wc -l)" = 10
  check "R3 $p: each reader gets its copy under the same name, and nobody else" \
    test "$(note "$p" reflection-auto-enabled) $(note "$p" reflection-auto-namespaces)" = "true $(allowed "$p")"
done
check "R4 the cluster's backups: velero alone" test "$(allowed cluster-backups)" = velero
check "R4 the registry: harbor alone" test "$(allowed registry)" = harbor
check "R4 the secret store's snapshots: openbao alone" test "$(allowed secret-store-snapshots)" = openbao
check "R4 the infrastructure's state: crossplane-system alone" test "$(allowed infrastructure-state)" = crossplane-system
check "R4 the databases' archives: the namespaces with a database" \
  test "$(allowed database-archives)" = "shared-data,gitea,powerdns,powerdns-admin,cnpg,org-services,chargeback,notification,ops-records,ate-system,harbor"
check "R4 Gitea's bundle of repositories: gitea alone" test "$(allowed repository-bundles)" = gitea
check "R5 the registry's own names" test "$(q "$ES | select(.spec.target.name == \"object-storage-registry\") | .spec.target.template.data | [.REGISTRY_STORAGE_S3_ACCESSKEY, .REGISTRY_STORAGE_S3_SECRETKEY, .REGISTRY_STORAGE_S3_REGION] | join(\"|\")")" = 'KITREGISTRY|{{ .password }}|us-east-1'
check "R5 the same names for the archives of the registry's database" test "$(q "$ES | select(.spec.target.name == \"object-storage-database-archives\") | .spec.target.template.data | [.REGISTRY_STORAGE_S3_ACCESSKEY, .REGISTRY_STORAGE_S3_SECRETKEY, .REGISTRY_STORAGE_S3_REGION] | join(\"|\")")" = 'KITDATABASEARCHIVES|{{ .password }}|us-east-1'
check "R5 the backup program's file" test "$(q "$ES | select(.spec.target.name == \"object-storage-cluster-backups\") | .spec.target.template.data.cloud")" = "$(printf '[default]\naws_access_key_id=KITCLUSTERBACKUPS\naws_secret_access_key={{ .password }}')"
check "R6 the administrator's Secret is named in no object of a purpose" \
  fails grep -q seaweedfs-s3-secret <<<"$(q "select(.kind == \"ExternalSecret\" or .kind == \"PushSecret\" or ((.metadata.name // \"\") | test(\"-purpose-keys-\")))")"
# The first region's render and the second's differ in no key path: each draws in its own store.
check "R7 no value is pushed to another region's store" test "$(q 'select(.kind == "PushSecret") | .spec.secretStoreRefs[].name' | sort -u)" = openbao

C0="$JOB | .spec.template.spec"
check "R8 the Job is a part of the release, no hook" test "$(q "$JOB | .metadata.annotations // \"none\"")" = none
check "R8 the image is the one of the S3 gateway" \
  test "$(q "$C0 | .containers[0].image")" = "$(q 'select(.kind == "Deployment" and .metadata.name == "seaweedfs-s3") | .spec.template.spec.containers[0].image')"
check "R8 it dials the master and the filer Service of the release" \
  test "$(q "$C0 | .containers[0].env[] | select(.name == \"WEED_CLUSTER_SW_*\") | .value" | tr '\n' ' ')" = "seaweedfs-master.seaweedfs:9333 seaweedfs-filer-client.seaweedfs:8888 "
check "R8 its account is one of the release, without a token" \
  test "$(q "$C0 | .serviceAccountName + \" \" + (.automountServiceAccountToken | tostring)")" = "$(q 'select(.kind == "ServiceAccount" and .metadata.name == "seaweedfs") | .metadata.name') false"
check "R8 it waits for the Secrets of all: none is optional" \
  test "$(q "$C0 | .volumes[] | select(.name == \"purpose-keys\") | .projected.sources[].secret | .name + \" \" + (.optional // false | tostring)" | tr '\n' ';')" = "$(printf 'object-storage-%s false;' $PURPOSES $APPS)"
check "R8 no key value in its environment" fails grep -q -i 'secretKeyRef\|envFrom' <<<"$(q "$JOB")"
q "$C0 | .containers[0].args[0]" >"$TMP/script.sh"
check "R8 it runs files/purpose-keys.sh as it is in the chart" test "$(cat "$TMP/script.sh")" = "$(cat "$CHART_DIR/files/purpose-keys.sh")"
plan_of() { yq ea -N -r "$JOB | .spec.template.spec.containers[0].env[] | select(.name == \"PURPOSES\") | .value" "$1"; }
PLAN=$(plan_of "$TMP/own.yaml")
acl_of() { yq ea -N -r "$JOB | .spec.template.spec.containers[0].env[] | select(.name == \"ACL_BUCKETS\") | .value" "$1"; }
ACL=$(acl_of "$TMP/own.yaml")
name_of() { yq ea -N -r "$JOB | .metadata.name" "$1"; }
render "$TMP/epoch.yaml" "$CHART_DIR" --set "purposeKeys.platformEndpoint=$OWN" --set purposeKeys.generatedSecrets.object-storage-registry.epoch=2
render "$TMP/again.yaml" "$CHART_DIR" --set "purposeKeys.platformEndpoint=$OWN"
check "R9 a new epoch is a new Job" test "$(name_of "$TMP/own.yaml")" != "$(name_of "$TMP/epoch.yaml")"
check "R9 the same values are the same Job" test "$(name_of "$TMP/own.yaml")" = "$(name_of "$TMP/again.yaml")"

# The application buckets: beside another store (none.yaml) and beside this one they are the same.
for b in $APPS; do
  id=$(tr -d - <<<"$b" | tr a-z A-Z)
  for r in none own; do
    check "A1 $b ($r): its own bucket, its access key id, the address of this store" \
      test "$(yq ea -N -r "$ES | select(.spec.target.name == \"object-storage-$b\") | .spec.target.template.data | [.bucket, .\"s3-bucket\", .\"access-key\", .\"s3-access-key\", .\"s3-secret-key\", .\"s3-endpoint\"] | join(\" \")" "$TMP/$r.yaml")" = "$b $b $id $id {{ .password }} $OWN"
  done
  check "A2 $b: nobody gets a copy without asking" test "$(note "$b" reflection-auto-enabled) $(note "$b" reflection-allowed)" = "null true"
done
check "A3 beside another store the plan is the application buckets alone" test "$(plan_of "$TMP/none.yaml")" = "gitea-blobs:1:GITEABLOBS replicated:1:REPLICATED"
render "$TMP/qa.yaml" "$CHART_DIR" --set purposeKeys.applicationBuckets.qa-fixtures.enabled=true
check "A3 and the right to write access lists is the one of WordPress alone" test "$(acl_of "$TMP/none.yaml")" = replicated
check "A4 the bucket of the test fixtures comes with them alone" test "$(plan_of "$TMP/qa.yaml")" = "gitea-blobs:1:GITEABLOBS qa-fixtures:1:QAFIXTURES replicated:1:REPLICATED"
check "A4 and its Secret is offered to no namespace" \
  test "$(yq ea -N -r "$ES | select(.spec.target.name == \"object-storage-qa-fixtures\") | .spec.target.template.metadata.annotations // {} | keys | map(select(test(\"emberstack\"))) | length" "$TMP/qa.yaml")" = 0
render "$TMP/noapp.yaml" "$CHART_DIR" --set purposeKeys.applicationBuckets.replicated.enabled=false --set purposeKeys.applicationBuckets.gitea-blobs.enabled=false
check "A5 without any bucket no Job, no store and no Secret of a purpose" fails grep -q 'purpose-keys-\|object-storage-\|^kind: SecretStore' "$TMP/noapp.yaml"
check "A6 each bucket the regions keep the same has a key of its own" \
  test -z "$(comm -23 <(yq -r '.crossRegion.filerSync.buckets[]' "$CHART_DIR/values.yaml" | sort) <(yq -r '.purposeKeys.applicationBuckets | keys | .[]' "$CHART_DIR/values.yaml" | sort))"

mkdir -p "$TMP/bin"
cat >"$TMP/bin/weed" <<'EOF'
#!/usr/bin/env bash
# Stub of weed shell: one command on stdin. $STATE/buckets/<name>; $STATE/users/<name>: access key,
# secret key, actions, one a line; $STATE/rules: buckets with a storage rule. As weed 4.59,
# s3.configure adds actions to a user that exists and replaces the secret of a key it has.
bad() { echo "$1" >&2; exit 1; }
[ "$*" = shell ] || bad "error: stub knows weed shell only, got: $*"
[ -e "$STATE/no-filer" ] && bad "error: get filer configuration: rpc error: code = Unavailable"
read -r cmd rest
echo "$cmd $rest" >>"$STATE/log"
flag() { sed -n "s/.* -$1[= ]\([^ ]*\).*/\1/p" <<<" $rest"; }
if [ -e "$STATE/refuse" ] && [[ "$cmd $rest" == $(cat "$STATE/refuse") ]]; then bad "error: stub refuses $cmd"; fi
case $cmd in
s3.bucket.list) for b in "$STATE"/buckets/*; do [ -e "$b" ] && printf '  %s\tsize:0\tlogical:0\tchunk:0\n' "$(basename "$b")"; done ;;
s3.bucket.create) [ ! -e "$STATE/buckets/$(flag name)" ] || bad "error: bucket exists"; : >"$STATE/buckets/$(flag name)" ;;
fs.configure)
  if [[ $rest == *-apply* ]]; then
    p=$(flag locationPrefix); p=${p#/buckets/}
    [ -e "$STATE/drop-rules" ] || echo "${p%/}" >>"$STATE/rules"
  else
    echo '{"locations": ['
    while read -r b; do printf '  {\n    "locationPrefix": "/buckets/%s/",\n    "volumeGrowthCount": 1,\n    "maxFileNameLength": 0\n  },\n' "$b"; done <"$STATE/rules"
    echo ']}'
  fi ;;
s3.user.show)
  u=$(flag name)
  [ -e "$STATE/users/$u" ] || bad "error: rpc error: code = NotFound desc = user $u not found"
  printf '{\n  "name": "%s",\n  "actions": [%s],\n  "account": "x"\n}\n' "$u" "$(tail -n +3 "$STATE/users/$u" | sed 's/.*/"&"/' | paste -sd,)" ;;
s3.configure)
  u=$(flag user) f="$STATE/users/$(flag user)"
  touch "$f"
  { flag access_key; flag secret_key; { tail -n +3 "$f"; for b in $(flag buckets | tr , ' '); do flag actions | tr , '\n' | sed "s/\$/:$b/"; done; } | sort -u; } >"$STATE/new"
  mv "$STATE/new" "$f"
  [ -e "$STATE/widen" ] && echo Admin >>"$f"
  echo "{\"secretKey\":\"$(flag secret_key)\"}" ;;
*) bad "unknown command: $cmd" ;;
esac
exit 0
EOF
chmod +x "$TMP/bin/weed"
STATE=$TMP/state
KEYS=$TMP/keys
fresh() {
  rm -rf "$STATE" "$KEYS"
  mkdir -p "$STATE/buckets" "$STATE/users"
  : >"$STATE/log"
  : >"$STATE/rules"
  for b in $BUCKETS; do
    mkdir -p "$KEYS/$b"
    printf 'PRIVATE%s' "${b//-/}" >"$KEYS/$b/secret-key"
    printf 1 >"$KEYS/$b/epoch"
  done
  # What an installation has before the upgrade: the one bucket and a key of another Application.
  echo objects >"$STATE/buckets/the-bucket"
  echo objects >"$STATE/buckets/kit-registry-old"
  echo objects >"$STATE/buckets/replicated"
  printf 'OTHERKEY\nOTHERSECRET\nRead:the-bucket\nWrite:the-bucket\n' >"$STATE/users/other"
}
runs() { # runs <out> [VAR=value...]
  local o=$1
  shift
  mkdir -p "$TMP/work"
  env STATE="$STATE" PATH="$TMP/bin:$PATH" WORK_DIR="$TMP/work" KEYS_DIR="$KEYS" PURPOSES="$PLAN" ACL_BUCKETS="$ACL" "$@" sh "$TMP/script.sh" >"$o" 2>&1
}
last() { tail -n 1 "$1"; }
# rights: the whole table of the store, "<identity>: <actions>", the judge of "its own bucket and nothing else".
rights() { for u in "$STATE"/users/*; do [ "${u##*/}" = other ] || echo "$(basename "$u"): $(tail -n +3 "$u" | sort | paste -sd' ')"; done; }
WANT=$(for b in $(printf '%s\n' $BUCKETS | sort); do a=; case $b in kit-registry | replicated) a=" WriteAcp:$b" ;; esac; echo "$b: List:$b Read:$b Tagging:$b Write:$b$a"; done)
judge() { rights | diff - <(echo "$WANT"); }

fresh
check "S1 a first run ends well" runs "$TMP/s1"
check "S1 it says what it made" test "$(last "$TMP/s1")" = "PURPOSE-KEYS pass 7 bucket(s) made, 1 kept; each key opens the one bucket of its name"
check "S1 each key has its rights on its own bucket and nothing else, the registry's and WordPress's the one for access lists too" judge
for b in $BUCKETS; do
  p=${b#kit-}
  check "S1 $p: the access key id and the secret key are the ones of its Secret" \
    test "$(head -n 2 "$STATE/users/$b" | paste -sd' ')" = "$(q "$ES | select(.spec.target.name == \"object-storage-$p\") | .spec.target.template.data.\"access-key\"") $(cat "$KEYS/$b/secret-key")"
done
check "S1 each bucket of the platform has its storage rule, a bucket of an Application none" test "$(sort "$STATE/rules" | paste -sd' ')" = "$KIT"
check "S1 no key value is printed" fails grep -q PRIVATE "$TMP/s1"
kept() {
  [ "$(cat "$STATE/buckets/the-bucket" "$STATE/buckets/kit-registry-old" "$STATE/buckets/replicated" | paste -sd' ')" = "objects objects objects" ] &&
    [ "$(paste -sd' ' "$STATE/users/other")" = "OTHERKEY OTHERSECRET Read:the-bucket Write:the-bucket" ]
}
check "S1 the buckets and the key that were there are as before" kept
echo objects >"$STATE/buckets/kit-registry"
cp -r "$STATE/users" "$TMP/users1"
check "S2 a second run ends well" runs "$TMP/s2"
check "S2 it keeps the eight buckets" test "$(last "$TMP/s2")" = "PURPOSE-KEYS pass 0 bucket(s) made, 8 kept; each key opens the one bucket of its name"
check "S2 the keys and their rights are the same" diff -r "$STATE/users" "$TMP/users1"
check "S2 objects stay, and a rule is written once" test "$(cat "$STATE/buckets/kit-registry") $(wc -l <"$STATE/rules")" = "objects 6"
check "S2 no command deletes" fails grep -q -i 'delete\|-force' "$STATE/log"

i=0
for r in 's3.bucket.list*' 's3.bucket.create*kit-registry*' 'fs.configure*kit-registry*' 's3.user.show*kit-registry*' 's3.configure*kit-registry*'; do
  i=$((i + 1))
  fresh
  printf '%s' "$r" >"$STATE/refuse"
  check "S3.$i a store that refuses $r: the run fails" fails runs "$TMP/s3"
  check "S3.$i its last line names the refusal" grep -q '^PURPOSE-KEYS fail .*stub refuses' "$TMP/s3"
  check "S3.$i and prints no key value" fails grep -q PRIVATE "$TMP/s3"
  rm "$STATE/refuse"
  check "S3.$i the next run ends well" runs "$TMP/s3"
  check "S3.$i with the same rights" judge
done
fresh
touch "$STATE/no-filer"
check "S4 a store that does not answer: the run fails" fails runs "$TMP/s4"
check "S4 and says so" grep -q '^PURPOSE-KEYS fail list buckets: .*Unavailable' "$TMP/s4"

fresh
check "S5 a run before a new epoch" runs "$TMP/s5"
PLAN2=$(plan_of "$TMP/epoch.yaml")
: >"$STATE/log"
check "S5 the former value of a key at a new epoch: the run fails" fails runs "$TMP/s5" PURPOSES="$PLAN2"
check "S5 it names the purpose and wrote nothing" test "$(last "$TMP/s5") $(wc -l <"$STATE/log")" = "PURPOSE-KEYS fail the key of kit-registry is not yet the one of epoch 2: nothing was changed 0"
printf 2 >"$KEYS/kit-registry/epoch"
printf NEWPRIVATE >"$KEYS/kit-registry/secret-key"
check "S5 with the new value it ends well" runs "$TMP/s5" PURPOSES="$PLAN2"
check "S5 the key has the new value alone" test "$(sed -n 2p "$STATE/users/kit-registry") $(grep -c PRIVATE "$STATE/users/kit-registry")" = "NEWPRIVATE 1"
check "S5 and the same rights" judge
for v in '' 'two words' 'a -actions=Admin'; do
  fresh
  printf '%s' "$v" >"$KEYS/kit-registry/secret-key"
  check "S6 the value '$v' is no key: the run fails before it writes" fails runs "$TMP/s6"
  check "S6 no command ran" test ! -s "$STATE/log"
done
for more in Admin 'Read:the-bucket' 'Read' 'Read:kit-registry-old'; do
  fresh
  printf 'KITREGISTRY\nOLDSECRET\nRead:kit-registry\n%s\n' "$more" >"$STATE/users/kit-registry"
  cp "$STATE/users/kit-registry" "$TMP/before"
  check "S7 an identity that also holds $more: the run fails" fails runs "$TMP/s7"
  check "S7 it names the right" grep -q "^PURPOSE-KEYS fail identity kit-registry holds rights that are not its own, it was not changed: $more" "$TMP/s7"
  check "S7 and the identity is as before" cmp "$TMP/before" "$STATE/users/kit-registry"
done
fresh
touch "$STATE/widen"
check "S8 a store that gives more than it was asked: the run fails" fails runs "$TMP/s8"
fresh
touch "$STATE/drop-rules"
check "S9 a storage rule that another writer took away: the run fails" fails runs "$TMP/s9"
rm "$STATE/drop-rules"
check "S9 and the next run writes it" runs "$TMP/s9"
check "S10 a plan without a purpose: the run fails" fails runs "$TMP/s10" PURPOSES=

fresh
check "S11 a run that gives one right less" runs "$TMP/s11" ACL_BUCKETS=
check "S11 the judge is red for it" fails judge
check "S11 the next run adds the right" runs "$TMP/s11"
check "S11 and then the rights are whole" judge

# The judge against a chart that gives one key a second bucket, and one that gives it one more right.
for m in 's/-buckets="$b"/-buckets="$b,the-bucket"/' 's/-actions="$rights"/-actions="Admin,$rights"/'; do
  fresh
  # The changed script, without its own check, so that the judge alone decides.
  sed -e "$m" -e '/^  cmp -s /d' "$CHART_DIR/files/purpose-keys.sh" >"$TMP/script.sh"
  check "X1 the change $m is in the script" fails cmp -s "$TMP/script.sh" "$CHART_DIR/files/purpose-keys.sh"
  runs "$TMP/x1" || true
  check "X1 the judge is red for it" fails judge
  sed -e "$m" "$CHART_DIR/files/purpose-keys.sh" >"$TMP/script.sh"
  fresh
  check "X1 and the script's own check stops it" fails runs "$TMP/x1"
done
refused() { # refused <words of the refusal> <helm flags>
  local w=$1
  shift
  ! render "$TMP/x.yaml" "$CHART_DIR" --set "purposeKeys.platformEndpoint=$OWN" "$@" >/dev/null && grep -q -F -- "$w" "$TMP/helm.err"
}
P=purposeKeys.purposes
G=purposeKeys.generatedSecrets.object-storage
check "X2 a purpose with a list of buckets is refused" refused '"buckets" is not readers' --set "$P.registry.buckets={kit-registry,kit-cluster-backups}"
check "X2 a purpose with actions is refused" refused '"actions" is not readers' --set "$P.registry.actions={Admin}"
check "X2 a purpose without a reader is refused" refused 'readers must name' --set "$P.registry.readers=null"
check "X2 a pattern as a reader is refused" refused 'is not the name of a namespace' --set "$P.registry.readers={.*}"
check "X2 a purpose without a register entry is refused" refused registerId --set "$G-registry.registerId="
check "X2 an epoch of 0 is refused" refused epoch --set "$G-registry.epoch=0"
check "X2 a purpose without a value is refused" refused 'purpose registry has no value' --set "$G-registry=null"
check "X2 a value of no purpose is refused" refused 'belongs to no purpose' --set "$G-other.delivery=synced"
check "X2 a value all regions share is refused" refused 'sharedAcrossRegions false' --set "$G-registry.sharedAcrossRegions=true"
check "X2 a value with a second Secret is refused" refused '"copies" is none of' --set "$G-registry.copies={x}"
check "X2 two purposes with one access key id are refused" refused 'is the one of purpose' \
  --set "$P.regis-try.readers={harbor}" --set "$G-regis-try.delivery=synced" --set "$G-regis-try.sharedAcrossRegions=false"
B=purposeKeys.applicationBuckets
check "X2 an application bucket with a list of buckets is refused" refused '"buckets" is neither' --set "$B.replicated.buckets={kit-registry}"
check "X2 an application bucket with a name of the platform is refused" refused 'not begin with kit-' --set "$B.kit-registry.enabled=true"
check "X2 an application bucket with the Secret of a purpose is refused" refused 'is the one of' --set "$B.registry.enabled=true"
check "X2 an application bucket without a value is refused" refused 'has no value' --set "$B.replicated-acme.enabled=true"
check "X2 an application bucket offered to every namespace is refused" refused 'an empty list admits every namespace' \
  --set-string "$B.qa-fixtures.secretAnnotations.reflector\\.v1\\.k8s\\.emberstack\\.com/reflection-allowed=true"
check "X2 an application bucket copied without asking is refused" refused 'is not one of a copy on request' \
  --set-string "$B.replicated.secretAnnotations.reflector\\.v1\\.k8s\\.emberstack\\.com/reflection-auto-enabled=true"
check "X2 a name with a space is refused" refused 'the name must be' --set-json "$P={\"a b\":{\"readers\":[\"harbor\"]}}"

[ "$FAILED" = 0 ] || { echo "bp-seaweedfs purpose keys test: FAIL"; exit 1; }
echo "bp-seaweedfs purpose keys test: PASS"
