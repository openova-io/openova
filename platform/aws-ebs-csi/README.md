# bp-aws-ebs-csi

**Status**: Bootstrap-kit slot 55d, listed only by the AWS provider overlay
(`clusters/_template/providers/aws/kustomization.yaml`). Default off.

1. **What it is.** The block storage of a Sovereign region on AWS: the upstream
   EBS CSI driver (`aws-ebs-csi-driver` 2.69.1, driver v1.69.1, pinned by
   version in `chart/Chart.yaml` and by the archive's sha256 in
   `chart/values.yaml`) and the cluster's default StorageClass.
2. **Its role in Catalyst.** Control plane, host cluster only (namespace
   `kube-system`). Without it no volume on an AWS Sovereign binds, so the
   database clusters never start; it is the AWS counterpart of `bp-hcloud-csi`
   (the first cloud) and `bp-huawei-evs-csi` (the second).
3. **Canonical docs.** [`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md)
   (bootstrap-kit slots, provider packs) and
   [`docs/GLOSSARY.md`](../../docs/GLOSSARY.md).
4. **Configuration.**

   | Value | Default | Meaning |
   |---|---|---|
   | `enabled` | `false` | Master gate; the release of slot 55d sets it true. |
   | `defaultStorageClass` | `false` | Marks the first class the default; slot 55d sets it true. |
   | `catalystStorageClasses` | one class `gp3` | Type `gp3`, `encrypted: "true"`, `WaitForFirstConsumer`, `Retain`, expansion on. Slot 55d names the first class from `${SOVEREIGN_CNPG_STORAGE_CLASS}`, which the AWS module writes from the cloud profile's `storage.defaultClass`. |

   Every image is the upstream image of `registry.k8s.io` by tag and digest,
   served through the node's registry mirror like every other upstream image
   of the kit.
5. **Identity.** The driver calls the cloud with the instance profile the AWS
   module gives every node (`infra/providers/aws/iam.tf`), whose policy is the
   one the driver's documentation lists. No access key is stored and no
   Secret is read (`awsAccessSecret` stays unset). The controller and the node
   plugin read the instance metadata address; their exception from the
   metadata deny of `bp-network-policies` is `chart/metadata-access.yaml`.
6. **Names on the cloud.** A volume carries the generic tags the driver always
   writes (`CSIVolumeName`, `ebs.csi.aws.com/cluster`); `extraCreateMetadata`
   is off and the chart's `extraVolumeTags` is empty. The bootstrap kit
   (slot 55d) adds one tag, `plat/deployment` with the deployment id: a wipe
   deletes the free volumes that carry it, once the destroy ended well. A
   volume made before the kit wrote that tag is removed by hand.
7. **Operations.** The controller (two replicas) and a node DaemonSet. The
   volume's zone is the zone of the node the first pod lands on: the AWS
   module gives every node its zone label at first boot, the node plugin
   reads its instance and zone from the instance metadata, and the cloud
   controller of slot 55e (`bp-aws-cloud-controller`) sets the provider ID.
   Only an installation proves a volume attaches. Chart test:
   `go test ./tests/e2e/bootstrap-kit/ -run TestAwsEbsCsi`.
