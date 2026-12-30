# bp-postgres-managed

The managed implementation of the capability `postgres`, contract `v1`
(`platform/_capabilities/postgres.yaml`): one server of the cloud's own PostgreSQL service for the
Application, with one database and one owner role for each Context.

**Role in Catalyst.** A `data-service` Blueprint, `shareable`, `unlisted`, implementation
`cloud-native`. The in-cluster implementation [`bp-postgres`](../postgres/README.md) stays the
default; a consumer gets this one when its install names it, and only on a Sovereign whose cloud
profile offers it (`spec.services.postgresinstances`; S4, S7 and S9 of
[ADR-0020](../../docs/adr/0020-service-model-classes-and-capability-contracts.md);
[`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md)). The two take the same Context and write the
same nine keys, so a consumer moves between them by its install alone.

## What one Context gets

A release with Contexts renders one `PostgresInstance` (`compose.openova.io/v1alpha1`, definition
[`postgresinstance.yaml`](../crossplane-claims/chart/templates/xrds/postgresinstance.yaml) of
bp-crossplane-claims) in `catalyst-infra`, named `pg-<release name>-<8 hex of its sha256>`. Each entry
of `databases` is one database of it:

- the database's name and its owner role are both `<name>_<8 hex of sha256 of namespace/name/alias>`,
  dashes made underscores, the name cut to 52 characters; a role that would start with a digit or
  with `pg` gets `c_` in front, since the definition refuses a name that starts with `pg`;
- its binding is written at the entry's `binding.path`.

The definition's default Composition, the one the pack of the region's cloud installs
(`postgresinstance-native`), makes it a Workspace of the pack's module `day2/postgresinstance`: the
server and its own security group, then for each database the role, the database and the binding in
OpenBao, in that order, so a consumer finds a binding only once its database is ready. No password
passes through this chart, and none becomes a Secret object.

The render refuses what the definition refuses, so a wrong value fails at the install and not at the
API server: more than 64 Contexts, a `version` other than 15, 16 or 17, a `size` other than small,
medium or large, `storageGiB` outside 10 to 4000, `backupRetentionDays` outside 1 to 35.

## Configuration

| Value | Default | Meaning |
|---|---|---|
| `databases` | `[]` | The Context entries; written by the install API only. At most 64 |
| `server.version` | `"17"` | PostgreSQL major version: 15, 16 or 17. Never changes once the server is made |
| `server.size` | `small` | small (2 vCPU, 4 GiB), medium (4, 8) or large (8, 16): the pack picks a flavor of that shape |
| `server.storageGiB` | `40` | 10 to 4000; only grows. The reference cloud takes 40 or more in steps of 10, and the module rounds up |
| `server.highAvailability` | `false` | true: a standby in a second zone. Never goes from true back to false |
| `server.backupRetentionDays` | `7` | Days the cloud keeps the automated backups, 1 to 35 |
| `server.region` | `""` | The region whose network the server joins; empty is the pack's own. Never changes |
| `namespace` | `catalyst-infra` | A release with a Context must run here |

## Limits

Measured on the reference cloud ([`SVC-315`](../../docs/ledger/plan/spikes/SVC-315.md)):

- **Creation takes about 6 minutes**; a consumer waits that long for its first binding.
- **Reachable inside the region only.** The server has a private IP, port 5432, and no DNS name:
  the binding's `host` is that address. Only the nodes of the region's own security group may
  connect; a consumer in another region cannot reach it.
- **TLS.** The server always speaks TLS; `sslmode` is `require` and `ca.crt` is written empty, as
  the issuer of the server's certificate is not given.
- **Version 16** is listed by the cloud but has no flavor, so a server of 16 fails at plan; the
  default is 17.
- The smallest flavor is `rds.pg.c6.large.2` (2 vCPU, 4 GiB): `small` is that.
- The cloud's admin user `root` is not a superuser and is not used; each role owns its database only.
- **Removing an entry drops its database with its data**, then its role (the cloud drops a role
  only after its database), then its binding.
- **The last Context leaving deletes the server.** The cloud keeps one backup of it in its recycle
  bin for 7 days (a project-wide policy no published API purges); a promise to delete data must say
  so. The network stays held about 3 minutes after the delete.
- **A swap moves no data.** Each implementation holds its own database; a consumer moved from
  bp-postgres to this one, or back, starts on an empty database.
- **One role formula, one difference.** A Context whose name starts with `pg` but not `pg_` gets the
  database `c_<name>_…` here and `<name>_…` on bp-postgres.

Not measured: a pod connecting to the server, the `ha` flavors, the smallest IAM role set the
account needs, and whether the provider's start-up call to the public billing host blocks a run once
egress is cut.

## Operational notes

- **One instance.** The object lives in `catalyst-infra`, the namespace of the pack's variable
  files; one server serves every consumer of the Application.
- **Regions.** The server is made by the pack of the region whose cluster holds the
  PostgresInstance.
- **The flux label.** Helm writes `app.kubernetes.io/managed-by: Helm` on what it renders; Flux
  adds `helm.toolkit.fluxcd.io/name`.
- **One writer per binding path.** The install route gives each provider Application of a Context a
  binding path at an epoch of its own (`.../binding-<alias>/e<N>`) and refuses a Context whose
  `binding.path` another Context of the Organization names already (HTTP 409 `binding-path-taken`).
- **The swap.** The gate check SVC-G05 (`tests/acceptance/sovereign/internal/suite/check_svc_postgres.go`)
  runs the swap engine of SVC-G02 on this capability: one consumer on bp-postgres, moved to this
  one and back, each move as two commits to the Organization's intent repository.
- Tests: `chart/tests/render.sh` (the render, every refusal, and no provider label or selector on
  the PostgresInstance).
