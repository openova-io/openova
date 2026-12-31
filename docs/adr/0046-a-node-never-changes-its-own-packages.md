# ADR-0046 — A node never changes its own packages

Status: Accepted
Date: 2026-12-26

It answers who may change the software of a node of a running cluster. It replaces two statements of ADR-0031 for the platform's own nodes: patching in place (I16) and "The update package stays on every node". The customers' machines of ADR-0031 keep both ways of I16.

## Context

- Measured on a live cluster of two regions: the timer `apt-daily-upgrade.timer` started an upgrade on a node. The C library was replaced, the system manager started again and restarted system services, the network service among them. The node's own address was away for a moment, the kernel dropped the routes that name it as their source, and the tunnel between the regions carried nothing for 20 minutes.
- Two things started it. The cloud's stock image has the package timers on, and the platform's own DaemonSet `node-patch-config` (chart bp-kured) wrote the periodic settings "1" on every node and restored them every hour.
- Every node runs that timer, each at a random minute, and nothing makes them take turns. kured orders reboots only; it does not order the restart of services that an upgrade causes.
- No roll of standing nodes exists today (read in the tree on 2026-12-26). A module may not replace a node because its boot data changed (`infra/providers/PROVIDER-INTERFACE.md:223`). A new machine image is ignored on a standing node of AWS (`infra/providers/aws/main.tf:1021`, `:1074`; `infra/providers/aws/day2/nodepool/main.tf:171`), and the Hetzner module names the constant image `ubuntu-24.04` (`infra/providers/hetzner/main.tf:1007`, `:1078`, `:1690`, `:1759`), so there a release changes nothing on it. The Huawei modules do not ignore the image (`infra/providers/huawei/main.tf:1641`, `:1749`, `:1795`; `infra/providers/huawei/day2/nodepool/main.tf:102`): a new image there plans a change of every machine in one run, with no drain and no order between them, which is not a roll either.
- `bp-system-upgrade-controller` runs Plans one node at a time, for k3s and for the SSH trust of a node; at the time of this decision it had none for the packages of the operating system. kured restarts no control-plane node (`platform/kured/chart/values.yaml`).

Pattern: desired state with one writer. A node takes part in no change that a person or a controller did not start; a change reaches the nodes one after another, each one drained.

## Decision

| # | Decision |
|---|---|
| N1 | **No timer changes a node.** `apt-daily.timer`, `apt-daily-upgrade.timer` and `unattended-upgrades.service` are masked on every node the platform creates. |
| N2 | **The first boot masks them.** The cloud-init document of every node role and every cloud carries one `bootcmd` line. A stock image may start its timers before cloud-init reaches `bootcmd`, so the line both masks and stops them (`systemctl mask --now`). Stopping a timer does not end an upgrade it has already started; stopping the service `unattended-upgrades` asks such an upgrade to end after its present step. The build machine of the node image has the same line, so the image carries the masks, and a node that boots from that image needs only the mask. |
| N3 | **One owner of the periodic settings.** `node-patch-config` stays the only writer of the unattended-upgrade files, and it writes "0" for every periodic setting. It runs on every node of every cloud, so it reaches the nodes that already run too. |
| N4 | **A new node takes its packages from the machine image and the node content. A standing node is patched, one drained node at a time.** The Plan `node-packages` of `bp-system-upgrade-controller` does it, control-plane nodes included, as described below. |

### The Plan `node-packages`

It takes one node of a region at a time, whatever its role, and does on each one, in this order:

1. Go on only inside the window of the Plan, and only when every other node of the region is Ready and not cordoned. Nothing has changed until here.
2. Cordon and drain the node.
3. Install the security packages in the node, and restart it when the operating system asks for that.
4. End only when the node is Ready since its last start and its network agent is Ready. The controller then uncordons it and takes the next node.

A node that fails a step stays cordoned and no other node is taken: the roll stops there.

A roll starts when the version value of the Plan changes (`NODE_PACKAGES_VERSION`, a setting of the sovereign-admin), never by a timer of a node. Without a value there is no Plan. While a value is set, a node that joins later is taken once too.

Its window lies between the reboot span of kured and the upgrade window of k3s. The controller itself looks at a Plan's window only when it takes the first node of a roll, so the program of the Plan looks at it again for every node: outside the window no node is begun, and a node that was begun inside it may be finished for the time of one Job after the end, which is before the window of k3s. A restart begins only while there is time left for it to end. A cordoned peer counts as away, because k3s upgrades and kured cordon a node before they take it. This order has one side only: the Plans of k3s and kured do not look at this Plan, so a node that has not come back when their hours begin is still away while they take another one. A stopped roll is therefore a fault to repair before those hours, or the other two have to be held back.

Each region has its own controller: give the value to one region, and to the next one when the first roll has ended.

The controller chooses the order of the nodes; it does not put control-plane nodes last. A region with one control-plane node has no API server while that node restarts, and drain does not move the network programs of a node that carries the tunnel: its peers lose it for the length of the restart.

## Alternatives rejected

**N1.** (a) A fixed upgrade hour per node: it moves the interruption and does not remove it. (b) A list of packages that may not be upgraded: the next package that restarts a service is not on it. (c) Keep the updates and forbid only the restarts (`needrestart` off, reboots by kured): the measured interruption came from the installation itself. The C library's installation starts the system manager again and packages restart their own services, both without `needrestart`; what is not restarted keeps the old library in memory; and still nothing makes the nodes take turns.

**N2.** (a) Only the first-boot program: it runs on control planes alone and later than `bootcmd`. (b) Mask in `runcmd`: it runs at the end of the first boot only, after the packages are installed. (c) A file below `/etc/apt` in the cloud-init document: a second owner of the same settings.

**N3.** The DaemonSet masks the units: it would need the node's `/etc/systemd`, which is root on the node.

## Consequences

- **A security update of the operating system no longer reaches a standing node by itself, and no release brings it.** It reaches the node when the sovereign-admin gives the Plan `node-packages` a new version, so somebody has to follow the security notices of the operating system. This is a real loss against the updates of before, accepted because those took a region off the network at an hour nobody chose.
- New nodes start with the packages of their image, plus what the first boot installs. The AWS node image has to be built anew to carry the masks.
- A node that already runs has no masks, because its boot data is not applied again; its timers still start and find every step switched off by `node-patch-config`. Masking them there is a step by hand.
- snapd is not covered: where an image has it, it refreshes its own snaps from inside its service. It has no timer that the same line could mask.
- `needrestart` acts only inside a package installation, so it acts only in a run of the Plan, on a drained node.
- The package `unattended-upgrades` stays installed, because the Plan runs its program: the file of `node-patch-config` names the security origins, so nothing else is upgraded; `node-patch-config` keeps its automatic reboot off.
