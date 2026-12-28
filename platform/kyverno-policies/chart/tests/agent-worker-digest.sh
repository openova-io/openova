#!/usr/bin/env bash
# agent-worker-digest.sh - the policy agent-workers-only admits the worker image
# the agent runtime starts: the digest in the policy's render equals
# workerPool.image.digest of platform/kagent/chart/values.yaml (SEC-636). When
# the two differ every new agent worker is refused.
#
#   D1 the values of the kagent chart name one worker image, by digest;
#   D2 the policy's render holds that digest and no other;
#   D3 a digest that is empty, or no sha256 digest, does not render.
#
# Usage: bash agent-worker-digest.sh [<chart>]
#
# Exit code: 0 pass. 1 a check failed.
set -euo pipefail
export LC_ALL=C

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../../.." && pwd)"
CHART="${1:-$ROOT/platform/kyverno-policies/chart}"
KAGENT="$ROOT/platform/kagent/chart"
TEMPLATE=templates/baseline/28-agent-workers-only.yaml
fail() { echo "FAIL: agent-worker-digest: $1" >&2; exit 1; }

runs="$(awk '/^[^ #]/ {top = $1} top == "workerPool:" && $1 == "digest:" {print $2}' "$KAGENT/values.yaml")"
[[ "$runs" =~ ^sha256:[0-9a-f]{64}$ ]] || fail "D1 workerPool in $KAGENT/values.yaml names no single digest: ${runs:-none}"
admits="$(helm template kyverno-policies "$CHART" --show-only "$TEMPLATE" | grep -oE 'sha256:[0-9a-f]{64}' | sort -u)"
[ "$admits" = "$runs" ] || fail "D2 the policy admits ${admits:-none}, the agent runtime starts $runs: set compliancePolicies.agentWorkersOnly.workerImageDigest to workerPool.image.digest of platform/kagent/chart/values.yaml"
for digest in "" latest sha256:abc; do
  if helm template kyverno-policies "$CHART" --show-only "$TEMPLATE" \
    --set-string "compliancePolicies.agentWorkersOnly.workerImageDigest=$digest" > /dev/null 2>&1; then
    fail "D3 the digest '$digest' renders"
  fi
done
echo "PASS: agent-worker-digest: $runs"
