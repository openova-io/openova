# ADR-0046 — A node never changes its own packages

Status: Accepted
Date: 2026-12-26

It answers who may change the software of a node of a running cluster. It replaces two statements of ADR-0031 for the platform's own nodes: patching in place (I16) and "The update package stays on every node". The customers' machines of ADR-0031 keep both ways of I16.

## Context

- Measured on a live cluster of two regions: the timer `apt-daily-upgrade.timer` started an upgrade on a node. The C library was replaced, the system manager started again and restarted system services, the network service among them. The node's own address was away for a moment, the kernel dropped the routes that name it as their source, and the tunnel between the regions carried nothing for 20 minutes.
- Two things started it. The cloud's stock image has the package timers on, and the platform's own DaemonSet `node-patch-config` (chart bp-kured) wrote the periodic settings "1" on every node and restored them every hour.
- Every node runs that timer, each at a random minute, and nothing makes them take turns. kured orders reboots only; it does not order the restart of services that an upgrade causes.

Pattern: immutable infrastructure. A machine is replaced, not changed.

## Decision

| # | Decision |
|---|---|
| N1 | **No timer changes a node.** `apt-daily.timer`, `apt-daily-upgrade.timer` and `unattended-upgrades.service` are masked on every node the platform creates. |
| N2 | **The first boot masks them.** The cloud-init document of every node role and every cloud carries one `bootcmd` line. cloud-init runs it before the system starts its timers, so no upgrade can already be running, and none is ever killed. The build machine of the node image has the same line, so the image carries the masks. |
| N3 | **One owner of the periodic settings.** `node-patch-config` stays the only writer of the unattended-upgrade files, and it writes "0" for every periodic setting. It runs on every node of every cloud, so it reaches the nodes that already run too. |
| N4 | **A node's software changes with a release.** A new machine image or new node content brings it, and the node is replaced. |

## Alternatives rejected

**N1.** (a) A fixed upgrade hour per node: it moves the interruption and does not remove it. (b) A list of packages that may not be upgraded: the next package that restarts a service is not on it.

**N2.** (a) Only the first-boot program: it runs on control planes alone and after the system's timers have started. (b) Stop the timers in `runcmd`: an upgrade can already hold the package lock by then. (c) A file below `/etc/apt` in the cloud-init document: a second owner of the same settings.

**N3.** The DaemonSet masks the units: it would need the node's `/etc/systemd`, which is root on the node.

## Consequences

- A security update of the operating system reaches a node only when the node is replaced from a newer image. How fast that happens is now decided by the release cadence, and a serious finding needs a release.
- A node that already runs has no masks; its timers still start and find every step switched off. Masking them there is a step by hand.
- `needrestart` acts only inside a package installation, so it has nothing to act on.
- The package `unattended-upgrades` may stay installed for a run by hand; it then never reboots the node.
