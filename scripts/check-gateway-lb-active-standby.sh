#!/usr/bin/env bash
# check-gateway-lb-active-standby.sh — the reference cloud's module holds no
# member of its gateway and console balancers, and no secondary weight.
#
# The ruling (CLD-G12): which region serves is decided inside the platform
# (Gateway API routes, the secondary edge of kit slot 13e, ADR-0015 placement),
# not at the balancer. Since NET-184 every region has its own gateway and
# console balancer, and the region's in-Sovereign cloud controller (kit slot
# 55c, cmd/cloud-controller) is the one writer of its members: that region's
# edge nodes only. The module forgets the members it once held (`removed`
# blocks with destroy = false; tests/multi_region.tftest.hcl holds them).
#
# #6837 asked for weight 0 on the secondary region's members. It never took
# effect: the huaweicloud provider drops a 0 weight (utils.ValueIgnoreEmpty on
# create and update) and the cloud applies 1. This guard therefore fails when
#   1. infra/providers/huawei/main.tf declares a balancer member resource again;
#   2. the deleted variable secondary_region_lb_weight is back.
#
# The name of the file is the name of #6837's guard, kept so its workflow, its
# path filters and the provider-leak baseline keep pointing at it.
#
# Usage: check-gateway-lb-active-standby.sh [main.tf [variables.tf]]
#        check-gateway-lb-active-standby.sh --self-test
set -euo pipefail
# The module and the resource-type prefix of its balancer, named once.
mod=infra/providers/huawei res=huaweicloud_elb

if [[ "${1:-}" == "--self-test" ]]; then
  self="$0"
  tf="$mod/main.tf"
  vars="$mod/variables.tf"
  tmp=$(mktemp -d)
  trap 'rm -rf "$tmp"' EXIT
  bad=0
  expect() { # expect <pass|fail> <label> <main.tf> <variables.tf>
    if bash "$self" "$3" "$4" > "$tmp/out.txt" 2>&1; then got=pass; else got=fail; fi
    if [[ "$got" == "$1" ]]; then echo "  self-test ok: $2 -> $got"; else
      echo "SELF-TEST FAILED: $2 -> $got, expected $1"; cat "$tmp/out.txt"; bad=1; fi
  }
  expect pass "the tree as it is" "$tf" "$vars"
  { cat "$tf"; printf '\nresource "%s_member" "https" {\n  pool_id = %s_pool.https[0].id\n  weight  = 1\n}\n' "$res" "$res"; } > "$tmp/m-member.tf"
  expect fail "a member resource put back" "$tmp/m-member.tf" "$vars"
  { cat "$vars"; printf '\nvariable "secondary_region_lb_weight" {\n  type    = number\n  default = 1\n}\n'; } > "$tmp/v-secondary.tf"
  expect fail "the secondary weight variable is back" "$tf" "$tmp/v-secondary.tf"
  [[ $bad -eq 0 ]] || exit 1
  echo "self-test ok — the guard passes the tree and rejects every mutant"
  exit 0
fi

TF="${1:-$mod/main.tf}"
VARS="${2:-$mod/variables.tf}"
fail=0

for f in "$TF" "$VARS"; do
  [[ -f "$f" ]] || { echo "FAIL: $f not found"; exit 1; }
done

# --- 1. no balancer member resource: the region's cloud controller writes them
if grep -nE "^resource \"${res}_member\" \"" "$TF"; then
  echo "FAIL: $TF declares a balancer member above — NET-184: the region's cloud controller (kit slot 55c) is the one writer of the members"
  fail=1
else
  echo "  ok: no balancer member resource in $TF"
fi

# --- 2. the deleted secondary weight variable stays deleted
if grep -qE '^variable "secondary_region_lb_weight"' "$VARS"; then
  echo "FAIL: variable secondary_region_lb_weight is declared in $VARS — NET-184 deleted it: each region's balancer has only that region's members"
  fail=1
else
  echo "  ok: no secondary weight variable"
fi

if [[ $fail -ne 0 ]]; then
  echo "FAILED — the module declares a balancer member or the secondary weight variable again."
  exit 1
fi
echo "PASS — the module holds no balancer member and no secondary weight variable."
