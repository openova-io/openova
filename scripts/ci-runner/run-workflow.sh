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
. "$run/head.env"
stem="${wf%.y*ml}"
file="$run/src/.github/workflows/$wf"

# Steps left out (step-drop.txt): the workflow runs from a copy without them.
drops="$(awk -v wf="$wf" '$1 == wf {print}' "$here/step-drop.txt")"
if [ -n "$drops" ]; then
  mkdir -p "$run/variants"
  cp "$file" "$run/variants/$wf"
  printf '%s\n' "$drops" | while read -r _ job match; do
    J="$job" M="$match" yq -i 'del(.jobs[strenv(J)].steps[] | select(.uses == strenv(M) or .name == strenv(M)))' "$run/variants/$wf"
    echo "run-workflow: $wf runs without the step '$match' of job $job (step-drop.txt)"
  done
  file="$run/variants/$wf"
fi

if [ "$mode" = host ]; then
  platforms="-P ubuntu-latest=-self-hosted -P ubuntu-24.04=-self-hosted -P ubuntu-22.04=-self-hosted"
else
  platforms="-P ubuntu-latest=$RUNNER_IMAGE -P ubuntu-24.04=$RUNNER_IMAGE -P ubuntu-22.04=$RUNNER_IMAGE"
fi

# The secrets of this workflow (job-secrets.txt): act reads each one named by -s NAME from its
# own environment, so a value never passes through a dotenv file (a regex would be mangled)
# and never sits on a command line. A job gets no GITHUB_TOKEN unless its workflow has a line
# for it (OWNCI_DEFAULT_JOB_TOKEN can name a file to change that); "-" is no token.
secret_flags=""
leak_pairs=""
token_src="${OWNCI_DEFAULT_JOB_TOKEN:--}"
while read -r w name src; do
  case "$w" in "" | "#"*) continue ;; esac
  [ "$w" = "$wf" ] || continue
  case "$name" in *[!A-Z0-9_]* | "") echo "run-workflow: bad secret name '$name' in job-secrets.txt"; exit 2 ;; esac
  if [ "$name" = GITHUB_TOKEN ]; then
    token_src="$src"
    continue
  fi
  [ -s "$src" ] || { echo "run-workflow: the secret $name of $wf: $src is missing"; exit 2; }
  eval "$name=\$(cat \"\$src\"); export $name"
  secret_flags="$secret_flags -s $name"
  leak_pairs="$leak_pairs $name=$src"
done < "$here/job-secrets.txt"
if [ "$token_src" != - ]; then
  GITHUB_TOKEN="$(cat "$token_src")"
  export GITHUB_TOKEN
  secret_flags="$secret_flags -s GITHUB_TOKEN"
  leak_pairs="$leak_pairs GITHUB_TOKEN=$token_src"
fi

play() {
  mkdir -p "$run/artifacts/$stem"
  cd "$run"
  # The files act reads from its working folder (.env, .secrets, .vars, .input, .actrc) are
  # named explicitly, so that a pull request cannot hand act its own.
  # shellcheck disable=SC2086 # $platforms and $secret_flags are lists of flags
  timeout --kill-after=60 "${OWNCI_WORKFLOW_TIMEOUT:-4h}" \
    ownci watch -select "$run/selection.tsv" -results "$run/results.tsv" -workflow "$wf" -logdir "$work" -sha "$HEAD_SHA" -repo "$REPO" -- \
    act pull_request \
    -C "$run/src" \
    -W "$file" \
    -e "$run/event.json" \
    --json \
    --pull=false \
    --rm \
    $platforms \
    $secret_flags \
    --secret-file /dev/null --env-file /dev/null --var-file /dev/null --input-file /dev/null \
    --actor "$PR_AUTHOR" \
    --defaultbranch main \
    --concurrent-jobs "${OWNCI_CONCURRENT_JOBS:-2}" \
    --artifact-server-path "$run/artifacts/$stem" \
    --artifact-server-addr 127.0.0.1 \
    --artifact-server-port "$port" \
    --cache-server-addr 127.0.0.1 \
    --cache-server-path /var/lib/ci/cache \
    --action-cache-path /var/lib/ci/actions \
    --use-new-action-cache \
    --container-options "--label $label"
}

# The queue of the machine (/var/lib/ci/queue/<mode>): a workflow starts when its ticket is the
# first one and the machine has room. A ticket's name sorts by OWNCI_PRIORITY (poll.sh gives
# branches fix/ 0, others 1, then the pull request's creation time), then the pull request.
# Light: the 1-minute load under OWNCI_MAX_LOAD (20), more than OWNCI_MIN_FREE_GB (16) GB of
# memory available, at most OWNCI_MAX_LIGHT (8) light workflows running, and 20 seconds since
# the last start, so that the load of one start shows before the next. Host (the install
# check): one at a time, /var/lib/ci/host.lock, and the same memory floor.
q="/var/lib/ci/queue/$mode"
mkdir -p "$q" /var/lib/ci/queue/running
ticket="$q/${OWNCI_PRIORITY:-1.9999999999}_$(printf '%07d' "$PR")_$$_$stem"
: > "$ticket"
label="ownci.run=$(basename "$run")-$stem"
sha8="$(printf '%.8s' "$HEAD_SHA")"

# A stop (a new head supersedes this one, poll.sh) or an end: the ticket goes, the containers
# of this run's jobs go, and on the machine (host) the machines of the local pack of this head.
cleanup() {
  rm -f "$ticket" "/var/lib/ci/queue/running/$$"
  ids="$(docker ps -aq --filter "label=$label" 2> /dev/null || true)"
  # shellcheck disable=SC2086 # a list of ids
  [ -z "$ids" ] || docker rm -f $ids > /dev/null 2>&1 || true
  if [ "$mode" = host ] && [ "${stopped:-0}" = 1 ]; then
    for kind in container volume network; do
      all=""
      [ "$kind" != container ] || all=-a
      # shellcheck disable=SC2086 # $all is one flag or none
      ids="$(docker "$kind" ls -q $all --filter "name=$sha8" 2> /dev/null || true)"
      # shellcheck disable=SC2086 # a list of ids
      [ -z "$ids" ] || docker "$kind" rm -f $ids > /dev/null 2>&1 || true
    done
  fi
}
trap 'stopped=1; cleanup; exit 143' TERM INT

room() {
  free_kb="$(awk '$1 == "MemAvailable:" {print $2}' /proc/meminfo)"
  [ "$free_kb" -gt $(( ${OWNCI_MIN_FREE_GB:-16} * 1024 * 1024 )) ] || return 1
  if [ "$mode" = host ]; then
    exec 6> /var/lib/ci/host.lock
    flock -n 6 || return 1
    return 0
  fi
  load="$(awk '{print int($1)}' /proc/loadavg)"
  [ "$load" -lt "${OWNCI_MAX_LOAD:-20}" ] || return 1
  running=0
  for f in /var/lib/ci/queue/running/*; do
    [ -e "$f" ] || continue
    if kill -0 "${f##*/}" 2> /dev/null; then running=$((running + 1)); else rm -f "$f"; fi
  done
  [ "$running" -lt "${OWNCI_MAX_LIGHT:-8}" ] || return 1
  last=/var/lib/ci/queue/light.last
  [ ! -e "$last" ] || [ $(( $(date +%s) - $(stat -c %Y "$last") )) -ge 20 ] || return 1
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
  first="$(ls "$q" | sort | head -n 1)"
  if [ "$first" = "${ticket##*/}" ] && room; then break; fi
  [ $((waited % 300)) -ne 0 ] || echo "run-workflow: $wf waits in the queue of $mode workflows (${waited}s)"
  sleep 10
  waited=$((waited + 10))
done
rm -f "$ticket"
: > "/var/lib/ci/queue/running/$$"
echo "run-workflow: $wf starts after ${waited}s in the queue"

# One run of a workflow on the machine at a time. act names a job's container after the
# workflow's and the job's names only, so a second run of the same workflow (another head, or
# the same head again) removes the container of the first: on pull request 9475 two runs of
# check-release-lockstep-writer.yaml killed each other's job (exit code 137). The second waits.
mkdir -p /var/lib/ci/locks
exec 7> "/var/lib/ci/locks/$stem.lock"
flock 7

# A service container (postgres, gitea) publishes its fixed port on the machine (5432:5432):
# two such jobs at once collide ("port is already allocated", pull request 9492). A workflow
# with services runs alone among those, and its jobs one after another.
if grep -q -E '^[[:space:]]+services:' "$file"; then
  exec 5> /var/lib/ci/services.lock
  flock 5
  OWNCI_CONCURRENT_JOBS=1
fi

uses_kind=false
if grep -q -E 'kind create cluster|helm/kind-action|kind-action@' "$file"; then uses_kind=true; fi
if [ "$uses_kind" = true ]; then
  exec 8> /var/lib/ci/kind.lock
  flock 8
  before="$(kind get clusters 2> /dev/null || true)"
fi
rc=0
play || rc=$?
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
exit "$rc"
