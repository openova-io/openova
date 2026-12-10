#!/usr/bin/env bash
export KUBECONFIG=/home/openova/.cache/ns-scratch/empty-kubeconfig
set -uo pipefail
R=/home/openova/.cache/ns-scratch/ACC-201-run
P=(podman --root "$R/store" --runroot /home/openova/.cache/ns-scratch/a2r --storage-driver vfs)
IMG=docker.io/guacamole/guacd@sha256:8974eaa9ba32f713daf311e7cc8cd7e4cdfba1edea39eed75524e78ef4b08f4f
"${P[@]}" run --rm --entrypoint /bin/sh "$IMG" -c 'ls /opt/guacamole/sbin /opt/guacamole/lib 2>&1 | head -30; find / -name "guacenc*" -o -name "guaclog*" 2>/dev/null | head; /opt/guacamole/sbin/guacd -v 2>&1 | head -2' 2>&1 | grep -v CNI
"${P[@]}" image inspect "$IMG" --format '{{.Config.Entrypoint}} {{.Config.Cmd}} {{.Config.User}} {{.Config.ExposedPorts}}' 2>&1 | grep -v CNI
