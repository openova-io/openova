#!/bin/sh
# test-go-cache.sh: the folders of a pull request's run on a check machine: Go's caches (go-cache.sh) and what
# one run may write (job-folder.sh). It runs the real run-workflow.sh, queue.sh, go-cache.sh, job-folder.sh and
# free-disk.sh, with the machine's folders (/var/lib/ci, /etc/ownci) moved into a scratch folder, and stand-ins
# for docker and act. The stand-in for act keeps the arguments it got, writes a mark into every folder its job
# could write, and runs "go test" on a small module with the variables and the folders a job would see.
#   (a) a pull request's workflow in a job container: the two mounts and the three variables;
#   (b) a second one of an unchanged tree compiles nothing and still RUNS its test; one of another pull
#       request compiles;
#   (c) a pull request's workflow on the machine itself: the variables with the machine's folders;
#   (d) a push, a dispatch, a push on the machine, and a run on main: nothing of it;
#   (e) OWNCI_GO_CACHE=0: a folder of the run's own, and the run says so;
#   (f) two workflows of one pull request at the same time on an empty cache;
#   (g) emptied while a workflow runs: that one keeps its folder, the next takes nothing of it, and the
#       folder goes when nobody uses it;
#   (h) the limits: the size of all folders and the days without use; free-disk.sh applies them, reads the
#       machine's settings, and empties the caches on a full disk;
#   (i) OWNCI_JOB_CPUS, the bound on the processors of a job container: unset or 0 changes nothing of act's
#       command line; set, a pull request's job container has it, and no push, run on main or job on the
#       machine; a number docker would refuse is left out, and the run says so;
#   (j) two pull requests at once have no folder in common; what one writes is not there for the other, for
#       a release or for a run on main;
#   (k) the folder goes when the run ends or is stopped; after a kill it stays as long as the job lives, and
#       goes with its containers at the next run;
#   (l) no plain number of a pull request: no run;
#   (m) the disk: the floor at the start and the bound while a job runs;
#   (n) OWNCI_JOB_DOCKER=own: no container service, or one of the run's own; the machine that signs;
#   (p) a machine whose registry login is not that of a round: a pull request's workflow does not start and
#       gets no folder; a push and a run on main go on, without the question.
# Needs git, jq, yq, flock, Go and a POSIX shell; reaches no network. That docker and act do what these
# arguments ask is not shown here: it needs a machine with a container service.
# Usage: OWNCI_BIN=<ownci> sh scripts/ci-runner/test-go-cache.sh
set -u
here="$(cd "$(dirname "$0")" && pwd)"
: "${OWNCI_BIN:?an ownci built from scripts/ci-runner/ownci}"
unset GOFLAGS GOCACHE GOMODCACHE OWNCI_EVENT OWNCI_TURN OWNCI_GO_CACHE OWNCI_GO_CACHE_DIR OWNCI_GO_CACHE_DAYS \
  OWNCI_GO_CACHE_MB OWNCI_MACHINE_ENV OWNCI_MIN_DISK_GB OWNCI_DISK_REQUEUE OWNCI_JOB_DISK_GB OWNCI_JOB_DOCKER \
  OWNCI_JOB_CPUS GOMAXPROCS PR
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
for f in run-workflow.sh queue.sh go-cache.sh job-folder.sh free-disk.sh; do
  [ ! -f "$here/$f" ] || sed -e "s#/var/lib/ci#$ci#g" -e "s#/etc/ownci#$t/etc#g" "$here/$f" > "$t/runner/$f"
done
cp "$here/versions.env" "$t/runner/"
for f in heavy-workflows.txt step-drop.txt job-drop-push.txt uses-map.txt job-secrets.txt push-secrets.txt push-vars.txt push-run.txt; do
  echo "# none" > "$t/runner/$f"
done
echo "bind.yaml one bind" > "$t/runner/host-jobs.txt"
printf 'listed.yaml own\nkept.yaml machine\n' > "$t/runner/docker-jobs.txt"
settings() {
  printf 'OWNCI_MIN_FREE_GB=0\nOWNCI_MAX_LIGHT=50\nOWNCI_MAX_LOAD=100000\nOWNCI_LIGHT_GAP=0\n' > "$t/etc/machine.env"
  [ -z "${1:-}" ] || printf '%s\n' "$@" >> "$t/etc/machine.env"
}
settings
echo key > "$t/etc/release-cosign.pub"
# docker: its arguments; the container c-<id> of a run whose id is in containers; no service with nodocker.
cat > "$t/bin/docker" << 'EOF'
#!/bin/sh
echo "$*" >> "$TEST_DIR/docker.log"
case "$*" in
  "ps -aq --filter label=ownci.job="*)
    id="${4#label=ownci.job=}"
    [ "$(cat "$TEST_DIR/containers" 2> /dev/null)" != "$id" ] || echo "c-$id"
    ;;
  "run -d "*) [ ! -e "$TEST_DIR/nodocker" ] ;;
esac
EOF
# The free disk (GB) the machine reports.
cat > "$t/bin/df" << 'EOF'
#!/bin/sh
echo "Size Used Avail"
cat "$TEST_DIR/free"
EOF
echo 500 > "$t/free"
# ownci as it is, but for the watch over act, the old logins of a flight, and the question whether the
# machine's registry login is that of a round: that one reads the machine's own files and asks GitHub. The
# answer is yes, or no while the file nologin is there ((p); what is judged: ownci/logins_test.go).
cat > "$t/bin/ownci" << 'EOF'
#!/bin/sh
case "$1" in
  flight) exit 0 ;;
  logins)
    echo "$PR" >> "$TEST_DIR/logins.log"
    [ ! -e "$TEST_DIR/nologin" ]
    exit
    ;;
  watch)
    echo "$*" > watch.args
    while [ "$1" != -- ]; do shift; done
    shift
    exec "$@"
    ;;
esac
exec "$OWNCI_BIN" "$@"
EOF
# act: <run dir>/act.args; the folders its job could write, with the marks in them (folders, marks), a mark of
# its own; then the job: go test, -x, with the folders the job sees.
cat > "$t/bin/act" << 'EOF'
#!/bin/sh
printf '%s\n' "$@" > act.args
opts=""
home=""
folders=""
while [ $# -gt 0 ]; do
  case "$1" in
    --env)
      case "$2" in
        GOCACHE=* | GOMODCACHE=* | GOFLAGS=*) export "$2" ;;
        HOME=*) home="${2#HOME=}"; folders="$folders $home" ;;
        TMPDIR=*) folders="$folders ${2#TMPDIR=}" ;;
      esac
      shift
      ;;
    --container-options) opts="$2"; shift ;;
    --cache-server-path) folders="$folders $2"; shift ;;
    --action-cache-path) actions="$2"; shift ;;
  esac
  shift
done
# On the machine the job's workspace and tools lie in the folder of the actions, and Go's folders are the
# machine's; in a container a job writes to the mounts.
case "$opts" in
  *" --tmpfs "*) ;;
  *) folders="$folders $actions ${GOCACHE:-} ${GOMODCACHE:-}" ;;
esac
set -- $opts
while [ $# -gt 0 ]; do
  [ "$1" != -v ] || case "$2" in
    *:ro) ;;
    /*:*)
      folders="$folders ${2%%:*}"
      [ "${2#*:}" != "${GOCACHE:-}" ] || GOCACHE="${2%%:*}"
      [ "${2#*:}" != "${GOMODCACHE:-}" ] || GOMODCACHE="${2%%:*}"
      ;;
  esac
  shift
done
. ./head.env
printf '%s\n' $folders > folders
: > marks
for f in $folders; do
  mkdir -p "$f"
  ls -d "$f"/left-by-* 2> /dev/null >> marks
  : > "$f/left-by-$PR"
done
[ -z "$home" ] || cat "$home/.docker/config.json" > login 2> /dev/null
[ ! -f "$TEST_DIR/hold" ] || { echo $$ > held; while [ ! -e "$TEST_DIR/go" ]; do sleep 0.2; done; }
[ -f "$TEST_DIR/play" ] || exit 0
[ -n "${GOCACHE:-}" ] || exit 9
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
  rm -rf "$1/src"
  mkdir -p "$1/src/.github/workflows" "$1/src/keys"
  for w in light bind image listed kept; do
    do="go test ./..."
    [ "$w" != image ] || do="docker build ."
    printf 'name: %s\non: [push, pull_request]\njobs:\n  one:\n    runs-on: ubuntu-latest\n    steps:\n      - run: %s\n' "$w" "$do" > "$1/src/.github/workflows/$w.yaml"
  done
  git init -q -b main "$1/src"
  printf 'PR=%s\nHEAD_SHA=0123456789012345678901234567890123456789\nREPO=test/test\nPR_AUTHOR=test\n' "$2" > "$1/head.env"
  echo '{}' > "$1/event.json"
  : > "$1/selection.tsv"
}
# play <run dir> <workflow> [event]: one workflow; its output in <run dir>/log, its exit in got.
play() {
  got=0
  rm -f "$1/act.args" "$1/watch.args" "$1/go.log" "$1/marks" "$1/folders" "$1/held"
  OWNCI_EVENT="${3:-pull_request}" sh "$t/runner/run-workflow.sh" "$1" "$2" light 0 > "$1/log" 2>&1 || got=$?
}
gc() { sh "$t/runner/go-cache.sh" "$@" > "$t/gc.log" 2>&1 || fail "go-cache.sh $*: exit $?: $(cat "$t/gc.log")"; }

: > "$t/play"
head_of "$run" 7
own="$ci/gocache/pr-7"

# (a) and (b)
play "$run" light.yaml
want "(a) exit" 0 "$got"
has "(a) the folder of the build cache" "$run/act.args" " -v $own/build:$ci/gocache/build "
has "(a) the folder of the modules" "$run/act.args" " -v $own/mod:$ci/gocache/mod"
has "(a)" "$run/act.args" "GOCACHE=$ci/gocache/build"
has "(a)" "$run/act.args" "GOMODCACHE=$ci/gocache/mod"
has "(a)" "$run/act.args" "GOFLAGS=-count=1"
want "(a) not the actions a release reads" "$ci/actions-pr" "$(grep -A1 -x -e --action-cache-path "$run/act.args" | tail -n 1)"
has "(a) the record" "$run/log" "light.yaml uses Go's caches of $(hostname) ($own)"
has "(a) the first run compiles" "$run/go.log" "/compile -o"
want "(a) the test ran" 1 "$(wc -l < "$t/ran" | tr -d ' ')"
play "$run" light.yaml
want "(b) exit" 0 "$got"
hasnt "(b) the second run compiles nothing" "$run/go.log" "/compile -o"
hasnt "(b) no stored result" "$run/go.log" "(cached)"
want "(b) the test ran again" 2 "$(wc -l < "$t/ran" | tr -d ' ')"
head_of "$ci/8/abc/run-1" 8
play "$ci/8/abc/run-1" light.yaml
want "(b) another pull request, exit" 0 "$got"
has "(b) another pull request compiles itself" "$ci/8/abc/run-1/go.log" "/compile -o"

# (c)
play "$run" bind.yaml
want "(c) exit" 0 "$got"
hasnt "(c) no mount" "$run/act.args" "-v $own"
has "(c)" "$run/act.args" "GOCACHE=$own/build"
has "(c)" "$run/act.args" "GOMODCACHE=$own/mod"
has "(c)" "$run/act.args" "GOFLAGS=-count=1"
want "(c) the test ran" 4 "$(wc -l < "$t/ran" | tr -d ' ')"

# (d) and (e)
rm "$t/play"
# nothing <case> <run dir> <workflow> <event>
nothing() {
  play "$2" "$3" "$4"
  want "$1 exit" 0 "$got"
  [ -s "$2/act.args" ] || fail "$1: act did not start"
  for w in gocache GOCACHE GOMODCACHE GOFLAGS "$ci/jobs" ownci.job actions-pr container-daemon-socket; do hasnt "$1" "$2/act.args" "$w"; done
  hasnt "$1" "$2/watch.args" "-folder"
  hasnt "$1" "$2/log" "uses Go's caches"
}
nothing "(d) push" "$run" light.yaml push
nothing "(d) push on the machine" "$run" bind.yaml push
nothing "(d) dispatch" "$run" light.yaml workflow_dispatch
main="$ci/main/abc/run-1"
head_of "$main" 0
nothing "(d) run on main" "$main" light.yaml pull_request
settings OWNCI_GO_CACHE=0
play "$run" light.yaml
want "(e) exit" 0 "$got"
has "(e) switch" "$run/log" "no Go cache: OWNCI_GO_CACHE=0"
hasnt "(e) nothing of the pull request's" "$run/act.args" "$own"
grep -q -E " -v $ci/jobs/7-[0-9]+-[0-9]+/go/build:$ci/gocache/build " "$run/act.args" || fail "(e) no Go folder of the run's own"
settings

# (f) Two workflows of one pull request at once, on an empty cache.
gc empty
[ ! -e "$own" ] || fail "(f) empty left the folder of a pull request that runs nothing"
: > "$t/play"
twin="$ci/7/def/run-1"
head_of "$twin" 7
(play "$twin" light.yaml; echo "$got" > "$t/got2") &
play "$run" light.yaml
wait
want "(f) exits" "0 0" "$got $(cat "$t/got2")"
has "(f)" "$run/log" "($own)"
has "(f)" "$twin/log" "($own)"
want "(f) both tests ran" 6 "$(wc -l < "$t/ran" | tr -d ' ')"
rm "$t/play"

# waits <file>: until it is there.
waits() { n=0; while [ ! -e "$1" ] && [ "$n" -lt 150 ]; do sleep 0.2; n=$((n + 1)); done; [ -e "$1" ] || fail "no $1"; }
# begin <run dir> <workflow>: a workflow whose job stays until go_on; its process in pid.
begin() {
  rm -f "$t/go"
  : > "$t/hold"
  rm -f "$1/held"
  OWNCI_EVENT=pull_request sh "$t/runner/run-workflow.sh" "$1" "$2" light 0 > "$1/log" 2>&1 &
  pid=$!
  waits "$1/held"
}
go_on() { rm -f "$t/hold"; : > "$t/go"; }

# (g)
begin "$run" light.yaml
gc empty
gc trim now
[ -n "$(ls "$own/build" 2> /dev/null)" ] || fail "(g) the folder of a workflow that runs was deleted"
play_free() { mv "$t/hold" "$t/hold.away"; play "$@"; mv "$t/hold.away" "$t/hold"; }
play_free "$twin" light.yaml
has "(g) emptied while in use: the next one takes nothing of it" "$twin/log" "gives way to a new one"
hasnt "(g) emptied while in use" "$twin/act.args" "$own"
go_on
wait "$pid" || fail "(g) exit $?"
play "$run" light.yaml
has "(g)" "$run/log" "($own)"
[ -z "$(ls "$own/build" | grep -v left-by-7)" ] || fail "(g) the next workflow did not start with an empty cache"

# (h) cache <pull request> <hours unused> <MB>
cache() {
  mkdir -p "$ci/gocache/pr-$1/build/aa" "$ci/gocache/pr-$1/mod/m@v1"
  head -c "$3"M /dev/zero > "$ci/gocache/pr-$1/mod/m@v1/f"
  chmod -R a-w "$ci/gocache/pr-$1/mod/m@v1"
  touch -d "$2 hours ago" "$ci/gocache/pr-$1.users"
}
gc empty
cache 21 40 3
cache 22 30 3
cache 23 20 3
mkdir -p "$ci/gocache/g.1.1/build"
ln -s g.1.1 "$ci/gocache/current"
settings OWNCI_GO_CACHE_MB=8
rm -f "$ci/gocache/trimmed"
gc trim
[ ! -e "$ci/gocache/pr-21" ] || fail "(h) over the limit: the longest unused is left"
[ -d "$ci/gocache/pr-22" ] || fail "(h) more than the limit asks was deleted"
[ ! -e "$ci/gocache/g.1.1" ] && [ ! -L "$ci/gocache/current" ] || fail "(h) the cache all pull requests shared is left"
settings OWNCI_GO_CACHE_MB=4
gc trim
[ -d "$ci/gocache/pr-22" ] || fail "(h) trimmed twice within an hour"
sh "$t/runner/free-disk.sh" > "$t/free.log" 2>&1 || fail "(h) free-disk.sh: exit $?"
[ ! -e "$ci/gocache/pr-22" ] || fail "(h) free-disk.sh left the caches over their limit"
[ -d "$ci/gocache/pr-23" ] || fail "(h) free-disk.sh deleted more than the limit asks"
settings
cache 24 $((15 * 24)) 1
gc trim now
[ ! -e "$ci/gocache/pr-24" ] || fail "(h) a folder unused for 15 days is left"
[ -d "$ci/gocache/pr-23" ] || fail "(h) a folder within the limits was deleted"
# A removal that was cut short: its rest goes with the next.
mkdir -p "$ci/gocache/gone.99999999.pr-9/mod"
gc trim now
[ ! -e "$ci/gocache/gone.99999999.pr-9" ] || fail "(h) the rest of a removal is left"
# free-disk.sh reads the machine's own settings: 50 GB free is enough here, and too little there.
echo 50 > "$t/free"
sh "$t/runner/free-disk.sh" > "$t/free.log" 2>&1
[ -d "$ci/gocache/pr-23" ] || fail "(h) free-disk.sh emptied the caches with room on the disk"
settings OWNCI_MIN_DISK_GB=60
sh "$t/runner/free-disk.sh" > "$t/free.log" 2>&1
[ ! -e "$ci/gocache/pr-23" ] || fail "(h) free-disk.sh did not read the machine's OWNCI_MIN_DISK_GB"
echo 500 > "$t/free"
settings

# (i) The arguments of act, without what is another one in each run: the run's number, its folder, the times.
line() { sed -E -e 's/^GITHUB_RUN_ID=.*/GITHUB_RUN_ID=/' -e 's#7-[0-9]+-[0-9]+#ID#g' "$run/act.args"; }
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
head_of "$twin" 7
head_of "$ci/8/abc/run-1" 8
head_of "$main" 0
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
unbounded "(i) run on main" "$main" light.yaml pull_request
unbounded "(i) on the machine" "$run" bind.yaml pull_request
settings OWNCI_JOB_CPUS=100000
unbounded "(i) more than the machine has" "$run" light.yaml pull_request
has "(i) more than the machine has" "$run/log" "no bound on the jobs of light.yaml"
settings OWNCI_JOB_CPUS=1.5
unbounded "(i) no whole number" "$run" light.yaml pull_request
has "(i) no whole number" "$run/log" "is no whole number"
settings

# (j) The stand-in for act writes a mark into every folder its job could write, and lists the marks it finds
# there before. Two pull requests at once, in containers and on the machine: no folder in common, no mark.
other="$ci/8/abc/run-1"
for w in light bind; do
  rm -f "$run/held" "$other/held" "$run/folders" "$other/folders"
  rm -f "$t/go"
  : > "$t/hold"
  (play "$other" "$w.yaml"; echo "$got" > "$t/got2") &
  (play "$run" "$w.yaml"; echo "$got" > "$t/got1") &
  waits "$run/held"
  waits "$other/held"
  go_on
  wait
  want "(j) $w exits" "0 0" "$(cat "$t/got1") $(cat "$t/got2")"
  [ "$(wc -l < "$run/folders")" -ge 3 ] || fail "(j) $w: the folders of the job were not found: $(cat "$run/folders")"
  want "(j) $w: a folder both can write" "" "$(sort "$run/folders" | comm -12 - "$t/other" 2> /dev/null; sort "$other/folders" > "$t/other"; sort "$run/folders" | comm -12 - "$t/other")"
  rm -f "$t/other"
  want "(j) $w: what the other left" "" "$(grep -v '/left-by-7$' "$run/marks")$(grep -v '/left-by-8$' "$other/marks")"
done
# One after another: the next run of the other pull request, a release and a run on main.
play "$other" light.yaml
want "(j) the next run sees its own pull request alone" "" "$(grep -v '/left-by-8$' "$other/marks")"
for e in push workflow_dispatch; do
  for w in light bind; do
    rm -rf "$ci/cache" "$ci/actions" "$run/dispatch"
    play "$run" "$w.yaml" "$e"
    want "(j) $e of $w sees a mark" "" "$(cat "$run/marks")"
  done
done
rm -rf "$ci/cache" "$ci/actions" "$run/dispatch"
play "$main" light.yaml
want "(j) a run on main sees a mark" "" "$(cat "$main/marks")"
# The tool folder act shares among all jobs is covered, also for a release.
for e in pull_request push; do
  play "$run" light.yaml "$e"
  has "(j) $e" "$run/act.args" " --tmpfs /opt/hostedtoolcache:exec,size=2g -v /opt/ownci/tools"
  has "(j) $e" "$run/act.args" "RUNNER_TOOL_CACHE=/opt/ownci/tools"
  has "(j) $e" "$run/act.args" "AGENT_TOOLSDIRECTORY=/opt/ownci/tools"
done
# The home folder of a job on the machine begins with the machine's logins.
mkdir -p "$t/home/.docker"
echo '{"stand":"in"}' > "$t/home/.docker/config.json"
OLDHOME="$HOME"
HOME="$t/home"
export HOME
play "$run" bind.yaml
HOME="$OLDHOME"
want "(j) the login in the job's home" '{"stand":"in"}' "$(cat "$run/login")"

# (k) The folder goes with the run: at its end, when it is stopped, and after a kill by the sweep of the next
# run, which leaves a run that lives.
jobs_left() { ls "$ci/jobs" 2> /dev/null | tr '\n' ' '; }
want "(k) after every run so far" "" "$(jobs_left)"
begin "$run" light.yaml
kill -TERM "$pid"
go_on
wait "$pid"
want "(k) stopped, exit" 143 "$?"
want "(k) stopped" "" "$(jobs_left)"
begin "$run" light.yaml
folder="$(ls -d "$ci"/jobs/7-*[0-9])"
act_pid="$(cat "$run/held")"
kill -KILL "$pid"
wait "$pid" 2> /dev/null
play_free "$other" light.yaml
want "(k) the other run" 0 "$got"
[ -d "$folder/cache" ] && [ -e "$folder.lock" ] || fail "(k) the folder of a job that still runs was removed"
sh "$t/runner/free-disk.sh" > "$t/free.log" 2>&1
[ -d "$folder/cache" ] || fail "(k) free-disk.sh removed the folder of a job that still runs"
head_of "$run" 7
head_of "$other" 8
kill -KILL "$act_pid"
go_on
n=0
while kill -0 "$act_pid" 2> /dev/null && [ "$n" -lt 50 ]; do sleep 0.1; n=$((n + 1)); done
sleep 0.5
echo "$(basename "$folder")" > "$t/containers"
play "$other" light.yaml
[ ! -e "$folder" ] && [ ! -e "$folder.lock" ] || fail "(k) the folder of a killed job is left: $(jobs_left)"
has "(k)" "$other/log" "removed the folder of the run $(basename "$folder")"
has "(k) its containers" "$t/docker.log" "rm -f -v c-$(basename "$folder")"
rm -f "$t/containers"

# (l) A run without a plain number does not start, whatever the environment holds.
for p in "" 7a 07 ../7 "7 8"; do
  head_of "$ci/l/abc/run-1" 7
  printf "PR='%s'\n" "$p" >> "$ci/l/abc/run-1/head.env"
  play "$ci/l/abc/run-1" light.yaml
  want "(l) [$p] exit" 2 "$got"
  [ ! -e "$ci/l/abc/run-1/act.args" ] || fail "(l) [$p]: act started"
done
head_of "$ci/l/abc/run-1" 7
sed -i '/^PR=/d' "$ci/l/abc/run-1/head.env"
PR=9
export PR
play "$ci/l/abc/run-1" light.yaml
unset PR
want "(l) no number in head.env, exit" 2 "$got"
for p in 7a 07 0 ../7; do
  sh "$here/run-pr.sh" "$p" > "$t/pr.log" 2>&1
  want "(l) run-pr.sh $p, exit" 2 "$?"
  has "(l) run-pr.sh" "$t/pr.log" "is no number of a pull request"
done

# (m) The disk: under the machine's floor a run that the common line sent goes elsewhere; one that has no other
# machine goes on and says so. While it runs, ownci watch has the bound of its folder.
echo 5 > "$t/free"
OWNCI_TURN=turn-1
export OWNCI_TURN
play "$run" light.yaml
unset OWNCI_TURN
want "(m) exit" 78 "$got"
[ ! -e "$run/act.args" ] || fail "(m) act started on a full disk"
has "(m)" "$run/log" "5 GB free, and a run needs 40"
want "(m) nothing left" "" "$(jobs_left)"
head_of "$run" 7
play "$run" light.yaml
want "(m) no other machine, exit" 0 "$got"
has "(m) no other machine" "$run/log" "starts with 5 GB free"
echo 500 > "$t/free"
head_of "$run" 7
head_of "$main" 0
play "$run" light.yaml
grep -q -E -- "-folder $ci/jobs/7-[0-9]+-[0-9]+ -folder-gb 60 " "$run/watch.args" || fail "(m) no bound: $(cat "$run/watch.args")"
settings OWNCI_JOB_DISK_GB=25
play "$run" bind.yaml
has "(m) the machine's bound" "$run/watch.args" " -folder-gb 25 "
settings OWNCI_JOB_DISK_GB=x
play "$run" light.yaml
has "(m) no number" "$run/watch.args" " -folder-gb 60 "
settings

# (n) The container service. As it is today without the switch; with it a job in a container gets none, or
# one of its own, and never the machine's.
for w in light image; do
  play "$run" "$w.yaml"
  hasnt "(n) no switch" "$run/act.args" "--container-daemon-socket"
done
settings OWNCI_JOB_DOCKER=own
play "$run" light.yaml
want "(n) none" "-" "$(grep -A1 -x -e --container-daemon-socket "$run/act.args" | tail -n 1)"
: > "$t/docker.log"
play "$run" image.yaml
want "(n) own, exit" 0 "$got"
grep -q -x -E "unix://$ci/jobs/7-[0-9]+-[0-9]+/docker/run/docker.sock" "$run/act.args" || fail "(n) own: another socket"
grep -q -E -- "--network container:ownci-docker-7-[0-9]+-[0-9]+( |\$)" "$run/act.args" || fail "(n) own: another network"
grep -q -E "^run -d --privileged --name ownci-docker-7-.* --label ownci.job=7-.* -v $ci/jobs/7-[0-9]+-[0-9]+/docker/data:/var/lib/docker " "$t/docker.log" || fail "(n) own: $(cat "$t/docker.log")"
want "(n) own, nothing left" "" "$(jobs_left)"
play "$run" listed.yaml
grep -q -x -E "unix://.*docker.sock" "$run/act.args" || fail "(n) a line of docker-jobs.txt was not read"
play "$run" kept.yaml
hasnt "(n) the line machine" "$run/act.args" "--container-daemon-socket"
play "$run" bind.yaml
hasnt "(n) on the machine" "$run/act.args" "--container-daemon-socket"
nothing "(n) push" "$run" image.yaml push
nothing "(n) run on main" "$main" image.yaml pull_request
: > "$t/nodocker"
play "$run" image.yaml
want "(n) the service does not start, exit" 1 "$got"
[ ! -e "$run/act.args" ] || fail "(n) act started without the service"
want "(n) the service does not start" "" "$(jobs_left)"
rm "$t/nodocker"
# The machine that signs.
echo stand-in > "$t/etc/release-cosign.key"
OWNCI_TURN=turn-2
export OWNCI_TURN
for w in bind kept; do
  play "$run" "$w.yaml"
  want "(n) $w on the machine that signs, exit" 78 "$got"
  [ ! -e "$run/act.args" ] || fail "(n) $w: act started on the machine that signs"
done
for w in light image; do
  play "$run" "$w.yaml"
  want "(n) $w on the machine that signs, exit" 0 "$got"
done
unset OWNCI_TURN
play "$run" bind.yaml
want "(n) no other machine, exit" 0 "$got"
has "(n) no other machine" "$run/log" "which signs the releases: no other machine took it"
# A value that is not the one word runs nothing, here and on every machine; an empty one is no switch.
for key in signs plain; do
  [ "$key" = signs ] || rm "$t/etc/release-cosign.key"
  for v in Own OWN yes true 1 owm "'own '"; do
    settings "OWNCI_JOB_DOCKER=$v"
    for w in light bind; do
      play "$run" "$w.yaml"
      want "(n) $key, OWNCI_JOB_DOCKER=$v, $w exit" 2 "$got"
      [ ! -e "$run/act.args" ] || fail "(n) $key, OWNCI_JOB_DOCKER=$v: act started for $w"
      has "(n) OWNCI_JOB_DOCKER=$v" "$run/log" "is neither own nor empty"
    done
  done
done
settings OWNCI_JOB_DOCKER=
play "$run" image.yaml
want "(n) an empty value, exit" 0 "$got"
hasnt "(n) an empty value" "$run/act.args" "--container-daemon-socket"
settings
want "(n) nothing left" "" "$(jobs_left)"

# (o) A sweep deletes a new lock before its run holds it: the run takes a folder under another name, which no
# sweep has in its list, and holds that one's lock.
cat > "$t/taken.sh" << 'EOF'
. "$1/runner/job-folder.sh"
PR=7
flock() {
  [ -e "$1.first" ] || { rm "$jobs_dir/$job_id.lock"; echo "$job_id" > "$1.first"; }
  command flock "$@"
}
job_folder_take || exit 1
[ "$job_id" != "$(cat 9.first)" ] || exit 2
[ "$jobs_dir/$job_id.lock" -ef "/proc/$$/fd/9" ] && [ -d "$JOB/home" ] || exit 3
[ "$(ls "$jobs_dir" | wc -l)" = 2 ] || exit 4
rm -rf "$JOB" "$JOB.lock"
EOF
got=0
(cd "$t" && sh "$t/taken.sh" "$t") || got=$?
want "(o) a lock deleted before it is held" 0 "$got"

# (p)
head_of "$run" 7
head_of "$main" 0
: > "$t/nologin"
: > "$t/logins.log"
for w in light bind; do
  play "$run" "$w.yaml"
  want "(p) $w, exit" 2 "$got"
  [ ! -e "$run/act.args" ] || fail "(p) $w: act started"
  has "(p) $w" "$run/log" "its registry logins are not those of a round"
done
want "(p) each was asked" 2 "$(wc -l < "$t/logins.log" | tr -d ' ')"
want "(p) no folder" "" "$(jobs_left)"
nothing "(p) push" "$run" light.yaml push
nothing "(p) run on main" "$main" light.yaml pull_request
want "(p) a push and a run on main are not asked" 2 "$(wc -l < "$t/logins.log" | tr -d ' ')"
rm "$t/nologin"
play "$run" light.yaml
want "(p) the login of a round, exit" 0 "$got"

chmod -R u+w "$t"
rm -rf "$t"
if [ "$rc" = 0 ]; then echo "test-go-cache: every case passed"; else echo "test-go-cache: FAILED"; fi
exit "$rc"
