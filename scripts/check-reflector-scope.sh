#!/usr/bin/env bash
# check-reflector-scope.sh - secret guard G6 (SEC-090, SEC-618).
#
# No new wide reflector scope and no new use of the legacy cluster-wide
# store. The rules, the files they read and the allow-list
# scripts/secret-guard-baselines/check-reflector-scope.txt are described and
# held in tools/guards/cmd/reflector-scope. Never raise or add a line of the
# allow-list.
#
# Usage, from any folder (needs Go):
#   bash scripts/check-reflector-scope.sh                 scan the tree
#   bash scripts/check-reflector-scope.sh --self-test     prove that each rule can fail
#   bash scripts/check-reflector-scope.sh --count <path>  print the number of findings under <path>
#   bash scripts/check-reflector-scope.sh --list <path>   print 'path:count' per file under <path>
#
# Exit codes: 0 pass, anything else a finding, a failed self-test or a setup
# error; the output says which.
set -euo pipefail
cd "$(dirname "$0")/../tools/guards"
if [ "${1:-}" = "--self-test" ]; then
  exec go test -count=1 -v ./cmd/reflector-scope
fi
exec go run ./cmd/reflector-scope "$@"
