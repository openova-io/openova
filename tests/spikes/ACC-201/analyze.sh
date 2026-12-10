#!/usr/bin/env bash
export KUBECONFIG=/home/openova/.cache/ns-scratch/empty-kubeconfig
set -euo pipefail
R=/home/openova/.cache/ns-scratch/ACC-201-run
cd "$R/harness"
gofmt -w . ; go vet ./... && go build -o "$R/harness.bin" .
"$R/harness.bin" analyze "$R"
