#!/bin/sh
# test-queue.sh: ten light workflows ask the queue of one machine at the same moment (queue.sh,
# with a scratch queue folder and a stand-in for docker); they must start one at a time, at least
# OWNCI_LIGHT_GAP seconds apart: the starts the queue records ($QD/admitted.log, under its
# admission lock). Twice: through the queue's order (wait_turn), and with every asker calling
# admit at once, as if each took itself for the first (only the lock keeps them apart). Then the
# two admission rules of 17 December: (a) an install whose ticket has waited OWNCI_HOST_MAX_WAIT
# (1200) seconds starts while light tickets wait, a younger one does not; (b) while a heavy
# workflow (heavy-workflows.txt) runs, a light workflow starts though a ticket of a heavy workflow
# waits before it; and (c) an install waits in the same way for a light workflow of the common line of
# all machines that found no room here in the last 30 seconds. And (d) the load limit is twice the
# machine's cores and the light workflows at once are half of them, unless its machine.env names a number, for its own queue and for its answer to the common line
# (pick-light.sh -probe) alike. Then the locks of a machine: (e) a workflow
# that waits for one holds no place meanwhile, and of two that wait the one with the better rank gets it,
# though the other came first; (f) which workflow files need the lock of the browser port.
# Prints each start; exits 1 on any failure. Takes about twenty gaps: the test's
# gap is 3 s (at the runners' 10 s it took over 200 s and was taken for a hang under a 120 s
# limit), and the askers have 30 gaps, so an asker the queue never admits fails the test
# instead of hanging it. Run it on a machine of the runner (it needs flock and GNU date).
set -u
here="$(cd "$(dirname "$0")" && pwd)"
gap="${OWNCI_LIGHT_GAP:-3}"
if [ "${1:-}" = ask ]; then
  # One asker: a workflow of its own process, as run-workflow.sh is.
  QD="$2"
  HOST_LOCK="$QD/host.lock"
  mode=light PR=1 wf="w$3.yaml" EVENT=pull_request heavy_others=""
  q="$QD/light"
  ticket="$q/1.0_0000001_$$_w$3"
  : > "$ticket"
  docker() { :; }
  # shellcheck source=queue.sh
  . "$here/queue.sh"
  if [ "$4" = order ]; then
    wait_turn
  else
    until admit; do sleep 0.1; done
    rm -f "$ticket"
  fi
  exit 0
fi
if [ "${1:-}" = host ]; then
  # One install asker whose ticket was written <age> seconds ago: exits 0 when it is admitted.
  QD="$2"
  # shellcheck disable=SC2034 # queue.sh reads them
  HOST_LOCK="$QD/host.lock"
  # shellcheck disable=SC2034
  mode=host PR=1 wf=h.yaml EVENT=pull_request heavy_others=""
  q="$QD/host"
  ticket="$q/1.0_0000001_$$_h"
  touch -d "@$(($(date +%s) - $3))" "$ticket"
  # shellcheck source=queue.sh
  . "$here/queue.sh"
  if admit; then exit 0; fi
  exit 1
fi
if [ "${1:-}" = light ]; then
  # One light asker on a machine of its own files, as run-workflow.sh reads them: exits 0 when admitted.
  QD="$OWNCI_CI/queue"
  # shellcheck disable=SC2034 # queue.sh reads them
  HOST_LOCK="$OWNCI_CI/host.lock"
  # shellcheck disable=SC2034
  mode=light PR=1 wf=l.yaml EVENT=pull_request heavy_others="" q="$QD/light" ticket=""
  # shellcheck source=/dev/null
  . "$OWNCI_MACHINE_ENV"
  # shellcheck source=queue.sh
  . "$here/queue.sh"
  if admit; then exit 0; fi
  exit 1
fi
if [ "${1:-}" = lock ]; then
  # One workflow that was admitted and needs the lock: <queue folder> <rank> <name>. It says when it has
  # the lock, whether its place is back, and ends.
  QD="$2"
  # shellcheck disable=SC2034 # queue.sh reads them
  mode=light PR=1 wf="$4.yaml" ticket="$QD/light/$3_0000001_$$_$4"
  elsewhere() { :; }
  # shellcheck source=queue.sh
  . "$here/queue.sh"
  : > "$QD/running/$$"
  wait_lock port-5173 "the port 5173" lock_folder "$QD/port-5173.d"
  if [ -e "$QD/running/$$" ]; then echo "$4 placed"; else echo "$4 without a place"; fi >> "$QD/got"
  rm -rf "$QD/running/$$" "$QD/port-5173.d"
  exit 0
fi
check() { # <queue folder> <what>
  awk '{print $1, $3}' "$1/admitted.log" | sort -n | awk -v gap="$gap" -v what="$2" '
    { printf "%s: start %s at +%.3f s\n", what, $2, (NR == 1 ? 0 : ($1 - t0) / 1000) }
    NR == 1 { t0 = $1 }
    NR > 1 && $1 - prev < gap * 1000 { bad = 1; printf "  %s started %.3f s after the one before it\n", $2, ($1 - prev) / 1000 }
    { prev = $1; n++ }
    END { if (n != 10) { print "only " n " of 10 started"; exit 1 } exit bad }'
}
export OWNCI_LIGHT_GAP="$gap" OWNCI_MAX_LOAD=100000 OWNCI_MIN_FREE_GB=0 OWNCI_MAX_LIGHT=100 OWNCI_MAX_JOBS=100000
unset OWNCI_HOST_MAX_WAIT
rc=0
for how in order race; do
  QD="$(mktemp -d)"
  mkdir -p "$QD/light" "$QD/running" "$QD/heavy"
  : > "$QD/admitted.log"
  pids=""
  i=0
  while [ "$i" -lt 10 ]; do
    i=$((i + 1))
    sh "$0" ask "$QD" "$i" "$how" 2> /dev/null &
    pids="$pids $!"
  done
  n=0
  until [ "$(wc -l < "$QD/admitted.log")" -ge 10 ] || [ "$n" -ge $((gap * 30)) ]; do
    sleep 1
    n=$((n + 1))
  done
  # shellcheck disable=SC2086 # one process id per word
  kill $pids 2> /dev/null
  wait
  check "$QD" "$how" || rc=1
  rm -rf "$QD"
done

# (a) An install waits behind light tickets until its own ticket has waited OWNCI_HOST_MAX_WAIT.
QD="$(mktemp -d)"
mkdir -p "$QD/light" "$QD/running" "$QD/heavy" "$QD/host"
: > "$QD/light/1.0_0000001_$$_w1"
if sh "$0" host "$QD" 60; then
  echo "host: an install whose ticket waited 60 s started while a light ticket waits"
  rc=1
fi
if sh "$0" host "$QD" 1300; then
  echo "host: an install whose ticket waited 1300 s started while a light ticket waits"
else
  echo "host: an install whose ticket waited 1300 s did not start while a light ticket waits"
  rc=1
fi

# (c) No light ticket here, but one of the common line asked for a place a moment ago (light.waits).
rm -f "$QD/light/"*
: > "$QD/light.waits"
if sh "$0" host "$QD" 60; then
  echo "host: an install started while a light workflow of the common line waits for this machine"
  rc=1
fi
touch -d '40 seconds ago' "$QD/light.waits"
if sh "$0" host "$QD" 60; then
  echo "host: an install started when no light workflow of the common line had asked for 40 s"
else
  echo "host: an install did not start though no light workflow of the common line had asked for 40 s"
  rc=1
fi
rm -rf "$QD"

# (b) A heavy workflow runs and a ticket of a heavy workflow waits first in the light queue (this
# process stands in for both): a light workflow behind it starts all the same.
hw="$(awk '$1 !~ /^#/ && NF >= 2 {sub(/\.ya?ml$/, "", $1); print $1; exit}' "$here/heavy-workflows.txt")"
QD="$(mktemp -d)"
mkdir -p "$QD/light" "$QD/running" "$QD/heavy"
echo 6 > "$QD/heavy/$$"
: > "$QD/light/0.5_0000001_$$_$hw"
sh "$0" ask "$QD" 1 order > /dev/null 2>&1 &
asker=$!
n=0
until [ -s "$QD/admitted.log" ] || [ "$n" -ge $((gap * 10)) ]; do
  sleep 0.2
  n=$((n + 1))
done
kill "$asker" 2> /dev/null
wait
if grep -q ' light w1.yaml ' "$QD/admitted.log" 2> /dev/null; then
  echo "heavy: a light workflow started while $hw runs and a ticket of it waits first"
else
  echo "heavy: a light workflow waited behind a ticket of $hw while $hw runs"
  rc=1
fi
rm -rf "$QD"

# (d) The load limit, on a machine whose cores and 1-minute load are $CORES and $LOAD (stand-ins for nproc and
# for awk on /proc/loadavg): the machine's own queue and its answer to the common line say the same.
OWNCI_CI="$(mktemp -d)"
OWNCI_MACHINE_ENV="$OWNCI_CI/machine.env"
mkdir -p "$OWNCI_CI/bin" "$OWNCI_CI/queue/light" "$OWNCI_CI/queue/running" "$OWNCI_CI/queue/heavy"
: > "$OWNCI_CI/.installed"
REAL_AWK="$(command -v awk)"
export OWNCI_CI OWNCI_MACHINE_ENV REAL_AWK
cat > "$OWNCI_CI/bin/awk" << 'EOF'
#!/bin/sh
for last; do :; done
if [ "$last" = /proc/loadavg ]; then
  echo "$LOAD.00 0 0 1/1 1" > "$OWNCI_CI/loadavg"
  n=$#
  while [ "$n" -gt 1 ]; do
    set -- "$@" "$1"
    shift
    n=$((n - 1))
  done
  shift
  exec "$REAL_AWK" "$@" "$OWNCI_CI/loadavg"
fi
exec "$REAL_AWK" "$@"
EOF
printf '#!/bin/sh\necho "$CORES"\n' > "$OWNCI_CI/bin/nproc"
printf '#!/bin/sh\n' > "$OWNCI_CI/bin/docker"
chmod +x "$OWNCI_CI/bin/"*
# at <cores> <load> <yes|no> [limit of machine.env]
at() {
  printf 'OWNCI_MIN_DISK_GB=0\n%s\n' "${4:+OWNCI_MAX_LOAD=$4}" > "$OWNCI_MACHINE_ENV"
  rm -f "$OWNCI_CI/queue/light.last" "$OWNCI_CI/queue/running/"*
  line="$(env -u OWNCI_MAX_LOAD CORES="$1" LOAD="$2" PATH="$OWNCI_CI/bin:$PATH" sh "$here/pick-light.sh" -probe | cut -d' ' -f2)"
  [ "${line:-0}" -gt 0 ] && line=yes || line=no
  own=no
  env -u OWNCI_MAX_LOAD CORES="$1" LOAD="$2" PATH="$OWNCI_CI/bin:$PATH" sh "$0" light && own=yes
  echo "load: $1 cores, load $2, limit of machine.env ${4:-none}: the queue starts one: $own; the common line sees room: $line"
  [ "$own" = "$3" ] && [ "$line" = "$3" ] || { echo "  expected $3 of both"; rc=1; }
}
at 8 15 yes
at 8 16 no
at 16 31 yes
at 16 32 no
at 8 39 yes 40
at 16 20 no 20
# number <cores> <light workflows at once> [limit of machine.env]: with one less running there is room for one,
# with that many there is none. The running ones are processes of this test.
sleepers=""
for _ in 1 2 3 4 5 6 7 8 9; do
  sleep 300 &
  sleepers="$sleepers $!"
done
number() {
  printf 'OWNCI_MIN_DISK_GB=0\n%s\n' "${3:+OWNCI_MAX_LIGHT=$3}" > "$OWNCI_MACHINE_ENV"
  for n in $(($2 - 1)) "$2"; do
    rm -f "$OWNCI_CI/queue/light.last" "$OWNCI_CI/queue/running/"*
    i=0
    for p in $sleepers; do
      [ "$i" -lt "$n" ] || break
      : > "$OWNCI_CI/queue/running/$p"
      i=$((i + 1))
    done
    line="$(env -u OWNCI_MAX_LIGHT CORES="$1" LOAD=0 PATH="$OWNCI_CI/bin:$PATH" sh "$here/pick-light.sh" -probe | cut -d' ' -f2)"
    own=0
    env -u OWNCI_MAX_LIGHT CORES="$1" LOAD=0 PATH="$OWNCI_CI/bin:$PATH" sh "$0" light && own=1
    echo "number: $1 cores, $n run, limit of machine.env ${3:-none}: the queue starts $own; the common line sees $line places"
    [ "$own" = $(($2 - n)) ] && [ "$line" = $(($2 - n)) ] || { echo "  expected $(($2 - n)) of both"; rc=1; }
  done
}
number 16 8
number 8 4
number 2 2
number 8 6 6
number 16 3 3
echo "number: while a heavy workflow runs that allows 6 others"
echo 6 > "$OWNCI_CI/queue/heavy/$$"
number 8 4
number 16 7
rm -f "$OWNCI_CI/queue/heavy/$$"
echo "number: beside an install"
exec 9> "$OWNCI_CI/host.lock"
flock 9
number 8 4
number 16 6
exec 9>&-
# shellcheck disable=SC2086 # one process id per word
kill $sleepers
rm -rf "$OWNCI_CI"

# (e) This process holds the lock; a workflow of low rank waits for it first, then one of high rank.
QD="$(mktemp -d)"
mkdir -p "$QD/light" "$QD/running" "$QD/port-5173.d"
echo "$$" > "$QD/port-5173.d/pid"
: > "$QD/got"
said() { # <name>: it has said that it waits.
  n=0
  until grep -q 'waits for the port 5173' "$QD/$1.txt" 2> /dev/null || [ "$n" -ge 50 ]; do
    sleep 0.2
    n=$((n + 1))
  done
}
sh "$0" lock "$QD" 1.2 low > "$QD/low.txt" 2>&1 &
low=$!
said low
sh "$0" lock "$QD" 0.5 high > "$QD/high.txt" 2>&1 &
high=$!
said high
sleep 1
# shellcheck disable=SC2012 # the names are process ids
running="$(ls "$QD/running" | wc -l)"
if [ "$running" -eq 0 ] && [ ! -s "$QD/got" ]; then
  echo "lock: two workflows wait for a lock and hold no place"
else
  echo "lock: a workflow that waits for a lock holds a place: $running running, got: $(cat "$QD/got")"
  rc=1
fi
rm -rf "$QD/port-5173.d"
n=0
until [ "$(wc -l < "$QD/got")" -ge 2 ] || [ "$n" -ge 100 ]; do
  sleep 0.2
  n=$((n + 1))
done
kill "$low" "$high" 2> /dev/null
wait
if [ "$(paste -s -d, "$QD/got")" = "high placed,low placed" ]; then
  echo "lock: the better rank got it first, though it came second, and each had its place back"
else
  echo "lock: the better rank must get it first, each with its place back; got: $(paste -s -d, "$QD/got")"
  rc=1
fi
# A lock whose holder is gone is free.
mkdir -p "$QD/port-5173.d"
echo 99999999 > "$QD/port-5173.d/pid"
: > "$QD/got"
timeout 20 sh "$0" lock "$QD" 1.2 next > /dev/null 2>&1
if grep -q '^next placed$' "$QD/got"; then echo "lock: a lock whose holder is gone is taken"; else
  echo "lock: a lock whose holder is gone was not taken"
  rc=1
fi

# (f) The ports of a workflow file, by the two lines of run-workflow.sh itself.
sed -n '/^ports=/,/^if grep .*5173/p' "$here/run-workflow.sh" > "$QD/ports.sh"
ports_are() { # <workflow file> <the ports it needs a lock for>
  # shellcheck disable=SC2034 # the lines of run-workflow.sh read it
  file="$1"
  # shellcheck source=/dev/null
  . "$QD/ports.sh"
  ports="$(printf '%s' "$ports" | paste -s -d, -)"
  if [ "$ports" = "$2" ]; then echo "ports: ${1##*/} needs ${2:-none}"; else
    echo "ports: ${1##*/} needs ${ports:-none}, not ${2:-none}"
    rc=1
  fi
}
line() { printf 'jobs:\n  j:\n    steps:\n      %s\n' "$2" > "$QD/$1.yaml"; }
line unit '- run: npx vitest run && npx vite build && npm run build && npm test'
line installs '- run: npm install playwright@1.59.1 && npx playwright install chromium'
line comment '# run: npx playwright test, after npm run dev'
line invite '- run: ./invite-check.sh'
line browser '- run: npx playwright test e2e/a.spec.ts'
line dev '- run: nohup npm run dev &'
line preview '- run: npx vite preview'
line literal '- run: curl http://localhost:5173/ http://127.0.0.1:4321/'
for f in unit installs comment invite; do ports_are "$QD/$f.yaml" ""; done
for f in browser dev preview; do ports_are "$QD/$f.yaml" 5173; done
ports_are "$QD/literal.yaml" 4321,5173
rm -rf "$QD"
[ "$rc" -eq 0 ] && echo "test-queue: 10 starts each way, each at least $gap s after the one before it; host, heavy, load and number admission, locks and ports as above" || echo "test-queue: FAILED"
exit "$rc"
