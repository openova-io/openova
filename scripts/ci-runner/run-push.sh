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
#   2. runs those named in push-run.txt, in that file's order (blueprint-release.yaml first,
#      then the image builds), one at a time, from a checkout of the commit, with the event a
#      push of it; the others are listed with the reason they are not run here;
#   3. a run's `gh workflow run ...` (image/gh-dispatch.sh records it) is started next, as a
#      workflow_dispatch on main's head, and a release commit on main without [skip ci] as a
#      push of that commit: the follow-ons GitHub started, the runner starts in turn;
#   4. stops at the first workflow that fails, and says what the chain had done.
# A commit whose message holds [skip ci] (or [ci skip], [no ci], [skip actions], [actions skip])
# starts no workflow, as on GitHub. With -dispatch the chain starts with that workflow as a
# workflow_dispatch on main's head (what `gh workflow run <workflow> --ref main -f ...` started):
# the way the pipeline releases a chart of main again (blueprint=<name> tree=<platform|products>).
# One release chain at a time on this machine (/var/lib/ci/push.lock). Logs go to
# /var/lib/ci/push/<commit>/ (one log per job, results.tsv) and the run folders below it.
# Commit statuses are not written for main's commits.
#
# OWNCI_PUSH_DRY=1: prints what it would run and publish for the commit, and runs nothing:
# the selection, and for blueprint-release.yaml its release set, each chart's version and the
# version it would publish (from the registry, read only), the sites its release commit moves,
# and the follow-ons.
set -eu
here="$(cd "$(dirname "$0")" && pwd)"
. "$here/versions.env"
REPO="${OWNCI_REPO:-openova-io/openova}"
CI=/var/lib/ci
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

mkdir -p "$CI/push"
if [ "$DRY" != 1 ] && [ "${OWNCI_PUSH_LOCKED:-}" != 1 ]; then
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
api "repos/$REPO" > "$CI/push/repo.json"
chain="$(mktemp)"
trap 'rm -f "$chain"' EXIT
if [ "$first" = -dispatch ]; then
  echo "dispatch $*" > "$chain"
else
  start="$(git -C "$CI/repo.git" rev-parse --verify "$first^{commit}")"
  git -C "$CI/repo.git" merge-base --is-ancestor "$start" refs/heads/main || {
    log "$start is not on main"
    exit 1
  }
  echo "push $start" > "$chain"
fi
done_items=0
failed=""

# new_run <commit> <name>: a run folder with a checkout of the commit (every branch fetched,
# as a checkout with fetch-depth 0 has them; origin is GitHub).
new_run() {
  work="$CI/push/$1"
  run="$work/run-$(date -u +%Y%m%dT%H%M%SZ)-$$-$2"
  mkdir -p "$run"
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

# plan_release <run>: what blueprint-release.yaml would publish for this push (dry mode).
plan_release() {
  (
    cd "$1/src"
    before="$2"
    bash -c '. scripts/lib/chart-file-deps.sh; git diff --name-only "$0" HEAD | release_set' "$before" > "$1/release-set.txt" 2> "$1/release-set.err" || true
    if [ ! -s "$1/release-set.txt" ]; then
      echo "  blueprint-release.yaml: its release set is empty: nothing is published"
      return 0
    fi
    while read -r path; do
      cy="$path/chart/Chart.yaml"
      [ -f "$cy" ] || { echo "  $path: no chart: nothing is published"; continue; }
      name="$(awk '/^name:/{print $2; exit}' "$cy" | tr -d '"')"
      cur="$(awk '/^version:/{print $2; exit}' "$cy" | tr -d '"')"
      old="$(git show "$before:$cy" 2> /dev/null | awk '/^version:/{print $2; exit}' | tr -d '"')"
      main_ver="$(git show "origin/main:$cy" | awk '/^version:/{print $2; exit}' | tr -d '"')"
      case "$path" in
        products/catalyst | platform/guacamole | platform/newapi | platform/k8s-ws-proxy)
          if [ -n "$(git diff --name-only "$before" HEAD -- "$path/chart")" ]; then
            echo "  $name: versioned by its own build workflow, which dispatches blueprint-release: nothing published by this push"
            continue
          fi
          ;;
      esac
      if [ -z "$old" ]; then
        echo "  $name: new in this push: $cur would be published as it stands"
        continue
      fi
      if [ "$old" != "$cur" ]; then
        echo "  $name: its version moved in this push ($old -> $cur): $cur would be published as it stands"
        continue
      fi
      top="$cur"
      if [ "$(python3 scripts/lib/version_order.py "$main_ver" "$cur")" = higher ]; then top="$main_ver"; fi
      next="${top%.*}.$((${top##*.} + 1))"
      while helm show chart "oci://ghcr.io/openova-io/$name" --version "$next" > /dev/null 2>&1; do
        echo "  $name: the registry holds $next already: skipped"
        next="${next%.*}.$((${next##*.} + 1))"
      done
      if helm show chart "oci://ghcr.io/openova-io/$name" --version "$cur" > /dev/null 2>&1; then held="the registry holds $cur"; else held="the registry does not hold $cur"; fi
      echo "  $name: $cur at this commit, $main_ver on main ($held): the release writer would publish $next"
      sites=""
      for f in $(grep -l -E "chart: *$name\$" clusters/_template/bootstrap-kit/*.yaml 2> /dev/null); do sites="$sites $f"; done
      [ -f "$path/blueprint.yaml" ] && sites="$sites $path/blueprint.yaml"
      for f in products/catalyst/chart/templates/catalog-seed/blueprints.yaml products/catalyst/bootstrap/api/internal/catalog/blueprints.json products/catalyst/bootstrap/ui/src/shared/constants/catalog.generated.ts core/services/provisioning/gitops/helmrelease_apps.go; do
        grep -q -F "$name" "$f" 2> /dev/null && sites="$sites $f"
      done
      echo "    its release commit on main ('deploy($name): lockstep ... -> $next [skip ci]') moves $cy and:$sites"
      if printf '%s\n' "$sites" | grep -q catalog-seed; then
        uv="$(awk '/^version:/{print $2; exit}' products/catalyst/chart/Chart.yaml | tr -d '"')"
        umain="$(git show origin/main:products/catalyst/chart/Chart.yaml | awk '/^version:/{print $2; exit}' | tr -d '"')"
        echo "    a catalogue pin moves: umbrella-follow would bump bp-catalyst-platform (on main $umain, here $uv) to its next free version and dispatch blueprint-release.yaml blueprint=catalyst tree=products"
      fi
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
    case "$(git -C "$CI/repo.git" log -1 --format=%B "$sha")" in
      *"[skip ci]"* | *"[ci skip]"* | *"[no ci]"* | *"[skip actions]"* | *"[actions skip]"*)
        log "push of $sha: its message holds [skip ci], so GitHub starts no workflow for it: nothing runs"
        done_items=$((done_items + 1))
        continue
        ;;
    esac
    before="$(git -C "$CI/repo.git" rev-parse "$sha^1")"
    # The poller runs the newest of several pushes with the paths all of them changed
    # (OWNCI_PUSH_BEFORE, the main it last released): the release commits a chain makes are
    # pushes of their own (their parent).
    if [ "$n" = 1 ] && [ -n "${OWNCI_PUSH_BEFORE:-}" ]; then before="$OWNCI_PUSH_BEFORE"; fi
    new_run "$sha" "$n"
    # .pushed: a chain ran this push (poll.sh starts none for it again); a dry run leaves none.
    [ "$DRY" = 1 ] || : > "$CI/push/$sha/.pushed"
    git -C "$run/src" diff --name-only --no-renames "$before" "$sha" > "$run/changed.txt"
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
    new_run "$sha" "$n"
    inputs="{}"
    for kv in "$@"; do
      inputs="$(printf '%s' "$inputs" | jq -c --arg k "${kv%%=*}" --arg v "${kv#*=}" '. + {($k): $v}')"
    done
    : > "$run/changed.txt"
    ownci select -repo "$run/src" -changed "$run/changed.txt" -event workflow_dispatch -base-ref main \
      -host-jobs "$here/host-jobs.txt" -not-run "$here/not-run.txt" -all |
      awk -F'\t' -v wf="$wf" '$2 == wf' > "$run/selection-all.tsv"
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
    echo "$wf" >> "$run/workflows.txt"
  done < "$here/push-run.txt"
  echo "  workflows GitHub would start for this $event:"
  while read -r wf; do
    reason="$(awk -F'\t' -v wf="$wf" '$2 == wf && $1 == "run" {print $8; exit}' "$run/selection-all.tsv")"
    if grep -q -x -F "$wf" "$run/workflows.txt"; then
      echo "    RUN  $wf ($reason)"
    else
      why="$(awk -v wf="$wf" '$1 == "#" && $2 == wf {$1 = ""; $2 = ""; sub(/^ +/, ""); print; exit}' "$here/push-run.txt")"
      case "$reason" in
        *"write contents"* | *"write packages"* | *",contents"* | *",packages"* | *"contents,"* | *"packages,"*) ;;
        *) why="${why:-a check: it publishes and commits nothing, and push mode runs what releases}" ;;
      esac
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
    log "runs $wf ($event of $sha)"
    rc=0
    OWNCI_EVENT="$event" OWNCI_DRY=true OWNCI_PRIORITY=0.00000 OWNCI_CONCURRENT_JOBS=1 \
      sh "$here/run-workflow.sh" "$run" "$wf" light 34600 > "$run/out-${wf%.y*ml}.txt" 2>&1 || rc=$?
    ownci results -file "$run/results.tsv" -workflow "$wf" 2> /dev/null | awk -F'\t' '{print "  " $2 ": " $3}' 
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
      failed="$wf ($event of $sha), run $run"
      break 2
    fi
  done
  done_items=$((done_items + 1))
done

# The chain ends on main's umbrella: every catalogue-seed pin must be carried by a version of
# bp-catalyst-platform (scripts/check-umbrella-republish-gate.py, the umbrella-follow job's own
# gate). A pin a release moved after the umbrella's last version gets the umbrella released
# again (a dispatch of blueprint-release.yaml for products/catalyst: the next version,
# published, signed, its release commit on main), at most twice; a gate still red fails the
# chain, loudly.
if [ -z "$failed" ] && [ "$DRY" != 1 ] && [ "${OWNCI_PUSH_NO_GATE:-}" != 1 ]; then
  round=0
  while :; do
    fetch_main
    g="$(mktemp -d)"
    git clone -q "$CI/repo.git" "$g/src"
    git -C "$g/src" checkout -q --detach refs/heads/main
    if (cd "$g/src" && python3 scripts/check-umbrella-republish-gate.py --ref HEAD) > "$g/gate.txt" 2>&1; then
      log "main $(git -C "$g/src" rev-parse --short HEAD): $(grep -E '^PASS' "$g/gate.txt" | cut -c1-200)"
      rm -rf "$g"
      break
    fi
    grep -E 'FAIL|pin' "$g/gate.txt" | head -n 8
    rm -rf "$g"
    round=$((round + 1))
    if [ "$round" -gt 2 ]; then
      failed="main's umbrella-republish gate is still red after two releases of the umbrella"
      break
    fi
    log "main's umbrella-republish gate is red: the umbrella follows (release $round of at most 2)"
    if ! OWNCI_PUSH_LOCKED=1 OWNCI_PUSH_NO_GATE=1 sh "$0" -dispatch blueprint-release.yaml blueprint=catalyst tree=products; then
      failed="the umbrella follow (blueprint-release.yaml, products/catalyst) failed"
      break
    fi
  done
fi

if [ -n "$failed" ]; then
  log "STOPPED at the first failure: $failed"
  log "not started: $(wc -l < "$chain") item(s): $(tr '\n' ';' < "$chain")"
  exit 1
fi
log "chain done: $done_items item(s)"
