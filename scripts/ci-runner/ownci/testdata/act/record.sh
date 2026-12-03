#!/bin/sh
# record.sh <act binary> <out folder>: records the output of the pinned act (versions.env) with
# the flags the runner passes (--json --verbose) for each workflow of this folder, on the
# machine (-P ubuntu-latest=-self-hosted), as <workflow>.jsonl, and act's exit code as
# <workflow>.exit. The watcher's evidence tests read these files: they hold only lines act
# printed. cleanup-error.jsonl is not recorded here: it is act's own output of a run on
# ci-runner-1 (pull request 9475, test-bootstrap-kit.yaml), cut to the lines of the jobs.
set -u
act="$1"; out="$2"
here="$(cd "$(dirname "$0")" && pwd)"
w="$(mktemp -d)"
mkdir -p "$w/.github/workflows" "$w/home"
cp "$here"/*.yaml "$w/.github/workflows/"
git -C "$w" -c init.defaultBranch=main init -q
git -C "$w" -c user.name=x -c user.email=x@x commit -q --allow-empty -m fixture
for f in "$here"/*.yaml; do
  n="$(basename "$f" .yaml)"
  (cd "$w" && HOME="$w/home" timeout 180 "$act" push -W ".github/workflows/$n.yaml" -P ubuntu-latest=-self-hosted \
    --json --verbose --action-offline-mode --pull=false > "$out/$n.jsonl" 2>&1)
  echo $? > "$out/$n.exit"
done
rm -rf "$w"
