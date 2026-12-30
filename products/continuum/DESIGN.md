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
| One actor | a Git lease file `continuum/transitions/<group>.yaml`, on the branch `continuum-leases` of the repository of the region files, compare-and-swapped through the writer Gitea. The Flux sources follow `main`, so a renewal (every 20 seconds while a transition runs) is no revision that a Kustomization has to apply. The file of the same path on `main` is the mark that handed the group's lease over, once; without it the lease is still on `main` (upgrade and rollback: ADR-0015, `docs/RUNBOOKS.md` 6.2) |
| Region loss | a peer whose `continuum-<region-id>` observations stop answering; acted on only with `spec.transition.autoPromoteOnRegionLoss: true` |
| Observability | each member's Continuum `status` (Ready condition, `transition`, `activity[]`) and its Application's `status.activity[]` → Jobs type `topology-transition`; the central dashboard (Cloud → Continuums) |
| Loss drill | the owner declares `clusters/<fqdn>/continuum/drill.yaml` in the region repository; each surviving region's Continuum measures the declared loss and commits a record (see Loss drill) |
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
