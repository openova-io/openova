#!/usr/bin/env bash
# #4464 verification — the deploy-bump v1 whole-file-snapshot clobber.
#
# Reproduces the live damage on origin/main (commit 04bff9030,
# 2026-06-26): two deploy jobs touched DIFFERENT fields of the same
# values.yaml, and the v1 action's whole-file snapshot re-apply on
# push-retry REVERTED the field the OTHER job had just bumped.
#
# Concrete shape:
#   1. build-organization-controller bumps
#      controllers.organization.image.tag  b23af68 -> 89993b2.
#   2. catalyst-build's deploy-bump started off the SAME main, where
#      org-ctrl was still b23af68; it bumps a DIFFERENT field
#      images.catalystApi.tag fcb305f -> 89993b2.
#
# FND-143: deploy-bump holds pins, never files. Each writer appends the
# lines it moved to release/pending:pins.jsonl (compare-and-swap, no
# cherry-pick, no merge of main), and the cut applies each held line to
# main's tree of that moment. No writer carries a snapshot of a file, so
# no writer can revert a line another writer moved.
#
# Run: bash .github/actions/deploy-bump/test-clobber.sh
# Exit 0: clobber-safety verified. Exit 1: a writer's line was lost or reverted.

set -euo pipefail

WORK="${TMPDIR:-/tmp}/deploy-bump-clobber-test-$$"
trap 'rm -rf "${WORK}"' EXIT
mkdir -p "${WORK}"

export RUNNER_TEMP="${WORK}/runner-temp"; mkdir -p "${RUNNER_TEMP}"
( cd "$(dirname "$0")/../../../tools/guards" && go build -o "${RUNNER_TEMP}/release-cut" ./cmd/release-cut )

( cd "${WORK}" && git init -b main --bare upstream.git >/dev/null )

# -- Seed: a values.yaml with TWO independent fields (mirrors the real
#    products/catalyst/chart/values.yaml structure: an images block and
#    a controllers block).
SEED="${WORK}/seed"
git clone -b main "${WORK}/upstream.git" "${SEED}" >/dev/null 2>&1 || git clone "${WORK}/upstream.git" "${SEED}" >/dev/null 2>&1
cat > "${SEED}/values.yaml" <<'YAML'
images:
  catalystApi:
    tag: "fcb305f"
  catalystUi:
    tag: "fcb305f"
controllers:
  organization:
    image:
      repository: "ghcr.io/openova-io/openova/organization-controller"
      tag: "b23af68"
      pullPolicy: IfNotPresent
YAML
( cd "${SEED}"
  git config user.name  "seed"; git config user.email "seed@test.local"
  git checkout -b main 2>/dev/null || true
  git add values.yaml
  git commit -m "seed: catalystApi=fcb305f org-ctrl=b23af68" >/dev/null
  git push -u origin main >/dev/null 2>&1
)
MAIN_SHA="$(git -C "${WORK}/upstream.git" rev-parse main)"

DEPLOY_BUMP_SOURCE="$(git -C "${WORK}/upstream.git" rev-parse main)"; export DEPLOY_BUMP_SOURCE
export GITHUB_WORKFLOW_REF="openova-io/openova/.github/workflows/build-app.yaml@refs/heads/main"
ACTION_BODY="$(awk '/^      run: \|$/{flag=1; next} flag' "$(dirname "$0")/action.yaml")"
GITHUB_OUTPUT="${WORK}/gh-output"; export GITHUB_OUTPUT; touch "${GITHUB_OUTPUT}"
export DEPLOY_BUMP_PATHS="values.yaml"
export DEPLOY_BUMP_MAX_ATTEMPTS="5"

# -- Both writers clone the same main before either one holds its pin.
WORK_A="${WORK}/wf-a"
WORK_B="${WORK}/wf-b"
git clone -b main "${WORK}/upstream.git" "${WORK_A}" >/dev/null 2>&1
git clone -b main "${WORK}/upstream.git" "${WORK_B}" >/dev/null 2>&1
sed -i 's/tag: "b23af68"/tag: "89993b2"/' "${WORK_A}/values.yaml"
sed -i '0,/    tag: "fcb305f"/s//    tag: "89993b2"/' "${WORK_B}/values.yaml"

# -- Workflow A (build-organization-controller) holds first.
export DEPLOY_BUMP_MESSAGE="deploy: bump organization-controller image to 89993b2"
export DEPLOY_BUMP_USER_NAME="wf-a" DEPLOY_BUMP_USER_EMAIL="wf-a@test.local"
( cd "${WORK_A}" && eval "${ACTION_BODY}" ) || { echo "TEST FAIL: wf-a's deploy-bump exited non-zero" >&2; exit 1; }

# -- Workflow B (catalyst-build) holds second, from its older checkout.
: > "${GITHUB_OUTPUT}"
export DEPLOY_BUMP_MESSAGE="deploy: update catalyst images to 89993b2"
export DEPLOY_BUMP_USER_NAME="wf-b" DEPLOY_BUMP_USER_EMAIL="wf-b@test.local"
( cd "${WORK_B}" && eval "${ACTION_BODY}" ) || { echo "TEST FAIL: wf-b's deploy-bump exited non-zero" >&2; exit 1; }

PINS="$(git -C "${WORK}/upstream.git" show release/pending:pins.jsonl)"
rc=0
# Both writers' lines are held, each by its own key.
if ! grep -q '"key":"images:.* catalystApi:.* tag:' <<<"${PINS}"; then
  echo "TEST FAIL: wf-b's catalystApi.tag pin is not held" >&2; rc=1
fi
if ! grep -q '"key":"controllers:.* organization:.* image:.* tag:' <<<"${PINS}"; then
  echo "TEST FAIL (#4464 CLOBBER): wf-a's organization-controller pin is not held" >&2; rc=1
fi
if [ "$(grep -c '"value":"[^,]*89993b2' <<<"${PINS}")" != "2" ]; then
  echo "TEST FAIL: expected exactly two held values 89993b2" >&2; rc=1
fi
# No held value moves a line back to the old org-ctrl tag (the v1 revert).
if grep -q '"value":"[^,]*b23af68' <<<"${PINS}"; then
  echo "TEST FAIL (#4464 CLOBBER): a held value reverts org-ctrl to b23af68" >&2; rc=1
fi
if [ "$(git -C "${WORK}/upstream.git" ls-tree --name-only release/pending)" != "pins.jsonl" ]; then
  echo "TEST FAIL: release/pending holds file content, not only pins.jsonl" >&2; rc=1
fi
if [ "$(git -C "${WORK}/upstream.git" rev-parse main)" != "${MAIN_SHA}" ]; then
  echo "TEST FAIL: hold mode moved main" >&2; rc=1
fi
if ! grep -q '^pushed=true$' "${GITHUB_OUTPUT}"; then
  echo "TEST FAIL: wf-b did not report pushed=true" >&2; rc=1
fi
if [ "${rc}" -ne 0 ]; then
  echo "--- release/pending:pins.jsonl ---" >&2
  echo "${PINS}" >&2
  exit 1
fi

echo "PASS: clobber-safety verified — wf-a's org-controller pin and wf-b's catalystApi"
echo "      pin are both held line by line in pins.jsonl; no file snapshot to revert."
