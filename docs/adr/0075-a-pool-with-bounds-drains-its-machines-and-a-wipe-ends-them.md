# ADR-0075 — A pool with bounds drains its machines before they end, and a wipe ends its pools itself

Status: Accepted
Date: 2027-01-01
Amends: [ADR-0068](0068-node-pool-bounds-autoscaler-writes-the-count.md) in part: "A smaller `maxReplicas` than the current count ... ends machines without a drain" (decision 2), which commits write the region's switch (decision 3), a label that names the product "is left out" the pools "are removed before an installation is wiped", and the wipe that removes the groups "before the machines" (Consequences)

## Context

ADR-0068 gave a node pool bounds and left four points to a person:

- The cloud meets a smaller largest size at once and ends the surplus machines without a drain.
- Two requests at the same time, one that adds a pool with bounds and one that removes the last, each write what they read. The autoscaler can end up off beside a pool, or on without one.
- The commit of the first pool lets the cloud's node program delete a Node whose machine is gone. A Node that does not name its machine is judged by its name alone.
- A pool's machines are not in the bootstrap module. A wipe removes the scaling groups, but it leaves the machines of a pool with a fixed count, and a control plane that still runs makes a removed group again.

ADR-0074 keeps the record of an installation until the cloud listed no group and no launch template of it, and refuses bounds while nothing makes a join token that ends. Both stay as they are. So no pool gets bounds on an installation today; what is decided here holds from the first one on.

## Decision

### 1. The autoscaler alone ends a machine of a living pool

The module never writes the group's largest size below the machines that stand. While more stand than `maxReplicas` allows, it writes the standing number and tells the autoscaler, by the group's own tags, that a machine may be removed however full it is. The autoscaler evicts the Pods of one machine with their disruption budgets, ends it and takes the next. Each reconcile of the pool's Workspace, about every ten minutes, lowers the largest size to what stands, until it is `maxReplicas`. The group's machines are protected from the cloud's own choice.

A machine goes only when its Pods fit on another node. It stays when

- a disruption budget or the annotation `cluster-autoscaler.kubernetes.io/safe-to-evict: "false"` holds a Pod, or no other node has room for it;
- a Pod uses a volume that exists on this machine alone: the volume names its node, so the Pod fits nowhere else.

The autoscaler does not see a local volume that no Pod uses at that moment. On this cloud the platform installs no storage class that makes one: its volumes are disks of the cloud, which follow the Pod inside the zone. Whoever adds such a class marks the nodes that hold a volume with `cluster-autoscaler.kubernetes.io/scale-down-disabled: "true"`.

A larger `minReplicas` still moves the count at once. It only adds machines.

### 2. A pool is removed when its nodes are gone

The API refuses to remove a pool with bounds while a node with the pool's label is there, and names the nodes. Setting the bounds to zero drains them first.

A pool with a fixed count is removed at count 0, as before. Its machines have ended then. Their Nodes can stay in the cluster, because the cloud's node program deletes them only while a pool with bounds is there, so a Node says nothing about such a pool.

### 3. Every commit that adds or removes a pool with bounds writes the region's variables document

Also when no key changes. The commit library compares a file that a commit writes with what was read, so of two such commits the second is refused with 409 and is sent again on the new state. The autoscaler runs exactly while a pool with bounds is there.

### 4. The first pool with bounds waits until every node names its machine

The API reads the nodes and refuses the pool with their names while one has no provider id. When the nodes cannot be read it answers 503. The autoscaler's switch and the node program's switch are one commit, so neither is on before.

### 5. A wipe ends the pools before the bootstrap module's destroy

It takes the autoscaler's right to change the groups from the control plane's role, ends the machines outside a group, the control plane among them, and deletes the groups with their machines. It looks again until one look finds no machine and no group of the installation, because a running control plane may make a group again. Only then the destroy runs. When something is left, or a list cannot be read, the destroy does not run, the wipe says what is left, and the record stays for the next try.

One case differs. A key that has no right to read scaling groups would stop every later try too. When no machine of the installation is left, the destroy runs; the look after it cannot read the groups either, so the record stays and the wipe says why.

The role is found by the installation's tag and not through a machine: a second try finds no machine, and the cloud deletes no role that still holds a pool's policy.

### 6. A label that names the product is refused

ADR-0068 left such a label out of the group's tags, so a pool with no machine never grew for a Pod that selects it. It is refused with a sentence now, as such a taint was.

### 7. The autoscaler's version is tied to the list of its cloud calls

`platform/cluster-autoscaler-aws/cloud-calls.yaml` holds each call of the pinned version and whether the role may make it. A test compares it with the chart's image and with the module's policy.

## Patterns, and the side taken

- **Single writer per field**, now also for the end of a machine: the cloud and the module give up the choice, the autoscaler has it.
- **Optimistic concurrency.** One document per region orders the commits that depend on each other. No lock is held.
- **Stop the maker before what it made.** The wipe removes the right and the control plane first, then the groups, then looks again.
- **What is not known is not a yes.** Nodes or lists that cannot be read refuse the step.

## Alternatives weighed

- **A lifecycle hook that drains before the cloud ends a machine.** It needs a queue and a second drainer beside the autoscaler's, with a time limit after which the machine ends anyway.
- **Refuse a smaller `maxReplicas` while more machines stand.** The autoscaler removes only machines that are nearly empty, so a pool under steady load would never come down.
- **Destroy the pools' Workspaces from inside the cluster at a wipe.** A wipe must also end an installation whose cluster no longer answers.

## Consequences

- A pool can stay above its largest size for as long as its Pods fit nowhere else. The pool's nodes in the console show it.
- A pool's file removed directly in Git, not through the API, still ends the machines that stand without a drain.
- The key of the installation needs `autoscaling:SetInstanceProtection` beside the rights ADR-0068 lists.

## Shipped via

CLD-606. The acceptance check SOV-G10 (steps 7 to 10) takes a pool from no worker to 1 and 2 by a load that does not fit, back to none after it, and removes it.
