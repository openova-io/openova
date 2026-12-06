#!/bin/sh
# dispatch.sh: a start by hand of ONE workflow, and optionally ONE of its jobs, as GitHub's
# workflow_dispatch (what `gh workflow run <workflow> --ref <branch> -f name=value` starts).
# Sourced by run-pr.sh and run-main.sh, and by test-dispatch.sh:
#
#   OWNCI_DISPATCH=<workflow file> [OWNCI_DISPATCH_JOB=<job id>] sh run-pr.sh <pr> [name=value ...]
#   OWNCI_DISPATCH=<workflow file> [OWNCI_DISPATCH_JOB=<job id>] sh run-main.sh [name=value ...]
#
# A job meant only for a start by hand or a merge group (`if: github.event_name !=
# 'pull_request'`, handover-hermetic of conformance-local.yaml) never runs in a pull_request run;
# this is how it runs. It is a CHECK run, never the release side: run-workflow.sh gets OWNCI_HAND=1
# and plays workflow_dispatch with the secrets of job-secrets.txt for that workflow, as on a pull
# request (no push-secrets.txt, no job left out by job-drop-push.txt, no registry credential, no
# release key, no recorded `gh workflow run`): nothing is published. The event is GitHub's
# workflow_dispatch payload (run-push.sh -dispatch writes the same): ref (refs/heads/<branch>),
# inputs (each name=value word, a string), workflow, repository, organization and sender; act
# takes github.sha from the checkout, which is at the commit, on that branch. So
# github.event_name is workflow_dispatch: a job with `if: github.event_name != 'pull_request'`
# runs and one with `if: github.event_name == 'pull_request'` is skipped. A host job
# (host-jobs.txt) runs on the machine through the host queue and the host lock, as the install
# does. On a pull request's head every status ownci writes starts with "started by hand"
# (HAND_NOTE, OWNCI_STATUS_NOTE, ownci's poster), and ci-gate is posted again when the start by
# hand begins and when it ends, from every status of the head, its result among them, the worst
# winning, and from every context of the head's pull_request selection: one that the pull
# request's own run has not written yet is not ended, so a start by hand never makes ci-gate
# green alone (dispatch_gate); on main no status is written.
#
# The timer's run of a head (run-pr.sh) never writes over a start by hand: a job that runs only
# on a start by hand (host-jobs.txt, third word "hand") leaves its selection, and its one status
# is written with ownci status -keep-hand (hand_timer). When the change touches a path that job
# names (ownci hand: the line paths='...' of its step decide, read from the workflow), ci-gate
# requires a start by hand of it: its status reads "needs a start by hand (<command>)", pending,
# until a start by hand writes it (gate -hand).
# The caller sets here (the runner's folder) and has REPO; dispatch_run reads the run folder.
# shellcheck disable=SC2154 # here and REPO are the caller's

# HAND_NOTE: the start of every status a start by hand writes on a pull request's head. ownci
# reads a status that starts with it ("started by hand: ") as one of a start by hand (status.go).
HAND_NOTE="started by hand"

# dispatch_work <state folder> <pr> <head>: the folder of a start by hand on a pull request's
# head (its run folders, job logs and results.tsv), apart from the timer's <state>/<pr>/<head>,
# whose pid and .done poll.sh reads.
dispatch_work() {
  echo "$1/hand/$2-$3"
}

# dispatch_ref_ok <branch>: true when the branch name holds only A-Z a-z 0-9 . _ / -. head.env
# is sourced as shell, as root (run-workflow.sh, leak-check.sh), and git takes names such as
# 'fix/a;id>x' and 'fix/a$(id)': a branch of any other character is never written into it.
dispatch_ref_ok() {
  case "$1" in
    "" | *[!A-Za-z0-9._/-]*) return 1 ;;
  esac
  return 0
}

# gate_exclude <selection-all.tsv of a pull_request selection>: the contexts ci-gate does not
# judge, comma separated: the install checks (host-jobs.txt, third word install; ruling 275).
gate_exclude() {
  awk 'NR == FNR { if ($1 !~ /^#/ && $3 == "install") inst[$1 " " $2] = 1; next }
    ($2 " " $3) in inst {print $5}' "$here/host-jobs.txt" FS='\t' "$1" | sort -u | paste -s -d, -
}

# hand_jobs <checkout> <changed paths> <pr> <out>: the jobs that run only on a start by hand, one
# line each (ownci hand: workflow, job id, context, required or optional, the command, why).
# When ownci hand cannot run, every such job is required.
hand_jobs() {
  if ! ownci hand -repo "$1" -changed "$2" -host-jobs "$here/host-jobs.txt" -pr "$3" > "$4"; then
    awk '$1 !~ /^#/ && $3 == "hand" {printf "%s\t%s\t%s\trequired\tsee host-jobs.txt\townci hand could not judge the change\n", $1, $2, $2}' \
      "$here/host-jobs.txt" > "$4"
  fi
}

# hand_timer <run folder> <head>: in the timer's run of a pull request's head, the jobs of
# <run>/hand.tsv leave <run>/selection.tsv (their if is false on a pull request; the run's queue,
# watchers and restate write only what is selected), and each gets one status unless a start by
# hand of this head wrote it (ownci status -keep-hand): pending "needs a start by hand
# (<command>)" when the change requires it, success "skipped" when it does not and it was selected.
hand_timer() {
  tab="$(printf '\t')"
  while IFS="$tab" read -r hw hid hctx hneed hcmd hwhy; do
    [ -n "$hid" ] || continue
    sel=false
    if awk -F'\t' -v w="$hw" -v j="$hid" '$2 == w && $3 == j {f = 1} END {exit !f}' "$1/selection.tsv"; then
      sel=true
      awk -F'\t' -v w="$hw" -v j="$hid" '!($2 == w && $3 == j)' "$1/selection.tsv" > "$1/selection.tsv.new"
      mv "$1/selection.tsv.new" "$1/selection.tsv"
    fi
    if [ "$hneed" = required ]; then
      ownci status -keep-hand -repo "$REPO" -sha "$2" -context "$hctx" -state pending \
        -description "needs a start by hand ($hcmd)" < /dev/null || echo "hand_timer: the status of $hctx could not be written"
    elif [ "$sel" = true ]; then
      ownci status -keep-hand -repo "$REPO" -sha "$2" -context "$hctx" -state success \
        -description "skipped: runs only on a start by hand; $hwhy" < /dev/null || echo "hand_timer: the status of $hctx could not be written"
    fi
  done < "$1/hand.tsv"
}

# hand_gate <head> <excluded contexts> <hand.tsv> [<selection-pr.tsv>]: ci-gate of the head from
# every status of it, the worst winning; a context hand.tsv requires counts only by a status a
# start by hand wrote. With the head's pull_request selection (a start by hand: dispatch_gate)
# every context of its run lines counts too, and one without a status is not ended: ci-gate is
# then pending, "the pull request's own run has not reported yet", never green (ownci gate -expect).
hand_gate() {
  if [ -n "${4:-}" ]; then
    OWNCI_STATUS_NOTE="" ownci gate -repo "$REPO" -sha "$1" -exclude "$2" -hand "$3" -expect "$4"
  else
    OWNCI_STATUS_NOTE="" ownci gate -repo "$REPO" -sha "$1" -exclude "$2" -hand "$3"
  fi
}

# hand_scope <run folder> <pr>: what ci-gate judges on the head when a start by hand posts it, as
# the timer's run of the head judges it (run-pr.sh), on the tree that run tests: the head merged
# into its base's head (<run>/pr-merge, a worktree of src, removed again). <run>/selection-pr.tsv
# is the pull_request selection of the head's changed paths (<run>/pr-changed.txt) there, and
# <run>/hand.tsv its jobs of a start by hand. selection-pr.tsv is left out when the head does not
# merge (the timer's run then writes no status) or ownci select fails, so that ci-gate waits for
# the pull request's own run. The run folder holds src (the head on its branch, its base's head
# as origin/<base>) and head.env (BASE_REF).
hand_scope() {
  hs_base="$(sed -n 's/^BASE_REF=//p' "$1/head.env")"
  hs_tree="$1/pr-merge"
  rm -f "$1/selection-pr.tsv"
  if git -C "$1/src" worktree add -q --detach "$hs_tree" "origin/$hs_base" > "$1/pr-merge.log" 2>&1 &&
    git -C "$hs_tree" -c user.name=ownci -c user.email=ownci@users.noreply.github.com -c commit.gpgsign=false \
      merge -q --no-ff -m "Merge the head into $hs_base" "$(git -C "$1/src" rev-parse HEAD)" >> "$1/pr-merge.log" 2>&1; then
    if ! ownci select -repo "$hs_tree" -changed "$1/pr-changed.txt" -base-ref "$hs_base" -action synchronize \
      -host-jobs "$here/host-jobs.txt" -not-run "$here/not-run.txt" -all > "$1/selection-pr.tsv"; then
      rm -f "$1/selection-pr.tsv"
    fi
    hand_jobs "$hs_tree" "$1/pr-changed.txt" "$2" "$1/hand.tsv"
  else
    echo "hand_scope: the head could not be merged into origin/$hs_base ($1/pr-merge.log): ci-gate waits for the pull request's own run"
    hand_jobs "$1/src" "$1/pr-changed.txt" "$2" "$1/hand.tsv"
  fi
  git -C "$1/src" worktree remove --force "$hs_tree" 2> /dev/null || { rm -rf "$hs_tree"; git -C "$1/src" worktree prune; }
}

# dispatch_gate <run folder> <head>: ci-gate posted by a start by hand (dispatch_run, end-run.sh):
# every context of the head's pull_request selection counts (hand_scope), the install checks left
# out as the timer's run leaves them out; a context of it with no status is not ended.
dispatch_gate() {
  hand_gate "$2" "$(gate_exclude "$1/selection-pr.tsv" 2> /dev/null)" "$1/hand.tsv" "$1/selection-pr.tsv"
}

# dispatch_held <selection.tsv> <mode> <dry> <pr> <head>: a host start by hand waits in the host
# queue while the install hold (<state>/queue/host.hold) does not name its pull request (0 for
# main; queue.sh room); each selected job's status says so, as the timer's path does (none on main).
dispatch_held() {
  dh="${OWNCI_STATE:-/var/lib/ci}/queue/host.hold"
  if [ "$2" != host ] || [ ! -f "$dh" ] || grep -q -x -F "$4" "$dh"; then return 0; fi
  echo "dispatch: held: the host jobs wait until main can install again ($dh does not name $4); this start by hand runs then"
  [ "$3" != true ] || return 0
  cut -f5 "$1" | sort -u | while read -r dn; do
    ownci status -repo "$REPO" -sha "$5" -context "$dn" -state pending \
      -description "held: the host jobs wait until main can install again; this one runs then ($(hostname))" < /dev/null || true
  done
}

# dispatch_inputs [name=value ...]: the inputs as one JSON object of strings (a value may hold
# spaces and "="). Exit 2, naming it, on a word that is not name=value.
dispatch_inputs() {
  di='{}'
  for kv in "$@"; do
    dn="${kv%%=*}"
    case "$kv" in *=*) ;; *) dn="" ;; esac
    case "$dn" in
      "" | [!A-Za-z_]* | *[!A-Za-z0-9_-]*)
        echo "dispatch: '$kv' is not an input name=value" >&2
        return 2
        ;;
    esac
    di="$(printf '%s' "$di" | jq -c --arg n "$dn" --arg v "${kv#*=}" '. + {($n): $v}')" || return 2
  done
  printf '%s\n' "$di"
}

# dispatch_event <event file> <ref> <workflow file> <repository JSON file> <sender> <inputs JSON>
dispatch_event() {
  jq -n --arg ref "$2" --arg wf ".github/workflows/$3" --slurpfile repo "$4" --arg sender "$5" --argjson inputs "$6" '{
    ref: $ref, inputs: $inputs, workflow: $wf, repository: $repo[0],
    organization: {login: $repo[0].owner.login}, sender: {login: $sender}}' > "$1"
}

# dispatch_select <selection-all.tsv> <workflow file> [job id]: the lines of `ownci select -event
# workflow_dispatch` that run, of that workflow, of that job when one is named. Exit 1 with the
# reason when there is none (no workflow_dispatch trigger, not run here by not-run.txt, no such
# job), and when the named job needs another: act would start what it needs too, unselected.
dispatch_select() {
  ds="$(awk -F'\t' -v wf="$2" -v job="${3:-}" '$1 == "run" && $2 == wf && (job == "" || $3 == job)' "$1")"
  if [ -z "$ds" ]; then
    why="$(awk -F'\t' -v wf="$2" '$2 == wf && $1 != "run" {print $8; exit}' "$1")"
    if [ -n "$why" ]; then
      echo "dispatch: $2 is not started here: $why" >&2
    elif [ -n "${3:-}" ] && awk -F'\t' -v wf="$2" '$1 == "run" && $2 == wf {f = 1} END {exit !f}' "$1"; then
      echo "dispatch: $2 has no job $3" >&2
    else
      echo "dispatch: there is no workflow $2" >&2
    fi
    return 1
  fi
  dneeds="$(printf '%s\n' "$ds" | cut -f7 | head -n 1)"
  if [ -n "${3:-}" ] && [ "$dneeds" != - ]; then
    echo "dispatch: the job $3 of $2 needs $dneeds: start the whole workflow" >&2
    return 1
  fi
  printf '%s\n' "$ds"
}

# dispatch_mode <selection.tsv> <workflow file> <host-jobs.txt>: host when a selected job runs on
# the machine (host-jobs.txt) and the workflow is not a "bind" one, which runs on the machine
# but is queued as a light workflow (as in run-pr.sh); light otherwise.
dispatch_mode() {
  if awk -F'\t' '$4 == "host" {f = 1} END {exit !f}' "$1" &&
    ! awk -v wf="$2" '$1 == wf && $3 == "bind" {f = 1} END {exit !f}' "$3"; then
    echo host
  else
    echo light
  fi
}

# dispatch_env [note]: what run-workflow.sh and ownci get: the event workflow_dispatch, a check
# run (OWNCI_HAND=1), the job named (OWNCI_DISPATCH_JOB: act -j) and the note every status of the
# run starts with (none on main).
dispatch_env() {
  OWNCI_EVENT=workflow_dispatch
  OWNCI_HAND=1
  OWNCI_DISPATCH_JOB="${OWNCI_DISPATCH_JOB:-}"
  OWNCI_STATUS_NOTE="${1:-}"
  export OWNCI_EVENT OWNCI_HAND OWNCI_DISPATCH_JOB OWNCI_STATUS_NOTE
}

# dispatch_run <run folder> <ref> <sender> <dry: true|false> [name=value ...]: the start by hand
# of OWNCI_DISPATCH in a run folder that holds the checkout (src: the commit, on the branch of
# ref), head.env (PR, HEAD_SHA the commit, EVENT_REF the ref, BASE_REF the pull request's base)
# and repo.json; not dry, also pr-changed.txt (the pull request's changed paths). Writes
# selection-all.tsv, selection.tsv, event.json, results.tsv and out-<workflow>.txt there; the job
# logs go to its parent folder. Not dry (a pull request's head): the selected jobs' statuses say
# "started by hand", and ci-gate is posted when it begins (pending while it runs) and when it ends,
# from every status of the head and every context of its pull_request selection (dispatch_gate:
# selection-pr.tsv and hand.tsv of hand_scope; the install checks left out, as the timer's run
# does). Dry (main): no status. Exit 0 when every selected job passed.
# shellcheck disable=SC2154 # here is the caller's
dispatch_run() {
  dr_run="$1"
  dr_ref="$2"
  dr_sender="$3"
  dr_dry="$4"
  shift 4
  dr_wf="$OWNCI_DISPATCH"
  dr_inputs="$(dispatch_inputs "$@")" || return 2
  : > "$dr_run/changed.txt"
  ownci select -repo "$dr_run/src" -changed "$dr_run/changed.txt" -event workflow_dispatch -base-ref "${dr_ref#refs/heads/}" \
    -host-jobs "$here/host-jobs.txt" -not-run "$here/not-run.txt" -all > "$dr_run/selection-all.tsv" || return 1
  dispatch_select "$dr_run/selection-all.tsv" "$dr_wf" "${OWNCI_DISPATCH_JOB:-}" > "$dr_run/selection.tsv" || return 1
  dispatch_event "$dr_run/event.json" "$dr_ref" "$dr_wf" "$dr_run/repo.json" "$dr_sender" "$dr_inputs" || return 1
  dr_mode="$(dispatch_mode "$dr_run/selection.tsv" "$dr_wf" "$here/host-jobs.txt")"
  dr_sha="$(sed -n 's/^HEAD_SHA=//p' "$dr_run/head.env")"
  dr_pr="$(sed -n 's/^PR=//p' "$dr_run/head.env")"
  if [ "$dr_dry" = true ]; then
    dispatch_env
  else
    dispatch_env "$HAND_NOTE"
    ownci queue -select "$dr_run/selection.tsv" -logdir "$(dirname "$dr_run")" -sha "$dr_sha" -repo "$REPO" || true
    # What ci-gate judges on this head, as the timer's run judges it: every context of the
    # pull_request selection of the head's changed paths, and its jobs of a start by hand.
    hand_scope "$dr_run" "$dr_pr"
    dispatch_gate "$dr_run" "$dr_sha" || echo "dispatch: ci-gate could not be posted"
  fi
  dispatch_held "$dr_run/selection.tsv" "$dr_mode" "$dr_dry" "$dr_pr" "$dr_sha"
  echo "dispatch: $dr_wf$([ -z "$OWNCI_DISPATCH_JOB" ] || echo " (job $OWNCI_DISPATCH_JOB)") as workflow_dispatch of $dr_ref at $dr_sha, $dr_mode, inputs $dr_inputs; $(wc -l < "$dr_run/selection.tsv") job(s), run $dr_run"
  OWNCI_DRY="$dr_dry" sh "$here/run-workflow.sh" "$dr_run" "$dr_wf" "$dr_mode" 34800 > "$dr_run/out-${dr_wf%.y*ml}.txt" 2>&1 ||
    echo "dispatch: $dr_wf ended with an error (out-${dr_wf%.y*ml}.txt)"
  # The result is judged with every other status of the head: ci-gate again, the worst winning.
  if [ "$dr_dry" != true ]; then
    dispatch_gate "$dr_run" "$dr_sha" || echo "dispatch: ci-gate could not be posted"
  fi
  ownci results -file "$dr_run/results.tsv" || true
  ownci results -file "$dr_run/results.tsv" -select "$dr_run/selection.tsv" -check > /dev/null 2>&1
}
