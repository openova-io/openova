#!/usr/bin/env bash
# trial.sh <image.qcow2> [trial...] : starts the finished image in emulated servers and looks at
# it from outside. Without names all trials run. The image itself is never written.
#
#   login          the key from the cloud's drive opens the account, and sudo leads to root; the
#                  root disk is grown, and what an installation asks of a machine is there
#   password       a password is set by start-up data that also asks for the login by password,
#                  and it is refused all the same
#   network        a fixed address on a bond, from a description that also names an accelerator
#                  card, on a server with one card more than the description names
#   second-start   the cloud's drive is gone at the second start: same address, same host keys
#   no-disk        no disk is found: the report is on the serial line, then the machine restarts
#   storage-driver the drivers are in the start-up image
#   card-firmware  the drivers that write a card's firmware by themselves are not in it
#
# Exit code 0: every trial passed. Each line of the result begins with PASS or FAIL.
set -euo pipefail
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
[ $# -ge 1 ] || { sed -n '2,18s/^# \{0,1\}//p' "${BASH_SOURCE[0]}" >&2; exit 2; }
need qemu-system-aarch64 qemu-img ssh ssh-keygen ssh-keyscan mformat mcopy mmd debugfs cpio gzip
IMAGE=$(cd "$(dirname "$1")" && pwd)/${1##*/}; shift
[ $# -gt 0 ] || set -- login password network second-start no-disk storage-driver card-firmware
WORK=$(mktemp -d "${IMAGE%/*}/trial.XXXXXX"); trap 'end_machine; rm -rf "$WORK"' EXIT
SUM=$(sum_of "$IMAGE")
FAILED=0
pass() { echo "PASS $*"; }
fail() { echo "FAIL $*"; FAILED=1; }
new_key

# drive <name> <network_data.json> [user data] : the cloud's drive, as OpenStack hands it over.
# The file system is vfat, one of the two that OpenStack knows; no tool for iso9660 is needed.
drive() {
  local d=$WORK/$1.drive
  mkdir -p "$d"
  printf '{"uuid":"%s","hostname":"trial-%s","name":"trial-%s","public_keys":{"k":"%s"}}' "$(cat /proc/sys/kernel/random/uuid)" "$1" "$1" "$(cat "$WORK/key.pub")" > "$d/meta_data.json"
  printf '%s' "$2" > "$d/network_data.json"
  printf '%s\n' "${3:-#cloud-config}" > "$d/user_data"
  truncate -s 4M "$d.img"
  mformat -i "$d.img" -v config-2 ::
  mmd -i "$d.img" ::openstack ::openstack/latest
  mcopy -i "$d.img" "$d"/* ::openstack/latest/
}

# server <name> <with|without the drive> <network arguments...> : starts the image as a server
# would: from an NVMe disk larger than the image, by the firmware, with empty variables.
server() {
  local name=$1 with=$2; shift 2
  local disk=$WORK/$name.qcow2 cd=()
  [ -e "$disk" ] || qemu-img create -q -f qcow2 -b "$IMAGE" -F qcow2 "$disk" 40G
  [ "$with" = without ] || cd=(-drive "if=none,id=cd,file=$WORK/$name.drive.img,format=raw,readonly=on" -device virtio-blk-pci,drive=cd)
  from_firmware "$name"
  emulate "$name" "${BOOT[@]}" -drive "if=none,id=d0,file=$disk,format=qcow2,cache=unsafe" -device nvme,drive=d0,serial=trial "${cd[@]}" "$@"
  LOGIN=openeuler
}
entered() { # <seconds> : the login by the key, or the end of the start-up as the server showed it
  wait_login "$1" && return 0
  tr -d '\r\033' < "$WORK/$NAME.console" | tail -n 25 | sed 's/^/     | /' >&2
  return 1
}
turn_off() { in_vm 'sudo poweroff' 2> /dev/null || true; wait_off 240 || true; }
host_keys() { ssh-keyscan -T 20 -p "$PORT" 127.0.0.1 2> /dev/null | cut -d' ' -f2,3 | sort; }

ONE_CARD='{"links":[{"id":"a","type":"phy","ethernet_mac_address":"52:54:00:00:00:01"}],"networks":[{"id":"n","type":"ipv4_dhcp","link":"a"}],"services":[]}'
one_card() { free_port; NET=(-netdev "user,id=n0,hostfwd=tcp:127.0.0.1:$PORT-:22" -device virtio-net-pci,netdev=n0,mac=52:54:00:00:00:01); }

# Three cards on one line. The address is one that no DHCP server gives here, and the way in from
# outside leads to it alone.
FIXED='{"links":[{"id":"a","type":"phy","ethernet_mac_address":"52:54:00:00:01:01","mtu":1500},{"id":"b","type":"phy","ethernet_mac_address":"52:54:00:00:01:02","mtu":1500},
 {"id":0,"type":"ascend","pci_address":"0000:c1:00.0","ip_address":"192.0.2.10","mask":"24"},
 {"id":"bond0","type":"bond","ethernet_mac_address":"52:54:00:00:01:01","bond_mode":"1","bond_miimon":100,"bond_links":["a","b"]}],
 "networks":[{"id":"n","type":"ipv4","link":"bond0","ip_address":"10.0.2.77","netmask":"255.255.255.0","gateway":"10.0.2.2"}],"services":[{"type":"dns","address":"10.0.2.3"}]}'
three_cards() {
  free_port
  NET=(-netdev "user,id=u0,hostfwd=tcp:127.0.0.1:$PORT-10.0.2.77:22" -netdev hubport,id=h0,hubid=0,netdev=u0)
  local i
  for i in 1 2 3; do NET+=(-netdev "hubport,id=h$i,hubid=0" -device "virtio-net-pci,netdev=h$i,mac=52:54:00:00:01:0$i"); done
}

ask() { # <text> <command> : a check inside the server
  if in_vm "$2" > "$WORK/answer" 2>&1; then pass "$NAME: $1"; else fail "$NAME: $1: $(tr '\n' ' ' < "$WORK/answer" | cut -c1-900)"; fi
}

# Both say what is wrong, so that a red line can be read without the server.
NO_ERROR='sudo jq -c .v1.errors /run/cloud-init/result.json; sudo jq -e ".v1.errors == []" /run/cloud-init/result.json > /dev/null'
NO_FAILED='f=$(systemctl --failed --no-legend --plain | cut -d" " -f1); for u in $f; do echo "$u:"; sudo journalctl -b -u "$u" -o cat -p warning -n 5; done; test -z "$f"'

login() {
  drive login "$ONE_CARD"; one_card; server login with "${NET[@]}"
  entered 1200 || { fail "login: the key of the cloud's drive does not open the account"; end_machine; return; }
  pass "login: by the key of the cloud's drive"
  in_vm 'sudo -n cloud-init status --wait' > /dev/null 2>&1 || true
  ask "sudo leads to root without a password" 'test "$(sudo -n id -u)" = 0'
  ask "the name is the cloud's" 'test "$(hostname)" = trial-login'
  ask "the root file system has the size of the disk" 'test "$(df -BG --output=size / | tail -1 | tr -dc 0-9)" -ge 35'
  ask "cloud-init ended without an error" "$NO_ERROR"
  ask "no unit failed" "$NO_FAILED"
  ask "control groups version 2" 'test "$(stat -fc %T /sys/fs/cgroup)" = cgroup2fs && grep -q "^GRUB_CMDLINE_LINUX=.*systemd.unified_cgroup_hierarchy=1" /etc/default/grub'
  ask "pages of 4096 bytes" 'test "$(getconf PAGESIZE)" = 4096'
  ask "the kernel modules of the cluster's network" 'sudo modprobe -a -n overlay br_netfilter cls_bpf sch_ingress sch_fq xt_socket xt_TPROXY xt_CT xt_mark xt_comment ip_tables iptable_nat iptable_mangle iptable_filter iptable_raw veth dummy'
  # Asked for as the kernel asks for the driver of each card, and by a driver that needs cxgb4.
  ask "no driver is loaded that writes the firmware of a card by itself" 'for a in $(grep -E "^alias pci:.* (cxgb4|csiostor)$" "/lib/modules/$(uname -r)/modules.alias" | cut -d" " -f2 | tr "*" 0) iw_cxgb4; do sudo modprobe "$a" 2> /dev/null; done; ! lsmod | grep -E "^(cxgb4|csiostor) "'
  # The driver rnpgbe writes this one file to a card that is empty; the image does not have it.
  ask "no firmware file for a card that is empty" 'f=$(ls -d /usr/lib/firmware/n210_driver_update.bin* 2> /dev/null); echo "$f"; test -z "$f"'
  ask "the programs an installation calls" 'for p in systemctl modprobe sysctl mount umount swapoff swapon ip iptables curl jq tar gzip sfdisk mkfs.ext4 blockdev blkdiscard blkid udevadm timedatectl; do sudo sh -c "command -v $p" > /dev/null || { echo "no $p"; exit 1; }; done'
  ask "only root can change the folders of the system" 'w=$(sudo find / /etc /usr -xdev -maxdepth 6 -type d -perm /022 ! -perm -1000 ! -path "/var/*" ! -path "/run/*" ! -path "/proc/*" | sort -u); echo "$w"; test -z "$w"'
  ask "a time service runs and no firewall does" 'systemctl is-active chronyd && ! systemctl is-enabled firewalld nftables ufw iptables 2> /dev/null | grep -q enabled'
  ask "SELinux does not enforce" '! sudo grep -qx 1 /sys/fs/selinux/enforce 2> /dev/null'
  ask "the package manager's repositories check signatures" 'grep -h ^gpgcheck /etc/yum.repos.d/*.repo | sort -u | grep -qx gpgcheck=1'
  in_vm 'modinfo -n wireguard' > /dev/null 2>&1 && echo "NOTE login: the kernel has the module wireguard" || echo "NOTE login: the kernel has no module wireguard"
  host_keys > "$WORK/login.keys"
  turn_off
}

password() {
  local word=T-$RANDOM$RANDOM$RANDOM who
  drive password "$ONE_CARD" "#cloud-config
ssh_pwauth: true
chpasswd:
  expire: false
  users:
    - {name: root, password: $word, type: text}
    - {name: openeuler, password: $word, type: text}"
  one_card; server password with "${NET[@]}"
  entered 1200 || { fail "password: no login by the key"; end_machine; return; }
  in_vm 'sudo -n cloud-init status --wait' > /dev/null 2>&1 || true
  ask "the start-up data did set a password" 'sudo -n awk -F: '"'"'$1 == "root" || $1 == "openeuler" { n += ($2 ~ /^\$/) } END { exit n != 2 }'"'"' /etc/shadow'
  printf '#!/bin/sh\necho %s\n' "$word" > "$WORK/askpass"; chmod 0700 "$WORK/askpass"
  for who in root openeuler; do
    # BatchMode stands first: ssh takes the first value of an option, and with yes it sends no password.
    if SSH_ASKPASS=$WORK/askpass SSH_ASKPASS_REQUIRE=force ssh -o BatchMode=no "${SSH[@]}" -o NumberOfPasswordPrompts=1 -o PubkeyAuthentication=no -p "$PORT" "$who@127.0.0.1" true > "$WORK/answer" 2>&1 < /dev/null; then
      fail "password: $who enters with the right password"
    elif grep -q 'Permission denied (publickey' "$WORK/answer" && ! grep -q 'password' "$WORK/answer"; then pass "password: $who is refused with the right password, only a key is taken"
    else fail "password: $who: $(tr '\n' ' ' < "$WORK/answer" | cut -c1-300)"; fi
  done
  host_keys > "$WORK/password.keys"
  turn_off
}

network() {
  drive network "$FIXED"; three_cards; server network with "${NET[@]}"
  entered 1200 || { fail "network: the server does not answer at the address of the cloud's description"; end_machine; return; }
  pass "network: the server answers at the fixed address of the cloud's description"
  ask "both cards are in the bond" 'test "$(cat /sys/class/net/bond0/bonding/slaves | wc -w)" = 2 && grep -q active-backup /sys/class/net/bond0/bonding/mode'
  ask "the card that is not described is left alone" 'n=$(basename "$(dirname "$(grep -l 52:54:00:00:01:03 /sys/class/net/*/address)")"); test -z "$(ip -4 -o address show dev "$n")"'
  ask "the accelerator card is named as left out" 'sudo journalctl -b -u machine-start-network -o cat | grep -q "\"ascend\".*left out"'
  ask "way out and name server" 'ip route show default | grep -q "via 10.0.2.2 dev bond0" && grep -q "^nameserver 10.0.2.3" /etc/resolv.conf'
  ask "cloud-init ended without an error" "sudo -n cloud-init status --wait > /dev/null; $NO_ERROR"
  host_keys > "$WORK/network.keys"
  turn_off
}

second-start() {
  drive second-start "$FIXED"; three_cards; server second-start with "${NET[@]}"
  entered 1200 || { fail "second-start: no login at the first start"; end_machine; return; }
  in_vm 'sudo -n cloud-init status --wait' > /dev/null 2>&1 || true
  host_keys > "$WORK/second-start.keys"
  in_vm 'cat /etc/machine-id' > "$WORK/machine-id"
  turn_off
  three_cards; server second-start without "${NET[@]}"
  entered 1800 || { fail "second-start: the server does not come back at its address without the cloud's drive"; end_machine; return; }
  pass "second-start: the same key at the same address, without the cloud's drive"
  in_vm 'sudo -n cloud-init status --wait' > /dev/null 2>&1 || true
  if [ -s "$WORK/second-start.keys" ] && [ "$(host_keys)" = "$(cat "$WORK/second-start.keys")" ]; then pass "second-start: the same host keys"; else fail "second-start: other host keys than at the first start"; fi
  ask "the same machine" "test \"\$(cat /etc/machine-id)\" = $(cat "$WORK/machine-id")"
  ask "no unit failed" "$NO_FAILED"
  turn_off
}

# The kernel, the start-up image and the start line are read out of the finished file. Without a
# disk no firmware can load them, so the emulator does.
unpack() {
  [ ! -s "$WORK/initramfs" ] || return 0
  qemu-img convert -O raw "$IMAGE" "$WORK/raw"
  mcopy -i "$WORK/raw@@1M" ::EFI/openEuler/grub.cfg "$WORK/grub.cfg"
  local line root="$WORK/raw?offset=$((513 << 20))"
  line=$(grep -m1 -E '^[[:space:]]+linux[[:space:]]' "$WORK/grub.cfg")
  read -r _ KERNEL START_LINE <<< "$line"
  debugfs -R "dump $KERNEL $WORK/vmlinuz" "$root" 2> /dev/null
  debugfs -R "dump $(awk '$1 == "initrd" { print $2; exit }' "$WORK/grub.cfg") $WORK/initramfs" "$root" 2> /dev/null
  rm -f "$WORK/raw"
  [ -s "$WORK/vmlinuz" ] && [ -s "$WORK/initramfs" ] || die "no kernel or start-up image in the file"
}

no-disk() {
  local end began=$SECONDS NAME=no-disk
  unpack
  echo "NOTE no-disk: start line: $START_LINE"
  # A storage card without a disk behind it. -no-reboot: the emulator ends when the server restarts.
  emulate no-disk -nic none -device megasas -no-reboot -kernel "$WORK/vmlinuz" -initrd "$WORK/initramfs" -append "$START_LINE"
  end=$((SECONDS + 1500))
  until grep -q 'END OF REPORT' "$WORK/no-disk.console"; do
    [ $SECONDS -lt $end ] && running || { tr '\r' '\n' < "$WORK/no-disk.console" | tr -d '\033' | grep -v "start job is running" | tail -n 25 | sed 's/^/     | /' >&2; fail "no-disk: nothing is said on the serial line"; end_machine; return; }
    sleep 3
  done
  tr -d '\r' < "$WORK/no-disk.console" | sed -n '/DID NOT START/,/END OF REPORT/p' | sed 's/^/     | /'
  pass "no-disk: the report is on the serial line after $((SECONDS - began)) seconds"
  if grep -q 'NOT FOUND' "$WORK/no-disk.console" && grep -q 'storage card .* driver megaraid_sas' "$WORK/no-disk.console"; then pass "no-disk: it names the root disk and the storage card with its driver"; else fail "no-disk: the report lacks the root disk or the card"; fi
  if wait_off 900; then pass "no-disk: the machine starts itself again after $(grep -c 'END OF REPORT' "$WORK/no-disk.console") reports"; else fail "no-disk: the machine stands still after the report"; fi
}

start_up_list() {
  unpack
  gzip -dc "$WORK/initramfs" 2> /dev/null | cpio -t --quiet 2> /dev/null > "$WORK/start-up.list" || true
}

storage-driver() {
  local d
  start_up_list
  for d in hiraid megaraid_sas mpt3sas nvme ahci; do
    if grep -qE "/$d\.ko(\.[a-z]+)?$" "$WORK/start-up.list"; then pass "storage-driver: $d is in the start-up image"; else fail "storage-driver: $d is not in the start-up image"; fi
  done
}

card-firmware() {
  local d
  start_up_list
  # A list that could not be read would lack the drivers too.
  grep -qE '/nvme\.ko(\.[a-z]+)?$' "$WORK/start-up.list" || { fail "card-firmware: the start-up image was not read"; return; }
  for d in cxgb4 csiostor; do
    if grep -qE "/$d\.ko(\.[a-z]+)?$" "$WORK/start-up.list"; then fail "card-firmware: $d is in the start-up image"; else pass "card-firmware: $d is not in the start-up image"; fi
  done
  if grep -qx 'usr/lib/modprobe.d/30-no-firmware-writes.conf' "$WORK/start-up.list"; then pass "card-firmware: the start-up image refuses them too"; else fail "card-firmware: the start-up image does not have the file that refuses them"; fi
}

for NAME in "$@"; do
  case $NAME in login | password | network | second-start | no-disk | storage-driver | card-firmware) say "trial: $NAME"; "$NAME" ;; *) die "no trial is called $NAME" ;; esac
done

# Every machine makes its own host keys: no key of one trial server is another's, none is in the image.
mapfile -t KEYS < <(find "$WORK" -name '*.keys' -size +0)
if [ ${#KEYS[@]} -gt 1 ]; then
  if [ -z "$(cat "${KEYS[@]}" | sort | uniq -d)" ]; then pass "host keys: ${#KEYS[@]} servers from one image have different ones"; else fail "host keys: two servers have the same"; fi
fi
[ "$(sum_of "$IMAGE")" = "$SUM" ] || fail "the image changed under the trials"
[ "$FAILED" = 0 ] && echo "TRIALS OK $SUM" || { echo "TRIALS FAILED $SUM"; exit 1; }
