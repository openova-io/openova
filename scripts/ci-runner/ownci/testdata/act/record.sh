#!/bin/sh
# record.sh <act binary> <out folder> [recording ...]: records the output of the pinned act
# (versions.env) with the flags the runner passes (--json --verbose), on the machine
# (-P ubuntu-latest=-self-hosted), for each line of cases.txt (or the recordings named): the
# workflow of this folder it names, with act's --env FLIP=<value>, as <recording>.jsonl, and act's
# exit code as <recording>.exit. The watcher's evidence tests read these files: they hold only
# lines act printed. cleanup-error.jsonl is not recorded here: it is act's own output of a run on
# ci-runner-1 (pull request 9475, test-bootstrap-kit.yaml), without the jobs' own output.
set -u
act="$1"; out="$2"; shift 2
here="$(cd "$(dirname "$0")" && pwd)"
w="$(mktemp -d)"
mkdir -p "$w/.github/workflows" "$w/home"
cp "$here"/*.yaml "$w/.github/workflows/"
git -C "$w" -c init.defaultBranch=main init -q
git -C "$w" -c user.name=x -c user.email=x@x commit -q --allow-empty -m fixture
grep -v '^#' "$here/cases.txt" | while read -r n wf flip; do
  [ -n "$n" ] || continue
  if [ "$#" -gt 0 ] && ! printf ' %s ' "$*" | grep -q -F " $n "; then continue; fi
  set_env=""
  [ "$flip" = - ] || set_env="--env FLIP=$flip"
  # shellcheck disable=SC2086 # $set_env is two words or none
  (cd "$w" && HOME="$w/home" timeout 180 "$act" push -W ".github/workflows/$wf" -P ubuntu-latest=-self-hosted $set_env \
    --json --verbose --action-offline-mode --pull=false < /dev/null > "$out/$n.jsonl" 2>&1)
  echo $? > "$out/$n.exit"
  # Of the debug log only what the watcher keeps: act's skip of a job (watcher.keep).
  awk '!/"level":"debug"/ || /"jobResult":"skipped"/' "$out/$n.jsonl" > "$out/$n.kept" && mv "$out/$n.kept" "$out/$n.jsonl"
  echo "record.sh: $n ($wf, FLIP $flip): act exit $(cat "$out/$n.exit")"
done
rm -rf "$w"
