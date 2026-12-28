#!/usr/bin/env bash
# agent-workers-update.sh - how the policy agent-workers-only judges an update
# (SEC-636). The Kyverno CLI gives a policy no old object, so each case holds the
# object it replaces under the field old, and the render reads oldObject there
# (as tests/decision-admission.sh does).
#
#   U1 a worker of an older release may be scaled down and lose a finalizer
#      after the release's digest moved, and a Job from before the policy may end;
#   U2 an update that brings another image, or takes the worker's label away, is
#      refused.
#
# Usage: bash agent-workers-update.sh [<chart>]
#   With no argument a missing kyverno is an error; with the chart (the workflow
#   Chart tests (PR), which has no kyverno) it is one SKIP line, exit 0.
#
# Exit code: 0 pass. 1 a check failed. 2 kyverno is missing.
set -euo pipefail
export LC_ALL=C

CHART="${1:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}"
if ! command -v kyverno > /dev/null; then
  if [ "$#" -gt 0 ]; then echo "SKIP agent-workers-update: no kyverno on the PATH"; exit 0; fi
  echo "agent-workers-update: kyverno is not on the PATH" >&2
  exit 2
fi
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
helm template kyverno-policies "$CHART" --show-only templates/baseline/28-agent-workers-only.yaml |
  sed -e 's/oldObject != null/has(object.old)/g' -e 's/oldObject\./object.old./g' > "$TMP/policy.yaml"
if grep -q oldObject "$TMP/policy.yaml"; then echo "FAIL: agent-workers-update: an oldObject was not replaced" >&2; exit 1; fi

older="{serviceAccountName: kagent-default, containers: [{name: ateom, image: 'registry.example/worker@sha256:$(printf '1%.0s' {1..64})'}]}"
other="{serviceAccountName: kagent-default, containers: [{name: ateom, image: 'registry.example/worker@sha256:$(printf '2%.0s' {1..64})'}]}"
label="{ate.dev/worker-pool: kagent-default}"
meta="namespace: organization-agent-worker-pool-acme"

failed=0
# expect <case> <refused|admitted>: the object is read from standard input.
expect() {
  local got="no verdict"
  cat > "$TMP/object.yaml"
  kyverno apply "$TMP/policy.yaml" --resource "$TMP/object.yaml" > "$TMP/out" 2>&1 || true
  if grep -qE '^pass: 1, fail: 0, warn: 0, error: 0' "$TMP/out"; then got=admitted; fi
  if grep -qE '^pass: 0, fail: 1, warn: 0, error: 0' "$TMP/out"; then got=refused; fi
  if [ "$got" = "$2" ]; then
    echo "  ok    $1: $got"
  else
    echo "  FAIL  $1: $got, want $2"
    sed 's/^/        /' "$TMP/out"
    failed=1
  fi
}
expect "U1 an older ReplicaSet scaled down" admitted << EOF
apiVersion: apps/v1
kind: ReplicaSet
metadata: {name: a, $meta}
spec: {replicas: 0, selector: {matchLabels: $label}, template: {metadata: {labels: $label}, spec: $older}}
old: {metadata: {name: a}, spec: {replicas: 1, selector: {matchLabels: $label}, template: {metadata: {labels: $label}, spec: $older}}}
EOF
expect "U1 an older Pod loses its finalizer" admitted << EOF
apiVersion: v1
kind: Pod
metadata: {name: b, $meta, labels: $label}
spec: $older
old: {metadata: {name: b, labels: $label, finalizers: [example.org/a]}, spec: $older}
EOF
expect "U1 a Job from before the policy ends" admitted << EOF
apiVersion: batch/v1
kind: Job
metadata: {name: c, $meta}
spec: {template: {spec: $older}}
old: {metadata: {name: c, finalizers: [example.org/a]}, spec: {template: {spec: $older}}}
EOF
expect "U2 a Pod brings another image" refused << EOF
apiVersion: v1
kind: Pod
metadata: {name: d, $meta, labels: $label}
spec: $other
old: {metadata: {name: d, labels: $label}, spec: $older}
EOF
expect "U2 a Pod loses the worker's label" refused << EOF
apiVersion: v1
kind: Pod
metadata: {name: e, $meta}
spec: $older
old: {metadata: {name: e, labels: $label}, spec: $older}
EOF
expect "U2 a Deployment brings another image" refused << EOF
apiVersion: apps/v1
kind: Deployment
metadata: {name: f, $meta}
spec: {selector: {matchLabels: $label}, template: {metadata: {labels: $label}, spec: $other}}
old: {metadata: {name: f}, spec: {template: {metadata: {labels: $label}, spec: $older}}}
EOF
[ "$failed" = 0 ] || { echo "FAIL: agent-workers-update"; exit 1; }
echo "PASS: agent-workers-update"
