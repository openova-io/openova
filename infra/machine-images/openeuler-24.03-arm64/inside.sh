#!/usr/bin/env bash
# inside.sh : runs as root inside the machine that builds, started by ../build.sh. That machine
# has no network. It puts our image together on the empty disk "image" from the packages and
# the steps on the disk "in", where this file lies too.
#
# SKIP="<step> ..." leaves steps out. Only ../prove.sh does that, to show that each trial start
# fails without the step it is there for.
set -Eeuo pipefail
cd "$(dirname "$0")"
. ./recipe.env
export SOURCE_DATE_EPOCH LC_ALL=C
SKIP=${SKIP:-}
export -n SKIP # a program of the distribution (lsinitrd) uses a variable of this name
R=/mnt/image
say() { echo "[inside $(cut -d. -f1 /proc/uptime)s] $*"; }
trap 'say "FAILED at line $LINENO"' ERR

say "the disk"
DISK=$(readlink -f /dev/disk/by-id/virtio-image)
sfdisk -q "$DISK" << EOF
label: gpt
label-id: $DISK_ID
start=1MiB, size=512MiB, type=U, uuid=$EFI_PARTITION_ID, name=efi
type=L, uuid=$ROOT_PARTITION_ID, name=root
EOF
udevadm settle
# GRUB reads the file system: only what it knows is switched on.
mkfs.ext4 -q -L root -U "$ROOT_FS_ID" -O '^metadata_csum_seed,^orphan_file' -E "hash_seed=$ROOT_FS_ID,lazy_itable_init=0,lazy_journal_init=0" "${DISK}2" 2>&1 ||
  mkfs.ext4 -q -L root -U "$ROOT_FS_ID" -E "hash_seed=$ROOT_FS_ID,lazy_itable_init=0,lazy_journal_init=0" "${DISK}2"
udevadm settle
mkdir -p $R /mnt/room /run/keys-of-rpm
mount "${DISK}2" $R
mkdir -p $R/boot/efi $R/proc $R/sys $R/dev $R/run
mkfs.ext4 -q /dev/disk/by-id/virtio-room && mount /dev/disk/by-id/virtio-room /mnt/room
mount -t proc proc $R/proc; mount -t sysfs sys $R/sys; mount --rbind /dev $R/dev; mount --make-rslave $R/dev; mount -t tmpfs run $R/run

say "the packages and their signatures"
P=/mnt/in/packages
gpg --show-keys --with-colons RPM-GPG-KEY-openEuler 2> /dev/null | awk -F: '$1 == "fpr" { print $10; exit }' | grep -qx "$KEY_FINGERPRINT"
signed() { rpmkeys --dbpath "$1" --define '_pkgverify_level all' --checksig $P/*.rpm > /run/signatures 2>&1; }
# The check is shown to refuse first: a key store without the key takes no package.
rpmkeys --dbpath /run/keys-of-rpm --initdb 2> /dev/null || true
if signed /run/keys-of-rpm; then say "a package passes without the key"; exit 1; fi
rpmkeys --dbpath /run/keys-of-rpm --import RPM-GPG-KEY-openEuler
signed /run/keys-of-rpm || { grep -v 'signatures OK$' /run/signatures; exit 1; }
say "$(grep -c 'signatures OK$' /run/signatures) of $(find $P -name '*.rpm' | wc -l) packages are signed by $KEY_FINGERPRINT"

# File by file: a copy of the folders would give /etc and / the modes of the checkout.
copy_steps() {
  local s f mode
  : > /run/cmdline
  for s in steps/*/; do
    s=$(basename "$s")
    case " $SKIP " in *" $s "*) say "step left out: $s"; continue ;; esac
    [ ! -d "steps/$s/root" ] || while IFS= read -r -d '' f; do
      mode=0644; [ ! -x "$f" ] || mode=0755
      install -D -m $mode "$f" "$R/${f#steps/*/root/}"
    done < <(find "steps/$s/root" -type f -print0 | sort -z)
    [ ! -e "steps/$s/cmdline" ] || grep -v '^#' "steps/$s/cmdline" >> /run/cmdline
  done
}

say "installing"
rpmkeys --root $R --import RPM-GPG-KEY-openEuler
put_in() { rpm --root $R --define '_pkgverify_level all' --install --nodocs "$@"; }
# The kernel goes last: its own script would make the start-up image twice, before our steps
# are there. /bin/true stands in for dracut meanwhile; the real one runs below.
mapfile -t kernel < <(find $P -name 'kernel-[0-9]*.rpm')
mapfile -t others < <(find $P -name '*.rpm' ! -name 'kernel-[0-9]*.rpm' | sort)
[ ${#kernel[@]} = 1 ]
put_in "${others[@]}"
mount --bind /usr/bin/true $R/usr/bin/dracut
put_in "${kernel[@]}"
umount $R/usr/bin/dracut

# The machine that builds cannot make this file system, our packages can.
say "the partition of the firmware"
chroot $R mkfs.vfat --invariant -F 32 -n EFI -i "${EFI_FS_ID/-/}" "${DISK}1" > /dev/null
mkdir -p /mnt/efi; mount "${DISK}1" /mnt/efi
cp -R $R/boot/efi/. /mnt/efi/; umount /mnt/efi; rm -rf $R/boot/efi/*
mount "${DISK}1" $R/boot/efi

say "our steps"
copy_steps
sed -e "s/@ROOT_FS_ID@/$ROOT_FS_ID/" -e "s/@EFI_FS_ID@/$EFI_FS_ID/" $R/etc/fstab.in > $R/etc/fstab; rm $R/etc/fstab.in
install -D -m 0755 machine-start $R/usr/libexec/machine-start
ln -sf ../usr/share/zoneinfo/UTC $R/etc/localtime
echo LANG=C.UTF-8 > $R/etc/locale.conf
systemctl --root $R -q set-default multi-user.target
systemctl --root $R -q enable sshd NetworkManager chronyd cloud-init-local cloud-init cloud-config cloud-final getty@tty1 serial-getty@ttyAMA0
[ ! -e $R/etc/systemd/system/machine-start-network.service ] || systemctl --root $R -q enable machine-start-network

say "the start-up image"
K=$(basename "$(ls -d $R/lib/modules/*)")
chroot $R depmod "$K"
rm -f $R/boot/initramfs-*
# What goes into it is said by the files in etc/dracut.conf.d of the steps, and nowhere else.
chroot $R dracut --force "/boot/initramfs-$K.img" "$K"
[ -s "$R/boot/initramfs-$K.img" ]

say "the boot menu"
cat > $R/etc/default/grub << EOF
GRUB_TIMEOUT=5
GRUB_DEFAULT=0
GRUB_DISABLE_SUBMENU=true
GRUB_DISABLE_RECOVERY=true
GRUB_DISABLE_OS_PROBER=true
GRUB_TERMINAL=console
GRUB_CMDLINE_LINUX="$(tr '\n' ' ' < /run/cmdline | sed 's/ *$//')"
EOF
mkdir -p $R/boot/efi/EFI/BOOT
cp $R/boot/efi/EFI/openEuler/grubaa64.efi $R/boot/efi/EFI/BOOT/BOOTAA64.EFI
chroot $R grub2-mkconfig -o /boot/efi/EFI/openEuler/grub.cfg
grep -q "root=UUID=$ROOT_FS_ID" $R/boot/efi/EFI/openEuler/grub.cfg

say "nothing of the build stays"
umount -R $R/run $R/dev $R/sys $R/proc
find $R/var/cache $R/var/log ! -type d -delete
rm -rf $R/var/lib/dnf $R/var/tmp/* $R/tmp/* $R/root/.[!.]* $R/etc/*- $R/etc/ssh/ssh_host_* \
  $R/var/lib/systemd/random-seed $R/boot/efi/loader/random-seed $R/var/lib/cloud $R/etc/.pwd.lock $R/etc/hostname
: > $R/etc/machine-id
mkdir -p $R/var/log/journal
# The accounts were made today; their date is the one of the recipe.
awk -F: -v OFS=: -v d=$((SOURCE_DATE_EPOCH / 86400)) '$3 != "" { $3 = d } { print }' $R/etc/shadow > /run/shadow
cat /run/shadow > $R/etc/shadow
if awk -F: '$2 !~ /^[!*]/ { print $1; found = 1 } END { exit !found }' $R/etc/shadow; then say "the account above has a password or none is needed"; exit 1; fi
find $R -xdev -newermt "@$SOURCE_DATE_EPOCH" -exec touch -h -d "@$SOURCE_DATE_EPOCH" {} +
find $R/boot/efi -exec touch -d "@$SOURCE_DATE_EPOCH" {} +

say "what is in it"
rpm --root $R -qa --qf '%{NAME}-%{VERSION}-%{RELEASE}.%{ARCH}\n' | sort > /mnt/room/packages.list
# <mode> <owner> <sum of a file, target of a link or -> <path>
find $R -type f -print0 | xargs -0 sha256sum -z | tr '\0' '\n' > /mnt/room/sums
find $R \( -type l -printf '%M %U:%G ->%l\t%p\n' \) -o \( -type f -printf '%M %U:%G sum\t%p\n' \) -o -printf '%M %U:%G -\t%p\n' |
  awk -v root=$R 'NR == FNR { sum[substr($0, 67)] = substr($0, 1, 64); next }
    { split($0, a, "\t"); if (a[2] in sum) sub(/sum$/, sum[a[2]], a[1]); print a[1] " " substr(a[2], length(root) + 1) }' /mnt/room/sums - |
  sort -k4 > /mnt/room/files.list
fstrim $R $R/boot/efi 2> /dev/null || fstrim $R
umount $R/boot/efi $R
sync
say "INSIDE OK: $(wc -l < /mnt/room/packages.list) packages, $(wc -l < /mnt/room/files.list) files"
