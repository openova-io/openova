#!/bin/sh
# Guard G6: every base Workspace of the tree (label
# compose.openova.io/workspace-class: base) observes only — managementPolicies
# exactly [Observe] and no maintenance-window annotation. The rule lives in Go:
# tools/guards/cmd/check-base-workspace-observe (read its comment for the rule).
# Exit 0 clean, 1 on a finding, 2 when a file or the listing cannot be read.
set -eu
root=$(cd "$(dirname "$0")/.." && pwd)
cd "$root/tools/guards"
exec go run ./cmd/check-base-workspace-observe --root "$root" "$@"
