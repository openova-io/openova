#!/usr/bin/env bash
# route-host-ownership-namespaces.sh - the namespaces the policy
# route-host-ownership (SEC-648) takes for the platform's are the namespaces the
# platform's listeners admit: compliancePolicies.routeHostOwnership.platformNamespaces
# of this chart equals routeNamespaces of platform/sovereign-tls-vars. A
# namespace in one list only would either attach no route or be refused one.
#
# Usage:
#   bash route-host-ownership-namespaces.sh              the chart above this file
#   bash route-host-ownership-namespaces.sh <chart>      that chart directory
#   bash route-host-ownership-namespaces.sh --self-test  prove the test can fail
#
# Needs yq (mikefarah v4). Exit code: 0 pass. 1 the lists differ or one is
# empty. 2 wrong usage.
set -euo pipefail
export LC_ALL=C

TAG="[route-host-ownership-namespaces]"

# compare <policy values> <listener values>: prints one line, returns 1 when
# the two lists differ or are empty.
compare() {
  local policy listeners
  policy="$(yq '.compliancePolicies.routeHostOwnership.platformNamespaces[]' "$1" | sort)"
  listeners="$(yq '.routeNamespaces[]' "$2" | sort)"
  if [ -z "$policy" ] || [ "$policy" != "$listeners" ]; then
    echo "$TAG FAIL the lists differ (< the policy, > the listeners):"
    diff <(printf '%s\n' "$policy") <(printf '%s\n' "$listeners") || true
    return 1
  fi
  echo "$TAG PASS $(printf '%s\n' "$policy" | wc -l) namespaces in both lists"
}

# st_case <name> <wanted exit code> <policy list> <listener list>
st_case() {
  local rc=0
  printf 'compliancePolicies:\n  routeHostOwnership:\n    platformNamespaces: [%s]\n' "$3" >"$ST/policy.yaml"
  printf 'routeNamespaces: [%s]\n' "$4" >"$ST/listeners.yaml"
  compare "$ST/policy.yaml" "$ST/listeners.yaml" >"$ST/out" || rc=$?
  if [ "$rc" != "$2" ]; then
    echo "self-test FAIL: $1: exit code $rc, want $2"
    exit 1
  fi
  echo "self-test ok: $1"
}

self_test() {
  ST="$(mktemp -d)"
  trap 'rm -rf "$ST"' EXIT
  st_case "equal in another order" 0 "a, b" "b, a"
  st_case "one more in the policy" 1 "a, b" "a"
  st_case "one more in the listeners" 1 "a" "a, b"
  st_case "both empty" 1 "" ""
}

if [ "$#" -gt 1 ]; then
  echo "usage: bash route-host-ownership-namespaces.sh [<chart directory>|--self-test]" >&2
  exit 2
fi
if [ "${1:-}" = "--self-test" ]; then
  self_test
  exit 0
fi
( self_test )
CHART="${1:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}"
compare "$CHART/values.yaml" "$CHART/../../sovereign-tls-vars/chart/values.yaml"
