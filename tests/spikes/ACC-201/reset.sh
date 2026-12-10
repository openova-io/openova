#!/usr/bin/env bash
# Remove recordings and the ran log of a previous run.
export KUBECONFIG=/home/openova/.cache/ns-scratch/empty-kubeconfig
set -euo pipefail
R=/home/openova/.cache/ns-scratch/ACC-201-run
rm -f "$R"/rec/screen-* "$R"/rec/typescript-* "$R/home/ran.log" "$R/manifest.json"
ls -la "$R/rec" "$R/home"
