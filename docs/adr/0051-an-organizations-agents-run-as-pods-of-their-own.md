# ADR-0051 — An Organization's agents may run as Pods of their own

Status: Proposed
Date: 2026-12-28

## Context

An Organization has two ways to run an agent today. **Declared agents** run in kagent, one installation per Organization, as [ADR-0030](0030-model-plane.md) M7 decides: an agent is written down as an object, its tools are named, and a tool can wait for an approval. **A person working with a coding agent** uses the agent workspace, the product Agenity, which M6 keeps beside the runtime with its own sign-in. kagent takes messages in turns, but it is not that place: the platform's configuration switches off its question to the user, and its built-in shell and file search are off (`platform/kagent/chart/templates/configmap.yaml`). A terminal or a person's own sign-in was not found in it; that upstream has neither is not proven.

In the agent workspace all agents of an Organization share one Pod: one home directory on one volume, one sign-in file, one set of processes and one resource limit (`products/agenity/chart/templates/statefulset.yaml`). One agent can read what another wrote and what another person signed in with, and one agent that uses up the memory ends the others. A Pod for each agent separates files, processes and limits with what Kubernetes already has. The platform is not ready for it:

- **The place is shared.** `bp-agenity` runs on the host cluster in the Organization's own namespace (`docs/ARCHITECTURE.md`, the Organization's applications), beside its Keycloak, its databases and the control plane of its virtual cluster. There is no separate namespace for agents.
- **The Pods would not be counted as the customer's.** The policy `org-platform-scope` gives the Pods of `bp-agenity` the class of the platform's own workloads, so they would fill `platform-quota` and not the customer's plan. The usage collector leaves them out as well.
- **The right to create a Pod is more than it looks.** Whoever may create Pods in a namespace may name any service account, Secret and volume claim of that namespace in them. A Role cannot limit `delete` by label, so it covers the Pods of Keycloak and of the databases too.
- **The network is open inside.** One rule of the organization controller opens the API server, OpenBao, the agent services and every Pod of the namespace to every Pod of the namespace. OpenBao's role `workload` accepts any service account of any namespace.
- **The rule stands against it.** [ADR-0034](0034-later-products-ai-hub-and-open-banking.md) X15 lets no Pod of a product write a cluster object. Its guard G-P6 does not read Agenity's chart today, so a green guard says nothing about it.

## Decision

**An Organization's agents may run as Pods of their own, beside kagent and inside the customer's plan, when all five conditions below hold. Until they are built the feature is off on OpenOva.** One condition alone, or four of them, does not switch it on.

1. **The label.** Every agent Pod carries `app.kubernetes.io/component: agent-pod`. The platform's scopes treat this label as outside the platform's own workloads: the Pod gets no platform class, it counts in the customer's plan and its usage is the customer's. The organization controller and the usage collector take the label from one shared definition. The spawner and the agent workspace themselves stay platform workloads.
2. **A separate spawner.** A workload of its own creates and removes agent Pods. Its Role holds `create`, `delete`, `get`, `list` and `watch` on `pods` in its own namespace and nothing else: no `update` or `patch`, no Secrets, no `pods/exec` or other subresource, no other resource, no cluster scope. The workload that talks to a person never holds this Role and never runs under its service account. This is the one named exception to X15 for the agent workspace. It is written into the guard as an exact Role, as the guard already does for one other workload, and a Role that differs in one word is red.
3. **Admission by the platform, failing closed.** A native `ValidatingAdmissionPolicy` with `failurePolicy: Fail`, shipped by the platform and not by the product's chart, judges each creation and deletion the spawner asks for.
   - It admits an agent Pod only in the Organization's agent namespace and only with images from the allowed sources.
   - It refuses host namespaces, host paths and host ports, privilege and added capabilities, a service-account token in any form, and any reference to a Secret.
   - It requires the label and the limits of every container.
   - It lets the spawner delete agent Pods only.
   - Only the spawner can create a Pod with the label, and nobody can add, change or remove the label later. Otherwise another workload could leave its own quota or take over these rules.
   - The policy has no parameter object whose absence could refuse every Pod of a cluster. `platform/guacamole/chart/templates/admission-session-pods.yaml` is the model.
4. **No token, no Secret, a named network.** An agent Pod holds no service-account token and no Secret. Its egress is denied to the cluster's API server, to the secret store and to the rest of its namespace. It may reach three places: the platform's model gateway, the Organization's Git server and the cluster's DNS, without which the first two have no address. The organization controller writes these as deny rules, because the namespace already carries an allow for every Pod: a further allow closes nothing, and a deny wins over an allow.
5. **A ceiling inside the plan.** The number and the size of the agent Pods count in the customer's plan, and the platform enforces a ceiling for them that is smaller than the plan. Without it a full plan would refuse the next Pod of the customer's own Applications, also a restart. The product shows the ceiling and the use of it; it does not set or enforce it.

### What builds each condition, and what proves it

The rows are in `docs/ledger/plan.yaml`. This record switches nothing on: the feature stays off until all of them are built and proven.

| Condition | Row | What a sovereign-admin sees when it holds |
|---|---|---|
| 1 The label | CTL-825 | An agent that runs shows in the use of the customer's plan and in the Organization's usage, and the platform's quota does not move. A test runs both programs over an agent Pod and a platform Pod |
| 2 The spawner | SEC-625 | `kubectl auth can-i --list` for the spawner's account shows the five verbs on `pods` in one namespace beside what Kubernetes gives every account. The guard is red for one more verb, one more resource or a cluster-wide role, and green for this Role |
| 3 Admission, with the token and Secret half of 4 | SEC-626 | An agent runs. The same Pod with one forbidden property, one try for each, is refused with a message that names the property. The spawner's account is refused when it deletes a database Pod |
| 4 The network | SEC-627 | A session in an agent Pod gets an answer from the model and clones a repository. A connection to the API server, to the secret store by its service and by its public name, and to another Pod of the namespace ends without an answer. The controller's test is red when one rule is missing |
| 5 The ceiling | CTL-826 | The agent above the ceiling waits with a clear message, and an Application of the same customer still starts. After a change of the plan the new number holds |

### Points the rows have to settle

- **The Git server and the secret store share a door.** Gitea admits no Organization namespace directly (`platform/network-policies/chart/templates/allow/gitea.yaml`), so its way in is its public name at the platform's gateway. The same gateway also serves OpenBao, Keycloak and the console by their public names, and a network rule by address or by gateway identity does not tell them apart. Opening the gateway for Git would therefore break condition 4. SEC-627 opens Git without opening the gateway, for example by a rule on both sides to Gitea's own Pods, or by a filter that reads the host name. Which of the two is not decided here and neither is measured.
- **The agent namespace.** Today it is the Organization's namespace, shared with its platform workloads. Conditions 2, 3 and 4 are written so that they hold there. A namespace for agents alone would make the blast radius smaller; it is not decided here, and the policy names the namespace in one place so that it can move.
- **The scope code.** The exclusion of a component label works today only for a release that is being retired. CTL-825 changes how the shared scope is read, not only a list in it.
- **The ceiling's form.** A second priority class with a quota of its own would count an agent Pod in the plan and in the ceiling at the same time. This follows from how quotas select Pods; it is not measured. CTL-826 decides.

### Patterns

- **Zero trust and least privilege per workload.** The agent runs what a model wrote, so it is treated as hostile code: no identity in the cluster and a named network. The right to create Pods lies with one small workload that runs no agent.
- **Admission is the fail-closed guard; the spawner's Role is the second.** Neither replaces the other: the Role cannot see what is in a Pod, and the policy cannot take away a right on another resource.
- **Smallest blast radius.** One agent is one Pod with its own files and limits. A faulty agent ends itself, a full ceiling stops agents only.
- **Bounded context.** The platform owns the namespace, the policy, the ceiling and the identity. The product owns what an agent does.

STRIDE over the new surface:

| Threat | Here | Answered by |
|---|---|---|
| Spoofing | A Pod passes as an agent Pod, or an agent as a platform workload | Condition 3: only the spawner creates the label, and it is fixed afterwards |
| Tampering | An agent changes the files of another agent or runs a foreign image | Condition 3: allowed images only, no host path. Files per agent are the product's part |
| Repudiation | Nobody can say who started an agent | Condition 2: one account starts all of them, so the cluster's audit log has one author. Which person asked is the product's record |
| Information disclosure | An agent reads a Secret, the secret store or a neighbour's data | Condition 4: no token, no Secret, denied egress |
| Denial of service | Agents use up the customer's plan or the node | Conditions 5 and 1, with the limits that condition 3 requires |
| Elevation of privilege | The right to create a Pod becomes the right to everything in the namespace | Conditions 2 and 3 |

What remains: an agent can send what it was given to the places it may reach. A sign-in for the model or for Git that is in its Pod can be misused by the code that runs there. No condition removes this; short-lived sign-ins with narrow rights limit it.

### Alternatives

**Why not agents only inside kagent.** kagent stays the runtime of declared agents, and this record takes nothing from it. It does not give a person a coding agent with a shell, files and an own sign-in, and turning it into that would give up what M7 chose it for: declared agents with an approval for each tool.

**Why not one shared runner Pod per Organization.** That is what runs today, moved to another Pod. The agents would still share files, processes, sign-ins and one limit. It needs no right to create Pods, which is its one advantage, and it separates nothing between agents. ADR-0030 weighed the workspace as the only runtime and named the same weakness: one process per Organization.

**Why not a virtual cluster per agent.** It would give each agent an API server of its own, which an agent under condition 4 must not reach at all. Its Pods would still run on the same nodes, and quota, admission and network rules on the host cluster would still be needed. The cost of a virtual cluster per agent is not measured.

**Why not the Role alone.** It would be the smallest change and it is not safe: see the third point of the context. It is not admitted without the policy, also not for a trial.

### Not decided here

These stay the product's, inside the five conditions:

- what an agent does, how long it lives, and how a person starts, sees and stops it;
- the exact form of its Pod: image, sizes and volumes. The product states it, and SEC-626 writes the policy to that form. It is not measured or known today: no measured use of processor or memory by an agent run exists;
- how files are kept between runs, without a volume that two agents share;
- how a sign-in for the model gateway or for Git reaches a running agent. It is never a Kubernetes Secret or a service-account token in the Pod, and no credential supplied by one party serves another (ADR-0030 M4 and M6);
- how the agent workspace and an agent talk. The agent cannot call into the namespace, so the connection is opened towards it;
- the spawner's program. No row of the platform builds it.

A stronger wall between an agent and the node's kernel, a sandboxed runtime class, is not available on the platform and not promised by this record.

## Consequences

- **Nothing changes on an installed Sovereign** until the rows are built. The feature is off by default, agents run in the workspace's one Pod as before, and there is no migration. A Sovereign gets the conditions with a normal release.
- **No new kind, no controller and no console page.** The rows extend the organization controller, the guard and the platform's policies. This keeps [ADR-0023](0023-sandbox-withdrawn.md): the Sandbox does not return under another name.
- **kagent and ADR-0030 stay as they are.** M8, "Agents hold no cluster write credential", still holds: the spawner holds one, an agent does not. A person's own model path stays in the workspace (M6); an agent Pod reaches models through the platform's model gateway only.
- **X15 stays the rule.** This record is its one exception for the agent workspace. After SEC-625 the guard reads that chart as well, so everything else in it is held for the first time.
- **An error in the policy stops agents, not the customer.** It judges only the spawner's requests and Pods with the label. The customer's Applications and the platform's workloads are not subject to it.
- **Agents cost the customer part of the plan.** On a small plan the ceiling may allow very few of them or none; the sizes are not measured, and CTL-826 sets the numbers.
- **It can be reversed without loss in the platform.** Switch the feature off, let the spawner end its Pods, remove the spawner with its Role and the exception in the guard, and the policy and the network rules last. The agents then run in the workspace's one Pod again. The label and the ceiling harm nothing when no Pod carries the label. A later record would replace this one.
