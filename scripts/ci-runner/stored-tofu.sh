#!/bin/sh
# The step "OpenTofu from the check machine's store" of the workflows of a release: it puts the
# OpenTofu of versions.env on the PATH of the job's next steps and reads no outside site for it.
#
# install.sh stores the program on every machine; run-workflow.sh shows it, read only, at the same
# path to a light job of a push or a dispatch. The step takes a copy, compares the copy with the
# pinned checksum of the program (TOFU_BIN_SHA256) and only then hands it on: a missing or another
# program is red here and names the repair, and there is no download to fall back to.
#
# usage: sh scripts/ci-runner/stored-tofu.sh [program]   (RUNNER_TEMP and GITHUB_PATH from the job)
set -eu
# shellcheck source=scripts/ci-runner/versions.env
. "$(dirname "$0")/versions.env"
stored="${1:-/usr/local/bin/tofu}"

fail() {
  echo "::error title=OpenTofu of the check machine::$1. On that machine run scripts/ci-runner/install.sh of main, after deploy-runner.sh; then start the run again."
  exit 1
}

[ -f "$stored" ] || fail "$stored is not on this machine"
# A folder of its own: /usr/local/bin in front of the PATH would also change the job's go and gh.
dir="$RUNNER_TEMP/stored-tofu"
mkdir -p "$dir"
install -m 0755 "$stored" "$dir/tofu"
got="$(sha256sum "$dir/tofu" | cut -d ' ' -f 1)"
[ "$got" = "$TOFU_BIN_SHA256" ] || fail "$stored has the checksum $got, not that of OpenTofu $TOFU_VERSION ($TOFU_BIN_SHA256)"
echo "$dir" >> "$GITHUB_PATH"
echo "OpenTofu $TOFU_VERSION from the machine's store, checksum $got"
