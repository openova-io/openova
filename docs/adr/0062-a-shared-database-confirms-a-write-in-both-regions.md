# ADR-0062 — A shared database confirms a write in both regions while its peer follows

Status: Accepted
Date: 2026-12-30
Supersedes: ADR-0004 in part: for the databases of `bp-postgres` under the topology contract, the standby list `FIRST 1 (<replica>)`, the commit level `remote_apply` and the break-glass `ALTER SYSTEM`. For `bp-cnpg-pair` and `wordpress-tenant` ADR-0004 stays in force whole.

> **Status (2026-12-31) — replaced in one point (ADR body is immutable; note only):** `bp-cnpg-pair` and `wordpress-tenant` now follow the same rule, by [ADR-0054](0054-paired-database-write-confirmation.md). ADR-0004 stays for a pair that does not meet the conditions named there.

At its acceptance the decisions below are built and tested on PostgreSQL servers and in renders. They have not run on an installation of two regions.

## Context

- ADR-0004 asks that a confirmed write survives the loss of its region, and expected the database operator to name the other region's replica as the synchronous standby. The operator names only the instances of its own `Cluster`; the other region's member is a `Cluster` of its own. So the shared databases confirmed a write inside the region that can be lost, and the other region followed asynchronously.
- Naming the other region's member alone has two faults. When that region is away every write stops, with nobody to end it. And a failover inside the writer's region can promote an instance that lacks a write the other region had confirmed.
- ADR-0027 R1 promises that a database pair at `dataDurability: required` loses nothing when a region is lost, and that the survivor is writable within 15 minutes. Both must hold also for the survivor that is the writer.

## Decision

### 1. The mark `database.topology.peerStandby`

The region file of a shared database carries `database.topology.peerStandby: true` while its writer has to wait for the peer region. Continuum alone writes it, by a commit to the writer Git server. It says what is asked for, never what is to be released: without it the chart renders the fence it had before, a standby inside the writer's region, so a chart or a controller that knows the mark is harmless beside one that does not. The chart declares on the `Cluster` that it knows the rule (annotation `openova.io/peer-standby-rule`), and Continuum leaves a `Cluster` without that annotation alone.

### 2. With the mark: consistency before availability

A commit returns when the peer region's member and one instance of the writer's own region have it: `FIRST 2 (<peer>, <one own instance>)`, `dataDurability: required`, `failoverQuorum: true`. The list has exactly these two names, because a third would let two instances of one region confirm a write that the peer lacks. With one instance per region the peer is the only name. In the terms of CAP and PACELC this is the consistency side of both: with the peer away, writes wait; with it there, each commit pays the round trip between the regions.

The rule does not apply to `topology.haInstances: 2`, whose only local standby would stop every write at each restart, nor to `replication.mode: async` or a `sync.numSync` other than 1.

### 3. The commit level is `on`

With the mark `synchronous_commit` is `on`: both standbys have flushed the write to disk. A promoted member replays everything it has received before it accepts a write, so waiting for the replay (`remote_apply`) protects no further write, and a paused or conflicting replay would stop all of them. What `remote_apply` adds is that a read on the standby sees the write; no consumer of the shared databases reads from a standby. Without the mark the level stays `remote_apply`, as before.

### 4. When the mark is set

- In steady state, once the writer itself has reported for one minute that the peer's member streams and is at most 16 MiB behind. A `Ready` replica `Cluster` is not that proof.
- At a planned move, in the commit that promotes the new writer. The former writer has handed over every write by then, and no write is to be confirmed in one region only. This commit does not wait for the minute of proof: see the consequences.
- Never where Continuum could not take it back: the Git server it commits to lies in the peer's region or in no known region, and the commits do not move by themselves (a writer lease with a witness and automatic promotion).

  *Note (CTL-834).* With a writer lease the mark is set wherever the lease is, also when its holder lies beside the standby. The exception for commits that move by themselves is gone, and so is the reason for a writer that does not wait: when only the link between the regions is cut, the holder can promote its own copy while this writer still runs, and both would confirm. So one record per database at the witness says which region may confirm alone. It is taken by compare-and-swap, before the mark is taken back, before a demotion and before a promotion; a region that cannot take it does not move. This is consistency before availability under a partition, and it has a price that is accepted: a region that went on alone and is then lost, or that is cut off from the witness while it goes on alone, is not replaced by itself, because the other one may lack confirmed writes. While no region can be named as the holder the mark is neither set nor taken back. Without a writer lease the point stands as written. `products/continuum/DESIGN.md` has the details.

### 5. Without the peer: availability again

When the peer's region is lost, or the writer says that the peer does not follow, for longer than `regionLossSeconds` (default 300), Continuum removes the mark and writes go on with the standby inside the region. This is desired state in Git; nobody runs a command on the database. A reading that says neither yes nor no counts for neither side: it sets nothing and releases nothing.

The mark also stays while the database of another region runs as a primary too. The writer would otherwise confirm alone beside a second writer, and the two histories would part. A person decides first which one stays. A region that only does not answer is no such proof, and the mark is removed at the bound.

## Consequences

- **What can be lost.** While the mark stands in Git and on the `Cluster`, the loss of either region, or of the primary's node, loses no confirmed write. Without it, the writes confirmed since the release exist in the writer's region only and are lost with it until the peer has caught up. The peer is still promoted then, because the alternative is no service.
- **How long writes can stop.** For `regionLossSeconds`, plus one evaluation of Continuum and the time in which Git reaches the `Cluster`, when the peer's region is lost or the peer is seen not to follow. A restart of Continuum begins the count anew, so each restart in that time adds what had already passed. A peer that follows for a moment within every such span is never released. After a planned move the same bound holds, counted from the moment the new writer says that its peer does not follow. If the peer's region answers but the writer's metrics cannot be read, or Git cannot be read or written, or another region runs a second primary, there is no bound: only a person ends that wait. With unreadable metrics he removes the mark from the writer's region file (`platform/postgres/README.md`); without Git no step of the product does it.
- **How a person sees it.** On the Continuum resource, each with one event: `StandbyWaiting` after one minute in which writes may be waiting, with the reason; `RegionLossUnprotected` while a loss of the region could lose confirmed writes, with the reason; `PromotedWhileBehind`, for as long as the lease of the group exists (a branch `continuum-leases` that is lost or made again loses it), when a peer was promoted out of such a time, with since when and how far it was known to be behind.
- **What the upgrade itself changes.** In an installation of two regions, before any mark is set: the annotation on the `Cluster` and one more allowed source on the metrics port. With `topology.haInstances: 1` also the synchronous block goes, and `synchronous_commit` on the replica, because that one instance has no standby of its own to name; until the mark is set nothing confirms a write there but the primary.
- **What does not change.** An installation of one region renders as before. The write path of an application is the same; a client that cancels a waiting commit gets the server's warning, and such a write is not a confirmed one.
- **Going back.** An older Continuum beside a region file that carries the mark would never release it: remove the mark first, or go back with the whole release (`platform/postgres/README.md`). Neither is enough by itself. The first gap of a database is written to its lease, and that hands the lease over to the branch `continuum-leases`; so after the upgrade every database under this rule, also an idle one, carries the hand-over mark on `main`. A Continuum from before the lease branch obeys that mark as a lease of another holder and promotes nothing when a region is lost, until the file is deleted per group (`docs/RUNBOOKS.md` section 6.2). If that is forgotten, the loss of the writer's region leaves its databases without a writer until a person deletes it or installs the newer version.

## Alternatives

- **The peer alone, `FIRST 1 (<peer>)`.** Rejected for more than one instance per region: a failover inside the region can lose a confirmed write.
- **`remote_apply` with the mark.** Rejected: see decision 3.
- **Always wait, and break the glass by hand, as in ADR-0004.** Rejected: the loss of one region would stop the shared databases of the other one until a person acts, against ADR-0027 R1.
- **Let the operator relax the fence (`dataDurability: preferred`).** Rejected: a write would be confirmed without the peer at the first interruption, with no commit and no record of it.

## See also

- `products/continuum/DESIGN.md` (the bounds and the readings) and `platform/postgres/README.md` (what a sovereign-admin does)
- ADR-0015 decision D8 and ADR-0027 (the moves and the loss of a region)
