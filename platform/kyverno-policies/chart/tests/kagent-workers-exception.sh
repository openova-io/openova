#!/usr/bin/env bash
# kagent-workers-exception.sh - the exception kagent-workers admits the
# Substrate's worker Deployment of an Organization's agent runtime, and nothing
# beside it. The policies probes-present and flux-managed and the exception are
# taken from the chart's render, never from a copy.
#
#   K1 without the exception both policies refuse the worker Deployment (the
#      exception is needed);
#   K2 with it neither refuses that Deployment;
#   K3 with it both still refuse a Deployment without the Substrate's label in
#      the same namespace, and the worker's label in another namespace, also
#      in an Organization's own namespace whose name begins like the workers'
#      (a slug has at most 32 characters, a workers' namespace has more).
#
# Usage: bash kagent-workers-exception.sh [<chart>]
#   With no argument a missing kyverno is an error. The workflow Chart tests
#   (PR) passes the chart and has no kyverno: one SKIP line, exit 0. The runner
#   scripts/run-policy-chart-tests.sh calls it with no argument.
#
# Exit code: 0 pass. 1 a check failed. 2 kyverno is missing.
set -euo pipefail
export LC_ALL=C

CHART="${1:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
if ! command -v kyverno > /dev/null; then
  if [ "$#" -gt 0 ]; then echo "SKIP kagent-workers-exception: no kyverno on the PATH"; exit 0; fi
  echo "kagent-workers-exception: kyverno is not on the PATH" >&2
  exit 2
fi

helm template kyverno-policies "$CHART" --show-only templates/baseline/04-probes.yaml > "$TMP/probes-present.yaml"
helm template kyverno-policies "$CHART" --show-only templates/baseline/10-flux-managed.yaml > "$TMP/flux-managed.yaml"
helm template kyverno-policies "$CHART" --show-only templates/exceptions/kagent-workers.yaml > "$TMP/exception.yaml"

# deployment <file> <namespace> <pod label key>
deployment() {
  cat > "$TMP/$1.yaml" << EOF
apiVersion: apps/v1
kind: Deployment
metadata:
  name: kagent-default-deployment
  namespace: $2
spec:
  replicas: 1
  selector: {matchLabels: {$3: kagent-default}}
  template:
    metadata: {labels: {$3: kagent-default}}
    spec:
      containers:
        - name: ateom
          image: registry.example/proxy-ghcr/example/worker@sha256:0000000000000000000000000000000000000000000000000000000000000000
EOF
}
deployment worker organization-agent-worker-pool-acme ate.dev/worker-pool
deployment other organization-agent-worker-pool-acme app
deployment elsewhere example ate.dev/worker-pool
deployment orgsown organization-agent-worker-pool-x ate.dev/worker-pool

failed=0
# expect <case> <refused|admitted> <policy> <deployment> [kyverno args]
expect() {
  local name="$1" want="$2" policy="$3" file="$4" got=""
  shift 4
  kyverno apply "$TMP/$policy.yaml" --resource "$TMP/$file.yaml" "$@" > "$TMP/out" 2>&1 || true
  case "$(grep -oE 'fail: [0-9]+' "$TMP/out" || true)" in
    "fail: 0") got=admitted ;;
    "fail: "*) got=refused ;;
    *) got="no verdict" ;;
  esac
  if [ "$got" = "$want" ]; then
    echo "  ok    $name $policy: $got"
  else
    echo "  FAIL  $name $policy: $got, want $want"
    sed 's/^/        /' "$TMP/out"
    failed=1
  fi
}
for policy in probes-present flux-managed; do
  expect "K1 the worker without the exception" refused "$policy" worker
  expect "K2 the worker" admitted "$policy" worker --exception "$TMP/exception.yaml"
  expect "K3 another Deployment in the workers' namespace" refused "$policy" other --exception "$TMP/exception.yaml"
  expect "K3 the worker's label in another namespace" refused "$policy" elsewhere --exception "$TMP/exception.yaml"
  expect "K3 the worker's label in an Organization's own namespace" refused "$policy" orgsown --exception "$TMP/exception.yaml"
done
[ "$failed" = 0 ] || { echo "FAIL: kagent-workers-exception"; exit 1; }
echo "PASS: kagent-workers-exception"
