# bp-virtual-machine

One virtual machine on the Sovereign's own cloud, as an Application: the User installs it, edits
it and removes it through the console, the API or Git, and the platform makes the machine.

**Role in Catalyst.** An Application Blueprint of class `infrastructure`, `unlisted`: the
catalogue a User picks from shows only `listed` Blueprints, and no story of the plan writes a
machine's inputs into an Organization's namespace, so a machine installed as an Application cannot
become ready there. It stays out of that catalogue while the install route still takes it by name,
and the gate check INF-G03 stays expected-fail; it is listed, and INF-G03 turned, only once one
named writer writes a machine's inputs into the Organization's namespace
([ADR-0031](../../docs/adr/0031-infrastructure-plane.md) and
[ADR-0020](../../docs/adr/0020-service-model-classes-and-capability-contracts.md);
[`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md)). It runs no workload of its own on the
cluster: its chart renders one object that the infrastructure plane turns into a machine.

## What one Application gets

The chart renders one `VirtualMachine` (`compose.openova.io/v1alpha1`, definition
[`virtualmachine.yaml`](../crossplane-claims/chart/templates/xrds/virtualmachine.yaml) of
bp-crossplane-claims) named as the Application, in the Application's namespace, the Organization's.
Its spec is the values below, nothing else: no provider, no region and no endpoint. The definition's
default Composition, the one the pack of the region's cloud installs, makes it a `Workspace` of the
pack's machine module: the server, its disks, its own security group and its power state.

The render refuses what the definition refuses at admission, so a wrong value fails at the install
and not at the API server: a flavor without an image, a name that is not a flavor or catalogue key,
a disk size out of range, a second disk or rule of the same name, an address that is not IPv4. The
rules that compare a change with the stored machine (the image, disk sizes that only grow, the zone
and the address fixed at creation) stay the definition's, because a render sees no stored machine.
An Application installed with neither a flavor nor an image (only a hand-written values file can, as
the console's routes require both) creates nothing, and an edit can never empty them: an upgrade
without both fails.

## Configuration

| Value | Default | Meaning |
|---|---|---|
| `flavor` | required | Flavor of the machine; a change resizes it |
| `image` | required | Name of an image of the Sovereign's image catalogue |
| `resolvedImage` | `{}` | The catalogue's entry for `image`; the install and edit routes write it and ignore a User's value |
| `stateless` | `false` | The machine may be destroyed and recreated from a new image |
| `powerState` | `Running` | `Running` or `Stopped` |
| `zone` | `""` | Availability zone; empty is the region's. Fixed at creation |
| `rootDiskGiB` | `40` | System disk, 1 to 1024 GiB. Only grows |
| `dataDisks` | `[]` | Up to 23 `{name, sizeGiB}`, 10 to 32768 GiB each. Only grow |
| `privateAddress` | `""` | IPv4 in the region's subnet; empty is the cloud's choice. Fixed at creation |
| `ingress` | `[]` | Up to 64 `{protocol, port, from}` rules of the machine's own security group |
| `userDataSecretRef` | `{}` | `{name, key}` of a Secret of the namespace holding the first-boot cloud-config |
| `deletionProtection` | `true` | Keep the machine when the Application is removed |

The Blueprint's `configSchema` holds the definition's rules for each value (types, patterns, lengths,
bounds, required keys, defaults; `chart/tests/render.sh` B4 reads both and fails when they differ),
so the install and edit routes refuse such a wrong value with HTTP 400 before anything is written.
Two kinds of rule a schema of the values alone cannot state, so the routes accept them and they are
refused later:

- **Unique disk names.** A second data disk of the same name is refused by the render: the
  HelmRelease fails and the Application does not become ready.
- **The change rules.** An image change on a machine that is not stateless before and after, a disk
  that shrinks, a changed zone or private address are refused at admission by the definition when
  Flux applies the upgraded release: the HelmRelease is not ready and the machine keeps its stored
  spec.

A change of region is not a value: the edit route refuses it (below).

## Operational notes

- **One region.** The Blueprint is `regionPinned`: the install routes take it as a `singleton` in one
  region, and an edit that changes its region answers HTTP 422 `placement-immutable`. A machine
  moves region only by a new Application.
- **No vCluster tier.** The machine is an object of the Sovereign's cluster in the Organization's
  namespace, so the Blueprint has no tier and no allowed placements.
- **An edit sends every value.** The parameters an edit sends replace the stored ones. `flavor` and
  `image` are required and have no default, so an edit that sends only `powerState` is refused with
  HTTP 400 `invalid-parameters` when the edit route reads the Blueprint's version from the catalogue
  (`products/catalyst/bootstrap/api/internal/handler/applications_update.go` lines 537-570); when it
  cannot read it, the route skips that check and the Application fails instead of the edit. Only the
  optional keys an edit leaves out reset to their defaults, and `dataDisks`
  resetting to `[]` deletes the machine's data disks. An edit that sends an explicit empty
  `dataDisks` list is a real request too: it removes the machine's data disks.
- **Deletion protection.** `deletionProtection: true` writes the annotation
  `helm.sh/resource-policy: keep` on the VirtualMachine: removing the Application leaves it, and so
  the machine, in place. Set it to `false` and save before removing the Application to remove the
  machine with it. Removing the Organization deletes its namespace, and the VirtualMachine and the
  machine with it, whatever `deletionProtection` says: the annotation only stops Helm.
- **The release's wait.** The Blueprint sets no `manifests.helmRelease.disableWait`: the chart has
  no Helm hook for a wait to deadlock on, and the Application should become ready only when the
  machine is made, so the Application's HelmRelease waits for the VirtualMachine within the
  release's timeout and install retries. A machine slower than that timeout is unproven
  ([`docs/ledger/plan/found/INF-240.md`](../../docs/ledger/plan/found/INF-240.md)).
- **The image.** The install and edit routes resolve `image` against the Sovereign's image catalogue
  when they write the Application and write the entry as `resolvedImage` beside it: an unknown name
  answers HTTP 422 and nothing is written, and a machine keeps the image data it was created with.
  The Composition boots `resolvedImage.refs.native` and reads no catalogue. An Application written
  before the routes wrote `resolvedImage` holds none, and the definition now requires it, so the
  definition refuses its next upgrade at admission until the record is edited once: that edit resolves
  the image the record already names and writes the entry, which the definition admits on a stored
  machine that had none.
- **What the namespace must hold.** The pack's Composition reads the region's facts (`infrastructure-facts`) and the base inputs
  (`sovereign-base-inputs`) from ConfigMaps of the machine's own namespace, on Huawei also the Secret
  `sovereign-base-secret-inputs`, and the start-up data from the Secret that `userDataSecretRef` names
  there.
- Tests: `chart/tests/render.sh` (the render, every refusal, the annotation, and no provider, region
  or endpoint in the VirtualMachine) and the gate check INF-G03
  (`tests/acceptance/sovereign/internal/suite/check_inf_g03.go`), which installs, edits, protects and
  removes one machine through the console's routes.
