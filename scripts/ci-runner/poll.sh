#!/bin/sh
# poll.sh - the trigger of the runner: ownci-poll.timer starts it every 2 minutes.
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
#     ownci-run-<pr>-<sha>), then marks every status of that old head that had not ended as
#     error "superseded" (ownci supersede); nothing is written on the new head;
#   - starts run-pr.sh for each head that has no run yet, in its own systemd unit, at most
#     OWNCI_MAX_ACTIVE (12) runs at once, in this order: the priority file, branches fix/,
#     then the oldest pull request first. The order goes on inside the runs: each workflow waits in the
#     machine's queue (run-workflow.sh) for its turn and for room (load, memory).
# A head counts as having a run once /var/lib/ci/<pr>/<sha>/.started exists.
# OWNCI_POLL_DRY=1 prints what it would stop and start and does nothing.
set -eu
here="$(cd "$(dirname "$0")" && pwd)"
REPO="${OWNCI_REPO:-openova-io/openova}"
CI=/var/lib/ci
MAX_ACTIVE="${OWNCI_MAX_ACTIVE:-12}"
MAX_AGE_DAYS="${OWNCI_MAX_AGE_DAYS:-3}"
PRIORITY_FILE=/var/lib/ci/queue/priority
HEADER_FILE=/root/.config/ownci/auth.header
TOKEN_FILE=/root/.config/ownci/token

log() { printf '%s poll: %s\n' "$(date -u +%H:%M:%S)" "$*"; }

mkdir -p "$CI"
exec 9> "$CI/poll.lock"
flock -n 9 || { log "a poll is still running"; exit 0; }

if [ ! -s "$HEADER_FILE" ]; then
  (umask 077 && printf 'Authorization: Bearer %s\n' "$(cat "$TOKEN_FILE")" > "$HEADER_FILE")
fi
api() { curl -fsS --retry 3 -H @"$HEADER_FILE" -H 'Accept: application/vnd.github+json' "https://api.github.com/$1"; }

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
page=1
: > "$tmp/prs.ndjson"
while :; do
  api "repos/$REPO/pulls?state=open&per_page=100&page=$page" > "$tmp/page.json"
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
jq -r --arg repo "$REPO" --argjson since "$(( $(date +%s) - MAX_AGE_DAYS * 86400 ))" \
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
log "$(wc -l < "$tmp/prs.tsv") open pull requests: $(awk -F'\t' '$5 == "ok"' "$tmp/prs.tsv" | wc -l) checked ($(awk -F'\t' '$6 > 0' "$tmp/prs.tsv" | wc -l) in the priority file), $(awk -F'\t' '$5 == "ignored"' "$tmp/prs.tsv" | wc -l) ignored (branch or age), $(awk -F'\t' '$5 == "fork"' "$tmp/prs.tsv" | wc -l) from forks, $(awk -F'\t' '$5 == "draft"' "$tmp/prs.tsv" | wc -l) drafts"

# A run of an ignored pull request that goes on is stopped: its own units, by exact name.
while IFS="$(printf '\t')" read -r pr _ ref _ kind _; do
  [ "$kind" = ignored ] && [ -d "$CI/$pr" ] || continue
  for d in "$CI/$pr"/*/; do
    h="$(basename "$d")"
    for u in "ownci-run-$pr-$(printf '%.12s' "$h")" "ownci-install-$pr-$(printf '%.12s' "$h")"; do
      systemctl is-active --quiet "$u" || continue
      log "pull request $pr ($ref) is not checked (branch or age): stopping $u"
      [ "${OWNCI_POLL_DRY:-}" != 1 ] || continue
      systemctl stop "$u" || true
    done
  done
done < "$tmp/prs.tsv"

# The install hold (run-workflow.sh) names pull requests; one that is no longer open leaves it,
# and an empty hold is removed: the installs of every pull request start again.
hold=/var/lib/ci/queue/host.hold
if [ -f "$hold" ]; then
  cut -f1 "$tmp/prs.tsv" | grep -x -F -f - "$hold" > "$hold.new" || true
  if [ -s "$hold.new" ]; then mv "$hold.new" "$hold"; else rm -f "$hold" "$hold.new"; log "the install hold is lifted"; fi
fi

unit_of() { printf 'ownci-run-%s-%.12s' "$1" "$2"; }

# A new head supersedes the run of an older one.
while IFS="$(printf '\t')" read -r pr sha _ _ kind _; do
  [ "$kind" != ignored ] || continue
  [ -d "$CI/$pr" ] || continue
  for d in "$CI/$pr"/*/; do
    old="$(basename "$d")"
    [ "$old" != "$sha" ] || continue
    stopped=0
    for u in "$(unit_of "$pr" "$old")" "ownci-install-$pr-$(printf '%.12s' "$old")"; do
      systemctl is-active --quiet "$u" || continue
      log "pull request $pr: the head $sha supersedes $old: stopping $u"
      [ "${OWNCI_POLL_DRY:-}" != 1 ] || continue
      systemctl stop "$u" || true
      stopped=1
    done
    if [ "$stopped" = 1 ] || [ -f "$CI/$pr/$old/.install-held" ] && [ ! -f "$CI/$pr/$old/.superseded" ]; then
      [ "${OWNCI_POLL_DRY:-}" != 1 ] || continue
      ownci supersede -repo "$REPO" -sha "$old" -by "$sha" || log "pull request $pr: the statuses of $old could not be marked"
      : > "$CI/$pr/$old/.superseded"
    fi
  done
done < "$tmp/prs.tsv"

active="$(systemctl list-units 'ownci-run-*' --state=active --no-legend --plain 2> /dev/null | wc -l)"
# The queue: the priority file in its order, then fix/, then the oldest. The priority of a run
# (OWNCI_PRIORITY, the start of its queue tickets): 0.0<index> for the priority file,
# 0.<created> for fix/, 1.<created> for the others.
awk -F'\t' -v OFS='\t' '$5 == "ok" {
  if ($6 > 0) print sprintf("0.0%04d", $6), 0, $1, $2, $3
  else print ($3 ~ /^fix\// ? 0 : 1) "." $4, $4, $1, $2, $3 }' "$tmp/prs.tsv" | sort -k1,1 > "$tmp/queue.tsv"
started=0
waiting=0
while IFS="$(printf '\t')" read -r prio _ pr sha ref; do
  [ ! -e "$CI/$pr/$sha/.started" ] || continue
  # A pull request of the priority file starts at once, beyond the limit.
  if [ "$active" -ge "$MAX_ACTIVE" ] && [ "${prio#0.0}" = "$prio" ]; then
    waiting=$((waiting + 1))
    continue
  fi
  u="$(unit_of "$pr" "$sha")"
  if [ "${OWNCI_POLL_DRY:-}" = 1 ]; then
    log "would start $u (priority $prio, $ref)"
    active=$((active + 1))
    started=$((started + 1))
    continue
  fi
  mkdir -p "$CI/$pr/$sha"
  : > "$CI/$pr/$sha/.started"
  systemd-run --quiet --unit="$u" --collect \
    --property=TimeoutStopSec=180 --property=KillMode=control-group \
    --property=StandardOutput="append:$CI/$pr/$sha/run-pr.out" --property=StandardError="append:$CI/$pr/$sha/run-pr.out" \
    --setenv=HOME=/root --setenv=PATH=/usr/local/bin:/usr/local/sbin:/usr/bin:/usr/sbin:/bin:/sbin \
    --setenv=OWNCI_PRIORITY="$prio" --setenv=OWNCI_EXPECT_SHA="$sha" \
    /bin/sh "$here/run-pr.sh" "$pr"
  log "pull request $pr ($ref): started $u (priority $prio)"
  active=$((active + 1))
  started=$((started + 1))
done < "$tmp/queue.tsv"
log "started $started run(s); $active running; $waiting head(s) wait for a free run"

# Installs held while the hold stood: once it is lifted, each current head whose run left its
# install out gets a run of the install alone (systemd unit ownci-install-<pr>-<sha>), in the
# same order; the machine's host queue runs them one at a time.
if [ ! -f "$hold" ]; then
  while IFS="$(printf '\t')" read -r prio _ pr sha ref; do
    h="$CI/$pr/$sha/.install-held"
    [ -s "$h" ] && [ ! -e "$CI/$pr/$sha/.install-started" ] || continue
    u="ownci-install-$pr-$(printf '%.12s' "$sha")"
    if [ "${OWNCI_POLL_DRY:-}" = 1 ]; then log "would start $u"; continue; fi
    : > "$CI/$pr/$sha/.install-started"
    # shellcheck disable=SC2046 # the workflow files, one word each
    systemd-run --quiet --unit="$u" --collect \
      --property=TimeoutStopSec=180 --property=KillMode=control-group \
      --property=StandardOutput="append:$CI/$pr/$sha/run-pr.out" --property=StandardError="append:$CI/$pr/$sha/run-pr.out" \
      --setenv=HOME=/root --setenv=PATH=/usr/local/bin:/usr/local/sbin:/usr/bin:/usr/sbin:/bin:/sbin \
      --setenv=OWNCI_PRIORITY="$prio" --setenv=OWNCI_EXPECT_SHA="$sha" \
      /bin/sh "$here/run-pr.sh" "$pr" $(cat "$h")
    log "pull request $pr ($ref): the held install starts: $u"
  done < "$tmp/queue.tsv"
fi
