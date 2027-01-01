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
PR=""
. "$run/head.env"
# The number names the folders of the run and of its pull request: without a plain one, two pull requests
# would share them, or a run would pass for one of main (0).
case "$PR" in
  "" | *[!0-9]* | 0?*)
    echo "run-workflow: '$PR' is no number of a pull request: $wf does not run"
    exit 2
    ;;
esac
# A misspelt "own" must not mean the machine's service in silence.
case "${OWNCI_JOB_DOCKER:-}" in
  "" | own) ;;
  *)
    echo "run-workflow: OWNCI_JOB_DOCKER='$OWNCI_JOB_DOCKER' is neither own nor empty (/etc/ownci/machine.env): $wf does not run"
    exit 2
    ;;
esac
. "$here/job-folder.sh"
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
# github.workflow is read only in concurrency groups, which act does not apply. The name ends
# in the time and the attempt (1, and 2 when the workflow runs once more): the second attempt
# under the first one's name met the first one's job container whose removal had timed out,
# "removal of container ... is already in progress" and "volume is in use", and failed in Set up
# job (pull request 10954). The time parts two plays of one process id: the disk-full requeue
# below runs this script again by exec, same process and run folder; a reused id is another
# run's. act has no option that names its containers.
WF_NAME="$(yq -r '.name // ""' "$file")" || {
  echo "run-workflow: the name of $wf could not be read (yq, exit $?): the workflow does not run"
  exit 1
}
[ -n "$WF_NAME" ] || WF_NAME=".github/workflows/$wf"
mkdir -p "$run/variants"
cp "$file" "$run/variants/$wf"
N="$WF_NAME #$PR $(printf '%.7s' "$HEAD_SHA") $$ $(date +%s) 1" yq -i '.name = strenv(N)' "$run/variants/$wf"
{
  if [ -n "$maps" ]; then
    printf '%s\n' "$maps" | while read -r from to; do
      # Only the jobs that have steps: an update through .jobs[].steps[]? gave a job that calls
      # a reusable workflow (uses: at the job level) `steps: []`, and act refuses a job with both
      # before anything runs: blueprint-release.yaml, "Line: 1812 ... Unknown Property uses" (21
      # December). act runs the calling job itself; it reads the called workflow from the checkout.
      F="$from" T="$to" yq -i '(.jobs[] | select(has("steps")) | .steps[] | select(.uses == strenv(F)) | .uses) = strenv(T)' "$run/variants/$wf"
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

# A run of a pull request's workflow keeps apart from every other one: it has folders of its own
# (job-folder.sh), and on a machine with OWNCI_JOB_DOCKER=own a job in a job container does not get the
# machine's container service.
apart=false
[ "$EVENT" != pull_request ] || [ "$PR" = 0 ] || apart=true
service=machine
if [ "$apart" = true ] && [ "$onhost" != true ] && [ "${OWNCI_JOB_DOCKER:-}" = own ]; then
  service="$(job_docker_kind "$wf" "$file")"
fi
# The machine that signs the releases runs no pull request's job on itself or with its container service:
# either reaches every file of the machine. The common line of all machines asks another one (light-run.sh).
if [ "$apart" = true ] && [ "$service" = machine ] && [ "${OWNCI_JOB_DOCKER:-}" = own ] && [ -e /etc/ownci/release-cosign.key ]; then
  if [ -n "${OWNCI_TURN:-}" ] && [ "${OWNCI_DISK_REQUEUE:-0}" -eq 0 ]; then
    echo "run-workflow: $(hostname) signs the releases, and $wf needs the machine itself: another machine is asked"
    exit 78
  fi
  echo "run-workflow: $wf runs on $(hostname), which signs the releases: no other machine took it"
fi

# The secrets of this workflow (job-secrets.txt; push-secrets.txt in push mode): act reads each one named by -s NAME from its
# own environment, so a value never passes through a dotenv file (a regex would be mangled)
# and never sits on a command line. A job gets no GITHUB_TOKEN unless its workflow has a line
# for it (OWNCI_DEFAULT_JOB_TOKEN can name a file to change that); "-" is no token. ownci
# secrets reads the list: a line marked unless-dry-run is left out of a dispatch with dry_run
# true, one marked unless-part-two of a dispatch with part two, one marked unless-whole of one with
# no part, and a secret whose file is missing
# refuses the run ("is missing", exit 2). A job may shred its file from here on: act has the value.
# A line that ends with the word address hands over the address in the gate's mailbox file alone.
# First of all, whatever workflow this is: the logins and the mailbox file of a flight that nobody
# judged for 72 hours are shredded (ownci/flight.go). A run that goes on has read its files already.
ownci flight expire || echo "run-workflow: old logins of a flight could not be shredded, see above"
# A pull request's jobs run its own code and can read this machine's files: before they are handed
# anything the machine proves that the registry login they reach only reads (ownci logins). The machine
# that holds the login that publishes runs none of them (77, 78: placed on another one); main's own code
# (PR 0, run-main.sh) runs there.
if [ "$EVENT" = pull_request ] && [ "$PR" != 0 ] && ! ownci logins; then
  echo "run-workflow: $wf does not run on $(hostname): its registry logins are not those of a round (ownci logins, above)"
  if [ "$mode" = host ] && [ -e "${OWNCI_PUSH_LOGIN:-/etc/ownci/ghcr-push.token}" ]; then exit 77; fi
  if [ -n "${OWNCI_TURN:-}" ] && [ "${OWNCI_DISK_REQUEUE:-0}" -eq 0 ]; then exit 78; fi
  exit 2
fi # the logins of a round
secret_flags=""
leak_pairs=""
token_src="${OWNCI_DEFAULT_JOB_TOKEN:--}"
plan="$(ownci secrets -file "$here/$( [ "$EVENT" = pull_request ] && echo job-secrets.txt || echo push-secrets.txt )" -workflow "$wf" -event "$run/event.json")" || {
  # Sent here by the common line of all machines (light-run.sh): the file may lie on another one.
  if [ -n "${OWNCI_TURN:-}" ] && [ "${OWNCI_DISK_REQUEUE:-0}" -eq 0 ]; then
    echo "run-workflow: $(hostname) does not have every secret file of $wf: another machine is asked"
    exit 78
  fi
  exit 2
}
while read -r name src how; do
  [ -n "$name" ] || continue
  if [ "$how" = address ]; then
    address="$(ownci secrets -address-of "$src")" || exit 2
    eval "$name=\$address; export $name"
    secret_flags="$secret_flags -s $name"
    leak_pairs="$leak_pairs $name=$src"
    continue
  fi
  if [ "$name" = GITHUB_TOKEN ]; then
    token_src="$src"
    continue
  fi
  eval "$name=\$(cat \"\$src\"); export $name"
  secret_flags="$secret_flags -s $name"
  leak_pairs="$leak_pairs $name=$src"
done <<EOF
$plan
EOF
if [ "$token_src" != - ]; then
  GITHUB_TOKEN="$(cat "$token_src")"
  export GITHUB_TOKEN
  secret_flags="$secret_flags -s GITHUB_TOKEN"
  leak_pairs="$leak_pairs GITHUB_TOKEN=$token_src"
fi

# The variables of this workflow (vars.NAME) on a push or dispatch run: push-vars.txt names them
# per workflow, the machine's variables file holds the values (ownci vars). A pull request gets
# none: ownci vars prints nothing for its event. A workflow that names one refuses to start when
# the file or the value is missing (exit 2). act gets each as one --var NAME=value argument.
vars_plan="$(ownci vars -list "$here/push-vars.txt" -file "${OWNCI_VARS_FILE:-/etc/ownci/vars}" -workflow "$wf" -event-name "$EVENT")" || exit 2

# How long the whole run may take before timeout(1) ends it: the machine's limit
# (OWNCI_WORKFLOW_TIMEOUT, 4h), or on a push or dispatch run the timeout=<n><s|m|h|d> that
# push-run.txt states on this workflow's line (ownci timeout), for this workflow only.
wf_timeout="$(ownci timeout -list "$here/push-run.txt" -workflow "$wf" -event-name "$EVENT" -default "${OWNCI_WORKFLOW_TIMEOUT:-4h}")" || exit 2

# The time each job may run (ownci watch ends the run past it, with error "timed out on the
# runner"): its timeout-minutes, or 90 minutes when it sets none or an expression.
yq -r '.jobs | to_entries[] | .key + " " + ((.value."timeout-minutes" // "") | tostring)' "$file" > "$run/timeouts-$stem.txt" 2> /dev/null || : > "$run/timeouts-$stem.txt"

# The jobs of the local reusable workflows this one calls: act prints a called job's lines under
# its own id, and ownci watch gives them to the calling job by the names (ownci/called.go). A
# called job has 90 minutes when it sets no timeout-minutes; one that sets an expression (of the
# caller's inputs) has the run's limit only. The tab comes from the shell: yq 4.44.3 writes "\t"
# as a backslash and a t.
callers="$(yq -r '.jobs | to_entries[] | select((.value.uses // "") | test("^\./")) | .key + " " + .value.uses' "$file")" || exit 1
printf '%s\n' "$callers" | while read -r id uses; do
  [ -n "$id" ] || continue
  # shellcheck disable=SC2016 # $n is yq's
  ID="$id" BASE="${uses##*/}" TAB="$(printf '\t')" yq -r '(.name // strenv(BASE)) as $n | .jobs | to_entries[] | [strenv(ID), $n, .key, .value."timeout-minutes" // 90] | join(strenv(TAB))' "${SRC:-$run/src}/$uses" || exit 1
done > "$run/called-$stem.txt" || {
  echo "run-workflow: the jobs of a workflow that $wf calls could not be read: $wf does not run"
  exit 1
}

# act's artifact server gets its port from ownci watch (--artifact-server-port 0): the kernel
# assigns it and ownci holds it until act ends (ownci/port.go). A port the scripts picked and
# checked (34600 and up, in the kernel's ephemeral range) was taken between the check and act's
# bind: "bind: address already in use" (34901 on 3 December, 36902 on 19 December, 39328 on 20
# December). The <port> argument is no longer used for it.
play() {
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
  # act shares one tool folder among all jobs of the machine, those of a release too: its volume
  # act-toolcache on /opt/hostedtoolcache. No job in a container sees it: a folder in memory lies over it, and
  # the setup actions keep their tools in a volume of the job's own container, which goes with it.
  if [ "$onhost" != true ]; then
    copts="$copts --tmpfs /opt/hostedtoolcache:exec,size=2g -v /opt/ownci/tools"
    set -- "$@" --env RUNNER_TOOL_CACHE=/opt/ownci/tools --env AGENT_TOOLSDIRECTORY=/opt/ownci/tools
  fi
  # The actions act fetches. For a job in a container act alone writes them, by the action's name and
  # commit; for a job on the machine its workspace and its tool folder lie there too.
  actions=/var/lib/ci/actions
  if [ -n "$JOB" ]; then
    actions=/var/lib/ci/actions-pr
    copts="$copts --label ownci.job=$job_id"
    if [ "$onhost" = true ]; then
      actions="$JOB/actions"
      set -- "$@" --env "HOME=$JOB/home" --env "TMPDIR=$JOB/tmp"
    fi
  fi
  case "$service" in
    none) set -- "$@" --container-daemon-socket - ;;
    own)
      set -- "$@" --container-daemon-socket "unix://$JOB/docker/run/docker.sock"
      # Not act's --network: act cuts container:<name> down to "container" there.
      copts="$copts --network container:$job_docker"
      ;;
  esac
  if [ "$EVENT" != pull_request ]; then
    # gh workflow run is recorded here for the runner (image/gh-dispatch.sh).
    if [ "$onhost" = true ]; then
      # On the machine the same shim records into the run's folder: a link named gh to it, in a
      # folder first on the steps' PATH (act's --env wins over the machine's own environment), so
      # a gh of the machine is never reached.
      mkdir -p "$run/gh-shim"
      ln -sf "$here/image/gh-dispatch.sh" "$run/gh-shim/gh"
      set -- "$@" --env "OWNCI_DISPATCH_DIR=$run/dispatch" --env "PATH=$run/gh-shim:$PATH"
    else
      set -- "$@" --env OWNCI_DISPATCH_DIR=/ownci-dispatch
      copts="$copts -v $run/dispatch:/ownci-dispatch"
    fi
  fi
  # The machine's stored OpenTofu, read only, for a light job of a push or a dispatch: the
  # workflows of a release take it from there (stored-tofu.sh, which checks it). A job on the
  # machine sees it as it is. Without the file docker would make a folder of that name.
  if [ "$EVENT" != pull_request ] && [ "$onhost" != true ] && [ -f /usr/local/bin/tofu ]; then
    copts="$copts -v /usr/local/bin/tofu:/usr/local/bin/tofu:ro"
  fi
  # Go's caches of this machine (go-cache.sh), for a pull request's workflow alone. In a job container
  # they lie at one path whatever the generation: Go's keys hold the path of a module's folder. No step
  # takes a cached test result: -count=1 stands for every go test that names no -count itself, and the
  # other go commands ignore it.
  if [ -n "$GO_CACHE" ]; then
    gc=/var/lib/ci/gocache
    if [ "$onhost" = true ]; then
      gc="$GO_CACHE"
    else
      copts="$copts -v $GO_CACHE/build:$gc/build -v $GO_CACHE/mod:$gc/mod"
    fi
    set -- "$@" --env "GOCACHE=$gc/build" --env "GOMODCACHE=$gc/mod" --env GOFLAGS=-count=1
  fi
  # A bound on what one job takes (OWNCI_JOB_CPUS). Go before 1.25 and vitest count the machine's cores
  # whatever the container may use, so each is told the number.
  if [ -n "$job_cpus" ]; then
    copts="$copts --cpus $job_cpus"
    set -- "$@" --env "GOMAXPROCS=$job_cpus" --env "VITEST_MAX_WORKERS=$job_cpus"
  fi
  if [ -n "${LOCAL_PACK_REGISTRY_MIRROR:-}" ]; then
    set -- "$@" --env "LOCAL_PACK_REGISTRY_MIRROR=$LOCAL_PACK_REGISTRY_MIRROR"
  fi
  while IFS= read -r v; do
    [ -z "$v" ] || set -- "$@" --var "$v"
  done <<EOF
$vars_plan
EOF
  mkdir -p "$run/artifacts/$stem"
  cd "$run"
  # The files act reads from its working folder (.env, .secrets, .vars, .input, .actrc) are
  # named explicitly, so that a pull request cannot hand act its own (the variables a push run
  # receives come as --var from ownci vars above, never from a file). --verbose: act logs its
  # decision to skip a job (its if is false) only at debug level; ownci watch keeps that line,
  # the one evidence of a skip, and drops the rest of the debug log.
  # shellcheck disable=SC2086 # $platforms and $secret_flags are lists of flags
  timeout --kill-after=60 "$wf_timeout" \
    ownci watch -select "$run/selection.tsv" -results "$run/results.tsv" -workflow "$wf" -logdir "$work" -sha "$HEAD_SHA" -repo "$REPO" -dry="${OWNCI_DRY:-false}" \
    -timeouts "$run/timeouts-$stem.txt" -called "$run/called-$stem.txt" -attempt "${attempt:-1}" -try "$((${OWNCI_DISK_REQUEUE:-0} * 2 + ${attempt:-1}))" \
    ${JOB:+-folder "$JOB" -folder-gb "$job_gb"} -- \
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
    --artifact-server-port 0 \
    --cache-server-addr "${SERVE_ADDR:-127.0.0.1}" \
    --network "${ACT_NETWORK:-host}" \
    --cache-server-path "${JOB:-/var/lib/ci}/cache" \
    --action-cache-path "$actions" \
    --use-new-action-cache \
    --container-options "$copts"
}

# The queue of the machine (/var/lib/ci/queue/<mode>, queue.sh): a workflow starts when its ticket is the
# first one and the machine has room. A ticket's name sorts by OWNCI_PRIORITY (poll.sh gives
# branches fix/ 0, others 1, then the pull request's creation time), then the pull request.
# Light: the 1-minute load under OWNCI_MAX_LOAD (twice the machine's cores), more than OWNCI_MIN_FREE_GB (16) GB of
# memory available, at most OWNCI_MAX_LIGHT (half the cores, at least 2) light workflows running, and OWNCI_LIGHT_GAP (10) seconds since
# the last start, so that the load of one start shows before the next. Host (the install
# check): one at a time, /var/lib/ci/host.lock, and the same memory floor. A host workflow that
# waits here while another machine can start it now ends with 77 before anything of it has run, and
# host-run.sh places it again: 77 means that and nothing else. A light workflow that the common line
# sent here (light-run.sh) ends with 77 in the same way when it is not admitted in time.
mkdir -p /var/lib/ci/locks
QD=/var/lib/ci/queue
HOST_LOCK=/var/lib/ci/host.lock
q="$QD/$mode"
mkdir -p "$q" "$QD/running" "$QD/heavy"
ticket="$q/${OWNCI_PRIORITY:-1.9999999999}_$(printf '%07d' "$PR")_$$_$stem"
: > "$ticket"
# It has arrived: from now on this machine's own answer counts it (pick-light.sh -probe).
if [ -n "${OWNCI_TURN:-}" ]; then mkdir -p "$QD/turns" && : > "$QD/turns/$OWNCI_TURN"; fi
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

# remove_containers: this run's job containers go, and the two volumes of each (<name>,
# <name>-env): act removes them when it ends a job itself, a stopped run or a job act could not
# clean up left them (152 held 94 GB of ci-runner-1 on 3 December). Also before a second attempt:
# act names a called job's container without the run's unique name (<caller>/<called
# workflow>/<job>), so one the first attempt left would be in the way of the second.
remove_containers() {
  ids="$(docker ps -aq --filter "label=$label" 2> /dev/null || true)"
  # shellcheck disable=SC2086 # a list of ids
  [ -z "$ids" ] || docker rm -f -v $ids > /dev/null 2>&1 || true
  if [ -s "${names_file:-}" ]; then
    while read -r c; do
      docker volume rm "$c" > /dev/null 2>&1 || true
      docker volume rm "$c-env" > /dev/null 2>&1 || true
    done < "$names_file"
  fi
}

. "$here/go-cache.sh"
# A stop (a new head supersedes this one, poll.sh) or an end: the ticket goes, the containers
# of this run's jobs go, and on the machine (host) the machines of the local pack.
cleanup() {
  rm -f "$ticket" "$QD/running/$$" "$QD/heavy/$$" ${lock_ticket:+"$lock_ticket"}
  # shellcheck disable=SC2086 # a list of folders
  [ -z "${port_locks:-}" ] || rm -rf $port_locks
  [ -z "${SRC:-}" ] || rm -rf "$SRC"
  [ -z "${metrics_pid:-}" ] || kill "$metrics_pid" 2> /dev/null || true
  remove_containers
  [ -z "${events_pid:-}" ] || kill "$events_pid" 2> /dev/null || true
  [ -z "${names_file:-}" ] || rm -f "$names_file"
  go_cache_leave
  job_folder_leave
  # Only a host run that held the machine may clear the pack's machines: a run still waiting in
  # the queue that is stopped must not touch the machines of the install that runs (it did once,
  # on pull request 9493, and cut that install short).
  if [ "$mode" = host ] && [ "${stopped:-0}" = 1 ] && [ "${admitted:-0}" = 1 ]; then pack_leftovers; fi
}
trap 'stopped=1; cleanup; exit 143' TERM INT

. "$here/queue.sh"
wait_turn
if [ -n "$moved" ]; then
  if [ "$mode" = host ]; then
    echo "run-workflow: $wf gives up its place in the queue of $(hostname) after ${waited}s: $moved can start it now"
  else
    echo "run-workflow: $wf gives up its place in the queue of $(hostname) after ${waited}s without room: it goes back to $moved"
  fi
  cleanup
  exit 77
fi
admitted=1
metrics_pid=""
# conformance-local fetches github.sha from GitHub: when the run tests the runner's own merge
# (GitHub's merge commit is of an older main, run-pr.sh), it keeps GitHub's merge commit, in a copy
# of the checkout, with its event's base. No other install check does: they test the head joined
# with the present main, like every other workflow.
EVENT_FILE="$run/event.json"
if [ -n "${GH_MERGE_SHA:-}" ] && [ "$wf" = conformance-local.yaml ]; then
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

# elsewhere <what>: another workflow holds a lock of this machine that this one needs. One that the common
# line sent here does not hold a place while it waits for it: nothing of it has run, and it goes to another
# machine (78, light-run.sh). Any other waits here, without a place (wait_lock, queue.sh). The line
# "back" takes the admission out of the wait times (wait-times.sh).
elsewhere() {
  [ -n "${OWNCI_TURN:-}" ] && [ "${OWNCI_DISK_REQUEUE:-0}" -eq 0 ] || return 0
  echo "run-workflow: $wf gives its place up on $(hostname): another workflow holds $1"
  echo "$(date +%s%3N) $mode $wf $PR back" >> "$QD/admitted.log"
  cleanup
  exit 78
}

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
  wait_lock services "the service containers" flock -n 5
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

# take_lock <name> <what>: waits for the lock /var/lib/ci/locks/<name>.d of this machine
# (lock_folder and wait_lock, queue.sh) and adds it to the locks cleanup frees. Locks
# are taken in a fixed order (ports by number, then names), so two runs never wait for each other's.
port_locks=""
take_lock() {
  d="/var/lib/ci/locks/$1.d"
  wait_lock "$1" "$2" lock_folder "$d"
  port_locks="$port_locks $d"
}

# sweep_leftovers: before each attempt, the containers no running job can own go: neither an
# act job container, a registry cache (ownci-regcache-*) nor the container service of a run
# (ownci-docker-*, which goes with the run's folder), and created before the oldest job
# that runs on this machine (an ownci watch) started; and a container of a fixed name of this
# workflow (cnames), whose lock this run holds.
sweep_leftovers() {
  oldest="$(ps -eo etimes=,args= | awk '$2 ~ /(^|\/)ownci$/ && $3 == "watch" {print $1}' | sort -n | tail -n 1)"
  cutoff=$(($(date +%s) - ${oldest:-0} - 60))
  docker ps -a --format '{{.ID}} {{.Names}} {{.CreatedAt}}' | awk '$2 !~ /^act-/ && $2 !~ /^ownci-(regcache|docker)-/' |
    while read -r id name created; do
      c="$(date -d "$(printf '%s' "$created" | awk '{print $1, $2, $3}')" +%s 2> /dev/null)" || continue
      [ "$c" -lt "$cutoff" ] || continue
      docker rm -f "$id" > /dev/null 2>&1 && echo "run-workflow: removed the leftover container $name (created $created, before every job that runs here)"
    done
  for c in $cnames; do
    # A name of the run (lock-k3s-$GITHUB_RUN_ID) gives the prefix lock-k3s-: its leftovers end in digits.
    re="$(printf '%s' "$c" | sed 's/[.]/[.]/g')"
    case "$c" in *-) re="${re}[0-9]+" ;; esac
    docker ps -a --format '{{.Names}}' | awk -v re="^$re\$" '$0 ~ re' | while read -r n; do
      docker rm -f "$n" > /dev/null 2>&1 && echo "run-workflow: removed the leftover container $n (a name of $wf)"
    done
  done
  return 0
}

# A workflow that binds a fixed port of the machine (job containers share the host's network,
# as GitHub's runner does) runs alone among the workflows that bind that port, and its jobs one
# after another: with unique names, two runs of playwright-e2e.yml (vite on localhost:5173)
# answered each other's pages (ERR_CONNECTION_REFUSED, pull request 9474). The ports are the
# literal localhost:/127.0.0.1: ports of the workflow file, and 5173 where a line that is no comment
# runs "playwright test" (the console's playwright.config.ts asks localhost:5173 when nothing else is
# named) or starts a dev or preview server. A workflow that only builds the front end, runs its
# unit tests or installs a browser opens no such port: the lock once went to every file with the word
# playwright or vite ("invite" too), and one that ran for half an hour held the others up.
ports="$(grep -o -E '(localhost|127\.0\.0\.1):[0-9]{2,5}' "$file" | sed 's/.*://' | sort -u)"
if grep -v -E '^[[:space:]]*#' "$file" | grep -q -E 'playwright test|npm (run )?(dev|preview|start)|vite (dev|preview|serve)'; then ports="$(printf '%s\n5173\n' "$ports" | sed '/^$/d' | sort -u)"; fi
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
# in use" (9517, 3 December). Since the workflows name their containers per run
# (--name "lock-k3s-${GITHUB_RUN_ID}"), the name here is the prefix lock-k3s-.
cnames="$(grep -E 'docker( container)? (run|create)[^#]*--name[ =]' "$file" |
  sed -n -E 's/.*--name[ =]"?([A-Za-z0-9][A-Za-z0-9_.-]*).*/\1/p' | sort -u)"
for c in $cnames; do take_lock "name-$c" "the container name $c"; done

uses_kind=false
if grep -q -E 'kind create cluster|helm/kind-action|kind-action@' "$file"; then uses_kind=true; fi
if [ "$uses_kind" = true ]; then
  exec 8> /var/lib/ci/kind.lock
  wait_lock kind "kind" flock -n 8
  before="$(kind get clusters 2> /dev/null || true)"
fi
# Go's caches: a pull request's workflow alone. What a push or a dispatch builds may be signed and
# released, and a run on main (run-main.sh, pull request 0) stands for a release: they read nothing a
# pull request's job wrote.
# The bound on the processors of a job container (OWNCI_JOB_CPUS of this machine; unset or 0: none) is for the
# same workflows. A job on the machine itself has no container to bound.
GO_CACHE=""
job_cpus=""
if [ "$EVENT" = pull_request ] && [ "$PR" != 0 ]; then
  # The folders of runs that were killed, or that a restart of the machine ended, go now.
  ownci jobs -dir "$jobs_dir" || true
  if ! job_room; then
    if [ -n "${OWNCI_TURN:-}" ] && [ "${OWNCI_DISK_REQUEUE:-0}" -eq 0 ]; then
      echo "run-workflow: $wf gives its place up on $(hostname): $free GB free, and a run needs ${OWNCI_MIN_DISK_GB:-40}"
      echo "$(date +%s%3N) $mode $wf $PR back" >> "$QD/admitted.log"
      cleanup
      exit 78
    fi
    echo "run-workflow: $wf starts with $free GB free on $(hostname), under ${OWNCI_MIN_DISK_GB:-40}: no other machine took it"
  fi
  job_folder_take || {
    echo "run-workflow: $wf does not run: no folder of its own could be made under $jobs_dir"
    cleanup
    exit 1
  }
  [ "$onhost" != true ] || job_home
  job_gb="${OWNCI_JOB_DISK_GB:-60}"
  case "$job_gb" in
    *[!0-9]* | 0*)
      echo "run-workflow: OWNCI_JOB_DISK_GB=$job_gb is no whole number: the bound is 60"
      job_gb=60
      ;;
  esac
  go_cache_take
  [ -n "$GO_CACHE" ] || GO_CACHE="$JOB/go"
  [ "$onhost" = true ] || job_cpus="${OWNCI_JOB_CPUS:-0}"
fi
[ -z "$GO_CACHE" ] || echo "run-workflow: $wf uses Go's caches of $(hostname) ($GO_CACHE)"
case "$job_cpus" in
  "" | 0) job_cpus="" ;;
  *[!0-9]* | 0*) echo "run-workflow: no bound on the jobs of $wf: OWNCI_JOB_CPUS=$job_cpus is no whole number"; job_cpus="" ;;
  *)
    # docker refuses a container more processors than the machine has.
    if [ "$job_cpus" -gt "$(nproc)" ]; then
      echo "run-workflow: no bound on the jobs of $wf: OWNCI_JOB_CPUS=$job_cpus, and $(hostname) has $(nproc) cores"
      job_cpus=""
    else
      echo "run-workflow: each job container of $wf gets at most $job_cpus processors (OWNCI_JOB_CPUS)"
    fi
    ;;
esac
rc=0
attempt=1
# The names of this run's job containers, as docker creates them: cleanup removes their volumes.
names_file="$run/containers-$stem.$$"
# Without the descriptors of the run's folders: left behind by a killed run, it would hold them.
docker events --filter type=container --filter event=create --filter "label=$label" --format '{{.Actor.Attributes.name}}' > "$names_file" 2> /dev/null 3>&- 9>&- &
events_pid=$!
# own_service: the container service of the run's own, before each attempt.
own_service() {
  job_docker_start || {
    echo "run-workflow: $wf does not run: its own container service did not start"
    docker logs --tail 20 "$job_docker" 2>&1 || true
    cleanup
    exit 1
  }
}
[ "${service:-machine}" != own ] || own_service
sweep_services
sweep_leftovers
# The standing installation's workflow changes a running installation: it is never played a second
# time by itself, whatever ended it (ownci standing keeps the record, a person resumes). Its first
# run counts as the last, so that a job that failed in its set-up is written as failed.
once=false
if [ "$EVENT" != pull_request ] && [ "$wf" = foundation-gate-standing.yaml ]; then
  once=true
  attempt=2
fi
play || rc=$?
if [ "$once" = true ]; then
  case "$rc" in 75 | 76)
    echo "run-workflow: STOP: $wf ended early (exit $rc: 75 a set-up step failed, 76 the disk was full). It is not started again by itself: look at the installation first"
    rc=1
    ;;
  esac
fi
# A job that failed in a step of the runner's making (checkout, setup-*, Post ..., an image
# pull, a download) wrote no failure: the workflow runs once more, and only that run's
# failures are written ("failed twice in <step>").
if [ "$rc" -eq 75 ]; then
  echo "run-workflow: a job of $wf failed in a setup step: the workflow runs once more"
  attempt=2
  rc=0
  N="$WF_NAME #$PR $(printf '%.7s' "$HEAD_SHA") $$ $(date +%s) 2" yq -i '.name = strenv(N)' "$file"
  if [ "$uses_kind" = true ]; then
    for c in $(kind get clusters 2> /dev/null || true); do
      printf '%s\n' "$before" | grep -q -x -F -- "$c" || kind delete cluster --name "$c" > /dev/null 2>&1 || true
    done
  fi
  remove_containers
  [ "${service:-machine}" != own ] || own_service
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
[ -z "$GO_CACHE" ] || sh "$here/go-cache.sh" trim || true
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
# For the order of the next rounds (light-run.sh, keep_length): the time of a green run alone, a red one may
# have ended early.
[ "$rc" -ne 0 ] || echo "run-workflow: $wf ran for $(($(date +%s) - admitted_s))s"
# 77 and 78 tell light-run.sh that nothing of the workflow ran; one that ran has failed.
case "$rc" in 77 | 78) rc=1 ;; esac
exit "$rc"
