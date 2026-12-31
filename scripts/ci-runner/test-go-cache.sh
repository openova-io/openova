#!/bin/sh
# test-go-cache.sh: Go's caches of a check machine (go-cache.sh). It runs the real run-workflow.sh, queue.sh,
# go-cache.sh and free-disk.sh, with the machine's folders (/var/lib/ci, /etc/ownci) moved into a scratch
# folder, and stand-ins for docker and act. The stand-in for act keeps the arguments it got and runs
# "go test" on a small module with the variables and the folders a job would see.
#   (a) a pull request's workflow in a job container: the two mounts and the three variables;
#   (b) a second one of an unchanged tree compiles nothing and still RUNS its test;
#   (c) a pull request's workflow on the machine itself: the variables with the machine's folders;
#   (d) a push, a dispatch, a push on the machine, and a run on main: nothing of it;
#   (e) OWNCI_GO_CACHE=0: nothing of it, and the run says so;
#   (f) two workflows at the same time on an empty cache;
#   (g) emptied while a workflow runs: that one keeps its folder, the next starts empty, and the old
#       folder goes when nobody uses it;
#   (h) the limits: size and age of the build cache, size of the module cache, age of a generation;
#       a file in use stays; free-disk.sh applies them, and empties the cache on a full disk;
#   (i) OWNCI_JOB_CPUS, the bound on the processors of a job container: unset or 0 changes nothing of act's
#       command line; set, a pull request's job container has it, and no push, run on main or job on the
#       machine; a number docker would refuse is left out, and the run says so.
# Needs git, jq, yq, flock, Go and a POSIX shell; reaches no network.
# Usage: OWNCI_BIN=<ownci> sh scripts/ci-runner/test-go-cache.sh
set -u
here="$(cd "$(dirname "$0")" && pwd)"
: "${OWNCI_BIN:?an ownci built from scripts/ci-runner/ownci}"
unset GOFLAGS GOCACHE GOMODCACHE OWNCI_EVENT OWNCI_TURN OWNCI_GO_CACHE OWNCI_GO_CACHE_DIR OWNCI_GO_CACHE_DAYS \
  OWNCI_GO_CACHE_BUILD_MB OWNCI_GO_CACHE_MOD_MB OWNCI_MACHINE_ENV OWNCI_MIN_DISK_GB OWNCI_DISK_REQUEUE \
  OWNCI_JOB_CPUS GOMAXPROCS
t="$(mktemp -d)"
TEST_DIR="$t"
export TEST_DIR OWNCI_BIN
rc=0
fail() { echo "FAIL: $*"; rc=1; }
want() { [ "$2" = "$3" ] || fail "$1: want [$2], got [$3]"; }
has() { grep -q -F -e "$3" "$2" || { fail "$1: no [$3] in:"; sed 's/^/    | /' "$2"; }; }
hasnt() { ! grep -q -F -e "$3" "$2" || { fail "$1: [$3] is in:"; sed 's/^/    | /' "$2"; }; }

# The machine.
ci="$t/ci"
run="$ci/7/abc/run-1"
mkdir -p "$t/runner" "$t/bin" "$t/etc" "$ci"
for f in run-workflow.sh queue.sh go-cache.sh free-disk.sh; do
  [ ! -f "$here/$f" ] || sed -e "s#/var/lib/ci#$ci#g" -e "s#/etc/ownci#$t/etc#g" "$here/$f" > "$t/runner/$f"
done
cp "$here/versions.env" "$t/runner/"
for f in heavy-workflows.txt step-drop.txt job-drop-push.txt uses-map.txt job-secrets.txt push-secrets.txt push-vars.txt push-run.txt; do
  echo "# none" > "$t/runner/$f"
done
echo "bind.yaml one bind" > "$t/runner/host-jobs.txt"
settings() {
  printf 'OWNCI_MIN_FREE_GB=0\nOWNCI_MAX_LIGHT=50\nOWNCI_MAX_LOAD=100000\nOWNCI_LIGHT_GAP=0\n' > "$t/etc/machine.env"
  [ -z "${1:-}" ] || printf '%s\n' "$@" >> "$t/etc/machine.env"
}
settings
echo key > "$t/etc/release-cosign.pub"
printf '#!/bin/sh\nexit 0\n' > "$t/bin/docker"
# The free disk (GB) the machine reports.
cat > "$t/bin/df" << 'EOF'
#!/bin/sh
echo "Size Used Avail"
cat "$TEST_DIR/free"
EOF
echo 500 > "$t/free"
# ownci as it is, but for the watch over act and the old logins.
cat > "$t/bin/ownci" << 'EOF'
#!/bin/sh
case "$1" in
  flight) exit 0 ;;
  watch)
    while [ "$1" != -- ]; do shift; done
    shift
    exec "$@"
    ;;
esac
exec "$OWNCI_BIN" "$@"
EOF
# act: <run dir>/act.args, then the job: go test, -x, with the folders the job sees.
cat > "$t/bin/act" << 'EOF'
#!/bin/sh
printf '%s\n' "$@" > act.args
[ ! -f "$TEST_DIR/hold" ] || { : > "$TEST_DIR/held"; while [ -f "$TEST_DIR/hold" ]; do sleep 0.2; done; }
[ -f "$TEST_DIR/play" ] || exit 0
opts=""
while [ $# -gt 0 ]; do
  case "$1" in
    --env) case "$2" in GOCACHE=* | GOMODCACHE=* | GOFLAGS=*) export "$2" ;; esac; shift ;;
    --container-options) opts="$2"; shift ;;
  esac
  shift
done
[ -n "${GOCACHE:-}" ] || exit 9
# In a job container the two folders are the mounts.
set -- $opts
while [ $# -gt 0 ]; do
  [ "$1" != -v ] || case "$2" in
    *:"$GOCACHE") GOCACHE="${2%%:*}" ;;
    *:"$GOMODCACHE") GOMODCACHE="${2%%:*}" ;;
  esac
  shift
done
cd "$TEST_DIR/module" || exit 9
GOTOOLCHAIN=local GOPROXY=off GOWORK=off go test -x . > "$OLDPWD/go.log" 2>&1
EOF
chmod +x "$t/bin/"*
PATH="$t/bin:$PATH"
export PATH
mkdir -p "$t/module"
printf 'module example.invalid/m\n\ngo 1.21\n' > "$t/module/go.mod"
printf 'package m\n\nimport (\n\t"os"\n\t"testing"\n)\n\nfunc TestRuns(t *testing.T) {\n\tf, err := os.OpenFile(%s, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)\n\tif err != nil {\n\t\tt.Fatal(err)\n\t}\n\tdefer f.Close()\n\tif _, err := f.WriteString("ran\\n"); err != nil {\n\t\tt.Fatal(err)\n\t}\n}\n' "\"$t/ran\"" > "$t/module/m_test.go"

# head_of <run dir> <pull request>: a run folder as run-pr.sh, run-push.sh and run-main.sh make it.
head_of() {
  mkdir -p "$1/src/.github/workflows" "$1/src/keys"
  for w in light bind; do
    printf 'name: %s\non: [push, pull_request]\njobs:\n  one:\n    runs-on: ubuntu-latest\n    steps:\n      - run: go test ./...\n' "$w" > "$1/src/.github/workflows/$w.yaml"
  done
  git init -q -b main "$1/src"
  printf 'PR=%s\nHEAD_SHA=0123456789012345678901234567890123456789\nREPO=test/test\nPR_AUTHOR=test\n' "$2" > "$1/head.env"
  echo '{}' > "$1/event.json"
  : > "$1/selection.tsv"
}
# play <run dir> <workflow> [event]: one workflow; its output in <run dir>/log, its exit in got.
play() {
  got=0
  rm -f "$1/act.args" "$1/go.log"
  OWNCI_EVENT="${3:-pull_request}" sh "$t/runner/run-workflow.sh" "$1" "$2" light 0 > "$1/log" 2>&1 || got=$?
}
gc() { sh "$t/runner/go-cache.sh" "$@" > "$t/gc.log" 2>&1 || fail "go-cache.sh $*: exit $?: $(cat "$t/gc.log")"; }
current() { readlink -f "$ci/gocache/current"; }
# old <age in hours> <MB> <file>: a file last used that long ago.
old() { mkdir -p "$(dirname "$3")" && head -c "$2"M /dev/zero > "$3" && touch -d "$1 hours ago" "$3"; }

: > "$t/play"
head_of "$run" 7

# (a) and (b)
play "$run" light.yaml
want "(a) exit" 0 "$got"
gen="$(current)"
opts="$(grep -A1 -x -e --container-options "$run/act.args" | tail -n 1)"
want "(a) mounts" "-v $gen/build:$ci/gocache/build -v $gen/mod:$ci/gocache/mod" "$(echo "$opts" | sed 's/^--label [^ ]* //')"
has "(a)" "$run/act.args" "GOCACHE=$ci/gocache/build"
has "(a)" "$run/act.args" "GOMODCACHE=$ci/gocache/mod"
has "(a)" "$run/act.args" "GOFLAGS=-count=1"
has "(a) the record" "$run/log" "light.yaml uses Go's caches of $(hostname)"
has "(a) the first run compiles" "$run/go.log" "/compile -o"
want "(a) the test ran" 1 "$(wc -l < "$t/ran" | tr -d ' ')"
play "$run" light.yaml
want "(b) exit" 0 "$got"
hasnt "(b) the second run compiles nothing" "$run/go.log" "/compile -o"
hasnt "(b) no stored result" "$run/go.log" "(cached)"
want "(b) the test ran again" 2 "$(wc -l < "$t/ran" | tr -d ' ')"

# (c)
play "$run" bind.yaml
want "(c) exit" 0 "$got"
hasnt "(c) no mount" "$run/act.args" "-v $gen"
has "(c)" "$run/act.args" "GOCACHE=$gen/build"
has "(c)" "$run/act.args" "GOMODCACHE=$gen/mod"
has "(c)" "$run/act.args" "GOFLAGS=-count=1"
want "(c) the test ran" 3 "$(wc -l < "$t/ran" | tr -d ' ')"

# (d) and (e)
rm "$t/play"
# nothing <case> <run dir> <workflow> <event>
nothing() {
  play "$2" "$3" "$4"
  want "$1 exit" 0 "$got"
  [ -s "$2/act.args" ] || fail "$1: act did not start"
  for w in gocache GOCACHE GOMODCACHE GOFLAGS; do hasnt "$1" "$2/act.args" "$w"; done
  hasnt "$1" "$2/log" "uses Go's caches"
}
nothing "(d) push" "$run" light.yaml push
nothing "(d) push on the machine" "$run" bind.yaml push
nothing "(d) dispatch" "$run" light.yaml workflow_dispatch
head_of "$ci/main/abc/run-1" 0
nothing "(d) run on main" "$ci/main/abc/run-1" light.yaml pull_request
settings OWNCI_GO_CACHE=0
nothing "(e) switch" "$run" light.yaml pull_request
has "(e) switch" "$run/log" "no Go cache: OWNCI_GO_CACHE=0"
settings

# (f)
gc empty
: > "$t/play"
[ "$(current)" != "$gen" ] || fail "(f) empty made no new generation"
[ ! -e "$gen" ] || fail "(f) the old generation is left"
gen="$(current)"
head_of "$ci/8/abc/run-1" 8
(play "$ci/8/abc/run-1" light.yaml; echo "$got" > "$t/got8") &
play "$run" light.yaml
wait
want "(f) exits" "0 0" "$got $(cat "$t/got8")"
has "(f)" "$run/log" "($gen)"
has "(f)" "$ci/8/abc/run-1/log" "($gen)"
want "(f) both tests ran" 5 "$(wc -l < "$t/ran" | tr -d ' ')"
rm "$t/play"

# (g)
rm -f "$t/held"
: > "$t/hold"
(play "$run" light.yaml; echo "$got" > "$t/got7") &
n=0
while [ ! -f "$t/held" ] && [ "$n" -lt 150 ]; do sleep 0.2; n=$((n + 1)); done
gc empty
new="$(current)"
[ "$new" != "$gen" ] || fail "(g) empty made no new generation"
[ -n "$(ls "$gen/build" 2> /dev/null)" ] || fail "(g) the folder of a workflow that runs was deleted"
gc trim now
[ -d "$gen/build" ] || fail "(g) trim deleted the folder of a workflow that runs"
rm "$t/hold"
wait
want "(g) exit" 0 "$(cat "$t/got7")"
gc trim now
[ ! -e "$gen" ] || fail "(g) the old generation is left when nobody uses it"

# (h) 3 MB is allowed: the longest unused go first, down to the limit.
gen="$new"
old 40 1 "$gen/build/aa/a-d"
old 30 1 "$gen/build/bb/b-d"
old 20 1 "$gen/build/cc/c-d"
old 10 1 "$gen/build/dd/d-d"
settings OWNCI_GO_CACHE_BUILD_MB=3
gc trim
[ -e "$gen/build/aa/a-d" ] || fail "(h) trimmed twice within an hour"
sh "$t/runner/free-disk.sh" > "$t/free.log" 2>&1 || fail "(h) free-disk.sh: exit $?"
[ ! -e "$gen/build/aa/a-d" ] || fail "(h) free-disk.sh left the build cache over its limit"
[ -e "$gen/build/bb/b-d" ] || fail "(h) more than the limit asks was deleted"
settings OWNCI_GO_CACHE_BUILD_MB=0
old 1 1 "$gen/build/ee/e-d"
gc trim now
[ ! -e "$gen/build/dd/d-d" ] || fail "(h) an entry unused for 10 hours is left over the limit"
[ -e "$gen/build/ee/e-d" ] || fail "(h) an entry used an hour ago was deleted"
settings OWNCI_GO_CACHE_MOD_MB=1
old 1 3 "$gen/mod/m@v1/f"
chmod -R a-w "$gen/mod/m@v1"
gc trim now
[ ! -e "$gen" ] || fail "(h) the module cache over its limit is left"
settings
gen="$(current)"
gc trim now
want "(h) within the limits" "$gen" "$(current)"
aged="$ci/gocache/g.$(($(date +%s) - 15 * 86400)).1"
mv "$gen" "$aged"
ln -sfn "${aged##*/}" "$ci/gocache/current"
gc trim now
[ "$(current)" != "$aged" ] || fail "(h) a generation of 15 days is still current"
gen="$(current)"
echo 5 > "$t/free"
sh "$t/runner/free-disk.sh" > "$t/free.log" 2>&1 || fail "(h) free-disk.sh: exit $?"
[ "$(current)" != "$gen" ] || fail "(h) free-disk.sh left the cache on a full disk"

# (i) The arguments of act, without what is another one in each run: the run's number and the times.
line() { sed -E -e 's/^GITHUB_RUN_ID=.*/GITHUB_RUN_ID=/' "$run/act.args"; }
# unbounded <case> <run dir> <workflow> <event>
unbounded() {
  play "$2" "$3" "$4"
  want "$1 exit" 0 "$got"
  [ -s "$2/act.args" ] || fail "$1: act did not start"
  for w in --cpus GOMAXPROCS VITEST_MAX_WORKERS; do hasnt "$1" "$2/act.args" "$w"; done
  hasnt "$1" "$2/log" "gets at most"
}
# free-disk.sh took the checkouts.
head_of "$run" 7
head_of "$ci/main/abc/run-1" 0
unbounded "(i) unset" "$run" light.yaml pull_request
unset_line="$(line)"
settings OWNCI_JOB_CPUS=0
unbounded "(i) 0" "$run" light.yaml pull_request
want "(i) 0 is as unset" "$unset_line" "$(line)"
settings OWNCI_JOB_CPUS=1
play "$run" light.yaml
want "(i) set, exit" 0 "$got"
has "(i) set" "$run/log" "each job container of light.yaml gets at most 1 processors"
want "(i) set: the flag and the variables, and nothing else" "$unset_line" \
  "$(line | sed -e 's/ --cpus 1$//' | awk '$0 == "--env" {e = 1; next} e {e = 0; if ($0 == "GOMAXPROCS=1" || $0 == "VITEST_MAX_WORKERS=1") next; print "--env"} {print}')"
has "(i) set" "$run/act.args" "GOMAXPROCS=1"
has "(i) set" "$run/act.args" "VITEST_MAX_WORKERS=1"
grep -q -e '^--label .* --cpus 1$' "$run/act.args" || fail "(i) set: no --cpus 1 in the container options"
unbounded "(i) push" "$run" light.yaml push
unbounded "(i) dispatch" "$run" light.yaml workflow_dispatch
unbounded "(i) run on main" "$ci/main/abc/run-1" light.yaml pull_request
unbounded "(i) on the machine" "$run" bind.yaml pull_request
settings OWNCI_JOB_CPUS=100000
unbounded "(i) more than the machine has" "$run" light.yaml pull_request
has "(i) more than the machine has" "$run/log" "no bound on the jobs of light.yaml"
settings OWNCI_JOB_CPUS=1.5
unbounded "(i) no whole number" "$run" light.yaml pull_request
has "(i) no whole number" "$run/log" "is no whole number"

chmod -R u+w "$t"
rm -rf "$t"
if [ "$rc" = 0 ]; then echo "test-go-cache: every case passed"; else echo "test-go-cache: FAILED"; fi
exit "$rc"
