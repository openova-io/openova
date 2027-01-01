# shellcheck shell=bash
# What lock.sh, build.sh and trial.sh share: the pinned inputs and one emulated arm64 machine.
# Sourced, never run. No root, no hardware virtualisation and no cloud account is needed.
#
# The caller sets WORK (an empty folder of its own) and calls `trap end_machine EXIT` or more.
# MACHINE_IMAGE_CACHE (default: ~/.cache/machine-images) keeps the downloads between runs; every
# file is checked against its pin each time it is used, so the cache is not trusted.

HERE=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
RECIPE=$HERE/${RECIPE_NAME:=openeuler-24.03-arm64}
CACHE=${MACHINE_IMAGE_CACHE:-$HOME/.cache/machine-images}
# shellcheck source=openeuler-24.03-arm64/recipe.env
. "$RECIPE/recipe.env"
VM=0 PORT=0 LOGIN=root

say() { echo "[$(date -u +%H:%M:%S)] $*" >&2; }
die() { say "FAILED: $*"; exit 1; }

need() {
  local t missing=()
  for t in "$@"; do command -v "$t" > /dev/null || missing+=("$t"); done
  [ ${#missing[@]} = 0 ] || { echo "missing on this machine: ${missing[*]} (infra/machine-images/README.md names the packages)" >&2; exit 2; }
}

sum_of() { sha256sum < "$1" | cut -d' ' -f1; }

# fetch <sha256> <path below a mirror> : the checked file is in the cache afterwards. A transfer
# that was cut goes on at the next mirror; a file with another sum is thrown away.
fetch() {
  local sum=$1 path=$2 file=$CACHE/$1 n=0 mirrors
  read -ra mirrors <<< "$MIRRORS"
  mkdir -p "$CACHE"
  until [ -e "$file" ] && [ "$(sum_of "$file")" = "$sum" ]; do
    rm -f "$file"
    n=$((n + 1)); [ $n -le 12 ] || { say "not fetched with its pinned sum: $path"; return 1; }
    curl -sSfL -m 1800 --speed-limit 50000 --speed-time 30 -C - -o "$file.part" "${mirrors[(n - 1) % ${#mirrors[@]}]}/$path" || { [ $((n % 4)) != 0 ] || rm -f "$file.part"; continue; }
    mv "$file.part" "$file"
  done
}

# The machine that builds is the distribution's own ready image. Nothing of it goes into ours: it
# only runs the distribution's programs. Its publisher gives a sum for it and no signature.
fetch_builder() {
  fetch "$BUILDER_SHA256" "$BUILDER_PATH" || die "the machine that builds was not fetched"
  xz -dc -T0 "$CACHE/$BUILDER_SHA256" > "$WORK/builder.qcow2"
}

firmware() {
  local f
  for f in "${QEMU_AAVMF_CODE:-}" /usr/share/AAVMF/AAVMF_CODE.no-secboot.fd /usr/share/AAVMF/AAVMF_CODE.fd; do [ -s "$f" ] && break; done
  CODE=$f
  for f in "${QEMU_AAVMF_VARS:-}" /usr/share/AAVMF/AAVMF_VARS.fd; do [ -s "$f" ] && break; done
  VARS=$f
  [ -s "$CODE" ] && [ -s "$VARS" ] || die "no arm64 firmware (package qemu-efi-aarch64)"
}

# disk_of <folder> <file> <MiB> : a disk that holds the folder. The machine that builds has no
# tar, but it can mount a disk.
disk_of() { truncate -s "$3M" "$2" && mkfs.ext4 -q -m 0 -d "$1" "$2"; }

# emulate <name> <arguments...> : starts the emulator; its serial line is $WORK/<name>.console.
emulate() {
  local name=$1; shift
  : > "$WORK/$name.console"
  qemu-system-aarch64 -machine virt -accel tcg,thread=multi -cpu cortex-a76 -smp "${VM_CPUS:-8}" -m "${VM_MEMORY:-6G}" \
    -display none -monitor none -serial "file:$WORK/$name.console" -device virtio-rng-pci -global virtio-net-pci.romfile= "$@" &
  VM=$!
}

# from_firmware <name> : the arguments of a start as a real server starts, with firmware
# variables that belong to <name>: empty at its first start, kept for its second.
from_firmware() {
  firmware
  [ -e "$WORK/$1.vars" ] || cp "$VARS" "$WORK/$1.vars"
  BOOT=(-drive "if=pflash,format=raw,readonly=on,file=$CODE" -drive "if=pflash,format=raw,file=$WORK/$1.vars")
}

free_port() { PORT=$((20000 + RANDOM % 20000)); }

SSH=(-o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR -o ConnectTimeout=20 -o BatchMode=yes)
new_key() { ssh-keygen -q -t ed25519 -N '' -C throw-away -f "$WORK/key"; }
in_vm() { ssh "${SSH[@]}" -i "$WORK/key" -p "$PORT" "$LOGIN@127.0.0.1" "$@"; }

running() { [ "$VM" != 0 ] && kill -0 "$VM" 2> /dev/null; }
wait_login() { # <seconds>
  local end=$((SECONDS + $1))
  while [ $SECONDS -lt $end ] && running; do in_vm true 2> /dev/null && return 0; sleep 4; done
  return 1
}
wait_off() { # <seconds>
  local end=$((SECONDS + $1))
  while running; do [ $SECONDS -lt $end ] || { end_machine; return 1; }; sleep 2; done
  VM=0
}
end_machine() { if running; then kill "$VM" || true; wait "$VM" 2> /dev/null || true; fi; VM=0; }

# start_builder [arguments...] : the builder with a throw-away login that goes in through the
# firmware tables (a systemd credential). Its disk is never written: snapshot=on.
start_builder() {
  free_port; from_firmware builder
  emulate builder "${BOOT[@]}" -drive "if=none,id=d0,file=$WORK/builder.qcow2,format=qcow2,snapshot=on,cache=unsafe" -device virtio-blk-pci,drive=d0 \
    -netdev "user,id=n0,hostfwd=tcp:127.0.0.1:$PORT-:22${BUILDER_NET:-,restrict=on}" -device virtio-net-pci,netdev=n0 \
    -smbios "type=11,value=io.systemd.credential.binary:ssh.authorized_keys.root=$(base64 -w0 < "$WORK/key.pub")" "$@"
  LOGIN=root; wait_login 900 || { tail -c 2000 "$WORK/builder.console" >&2; die "no login into the machine that builds"; }
}
