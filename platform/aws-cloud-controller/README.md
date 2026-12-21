# bp-aws-cloud-controller

**Status**: Bootstrap-kit slot 55e, listed only by the AWS provider overlay
(`clusters/_template/providers/aws/kustomization.yaml`). Default off.

1. **What it is.** The cloud controller of a Sovereign region on AWS: the
   upstream AWS cloud controller manager (`aws-cloud-controller-manager` chart
   0.0.12, controller v1.35.0, pinned by version in `chart/Chart.yaml` and by
   the archive's sha256 in `chart/values.yaml`).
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

   The controller runs `--controllers=cloud-node`,
   `--configure-cloud-routes=false` and `--allow-untagged-cloud=true` (the
   machines carry no cluster tag): the service controller and the route
   controller never start, so no Service gets a cloud load balancer through
   it (the platform's front doors are served directly, never by a NodePort
   or a load balancer a Service creates). The rules of its ClusterRole carry
   no grant on Services. The image is the upstream image of `registry.k8s.io`
   by tag and digest, served through the node's registry mirror.
5. **Identity.** The controller runs on the host network and calls the cloud
   with the instance profile the AWS module gives every node
   (`infra/providers/aws/iam.tf`: `ec2:DescribeInstances`,
   `ec2:DescribeRegions` and `ec2:DescribeAvailabilityZones` for it). No
   access key is stored and no Secret is read.
6. **Nodes.** The AWS module gives every node its region and zone labels at
   first boot (the k3s node labels). The node controller sets the provider ID
   (`aws:///<zone>/<instance id>`) and the addresses of a node that k3s
   registers with the cloud provider's uninitialized taint. The node-lifecycle
   controller does not run: a node without a provider ID would be looked up
   by its node name, and a miss would remove a live node.
7. **Operations.** One DaemonSet on the control-plane node. Chart test:
   `go test ./tests/e2e/bootstrap-kit/ -run TestAwsCloudController`.
