#!/bin/sh
# end-run.sh <pid of run-pr.sh> <head sha> <description>
# Ends one run of a pull request head by its own process tree (the pid and its descendants,
# never a name pattern): the run-workflow.sh processes first (their trap removes the job
# containers of their run), then the rest. The logs stay. Which statuses end is told by the run's
# folder, <work>/run-<time>-<pid> (run-pr.sh):
#   - the timer's run (<state>/<pr>/<head>/): every status of the head that is still pending
#     becomes error with the description (for example "timed out on the runner"), but a status of
#     a start by hand ("started by hand: ...", its own run, dispatch.sh) and the timer's "needs a
#     start by hand (...)", which stay as they are;
#   - a start by hand's own run (<state>/hand/<pr>-<head>/, dispatch_work): each status of its
#     selection (a matrix job's: each of its combinations) that still reads "started by hand:
#     ..." and pending becomes error "ended by hand: <description>". That is no longer a start
#     by hand's status (ownci isHand): ci-gate counts a
#     job the change requires as needing a start by hand again, and the timer's next run writes its
#     command again (ownci status -keep-hand keeps only a start by hand's). The timer's statuses stay.
# Then ci-gate is posted with the hand rule, as the run's own paths post it: a start by hand's with
# every context of the head's pull_request selection (dispatch_gate), the timer's with its hand.tsv
# and its install checks left out (hand_gate). With no folder of the run, ci-gate is not posted.
# OWNCI_STATE (/var/lib/ci), OWNCI_API_URL and OWNCI_AUTH_HEADER are set only by the tests.
set -u
pid="$1"
sha="$2"
desc="$3"
REPO="${OWNCI_REPO:-openova-io/openova}"
here="$(cd "$(dirname "$0")" && pwd)"
ST="${OWNCI_STATE:-/var/lib/ci}"
# shellcheck source=dispatch.sh
. "$here/dispatch.sh"
# The run folder of the pid, the newest when a pid came round again (globs sort by name: time).
hrun=""
for d in "$ST"/hand/*-"$sha"/run-*-"$pid"; do
  [ ! -d "$d" ] || hrun="$d"
done
trun=""
for d in "$ST"/[0-9]*/"$sha"/run-*-"$pid"; do
  [ ! -d "$d" ] || trun="$d"
done
tree() {
  echo "$1"
  for c in $(ps -o pid= --ppid "$1"); do tree "$c"; done
}
pids="$(tree "$pid")"
rw=""
for p in $pids; do
  case "$(tr '\0' ' ' < "/proc/$p/cmdline" 2> /dev/null)" in *run-workflow.sh*) rw="$rw $p" ;; esac
done
# shellcheck disable=SC2086 # lists of pids
[ -z "$rw" ] || kill -TERM $rw 2> /dev/null
n=0
while [ "$n" -lt 30 ]; do
  alive=""
  for p in $rw; do kill -0 "$p" 2> /dev/null && alive="$alive $p"; done
  [ -n "$alive" ] || break
  sleep 2
  n=$((n + 1))
done
for p in $pids; do kill -TERM "$p" 2> /dev/null; done
echo "end-run: ended the run tree of $pid ($(echo "$pids" | wc -w) processes)"
if [ -n "$hrun" ]; then
  # A start by hand's own run: only the contexts of its selection, only while they read as its own.
  # One shell pattern per job, its name standing for itself; a matrix job's (keys, or a name with
  # an expression) also stands for the names of its combinations (ownci contextName): each matrix
  # expression any text, or, when the name holds none, the name and the values in brackets.
  tab="$(printf '\t')"
  # shellcheck disable=SC2016 # the workflow's own expression, literally
  cut -f5,6 "$hrun/selection.tsv" 2> /dev/null | sort -u | while IFS="$tab" read -r jn jk; do
    jp="$(printf '%s\n' "$jn" | sed 's/[][*?\\]/\\&/g')"
    jm="$(printf '%s\n' "$jp" | sed 's/\${{[[:space:]]*matrix\.[A-Za-z0-9_-]*[[:space:]]*}}/*/g')"
    echo "$jp"
    if [ "$jm" != "$jp" ]; then
      echo "$jm"
    elif [ "$jk" != - ]; then
      echo "$jp (*)"
    else
      case "$jn" in *'${{'*) echo "$jp (*)" ;; esac
    fi
  done > "$hrun/ended-contexts.txt"
  ended() {
    while IFS= read -r ep; do
      # shellcheck disable=SC2254 # a pattern of ended-contexts.txt, a glob by intent
      case "$1" in $ep) return 0 ;; esac
    done < "$hrun/ended-contexts.txt"
    return 1
  }
  sel='select(.description // "" | startswith("started by hand: "))'
  edesc="ended by hand: $desc"
else
  sel='select(.description // "" | (startswith("started by hand: ") or startswith("needs a start by hand")) | not)'
  edesc="$desc"
fi
curl -fsS -H @"${OWNCI_AUTH_HEADER:-/root/.config/ownci/auth.header}" "${OWNCI_API_URL:-https://api.github.com}/repos/$REPO/commits/$sha/status?per_page=100&page=1" |
  jq -r ".statuses[] | select(.state == \"pending\") | $sel | .context" | while read -r ctx; do
    [ "$ctx" = ci-gate ] && continue
    if [ -n "$hrun" ] && ! ended "$ctx"; then continue; fi
    ownci status -repo "$REPO" -sha "$sha" -context "$ctx" -state error -description "$edesc"
  done
if [ -n "$hrun" ]; then
  dispatch_gate "$hrun" "$sha" | tail -n 1
elif [ -n "$trun" ]; then
  hand_gate "$sha" "$(gate_exclude "$trun/selection-all.tsv" 2> /dev/null)" "$trun/hand.tsv" | tail -n 1
else
  echo "end-run: no folder of the run $pid of $sha under $ST: ci-gate is not posted (its hand rule needs the run's hand.tsv)"
fi
