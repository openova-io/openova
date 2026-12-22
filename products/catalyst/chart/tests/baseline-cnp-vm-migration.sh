#!/usr/bin/env bash
# bp-catalyst-platform — catalyst-api may reach the migration controller.
#
# GET /api/v1/migration/source-providers/{name}/machines of catalyst-api calls
# vm-migration-controller.vm-migration-system.svc:8080
# (internal/migration/machines.go). The policy baseline-default-deny names that
# namespace in no other rule, so without a rule of its own the call is dropped
# and the route answers 503 or 504.
#
# Cases:
#   1. the policy has one egress rule to the controller Pods of bp-vm-migration
#      in namespace vm-migration-system, and names that namespace nowhere else
#   2. that rule opens port 8080 over TCP and nothing else
#
# yq expressions use plain index access only (chart tests run under yq v4.44.3,
# .github/workflows/chart-tests-pr.yaml); the render is one document.

set -euo pipefail

chart_dir="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
helm dependency build --skip-refresh "$chart_dir" > /dev/null

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

fail() { echo "FAIL: $1" >&2; exit 1; }

helm template smoke "$chart_dir" --show-only templates/network-policies/baseline-catalyst-system.yaml > "$tmp/cnp.yaml"
[ "$(yq '.metadata.name' "$tmp/cnp.yaml")" = "baseline-default-deny" ] || fail "the template renders no policy baseline-default-deny"

rule='.spec.egress[] | select(.toEndpoints[0].matchLabels["k8s:io.kubernetes.pod.namespace"] == "vm-migration-system")'

echo "[vm-migration] Case 1: one egress rule names the migration controller's Pods"
[ "$(yq "[$rule] | length" "$tmp/cnp.yaml")" = "1" ] || fail "baseline-default-deny has $(yq "[$rule] | length" "$tmp/cnp.yaml") egress rules to namespace vm-migration-system, want 1"
[ "$(yq "$rule | .toEndpoints | length" "$tmp/cnp.yaml")" = "1" ] || fail "the rule has more than one peer"
[ "$(yq "$rule | .toEndpoints[0].matchLabels[\"k8s:app.kubernetes.io/name\"]" "$tmp/cnp.yaml")" = "bp-vm-migration" ] || fail "the rule does not name the Pods of bp-vm-migration"
[ "$(yq "$rule | .toEndpoints[0].matchLabels[\"k8s:app.kubernetes.io/component\"]" "$tmp/cnp.yaml")" = "controller" ] || fail "the rule does not name the controller Pods alone"
[ "$(yq '... comments=""' "$tmp/cnp.yaml" | grep -c 'vm-migration-system')" = "1" ] || fail "the policy names vm-migration-system outside that rule"

echo "[vm-migration] Case 2: it opens port 8080 over TCP only"
[ "$(yq "$rule | .toPorts | length" "$tmp/cnp.yaml")" = "1" ] || fail "the rule has not exactly one toPorts entry"
[ "$(yq "$rule | .toPorts[0].ports | length" "$tmp/cnp.yaml")" = "1" ] || fail "the rule opens more than one port"
[ "$(yq "$rule | .toPorts[0].ports[0].port" "$tmp/cnp.yaml")" = "8080" ] || fail "the rule does not open port 8080"
[ "$(yq "$rule | .toPorts[0].ports[0].protocol" "$tmp/cnp.yaml")" = "TCP" ] || fail "the rule does not open TCP"

echo "PASS: catalyst-api may reach the migration controller on port 8080"
