# bp-cluster-autoscaler-aws

**Status**: Bootstrap-kit slot 55f, listed only by the AWS provider overlay
(`clusters/_template/providers/aws/kustomization.yaml`). Default off; on in a
region that has a node pool with bounds.

1. **What it is.** The node autoscaler of a Sovereign region on AWS: the
   upstream `cluster-autoscaler` chart 9.59.0 (pinned by version in
   `chart/Chart.yaml` and by the archive's sha256 in `chart/values.yaml`) with
   the image v1.35.3, pinned by tag and digest. Take the image line of the
   cluster's Kubernetes version, and read its cloud calls first
   ([`cloud-calls.yaml`](cloud-calls.yaml)): a test is red until that list names
   the image (its key `readForImage`).
2. **Its role in Catalyst.** Control plane, host cluster only (namespace
   `kube-system`, on the control-plane node). It is the AWS counterpart of
   `bp-cluster-autoscaler-hcloud`. It writes one thing: the number of machines
   of a pool with bounds, between the bounds the pool's file sets
   ([ADR-0068](../../docs/adr/0068-node-pool-bounds-autoscaler-writes-the-count.md)).
3. **Canonical docs.** [`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md)
   (provider packs) and
   [`docs/contracts/c6-crossplane-conventions.md`](../../docs/contracts/c6-crossplane-conventions.md)
   (Single writer).
4. **Configuration.**

   | Value | Default | Meaning |
   |---|---|---|
   | `enabled` | `false` | Master gate; slot 55f sets it from the kit key `REGION_NODE_AUTOSCALER`. |
   | `cluster-autoscaler.autoDiscovery.clusterName` | empty | The installation's id; slot 55f gives `SOVEREIGN_DEPLOYMENT_ID`. |

   The bounds are no value of this chart: they are `minReplicas` and
   `maxReplicas` of the NodePool, which its module writes on the pool's scaling
   group.
5. **Identity.** It runs on the host network of the control plane and calls the
   cloud with that machine's role. The module of each pool with bounds gives the
   role the two writes on that pool's group alone and three reads: the scaling
   groups, their activities and the machine types' sizes
   (`infra/providers/aws/day2/nodepool/scaling.tf`). `cloud-calls.yaml` lists
   every call the pinned version makes and when. Without such a pool the
   role has none of these rights and the autoscaler would end at its first
   call, which is why it is off then.
6. **Turning it on.** The sovereign console and its API refuse a pool with
   bounds until the installation makes and renews the join token that ends
   which its machines need; the pool's module refuses it too. From then on they
   write the pool's file and the region's keys in one commit.
   Whoever commits a pool with bounds by
   hand writes both keys too, into
   `clusters/<fqdn>/regions/<region>/platform/root/sovereign-variables.yaml`:

   | Key | Value | Meaning |
   |---|---|---|
   | `REGION_NODE_AUTOSCALER` | `"true"` | This release runs. |
   | `REGION_CLOUD_CONTROLLERS` | `"cloud-node,route,cloud-node-lifecycle"` | The cloud controller (slot 55e) also deletes the Node of a machine that is gone. |

   The second key lets the cloud controller judge every node, so all of them
   must name their machine first: `kubectl get nodes -o
   custom-columns=NAME:.metadata.name,MACHINE:.spec.providerID` shows none
   without one. The API refuses the first pool with bounds until then.

   Between the commit and the first apply of the pool the autoscaler starts
   again and again: its role has no right yet. It settles once the pool's
   Workspace is applied.
7. **Behaviour.** A Pod that cannot be placed takes a pool one machine up,
   within about three minutes on the usual types. A machine whose Pods fit
   elsewhere for ten minutes is drained and removed. A Pod keeps its machine
   with a disruption budget or with the annotation
   `cluster-autoscaler.kubernetes.io/safe-to-evict: "false"`. A pool at zero
   machines is started for a Pod that asks for the pool's labels, but not for
   one that requires `openova.io/region`: that key may not stand in a tag of
   this cloud, so the autoscaler does not know that a new machine will carry
   it. Give such a pool a smallest size of 1. Any other label or taint of the
   pool that names the product is refused.

   A smaller `maxReplicas` ends no machine by itself. While more machines stand
   than it allows, the pool's scaling group keeps the standing number as its
   largest size and carries two tags that let the autoscaler remove a machine
   however full it is. It drains one after the other, with the disruption
   budgets, and each reconcile of the pool's Workspace (about ten minutes)
   lowers the largest size after them. A machine stays while a Pod of it fits on
   no other node; a Pod whose volume exists on that machine alone never does. A
   local volume that no Pod uses is not seen: mark its node with
   `cluster-autoscaler.kubernetes.io/scale-down-disabled: "true"`. The platform
   installs no storage class on this cloud that makes local volumes.
8. **Operations.** One Deployment with one Pod. Its decisions are events of the
   Pods it helps (`TriggeredScaleUp`, `NotTriggerScaleUp`) and the ConfigMap
   `cluster-autoscaler-status` in `kube-system`. Chart test:
   `go test ./tests/e2e/bootstrap-kit/ -run TestAws`.
