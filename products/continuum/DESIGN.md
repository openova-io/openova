# Continuum — design (ADR-0015 D8)

Continuum moves the Primary of an Application group between regions **only by
committing to Git**. Flux applies each commit; CNPG demotes and promotes; the
chart moves its own traffic and DNS. Continuum waits on each operator's own
status between commits. It writes no workload object; besides Git and its own
status, its one write is the reboot agent's lock (below).

The pre-D8 design (an in-process 7-step sequencer that patched CNPG, HTTPRoutes
and PowerDNS, exec'd into pods and ran in region A only) is superseded and
deleted; see `docs/adr/0015-region-symmetric-gitops-and-native-topology-transitions.md`.

## What Continuum is

| Concern | Mechanism |
|---|---|
| Desired primary | `Application.spec.placement` → the application-controller renders the Continuum (`spec.desiredPrimaryRegion`) into every region file of the Application |
| The move | ordered commits to `regions/<region-id>/apps/<app>.yaml` of the Org repo |
| Waiting | native status: CNPG `status.demotionToken` / `status.lastPromotionToken` / Ready, HelmRelease Ready + applied values, Application `Serving` |
| One actor | a Git lease file `continuum/transitions/<group>.yaml`, on the branch `continuum-leases` of the repository of the region files, compare-and-swapped through the writer Gitea. The Flux sources follow `main`, so a renewal (see How many commits a lease writes) is no revision that a Kustomization has to apply. The file of the same path on `main` is the mark that handed the group's lease over, once; without it the lease is still on `main` (upgrade and rollback: ADR-0015, `docs/RUNBOOKS.md` 6.2) |
| Region loss | a peer whose `continuum-<region-id>` observations stop answering; acted on only with `spec.transition.autoPromoteOnRegionLoss: true` |
| Observability | each member's Continuum `status` (Ready condition, `transition`, `activity[]`) and its Application's `status.activity[]` → Jobs type `topology-transition`; the central dashboard (Cloud → Continuums) |
| Loss drill | the owner declares `clusters/<fqdn>/continuum/drill.yaml` in the region repository; each surviving region's Continuum measures the declared loss and commits a record (see Loss drill) |
| A move and a drain take turns | while a transition of its region runs, each region's Continuum holds kured's own lock (the `weave.works/kured-node-lock` annotation of DaemonSet `kube-system/kured`, nodeID `continuum-<region>`, TTL 5 min renewed; it lapses by kured's own expiry if the controller is gone). A move starts only when its old and new primary regions hold it, and no step runs while kured drains a node there or its state there could not be read; the hold lasts while the move can still act, as this tick's evaluation says (not the stored record): a Failed move keeps it at most `rebootAgent.waitSeconds` after it failed, a move whose demotion re-issue bound is exhausted releases it, a Blocked move releases it until it acts again, and a record left in flight that the evaluation no longer walks (a move re-targeted back to the primary every file still names: Converged) holds nothing (condition `RebootAgentHeld`: True `HeldForMove`, False `ReleasedFailedMove` / `ReleasedReissueExhausted` / `ReleasedBlockedMove`); each wait is bounded (`rebootAgent.waitSeconds`, 1200) from when it began (a move the evaluation stops walking ends its wait, so a move asked for again later waits anew) and named (condition `Interrupted`), and the time a wait holds a step that has begun does not count against that step's phase deadline |

## Phases

For a group (an Application and the governed Applications in its
`spec.dependsOn`), in order:

1. **traffic-off** — dependents first. A database is demoted only when the new
   primary's region shows that it runs no primary, and no other region that
   answers runs one: a region back from a loss keeps its primary until its Flux
   has applied the files, and would record the token without following. The same
   holds where a replaced move had already named a third region in that file.
   While it waits, a database that is not demoted yet goes on writing; one that
   this move or a replaced one has already demoted has no writer until the
   target answers and the move goes on. A person who sets the Primary back to
   the old region gets it back there, as long as no database of the group has
   been named the primary in the target's file; after that the group waits for
   the target, or leaves it as a lost region where automatic promotion is on.
   Commit `openova.topology.primary: <to>`
   to the old primary's file. The chart scales the app down there and CNPG
   demotes the cluster. Wait: the live HelmRelease applied it and the CNPG
   Cluster published `status.demotionToken` (stateless: HelmRelease Ready).
2. **data-primary** — backing services first. Commit `primary: <to>` and
   `database.topology.promotionToken: <token>` to the new primary's file. Wait:
   CNPG `status.lastPromotionToken == token`, the Cluster runs a primary (one
   instance that is gone for good holds nothing up here), HelmRelease Ready.
3. **peers** — commit `primary: <to>` to every other region's file.
4. **traffic-on** — wait: HelmRelease Ready in the new primary, CNPG primary
   Ready, Application `Serving` not False.

A move that is called back while it runs can leave a group with some members
already promoted in the target and others demoted and promoted nowhere. The new
move takes over the tokens of the latter (`handOver` in the record) and promotes
them with these before it demotes them again, so their last writes go along.

**The writer's synchronous standbys.** While a stateful member's region file
carries `database.topology.peerStandby: true`, its writer confirms a commit only
when the peer region has it on disk (ADR-0004, ADR-0054) and, where a region runs several
instances, one instance of its own region too, so that a failover inside the
region loses nothing either. It then waits while the peer region is away.
Continuum alone sets and removes the value, in the writer's file: in steady state
as a commit of its own, at a move in the commit of the promotion. Without it the
chart takes the standby from the writer region's own instances. Only the holder
of the writer lease commits, so a writer that is cut off and about to be replaced
never drops the requirement.

*A positive mark.* The requirement is what has to be asked for, never what has to
be released first. So each half alone behaves as before: a chart that knows the
field but no controller that writes it renders the standby inside the region; a
controller that knows the rule applies it only to a Cluster whose chart declares
it (annotation `openova.io/peer-standby-rule: "true"`). A Cluster without the
annotation is planned without any
reading of its standbys and gets none of the conditions below. The charts that
declare it are `bp-postgres`, `bp-cnpg-pair` and `bp-wordpress-tenant`.

*No requirement that nobody could release.* The release is a commit to the writer
Git server. Without a writer lease that server stays where it is: if it lies in
the peer region, the loss of that region takes the release with it. So the value is
then set only while the Git server lies outside the peer region, and a value that
stands is removed as soon as this no longer holds. With a writer lease the value is
set wherever the lease is (below). No region, or one that is not in the Sovereign's
region registry, counts as "not possible". Until then the condition
`RegionLossUnprotected` says that the loss of the region could lose the newest
writes, and why.

*Which region that is, is asked now.* With the writer lease (`writer.witnessURL`)
it is the region that holds the lease at the moment of the decision, as this
region's own holder of the lease knows it, and not the region of the start
(`git.writerRegionID`, which counts only without the lease). After the Git writer
was moved, the rule therefore looks at the region it was moved to.

*Who may confirm alone.* When only the link between the regions is cut, both live.
The holder of the lease can then promote its own copy while the database in the
other region still runs, so a writer that did not wait would confirm writes the new
one never sees. This is a choice of consistency before availability under a
partition: a writer waits for its standby also while the holder lies beside that
standby, and one record per database at the witness (slot
`<sovereign>/alone/<namespace>/<app>`) says who has every confirmed write:

| Record | Meaning | Who may take it |
|---|---|---|
| `<writer>+<standby>` | the writer waits, both have every write | either region, the first one wins |
| `<region>` | that region may confirm alone | no other one, except with a demotion token |
| none | never recorded | the writer, to go on alone; nobody is promoted without a token |

It is a register changed by compare-and-swap on its generation, and only by the
holder of the writer lease. It is taken before the commit that needs it is written:
the end of a writer's wait, its demotion, a promotion. A loss move takes it for
every database of the group before anything moves. It goes back to both regions when
nothing moves and the writer was seen to wait for a caught-up standby for a minute,
not earlier than `regionLossSeconds` after it was taken.

The right does not run out with the lease, because the database would not notice: the
Continuum could no longer write its file. It needs no such clock either. A writer
that waits stops by itself, in the moment the link is cut and with no word from
anybody; a writer that may go on alone keeps every other region from being promoted
for as long as it holds the right. What follows:

- *Lease and database apart, the standby's region lost or cut off:* writes wait
  until the database's region holds the lease (by itself with automatic promotion,
  else by a person who promotes the Git writer), and go on then.
- *A region that went on alone and is then lost:* nothing is promoted by itself; the
  other region may lack confirmed writes. The condition says so. It ends when the
  region is back. If it is gone for good, a sovereign-admin names the other region
  as `primary` in every region file in Git and gives those writes up.
- *The Primary is changed while the writer's region is lost:* the new region takes
  the right and is promoted without a token. If it cannot have the right, the move
  waits and says why.
- *A region lost in the middle of a planned move, before its demotion token was
  read:* the move waits for that region.
- *The witness does not answer:* no wait is ended and nothing is promoted.

*The files follow the record.* Each region commits to its own Git server, so a
region promoted while the link was cut is the writer by its own files only. When the
lease then goes to the other region, the files there still name the old writer, and
the mirror would carry them back over the promotion. So the holder first brings its
files in line with the record: where the record names another region alone and that
region runs as the primary, or cannot be asked, it is written as the primary. A file
in which a region names itself and asks for no wait stands: a person wrote it.

The register has the consistency of the lease itself: the Worker compares and writes
in two steps of its store. A database whose chart does not know the value, or in a
Sovereign without a writer lease, is planned without a record.

*Not known is no region.* A holder is named only for as long as it may still act:
this region by its own last successful write to the witness, another one from the
moment its last new generation was read here, both by this region's own clock and
less the safety margin. An answer that says nothing new does not extend it. When
the witness does not answer for that long, no region is named, this one least of
all: nothing is asked for, a value that stands is not taken back, nothing is
committed, and the condition says that the holder is not known.

*A decision is committed in the hold it was made in.* Every hold has a term of its
own; one that ended and began again is another term. The holder and its term are
read once, before the evaluation, and compared again at every commit. If they
differ the commit is dropped and the next evaluation decides anew. This is the
fencing of a decision in flight; between two regions no compare-and-swap in Git
can do it, since each commits to its own Git server.

*Released in every evaluation.* The release does not depend on the health of the
group. It is judged for every member's own writer also while the members or the
region files disagree, while a move hangs, and while the group cannot be moved at
all: it spans repositories, its `dependsOn` has a cycle, or a neighbour's region file
does not parse. Such a group is `Blocked`, and is evaluated per repository for its
clocks, its lease file, its conditions and the release alone, so nobody else's
Application can keep a shared database waiting. A commit of the plan itself goes
first, the release follows at the next evaluation. Git that cannot be read, a lease
file or a member's own region file that does not parse still stop it, because
there is nothing safe to commit to.

*What counts as following.* A Ready replica Cluster proves only that its
PostgreSQL runs: one whose WAL receiver fails for ever is Ready too. So the
observation of the writer's region reads the present primary's own
`pg_stat_replication` from the metrics port of that instance
(`status.currentPrimary`, 9187; no credential): the rows with the peer Cluster's
name, and how far each is sent, flushed and applied. A row alone proves nothing:
a former writer that comes back with writes of its own keeps one, because it
reports the end of its OWN log, ahead of anything the present writer has sent it.
**A connection follows only if its flushed position is not ahead of the sent
one**; the exporter shows no state, and this rule needs none. The answer is yes,
no or unknown; unknown releases nothing and takes nothing back.

| Bound | Value | Effect |
|---|---|---|
| Set after | 1 minute of readings that all follow with at most 16 MiB to flush, the region answering and its member applied as a standby | `peerStandby: true` |
| Removed after | more than `regionLossSeconds` without following, or of a lost region; at once where the removal could no longer be committed | `peerStandby` gone, condition `RegionLossUnprotected` |
| Not removed | while the database of another region runs as a primary too | the mark stays, condition `StandbyWaiting` names that region |
| Planned move begun after | the same minute, and at most 16 MiB received but not applied | until then the move is `Blocked` and says why |
| Named after | 1 minute in which writes may be waiting: the peer lags or cannot be read, or an instance of the writer's own region does not follow | condition `StandbyWaiting` with the reason; nothing is released by it |

One reading that says otherwise starts the clock again, so a stream that comes
and goes changes nothing in Git in either direction; a peer that follows once
within every `regionLossSeconds` is therefore never released. The clocks are in
memory: a restart of Continuum only makes each step later. On a first install no
write waits for the peer before it has caught up. The reading proves the stream at
that moment (the exporter may answer from a cache of 30 seconds), not that it will
last: if it ends, the second bound applies.

*A peer that is ahead* (its flushed position lies past what the writer sent) can
hold the only copy of confirmed writes: the primary and the instance that had
confirmed were lost together. Continuum then neither moves the writer nor touches
the peer, and the condition says "the peer region holds writes the local region
lacks". What a sovereign-admin chooses is in `platform/postgres/README.md`.

*In Git is not applied yet.* While `peerStandby` stands in Git and the writer's
Cluster does not name the peer (Flux has not come to it, or the upgrade failed)
no write waits for the peer. `RegionLossUnprotected` says so and the gap below
stays open until the Cluster names it.

*The record of a gap.* From the moment a writer does not wait for its peer the
group's lease file keeps, per member, `gaps`: the writer, since when, and the last
known distance of the peer in bytes (the exporter gives distances, not absolute
positions; written at most every six hours while only the distance changes). Everything
confirmed before that moment is in the peer. The entry goes when the peer
confirms again. If the peer becomes the writer through the loss of the region
while the entry stands, it moves to `promotions`, which Continuum never removes: the
condition `PromotedWhileBehind` is written from it, and one event at the
promotion. A planned move begins only at a peer that follows, so it makes no such
entry.

*A gap goes along with its member.* The lease file belongs to a group, and a group
is named by its members: when an Application joins or leaves, another file begins.
The records of a member (a gap that is open, a promotion out of one) are carried
into it from the file of the group the Continuum's status names last, in the same
commit as the first one of the new group. So the time a copy was behind is counted
from its true beginning. `moves` in the file counts how often the records of a
member were carried; the file with the higher count is the later one, so an older
file that is met again brings back no gap that was closed in between. A former file
that cannot be read is named in the status until it was. The status is the only
pointer to the former file: with a Continuum that was deleted and made again, or
with an Application whose repository changed, the count begins anew. When such a
Continuum later comes back to an older group whose file has the higher `moves`,
the gap that is open now and the promotions out of one are lost as well. The
record at the witness of who may confirm a write alone is not touched by this.

*What a person sees.* `RegionLossUnprotected`, `StandbyWaiting` and
`PromotedWhileBehind` are conditions of the Continuum resource, and one event is
written when one of them appears. `RegionLossCovered` is always there for a member
with a database and two regions: `True` while a write waits for the peer, `False`
with the reason in its message (also while the writer still names a peer that is
ahead of it), `Unknown` where that cannot be read, which is
never shown as covered. The time of its last change says since when. The Continuum
page of the console shows it per database and for the installation. In the region
of the writer the controller also reports `continuum_region_loss_uncovered`; the
alert `RegionLossNotCovered` is sent when it stands at 1 for 15 minutes, and ends
with it.

*The local instance* is chosen by the database operator, not by Continuum: it
names a Ready one and another when that one is no longer Ready. A drained or
crashed instance is replaced as soon as the operator sees it, one that hangs once
its readiness probe has failed. The operator runs with one replica: while it is away
nobody names another instance, and `StandbyWaiting` says so. With every other instance of the region away
writes wait, as they do in one region, and `StandbyWaiting` names them.

Each phase has a deadline (`phaseTimeoutSeconds`, default 900). Past it the
phase reports `failed` and the group reports Failed; the machine keeps
evaluating and resumes by itself if the native condition later holds. A
step's clock stands still while the reboot gate holds it (at most
`rebootAgent.waitSeconds` per wait), so waiting for a drain does not fail it.

A demotion that does not complete is issued again. When the old primary's
instance restarts while CNPG applies the demotion (its node drained), the
instance manager demotes it at start-up without a token and the operator never
publishes one. Seen from the Cluster's own status (no instance reported as
primary, no switch in progress, Ready, no token) for a minute, traffic-off is
run again: the old primary's file names it primary once more, and when its
Cluster runs a primary the demotion is committed again (at most 3 times;
condition `Interrupted`, reasons `DemotionInterrupted` /
`DemotionReissueExhausted`). It happens only inside traffic-off, before
anything is committed to the new primary.

## Loss drill

A loss drill measures what ADR-0027 R1 promises: how long a survivor needs to
serve again after the writer region is lost, and how much confirmed data is
gone. It measures Git today. The database pair, OpenBao and the edge names have
no measurement yet, so the gate check CTL-G10 stays red at its step 7 and names
them.

The owner of the Sovereign declares the drill as desired state, on the writer's
Git server:

```yaml
# clusters/<fqdn>/continuum/drill.yaml of the region repository
name: first-loss          # a name runs once; the next drill needs a new one
lostRegion: <region-id>   # must be the writer region
from: 2027-01-10T08:00:00Z
until: 2027-01-10T08:45:00Z   # at most one hour after from
```

and takes that region down inside the period. Continuum never causes the loss,
and the gate only reads what a drill recorded. The promotion stays the one
commit of ADR-0027 R4: the drill neither starts nor hastens it.

1. **armed**: from `from` on, each other region's Continuum commits a numbered
   line with its time to the lost region's Git server every 20 s.
2. The line whose commit fails while the region answers no observation either
   marks the loss. A later confirmed line takes the mark back: it was a break.
3. **recovering, recovered**: once this region holds the writer lease and the
   writer value names it, it reads from its own Git server the last line that
   arrived there, and commits the record there. The first commit that server
   accepts ends the recovery time. Before the promotion nothing is written to
   it, because it is still a mirror.
4. **expired**: the period ended without a loss. **failed**: the writer moved
   and no loss was measured: it was not seen from its start, for example after a
   restart of the measuring Continuum; the lost region answered again before the
   first commit on the survivor, as in a planned move; or a line arrived after
   the loss was seen. Neither carries a number.

Each commit on the survivor's own Git server asks for the writer lease again
right before it (ADR-0027 R3). A declaration that is left standing after its
period writes nothing when its drill was never armed.

The record is `clusters/<fqdn>/continuum/drills/<name>/<region-id>.json`. Beside
the numbers it carries the times they come from; CTL-G10 computes the numbers
again and compares them with R1. The numbers are rounded upwards: the recovery
runs from the last confirmed line (its time is taken before the commit is sent),
the loss of data from the last line the survivor holds. Both exceed the truth by
up to the 20 s between two lines, one tick and the timeouts of the calls. All
times come from the survivor's clock. When the survivor holds no line of the
drill, its copy may have stopped long before: the record then carries no bound
for the loss of data, and the gate check says so.

In two cases the loss of data is larger than the number. A region that returns
for less than 20 s, between two lines, and is lost again is not seen: the number
is then too small by at most that time. And when only the link between the
regions breaks, the writer region lives and goes on accepting its users' commits
until its lease ends, up to about 60 s after the loss was seen: these commits are
lost and not counted. A region that is really taken down accepts none.

The drill runs only where the writer lease does (`writer.witnessURL`). To the
survivor a broken link between the regions looks like a loss; the lease, not the
drill, keeps a second writer out.

## How many commits a lease writes

Every write of the lease file is a commit in the Git history of the
installation, also on the branch `continuum-leases`. The file counts its own
commits of the day (`commits`, UTC), together with the region-file commits they
fence; the hand-over takes the count along and is one of them. Four rules keep
the number small, also while the writer of a database runs outside the region
that holds Git. For one fault that lasts all day they come to less than 200 commits:

| Write | Rule |
|---|---|
| A step of a transition, a release, a gap that opens or closes | written at once, because it fences or records a loss |
| The lease of a move that stands still | always renewed. The first 40 renewals of a day are of a lease of 60 seconds; after them the lease is 10 minutes longer and is renewed 40 seconds before its end |
| The last position of an open gap | at most every six hours |
| A writer is made to wait for its standby again | the first three times in 24 hours at once, then two hours apart |

A changed text alone is no reason to write: the Continuum status carries the
running text.

A move never loses its lease because of a number of commits. Every write
compares and swaps the file, which stops a write on an old state, but not a
region that has read the newest file and sees the installation differently: it
would undo the steps of the other. Only the lease that is held keeps it out.
The longer lease has a price: when the region that holds it is lost while a move
has already stood still for about 20 minutes of that day, the other region goes
on after at most 11 minutes instead of one. A controller that restarts in the
region of the holder goes on at once.

The number is therefore an aim, not a stop. A day of several faults or of many
moves may pass it.

A writer that is made to wait for its standby and is released again, over and
over, is a fault to be seen, not only to be slowed down. A request counts once
the region file in Git shows it: the lease is written first and only announces
it (`setting`), so a region-file commit that is refused or loses its swap counts
for nothing and is tried again at the next tick. An outage that the
writer itself reports does not count towards the three, so a standby that drops
out a few times a day is waited for again as soon as it follows; that ends for
the day when the group has made 100 commits. `RegionLossUnprotected` says how
often it happened, when the writer is asked to wait again, and the two causes to
look for: a standby or a connection that comes and goes, or regions that are not
named alike to the Continuum of each region. Until then the loss of the region
is not protected, and the condition says that too.

Three metrics on the metrics port of the controller carry the state, for each
group and each of its databases: `continuum_lease_commits_today`,
`continuum_lease_renewals_today` and the aim, `continuum_lease_commits_bound`.
Databases that move together share one lease file and so one number. The
collector of the region keeps all three, so an alert has values to read.

## Code

- `core/controllers/continuum/internal/transition` — the pure phase machine,
  dependency groups, the lease file format and the bound on its commits.
- `core/controllers/continuum/internal/observe` — read-only native observer +
  the `/v1/observations` HTTP transport.
- `core/controllers/continuum/internal/controller` — the tick loop: read Git,
  observe, evaluate, CAS the lease, make the one commit, write status, hold or
  release the reboot agent.
- `core/controllers/continuum/internal/reboot` — kured's lock: read it (and
  the node it cordons), take, renew and release the hold.
- `core/controllers/continuum/internal/drill` — the loss drill: its
  declaration, the numbered lines and the record.
- `core/controllers/pkg/regionfile` — the one definition of the region file and
  of the two fields Continuum owns.

## Chart

`products/continuum/chart` (bootstrap-kit slot 62) renders in every region:
Deployment, read-only RBAC (+ status subresources, + a Role on DaemonSet
`kured` in the reboot agent's namespace: get and patch of its lock), `continuum-<region-id>`
Services for every region (own: selects local pods; peers: selector-less
stubs; ClusterIP — never a nodePort), NetworkPolicy, and the Continuum CRD in
`crds/` (byte-identical to bp-catalyst-platform's copy).
