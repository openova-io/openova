# bp-kagent

The agent runtime of the agent plane: kagent 1.0.1 (an agent controller and its A2A gateway) on the Agent Substrate 1.0.0 (the gVisor-isolated workers the agents run in).

**Role in Catalyst.** Platform service of the control plane: installed once per cluster by the bootstrap kit and once per Organization by the Organization's install, never from the catalogue. An agent of an Organization reaches the models only through the model gateway ([`docs/contracts/model-contract.md`](../../docs/contracts/model-contract.md)) and the platform only through the platform's tool server, `bp-openova-mcp`, each time with the token of the caller that started the turn. The model plane and the agent plane are recorded in [`docs/adr/0030-model-plane.md`](../../docs/adr/0030-model-plane.md); their place in the platform is in [`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md). Design notes: [`DESIGN.md`](DESIGN.md).

## What it does

For one Organization (the release namespace):

1. Runs the kagent controller, which watches that namespace only (`kubernetes.watchNamespaces`) and holds no ClusterRole. It serves A2A inside the cluster at `http://kagent-controller.<organization>.svc.cluster.local:8083/agents/<organization>/<agent>` (JSON-RPC `SendMessage`, `GetTask`, `CancelTask`) to the callers the fence admits.
2. Keeps the controller's sessions in the Organization's PostgreSQL, database `kagent`, as the users `kagent_owner_user` and `kagent_readwrite_user`. The URLs are in the ConfigMap `kagent-database` and carry no password: the credential of each user is a Pod Certificate (signer `postgres.podcert.ate.dev/identity`), and the server is checked against the service-DNS trust bundle. The controller reaches the Substrate with its own Pod Certificate (signer `podidentity.podcert.ate.dev/identity`).
3. Runs the agents on the Harness `kagent-default`, in the gVisor WorkerPool `kagent-default` of that namespace. The kagent harness's built-in tools (bash, file search, ask the user) are off: an agent acts only through the tools of the tool server.
4. Gives every model alias one ModelConfig of the same name, on the model gateway's OpenAI-compatible API, with the caller's token passed through (`tokenPassthrough`): the gateway decides by that token whether the Organization may use the alias.
5. Names the platform's tool server as the RemoteMCPServer `openova-mcp`, with the caller's token passed through, so a tool acts with the caller's rights. Tool discovery is off (it has no caller token): an agent names the tools it uses.
6. Holds the agent `conformance-probe`: the alias `conformance-echo` of the model gateway and one tool, `list_applications`. Gate check AIP-G08 (`tests/acceptance/sovereign/internal/suite/check_aip_g08.go`) sends it one turn with a caller's token, which must answer the Organization's applications, and the same turn without one, which must be refused.
7. Fences the controller and the workers with two CiliumNetworkPolicies (below).

Once per cluster, in `ate-system`: the kagent and Substrate CRDs (kept when the release is uninstalled), the shared Substrate (API, controller, identity provider, router, egress gateway, credential provider, object store) with its Pod Certificate signers, and the Substrate's node agent, with the values of spike AIP-031 ([`docs/ledger/plan/spikes/AIP-031.md`](../../docs/ledger/plan/spikes/AIP-031.md)): one bootstrap owner, the platform's own principal `spiffe://cluster.local/ns/catalyst-system/sa/substrate-admin`, and no entry of any Organization.

## Two modes, four releases

| Release | Namespace | Values | Renders |
|---|---|---|---|
| `substrate-crds` | `ate-system` | `cluster: true`, `clusterSubstrate: false` | the kagent and Substrate CRDs |
| `substrate-atelet` | `ate-system` | `cluster: true`, `clusterCRDs: false`, `clusterSubstrate: false`, `clusterAtelet: true` | the Substrate's node agent |
| `substrate` | `ate-system` | `cluster: true`, `clusterCRDs: false` | the Substrate and its Pod Certificate signers |
| any | the Organization's namespace | `cluster: false` (the default) | the Organization's agent runtime, items 1 to 7 above |

`chart/templates/crds.yaml` renders the 11 files of upstream `kagent-crds` 1.0.1 and `substrate-crds` 1.0.0, vendored unmodified in `chart/files/crds/`, each with `helm.sh/resource-policy: keep`; being templates, they cannot share a release with the Substrate's objects, and the node agent's chart defines named templates of the Substrate's chart with other bodies, so the cluster part is three releases, named as the upstream installer names them; the render refuses another name, another namespace, or a mix of parts. With `cluster: true` and no other value the CRDs and the Substrate render together (a render, or an upgrade of a cluster that has the CRDs).

**Installed by the kit.** This chart installs nothing by itself. The kit slot of the cluster part, the Organization's install, the atespace of each Organization with its `editor` grant for that Organization's controller, and the router rule that pairs each controller with its atespace come with the install of the runtime (AIP-204). The Blueprint file `blueprint.yaml` is `unlisted`: the catalogue shows the chart, never as an install.

## Configuration (values)

| Value | Meaning |
|---|---|
| `cluster` | `true` for a cluster release in `ate-system`, `false` (default) for an Organization release in its namespace |
| `clusterCRDs`, `clusterSubstrate`, `clusterAtelet` | the part of a cluster release (table above); booleans, each refused while `cluster` is `false` |
| `controller.image`, `harnessImages.{kagent,claude,codex}`, `workerPool.image` | every image as `{repository, digest}` |
| `database.service`, `database.namespace`, `database.port`, `database.name` | the read-write Service of the Organization's PostgreSQL (`<server name>-rw`; a server ordered through the platform carries the name of its Application; default `postgres-rw`), its namespace (empty: the Organization's), port and database name |
| `modelGateway.url` | the model gateway's base URL, `http://model-gateway.model-gateway.svc.cluster.local:8080/v1` |
| `aliases[]` | the model aliases an agent may name, 1 to 16; one ModelConfig each |
| `toolServer.url`, `toolServer.podLabels` | the tool server's URL and the labels of its Pods, which the controller's egress admits |
| `callers[]` | `{namespace, podLabels}` of each other Pod kind allowed to call the controller on 8083; none by default: whoever needs the port lists itself |
| `auth.mode` | the mode of the controller's API: `trusted-proxy` (default) or `insecure`, which also admits `ate-system` on 8083 |
| `auth.trustedProxy` | `{namespace, podLabels}` of the verifier, the one user-facing caller admitted on 8083 in `trusted-proxy` mode; none by default, and then no user-facing caller is admitted (fail closed) |
| `workerPool.replicas` | the workers of the pool, 1 to 10 |
| `conformanceProbe.alias` | the probe's alias, one of `aliases` |
| `networkPolicy.enabled` | the two CiliumNetworkPolicies, `true` by default |
| `substrate.*`, `substrate-atelet.*`, `substrate-podcert.*` | the upstream charts' values for the cluster release, those of spike AIP-031 |

The render fails, naming the value, for a value of the wrong kind or out of its range, an image without a digest or with a tag, a URL that is not a cluster Service address, an alias listed twice or not matching its pattern, a probe alias that is not an alias, a caller with another field, a verifier named without a namespace or a label, with another field or with `auth.mode: insecure`, an Organization release in `ate-system`, and every wrong combination or name of the cluster releases (`chart/tests/render.sh`).

## Operational notes

- **Placement.** The cluster part on the host cluster of each region that runs agents, in `ate-system`; the Organization release in the Organization's host namespace. The model gateway and the tool server run in the primary region behind global Services, so the controller's egress rules for them admit Pods of any cluster of the mesh.
- **Fence.** The controller admits port 8083 from the workers of its own namespace (by the namespace label beside the worker-pool key, so a worker of another Organization's namespace is never admitted), from each entry of `callers` (none by default), in `trusted-proxy` mode from the verifier `auth.trustedProxy` (none by default: no user-facing caller, fail closed), and from `ate-system` with `auth.mode: insecure`; it dials DNS, the Kubernetes API, the Substrate in `ate-system`, the database's namespace on the database port, and the Pods of the model gateway and the tool server on their ports. The workers admit port 8443 from the Substrate's router only and dial DNS, the Substrate's egress gateway and the controller. The kubelet's probes come from the node and are not judged by these rules.
- **Images.** Every image comes through the Harbor proxy. The images of the Organization release are pinned by digest; the Substrate's own components carry the upstream tag of its chart (`v1.0.0`, one tag for all, which the upstream chart has no per-component digest for); agentgateway, rustfs and aws-cli carry a tag and a digest. `build-bp-kagent.yaml` checks, on each pull request and each merge that changes `platform/kagent`, that every upstream chart version and every image of the four releases still resolves upstream; it publishes nothing. The merge of a change of `platform/kagent/chart` releases the chart through `blueprint-release.yaml`.
- **CRDs.** `chart/scripts/regenerate.sh` pulls upstream `kagent-crds` and `substrate-crds` at the versions it pins (`KAGENT_CRDS_VERSION`, `SUBSTRATE_CRDS_VERSION`), writes each definition into `chart/files/crds/` with the annotation `helm.sh/resource-policy: keep` and rewrites `chart/files/crds/SHA256SUMS`; `chart/tests/render.sh` checks the files against it offline (`sha256sum -c`), so a definition edited by hand, or one that lost the annotation, fails the tests. A version bump is a run of the script.
- **The signer's CA pools.** The Job `podcert-ca-pools-<hash>` of the release `substrate` makes the pools `service-dns`, `pod-identity` and `postgres` and creates them as one entry of OpenBao, `mounted/ate-system/sa/substrate-podcertificate-controller/ca-pools`, which the signer mounts through the CSI driver. It waits until OpenBao answers, creates only, and leaves an entry that is there as it is, so it can run again at any time.
- **Backups.** The sessions are rows of the database `kagent` in the Organization's PostgreSQL and are backed up with it; snapshots of the workers go to the Substrate's object store.
- **No Secret.** The Organization release renders no Secret, ExternalSecret, `secretKeyRef` or `apiKeySecret`, mounts none and names no image pull Secret; its management Role cannot write Secrets (the reconciliation Role keeps upstream's read, which the controller's informers need). The cluster release renders no Secret either; it names three, which the install of the runtime creates: the node agent reads the object store's access key from `kagent-rustfs-credentials`, and the Substrate's API reads its database URLs from `substrate-postgres-readwrite` and `substrate-postgres-owner` (the upstream chart has no other way to give them).

## Limits

- Scoped grants do not reach the Substrate's router: any identity on its allow-list can resume any actor (spike AIP-031, S4). The separation of Organizations on the data plane is the router rule, which the Substrate chart has no value for; it is added after rendering by the install of the runtime. Until that install carries both the rule and the per-Organization grants, the agent runtime serves the Sovereign's own Organization only.
- A controller starts only after the platform principal has created its Organization's atespace and grant; it then recovers by itself within seconds (spike AIP-031, S3).
- The first `SendMessage` right after an Agent becomes Ready can be answered with A2A error -32004 (`KAGENT_SEND_NOT_ACCEPTED`, `retryAfterMs`); a caller retries after the time it names.
- The controller's API runs in `server.auth.mode: trusted-proxy` by default (upstream's default is `insecure`); `insecure`, the mode spike AIP-030 measured, is an explicit value, and only then does the fence admit `ate-system`. In that mode upstream believes the bearer without checking its signature (`go/internal/httpserver/auth/proxy_authn.go` lines 72-76 at v1.0.1, `ParseUnverified`), so identity is as trustworthy as the callers the fence admits: the verifier named in `auth.trustedProxy`, the entries of `callers` and the workers. What an agent may do is decided by the model gateway and the tool server on the caller's token; gate check AIP-G08 is the first measure of the default.
- Inside one Organization a worker that runs that Organization's agent code can state any user of that Organization to that Organization's own controller; it never crosses Organizations (one controller per Organization, a namespaced fence); separating users inside an Organization needs a verifier in front of the workers' calls and is ruled with the next story of the area (AIP-204).
- The workers' calls to 8083 (upstream v1.0.1, the Go ADK of the harness image `golang-adk`): the task store and the memory service over the controller's gRPC API (`go/adk/pkg/controllerclient/client.go` lines 117-122), each call carrying the bearer, the agent's name and a user id in its metadata (lines 129-153); the task store creates, updates, reads and lists tasks with no user id (`go/adk/pkg/taskstore/store.go` lines 103, 141, 160, 185 through line 67); its HTTP calls carry `Authorization`, `X-Agent-Name` and `X-User-Id` (`go/adk/pkg/auth/token.go` lines 75-83).
- The Substrate's CAs are not renewed: those of the certificate signer live ten years (`sovereign-ops ca-pools`), the others one year, as upstream makes them (spike AIP-030).
- The upstream Substrate chart writes the object store's key into the env of rustfs and its bucket Job from the values `substrate.rustfs.accessKey` and `substrate.rustfs.secretKey`, whose upstream default is a well-known one; this chart sets neither. The install of the runtime gives both from the same key as `kagent-rustfs-credentials`, through values taken from a Secret.
