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
| One actor | a Git lease file `continuum/transitions/<group>.yaml`, compare-and-swapped through the writer Gitea |
| Region loss | a peer whose `continuum-<region-id>` observations stop answering; acted on only with `spec.transition.autoPromoteOnRegionLoss: true` |
| Observability | each member's Continuum `status` (Ready condition, `transition`, `activity[]`) and its Application's `status.activity[]` → Jobs type `topology-transition`; the central dashboard (Cloud → Continuums) |
| A move and a drain take turns | while a transition of its region runs, each region's Continuum holds kured's own lock (the `weave.works/kured-node-lock` annotation of DaemonSet `kube-system/kured`, nodeID `continuum-<region>`, TTL 5 min renewed; it lapses by kured's own expiry if the controller is gone). A move starts only when its old and new primary regions hold it, and no step runs while kured drains a node there or its state there could not be read; the hold lasts while the move can still act, as this tick's evaluation says (not the stored record): a Failed move keeps it at most `rebootAgent.waitSeconds` after it failed, a move whose demotion re-issue bound is exhausted releases it, a Blocked move releases it until it acts again, and a record left in flight that the evaluation no longer walks (a move re-targeted back to the primary every file still names: Converged) holds nothing (condition `RebootAgentHeld`: True `HeldForMove`, False `ReleasedFailedMove` / `ReleasedReissueExhausted` / `ReleasedBlockedMove`); each wait is bounded (`rebootAgent.waitSeconds`, 1200) from when it began (a move the evaluation stops walking ends its wait, so a move asked for again later waits anew) and named (condition `Interrupted`), and the time a wait holds a step that has begun does not count against that step's phase deadline |

## Phases

For a group (an Application and the governed Applications in its
`spec.dependsOn`), in order:

1. **traffic-off** — dependents first. Commit `openova.topology.primary: <to>`
   to the old primary's file. The chart scales the app down there and CNPG
   demotes the cluster. Wait: the live HelmRelease applied it and the CNPG
   Cluster published `status.demotionToken` (stateless: HelmRelease Ready).
2. **data-primary** — backing services first. Commit `primary: <to>` and
   `database.topology.promotionToken: <token>` to the new primary's file. Wait:
   CNPG `status.lastPromotionToken == token`, Cluster Ready as primary,
   HelmRelease Ready.
3. **peers** — commit `primary: <to>` to every other region's file.
4. **traffic-on** — wait: HelmRelease Ready in the new primary, CNPG primary
   Ready, Application `Serving` not False.

**The writer's synchronous standbys.** A stateful member's writer confirms a
commit only when the peer region has it on disk (ADR-0004) and, where a region
runs several instances, one instance of its own region too, so that a failover
inside the region loses nothing either. It therefore waits while the peer region
is away. When the region is lost, or its member does not follow the writer, for
longer than `regionLossSeconds`, Continuum commits
`database.topology.peerLost: true` to the writer's file: in steady state as a
commit of its own, after a loss in the same commit as the promotion of step 2.
Until it is removed the chart takes the standby from the writer region's own
instances. Only the holder of the writer lease commits it, so a writer that is
cut off and about to be replaced never drops the requirement.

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
| Taken back after | 1 minute of readings that all follow with at most 16 MiB to flush, the region answering and its member applied as a standby | `peerLost` removed |
| Released after | more than `regionLossSeconds` without following, or of a lost region | `peerLost: true`, condition `PeerStandbyReleased` |
| Planned move begun after | the same minute, and at most 16 MiB received but not applied | until then the move is `Blocked` and says why |
| Named after | 1 minute in which writes may be waiting: the peer lags or cannot be read, or an instance of the writer's own region does not follow | condition `StandbyWaiting` with the reason; nothing is released by it |

One reading that says otherwise starts the clock again, so a stream that comes
and goes changes nothing in Git in either direction. The clocks are in memory: a
restart of Continuum only makes each step later. A region whose instances are not
read at all (a member without a synchronous standby) holds no move. A member that
is lost after a planned promotion is released from the new writer by the same
bounds. On a first install, writes go on without the peer once its base copy has
taken longer than `regionLossSeconds`, and the peer is named when it has caught
up. The reading proves the stream at that moment (the exporter may answer from a
cache of 30 seconds), not that it will last: if it ends, the second bound applies.

*The local instance* is chosen by the database operator, not by Continuum: it
names a Ready one and another when that one is no longer Ready. A drained or
crashed instance is replaced as soon as the operator sees it, one that hangs once
its readiness probe has failed. With every other instance of the region away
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

## Code

- `core/controllers/continuum/internal/transition` — the pure phase machine,
  dependency groups, the lease file format.
- `core/controllers/continuum/internal/observe` — read-only native observer +
  the `/v1/observations` HTTP transport.
- `core/controllers/continuum/internal/controller` — the tick loop: read Git,
  observe, evaluate, CAS the lease, make the one commit, write status, hold or
  release the reboot agent.
- `core/controllers/continuum/internal/reboot` — kured's lock: read it (and
  the node it cordons), take, renew and release the hold.
- `core/controllers/pkg/regionfile` — the one definition of the region file and
  of the two fields Continuum owns.

## Chart

`products/continuum/chart` (bootstrap-kit slot 62) renders in every region:
Deployment, read-only RBAC (+ status subresources, + a Role on DaemonSet
`kured` in the reboot agent's namespace: get and patch of its lock), `continuum-<region-id>`
Services for every region (own: selects local pods; peers: selector-less
stubs; ClusterIP — never a nodePort), NetworkPolicy, and the Continuum CRD in
`crds/` (byte-identical to bp-catalyst-platform's copy).
