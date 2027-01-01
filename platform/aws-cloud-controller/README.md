# bp-aws-cloud-controller

**Status**: Bootstrap-kit slot 55e, listed only by the AWS provider overlay
(`clusters/_template/providers/aws/kustomization.yaml`). Default off.

1. **What it is.** The cloud controller of a Sovereign region on AWS: the
   upstream AWS cloud controller manager (`aws-cloud-controller-manager` chart
   0.0.12, pinned by version in `chart/Chart.yaml` and by the archive's sha256
   in `chart/values.yaml`) with the controller image v1.35.3, pinned by tag and
   digest in `chart/values.yaml`. The chart's own default image, v1.35.0, does
   not hold: its route controller fails every pass once the table has two
   routes to machines (kubernetes/cloud-provider-aws issue 1351). The first
   releases that list many routes are v1.34.4, v1.35.3, v1.36.1 and v1.37.0;
   take the line of the cluster's Kubernetes version.
2. **Its role in Catalyst.** Control plane, host cluster only (namespace
   `kube-system`, on the control-plane node). It is the AWS counterpart of
   `bp-hcloud-ccm` (the first cloud) and `bp-huawei-cloud-controller` (the
   second).
3. **Canonical docs.** [`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md)
   (bootstrap-kit slots, provider packs) and
   [`docs/GLOSSARY.md`](../../docs/GLOSSARY.md).
4. **Configuration.**

   | Value | Default | Meaning |
   |---|---|---|
   | `enabled` | `false` | Master gate; the release of slot 55e sets it true. |

   The controller runs `--controllers=cloud-node,route` (slot 55e:
   `--controllers=${REGION_CLOUD_CONTROLLERS:=cloud-node,route}`) with
   `--allow-untagged-cloud=true` and, by default,
   `--configure-cloud-routes=false`. The release of slot 55e sets
   `--configure-cloud-routes=${REGION_CLOUD_ROUTES:=false}` and
   `--cluster-cidr=${REGION_POD_CIDR:=}`: the AWS pack writes both keys into
   the values of the region's first boot, the region's own pod range and
   `"true"` (the route controller deletes the routes of its table inside that
   range that no node owns, so it is never the supernet of every region). A
   region whose first boot carries neither key runs the node controller alone:
   with the route controller off the controller manager never reads the empty
   range. The AWS pack tags every machine and the region's public route table
   with `kubernetes.io/cluster/<id>`; the route controller writes each node's
   pod range there, so the control plane, whose subnet that table serves,
   reaches pods on workers in another zone. On a tagged machine the
   controller takes its cluster id from the tag and does not read
   `--allow-untagged-cloud`; on an untagged one the option keeps the node
   controller running instead of exiting. The service controller never
   starts, so no Service gets a cloud load balancer through it (the
   platform's front doors are served directly, never by a NodePort or a
   load balancer a Service creates). The rules of its ClusterRole carry
   no grant on Services. The image is the upstream image of `registry.k8s.io`
   by tag and digest, served through the node's registry mirror.
5. **Identity.** The controller runs on the host network and calls the cloud
   with the instance profile the AWS module gives every node
   (`infra/providers/aws/iam.tf`: `ec2:DescribeInstances`,
   `ec2:DescribeRegions`, `ec2:DescribeAvailabilityZones` and
   `ec2:DescribeRouteTables` on every resource, as Describe calls take no
   resource-level right; `ec2:CreateRoute` and `ec2:DeleteRoute` on the
   public route tables only; `ec2:ModifyInstanceAttribute` only on machines
   of that table's cloud region and account carrying the region's cluster
   tag). No access key is stored and no Secret is read.
6. **Nodes.** The AWS module gives every node its region and zone labels at
   first boot (the k3s node labels), and every machine declares its provider ID
   (`aws:///<zone>/<instance id>`) to its kubelet before k3s starts, so its node
   registers with it. This controller finds a node's machine by that ID; without
   one it looks for a machine whose private DNS name is the node name, finds
   none and writes no route. The field is written once: a node that registered
   without the ID needs it set by hand, or its Node object deleted so that the
   kubelet registers again.
   **The taint of a new worker.** The kubelet of a worker, and of a machine of a
   later node pool, runs with `--cloud-provider=external`: its node registers
   with the taint `node.cloudprovider.kubernetes.io/uninitialized` until the
   node controller has taken it over. Until then only pods that tolerate the
   taint run there. The control plane runs without that argument and is never
   tainted by it, so the seed job, Flux and this controller start there. The
   taint falls when the node is taken over, not when its route is written. The
   release is applied in front of the kit
   (`clusters/_template/providers/aws/variables`).
   **Node lifecycle.** The node-lifecycle controller does not run by default: a
   node without a provider ID would be looked up by its node name, and a miss
   would remove a live node. It runs from the commit that adds the region's
   first node pool with bounds
   ([ADR-0068](../../docs/adr/0068-node-pool-bounds-autoscaler-writes-the-count.md)):
   the node autoscaler ends machines all the time, and the Node of each must
   go with it. Before that commit every node of the region must have a
   provider ID (`kubectl get nodes -o custom-columns=NAME:.metadata.name,ID:.spec.providerID`);
   the machines of this pack register with theirs. The commit that removes the
   last such pool leaves the controller on.
   **Routes of gone machines.** OpenTofu never removes a route the
   controller wrote (the public table has no inline routes); a wipe destroys
   the table with them. When a machine is terminated, its route becomes a
   blackhole: the controller lists it as such and deletes it at its next
   pass (every 10 s), and it deletes a blackhole of the same range before it
   writes a new route. Two cases stop its pass: a route to a machine the
   cloud no longer knows (about an hour after termination) fails the
   listing, whose DescribeInstances call names every machine of the table
   (tried one by one when it fails), and a route to a live machine with
   no Node fails the name lookup. Neither occurs while the controller runs
   when the machine goes: the pack's workers are only replaced by a wipe, a
   day-2 pool shrinks with the controller running, and k3s never deletes a
   Node. A route written by another cluster in the table is outside
   `--cluster-cidr` and never touched. The Node of a machine that is gone
   keeps its pod range, so no other node is given that range; the
   controller's route to it fails for that Node alone at each pass until
   the Node is deleted, which is safe then, its route being gone.
   **Route quota.** Every node takes one route of the public table beside
   the table's own routes (local, internet, the S3 endpoint, peers, the
   site tunnel). An account holds 50 routes in one table unless its quota
   Routes per route table is raised (at most 1000). The AWS pack refuses a
   region whose control plane and workers would take the table above
   `route_table_route_quota`, and the day-2 node pool refuses a pool that
   would, counting the routes the table holds when it plans.
7. **Operations.** One DaemonSet on the control-plane node. Chart test:
   `go test ./tests/e2e/bootstrap-kit/ -run TestAwsCloudController`.
