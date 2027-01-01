#!/bin/sh
# test-any-machine.sh: the common line of all check machines, on machines that are folders of this one: a
# (the home machine), b and c, each with its own queue, machine.env and run folders; a stand-in for
# ssh runs a command "on" the machine of its address, stand-ins for systemd keep its units. Real are
# light-run.sh, light-remote.sh, pick-light.sh, queue.sh, the light part of run-pr.sh, the parts of
# run-workflow.sh from its secrets to its admission and its locks, and ownci turn (OWNCI_BIN, a built ownci).
#   1. pick-light.sh -probe: what a machine says of its room.
#   2. two rounds ask at the same moment for the one free place: one gets it, the other the next.
#   3. a round on three machines, with a heavy workflow: the gate comes after the last of them.
#   4. the order holds across machines: the priority file of the home machine, then a repair, then age.
#   5. the machine that runs a workflow is lost: another one takes it, and what the lost one still
#      writes does not count.
#   6. a machine that does not admit what was sent to it: the workflow waits again and runs elsewhere.
#   7. a machine without a secret file of the workflow: another one takes it.
#   8. the home machine is away, and is back.
#   9. the switch is off.
#  10. a stop while a workflow waits, and while it runs on another machine.
#  11. a push, a release and a main job never come here.
#  12. the time from ready to started, of all machines.
#  13. a connection fails while a workflow of the same round runs there: the run folder is not copied again,
#      and when that folder was cleared there, the next workflow goes to another machine.
#  14. a round starts with its longest workflow, in the common line and in its own way.
#  15. a workflow that needs what another one holds on a machine (service containers, kind, a container
#      name) keeps no place there: it runs on another one, or waits when no other is left.
#  16. a workflow that waits for one of its round's own places holds no other round back.
#  17. a workflow that ends with 77 or 78 by itself has failed; and after a machine was given up, the round's own
#      way is the round's machine.
# Prints each case; exits 1 on any failure. Takes about six minutes (it needs flock, setsid and GNU
# date). test-any-machine.sh <number>... runs only those cases.
set -u
here="$(cd "$(dirname "$0")" && pwd)"
: "${OWNCI_BIN:?the path of a built ownci}"
LAB="$(mktemp -d)"
export LAB OWNCI_BIN
rc=0
trap 'stop_all; rm -rf "$LAB"' EXIT
mkdir -p "$LAB/bin" "$LAB/src"
echo key > "$LAB/key"
printf '# name address role\na a\nb b\nc c\n' > "$LAB/machines"

# ssh: the options, root@<address>, the command in one word or more. A machine that is down
# answers nobody; what runs there goes on.
cat > "$LAB/bin/ssh" << 'EOF'
#!/bin/sh
while case "$1" in root@*) false ;; esac do shift; done
m="${1#root@}"
shift
[ ! -e "$LAB/$m/down" ] || exit 255
case "$*" in "test -d "*) [ ! -e "$LAB/$m/unsteady" ] || exit 255 ;; esac
OWNCI_ME="$m" OWNCI_CI="$LAB/$m/ci" OWNCI_MACHINE_ENV="$LAB/$m/machine.env"
export OWNCI_ME OWNCI_CI OWNCI_MACHINE_ENV
eval "$(printf '%s' "$*" | sed -e "s#/opt/ownci/src#$LAB/src#g" -e "s#/usr/local/bin/ownci#ownci#g" \
  -e "s#/var/lib/ci/#$LAB/$m/ci/#g" -e "s#$LAB/[abc]/runs/#$LAB/$m/runs/#g")"
EOF
# rsync: a folder (<path>/, without out-*) or a file, to or from root@<address>:<path>.
cat > "$LAB/bin/rsync" << 'EOF'
#!/bin/sh
while [ "$#" -gt 2 ]; do shift; done
place() {
  case "$1" in
    root@*)
      m="${1#root@}"
      m="${m%%:*}"
      [ ! -e "$LAB/$m/down" ] || exit 12
      printf '%s' "${1#*:}" | sed "s#$LAB/[abc]/runs/#$LAB/$m/runs/#"
      ;;
    *) printf '%s' "$1" ;;
  esac
}
from="$(place "$1")" || exit 12
to="$(place "$2")" || exit 12
case "$from" in
  */)
    echo "$to" >> "$LAB/copies"
    (cd "$from" && tar -cf - --exclude='./out-*' . 2> /dev/null) | tar -xf - -C "$to"
    ;;
  *) cp "$from" "$to" ;;
esac
EOF
# systemd-run: the unit is a process group of its own, its variables and its output as named.
cat > "$LAB/bin/systemd-run" << 'EOF'
#!/bin/sh
mkdir -p "$LAB/$OWNCI_ME/units"
while :; do
  case "$1" in
    --unit=*) u="$LAB/$OWNCI_ME/units/${1#--unit=}" ;;
    --setenv=OWNCI_*) export "${1#--setenv=}" ;;
    --property=StandardOutput=*) out="${1#*file:}" ;;
    --*) ;;
    *) break ;;
  esac
  shift
done
export u
rm -f "$u.main" "$u.group" "$u.code"
setsid sh -c '"$@" & echo $! > "$u.main"; echo $$ > "$u.group"; trap : TERM; wait $!; c=$?
  while kill -0 "$(cat "$u.main")" 2> /dev/null; do wait "$(cat "$u.main")"; c=$?; done
  echo "$c" > "$u.code"; trap - TERM; kill -TERM 0' sh "$@" > "$out" 2>&1 < /dev/null &
until [ -s "$u.group" ]; do sleep 0.1; done
EOF
# systemctl: deaf: a machine where a stop does not get through.
cat > "$LAB/bin/systemctl" << 'EOF'
#!/bin/sh
verb="$1"
for u in "$@"; do :; done
u="$LAB/$OWNCI_ME/units/$u"
case "$verb" in
  stop) [ -e "$LAB/$OWNCI_ME/deaf" ] || kill -TERM "-$(cat "$u.group")" ;;
  is-active) if [ -e "$u.code" ]; then echo failed; else echo active; fi ;;
  show) printf 'ExecMainCode=1\nExecMainStatus=%s\n' "$(cat "$u.code")" ;;
esac
EOF
printf '#!/bin/sh\nexit 0\n' > "$LAB/bin/docker"
printf '#!/bin/sh\necho "$OWNCI_ME"\n' > "$LAB/bin/hostname"
cat > "$LAB/bin/ownci" << 'EOF'
#!/bin/sh
verb="$1"
shift
case "$verb" in
  turn)
    if [ "$1" != -here ]; then
      echo "$OWNCI_ME $2" >> "$LAB/asked"
      # late-<pull request>: its workflows have waited five minutes in the line.
      pr="${2#*_}"
      [ ! -e "$LAB/work/late-${pr%%_*}" ] || set -- "$@" -waited 300
    fi
    exec "$OWNCI_BIN" turn -me "$OWNCI_ME" -ci "$OWNCI_CI" -machines "$LAB/machines" -key "$LAB/key" -src "$LAB/src" "$@"
    ;;
  secrets)
    while [ "$1" != -workflow ]; do shift; done
    [ ! -e "$OWNCI_CI/lacks-$2" ] || { echo "ownci: a secret file of $2 is missing" >&2; exit 2; }
    ;;
esac
EOF
# sort: the one that orders a round's workflows (run-pr.sh) fails on a machine with this file.
printf '#!/bin/sh\n[ "$1" != -k1,1nr ] || [ ! -e "$LAB/$OWNCI_ME/sort-fails" ] || exit 2\nexec %s "$@"\n' "$(command -v sort)" > "$LAB/bin/sort"
chmod +x "$LAB/bin/"*

cp "$here/queue.sh" "$LAB/src/"
# light-run.sh: a workflow asks for a place only when $LAB/work/hold-<pull request>-<workflow>-<its moves so
# far> is not there: a case that needs one workflow before another holds the other one back.
sed 's#^  next_place$#  while [ -e "$LAB/work/hold-$PR-$stem-$moves" ]; do sleep 0.2; done\n&#' "$here/light-run.sh" > "$LAB/src/light-run.sh"
[ "$(grep -c 'work/hold-' "$LAB/src/light-run.sh")" -eq 1 ] || { echo "test-any-machine: light-run.sh has no one line next_place to hold a workflow at" >&2; exit 1; }
echo 'heavy.yaml 1' > "$LAB/src/heavy-workflows.txt"
sed -e "s#/root/.ssh/ownci_workers#$LAB/key#" -e "s#/etc/ownci/machines#$LAB/machines#g" \
  -e "s#/var/lib/ci/#\$OWNCI_CI/#g" "$here/pick-light.sh" > "$LAB/src/pick-light.sh"
sed -e "s#/root/.ssh/ownci_workers#$LAB/key#" -e "s#/etc/ownci/machines#$LAB/machines#g" \
  -e "s#/var/lib/ci/#\$OWNCI_CI/#g" "$here/wait-times.sh" > "$LAB/src/wait-times.sh"
# It looks every second here, and counts them.
sed -e "s#/root/.ssh/ownci_workers#$LAB/key#" -e "s#/etc/ownci/machines#$LAB/machines#g" \
  -e 's/^  sleep 15$/  sleep 1/' -e 's/lost + 15/lost + 1/' "$here/light-remote.sh" > "$LAB/src/light-remote.sh"
# run-workflow.sh: its own code from the secrets to the admission, its locks and its end; the workflow
# is a sleep of the seconds in $LAB/work/<pull request>-<workflow> (1), or lasts until $LAB/work/go is
# there ("hold"), or fails ("red", or with the code 77 or 78), and writes a result.
{
  cat << 'EOF'
#!/bin/sh
set -eu
run="$1"
wf="$2"
mode="$3"
port="$4"
here="$LAB/src"
. "$OWNCI_MACHINE_ENV"
. "$run/head.env"
stem="${wf%.y*ml}"
EVENT=pull_request
heavy_others="$(awk -v wf="$wf" '$1 == wf {print $2; exit}' "$here/heavy-workflows.txt")"
said() { echo "$(date +%s%3N) $1 $PR $wf $OWNCI_ME" >> "$LAB/log"; }
cleanup() { rm -rf "$ticket" "$QD/running/$$" "$QD/heavy/$$" ${port_locks:-}; }
EOF
  sed -n '/^plan="\$(ownci secrets/,/^}/p' "$here/run-workflow.sh"
  sed -n '/^mkdir -p \/var\/lib\/ci\/locks/,/^label=/p' "$here/run-workflow.sh" | sed 's#/var/lib/ci#$OWNCI_CI#g'
  echo "trap 'cleanup; said stop; exit 143' TERM INT"
  sed -n '/^\. "\$here\/queue.sh"/,/^admitted=1/p' "$here/run-workflow.sh"
  # shellcheck disable=SC2016 # the workflow's own variables
  printf 'file="$run/src/.github/workflows/$wf"\n[ -e "$file" ] || file=/dev/null\n'
  sed -n -e '/^elsewhere() {/,/^}/p' -e '/^uses_services=false/,/^fi$/p' -e '/^port_locks=/,/^}/p' \
    -e '/^cnames=/,/^for c in/p' -e '/^uses_kind=false/,/^fi$/p' "$here/run-workflow.sh" | sed 's#/var/lib/ci#$OWNCI_CI#g'
  cat << 'EOF'
echo "run-workflow: $wf starts after ${waited}s in the queue"
said start
work="$(cat "$LAB/work/$PR-$stem" 2> /dev/null || echo 1)"
rc=0
case "$work" in
  hold) until [ -e "$LAB/work/go" ]; do sleep 0.5; done ;;
  red) rc=1 ;;
  77 | 78) rc="$work" ;;
  *)
    sleep "$work" &
    wait $!
    ;;
esac
printf '%s\t%s\tsuccess\n' "$wf" "$OWNCI_ME" >> "$run/results.tsv"
said end
cleanup
EOF
  sed -n '/^\[ "\$rc" -ne 0 \] || echo "run-workflow: /,$p' "$here/run-workflow.sh"
} > "$LAB/src/run-workflow.sh"
# A round: the light part of run-pr.sh, then the gate, which sees the results that are there.
{
  printf '#!/bin/sh\nset -u\nrun="$1"\nhere="$LAB/src"\nREPO=o/r\nhead_sha=0123456789abcdef\nPARALLEL="${OWNCI_PARALLEL:-10}"\nCI="$OWNCI_CI"\n'
  sed -n "/^base_port=/,/^' sh /p" "$here/run-pr.sh"
  # shellcheck disable=SC2016 # the round's own variables
  printf 'cat "$run/results.tsv" > "$run/gate.new"\nmv "$run/gate.new" "$run/gate"\n'
} > "$LAB/round.sh"

export PATH="$LAB/bin:$PATH" OWNCI_LIGHT_LOST=20
unset OWNCI_TURN OWNCI_TURN_WAIT OWNCI_TURN_WAIT_HEAVY OWNCI_TURN_AWAY OWNCI_TURN_MOVES OWNCI_PARALLEL OWNCI_DISK_REQUEUE

verdict() { # <what> <0 = as it must be>
  if [ "$2" -eq 0 ]; then echo "ok: $1"; else
    echo "FAILED: $1"
    [ ! -s "$LAB/log" ] || sed 's/^/    /' "$LAB/log"
    for o in "$LAB"/[abc]/runs/*/run-1/out-*.txt "$LAB"/[abc]/runs/*/run-1/turn-errors.txt; do
      [ ! -s "$o" ] || sed "s#^#    ${o#"$LAB"/}: #" "$o"
    done
    rc=1
  fi
}
rounds=""
stop_all() {
  # Every process of the rounds and of the units: a round and a unit are process groups.
  # shellcheck disable=SC2086 # one process id per word
  for g in $rounds $(cat "$LAB"/[abc]/units/*.group 2> /dev/null); do kill -KILL "-$g" 2> /dev/null; done
  rounds=""
}
# places <machine> <light workflows it takes at once>
places() {
  printf 'OWNCI_MIN_FREE_GB=0\nOWNCI_MIN_DISK_GB=0\nOWNCI_LIGHT_GAP=0\nOWNCI_MAX_LOAD=100000\nOWNCI_MAX_JOBS=100000\nOWNCI_MAX_LIGHT=%s\n' "$2" > "$LAB/$1/machine.env.new"
  mv "$LAB/$1/machine.env.new" "$LAB/$1/machine.env"
}
# fresh <places of a> <of b> <of c>: three idle machines that all take part.
fresh() {
  stop_all
  rm -rf "$LAB/a" "$LAB/b" "$LAB/c" "$LAB/work"
  mkdir -p "$LAB/work"
  : > "$LAB/log"
  : > "$LAB/asked"
  : > "$LAB/copies"
  for m in a b c; do
    mkdir -p "$LAB/$m/ci/queue" "$LAB/$m/runs" "$LAB/$m/units"
    : > "$LAB/$m/ci/.installed"
    places "$m" "$1"
    shift
  done
  echo all > "$LAB/a/ci/queue/any-machine"
}
# round <machine> <pull request> <priority> <workflow>...: a round begins there.
round() {
  m="$1" pr="$2" prio="$3"
  shift 3
  r="$LAB/$m/runs/$pr/run-1"
  mkdir -p "$r/src"
  printf 'PR=%s\nHEAD_SHA=0123456789abcdef\n' "$pr" > "$r/head.env"
  printf '%s\n' "$@" > "$r/light-workflows.txt"
  : > "$r/results.tsv"
  OWNCI_ME="$m" OWNCI_CI="$LAB/$m/ci" OWNCI_MACHINE_ENV="$LAB/$m/machine.env" OWNCI_PRIORITY="$prio" \
    setsid sh "$LAB/round.sh" "$r" > "$r/round.txt" 2>&1 < /dev/null &
  rounds="$rounds $!"
}
# until_ <seconds> <command>...: waits until the command succeeds.
until_() {
  n=$(($1 * 2))
  shift
  until "$@"; do
    n=$((n - 1))
    [ "$n" -gt 0 ] || return 1
    sleep 0.5
  done
}
gated() { for x in "$@"; do ls "$LAB"/[abc]/runs/"$x"/run-1/gate > /dev/null 2>&1 || return 1; done; }
started() { [ "$(grep -c "$1" "$LAB/log")" -ge "${2:-1}" ]; }
# results <pull request>: the machine of each result the gate saw, sorted.
results() { cut -f2 "$LAB"/[abc]/runs/"$1"/run-1/gate | sort | tr '\n' ' '; }
# once <how many>: so many workflows were started, each one time.
once() { [ "$(awk '$2 == "start"' "$LAB/log" | wc -l)" -eq "$1" ] && [ "$(awk '$2 == "start" {print $3, $4}' "$LAB/log" | sort -u | wc -l)" -eq "$1" ]; }
# askers <machine>: the pull requests of its last two questions; asks <machine> <that answer>.
askers() { awk -v m="$1" '$1 == m {split($2, t, "_"); print t[2] + 0}' "$LAB/asked" | tail -n 2 | tr '\n' ' '; }
asks() { [ "$(askers "$1")" = "$2" ]; }
# lines <a> <b> <c>: so many workflows wait in the line of each machine.
lines() {
  for x in a b c; do
    # shellcheck disable=SC2012 # the names are the runner's own
    [ "$(ls "$LAB/$x/ci/queue/any/ordinary" 2> /dev/null | wc -l)" -eq "$1" ] || return 1
    shift
  done
}
# most [machine]: the most workflows that ran there at once, or anywhere.
most() {
  sort -n "$LAB/log" | awk -v m="${1:-}" 'm != "" && $5 != m {next} $2 == "start" {n++} $2 != "start" {n--} n > max {max = n} END {print max + 0}'
}

# on <machine> <command>...
on() {
  OWNCI_ME="$1" OWNCI_CI="$LAB/$1/ci" OWNCI_MACHINE_ENV="$LAB/$1/machine.env"
  export OWNCI_ME OWNCI_CI OWNCI_MACHINE_ENV
  shift
  "$@"
}

case_1() {
  fresh 3 0 1
  probe() { on "$1" sh "$LAB/src/pick-light.sh" -probe | awk '{$6 = "-"; print}'; }
  [ "$(probe a)" = "room 3 0 0 0 - -" ] && [ ! -e "$LAB/a/ci/queue/light.waits" ]
  verdict "a machine tells its free places: $(probe a)" $?
  [ "$(probe b)" = "room 0 0 0 0 - -" ] && [ -e "$LAB/b/ci/queue/light.waits" ]
  verdict "one without room says so, and marks that a light workflow waits for it: $(probe b)" $?
  : > "$LAB/a/ci/queue/running/$$"
  : > "$LAB/a/ci/queue/light/1.0_0000001_$$_heavy"
  : > "$LAB/a/ci/queue/light/1.0_0000001_99999999_gone"
  : > "$LAB/a/ci/queue/turns/17"
  : > "$LAB/a/ci/queue/turns/18"
  : > "$LAB/a/ci/queue/turns/3"
  touch -d '11 minutes ago' "$LAB/a/ci/queue/turns/3"
  [ "$(probe a)" = "room 2 1 1 1 - 17,18" ]
  verdict "one runs, a heavy one waits, two arrived lately: $(probe a)" $?
  [ ! -e "$LAB/a/ci/queue/light.last" ] && [ ! -e "$LAB/a/ci/queue/admitted.log" ]
  verdict "... and asking starts nothing" $?
  : > "$LAB/a/ci/queue/drain"
  rm "$LAB/c/ci/.installed"
  [ -z "$(probe a)$(probe c)" ]
  verdict "a machine that is kept free or not installed says nothing" $?
  : > "$LAB/b/ghcr-push.token"
  echo "OWNCI_PUSH_LOGIN='$LAB/b/ghcr-push.token'" >> "$LAB/b/machine.env"
  [ -z "$(probe b)" ]
  verdict "a machine that holds the login that publishes says nothing" $?
}

case_2() {
  fresh 0 0 1
  echo 3 > "$LAB/work/11-x"
  echo 3 > "$LAB/work/12-x"
  round a 11 1.1 x.yaml y+1.yaml
  round b 12 1.1 x.yaml y.yaml
  until_ 90 gated 11 12
  verdict "two rounds, one free place, on c: both end" $?
  once 4 && [ "$(results 11)$(results 12)" = "c c c c " ]
  verdict "... each of the four workflows ran once, on c" $?
  [ "$(most)" -eq 1 ]
  verdict "... never two at once" $?
}

case_3() {
  fresh 2 2 2
  for w in u v w x y heavy; do echo hold > "$LAB/work/21-$w"; done
  round b 21 1.1 u.yaml v.yaml w.yaml x.yaml y.yaml heavy.yaml
  # Five at once, two on each at most: none of the three machines was left out.
  until_ 60 started ' start 21 ' 5
  verdict "five workflows of a round run at once on three machines with two places each" $?
  : > "$LAB/work/go"
  until_ 90 gated 21
  verdict "... and the round, one of six workflows, ends" $?
  once 6 && [ "$(results 21 | tr ' ' '\n' | sort -u | tr '\n' ' ')" = "a b c " ] && [ "$(results 21 | wc -w)" -eq 6 ]
  verdict "... all three machines took some, each ran once, and the gate saw all six results: $(results 21)" $?
  [ "$(most a)" -le 2 ] && [ "$(most b)" -le 2 ] && [ "$(most c)" -le 2 ]
  verdict "... never more than two on one machine, $(most) at once in all" $?
  [ "$(sort "$LAB/copies" | uniq -c | awk '{print $1}' | tr '\n' ' ')" = "1 1 " ]
  verdict "... and the run folder went to each of the two others once" $?
}

case_4() {
  fresh 0 0 0
  round a 31 1.2000 x.yaml
  round b 32 1.1000 x.yaml
  round b 33 1.3000 x.yaml
  round c 34 0.5000 x.yaml
  until_ 60 lines 1 2 1 && until_ 30 asks a "31 31 " && until_ 30 asks b "32 32 " && until_ 30 asks c "34 34 "
  verdict "only the first of a machine's line asks: $(askers b)" $?
  # 33 is the last on its machine, and is put first on the home machine while it waits.
  echo 33 > "$LAB/a/ci/queue/priority"
  until_ 30 asks b "33 33 "
  verdict "... and the priority file of the home machine is read there too: $(askers b)" $?
  places c 1
  until_ 90 gated 31 32 33 34
  verdict "four rounds on three machines wait for one place: all end" $?
  order="$(awk '$2 == "start" {print $3}' "$LAB/log" | tr '\n' ' ')"
  [ "$order" = "33 34 32 31 " ]
  verdict "... the priority file first, then the repair, then by age: $order" $?
}

case_5() { # b does not answer any more, and a stop does not get through to it.
  fresh 0 1 0
  echo hold > "$LAB/work/41-x"
  round a 41 1.1 x.yaml
  until_ 30 started ' start 41 x.yaml b'
  verdict "a workflow of a round on a runs on b" $?
  : > "$LAB/b/deaf"
  : > "$LAB/b/down"
  echo 1 > "$LAB/work/41-x"
  sleep 5
  places c 1
  until_ 60 gated 41
  verdict "b is lost: the round ends" $?
  [ "$(results 41)" = "c " ] && ! grep -q ' end 41 x.yaml b' "$LAB/log"
  verdict "... with one result, of c, while the one on b still runs: $(results 41)" $?
  : > "$LAB/work/go"
  until_ 60 started ' end 41 x.yaml b'
  [ "$(cut -f2 "$LAB/b/runs/41/run-1/results.tsv")" = b ] && [ "$(cut -f2 "$LAB/a/runs/41/run-1/results.tsv")" = c ]
  verdict "... and the late result of b stays on b" $?
  grep -q '^light-run: x.yaml did not run on b: ' "$LAB/a/runs/41/run-1/out-x.txt"
  verdict "... and the round's output says why it moved" $?
  # The wait on c counts from the round's beginning, not from the second placement.
  awk '$2 == "light" && $3 == "x.yaml" && $4 == 41 && $5 >= 5 {ok = 1} END {exit !ok}' "$LAB/c/ci/queue/admitted.log"
  verdict "... and the time it waited counts from the beginning: $(cut -d' ' -f3- "$LAB/c/ci/queue/admitted.log")" $?
}

case_6() { # b says that it has room, and its queue admits nothing.
  fresh 0 1 0
  # shellcheck disable=SC2016 # the machine's own file
  echo 'case "$0" in *run-workflow.sh) OWNCI_MAX_LIGHT=0 ;; esac' >> "$LAB/b/machine.env"
  export OWNCI_TURN_WAIT=3
  round a 51 1.1 x.yaml
  until_ 60 grep -q 'did not run on b: .*(move 1)' "$LAB/a/runs/51/run-1/out-x.txt" 2> /dev/null
  verdict "a workflow that b does not admit comes back" $?
  [ ! -s "$LAB/log" ]
  verdict "... without having run" $?
  places a 1
  until_ 60 gated 51 && once 1
  verdict "... and runs once, where there is room: $(results 51)" $?
  unset OWNCI_TURN_WAIT
}

case_7() {
  fresh 1 0 0
  : > "$LAB/a/ci/lacks-x.yaml"
  round a 61 1.1 x.yaml
  until_ 60 grep -q '^light-run: x.yaml did not run on a: ' "$LAB/a/runs/61/run-1/out-x.txt" 2> /dev/null
  verdict "a does not have a secret file of x.yaml: it waits for another machine" $?
  round a 62 1.2 y.yaml
  until_ 60 started ' end 62 y.yaml a'
  verdict "... and holds nobody back: y.yaml runs on a" $?
  places b 1
  until_ 60 gated 61 62 && once 2 && grep -q 'x.yaml.b' "$LAB/a/runs/61/run-1/gate"
  verdict "... x.yaml runs on b" $?
}

case_8() { # a is away; a round of b goes on as every round did before.
  fresh 0 5 5
  : > "$LAB/a/down"
  for w in v w x y z; do echo 8 > "$LAB/work/71-$w"; done
  export OWNCI_PARALLEL=2
  round b 71 1.1 v.yaml w.yaml x.yaml y.yaml z.yaml
  until_ 90 gated 71 && once 5 && [ "$(results 71 | wc -w)" -eq 5 ]
  verdict "the home machine is away: a round of b ends, each of its workflows ran once" $?
  [ "$(most)" -le 2 ] && [ "$(grep -l "its round's own way" "$LAB/b/runs/71/run-1/"out-* | wc -l)" -eq 5 ]
  verdict "... in the old way, at most OWNCI_PARALLEL at once ($(most))" $?
  rm "$LAB/a/down"
  touch -d '2 minutes ago' "$LAB/b/ci/queue/any.away"
  round b 72 1.1 x.yaml
  until_ 60 gated 72 && grep -q '^light-run: x.yaml goes to [bc] after .*(number ' "$LAB/b/runs/72/run-1/out-x.txt"
  verdict "the home machine is back: the next one goes through the common line" $?
}

case_9() {
  fresh 5 5 5
  rm "$LAB/a/ci/queue/any-machine"
  for w in w x y z; do echo 8 > "$LAB/work/81-$w"; done
  round c 81 1.1 w.yaml x.yaml y.yaml z.yaml
  until_ 90 gated 81 && once 4 && [ "$(most)" -le 2 ]
  verdict "the switch is off: a round runs in the old way, at most OWNCI_PARALLEL at once ($(most))" $?
  [ "$(grep -l "its round's own way (the common line: off)" "$LAB/c/runs/81/run-1/"out-* | wc -l)" -eq 4 ]
  verdict "... and says so" $?
  unset OWNCI_PARALLEL
}

case_10() {
  fresh 0 0 0
  round a 91 1.1 x.yaml
  waits_in_line() { ls "$LAB/a/ci/queue/any/ordinary/"*_x > /dev/null 2>&1; }
  # The process itself, not a subshell of it, which has the same command line.
  is_runner() { tr '\0' ' ' < "/proc/$1/cmdline" | grep -q "^sh $LAB/src/light-run.sh "; }
  runner() {
    for p in /proc/[0-9]*; do
      is_runner "${p#/proc/}" && ! is_runner "$(awk '$1 == "PPid:" {print $2}' "$p/status")" && echo "${p#/proc/}"
    done 2> /dev/null
  }
  until_ 20 waits_in_line
  kill -TERM "$(runner)"
  until_ 20 gated 91 && [ ! -s "$LAB/log" ] && ! waits_in_line && grep -q 'end   x.yaml stopped' "$LAB/a/runs/91/run-1/round.txt"
  verdict "a stop while it waits: it leaves the line and nothing runs" $?
  echo 60 > "$LAB/work/92-x"
  round a 92 1.1 x.yaml
  places b 1
  until_ 40 started ' start 92 x.yaml b'
  kill -TERM "$(runner)"
  until_ 30 gated 92 && started ' stop 92 x.yaml b' && once 1 && grep -q 'end   x.yaml stopped' "$LAB/a/runs/92/run-1/round.txt"
  verdict "a stop while it runs on b: it is stopped there and runs nowhere else" $?
  echo 60 > "$LAB/work/93-x"
  round a 93 1.1 x.yaml
  until_ 40 started ' start 93 x.yaml b'
  places c 1
  kill -TERM "-$(cat "$LAB"/b/units/ownci-wf-93-*.group)"
  until_ 30 gated 93 && once 2 && grep -q 'end   x.yaml stopped' "$LAB/a/runs/93/run-1/round.txt"
  verdict "stopped on b by somebody: it is not started again" $?
}

case_11() {
  ! grep -l -E 'light-run|pick-light|ownci turn|OWNCI_TURN' "$here/run-push.sh" "$here/run-main.sh"
  verdict "run-push.sh and run-main.sh do not use the common line" $?
}

case_12() {
  fresh 0 0 0
  now="$(date +%s)"
  ago() { echo "$(((now - $1) * 1000)) $2 x.yaml 1 $3"; }
  # Ten light ones of the last hour, on two machines: 10, 20 ... 100 s.
  for s in 100 20 90 40 50; do ago 60 light "$s"; done > "$LAB/a/ci/queue/admitted.log"
  for s in 60 70 80 30 10; do ago 3000 light "$s"; done > "$LAB/b/ci/queue/admitted.log"
  # Not counted: a push, a line of an older release, one of two hours ago.
  { ago 60 light -; echo "$((now * 1000)) light x.yaml"; ago 7200 light 9999; } >> "$LAB/b/ci/queue/admitted.log"
  # ... and a place that was given up again.
  { ago 60 light 8888; ago 59 light back; } >> "$LAB/b/ci/queue/admitted.log"
  ago 60 host 700 > "$LAB/c/ci/queue/admitted.log"
  told="$(on a sh "$LAB/src/wait-times.sh" 1)"
  [ $? -eq 0 ] && [ "$told" = "light: 10 started, ready to started: median 50 s, 90 % within 90 s
host: 1 started, ready to started: median 700 s, 90 % within 700 s" ]
  verdict "the time from ready to started, of all machines: $told" $?
  : > "$LAB/b/down"
  ! told="$(on a sh "$LAB/src/wait-times.sh" 1)" && [ "$(echo "$told" | tail -n 1)" = "no answer from b" ]
  verdict "... and a machine that does not answer is named: $(echo "$told" | tail -n 1)" $?
}

case_13() {
  fresh 0 1 0
  for w in x y z; do echo hold > "$LAB/work/95-$w"; done
  round a 95 1.1 x.yaml y.yaml z.yaml
  until_ 60 started ' start 95 ' 1
  : > "$LAB/b/unsteady"
  places b 2
  until_ 60 started ' start 95 ' 2 && [ "$(wc -l < "$LAB/copies")" -eq 1 ]
  verdict "a connection fails while a workflow runs on b: the run folder is not copied there again" $?
  rm -rf "$LAB/b/runs/95/run-1/src"
  places b 3
  until_ 60 grep -q 'did not run on b' "$LAB"/a/runs/95/run-1/out-*.txt
  places c 1
  until_ 60 started ' start 95 ' 3
  : > "$LAB/work/go"
  until_ 60 gated 95 && [ "$(results 95)" = "b b c " ] && once 3
  verdict "... and when the folder is gone there, the next workflow runs on c" $?
}

# order <pull request>: its workflows in the order in which they started.
order() { sort -n "$LAB/log" | awk -v p="$1" '$2 == "start" && $3 == p {sub(/\.yaml$/, "", $4); printf "%s ", $4}'; }
# in_folder <folder> <how many>: so many files are there.
in_folder() { [ "$(find "$1" -type f 2> /dev/null | wc -l)" -eq "$2" ]; }

case_14() {
  lengths() { printf 'v.yaml 5\nw.yaml 700\nx.yaml 90\n' > "$LAB/$1/ci/queue/lengths"; }
  # Nobody has room until all wait: then the order does not depend on which process is there first.
  fresh 0 0 0
  lengths a
  echo red > "$LAB/work/96-x"
  round a 96 1.1 q.yaml r.yaml s.yaml t.yaml v.yaml w.yaml x.yaml y.yaml
  until_ 60 in_folder "$LAB/a/runs/96/run-1/.line-ordinary" 8
  sleep 3
  # The first of them, and at most some that came before it.
  n="$(find "$LAB/a/ci/queue/any/ordinary" -type f | wc -l)"
  [ "$n" -ge 1 ] && [ "$n" -lt 8 ]
  verdict "a round of eight does not stand in its machine's line as a whole: $n" $?
  places a 1
  until_ 90 gated 96 && [ "$(order 96)" = "q r s t y w x v " ]
  verdict "the unknown workflows first, then the longest: $(order 96)" $?
  awk '{l[$1] = $2} END {exit !(NR == 8 && l["x.yaml"] == 90 && l["w.yaml"] < 60 && l["v.yaml"] < 60 && ("y.yaml" in l))}' "$LAB/a/ci/queue/lengths"
  verdict "... the run times of the green ones are kept, a red one changes nothing: $(paste -s -d' ' "$LAB/a/ci/queue/lengths")" $?

  # Two machines ask for the one place of a third at the same moment.
  fresh 0 0 0
  lengths a
  lengths b
  round a 97 1.1 v.yaml w.yaml
  round b 98 1.2 v.yaml w.yaml
  until_ 60 in_folder "$LAB/a/runs/97/run-1/.line-ordinary" 2
  until_ 60 in_folder "$LAB/b/runs/98/run-1/.line-ordinary" 2
  places c 1
  until_ 90 gated 97 98 && once 4 && [ "$(order 97)$(order 98)" = "w v w v " ] && [ "$(sort -n "$LAB/log" | awk '$2 == "start" {print $3; exit}')" = 97 ]
  verdict "two machines ask at once: each workflow runs once, the older round first, its longest first" $?

  # A long one that comes back after a short one of its round went on: the short one started first here.
  fresh 0 0 0
  r="$LAB/a/runs/99/run-1"
  mkdir -p "$r/src"
  printf 'PR=99\nHEAD_SHA=0123456789abcdef\n' > "$r/head.env"
  printf 'w.yaml\nv.yaml\n' > "$r/light-workflows.txt"
  : > "$r/results.tsv"
  for w in v w; do
    OWNCI_PRIORITY=1.1 on a setsid sh "$LAB/src/light-run.sh" "$r" "$w.yaml" 1 > "$r/out-$w.txt" 2>&1 < /dev/null &
    rounds="$rounds $!"
    until_ 60 grep -q "_$w\$" "$LAB/asked"
    [ "$w" = w ] || until_ 60 in_folder "$LAB/a/ci/queue/any/ordinary" 1
  done
  places a 1
  until_ 60 started ' end 99 ' 2 && [ "$(order 99)" = "w v " ]
  verdict "a long one that comes back goes before the short one that went ahead: $(order 99)" $?

  # The switch is off: the round's own way, one queue (a workflow there knows its machine's limits from its start).
  fresh 1 0 0
  : > "$LAB/a/ci/queue/drain"
  rm "$LAB/a/ci/queue/any-machine" "$LAB/b/ci/.installed" "$LAB/c/ci/.installed"
  lengths a
  round a 100 1.1 v.yaml w.yaml x.yaml y.yaml
  until_ 60 in_folder "$LAB/a/ci/queue/light" 4
  rm "$LAB/a/ci/queue/drain"
  until_ 90 gated 100 && [ "$(order 100)" = "y w x v " ]
  verdict "the switch is off: the same order: $(order 100)" $?

  # The sort fails (a full disk): no workflow is lost.
  fresh 2 0 0
  : > "$LAB/a/sort-fails"
  round a 101 1.1 x.yaml y.yaml
  until_ 60 gated 101 && [ "$(results 101)" = "a a " ]
  verdict "the order cannot be made: every workflow runs all the same: $(results 101)" $?
}

# needs <machine> <pull request>: the workflows s, k and n of a round there need the service containers, kind, and
# the container name db.
needs() {
  d="$LAB/$1/runs/$2/run-1/src/.github/workflows"
  mkdir -p "$d"
  printf 'jobs:\n  j:\n    services:\n' > "$d/s.yaml"
  echo '      - run: kind create cluster' > "$d/k.yaml"
  echo '      - run: docker run --name db x' > "$d/n.yaml"
}
case_15() {
  fresh 4 0 0
  for w in s k n; do echo hold > "$LAB/work/111-$w"; done
  needs a 111
  needs a 112
  round a 111 1.1 k.yaml n.yaml s.yaml
  until_ 60 started ' start 111 ' 3
  round a 112 1.2 k.yaml n.yaml s.yaml
  gave_up() { [ "$(cat "$LAB/a/runs/112/run-1/"out-*.txt 2> /dev/null | grep -c 'gives its place up on a')" -eq 3 ]; }
  until_ 90 gave_up
  verdict "what they need is taken on a: three workflows give their places up" $?
  round a 113 1.3 x.yaml
  until_ 60 gated 113 && ! started ' start 112 ' 1
  verdict "... and one that needs nothing takes the place" $?
  places b 3
  until_ 90 gated 112 && [ "$(results 112)" = "b b b " ] && ! started ' end 111 ' 1
  verdict "... they run on b, while the others still run on a: $(results 112)" $?
  awk '$4 == 112 {n[$5 == "back"]++} END {exit !(n[0] == 3 && n[1] == 3)}' "$LAB/a/ci/queue/admitted.log"
  verdict "... and each admission on a is taken back" $?
  : > "$LAB/work/go"
  until_ 60 gated 111

  # No other machine: the second one waits on this one.
  fresh 4 0 0
  rm "$LAB/b/ci/.installed" "$LAB/c/ci/.installed"
  echo hold > "$LAB/work/114-s"
  needs a 114
  needs a 115
  round a 114 1.1 s.yaml
  until_ 60 started ' start 114 '
  round a 115 1.2 s.yaml
  until_ 60 grep -q -s "its round's own way (no machine is left" "$LAB/a/runs/115/run-1/out-s.txt" && sleep 5 && ! started ' start 115 '
  verdict "no other machine is left: it waits on a" $?
  # shellcheck disable=SC2012 # the names are process ids
  [ "$(ls "$LAB/a/ci/queue/running" | wc -l)" -eq 1 ]
  verdict "... without one of its places" $?
  : > "$LAB/work/go"
  until_ 60 gated 114 115 && once 2 && [ "$(most)" -eq 1 ]
  verdict "... and runs there after the first" $?
}

case_16() {
  export OWNCI_PARALLEL=1
  # c takes no part, so a workflow that waited five minutes goes its round's own way (turnMixed).
  fresh 1 1 1
  printf 'a\nb\n' > "$LAB/a/ci/queue/any-machine"
  : > "$LAB/work/late-0000121"
  for w in x y; do echo hold > "$LAB/work/121-$w"; done
  # y asks when x runs in the round's one own place, and then leaves the line of its machine.
  : > "$LAB/work/hold-121-y-0"
  round a 121 1.1 x.yaml y.yaml
  until_ 60 started ' start 121 x.yaml '
  rm "$LAB/work/hold-121-y-0"
  until_ 60 grep -q '_0000121_.*_y$' "$LAB/asked" && until_ 60 lines 0 0 0
  round a 122 1.2 z.yaml
  until_ 60 gated 122 && ! started ' start 121 y.yaml '
  verdict "a workflow waited too long and waits for its round's one own place: a younger round goes on" $?
  : > "$LAB/work/go"
  until_ 60 gated 121 && once 3
  verdict "... and it runs after the first of its round" $?

  # b says that it has room, and admits nothing that comes from the common line.
  fresh 0 2 0
  # shellcheck disable=SC2016 # the machine's own file
  echo 'case "$0" in *run-workflow.sh) OWNCI_MAX_LIGHT=0 ;; esac' >> "$LAB/b/machine.env"
  export OWNCI_TURN_WAIT=3 OWNCI_TURN_MOVES=1
  # After its move y waits until x has the round's one own place, and x keeps it.
  : > "$LAB/work/hold-123-y-1"
  echo hold > "$LAB/work/123-x"
  round a 123 1.1 x.yaml y.yaml
  moved() { [ "$(cat "$LAB/a/runs/123/run-1/"out-*.txt 2> /dev/null | grep -c '(move 1)$')" -eq 2 ]; }
  until_ 90 moved
  until_ 60 grep -q "its round's own way" "$LAB/a/runs/123/run-1/out-x.txt"
  rm "$LAB/work/hold-123-y-1"
  # The first of them stands in the queue of one of the three.
  for m in a b c; do places "$m" 1; done
  round a 124 1.2 z.yaml
  until_ 60 gated 124 && ! started ' start 123 y.yaml '
  verdict "the same after OWNCI_TURN_MOVES moves" $?
  unset OWNCI_PARALLEL OWNCI_TURN_WAIT OWNCI_TURN_MOVES
}

case_17() {
  fresh 1 1 1
  echo 77 > "$LAB/work/125-x"
  echo 78 > "$LAB/work/125-y"
  round a 125 1.1 x.yaml y.yaml
  until_ 90 gated 125 && once 2 && [ "$(grep -c 'end   .* failed$' "$LAB/a/runs/125/run-1/round.txt")" -eq 2 ]
  verdict "a workflow that ends with 77 or 78 by itself runs once and has failed" $?

  # a takes nothing for a while, so any other machine is the better one for pick-light.sh.
  fresh 1 1 1
  : > "$LAB/a/ci/queue/drain"
  : > "$LAB/b/ci/lacks-x.yaml"
  : > "$LAB/c/ci/lacks-x.yaml"
  export OWNCI_TURN_MOVES=1
  round a 126 1.1 x.yaml
  until_ 60 grep -q -s "its round's own way" "$LAB/a/runs/126/run-1/out-x.txt"
  rm "$LAB/a/ci/queue/drain"
  until_ 60 gated 126 && once 1 && [ "$(results 126)" = "a " ]
  verdict "a machine was given up: the round's own way is the round's machine: $(results 126)" $?
  unset OWNCI_TURN_MOVES
}

[ $# -gt 0 ] || set -- 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17
for n in "$@"; do "case_$n"; done
[ "$rc" -eq 0 ] && echo "test-any-machine: all as it must be" || echo "test-any-machine: FAILED"
exit "$rc"
