#!/usr/bin/env bash
# Build the harness, start the environment, run the scripted sessions (or the stress one), stop.
# Usage: drive.sh drive|stress
export KUBECONFIG=/home/openova/.cache/ns-scratch/empty-kubeconfig
set -euo pipefail
R=/home/openova/.cache/ns-scratch/ACC-201-run
cd "$R/harness"
go vet ./... && go build -o "$R/harness.bin" .
bash "$R/env.sh" start
trap 'bash "$R/env.sh" stop' EXIT
sleep 2
"$R/harness.bin" "${1:-drive}" "$R"
sleep 2
podman --root "$R/store" --runroot /home/openova/.cache/ns-scratch/a2r --storage-driver vfs logs acc201-guacd 2>&1 | grep -v CNI | tail -15
ls -la "$R/rec"
