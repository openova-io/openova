# bp-lvm-localpv

**Status**: Bootstrap-kit slot 55f, listed only by the overlay of the provider
pack given-server (`clusters/_template/providers/given-server/kustomization.yaml`).
Default off.

1. **What it is.** The storage of a Sovereign on a machine of its own, with no
   cloud to ask for a volume: the upstream OpenEBS LVM LocalPV driver
   (`lvm-localpv` 1.10.1, pinned by version in `chart/Chart.yaml` and by the
   archive's sha256 in `chart/values.yaml`) and the cluster's default
   StorageClass.
2. **Its role in Catalyst.** Control plane, host cluster only (namespace
   `kube-system`). k3s runs there without its own local storage, and a
   directory on the operating system's disk is no volume a Sovereign may use;
   without this driver no volume binds and the database clusters never start.
   It is the counterpart of `bp-hcloud-csi`, `bp-huawei-evs-csi` and
   `bp-aws-ebs-csi` on the clouds.
3. **Canonical docs.** [`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md)
   (bootstrap-kit slots, provider packs), [`docs/RUNBOOKS.md`](../../docs/RUNBOOKS.md)
   section 16 (a Sovereign on one given machine) and
   [`docs/GLOSSARY.md`](../../docs/GLOSSARY.md).
4. **Configuration.**

   | Value | Default | Meaning |
   |---|---|---|
   | `enabled` | `false` | Master gate; the release of slot 55f sets it true. |
   | `defaultStorageClass` | `false` | Marks the first class the default; slot 55f sets it true. |
   | `catalystStorageClasses` | one class `lvm-data` | `storage: lvm`, volume group `kube-data`, `ext4`, `thinProvision: "yes"`, `WaitForFirstConsumer`, `Delete`, expansion on. Slot 55f names the first class from `${SOVEREIGN_CNPG_STORAGE_CLASS}`, which the module of the pack writes from the cloud profile's `storage.defaultClass`. |

   Every image is the upstream image by tag and by the digest of its index
   (arm64 and amd64), served through the node's registry mirror like every
   other upstream image of the kit. The driver sends no statistics
   (`analytics` off in both places the upstream chart reads).
5. **The volume group.** The group `kube-data` must be on the machine before
   its first boot. The first-boot program does not make it yet: the owner of the
   machine does (`docs/RUNBOOKS.md`, section 16.1). A volume is a logical volume of its own with its own file
   system: it cannot fill the disk of the operating system or another volume,
   and it grows in use. The volumes are thin: a claim takes from the group
   what it has written. The group, and every volume in it, is lost with its
   disks; a backup is the object store outside the machine.
6. **Operations.** One controller replica and a node DaemonSet. The scheduler
   reads the room of each machine's group (`storageCapacity`), so a claim
   waits for a machine that can hold it. A class's parameters cannot change
   once it exists. The upstream CRDs carry `helm.sh/resource-policy: keep`, so
   an uninstall leaves them and the volumes' records. Only an installation
   proves a volume binds. Chart test:
   `go test ./tests/e2e/bootstrap-kit/ -run TestLvmLocalpv`.
