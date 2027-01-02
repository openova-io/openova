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

## Two releases

`bp-vm-migration` brings the controller and what it needs inside its own
namespace. The definitions of the kinds, the controller's rights outside that
namespace and the landing rules come from the platform, as
[`bp-vm-migration-kinds`](../../platform/vm-migration-kinds/README.md).
[`deploy/`](deploy/) holds both releases; the product's depends on the other.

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
every change under this folder and of the platform's part.

## Operational notes

Backups, scaling and multi-region behaviour are written here when the chart is
released.

### The pack's variable files

A landing Workspace runs in the controller's namespace and reads the pack's
variable files (`landing.varFiles`) there. Their writers keep them in
`catalyst-infra`, so before it makes a landing Workspace, and again before it
moves one to its server, the controller copies each ConfigMap a file names into
its own namespace, labelled `migration.openova.io/copy-of: catalyst-infra`. It
never overwrites a ConfigMap of that name without the label, and it starts with
no variable file of a Secret. A source that does not exist yet keeps the machine
Pending and its error says which; at the server stage it fails the landing.

### A rollback that needs a person

A rollback gives a landed machine back to its source: the target stops, the
source is unfenced and probed on its own address, then the target is destroyed.
When the unfence or the probe fails, the source is fenced again and the target
runs again. When that fence also fails, nobody knows whether the source runs:
the machine's `status.vms[].rollback.phase` is `NeedsAPerson`, the target stays
stopped and the machine's error says so.

The controller tries the fence again every 10 minutes
(`rollback.attempts`, `rollback.lastError`, `rollback.nextAttemptAt`); a fence
that succeeds starts the target again by itself. While a try runs,
`rollback.job.startedAt` says since when and `rollback.job.outcome` is empty;
`rollback.nextAttemptAt` says when the next try starts. A source or provider that only
did not answer never leads here: that is tried again with a growing delay in the
same phase. Until a fence succeeds, a person decides, after checking on the
vSphere host:

- the power state of the source machine;
- its network cards: a fenced machine has every card disconnected and carries
  the annotation lines `openova.io/migration-fenced` and
  `openova.io/migration-fenced-cards`;
- whether the machine answers on its own address.

Each time a machine needs a person, its status asks a new question: read its
id from `status.machines[].rollback.ask.id` (with `ask.what` and `ask.since`).
Then set one entry in the Migration's spec, keyed by the machine, that carries
the choice and the id of the question it answers:

```yaml
spec:
  resolve:
    vm-1:
      choice: source-is-off   # or source-is-on
      ask: 7                  # status.machines[].rollback.ask.id
```

Only an entry whose `ask` is the machine's open question is taken. Any other
(no question open, the id of an earlier question or of one not yet asked) is
refused, recorded in `rollback.refused` with the reason and a `ResolveRefused`
warning event, and stays refused whatever else changes in the spec. Neither
value acts on a person's word alone:

- `source-is-off`: the source is powered off, or is disconnected and cannot
  serve. The fence try that runs is cleared first, then one probe of the
  source's address must not answer (phase `CheckingSourceOff`). If it does not
  answer, the target runs again and nothing is destroyed: the machine's
  rollback ends `RollbackFailed` and the Migration `Failed`. If it answers, the
  entry is refused with that reason, the machine stays in `NeedsAPerson` and a
  new question is asked. A probe that gets no verdict is tried again with a
  growing delay.
- `source-is-on`: the source runs and serves. The fence try that runs is
  cleared, the phase becomes `Probing`, and only a probe that answers destroys
  the target, so the machine and the Migration end `RolledBack`. A probe that
  fails fences the source again: then the target runs again, or the entry is
  refused with the reason, the machine's error says the probe did not confirm
  it, and a new question is asked. A probe that gets no answer is tried again
  with a growing delay.

The entry may be written while a try runs: it is taken once that try has
ended, its Job is deleted and no pod of it runs, so a try cannot act after the
decision. A try that succeeds wins over the entry; a try that fenced the source
and then failed or was cut off makes the probe fail, so the target is not
destroyed.

The choice, the question it answered, who set it (the field manager of the
write) and when are kept in `rollback.decision`. An entry answers one question
only: once the machine leaves `NeedsAPerson` and is asked again, the new
question has a new id, so read it again and write a new entry. To write the
same choice for the same question after a refusal, remove the entry first,
wait until `rollback.refused` is empty, then set it again. Once the whole
Migration has ended, the controller no longer reads the Migration: an entry
set then changes nothing and is not recorded.

`vmcopy sync` against vSphere (`--provider-url`) cannot read a disk yet: the
reader that uses the vendor's disk library comes with its own story. Until then
every vSphere run without `--powered-off` still takes the cycle's snapshot (and,
on a machine without change tracking, the snapshot that turns it on), which
stuns the machine for a moment, then ends `LibraryLoadFailed` and removes the
snapshot. Do not point it at a machine that cannot take a stun.
