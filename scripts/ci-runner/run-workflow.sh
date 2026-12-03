#!/bin/sh
# run-workflow.sh <run dir> <workflow file> <mode light|host> <port>
# The run dir (made by run-pr.sh) holds the checkout, the event and the selection; the logs of
# the jobs go to its parent, the folder of the head.
# Runs one workflow of a pull request head under act; ownci watch writes one log per job and
# posts a commit status per job. Called by run-pr.sh.
#
# All jobs share the machine's Docker. A workflow that makes a kind cluster names it itself,
# and GitHub throws the machine away after the job; here the next run would find the cluster.
# So a workflow that uses kind runs alone among the kind workflows (/var/lib/ci/kind.lock),
# and every kind cluster that appeared during its run is deleted after it.
set -eu
run="$1"
work="$(dirname "$run")"
wf="$2"
mode="$3"
port="$4"
here="$(cd "$(dirname "$0")" && pwd)"
. "$here/versions.env"
# act refuses to run without HOME ("$HOME is not defined"), and a unit started by hand has none
# (the install of main at 12:31 ended so in 0 s).
HOME="${HOME:-/root}"
export HOME
# This machine's own limits (for example the light machine: OWNCI_MAX_LIGHT=14).
if [ -f /etc/ownci/machine.env ]; then . /etc/ownci/machine.env; fi
. "$run/head.env"
stem="${wf%.y*ml}"
file="$run/src/.github/workflows/$wf"
# The event act plays: pull_request (run-pr.sh), push or workflow_dispatch (run-push.sh, the
# runner's push mode, which releases).
EVENT="${OWNCI_EVENT:-pull_request}"
heavy_others="$(awk -v wf="$wf" '$1 == wf {print $2; exit}' "$here/heavy-workflows.txt" 2> /dev/null)"
case "$EVENT" in pull_request | push | workflow_dispatch) ;; *) echo "run-workflow: unknown event $EVENT"; exit 2 ;; esac

# Steps left out (step-drop.txt), and in push mode whole jobs (job-drop-push.txt): the workflow
# runs from a copy without them.
drops="$(awk -v wf="$wf" '$1 == wf {print}' "$here/step-drop.txt")"
jdrops=""
if [ "$EVENT" != pull_request ]; then jdrops="$(awk -v wf="$wf" '$1 == wf {print $2}' "$here/job-drop-push.txt")"; fi
maps="$(awk '$1 !~ /^#/ && NF >= 2 {print $1, $2}' "$here/uses-map.txt" | while read -r from to; do
  grep -q -F "uses: $from" "$file" && echo "$from $to"
done || true)"
# Every run plays its own copy of the workflow, named after the pull request, the head and this
# process: act names the job containers (and their networks) after the workflow's and the
# job's names only, so two runs of one workflow under the same name removed each other's
# containers (exit code 137 on pull request 9475), and a workflow could run only once at a time
# on a machine. The steps still read the original name: GITHUB_WORKFLOW (play below), and
# github.workflow is read only in concurrency groups, which act does not apply.
WF_NAME="$(yq -r '.name // ""' "$file")"
[ -n "$WF_NAME" ] || WF_NAME=".github/workflows/$wf"
mkdir -p "$run/variants"
cp "$file" "$run/variants/$wf"
N="$WF_NAME #$PR $(printf '%.7s' "$HEAD_SHA") $$" yq -i '.name = strenv(N)' "$run/variants/$wf"
{
  if [ -n "$maps" ]; then
    printf '%s\n' "$maps" | while read -r from to; do
      F="$from" T="$to" yq -i '(.jobs[].steps[]? | select(.uses == strenv(F)) | .uses) = strenv(T)' "$run/variants/$wf"
      echo "run-workflow: $wf runs $to where it names $from (uses-map.txt)"
    done
  fi
  if [ -n "$drops" ]; then
    printf '%s\n' "$drops" | while read -r _ job match; do
      J="$job" M="$match" yq -i 'del(.jobs[strenv(J)].steps[] | select(.uses == strenv(M) or .name == strenv(M)))' "$run/variants/$wf"
      echo "run-workflow: $wf runs without the step '$match' of job $job (step-drop.txt)"
    done
  fi
  for job in $jdrops; do
    J="$job" yq -i 'del(.jobs[strenv(J)])' "$run/variants/$wf"
    echo "run-workflow: $wf runs without its job $job (job-drop-push.txt)"
  done
  if [ "$EVENT" != pull_request ]; then
    # The registry credential is the registry login of the release workflows only: the logins
    # to ghcr.io (docker/login-action's password, helm registry login) read it as
    # OWNCI_REGISTRY_TOKEN; GITHUB_TOKEN is the API token of push-secrets.txt.
    n="$(grep -c -E '(password: |helm registry login).*secrets\.GITHUB_TOKEN|secrets\.GITHUB_TOKEN.*helm registry login' "$run/variants/$wf" || true)"
    sed -i -E '/(password: |helm registry login)/s/secrets\.GITHUB_TOKEN/secrets.OWNCI_REGISTRY_TOKEN/' "$run/variants/$wf"
    # A step that logs in itself (docker login ... --password-stdin from an env variable that
    # holds GITHUB_TOKEN) gets the registry credential in that variable: services-build.yaml's
    # pin-alert-relay read its image with the API token, "403 Forbidden" (3 December).
    e="$(yq '[.jobs[] | select(has("steps")) | .steps[] | select((.run // "") | test("(docker|helm registry|oras|skopeo|crane auth) login")) | .env[] | select(test("secrets\.GITHUB_TOKEN"))] | length' "$run/variants/$wf" 2> /dev/null || echo 0)"
    if [ "${e:-0}" != 0 ]; then
      yq -i '(.jobs[] | select(has("steps")) | .steps[] | select((.run // "") | test("(docker|helm registry|oras|skopeo|crane auth) login")) | .env[] | select(test("secrets\.GITHUB_TOKEN"))) |= sub("secrets\.GITHUB_TOKEN"; "secrets.OWNCI_REGISTRY_TOKEN")' "$run/variants/$wf"
      n=$((n + e))
    fi
    echo "run-workflow: $wf logs in to the registry with the registry credential at $n place(s); every other use of GITHUB_TOKEN gets the API token"
  fi
}
file="$run/variants/$wf"

# Push mode releases: until main has them, the release signing key of the runner
# (keys/release-cosign.pub, pull request 9494) and the signing action that signs with it when
# there is no Actions identity token (pull request 9492) go into this run's checkout, said here.
if [ "$EVENT" != pull_request ]; then
  # GitHub's checkout of a push to main (or a dispatch on main) is the branch main at that
  # commit, tracking origin/main: a release step that commits and runs a plain "git push"
  # (services-build.yaml's deploy job) failed on a detached head, "You are not currently on a
  # branch" (3 December).
  if ! git -C "$run/src" symbolic-ref -q HEAD > /dev/null; then
    git -C "$run/src" checkout -q -B main HEAD
    git -C "$run/src" branch -q --set-upstream-to=origin/main main 2> /dev/null || true
  fi
  if ! cmp -s /etc/ownci/release-cosign.pub "$run/src/keys/release-cosign.pub"; then
    cp /etc/ownci/release-cosign.pub "$run/src/keys/release-cosign.pub"
    echo "run-workflow: keys/release-cosign.pub of this checkout is not the runner's release key: the rotated public half (pull request 9494) is put in the run folder's checkout"
  fi
  act_action="$run/src/.github/actions/sign-and-attest/action.yaml"
  if [ -f "$act_action" ] && ! grep -q 'ACTIONS_ID_TOKEN_REQUEST_URL' "$act_action"; then
    cp "$here/shims/sign-and-attest.action.yaml" "$act_action"
    echo "run-workflow: the signing action of this checkout has no release-key-only path: the action of pull request 9492 is put in the run folder's checkout"
  fi
  mkdir -p "$run/dispatch"
fi

onhost=false
[ "$mode" != host ] || onhost=true
if [ "$mode" != host ] && awk -v wf="$wf" '$1 == wf && $3 == "bind" {f = 1} END {exit !f}' "$here/host-jobs.txt"; then
  onhost=true
  echo "run-workflow: $wf mounts files its job makes into containers: it runs on the machine (host-jobs.txt bind), queued as a light workflow"
fi
if [ "$onhost" = true ]; then
  platforms="-P ubuntu-latest=-self-hosted -P ubuntu-24.04=-self-hosted -P ubuntu-22.04=-self-hosted"
else
  platforms="-P ubuntu-latest=$RUNNER_IMAGE -P ubuntu-24.04=$RUNNER_IMAGE -P ubuntu-22.04=$RUNNER_IMAGE"
fi

# The secrets of this workflow (job-secrets.txt; push-secrets.txt in push mode): act reads each one named by -s NAME from its
# own environment, so a value never passes through a dotenv file (a regex would be mangled)
# and never sits on a command line. A job gets no GITHUB_TOKEN unless its workflow has a line
# for it (OWNCI_DEFAULT_JOB_TOKEN can name a file to change that); "-" is no token.
secret_flags=""
leak_pairs=""
token_src="${OWNCI_DEFAULT_JOB_TOKEN:--}"
while read -r w name src; do
  case "$w" in "" | "#"*) continue ;; esac
  [ "$w" = "$wf" ] || [ "$w" = "*" ] || continue
  case "$name" in *[!A-Z0-9_]* | "") echo "run-workflow: bad secret name '$name' in job-secrets.txt"; exit 2 ;; esac
  if [ "$name" = GITHUB_TOKEN ]; then
    token_src="$src"
    continue
  fi
  [ -s "$src" ] || { echo "run-workflow: the secret $name of $wf: $src is missing"; exit 2; }
  eval "$name=\$(cat \"\$src\"); export $name"
  secret_flags="$secret_flags -s $name"
  leak_pairs="$leak_pairs $name=$src"
done < "$here/$( [ "$EVENT" = pull_request ] && echo job-secrets.txt || echo push-secrets.txt )"
if [ "$token_src" != - ]; then
  GITHUB_TOKEN="$(cat "$token_src")"
  export GITHUB_TOKEN
  secret_flags="$secret_flags -s GITHUB_TOKEN"
  leak_pairs="$leak_pairs GITHUB_TOKEN=$token_src"
fi

# The time each job may run (ownci watch ends the run past it, with error "timed out on the
# runner"): its timeout-minutes, or 90 minutes when it sets none or an expression.
yq -r '.jobs | to_entries[] | .key + " " + ((.value."timeout-minutes" // "") | tostring)' "$file" > "$run/timeouts-$stem.txt" 2> /dev/null || : > "$run/timeouts-$stem.txt"

# act's artifact server listens on 127.0.0.1:<port>; a port another run holds (run-main.sh and a
# run of a pull request picked 34901 both, 3 December: "bind: address already in use") moves on
# to the next free one.
free_port() {
  while ss -ltnH "( sport = :$port )" 2> /dev/null | grep -q .; do port=$((port + 1)); done
}

play() {
  free_port
  # A value with newlines (the registry file) reaches the job only as one "--env NAME=value"
  # argument: act gives "--env NAME" without a value an empty one (measured on pull request 9493).
  # GitHub sets GITHUB_WORKFLOW_REF and a unique GITHUB_RUN_ID; act leaves the first empty and
  # gives every run the id 1. The acceptance suite names its record's producer from them, and
  # acceptance-gate.py refuses a record without the workflow (pull request 9493).
  ref="refs/pull/$PR/merge"
  [ "$EVENT" = pull_request ] || ref=refs/heads/main
  set -- --env "GITHUB_WORKFLOW=$WF_NAME" --env "GITHUB_WORKFLOW_REF=$REPO/.github/workflows/$wf@$ref" \
    --env "GITHUB_RUN_ID=$(date +%s)$$"
  copts="--label $label"
  if [ "$EVENT" != pull_request ]; then
    # gh workflow run is recorded here for the runner (image/gh-dispatch.sh).
    set -- "$@" --env OWNCI_DISPATCH_DIR=/ownci-dispatch
    copts="$copts -v $run/dispatch:/ownci-dispatch"
  fi
  if [ -n "${LOCAL_PACK_REGISTRY_MIRROR:-}" ]; then
    set -- "$@" --env "LOCAL_PACK_REGISTRY_MIRROR=$LOCAL_PACK_REGISTRY_MIRROR"
  fi
  mkdir -p "$run/artifacts/$stem"
  cd "$run"
  # The files act reads from its working folder (.env, .secrets, .vars, .input, .actrc) are
  # named explicitly, so that a pull request cannot hand act its own. --verbose: act logs its
  # decision to skip a job (its if is false) only at debug level; ownci watch keeps that line,
  # the one evidence of a skip, and drops the rest of the debug log.
  # shellcheck disable=SC2086 # $platforms and $secret_flags are lists of flags
  timeout --kill-after=60 "${OWNCI_WORKFLOW_TIMEOUT:-4h}" \
    ownci watch -select "$run/selection.tsv" -results "$run/results.tsv" -workflow "$wf" -logdir "$work" -sha "$HEAD_SHA" -repo "$REPO" -dry="${OWNCI_DRY:-false}" \
    -timeouts "$run/timeouts-$stem.txt" -attempt "${attempt:-1}" -try "$((${OWNCI_DISK_REQUEUE:-0} * 2 + ${attempt:-1}))" -- \
    act "$EVENT" \
    -C "${SRC:-$run/src}" \
    -W "$file" \
    -e "${EVENT_FILE:-$run/event.json}" \
    --json \
    --verbose \
    --pull=false \
    --rm \
    $platforms \
    $secret_flags \
    "$@" \
    --secret-file /dev/null --env-file /dev/null --var-file /dev/null --input-file /dev/null \
    --actor "$PR_AUTHOR" \
    --defaultbranch main \
    --concurrent-jobs "${OWNCI_CONCURRENT_JOBS:-2}" \
    --artifact-server-path "$run/artifacts/$stem" \
    --artifact-server-addr "${SERVE_ADDR:-127.0.0.1}" \
    --artifact-server-port "$port" \
    --cache-server-addr "${SERVE_ADDR:-127.0.0.1}" \
    --network "${ACT_NETWORK:-host}" \
    --cache-server-path /var/lib/ci/cache \
    --action-cache-path /var/lib/ci/actions \
    --use-new-action-cache \
    --container-options "$copts"
}

# The queue of the machine (/var/lib/ci/queue/<mode>): a workflow starts when its ticket is the
# first one and the machine has room. A ticket's name sorts by OWNCI_PRIORITY (poll.sh gives
# branches fix/ 0, others 1, then the pull request's creation time), then the pull request.
# Light: the 1-minute load under OWNCI_MAX_LOAD (32), more than OWNCI_MIN_FREE_GB (16) GB of
# memory available, at most OWNCI_MAX_LIGHT (10) light workflows running, and OWNCI_LIGHT_GAP (10) seconds since
# the last start, so that the load of one start shows before the next. Host (the install
# check): one at a time, /var/lib/ci/host.lock, and the same memory floor.
mkdir -p /var/lib/ci/locks
q="/var/lib/ci/queue/$mode"
mkdir -p "$q" /var/lib/ci/queue/running
ticket="$q/${OWNCI_PRIORITY:-1.9999999999}_$(printf '%07d' "$PR")_$$_$stem"
: > "$ticket"
label="ownci.run=$(basename "$run")-$stem"

# The machines of the local pack (containers, volumes, networks named catalyst-sov-*): the
# host workflows run one at a time, so any that exist when one starts or after one was stopped
# are leftovers. The additive plan of conformance-local names its machines after a fixed
# fixture (catalyst-sov-example-test-01234567), not after the head: a stopped run left that
# network behind and the next install failed on "network ... already exists" (pull request 9493).
pack_leftovers() {
  for kind in container volume network; do
    all=""
    [ "$kind" != container ] || all=-a
    # shellcheck disable=SC2086 # $all is one flag or none
    ids="$(docker "$kind" ls -q $all --filter "name=catalyst-sov-" 2> /dev/null || true)"
    # shellcheck disable=SC2086 # a list of ids
    [ -z "$ids" ] || docker "$kind" rm -f $ids > /dev/null 2>&1 || true
  done
}

# A stop (a new head supersedes this one, poll.sh) or an end: the ticket goes, the containers
# of this run's jobs go, and on the machine (host) the machines of the local pack.
cleanup() {
  rm -f "$ticket" "/var/lib/ci/queue/running/$$" "/var/lib/ci/queue/heavy/$$" "/var/lib/ci/queue/quiet.$$"
  # shellcheck disable=SC2086 # a list of folders
  [ -z "${port_locks:-}" ] || rm -rf $port_locks
  [ -z "${SRC:-}" ] || rm -rf "$SRC"
  [ -z "${metrics_pid:-}" ] || kill "$metrics_pid" 2> /dev/null || true
  ids="$(docker ps -aq --filter "label=$label" 2> /dev/null || true)"
  # shellcheck disable=SC2086 # a list of ids
  [ -z "$ids" ] || docker rm -f $ids > /dev/null 2>&1 || true
  # The two volumes of each job container (<name>, <name>-env): act removes them when it ends a
  # job itself, a stopped run or a job act could not clean up left them (152 held 94 GB of
  # ci-runner-1 on 3 December).
  [ -z "${events_pid:-}" ] || kill "$events_pid" 2> /dev/null || true
  if [ -s "${names_file:-}" ]; then
    while read -r c; do
      docker volume rm "$c" > /dev/null 2>&1 || true
      docker volume rm "$c-env" > /dev/null 2>&1 || true
    done < "$names_file"
  fi
  [ -z "${names_file:-}" ] || rm -f "$names_file"
  # Only a host run that held the machine may clear the pack's machines: a run still waiting in
  # the queue that is stopped must not touch the machines of the install that runs (it did once,
  # on pull request 9493, and cut that install short).
  if [ "$mode" = host ] && [ "${stopped:-0}" = 1 ] && [ "${admitted:-0}" = 1 ]; then pack_leftovers; fi
}
trap 'stopped=1; cleanup; exit 143' TERM INT

# running_light lists the light workflows that run on this machine (their markers).
running_light() {
  for f in /var/lib/ci/queue/running/*; do
    [ -e "$f" ] || continue
    if kill -0 "${f##*/}" 2> /dev/null; then echo "${f##*/}"; else rm -f "$f"; fi
  done
}
quiet=false
if [ "$mode" = host ] && awk -v wf="$wf" '$1 == wf && $3 == "quiet" {f = 1} END {exit !f}' "$here/host-jobs.txt"; then quiet=true; fi

room() {
  free_kb="$(awk '$1 == "MemAvailable:" {print $2}' /proc/meminfo)"
  [ "$free_kb" -gt $(( ${OWNCI_MIN_FREE_GB:-16} * 1024 * 1024 )) ] || return 1
  if [ "$mode" = host ]; then
    # /var/lib/ci/queue/host.hold, when it exists, lists the only pull requests whose install
    # may start (one number per line): for example while main cannot install, only its fix.
    if [ -f /var/lib/ci/queue/host.hold ] && ! grep -q -x -F "$PR" /var/lib/ci/queue/host.hold; then
      return 1
    fi
    # A quiet check (host-jobs.txt "quiet") stops the start of light workflows on this machine
    # from the time it is the next host workflow (/var/lib/ci/queue/quiet.<pid>, removed by
    # cleanup) and starts only when none runs; the light ones waiting here wait for it.
    if [ "$quiet" = true ]; then
      : > "/var/lib/ci/queue/quiet.$$"
      [ -z "$(running_light)" ] || return 1
    # The light workflows go first (ruling 275: the install is no gate for a merge): an install
    # starts only when no light workflow waits on this machine.
    elif [ -n "$(ls /var/lib/ci/queue/light 2> /dev/null)" ]; then
      return 1
    fi
    exec 6> /var/lib/ci/host.lock
    flock -n 6 || return 1
    return 0
  fi
  # While an install check runs (it holds host.lock), the light workflows leave it room: on
  # pull request 9493 the install's 40-minute limit ran out at a 1-minute load of 35 to 47,
  # with the kit core one release short of Ready. Then at most OWNCI_MAX_LIGHT_BESIDE_HOST (6)
  # light workflows run and the load limit is OWNCI_MAX_LOAD_BESIDE_HOST (16).
  # No new light workflow while the 1-minute load is above the machine's cores (measured 10:52:
  # ci-runner-1 at load 29 on 16 cores with 10 places).
  max_load="${OWNCI_MAX_LOAD:-$(nproc)}"
  max_light="${OWNCI_MAX_LIGHT:-10}"
  exec 4> /var/lib/ci/host.lock
  if ! flock -n 4; then
    max_load="${OWNCI_MAX_LOAD_BESIDE_HOST:-16}"
    max_light="${OWNCI_MAX_LIGHT_BESIDE_HOST:-6}"
  else
    flock -u 4
  fi
  exec 4>&-
  load="$(awk '{print int($1)}' /proc/loadavg)"
  [ "$load" -lt "$max_load" ] || return 1
  # A machine being kept free (/var/lib/ci/queue/drain, for a measured install) takes no light
  # workflow; and no new one while its running job containers (act-*) reach its cores: one
  # admitted workflow can start a whole matrix at once, before the load shows it (12:31:
  # load 50 on 16 cores).
  [ ! -e /var/lib/ci/queue/drain ] || return 1
  for q in /var/lib/ci/queue/quiet.*; do
    [ -e "$q" ] || continue
    if kill -0 "${q##*.}" 2> /dev/null; then return 1; else rm -f "$q"; fi
  done
  jobs_now="$(docker ps -q --filter name=^act- 2> /dev/null | wc -l)"
  [ "$jobs_now" -lt "${OWNCI_MAX_JOBS:-$(nproc)}" ] || return 1
  running=0
  for f in /var/lib/ci/queue/running/*; do
    [ -e "$f" ] || continue
    if kill -0 "${f##*/}" 2> /dev/null; then running=$((running + 1)); else rm -f "$f"; fi
  done
  # A heavy workflow (heavy-workflows.txt: <workflow> <others>) runs with at most <others>
  # other light workflows on the machine: it waits until no more run, and while it runs the
  # machine takes no more (test-bootstrap-api-integration.yaml runs "go test -timeout=10m" on a
  # package of about 610 s on 8 loaded cores: our own load timed it out).
  mkdir -p /var/lib/ci/queue/heavy
  cap=""
  for h in /var/lib/ci/queue/heavy/*; do
    [ -e "$h" ] || continue
    if kill -0 "${h##*/}" 2> /dev/null; then
      c="$(cat "$h")"
      if [ -z "$cap" ] || [ "$c" -lt "$cap" ]; then cap="$c"; fi
    else
      rm -f "$h"
    fi
  done
  if [ -n "$heavy_others" ]; then
    [ -z "$cap" ] || return 1
    [ "$running" -le "$heavy_others" ] || return 1
  elif [ -n "$cap" ]; then
    max_light=$((cap + 1))
  fi
  # A release (push mode, run-push.sh) runs one workflow at a time on the machine: it is not
  # counted against the light places, only against the load and the memory.
  if [ "$EVENT" = pull_request ]; then
    [ "$running" -lt "$max_light" ] || return 1
  fi
  last=/var/lib/ci/queue/light.last
  [ ! -e "$last" ] || [ $(( $(date +%s) - $(stat -c %Y "$last") )) -ge "${OWNCI_LIGHT_GAP:-10}" ] || return 1
  touch "$last"
  return 0
}
waited=0
while :; do
  for t in "$q"/*; do
    [ -e "$t" ] || continue
    p="$(printf '%s' "${t##*/}" | cut -d_ -f3)"
    kill -0 "$p" 2> /dev/null || rm -f "$t"
  done
  # The order: /var/lib/ci/queue/priority (poll.sh) first, in its order, read at every turn,
  # then the ticket's own priority.
  first="$(ls "$q" | awk -F_ -v pf=/var/lib/ci/queue/priority '
    BEGIN { n = 0; while ((getline l < pf) > 0) { gsub(/[^0-9]/, "", l); if (l != "" && !(l in at)) at[l] = ++n } }
    { pr = $2 + 0; k = (pr > 0 && (pr in at)) ? sprintf("0.0%04d", at[pr]) : $1; print k "\t" $0 }' | sort | head -n 1 | cut -f2)"
  if [ "$first" = "${ticket##*/}" ] && room; then break; fi
  [ $((waited % 300)) -ne 0 ] || echo "run-workflow: $wf waits in the queue of $mode workflows (${waited}s)"
  sleep 2
  waited=$((waited + 2))
done
rm -f "$ticket"
admitted=1
[ -z "$heavy_others" ] || [ "$mode" != light ] || echo "$heavy_others" > "/var/lib/ci/queue/heavy/$$"
: > "/var/lib/ci/queue/running/$$"
metrics_pid=""
# The install family fetches github.sha from GitHub: when the run tests the runner's own merge
# (GitHub's merge commit is of an older main, run-pr.sh), such a workflow keeps GitHub's merge
# commit, in a copy of the checkout, with its event's base.
EVENT_FILE="$run/event.json"
if [ -n "${GH_MERGE_SHA:-}" ] && awk -v wf="$wf" '$1 == wf && $3 == "install" {f = 1} END {exit !f}' "$here/host-jobs.txt"; then
  rm -rf "$run/src-$stem"
  cp -a "$run/src" "$run/src-$stem"
  SRC="$run/src-$stem"
  git -C "$SRC" checkout -q --detach "$GH_MERGE_SHA"
  EVENT_FILE="$run/event-$stem.json"
  jq --arg b "$GH_BASE_SHA" '.pull_request.base.sha = $b' "$run/event.json" > "$EVENT_FILE"
  echo "run-workflow: $wf tests GitHub's merge commit $GH_MERGE_SHA (main $GH_BASE_SHA): it fetches github.sha from GitHub"
fi
if [ "$mode" = host ]; then
  pack_leftovers
  # The registry caches (regcache.sh): the pack's machines pull through them
  # (LOCAL_PACK_REGISTRY_MIRROR). A checkout whose local-pack.sh does not read that input yet
  # gets the same one-line change (pack-mirror-shim.awk), said here, in a copy of the checkout
  # of its own: the light workflows of the run read the run's checkout, and a changed
  # local-pack.sh there failed TestBornLocalJudgesTheFileByItsContent of the acceptance job
  # (pull requests 9473 and 9482).
  if sh "$here/regcache.sh" > "$run/regcache-$stem.txt" 2>&1; then
    pack="${SRC:-$run/src}/scripts/local-pack.sh"
    if [ -f "$pack" ] && ! grep -q LOCAL_PACK_REGISTRY_MIRROR "$pack"; then
      if [ -z "${SRC:-}" ]; then
        rm -rf "$run/src-$stem"
        cp -a "$run/src" "$run/src-$stem"
        SRC="$run/src-$stem"
      fi
      pack="$SRC/scripts/local-pack.sh"
      if awk -f "$here/pack-mirror-shim.awk" "$pack" > "$pack.shim" && grep -q LOCAL_PACK_REGISTRY_MIRROR "$pack.shim" \
        && bash -n "$pack.shim"; then
        cat "$pack.shim" > "$pack"
        echo "run-workflow: scripts/local-pack.sh of this checkout does not read LOCAL_PACK_REGISTRY_MIRROR: the runner's one-line change (pack-mirror-shim.awk) is applied in the install's own copy of the checkout ($SRC)"
      else
        echo "run-workflow: the shim did not apply to scripts/local-pack.sh: the pack pulls without the caches"
      fi
      rm -f "$pack.shim"
    fi
    if grep -q LOCAL_PACK_REGISTRY_MIRROR "$pack" 2> /dev/null; then
      LOCAL_PACK_REGISTRY_MIRROR="$(cat /var/lib/ci/regcache/registries.yaml)"
      export LOCAL_PACK_REGISTRY_MIRROR
      echo "run-workflow: the pack's machines pull through the registry caches (/var/lib/ci/regcache)"
    fi
  else
    echo "run-workflow: the registry caches did not start (regcache-$stem.txt): the pack pulls without them"
  fi
  # Without the descriptors of the locks: a sampler left behind once held the install lock.
  sh "$here/host-metrics.sh" "$run/metrics-$stem" > /dev/null 2>&1 6>&- 7>&- &
  metrics_pid=$!
fi
echo "run-workflow: $wf starts after ${waited}s in the queue"


# A service container (postgres, gitea) publishes its fixed port on the machine (5432:5432):
# two such jobs at once collide ("port is already allocated", pull request 9492). A workflow
# with services runs alone among those, and its jobs one after another.
# A service container is created by act without this run's label, so a run that was stopped
# left its service behind, holding the port: the gitea service of a stopped run of pull request
# 9495 held 0.0.0.0:3000 for two hours and every later run failed in "Set up job" ("Bind for
# 0.0.0.0:3000 failed: port is already allocated", 9473, 9482, 9505). Holding the services
# lock, no other workflow with services runs on this machine: every act container that
# publishes a port of the machine is a leftover, and goes, with the act networks no container
# uses (sweep_services, before each attempt).
uses_services=false
if grep -q -E '^[[:space:]]+services:' "$file"; then
  uses_services=true
  exec 5> /var/lib/ci/services.lock
  flock 5
  OWNCI_CONCURRENT_JOBS=1
fi
sweep_services() {
  [ "$uses_services" = true ] || return 0
  docker ps -a --format '{{.ID}} {{.Names}} {{.Ports}}' | awk '$2 ~ /^act-/ && /0\.0\.0\.0:|\[::\]:/ {print $1, $2}' |
    while read -r id name; do
      docker rm -f "$id" > /dev/null 2>&1 && echo "run-workflow: removed the leftover service container $name"
    done
  for n in $(docker network ls --filter name=act- -q 2> /dev/null); do docker network rm "$n" > /dev/null 2>&1 || true; done
}

# take_lock <name> <what>: waits for the lock /var/lib/ci/locks/<name>.d of this machine (a
# directory with the pid of its holder; a holder that is gone frees it) and adds it to the
# locks cleanup frees. Locks are taken in a fixed order (ports by number, then names), so two
# runs never wait for each other's.
port_locks=""
take_lock() {
  d="/var/lib/ci/locks/$1.d"
  said=0
  while ! mkdir "$d" 2> /dev/null; do
    o="$(cat "$d/pid" 2> /dev/null)"
    if [ -n "$o" ] && ! kill -0 "$o" 2> /dev/null; then rm -rf "$d"; continue; fi
    [ "$said" = 1 ] || echo "run-workflow: $wf waits for $2 on this machine"
    said=1
    sleep 3
  done
  echo "$$" > "$d/pid"
  port_locks="$port_locks $d"
}

# sweep_leftovers: before each attempt, the containers no running job can own go: neither an
# act job container nor a registry cache (ownci-regcache-*), and created before the oldest job
# that runs on this machine (an ownci watch) started; and a container of a fixed name of this
# workflow (cnames), whose lock this run holds.
sweep_leftovers() {
  oldest="$(ps -eo etimes=,args= | awk '$2 ~ /(^|\/)ownci$/ && $3 == "watch" {print $1}' | sort -n | tail -n 1)"
  cutoff=$(($(date +%s) - ${oldest:-0} - 60))
  docker ps -a --format '{{.ID}} {{.Names}} {{.CreatedAt}}' | awk '$2 !~ /^act-/ && $2 !~ /^ownci-regcache-/' |
    while read -r id name created; do
      c="$(date -d "$(printf '%s' "$created" | awk '{print $1, $2, $3}')" +%s 2> /dev/null)" || continue
      [ "$c" -lt "$cutoff" ] || continue
      docker rm -f "$id" > /dev/null 2>&1 && echo "run-workflow: removed the leftover container $name (created $created, before every job that runs here)"
    done
  for c in $cnames; do
    docker rm -f "$c" > /dev/null 2>&1 && echo "run-workflow: removed the leftover container $c (a fixed name of $wf)"
  done
  return 0
}

# A workflow that binds a fixed port of the machine (job containers share the host's network,
# as GitHub's runner does) runs alone among the workflows that bind that port, and its jobs one
# after another: with unique names, two runs of playwright-e2e.yml (vite on localhost:5173)
# answered each other's pages (ERR_CONNECTION_REFUSED, pull request 9474). The ports are the
# literal localhost:/127.0.0.1: ports of the workflow file, and 5173 for Playwright.
ports="$(grep -o -E '(localhost|127\.0\.0\.1):[0-9]{2,5}' "$file" | sed 's/.*://' | sort -u)"
if grep -q -i -E 'playwright|vite' "$file"; then ports="$(printf '%s\n5173\n' "$ports" | sed '/^$/d' | sort -u)"; fi
# A workflow that binds ports but needs nothing of the machine (no Docker, kind or service
# containers) gets a network of its own per job: its jobs run in parallel, each on its own
# localhost (act runs a matrix up to its own max-parallel whatever --concurrent-jobs says:
# four specs of playwright-e2e.yml on one port 5173 at once refused each other's connections,
# 9506). act's artifact and cache servers then listen on the bridge's address.
ACT_NETWORK=host
SERVE_ADDR=127.0.0.1
if [ -n "$ports" ] && ! grep -q -E '(^|[^a-z])(docker|kind|podman)([^a-z]|$)|^[[:space:]]+services:' "$file"; then
  ACT_NETWORK=bridge
  SERVE_ADDR="$(docker network inspect bridge --format '{{(index .IPAM.Config 0).Gateway}}' 2> /dev/null)"
  [ -n "$SERVE_ADDR" ] || SERVE_ADDR=172.17.0.1
  echo "run-workflow: $wf binds the ports $(echo $ports): each job runs on a network of its own"
  ports=""
fi
if [ -n "$ports" ]; then
  OWNCI_CONCURRENT_JOBS=1
  yq -i '(.jobs[] | select(has("strategy")) | .strategy."max-parallel") = 1' "$file"
  # One lock per port (a directory, taken in the order of the port numbers, so two runs never
  # wait for each other's): one lock for all workflows of several ports made 9507's
  # foundation-gate.yaml wait 38 minutes behind an unrelated workflow.
  for p in $(printf '%s\n' $ports | sort -n); do take_lock "port-$p" "the port $p"; done
fi

# A workflow that starts a container under a fixed name (docker run --name lock-k3s in
# intent-lock-apiserver.yaml) runs alone among the workflows that use that name on this
# machine, and a container of that name found before an attempt is a leftover: a stopped run
# left lock-k3s on ci-runner-1 for 7 hours and every later run failed "container name already
# in use" (9517, 3 December).
cnames="$(grep -E 'docker( container)? (run|create)[^#]*--name[ =]' "$file" |
  sed -n -E 's/.*--name[ =]"?([A-Za-z0-9][A-Za-z0-9_.-]*).*/\1/p' | sort -u)"
for c in $cnames; do take_lock "name-$c" "the container name $c"; done

uses_kind=false
if grep -q -E 'kind create cluster|helm/kind-action|kind-action@' "$file"; then uses_kind=true; fi
if [ "$uses_kind" = true ]; then
  exec 8> /var/lib/ci/kind.lock
  flock 8
  before="$(kind get clusters 2> /dev/null || true)"
fi
rc=0
attempt=1
# The names of this run's job containers, as docker creates them: cleanup removes their volumes.
names_file="$run/containers-$stem.$$"
docker events --filter type=container --filter event=create --filter "label=$label" --format '{{.Actor.Attributes.name}}' > "$names_file" 2> /dev/null &
events_pid=$!
sweep_services
sweep_leftovers
play || rc=$?
# A job that failed in a step of the runner's making (checkout, setup-*, Post ..., an image
# pull, a download) wrote no failure: the workflow runs once more, and only that run's
# failures are written ("failed twice in <step>").
if [ "$rc" -eq 75 ]; then
  echo "run-workflow: a job of $wf failed in a setup step: the workflow runs once more"
  attempt=2
  rc=0
  if [ "$uses_kind" = true ]; then
    for c in $(kind get clusters 2> /dev/null || true); do
      printf '%s\n' "$before" | grep -q -x -F -- "$c" || kind delete cluster --name "$c" > /dev/null 2>&1 || true
    done
  fi
  sweep_services
  sweep_leftovers
  play || rc=$?
fi
[ -z "$metrics_pid" ] || kill "$metrics_pid" 2> /dev/null || true
[ -z "${SRC:-}" ] || rm -rf "$SRC"
# shellcheck disable=SC2086 # a list of folders
[ -z "${port_locks:-}" ] || rm -rf $port_locks
if [ "$uses_kind" = true ]; then
  for c in $(kind get clusters 2> /dev/null || true); do
    if ! printf '%s\n' "$before" | grep -q -x -F -- "$c"; then
      echo "run-workflow: deleting the kind cluster $c that $wf left"
      kind delete cluster --name "$c" > /dev/null 2>&1 || echo "run-workflow: could not delete the kind cluster $c"
    fi
  done
fi
cleanup
# No secret value may stay in what the run keeps.
if [ -n "$leak_pairs" ]; then
  # shellcheck disable=SC2086 # a list of NAME=file words
  sh "$here/leak-check.sh" "$run" "$wf" $leak_pairs || rc=1
fi
# A job that ended while the disk was full wrote error "runner disk full" (ownci watch exits 76),
# not the story's failure: the space is freed and the workflow goes back into the queue, at most
# three times.
if [ "$rc" -eq 76 ] && [ "${OWNCI_DISK_REQUEUE:-0}" -lt 3 ]; then
  echo "run-workflow: the disk of $(hostname) was full when a job of $wf ended: freeing space, then $wf queues again"
  sh "$here/free-disk.sh" || true
  OWNCI_DISK_REQUEUE=$((${OWNCI_DISK_REQUEUE:-0} + 1))
  export OWNCI_DISK_REQUEUE
  exec sh "$0" "$run" "$wf" "$mode" "$port"
fi
exit "$rc"
