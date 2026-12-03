#!/bin/sh
# poll.sh - the trigger of the runner: ownci-poll.timer starts it every 2 minutes.
#
# It lists the open pull requests of the repository and:
#   - leaves out a pull request from a fork, and a draft: GitHub's draft flag, a label with
#     "draft" or "wip" in its name, or a title that starts with draft or wip ("[WIP] ...");
#   - stops the run of an older head of a pull request that has a new head (its systemd unit
#     ownci-run-<pr>-<sha>), then marks every status of that old head that had not ended as
#     error "superseded" (ownci supersede); nothing is written on the new head;
#   - starts run-pr.sh for each head that has no run yet, in its own systemd unit, at most
#     OWNCI_MAX_ACTIVE (12) runs at once, in this order: branches fix/ first, then the oldest
#     pull request first. The order goes on inside the runs: each workflow waits in the
#     machine's queue (run-workflow.sh) for its turn and for room (load, memory).
# A head counts as having a run once /var/lib/ci/<pr>/<sha>/.started exists.
# OWNCI_POLL_DRY=1 prints what it would stop and start and does nothing.
set -eu
here="$(cd "$(dirname "$0")" && pwd)"
REPO="${OWNCI_REPO:-openova-io/openova}"
CI=/var/lib/ci
MAX_ACTIVE="${OWNCI_MAX_ACTIVE:-12}"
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

# number, head sha, branch, creation time (epoch), ok | fork | draft
jq -r --arg repo "$REPO" '[.number, .head.sha, .head.ref, (.created_at | fromdateiso8601),
  (if (.head.repo.full_name // "") != $repo then "fork"
   elif .draft
     or ([.labels[].name | ascii_downcase | test("draft|wip")] | any)
     or (.title | ascii_downcase | test("^\\s*\\[?(draft|wip)\\b"))
   then "draft" else "ok" end)] | @tsv' "$tmp/prs.ndjson" > "$tmp/prs.tsv"
log "$(wc -l < "$tmp/prs.tsv") open pull requests, $(awk -F'\t' '$5 == "fork"' "$tmp/prs.tsv" | wc -l) from forks, $(awk -F'\t' '$5 == "draft"' "$tmp/prs.tsv" | wc -l) drafts"

# The install hold (run-workflow.sh) names pull requests; one that is no longer open leaves it,
# and an empty hold is removed: the installs of every pull request start again.
hold=/var/lib/ci/queue/host.hold
if [ -f "$hold" ]; then
  cut -f1 "$tmp/prs.tsv" | grep -x -F -f - "$hold" > "$hold.new" || true
  if [ -s "$hold.new" ]; then mv "$hold.new" "$hold"; else rm -f "$hold" "$hold.new"; log "the install hold is lifted"; fi
fi

unit_of() { printf 'ownci-run-%s-%.12s' "$1" "$2"; }

# A new head supersedes the run of an older one.
while IFS="$(printf '\t')" read -r pr sha _ _ _; do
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
# The queue: fix/ first, then the oldest.
awk -F'\t' -v OFS='\t' '$5 == "ok" {print ($3 ~ /^fix\// ? 0 : 1), $4, $1, $2, $3}' "$tmp/prs.tsv" | sort -k1,1n -k2,2n > "$tmp/queue.tsv"
started=0
waiting=0
while IFS="$(printf '\t')" read -r prio created pr sha ref; do
  [ ! -e "$CI/$pr/$sha/.started" ] || continue
  if [ "$active" -ge "$MAX_ACTIVE" ]; then
    waiting=$((waiting + 1))
    continue
  fi
  u="$(unit_of "$pr" "$sha")"
  if [ "${OWNCI_POLL_DRY:-}" = 1 ]; then
    log "would start $u (priority $prio.$created, $ref)"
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
    --setenv=OWNCI_PRIORITY="$prio.$created" --setenv=OWNCI_EXPECT_SHA="$sha" \
    /bin/sh "$here/run-pr.sh" "$pr"
  log "pull request $pr ($ref): started $u"
  active=$((active + 1))
  started=$((started + 1))
done < "$tmp/queue.tsv"
log "started $started run(s); $active running; $waiting head(s) wait for a free run"

# Installs held while the hold stood: once it is lifted, each current head whose run left its
# install out gets a run of the install alone (systemd unit ownci-install-<pr>-<sha>), in the
# same order; the machine's host queue runs them one at a time.
if [ ! -f "$hold" ]; then
  while IFS="$(printf '\t')" read -r prio created pr sha ref; do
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
      --setenv=OWNCI_PRIORITY="$prio.$created" --setenv=OWNCI_EXPECT_SHA="$sha" \
      /bin/sh "$here/run-pr.sh" "$pr" $(cat "$h")
    log "pull request $pr ($ref): the held install starts: $u"
  done < "$tmp/queue.tsv"
fi
