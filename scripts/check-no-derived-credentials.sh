#!/usr/bin/env bash
# check-no-derived-credentials.sh - secret guard G4 (SEC-090).
#
# No new credential derived with sha256sum in an own chart template. A
# credential computed from public inputs can be computed by anyone.
#
# The rule looks at where the result of a sum goes, not at the words near it.
# A sum that only becomes part of a name, a label, an annotation or a selector
# passes. A sum that reaches data, stringData, an environment value, args or a
# file's content fails, also through a named template. So does an annotation
# that is a block text or whose key ends in a credential word. A sum whose
# destination the text does not tell fails too.
#
# Allow-list: scripts/secret-guard-baselines/check-no-derived-credentials.txt, one
# 'path:count' line per file. A rise or a new path fails; a fall passes and
# prints the line to change or delete. Never add a credential. The one reason
# for a new line is a name made of public words that a container or a ConfigMap
# also reads; the commit gives the reason.
#
# Usage, from any folder:
#   bash scripts/check-no-derived-credentials.sh                 scan the tree
#   bash scripts/check-no-derived-credentials.sh --self-test     prove that each rule can fail
#   bash scripts/check-no-derived-credentials.sh --count <path>  print the number of findings under <path>
#   bash scripts/check-no-derived-credentials.sh --list <path>   print 'path:count' per file under <path>
#
# The rules are in tools/guards/cmd/derived-credentials (Go). Exit codes: 0
# pass, 1 finding (or failed self-test), 2 usage or setup error.
set -euo pipefail
root="$(cd "$(dirname "$0")/.." && pwd)"
command -v go >/dev/null || { echo "ERROR no-derived-credentials: go is not installed" >&2; exit 2; }
bin="$(mktemp -d)"
trap 'rm -rf "$bin"' EXIT
# Built, not 'go run': that would turn the exit code 2 into 1.
(cd "$root/tools/guards" && go build -o "$bin/guard" ./cmd/derived-credentials) >&2 || exit 2
code=0
"$bin/guard" -root "$root" "$@" || code=$?
exit "$code"
