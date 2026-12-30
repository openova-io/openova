# ADR-0064 — The delivery pipeline runs as Gitea Actions jobs, each job a Pod on Kubernetes

Status: Accepted
Date: 2026-12-30

This record replaces one paragraph that is not a record: `docs/PROTOCOL.md` section 12.4, "Not taken now: a new cluster for builds", as it stood until this record. The founder's order of 30 December goes further than the waiting-time number that paragraph waited for.

How to read the marks: **READ** = read in this repository on `origin/main` f05cf16f67, or in an upstream source listed at the end of this record. **RAN** = counted by a read-only search over the same commit. **INFERRED** = a conclusion that nobody has measured yet.

## Context

The founder's order of 30 December 2026: the pipeline is written in Git, Gitea runs it, its jobs run on Kubernetes and not on named servers, and the cluster grows and shrinks by itself.

What runs today:

- GitHub Actions is switched off for the organisation. The repository's own workflow files are run by the tool `act` on virtual servers, and each result is written back as a commit status (READ, `scripts/ci-runner/README.md` l.3-8).
- A timer asks GitHub every 2 minutes for open pull requests (READ, same file l.12). Each server admits work by its own load and free memory (l.31-38). Light jobs share the servers through a hand-made queue with leases (l.104-147). Host jobs run one at a time on each server.
- "Every job on this machine can reach every file on it (light jobs have the Docker socket, host jobs run as root)" (READ, l.310). Isolation rests on the rule that only branches of this repository run.
- The release keys lie on one server. Release chains run there one at a time (READ, l.314 and l.397 on).
- `act` runs neither `concurrency:` nor `schedule` nor `merge_group` (READ, l.371 on). The substitutes are hand-made.
- The hand-made runner is about 22,500 lines, tests left out (RAN, all files of `scripts/ci-runner` but `testdata`).
- Load: 3,891 check jobs, 354 job hours, 81 pull requests in 48 hours (READ, `docs/PROTOCOL.md` 12.1). That is 7.4 jobs at once on average (computed); the peaks are not measured. One server stood at load 55 while another was 82 % idle.
- The workflows: 157 files. 80 need nothing but a container, and 72 of those run on pull requests. 77 need something more: 43 build an image, 12 use kind, 5 use service containers, a few start privileged containers (RAN). The list by file comes into the repository with plan row FND-681, the shadow run of the plain workflows.

What the platform carries:

- Gitea 1.22.3 by chart 10.5.0 (READ, `platform/gitea/chart/Chart.yaml` l.279-282, `values.yaml` l.22). The chart has no setting for Actions and no runner. The README shows a runner as an example only (l.128-173).
- KEDA is not built (READ, `docs/STATUS.md` l.180).
- Knative is an operator chart. Its Serving part is off by default (READ, `platform/knative/README.md` l.11-13).
- One cluster-autoscaler Blueprint exists, for Hetzner only (READ, `platform/cluster-autoscaler-hcloud/README.md` l.8-12). That provider is marked unproven (READ, ADR-0024).
- On the reference cloud a lab test on 14 November 2026 showed that the upstream autoscaler grows a node group from 0 to 1 and back to 0. The node was Ready 3 min 14 s after the decision (READ, `docs/ledger/plan/spikes/SOV-750-autoscaling-pool.md`, E2 and E3). No task builds this pool mode yet (same file, "What follows for the plan"). ADR-0016 gives a `NodePool` a fixed number of nodes (l.98).

## Decision

### 1. Gitea Actions is the engine, one Pod per job

A new Gitea, version 1.27.3, runs the workflow files. Gitea Runner 6.x runs in its own Kubernetes mode: a label of the form `kubernetes://<image>` makes the runner create one Pod for each job in the cluster and delete it after the job. This is how the GitLab runner's Kubernetes executor works.

- A small runner Pod stays for each class of work. It fetches jobs and creates job Pods. It runs no job code. Job Pods start from zero and end at zero.
- A job Pod carries no service-account token and never sees the runner's registration.
- The runner asks Gitea for work every 2 to 5 seconds. Upstream has no push for this. **This record declares that poll**, as `docs/PRINCIPLES.md` VI.2 rule 11 asks.

### 2. Waiting jobs make the cluster grow

The chain has no part of our own:

1. A job is queued. The runner takes it and creates its Pod.
2. No node has room. The Pod stands Pending, and the runner waits.
3. The cluster-autoscaler sees the Pending Pod and adds a node to the job node group.
4. The job runs. The Pod goes. After 10 minutes without need the node goes too.

So the count of waiting jobs is the count of Pending Pods. For this to work:

- `runner.capacity` must be at least the number of jobs the largest node group can hold. Jobs above it wait in Gitea, where the autoscaler does not see them.
- The namespace quota must lie above that capacity. A Pod refused by quota fails its job; it does not wait.

Each job Pod states, through the runner's `pod_template`:

| Statement | Why |
|---|---|
| requests for CPU, memory and ephemeral storage | the autoscaler counts requests, nothing else |
| `nodeSelector` and toleration of its job node group | the right group grows, and nothing else lands there |
| annotation `cluster-autoscaler.kubernetes.io/safe-to-evict: "false"` | a node is not taken away under a running job |
| no priority below -10 | the autoscaler ignores Pods below that |
| no wish for a certain node or zone | such a wish can leave a Pod waiting for ever |

Node groups: `ci` (may stand at zero) and `ci-nested` (zero to a few, one job per node). A cold node costs the first job about 3 to 4 minutes on the reference cloud (READ for the node, INFERRED for pulling the job image on top). To hide it, one low-priority placeholder Pod may keep one node warm; it is added only if the waiting-time number of `docs/PROTOCOL.md` 12.5 asks for it.

### 3. Three classes of job

| Class (label) | What runs | Rights |
|---|---|---|
| `ubuntu-latest` | tests, lints, renders, guards, service containers | plain Pod, `hostUsers: false`, no privilege |
| `ci-build` | image builds | a rootless BuildKit beside the job in the same Pod, reached through the Buildx `remote` driver. No Docker daemon. BuildKit needs relaxed seccomp and AppArmor profiles, so this class has its own namespace |
| `ci-nested` | kind, k3s in containers, the local two-region pack, kernel modules | a privileged Docker-in-Docker container beside the job, on a node of its own |

**What truly needs a node of its own is only `ci-nested`.** Its tests start a Kubernetes node inside a container and change the host's firewall or modules. A job that breaks out there owns the node. Therefore such a node carries one job at a time, holds no secret of value, is tainted, and is removed after use. A test that needs only an API server can move out of this class later.

Two nets hold the classes apart: Pod Security admission per namespace, and a Kyverno rule that admits a privileged container only in the nested namespace with the nested node selector.

### 4. The pipeline has a cluster of its own

The Gitea, the runners and the job nodes run in a delivery cluster. It is not the parent cluster and not a customer's Sovereign. A nested job can reach its node's cluster credentials, so nothing of value may share that cluster's trust. The cluster is installed from our own release and Blueprints. Because its Gitea is a **new** installation, no old database is migrated for it.

### 5. GitHub stays the home for now; a small relay joins the two

A pull mirror does not do it. It copies branches, tags and commits, not pull requests, so no `pull_request` event would start (INFERRED from the mirror page). Upstream has no part that carries pull requests in and statuses out. **This is the one thing to build:** a small Go service, the relay.

- **In.** GitHub sends a signed webhook to the relay over the public Gateway. The relay checks the signature and refuses forks. It pushes `main` and the head to Gitea, then opens, updates or closes the matching Gitea pull request with the same title, text and labels.
- **Out.** Gitea sends `workflow_job` events. The relay writes one commit status per job to GitHub under the name used today.
- **After a stop.** On start the relay lists open pull requests and brings both sides level once. Every act is keyed by repository, pull request and head commit, so a repeat does no harm.
- The relay runs no code of a pull request. Its GitHub key may read contents and write statuses. It may not merge.

Later the home of the repository moves to Gitea and GitHub becomes a push mirror. Then the relay is deleted. Gitea has the parts for it: protected branches, required checks, a merge queue (READ). When to move is a decision of its own.

### 6. One verdict stays: `ci-gate`

- The relay works out which jobs a change must run, with the selection code that exists today (`ownci select`), and compares it with what Gitea reports. `ci-gate` is green only when every expected job is there and green. A missing job is red, never green.
- The install checks stay out of the gate unless the change touches their own inputs, as today (READ, `scripts/ci-runner/README.md` l.67-82). They run in Gitea on a push to `main`, in the class `ci-nested`. A red one there opens a repair and holds the next release.
- `concurrency:` in the workflow files ends the round of an old head. The hand-made version goes.
- The merge at green stays a separate identity with its own Deployment. It reads `ci-gate`; no pull-request job runs in its namespace.

### 7. Secrets

- Jobs of pull requests get no secret beyond a read-only pull right for our own images.
- Release work runs in a **separate Gitea repository** that receives only merged `main`. A runner registered only there, in its own namespace, takes its jobs. A pull request cannot name that runner, because the runner does not serve its repository.
- There the signing key and the release writer's key come from OpenBao as mounted files, through the driver of ADR-0018. The Pod template names the service account.
- Gitea can give a job an OIDC token with the branch in its subject. It is a second lock for later.
- The runner puts the environment of a job's service containers into a short-lived Secret object. That needs one entry in the exception register. Today these hold test passwords only.

### 8. Caches

| What | Where |
|---|---|
| public images | the Harbor proxy cache |
| image layers of a build | a registry cache in Harbor |
| `actions/cache` | a SeaweedFS bucket, one for each trust class; a pull request can never write what a release reads |
| the actions themselves | mirrored in the delivery Gitea, pinned by commit |
| tools installed with `sudo` today | baked into the job image |

## Patterns, and the side taken

| Question | Taken | Given up |
|---|---|---|
| Long-lived runner or one per job | one Pod per job; a thin permanent fetcher | a warm local cache; paid back by the shared caches |
| Work queue | Gitea's queue; a job is given out once. After a runner loss the job fails and is started again by the relay, at most once: at-least-once with a limit | exactly-once, which no part offers |
| How the queue is read for scaling | Pending Pods, read by the autoscaler | a queue-length scaler with one more engine |
| GitHub and Gitea | anti-corruption layer (the relay) with idempotent acts and one reconcile at start | two homes in step at every second: GitHub leads, Gitea may lag by seconds (availability over consistency) |
| Verdict | fail closed: unknown is red | speed when a report is lost |
| Isolation | bulkhead per class: namespace, node group, quota, cache bucket | the best packing of nodes |
| Trust | zero trust for pull-request code; least privilege per workload | one shared runner for all |
| When the pipeline itself is down | today's runner stays able to judge until the last step | running two systems for that time |

## Threats (STRIDE)

| Threat | Answer |
|---|---|
| Spoofing: a forged webhook | signature check on every delivery, both directions |
| Tampering: a pull request poisons a cache or image | separate cache and registry project per trust class; release builds use none of the pull-request caches |
| Repudiation: who started what | Gitea run record, relay log by head commit, commit status with a link |
| Information disclosure: a job reads a secret | no secret in pull-request classes; release in its own repository and namespace |
| Denial of service: a change starts endless work | quota, time limit per job, largest size of the node group, `concurrency:` |
| Elevation: a nested job leaves its container | own cluster, one job per node, node thrown away, egress only to named hosts, no cloud key on the node |

The last row does not fully close the gap. A node holds a cluster credential. That is why the cluster is separate.

## Alternatives weighed

| Alternative | Cost | Verdict |
|---|---|---|
| Keep today's runner, add servers | nothing to build now; 22,500 lines to keep; no isolation; still servers with names | rejected: it is what the order ends |
| Runner started by **KEDA** per waiting job | build a KEDA Blueprint. KEDA has a scaler for Forgejo, none for Gitea; whether it fits is unknown. The runner's credentials sit beside the job, and job containers still need Docker-in-Docker | not now. It gives nothing that Pending Pods do not give |
| Runner with **Docker-in-Docker** for every job | works for all 157 files at once, but every job is privileged | rejected as the rule; kept for `ci-nested` |
| **Knative** | see below | rejected |
| GitLab with its runner | a second Git service beside Gitea and a move of everything | rejected: Gitea is the platform's Git service |
| Tekton or Argo Workflows | rewrite 157 files; a second engine; still no pull-request events | rejected |
| GitHub's hosted runners | switched off; the pipeline would not be ours | rejected |
| Use the pull mirror and run checks on pushed branches | no relay in; but no `pull_request` event, body or labels, and about 134 files expect one | rejected |
| Move the home to Gitea first | no relay at all; but every session, link and release step changes on one day | later, as its own decision |

**Knative does not fit.** Knative Serving scales by incoming requests and goes to zero when none arrive, while the runner receives no request and fetches its work itself, so Serving would stop it in the middle of a job. Knative's JobSink can start a Kubernetes Job from an event, but it would only add a second engine in front of what the runner already does; the standard for work that runs to its end is a Pod per job with node autoscaling, and that is what is taken.

## Consequences

Good:

- Nobody names, installs or balances a server. A free place is found by the scheduler.
- A job cannot read another job's files.
- `concurrency:`, `schedule` and `merge_group` come from the engine.
- The same Blueprint gives every Sovereign a pipeline, once its Gitea is upgraded.

Costs and risks:

- The runner's Kubernetes mode is three months old (first release 1 October 2026). It is pinned by version and tried in shadow first.
- Node growth must be built for the reference cloud; only a lab test exists. The first steps run on a fixed number of nodes.
- A runner Pod's restart ends the jobs it started, because their Pods belong to it. Runner updates wait for running jobs.
- Steps with `docker build` or `docker run` must change. 23 workflow files call the `gh` tool, and their token would become a Gitea token.
- The pipeline repairs the cluster it runs on. A written way to release without it must exist before the last step.
- New on the technology list: Gitea Runner and BuildKit. Each gets a row in `docs/ARCHITECTURE.md` section 3.

## Migration: each step leaves a working pipeline

| Step | What happens | Who judges a pull request |
|---|---|---|
| 1 | Delivery cluster with fixed nodes, new Gitea, runner for plain jobs. One workflow, in `.gitea/workflows`, runs from a push by hand | today's runner |
| 2 | Relay. The plain jobs run in shadow; statuses carry the prefix `k8s/` and do not count | today's runner |
| 3 | Shadow and today's runner agree on 50 rounds in a row, each difference explained. The plain jobs switch over | both, by job; one `ci-gate` |
| 4 | Node groups grow and shrink by themselves | both |
| 5 | Image builds move, then the nested jobs | both |
| 6 | Release repository; signing moves last, with a second reader | Kubernetes; the old release way stays ready |
| 7 | Two releases made the new way. Then the old runner is removed | Kubernetes |

Going back in steps 2 to 6 is one setting per job: which side counts in `ci-gate`.

In step 1 Gitea reads only `.gitea/workflows` (setting `WORKFLOW_DIRS`). In step 2 the setting changes to `.github/workflows`, so that no workflow exists twice.

## Shipped via

The plan rows FND-674 to FND-695. FND-674 is this record with the summary page; the first pipeline on Kubernetes is FND-677.

## Upstream sources read

Fetched on 30 December 2026. A page without a version in its address describes the newest version; the first task tries each fact on the pinned versions.

| Subject | Source |
|---|---|
| Gitea Runner: labels, the lowest Gitea version, "These pages cover runner 6.x" | `docs.gitea.com/runner/` |
| A Pod per job, without privilege; Kubernetes 1.30; no service-account token in a job Pod; services; Docker-in-Docker is privileged | `docs.gitea.com/runner/installation/kubernetes/` |
| Pod templates per label; what a job container may not ask; the wait for a node | `gitea.com/gitea/runner`: `docs/kubernetes.md`, `act/container/kubernetes.go`, the release list |
| The runner fetches its work; scopes of a registration; ephemeral runners; the cache in a bucket | `docs.gitea.com/usage/actions/design`, `docs.gitea.com/runner/registration/`, `docs.gitea.com/runner/cache/` |
| Gitea: versions and charts, the workflow folders, mirrors, webhooks, protected branches, OIDC, upgrades | the Gitea release list, `dl.gitea.com/charts/index.yaml`, the configuration sheet, `docs.gitea.com/usage/repository/repo-mirror/`, `.../repository/webhooks/`, `.../access-control/protected-branches/`, `.../actions/openid-connect/`, `docs.gitea.com/installation/upgrade-from-gitea` |
| Growing and shrinking: Pending Pods, 30 s, 10 minutes, `safe-to-evict`, the priority cutoff, groups at zero | the FAQ of the Kubernetes cluster-autoscaler |
| KEDA: the list of scalers, the Forgejo scaler | `keda.sh/docs/2.21/scalers/` |
| Knative: Serving scales by requests; JobSink | `knative.dev/docs/serving/autoscaling/`, `knative.dev/docs/eventing/sinks/job-sink/` |
| Image builds without a daemon | `moby/buildkit`: `examples/kubernetes/`, the rootless page; the Buildx `remote` driver |
| GitHub: commit statuses, signed webhooks | `docs.github.com/en/rest/commits/statuses`, `docs.github.com/en/webhooks/using-webhooks/validating-webhook-deliveries` |
| GitLab's executor: one Pod per job from one standing manager | `docs.gitlab.com/runner/executors/kubernetes/` |

The session that accepted this record read two of them a second time, word for word: the runner's labels page and its Kubernetes installation page.
