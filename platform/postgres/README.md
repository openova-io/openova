# bp-postgres — reusable, shareable PostgreSQL data-instance

A reusable, shareable **PostgreSQL data-instance** Blueprint. Each install is
**one** `postgresql.cnpg.io/v1.Cluster` — the engine — and a first-class
**App card**.

## Role in Catalyst

- **Application Blueprint (data-instance).** `bp-postgres` is an *instance* of
  the PostgreSQL engine. `bp-cnpg` (the CNPG operator + CRDs) is the engine
  *class* — it stays `visibility: unlisted` and is shown once under
  Platform/engines. The N data-instances (`gitea-pg`, `harbor-pg`, a shared
  `shared-pg`, …) are `bp-postgres` App cards.
- Consumers **share** an instance via the declarative binding model in
  [ADR-0010](../../docs/adr/0010-reusable-shareable-backing-services.md):
  - one CNPG `Database` CR per consumer — an **isolated** database on the
    shared Cluster;
  - one `Cluster.spec.managed.roles[]` entry per consumer — a per-consumer
    login role whose password CNPG reconciles from a Secret;
  - one reflected connection Secret (bp-reflector) into the consumer namespace
    so the consumer chart runs in `externalDatabase` mode;
  - one Flux `dependsOn` edge: the consumer HR `dependsOn` the **instance**
    (`bp-postgres-<name>`), *not* `bp-cnpg`.

**Sharing = N Databases + N roles on one Cluster.** **NO custom controller** and
**NO Crossplane** — CNPG's own `Cluster`/`Database`/`managed.roles` CRDs are the
off-the-shelf declarative primitives, reconciled by Flux + the CNPG operator.
Ref-count = the Flux dependency graph (pruning a depended-on instance is caught
by `dependency-graph-audit`).

## Canonical doc

- [ADR-0010 — Reusable, shareable backing-services model](../../docs/adr/0010-reusable-shareable-backing-services.md)
- [ADR-0004 — CNPG Pillar 3 synchronous replication](../../docs/adr/0004-cnpg-sync-replication.md) (the per-instance DR shape)

## Configuration knobs (`chart/values.yaml`)

| Key | Default | Meaning |
|---|---|---|
| `instance.name` | `postgres` | Cluster name = data-instance identity + `dependsOn` target. An order through the platform that gives none gets the name of its Application; the default holds only for a release installed without the platform and for a server ordered before this rule. Never change it on a server that runs: the new name is a new, empty server. |
| `instance.storageSize` | `5Gi` | Per-instance PVC size. |
| `instance.pgVersion` | `16.15-202608310817-system-bullseye@sha256:34cd4159d07b3410a1b29da35072e2e927a0905e717a61afa3814624a2e8859a` | PostgreSQL version (CNPG image tag with its digest): one version, never a major number alone. |
| `topology.mode` | `singleton` | `singleton` or `active-hot-standby`. |
| `topology.instances` | `1` | Instance count (≥2 for cross-region spread). |
| `topology.replication.mode` | `sync` | `sync` (Pillar-3) / `async` (forensic). |
| `databases[]` | `[]` | The bindings — one entry per consumer. |
| `rolePasswords.{registerId,epoch}` | `shared-pg-role-passwords`, `1` | The role passwords born in OpenBao (SEC-231); `epoch` names their store paths, and raising it keeps every password (the seed copies the role Secret): no rotation. |
| `rolePasswords.namespaceStores` | `true` | Render the namespace's External Secrets reader; `false` on every other release in the same namespace (kit slots 16c, 16d). With a peer region it stays after the owner logins retire, because the namespace's login to that region is minted with it. |
| `secretRegions.{selfRegion,regions}` | `""` | The regions of the role passwords: the primary births and pushes them, a replica reads them. Two or more ids without `selfRegion`, or ids with an empty `selfRegion`, fail the render. |

Each `databases[]` entry: `name` (isolated DB), `owner` (login role),
`passwordSecret` (Secret CNPG reconciles the role password from; empty →
`<instance>-<owner>`), `consumer.{blueprint,mode}` (Consumers-table display), and
`reflect.{secretName,namespaces}` (where to mirror the connection Secret).

An entry with `capability: postgres` is a capability binding instead: the platform writes it. With
`consumer.serviceAccount` the binding is for that one service account (`binding.path` lies under
`sa/<service account>/`), and `binding.previous` keeps the login of the path the Application leaves
until it runs on the new one. Both logins are members of the owner role of the one database. The
rules stand at `databases` in `chart/values.yaml` (SEC-622).

## Operational notes

- **Topology.** `active-hot-standby` renders the synchronous-replication shape
  (`synchronous_commit` + `synchronous_standby_names`) per ADR-0004, the
  Pillar-3 zero-tx-loss bar. This is a property of the *instance*, inherited by
  every consumer that shares it.
- **Two regions.** Under the topology contract a commit is confirmed only when
  TWO standbys have it on disk: the replica cluster of the PEER region and one
  instance of the writer's own region (`FIRST 2 (<peer>, <one instance>)`). So
  neither the loss of the region nor of the primary's node loses a confirmed
  write. With one instance per region the peer alone confirms and a failover
  goes to the peer.
- **When this holds.** Only while the region file carries
  `database.topology.peerStandby: true`. Continuum writes that value, nobody
  else: once the writer itself has reported for a minute that the peer's
  database follows and is caught up (a Ready Cluster is not that proof), and
  only where Continuum could also take the value back with the peer's region
  gone. Without it an instance has the synchronous standby inside its own region,
  as in one region, and the Continuum's condition `RegionLossUnprotected` says
  why a loss of the region could lose the newest writes. It stands too while the
  value is in the region file but the Cluster does not name the peer yet (a
  suspended or failed upgrade). That is so:
  - on a first install, until the peer has its copy;
  - while the peer's region is the one that holds the Git server Continuum
    commits to, or where that server lies in a region the Sovereign's registry
    does not know: with that region lost nobody could commit the release, and
    writes would stop. With a writer lease the value is set there too. If the
    standby's region is then lost or cut off, writes wait until this region holds
    the lease; they are never confirmed here alone while the other region could
    still promote its copy;
  - while the region cannot tell who holds the writer lease (the witness does not
    answer). A value that stands stays then;
  - for `topology.haInstances: 2`, whose only local standby would stop every
    write each time it restarts, and for a `sync.numSync` other than 1. The
    chart then does not declare the rule (annotation
    `openova.io/peer-standby-rule`) and Continuum leaves the instance alone.
- **Commit level.** `on` (flushed to the standby's disk) while the peer confirms:
  a promoted member replays everything it has received first, so waiting for the
  replay (`remote_apply`, used otherwise) protects no further write and lets a
  paused replay stop them all.
- **The local instance** is named by the database operator, which names another
  one when it is no longer Ready. Exactly one is named, because a longer list
  would let two local instances confirm a write the peer does not have. The
  operator runs with one replica: if it is lost together with the named
  instance, writes wait until the operator runs again on another node.
- **When the peer region is away**, writes WAIT (consistency before
  availability). Once it is lost, or its database does not follow the writer, for
  longer than `regionLossSeconds` (default 300), Continuum removes the value and
  writes go on with the standby inside the region. A peer that is there for a
  moment within every such span is never released. A group that is held up (its
  members or region files disagree, a move hangs, an Application of another
  repository depends on the instance) does not stop the release. Only a Git
  server that cannot be read, or an unreadable file of the instance itself, does:
  mend that first. Nor does the release come while the database of another
  region runs as a primary too: the writer would then confirm alone beside a
  second one, and a sovereign-admin first decides which of the two stays. When
  writes may be waiting and nothing is released, the condition `StandbyWaiting`
  names the reason.
  Continuum reads the writer's metrics port
  (`topology.networkPolicy.continuumNamespace`). A client that cancels a waiting
  commit gets an answer with a WARNING that the write may not be on the standby:
  such a write is not a confirmed one.
- **Writes wait and the writer's metrics cannot be read.** `StandbyWaiting` then
  says "the writer does not say whether its standbys follow", and nothing is
  released: no reading is no proof. Ask the primary itself:
  `kubectl -n <namespace> exec <primary pod> -c postgres -- psql -xc "select application_name, state, sync_state from pg_stat_replication"`.
  When the peer is listed as `streaming`, no write waits for it; mend the way to
  port 9187. When it is not and writes must go on, take the value out by hand:
  one commit in the writer's Gitea that deletes the line `peerStandby: true`
  below `database.topology` in the region file of the WRITER's region
  (`apps/<application>.yaml` in that region's folder), and in no other file. It
  stays out while the metrics cannot be read. From then on a loss of the region
  can lose the newest writes (`RegionLossUnprotected`). Continuum asks for the
  peer again once the metrics say for a minute that it has caught up.
  Where the Git server is away too, no step of the product ends the wait: Git
  has to come back first.
- **A peer that does not follow any more.** First find out which side has more.
  - *The peer region holds writes the local region lacks* (the condition says so
    in these words): the primary and the instance that had confirmed were lost
    together, and the instance promoted in the region had not received
    everything. The peer may then hold the ONLY copy of confirmed writes. **Do
    not clone it again and do not delete it: it is the source.** Nothing does so
    by itself. A sovereign-admin chooses: move the writer to the peer, which keeps
    those writes and loses what the present writer took since; or keep the
    present writer, and take the missing rows out of the peer by hand first.
    Moving: set the Application's placement `Primary` to the peer region AND set
    `database.topology.primary` to it in the region files of BOTH regions,
    without a promotion token. Continuum does not do it, its planned move waits
    until the peer follows.
  - *The peer has less* (its WAL is gone from the writer): it is cloned again
    from the writer. The writer's region is the only copy until that is done.
- **A peer promoted while it was behind.** When a region is lost while its peer
  was not confirming, the peer is still promoted: the alternative is no service.
  The writes confirmed since the release may exist only in the lost region. The
  condition `PromotedWhileBehind` and an event say since when writes had not
  waited, and by how many bytes the peer was last known to be behind; the
  condition stays, also after a restart and after the writer has moved back. Do
  not delete the lost region's volumes before those writes have been looked for.
- **Going back.** Never set back the Continuum controller ALONE while a region
  file carries `peerStandby`: the older one does not know the value and nobody
  would release it when the peer is lost. Remove the value from the region files
  first, or go back with the whole release (the older chart ignores it).
  Both leave one more step. After the upgrade every two-region database whose
  chart declares the rule has the hand-over mark of its lease on `main`, also one
  that never moved. A Continuum from before the lease branch takes the mark for a
  lease of somebody else: **as long as it is there, that database is not promoted
  when a region is lost**, and no planned move begins. So once every region runs
  such a version and no move runs, delete the mark of every group (`docs/RUNBOOKS.md`
  section 6.2, "Rolling Continuum back", has the commands).
- **Blast radius.** A shared engine is one StatefulSet / PVC / failover unit.
  Use a `private` instance for consumers that need isolation; `shared` is opt-in
  for the consumer that declares `instanceRef`.
- **Who may connect.** The network answers on 5432 to the bindings and to nobody
  else: the releases of each bound application, the namespaces a credential is
  reflected to, the service accounts of `databaseCredentials`, an access session,
  the instances and the secret store. The operator reads 8000 and 9187, the
  metrics collector 9187. In a pair the rule names the same consumers of the
  peer region. A binding is what opens the way: a client connected by hand with
  a copied password and no binding gets no connection. On a cluster without
  Cilium the refusal inside the instance's own namespace is only as strong as
  that namespace's other network policies.
- **No data loss on prune.** `Database` CRs use `databaseReclaimPolicy: retain`;
  the role and hub Secrets are written by ExternalSecrets from the owners'
  passwords in OpenBao, which outlive the release (SEC-231). Destructive teardown
  is an explicit operator action.
- **A login that was handed on.** A server without `databases[]` is logged in to
  with its own `<instance>-app`. Where an earlier version had that Secret copied,
  the next upgrade takes the copies away, renews the login once and restarts the
  workloads of the namespace that name the Secret
  (`templates/login-renewal.yaml`, SEC-644). The annotation
  `openova.io/login-renewal` on the Cluster says that a renewal is still due;
  `openova.io/login-renewal-record` says the same and outlives a rollback of the
  release. The next upgrade finishes such a renewal and takes both off. A
  workload that keeps its own copy of the password, or runs in another
  namespace, must take the new one itself.
- **Cold-install ordering.** The Cluster + Database templates are gated on the
  `postgresql.cnpg.io/v1` Capabilities check, so a misordered overlay surfaces
  as "no Cluster yet" rather than a hard install failure. The Flux `dependsOn
  bp-cnpg` makes the gate a no-op in practice.

## Render gate

`bash chart/tests/bound-consumers-render.sh` judges who reaches the instance on
which port, for one region, for both halves of a pair and for the platform's
three shared databases with the values of their kit slots.

`bash chart/tests/postgres-render.sh` asserts: cold-install (no CRD) → zero
resources; shared render → 1 Cluster + 2 Databases + 2 reflected Secrets + 2
managed roles (the reuse proof); active-hot-standby + sync → the sync GUCs;
singleton → no sync GUCs.
