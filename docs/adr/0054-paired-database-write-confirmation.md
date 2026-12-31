# ADR-0054 — A paired database confirms a write when the other region and one more local instance hold it

Status: Accepted
Date: 2026-12-31
Supersedes: ADR-0004 (the point: which instances confirm a write, and at what level), and the sentence of [ADR-0062](0062-a-shared-database-confirms-a-write-in-both-regions.md) that ADR-0004 stays in force whole for `bp-cnpg-pair` and `wordpress-tenant`

At its acceptance the decisions below are built and tested in renders and unit tests. They have not run on an installation of two regions.

## Context

- ADR-0004 lets a paired database confirm a write when the other region alone has replayed it (`remote_apply`, the standbys of the writer's own region excluded). A confirmed write then survives the loss of the writer's region.
- It says nothing of two other losses. When the machine of the writer is lost, the operator promotes a local instance, and no local instance had to hold the write: one that lags can open without it. When the other region is lost, nobody is left to confirm, and every write waits until a person changes the fence.
- `remote_apply` waits for the replay. A replay that is paused in the other region, by a long query or by hand, stops every write of the writer's region, although the data is safe.
- The shared databases (`bp-postgres`) already follow another rule, that of ADR-0062, and Continuum applies it (`products/continuum/DESIGN.md`). The charts `bp-cnpg-pair` and `wordpress-tenant` have the same shape and the old fence. Two rules for one kind of database are two behaviours in one failure.

## Decision

1. **A write is confirmed when the other region AND one more instance of the writer's own region hold it on disk.** `bp-cnpg-pair` and `wordpress-tenant` render exactly two synchronous names: the other region's member and one local instance that the database operator chooses among the ready ones. With a third name two local instances could confirm without the other region. `failoverQuorum` keeps the operator from promoting a local instance that may lack a confirmed write.
2. **The level is `on`, not `remote_apply`.** "Hold" means flushed to the disk of each synchronous standby. A member that is promoted replays what it holds before it opens, so nothing confirmed is missing, and a paused replay stops no write. A read on a standby may be older than the last confirmed write; no chart promises otherwise.
3. **The demand for the other region is a recorded state, written by Continuum alone.** It is the mark `database.topology.peerStandby` in the region's file in Git.

   | State | Who confirms | Mark |
   |---|---|---|
   | First start: the other region has not caught up yet | one local instance, at `replication.sync.commit` | none |
   | Both regions stand | the other region and one local instance, at `on` | `true` |
   | The other region is recorded as lost | one local instance | taken back |

   Continuum sets the mark after the other member has followed the writer closely for a minute, and takes it back when that member has been gone for `regionLossSeconds` (300 by default). It never sets a mark that it could not take back, so not while the Git server stands in the region that would be lost. A Cluster under this rule carries the annotation `openova.io/peer-standby-rule: "true"`; Continuum leaves every other Cluster alone.
4. **Continuum may read the metrics it decides by.** It reads the writer's own list of standbys on the metrics port, 9187. The charts' network policies and the platform's policies (`allow-cnpg`, `allow-catalyst-system`) admit the `continuum-controller` Pod to that port of the instance Pods, and nothing else is opened.
5. **The website database gets its local standbys.** In two regions `wordpress-tenant` runs `database.topology.haInstances` instances per region (three). The two that it adds in each region are part of the platform's protection, so the quota of an Organization's plan is raised by them and the usage meters leave them out: per region the customer is metered for the primary instance and its volume, as with one instance. The chart marks the Cluster with the label `openova.io/platform-standbys`, which reaches every instance and volume. The meters believe that label only on objects made on the host: one that the vCluster synced is the customer's and is metered in full, whatever its labels say. The platform tops up to three instances per region and no further; the Blueprint refuses a larger `haInstances`. A customer who wants more orders them with `database.cluster.instances` and is metered for every one.

**Where the rule does not hold.** The rule needs the topology contract, synchronous replication, `numSync: 1`, one peer region, and one or at least three instances per region. With two instances one restart of the only local standby would stop every write. Such a database keeps the fence of ADR-0004. With one instance there is no local standby: the other region alone confirms while the mark stands, and the loss of the machine is then covered by the other region.

**Consistency (CAP and PACELC).** CP while a region is being lost: until the loss is recorded, a write waits rather than being confirmed in one region only. EC in normal operation: every write pays for consistency with latency, one round trip between the regions; the local instance is waited for at the same time and adds nothing noticeable. After the record the demand is lower by a decision that stands in Git, and the database is available with one region.

**What a write costs when the other region is away.** It waits: for `regionLossSeconds`, plus the time of one commit and of one reconcile by Flux, together about six minutes with the defaults. It is not refused; a client with a shorter time limit sees that limit. Afterwards a write costs one local round trip. A write that is confirmed in this state is held by one region alone until the other one has caught up and the mark is back: `RegionLossUnprotected` on the Continuum resource says so.

## Consequences

- A confirmed write survives the loss of the region or of the primary's machine, and writes go on after either. It does not survive the loss of both regions, nor of the second region during the time in which the first is recorded as lost.
- The first start of a pair accepts writes before the second region exists, so an installation does not stand still. Those writes are confirmed in one region.
- The rule needs a Continuum that knows it. Under an older one no mark is ever written, and a pair would confirm in its own region alone; the charts and the controller therefore belong to one release.
- `wordpress-tenant` with `promotion.mechanism: manual` has nobody who writes a mark. It always waits for the other region and one local instance, and the loss of the other region stops writes until a person acts, as before.
- A paired website database takes four more instances over two regions, with their volumes. The Sovereign carries their cost; no customer is charged for them. A customer who orders two instances per region himself is metered for one while the platform tops them up to three.
- While the Git server stands in the other region and does not move by itself, for example after a planned move of the database, Continuum sets no mark and takes a standing one back. For that time the pair confirms in its own region alone.
- An upgrade of a pair that runs already lowers the protection for a time: the pair starts without a mark and confirms locally until Continuum has seen the other region follow for a minute and has recorded it. A website database that had one instance per region has no local standby yet, so writes are expected to wait until the first one is cloned, with every `promotion.mechanism`. In a region without room for that instance the wait does not end by itself: check the room before the upgrade.
- `bp-cnpg-pair` has no value that says "nobody writes the mark". A release of it with the topology contract but without a Continuum confirms in its own region alone for good; only a release made by hand can stand like that.
- "Writes go on" after the loss of a machine holds when the instances stand on different machines. `bp-cnpg-pair` requires that; `wordpress-tenant` leaves it to the operator's default, which prefers it.
- The quota is raised by what a two-region Sovereign adds, also for an Organization whose own website stands in one region: its quota is then larger than it needs, never smaller.

## Alternatives

- **`ANY 2` over all instances.** Two local instances could confirm without the other region; the loss of the region would lose confirmed writes.
- **`dataDurability: preferred`.** The operator lowers the fence by itself as soon as a standby is missing, without a record and without a measured time. A short break of the link between the regions would already confirm writes in one region.
- **Keeping the other region alone and repairing by hand.** This is ADR-0004. Every loss of a region stops writes until somebody comes.
- **A second controller in the charts.** Continuum already decides who is primary; two deciders over one fence can contradict each other.

**Patterns.** Desired state in Git with one writer; a fence with a quorum over two failure domains; graceful degradation by a recorded state; least privilege on the metrics port.
