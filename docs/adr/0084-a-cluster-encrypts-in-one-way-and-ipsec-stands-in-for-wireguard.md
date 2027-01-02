# ADR-0084 — A cluster encrypts the traffic between its machines in one way, and IPsec stands in where a kernel has no WireGuard

Status: Accepted
Date: 2027-01-02

Written by work package INF-641. It adds to point 8 of [ADR-0019](0019-zones-are-namespaces-and-an-edge-pool.md), which stays as it is for every cluster with WireGuard.

## Context

- The kit encrypts the traffic between nodes with the WireGuard of Cilium. Every image that a provider pack starts has the kernel module.
- A server that its owner gives may run a distribution whose kernel was built without that module. Until now the first boot switched the encryption off there. One machine alone has no traffic to another one, so that was right until a second machine joins.
- Two nodes that encrypt in different ways cannot talk to each other. Cilium does not say so: packets are lost.
- Cilium 1.20 offers two other ways: IPsec in the kernel, and ztunnel (mutual TLS per node).

## Decision

1. **One way per cluster, never per node.** The first boot of a given machine reads what its kernel has: WireGuard is taken when it is there, else IPsec, else none. It writes the choice into `/var/lib/catalyst/firstboot/node-encryption`, and the choice stays: a kernel update that brings WireGuard later does not change a running cluster. Every cloud's nodes keep WireGuard, and what is rendered for them does not change.
2. **"No module" counts only when the tool answers.** The same question is asked for a module that every node needs. When that one is not known either, the answer is no answer and the check and the boot stop.
3. **A machine joins only a cluster that encrypts.** A join is refused before anything on the machine is changed when the cluster does not encrypt (`ClusterNotEncrypted`), when its nodes do not all say the same way (`EncryptionNotUniform`), and when the kernel of the joining machine cannot do the cluster's way (`EncryptionNotSupported`). A joined machine is Ready only while it says that way too. After a join the first packets between Pods may still be readable, with both ways, until both agents know each other's key; only strict mode would close that.
4. **A machine whose kernel has neither may run alone.** Its check says so with the act that repairs it, and `firstboot machine-encryption --turn-on` ends that state later.
5. **The key of IPsec is made on the machine**, from the system's random source, in the form with a key of its own for each way between two nodes. It goes over the standard input into the Secret `cilium-ipsec-keys`, which the agents mount as a file. It is the one shared key of the cluster, and an entry of the Secret register says why it is not in the secret store: the agents start before the store exists.
6. **The key is replaced by `firstboot machine-encryption --rotate-key`**, only when every machine has the present one. The agents keep the old key for five minutes beside the new one, so running traffic goes on. It is replaced after a machine has left the cluster, because that machine knew it.
7. **IPsec is for one cluster alone.** The chart does not render IPsec with a cluster mesh: two regions would need one key that nothing carries between them. A Sovereign of two regions needs WireGuard on every node.
8. **IPsec covers the traffic between Pods, not that of the nodes themselves.** Cilium has node encryption with WireGuard only, and the chart refuses values that say otherwise. So the network encrypts the traffic of Pods, not traffic from or to a node's own address. The table in `docs/SECURITY.md` section 2.1 names every workload this concerns. A second machine is not refused for it: WireGuard, too, leaves the control-plane node out of node encryption (ADR-0019 point 8).

## What was weighed

| Way | Speed | Upkeep | Verdict |
|---|---|---|---|
| IPsec of the kernel | AES-GCM, for which current server processors have instructions. Upstream: one processor core decrypts per pair of nodes | In the kernel of the distributions looked at; nothing to build. One shared key to replace | Taken |
| The WireGuard module built for that kernel | That of WireGuard | A build per kernel version, with its headers; a module that is missing after a kernel update cuts the node off. A machine with Secure Boot needs it signed | Not built by the platform. An owner who installs the module of his distribution gets WireGuard by point 1 |
| Another kernel | That of WireGuard | Takes the machine out of its distribution's support, and can lose the driver of special hardware | The owner's choice, named in the repair text, never made for him |
| ztunnel of Cilium | Not measured | Beta in this version; covers TCP only and needs its own certificates | No |
| WireGuard in user space | Not measured | Removed from Cilium | No |

**Measured:** the two ciphers alone, one core of a server processor (Xeon Gold 6348, OpenSSL 3.0.13, blocks of 1408 bytes, the machine was in use): AES-128-GCM 7.4 GB/s, ChaCha20-Poly1305 (WireGuard's) 2.6 GB/s, AES-128-GCM without the processor's AES instructions 0.25 GB/s. This is no measurement of a network: the way through the kernel costs more than the cipher.

**Room for data:** of a node interface of 1500 bytes Cilium leaves 1423 to a Pod with IPsec and 1405 with WireGuard. The chart's `mtu` is the interface's in both.

## Patterns

- *Distributed:* one choice per cluster instead of an agreement per pair of nodes; consistency before availability, so a join waits. A rotation is an overlap of two keys with a check of every reader before the next one.
- *Security:* fail closed at the join; the rule stands at the order (controller), on the machine (runner) and in the chart.
- *Services:* the facts are read from what the agents publish, not from what was ordered.

## Alternatives rejected

- **A way per node, chosen from each kernel.** A mixed cluster loses packets without a word.
- **IPsec everywhere.** It would give up the encryption of the nodes' own traffic and the mesh of two regions for the sake of one kind of machine.
- **The change from IPsec to WireGuard in place.** During it some nodes speak one way and some the other. No command offers it: install the machine again.
- **Refusing a machine alone whose kernel has neither.** It has no traffic to protect, and INF-635 admits it.
- **Cilium's strict mode.** It drops Pod traffic that would leave unencrypted. It is not on with WireGuard today and was not tried with either way.

## Consequences

- The traffic between two machines of a cluster with IPsec that starts or ends at a node itself is not encrypted by the network. The API server, the kubelet and etcd have TLS of their own. What has none is in the table of `docs/SECURITY.md` section 2.1: health probes, metrics, name queries, plain HTTP at the gateway, and the client that shares images between nodes. That client stays off a joined machine only by the taint `machines.openova.io/joined`, which it does not tolerate; whoever changes either one puts image layers on the wire in the clear.
- The network between the machines must let the IP protocol 50 (ESP) pass.
- Whoever has root on one machine of such a cluster can read the shared key. With WireGuard each node has its own.
- When a node leaves, the kernel entries of its tunnels stay on the others until the next key.

## Not measured

No installation with such a machine was there. Not shown: speed and processor load between two real machines, the behaviour of a distribution's own kernel, and a rotation on an installation. `tests/hermetic/encrypted-path/ipsec-path-test.sh` shows two nodes in containers: it reads every packet they send while the key is replaced.

## Shipped via

INF-641: the first boot, the three refusals, the chart's rule, the command, the packet test, the live check and this record.
