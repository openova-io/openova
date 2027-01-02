#!/bin/sh
# shellcheck disable=SC2153 # every upper-case name is set by the Job (templates/_helpers.tpl, objectBucket.job)
# bp-object-bucket: one Context (one entry of .Values.buckets), run by the Job of templates/jobs.yaml
# in the SeaweedFS image (weed and curl; no jq).
#
#   MODE=create  make the bucket if it is absent, set its storage rule (read back until the filer
#                holds it) and versioning, and its object lock when the Context asks for one (only
#                on a bucket this run makes: a kept bucket without the lock fails the run), make a key
#                that may act on this bucket only (with an object lock it may also set the retention of
#                its objects), write and delete one small object in it, and write the nine keys of object-storage v1 to
#                BINDING_PATH as the OpenBao producer. A key whose binding exists is kept, so a
#                re-run never changes the key a running consumer holds; it only gets the action of
#                the lock when it does not hold it yet. The binding is only created
#                where none is: the run reads the path's metadata (never its data) and writes with
#                cas 0, so the store refuses a write on a path that already holds a binding, and
#                nothing is overwritten. The install route gives each provider Application a path of
#                its own (an epoch never handed out before), so the path's one writer is this Context.
#                With WRITE_PREFIX the bucket is another Context's: the run changes nothing on it and
#                makes a key that reads it and writes only the keys under that prefix; where the bucket
#                has an object lock the key may set the retention of the objects under that prefix.
#                With OWN_PREFIX the bucket is the one bp-seaweedfs makes and copies between the regions: the
#                run changes nothing on it and makes a key that reads, writes, lists and deletes only the keys
#                under that prefix. The key may also name an access list with a write under that prefix.
#   MODE=remove  delete the key and the binding; the bucket and its objects are kept. With
#                DELETE_BUCKET=true (the Organization was removed) the bucket is deleted with its
#                objects and its storage rule, and the run ends only when it is gone.
#
# A command of weed shell that fails prints a line "error: ..." on stderr; weed 4.59 then exits 1, earlier
# versions exit 0. The line is the failure in both; an exit code without the line is a shell that did not run.
# No key value is ever printed. The last line is "OBJECT-BUCKET <pass|fail> <context> <what>".
set -eu
umask 077
W=${WORK_DIR:-/tmp/work}
mkdir -p "$W"
say() { echo "OBJECT-BUCKET $1 $CONTEXT $2"; }
fail() { say fail "$1"; exit 1; }
oneline() { tr '\n' ' ' <"$1" | cut -c1-300; }

# wsh <out> <command and flags>: one command of weed shell; returns 1 when it printed an error.
wsh() {
  out=$1
  shift
  rc=0
  printf '%s\n' "$*" | timeout 120 weed shell -master="$SEAWEEDFS_MASTER" -filer="$SEAWEEDFS_FILER" >"$out" 2>"$W/err" || rc=$?
  if grep -q -E '^(error|unknown command):' "$W/err"; then return 1; fi
  [ "$rc" -eq 0 ] || fail "weed shell $1 did not finish: $(oneline "$W/err")"
}

# bao <method> <path> [body file]: one call to OpenBao with the token of the login; prints the HTTP code.
bao() {
  if [ $# -eq 3 ]; then
    curl -sS --cacert "$OPENBAO_CACERT" -o "$W/answer" -w '%{http_code}' --max-time 20 -H "@$W/header" -H 'Content-Type: application/json' \
      -X "$1" --data-binary "@$3" "$OPENBAO_ADDR/v1/$2" 2>"$W/curl" || :
  else
    curl -sS --cacert "$OPENBAO_CACERT" -o "$W/answer" -w '%{http_code}' --max-time 20 -H "@$W/header" -X "$1" "$OPENBAO_ADDR/v1/$2" 2>"$W/curl" || :
  fi
}

login() {
  printf '{"role":"%s","jwt":"%s"}' "$OPENBAO_ROLE" "$(cat "$TOKEN_FILE")" >"$W/login.json"
  code=$(curl -sS --cacert "$OPENBAO_CACERT" -o "$W/login" -w '%{http_code}' --max-time 20 -H 'Content-Type: application/json' \
    -X POST --data-binary "@$W/login.json" "$OPENBAO_ADDR/v1/auth/$OPENBAO_AUTH_PATH/login" 2>"$W/curl") || :
  rm -f "$W/login.json"
  [ "$code" = 200 ] || fail "OpenBao login as $OPENBAO_ROLE at $OPENBAO_ADDR: HTTP $code $(oneline "$W/curl")"
  token=$(sed -n 's/.*"client_token":"\([^"]*\)".*/\1/p' "$W/login")
  rm -f "$W/login"
  [ -n "$token" ] || fail "OpenBao login as $OPENBAO_ROLE: the answer holds no client token"
  printf 'X-Vault-Token: %s\n' "$token" >"$W/header"
}

# user_exists: 0 when the identity exists, 1 when SeaweedFS answers it is not found.
user_exists() {
  if wsh "$W/user" s3.user.show -name "$USER_NAME"; then
    return 0
  fi
  grep -q NotFound "$W/err" || fail "show user $USER_NAME: $(oneline "$W/err")"
  return 1
}

# may_retain: 0 when the identity user_exists has read may set the retention of the objects of $retain_on.
may_retain() { grep -q -F "\"PutObjectRetention:$retain_on\"" "$W/user"; }

# place: a bucket takes its place on the volume servers at its first write, not when it is made, so a store with
# no place left accepts the bucket and answers each write with 500. The run writes one small object and deletes it.
place() {
  probe=http://$SEAWEEDFS_FILER/buckets/$BUCKET/.place
  printf 'bp-object-bucket takes the place of this bucket\n' >"$W/probe"
  code=$(curl -sS -o "$W/placed" -w '%{http_code}' --max-time 60 -X PUT --data-binary "@$W/probe" "$probe" 2>"$W/curl") || :
  case $code in
  200 | 201) ;;
  *)
    if grep -q -F 'no free volumes left' "$W/placed"; then
      fail "bucket $BUCKET cannot be written: the object store has no place for volumes left (SEAWEEDFS_VOLUMES_PER_SERVER): $(oneline "$W/placed")"
    fi
    fail "bucket $BUCKET cannot be written: HTTP $code $(oneline "$W/placed") $(oneline "$W/curl")" ;;
  esac
  code=$(curl -sS -o "$W/placed" -w '%{http_code}' --max-time 20 -X DELETE "$probe" 2>"$W/curl") || :
  case $code in
  200 | 202 | 204 | 404) ;;
  *) fail "delete the trial object of bucket $BUCKET: HTTP $code $(oneline "$W/placed") $(oneline "$W/curl")" ;;
  esac
}

# bucket_exists: 0 when SeaweedFS lists the bucket, 1 when it does not.
bucket_exists() {
  wsh "$W/buckets" s3.bucket.list || fail "list buckets: $(oneline "$W/err")"
  grep -q -F -e "$(printf '  %s\t' "$BUCKET")" "$W/buckets"
}

# lock_enabled: 0 when the bucket has an object lock, 1 when it has none. weed answers with one line that
# names the bucket and one of the two lines below; a read that fails or answers anything else says
# neither, and the run stops.
lock_enabled() {
  wsh "$W/lock" s3.bucket.lock -name "$BUCKET" || fail "object lock of bucket $BUCKET: $(oneline "$W/err")"
  case $(grep -E '^(Bucket|Object Lock):' "$W/lock") in
  "Bucket: $BUCKET
Object Lock: Enabled") return 0 ;;
  "Bucket: $BUCKET
Object Lock: Disabled") return 1 ;;
  esac
  fail "object lock of bucket $BUCKET: the answer says neither enabled nor disabled: $(oneline "$W/lock")"
}

# read_rule: the filer's rule of /buckets/$BUCKET/ in $W/rule, empty for none. fs.configure prints the
# rules as indented JSON, each rule one object of plain values.
read_rule() {
  wsh "$W/conf" fs.configure || fail "read the storage rules: $(oneline "$W/err")"
  tr -d ' \t\r\n' <"$W/conf" | tr '}' '\n' | grep -F "\"locationPrefix\":\"/buckets/$BUCKET/\"," >"$W/rule" || :
}

META_PATH=mounted/metadata/${BINDING_PATH#mounted/data/}
login

if [ "$MODE" = remove ]; then
  if [ -n "$OWN_PREFIX" ] && [ "${DELETE_BUCKET:-false}" = true ]; then
    fail "bucket $BUCKET holds other consumers' objects beside $OWN_PREFIX: it is never deleted here"
  fi
  if user_exists; then
    wsh /dev/null s3.configure -user="$USER_NAME" -delete -apply || fail "delete user $USER_NAME: $(oneline "$W/err")"
    key=deleted
  else
    key=absent
  fi
  code=$(bao DELETE "$META_PATH")
  case $code in
  204) binding=deleted ;;
  404) binding=absent ;;
  *) fail "delete binding $BINDING_PATH: HTTP $code $(oneline "$W/curl")" ;;
  esac
  bucket=kept
  if [ "${DELETE_BUCKET:-false}" = true ]; then
    bucket=absent
    if bucket_exists; then
      wsh /dev/null s3.bucket.delete -name "$BUCKET" || fail "delete bucket $BUCKET: $(oneline "$W/err")"
      ! bucket_exists || fail "delete bucket $BUCKET: SeaweedFS still lists it"
      bucket="deleted with its objects"
    fi
    # Another Job's write of the same rule file can bring the rule back (see rule_holds below).
    writes=0
    read_rule
    while [ -s "$W/rule" ]; do
      [ "$writes" -lt 5 ] || fail "storage rule of bucket $BUCKET: still held by the filer after $writes writes"
      wsh /dev/null fs.configure -locationPrefix="/buckets/$BUCKET/" -delete -apply ||
        fail "drop the storage rule of bucket $BUCKET: $(oneline "$W/err")"
      writes=$((writes + 1))
      sleep "${RULE_SETTLE_SECONDS:-5}"
      read_rule
    done
  fi
  say pass "key of $USER_NAME $key, binding $BINDING_PATH $binding, bucket $BUCKET $bucket"
  exit 0
fi
[ "$MODE" = create ] || fail "MODE is $MODE, want create or remove"

if [ "$RETENTION_DAYS" -gt 0 ] && [ "$VERSIONING" = true ]; then
  # SeaweedFS expires objects through a time to live on the bucket's volumes, which would destroy
  # the versions that versioning keeps; its own S3 lifecycle refuses the same combination.
  fail "retentionDays $RETENTION_DAYS with versioning true is not offered by the in-cluster implementation"
fi

case $OBJECT_LOCK in
true) [ "$VERSIONING" = true ] || fail "objectLock true needs versioning true: a lock holds one version of an object" ;;
false) ;;
*) fail "objectLock $OBJECT_LOCK is not true or false" ;;
esac

# The keys of a locked bucket may set the retention of the objects they write: the bucket's own key on
# the bucket, a second key only on the keys under its prefix.
locked=$OBJECT_LOCK
retain_on=$BUCKET
if [ -n "$OWN_PREFIX" ]; then
  # bp-seaweedfs makes this bucket in every region: until it has, this run fails and is started again.
  bucket_exists || fail "bucket $BUCKET is not made yet: bp-seaweedfs makes it"
  bucket="kept, opened under $OWN_PREFIX"
elif [ -n "$WRITE_PREFIX" ]; then
  # A second key of a bucket that its own Context makes, in a Job of the same release: until then
  # this run fails, and the kubelet starts it again.
  bucket_exists || fail "bucket $BUCKET is not made yet: the Context that owns it makes it"
  bucket="read, written under $WRITE_PREFIX"
  retain_on="$BUCKET/$WRITE_PREFIX*"
  if lock_enabled; then locked=true; fi
else
  if bucket_exists; then
    bucket=kept
  else
    # -withLock makes the bucket with its lock and versioning in one write, so a run that stops here
    # leaves no bucket without the lock.
    lock=
    [ "$OBJECT_LOCK" = true ] && lock=-withLock
    wsh /dev/null s3.bucket.create -name "$BUCKET" ${lock:+"$lock"} || fail "create bucket $BUCKET: $(oneline "$W/err")"
    bucket=made
    if [ "$OBJECT_LOCK" = true ]; then
      wsh /dev/null s3.bucket.lock -name "$BUCKET" -enable || fail "lock bucket $BUCKET: $(oneline "$W/err")"
    fi
  fi
  if [ "$OBJECT_LOCK" = true ]; then
    # weed would lock a kept bucket in place, but the objects written before stay without a lock while
    # the bucket reads as locked: the run stops instead.
    lock_enabled ||
      fail "bucket $BUCKET exists without object lock: the objects in it are not locked, it must be deleted and made again"
  fi

  # One volume per growth: a new bucket otherwise takes 7 of the kit's 30 volume slots at its first
  # write, and the sixth bucket cannot be written (spike SVC-250, item 7). The bucket's collection is
  # its name: weed 4.59 refuses -collection on a /buckets/ prefix.
  # fs.configure reads the whole of /etc/seaweedfs/filer.conf, changes it and writes it back with no
  # lock, so the Job of another Context running at the same time can write over this rule and neither
  # sees an error. The rule is read back after a pause and written again until the filer holds it.
  ttl=
  [ "$RETENTION_DAYS" -gt 0 ] && ttl=${RETENTION_DAYS}d
  rule_holds() {  # the filer's rule of /buckets/$BUCKET/ has one volume per growth and time to live $ttl
    read_rule
    grep -q -F "\"ttl\":\"$ttl\"," "$W/rule" && grep -q -F '"volumeGrowthCount":1,' "$W/rule"
  }
  writes=0
  until rule_holds; do
    [ "$writes" -lt 5 ] || fail "storage rule of bucket $BUCKET: not held by the filer after $writes writes"
    if [ -s "$W/rule" ] && [ -z "$ttl" ]; then
      # fs.configure keeps a time to live it is not given: the rule is dropped, then written.
      wsh /dev/null fs.configure -locationPrefix="/buckets/$BUCKET/" -delete -apply ||
        fail "drop the storage rule of bucket $BUCKET: $(oneline "$W/err")"
    fi
    wsh /dev/null fs.configure -locationPrefix="/buckets/$BUCKET/" -volumeGrowthCount=1 ${ttl:+"-ttl=$ttl"} -apply ||
      fail "storage rule of bucket $BUCKET: $(oneline "$W/err")"
    writes=$((writes + 1))
    sleep "${RULE_SETTLE_SECONDS:-5}"
  done

  wsh "$W/versioning" s3.bucket.versioning -name "$BUCKET" || fail "versioning of bucket $BUCKET: $(oneline "$W/err")"
  if [ "$VERSIONING" = true ] && ! grep -q '^Versioning: Enabled' "$W/versioning"; then
    wsh /dev/null s3.bucket.versioning -name "$BUCKET" -enable || fail "enable versioning of bucket $BUCKET: $(oneline "$W/err")"
  elif [ "$VERSIONING" != true ] && grep -q '^Versioning: Enabled' "$W/versioning"; then
    wsh /dev/null s3.bucket.versioning -name "$BUCKET" -suspend || fail "suspend versioning of bucket $BUCKET: $(oneline "$W/err")"
  fi
  place
fi

has_user=no
user_exists && has_user=yes
code=$(bao GET "$META_PATH")
case $code in
200) has_binding=yes ;;
404) has_binding=no ;;
*) fail "read the metadata of binding $BINDING_PATH: HTTP $code $(oneline "$W/curl")" ;;
esac

if [ "$has_user" = yes ] && [ "$has_binding" = yes ]; then
  key=kept
  # A key made before the action was given gets it now. Without a key argument s3.configure adds the
  # action to the identity and leaves its access key and secret.
  if [ "$locked" = true ] && ! may_retain; then
    wsh /dev/null s3.configure -user="$USER_NAME" -buckets="$retain_on" -actions=PutObjectRetention -apply ||
      fail "give user $USER_NAME the action PutObjectRetention: $(oneline "$W/err")"
    if ! user_exists || ! may_retain; then fail "user $USER_NAME does not hold the action PutObjectRetention after it was given"; fi
    key="kept and given PutObjectRetention"
  fi
elif [ "$has_binding" = yes ]; then
  fail "binding $BINDING_PATH exists but user $USER_NAME does not: a binding is never written over, a new key needs a new binding path"
else
  if [ "$has_user" = yes ]; then
    wsh /dev/null s3.configure -user="$USER_NAME" -delete -apply || fail "delete user $USER_NAME: $(oneline "$W/err")"
  fi
  ak=$(tr -dc 'A-Z0-9' </dev/urandom | head -c 20)
  sk=$(tr -dc 'A-Za-z0-9' </dev/urandom | head -c 40)
  actions=Read,Write,List,Tagging
  [ "$OBJECT_LOCK" = false ] || actions=$actions,PutObjectRetention
  [ -z "$WRITE_PREFIX" ] || actions=Read,List
  # weed keeps an action as <action>:<bucket>[/<pattern of keys>].
  on=$BUCKET
  # An uploader that names an access list with each write (x-amz-acl) is refused without WriteAcp. The image of a
  # website did so before its media had a key of their own; the action goes when no supported image does.
  [ -z "$OWN_PREFIX" ] || { on="$BUCKET/$OWN_PREFIX*"; actions=$actions,WriteAcp; }
  wsh /dev/null s3.configure -user="$USER_NAME" -buckets="$on" -actions="$actions" \
    -access_key="$ak" -secret_key="$sk" -apply || fail "make the key of user $USER_NAME: $(oneline "$W/err")"
  if [ -n "$WRITE_PREFIX" ]; then
    # weed adds the action to the ones the user has. A run that stops between the two calls leaves no binding, so the next one makes the user again.
    actions=Write
    [ "$locked" = false ] || actions=$actions,PutObjectRetention
    wsh /dev/null s3.configure -user="$USER_NAME" -buckets="$BUCKET/$WRITE_PREFIX*" -actions="$actions" -apply ||
      fail "let user $USER_NAME write under $WRITE_PREFIX: $(oneline "$W/err")"
  fi
  printf '{"data":{"type":"s3","provider":%s,"endpoint":%s,"region":%s,"bucket":"%s","path-style":"true","access-key-id":"%s","secret-access-key":"%s","ca.crt":%s},"options":{"cas":0}}' \
    "$PROVIDER_JSON" "$ENDPOINT_JSON" "$REGION_JSON" "$BUCKET" "$ak" "$sk" "$CA_JSON" >"$W/binding.json"
  code=$(bao POST "$BINDING_PATH" "$W/binding.json")
  rm -f "$W/binding.json"
  case $code in
  200 | 204) key=made ;;
  400) fail "write binding $BINDING_PATH: refused, the path already holds a binding (cas 0), nothing is written over" ;;
  *) fail "write binding $BINDING_PATH: HTTP $code $(oneline "$W/curl")" ;;
  esac
fi
say pass "bucket $BUCKET $bucket, key of $USER_NAME $key, binding $BINDING_PATH"
