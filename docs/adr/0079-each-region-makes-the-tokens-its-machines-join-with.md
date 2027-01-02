# ADR-0079 — Each region makes the tokens its machines join with, and every one of them ends within a day

Status: Accepted
Date: 2027-01-01
Amends: [ADR-0076](0076-a-given-machine-joins-as-a-worker-with-a-secret-that-ends.md) in decision 4 and the first consequence (the seam `JoinGrants` is replaced by a request in the status, and a maker exists); [ADR-0074](0074-a-node-pool-with-bounds-leaves-nothing-that-lasts-in-the-cloud.md), [ADR-0068](0068-node-pool-bounds-autoscaler-writes-the-count.md) and [ADR-0066](0066-a-node-pool-of-the-reference-cloud-with-bounds-is-a-scaling-group.md) where they say that nothing makes that token. Everything else of those records stands.

## Context

- A machine of a pool with bounds, and a machine the Sovereign did not create, may join only with a token that ends (ADR-0074, ADR-0076). Nothing made one, so both were refused.
- K3s takes a bootstrap token of Kubernetes: a Secret `bootstrap-token-<id>` in `kube-system` with an end. The cluster refuses it after its end and removes it. An agent that joined comes back with its own client certificate, so the end of its token does not touch it.
- Who may create Secrets in `kube-system` may let a machine into the cluster. Kubernetes cannot narrow a creation to a name or a type by a Role.

## Decision

1. **One maker in each region: the controller `join-tokens`.** It is a third controller of the binary `machine-controller`, in a Deployment of its own with an account of its own. It serves the cluster it runs in and knows no other region. One replica works, held by leader election.
2. **The pools of a region share one token.** It is good for 22 hours. The next one is made when 11 hours are left. Each is removed at its own end, never because a newer one exists. The two times are constants: the modules and the admission rule refuse more than 24 hours.
3. **The token and its end stand together in the Secret `catalyst-infra/k3s-join-pools`, written in one step.** The cloud definition of each pack names that Secret in the environment of the pool's Workspace, only for a pool with bounds. No value is in Git, in a ConfigMap or in the composite resource.
4. **A record without a token says how it stands.** The ConfigMap `catalyst-infra/join-tokens` has the id and the end of each living token, when the maker last worked and what went wrong. The id is written before the token is made, so a renewal that breaks off leaves nothing unnamed. Two makers meet at the version of this record, where the second is refused before it makes a token, and at the Secret of the pools, where one that has made a token already is refused and takes it back.
5. **A failed renewal takes nothing away and is told.** The sentence is in the record, in a warning event, and on the page of the worker pools, which refuses new bounds meanwhile. Eleven hours are left to repair it.
6. **The token of an enrolled machine comes from the same maker and is another token.** It is good for two hours and made for one join. The worker controller asks in `status.joinRequestedAt`; the maker answers in `status.grant` with the id, the end and the version of the entry in OpenBao, where the runner reads it. The cluster does not count its uses: it serves one join because it is taken back, when the Node of that machine is there, when a run breaks off, when the agent registers no Node within 30 minutes and when the order goes. Until then, two hours at most, a second machine could join with it. When the Node that appears is another machine (`NodeOfAnotherMachine`), it is not taken back before its own end. A second try gets a new one, and no token is asked for while the Machine is gone or not enrolled. The two cannot be one token: that of the pools has to stand in the cloud for hours and serves many machines; that of a given machine is to end with its join, and ending it must not stop a pool.
7. **The maker's rights are narrowed twice.** Its Role lets it create and delete Secrets in `kube-system` and read none. The admission rule `machine-join-token-scope` lets that account create and delete only bootstrap tokens with its own label, for the group of joining agents, with an end within 24 hours, and write only its two objects in `catalyst-infra`. In OpenBao it writes and destroys the join entry and cannot read it.
8. **Bounds are offered where a node autoscaler runs.** The definitions of both clouds hand over the token. The API and the console go on refusing bounds on a pack without a node autoscaler (ADR-0068, decision 4), today the reference cloud, until FND-684 has shipped. A person who writes the file by hand gets a group with a token that is renewed, and nobody who changes its number.

## What happens when

| Case | What a machine or a person meets |
|---|---|
| A machine starts in the minute of a renewal | It holds the earlier token, which is good for eleven more hours |
| The cloud definition is applied late | The start data is written again at the next look of the provider. Only when that fails for eleven hours does a new machine get an ended token; the Workspace says why it fails |
| The API server or the certificate cannot be read at a renewal | The next look, a minute later, tries again; the earlier token stays |
| No pool is at a size above zero | The token is renewed all the same while the pool exists, so the first machine after weeks gets a good one |
| The last pool is removed | The tokens and the Secret go 30 minutes later |
| A token was seen by somebody | One token: delete its Secret `bootstrap-token-<id>`; the pools get another one within a minute. Every token: first delete the tokens themselves by their label (`kubectl -n kube-system delete secret -l app.kubernetes.io/managed-by=machine-controller-join-tokens`), then delete `k3s-join-pools`, then check with the same label that none of them is left. To delete `k3s-join-pools` alone is not enough: it asks the controller, which ends only the tokens its record names, and only while it runs and a pool wants a token. Certificates fetched with a token outlive it (`docs/RUNBOOKS.md` section 2.47) |
| Two replicas lead for a moment | The pools can name a token that was taken back, for up to a minute. Start data written in that minute is wrong until the provider's next look, about ten minutes later; a machine that starts with it does not join |
| A failing script prints its command | No command line, error, event or status of this path holds a token; an answer of the API server is cut to its code and reason |

## Patterns

- *Distributed:* leader election, and a conditional write of the record as the fence against a second maker. Write-ahead of the id, then the token, then its use. Consistency before availability: a list that cannot be read takes no token away and makes none.
- *Services:* the two controllers meet in one object; each writes its own field of the status with the version it read.
- *Security:* least privilege, separation of duties, and short-lived credentials replaced before their end.

## Alternatives rejected

| Alternative | Why not |
|---|---|
| A CronJob with `k3s token create` | A new run-time shell, a tool of the host in a Pod, and a printed token |
| The operations controller makes the tokens | It reaches machines over SSH and runs Jobs; the right to let machines in belongs to an account that does nothing else |
| A controller of its own module in `core/controllers` | The kinds, the OpenBao client and the image are those of the machine operations; a second image would carry a copy of them |
| One token per pool | The Secret would hold as many tokens as there are pools for the same group and the same end, and one lost token would be no smaller a matter |
| Minutes instead of hours for the pools | The cloud starts a machine at any hour from stored start data; a failed renewal would stop every pool within minutes |
| The token through OpenBao for the pools | The Workspace of the provider takes an environment value from a Secret only |

## Consequences

- The token of the pools stands in the cloud's start data and in the state of the pool's Workspace, which lies encrypted in the region's object store. Both are useless after its end, at most 22 hours later. Who may read user data on a machine of the pool can read it there; the cluster lets that bearer ask for a node's certificate and nothing else.
- The API reads the record of the region it runs in, where alone a pool is added. Another region's record is read in its own cluster, and its events tell of a failure.
- Each renewal writes the start data of every pool with bounds again, about twice a day. No running machine is replaced.
- The cluster refuses an ended token by itself, also when this controller does not run.
- Two accounts of the platform could already write or destroy entries below the enrolment path in OpenBao, and the new entry lies there. A wrong entry opens nothing: the token must exist in the cluster.

## Not measured

No machine of a cloud and no given machine joined with such a token. To show on an installation: a machine of a group joins; its agent restarts after the end of the token; a machine that starts after a renewal joins; the ended token is gone.

## Shipped via

CLD-607: the controller, its chart objects, the hand-over in both cloud definitions. INF-634: the request and the taking back for an enrolled machine.
