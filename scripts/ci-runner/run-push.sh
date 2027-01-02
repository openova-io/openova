#!/bin/sh
# run-push.sh <commit on main> [workflow file ...]
# run-push.sh -dispatch <workflow file> [input=value ...]
#
# Push mode: runs the workflows of .github/workflows that GitHub ran on a push of one commit
# to main, under act, on this machine, as the release workflows of the repository. GitHub
# Actions is disabled for the organization, so this is how main is released.
#
#   1. lists the paths the commit changed (its first parent to it, or OWNCI_PUSH_BEFORE to it:
#      poll.sh runs main's newest commit for every push since the last chain) and selects the workflows
#      with a push trigger whose branch and path filters match (ownci select -event push);
#   2. runs those named in push-run.txt, in that file's order (the image builds; since
#      FND-143 blueprint-release.yaml has no push trigger and runs only by -dispatch),
#      one at a time, from a checkout of the commit, with the event a
#      push of it; the others are listed with the reason they are not run here;
#   3. a run's `gh workflow run ...` (image/gh-dispatch.sh records it) is started next, as a
#      workflow_dispatch on main's head, and a release commit on main without [skip ci] as a
#      push of that commit: the follow-ons GitHub started, the runner starts in turn;
#   4. stops at the first workflow that fails, and says what the chain had done; but
#      check-release-owned-lines.yaml (FND-143) runs first and `ownci push-judge` judges the push
#      from its verdict of each commit (ownci/pushjudge.go). A refused commit withholds, for the
#      whole push, the release workflows its own paths select, also for the merges of the push
#      that select them; every other release workflow of the push runs once, and to-rerun of the
#      push runs the withheld ones for the head once a person has judged the commit. A commit
#      GitHub's API could not answer runs nothing of the push and the poller judges it again (on
#      a spent rate limit, not before GitHub's reset: push-judge records the time in the push's
#      state and never waits, so push.lock is not held). The chain goes on with its later items,
#      and ends with exit 1. push-judge runs no git: it reads the commits of the push and their
#      paths from range.log, which git writes here.
#   5. with OWNCI_PUSH_CUT=1 (poll.sh sets it) a chain that ran green ends with the release of its
#      batch, without a hand: the dispatch of cut-release-candidate.yaml with base=<the commit the
#      images were built from> and release=true, whose own dispatch of release-train.yaml stages
#      and signs the candidate. Main goes on merging meanwhile: the cut reads that one commit. A
#      batch that changes nothing a Sovereign runs since the newest candidate is not cut.
#      $CI/push/built-to is the main whose images are all built. Only a green end moves it, so a
#      chain that was refused, failed or died leaves its pushes behind it, and the next chain judges
#      and builds everything since built-to before it cuts. A refused commit so holds every later
#      cut until a person has judged it: one that starts an image build until the newest to-rerun ran
#      green, which moves built-to; one that starts none until `ownci push-judge -accept` has marked
#      it (FND-715), and then the next batch is cut.
#      $CI/push/failing is one line while the same workflow stops one chain after another: how many
#      chains in a row, the commit of the first, the workflow. It goes when that workflow is green.
#      The cut itself refuses an image built from a commit that its base does not contain.
# A commit whose message holds [skip ci] (or [ci skip], [no ci], [skip actions], [actions skip])
# starts no other workflow, as on GitHub; check-release-owned-lines.yaml runs for it all the same
# (FND-143: a hand push cannot hide from the check with [skip ci]). With -dispatch the chain starts with that workflow as a
# workflow_dispatch on main's head (what `gh workflow run <workflow> --ref main -f ...` started):
# the way the pipeline releases a chart of main again (blueprint=<name> tree=<platform|products>).
# FND-663: a cut of a release candidate starts only when each long test of main-tests.txt has a green
# run that covers the commit it is cut from (base=, else commit=, else main's head) and main is not
# red (ownci main-judge -hold). A cut that names no commit gets base=<main's head at that moment>: it
# is made from the commit that was judged, also when main moves on or the cut waits. A cut with
# dry_run=true, which publishes nothing, starts anyway. A HELD cut is no failure: the rest of the
# chain goes on, and a chain without another fault ends with the line "ENDED WITH A HELD CUT" and
# exit 3; ownci chain-judge reads it as not green. poll.sh starts a held cut with release=true again
# once its commit is green (push/held-cuts).
# One release chain at a time on this machine (/var/lib/ci/push.lock). Logs go to
# /var/lib/ci/push/<commit>/ (one log per job, results.tsv) and the run folders below it.
# Commit statuses are not written for main's commits.
#
# OWNCI_PUSH_DRY=1: prints what it would run and publish for the commit, and runs nothing:
# the selection, and for blueprint-release.yaml its release set, each chart's version and the
# version it would publish (from the registry, read only), the sites its release commit moves,
# and the follow-ons.
# OWNCI_PUSH_CI: the runner's folder, /var/lib/ci by default (test-run-push.sh uses a scratch one).
#
# The standing installation (FND-670): a green dispatch of release-train.yaml writes its candidate
# into $CI/push/staged, and `ownci standing follow` (standing.go) takes the newest line of it.
# foundation-gate-standing.yaml changes that installation, so this script starts it only while it
# holds $CI/standing/lock, and by hand only while the following is stopped: a second update never
# runs beside the first, and the record of what the installation stands on stays true.
# OWNCI_PUSH_BESIDE=1 (ownci standing sets it, with OWNCI_STANDING_LOCKED=1 for the lock it holds):
# the update and the gate take hours, so that one dispatch does not take push.lock, and it leaves
# the release commits of main to the release chain that may run beside it.
set -eu
here="$(cd "$(dirname "$0")" && pwd)"
. "$here/versions.env"
REPO="${OWNCI_REPO:-openova-io/openova}"
CI="${OWNCI_PUSH_CI:-/var/lib/ci}"
HEADER_FILE=/root/.config/ownci/auth.header
DRY="${OWNCI_PUSH_DRY:-0}"
first="${1:?usage: run-push.sh <commit on main> [workflow file ...] | -dispatch <workflow file> [input=value ...]}"
shift
only="$*"
if [ "$first" = -dispatch ]; then
  only=""
fi

# A systemd unit starts this without HOME, and act refuses to run without one.
HOME="${HOME:-/root}"
export HOME
log() { printf '%s run-push: %s\n' "$(date -u +%H:%M:%S)" "$*"; }
api() { curl -fsS --retry 3 -H @"$HEADER_FILE" -H 'Accept: application/vnd.github+json' "https://api.github.com/$1"; }
# FND-663: the workflow that cuts a release candidate.
CUT=cut-release-candidate.yaml
# FND-143: the check of release-owned lines, judged per commit by `ownci push-judge`.
OWNED_CHECK=check-release-owned-lines.yaml
# The folders a release is made of.
SHIPPED="clusters core infra platform products"

STANDING=foundation-gate-standing.yaml
BESIDE="${OWNCI_PUSH_BESIDE:-0}"
if [ "$BESIDE" = 1 ] && { [ "$first" != -dispatch ] || [ "${1:-}" != "$STANDING" ]; }; then
  log "OWNCI_PUSH_BESIDE is for the dispatch of $STANDING alone"
  exit 2
fi

mkdir -p "$CI/push"
if [ "$DRY" != 1 ] && [ "${OWNCI_PUSH_LOCKED:-}" != 1 ] && [ "$BESIDE" != 1 ]; then
  exec 8> "$CI/push.lock"
  if ! flock -n 8; then
    log "another release chain runs on this machine: this one waits for it"
    flock 8
  fi
fi

fetch_main() {
  (
    flock 9
    if [ ! -d "$CI/repo.git" ]; then
      git init -q --bare "$CI/repo.git"
      git -C "$CI/repo.git" remote add origin "https://github.com/$REPO.git"
    fi
    git -C "$CI/repo.git" fetch -q --prune origin '+refs/heads/*:refs/heads/*'
  ) 9> "$CI/repo.lock"
}

fetch_main
api "repos/$REPO" > "$CI/push/repo.json.$$"
mv "$CI/push/repo.json.$$" "$CI/push/repo.json" # whole at any moment: two of these may run
chain="$(mktemp)"
trap 'rm -f "$chain" "$chain.hold"' EXIT
if [ "$first" = -dispatch ]; then
  echo "dispatch $*" > "$chain"
else
  start="$(git -C "$CI/repo.git" rev-parse --verify "$first^{commit}")"
  git -C "$CI/repo.git" merge-base --is-ancestor "$start" refs/heads/main || {
    log "$start is not on main"
    exit 1
  }
  echo "push $start" > "$chain"
  # What an earlier chain of this push said is void: this one says it anew (end_of_batch).
  if [ "$DRY" != 1 ] && [ "${OWNCI_PUSH_CUT:-0}" = 1 ]; then rm -f "$CI/push/$start/rest-built"; fi
fi
done_items=0
failed=""
held=""
# FND-143: the pushes whose commits $OWNED_CHECK refused, and those judged again (push-judge).
refused=""
again=""
skipci=0

# new_run <commit> <name>: a run folder with a checkout of the commit (every branch fetched,
# as a checkout with fetch-depth 0 has them; origin is GitHub).
new_run() {
  work="$CI/push/$1"
  run="$work/run-$(date -u +%Y%m%dT%H%M%SZ)-$$-$2"
  mkdir -p "$run"
  : > "$run/judged.txt"
  git clone -q "$CI/repo.git" "$run/src"
  git -C "$run/src" remote set-url origin "https://github.com/$REPO.git"
  git -C "$run/src" checkout -q --detach "$1"
  {
    echo "REPO=$REPO"
    echo "PR=0"
    echo "HEAD_SHA=$1"
    echo "PR_AUTHOR=${OWNCI_PUSH_ACTOR:-hatiyildiz}"
  } > "$run/head.env"
}

# plan_release <run>: what this push releases (dry mode). Since FND-143 a push releases
# nothing: the charts it changed are released at the next cut of a release candidate
# (tools/guards/cmd/release-cut batch), leaves first and the umbrella last.
plan_release() {
  (
    cd "$1/src"
    before="$2"
    bash -c '. scripts/lib/chart-file-deps.sh; git diff --name-only "$0" HEAD | release_set' "$before" > "$1/release-set.txt" 2> "$1/release-set.err" || true
    if [ ! -s "$1/release-set.txt" ]; then
      echo "  its release set is empty: the next cut releases nothing for it"
      return 0
    fi
    while read -r path; do
      echo "  $path: released at the next cut of a release candidate, not by this push"
    done < "$1/release-set.txt"
  )
}

# plan_dispatch <run> <inputs json>: what a dispatch of blueprint-release.yaml would publish
# (dry mode): without a push before it, the chart's version is compared with the registry.
plan_dispatch() {
  (
    cd "$1/src"
    bp="$(printf '%s' "$2" | jq -r '.blueprint // empty')"
    tree="$(printf '%s' "$2" | jq -r '.tree // "platform"')"
    [ -n "$bp" ] || { echo "  no blueprint input: the release set of the last push"; return 0; }
    cy="$tree/$bp/chart/Chart.yaml"
    name="$(awk '/^name:/{print $2; exit}' "$cy" | tr -d '"')"
    cur="$(awk '/^version:/{print $2; exit}' "$cy" | tr -d '"')"
    t="$(mktemp -d)"
    mkdir -p "$t/pub" "$t/pkg"
    if ! helm pull "oci://ghcr.io/openova-io/$name" --version "$cur" --destination "$t/pub" > /dev/null 2>&1; then
      echo "  $name: the registry does not hold $cur: $cur would be published as it stands"
    else
      bash -c '. scripts/lib/helm-dep-repos.sh; add_dep_repos "$0/chart"' "$tree/$bp" > /dev/null 2>&1
      sh scripts/helm-dep.sh build "$tree/$bp/chart" > /dev/null 2>&1
      helm package "$tree/$bp/chart" --destination "$t/pkg" > /dev/null 2>&1
      if python3 scripts/chart-package-diff.py "$t/pub/$name-$cur.tgz" "$t/pkg/$name-$cur.tgz" > "$t/diff" 2>&1; then
        echo "  $name: the registry holds $cur with the same files: nothing is published"
      else
        next="${cur%.*}.$((${cur##*.} + 1))"
        while helm show chart "oci://ghcr.io/openova-io/$name" --version "$next" > /dev/null 2>&1; do
          echo "  $name: the registry holds $next already: skipped"
          next="${next%.*}.$((${next##*.} + 1))"
        done
        echo "  $name: the registry holds $cur with other files ($(grep -c . "$t/diff") line(s) of difference): the release writer would publish $next from main"
      fi
    fi
    rm -rf "$t"
  )
}

# run_item <kind> <commit or workflow> [inputs]: one item of the chain.
# skips <commit>: its message holds [skip ci] or another of GitHub's marks, so it starts no workflow.
skips() {
  case "$(git -C "$CI/repo.git" log -1 --format=%B "$1")" in
    *"[skip ci]"* | *"[ci skip]"* | *"[no ci]"* | *"[skip actions]"* | *"[actions skip]"*) return 0 ;;
  esac
  return 1
}

# standing_free: nobody else changes the standing installation, and no record of it goes stale by
# this run. The lock (descriptor 7) stands until this script ends.
standing_free() {
  [ "${OWNCI_STANDING_LOCKED:-}" != 1 ] || return 0
  mkdir -p "$CI/standing"
  exec 7>> "$CI/standing/lock"
  if ! flock -n 7; then
    log "$STANDING is not started: another run holds the standing installation ($CI/standing/STANDING.md)"
    return 1
  fi
  [ -e "$CI/standing/standing.json" ] || return 0
  state="$(jq -r .state "$CI/standing/standing.json")" || state=unreadable
  [ "$state" != stopped ] || return 0
  log "$STANDING is not started: the standing installation is $state: first ownci standing stop -reason <why>"
  return 1
}

# Every image of main up to this commit is built (header item 5). A chain moves it at its green end
# and nowhere else: one that is refused, fails, or dies without a word leaves it where it was.
BUILT="$CI/push/built-to"
from="${OWNCI_PUSH_BEFORE:-}" # what this chain builds: the pushes since this commit, up to $start
cut=0
contains() { git -C "$CI/repo.git" merge-base --is-ancestor "$2" "$1" 2> /dev/null; }
# all_built: the chain ran green and leaves no workflow of the pushes $from..$start unrun. A chain
# by hand that names workflows does so only as the to-rerun of a chain that built the rest.
all_built() {
  [ -n "$only" ] || return 0
  [ "$(cat "$CI/push/$start/rest-built" 2> /dev/null)" = "$from" ] &&
    [ "$(cat "$CI/push/$start/to-rerun" 2> /dev/null)" = "OWNCI_PUSH_BEFORE=$from sh $here/run-push.sh $start $only" ]
}
# counted <workflow>: its end counts for $FAILING: any of a push's chain, and the release itself.
FAILING="$CI/push/failing"
counted() {
  [ "$first" = -dispatch ] || return 0
  [ "$1" = "$CUT" ] || [ "$1" = release-train.yaml ]
}
# fails_again <workflow>: counts the failure, and says the count from the second one on.
fails_again() {
  counted "$1" || return 0
  tries=0
  since=""
  was=""
  if [ -s "$FAILING" ]; then read -r tries since was < "$FAILING"; fi
  if [ "$was" != "$1" ]; then
    tries=0
    since="$sha"
  fi
  tries=$((tries + 1))
  echo "$tries $since $1" > "$FAILING.new"
  mv "$FAILING.new" "$FAILING"
  [ "$tries" = 1 ] || echo "; it stopped $tries chains in a row, the first at $since"
}
# end_of_batch: what a chain does last (header item 5), one item at a time.
# A chain that only judged [skip ci] commits built nothing and cuts nothing: a cut that failed is
# tried again with the next batch, not with every commit of the ledger's timer.
end_of_batch() {
  [ "$DRY" != 1 ] && [ "$first" != -dispatch ] && [ -n "$from" ] && [ "$cut" = 0 ] || return 0
  auto=0
  [ "${OWNCI_PUSH_CUT:-0}" != 1 ] || auto=1
  if [ -n "$refused$again" ]; then
    [ "$auto" = 1 ] || return 0
    # Everything but what the refusal withheld is built: a green to-rerun closes the gap.
    [ -n "$again" ] || echo "$from" > "$CI/push/$start/rest-built"
    log "no release is cut: not every commit of the push passed $OWNED_CHECK"
    return 0
  fi
  built="$(cat "$BUILT" 2> /dev/null || true)"
  if [ -z "$built" ]; then
    log "no release is cut: $BUILT does not say which images are built"
    return 0
  fi
  if ! contains "$built" "$from"; then
    if [ "$auto" = 0 ] || skips "$start"; then return 0; fi
    from="$built"
    echo "push $start $built" >> "$chain"
    log "an earlier chain left images unbuilt: everything since $built is judged and built before a release is cut"
    return 0
  fi
  all_built || return 0
  if contains "$start" "$built"; then
    echo "$start" > "$BUILT.new"
    mv "$BUILT.new" "$BUILT"
    # Every build up to here is green; the cut and the train are not judged by that.
    if [ -s "$FAILING" ] && ! grep -q -E " ($CUT|release-train.yaml)\$" "$FAILING"; then rm -f "$FAILING"; fi
  fi
  if [ "$auto" = 0 ] || skips "$start"; then return 0; fi
  cut=1
  fetch_main
  # The commits right behind the batch that start no workflow (the release writer's own, the
  # ledger's) leave no image unbuilt: the base goes up to the first merge the chain did not build.
  base="$start"
  for c in $(git -C "$CI/repo.git" rev-list --first-parent --reverse "$start..refs/heads/main"); do
    skips "$c" || break
    base="$c"
  done
  newest="$(git -C "$CI/repo.git" for-each-ref --format='%(refname)' 'refs/heads/rc/*' | sort | tail -n 1)"
  if [ -n "$newest" ] && [ -z "$(git -C "$CI/repo.git" rev-list "$newest..$base" -- $SHIPPED)" ]; then
    log "no release is cut: nothing a Sovereign runs changed since ${newest#refs/heads/}"
    return 0
  fi
  echo "dispatch cut-release-candidate.yaml base=$base release=true" >> "$chain"
  log "the batch is built: a release is cut from $base"
}

n=0
while [ -s "$chain" ]; do
  item="$(head -n 1 "$chain")"
  sed -i 1d "$chain"
  n=$((n + 1))
  set -- $item
  kind="$1"
  shift
  fetch_main
  main_before="$(git -C "$CI/repo.git" rev-parse refs/heads/main)"
  if [ "$kind" = push ]; then
    sha="$1"
    skipci=0
    if skips "$sha"; then
      # FND-143: skip-ci is not honoured for the check of release-owned lines, only for the rest.
      log "push of $sha: its message holds [skip ci], so GitHub starts no workflow for it: only $OWNED_CHECK runs"
      skipci=1
    fi
    before="${2:-$(git -C "$CI/repo.git" rev-parse "$sha^1")}"
    # The poller runs the newest of several pushes with the paths all of them changed
    # (OWNCI_PUSH_BEFORE, the main it last released): the release commits a chain makes are
    # pushes of their own (their parent).
    if [ "$n" = 1 ] && [ -n "${OWNCI_PUSH_BEFORE:-}" ]; then before="$OWNCI_PUSH_BEFORE"; fi
    new_run "$sha" "$n"
    # .pushed: a chain ran this push (poll.sh starts none for it again); a dry run leaves none.
    [ "$DRY" = 1 ] || : > "$CI/push/$sha/.pushed"
    git -C "$run/src" diff --name-only --no-renames "$before" "$sha" > "$run/changed.txt"
    # FND-143: the commits of the push and the paths each changed against its first parent, for
    # ownci push-judge, which runs no git.
    git -C "$run/src" log --first-parent -m --no-renames --name-only --format='commit %H' "$before..$sha" > "$run/range.log"
    ownci select -repo "$run/src" -changed "$run/changed.txt" -event push -base-ref main \
      -host-jobs "$here/host-jobs.txt" -not-run "$here/not-run.txt" -all > "$run/selection-all.tsv"
    jq -n --slurpfile repo "$CI/push/repo.json" --arg before "$before" --arg after "$sha" \
      --arg msg "$(git -C "$run/src" log -1 --format=%B "$sha")" \
      --arg an "$(git -C "$run/src" log -1 --format=%an "$sha")" --arg ae "$(git -C "$run/src" log -1 --format=%ae "$sha")" \
      --arg ts "$(git -C "$run/src" log -1 --format=%cI "$sha")" --arg actor "${OWNCI_PUSH_ACTOR:-hatiyildiz}" '{
      ref: "refs/heads/main", before: $before, after: $after, created: false, deleted: false, forced: false,
      head_commit: {id: $after, message: $msg, timestamp: $ts, author: {name: $an, email: $ae}},
      commits: [{id: $after, message: $msg, timestamp: $ts, author: {name: $an, email: $ae}}],
      repository: $repo[0], organization: {login: $repo[0].owner.login},
      pusher: {name: $actor}, sender: {login: $actor}}' > "$run/event.json"
    event=push
    log "push of $sha (parent $before): $(wc -l < "$run/changed.txt") changed paths, run $run"
  else
    wf="$1"
    shift
    sha="$main_before"
    if [ "$wf" = "$CUT" ] && [ "$DRY" != 1 ]; then
      case " $* " in
        *" dry_run=true "*) ;;
        *)
          of=""
          for kv in "$@"; do
            case "$kv" in
              base=?*) of="${kv#base=}" ;;
              commit=?*) [ -n "$of" ] || of="${kv#commit=}" ;;
            esac
          done
          # Without a name the cut would take the main of when it runs, which nobody judged.
          if [ -z "$of" ]; then
            of="$sha"
            set -- "$@" "base=$of"
          fi
          if ! ownci main-judge -ci "$CI" -tests "$here/main-tests.txt" -hold -commit "$of" -cut "$wf $*" > "$chain.hold" 2>&1; then
            held="$wf $*: $(tr '\n' ';' < "$chain.hold")"
            log "HELD, no release is cut from $of before the long tests are green on it: $held"
            continue
          fi
          while read -r l; do log "long tests on main: $l"; done < "$chain.hold"
          ;;
      esac
    fi
    new_run "$sha" "$n"
    inputs="{}"
    for kv in "$@"; do
      inputs="$(printf '%s' "$inputs" | jq -c --arg k "${kv%%=*}" --arg v "${kv#*=}" '. + {($k): $v}')"
    done
    : > "$run/changed.txt"
    # In two steps: behind a pipe nobody hears that the list was cut off.
    ownci select -repo "$run/src" -changed "$run/changed.txt" -event workflow_dispatch -base-ref main \
      -host-jobs "$here/host-jobs.txt" -not-run "$here/not-run.txt" -all > "$run/selection-events.tsv"
    awk -F'\t' -v wf="$wf" '$2 == wf' "$run/selection-events.tsv" > "$run/selection-all.tsv"
    jq -n --slurpfile repo "$CI/push/repo.json" --argjson inputs "$inputs" --arg wf "$wf" --arg actor "${OWNCI_PUSH_ACTOR:-hatiyildiz}" '{
      ref: "refs/heads/main", inputs: $inputs, workflow: (".github/workflows/" + $wf),
      repository: $repo[0], organization: {login: $repo[0].owner.login}, sender: {login: $actor}}' > "$run/event.json"
    event=workflow_dispatch
    log "dispatch of $wf $* on main's head $sha, run $run"
  fi
  echo "event=$event" >> "$run/head.env"

  # The workflows to run, in the order of push-run.txt; the others with their reason.
  : > "$run/workflows.txt"
  awk -F'\t' '$1 == "run" {print $2}' "$run/selection-all.tsv" | sort -u > "$run/selected.txt"
  while read -r wf rest; do
    case "$wf" in "" | "#"*) continue ;; esac
    grep -q -x -F "$wf" "$run/selected.txt" || continue
    if [ -n "$only" ] && ! printf ' %s ' "$only" | grep -q -F " $wf "; then continue; fi
    if [ "$event" = push ] && [ "$skipci" = 1 ] && [ "$wf" != "$OWNED_CHECK" ]; then continue; fi
    echo "$wf" >> "$run/workflows.txt"
  done < "$here/push-run.txt"
  echo "  workflows GitHub would start for this $event:"
  while read -r wf; do
    reason="$(awk -F'\t' -v wf="$wf" '$2 == wf && $1 == "run" {print $8; exit}' "$run/selection-all.tsv")"
    if grep -q -x -F "$wf" "$run/workflows.txt"; then
      echo "    RUN  $wf ($reason)"
    else
      why="$(awk -v wf="$wf" '$1 == "#" && $2 == wf {$1 = ""; $2 = ""; sub(/^ +/, ""); print; exit}' "$here/push-run.txt")"
      if [ -z "$why" ]; then
        # Whether it publishes is judged on EVERY job by `ownci publishes` (publish.go), never on
        # the first job's permissions in $reason: access-controller-build.yaml's first job (test)
        # writes nothing and its second (build) pushes its image.
        pub="$(ownci publishes -repo "$run/src" -workflow "$wf")" || pub=""
        if [ -n "$pub" ]; then
          why="it publishes (${pub%%; *}) and push-run.txt has no line for it"
        else
          case "$reason" in
            *"write contents"* | *",contents"* | *"contents,"*) ;;
            *) why="a check: it publishes and commits nothing, and push mode runs what releases" ;;
          esac
        fi
      fi
      echo "    not run here: $wf ($reason)${why:+: $why}"
    fi
  done < "$run/selected.txt"
  # The jobs of job-drop-push.txt are not run, so they are not waited for either.
  awk -F'\t' 'NR == FNR { if ($1 !~ /^#/ && NF >= 2) drop[$1 " " $2] = 1; next }
    $1 == "run" && !(($2 " " $3) in drop)' FS=' ' "$here/job-drop-push.txt" FS='\t' "$run/selection-all.tsv" > "$run/selection.tsv"

  if [ "$DRY" = 1 ]; then
    if [ "$event" = workflow_dispatch ] && grep -q -x blueprint-release.yaml "$run/workflows.txt"; then
      echo "  blueprint-release.yaml would publish:"
      plan_dispatch "$run" "$inputs"
    elif grep -q -x blueprint-release.yaml "$run/workflows.txt"; then
      echo "  blueprint-release.yaml would publish:"
      plan_release "$run" "$before"
    fi
    for wf in $(cat "$run/workflows.txt"); do
      [ "$wf" = blueprint-release.yaml ] && continue
      echo "  $wf: jobs that start (each one's own condition decides on GitHub):"
      awk -F'\t' -v wf="$wf" '$2 == wf {print "    " $3 " (" $5 ")"}' "$run/selection.tsv"
    done
    rm -rf "$run/src"
    continue
  fi

  for wf in $(cat "$run/workflows.txt"); do
    if grep -q -x -F "withhold $wf" "$run/judged.txt"; then
      log "WITHHELD: $wf ($event of $sha): a commit $OWNED_CHECK refused selects it; $CI/push/$sha/to-rerun runs it"
      continue
    fi
    if [ "$wf" = "$STANDING" ] && ! standing_free; then
      failed="$wf ($event of $sha), run $run"
      break 2
    fi
    log "runs $wf ($event of $sha)"
    rc=0
    OWNCI_EVENT="$event" OWNCI_DRY=true OWNCI_PRIORITY=0.00000 OWNCI_CONCURRENT_JOBS=1 \
      sh "$here/run-workflow.sh" "$run" "$wf" light 34600 > "$run/out-${wf%.y*ml}.txt" 2>&1 || rc=$?
    ownci results -file "$run/results.tsv" -workflow "$wf" | awk -F'\t' '{print "  " $2 ": " $3}' 
    # The dispatches it recorded, and the release commits it pushed without [skip ci].
    for path in "$run"/dispatch/*.args; do
      [ -e "$path" ] || continue
      f="${path##*/}"
      a="$(awk 'NR > 2' "$run/dispatch/$f" | awk '
        $0 == "-f" || $0 == "-F" || $0 == "--field" || $0 == "--raw-field" { want = 1; next }
        $0 == "--repo" || $0 == "-R" || $0 == "--ref" || $0 == "-r" { skip = 1; next }
        skip { skip = 0; next }
        want { printf " %s", $0; want = 0; next }
        NR == 1 { printf "%s", $0 }')"
      echo "dispatch $a" >> "$chain"
      log "queued the dispatch it recorded: $a"
      mv "$run/dispatch/$f" "$run/dispatch/$f.started"
    done
    fetch_main
    for c in $(git -C "$CI/repo.git" rev-list --reverse "$main_before..refs/heads/main"); do
      [ "$BESIDE" != 1 ] || break # they are the release chain's
      s="$(git -C "$CI/repo.git" log -1 --format=%s "$c")"
      b="$(git -C "$CI/repo.git" log -1 --format=%B "$c")"
      case "$s" in deploy*) ;; *) continue ;; esac
      case "$b" in *"[skip ci]"* | *"[ci skip]"* | *"[no ci]"* | *"[skip actions]"* | *"[actions skip]"*) log "release commit on main $c: $s" ;; *)
        echo "push $c" >> "$chain"
        log "release commit on main $c without [skip ci]: its push is queued" ;;
      esac
    done
    main_before="$(git -C "$CI/repo.git" rev-parse refs/heads/main)"
    # The latest try of each job decides (ownci results): a line of an earlier try is history.
    if [ "$rc" -ne 0 ] || ! ownci results -file "$run/results.tsv" -workflow "$wf" -select "$run/selection.tsv" -check > /dev/null 2>&1; then
      if [ "$wf" = "$OWNED_CHECK" ]; then
        # FND-143: judged per commit (ownci push-judge, header item 4); the later items of the
        # chain still run.
        log "$OWNED_CHECK failed for the push of $sha (see $run/out-${wf%.y*ml}.txt)"
        ownci push-judge -ci "$CI" -run "$run" -before "$before" -sha "$sha" -here "$here" -range "$run/range.log" > "$run/judged.txt" || {
          failed="ownci push-judge ($event of $sha), run $run"
          break 2
        }
        if grep -q -x again "$run/judged.txt"; then
          again="${again}${again:+; }$sha, run $run"
          break
        fi
        # FND-715: a person has judged each refused commit, and none starts an image build.
        if grep -q -x accepted "$run/judged.txt"; then continue; fi
        refused="${refused}${refused:+; }$sha, run $run"
        continue
      fi
      failed="$wf ($event of $sha), run $run"
      break 2
    fi
    if counted "$wf" && grep -q -s -x -E "[0-9]+ [0-9a-f]+ $wf" "$FAILING" && ! grep -q -E '"dry_run": *"true"' "$run/event.json"; then
      rm -f "$FAILING"
    fi
    if [ "$wf" = "$OWNED_CHECK" ] && [ "$event" = push ]; then
      ownci push-judge -ci "$CI" -run "$run" -before "$before" -sha "$sha" -here "$here" -range "$run/range.log" -passed > "$run/judged.txt" || {
        failed="ownci push-judge ($event of $sha), run $run"
        break 2
      }
    fi
    if [ "$wf" = release-train.yaml ] && [ "$event" = workflow_dispatch ]; then
      # Staged and signed: the candidate the standing installation may take.
      id="$(jq -r '.inputs.candidate_id // empty' "$run/event.json")"
      [ -z "$id" ] || echo "$id" >> "$CI/push/staged"
    fi
  done
  done_items=$((done_items + 1))
  [ -s "$chain" ] || end_of_batch
done

# FND-143: the chain no longer ends by releasing the umbrella when main's
# umbrella-republish gate is red: the cut of a release candidate releases the
# umbrella last, after the leaves whose catalogue pins it carries.

if [ -n "$refused" ]; then
  log "REFUSED by $OWNED_CHECK (the release workflows the refused commits select did not run; see to-rerun of each push): $refused"
fi
if [ -n "$again" ]; then
  log "JUDGED AGAIN by the poller, at its next poll or after GitHub's rate limit resets (GitHub's API could not answer; none of their release workflows ran): $again"
fi
if [ -n "$failed" ]; then
  log "STOPPED at the first failure: $failed$(fails_again "${failed%% (*}")"
  log "not started: $(wc -l < "$chain") item(s): $(tr '\n' ';' < "$chain")"
  exit 1
fi
[ -z "$refused$again" ] || exit 1
if [ -n "$held" ]; then
  log "ENDED WITH A HELD CUT after $done_items other item(s): $held"
  exit 3
fi
log "chain done: $done_items item(s)"
