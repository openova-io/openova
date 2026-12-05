#!/bin/sh
# test-dispatch.sh: a start by hand (dispatch.sh).
#
#   1. The inputs: each name=value word is a string input (a value may hold spaces and "="); a
#      word that is not name=value is refused. A branch name written into head.env (sourced as
#      shell) holds only A-Z a-z 0-9 . _ / -: any other is refused (dispatch_ref_ok).
#   2. The selection of `ownci select -event workflow_dispatch` lines: only the named workflow,
#      only the named job; refused, with the reason, are a job the workflow does not have, a
#      workflow that is not started here (not-run.txt, no workflow_dispatch trigger) and a named
#      job that needs another.
#   3. The mode: host for a job of host-jobs.txt (handover-hermetic of conformance-local.yaml,
#      read from this folder's host-jobs.txt), light for a "bind" workflow and for others.
#   4. The event act plays, with the pinned act on the machine (-P ubuntu-latest=-self-hosted, echo
#      steps only): the event name of dispatch_env and the file of dispatch_event make
#      github.event_name workflow_dispatch, github.ref and ref_name the branch, github.sha the
#      commit of the checkout and inputs.note the input; the job with `if: github.event_name !=
#      'pull_request'` runs and the job with `if: github.event_name == 'pull_request'` is
#      skipped. The same workflow played as the pull_request event a pull request run plays does
#      the opposite (the conditions are read). The act played is the one of act's release archive
#      of versions.env, checked by its digest ACT_SHA256: ACT_TGZ names the archive, else it is
#      downloaded; an act named by ACT (the machine's) must be the act of that archive. Another
#      act, or an archive of another digest, fails the test.
# Exits 1 when a case fails. Needs jq, git, tar and sha256sum (and curl without ACT_TGZ).
export KUBECONFIG=/dev/null
set -u
here="$(cd "$(dirname "$0")" && pwd)"
. "$here/versions.env"
# shellcheck source=dispatch.sh
. "$here/dispatch.sh"
T="$(mktemp -d)"
trap 'rm -rf "$T"' EXIT
rc=0
fail() { echo "test-dispatch: FAILED: $*"; rc=1; }

# 1. The inputs.
in="$(dispatch_inputs note='two words' expr='a=b' empty=)" || fail "dispatch_inputs refused three good inputs"
[ "$(printf '%s' "$in" | jq -c .)" = '{"note":"two words","expr":"a=b","empty":""}' ] || fail "inputs: $in"
[ "$(dispatch_inputs)" = '{}' ] || fail "no input is not {}"
for bad in novalue =x '9a=1' 'a b=1'; do
  if dispatch_inputs "$bad" > /dev/null 2>&1; then fail "the input word '$bad' was taken"; fi
done
# The branch names written into head.env, which is sourced as shell (dispatch_ref_ok).
for good in main fix/runner-starts-a-hand-started-job-in-host-mode release/v1.2_rc-3; do
  dispatch_ref_ok "$good" || fail "the branch '$good' was refused"
done
# shellcheck disable=SC2016 # the names are meant literally
for bad in '' 'fix/a;id>x' 'fix/a$(id)' 'fix/a`id`' "fix/a'b" 'fix/a b' 'fix/a"b'; do
  if dispatch_ref_ok "$bad"; then fail "the branch '$bad' was taken"; fi
done

# 2. The selection (lines as ownci select writes them: decision, workflow, job id, mode, name,
# matrix keys, needs, reason).
tab="$(printf '\t')"
{
  echo "run${tab}conformance-local.yaml${tab}conformance-local${tab}host${tab}conformance-local${tab}-${tab}-${tab}no path filter"
  echo "run${tab}conformance-local.yaml${tab}handover-hermetic${tab}host${tab}handover-hermetic${tab}-${tab}-${tab}no path filter"
  echo "run${tab}w.yaml${tab}build${tab}light${tab}build${tab}-${tab}-${tab}no path filter"
  echo "run${tab}w.yaml${tab}report${tab}light${tab}report${tab}-${tab}build${tab}no path filter"
  echo "skip${tab}nodispatch.yaml${tab}-${tab}none${tab}-${tab}-${tab}-${tab}no workflow_dispatch trigger"
  echo "skip${tab}mirror.yaml${tab}-${tab}none${tab}-${tab}-${tab}-${tab}applies, not run here: publishes"
} > "$T/all.tsv"
s="$(dispatch_select "$T/all.tsv" conformance-local.yaml handover-hermetic)" || fail "the job handover-hermetic was not selected"
if [ "$(printf '%s\n' "$s" | wc -l)" -ne 1 ] || [ "$(printf '%s\n' "$s" | cut -f3)" != handover-hermetic ]; then
  fail "one job named, selected: $s"
fi
[ "$(dispatch_select "$T/all.tsv" conformance-local.yaml | wc -l)" -eq 2 ] || fail "the whole workflow is not both of its jobs"
for c in "conformance-local.yaml nosuchjob:has no job nosuchjob" "nodispatch.yaml -:no workflow_dispatch trigger" \
  "mirror.yaml -:not run here" "w.yaml report:needs build" "absent.yaml -:there is no workflow"; do
  args="${c%%:*}"
  want="${c#*:}"
  # shellcheck disable=SC2086 # the workflow and the job, two words
  set -- $args
  [ "$2" != - ] || set -- "$1"
  if dispatch_select "$T/all.tsv" "$@" > /dev/null 2> "$T/err"; then
    fail "dispatch_select $args was taken"
  elif ! grep -q -F "$want" "$T/err"; then
    fail "dispatch_select $args: '$(cat "$T/err")' does not say '$want'"
  fi
done

# 3. The mode.
printf '%s\n' "$s" > "$T/sel.tsv"
[ "$(dispatch_mode "$T/sel.tsv" conformance-local.yaml "$here/host-jobs.txt")" = host ] || fail "handover-hermetic is not host"
printf 'run\tbuild-keycloak-fapi.yaml\tbuild-keycloak-fapi\thost\tb\t-\t-\tx\n' > "$T/bind.tsv"
[ "$(dispatch_mode "$T/bind.tsv" build-keycloak-fapi.yaml "$here/host-jobs.txt")" = light ] || fail "a bind workflow is not queued as light"
dispatch_select "$T/all.tsv" w.yaml build > "$T/light.tsv"
[ "$(dispatch_mode "$T/light.tsv" w.yaml "$here/host-jobs.txt")" = light ] || fail "a light job is not light"

# 4. The event, played by the pinned act: the archive checked by ACT_SHA256, its act (or ACT, when
# it is that act).
tgz="${ACT_TGZ:-$T/act.tgz}"
if [ -z "${ACT_TGZ:-}" ] && ! curl -fsSL -o "$tgz" "https://github.com/nektos/act/releases/download/${ACT_VERSION}/act_Linux_x86_64.tar.gz"; then
  fail "the archive of act $ACT_VERSION could not be downloaded: set ACT_TGZ"
  exit 1
fi
if ! echo "$ACT_SHA256  $tgz" | sha256sum -c - > /dev/null 2>&1; then
  fail "$tgz is not the archive of the pinned act $ACT_VERSION (its digest is not ACT_SHA256 of versions.env)"
  exit 1
fi
mkdir -p "$T/act"
tar -xzf "$tgz" -C "$T/act" act || { fail "no act in $tgz"; exit 1; }
if [ -n "${ACT:-}" ]; then
  a="$(command -v "$ACT")" || { fail "no act $ACT"; exit 1; }
  if [ "$(sha256sum < "$a")" != "$(sha256sum < "$T/act/act")" ]; then
    fail "$a is not the pinned act $ACT_VERSION: it is not the act of the archive of digest ACT_SHA256"
    exit 1
  fi
fi
ACT="$T/act/act"
v="$("$ACT" --version 2> /dev/null)" || { fail "the pinned act does not run"; exit 1; }
r="$T/repo"
mkdir -p "$r/.github/workflows" "$T/home"
cat > "$r/.github/workflows/hand.yaml" << 'EOF'
name: hand
on:
  pull_request:
  workflow_dispatch:
    inputs:
      note:
        required: false
        default: none
jobs:
  by-hand:
    if: github.event_name != 'pull_request'
    runs-on: ubuntu-latest
    steps:
      - run: echo "seen event=${{ github.event_name }} ref=${{ github.ref }} ref_name=${{ github.ref_name }} sha=${{ github.sha }} note=${{ inputs.note }}"
  on-pr:
    if: github.event_name == 'pull_request'
    runs-on: ubuntu-latest
    steps:
      - run: echo "on-pr ran event=${{ github.event_name }}"
EOF
git -C "$r" -c init.defaultBranch=main init -q
git -C "$r" -c user.name=x -c user.email=x@x add -A
git -C "$r" -c user.name=x -c user.email=x@x commit -q -m fixture
git -C "$r" checkout -q -B fix/hand-start
sha="$(git -C "$r" rev-parse HEAD)"
echo '{"name": "r", "full_name": "o/r", "owner": {"login": "o"}, "default_branch": "main"}' > "$T/repo.json"
dispatch_event "$T/event.json" refs/heads/fix/hand-start hand.yaml "$T/repo.json" someone "$(dispatch_inputs note='two words')"
[ "$(jq -r '[.ref, .workflow, .inputs.note, .sender.login, .organization.login, (has("pull_request") | tostring)] | join("|")' "$T/event.json")" = \
  "refs/heads/fix/hand-start|.github/workflows/hand.yaml|two words|someone|o|false" ] || fail "the event: $(cat "$T/event.json")"
OWNCI_DISPATCH_JOB=""
dispatch_env "started by hand"
if [ "$OWNCI_EVENT" != workflow_dispatch ] || [ "$OWNCI_HAND" != 1 ] || [ "$OWNCI_STATUS_NOTE" != "started by hand" ]; then
  fail "dispatch_env: event $OWNCI_EVENT, hand $OWNCI_HAND, note $OWNCI_STATUS_NOTE"
fi
play() { # <event name> <event file> <output>
  (cd "$r" && HOME="$T/home" timeout 300 "$ACT" "$1" -W .github/workflows/hand.yaml -e "$2" -P ubuntu-latest=-self-hosted \
    --verbose --pull=false --action-offline-mode --secret-file /dev/null --env-file /dev/null --var-file /dev/null \
    --input-file /dev/null < /dev/null > "$3" 2>&1)
}
# A step's own output is the line "[<workflow>/<job>] | <output>" (act also logs each step's
# text unevaluated, at debug level: those lines hold no "| ").
ran() { grep -q -E "^\[hand/$1 *\] +\| $2" "$3"; }
play "$OWNCI_EVENT" "$T/event.json" "$T/dispatch.out" || fail "act ended with an error on the dispatch ($(tail -n 3 "$T/dispatch.out"))"
ran by-hand "seen event=workflow_dispatch ref=refs/heads/fix/hand-start ref_name=fix/hand-start sha=$sha note=two words$" "$T/dispatch.out" ||
  fail "the job by-hand did not see the dispatch: $(grep -F '| seen event' "$T/dispatch.out" | head -n 1)"
if ran on-pr "on-pr ran" "$T/dispatch.out"; then fail "the job on-pr ran on the dispatch"; fi
grep -q "Skipping job 'on-pr'" "$T/dispatch.out" || fail "act did not say it skipped on-pr on the dispatch"
# The control: the pull_request event of a pull request run.
jq -n --arg sha "$sha" '{action: "synchronize", number: 1, after: $sha,
  pull_request: {number: 1, head: {sha: $sha, ref: "fix/hand-start"}, base: {sha: $sha, ref: "main"}},
  repository: {name: "r", full_name: "o/r", owner: {login: "o"}}}' > "$T/pr.json"
play pull_request "$T/pr.json" "$T/pr.out" || fail "act ended with an error on the pull request ($(tail -n 3 "$T/pr.out"))"
ran on-pr "on-pr ran event=pull_request$" "$T/pr.out" || fail "the job on-pr did not run on the pull request"
if ran by-hand "seen event=" "$T/pr.out"; then fail "the job by-hand ran on the pull request"; fi
grep -q "Skipping job 'by-hand'" "$T/pr.out" || fail "act did not say it skipped by-hand on the pull request"

if [ "$rc" -eq 0 ]; then
  echo "test-dispatch: passed ($v): the dispatch runs the job of 'if: github.event_name != pull_request' and skips the other; the pull request does the opposite"
fi
exit "$rc"
