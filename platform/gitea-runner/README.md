# bp-gitea-runner

The runner of the delivery pipeline: it takes the jobs of Gitea Actions and gives
each job a Pod of its own, which is gone when the job ends. A platform component
([`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md)), decided in
[ADR-0064](../../docs/adr/0064-the-delivery-pipeline-runs-as-gitea-actions-jobs-each-a-pod-on-kubernetes.md).
No kit slot installs it yet (FND-677); Gitea gets Actions with FND-675 and the
platform's own job image with FND-678.

## What it installs

One release serves the class `plain`, the jobs that need no privilege
(`runs-on: ubuntu-latest`), in one namespace that holds nothing else.

| Object | What it is for |
|---|---|
| StatefulSet `gitea-runner` | One small standing Pod. It runs no job code: it asks Gitea for jobs and drives each job's Pod through the API server. Its volume keeps the registration. |
| Role `gitea-runner` | Create, read and delete Pods, run commands in them and read their logs; create and delete the short-lived Secret of a service container's environment, never read one. All of it ends at the namespace. |
| ConfigMap `gitea-runner` | The runner's configuration with `pod_template`, the shape of every job's Pod. A workflow cannot change it. |
| ResourceQuota `gitea-runner` | The upper bound of the namespace, computed from the values. |
| CiliumNetworkPolicies | Default deny for every Pod, one object for the runner, one for the job Pods. |
| Namespace | The class label `openova.io/ci-class: plain` and Pod Security `baseline`. |

## A job's Pod

- It requests processor, memory and disk for the job container and for every
  service container, whatever the workflow says. The scheduler and the autoscaler
  count nothing else.
- It runs in a user namespace (`hostUsers: false`), carries no API token and never
  sees the registration.
- It asks for no privilege, and two nets refuse one that does: Pod Security of the
  namespace, and the admission policy `ci-job-privilege` of `bp-kyverno-policies`.
- It runs on the job node group (`jobs.nodePool`), and the autoscaler does not take
  that node while it runs.
- It is owned by the runner's Pod. Three things remove it: the runner when the job
  ends, Kubernetes when the runner's Pod goes, and the runner's own cleanup while it
  is idle.

## Capacity and quota

`runner.capacity` is the number of jobs at once. A job above it waits in Gitea,
where the autoscaler does not see it, so the capacity is at least what the largest
node group holds. The quota lies above it by `quota.podsAboveCapacity`, because a
Pod refused by quota fails its job instead of waiting. The chart computes the quota
from the capacity and the requests, and refuses to render without that margin or
without a request.

`jobs.services.countedPerJob` is an average. When every job of a full runner names
more service containers than that, a job can meet the quota: raise it then.

## Network

The runner reaches DNS, the API server and Gitea. A job reaches DNS, Gitea and the
names in `network.jobHosts`; nothing reaches a job, and no job reaches the API
server.

Set `gitea.publicHost`: Gitea writes its public address into a job, so
`actions/checkout` clones there. The rule opens that name and the shared gateway on
443, so a job then reaches the gateway's public sites as any visitor does.

`bp-network-policies` admits this namespace at Gitea on 3000. The kit slot that
installs the runner adds its row to the dial table.

## Values

| Value | Default | Meaning |
|---|---|---|
| `global.registryMirror`, `global.imageRegistry` | empty | The registry of the images: the installation names the first, the cutover sets the second, which wins. The kit slot sets one, because the admission policy takes images from the registry's proxy only |
| `runner.capacity` | `20` | Jobs at once, each one Pod |
| `runner.shutdownMinutes` | `60` | How long an upgrade waits for running jobs |
| `quota.podsAboveCapacity` | `5` | Job Pods the namespace admits above the capacity, at least 1 |
| `jobs.label`, `jobs.image` | `ubuntu-latest`, the runner project's image | What `runs-on` names and what its Pod runs, by tag and digest |
| `jobs.requests`, `jobs.limits` | 2 CPU, 4 GiB, 10 GiB; twice that | Of the job container |
| `jobs.services.*` | 250m, 512 MiB, 1 GiB; two per job | Of each service container |
| `jobs.nodePool` | `ci` | Node group of the jobs: the label and the taint `openova.io/ci-pool`. Empty: any node |
| `jobs.timeoutMinutes` | `180` | A job is ended after it |
| `gitea.instanceURL`, `gitea.publicHost` | the in-cluster Service, empty | Where the runner polls, and the public name of the same Gitea |
| `network.jobHosts` | `[]` | More DNS names a job may open on 443 |
| `registration.name`, `registration.epoch` | `registration-token`, `1` | Where the registration token lies |

## Operating it

- **Registration.** Write the token of Gitea to OpenBao, key `value` of
  `mounted/data/<namespace>/sa/gitea-runner/registration-token/e1`, before the
  install: the Pod mounts it as a file. It is used once. When Gitea has deleted the
  runner, write a new token, raise `registration.epoch` and remove `/data/.runner`
  from the volume.
- **Images.** A container image of a workflow is admitted as every other image of
  the Sovereign: through its registry and with a pinned tag.
- **Restart.** The runner takes no new job and waits `runner.shutdownMinutes` for
  the running ones. A runner that dies takes its jobs with it: they are red and are
  started again.
- **Regions.** One runner, beside the Gitea it serves. It holds no data worth a
  backup.
- **Proof on an installation** (after FND-675 and FND-677): ten jobs started at once
  make ten Pods, a job that asks for privilege is refused, and no Pod is left after
  the last job.
