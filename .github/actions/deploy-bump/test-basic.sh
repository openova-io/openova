#!/usr/bin/env bash
# G29 #2584 verification — single-commit happy path (no race). Asserts
# deploy-bump's logic still works without the race recovery path firing.
#
# FND-143: the action runs `release-cut hold`, which appends the moved pin
# to release/pending:pins.jsonl (the only file of that branch) and leaves
# main untouched until the cut.
#
# Run: bash .github/actions/deploy-bump/test-basic.sh
# Exit 0: happy path verified.
# Exit 1: regression.

set -euo pipefail

WORK="${TMPDIR:-/tmp}/deploy-bump-basic-test-$$"
trap 'rm -rf "${WORK}"' EXIT
mkdir -p "${WORK}"

export RUNNER_TEMP="${WORK}/runner-temp"
mkdir -p "${RUNNER_TEMP}"
# The action builds release-cut into RUNNER_TEMP in a step of its own.
( cd "$(dirname "$0")/../../../tools/guards" && go build -o "${RUNNER_TEMP}/release-cut" ./cmd/release-cut )

# Bare upstream + seed commit.
( cd "${WORK}" && git init -b main --bare upstream.git >/dev/null )
SEED="${WORK}/seed"
# `git clone -b main` against an empty bare repo errors; fall back to
# a plain clone which inits an empty working tree, then make the seed
# commit on a fresh main branch and push it.
git clone "${WORK}/upstream.git" "${SEED}" >/dev/null 2>&1
cat > "${SEED}/values.yaml" <<'YAML'
images:
  catalystApi:
    tag: "0a1b2c3"
YAML
( cd "${SEED}"
  git config user.name  "seed"
  git config user.email "seed@test.local"
  git checkout -b main 2>/dev/null || git switch -c main 2>/dev/null || true
  git add values.yaml
  git commit -m "seed" >/dev/null
  git push -u origin main >/dev/null 2>&1
)
MAIN_SHA="$(git -C "${WORK}/upstream.git" rev-parse main)"

# Worker — single-commit happy path: clone, bump tag, run deploy-bump.
WORK_C="${WORK}/wf-c"
git clone -b main "${WORK}/upstream.git" "${WORK_C}" >/dev/null 2>&1
# main merged on since the image was built: the job's checkout is not at the image's commit.
git -C "${WORK_C}" -c user.name=wf-c -c user.email=wf-c@test.local commit -q --allow-empty -m "merged since"
sed -i 's/tag: "0a1b2c3"/tag: "abc1234"/' "${WORK_C}/values.yaml"

export DEPLOY_BUMP_PATHS="values.yaml"
export DEPLOY_BUMP_MESSAGE="deploy: update to abc1234"
export DEPLOY_BUMP_SOURCE="${MAIN_SHA}"
export GITHUB_WORKFLOW_REF="openova-io/openova/.github/workflows/build-app.yaml@refs/heads/main"
export DEPLOY_BUMP_MAX_ATTEMPTS="5"
export DEPLOY_BUMP_USER_NAME="wf-c"
export DEPLOY_BUMP_USER_EMAIL="wf-c@test.local"

ACTION_BODY="$(awk '/^      run: \|$/{flag=1; next} flag' "$(dirname "$0")/action.yaml")"
GITHUB_OUTPUT="${WORK}/gh-output" ; export GITHUB_OUTPUT
touch "${GITHUB_OUTPUT}"

( cd "${WORK_C}" && eval "${ACTION_BODY}" ) || {
  echo "TEST FAIL: deploy-bump basic path exited non-zero" >&2
  exit 1
}

# release/pending holds pins.jsonl and nothing else; main is untouched.
FILES="$(git -C "${WORK}/upstream.git" ls-tree --name-only release/pending)"
if [ "${FILES}" != "pins.jsonl" ]; then
  echo "TEST FAIL: release/pending holds more than pins.jsonl: ${FILES}" >&2
  exit 1
fi
PINS="$(git -C "${WORK}/upstream.git" show release/pending:pins.jsonl)"
if ! grep -q '"site":"values.yaml"' <<<"${PINS}" || ! grep -q 'tag: \\"abc1234\\"' <<<"${PINS}"; then
  echo "TEST FAIL: basic path didn't hold the bump in release/pending:pins.jsonl." >&2
  echo "${PINS}" >&2
  exit 1
fi
if ! grep -q "\"source\":\"${MAIN_SHA}\"" <<<"${PINS}"; then
  echo "TEST FAIL: the pin does not name the commit its image was built from (${MAIN_SHA}): ${PINS}" >&2
  exit 1
fi
if ! grep -q "\"workflow\":\".github/workflows/build-app.yaml\"" <<<"${PINS}"; then
  echo "TEST FAIL: the pin does not name the workflow that writes it: ${PINS}" >&2
  exit 1
fi
if [ "$(git -C "${WORK}/upstream.git" rev-parse main)" != "${MAIN_SHA}" ]; then
  echo "TEST FAIL: hold mode moved main" >&2
  exit 1
fi
PENDING_SHA="$(git -C "${WORK}/upstream.git" rev-parse release/pending)"

if ! grep -q '^pushed=true$' "${GITHUB_OUTPUT}"; then
  echo "TEST FAIL: action didn't report pushed=true on basic path" >&2
  exit 1
fi

# FND-024: the deploy commit's first line ends with [skip ci], so the push
# with the release-writer key starts no workflow.
ACTUAL_SUBJECT="$(git -C "${WORK}/upstream.git" log -1 --format=%s release/pending)"
if [ "${ACTUAL_SUBJECT}" != "deploy: update to abc1234 [skip ci]" ]; then
  echo "TEST FAIL: the deploy commit's first line does not end with [skip ci]." >&2
  echo "  actual = ${ACTUAL_SUBJECT}" >&2
  exit 1
fi

# Idempotency check: a rerun checks out main (still "0a1b2c3"), makes the
# same bump and finds the value already held on release/pending: it
# succeeds and leaves the branch where it was.
WORK_D="${WORK}/wf-d"
git clone -b main "${WORK}/upstream.git" "${WORK_D}" >/dev/null 2>&1
sed -i 's/tag: "0a1b2c3"/tag: "abc1234"/' "${WORK_D}/values.yaml"
: > "${GITHUB_OUTPUT}"
( cd "${WORK_D}" && eval "${ACTION_BODY}" ) || {
  echo "TEST FAIL: idempotent re-run exited non-zero" >&2
  exit 1
}
if [ "$(git -C "${WORK}/upstream.git" rev-parse release/pending)" != "${PENDING_SHA}" ]; then
  echo "TEST FAIL: idempotent re-run moved release/pending" >&2
  exit 1
fi
if ! grep -q '^pushed=true$' "${GITHUB_OUTPUT}"; then
  echo "TEST FAIL: idempotent re-run should report pushed=true (the value is held)" >&2
  exit 1
fi

# The commit the image was built from: the commit of the run by default (here
# the checkout's own), and the one a job on main passes, although its shallow
# checkout lacks it.
if ! grep -q "\"source\":\"${MAIN_SHA}\"" <<<"${PINS}"; then
  echo "TEST FAIL: without a source the entry does not name the commit of the run" >&2
  exit 1
fi
BUILT="1111111111222222222233333333334444444444"
WORK_F="${WORK}/wf-f"
git clone -b main "${WORK}/upstream.git" "${WORK_F}" >/dev/null 2>&1
sed -i 's/tag: "0a1b2c3"/tag: "1111111"/' "${WORK_F}/values.yaml"
( cd "${WORK_F}" && export DEPLOY_BUMP_SOURCE="${BUILT}" && eval "${ACTION_BODY}" ) || {
  echo "TEST FAIL: a hold with the built commit exited non-zero" >&2
  exit 1
}
if ! git -C "${WORK}/upstream.git" show release/pending:pins.jsonl | tail -n 1 | grep -q "\"source\":\"${BUILT}\""; then
  echo "TEST FAIL: the entry does not record the built commit that was passed" >&2
  exit 1
fi

# Unchanged files: no commit, no push, pushed=false.
WORK_E="${WORK}/wf-e"
git clone -b main "${WORK}/upstream.git" "${WORK_E}" >/dev/null 2>&1
: > "${GITHUB_OUTPUT}"
( cd "${WORK_E}" && eval "${ACTION_BODY}" ) || {
  echo "TEST FAIL: no-change run exited non-zero" >&2
  exit 1
}
if ! grep -q '^pushed=false$' "${GITHUB_OUTPUT}"; then
  echo "TEST FAIL: no-change run should report pushed=false" >&2
  cat "${GITHUB_OUTPUT}" >&2
  exit 1
fi

echo "PASS: basic + idempotent paths verified."
