# Catalyst Security Model

**Status:** Authoritative target architecture. **Updated:** 2026-08-26.
**Implementation:** Per-component status tracked in [`STATUS.md`](STATUS.md). OpenBao, ESO, Keycloak component READMEs exist; Catalyst's integration glue is design-stage. SPIRE/SPIFFE was dropped from the bootstrap-kit by founder PR #665 (2026-05-03, "drop bp-spire — Cilium WireGuard is canonical east-west mesh") — the `platform/spire/` chart is retained as opt-in for future re-introduction (see §2 below for re-enable triggers).

Identity, secrets, rotation, and multi-region credential semantics for Catalyst Sovereigns. Defer to [`GLOSSARY.md`](GLOSSARY.md) for terminology.

*The trust boundaries this doc defends, at a glance — the mothership only ever fires a Sovereign; it holds no runtime tie:*

```mermaid
graph TB
  MS["Mothership 'openova'<br/>provisioning only, no runtime tie"]
  subgraph Cloud["Cloud provider substrate (Huawei kom4dc, Hetzner legacy) — untrusted floor"]
    subgraph Sov["Sovereign — one deployed Catalyst (its own trust domain)"]
      subgraph CP["Control plane (catalyst ns) — sovereign-admin scope"]
        API["catalyst-api + controllers"]
        BAO["OpenBao (region-local Raft)"]
        KC["Keycloak (IdP)"]
      end
      subgraph Org["Organization boundary<br/>vcluster + NATS Account + Keycloak realm (per-Org isolation)"]
        APP["Application Pods"]
      end
    end
  end
  MS ==>|"fire: POST /deployments (one-time)"| API
  API -->|"write desired state, read status"| APP
  APP -->|"SA bound-token → TokenReview"| BAO
  APP -->|"User OIDC JWT"| KC
```

---

## 1. Identity: two systems, two purposes

| Subject | System | Token | Lifetime | What it auths |
|---|---|---|---|---|
| **Workloads** (every Pod, every controller) | Cilium WireGuard mesh + K8s ServiceAccount TokenReview | Cilium-managed node-level WireGuard session keys (kernel) + projected SA bound-tokens (1h, kubelet-rotated) | WG session-keys rotate on every Cilium agent restart; bound tokens auto-rotate hourly | Pod ↔ Pod transport encryption (kernel WG); Pod ↔ OpenBao auth (via the `kubernetes` auth method = TokenReview); Pod ↔ NATS / Catalyst APIs (SA token in `Authorization` header, validated server-side) |
| **Users** (every human) | Keycloak | OIDC JWT | 15 min access / 30 day refresh | UI auth, REST/GraphQL API, Gitea, console SSE |

Two systems, never conflated. Workload identity is bound to a Kubernetes ServiceAccount (`spiffe://<sov>/ns/<ns>/sa/<sa>` shape preserved at the namespace+SA granularity, just verified via TokenReview against the K8s API server rather than via SPIRE-issued SVIDs). User identity is bound to a Keycloak realm subject. The two meet only at boundaries where a service acts on behalf of a user (and even then, the workload presents both: its SA token for in-band auth, the WireGuard mesh for transport encryption, and the user's JWT in the request body).

*The split, drawn — two planes that only touch at an on-behalf-of boundary:*

```mermaid
graph TB
  subgraph WL["Workload identity — machines"]
    POD["every Pod / controller"]
    WG["Cilium WireGuard mesh<br/>kernel transport encryption"]
    SA["projected SA bound-token<br/>1h TTL, audience-scoped"]
    TR["K8s TokenReview<br/>→ (namespace, ServiceAccount)"]
  end
  subgraph US["User identity — humans"]
    U["every human User"]
    OIDC["Keycloak OIDC JWT<br/>15 min access / 30 day refresh"]
  end
  POD --> WG
  POD --> SA --> TR
  U --> OIDC
  BND["boundary: a service acts on behalf of a User"]
  TR -->|"in-band workload auth"| BND
  OIDC -->|"User JWT in request body"| BND
```

---

## 2. Workload identity — Cilium WireGuard + K8s ServiceAccount TokenReview

**Status:** Canonical since founder PR #665 (2026-05-03, "drop bp-spire — Cilium WireGuard is canonical east-west mesh"). The `bp-spire` slot was removed from `clusters/_template/bootstrap-kit/` (Slot 06 deleted). The `platform/spire/` chart remains in the repo as opt-in for future re-introduction; see "Re-enable triggers" below.

**What protects east-west pod-to-pod traffic today:**

```
┌──────────────────────────────────────────────────────────────────────┐
│ Cilium agent (DaemonSet) on every node                                │
│  - encryption.type = wireguard                                        │
│  - encryption.wireguard.userspaceFallback = false                     │
│  - every pod-to-pod packet that leaves a node is wrapped in a         │
│    WireGuard tunnel keyed per node-pair, at the kernel layer          │
│  - 100% pod-to-pod coverage (no exemptions), zero sidecars            │
│  - encryption.nodeEncryption = true extends the same tunnel to        │
│    node↔node / node↔pod (host-namespace) traffic — on every node      │
│    EXCEPT one that matches the opt-out selector. Read §2.1 before     │
│    citing this as fleet-wide host-traffic encryption.                 │
│  - L3/L7 policy at the eBPF datapath for the policies that exist.     │
│    Default deny per namespace is target, not built (gate check        │
│    NET-G06, ADR-0019 and §2.2)                                        │
└──────────────────────────────────────────────────────────────────────┘
```

**What proves workload identity today** (Pod → service-of-record):

```
┌──────────────────────────────────────────────────────────────────────┐
│ Every Pod has a projected ServiceAccount token                        │
│  - kubelet rotates the bound token hourly                             │
│  - audience-scoped per consumer (e.g. `https://openbao.catalyst.svc`) │
│  - Pod presents the SA token in Authorization: Bearer                 │
│  - Server (OpenBao, NATS, Catalyst API) validates via the K8s         │
│    TokenReview API → returns the (namespace, ServiceAccount) tuple    │
│  - Authorization decisions are made on that tuple                     │
└──────────────────────────────────────────────────────────────────────┘
```

**Identity tuple examples** in Catalyst (note the shape parallels SPIFFE ID `spiffe://<sov>/ns/<ns>/sa/<sa>` — preserved at namespace+SA granularity):

```
ns=catalyst-projector  sa=projector                ← control-plane microservice
ns=catalyst-gitea      sa=gitea                    ← per-Sovereign Git server
ns=muscatpharmacy      sa=wordpress                ← Application workload
ns=catalyst-openbao    sa=openbao                  ← OpenBao itself
```

**OpenBao auth method:** `kubernetes` (TokenReview-backed). Roles are bound to `(namespace, ServiceAccount)` tuples. Not the `cert` auth method, not JWT-SVID. See `platform/cilium/chart/values.yaml:107-118` for the canonical comment locking this decision.

**NATS JetStream auth:** the `bp-spire` `dependsOn` was removed from `clusters/_template/bootstrap-kit/07-nats-jetstream.yaml` in PR #665. NATS needs no SVID-based auth: the kernel-level WireGuard encryption between every pod covers in-flight traffic.

Each service signs in to the platform's bus with an account of its own. The account may publish the subjects whose producer it is in the register of the event subjects (`docs/contracts/C3-event-subjects.yaml`), read those it consumes, acknowledge its own consumers and receive answers on an inbox of its own; the server refuses everything else. `docs/contracts/C3-bus-accounts.yaml` names the account of each component, and `tools/guards/cmd/bus-accounts` writes the server's list from the two files. A password is born in OpenBao, where the server and the one service account can read it, and both mount it as a file. What the bus does not hold: an answer of the server itself (that a message is stored, the state of a consumer) goes to the subject that the request names, and it is no event. The bus also does not check what an event says of its sender: where the register gives a subject to two accounts, either can write what the other writes. The checks of an installation that read an event run in the bus's toolbox Pod with the account `gate-check`, which reads two subjects and publishes none. The bus's own test publishes to a stream apart, and the chart, not the test, defines that stream; it answers no publisher, so nothing of the test can reach the stream of the events. An Organization's workloads have no account on this bus and no network path to it.

**Catalyst REST API auth:** workload calls are authenticated by SA bound-token (TokenReview); user calls by Keycloak-issued JWT.

*The authn path, end to end — no long-lived Secret-token, no SVID:*

```mermaid
sequenceDiagram
  autonumber
  participant Pod as Pod (ns + SA)
  participant KL as kubelet
  participant Svc as OpenBao / NATS / catalyst-api
  participant TR as K8s TokenReview
  KL->>Pod: project SA bound-token (1h, audience-scoped)
  Pod->>Svc: request + Authorization Bearer SA-token
  Svc->>TR: TokenReview(token)
  TR-->>Svc: valid → (namespace, ServiceAccount)
  Svc-->>Pod: authorize on the (ns, SA) tuple
  Note over KL,Pod: kubelet auto-rotates the token hourly
```

### 2.1 Node-to-node encryption — the control-plane exclusion is declared, not accidental

**The posture, stated once so nobody has to re-derive it from a ConfigMap:**

> WireGuard node-encryption is on for every node in every region **except** a node
> whose labels match `--node-encryption-opt-out-labels`, whose value is
> `node-role.kubernetes.io/control-plane`. On k3s every server node carries that
> label, so **the control-plane node of each region is excluded** — by upstream
> default, deliberately, for a reason that matters (below). Pod-to-pod encryption
> is unaffected on those nodes and remains 100%.

**Mechanism** (Cilium 1.19.3, read off the agent rather than off the docs):

```
$ cilium-agent --help | grep node-encryption-opt-out-labels
  --node-encryption-opt-out-labels string   Label selector for nodes which will
       opt-out of node-to-node encryption (default "node-role.kubernetes.io/control-plane")
```

The agent logs the decision at startup on a matching node:

```
level=info msg="Opting out from node-to-node encryption on this node as per
 node-encryption-opt-out-labels label selector"
 module=agent.datapath.wireguard-agent Selector=node-role.kubernetes.io/control-plane
```

`platform/cilium/chart/values.yaml` sets `encryption.nodeEncryption: true` and does
**not** set the selector, so the upstream default is in force. Nothing in the
rendered chart, in `cilium-config`, or in the headline `Encryption: Wireguard
[… Peers: N]` status line reveals the exclusion — only the `NodeEncryption:`
sub-field of `cilium-dbg status` does, on the excluded node alone.

**Why the exclusion is kept rather than overridden.** The connection a node uses to
publish its rotated WireGuard public key would otherwise be encrypted with the very
key being replaced. Excluding the node that hosts the API server keeps key rotation
and node re-provisioning from deadlocking against themselves. Overriding it (an empty
selector) is a security-posture change that has to be argued here **and** re-proven on
a fresh prov through a key rotation — never flipped silently in a values file.

**What the exclusion costs, precisely.** On an excluded node, traffic sourced from or
destined to the **host network namespace** is not WireGuard-wrapped: API server
(:6443), etcd (:2379/:2380), kubelet (:10250), cilium-health probes, the cilium
agent's ClusterMesh client connections, and the hostNetwork `cilium-envoy` gateway
hop to backend pods. Every one of those except the envoy hop carries its own TLS
(k3s serving certs, etcd peer/client TLS, ClusterMesh mTLS), so the loss is a layer of
defence in depth rather than credentials in the clear. The envoy hop is the one that
is post-TLS-termination, and it stays on the per-region private VPC subnet. **Pod-to-pod
traffic — including every cross-region ClusterMesh pod flow — is unaffected**, because
that is the base WireGuard feature and not the node-encryption extension.

*The coverage map — pod-to-pod is 100% everywhere; only host-namespace traffic on the excluded control-plane node falls back to its own TLS:*

```mermaid
graph TB
  subgraph W["Worker node — labels do NOT match the opt-out selector"]
    WP["pod-to-pod: 100% WireGuard (kernel)"]
    WH["host-namespace: WireGuard node-encryption ON"]
  end
  subgraph CPN["Control-plane node — node-role.kubernetes.io/control-plane"]
    CP1["pod-to-pod: 100% WireGuard (unaffected)"]
    CP2["host-namespace: node-encryption OPTED OUT (upstream default)"]
    CP3["API :6443 / etcd :2379-:2380 / kubelet :10250<br/>carry their OWN TLS (defence in depth)"]
    CP4["hostNetwork cilium-envoy gateway hop<br/>post-TLS-termination, stays on private VPC subnet"]
  end
  GATE["scripts/check-live-node-encryption.sh<br/>fails closed unless each agent's state matches its node labels"]
  W --> GATE
  CPN --> GATE
```

**The gate.** `scripts/check-live-node-encryption.sh` reads every cilium agent in every
region given to it and fails closed unless each agent's `NodeEncryption` state is the
one its node's labels imply under the selector declared above. It catches a worker that
silently opted out, a control-plane node that silently did not, an agent still carrying
a state its node's labels no longer imply, an exclusion set that grew, and a state it
could not read. It is wired into `scripts/verify-sovereign-convergence.sh` (step 7) and
its detector self-test runs on every PR that touches the guard or the Cilium chart.

```bash
scripts/check-live-node-encryption.sh --kubeconfig <region-a> --kubeconfig <region-b>
scripts/check-live-node-encryption.sh --self-test     # detector proof, no cluster
```

Live on hw292 (dep `1c56518035a83e03`, 2026-08-03): 8 agents, 2 regions —
`NodeEncryption Enabled=6  OptedOut=2`, the two being `…-a-cp1-54be6d` and
`…-b-cp1-6a755c`, exactly the label-selector match. Refs #5637.

### 2.2 Network separation and the firewall

> State: target. Decision: ADR-0019

Target, not built. A region is one cluster, and its zones are the edge node pool, the platform namespaces and one namespace and vCluster per Organization ([ADR-0019](adr/0019-zones-are-namespaces-and-an-edge-pool.md)). ADR-0019 separates the zones by default-deny policy, the Organization fence, the edge taint and security groups. Today the security groups of the provider module are in place, and `platform/plane-isolation` puts an ingress allow-list on each platform namespace it lists, with egress open. The Organization fence and the edge taint do not exist yet. The cluster-wide default deny of `platform/network-policies` is installed switched off (see also §10). Epic NET-160 builds default deny in both directions, proven by gate check NET-G06; NET-170 builds the Organization fence (NET-G07); epic NET-180 builds the edge node pool; epic NET-250 puts a firewall in the path.

The network claims that may be made are the five of ADR-0019 point 7: encryption in transit between nodes, as §2.1 defines it; identity-based default-deny policy, once gate check NET-G06 is required; no workload mutual TLS; no egress gateway; a firewall in the path only where a `WebApplicationFirewall` is Ready. No `WebApplicationFirewall` exists on an installation today, so no firewall is in the path. The kit can create one per region behind a value that is off by default ([ADR-0050](adr/0050-a-new-installation-has-a-firewall-in-front-of-its-gateway.md)). Switched on, it covers the hosts of the shared Gateway. The console, its API, the marketplace and every host of an Organization sit behind the console Gateway, which has a firewall and a value of its own: it blocks for the marketplace, watches addresses and headers of the others, reads no body of theirs, and cannot read a host whose TLS ends at the Organization's own server.

**The public UDP port of a product: decided, not built** ([ADR-0043](adr/0043-a-public-udp-port-of-a-product.md)). A Blueprint only declares such a port. The sovereign-admin admits it in one list per Sovereign, `extraPublicUdpPorts`, which names each port with the product that uses it; the list is empty by default, an empty list changes nothing, and two products cannot hold one port. The pod that binds the host port runs in one edge namespace with a wider Pod Security level, where a Kyverno rule admits only the listed host ports and refuses the host network, host paths and privileged containers; an Organization's namespace stays at `baseline`. The port is reached through the region's balancer, which forwards to that host port on an edge node (on AWS a worker edge node), without a node port and without a Service of type LoadBalancer. Nothing of this exists today. NET-333 builds the edge namespace, its rule and the field of the Blueprint; CLD-223 builds the ports on the balancers of Huawei and AWS; a third package, not in the plan yet, brings the product's pod into the edge namespace and the list to the balancer. They are built when a product asks for its first port, and until all three are done no product is reachable on a public UDP port.

**Who may serve a host on the platform's Gateways: in the chart, enforced at admission.** A host belongs to exactly one owner, and a route is admitted only when its namespace owns every host it names. The Kyverno policy `route-host-ownership` (`platform/kyverno-policies`) reads the owner from the listeners of the Gateways: the listener `console-https-<label>` grants the zone of an Organization to the Organization's namespace, and every other listener carries hosts of the platform. A host that begins with `console.` is served by the platform's namespaces alone, in every zone. The platform's names come first: the Sovereign's own name and every host below it are the platform's, whatever an Organization is called, and a new Organization cannot take that name, a reserved one or one whose zone is another domain the Sovereign serves (`core/services/shared/orgslug`, asked by the sign-up, the console and every write of an Organization file). A route that names no host, a wildcard or a host of another owner is refused with a line that names the route, the host and its owner; the one route without a host is the redirect to https on the Gateways' plain port; Gateways and ListenerSets are written in the platform's namespaces only. Each route of the API that writes an Application answers 400 `host-not-admitted` before it writes anything, for each parameter it knows as a host of the Blueprint's own route (`products/catalyst/bootstrap/api/internal/routehosts` lists them); a host under any other parameter is refused at admission. And the Blueprints that take a host fail at render for a console host, a wildcard or a host that is not in the form of the Gateway API. One table of hosts tests the policy, the API and the charts (`platform/kyverno-policies/chart/tests/route-host-ownership/hosts.tsv`). When the read of the listeners fails, the policy refuses rather than guesses an owner, also for a route of the platform; Flux sends it again.

A route that stood before the rule keeps serving: admission judges only a create or an update (before an upgrade: `docs/RUNBOOKS.md` section 2.35). The background scan reports it under the check `route-host-ownership` on the compliance page, and every create or update of it is refused until its hosts are its own, also the dry run Flux makes on each pass: the Kustomization that holds it is not Ready within one interval and updates none of its objects, while the route keeps serving. The sovereign-admin corrects `spec.hostnames` or deletes the route; a delete is never refused. A route inside a vCluster is judged when it reaches the host cluster. Gate check NET-G11 asks each region to refuse eight such routes, two of them with the label below.

**Who may publish a DNS name: in the chart, enforced at admission.** ExternalDNS (`platform/external-dns`) publishes the names of two kinds, Services and HTTPRoutes, and an admission rule says for each who owns a name. The hosts of a route are held by `route-host-ownership` above. The names that a Service or a route states in the annotations `external-dns.alpha.kubernetes.io/hostname` and `internal-hostname` are held by the Kyverno policy `dns-name-ownership` (`platform/kyverno-policies`), which reads the owner from the same listeners. An Organization's namespace states names strictly below its own zone, as `<name>.<zone>`; a name of another Organization, of the platform or of another domain, the zone itself, a name that begins with `console.` and a wildcard are refused with a line that names the object, the name and the zone it may use. The platform's namespaces, among them the one of the Sovereign's own mail Service, state the platform's names and none of an Organization's zone; every other namespace states none. Every write that can state a name is judged by the object it results in: a create, an update, a patch, a server-side apply and a write of a Service's status. An empty entry in a list of names is refused for everybody, and so is an annotation of a route without a name, because the publisher reads an empty name of a route as every host of its listener. A name with an underscore, such as the ones that prove a mail sender's domain or answer a certificate challenge, is refused in these annotations for everybody: the platform writes those records in its zones itself. When no Gateway can be read, an Organization's name is refused rather than guessed. An object without the annotations is not judged. An object that stood before the rule stays, is reported under the check `dns-name-ownership` on the compliance page, and is refused at its next create or update until its names are its own (`docs/RUNBOOKS.md` section 2.35). ExternalDNS reads no other kind: a source is added only together with a rule that holds its names.

**Whose account a release of an Organization runs as: in the chart, enforced at admission** ([ADR-0078](adr/0078-the-rules-for-an-applications-release-hold-for-every-way-it-is-written.md)). The Kyverno policy `release-account` (`platform/kyverno-policies`) admits a `HelmRelease` in the namespace of an Organization only when it names the account `catalyst-release` of that namespace and writes into that namespace alone. The releases the platform itself writes there, the Organization's vCluster, sign-in and agent, are listed by name, chart and source in the chart's values and run without it only when Flux's own account or a cluster administrator (group `system:masters`) writes them. It judges a create and a change of `spec`, whoever writes it. A release that stood before the rule keeps running, and the unchanged release that Flux applies again is admitted; the first change of its `spec` needs the account. Before a release is written, the application-controller judges the Application, also one committed in the Organization's repository by hand: a Blueprint that is not listed for Organizations, an Environment of another Organization, and a parameter that only the platform writes with a value the platform did not write stop it with a reason on its status (`BlueprintNotOffered`, `ForeignEnvironment`, `PlatformParameter`). What the platform wrote is known from a record of digests in the platform's namespace, which no commit reaches. What stood in an Organization when the rule came is recorded there once and goes on; until that is done nothing is refused and a change that needs the record waits. **What the rule does not cover.** The rule judges releases and no other kind. The folder `regions/` of an Organization's repository is applied with the delivery engine's own account, so the right to push there is a right of the platform's trust; an account of its own for that folder is separate work.

**What the policy engine does not judge, and the lock on it.** Kyverno's webhooks leave out the namespaces `kube-system` and `kyverno` and every object with the label `app.kubernetes.io/part-of: cilium` (`platform/kyverno/chart/values.yaml`), because the network agent must be able to start its Pods on a node whose network is down, where no webhook answers. The writer of an object writes its labels, so the label is bound to its owner: the ValidatingAdmissionPolicy `webhook-exemption-label` of the same chart, which the API server judges itself, refuses a create or an update of any kind with that label outside those namespaces. Admitted are the service accounts of the agent and of its operator, Flux's helm-controller for the objects of the release `cilium` alone, and the cluster's administrators (`system:masters`), who install the agent at first boot. An update that takes the label off passes, and so does a controller's write of a status, of finalizers or of owners on an object that has the label already. The label and the namespaces are read from the exemption itself. `tools/guards/cmd/kit-policies` holds that no other object of the kit carries the label.

**What a pipeline job may do on its node: in the charts, not installed yet** ([ADR-0064](adr/0064-the-delivery-pipeline-runs-as-gitea-actions-jobs-each-a-pod-on-kubernetes.md)). `platform/gitea-runner` gives each job of a pushed workflow a Pod of its own in one namespace for one class of jobs. The runner's rights end at that namespace, a job's Pod carries no API token and no registration, root in it is an unprivileged user on the node, and its network reaches Gitea and the hosts the installation names. Two nets refuse privilege: Pod Security admission of the namespace, and the Kyverno policy `ci-job-privilege`, a fixed Deny. The policy judges every Pod of a namespace with the label `openova.io/ci-class` and every Pod the runner creates, wherever it stands. It admits a privileged container only in a namespace of the class `nested` on the node group `ci-nested`, and the host's network, processes and files in no class. FND-677 installs the runner.

**What the independence proof closes, and what it says.** The last step of the cutover holds the egress of every region closed but for a list (`egress-block-test`, `platform/self-sovereign-cutover`). A way out that another network policy opens beside the list is closed for the length of the hold, for the Pods that policy selects and for no other, so that a Pod such as the disk driver keeps its way to its own cloud. The Sovereign's own hosts (front door, sign-in, registry, Git) are on the list by name in every region, at each address the region's resolver gives. A region whose Pods have IPv6, or whose Cilium settings do not say that they have none, is refused before its hold: the closings match IPv4 alone. The status of the step says from which source the hold is known to have stood (the word of Cilium's operator and the read-back from the region's API server; no agent is asked) and lists per region what was not judged.

**A cluster whose given machine has no WireGuard.** A server that its owner gives may run a
kernel without the module. Its cluster then encrypts with the kernel's IPsec (AES-GCM) on
every node, chosen once by the first boot ([ADR-0084](adr/0084-a-cluster-encrypts-in-one-way-and-ipsec-stands-in-for-wireguard.md)). What differs:

| | WireGuard | IPsec |
|---|---|---|
| Pod to Pod on another node | encrypted | encrypted |
| A node's own address, either end | encrypted, but for the excluded node | **not encrypted by the network.** The API server, the kubelet and etcd carry their own TLS; a service of the host network without TLS, for example a name query of a Pod in the host network, is readable between the machines |
| Gateway (`cilium-envoy`) to a Pod on another node | as above | encrypted by the source code of Cilium 1.20.4, which counts the gateway as a source inside the cluster; not yet read on a wire |
| Key | one per node, made by its agent | one for the cluster, in the Secret `cilium-ipsec-keys`, mounted as a file; each pair of nodes derives its own from it. Root on any node can read it, so it is replaced after a machine has left |
| Two regions | yes | refused |

A machine whose kernel has neither may run alone. No machine joins a cluster that does not
encrypt, or whose nodes do not all say the same way; `docs/RUNBOOKS.md` §2.44 has the reasons
and §18.6 the commands.

**The first packets after a join.** An agent sends a packet unencrypted while it does not know
the key of the other node. So the first packets between Pods may be readable for a short time
after a machine has joined, until both agents know each other's key. This is so with both ways.
Only Cilium's strict mode would close it, and it is not on.

**What runs on the nodes' own addresses.** With IPsec the network encrypts none of this,
but for the one row that says so. The table has the workloads whose charts ask for the host network or a host port in the kit of a given server, the Jobs of the upgrade controller, and K3s. The front of the firewall, which is off by default, uses the host network too; it opens no port.
"Crosses" means: from one machine to another one once a worker has joined. The list is read from
the rendered charts of the kit; what it says about K3s, the upgrade Jobs and the health probes is how those
products work, not a measurement.

| Workload and port | Crosses? | Protected by |
|---|---|---|
| `cilium` 4244 (Hubble) | yes | TLS with client certificates |
| `cilium`, health probes between the agents | yes | nothing; they carry no user data |
| `cilium` 9965, `cilium-envoy` 9964, `cilium-operator` 9963 (metrics) | no: the kit's collector does not ask them | nothing, if somebody asks them from another machine |
| `cilium-envoy` 443 and 8443 | yes | TLS |
| `cilium-envoy` 80 and 8080 | yes | nothing: plain HTTP |
| `cilium-envoy` to a Pod on another node | yes, user traffic | IPsec, by the source code of Cilium; not yet read on a wire |
| `clustermesh-proxy` 12379 | no: a given server has no second region | its name query would be readable |
| `dragonfly-client` 4000 and 4005 (pieces of images), and its calls to its manager and scheduler | no: it does not run on a joined machine | **nothing** |
| `dnsdist` 53 | yes, name queries | nothing, as DNS is |
| Jobs of the upgrade controller, no port; those of the Plan `node-packages` run on a joined machine too | yes, calls to the API server and name queries | TLS to the API server; nothing for the name queries |
| K3s 6443 and 10250, and its built-in registry | yes | TLS of K3s |
| K3s 2379 and 2380 (etcd) | no: one server | TLS of K3s |

`dragonfly-client`, which shares images between nodes, stays off a joined machine for one reason:
that machine has the taint `machines.openova.io/joined` and the client does not tolerate it.
Whoever takes the taint away or gives the client the toleration puts image layers on the wire in
the clear. With WireGuard too the control-plane node is left out of node encryption (see above).

### Why this configuration is sufficient today

| Concern | How it's met today |
|---|---|
| In-flight encryption (pod-to-pod) | Cilium WireGuard, kernel-level, 100% mesh, no opt-out; IPsec in the cluster of a given machine without WireGuard (§2.1) |
| In-flight encryption (host-namespace: node↔node, node↔pod) | Cilium WireGuard node-encryption on every node whose labels do not match the opt-out selector — today that is every worker; the control-plane node of each region is excluded upstream-by-default. Declared and gated in §2.1 |
| Workload-to-workload authentication | K8s SA tokens validated server-side via TokenReview |
| Token rotation | Projected SA bound-tokens auto-rotate hourly (kubelet) |
| Defense against stolen long-lived tokens | Bound tokens are scoped to a single Pod + audience + 1h TTL; the legacy unbound SA secret-tokens are not used |
| Cross-Org isolation | vcluster boundary + NATS Account boundary + Keycloak realm boundary; SA tokens don't cross vcluster boundaries |
| Node-level identity | Cilium gives every node a WireGuard public key; CiliumNetworkPolicy + identity labels enforce L3/L7 policy at the eBPF datapath for the policies that exist. Default deny per namespace is target, not built (§2.2) |

### Re-enable triggers (when to re-introduce SPIRE)

The `platform/spire/` chart is retained for the following scenarios. None apply today; re-enable requires founder ruling that overrides PR #665.

1. **Cross-Sovereign workload federation.** When workloads in Sovereign A need to authenticate to services in Sovereign B without round-tripping through a shared K8s API server, SPIFFE federation (`SPIFFE/SPIRE` upstream-bundle exchange) is the canonical path. K8s SA TokenReview is local to one cluster.
2. **Compliance audit requiring sub-hour cryptographic workload attestation.** SOC2 Type II, PCI-DSS, or FedRAMP audits demanding (a) cryptographically attested workload identity (not bearer-token), (b) sub-hour rotation, (c) per-Pod fingerprint distinct from `(namespace, SA)`. The SA-bound-token model proves `(namespace, SA, audience)` but not Pod-fingerprint; SPIRE workload attestation (k8s_psat + parent selectors) proves the fingerprint.
3. **Per-workload-fingerprint authorization.** When the policy decision requires distinguishing two Pods running the same SA in the same namespace (e.g. canary vs stable, two replicas with different secrets), SA token alone cannot distinguish them. SPIRE workload attestation can.

If any of (1)/(2)/(3) becomes a hard requirement, the re-introduction roadmap lives in TBD-V29 (#2055) — the 8-PR sketch covers: split `platform/spire/` into `platform/spire-crds/` + `platform/spire/`, add `bp-spire-crds` + `bp-spire` to `clusters/_template/bootstrap-kit/`, author `ClusterSPIFFEID` CRs for the ~6 first-wave services, add `go-spiffe/v2` deps + `tlsconfig.MTLSClientConfig` to outbound HTTP clients, pair server-side `tlsconfig.MTLSServerConfig` + SPIFFE-ID ACLs, switch OpenBao auth from `kubernetes` to `cert`, re-enable oidc-discovery-provider, migrate remaining workloads in waves. Estimate 2000-3500 LOC, 2-4 weeks.

---

## 3. Secrets: OpenBao, injection and the exception register

> State: built. Evidence: SEC-G07, SEC-G08, SEC-G11, SEC-G12, platform/secrets-store-csi, platform/secrets-lib, scripts/secret-guard-baselines/secret-object-register.yaml

The rule ([ADR-0018](adr/0018-secrets-and-trust.md)): a credential that a workload of an Application uses is delivered from OpenBao into the running workload and never becomes a Kubernetes Secret object. A Secret object is allowed only as an entry of the exception register. Every value sits in one tier:

| Tier | Where the value rests | How it reaches the workload | Built today |
|---|---|---|---|
| 0 | The k3s tokens, the etcd key and the OpenBao seal key, as files on the nodes (§5.1); the agent token also rests in the Secret `catalyst-infra/k3s-join` (register entry `k3s-join`, class K) | Never through the Kubernetes API, except that Secret, which the node-pool Workspaces and the Hetzner autoscaler chart read. A machine of a pool with bounds and an enrolled machine never get that token: they join with one that ends within a day (below, "The join tokens that end") | Yes |
| B, the default | OpenBao mount `mounted/` | A CSI volume: a memory-backed file in the pod | Yes |
| A, register entries only | OpenBao mount `secret/`, and one Secret object | External Secrets writes the Secret | Yes |
| C | Made by OpenBao: certificates, SSH certificates, database users | cert-manager, SSH signing, the database engine | Certificates of the primary region and SSH certificates; no database engine (§4, §5.6) |

*The two paths of a value, injected (the default) and synced (a register entry):*

```mermaid
graph TB
  BIRTH["Birth Job of platform/secrets-lib<br/>or Password generator + PushSecret"]
  MNT["OpenBao mounted/ (tier B)"]
  KV["OpenBao secret/ (tier A)"]
  SPC["SecretProviderClass<br/>role workload, no secretObjects"]
  CSI["Secrets Store CSI driver<br/>no right on Secret objects"]
  FILE["Pod: file under /var/run/secrets/openova/"]
  ES["ExternalSecret<br/>namespaced SecretStore, role eso-ns"]
  SEC["Secret object<br/>register entry, secretbox ciphertext in etcd"]
  POD["Pod or controller that takes only a Secret reference"]
  BIRTH -->|"create only"| MNT
  BIRTH -->|"IfNotExists"| KV
  MNT --> CSI
  SPC --> CSI
  CSI -->|"pod's own service-account token"| FILE
  KV --> ES --> SEC --> POD
```

**Injection (tier B).** A chart declares the value under `generatedSecrets` of the library chart `platform/secrets-lib` with `delivery: mounted`. The library's birth Job makes a random value and writes it once, with create-only rights, at `mounted/<namespace>/sa/<service account>/<name>/e<epoch>` (or `mounted/<namespace>/shared/<name>/e<epoch>`). No Secret, ExternalSecret or PushSecret is rendered for it. The pod declares a CSI volume of driver `secrets-store.csi.k8s.io` with a `SecretProviderClass` of provider `openbao`, role `workload` and audience `openbao`, and with no `secretObjects`. The kubelet hands the driver the pod's own service-account token. OpenBao answers only for the paths of that service account and the shared paths of its namespace, and the value lands as a file under `/var/run/secrets/openova/`. The driver of kit slot 15b (`platform/secrets-store-csi`) has no right on Secret objects (`syncSecret.enabled: false`) and re-reads every mounted object once an hour. While OpenBao is unreachable, a running pod keeps its file and a new pod waits in `ContainerCreating`; there is no fallback to a Secret object. The access of catalyst-api to the clouds it provisions comes the same way, but no Job makes it: a sovereign-admin writes it into the store, `catalystApi.cloudCredentials.clouds` of `bp-catalyst-platform` names the clouds and renders the class, and catalyst-api reads each file at each use. The keys given with one installation or wipe are no file of its Pod: they come and go with that work, and catalyst-api keeps them in its own subtree of the store with its projected service-account token (§11.2).

**A binding for one service account (SEC-622).** A capability binding lies at `mounted/<consumer's namespace>/shared/binding-<alias>/e<epoch>`, where every service account of that namespace reads it. A Blueprint that names a `serviceAccount` in its `requires` entry gets the binding at `mounted/<consumer's namespace>/sa/<service account>/binding-<alias>/e<epoch>` instead, which the templated policy of role `workload` opens to that account alone. The account is a name in a namespace: Applications of one Blueprint in one namespace that name the same account share it. The account signs in with a login of its own. `bp-postgres` is the one implementation that keeps such a binding; the entry of every other capability is refused in the check of the pull request, and every other implementation at the order. A `bp-postgres` Application stays on its installed version until its own update; one whose version keeps no such binding is refused by its name (409 `provider-update-required`), at an order that reuses it and at an update that would move a binding on it, before anything is written. It is updated first. An installed Application moves on its updates: the first one, in one commit, writes the second login and points the Application at it while the first login still works; an update after both Applications run on the new path drops the first login with its binding. Until that second update the old binding stays readable in the namespace. An Application whose finished move cannot be seen (a second region in another cluster, or a release that does not wait for its pods) keeps the first login.

**The binding of a database's backup (SEC-631, [ADR-0053](adr/0053-the-backup-key-of-a-products-database-reaches-the-database-operator-alone.md)).** A `requires` entry with `backupOf` orders a bucket for the backup of the database the Application brings. Its binding lies at `mounted/<namespace>/backup/binding-<alias>/e<epoch>`, which no Pod's role reads: role `workload` opens `sa/` and `shared/` only. Service account `eso-reader` of the same namespace reads it through SecretStore `openbao-backup`, because the database operator takes only a Secret reference, and the application controller writes the one ExternalSecret `<release>-backup-store` (register entry `organization-database-backup-store`). This is the only part of `mounted/` that External Secrets reads. The platform orders this backup by itself, for every Application whose Blueprint names its database and for the database of each Organization's agent runtime, whose Secret is `bp-kagent-backup-store` ([ADR-0083](adr/0083-the-platform-orders-the-backup-of-every-database-of-an-organization.md)).

A workload reads the file in one of three ways: the program reads the path; the image's own file variable points at it (WordPress: `WORDPRESS_DB_PASSWORD_FILE`); or the library's entrypoint shim `openova.envFromFiles` exports the files as variables and then starts the original command (no chart uses the shim yet). First-party Go services read the file through a small package `internal/secretfile` (`core/services/auth`, `products/chargeback`). Gate check SEC-G08 proves that a mounted value is in no Secret object and that no other service account can read it. Gate check SEC-G12 proves that the proof Application, WordPress (`platform/wordpress-tenant`), runs with no `secretKeyRef` in its pods. Its database owner password still rests in one Secret, which the database operator reads (register entry `wordpress-db-owner`, class U).

**Synced (tier A).** For a consumer that takes only a Secret reference, the chart declares `delivery: synced`. The library renders a Password generator and a PushSecret (`updatePolicy: IfNotExists`, `deletionPolicy: None`) into the namespace's own SecretStore `openbao`, which logs in as role `eso-ns` and reads only below `openova/apps/<namespace>/`. An ExternalSecret then writes the Secret object and names its register entry in the annotation `secrets.openova.io/register-id`. In a namespace of an Organization `openbao` takes the place of the cluster-wide store `vault-region1`, which serves no such namespace, because more than the platform's controllers create one there: a chart that the Organization installs renders its own, and its values decide the key and the store. An Organization's own Git intent and the platform's API cannot create one. In `openbao`, OpenBao itself sets the limit, by the namespace of the account that signs in, and the admission rule `external-secret-remote-key-scope` refuses a foreign key before it is stored. On a Sovereign of several regions a chart also writes its shared values into each peer region, through the ClusterSecretStores `vault-<peer>`. They serve every namespace and sign in with one identity for all of them, so there the admission rule sets the limit per namespace; the same limit in the store itself is a task of its own. The sign-in bridge writes the client credential of an Organization's Application to `openova/apps/<namespace>/sso/<realm>/<client>` as well, so that the Application reads it there. The value never passes through Helm or Git. The older cluster-wide store `vault-region1` still serves the legacy keys that `legacyKeyMap` of `platform/external-secrets-stores` lists; the admission rule `external-secret-remote-key-scope` refuses every other key from a platform namespace (gate check SEC-G07).

**The platform's own object store (INF-645).** Where the platform keeps its objects in the store of its own kit, `platform/seaweedfs` makes one key and one bucket for each purpose: backups of the cluster, archives of the databases, the registry, snapshots of the secret store, state of the infrastructure. A key reads, writes, lists and tags in its own bucket and nothing else. Its secret part is a synced value of namespace `seaweedfs`, and its Secret `object-storage-<purpose>` may be copied only into the namespaces that read for that purpose (register entries `object-storage-*`). The administrator's key of the store is in none of them. Each region draws its own keys, because each region has its own store.

**The exception register.** `scripts/secret-guard-baselines/secret-object-register.yaml` lists every Secret object that the platform allows. Each entry names its class, its consumer, the reason and its removal package. Class K: a Kubernetes or controller interface accepts only a Secret reference. Class U: an upstream chart's pod can consume nothing else today. Class T: a transitional stop-gap. An Application credential is never class K. Guard G10 (`scripts/check-secret-object-register.sh`) checks the file and the chart sources on every pull request. Gate check SEC-G11 counts the Secret objects of the platform namespaces on the gate Sovereign that match no entry; the limit `allowedUnmatched` in the file may only fall.

**The bring-up Secrets (class K, kept).** Two Secrets hold a value that a reader needs before the store can serve, so they stay as class K with obligations instead of a removal package (SEC-198). `flux-system/cloud-credentials` holds the cloud credential: the disk drivers and cloud controllers of kit slots 55, 55a, 55b and 55c take it by `spec.valuesFrom`, and OpenBao's own volume binds on the storage class that a disk driver installs (slots 15b, 16, then 08), on every install and every cold start of a region; the hand-over steps ownership-pivot and parent-release read the bootstrap key from it, and ownership-pivot also reads the one of a further cloud in that cloud's first region when the variables handed over hold none. `catalyst-infra/k3s-join` holds the region's agent token for the node-pool Workspaces; the token is born on the parent and is not in the store. The obligations of both: no pod mounts it, and only the readers its entry names read it, with no new reader; it gets no reflector copy and never holds an Application credential. First boot writes `cloud-credentials` and nothing rewrites it; it rotates only with a new first boot of the region. First boot writes `k3s-join`, and the trust-root migration of an existing cluster (`tools/guards/cmd/sec-migrate-existing-sovereign`, step `tok-join`; `docs/RUNBOOKS.md` §14 step 4) rewrites it; nothing else writes it. That migration rotates it: it gives the region's servers and agents a new agent join value, waits until each agent node is Ready, then rewrites the Secret once with that value where the Secret exists; otherwise a new token comes only with a new region. One defect stays open: after the hand-over revokes the bootstrap key, the bring-up drivers still hold it (`docs/ledger/plan/found/SEC-198.md`).

**The join tokens that end.** The controller `join-tokens` (bp-machine-operations, one in each region) makes the only tokens that let a further machine in without a first boot by the platform: one for the region's node pools with bounds, good for 22 hours and renewed 11 hours before its end, in the Secret `catalyst-infra/k3s-join-pools` (register entry `k3s-join-pools`, class K, since a Workspace takes an environment value from a Secret only); and one for each enrolled machine, good for two hours, in OpenBao, taken back when its Node is there. Each is also a Secret `bootstrap-token-<id>` in `kube-system`, which the cluster refuses after its end and removes. The controller's account reads no Secret there, and the admission rule `machine-join-token-scope` lets it make nothing but such tokens, for the group of joining agents, with an end within 24 hours. To end one before: `docs/RUNBOOKS.md` §2.47. The reasons: [ADR-0079](adr/0079-each-region-makes-the-tokens-its-machines-join-with.md).

**The parent's own accounts of a cloud.** The parent reads its access to each cloud from files that the Secrets Store driver mounts: `cloud-credential.<provider>.<key>` for the account without a name, `cloud-credential.<provider>.<account>.<key>` for each further one (CLD-603). Four rules hold for a named account:

1. The request that creates an installation gives the name in `cloudAccounts`, never a key. Only a sovereign-admin may give one. A name that is not mounted, or one beside a credential for the same cloud, is refused before anything is made.
2. The name stays in the record. The check before the creation, the retry, the wipe, a wipe that goes on after a restart and the cleaner read the files of that account and never those of another.
3. An account that is no longer mounted is not replaced by another one: what needs it is refused and names the missing file. Before a wipe the access is compared with the account in which the state says the installation was made, so a name that was given to another account later destroys nothing.
4. No value of an account stands in a record, a log, an answer or a file of the work folder; each OpenTofu command gets it by its environment (ADR-0080).

A record without a name belongs to the account without a name.

**What a chart puts in Git:** `SecretProviderClass`, `SecretStore`, `ExternalSecret`, `PushSecret` and generator manifests, the path and epoch of each value, public keys and root CA certificates. Never a value; §3.1 lists the values that Git still holds today.

**Where a rendered Secret rests today.** etcd holds every Kubernetes Secret as `secretbox` ciphertext: the k3s server of a new Sovereign is started with `--secrets-encryption --secrets-encryption-provider=secretbox` (`infra/providers/_shared/cloudinit-control-plane.tftpl`). The key rests in `/var/lib/rancher/k3s/server/cred/encryption-config.json` on each server node, and in etcd under the k3s server token. A cluster installed before these flags were added keeps its Secrets in the clear until its servers are migrated.

### 3.1 Not built: what Git and Secret objects still hold

> State: target. Decision: ADR-0018

Target, not built. These are true today and are removed by the packages of ADR-0018:

- The provisioning service writes each Organization's database password, as a literal value, into the manifests it commits to the Organization's Git repository (`core/services/provisioning/gitops/gitops.go`).
- The client secrets of the pin broker, of the `catalyst-api-server` service account and of the client `organization-realms`, which makes the realms of the Organizations (ADR-0069), are generated in the store (`platform/keycloak/chart/templates/generated-secrets.yaml`); nothing is derived from a release name or a salt any more. First boot writes no salt (ACC-632); Secret `flux-system/bootstrap-seed` of an installation made before that keeps the key `KEYCLOAK_CLIENT_SECRET_SALT`, which this release does not read, until a later release removes it (ACC-668).
- The secret of the client `organization-realms` opens the realm of every Organization, because Keycloak makes that client the administrator of each realm it creates. It still passes through two Secret objects: one in namespace `keycloak`, from which the peer regions get their copy, and one in namespace `catalyst-system`, which the organization-controller mounts as a file (register entries `organization-realms` and `organization-realms-reader`, removal of the second: SEC-210).
- Many platform charts still sync their values into Secret objects or render them with a Helm random function. The guards `scripts/check-no-plain-secret-manifests.sh` and `scripts/check-no-chart-random-secrets.sh` hold those sites to allow-lists that may only shrink, and each Secret is a register entry or one of the unmatched objects that SEC-G11 counts.
- The cluster-wide store `vault-region1` still serves the platform's own namespaces, each fenced by the admission rule to its own prefix and its legacy keys. It serves no namespace of an Organization.

---

## 4. Dynamic credentials

Target, not built. No sidecar, no `dynamicSecrets` field and no OpenBao database engine exists today. OpenBao mounts no `db/` engine; §5.2 lists the mounts that exist.

For databases, S3, and other systems supporting short-lived credentials, OpenBao mints them on demand:

```
Pod                   catalyst-secret-sidecar          OpenBao (DB engine)
 │                          │                                  │
 │ "give me Postgres"      │ authenticates via SA bound-token  │
 │─────────────────────────►│                                   │
 │                          │ mints Postgres user             │
 │                          │ TTL=1h                          │
 │                          │──────────────────────────────────►│
 │                          │ returns user/password           │
 │◄─────────────────────────│◄──────────────────────────────────│
 │
 │ connects to Postgres, opens connection pool
 │
 │ at T+50min: sidecar pre-emptively requests new creds
 │              app drains old pool, swaps to new creds
 │              no downtime
 │
 │ at T+1h: OpenBao revokes the old user
```

The sidecar is automatic for any Pod whose Blueprint declares `dynamicSecrets: true`. Apps that prefer in-process can use the Catalyst SDK directly. Apps that can't do either get a rolling restart at the TTL boundary (acceptable for low-tier workloads).

**Database engines supported:** PostgreSQL (CNPG), FerretDB, MongoDB-compatible, ClickHouse, Valkey, SeaweedFS/S3.

---

## 5. OpenBao: one independent store per region, never stretched

> State: built. Evidence: SEC-G03, SEC-G04, SEC-G05, SEC-G10, platform/openbao/chart/values.yaml, clusters/_template/bootstrap-kit/08-openbao.yaml, docs/contracts/c8-seal-provider.md

Each region of a Sovereign runs its own OpenBao (`bp-openbao`, kit slot 08) with its own Raft storage, its own seal key and its own tokens. No Raft quorum and no replication cross a region boundary, so the loss of one region never blocks the store of another.

### 5.1 Seal and start

- **Seal kind `static-node-file`** (contract C8, [`docs/contracts/c8-seal-provider.md`](contracts/c8-seal-provider.md)). The seal hook of the provider pack (`infra/providers/<pack>/seal/main.tf`) makes a random 32-byte key per region in OpenTofu. Cloud-init writes it to `/var/lib/catalyst/seal/openbao-seal-<id>.key` (mode `0400`) on every control-plane node and applies the seal block as ConfigMap `flux-system/sovereign-seal-profile`. The block names the key file and holds no key bytes. The key never enters the Kubernetes API.
- **Seal volume.** A pack whose hook names a seal volume (output `volume_device`) gets a separate data disk, formatted once, labelled `catalyst-seal` and mounted at `/var/lib/catalyst/seal`, so the key file is not written to the system disk. Today one of the three packs names a seal volume; the other two keep the key file on the system disk.
- **Cached user data.** The key bytes reach the node in its cloud-init user data, which cloud-init keeps under `/var/lib/cloud/` on the system disk: `user-data.txt`, `user-data.txt.i`, `cloud-config.txt` and `obj.pkl` of the instance, and the NoCloud seed `user-data` of the local pack. The last step of the boot's work, before the completion mark, shreds these files and writes `/etc/cloud/cloud-init.disabled`. Cloud-init writes them again at every boot it runs, so it does not run at a later boot; its semaphores stay, so nothing of first boot runs again. After first boot no file under `/var/lib/cloud/` holds the key (render test `infra/providers/_shared/tests/cloudinit_render.tftest.hcl`).
- **What still holds the key, and who reads it.**
  - The key file in `/var/lib/catalyst/seal` (mode `0400`, owner `100:1000`): root on the node, and the OpenBao server pod, which mounts the directory read-only. A copy of the seal volume carries it; on a pack without a seal volume, so does a copy of the system disk.
  - The user data at the cloud's metadata address, served for the life of the server: root on the node, a pod on the host network, and a pod labelled `network.openova.io/metadata-access: "true"`. Policy `baseline-deny-metadata` (kit slot 26) refuses every other pod.
  - Cloud-init's merged configuration under `/run/cloud-init/`, in memory and readable by root only, until the node next boots.
  - The OpenTofu state of the pack (`random_bytes.seal`). Until the handover it is in the work folder of the provisioning service, encrypted with a key that the parent's OpenBao keeps (ADR-0080). At the handover it is archived into the Sovereign's own OpenBao at `secret/catalyst/tofu-phase0-archive` (an index there, the files in parts below it), encrypted at rest by the store and read by an identity whose policy reads those paths, and the work folder is deleted (`products/catalyst/bootstrap/api/internal/handler/handover.go`). After the cutover, once every cloud is taken over, the archive is removed from the store with all its parts and versions (`core/cmd/sovereign-ops/internal/pivot/usedbundle.go`).
- **Start.** The server pod runs only on control-plane nodes (`nodeSelector catalyst.openova.io/role: control-plane`), mounts the seal directory read-only at `/openbao/seal` and unseals itself at every start. Without a seal block, ConfigMap `openbao-seal-config` is not rendered and the server does not start: it never falls back to a Shamir seal.
- **Self-initialisation.** On the first start of an empty store, the `initialize` block of the server configuration enables Kubernetes auth, writes policy `openbao-config-admin` and binds it to the service account of the configuration reconciler. OpenBao revokes the root token it used at once and makes no recovery key. There is no init Job, no unseal-key Secret and no root-token Secret (gate check SEC-G03).
- **Audit.** The file audit device `stdout/` is declared in the server configuration, so it exists before the first request. Every request is logged to the server's standard output (gate check SEC-G05).

### 5.2 Configuration, mounts and identities

The configuration reconciler (Deployment `openbao-config`) applies every policy, role and mount of ConfigMap `openbao-config-desired` once a minute. It logs in with its own service-account token. No component holds a long-lived OpenBao token: the token of OpenTofu's state key is minted every 15 minutes by External Secrets and lives at most one hour.

| Mount | Holds |
|---|---|
| `secret/` | Tier A values that External Secrets syncs, at `openova/apps/<namespace>/`, and the legacy keys of the cluster-wide store |
| `mounted/` | Tier B values, read by the pod's own identity (§3); `<namespace>/backup/`, the keys of the databases' backups, by External Secrets alone |
| `transit/` | Key `tofu-state`, which encrypts the infrastructure state; its offline backup: [`RUNBOOKS.md`](RUNBOOKS.md) §2.17 |
| `ssh/` | The SSH certificate authority of the region; the key never leaves OpenBao |
| `pki-root/`, `pki/` | The internal root (primary region only) and the region's intermediate, with the root's certificate behind it in `pki/`, so `ca.crt` names the root and the regions verify each other; the cert-manager issuers `openbao-internal` and `sovereign-mesh-ca` sign at `pki/` |

Workloads log in with projected service-account tokens: Kubernetes auth inside the cluster, JWT auth between regions. The policies are templated on the caller's namespace and service account, so one role serves every namespace: `workload` reads the caller's own subtree of `mounted/`, `eso-ns` is the External Secrets identity of a namespace, and the birth Jobs may only create. A producer identity (value `producers`) may write into another namespace's path on a listed pattern and never reads a value. People sign in through Keycloak (OIDC); the administrator groups of the realm get policy `sovereign-admin`, which reads metadata, mounts, policies and leases, may revoke a lease, and reads no value. Break-glass is cluster administration, never an OIDC sign-in.

### 5.3 Public route

The user interface is routed at `bao.<domain>`. 15 system path prefixes, among them root generation, unseal, seal, init and rekey, are answered by the gateway with a redirect to `/ui/` and reach no backend (`platform/openbao/chart/templates/httproute.yaml`, gate check SEC-G04).

### 5.4 Backup and restore

CronJob `openbao-backup` puts one Raft snapshot every six hours into the object-storage bucket, under the region's own prefix, and deletes the region's snapshots older than 30 days. CronJob `openbao-restore-drill` writes a canary value, restores the next snapshot into a scratch OpenBao in its own pod and reads the canary back (gate check SEC-G10). Restoring a store: [`RUNBOOKS.md`](RUNBOOKS.md) §2.18.

### 5.5 Several regions: peer push

Shared material is written by the primary region into the store of every region. A Job or a store of the primary logs in to a peer with a one-hour identity token of its own OpenBao; the peer verifies the token against the primary's issuer (its mount `jwt-peer-<primary region>`) and grants create, update and read below one fixed prefix, never delete. For a store that prefix is `openova/apps/<namespace>/`: the ServiceAccount `eso-reader` of the namespace obtains the token, the token names the namespace, and the peer's policy takes the namespace from it. A ClusterExternalSecret (`platform/external-secrets-stores/chart/templates/clustersecretstore-peers.yaml`) gives the token to every namespace that carries the label `openova.io/organization` and to the platform namespaces listed in `peerStores.pushNamespaces`. Each region reads only its own store, so a region that takes over already holds the shared values. There is no promotion step. Leases and tokens belong to one region and are never copied.

**First exception: the registrar of an Organization's realm.** The regions of a Sovereign share one Keycloak, and in each region a sso-bridge registers the applications of that region with one client per realm (ADR-0069). The organization-controller writes that client's secret into the store of every region and logs in to a peer as the role `realm-registrar`, which is bound to the controller's identity. The role writes a value and reads or deletes the metadata of a value, only at `mounted/sso-bridge/sa/sso-bridge-reconciler/realm-registrar-*`, and never reads a value. It may delete because a removed Organization's secret goes in every region.

**Second exception: Git clients. Off by default.** It exists only where both values are true: `controllers.organization.gitClients.enabled` of `bp-catalyst-platform` and `gitClients.enabled` of `bp-openbao`. Both ship `false`: then no reconciler runs, the controller cannot list ConfigMaps cluster-wide, and no Git-client rule is in any policy, role or network rule of the secret store, except that an account may update a place `git-grant-*` of its own, which nobody makes. A product's client at the Git server of a region (id and secret, [`RUNBOOKS.md`](RUNBOOKS.md) §3.4b) belongs to that region alone. The organization-controller of the writing region registers it in each region and logs in to a peer as the role `git-client`. That role is bound to the controller's identity. It writes a value and reads or deletes the metadata of a value, only at `mounted/<namespace>/sa/<account>/git-client-*` and `git-grant-*`, and never reads a value. It may delete because a removed product, and a person who leaves, must lose the secret in every region.

**The one place a product may write: the grants of its users.** What a person allows a product at the Git server is a credential of that person. It lies at `mounted/<namespace>/sa/<account>/git-grant-<declaration>/<person>`. Policy `workload` lets the account named in the path read and update it, and no other workload reads it. The account has no create and no right on the metadata, so it writes only where the organization-controller made a place: for a product that declares a Git client and a person who is a member. Everything else in the store stays readable or closed to it. One registration at the Git server serves one person, so the controller ends exactly that person's grant by deleting the registration: on "Disconnect", and when the membership ends, in every region each time. The Git server looks a grant up at every use of a token, so the access in a region ends when the registration there is deleted, also for a token somebody copied. The stored grant goes first: a secret store or a Git server that does not answer delays the end in its own region until it answers. The request is kept at a Git server until every region has carried it out, and the person gets no new client in a region where the old one could not be ended. An error of the product cannot be kept from touching another of its own users' grants: all of them belong to its one account.

**What a consent at the Git server gives.** The product that a person allows acts with that person's whole right at the Git server, writing included, and for an administrator with the administrator's right. The scopes in the declaration are checked against a closed list but limit nothing: the Git server the platform ships (Gitea 1.22.3) does not enforce them. They stay a declaration until a Git server version that enforces them is in use. So the decision to install a product with a Git client is the decision to trust it with the right of each person who allows it.

**Before it is switched on anywhere**, a product must no longer need a person's right to write code: each workspace gets a machine user of its own at the Git server with write on ONE repository. The calls exist (`core/controllers/pkg/gitea/admin_users.go`: create the user, mint its scoped token, add it as a collaborator); nothing uses them for a workspace yet. Until then both values stay `false`. A declaration is accepted from any Organization's namespace with any `https` return address, and the platform registers it at the Git server that all Organizations share.

**How a consent is revoked.** The person presses "Disconnect" in the product, or removes the application in the settings of the Git account, under Applications; its tokens end there. Removing the declaration removes the application and every grant people gave it. Switching the values off stops the reconciler and removes nothing: remove the declarations first, then switch it off.

**Who is a member at the Git server.** Membership follows the Organization's member list (`spec.owners`) and nothing else. The organization-controller binds each account to the identity of the sign-in, never to a name or an address, and only for a verified address. An account that has the same name or address but another identity gets nothing. A person who leaves the list is taken out of every team, in every region that answers; a region that does not answer is named in the condition `GitMembersReady` and tried again. An empty or unreadable list removes nobody. A deleted Organization keeps its name until its people are out and its repository `work` is deleted in every region, so a later Organization of that name finds neither. Nobody holds the administrator's right on a repository, and no team of people holds the repository of the desired state. An existing local account is linked to a sign-in only with its own password. The rights of each role: [`RUNBOOKS.md`](RUNBOOKS.md) §3.4c.

A stretched Raft cluster (one quorum across regions) is rejected:

- A single region's network blip can cause loss of quorum if the majority of nodes are in the affected region.
- Cross-region latency degrades all writes (every write needs a cross-region majority ack).
- An entire region failure can leave the cluster without quorum.

### 5.6 Not built

> State: target. Decision: ADR-0018

Target, not built. These parts of [ADR-0018](adr/0018-secrets-and-trust.md) do not run today:

- **Three members per region.** The kit runs one member per region (`replicas: 1` in `clusters/_template/bootstrap-kit/08-openbao.yaml`). While it restarts, a new pod that mounts a value waits until the store has unsealed itself.
- **TLS on the listener.** Inside the cluster OpenBao is reached over plain HTTP at `http://openbao.openbao.svc.cluster.local:8200` (gate check SEC-G16, not built).
- **Seal kind `cloud-key-service`.** The test of the reference cloud's key service answered NO ([`docs/ledger/plan/spikes/SEC-135.md`](ledger/plan/spikes/SEC-135.md)), so every pack ships `static-node-file`. The seal key of a region is obtained by each reader that §5.1 names under "What still holds the key" (§10.1).
- **Database engine.** No `db/` mount exists: no dynamic database users and no static roles (§4; gate checks SEC-G13 and SEC-G15, not built).
- **PKI of a secondary region.** Its intermediate is not signed by the root, so its `pki/` refuses every request (gate check SEC-G09, not built).
- **Clusters installed before these changes.** The in-place migration of the seal, the k3s tokens and the etcd encryption of a kept cluster is not built.

---

## 6. Keycloak topology

Set at Sovereign provisioning time:

```yaml
# In Sovereign CRD spec
keycloakTopology: per-organization      # SME-style: each Org gets its own
# OR
keycloakTopology: shared-sovereign      # Corporate: one Keycloak for the Sovereign
```

*The two topologies, set once at provisioning:*

```mermaid
graph TB
  SPEC["Sovereign CRD: keycloakTopology"]
  SPEC -->|"per-organization (SME-style)"| PO
  SPEC -->|"shared-sovereign (corporate)"| SH
  subgraph PO["per-organization — blast radius per Org"]
    K1["minimal Keycloak per Org<br/>1 replica, embedded H2, ~150 MB"]
    R1["realm: muscatpharmacy"]
    R2["realm: acme-shop"]
    K1 --> R1
    K1 --> R2
  end
  subgraph SH["shared-sovereign — one perimeter"]
    K2["ONE Keycloak (HA, 3 replicas, Postgres)<br/>federates corporate Azure AD"]
    RA["realm: catalyst-admin (sovereign-admin)"]
    RB["realm: core-banking"]
    RC["realm: digital-channels"]
    K2 --> RA
    K2 --> RB
    K2 --> RC
  end
```

### 6.1 SME-style (`per-organization`)

```
Sovereign: omantel
└── Each Organization gets a minimal Keycloak (1 replica, embedded H2/sqlite,
    ~150 MB RAM, no HA)
    │
    ├── Organization muscatpharmacy
    │     Keycloak realm: muscatpharmacy
    │     Federations: Omantel-Mobile-OTP, Google, Apple
    ├── Organization acme-shop
    │     Keycloak realm: acme-shop
    └── …
```

**Why per-Org for SME**: blast radius. Muscat-pharmacy's Keycloak outage cannot affect Lulu-Hypermarket. Operationally cheap — minimal Keycloak fits in <200MB. SME tier customers don't need HA; if their Keycloak restarts in 10s during a deploy, that's tolerable.

**Larger SMEs** can opt into HA via a tier upgrade — same data model, just more replicas + Postgres backend instead of embedded H2.

### 6.2 Corporate (`shared-sovereign`)

```
Sovereign: customer-self-hosted
└── ONE Keycloak (HA, 3 replicas, Postgres backend)
    Federates to the customer's corporate Azure AD
    │
    ├── Realm: catalyst-admin (sovereign-admin team)
    ├── Realm: core-banking (Org)
    ├── Realm: digital-channels (Org)
    ├── Realm: analytics (Org)
    └── Realm: corporate-it (Org)
```

**Why shared for corporate**: the customer's security perimeter is the entire Sovereign. Every Organization within is a business unit of the same legal entity. Federation to Azure AD is the single auth choke-point anyway. Per-Org Keycloak would mean N times the Azure AD federation config — operational overhead with no security benefit.

### 6.3 App-level SSO

Every Application Blueprint can declare SSO support:

```yaml
# in bp-wordpress configSchema
sso:
  enabled: true   # auto-creates a Keycloak client in the Org's realm
                  # injects credentials via OpenBao + ExternalSecret
```

End users get one-click SSO across all Apps in their Organization without ever seeing OAuth config.

---

## 7. Rotation policy

Target, not built. No controller rotates credentials, and the tree defines no kind for a rotation policy: the definition of the kind `SecretPolicy`, which no code read, was removed by FND-099. No rotation dashboard exists.

Every credential class has a SecretPolicy that drives automatic rotation.

```yaml
apiVersion: catalyst.openova.io/v1alpha1
kind: SecretPolicy
metadata:
  name: stricter-rotation
  namespace: catalyst-system
spec:
  appliesTo:
    organizationLabels:
      tier: regulated
  rules:
    - kind: database-credentials
      maxTTL: 1h
      autoRotate: true
    - kind: api-token
      maxTTL: 90d
      autoRotate: true
      rotateBefore: 7d
    - kind: oauth-client-secret
      maxTTL: 90d
      autoRotate: true
    - kind: signing-key
      maxTTL: 365d
      autoRotate: false               # requires explicit approval
      requireApproval: [security-officer]
    - kind: tls-cert
      maxTTL: cert-manager-managed
```

| Class | Default | Notes |
|---|---|---|
| Workload identity (K8s SA bound-token) | 1 h, auto-rotated by kubelet | Not configurable. Audience-scoped per consumer. SPIRE SVID (5-min, X.509-cert) is the future-state target if a §2 re-enable trigger fires. |
| Dynamic DB creds | 1 h, auto | Per-Blueprint TTL configurable. |
| API tokens, OAuth client secrets | 90 d, auto | rotateBefore: 7d gives apps a refresh window. |
| Signing keys, root CAs | 365 d, manual approval | Auto-rotation possible but disabled by default for high-impact keys. |
| TLS certs | cert-manager controlled | Acme/Let's Encrypt, ~60 d, automatic. |
| User passwords (Keycloak) | User-managed + MFA | Min age policy enforced by realm. |

A `security-officer` sees a **RotationDashboard** view: every credential class, age, next rotation, force-rotate button (RBAC-gated).

---

## 8. The path of a secret value (no leakage)

> State: built. Evidence: SEC-G01, SEC-G05, SEC-G08, SEC-G12, platform/secrets-lib

The path of a value that a chart declares through `platform/secrets-lib` (§3):

```
1. Born:        In OpenBao. The birth Job (tier B) or a Password generator with a
                PushSecret, IfNotExists (tier A), makes the value and writes it
                straight into OpenBao. No Helm random function, no manifest
                value, no value in Git. A second run writes nothing.

2. Referenced:  Git holds the path and its epoch: a SecretProviderClass, or an
                ExternalSecret that names its register entry. No value.

3. Delivered:   Tier B: the CSI driver mounts the value as a memory-backed file,
                with the pod's own service-account token. No Secret object.
                Tier A: External Secrets writes one Secret object, a register
                entry, held in etcd as secretbox ciphertext.

4. Consumed:    The workload reads the file directly, through the image's file
                variable, or through the entrypoint shim.

5. Rotated:     A Git commit raises the epoch. The new value is born at the new
                path and the SecretProviderClass or ExternalSecret points at it.
                A chart whose pod template carries the path rolls its pods (WordPress
                does). The old value stays in the store. Nothing rotates on a schedule.

6. Audited:     OpenBao's declared audit device logs every request to the
                server's standard output; it sets no log_raw, so values are HMAC hashes.
```

*The same six steps as a lifecycle:*

```mermaid
stateDiagram-v2
  [*] --> Born: birth Job or generator writes into OpenBao (never printed)
  Born --> Referenced: SecretProviderClass or ExternalSecret names path and epoch
  Referenced --> Delivered: CSI file (tier B) or registered Secret (tier A)
  Delivered --> Consumed: file, file variable or entrypoint shim
  Consumed --> Rotated: epoch raised in Git, new value at the new path
  Rotated --> Delivered: a chart whose pod template carries the path rolls its pods
  Consumed --> Audited: every OpenBao request in the audit log
  Audited --> [*]
```

A value that a chart does not declare through the library takes the older paths that §3.1 lists. Gate check SEC-G01 proves that etcd holds Secrets as ciphertext; SEC-G08 that a mounted value is in no Secret object; SEC-G12 that the proof Application names no `secretKeyRef`; SEC-G05 that the audit device logs.

**Not built.** Rotation by OpenBao itself, of dynamic database users and static-role passwords, is target ([ADR-0018](adr/0018-secrets-and-trust.md), §4, §5.6). No controller rotates values on a schedule and no dashboard shows their age (§7).

**What never happens, by rule:**
- Plaintext secrets in shell command output.
- Plaintext secrets in issues, PRs, comments, or chat.
- Plaintext secrets in commit messages, branch names, tag names.
- A new Secret value under `clusters/` in Git: guard G1 (`scripts/check-no-secret-values-in-git.sh`) refuses it, and the workflow `security-scan` fails a pull request on a new finding of its secret scanner.

If a secret is ever leaked via terminal output (a misconfigured `kubectl describe`, a debug log), the leak is treated as a P1 incident: rotate immediately, audit history, communicate.

---

## 9. Compliance posture

> State: target. Decision: ADR-0029

Target, not built. No policy of the tree carries a mapping to a framework control, and the bootstrap kit does not install the chaos Blueprint `bp-litmus`. [ADR-0029](adr/0029-compliance-plane.md) records how framework mappings and resilience findings reach the compliance posture hub. The table states the intended posture of each standard, not what runs.

| Standard | Catalyst posture |
|---|---|
| **SOC 2 Type 2** | Audit logging in JetStream + OpenSearch SIEM cold storage. SecretPolicy enforces rotation. EnvironmentPolicy enforces approvals. |
| **PSD2 / FAPI** | Fingate Blueprint composes Keycloak (FAPI authorization), eIDAS cert verification, ext_authz. |
| **NIS2** | Falco runtime detection + OpenSearch SIEM + Kyverno policy + supply-chain (cosign + Syft+Grype). |
| **GDPR** | Per-region data residency via Placement spec. Right-to-be-forgotten flow defined per Application Blueprint. |

Every Sovereign exports its audit log to a customer-specified SIEM. Default: OpenSearch in the Sovereign itself; customers may push to external Splunk, Datadog SIEM, etc.

### 9.1 The findings of the image scan

Each image that is published for more than one platform is scanned in its build, before it is signed. A finding of the image scan stops the build when both hold:

- its severity is HIGH or CRITICAL;
- a repaired version of the package exists.

The build then names the platform, the package, its version and the version with the repair, and signs nothing. Every other finding is printed only.

The way on is to build the image with the repaired version. Where that cannot be done yet, whoever maintains the image writes an exception into `.github/actions/sign-and-attest/accepted-findings.json`, in a pull request: the image, the package, its version, the repaired version, the day, the last day, the reason and who answers for it. An exception holds for 30 days at most; the day after its last day the finding stops the build again. For longer, a new pull request writes a new entry with a new reason. An entry that is not in its form stops the build.

The step that applies this is `.github/actions/sign-and-attest/action.yaml`; the record of the rule, with what it does not cover, is [ADR-0077](adr/0077-which-finding-of-the-image-scan-stops-a-build.md).

---

## 10. Threat model summary

> State: built. Evidence: docs/generated/security-controls.md, scripts/generators/controls.py

The security controls of a Sovereign are listed, with the state of each, in the generated control matrix [`docs/generated/security-controls.md`](generated/security-controls.md). Its source is [`docs/ledger/controls.yaml`](ledger/controls.yaml), and `scripts/generators/controls.py` writes it; the check `generated-docs` fails a pull request in which it is stale. A control is listed as built only when it is on by default on a new Sovereign and a gate check in the state `required` proves it. Every other control is listed as target.

No node changes its own packages, and no release patches a standing node: the Plan `node-packages` of `bp-system-upgrade-controller` installs the security updates, one drained node at a time, each time the sovereign-admin gives it a new version ([ADR-0046](adr/0046-a-node-never-changes-its-own-packages.md)).

### 10.1 What an attacker obtains

What each kind of attacker obtains from a Sovereign today, and what the target design leaves them. The column "today" is measured on the repository; the column "in the target" is not built.

<!-- sec-threat-model:begin -->
| Actor | Obtains today | Obtains in the target |
|---|---|---|
| Reads etcd, an etcd snapshot or a backup | Ciphertext, because every k3s server is started with secrets encryption (`secretbox`). With the k3s server token as well, which unwraps the etcd key: every Kubernetes Secret, including `openbao-unseal-keys`, and with it a root token and every OpenBao value. From a cluster installed before the encryption flags: every Secret in the clear. | Ciphertext. With the k3s server token as well: the Secret objects that the platform lists as exceptions, and no Application credential. No path into OpenBao. |
| Reads the Secret objects of one namespace | The secrets of that namespace. In a namespace of an Organization with a database backup: the login of that one bucket, in `<release>-backup-store`. The members of tier `admin` and `owner`, and every Pod that mounts the Secret by name can read it there. The login ends with its order. Who reads it until then is accepted and open in [ADR-0053](adr/0053-the-backup-key-of-a-products-database-reaches-the-database-operator-alone.md). In `openbao`: the unseal key, so root on OpenBao. In `flux-system`: the pull secret and the object-storage credential that cloud-init writes there, the seed Secret `bootstrap-seed` that it writes with the Harbor robot token, the domain-manager credential and the DNS-01 key, and the Secrets that Flux renders from that seed. In every namespace: the pull secret `ghcr-pull`, which the reflector copies into every namespace. In `catalyst-system`: the Harbor robot token as well, the one namespace the reflector copies it into. | The listed exceptions of that namespace. No Application credential and no OpenBao key material exists as a Secret. |
| Creates an ExternalSecret in one namespace | In a namespace of an Organization: the keys under that namespace's own prefix `openova/apps/<namespace>/`, through its own SecretStore `openbao`; the keys of its databases' backups at `<namespace>/backup/*` of `mounted/`, through its SecretStore `openbao-backup`; and with several regions its own prefix `openova/apps/<namespace>/` of a peer region, through its store `vault-<peer>`, where the policy of the peer's store sets the same limit from the namespace that the login token names (§5.5) and the admission rule refuses the reference earlier (it also reads `dataTo` and refuses a key with a `.` or `..` segment). The ClusterSecretStore `vault-region1` does not serve such a namespace, and the admission rule `external-secret-remote-key-scope` refuses every other key there. In a platform namespace, through `vault-region1`: the keys under its own prefix and under the prefixes that the value `legacyKeyMap` of bp-external-secrets-stores lists for it, because the same rule refuses every other key. The OpenBao policy of the store refuses the hand-over archive at `secret/catalyst/tofu-phase0-archive`. | The keys under that namespace's own prefix. |
| Compromises one pod | The pod's own secrets. The cloud-init user data of its node, with every bootstrap secret, from the metadata address. Any Service of the cluster, because the cluster-wide default-deny policy is installed switched off. | The pod's own mounted credentials, the dynamic ones expiring. Network policy closes the metadata address and the other namespaces. |
| Compromises one worker node | The Secrets of the pods on it, the k3s agent token and the user data of the node. | The credentials of the pods on it and the agent token. No server token, no seal key, no etcd key. |
| Compromises one control-plane node | Everything. | With seal kind `static-node-file`: everything in that region, because the seal key, the etcd key and the server token rest on its disks. With seal kind `cloud-key-service`: the same while the node's key-service credential is valid; revoking it locks the store. This residual risk is stated, not removed. |
| Copies the system disk of a control-plane node | Everything. | etcd and the keys to decrypt it, so the listed exceptions; not the seal key when the provider pack has a seal volume, so no OpenBao value. |
| Reads Git | The database password of each Organization, which the provisioning service writes into the Organization's repository. Every Keycloak client secret, by computing it from the release name and the namespace. | No secret value. |
| Reaches the public routes | The OpenBao API, apart from 15 system path prefixes such as root generation, unseal, seal, init and rekey, which the route answers with a redirect to the user interface. The Keycloak clients whose secrets can be computed. The Kubernetes API on port 6443, open to every address. | Sign-in pages only. The OpenBao system paths are not routed, and the control ports are closed. |
| Reads the infrastructure state or the user data of a node | Every bootstrap secret and the cloud key. | The bootstrap secrets of that Sovereign only. The state is encrypted, and pods cannot reach the user data. |
<!-- sec-threat-model:end -->

### 10.2 Who reads the Secrets of an Organization

> State: built. Evidence: tools/guards/cmd/kit-policies/secretlist.go

Every account and role that may get, list or watch a Secret in an Organization's namespace through the Kubernetes API. The guard `kit-policies` compares the list with the rendered charts, with the Roles under `clusters/_template` and with the objects that the organization controller writes for each Organization. A right without its line fails the check, and so does a line that names other Secrets or verbs than the right, or a line that no right stands behind.

Three readers have a right for one Organization alone. The service that installs applications, `provisioning`, reads the kubeconfig of the Organization by name; the organization controller writes that Role with the Organization, and it goes with it. In the same way the organization controller gives itself the Secrets of that Organization that it reads: the metadata of its pull secret and of its kubeconfig in `flux-system`, and the certificate of its console. Its other Secrets have fixed names and stand in its chart, so it reads no Secret without naming it, but for the one namespace of client secrets that an installation may name for it. In the namespace of the certificates it may delete a Secret without a name in the Role, because the certificate is removed after the Organization's Roles are; a delete shows no content. The controller of the agent workspace, `kagent-controller`, reads no Secret: a sidecar of its Pod answers its requests for Secrets with an empty list.

How to read a line: `<slug>` is the Organization and `<application>` the name an Application is installed under. A chart that the shared kit does not install is shown in the namespace `<slug>`, also when a provider pack installs it for the whole Sovereign. "All" with an account outside `<slug>` means the Secrets of every namespace. `role` is a role without a binding in the charts: people get it, or a controller binds it in one namespace. An account that may create a Pod in the namespace can also mount a Secret by its name; the list does not show that, nor the rights that only a value of an Application switches on.

Three accounts are not in the list because the first boot of a control-plane node makes them and no chart does. They hold `cluster-admin`: `kube-system/parent-bootstrap`, `kube-system/handover-peer` and the account of `core/cmd/sovereign-ops/internal/firstboot/account.yaml`.

<!-- secret-readers:begin -->
| Reader | Secrets | Verbs | What for |
|---|---|---|---|
| `<slug>/<application>-secrets-birth` | `stalwart-admin` | get | The Job that makes the first password of a mail server |
| `<slug>/<application>-secrets-birth` | `wordpress-db-app` | get | The Job that makes the first password of a website's database |
| `<slug>/<application>-signingkey-job` | `<application>-signingkey` | get | The Job that makes the signing key of a chat server |
| `<slug>/hcloud-cloud-controller-manager` | all | get list watch | The cloud's controller, as cluster-admin; installed by a provider pack |
| `<slug>/knative-operator` | all | get list watch | The Knative operator, in every namespace |
| `<slug>/kserve-controller-manager` | all | get | The KServe controller: the logins of the stores that a model names, in every namespace |
| `<slug>/operator-webhook` | all | get list watch | The webhook of the Knative operator: its certificate, in its own namespace |
| `<slug>/stunner-gateway-operator-controller-manager` | all | get list watch | The STUNner operator: the logins that its Gateways name, in every namespace |
| `<slug>/vc-<application>` | all | get list watch | The virtual cluster of the Organization: the Secrets that it copies for its Pods |
| `catalyst-system/catalyst-api-cutover-driver` | all | get list watch | The control-plane API: the console's view of the resources, and the logins it reads in namespaces that are made at run time |
| `catalyst-system/catalyst-api-cutover-driver` | `catalyst-handover-jwt-public` | get | The same account: the public key of the hand-over |
| `catalyst-system/catalyst-api-cutover-driver` | `cutover-secondary-kubeconfigs` | get | The same account: the logins of the other regions |
| `catalyst-system/catalyst-organization-controller` | `ghcr-pull` | get | The organization controller: whether the pull secret is the platform's copy; it reads the metadata |
| `catalyst/bp-self-sovereign-cutover-runner` | all | get list watch | The cutover: finds the registry logins that it moves to the Sovereign's own registry |
| `catalyst/sovereign-ops` | all | list | The release from the parent: looks for copies of the parent's key |
| `cert-manager/cert-manager` | all | get list watch | Certificates and their keys, in the namespace of each Certificate |
| `cert-manager/cert-manager-cainjector` | all | get list watch | The authorities that it writes into webhooks |
| `cert-manager/cert-manager-powerdns-webhook-bp-cert-manager-powerdns-webhook` | all | get | The key of the DNS server that an Issuer names |
| `cnpg-system/cnpg-cloudnative-pg` | all | get list watch | The logins, certificates and backup stores of each database |
| `crossplane-system/crossplane` | all | get list watch | The logins of its providers and the connection Secrets of its resources |
| `external-secrets-system/external-secrets` | all | get list watch | The Secrets that it writes from the secret store |
| `external-secrets-system/external-secrets-cert-controller` | all | get list watch | The certificate of its webhook |
| `flux-system/bp-flux-stuck-hr-recovery` | all | get list | Helm's release records beside each HelmRelease |
| `flux-system/helm-controller` | all | get list watch | Applies every release, as cluster-admin |
| `flux-system/image-automation-controller` | all | get list watch | The login that its source names |
| `flux-system/image-reflector-controller` | all | get list watch | The login that its source names |
| `flux-system/kustomize-controller` | all | get list watch | Applies every manifest, as cluster-admin |
| `flux-system/notification-controller` | all | get list watch | The login or token that a provider or receiver names |
| `flux-system/source-controller` | all | get list watch | The login that a source names |
| `flux-system/source-watcher-controller` | all | get list watch | The login that a source names |
| `grafana/grafana` | all | get list watch | The sidecar that collects dashboards and data sources by label |
| `group crossplane:masters` | all | get list watch | The group of the upstream chart; no account of the charts is in it |
| `kube-system/cilium-operator` | all | get list watch | The certificates that a Gateway names |
| `kyverno/kyverno-cleanup-controller` | all | list | The seed Secrets that one cleanup policy removes |
| `model-gateway/agentgateway` | all | get list watch | The certificates and logins that its Gateways and backends name |
| `nats-system/jetstream-controller` | all | get list watch | The logins that its Accounts name |
| `org-services/provisioning` | `tenant-<slug>-kubeconfig` | get | The service that installs applications: the login of the Organization's own cluster |
| `reflector/reflector` | all | get list watch | The annotated Secrets that it copies |
| `reloader/reloader-reloader` | all | get list watch | The changes of the Secrets that a workload names |
| `role bp-kyverno-policies-cleanup-replication-ca-seed` | all | list | Part of the role of Kyverno's cleanup controller |
| `role crossplane:aggregate-to-admin` | all | get list watch | Part of the built-in role `admin` |
| `role crossplane:aggregate-to-edit` | all | get list watch | Part of the built-in role `edit` |
| `role crossplane:system:aggregate-to-crossplane` | all | get list watch | Part of the role of `crossplane` |
| `role crossplane-edit` | all | get list watch | An editor's role of the upstream chart; nothing in the tree binds it |
| `role k8s-credential-provider-secret-reader` | all | get | The organization controller binds it to `ate-system/k8s-credential-provider` in the namespace of each Organization with an agent workspace: the logins that its agents use |
| `role openova:application-admin` | all | get list watch | An admin of an Application, in its namespace |
| `role openova:tier-admin` | all | get list watch | A member of tier `admin`, in the Organization's namespace |
| `role openova:tier-owner` | all | get list watch | A member of tier `owner`, in the Organization's namespace |
| `trivy-system/trivy-trivy-operator` | all | get | The registry logins of the images that it scans |
| `velero/velero` | all | get list watch | Backs up and restores every object, as cluster-admin |
<!-- secret-readers:end -->

---

## 11. Rotation cadence and sovereign-admin procedures

> Source: previously `docs/SECRET-ROTATION.md` (merged here on 2026-05-20).

§7 above states the **policy** (cadence + class). This section is the **sovereign-admin runbook** for executing each rotation and rolling back if it breaks something live.

The canonical credential set Catalyst handles outside the dynamically-minted classes in §4:

| Credential | Where it lives | Rotation cadence | Rollback window |
|---|---|---|---|
| GHCR pull token (`catalyst-ghcr-pull-token`) | K8s Secret in `catalyst` ns, key `token` | **Yearly** | 24 h via 1Password version history |
| Huawei Cloud AK/SK (per Sovereign — kom4dc substrate, current) | Wizard input → catalyst-api memory, and sealed in the parent's OpenBao until the installation has ended (§11.2) | Per Sovereign apply | n/a — single-use |
| Hetzner Cloud API token (per Sovereign — **legacy** substrate) | Wizard input → catalyst-api memory, and sealed in the parent's OpenBao until the installation has ended (§11.2) | Per Sovereign apply | n/a — single-use |
| Dynadot API key + secret (`dynadot-api-credentials`) | K8s Secret in `openova-system` ns, keys `api-key` + `api-secret` | **Yearly** (or on personnel change) | 24 h via 1Password version history |
| Sovereign Admin SSO client secret (Keycloak `catalyst-admin` realm) | Per-Sovereign K8s Secret in `keycloak` ns | **Yearly** | 1 h — Keycloak supports two active client secrets during rollover |
| SOPS / SealedSecrets cluster key (per Sovereign) | K8s Secret in `kube-system` ns | **Per Sovereign**, never rotated post-bootstrap | n/a — re-key requires migrating every existing SealedSecret |

The hard rule from [`PRINCIPLES.md`](PRINCIPLES.md) §4 (Never hardcode) applies in full: **passwords, tokens, API keys, client secrets, kubeconfig contents, TLS private keys, and `.env` values are all credentials and treated identically.** No credential is committed to git, ever. The catalyst-api Pod's runtime env is the single source of truth for every secret it consumes; persisted deployment records redact every one of them via `internal/store.Redact`.

### 11.1 GHCR pull token (`catalyst-ghcr-pull-token`)

**What it is.** A long-lived GitHub Personal Access Token (PAT) or fine-grained token with the `packages:read` scope on the `openova-io` organisation. The token authenticates the GHCR pulls Flux performs on every freshly-provisioned Sovereign — every `HelmRepository` CR in `clusters/<sovereign-fqdn>/bootstrap-kit/` references the `flux-system/ghcr-pull` Secret, and that Secret's content comes from this token.

**Why this token has its own runbook.** The bootstrap-kit pulls the `bp-*` OCI artifacts from `ghcr.io/openova-io/`, which is a **private** registry path. Without the token, the source-controller logs:

```
failed to get authentication secret 'flux-system/ghcr-pull':
  secrets "ghcr-pull" not found
```

…and Phase 1 stalls at bp-cilium. The cloud-init template writes the Secret BEFORE `kubectl apply -f flux-bootstrap.yaml`, but the token itself is never in the template — OpenTofu interpolates it at apply time from `var.ghcr_pull_token`, sourced from the catalyst-api Pod's env var `CATALYST_GHCR_PULL_TOKEN`.

**Where the token must NEVER be:** git (any branch, any repo), the bootstrap-kit YAMLs, the catalyst-api Pod logs, the cloud provider (Huawei kom4dc / Hetzner) project metadata, Slack/email/issue bodies. The provisioner stamps it onto the Request struct in memory, writes `tofu.auto.tfvars.json` (mode 0600), and that file is wiped when the per-deployment workdir is cleared. The `json:"-"` tag on `Request.GHCRPullToken` keeps it out of the persisted deployment records (see `internal/store.Redact`).

#### Generation

Generate a fine-grained PAT (preferred over classic PATs):

1. https://github.com/settings/personal-access-tokens/new
2. Resource owner: **openova-io**
3. Repository access: **Public Repositories (read-only)** — this is sufficient because GHCR packages inherit the openova-io org's GHCR visibility settings; the token does not need repo-level access.
4. Permissions:
   - **Account → Packages → Read** (the only scope this token uses)
5. Expiration: **365 days** (next rotation date — write it on the 1Password item).
6. Generate. **Copy the token to 1Password immediately** (the page shows it once); never paste it into a terminal or a chat window.

#### Storage

1Password vault: **OpenOva — Production**
Item title: **Catalyst — GHCR pull token (catalyst-ghcr-pull-token)**
Tags: `catalyst`, `ghcr`, `rotation:yearly`

Notes field on the 1Password item must record:
- Generation date.
- Expiration date.
- Username paired with this token at the registry: `openova-bot` (the literal string the cloud-init template uses; GitHub validates the token, not the username, but this string lands in audit-trail JSON).
- Sovereign-admin who generated it.

#### Apply (the one-liner)

Replace `<GHCR_PULL_TOKEN>` with the token retrieved from 1Password — **never** paste a real token into git, an issue, a commit message, or a terminal session that will be transcribed.

```bash
kubectl create secret generic catalyst-ghcr-pull-token \
  --namespace=catalyst \
  --from-literal=token='<GHCR_PULL_TOKEN>' \
  --dry-run=client -o yaml | \
  kubectl apply -f -
```

The `--dry-run=client … | kubectl apply -f -` form is idempotent: a fresh install creates the Secret; a rotation overwrites the existing one in-place. The catalyst-api Deployment must be rolled to pick up the new value:

```bash
kubectl -n catalyst rollout restart deployment/catalyst-api
kubectl -n catalyst rollout status  deployment/catalyst-api
```

(`secretKeyRef`-mounted env vars are NOT auto-refreshed by the Pod — only volume mounts are. The catalyst-api chart mounts the token as `env.valueFrom.secretKeyRef`, so a rollout is required.)

#### Verify

```bash
# The Secret exists with the expected key.
kubectl -n catalyst get secret catalyst-ghcr-pull-token \
  -o jsonpath='{.data.token}' | base64 -d | wc -c
# (Output: a non-zero byte count. NEVER append `; echo` — that prints
# the token to your terminal.)

# The catalyst-api Pod read it cleanly at startup.
kubectl -n catalyst logs deploy/catalyst-api | grep -i 'ghcr' || \
  echo "no ghcr-related warning — provisioner picked up the token"

# A fresh /api/v1/deployments POST validates without the
# 'CATALYST_GHCR_PULL_TOKEN missing' error (expected for managed-pool
# domain mode).
```

#### Rollback

If the new token does not authenticate (typo, wrong scope, expired):

1. Open 1Password's item version history; copy the previous token.
2. Re-run the `kubectl create secret … --dry-run=client | kubectl apply` one-liner with the previous token.
3. `kubectl -n catalyst rollout restart deployment/catalyst-api`.
4. File a follow-up issue to investigate why the new token failed.

The previous token remains valid until the next yearly rotation — GitHub does not invalidate replaced fine-grained tokens automatically. **Revoke the broken token in the GitHub UI** as a hygiene step once rollback succeeds.

### 11.2 Cloud provider provisioning credential (per Sovereign)

**Current substrate — Huawei Cloud AK/SK (kom4dc).** The live substrate is Huawei kom4dc (regions `me-east-215-a` / `me-east-215-b`). Each Sovereign is provisioned with a Huawei Cloud IAM **access key (AK) + secret key (SK)** plus the region-scoped project ID (OpenTofu variables `huawei_access_key`, `huawei_secret_key`, `huawei_project_id` — see `infra/providers/huawei/variables.tf`). They are captured at the wizard's StepCredentials. The deployment record never holds them (the provider-credential fields are `json:"-"`; `internal/store.Redact` overwrites them with `<redacted>`); it holds only the mark `keysSealed`.

**How long the keys of an installation last (SEC-654).** Whoever gives the keys of his clouds for an installation or a wipe gives them once, for every provider.

- *Where.* One entry of the parent's OpenBao per deployment, `mounted/<namespace>/sa/catalyst-api-cutover-driver/install-keys-<deployment id>/e1`. catalyst-api writes and removes it as the producer `catalyst-api`, which cannot read a value, and reads it back as role `workload`, which reads only the subtree of its own service account. No log line, event, error text, ConfigMap or Kubernetes Secret carries a value. The entry of an installation also holds the object storage keys and the pull tokens of the request; the entry of a wipe holds the credentials the wipe was admitted with, which for a sovereign-admin can be the parent's own.
- *Order.* The mark is saved in the record first, then the entry is written, then the installation starts. The mark goes only after OpenBao confirmed that no version is left, so no entry stands without a record that names it. A removal that is not confirmed is tried again every ten minutes, and the record cannot be deleted before.
- *Until when.* An installation that is ready, adopted or released, and a wipe that is complete, removes the entry at once. After a failure it stays 24 hours for a second try (a retry or a wipe), then it is removed.
- *After a restart of catalyst-api.* An installation or a wipe that was running goes on by itself with the kept keys: OpenTofu continues from the state in the work folder, and a cloud that was finished is not built again. While OpenBao does not answer, it is asked again for 30 minutes; after that the installation is `failed` and can be tried again while the entry stands.
- *Where OpenBao does not answer,* a new installation is refused (503 `secret-store-unavailable`) before anything is made. So is a retry after a restart of catalyst-api, which has to read the keys first (503). In the process that still holds the keys in memory a retry goes on, with a warning in the log: after a restart they may have to be given again. A wipe runs with the keys of its request, but the key of its state is in OpenBao: while OpenBao does not answer, OpenTofu's destroy is refused before its first command and the work folder stays as it is. What such a wipe still removes differs per cloud. On AWS it ends the machines and the scaling groups of the node pools with bounds, and everything else stays. On Hetzner, on Huawei and on a local engine it removes what is listed for the deployment there. On a given server it takes the cluster off the server. Each of them says in the result of the wipe that the destroy did not run and why, and the record stays: start the wipe again when OpenBao answers.
- *Settings.* `CATALYST_INSTALL_VAULT_ADDR`, `CATALYST_INSTALL_VAULT_CA_FILE` and `CATALYST_INSTALL_VAULT_NAMESPACE` of the catalyst-api Deployment. A parent whose catalyst-api runs in another namespace than `catalyst-system` names that namespace in the entry `catalyst-api` of the value `producers` of `bp-openbao`, in `namespace` and in the path `<namespace>/sa/catalyst-api-cutover-driver/install-keys-*`; without it every new installation there is refused.
- *What else holds them.* The memory of catalyst-api while it runs, and the environment of each OpenTofu command while that command runs. No file of the work folder holds a key of a cloud ([ADR-0080](adr/0080-the-work-folder-of-an-installation-holds-no-cloud-key.md)): the variables file leaves them out, the saved plan is removed after its run, and OpenTofu encrypts the state. OpenBao's own backup snapshots, which are encrypted, hold a removed entry until the snapshot itself is deleted (30 days by default).
- *The key of the state.* One entry per deployment beside the kept keys, `install-keys-<deployment id>-state/e1`, made at the first run and removed with the deployment's last work folder. catalyst-api opens the state with it for the archive that the Sovereign gets at the hand-over; the key itself never leaves the parent. A run encrypts every state that it finds unencrypted in the folder, the copies included, before its first command. Without this entry an encrypted state cannot be read again, so the backup of OpenBao covers the installations whose folder still stands. An engine from before ADR-0080 cannot read an encrypted state either: there is no way back to an older release once an installation has run with this one.

Rotation: per-Sovereign apply. Each installation accepts a fresh AK/SK.

If a Huawei AK/SK is suspected of leaking: revoke it in the Huawei/National Cloud IAM console (My Credentials → Access Keys) and issue a fresh AK/SK pair. The next wizard run will accept it.

**Legacy substrate — Hetzner Cloud API token.** Hetzner is the retired legacy substrate (`infra/providers/hetzner/`, OpenTofu variable `hcloud_token`); the code still carries the `hetzner` provider path as a NO-REGRESS fallback. Where a Sovereign still runs on Hetzner, the same rules apply — captured at StepProvider, kept as above, `json:"-"`, revoked at `https://console.hetzner.cloud/projects → Security → API tokens`.

### 11.3 Dynadot API key + secret (`dynadot-api-credentials`)

K8s Secret in `openova-system` namespace, keys: `api-key`, `api-secret`, `domain` (legacy single-domain), `domains` (comma-separated list, preferred).

**Yearly rotation** via the Dynadot account UI:

1. https://www.dynadot.com → My Account → API Settings → Regenerate.
2. Copy both halves to the 1Password item **Dynadot — OpenOva pool domains API credentials**.
3. Apply:

```bash
kubectl create secret generic dynadot-api-credentials \
  --namespace=openova-system \
  --from-literal=api-key='<DYNADOT_API_KEY>' \
  --from-literal=api-secret='<DYNADOT_API_SECRET>' \
  --from-literal=domains='omani.works' \
  --dry-run=client -o yaml | \
  kubectl apply -f -

kubectl -n catalyst         rollout restart deployment/catalyst-api
kubectl -n openova-system   rollout restart deployment/pool-domain-manager
```

The `domains` value is the comma-separated allowlist of pool domains this account manages. Adding a third pool domain (e.g. `acme.io`) is a secret update, not a code change — see [`PRINCIPLES.md`](PRINCIPLES.md) §4.

### 11.4 Cross-cutting rules for every rotation

1. **NEVER print a credential to a terminal.** All retrievals pipe to a file (`> /path && chmod 600`) or directly into `kubectl create secret --from-literal`. Session transcripts are durable.
2. **NEVER commit a credential.** Use the `kubectl create secret … | kubectl apply` one-liner; the value never touches a file the working tree tracks.
3. **NEVER skip the rollout restart.** `secretKeyRef` env vars are read at Pod start. A Secret update with no rollout is a silent half-rotation: existing Pods serve the old value, new Pods (post next evict) serve the new one. The catalyst-api is single-replica with strategy `Recreate`, so this is one step.
4. **Log only metadata, never the value.** `kubectl describe secret` shows `data: token: <not shown>` — that is intentional. Reading the value via `-o jsonpath` and piping to a file is the sanctioned confirmation path; piping to `cat`/`echo` is not.

If you accidentally expose a credential — printed to a terminal that will be transcribed, committed it to a branch, posted it to an issue — **rotate immediately** following the per-credential procedure above. Do not try to "quietly fix it" by editing history; assume the leaked value is captured.

### 11.5 Custody of the release signing key

The release signing key is the cosign key pair of the shared signing action `.github/actions/sign-and-attest/action.yaml`. Its private half is the repository secret `RELEASE_COSIGN_KEY`. Its password is the repository secret `RELEASE_COSIGN_PASSWORD`. Its public half is `keys/release-cosign.pub`. On `main` the action signs every platform image and chart with the private half, without a transparency-log upload, and at once verifies that signature against `keys/release-cosign.pub` of the commit its run checked out. A run whose secret and public file are not one pair fails. So the public file and the two secrets change only together, by the rotation of [`RUNBOOKS.md`](RUNBOOKS.md) §2.16.

**The key in use.**

Release key in use: sha256:54268bd2b5de27ab56c1146015bac1eff3276e8cf2d5a9a5aaf5cd3ec678c08c

This is the SHA-256 of `keys/release-cosign.pub`. The steps named `release-key | ...` of the job `pull-request-guards` (`.github/workflows/pull-request-guards.yaml`) run `scripts/check-release-key.py`, which fails a pull request when the two differ. The key in use since 3 December 2026 is a pre-live key. GitHub Actions is disabled for the organization, so the repository's own runner (`scripts/ci-runner`, the machine ci-runner-1) releases, and the private half of the key before it existed only as a repository secret that no machine can read back. This key was made on that runner, not by the procedure below, and it has no recovery copy: its private half and its password exist only as root-only files of the runner. If they are lost or exposed, the key is replaced by a rotation with a pair made by the procedure below. Before any Sovereign that holds third-party data verifies release signatures, the custodian runs this procedure once and the key it makes replaces the pre-live key.

**The custodian.** The release-key custodian is a role: an owner of the GitHub organization `openova-io`. Only the custodian makes a release key pair, keeps its recovery copies and sets the two secrets. No other person, no automated job and no agent sees the private half or its password.

**Making the pair.** The custodian does every step on a computer of his own that only he uses. Never on a shared machine: not on a build host, a CI runner or a server.

1. Download cosign v2.4.1, the release that the signing action pins (`cosign-release: v2.4.1`), from the release page of `github.com/sigstore/cosign`: the binary for his computer and the file `cosign_checksums.txt` of the same release. Compare the SHA-256 of the binary with its line in `cosign_checksums.txt`. If they differ, stop.
2. Work in a folder in memory that only he can read. On Linux: `umask 077; d="$(mktemp -d /dev/shm/release-key.XXXXXX)"; cd "$d"`.
3. Run `cosign generate-key-pair`. He types the password himself when it asks: at least 32 random characters. The password is never put on a command line or into a file. The command writes `cosign.key`, the private half encrypted with the password, and `cosign.pub`, the public half.
4. Run `sha256sum cosign.pub`. Its output is the SHA-256 of the new public half.
5. Write the two recovery copies and run the restore drill on each (both below).
6. Remove the folder: `shred -u cosign.key; cd /; rm -r "$d"`.
7. Hand over only `cosign.pub` and its SHA-256. The public half is not secret. The private half and the password never leave the custodian.

The custodian sets the two secrets later, at step 3 of the rotation, from one recovery copy.

**The recovery copies.** There are two copies, kept in two places that are not in the same building. Each place is locked, and only the custodian reaches it. Each copy is one offline medium and one sealed envelope:

- The medium is a USB drive used for nothing else. It holds `cosign.key` (the encrypted private half), `cosign.pub` and a text file with the SHA-256 of `cosign.pub` and the date the pair was made.
- The envelope holds the password, written by hand on paper. It is never stored as a file.

**The restore drill.** The drill proves that a copy restores the key. It runs on both copies right after they are written, then once a year on one copy, the two in turn, and on any copy that is moved or replaced. On his own computer, with the drive mounted read-only, he runs `cosign public-key --key <drive>/cosign.key | cmp - <public half>` and types the password from the envelope. The public half is `cosign.pub` of the folder in memory before the rotation, and `keys/release-cosign.pub` of a checkout of `main` after it. The command prints nothing when the copy restores the key. Nothing is written to a disk: the decrypted key exists only in the memory of that one command.

**Lost or exposed.** A copy that fails the drill, a lost drive or envelope, or any sign that the private half or the password was seen by someone else: the custodian makes a new pair by the steps above, and the key is rotated by [`RUNBOOKS.md`](RUNBOOKS.md) §2.16. A rotation needs no part of the old key. A public key that was replaced is never trusted again: `scripts/check-release-key.py` refuses a pull request that brings back a public key that `keys/release-cosign.pub` held before.

---

*See [`ARCHITECTURE.md`](ARCHITECTURE.md) for the broader platform context.*
