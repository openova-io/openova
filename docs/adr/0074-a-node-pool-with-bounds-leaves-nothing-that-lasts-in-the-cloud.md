# ADR-0074 — A node pool with bounds leaves nothing that lasts in the cloud

Status: Accepted
Date: 2027-01-01
Amended by: [ADR-0079](0079-each-region-makes-the-tokens-its-machines-join-with.md) in one consequence: each region makes and renews that token now
Amends: [ADR-0066](0066-a-node-pool-of-the-reference-cloud-with-bounds-is-a-scaling-group.md) in two points: decision 3 (the machine of a group is that of a fixed pool) for the token it joins with, and decision 6 (a wipe removes the groups first) for what a wipe proves. Everything else of that record stands.

## Context

- A scaling group starts machines by itself. The wipe removes the groups once, before the destroy. Until the destroy has ended, the Workspace of the Sovereign still runs and may make the group again. The passes after the destroy and the verification at the end did not look for groups or for their configurations.
- The list of the groups took any not-found, on any page, as the end of the list.
- The start data of a group stands in the cloud as long as the group. The start data of a fixed pool holds the region's agent token, which has no end, and, while the region pulls from the parent registry, the login of that registry.
- k3s takes a bootstrap token of the cluster as an agent's join token. The cluster removes such a token at its end. An agent that has joined comes back with its own client certificate (read in the source of k3s 1.35.0).

## Decision

1. **A wipe is finished only when the cloud listed no scaling group and no scaling configuration of the deployment.** The verification reads both, the groups before the servers: with no group left, no server comes after the list of the servers. A group that stands, or a list of groups that could not be read, also keeps the deployment's record, so the wipe can be asked for again.
2. **Each purge pass removes the groups and the configurations again**, before the servers.
3. **A list is an answer only when it was read to its end.** A page that fails, an item without an id or a name, an item that comes twice and a count the items do not match are errors. One answer means "this cloud has no scaling API": the gateway's own "not published", on the first page.
4. **The machines of a pool with bounds join with a token that ends.** The module takes `join_token`, a bootstrap token of the region's cluster, and `join_token_expires`. It plans no such pool without them, with the region's agent token, with an end that is past, or with an end more than 24 hours ahead. A fixed pool keeps its token.
5. **No login of the parent registry stands in a group's start data.** A region that still logs in there gets no pool with bounds.

## Patterns

Verification fails closed: what could not be read counts as left. The purge is repeated and idempotent. The join token is a short-lived credential, renewed by replacement; each renewal is a new configuration, and the group moves to it.

## Alternatives

| Alternative | Why not |
|---|---|
| Stop the Workspace before the first removal | The wipe also has to work when the Sovereign no longer answers |
| One bootstrap token without an end for the pool | It stands in the cloud as long as the group, like the agent token |
| The machine fetches its token at its start | It needs an identity of the machine that the region can check; the reference cloud has not been tried for one |
| A token that ends after minutes | The group starts a machine at any hour, so a valid token has to stand there; the end bounds how long one that was read is of use |

## Consequences

- **Whoever makes the token makes the next one before the end of the last.** Between an ended token and its successor a new machine does not join, and the plan of the pool is refused. Machines that run are not touched.
- **Nothing makes that token yet**, and the cloud definition passes none. Until it does, a pool with bounds is refused. That is wanted: it holds before a user can ask for such a pool.
- The module checks the form of the token and the end it is told. It cannot read the end the cluster holds: the maker of the token gives both from one source.
- A cloud whose scaling API does not answer at all leaves a wipe unfinished. Only "not published" says there is nothing to look for.

## Not measured

- A machine of a group that joins with an ending token, and its agent's restart after that end, on an installation.
- The removal of a group during a purge pass on the cloud itself. The tests use a stand-in.

## Shipped via

Plan task FND-713: the wipe, the module and their tests.
