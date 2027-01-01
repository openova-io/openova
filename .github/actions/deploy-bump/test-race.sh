#!/usr/bin/env bash
# G29 #2584 verification — simulates the e39a9bc8 silent-no-op race
# against deploy-bump's logic and asserts the post-fix action does
# NOT lose the intended bump.
#
# Race shape (live damage 2026-05-29T16:39Z):
#   1. Build A produces SHA "9b07b9a", workflow A's deploy-bump
#      commits + pushes bb6b850a (values.yaml: tag="9b07b9a").
#   2. Build B (fix-forward) produces SHA "e39a9bc", workflow B's
#      deploy-bump starts AFTER bb6b850a landed.
#   3. Workflow B's checkout was at the e39a9bc8 SHA (pre-bb6b850a),
#      its awk-bump set values.yaml: tag="e39a9bc".
#   4. PRE-FIX: deploy-bump's `git pull --rebase --autostash || true`
#      hit a conflict on the `tag:` line, exited non-zero, HEAD reset
#      to origin/main (= bb6b850a). `|| true` swallowed the failure.
#      Push attempt 2 sent HEAD:main where HEAD == origin/main →
#      "Everything up-to-date" SUCCESS. Workflow B reported pushed=true.
#      main's values.yaml stayed at tag="9b07b9a"; the e39a9bc8 fix
#      never deployed.
#
# FND-143: both writers append their moved line to
# release/pending:pins.jsonl with a compare-and-swap push; the cut applies
# the newest held value of each line. Workflow B's value MUST be the
# newest held value of the line even though workflow A held first.
#
# Run: bash .github/actions/deploy-bump/test-race.sh
# Exit 0: race-safety verified.
# Exit 1: deploy-bump silently dropped the bump (regression to pre-fix).

set -euo pipefail

WORK="${TMPDIR:-/tmp}/deploy-bump-race-test-$$"
trap 'rm -rf "${WORK}"' EXIT
mkdir -p "${WORK}"

export RUNNER_TEMP="${WORK}/runner-temp"
mkdir -p "${RUNNER_TEMP}"
( cd "$(dirname "$0")/../../../tools/guards" && go build -o "${RUNNER_TEMP}/release-cut" ./cmd/release-cut )

# -- Set up a bare "remote" + initial commit with values.yaml on tag "0a1b2c3"
( cd "${WORK}" && git init -b main --bare upstream.git >/dev/null )

SEED="${WORK}/seed"
git clone -b main "${WORK}/upstream.git" "${SEED}" 2>/dev/null || git clone "${WORK}/upstream.git" "${SEED}" >/dev/null 2>&1
cat > "${SEED}/values.yaml" <<'YAML'
images:
  catalystApi:
    tag: "0a1b2c3"
YAML
( cd "${SEED}"
  git config user.name  "seed"
  git config user.email "seed@test.local"
  git checkout -b main 2>/dev/null || true
  git add values.yaml
  git commit -m "seed" >/dev/null
  git push -u origin main >/dev/null 2>&1
)

DEPLOY_BUMP_SOURCE="$(git -C "${WORK}/upstream.git" rev-parse main)"; export DEPLOY_BUMP_SOURCE
export GITHUB_WORKFLOW_REF="openova-io/openova/.github/workflows/build-app.yaml@refs/heads/main"
ACTION_BODY="$(awk '/^      run: \|$/{flag=1; next} flag' "$(dirname "$0")/action.yaml")"
GITHUB_OUTPUT="${WORK}/gh-output" ; export GITHUB_OUTPUT
touch "${GITHUB_OUTPUT}"
export DEPLOY_BUMP_PATHS="values.yaml"
export DEPLOY_BUMP_MAX_ATTEMPTS="5"

# -- Both workflows check out the seed before either one holds its pin.
WORK_A="${WORK}/wf-a"
WORK_B="${WORK}/wf-b"
git clone -b main "${WORK}/upstream.git" "${WORK_A}" >/dev/null 2>&1
git clone -b main "${WORK}/upstream.git" "${WORK_B}" >/dev/null 2>&1
sed -i 's/tag: "0a1b2c3"/tag: "9b07b9a"/' "${WORK_A}/values.yaml"
sed -i 's/tag: "0a1b2c3"/tag: "e39a9bc"/' "${WORK_B}/values.yaml"

# -- Workflow A (the racing winner) holds 9b07b9a first.
export DEPLOY_BUMP_MESSAGE="deploy: update to 9b07b9a"
export DEPLOY_BUMP_USER_NAME="wf-a" DEPLOY_BUMP_USER_EMAIL="wf-a@test.local"
( cd "${WORK_A}" && eval "${ACTION_BODY}" ) || { echo "TEST FAIL: wf-a's deploy-bump exited non-zero" >&2; exit 1; }

# -- Workflow B (the fix-forward that LOST its commit in the e39a9bc8
#    incident) holds e39a9bc second, from its checkout of the seed.
: > "${GITHUB_OUTPUT}"
export DEPLOY_BUMP_MESSAGE="deploy: update to e39a9bc"
export DEPLOY_BUMP_USER_NAME="wf-b" DEPLOY_BUMP_USER_EMAIL="wf-b@test.local"
( cd "${WORK_B}" && eval "${ACTION_BODY}" ) || { echo "TEST FAIL: wf-b's deploy-bump exited non-zero" >&2; exit 1; }

if [ "$(git -C "${WORK}/upstream.git" show main:values.yaml | grep 'tag:')" != '    tag: "0a1b2c3"' ]; then
  echo "TEST FAIL: hold mode moved the pin on main." >&2
  exit 1
fi

# The newest held value of the line (the last entry; the cut applies the
# newest by time, and the list is in the order the writers held) is wf-b's.
PINS="$(git -C "${WORK}/upstream.git" show release/pending:pins.jsonl)"
LAST_VALUE="$(grep '"value":' <<<"${PINS}" | tail -n 1)"
if [ "$(grep -c '"value":' <<<"${PINS}")" != "2" ] || ! grep -q 'e39a9bc' <<<"${LAST_VALUE}"; then
  echo "TEST FAIL: race-safe deploy-bump silently dropped wf-b's bump." >&2
  echo "  expected the newest held value of the line = e39a9bc" >&2
  echo "${PINS}" >&2
  exit 1
fi

# -- Verify the action reported pushed=true.
if ! grep -q '^pushed=true$' "${GITHUB_OUTPUT}"; then
  echo "TEST FAIL: action did not report pushed=true on race success" >&2
  cat "${GITHUB_OUTPUT}" >&2
  exit 1
fi

echo "PASS: race-safety verified — wf-b's intended bump is the newest held value"
echo "      of the line even though wf-a held its pin first."
