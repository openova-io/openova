#!/usr/bin/env bash
# bp-seaweedfs chart test: bash platform/seaweedfs/chart/tests/retention-action.sh [chart dir]
#
# T  The master reports no usage statistics: its command line carries -telemetry=false.
# H  The Job that gives a key the action PutObjectRetention runs before an upgrade changes a component:
#    a pre-upgrade hook, in the image of the chart, against the master and the filer of the release.
# S  The rendered script against a stub of weed that keeps the store in files: which keys get the
#    action, that their key stays, and how the run ends when the store does not answer or refuses.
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

helm template seaweedfs "$CHART_DIR" -n seaweedfs >"$TMP/all.yaml"
q() { yq ea -r "$1" "$TMP/all.yaml"; }
MASTER='select(.kind == "StatefulSet" and .metadata.name == "seaweedfs-master") | .spec.template.spec.containers[]'
q "$MASTER | .command[]" >"$TMP/master"
check "T1 the master's command line carries -telemetry=false, once" test "$(grep -o -e '-telemetry[^ ]*' "$TMP/master")" = "-telemetry=false"

JOB='select(.kind == "Job" and .metadata.name == "seaweedfs-retention-action")'
check "H1 a pre-upgrade hook, removed after it succeeded" \
  test "$(q "$JOB | .metadata.annotations.\"helm.sh/hook\" + \" \" + .metadata.annotations.\"helm.sh/hook-delete-policy\"")" = "pre-upgrade before-hook-creation,hook-succeeded"
check "H2 the image is the one of the S3 gateway" \
  test "$(q "$JOB | .spec.template.spec.containers[0].image")" = "$(q 'select(.kind == "Deployment" and .metadata.name == "seaweedfs-s3") | .spec.template.spec.containers[0].image')"
check "H3 it dials the master and the filer Service of the release" \
  test "$(q "$JOB | .spec.template.spec.containers[0].env[] | select(.name == \"WEED_CLUSTER_SW_*\") | .value" | tr '\n' ' ')" = "seaweedfs-master.seaweedfs:9333 seaweedfs-filer-client.seaweedfs:8888 "
q "$JOB | .spec.template.spec.containers[0].args[0]" >"$TMP/script.sh"
check "H4 it runs files/retention-action.sh as it is in the chart" test "$(cat "$TMP/script.sh")" = "$(cat "$CHART_DIR/files/retention-action.sh")"
helm template seaweedfs "$CHART_DIR" -n seaweedfs --set seaweedfs.s3.enabled=false >"$TMP/nos3.yaml"
check "H5 without an S3 gateway there is no such Job" fails grep -q retention-action "$TMP/nos3.yaml"

mkdir -p "$TMP/bin"
cat >"$TMP/bin/weed" <<'EOF'
#!/usr/bin/env bash
# Stub of weed shell: one command on stdin. $STATE/buckets/<name> holds "locked" or nothing,
# $STATE/users/<name> two lines: the key and the actions. With OLD=1 a failed command exits 0, as 4.22.
bad() { echo "$1" >&2; [ -n "${OLD:-}" ] && exit 0; exit 1; }
[ -e "$STATE/no-filer" ] && bad "error: read buckets: get filer configuration: rpc error: code = Unavailable"
read -r cmd rest
echo "$cmd $rest" >>"$STATE/log"
flag() { sed -n "s/.* -$1[= ]\([^ ]*\).*/\1/p" <<<" $rest"; }
[ -e "$STATE/refuse-$cmd" ] && bad "error: stub refuses $cmd"
case $cmd in
s3.bucket.list) for b in "$STATE"/buckets/*; do [ -e "$b" ] && printf '  %s\tsize:0\tlogical:0\tchunk:0\n' "$(basename "$b")"; done ;;
s3.bucket.lock)
  b=$(flag name)
  if grep -q locked "$STATE/buckets/$b"; then echo "Object Lock: Enabled"
  else printf 'Object Lock: Disabled\n\nTo enable Object Lock, run:\n  s3.bucket.lock -name %s -enable\n' "$b"; fi ;;
s3.user.show)
  u=$(flag name)
  [ -e "$STATE/users/$u" ] || bad "error: rpc error: code = NotFound desc = user $u not found"
  printf '{"name":"%s","actions":["%s"]}\n' "$u" "$(tail -n 1 "$STATE/users/$u" | sed 's/,/","/g')" ;;
s3.configure)
  u=$(flag user)
  [ -e "$STATE/drop-writes" ] || printf '%s\n%s,%s:%s\n' "$(head -n 1 "$STATE/users/$u")" "$(tail -n 1 "$STATE/users/$u")" "$(flag actions)" "$(flag buckets)" >"$STATE/new"
  [ -e "$STATE/drop-writes" ] || mv "$STATE/new" "$STATE/users/$u"
  echo "{\"secretKey\":\"SECRET-$u\"}" ;;
*) bad "unknown command: $cmd" ;;
esac
exit 0
EOF
printf '#!/bin/sh\nexit 0\n' >"$TMP/bin/sleep"
chmod +x "$TMP/bin/weed" "$TMP/bin/sleep"
STATE=$TMP/state
fresh() {
  rm -rf "$STATE"
  mkdir -p "$STATE/buckets" "$STATE/users"
  : >"$STATE/log"
  echo locked >"$STATE/buckets/rec-1"
  echo locked >"$STATE/buckets/noone-1"
  : >"$STATE/buckets/plain-1"
  printf 'KEYREC\nRead:rec-1,Write:rec-1,List:rec-1,Tagging:rec-1\n' >"$STATE/users/rec-1"
  printf 'KEYPLAIN\nRead:plain-1,Write:plain-1\n' >"$STATE/users/plain-1"
}
runs() { # runs <out> [VAR=value...]
  local o=$1
  shift
  env STATE="$STATE" PATH="$TMP/bin:$PATH" WORK_DIR="$TMP" ANSWER_SECONDS=0 "$@" sh "$TMP/script.sh" >"$o" 2>&1
}
GRANT="s3.configure -user=rec-1 -buckets=rec-1 -actions=PutObjectRetention -apply"
for old in "" 1; do
  v=${old:+4.22}
  v=${v:-4.59}
  fresh
  check "S1 exit codes of $v: the run ends well" runs "$TMP/s1" OLD="$old"
  check "S1 it says what it gave" test "$(tail -n 1 "$TMP/s1")" = "RETENTION-ACTION pass action PutObjectRetention given to 1 key(s), held already by 0"
  check "S1 the key of the locked bucket has the action and keeps its key and its other actions" \
    test "$(cat "$STATE/users/rec-1")" = "$(printf 'KEYREC\nRead:rec-1,Write:rec-1,List:rec-1,Tagging:rec-1,PutObjectRetention:rec-1')"
  check "S1 the only write is that one: no key argument, no other bucket" test "$(grep s3.configure "$STATE/log")" = "$GRANT"
  check "S1 no secret is printed" fails grep -q SECRET "$TMP/s1"
  check "S2 a second run ends well and writes nothing" runs "$TMP/s2" OLD="$old"
  check "S2 and says so" test "$(tail -n 1 "$TMP/s2") $(grep -c s3.configure "$STATE/log")" = "RETENTION-ACTION pass action PutObjectRetention given to 0 key(s), held already by 1 1"
  for c in s3.bucket.lock s3.user.show s3.configure; do
    fresh
    touch "$STATE/refuse-$c"
    check "S3 a store that refuses $c: the run fails" fails runs "$TMP/s3" OLD="$old"
    check "S3 its last line names the refusal" grep -q "^RETENTION-ACTION fail .*stub refuses $c" "$TMP/s3"
  done
  fresh
  touch "$STATE/no-filer"
  check "S4 a store that does not answer: the run ends well" runs "$TMP/s4" OLD="$old"
  check "S4 and says that no key was changed" grep -q '^RETENTION-ACTION pass the store does not answer, no key was changed: ' "$TMP/s4"
done
fresh
touch "$STATE/drop-writes"
check "S5 an action that is not there after it was given: the run fails" fails runs "$TMP/s5"
fresh
rm -f "$STATE"/buckets/* "$STATE"/users/*
check "S6 a store with no bucket: the run ends well" runs "$TMP/s6"

[ "$FAILED" = 0 ] || { echo "bp-seaweedfs retention action test: FAIL"; exit 1; }
echo "bp-seaweedfs retention action test: PASS"
