#!/usr/bin/env bash
# ACC-201 spike: pull the upstream guacd 1.6.0 image by digest into a private podman store.
export KUBECONFIG=/home/openova/.cache/ns-scratch/empty-kubeconfig
set -euo pipefail
R=/home/openova/.cache/ns-scratch/ACC-201-run
RR=/home/openova/.cache/ns-scratch/a2r
mkdir -p "$R/store" "$RR" "$R/rec" "$R/home" "$R/ssh"
touch "$R/KEEP"
P=(podman --root "$R/store" --runroot "$RR" --storage-driver vfs)
"${P[@]}" pull docker.io/guacamole/guacd@sha256:8974eaa9ba32f713daf311e7cc8cd7e4cdfba1edea39eed75524e78ef4b08f4f 2>&1 | tail -3
"${P[@]}" images --digests
IMG=docker.io/guacamole/guacd@sha256:8974eaa9ba32f713daf311e7cc8cd7e4cdfba1edea39eed75524e78ef4b08f4f
echo "--- guacenc / guaclog in the image?"
"${P[@]}" run --rm --entrypoint /bin/sh "$IMG" -c 'ls -l /opt/guacamole/bin 2>/dev/null; command -v guacenc guaclog guacd; id' 2>&1 | head -20
du -sh "$R/store"
