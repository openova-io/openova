#!/bin/sh
# end-run.sh <pid of run-pr.sh> <head sha> <description>
# Ends one run of a pull request head by its own process tree (the pid and its descendants,
# never a name pattern): the run-workflow.sh processes first (their trap removes the job
# containers of their run), then the rest. Every status of the head that is still pending
# becomes error with the description (for example "timed out on the runner"); the logs stay.
set -u
pid="$1"
sha="$2"
desc="$3"
REPO="${OWNCI_REPO:-openova-io/openova}"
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
curl -fsS -H @/root/.config/ownci/auth.header "https://api.github.com/repos/$REPO/commits/$sha/status?per_page=100" |
  jq -r '.statuses[] | select(.state == "pending") | .context' | while read -r ctx; do
    [ "$ctx" = ci-gate ] && continue
    ownci status -repo "$REPO" -sha "$sha" -context "$ctx" -state error -description "$desc"
  done
ownci gate -repo "$REPO" -sha "$sha" | tail -n 1
