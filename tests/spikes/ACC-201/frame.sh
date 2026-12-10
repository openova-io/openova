#!/usr/bin/env bash
# Render frames of the scripted recordings headless and print seconds and memory per frame.
export KUBECONFIG=/home/openova/.cache/ns-scratch/empty-kubeconfig
set -euo pipefail
R=/home/openova/.cache/ns-scratch/ACC-201-run
WT=/home/openova/.cache/ns-scratch/ACC-201
mkdir -p "$R/frame/out"
cd "$R/frame"
/usr/bin/time -v node "$R/frame/frame.mjs" \
  /home/openova/repos/openova/tests/e2e/playwright/node_modules/playwright-core \
  "$WT/core/controllers/access/web/guacamole-common-js/all.min.js" \
  "$R/rec" "$R/frame/out" \
  screen-11:5,end screen-21:1,30,60,end screen-21:end screen-21:45 2>&1 | grep -v '^\s*\(Page size\|Exit status\|Swaps\|File system\|Socket\|Signals\|Average\|Major\|Minor\|Voluntary\|Involuntary\|Percent\)'
ls -la "$R/frame/out"
