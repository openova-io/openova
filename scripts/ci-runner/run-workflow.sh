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

if [ "$mode" = host ]; then
  platforms="-P ubuntu-latest=-self-hosted -P ubuntu-24.04=-self-hosted -P ubuntu-22.04=-self-hosted"
else
  platforms="-P ubuntu-latest=$RUNNER_IMAGE -P ubuntu-24.04=$RUNNER_IMAGE -P ubuntu-22.04=$RUNNER_IMAGE"
fi

# The secrets of this workflow (job-secrets.txt): act reads each one named by -s NAME from its
# own environment, so a value never passes through a dotenv file (a regex would be mangled)
# and never sits on a command line. GITHUB_TOKEN is the default job token unless the workflow
# has its own line; "-" gives the job no token.
secret_flags=""
leak_pairs=""
token_src="${OWNCI_DEFAULT_JOB_TOKEN:-/root/.config/ownci/token}"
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
    --concurrent-jobs "${OWNCI_CONCURRENT_JOBS:-4}" \
    --artifact-server-path "$run/artifacts/$stem" \
    --artifact-server-addr 127.0.0.1 \
    --artifact-server-port "$port" \
    --cache-server-addr 127.0.0.1 \
    --cache-server-path /var/lib/ci/cache \
    --action-cache-path /var/lib/ci/actions \
    --use-new-action-cache
}

# One run of a workflow on the machine at a time. act names a job's container after the
# workflow's and the job's names only, so a second run of the same workflow (another head, or
# the same head again) removes the container of the first: on pull request 9475 two runs of
# check-release-lockstep-writer.yaml killed each other's job (exit code 137). The second waits.
mkdir -p /var/lib/ci/locks
exec 7> "/var/lib/ci/locks/$stem.lock"
flock 7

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
# No secret value may stay in what the run keeps.
if [ -n "$leak_pairs" ]; then
  # shellcheck disable=SC2086 # a list of NAME=file words
  sh "$here/leak-check.sh" "$run" "$wf" $leak_pairs || rc=1
fi
exit "$rc"
