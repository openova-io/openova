#!/bin/sh
# One bucket and one key for each purpose (templates/purpose-keys.yaml, a Job in the SeaweedFS image).
# For each entry <bucket>:<epoch>:<access key id> of PURPOSES it makes, where it is absent, the bucket,
# for a bucket of the platform (kit-*) its storage rule, and the SeaweedFS identity of the bucket's name,
# whose key may read, write, list and tag in that bucket and do nothing else. For a bucket in
# ACL_BUCKETS it may also write access lists there: the store asks for that right when an upload names
# one, also "private". A bucket of an Application may be older than this Job: its storage is left as it
# is. The secret key is the file $KEYS_DIR/<bucket>/secret-key, and $KEYS_DIR/<bucket>/epoch is the
# epoch it was written for.
#
# A run may follow any other run, also one that stopped half way: a bucket that exists is kept with its
# objects, a key that exists keeps its value. The run deletes nothing. It fails, and the kubelet starts
# it again, while a file still holds the value of another epoch. It refuses an identity that holds any
# other right, before it writes that identity.
#
# A command of weed shell that fails prints a line "error: ..." on stderr, and weed 4.59 exits 1. No key value is ever printed. The last line is "PURPOSE-KEYS <pass|fail> <what>".
set -eu
umask 077
W=${WORK_DIR:-/tmp}
say() { echo "PURPOSE-KEYS $1 $2"; }
fail() { say fail "$1"; exit 1; }
oneline() { tr '\n' ' ' <"$1" | cut -c1-300; }

# wsh <out> <command and flags>: one command of weed shell on its stdin, so that no key stands on a
# command line; returns 1 when it printed an error.
wsh() {
  out=$1
  shift
  rc=0
  printf '%s\n' "$*" | timeout 120 weed shell >"$out" 2>"$W/err" || rc=$?
  if grep -q -E '^(error|unknown command):' "$W/err"; then return 1; fi
  [ "$rc" -eq 0 ] || fail "weed shell $1 did not finish: $(oneline "$W/err")"
}

# read_rights: the actions of identity $b in $W/have, one a line, sorted; empty when there is none.
read_rights() {
  : >"$W/have"
  if wsh "$W/user" s3.user.show -name "$b"; then
    tr -d ' \t\r\n' <"$W/user" | sed -n 's/.*"actions":\[\([^]]*\)\].*/\1/p' | tr -d '"' | tr ',' '\n' | sort >"$W/have"
  else
    grep -q NotFound "$W/err" || fail "show identity $b: $(oneline "$W/err")"
  fi
}

# rule_holds: the filer's rule of bucket $b has one volume per growth. fs.configure prints the rules as
# indented JSON, each rule one object of plain values.
rule_holds() {
  wsh "$W/conf" fs.configure || fail "read the storage rules: $(oneline "$W/err")"
  tr -d ' \t\r\n' <"$W/conf" | tr '}' '\n' | grep -F "\"locationPrefix\":\"/buckets/$b/\"," >"$W/rule" || return 1
  grep -q -F '"volumeGrowthCount":1,' "$W/rule"
}

[ -n "${PURPOSES:-}" ] || fail "PURPOSES names no purpose"
for p in $PURPOSES; do
  b=${p%%:*} epoch=${p#*:}
  epoch=${epoch%%:*}
  [ "$(cat "$KEYS_DIR/$b/epoch")" = "$epoch" ] || fail "the key of $b is not yet the one of epoch $epoch: nothing was changed"
  case $(cat "$KEYS_DIR/$b/secret-key") in
  '' | *[!A-Za-z0-9]*) fail "the key of $b is empty or holds a character that is no letter or digit: nothing was changed" ;;
  esac
done

made=0 kept=0
for p in $PURPOSES; do
  b=${p%%:*} id=${p##*:}
  wsh "$W/buckets" s3.bucket.list || fail "list buckets: $(oneline "$W/err")"
  if grep -q -F -e "$(printf '  %s\t' "$b")" "$W/buckets"; then
    kept=$((kept + 1))
  else
    wsh /dev/null s3.bucket.create -name "$b" || fail "create bucket $b: $(oneline "$W/err")"
    made=$((made + 1))
  fi
  # One volume per growth: a new bucket otherwise takes 7 of the 30 volume places at its first write.
  # fs.configure writes the whole rule file back without a lock, so a run of another Job can lose this
  # rule; it is read back here, and the next run writes it again.
  if [ "$b" != "${b#kit-}" ] && ! rule_holds; then
    wsh /dev/null fs.configure -locationPrefix="/buckets/$b/" -volumeGrowthCount=1 -apply ||
      fail "storage rule of bucket $b: $(oneline "$W/err")"
    rule_holds || fail "storage rule of bucket $b: not held by the filer after it was written"
  fi

  rights=List,Read,Tagging,Write
  case " ${ACL_BUCKETS:-} " in *" $b "*) rights=$rights,WriteAcp ;; esac
  echo "$rights" | tr ',' '\n' | sed "s/\$/:$b/" | sort >"$W/want"
  read_rights
  ! grep -v -x -F -f "$W/want" "$W/have" >"$W/more" ||
    fail "identity $b holds rights that are not its own, it was not changed: $(oneline "$W/more")"
  # With the access key id it has, the identity takes the secret key and keeps its rights.
  wsh /dev/null s3.configure -user="$b" -buckets="$b" -actions="$rights" \
    -access_key="$id" -secret_key="$(cat "$KEYS_DIR/$b/secret-key")" -apply || fail "make the key of $b: $(oneline "$W/err")"
  read_rights
  cmp -s "$W/want" "$W/have" || fail "identity $b does not hold exactly its rights after it was written: $(oneline "$W/have")"
done
say pass "$made bucket(s) made, $kept kept; each key opens the one bucket of its name"
