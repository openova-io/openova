#!/bin/sh
# test-poll.sh: what poll.sh does, and in which order, when pull requests get a new head. The real poll.sh, with
# its folders in a scratch folder, on one machine; stand-ins for GitHub (curl, git), systemd and ownci
# write what they are asked to do into one list.
#   1. two pull requests with a new head: first the old runs stop, then the new ones start, then the
#      old heads are marked, in the order of the queue; the next poll marks nothing.
#   2. a poll that is ended while it marks: the next one marks that head, though its unit is long gone.
#   3. the same when the pull request was closed in between.
#   4. a poll that has marked for OWNCI_MARK_SECONDS leaves the other heads to the next one.
#   5. an old head whose install was held, with no unit left, is marked, once.
#   6. a head that is the pull request's present one again is not marked.
#   7. OWNCI_POLL_DRY=1 stops, starts, marks and writes nothing.
#   8. GitHub's budget of the login is spent at the first read: the poll ends 0 with one line that names the
#      reset, and stops, starts and marks nothing; any other 403 is a fault.
#   9. a batch of merges starts its release chain, which cuts the release; a batch that is not built stays on record.
#  10. a second round the queue that merges asked for starts once, with its main and its workflows; one that
#      runs on another main is stopped first; every poll starts that queue.
#  11. a candidate the standing installation may take starts the unit ownci-standing, once; a dry poll does not.
#  12. the next step of the night is asked for once a poll, never in a dry one, and its fault stops no run.
#  13. a head whose run goes on, and one whose installs are held, is looked at for an older green over a check
#      that runs (ownci settle -alive); the end of a wait is asked for only once the run has ended.
# Prints each case; exits 1 on any failure. Takes a few seconds (it needs flock, jq and GNU date).
set -u
here="$(cd "$(dirname "$0")" && pwd)"
LAB="$(mktemp -d)"
trap 'rm -rf "$LAB"' EXIT
export LAB
rc=0
mkdir -p "$LAB/bin" "$LAB/src" "$LAB/tmp" "$LAB/etc"
echo "Authorization: none" > "$LAB/etc/auth.header"
sed -e "s#/var/lib/ci#$LAB/ci#g" -e "s#/etc/ownci/#$LAB/etc/#g" -e "s#/root/.config/ownci/#$LAB/etc/#g" \
  "$here/poll.sh" > "$LAB/src/poll.sh"

# curl: the open pull requests; with $LAB/refused (the head of an answer) that refusal.
cat > "$LAB/bin/curl" << 'EOF'
#!/bin/sh
compare="" fail="" head=/dev/null out="" write=""
while [ $# -gt 0 ]; do
  case "$1" in
    -f*) fail=1 ;;
    -D) head="$2"; shift ;;
    -o) out="$2"; shift ;;
    -w) write="$2"; shift ;;
    -H | --retry | --retry-max-time) shift ;;
    */compare/*) compare=1 ;;
  esac
  shift
done
code=200 body="$LAB/pulls.json"
[ -z "$compare" ] || body="$LAB/compare.json"
printf 'HTTP/2 200 \r\nx-ratelimit-remaining: 4000\r\n\r\n' > "$head"
if [ -e "$LAB/refused" ]; then
  code="$(awk 'NR == 1 {print $2}' "$LAB/refused")" body="$LAB/refused"
  sed 's/$/\r/' "$LAB/refused" > "$head"
  [ -z "$fail" ] || { echo "curl: (22) The requested URL returned error: $code" >&2; exit 22; }
fi
if [ -n "$out" ]; then cat "$body" > "$out"; else cat "$body"; fi
[ -z "$write" ] || printf '%s' "$code"
EOF
# git: the head of main is what $LAB/main holds; without it GitHub names none.
printf '#!/bin/sh\n[ "$1" != ls-remote ] || cat "$LAB/main" 2> /dev/null || true\n' > "$LAB/bin/git"
printf '#!/bin/sh\necho m1\n' > "$LAB/bin/hostname"
printf '#!/bin/sh\necho 100\n' > "$LAB/bin/df"
# systemctl: the active units are the lines of $LAB/units.
cat > "$LAB/bin/systemctl" << 'EOF'
#!/bin/sh
case "$1" in
  list-units) case "$2" in ownci-run-*) sed 's/$/.service loaded active running x/' "$LAB/units" ;; esac ;;
  is-active) grep -q -x -F "$3" "$LAB/units" ;;
  stop)
    echo "stop $2" >> "$LAB/list"
    grep -v -x -F "$2" "$LAB/units" > "$LAB/units.new"
    mv "$LAB/units.new" "$LAB/units"
    ;;
esac
EOF
cat > "$LAB/bin/systemd-run" << 'EOF'
#!/bin/sh
echo "$*" >> "$LAB/started"
for a; do case "$a" in --unit=*) echo "start ${a#--unit=}" >> "$LAB/list"; echo "${a#--unit=}" >> "$LAB/units" ;; esac; done
EOF
# date: with $LAB/clock the seconds are what it holds, and only a mark moves them on.
cat > "$LAB/bin/date" << EOF
#!/bin/sh
if [ "\$*" = +%s ] && [ -e "$LAB/clock" ]; then cat "$LAB/clock"; else exec "$(command -v date)" "\$@"; fi
EOF
# ownci supersede -repo <r> -sha <old> -by <new>; with $LAB/end the poll that asks is ended there.
# ownci standing due: 0 while $LAB/due exists, else 3 (nothing to do).
cat > "$LAB/bin/ownci" << 'EOF'
#!/bin/sh
[ "$1" != merge ] || echo "$*" >> "$LAB/queue"
if [ "$1" = standing ]; then
  [ "$2" = due ] && [ -e "$LAB/due" ] && exit 0
  exit 3
fi
if [ "$1" = night ]; then echo "$*" >> "$LAB/nights"; [ ! -e "$LAB/night-red" ]; exit; fi
if [ "$1" = settle ]; then echo "$*" >> "$LAB/settled"; [ ! -e "$LAB/settle-red" ]; exit; fi
[ "$1" = supersede ] || exit 0
if [ -e "$LAB/end" ]; then
  rm "$LAB/end"
  kill -KILL "$PPID"
  exit 1
fi
[ ! -e "$LAB/clock" ] || echo "$(($(cat "$LAB/clock") + 1))" > "$LAB/clock"
echo "mark $5 by $7" >> "$LAB/list"
EOF
chmod +x "$LAB/bin/"*

verdict() { # <what> <0 = as expected>
  if [ "$2" -eq 0 ]; then echo "ok    $1"; else
    echo "FAIL  $1"
    sed 's/^/        /' "$LAB/list" "$LAB/out"
    rc=1
  fi
}
poll() {
  : > "$LAB/list"
  : > "$LAB/started"
  : > "$LAB/queue"
  env -u OWNCI_REPO -u OWNCI_MAX_ACTIVE PATH="$LAB/bin:$PATH" TMPDIR="$LAB/tmp" "$@" sh "$LAB/src/poll.sh" > "$LAB/out" 2>&1
}
# pulls "<number> <head> <branch>"...: the open pull requests; the lower number is the older one.
pulls() {
  now="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  printf '%s\n' "$@" | jq -R --arg now "$now" 'split(" ") | {number: (.[0] | tonumber), title: "x", draft: false, labels: [],
    created_at: ("2026-01-01T00:00:" + (.[0] | .[-2:]) + "Z"), updated_at: $now,
    head: {sha: .[1], ref: .[2], repo: {full_name: "openova-io/openova"}}}' | jq -s . > "$LAB/pulls.json"
}
# old <pull request> <head>: a head whose run goes on here.
old() {
  mkdir -p "$LAB/ci/$1/$2"
  echo m1 > "$LAB/ci/$1/$2/.machine"
  : > "$LAB/ci/$1/$2/.started"
  echo "ownci-run-$1-$2" >> "$LAB/units"
}
fresh() {
  rm -rf "$LAB/ci" "$LAB/end" "$LAB/clock" "$LAB/refused"
  mkdir -p "$LAB/ci/queue"
  : > "$LAB/units"
}
marked() { [ -f "$LAB/ci/$1/.superseded" ] && [ ! -f "$LAB/ci/$1/.supersede-owed" ]; }
list() { [ "$(tr '\n' ';' < "$LAB/list")" = "$1" ]; }
two() { # 11 is the older one, 12 is a repair and goes first
  fresh
  old 11 aaaaaaaaaaa1
  old 12 aaaaaaaaaaa2
  pulls "11 bbbbbbbbbbb1 wp/X-1" "12 bbbbbbbbbbb2 fix/x"
}

two
poll
list "stop ownci-run-11-aaaaaaaaaaa1;stop ownci-run-12-aaaaaaaaaaa2;start ownci-run-12-bbbbbbbbbbb2;start ownci-run-11-bbbbbbbbbbb1;mark aaaaaaaaaaa2 by bbbbbbbbbbb2;mark aaaaaaaaaaa1 by bbbbbbbbbbb1;"
verdict "1 stops, then starts, then marks in the order of the queue" $?
marked 11/aaaaaaaaaaa1 && marked 12/aaaaaaaaaaa2
verdict "1 both old heads are noted as marked" $?
poll
list ""
verdict "1 the next poll has nothing to do" $?

two
: > "$LAB/end"
poll
[ "$(grep -c '^start' "$LAB/list")" -eq 2 ] && ! grep -q '^mark' "$LAB/list" && [ ! -e "$LAB/ci/12/aaaaaaaaaaa2/.superseded" ]
verdict "2 a poll that is ended at its first mark has started both runs and notes no head as marked" $?
poll
list "mark aaaaaaaaaaa2 by bbbbbbbbbbb2;mark aaaaaaaaaaa1 by bbbbbbbbbbb1;" && marked 11/aaaaaaaaaaa1 && marked 12/aaaaaaaaaaa2
verdict "2 the next poll marks both, without a unit of theirs" $?

two
: > "$LAB/end"
poll
pulls "11 bbbbbbbbbbb1 wp/X-1"
poll
[ "$(grep '^mark' "$LAB/list" | tr '\n' ';')" = "mark aaaaaaaaaaa1 by bbbbbbbbbbb1;mark aaaaaaaaaaa2 by bbbbbbbbbbb2;" ]
verdict "3 the old head of a pull request that was closed in between is marked, after the open ones" $?

two
: > "$LAB/end"
poll
echo '[]' > "$LAB/pulls.json"
poll
[ "$(grep -c '^mark' "$LAB/list")" -eq 2 ]
verdict "3 ... also when no pull request is open any more" $?

two
date +%s > "$LAB/clock"
poll OWNCI_MARK_SECONDS=0
[ "$(grep -c '^mark' "$LAB/list")" -eq 1 ] && marked 12/aaaaaaaaaaa2 && ! marked 11/aaaaaaaaaaa1
verdict "4 a poll whose time to mark is over leaves the other head" $?
poll OWNCI_MARK_SECONDS=0
list "mark aaaaaaaaaaa1 by bbbbbbbbbbb1;"
verdict "4 the next poll marks it" $?

fresh
old 11 aaaaaaaaaaa1
: > "$LAB/units"
echo conformance-local.yaml > "$LAB/ci/11/aaaaaaaaaaa1/.install-held"
pulls "11 bbbbbbbbbbb1 wp/X-1"
poll
list "start ownci-run-11-bbbbbbbbbbb1;mark aaaaaaaaaaa1 by bbbbbbbbbbb1;"
verdict "5 an old head whose install was held is marked after the start" $?
poll
list ""
verdict "5 ... once" $?

two
: > "$LAB/end"
poll
pulls "11 bbbbbbbbbbb1 wp/X-1" "12 aaaaaaaaaaa2 fix/x"
poll
! grep -q '^mark aaaaaaaaaaa2' "$LAB/list" && grep -q '^mark aaaaaaaaaaa1' "$LAB/list"
verdict "6 a head that is the present one again is not marked" $?

two
poll OWNCI_POLL_DRY=1
list "" && [ -z "$(find "$LAB/ci" -name '.supersede*')" ] && [ ! -e "$LAB/ci/11/bbbbbbbbbbb1" ] && [ "$(grep -c 'would start' "$LAB/out")" -eq 2 ]
verdict "7 the dry mode says what it would start and does nothing" $?
: > "$LAB/ci/11/aaaaaaaaaaa1/.supersede-owed"
poll OWNCI_POLL_DRY=1
list "" && [ -e "$LAB/ci/11/aaaaaaaaaaa1/.supersede-owed" ]
verdict "7 ... also not the marks that are owed" $?

# refused <exit code> <lines of output> <text in it> <header>...: a poll whose first read is refused.
refused() {
  want="$1" lines="$2" text="$3"
  shift 3
  two
  printf '%s\n' "$@" "" > "$LAB/refused"
  poll
  got=$?
  [ "$got" -eq "$want" ] && [ "$(wc -l < "$LAB/out")" -eq "$lines" ] && grep -q -F "$text" "$LAB/out" && list "" &&
    [ "$(wc -l < "$LAB/units")" -eq 2 ] && [ -z "$(find "$LAB/ci" -name '.supersede*')" ]
}
at="$(($(date +%s) + 1500))"
clock="$(date -u -d "@$at" +%H:%M:%S) UTC"
refused 0 1 "reset: $clock" "HTTP/2 403 " "x-ratelimit-remaining: 0" "x-ratelimit-reset: $at"
verdict "8 a spent budget (403): the poll ends 0 with one line that names the reset" $?
refused 0 1 "reset: $clock" "HTTP/1.1 429 Too Many Requests" "X-RateLimit-Remaining: 0" "X-RateLimit-Reset: $at"
verdict "8 ... the same with 429" $?
refused 0 1 " UTC; this poll starts nothing" "HTTP/2 403 " "retry-after: 60" "x-ratelimit-remaining: 4100" "x-ratelimit-reset: $at" &&
  ! grep -q -F "$clock" "$LAB/out"
verdict "8 ... and with a retry-after, which then names the time" $?
rm "$LAB/refused"
poll
[ "$(grep -c '^start' "$LAB/list")" -eq 2 ]
verdict "8 the poll after the reset starts both" $?
refused 22 1 "HTTP 403" "HTTP/2 403 " "x-ratelimit-remaining: 4100" "x-ratelimit-reset: $at"
verdict "8 any other 403 stays a fault" $?

# 9: a batch of merges starts its release chain by itself, and that chain cuts the release.
rm "$LAB/refused"
mkdir -p "$LAB/ci/push"
printf '%040d\n' 1 > "$LAB/ci/push/last-main"
printf '%040d\trefs/heads/main\n' 3 > "$LAB/main"
jq -n '{commits: [{sha: ("0" * 39 + "2"), commit: {message: "Merge pull request"}},
  {sha: ("0" * 39 + "3"), commit: {message: "docs(tracker): refresh [skip ci]"}}]}' > "$LAB/compare.json"
poll
grep -F -e "--unit=ownci-push-00000000-auto" "$LAB/started" | grep -F -e "--setenv=OWNCI_PUSH_CUT=1" |
  grep -q -F "run-push.sh $(printf '%040d' 2)"
verdict "9 the chain of a batch is started with the cut of its release" $?
[ "$(cat "$LAB/ci/push/built-to")" = "$(printf '%040d' 1)" ] && [ "$(cat "$LAB/ci/push/last-main")" = "$(printf '%040d' 2)" ]
verdict "9 ... and its batch stays on record as not built, whatever becomes of the chain" $?
printf '%040d\n' 1 > "$LAB/ci/push/last-main"
printf '%040d\n' 9 > "$LAB/ci/push/built-to"
poll
[ "$(cat "$LAB/ci/push/built-to")" = "$(printf '%040d' 9)" ] && [ "$(cat "$LAB/ci/push/last-main")" = "$(printf '%040d' 2)" ]
verdict "9 ... and a gap that an earlier chain left is not forgotten" $?

main=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
# asks <main>: the queue asks for a second round of 11.
asks() { printf '%s\n%s\n%s\n' "$1" "a.yaml tree.yaml" "1 0 1" > "$LAB/ci/11/bbbbbbbbbbb1/.again"; }
round="start ownci-run-11-bbbbbbbbbbb1;"
fresh
old 11 bbbbbbbbbbb1
: > "$LAB/units"
: > "$LAB/ci/11/bbbbbbbbbbb1/.done"
pulls "11 bbbbbbbbbbb1 wp/X-1"
poll
list "" && [ "$(cat "$LAB/queue")" = "merge -start" ]
verdict "10 a poll starts the queue that merges" $?
asks "$main+cccc"
poll OWNCI_POLL_DRY=1
list "" && [ -e "$LAB/ci/11/bbbbbbbbbbb1/.again" ] && [ ! -s "$LAB/queue" ]
verdict "10 the dry mode starts neither the queue nor a second round" $?
poll
list "$round" && grep -q -e "OWNCI_ON=$main+cccc /bin/sh /opt/ownci/src/run-pr.sh 11 a.yaml tree.yaml$" "$LAB/started" &&
  [ ! -e "$LAB/ci/11/bbbbbbbbbbb1/.done" ] && [ -e "$LAB/ci/11/bbbbbbbbbbb1/.again-started" ]
verdict "10 the second round that was asked for starts, on its main, with its workflows" $?
poll
list ""
verdict "10 ... once" $?
asks "$main"
sed -i 's/tree.yaml/tree.yaml;x/' "$LAB/ci/11/bbbbbbbbbbb1/.again"
poll
grep -q -e "run-pr.sh 11 a.yaml tree.yamlx$" "$LAB/started"
verdict "10 a workflow name brings no command with it" $?
list "stop ownci-run-11-bbbbbbbbbbb1;$round" && grep -q -e "OWNCI_ON=$main /bin/sh" "$LAB/started"
verdict "10 the one on another main is stopped, and it starts on the new one" $?
: > "$LAB/units"
poll
list "$round" && grep -q -e "OWNCI_ON= /bin/sh /opt/ownci/src/run-pr.sh 11 *$" "$LAB/started" && [ ! -e "$LAB/ci/11/bbbbbbbbbbb1/.again-started" ]
verdict "10 a second round that was lost: the head gets a whole round" $?

# 11: the standing installation takes a newer candidate, and only then.
: > "$LAB/started"
poll
! grep -q ownci-standing "$LAB/started"
verdict "11 nothing is due: the following of the standing installation is not started" $?
: > "$LAB/due"
poll OWNCI_POLL_DRY=1
! grep -q ownci-standing "$LAB/started"
verdict "11 ... nor by a dry poll" $?
poll
[ "$(grep -c -e "--unit=ownci-standing .* standing follow -ci $LAB/ci -here $LAB/src\$" "$LAB/started")" -eq 1 ]
verdict "11 a candidate is due: one unit takes it" $?
rm "$LAB/due"

# 12: the poll starts the next step of the night, and a night that cannot go on stops no pull request.
two
: > "$LAB/nights"
poll
[ "$(cat "$LAB/nights")" = "night poll -ci $LAB/ci -dir $LAB/ci/night -runner $LAB/src" ]
verdict "12 a poll asks for the next step of the night, once" $?
two
touch "$LAB/night-red"
poll && [ "$(grep -c '^start' "$LAB/list")" -eq 2 ] && grep -q "the night could not go on" "$LAB/out"
verdict "12 ... a night that cannot go on is said, and the runs still start" $?
rm "$LAB/night-red"
two
: > "$LAB/nights"
poll OWNCI_POLL_DRY=1
[ ! -s "$LAB/nights" ]
verdict "12 ... and a dry poll asks nothing" $?

# 13: what the poll asks ownci settle for.
fresh
old 11 aaaaaaaaaaa1
pulls "11 aaaaaaaaaaa1 wp/X-1"
: > "$LAB/settled"
poll
[ ! -s "$LAB/settled" ]
verdict "13 a head without a ledger is not looked at" $?
mkdir -p "$LAB/ci/ledger"
: > "$LAB/ci/ledger/aaaaaaaaaaa1.tsv"
poll OWNCI_POLL_DRY=1
[ ! -s "$LAB/settled" ]
verdict "13 ... nor by a dry poll" $?
alive="settle -repo openova-io/openova -sha aaaaaaaaaaa1 -alive"
poll
[ "$(cat "$LAB/settled")" = "$alive" ]
verdict "13 a run goes on: an older green over a check that runs is looked for, and no wait is ended" $?
: > "$LAB/units"
: > "$LAB/ci/11/aaaaaaaaaaa1/.done"
echo conformance-local.yaml > "$LAB/ci/11/aaaaaaaaaaa1/.install-held"
echo 11 > "$LAB/ci/queue/host.hold"
: > "$LAB/settled"
poll
[ "$(cat "$LAB/settled")" = "$alive" ]
verdict "13 the installs are held: the same" $?
rm "$LAB/ci/queue/host.hold" "$LAB/ci/11/aaaaaaaaaaa1/.install-held"
mkdir -p "$LAB/ci/11/aaaaaaaaaaa1/run-1"
: > "$LAB/ci/11/aaaaaaaaaaa1/run-1/selection-all.tsv"
: > "$LAB/settled"
poll
[ "$(cat "$LAB/settled")" = "settle -repo openova-io/openova -sha aaaaaaaaaaa1 -select $LAB/ci/11/aaaaaaaaaaa1/run-1/selection-all.tsv -limit 12h" ]
verdict "13 the run has ended: a wait that is too old ends" $?
old 12 aaaaaaaaaaa2
: > "$LAB/ci/ledger/aaaaaaaaaaa2.tsv"
pulls "11 aaaaaaaaaaa1 wp/X-1" "12 aaaaaaaaaaa2 wp/X-2"
: > "$LAB/settled"
: > "$LAB/settle-red"
poll && [ "$(grep -c -E -e '-sha aaaaaaaaaaa1 -select|-sha aaaaaaaaaaa2 -alive' "$LAB/settled")" = 2 ]
verdict "13 ... and one that fails for a head keeps no other head from it" $?
rm "$LAB/settle-red"

[ "$rc" -eq 0 ] && echo "test-poll: ok" || echo "test-poll: FAILED"
exit "$rc"
