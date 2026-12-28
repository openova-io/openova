# bp-kagent — design notes

Why the chart is shaped as it is. The measurements are those of spikes AIP-030 ([`docs/ledger/plan/spikes/AIP-030.md`](../../docs/ledger/plan/spikes/AIP-030.md)) and AIP-031 ([`docs/ledger/plan/spikes/AIP-031.md`](../../docs/ledger/plan/spikes/AIP-031.md)); the model contract is [`docs/contracts/model-contract.md`](../../docs/contracts/model-contract.md).

## One chart, two modes

The Substrate is per cluster and only kagent is per Organization (spike AIP-030, finding 5). So one chart has two modes, as `bp-model-gateway` has: `cluster: true` holds the upstream definitions once, in `ate-system`; `cluster: false` holds none of them and renders the Organization's runtime in its namespace. The upstream CRDs are vendored files rendered only with `cluster: true`, and the other upstream charts are dependencies whose conditions read `cluster`, so an Organization release cannot pull them in.

## Three cluster releases

- The CRDs are templates (`templates/crds.yaml` renders the upstream files vendored in `chart/files/crds/`, each with `helm.sh/resource-policy: keep`), and Helm builds every object of a release against the API server before it creates any, so a release that renders the CRDs cannot also render the Substrate's cluster-wide `ate.dev` object `gvisor-default`, the gVisor configuration of its workers. The first install splits them (`substrate-crds`, then `substrate`), as `bp-model-gateway` splits its CRDs from its objects.
- The node agent's chart (`substrate-atelet`) and the Substrate's chart define the same named templates with different bodies, and one release keeps one body of each, so the node agent is a release of its own.
- The Substrate's chart names its objects after the release and its templates expect the plain names of a release named `substrate`; the node agent names them by its value `substrateReleaseName`. So each release has the name the upstream installer gives it, and the render refuses another.

`clusterCRDs` is read by `templates/crds.yaml` and `clusterSubstrate` by its condition, where Helm takes the first key that has a value; each defaults to `cluster`. `clusterAtelet` has a default in `values.yaml`, because Helm enables a dependency whose condition has no value.

## The controller from the chart's own templates

The upstream kagent chart refuses to render without a Secret holding the database URL (`database.postgres.readWriteConnectionStringSecretRef.name is required`, spike AIP-030 T9). A post-render patch of its Deployment would still render that reference and leave the Secret to be made; instead the Organization release renders the upstream controller's ConfigMap, Deployment, Service, ServiceAccounts and three Roles from its own templates, with these changes:

- with `database.create` the release also makes the database, so that an Organization needs no PostgreSQL of its own before it can have an agent runtime;
- the database URLs are files of a ConfigMap with no password, and the credential is one Pod Certificate per database user, which the database checks against the user name (spike AIP-030, T9: with both URLs in a ConfigMap and both Secrets deleted, the controller logged in and served a completed turn);
- `watchNamespaces` is the Organization's namespace, which leaves no kagent ClusterRole (spike AIP-030: turns still completed);
- the management Role writes ConfigMaps but not Secrets (upstream stores a ModelConfig's API key in a Secret; these ModelConfigs carry none);
- the built-in tools of the kagent harness are off.

The objects keep upstream's names and the controller's Pods keep upstream's labels, so a tool written for upstream kagent finds them.

## The caller's token, end to end

The runtime-issued agent token (`actorJwt`) is not used: one issuer per cluster and no agent-name claim (spike AIP-030, finding 6). The caller's token, minted by catalyst-api, is passed through to the model gateway (each ModelConfig) and to the tool server (the RemoteMCPServer); spike AIP-030 T4 measured the caller's bearer on the model request. Nothing in the chart holds a key.

## Grants and the router rule

Spike AIP-031 measured that the control plane separates Organizations by configuration (one bootstrap owner, the platform principal; `editor` on its own atespace for each controller) and that the data plane does not without a router rule. The bootstrap owner is a value of this chart's cluster release. The atespace, its grant and the router rule change whenever an Organization is added or removed, and the Substrate chart has no value for the rule, so they belong to the install of the runtime, not to this chart.

## The fence

The controller's ingress is the callers rule of spike AIP-030 T10 (the callers and the Organization's own workers; `ate-system` only with `auth.mode: insecure`, the mode the spike measured). The router admits every namespace at the network layer and every controller must reach it, so the network rule cannot separate Organizations there (spike AIP-031); the separation is the router rule. The model gateway and the tool server are in the primary region behind global Services, and Cilium judges the Pod after the Service is translated, so their egress rules select the Pods by label with the cluster label present; a rule naming no cluster would match the local cluster only.

## The workers' namespace

An Organization's namespace enforces the Pod Security level `baseline` (ADR-0029). The Substrate's worker, a gVisor host, asks for added capabilities, unconfined profiles and host paths, so that namespace refuses its Pods (spike AIP-030). The level is not lowered: with `workerPool.namespace` set, the WorkerPool, its ServiceAccount and its fence are rendered in that namespace, which holds nothing else and in which no User has a role, and the release's own namespace keeps the pool's name with 0 replicas, because an Agent names its pool in its own namespace. The Agent's placement selects workers by label, not by namespace (spike AIP-030, T2).

The Substrate controller reads every namespace and writes in none by itself. The Organization controller renders the workers' namespace and, in the same file, the RoleBinding `ate-controller-agent-space` to the ClusterRole `ate-controller-agent-space-writer`; without it no worker Deployment is made there. Flux applies and prunes the two together. The binding limits the access rules to that namespace and no more: the namespace is Pod Security `privileged`, so whoever takes over the Substrate controller could start a Pod there that reaches the node. The admission policy `agent-workers-only` of the policy chart (`platform/kyverno-policies/chart`), judged by the API server itself, admits there only what is shaped like a worker of the release; it narrows what can be started and does not make a worker harmless. The condition `AgentRuntimeReady` of the Organization is True only when the WorkerPool in that namespace reports all its replicas ready; the pool of the same name with 0 replicas does not count.

## The probe

`conformance-probe` uses the stub alias `conformance-echo`, which calls the agent's first tool and answers `echo:` followed by the tool's result, so one turn proves caller to controller to worker to model gateway to tool server and back with no model behind it.
