#!/bin/sh
# poll.sh - the trigger and the one queue of the runner: ownci-poll.timer starts it every
# 2 minutes, on the first machine (ci-runner-1) only.
#
# It lists the open pull requests of the repository and:
#   - checks only a pull request whose head branch is wp/<ID>, fix/..., plan/update-...,
#     wrong/... or release-key-rotation/... (the runner's own) and that was updated in the last
#     OWNCI_MAX_AGE_DAYS (3) days; every other one is ignored: no run, no status, and a run of
#     it that goes on is stopped (its own systemd units, by their exact names); its old
#     statuses stay as they are;
#   - leaves out a pull request from a fork, and a draft: GitHub's draft flag, a label with
#     "draft" or "wip" in its name, or a title that starts with draft or wip ("[WIP] ...");
#   - puts the pull requests of /var/lib/ci/queue/priority (one number per line, read at every
#     poll) first, in that file's order, before the fix/ rule, installs included
#     (run-workflow.sh orders its queues by the same file); their new heads start at once,
#     beyond OWNCI_MAX_ACTIVE. A pull request the file names is checked whatever its branch or
#     age (not from a fork);
#   - stops the run of an older head of a pull request that has a new head (its systemd unit
#     ownci-run-<pr>-<sha>, on the machine that runs it). As the last work of the poll, after the
#     new runs have started, it marks that old head with one status: its ci-gate becomes error
#     "superseded" (ownci supersede); nothing is written on the new head. What is still to be
#     marked is a file, .supersede-owed in the old head's folder, so a later poll goes on with it;
#   - ends the wait of a job whose try was killed before it had a result, 12 hours after the try
#     began (OWNCI_WAIT_LIMIT, ownci settle): the newest result counts again, or error without one;
#   - starts run-pr.sh for each head that has no run yet, in its own systemd unit, at most
#     OWNCI_MAX_ACTIVE (12) runs at once on each machine, in this order: the priority file,
#     branches fix/, then the oldest pull request first;
#   - starts the second rounds the queue that merges asked for (.again in the head's folder: the main
#     the head will land on, and the workflows whose result does not hold there), and starts that queue
#     itself (ownci merge): it runs after every round too, a poll only makes sure that none is missed.
# It also judges the long tests of main-tests.txt on main, once per batch of merges (ownci main-judge):
# when main moved, or a run of one ended, it starts the next run (unit ownci-main-<test>-<commit>,
# run-main.sh; the test itself runs on the machine where it starts soonest), and starts a cut that
# waited for them.
# Before all of that it shreds the logins of a flight that nobody judged for 72 hours (ownci flight
# expire): a flight and its gate run on this machine, and no workflow may start here for days.
#
# Machines (/etc/ownci/machines, lines "<name> <private address>", "local" for this one; this
# machine alone without the file). A head belongs to ONE machine: its run is there and its gate is
# written there; its light workflows and its host workflows run where there is room
# (pick-light.sh, pick-host.sh). The head goes to the reachable machine with
# the fewest installs, then the fewest runs: so the installs of the priority pull requests,
# taken first, run on different machines at once. ci-runner-1 starts the run on another
# machine over ssh (the key /root/.ssh/ownci_workers, the private network), keeps the scripts,
# ownci and the priority and hold files of the others the same as its own, and copies the logs
# of a run that ended back into /var/lib/ci/<pr>/<sha>/ here (without the checkouts).
# A run that is lost (its machine was rebooted, or is unreachable for OWNCI_LOST_POLLS (3)
# polls) is queued again: its head starts again on a reachable machine. A head counts as
# having a run once /var/lib/ci/<pr>/<sha>/.started exists here; .machine names its machine;
# run-pr.sh writes .done there when it ends. run-pr.sh also claims the head across the machines
# (ownci claim, OWNCI_STARTED_BY=poll): a run of the head that is alive anywhere (one started by
# hand) keeps it, and this start does not run; a lost machine's claim is dropped here.
# When GitHub's budget of the login is spent, the first read says so: the poll then ends 0 with one line
# that names the time of the reset, and stops and starts nothing.
# OWNCI_POLL_DRY=1 prints what it would stop and start and does nothing.
set -eu
here="$(cd "$(dirname "$0")" && pwd)"
REPO="${OWNCI_REPO:-openova-io/openova}"
CI=/var/lib/ci
MAX_ACTIVE="${OWNCI_MAX_ACTIVE:-12}"
MAX_AGE_DAYS="${OWNCI_MAX_AGE_DAYS:-3}"
LOST_POLLS="${OWNCI_LOST_POLLS:-3}"
PRIORITY_FILE=/var/lib/ci/queue/priority
HOLD_FILE=/var/lib/ci/queue/host.hold
MACHINES_FILE=/etc/ownci/machines
WORKER_KEY=/root/.ssh/ownci_workers
HEADER_FILE=/root/.config/ownci/auth.header
TOKEN_FILE=/root/.config/ownci/token
DRY="${OWNCI_POLL_DRY:-}"

log() { printf '%s poll: %s\n' "$(date -u +%H:%M:%S)" "$*"; }

# Before the lock and the API: neither a poll that still runs nor GitHub's silence keeps a login alive.
[ "$DRY" = 1 ] || ownci flight expire || log "old logins of a flight could not be shredded, see above"

mkdir -p "$CI"
exec 9> "$CI/poll.lock"
flock -n 9 || { log "a poll is still running"; exit 0; }

if [ ! -s "$HEADER_FILE" ]; then
  (umask 077 && printf 'Authorization: Bearer %s\n' "$(cat "$TOKEN_FILE")" > "$HEADER_FILE")
fi
api() { curl -fsS --retry 3 -H @"$HEADER_FILE" -H 'Accept: application/vnd.github+json' "https://api.github.com/$1"; }
# first_read <path> <file>: the first read of a poll. A spent budget (403 or 429 with no call remaining, or with
# a time to come back) is no fault of the poll: it ends here, with 0. Each poll until the reset was a
# failed unit otherwise. Every other refusal is a fault, as in api (22, as curl -f ends).
first_read() {
  code="$(curl -sS --retry 3 --retry-max-time 60 -D "$tmp/head" -o "$2" -w '%{http_code}' -H @"$HEADER_FILE" \
    -H 'Accept: application/vnd.github+json' "https://api.github.com/$1")"
  [ "$code" != 200 ] || return 0
  reset=""
  case "$code" in
    403 | 429)
      reset="$(awk -v now="$(date +%s)" '{sub(/\r$/, ""); k = tolower($1)}
        /^HTTP\// {left = at = after = ""}
        k == "x-ratelimit-remaining:" {left = $2}
        k == "x-ratelimit-reset:" {at = $2}
        k == "retry-after:" {after = $2}
        END {
          if (left == "0" && at ~ /^[0-9]+$/) print at
          else if (after ~ /^[0-9]+$/) print now + after
          else if (left == "0" || after != "") print "unknown"
        }' "$tmp/head")"
      ;;
  esac
  if [ -n "$reset" ]; then
    [ "$reset" = unknown ] || reset="$(date -u -d "@$reset" +%H:%M:%S) UTC"
    log "GitHub's budget of this login is spent (HTTP $code), reset: $reset; this poll starts nothing"
    exit 0
  fi
  log "GitHub refused the list of the pull requests: HTTP $code"
  exit 22
}

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

# The machines: name and address ("local" for this one). A machine whose line has a third
# word "light" runs no head (no install): it runs the light workflows of the others
# (light-remote.sh).
if [ -s "$MACHINES_FILE" ]; then
  awk -v me="$(hostname)" '$1 !~ /^#/ && NF >= 2 {print $1, ($1 == me ? "local" : $2), ($3 == "light" ? "light" : "heads")}' "$MACHINES_FILE" > "$tmp/machines"
else
  echo "$(hostname) local heads" > "$tmp/machines"
fi
SSH="ssh -i $WORKER_KEY -o BatchMode=yes -o ConnectTimeout=8 -o ServerAliveInterval=10"
# on <address> <command>: runs a command on a machine (here when the address is "local").
on() {
  a="$1"
  shift
  if [ "$a" = local ]; then sh -c "$*"; else $SSH "root@$a" "$*"; fi
}
addr_of() { awk -v m="$1" '$1 == m {print $2; exit}' "$tmp/machines"; }

# Which machines answer, and the runs each one has (active units ownci-run-*). The others get
# the scripts, ownci, and the priority and hold files of this machine.
: > "$tmp/up"
while read -r m a role; do
  if [ "$a" != local ]; then
    if ! $SSH "root@$a" true < /dev/null 2> /dev/null; then
      log "machine $m ($a) does not answer"
      continue
    fi
    if $SSH "root@$a" "test -e /var/lib/ci/queue/drain" < /dev/null 2> /dev/null; then
      log "machine $m ($a) is kept free (/var/lib/ci/queue/drain): no head goes there"
      role=drain
    fi
    if ! $SSH "root@$a" "test -f /var/lib/ci/.installed" < /dev/null 2> /dev/null; then
      log "machine $m ($a) answers, but install.sh has not ended there"
      continue
    fi
    if [ "$DRY" != 1 ]; then
      $SSH "root@$a" "mkdir -p /var/lib/ci/queue" < /dev/null || true
      # The scripts and ownci reach the machines only by deploy-runner.sh (both together, by one
      # rename): the poller copies neither, and says when a machine runs another release.
      there="$($SSH "root@$a" "cat /opt/ownci/deployed" < /dev/null 2> /dev/null || true)"
      [ "$there" = "$(cat /opt/ownci/deployed 2> /dev/null)" ] || log "machine $m runs the release ${there:-unknown}, this one $(cat /opt/ownci/deployed 2> /dev/null || echo unknown): run deploy-runner.sh"
      rsync -a -e "$SSH" "$MACHINES_FILE" "root@$a:$MACHINES_FILE" < /dev/null || true
      [ "$role" != heads ] || rsync -a -e "$SSH" "$WORKER_KEY" "root@$a:$WORKER_KEY" < /dev/null || true
      for f in "$PRIORITY_FILE" "$HOLD_FILE"; do
        if [ -f "$f" ]; then rsync -a -e "$SSH" "$f" "root@$a:$f" < /dev/null || true; else $SSH "root@$a" "rm -f '$f'" < /dev/null || true; fi
      done
    fi
  fi
  # Under 40 GB free, the checkouts of the runs that ended go (free-disk.sh): a full disk
  # failed jobs with "No space left on device" on ci-runner-1 (3 December).
  if [ "$DRY" != 1 ]; then
    on "$a" "[ \$(df --output=avail -B1G / | tail -n 1) -ge 40 ] || sh /opt/ownci/src/free-disk.sh" < /dev/null 2> /dev/null | sed "s/^/$m /" || true
  fi
  on "$a" "systemctl list-units 'ownci-run-*' 'ownci-install-*' --state=active --no-legend --plain" < /dev/null 2> /dev/null |
    awk -v m="$m" '{u = $1; sub(/\.service$/, "", u); print m, u}' >> "$tmp/units"
  echo "$m $a $role" >> "$tmp/up"
done < "$tmp/machines"
touch "$tmp/units"
is_up() { awk -v m="$1" '$1 == m {f = 1} END {exit !f}' "$tmp/up"; }
# stop_unit <machine> <unit>: stops one unit of a run on its machine, by its exact name.
stop_unit() {
  a="$(addr_of "$1")"
  [ -n "$a" ] && is_up "$1" || return 0
  on "$a" "systemctl is-active --quiet '$2' && systemctl stop '$2'" < /dev/null || true
}
machine_of() { cat "$CI/$1/$2/.machine" 2> /dev/null || hostname; }

page=1
: > "$tmp/prs.ndjson"
while :; do
  list="repos/$REPO/pulls?state=open&per_page=100&page=$page"
  if [ "$page" -eq 1 ]; then first_read "$list" "$tmp/page.json"; else api "$list" > "$tmp/page.json"; fi
  n="$(jq length "$tmp/page.json")"
  jq -c '.[]' "$tmp/page.json" >> "$tmp/prs.ndjson"
  [ "$n" -eq 100 ] || break
  page=$((page + 1))
done

# The priority file: one pull request number per line, in order.
: > "$tmp/priority"
if [ -f "$PRIORITY_FILE" ]; then
  sed 's/[^0-9]//g; /^$/d' "$PRIORITY_FILE" | awk '!seen[$0]++' > "$tmp/priority"
fi

# number, head sha, branch, creation time (epoch), ok | fork | draft | ignored, priority index
# (0 = not in the priority file)
jq -r --arg repo "$REPO" --argjson since "$(($(date +%s) - MAX_AGE_DAYS * 86400))" \
  --rawfile prio "$tmp/priority" '
  ($prio | split("\n") | map(select(length > 0))) as $p
  | ((.number | tostring) as $n | ($p | index($n))) as $i
  | [.number, .head.sha, .head.ref, (.created_at | fromdateiso8601),
  (if (.head.repo.full_name // "") != $repo then "fork"
   elif $i != null then "ok"
   elif (.head.ref | test("^(wp/|fix/|plan/update-|wrong/|release-key-rotation/)") | not)
     or ((.updated_at | fromdateiso8601) < $since) then "ignored"
   elif .draft
     or ([.labels[].name | ascii_downcase | test("draft|wip")] | any)
     or (.title | ascii_downcase | test("^\\s*\\[?(draft|wip)\\b"))
   then "draft" else "ok" end),
  (if $i == null then 0 else $i + 1 end)] | @tsv' "$tmp/prs.ndjson" > "$tmp/prs.tsv"
log "$(wc -l < "$tmp/prs.tsv") open pull requests: $(awk -F'\t' '$5 == "ok"' "$tmp/prs.tsv" | wc -l) checked ($(awk -F'\t' '$6 > 0' "$tmp/prs.tsv" | wc -l) in the priority file), $(awk -F'\t' '$5 == "ignored"' "$tmp/prs.tsv" | wc -l) ignored (branch or age), $(awk -F'\t' '$5 == "fork"' "$tmp/prs.tsv" | wc -l) from forks, $(awk -F'\t' '$5 == "draft"' "$tmp/prs.tsv" | wc -l) drafts; machines up: $(awk '{print $1}' "$tmp/up" | tr '\n' ' ')"

# A pull request of the priority file that is no longer open (merged or closed) leaves it.
if [ -s "$tmp/priority" ] && [ "$DRY" != 1 ]; then
  cut -f1 "$tmp/prs.tsv" | grep -x -F -f - "$tmp/priority" > "$tmp/priority.open" || true
  if ! cmp -s "$tmp/priority" "$tmp/priority.open"; then
    log "the priority file drops the pull requests no longer open: $(grep -v -x -F -f "$tmp/priority.open" "$tmp/priority" | tr '\n' ' ')"
    cp "$tmp/priority.open" "$PRIORITY_FILE"
    cp "$tmp/priority.open" "$tmp/priority"
  fi
fi
# The priority file holds the others back only while one of its pull requests has a head to
# start or a run going on; once they are all through, the other branches run too (after them).
prio_busy=0
while IFS="$(printf '\t')" read -r pr sha _ _ kind idx; do
  [ "$kind" = ok ] && [ "$idx" != 0 ] || continue
  if [ ! -f "$CI/$pr/$sha/.started" ]; then prio_busy=1; break; fi
  m="$(machine_of "$pr" "$sha")"
  if grep -q -E "^$m ownci-(run|install)-$pr-" "$tmp/units"; then prio_busy=1; break; fi
done < "$tmp/prs.tsv"
[ "$prio_busy" = 1 ] || : > "$tmp/priority-hold"
[ "$prio_busy" = 0 ] || cp "$tmp/priority" "$tmp/priority-hold"

# The install hold (run-workflow.sh) names pull requests; one that is no longer open leaves it,
# and an empty hold is removed: the installs of every pull request start again.
if [ -f "$HOLD_FILE" ]; then
  cut -f1 "$tmp/prs.tsv" | grep -x -F -f - "$HOLD_FILE" > "$HOLD_FILE.new" || true
  if [ -s "$HOLD_FILE.new" ]; then mv "$HOLD_FILE.new" "$HOLD_FILE"; else
    rm -f "$HOLD_FILE" "$HOLD_FILE.new"
    log "the install hold is lifted"
  fi
fi

unit_of() { printf 'ownci-run-%s-%.12s' "$1" "$2"; }

# A run of an ignored pull request that goes on is stopped: its own units, by exact name.
while IFS="$(printf '\t')" read -r pr _ ref _ kind _; do
  [ "$kind" = ignored ] && [ -d "$CI/$pr" ] || continue
  for d in "$CI/$pr"/*/; do
    h="$(basename "$d")"
    m="$(machine_of "$pr" "$h")"
    for u in "$(unit_of "$pr" "$h")" "ownci-install-$pr-$(printf '%.12s' "$h")"; do
      grep -q -x -F "$m $u" "$tmp/units" || continue
      log "pull request $pr ($ref) is not checked (branch or age): stopping $u on $m"
      [ "$DRY" != 1 ] || continue
      stop_unit "$m" "$u"
    done
  done
done < "$tmp/prs.tsv"

# A run of a pull request that is no longer open (merged or closed) is stopped: its units on
# every machine, by exact name (an install of merged 9494 ran for 2.8 hours and held a machine).
for d in "$CI"/[0-9]*/; do
  pr="$(basename "$d")"
  cut -f1 "$tmp/prs.tsv" | grep -q -x -F "$pr" && continue
  for u in $(awk -v p="$pr" '{n = split($2, a, "-"); if (a[3] == p) print $1 " " $2}' "$tmp/units" | tr ' ' ':'); do
    m="${u%%:*}"
    u="${u#*:}"
    log "pull request $pr is no longer open: stopping $u on $m"
    [ "$DRY" != 1 ] || continue
    stop_unit "$m" "$u"
  done
done

# A new head supersedes the run of an older one: its units stop here, which frees the machines. It
# is marked at the end of the poll, after the starts: the marks of 21 old heads in front of the starts let
# no run begin for 17 minutes. .supersede-owed says that the mark is still to be written. The file comes
# before the stop: a later poll finds no unit any more.
while IFS="$(printf '\t')" read -r pr sha _ _ kind _; do
  [ "$kind" != ignored ] || continue
  [ -d "$CI/$pr" ] || continue
  for d in "$CI/$pr"/*/; do
    old="$(basename "$d")"
    [ "$old" != "$sha" ] || continue
    m="$(machine_of "$pr" "$old")"
    h="$CI/$pr/$old"
    for u in "$(unit_of "$pr" "$old")" "ownci-install-$pr-$(printf '%.12s' "$old")"; do
      grep -q -x -F "$m $u" "$tmp/units" || continue
      log "pull request $pr: the head $sha supersedes $old: stopping $u on $m"
      [ "$DRY" != 1 ] || continue
      [ -f "$h/.superseded" ] || echo "$sha" > "$h/.supersede-owed"
      stop_unit "$m" "$u"
    done
    if [ -f "$h/.install-held" ] && [ ! -f "$h/.superseded" ] && [ "$DRY" != 1 ]; then
      echo "$sha" > "$h/.supersede-owed"
    fi
  done
done < "$tmp/prs.tsv"

# The runs on the other machines: one that ended has its logs copied back here; one that is
# lost is queued again.
while IFS="$(printf '\t')" read -r pr sha _ _ kind _; do
  [ "$kind" = ok ] || continue
  h="$CI/$pr/$sha"
  [ -f "$h/.machine" ] && [ -f "$h/.started" ] && [ ! -f "$h/.done" ] || continue
  m="$(cat "$h/.machine")"
  a="$(addr_of "$m")"
  u="$(unit_of "$pr" "$sha")"
  if [ -z "$a" ] || ! is_up "$m"; then
    n=$(($(cat "$h/.unanswered" 2> /dev/null || echo 0) + 1))
    echo "$n" > "$h/.unanswered"
    if [ "$n" -ge "$LOST_POLLS" ] && [ "$DRY" != 1 ]; then
      log "pull request $pr: $m did not answer $n polls: its run of $sha is queued again"
      ownci claim -pr "$pr" -sha "$sha" -machine "$m" -mode drop < /dev/null || log "pull request $pr: the claim of $sha by $m could not be dropped"
      rm -f "$h/.started" "$h/.machine" "$h/.unanswered" "$h/.again" "$h/.again-started"
    fi
    continue
  fi
  rm -f "$h/.unanswered"
  grep -q -x -F "$m $u" "$tmp/units" && continue
  if on "$a" "test -f '$h/.done'" < /dev/null; then
    [ "$DRY" != 1 ] || continue
    if [ "$a" != local ]; then
      # Never over a newer file here (rsync --update): a whole-folder rsync -a put a stale copy over
      # a log a job still wrote (19 December).
      ownci fetch-logs -ssh "$SSH" -from "root@$a" -logdir "$h" < /dev/null || log "pull request $pr: the logs of $sha could not be copied from $m"
    fi
    : > "$h/.done"
    log "pull request $pr: the run of $sha on $m ended; its logs are here"
  elif [ "$DRY" != 1 ]; then
    log "pull request $pr: the run of $sha on $m was lost (its unit is gone without an end): queued again"
    rm -f "$h/.started" "$h/.machine" "$h/.again" "$h/.again-started"
  fi
done < "$tmp/prs.tsv"

# A try that was killed before it had a result (a run started by hand, which nothing queues again)
# leaves its context pending: after OWNCI_WAIT_LIMIT its wait ends and the newest result counts
# (ownci settle, which does nothing where no wait is that old). Not while a run of the head is
# there or its installs are held: those waits are alive (-alive). In both cases a run that was killed
# between its post and its second look may have left an older green over a check that waits or runs: the
# wait is posted again.
while IFS="$(printf '\t')" read -r pr sha _ _ kind _; do
  h="$CI/$pr/$sha"
  [ "$kind" = ok ] && [ -f "$CI/ledger/$sha.tsv" ] && [ "$DRY" != 1 ] || continue
  if [ ! -f "$h/.done" ] || { [ -f "$h/.install-held" ] && [ -f "$HOLD_FILE" ]; } ||
    grep -q -E "^[^ ]+ ownci-(run|install)-$pr-" "$tmp/units"; then
    ownci settle -repo "$REPO" -sha "$sha" -alive < /dev/null \
      || log "pull request $pr: whether an older green stands at a check of $sha that runs could not be seen"
    continue
  fi
  sel=""
  for f in "$h"/run-*/selection-all.tsv; do
    [ ! -f "$f" ] || sel="$f" # the newest run: the folders carry the time
  done
  [ -n "$sel" ] || continue
  ownci settle -repo "$REPO" -sha "$sha" -select "$sel" -limit "${OWNCI_WAIT_LIMIT:-12h}" < /dev/null \
    || log "pull request $pr: a wait of $sha that ended without a result could not be settled"
done < "$tmp/prs.tsv"

# While the priority file names pull requests, nothing else runs: a run of any other pull
# request is stopped (its units, by exact name) and its head queued again, behind them.
if [ -s "$tmp/priority-hold" ]; then
  while IFS="$(printf '\t')" read -r pr sha ref _ kind idx; do
    [ "$kind" = ok ] && [ "$idx" = 0 ] && [ -f "$CI/$pr/$sha/.started" ] || continue
    m="$(machine_of "$pr" "$sha")"
    for u in "$(unit_of "$pr" "$sha")" "ownci-install-$pr-$(printf '%.12s' "$sha")"; do
      grep -q -x -F "$m $u" "$tmp/units" || continue
      log "pull request $pr ($ref) is not in the priority file: stopping $u on $m; its head waits behind the priority file"
      [ "$DRY" != 1 ] || continue
      stop_unit "$m" "$u"
    done
    [ "$DRY" != 1 ] || continue
    if [ ! -f "$CI/$pr/$sha/.done" ] || grep -q -x -F "$m $(unit_of "$pr" "$sha")" "$tmp/units"; then
      rm -f "$CI/$pr/$sha/.started" "$CI/$pr/$sha/.machine" "$CI/$pr/$sha/.done" "$CI/$pr/$sha/.again" "$CI/$pr/$sha/.again-started"
    fi
  done < "$tmp/prs.tsv"
fi

# The queue: the priority file in its order, then fix/, then the oldest. The priority of a run
# (OWNCI_PRIORITY, the start of its queue tickets): 0.0<index> for the priority file,
# 0.<created> for fix/, 1.<created> for the others.
awk -F'\t' -v OFS='\t' '$5 == "ok" {
  if ($6 > 0) print sprintf("0.0%04d", $6), 0, $1, $2, $3
  else print ($3 ~ /^fix\// ? 0 : 1) "." $4, $4, $1, $2, $3 }' "$tmp/prs.tsv" | sort -k1,1 > "$tmp/queue.tsv"

# The load of each machine that answers: its installs (host workflows queued or running,
# run-workflow.sh ... host) and its runs. A head goes to the machine with the fewest runs, then
# the fewest installs: its light workflows (up to OWNCI_MAX_LIGHT at once on a machine) are what a merge
# waits for (the install-after-merge rule: the install runs after them, it is no gate). A head started in this
# poll counts as one install and one run.
: > "$tmp/load"
while read -r m a role; do
  [ "$role" = heads ] || continue
  runs="$(awk -v m="$m" '$1 == m && index($2, "ownci-run-") == 1' "$tmp/units" | wc -l)"
  inst="$(on "$a" "ps -eo args | grep -c '[r]un-workflow.sh .* host [0-9]'" < /dev/null 2> /dev/null | head -n 1)"
  echo "$m ${inst:-0} $runs" >> "$tmp/load"
done < "$tmp/up"
pick() { sort -k3,3n -k2,2n "$tmp/load" | head -n 1; }
bump() { awk -v m="$1" '$1 == m {$2 += 1; $3 += 1} {print}' "$tmp/load" > "$tmp/load.new" && mv "$tmp/load.new" "$tmp/load"; }

# start_run <machine> <priority> <pull request> <head> [<base> <workflow>...]: starts a round in its own
# unit on a machine; with a base, the second round the queue asked for.
start_run() {
  a="$(addr_of "$1")"
  dir="$CI/$3/$4"
  on="$(printf '%s' "${5:-}" | tr -cd '0-9a-f+')"
  u="$(unit_of "$3" "$4")"
  prio="$2"
  p="$3"
  s="$4"
  if [ $# -gt 5 ]; then shift 5; else set --; fi
  on "$a" "mkdir -p '$dir' && rm -f '$dir/.done' && systemd-run --quiet --unit='$u' --collect \
    --property=TimeoutStopSec=180 --property=KillMode=control-group \
    --property=StandardOutput='append:$dir/run-pr.out' --property=StandardError='append:$dir/run-pr.out' \
    --setenv=HOME=/root --setenv=PATH=/usr/local/bin:/usr/local/sbin:/usr/bin:/usr/sbin:/bin:/sbin \
    --setenv=OWNCI_PRIORITY='$prio' --setenv=OWNCI_EXPECT_SHA='$s' --setenv=OWNCI_STARTED_BY=poll --setenv=OWNCI_ON='$on' \
    /bin/sh /opt/ownci/src/run-pr.sh '$p' $*" < /dev/null
}

# The second rounds first, beyond the limit: the queue asks for a few at a time, and what is behind one
# in the queue waits for it. A round of the same head on another main that still runs is stopped.
while IFS="$(printf '\t')" read -r prio _ pr sha ref; do
  h="$CI/$pr/$sha"
  [ -s "$h/.again" ] && [ -f "$h/.started" ] && [ -s "$tmp/load" ] || continue
  [ ! -s "$tmp/priority-hold" ] || [ "${prio#0.0}" != "$prio" ] || continue
  m="$(pick | cut -d ' ' -f 1)"
  u="$(unit_of "$pr" "$sha")"
  if [ "$DRY" = 1 ]; then log "would start the second round $u on $m"; continue; fi
  old="$(machine_of "$pr" "$sha")"
  if grep -q -x -F "$old $u" "$tmp/units"; then stop_unit "$old" "$u"; fi
  rm -f "$h/.done"
  # shellcheck disable=SC2046 # the workflow names are words
  if start_run "$m" "$prio" "$pr" "$sha" $(sed -n '1,2p' "$h/.again" | tr -cd 'A-Za-z0-9._+ \n-'); then
    echo "$m" > "$h/.machine"
    mv "$h/.again" "$h/.again-started"
    log "pull request $pr ($ref): its second round starts on $m: $(sed -n 2p "$h/.again-started")"
    bump "$m"
  else
    log "pull request $pr ($ref): the second round $u could not be started on $m"
  fi
done < "$tmp/queue.tsv"

started=0
waiting=0
while IFS="$(printf '\t')" read -r prio _ pr sha ref; do
  [ ! -e "$CI/$pr/$sha/.started" ] || continue
  [ -s "$tmp/load" ] || { waiting=$((waiting + 1)); continue; }
  isprio=0
  [ "${prio#0.0}" = "$prio" ] || isprio=1
  # While the priority file names pull requests, the others wait.
  if [ -s "$tmp/priority-hold" ] && [ "$isprio" = 0 ]; then
    waiting=$((waiting + 1))
    continue
  fi
  read -r m _ runs << EOF
$(pick)
EOF
  # A pull request of the priority file starts at once, beyond the limit.
  if [ "$runs" -ge "$MAX_ACTIVE" ] && [ "$isprio" = 0 ]; then
    waiting=$((waiting + 1))
    continue
  fi
  u="$(unit_of "$pr" "$sha")"
  if [ "$DRY" = 1 ]; then
    log "would start $u on $m (priority $prio, $ref)"
    bump "$m"
    started=$((started + 1))
    continue
  fi
  mkdir -p "$CI/$pr/$sha"
  if start_run "$m" "$prio" "$pr" "$sha"; then
    echo "$m" > "$CI/$pr/$sha/.machine"
    : > "$CI/$pr/$sha/.started"
    log "pull request $pr ($ref): started $u on $m (priority $prio)"
    bump "$m"
    started=$((started + 1))
  else
    log "pull request $pr ($ref): $u could not be started on $m"
  fi
done < "$tmp/queue.tsv"
[ "$DRY" = 1 ] || ownci merge -start < /dev/null || log "the queue that merges could not be started"

# Main's head moved: the release side runs as GitHub's push workflows would (run-push.sh), here
# (releases stay on this machine), one chain at a time (unit ownci-push-<commit>). The chain
# runs the newest commit GitHub would start workflows for, with the paths every push since the
# last chain changed (OWNCI_PUSH_BEFORE; GitHub's run of each older push would have been
# superseded by the newer one). It starts when one of those pushes has not run yet: a commit
# whose message holds [skip ci] starts nothing, and a chain marks each push it ran
# (/var/lib/ci/push/<commit>/.pushed: the release commits a chain makes and runs itself).
# /var/lib/ci/push/last-main holds the main the last chain started from.
# A chain that built its batch green cuts a release of it (OWNCI_PUSH_CUT=1; run-push.sh, item 5).
# /var/lib/ci/push/built-to holds the main whose images are all built; only a chain that ended green
# moves it. It is there before last-main moves, so a chain that is refused, fails or dies in any way
# leaves the gap between the two on record, and no release is cut over it.
LAST_MAIN="$CI/push/last-main"
main_head="$(git ls-remote "https://github.com/$REPO.git" refs/heads/main 2> /dev/null | cut -f 1)"
last_main="$(cat "$LAST_MAIN" 2> /dev/null || true)"

# FND-663: the long tests on main. What is known of main, and the run to start next, is ownci
# main-judge's; here main is fetched and the unit started. Main's commits are read from repo.git,
# whose lock a run may hold for a while: then the next poll looks again. A held cut whose commit is
# green now starts here, before the chain of the next batch, whose images it does not hold.
if [ -n "$main_head" ] && [ "$DRY" != 1 ]; then
  systemctl list-units 'ownci-main-*' --state=active,activating,deactivating --no-legend --plain 2> /dev/null | awk '{print $1}' > "$tmp/main-units"
  if ! (flock -w 60 7 && git -C "$CI/repo.git" fetch -q --prune origin '+refs/heads/*:refs/heads/*') 7> "$CI/repo.lock"; then
    log "long tests on main: main could not be fetched: the next poll looks again"
  else
    ownci main-judge -ci "$CI" -tests "$here/main-tests.txt" -active "$tmp/main-units" > "$tmp/main-judge" 2>&1 || log "long tests on main: a test could not be judged, see below"
    while read -r what wf c u; do
      if [ "$what" = cut ]; then # cut <unit> <workflow> <inputs>
        if systemctl list-units 'ownci-push-*' --state=active,activating --no-legend --plain 2> /dev/null | grep -q .; then
          log "long tests on main: the held cut $u may start once the release chain that runs has ended"
          continue
        fi
        log "long tests on main: green, so the held cut starts: $c $u ($wf)"
        systemctl reset-failed "$wf" > /dev/null 2>&1 || true
        # shellcheck disable=SC2086 # the inputs, one word each
        systemd-run --quiet --unit="$wf" --collect --property=TimeoutStopSec=180 --property=KillMode=control-group \
          --property=StandardOutput="append:$CI/push/chain-auto.log" --property=StandardError="append:$CI/push/chain-auto.log" \
          --setenv=HOME=/root --setenv=PATH=/usr/local/bin:/usr/local/sbin:/usr/bin:/usr/sbin:/bin:/sbin \
          /bin/sh "$here/run-push.sh" -dispatch "$c" $u < /dev/null || log "long tests on main: $wf could not be started: a later poll tries again"
        continue
      fi
      if [ "$what" != start ]; then
        log "long tests on main: $what $wf $c $u"
        continue
      fi
      systemctl reset-failed "$u" > /dev/null 2>&1 || true
      systemd-run --quiet --unit="$u" --collect --property=TimeoutStopSec=180 --property=KillMode=control-group \
        --property=StandardOutput="append:$CI/main/judge/runs.log" --property=StandardError="append:$CI/main/judge/runs.log" \
        --setenv=HOME=/root --setenv=PATH=/usr/local/bin:/usr/local/sbin:/usr/bin:/usr/sbin:/bin:/sbin \
        --setenv=OWNCI_MAIN_PLACE=1 --setenv=OWNCI_MAIN_RECORD="$CI/main/judge/${wf%.y*ml}.run" \
        /bin/sh "$here/run-main.sh" -commit "$c" "$wf" < /dev/null || log "long tests on main: $u could not be started: a later poll tries again"
    done < "$tmp/main-judge"
  fi
fi

if [ -n "$main_head" ] && [ "$main_head" != "$last_main" ] && [ "$DRY" != 1 ] &&
  ! systemctl list-units 'ownci-push-*' --state=active,activating --no-legend --plain 2> /dev/null | grep -q .; then
  mkdir -p "$CI/push"
  if [ -z "$last_main" ]; then
    echo "$main_head" > "$LAST_MAIN"
    log "main at $main_head: the release side runs from the next push"
  # FND-143: a push judged again on GitHub's spent rate limit waits here, in no process and with
  # no lock: ownci push-judge recorded the reset in its state and says whether it is still to come.
  elif not_before="$(ownci push-judge -due -ci "$CI" -before "$last_main")" && [ -n "$not_before" ]; then
    log "main moved $last_main -> $main_head: GitHub's rate limit is spent, so the push since $last_main is judged after $not_before"
  else
    api "repos/$REPO/compare/$last_main...$main_head?per_page=100" |
      jq -r '.commits[] | [.sha, (.commit.message | test("\\[(skip ci|ci skip|no ci|skip actions|actions skip)\\]") | tostring)] | @tsv' > "$tmp/pushes" || : > "$tmp/pushes"
    target=""
    new=0
    while IFS="$(printf '\t')" read -r c skip; do
      [ "$skip" = false ] || continue
      target="$c"
      [ -e "$CI/push/$c/.pushed" ] || new=1
    done < "$tmp/pushes"
    [ "$new" = 1 ] || target=""
    # FND-143: a push that starts no workflow ([skip ci]) still has its commits judged by the
    # check of release-owned lines: run-push.sh runs only that check for such a push.
    if [ -z "$target" ] && [ -s "$tmp/pushes" ] && [ ! -e "$CI/push/$main_head/.pushed" ]; then target="$main_head"; fi
    if [ ! -s "$tmp/pushes" ]; then
      log "main moved $last_main -> $main_head and the comparison could not be read: the next poll tries again"
    elif [ -z "$target" ]; then
      echo "$main_head" > "$LAST_MAIN"
      log "main moved to $main_head: no push since the last chain starts a workflow"
    else
      u="ownci-push-$(printf '%.8s' "$target")-auto"
      [ -s "$CI/push/built-to" ] || echo "$last_main" > "$CI/push/built-to"
      systemctl reset-failed "$u" > /dev/null 2>&1 || true
      if systemd-run --quiet --unit="$u" --collect --property=TimeoutStopSec=180 --property=KillMode=control-group \
        --property=StandardOutput="append:$CI/push/chain-auto.log" --property=StandardError="append:$CI/push/chain-auto.log" \
        --setenv=HOME=/root --setenv=PATH=/usr/local/bin:/usr/local/sbin:/usr/bin:/usr/sbin:/bin:/sbin \
        --setenv=OWNCI_PUSH_BEFORE="$last_main" --setenv=OWNCI_PUSH_CUT=1 /bin/sh "$here/run-push.sh" "$target"; then
        # The chain judges the commits up to $target; the [skip ci] commits after it are
        # judged by the next chain (FND-143), so last-main stops at $target.
        echo "$target" > "$LAST_MAIN"
        log "main moved $last_main -> $main_head: the release chain of $target starts ($u, the paths since $last_main)"
      fi
    fi
  fi
fi

# FND-670: the standing installation follows the releases in place. `ownci standing due` (standing.go)
# says whether a newer candidate is staged and nothing holds the following; the unit does the rest,
# under a lock of its own, beside a release chain that may run.
if [ "$DRY" != 1 ] && ownci standing due -ci "$CI"; then
  systemctl reset-failed ownci-standing > /dev/null 2>&1 || true
  if systemd-run --quiet --unit=ownci-standing --collect --property=TimeoutStopSec=180 --property=KillMode=control-group \
    --property=StandardOutput="append:$CI/standing/follow.log" --property=StandardError="append:$CI/standing/follow.log" \
    --setenv=HOME=/root --setenv=PATH=/usr/local/bin:/usr/local/sbin:/usr/bin:/usr/sbin:/bin:/sbin \
    /usr/local/bin/ownci standing follow -ci "$CI" -here "$here"; then
    log "the standing installation takes the newest candidate (ownci-standing, $CI/standing/STANDING.md)"
  fi
fi

# The night (ownci night, docs/RUNBOOKS.md 0.10): one installation from zero, judged, counted and removed. A poll
# starts its next step and waits for none; without /etc/ownci/night there are no nights.
[ "$DRY" = 1 ] || ownci night poll -ci "$CI" -dir "$CI/night" -runner "$here" < /dev/null || log "the night could not go on (above); the next poll tries again"

log "started $started run(s); per machine: $(awk '{printf "%s %d runs, %d installs; ", $1, $3, $2}' "$tmp/load")$waiting head(s) wait for a free run"

# Installs held while the hold stood: once it is lifted, each current head whose run left its
# install out gets a run of the install alone (systemd unit ownci-install-<pr>-<sha>), on the
# machine of its head, in the same order; each machine's host queue runs them one at a time.
if [ ! -f "$HOLD_FILE" ]; then
  while IFS="$(printf '\t')" read -r prio _ pr sha ref; do
    h="$CI/$pr/$sha/.install-held"
    [ ! -s "$tmp/priority-hold" ] || [ "${prio#0.0}" != "$prio" ] || continue
    m="$(machine_of "$pr" "$sha")"
    a="$(addr_of "$m")"
    [ -n "$a" ] && is_up "$m" || continue
    on "$a" "test -s '$h' && test ! -e '$CI/$pr/$sha/.install-started'" < /dev/null || continue
    u="ownci-install-$pr-$(printf '%.12s' "$sha")"
    if [ "$DRY" = 1 ]; then log "would start $u on $m"; continue; fi
    on "$a" ": > '$CI/$pr/$sha/.install-started' && systemd-run --quiet --unit='$u' --collect \
      --property=TimeoutStopSec=180 --property=KillMode=control-group \
      --property=StandardOutput='append:$CI/$pr/$sha/run-pr.out' --property=StandardError='append:$CI/$pr/$sha/run-pr.out' \
      --setenv=HOME=/root --setenv=PATH=/usr/local/bin:/usr/local/sbin:/usr/bin:/usr/sbin:/bin:/sbin \
      --setenv=OWNCI_PRIORITY='$prio' --setenv=OWNCI_EXPECT_SHA='$sha' \
      /bin/sh /opt/ownci/src/run-pr.sh '$pr' \$(cat '$h')" < /dev/null || continue
    log "pull request $pr ($ref): the held install starts on $m: $u"
  done < "$tmp/queue.tsv"
fi

# The last work of a poll: the marks of the old heads whose run was stopped (.supersede-owed, which
# holds the new head), the pull requests in the order of the queue, then every other one (closed since).
# .superseded is written, and .supersede-owed goes, only after that head is marked. No
# other poll starts a run while this one marks: after OWNCI_MARK_SECONDS (60) it takes no further head,
# and the next poll goes on.
if [ "$DRY" != 1 ]; then
  for f in "$CI"/[0-9]*/*/.supersede-owed; do
    [ -f "$f" ] || continue
    d="${f%/.supersede-owed}"
    old="${d##*/}"
    pr="${d%/*}"
    pr="${pr##*/}"
    # A head that is the pull request's present one again gets no mark.
    ! awk -F'\t' -v p="$pr" -v s="$old" '$1 == p && $2 == s {f = 1} END {exit !f}' "$tmp/prs.tsv" || continue
    printf '%s\t%s\n' "$pr" "$old"
  done > "$tmp/owed"
  awk -F'\t' -v OFS='\t' 'FILENAME == ARGV[1] {at[$3] = FNR; next} {print (($1 in at) ? at[$1] : 999999), $1, $2}' \
    "$tmp/queue.tsv" "$tmp/owed" | sort -k1,1n -k2,2n > "$tmp/owed.sorted"
  began="$(date +%s)"
  left=0
  while IFS="$(printf '\t')" read -r _ pr old; do
    if [ "$left" -gt 0 ] || [ $(($(date +%s) - began)) -gt "${OWNCI_MARK_SECONDS:-60}" ]; then
      left=$((left + 1))
      continue
    fi
    h="$CI/$pr/$old"
    ownci supersede -repo "$REPO" -sha "$old" -by "$(cat "$h/.supersede-owed")" < /dev/null || log "pull request $pr: the old head $old could not be marked"
    : > "$h/.superseded"
    rm -f "$h/.supersede-owed"
  done < "$tmp/owed.sorted"
  [ "$left" = 0 ] || log "$left old head(s) are marked by the next poll"
fi
