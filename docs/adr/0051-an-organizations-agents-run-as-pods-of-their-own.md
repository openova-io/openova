# ADR-0051 — An Organization's agents may run as Pods of their own

Status: Accepted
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
   - It allows one kind of volume, an `emptyDir` with a size limit, on disk or in memory, and refuses every other kind: no volume claim, no projected volume, no ConfigMap.
   - It requires the label and the limits of every container.
   - It lets the spawner delete agent Pods only.
   - Only the spawner can create a Pod with the label, and nobody can add, change or remove the label later. Otherwise another workload could leave its own quota or take over these rules.
   - The policy has no parameter object whose absence could refuse every Pod of a cluster. `platform/guacamole/chart/templates/admission-session-pods.yaml` is the model.
4. **No token, no Secret, one way out: it calls home.** An agent Pod holds no service-account token and no Secret, and it opens no port.
   - **The line.** The Pod reaches two places: the agent workspace's own Service on port 9090, over one encrypted line that the Pod opens, and the cluster's DNS. Terminal, tools, the model's answers and Git all travel over that line. The workspace holds the keys, and it asks the model gateway and the Git server itself; neither is a destination of an agent Pod.
   - **Both sides, by label.** Egress goes from `agent-pod` to the workspace's Pod on that port, and the workspace admits `agent-pod` on that port only. Everything else is closed: the API server, the secret store, the agent services, every other Pod of the namespace and everything outside the cluster.
   - **Deny rules inside, no allow outside.** The namespace already carries an allow for every Pod, so a further allow closes nothing: the organization controller writes deny rules, and a deny wins over an allow. For the same reason the deny for the namespace leaves out the workspace's Pod. The outside is closed because nothing allows it, not by a deny, which would also close the four names below.
   - **What the Pod shows when it calls (a requirement on the product).** Whoever may read Pods in the namespace can read a Pod's definition. So the proof of identity in it is made for that one Pod, lives for a short time and is useless after its first use. The workspace refuses a call without it.
   - **A person's own sign-in, off by default.** An Organization may switch on a second rule, by name and on port 443 only, to four names of the model provider: `api.anthropic.com`, `platform.claude.com`, `claude.ai` and `claude.com`. A person then signs in to their own account inside the agent Pod. The organization controller writes the rule for that Organization only, never as an address range and never with a wildcard; the access controller already writes rules by name (`core/controllers/access/internal/kinds/web.go`). The sign-in lives in an `emptyDir` in memory and is gone with the Pod. It is never in a Secret or on a volume that outlives the Pod, and neither the platform nor the workspace reads or copies it.
5. **A ceiling inside the plan.** The number and the size of the agent Pods count in the customer's plan, and the platform enforces a ceiling for them that is smaller than the plan. Without it a full plan would refuse the next Pod of the customer's own Applications, also a restart. The product shows the ceiling and the use of it; it does not set or enforce it.

### What builds each condition, and what proves it

The rows are in `docs/ledger/plan.yaml`. This record switches nothing on: the feature stays off until all of them are built and proven.

| Condition | Row | What a sovereign-admin sees when it holds |
|---|---|---|
| 1 The label | CTL-825 | An agent that runs shows in the use of the customer's plan and in the Organization's usage, and the platform's quota does not move. A test runs both programs over an agent Pod and a platform Pod |
| 2 The spawner | SEC-625 | `kubectl auth can-i --list` for the spawner's account shows the five verbs on `pods` in one namespace beside what Kubernetes gives every account. The guard is red for one more verb, one more resource or a cluster-wide role, and green for this Role |
| 3 Admission, with the token and Secret half of 4 | SEC-626 | An agent runs. The same Pod with one forbidden property, one try for each, is refused with a message that names the property. The spawner's account is refused when it deletes a database Pod |
| 4 The network | SEC-627 | A session in an agent Pod reaches the workspace's port and nothing else. One try each to the model gateway, the Git server, the API server, the secret store by its service and by its public name, another Pod of the namespace and an outside name ends without an answer. With the switch on, the four names answer on 443, and a fifth name at another address does not. The controller's test is red when one rule is missing |
| 5 The ceiling | CTL-826 | The agent above the ceiling waits with a clear message, and an Application of the same customer still starts. After a change of the plan the new number holds |

### Points the rows have to settle

- **The workspace's port is closed today.** With the sign-in gate, the workspace's own policy denies port 9090 to every Pod (`products/agenity/chart/templates/cilium-ingress-networkpolicy.yaml`), and its daemon asks no caller who it is (`daemon.authMode: none` in that chart's values). An added allow opens nothing against that deny. SEC-627 and the product narrow it to leave out `agent-pod` on that port alone, and only once the workspace checks each call as condition 4 asks; the web port stays closed to agents.
- **A rule by name works on addresses.** Cilium opens the addresses that a name resolved to, so another site behind the same address stays reachable (`products/agenity/chart/templates/cilium-egress-networkpolicy.yaml`). The proof of SEC-627 therefore tries a fifth name at another address. Whether other sites share the addresses of the four names is not measured.
- **The Git server and the secret store share a door, which is not in an agent Pod's path.** The platform's gateway serves both by their public names, and Gitea admits no Organization namespace directly (`platform/network-policies/chart/templates/allow/gitea.yaml`). Whoever opens Git to another workload later must not open that gateway as a whole, because a network rule by address or by gateway identity does not tell the two apart.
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
| Spoofing | A Pod passes as an agent Pod, or an agent as a platform workload | Condition 3: only the spawner creates the label, and it is fixed afterwards. Condition 4: a call home is accepted once, for one Pod |
| Tampering | An agent changes the files of another agent or runs a foreign image | Condition 3: allowed images only, no host path. Files per agent are the product's part |
| Repudiation | Nobody can say who started an agent | Condition 2: one account starts all of them, so the cluster's audit log has one author. Which person asked is the product's record |
| Information disclosure | An agent reads a Secret, the secret store or a neighbour's data | Condition 4: no token, no Secret, one line to the workspace, which holds the keys and does not hand them out. With the switch on, the four names are open as well; see below |
| Denial of service | Agents use up the customer's plan or the node | Conditions 5 and 1, with the limits that condition 3 requires |
| Elevation of privilege | The right to create a Pod becomes the right to everything in the namespace, or an agent uses the workspace's keys for more than its own work | Conditions 2 and 3. Condition 4: the workspace knows which Pod calls and answers only for that Pod's work; what it answers is the product's to limit |

What remains:

- **The workspace is the thing to protect.** It holds the keys and answers a Pod that runs what a model wrote. A fault in what it accepts on that port reaches those keys. No network rule removes this.
- **An agent can send out what it was given** through what the workspace does for it, and slowly through DNS questions.
- **With the switch on, the open way out is the provider's four names**, and any site that shares an address with them. That is where a person's own conversation goes anyway, but code in the Pod can also send files there under an account of its own, and it can misuse the person's sign-in while the Pod lives. The Organization that switches it on accepts this risk. With the switch off it does not exist.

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
- the protocol of the line between an agent Pod and the workspace, its encryption, and how the one-time proof is made and checked. Condition 4 says what they must achieve;
- how the workspace keeps its keys for the model gateway and for Git and reaches both. No key of the workspace is handed to an agent Pod, and no credential supplied by one party serves another (ADR-0030 M4 and M6). The workspace's list of outside hosts does not hold the Organization's Git server by default;
- how a person signs in inside the Pod when the switch is on. That the four names are enough for it is the product's statement and is not measured here;
- the spawner's program. No row of the platform builds it.

A stronger wall between an agent and the node's kernel, a sandboxed runtime class, is not available on the platform and not promised by this record.

## Consequences

- **Nothing changes on an installed Sovereign** until the rows are built. The feature is off by default, agents run in the workspace's one Pod as before, and there is no migration. A Sovereign gets the conditions with a normal release.
- **No new kind, no controller and no console page.** The rows extend the organization controller, the guard and the platform's policies. This keeps [ADR-0023](0023-sandbox-withdrawn.md): the Sandbox does not return under another name.
- **kagent and ADR-0030 stay as they are.** M8, "Agents hold no cluster write credential", still holds: the spawner holds one, an agent does not. M6 holds too: the workspace is still not placed behind the gateway as a model. For its agent Pods it is a caller of the gateway, with the Organization's own key, beside the model path it has. With the switch on, a person's own sign-in and model path are in that person's agent Pod and serve that person only.
- **The workspace carries every agent's traffic.** When it stops, the terminals, tools and model answers of all its agents stop with it. How a session continues afterwards is the product's part.
- **The switch belongs to one Organization.** It is off for a new Organization and changes nothing for another one. Switching it off removes the rule; whether connections that are already open end at once is not measured.
- **X15 stays the rule.** This record is its one exception for the agent workspace. After SEC-625 the guard reads that chart as well, so everything else in it is held for the first time.
- **An error in the policy stops agents, not the customer.** It judges only the spawner's requests and Pods with the label. The customer's Applications and the platform's workloads are not subject to it.
- **Agents cost the customer part of the plan.** On a small plan the ceiling may allow very few of them or none; the sizes are not measured, and CTL-826 sets the numbers.
- **It can be reversed without loss in the platform.** Switch the feature off, let the spawner end its Pods, remove the spawner with its Role and the exception in the guard, and the policy and the network rules last. The agents then run in the workspace's one Pod again. The label and the ceiling harm nothing when no Pod carries the label. A later record would replace this one.

## Amended 2026-12-28

Condition 4 changed, with what follows from it: an agent Pod now calls the agent workspace and no longer reaches the model gateway or the Git server itself, because the product's design calls home, and an Organization may open four names of the model provider, because a person signs in to their own account inside the Pod.
