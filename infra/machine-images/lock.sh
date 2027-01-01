#!/usr/bin/env bash
# lock.sh : resolves packages.txt to packages.lock, against the publisher's repositories as they
# are today. Run it to take newer packages; a build never runs it. Prints the new lock on stdout.
#
# A line of the lock: <sha256 of the package file>  <path below a mirror>
# The signature of each file was checked here against the pinned key; the build checks the sum
# and the signature of each again.
set -euo pipefail
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
need qemu-system-aarch64 ssh ssh-keygen curl xz mkfs.ext4
WORK=$(mktemp -d "${TMPDIR:-$HERE}/lock.XXXXXX"); trap 'end_machine; rm -rf "$WORK"' EXIT

fetch_builder
new_key
mkdir "$WORK/room"
cp "$RECIPE/recipe.env" "$RECIPE/packages.txt" "$RECIPE/RPM-GPG-KEY-openEuler" "$WORK/room/"
disk_of "$WORK/room" "$WORK/room.raw" 8192
BUILDER_NET=,restrict=off start_builder -drive "if=none,id=room,file=$WORK/room.raw,format=raw,cache=unsafe" -device virtio-blk-pci,drive=room,serial=room
say "resolving $(grep -c '^[a-zA-Z]' "$RECIPE/packages.txt") names"
in_vm 'mount /dev/disk/by-id/virtio-room /mnt && cat > /mnt/inside.sh && bash /mnt/inside.sh < /dev/null' << 'INSIDE' > "$WORK/lock"
set -euo pipefail
cd /mnt; . ./recipe.env; exec 3>&1 1>&2
mkdir repos
for r in OS everything update; do
  { printf '[%s]\nname=%s\nenabled=1\ngpgcheck=1\ngpgkey=file:///mnt/RPM-GPG-KEY-openEuler\nbaseurl=' $r $r
    for m in $MIRRORS; do printf '%s ' "$m/$RELEASE/$r/$ARCH/"; done; echo; } > repos/$r.repo
done
D=(dnf -y -q --installroot=/mnt/root --releasever="$RELEASE" --setopt=reposdir=/mnt/repos --setopt=install_weak_deps=False
   --setopt=cachedir=/mnt/cache --setopt=retries=20 --setopt=timeout=60)
mapfile -t names < <(grep '^[a-zA-Z]' packages.txt)
"${D[@]}" install --downloadonly --downloaddir=/mnt/rpms "${names[@]}"
"${D[@]}" repoquery --location | sed -E "s|^https?://.*/($RELEASE/)|\1|" | LC_ALL=C sort -u > /mnt/where
declare -A WHERE; while read -r w; do WHERE[${w##*/}]=$w; done < /mnt/where
mkdir /mnt/keys; rpmkeys --dbpath /mnt/keys --import RPM-GPG-KEY-openEuler
for f in /mnt/rpms/*.rpm; do
  rpmkeys --dbpath /mnt/keys --define '_pkgverify_level all' --checksig "$f" > /mnt/checked || { cat /mnt/checked; exit 1; }
  w=${WHERE[${f##*/}]:-}
  [ -n "$w" ] || { echo "no place known for $f"; exit 1; }
  echo "$(sha256sum < "$f" | cut -d' ' -f1)  $w" >&3
done
INSIDE
[ -s "$WORK/lock" ] || die "nothing was resolved"
echo "# Written by infra/machine-images/lock.sh from packages.txt: $(wc -l < "$WORK/lock") packages, each signed with the pinned key."
LC_ALL=C sort -k2 "$WORK/lock"
say "LOCK OK"
