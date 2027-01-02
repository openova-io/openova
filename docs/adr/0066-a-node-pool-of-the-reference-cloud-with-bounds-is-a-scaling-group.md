# ADR-0066 — A node pool of the reference cloud with bounds is a scaling group

Status: Accepted
Date: 2026-12-31
Amends: [ADR-0016](0016-cloud-abstraction-contract.md) in one point, for the reference cloud: its consequence "Version 1 of `NodePool` has a fixed number of nodes: no autoscaling". Everything else of that record stands.
Amended by: [ADR-0074](0074-a-node-pool-with-bounds-leaves-nothing-that-lasts-in-the-cloud.md) in two points: decision 3 for the token a machine of a group joins with, and decision 6 for what a wipe proves; [ADR-0079](0079-each-region-makes-the-tokens-its-machines-join-with.md): each region makes that token

## Context

- A node pool on the reference cloud is `replicas` instances with fixed names (`infra/providers/huawei/day2/nodepool`). Whoever needs a second machine for an hour writes a commit, and writes a second one to give it back.
- ADR-0016 chose that because no scaling group of this cloud had been tried. The lab test of 14 November did (`docs/ledger/plan/spikes/SOV-750-autoscaling-pool.md`): a group went from 0 to 1 to 0 under the node autoscaler of Kubernetes. A machine was in service after 54 seconds and its node was Ready after about 3 minutes and 14 seconds.
- The test found four settings without which it does not work: the scaling endpoint of the provider, the machine's identifier as the provider id of its node, both bounds on the group, and a group name that is unique in the project.

## Decision

1. **Bounds make the mode.** The module takes `min_replicas` and `max_replicas`, both or neither; -1 for both is "no bounds". Without bounds nothing changes: the same instances, names and boot data. With bounds the pool is one scaling group and one scaling configuration, and `replicas` is only the size it starts with.
2. **One writer for each field.** A commit writes the bounds, through this module. The node autoscaler writes the number of machines, and nobody else. The module reads the number the group has and sends it back unchanged; it moves the number only when new bounds leave it outside, and then to the nearer bound.
3. **A machine of the group is the machine of a fixed pool**: the same image, disk, network, security group, key pair, labels and taints. It differs in one flag: the node's provider id is the identifier the machine reads from the cloud's metadata, because the autoscaler matches nodes to machines by it. No answer from the metadata ends the try, and the machine tries again; it never joins without its identifier.
4. **The name of the group** is `<name prefix>-<pool>-<four characters of the region>`. The autoscaler finds a group by its name alone, the prefix carries the deployment, and a pool of one name may exist in each region.
5. **A pool may shrink to 0 only when the autoscaler can know its taints.** Of a pool without a node it knows what the group's tags say, and a tag's key takes no "/". A pool with such a taint, or with one key under two effects, is refused with a smallest size of 0. Labels with a prefix are not told either: a Pod that selects one does not start the first machine of an empty pool, so such a pool has a smallest size of 1.
6. **A wipe removes the groups first**, before any machine: a group that still stands replaces each machine the wipe deletes.

## Patterns

Desired state with one writer for each field. The cloud's group is the actuator; the module and the autoscaler are two writers of two disjoint fields. In the terms of CAP the number is eventually consistent: a commit and the autoscaler never wait for each other.

## Alternatives

| Alternative | Why not |
|---|---|
| The autoscaler writes `replicas` of the pool's commit | Two writers of one field, and a commit for every machine of a build |
| The module ignores later changes of the number | New bounds that leave the number outside are then refused by the cloud, and a person has to correct the number by hand |
| Refuse bounds that leave the number outside | Raising the smallest size above today's number is ordinary use |
| A scaling group for every pool | A fixed pool would be made again, with every node of it |

## Consequences

- **A new boot script, image or flavor** makes a new configuration and moves the group to it. Machines that run keep what they were started with; only new ones have the new content.
- **A lowered largest size** ends machines at once, by the cloud and without a drain of their nodes. Whoever lowers it below the present number first drains.
- **Between the plan and the apply** of a change of the group the autoscaler may have moved the number; the apply then puts the planned number back and the autoscaler corrects it at its next turn. A plan without a change writes nothing.
- **Names and identifiers of the nodes** are not outputs of a pool with bounds, because they change between two plans. Its nodes are those with the label `catalyst.openova.io/pool`.
- **Turning a pool into the other mode** removes its machines and makes new ones.
- The module does not install an autoscaler. Until one runs in the region, a pool with bounds stays at the size it started with. The cloud definition does not offer the bounds to a user before that.

## Not measured

- The way from 1 to 2 and back to 1 on a pool of an installation. The lab test was 0 to 1 to 0 with a group made by hand.
- The limits this cloud sets for the length and the characters of a tag's key and value.

## Shipped via

Plan task FND-683: the module, its tests and the step of the wipe. FND-684 runs the node autoscaler.
