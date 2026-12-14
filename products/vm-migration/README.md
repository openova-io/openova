# vm-migration — moving running virtual machines from vSphere onto a Sovereign's cloud

`bp-vm-migration` is the optional Blueprint that moves virtual machines from a
VMware vSphere source onto the cloud of a Sovereign. It is an `infrastructure`
Blueprint, installed by the sovereign-admin and never part of the bootstrap kit.
The decision that migration is a platform product, and the shape of the
product, is [ADR-0032](../../docs/adr/0032-vm-migration-is-a-platform-product.md).
Its place in the model: [`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md);
terms: [`docs/GLOSSARY.md`](../../docs/GLOSSARY.md).

**State today: design, API types only.** This folder holds the Go module and the
resource types. There is no controller, no worker, no chart, no image and no
rendered resource definition yet; nothing here has moved a machine.

## Resource kinds

Group `migration.openova.io`, version `v1alpha1`, all namespaced. The Go types
are in [`api/v1alpha1/`](api/v1alpha1/).

| Kind | Short name | What it says |
|---|---|---|
| `SourceProvider` | `msp` | the vSphere source: address, certificate thumbprint, credentials, the networks the workers may reach, the read path and the limits on connections and machines in flight |
| `NetworkMap` | `mnm` | each source network to a target subnet or to the layer-2 extension |
| `StorageMap` | `msm` | each source datastore to a target storage class |
| `MigrationPlan` | `mplan` | the machines to move, the route (`cloud-server`), cold or warm, the target zone and group, the hooks |
| `Migration` | `mig` | one run of a plan: cutover, acceptance, cancel and rollback are fields, so each is a Git commit; the status carries the phase of the run and of every machine |

The wave kind is added later, with its own work package.

## Validation in the schema

The types carry their validation as markers, so the API server refuses a bad
object before any controller reads it:

- every enumerated field is a named string type with one Go constant per value;
- each "required when" or "forbidden when" rule is a CEL rule whose message names the field;
- `Migration.spec.plan`, `spec.rehearsal` and the machine list are immutable once set;
- bounds: a network or storage map holds 1 to 256 entries with source identifiers of at most 80 characters (the bound keeps the cost of the uniqueness rule inside the API server's budget); a plan holds 1 to 200 machines and at most 10 hooks.

Rules that need a second object — for example that a plan's disks must be listed
exactly when its source provider reads from an image — are not expressible in
the schema and are checked when the plan is validated.

[`api/v1alpha1/readers.go`](api/v1alpha1/readers.go) maps every enumerated value
to the package that will act on it; a unit test fails when a value has no entry.

## Develop

```bash
cd products/vm-migration
go vet ./...
go test ./... -count=1
```

CI runs the same two commands (`.github/workflows/build-vm-migration.yaml`) on
every change under this folder.

## Operational notes

None yet: the product is not built. Backups, scaling and multi-region behaviour
are written here when the controller and the chart exist.

`vmcopy sync` against vSphere (`--provider-url`) cannot read a disk yet: the
reader that uses the vendor's disk library comes with its own story. Until then
every vSphere run without `--powered-off` still takes the cycle's snapshot (and,
on a machine without change tracking, the snapshot that turns it on), which
stuns the machine for a moment, then ends `LibraryLoadFailed` and removes the
snapshot. Do not point it at a machine that cannot take a stun.
