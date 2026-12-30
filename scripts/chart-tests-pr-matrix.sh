#!/usr/bin/env bash
# chart-tests-pr-matrix.sh — which charts must run chart/tests/*.sh, and be
# judged by the builder of the release, on THIS PR.
#
# The selection is the Go command tools/guards/cmd/chart-suites: its package
# comment states every rule (a chart file changed, except a pure version bump of
# Chart.yaml or a removed chart; a file outside the charts that a chart
# test names whole on a code line; a file of another chart that a chart test
# reads), and its table tests hold them against git fixtures. This script only
# keeps the interface the workflows call
# (chart-tests-pr.yaml, check-guard-selftests.yaml). Why the gate selects at all,
# and why on these rules: #6235, #10835, #10939, #10979.
#
# Usage:
#   chart-tests-pr-matrix.sh --base <ref-or-sha> [--head <ref-or-sha>] [--root <dir>]
#   chart-tests-pr-matrix.sh --self-test
#
# Prints the GitHub Actions matrix JSON on stdout, e.g.
#   {"include":[{"path":"platform/gitea"}]}
# Exit: 0 = computed (possibly empty), 2 = usage/setup error or a diff git
# cannot compute. Needs go (actions/setup-go with tools/guards/go.mod).

set -euo pipefail

BASE=""
HEAD_REF="HEAD"
ROOT="${ROOT:-.}"
SELF_TEST=0

while [ $# -gt 0 ]; do
  case "$1" in
    --base)      BASE="$2"; shift 2 ;;
    --head)      HEAD_REF="$2"; shift 2 ;;
    --root)      ROOT="$2"; shift 2 ;;
    --self-test) SELF_TEST=1; shift ;;
    *) echo "Unknown arg: $1" >&2
       echo "Usage: $0 --base <ref> [--head <ref>] [--root <dir>] | $0 --self-test" >&2
       exit 2 ;;
  esac
done

GUARDS="$(cd "$(dirname "${BASH_SOURCE[0]}")/../tools/guards" && pwd)"

if [ "$SELF_TEST" -eq 1 ]; then
  cd "$GUARDS"
  exec go test -count=1 -v ./cmd/chart-suites
fi

[ -n "$BASE" ] || { echo "--base is required (or use --self-test)" >&2; exit 2; }
ROOT="$(cd "$ROOT" && pwd)"
# Built, not `go run`: `go run` turns the command's exit 2 into its own exit 1.
BIN="$(mktemp -d)"
trap 'rm -rf "$BIN"' EXIT
(cd "$GUARDS" && go build -o "$BIN/chart-suites" ./cmd/chart-suites)
"$BIN/chart-suites" -base "$BASE" -head "$HEAD_REF" -root "$ROOT"
