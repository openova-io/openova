# Images of bare-metal servers

A cloud can only start a bare-metal server from an image that carries the driver of the server's
storage card. Where a cloud offers no such image, its owner makes one here. Nothing is published:
the image is made, checked and given to the cloud by the one who orders the server.

One recipe exists: `openeuler-24.03-arm64`, openEuler 24.03 LTS SP3 for arm64 servers. Its kernel
carries the driver `hiraid` of RAID cards that Linux 6.6 of other distributions does not know.

## Make it, check it, use it

On any Linux machine; no root, no hardware virtualisation and no account is needed:

```bash
# Debian or Ubuntu: qemu-system-arm qemu-efi-aarch64 qemu-utils mtools e2fsprogs cpio xz-utils openssh-client curl; and Go
infra/machine-images/build.sh out        # out/image.qcow2, out/packages.list, out/files.list
infra/machine-images/trial.sh out/image.qcow2
```

Give `image.qcow2` to the cloud's image service as a bare-metal image: architecture arm64, firmware
UEFI, a disk of 8 GiB or more. The server grows the root file system to its disk at the first
start. On OpenStack:

```bash
openstack image create --disk-format qcow2 --container-format bare --file out/image.qcow2 \
  --property hw_architecture=aarch64 --property hw_firmware_type=uefi <name>
```

Order the server **with a key pair**. The login is `ssh openeuler@<address>` with that key, and
`sudo` leads to root without a password. There is no other way in: a server that was ordered
without a key pair is reached by nobody.

## What is in it

| Part (a folder of `steps/`) | What it does | The trial that is red without it |
|---|---|---|
| `base` | file systems, the consoles, a restart after a kernel panic | |
| `host-requirements` | the start line an installation asks for | `login` |
| `storage-driver` | the drivers of every storage card are in the start-up image; the distribution's default takes those of the building machine alone | `storage-driver` |
| `no-firmware-writes` | the drivers that write the firmware of a card by themselves are not loaded | `card-firmware` |
| `cloud-login` | the account `openeuler` takes the key that the cloud gives; `sudo` | `login` |
| `keys-only` | the server takes a key and nothing else, also when start-up data sets a password | `password` |
| `cloud-network` | the network as the cloud describes it, and nothing guessed | `network` |
| `second-start` | a start without the cloud's drive is the same server | `second-start` |
| `no-disk-report` | the start-up says on every console that it found no disk | `no-disk` |

`prove.sh out [step...]` makes the image without a step and is green when the step's trial is red.

**The network.** The cloud's drive (`config-2`) holds a description of the cards, `network_data.json`.
The program `machine-start network` turns it into connections of NetworkManager before
NetworkManager starts: cards, bonds and VLANs, fixed addresses or DHCP, routes, name servers. An
entry that is not a network card of the server (an accelerator card with an address of its own is
one) is left out and named in the journal of `machine-start-network`. A card that the description
does not name is left alone. cloud-init of this distribution cannot do this: it refuses the
whole description when one entry has no network card in the server. The description is kept under
`/var/lib/machine-start`, readable by root alone, for a start without the drive; it is used only on
a server that has one of its cards.

**No card's firmware is written.** Two drivers of this kernel, `cxgb4` and `csiostor` for the cards of
Chelsio, write the flash of a card that has older firmware than `linux-firmware`, as they start and
without being asked. They are not in the start-up image, and the system does not load them for a
card, nor a driver that needs `cxgb4`: such a card has no driver in this image. An owner who wants
it, and the write with it, lays an empty file `/etc/modprobe.d/30-no-firmware-writes.conf`. The driver
`rnpgbe` writes only to a card that is empty, and only a file that the image does not have; the
trial `login` checks that. When the lock brings a newer kernel, look for further drivers of this kind.

**When no disk is found.** After 180 seconds the start-up writes a report to every console the
kernel has: the disk it waits for, the disks it sees, each storage and network card with its
driver, or that it has none. After five minutes it looks and
reports a second time, and restarts. The report comes from the start-up image, so the firmware must
have read the kernel: a server whose *firmware* sees no disk shows the firmware's own message and
never comes to it.

**What is not in it.** No password, no key, no host key and no machine name. Each server makes its
own host keys at its first start.

**What an installation on a given machine asks for** is in it: control groups version 2, the kernel
modules of the cluster's network, the programs that the installation calls, a time service and no
firewall; SELinux does not enforce. The trial `login` checks each one. The installation itself still
sets the limits of inotify, its own sysctl values and the modules to load at each start.

## Where every byte comes from

- `packages.lock` pins each package of the unchanged release by its sha256. The build checks the
  sum, and then the signature of each package with the distribution's key
  (`RPM-GPG-KEY-openEuler`, its fingerprint in `recipe.env`). The check is first shown to
  refuse: with an empty key store it must take no package.
- The packages are installed inside an emulated machine without a network. That machine is the
  distribution's own ready image, pinned by the sum its publisher gives; the publisher signs no
  image. It runs the distribution's programs, and no file of it is copied into ours.
- Our own part is `steps/` and `machine-start/`, a Go program without dependencies.
- Mirrors are not trusted: what they give is taken only with its pinned sum.

**Newer packages:** `infra/machine-images/lock.sh > new.lock`, then put it in the place of
`packages.lock`. Update it before an image is made for a new server; the lock is as old as its
last change, and a server is updated by its owner with `dnf` after that.

**Two builds** from one lock have the same packages and the same files: mode, owner and content of
each. `compare.sh <folder> <folder>` checks it; a file that must differ one day is named in
`may-differ.txt` with the reason, and today none is. The bytes of `image.qcow2` do differ, so its
sum is not the thing to compare: the file systems carry the times of their making and place blocks
as they come.

## Not shown yet

The trials run on emulated servers. No bare-metal server has started from this image: the driver
`hiraid` with a real card, the real network cards and the console that a cloud shows for a
bare-metal server are proven only by the first such start.
