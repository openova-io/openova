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

play() {
  mkdir -p "$run/artifacts/$stem"
  cd "$run"
  # The files act reads from its working folder (.env, .secrets, .vars, .input, .actrc) are
  # named explicitly, so that a pull request cannot hand act its own.
  # shellcheck disable=SC2086 # $platforms is a list of flags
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
    --secret-file /root/.config/ownci/act.secrets \
    --env-file /dev/null --var-file /dev/null --input-file /dev/null \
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

# One run of a workflow per head at a time: two would write the same job logs and statuses.
exec 7> "$work/.lock-$stem"
if ! flock -n 7; then
  echo "run-workflow: $wf already runs for this head; not started again"
  exit 1
fi

if ! grep -q -E 'kind create cluster|helm/kind-action|kind-action@' "$file"; then
  play
  exit $?
fi

exec 8> /var/lib/ci/kind.lock
flock 8
before="$(kind get clusters 2> /dev/null || true)"
rc=0
play || rc=$?
for c in $(kind get clusters 2> /dev/null || true); do
  if ! printf '%s\n' "$before" | grep -q -x -F -- "$c"; then
    echo "run-workflow: deleting the kind cluster $c that $wf left"
    kind delete cluster --name "$c" > /dev/null 2>&1 || echo "run-workflow: could not delete the kind cluster $c"
  fi
done
exit "$rc"
