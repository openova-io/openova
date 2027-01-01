#!/usr/bin/env bash
# build.sh <folder> : makes the machine image from the pinned packages of packages.lock and puts
# into <folder>: image.qcow2, packages.list, files.list (every file with its mode, owner and sum).
# Needs no root and no account anywhere. README.md says how to use it.
set -euo pipefail
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
[ $# = 1 ] || { echo "usage: build.sh <folder>" >&2; exit 2; }
need qemu-system-aarch64 qemu-img ssh ssh-keygen curl xz go mkfs.ext4
mkdir -p "$1"; OUT=$(cd "$1" && pwd)
WORK=$(mktemp -d "$OUT/build.XXXXXX"); trap 'end_machine; rm -rf "$WORK"' EXIT

say "fetching $(grep -vc '^#' "$RECIPE/packages.lock") packages"
mkdir -p "$WORK/in/packages"
declare -A NAMES
while read -r sum path; do
  while [ "$(jobs -rp | wc -l)" -ge 8 ]; do wait -n || die "a package was not fetched"; done
  fetch "$sum" "$path" &
  NAMES[$sum]=${path##*/}
done < <(grep -v '^#' "$RECIPE/packages.lock")
while [ -n "$(jobs -rp)" ]; do wait -n || die "a package was not fetched"; done
for sum in "${!NAMES[@]}"; do cp "$CACHE/$sum" "$WORK/in/packages/${NAMES[$sum]}" || die "not fetched: ${NAMES[$sum]}"; done
fetch_builder

cp -R "$RECIPE/." "$WORK/in/"
(cd "$HERE/machine-start" && CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -buildvcs=false -ldflags '-s -w -buildid=' -o "$WORK/in/machine-start" .)
disk_of "$WORK/in" "$WORK/in.raw" 3072
rm -r "$WORK/in"

say "starting the machine that builds"
new_key
truncate -s "${IMAGE_MIB}M" "$WORK/image.raw"
truncate -s 4G "$WORK/room.raw"
start_builder -drive "if=none,id=image,file=$WORK/image.raw,format=raw,cache=unsafe,discard=unmap,detect-zeroes=unmap" -device virtio-blk-pci,drive=image,serial=image \
  -drive "if=none,id=in,file=$WORK/in.raw,format=raw,readonly=on" -device virtio-blk-pci,drive=in,serial=in \
  -drive "if=none,id=room,file=$WORK/room.raw,format=raw,cache=unsafe" -device virtio-blk-pci,drive=room,serial=room
in_vm "mkdir -p /mnt/in && mount -o ro /dev/disk/by-id/virtio-in /mnt/in && env SKIP='${SKIP:-}' bash /mnt/in/inside.sh" < /dev/null >&2 || die "inside the machine that builds"
in_vm 'cat /mnt/room/packages.list' > "$OUT/packages.list"
in_vm 'cat /mnt/room/files.list' > "$OUT/files.list"
in_vm 'systemctl poweroff' || true
wait_off 300 || say "the machine that builds was ended by hand; its disks were already written"

say "writing the image"
qemu-img convert -O qcow2 -c -o compat=1.1 "$WORK/image.raw" "$OUT/image.qcow2"
qemu-img check -q "$OUT/image.qcow2"
say "BUILD OK $(sum_of "$OUT/image.qcow2") image.qcow2, $(stat -c %s "$OUT/image.qcow2") bytes, $(wc -l < "$OUT/packages.list") packages"
