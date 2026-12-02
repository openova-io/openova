#!/bin/sh
# run-workflow.sh <work dir> <workflow file> <mode light|host> <port>
# Runs one workflow of a pull request head under act; ownci watch writes one log per job and
# posts a commit status per job. Called by run-pr.sh.
set -eu
work="$1"
wf="$2"
mode="$3"
port="$4"
here="$(cd "$(dirname "$0")" && pwd)"
. "$here/versions.env"
. "$work/head.env"
stem="${wf%.y*ml}"

if [ "$mode" = host ]; then
  platforms="-P ubuntu-latest=-self-hosted -P ubuntu-24.04=-self-hosted -P ubuntu-22.04=-self-hosted"
else
  platforms="-P ubuntu-latest=$RUNNER_IMAGE -P ubuntu-24.04=$RUNNER_IMAGE -P ubuntu-22.04=$RUNNER_IMAGE"
fi

mkdir -p "$work/artifacts/$stem"
cd "$work"
# The files act reads from its working folder (.env, .secrets, .vars, .input, .actrc) are named
# explicitly, so that a pull request cannot hand act its own.
# shellcheck disable=SC2086
exec timeout --kill-after=60 "${OWNCI_WORKFLOW_TIMEOUT:-4h}" \
  ownci watch -select "$work/selection.tsv" -workflow "$wf" -logdir "$work" -sha "$HEAD_SHA" -repo "$REPO" -- \
  act pull_request \
  -C "$work/src" \
  -W "$work/src/.github/workflows/$wf" \
  -e "$work/event.json" \
  --json \
  --pull=false \
  --rm \
  $platforms \
  --secret-file /root/.config/ownci/act.secrets \
  --env-file /dev/null --var-file /dev/null --input-file /dev/null \
  --actor "$PR_AUTHOR" \
  --defaultbranch main \
  --concurrent-jobs "${OWNCI_CONCURRENT_JOBS:-4}" \
  --artifact-server-path "$work/artifacts/$stem" \
  --artifact-server-addr 127.0.0.1 \
  --artifact-server-port "$port" \
  --cache-server-addr 127.0.0.1 \
  --cache-server-path /var/lib/ci/cache \
  --action-cache-path /var/lib/ci/actions \
  --use-new-action-cache
