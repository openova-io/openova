# ADR-0076 — A machine the Sovereign did not create joins as a worker under its own object, with a join secret that ends

Status: Accepted
Date: 2027-01-01
Amended by: [ADR-0079](0079-each-region-makes-the-tokens-its-machines-join-with.md) in decision 4 and the first consequence: a controller makes the join secret now, asked through the status

Written by work package INF-634.

## Context

- An owner has a machine and wants to use it in his Sovereign. Enrolment gives the platform a login on it for its care; it does not make it a node.
- The nodes a Sovereign creates get their join value at their first boot from the definition of the cloud. A given machine has no such definition, and somebody else built it and has root on it.
- The cluster's agent secret is one for all nodes and has no end. K3s also takes a bootstrap token of Kubernetes, a Secret in `kube-system` with an end; an agent that joined with it comes back with its own client certificate.

## Decision

1. **One kind, `MachineWorker`, in the group of the machine operations.** It names one enrolled Machine. It is an intent object: the console writes it to Git through the existing routes, and removing the file starts the removal, which a finalizer holds until the machine left.
2. **The existing runner does the work on the machine.** Four tasks, each a Job over the pinned SSH session with a certificate of 30 minutes: `worker-check` writes nothing, `worker-join`, `worker-leave`, `worker-forget`. Each can be run again after it broke off. A file on the machine claims it for one `MachineWorker`, so two clusters cannot take it.
3. **A refusal comes before any change.** System, architecture, tools, room, an earlier cluster, the way to the API server, to the registry and to the release are read first. A value that cannot be read is a failed check.
4. **The machine gets a join secret made for it alone, which ends within a day.** `JoinGrants` is the seam: it makes a bootstrap token, keeps it in OpenBao, and takes it back as soon as the Node is there. The controller judges the end itself and gives a token without one back. **No part of the platform makes such a token yet. Until one does, a join is refused with that sentence.** The lasting secret is never used in its place.
5. **Ready is read, never assumed.** It needs the Node with the machine ID that was read over SSH, its Ready condition, and a ready Pod there of each part that runs on every node. It is read again every five minutes and falls back.
6. **A joined machine takes only workloads that ask for it.** The agent registers the Node with the taint `machines.openova.io/joined=true:NoSchedule`; the controller puts it back when it is missing.
7. **The platform checks the address of a given machine before it connects to it.** The check stands in front of every run over SSH.

## Patterns

- *Distributed:* the machine and the cluster are changed by a saga of idempotent steps; each compensation is a task of its own. Delivery of a step is at least once, and the claim on the machine makes it effectively once. Consistency before availability: a removal waits for a machine that is silent.
- *Services:* a controller per kind over the Kubernetes API; the runner is the anti-corruption layer toward a foreign machine.
- *Code:* dependency inversion at `JoinGrants`, whose implementation belongs to the part that makes join secrets.
- *Security:* least privilege per task, and a secret that is short, for one machine and taken back.

## Alternatives rejected

| Alternative | Why not |
|---|---|
| Give the machine the cluster's agent secret | It has no end, is the same for every node, and changing it touches all of them. |
| Let this controller make the token itself | It would need the right to write Secrets in `kube-system`. One maker for all joining machines holds that right alone. |
| A run kind of `MachineRun` | A run ends. A joined machine is a lasting state with a removal. |
| A field on Machine | The inventory writes Machines from its sources; an order of a person belongs in an object of its own in Git. |
| A Cluster API provider | A new controller family for one kind of machine; the runner and its trust are here already. |
| Join from the machine by a script the owner runs | The platform could not read the machine first, nor prove that nothing is left on it. |

## Consequences

- Until a maker of join secrets implements `JoinGrants`, the console shows what a machine lacks and that the join waits.
- The operations controller gets rights on Nodes. Kubernetes cannot narrow them to one Node by a label, so the code does: it changes only the Node whose machine ID it read itself.
- A machine that was removed while it was silent keeps its kubelet certificate until that ends. Its Node is gone, and the agent of the machine could register again; the removal then goes on.
- A joined machine is inside the cluster's network. Network policies meet it as they meet every node; whoever has root on it reads the Pods, the mounted secrets and the images that run there. The taint keeps out what does not ask for it.
- Two regions each have their own order object. The claim on the machine decides when both can log in.

## Not measured

No real machine joined. Not shown: how the network agent and the cloud's own controllers treat a Node the cloud does not know, whether every part of a node has an image for the second architecture (INF-633, INF-636), and which firewall openings an installation needs.

## Shipped via

INF-634: the kind, the controller, the tasks, the console tab, the runbook section and this record.
