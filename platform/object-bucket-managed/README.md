# bp-object-bucket-managed

The managed implementation of the capability `object-storage`, contract `v1`
(`platform/_capabilities/object-storage.yaml`): one bucket of the cloud's own object storage for each
Context, each with its own access key that may act on that bucket only.

**Role in Catalyst.** A `data-service` Blueprint, `shareable`, `unlisted`, implementation
`cloud-native`. The in-cluster implementation [`bp-object-bucket`](../object-bucket/README.md) stays
the default; a consumer gets this one when its install names it, and only on a Sovereign whose cloud
offers it (S4, S7 and S9 of
[ADR-0020](../../docs/adr/0020-service-model-classes-and-capability-contracts.md);
[`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md)). The two take the same Context and write the
same nine keys, so a consumer moves between them by its install alone.

## What one Context gets

For each entry of `buckets` the chart renders one `ObjectBucket` (`compose.openova.io/v1alpha1`,
definition [`objectbucket.yaml`](../crossplane-claims/chart/templates/xrds/objectbucket.yaml) of
bp-crossplane-claims) in `catalyst-infra`:

- its name is `ob-<name>-<8 hex of sha256 of namespace/name/alias>` (the digest also takes
  `consumer.organizationId` when the Context has it), a DNS label of at most 63 characters that never names another Workspace of the namespace;
- its spec is the entry's `binding.path`, `versioning` and `retentionDays`, nothing else.

The definition's default Composition, the one the pack of the region's cloud installs
(`objectbucket-native`), makes it a Workspace of the pack's module `day2/objectbucket`: the bucket,
a user and key that may act on that bucket only, and the binding at `binding.path` in OpenBao. No key
passes through this chart, and none becomes a Secret object.

The render refuses what the definition refuses, so a wrong Context fails at the install and not at
the API server: a `retentionDays` above 255, and `versioning` true with a `retentionDays` above 0
(the in-cluster implementation offers neither, and a Context must be able to move back).

## Configuration

| Value | Default | Meaning |
|---|---|---|
| `buckets` | `[]` | The Context entries; written by the install API only |
| `namespace` | `catalyst-infra` | A release with a Context must run here |

## Operational notes

- **One instance.** The objects live in `catalyst-infra`, the namespace of the pack's variable
  files; one instance serves every consumer.
- **Removing an entry** deletes its ObjectBucket: the module deletes the binding, then the key with
  its user, and the bucket. The cloud refuses to delete a bucket that holds an object: the key has
  ended all the same, and the bucket and its Workspace stay until the bucket is emptied. How to read
  or empty such a bucket: `docs/RUNBOOKS.md` §2.38.
- **Regions.** The bucket is made by the pack of the region whose cluster holds the ObjectBucket.
- **The flux label.** Helm writes `app.kubernetes.io/managed-by: Helm` on what it renders; Flux
  adds `helm.toolkit.fluxcd.io/name`. The pack template's label `managed-by: flux` and annotation
  `catalyst.openova.io/change-id` are the form of a writer that commits the object as a file.
- **One writer per binding path.** The install route gives each provider Application of a Context a
  binding path at an epoch of its own (`.../binding-<alias>/e<N>`), the next above the highest the
  Organization ever used for the capability, and commits that mark with the Context; an epoch is
  never handed out twice. The route refuses a Context whose `binding.path` another Context of the
  Organization names already (HTTP 409 `binding-path-taken`, a sentence naming both Applications
  and the path). The module writes the binding only where none is (OpenBao check-and-set at
  version 0, key `provider` = `bp-object-bucket-managed`), never reads it back, and deletes every
  version of it when the Context leaves.
- **The swap.** The gate check SVC-G02 (`tests/acceptance/sovereign/internal/suite/check_svc_swap.go`)
  installs one consumer on the in-cluster implementation, moves it to this one and back, each move
  as two commits to the Organization's intent repository: the Context at the next epoch on an
  Application of the new implementation, then, once the consumer's function test passes on the new
  path, the Context's removal from the old one. After each move it wants the new implementation's
  binding at the new path, a second check-and-set write on that path refused, the old path gone
  once its provider left, and at no sample neither path holding its provider's binding.
- Tests: `chart/tests/render.sh` (the render, every refusal, and no provider label or selector on
  the ObjectBucket).
