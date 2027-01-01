# ADR-0068 — A node pool may carry bounds: a commit writes them, the node autoscaler writes the count

Status: Accepted
Date: 2026-12-31
Amends: [ADR-0016](0016-cloud-abstraction-contract.md) in part: "Version 1 of `NodePool` has a fixed number of nodes: no autoscaling" (Consequences)
Amends: [ADR-0017](0017-sovereign-lifecycle.md) in part: decision 9, "Each node pool's node count has one writer: a commit", and the alternative it turned down, an autoscaler on every pool
Amended by: [ADR-0075](0075-a-pool-with-bounds-drains-its-machines-and-a-wipe-ends-them.md) in part: a smaller `maxReplicas` drains its machines, every commit that adds or removes a pool with bounds writes the switch, a label that names the product is refused, and a wipe ends the pools itself (decisions 2 and 3, Consequences); [ADR-0079](0079-each-region-makes-the-tokens-its-machines-join-with.md): each region makes and renews the join token that ends

## Context

- A `NodePool` has a fixed number of nodes. A commit in the fleet repository writes it, and the Workspace of the pool makes that many machines. Pods that do not fit wait until a sovereign-admin commits a larger number, and an empty machine is paid for until somebody commits a smaller one.
- ADR-0016 left autoscaling out of version 1. ADR-0017 turned an autoscaler on every pool down because two writers of one count undo each other: the next reconcile of the module puts back what the autoscaler changed.
- In a trial on the reference cloud (`docs/ledger/plan/spikes/SOV-750-autoscaling-pool.md`) the upstream cluster autoscaler took a scaling group from no node to one and back. The node was Ready 3 min 14 s after the decision.

The objection of ADR-0017 is about two writers, not about an autoscaler. It is met when each pool still has one writer of its count.

## Decision

### 1. One writer of the count, chosen for each pool

| Pool | The commit writes | The count is written by |
|---|---|---|
| without bounds (as before) | `spec.replicas` | the commit |
| with bounds | `spec.minReplicas` and `spec.maxReplicas` | the region's node autoscaler, between the bounds |

In a pool with bounds `spec.replicas` is the number the pool starts with. After that the module ignores the count the cloud reports, so no reconcile puts an older one back. The autoscaler never writes Git and never changes a bound.

A pool gets its bounds when it is made. It neither gains nor loses them later, because the two kinds hold their machines differently; the change is a new pool, and then the removal of the old one. The numbers of the bounds change by a commit at any time.

### 2. On AWS the machines of such a pool are one scaling group

The module `infra/providers/aws/day2/nodepool` makes a launch template and an auto-scaling group in the pool's one zone. A pool without bounds plans nothing of it and keeps its single machines.

- A smaller `maxReplicas` than the current count, or a larger `minReplicas`, moves the count at once. The cloud does that itself. It ends machines without a drain, so a sovereign-admin who lowers `maxReplicas` under load loses the Pods of those machines until they are placed again.
- A new image or new boot data reaches the machines that start later. Running ones are not replaced.
- Each pool gives the region's control-plane role the right to change its own group and no other. No cloud key is stored.
- The launch template takes a join token that ends, at most 24 hours ahead, as an input of its own. The module refuses bounds without that token, with the cluster's lasting agent token, with a token that has ended, and with a registry login in the start data; the refused plan destroys nothing. A new token makes a new version of the template, which the machines that start later use. A pool without bounds joins as before.
- The group names its one machine type itself. The autoscaler then reads the scaling groups, their activities and the sizes of the machine types, and nothing else.

### 3. The autoscaler is the upstream one, on only while a pool needs it

`bp-cluster-autoscaler-aws` (slot 55f of the AWS overlay) wraps the upstream chart and finds the groups by their tags. It adds a machine when a Pod cannot be placed and ends one that stood empty enough for ten minutes, after a drain.

It runs from the commit that adds a region's first pool with bounds to the commit that removes the last one. The same commit that writes the pool's file writes the region's variables document. That commit also turns on the cloud controller's node-lifecycle controller, which deletes the Node of a machine that is gone. That one stays on afterwards.

### 4. A pack says whether it offers bounds

A pack without a node autoscaler refuses them in the API and in the console. AWS is the first that has the module and the autoscaler for them.

The API and the console also refuse them, in one sentence, on an installation that does not make and renew the join token that ends. Nothing makes it yet, so no installation offers bounds until the task that does has shipped. A pool that has bounds already can be emptied and removed.

Only a region with a control plane of its own provider pack and the node-pool route has pools, which today is the primary region.

## Patterns, and the side taken

- **Single writer per field.** The bounds and the count are two fields with one writer each. The other way, a merge of two writers of one field, is what ADR-0017 turned down.
- **Desired state in Git, a controller inside it.** Git holds the policy and the autoscaler the momentary value, as a HorizontalPodAutoscaler does with a Deployment.
- **Least privilege per pool.** The right to end machines names one group. The reads, for which the cloud knows no narrower resource, are a closed list that the module's test holds.

## Alternatives weighed

- **The autoscaler commits each count to Git.** Git would keep the exact count, but every change would wait for a commit, a reconcile and a plan of the module, about minutes on top of the machine's own start, and the history would fill with counts nobody decided.
- **Bounds on every pool.** A database pool that must not move would get a second writer it does not need. Turned down for the reason ADR-0017 gives.
- **Karpenter.** It chooses machine types itself, which takes the choice of the flavor out of the commit, and it would be a second way to make machines beside the pool modules.
- **An autoscaler that is always on.** Without a pool it has no right to read the groups and ends at its start, again and again. Giving that right to every installation widens a role that most do not use.

## Consequences

- `status.nodeNames` of a pool with bounds is empty: its machines come and go. Its nodes are the ones with the pool's label.
- The size of the control plane role's own policies leaves room for about eight pools with bounds in a region.
- A pool that may shrink to 0 grows again only for Pods whose selectors its tags answer. The label `openova.io/region` is not among them, because no tag on this cloud carries the product's name; a label of the pool that names the product is left out in the same way, and such a taint is refused. A Pod that selects such a label needs a pool with a smallest size of 1.
- The machines of additional pools, with or without bounds, are not part of the bootstrap module. They are removed before an installation is wiped.
- A wipe on AWS looks for the installation's scaling groups and launch templates by its own mark and removes them before the machines, because a group that stands starts its machines again. It looks again after the destroy. One that came back, or a list that cannot be read to its end, leaves the wipe not verified and the record kept.

## Shipped via

CLD-205. The acceptance check SOV-G10 (steps 7 to 10) takes a pool from 1 worker to 2 by a load that does not fit and back to 1 after it.
