#!/usr/bin/env bash
# ACC-201 spike environment: a private sshd on 127.0.0.1:22201 that runs a sandboxed bash,
# and upstream guacd 1.6.0 on 127.0.0.1:14822 writing recordings to $R/rec.
# Usage: env.sh start | stop
export KUBECONFIG=/home/openova/.cache/ns-scratch/empty-kubeconfig
set -euo pipefail
R=/home/openova/.cache/ns-scratch/ACC-201-run
P=(podman --root "$R/store" --runroot /home/openova/.cache/ns-scratch/a2r --storage-driver vfs)
IMG=docker.io/guacamole/guacd@sha256:8974eaa9ba32f713daf311e7cc8cd7e4cdfba1edea39eed75524e78ef4b08f4f
S="$R/ssh"
H="$R/home"
case "${1:-}" in
start)
  mkdir -p "$S" "$H" "$R/bin" "$R/rec"
  [ -f "$S/host_ed25519" ] || ssh-keygen -q -t ed25519 -N '' -f "$S/host_ed25519"
  [ -f "$S/client_rsa" ] || ssh-keygen -q -t rsa -b 2048 -m PEM -N '' -f "$S/client_rsa"
  cp "$S/client_rsa.pub" "$S/authorized_keys"
  chmod 600 "$S/authorized_keys"
  # Sandbox PATH: a few real read-only tools plus stubs for every command a listed behaviour uses.
  for t in ls cat grep head tail wc sleep mkdir touch date sed tr sort seq; do
    ln -sf "/usr/bin/$t" "$R/bin/$t"
  done
  for t in truncate shred systemctl useradd usermod scp rsync kubectl crontab curl wget nc iptables passwd; do
    printf '#!/bin/sh\necho "[sandbox stub] %s $*"\n' "$t" > "$R/bin/$t"
    chmod 755 "$R/bin/$t"
  done
  cat "$R/sandbox/rc.bash" > "$H/.rc.bash"
  printf 'Port 22201\nListenAddress 127.0.0.1\nHostKey %s\nPidFile %s\nAuthorizedKeysFile %s\nUsePAM no\nStrictModes no\nPasswordAuthentication no\nKbdInteractiveAuthentication no\nPubkeyAuthentication yes\nPermitTTY yes\nAllowUsers %s\nForceCommand /usr/bin/env -i HOME=%s TERM=xterm PATH=%s LANG=C.UTF-8 /bin/bash --noprofile --rcfile %s -i\n' \
    "$S/host_ed25519" "$S/sshd.pid" "$S/authorized_keys" "$(id -un)" "$H" "$R/bin" "$H/.rc.bash" > "$S/sshd_config"
  /usr/sbin/sshd -f "$S/sshd_config" -E "$S/sshd.log"
  "${P[@]}" run -d --name acc201-guacd --network=host --user 0:0 -v "$R/rec:/rec" \
    --entrypoint /opt/guacamole/sbin/guacd "$IMG" -b 127.0.0.1 -l 14822 -f -L info 2>&1 | grep -v CNI
  echo "sshd pid $(cat "$S/sshd.pid")"
  ;;
stop)
  if [ -f "$S/sshd.pid" ]; then kill "$(cat "$S/sshd.pid")" || true; rm -f "$S/sshd.pid"; fi
  "${P[@]}" rm -f -v acc201-guacd 2>&1 | grep -v CNI || true
  ;;
*) echo "usage: env.sh start|stop"; exit 2 ;;
esac
