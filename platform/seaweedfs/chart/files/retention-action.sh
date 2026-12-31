#!/bin/sh
# bp-seaweedfs: run by the pre-upgrade Job of templates/retention-action-hook.yaml in the image of this
# chart (weed shell), against the store as it stands before the upgrade changes a component.
#
# With 4.59 a key of a Context with a retention lock sets the retention of its objects through the
# action PutObjectRetention on the bucket. bp-object-bucket gives each Context a bucket and an identity of the
# same name; for each such bucket with an object lock this script adds the action to that identity. The
# access key and the secret stay, a second run changes nothing, and both versions work with such a key. A
# bucket without a lock and a bucket without an identity of its name are left as they are.
#
# While the store does not answer there is nothing to give: the run ends well after ANSWER_SECONDS, so
# that an upgrade can repair the store, and the Job of bp-object-bucket gives the action afterwards. A
# store that answers and refuses fails the run, and the upgrade with it, before a component changed.
#
# weed shell reads its servers from WEED_CLUSTER_*. A command that fails prints "error: ..."; 4.59 then
# exits 1, earlier versions exit 0. s3.configure prints the whole identity: its output is never shown.
# The last line is "RETENTION-ACTION <pass|fail> <what>".
set -eu
W=${WORK_DIR:-/tmp}
say() { echo "RETENTION-ACTION $1 $2"; }
fail() { say fail "$1"; exit 1; }
oneline() { tr '\n' ' ' <"$1" | cut -c1-200; }

# wsh <out> <command and flags>: one command of weed shell; returns 1 when it failed.
wsh() {
  out=$1
  shift
  printf '%s\n' "$*" | timeout 60 weed shell >"$out" 2>"$W/err" || return 1
  ! grep -q -E '^(error|unknown command):' "$W/err"
}

end=$(($(date +%s) + ${ANSWER_SECONDS:-90}))
until wsh "$W/buckets" s3.bucket.list; do
  if [ "$(date +%s)" -ge "$end" ]; then
    say pass "the store does not answer, no key was changed: $(oneline "$W/err")"
    exit 0
  fi
  sleep 5
done

given=0 held=0
# s3.bucket.list prints two blanks, the name, a tab and the sizes.
for bucket in $(cut -f1 "$W/buckets" | tr -d ' ' | grep -E '^[a-z0-9][a-z0-9.-]*$' || :); do
  wsh "$W/lock" s3.bucket.lock -name "$bucket" || fail "object lock of bucket $bucket: $(oneline "$W/err")"
  grep -q '^Object Lock: Enabled' "$W/lock" || continue
  if ! wsh "$W/user" s3.user.show -name "$bucket"; then
    grep -q NotFound "$W/err" || fail "show user $bucket: $(oneline "$W/err")"
    continue
  fi
  if grep -q -F "\"PutObjectRetention:$bucket\"" "$W/user"; then
    held=$((held + 1))
    continue
  fi
  wsh /dev/null s3.configure -user="$bucket" -buckets="$bucket" -actions=PutObjectRetention -apply ||
    fail "give user $bucket the action PutObjectRetention: $(oneline "$W/err")"
  wsh "$W/user" s3.user.show -name "$bucket" || fail "show user $bucket: $(oneline "$W/err")"
  grep -q -F "\"PutObjectRetention:$bucket\"" "$W/user" || fail "user $bucket does not hold the action PutObjectRetention after it was given"
  given=$((given + 1))
done
say pass "action PutObjectRetention given to $given key(s), held already by $held"
