# self-sovereign-cutover chart: design notes of the templates

Everything the chart packages is stored in every Helm release Secret, whose data
Kubernetes caps at 1048576 bytes (scripts/check-helm-release-payload-size.py,
#6004), and the lines of `templates/` may only shrink
(scripts/check-lifecycle-ratchets.sh). A long header comment of a template is paid
for in both. The notes below were those header comments, moved here word for word;
each template keeps one comment line that names its section. `.helmignore` keeps
this file out of the package, as it does README.md and tests/.

## templates/05-upstream-flip-job.yaml

Two choices of the step (SOV-240) that its header states without the reason:

- source-controller is restarted by the step itself, through a pod-template
  annotation that carries the hash of the chain, and the step waits for the new
  pod Ready before it commits. The reloader (slot 28) is not used: its own chart
  is pulled by source-controller, it acts on a change of a Secret but not on its
  creation (reloadOnCreate is false in reloader 2.2.11 and the platform's values
  leave it so), and the step must know the new pod trusts the chain before any
  source moves. The hash makes a repeat run restart nothing.
- The chain is written also when the registry's certificate is publicly
  trusted. An added anchor changes no chain the system roots already verify,
  and the certificate renewed next may come from a staging issuer.

The way back (SOV-622). The flip records in each region's variables, in the
annotation `catalyst.openova.io/before-upstream-flip`, the values it replaces.
`sovereign-ops upstream-flip --back` commits them again in every region and waits
for every region, as the flip does; a region without the record is refused before
any commit. The engine of catalyst-api runs it with the pod of this step when an
owner asks for it (`POST /api/v1/sovereign/cutover/way-back`), then sets the node
registries of every region to v1, removes the step Jobs and empties the step
records. The order is the reverse of the chain: the sources leave the local
registry before the nodes do. From the start of parent-release there is no way
back: the parent's credentials are gone. The engine marks the begin of the flip
and of the release (`step.<name>.beganAt`), because a restart empties the row of
a running step, and it waits for a live Job of the chain before it changes
anything. A way back that failed does not hold the cutover: the owner asks again,
or starts the cutover, which withdraws the request and runs registry-pivot,
upstream-flip and ownership-pivot again. Once the way back asked a node for its
own registry files, harbor-prewarm runs again too: it alone asks the nodes of the
other regions for the local files and waits for them. Before the flip,
registry-pivot waits for the nodes of every region.

## templates/04-registry-pivot-daemonset.yaml

```text
This step is a DaemonSet, not a Job. The consumer (catalyst-api,
issue #792) handles this via mode=daemonset-wait: when the cutover
hits this step, it waits for the DaemonSet's
`status.numberReady == status.desiredNumberScheduled` AND the per-node
`node.<NODE>.registriesYaml` acks (#3671) on the status ConfigMap of every region
(v2 or local-only after registry-pivot, local-only after upstream-flip, v1 on
the way back), then treats that as step success. A node acks only what it
checked: every operation returned success and its file is the one the ack
names (SOV-250); a failed one writes no ack and is applied again each sweep,
in both directions. catalyst-api judges the nodes that exist: one that never
answered is named, and the ack of a node that is gone counts for nothing. A step
that an earlier run recorded as done is asked for its acks again, and before the
cutover is written as complete every node of every region must be at local-only,
without the tolerance (cutoverAckTolerance) the steps have (SOV-685). The DaemonSet is shipped
HERE by the chart so it is already running by the time catalyst-api
stamps the wait.

WHAT IT DOES on registriesYamlActive=v2 (pivot.sh below), on its node: (1) containerd certs.d
entries that send each upstream host of the offline-mirror map to the nodes' shared mirror first
(SOV-137), then to the local registry (#4975), never to the origin, with registry.<fqdn> pinned in the
node's /etc/hosts to its region's gateway (#5007). For a name of `registryPivot.hostedRewrites`
the entry of the local registry with those rules, which `sovereign-ops node-registries` renders in the
init container, comes before the entry of the proxy project (SOV-677): the hosted project is asked
for a first-party image, and a refused login still finds what the proxy project serves. containerd re-reads certs.d per pull: no node
restarts. It acks v2 only once the registry answers. v1 is the reverse. It touches only the certs.d
files it wrote itself (SOV-132): the files k3s writes from registries.yaml are the node's whole
registry configuration.

LOCAL ONLY (SOV-250). Once the region's variables say SOVEREIGN_CONSUME=local (step upstream-flip),
the node's registries.yaml is replaced by the file `sovereign-ops node-registries` renders from those
variables in the init container: every name lists the local registry as its one endpoint, the
origin is in none, and a name outside the list falls to the `*` entry, the local registry. The
node acks `local-only`; catalyst-api waits for that ack from every node of every region after
upstream-flip. The node's own file is kept as registries.yaml.pre-pivot and put back on v2 with
origin, v1 or rollback. A missing key, a document not read or a value outside its set is "not
known yet": the sweep changes nothing, writes no ack and reads again. No restart: k3s reads the
file at its next start, containerd reads the certs.d entries above per pull. The Dragonfly proxy's
upstream is the local registry from first boot (bootstrap-kit slot 06), so nothing flips it here.

EVERY REGION (#7938). The chart runs in the primary region only. For each follower, step 03 applies
this same DaemonSet (the define at the end of this file) with an account and a status ConfigMap of
its own (cutover-follower-registry-pivot below) and waits for every node's ack. The rollback annotation
on the status ConfigMap reaches the primary only; the way back (SOV-622, the section on step
upstream-flip) writes v1 in every region and waits for every node's ack.
```

## templates/04-registry-pivot-rbac.yaml

```text
The DaemonSet stays on every node after the cut-over, so its token is the one
of this chart that is always in use: it opens exactly what the loop calls.

  status     cm_url: get each sweep, patch for the node's ack
  variables  vars_url: get SOVEREIGN_CONSUME; the init container `render` reads
             the same document
  gateway    svc_url: get the gateway Service for the /etc/hosts pin
```

## templates/rbac.yaml

```text
CRITICAL — feedback_rbac_create_no_resourcenames.md (auto-memory anchor):
Kubernetes RBAC forbids combining `create` verbs with `resourceNames`.
A POST request has no resource name yet; the apiserver MUST evaluate the
rule against the request without a name match, and a `resourceNames` set
with `create` produces a 403 every time. This caused the bp-openbao
6+ provisioning loop. We split `create` into its own Rule with NO
`resourceNames` and keep `update/patch/get/delete` in a separate Rule
that may be name-scoped.

The cutover runner needs cluster-scope reach because:
  - Step 1 (harbor-prewarm, file 03-) reads the bp-harbor admin Secret in the
    `harbor` namespace and the release signing key in `flux-system`; it writes
    to the local Harbor over HTTP (no K8s API).
  - Step 3 (upstream-flip, file 05-) does NOT run under this ServiceAccount: it
    has its own, with only the rules of 05-upstream-flip-rbac.yaml (SOV-240).
  - Step 4 (ownership-pivot, file 03x-) does NOT run under this ServiceAccount
    either: it has its own, sovereign-ops, defined at the end of this file.
  - Step 5 (parent-release, file 07-) runs under sovereign-ops too.
  - Step 6 (egress-block-test, file 08-) creates+deletes a
    CiliumNetworkPolicy cluster-wide, queries HelmRelease/Kustomization
    status across all namespaces. (#3647) It ALSO force-deletes ONE openova-io-imaged Pod
    under the deny-egress hold and watches its replacement reach Running
    to prove a FRESH image pull resolves through local Harbor — needs
    pods {delete} + replicasets {get,list} (pod→Deployment ownership map).
  - Registry-pivot DaemonSet (step 2, file 04-) does NOT run under this
    ServiceAccount: it has its own, with the three objects its loop reads and
    the one it patches (04-registry-pivot-rbac.yaml).

We use ClusterRole + ClusterRoleBinding because the namespaces touched
are heterogeneous and cluster-scoped resources (CiliumNetworkPolicy)
must be addressable.
```

## The chain of steps (SOV-260)

The cutover has six steps, all rendered by this chart and
run in the order of their `bp.openova.io/cutover-order` label:

| Order | Step | Template |
|---|---|---|
| 1 | harbor-prewarm | `03-harbor-prewarm-job.yaml` |
| 2 | registry-pivot | `04-registry-pivot-daemonset.yaml` |
| 3 | upstream-flip | `05-upstream-flip-job.yaml` |
| 4 | ownership-pivot | `03x-ownership-pivot-job.yaml` |
| 5 | parent-release | `07-parent-release-job.yaml` |
| 6 | egress-block-test | `08-egress-block-test-job.yaml` |

`09-cutover-status-configmap.yaml` seeds `totalSteps: "6"`.

Step 4 runs `sovereign-ops ownership-pivot` under its own ServiceAccount
`sovereign-ops` (end of `rbac.yaml`), which may read only the status
ConfigMap (and patch it), the kit's two ConfigMaps in `flux-system`, the two
Secrets of `flux-system` that hold the bucket's key pair and the bootstrap
cloud key (Role `sovereign-ops-credentials`:
`ownershipPivot.objectStorageSecretName` and
`ownershipPivot.cloudCredentialsSecretName`; the step reads them through the
API server into memory, since a Pod cannot mount a Secret of another
namespace; the same Role lets `parent-release` and each rotation update the
second one and `bootstrap-seed`, from which Flux renders the first), the infrastructure facts and the Gitea token.
Where the platform's object store is the kit's own, the step takes the state's
own bucket and key pair instead: the kit keys `STATE_BACKEND_BUCKET` and
`STATE_BACKEND_SECRET`, a Secret of `crossplane-system` that the kit's Role
`sovereign-ops-infrastructure-state` lets it read. The step fetches the
provider pack's private repository with that token as its login, written only
to a file of its memory-backed work folder and removed at the end. The store
of every region admits the step's Pods, namespace `catalyst` with the label
`cutover.openova.io/step=ownership-pivot`, on 8200 only: the network
policies' `allow/openbao.yaml` for either region, and, in a peer region,
`openbao-allow-peer-region-ingress` (bp-openbao). On a Sovereign on more than one
cloud, `state-push` and `plan-gate` do for every further cloud what they do for
the first one: its states go to `sovereign-base-r<n>` in the same bucket, its
base is planned with its own key by the same gate, and its key and variables
are then kept in the store. A cloud that is not taken over stops the step with
the name of its group, and `parent-release` does not call the parent. A custody
bundle the parent sends after the take-over is taken over by the next run of the
step: `state-push` compares the bucket with the bundle as well as with its own
record, pushes a newer state and has it planned again. The record keeps
what the parent handed over (`HandedSerial`, `HandedSum`) apart from what the
bucket held then, so a change of the Sovereign's own stays known as such however
often the step runs. When the parent and the
Sovereign both changed a state since, or the bucket lost a change of the
Sovereign, the run stops and names it before any state is pushed. On a Sovereign
on more than one cloud `parent-release` also asks every cloud two questions through
`provider-identity` before it calls the parent: `parent-access-close` and
`parent-access-read` remove what the creation opened for the parent and read it
back, and `probe` says whether the cloud accepts the Sovereign's key. A cloud
that stays open, refuses the key or gives no answer holds the step with its
name. The last
two sub-steps hand the base over: `base-inputs` writes the hand-over inputs once to the store, at
`openova/apps/catalyst-infra/sovereign-base-secret-inputs/e1`, and copies
each cloud value named by the provider pack's `workspaces/cloud-values.yaml`
to its reader paths in the store of each region of that provider, skipping a
path that already holds the value (a pack without that map writes nothing
there; a region of another provider gets the values
of its own pack, read from its own Secrets through its kubeconfig of
`cutover-secondary-kubeconfigs`, a Secret the step mounts, of its own
namespace and absent on a Sovereign of one region); `base-commit` commits the
base Workspace, its facts and its plain inputs to the Sovereign's Gitea. The
keys of the bootstrap cloud key are those the pack's module writes, read from
the fetched tree. No value passes through an environment variable, an argument
or a log. The step's last line is the result line
`{"command","result","evidence","error"}`; exit 75 means a transient failure,
and a repeat run skips each sub-step that already holds.

OpenTofu installs the providers of a module it plans and, when a run reads a
state again, those of the state's resources. A run unpacks each provider once,
into a folder of `tree` that every state and plan links to. Two folders keep the
large apart from the secret:

| Volume | Medium | Holds | Size |
|---|---|---|---|
| `tree` (`--tree-dir`) | disk | the pack's tree and the unpacked providers, no credential | 2Gi: 814 MiB of providers for the packs huawei and aws together, 945 MiB for every package of the release's list (aws alone 676), and a tree of 4 MiB, measured with `tofu init` |
| `work` (`--workdir`) | memory | the states in clear, the logins, the variables, the plan file, OpenTofu's temporary files | 512Mi: the provider archives peak at 178 MiB while `init` unpacks them; the unpacked providers of the states of two clouds, 935 MiB when each state had its own, do not fit here |

`parent-release` (`07-parent-release-job.yaml`) has the same volumes, sizes and
CLI configuration for one read: right before it asks the parent to erase its
copy, it pulls every state from the Sovereign's own bucket, which nothing else
proves to be there still. A state that is missing, of another lineage or older
than the one of the bundle is named, the parent is not called, and `pivotOwed`
has the engine run `ownership-pivot` again, which puts it there.

The memory limit of 2Gi holds the full `work` volume and the processes of a
plan: OpenTofu 270 MiB and four providers of at most 307 MiB each, measured
with `tofu validate`; a plan against a cloud was not measured. The step runs after
`upstream-flip`, so the plan gate takes providers only from the Sovereign's own
registry. The key `.tofurc` of the step's ConfigMap is the kit's
`opentofu-cli-config` with that registry's host, and the registry's login is the
mounted pull secret. The command refuses to plan when the configuration is
missing or names any other source, and a provider the mirror lacks fails the
step with the mirror's name; it never falls back to the public registry.

Step 3 copies the release's closure with `sovereign-ops closure-copy`: every
chart and image the release names, read from the release itself. It replaces
the enumerations derived from what was installed (the live HelmReleases, the
bootstrap-kit pins in the local Gitea mirror, the catalog chart set and the
offline-mirror resolver of the former 03a, 03b and 03c), and the steps that
mirrored the repository into the local Gitea, created the Harbor projects and
minted the Gitea token (the former 01, 02 and 09, with the mirror re-sync
CronJob and the Gitea admin Secret bridge). The secondary region's prewarm
script calls the same command.

The release is the one the Sovereign runs, not the one the channel names:
bootstrap-kit slot 06a sets `closureCopy.version` to `RELEASE_RUNNING_VERSION`.
A Sovereign made from a release candidate runs a release that has no version tag
before its promotion, so the slot also sets `closureCopy.candidate`
(`RELEASE_VERSION`) and `closureCopy.candidateKit` (`CATALOG_URL`). An id in the
candidate form makes the command read the bill, the kit and the provider packs
beside that kit, verify the bill and the kit with the release key as always, and
write them to the Sovereign's registry at the release's own paths and version
tag. A candidate that cannot be found, is not signed or holds another version
stops the step before anything is copied. On a promoted release both values
change nothing. The kit may lie on another registry than `closureCopy.originHost`,
for example behind the parent's proxy: the bill, the kit and the packs are then read
from that registry and everything else from the origin. Step 11 verifies the same
`closureCopy.version`.

Each artifact is read at its own registry. The platform's own artifacts, the ones
the release publishes, come from `closureCopy.originHost`. An artifact of another
registry stands in the release below the project of that registry
(`REGISTRY_PROXY_PROJECTS_JSON`, `REGISTRY_PATH_XPKG`; slot 06a passes them) and is
read at that registry, at the path without the project; of a registry without a
project, at the host the release records for it (`source` in `release.yaml`). It is
never read through a project of `originHost`: the copy depends on the public
registries and leaves nothing in the registry of the parent. Docker Hub has a second
place, `mirror.gcr.io`: what one place refuses, throttles or does not hold is asked at
the next, and an artifact no place hands out is named with the answer of each. The
reads carry no login, unless the Sovereign's pull secret holds one for that very host;
our own private images below the project of `ghcr.io` are read with it, or at a parent's
registry when that is the origin. The digests of the signed bill decide what is
accepted, whatever the source. A login the registry refuses is dropped, and what is
public is read without one. A throttled read (429) gives that registry a rest: the time
it names in `Retry-After`, else a pause that grows, with jitter; the other registries go
on, and a pause holds up no other artifact. The copy asks again until an hour after it
began, and names what a pause beyond that hour left open. A connection is given up after
a bounded time; a host that is not reached rests for all workers together, is given up
for the run after a few such rounds, and is named at the end. A failed request is told by
host and path, never by its query. What is in the Sovereign's registry already is not
read again: it is asked about manifests and layers there, and a source is never asked
whether it holds a layer, for a pull-through registry fetches a layer whole to answer
that. An artifact without a source is
refused by name before a request, unless the Sovereign's registry holds it. The hosts
are fixed text in the network rules (`network-policies.closureEgress`).

The copy holds the platform and the images of the capabilities that are switched on.
The signed release says per image to which capabilities it belongs; slot 06a passes the
switches as `closureCopy.capabilities`, and steps 3 and 11 hand them to the command
(`--capabilities`). An image is left out only when the release names its capabilities and
every one of them is `false`; an image without a capability, a switch with any other value
and a capability the list does not name are copied, and the log names every image left out.
The builder names a capability only for an image in the project of the release path, the
one project the login of slot 06d may push into; every other image is always copied.
The parent's registry keeps the whole release. A capability that is switched on later gets
its images from slot 06d (`platform/capability-images`) before its workload starts: from
the origin, or from the release's offline bundle where the Sovereign has none. The proof of
step 11 over what runs does not read these switches: it takes the images of the Pods and
workloads themselves.

An image of another registry is copied for the platforms the nodes have. Step 3
reads the operating system and architecture of every node of every region and hands
the union to the copy (`--platforms`). A registry stores an index only when it holds
every manifest the index names, so the copied index lists the wanted manifests alone,
has a digest of its own and carries the release's index, byte for byte, in the
annotation `io.openova.release.index`: the check of step 11 and every later copy prove
by it that the index is a cut of the one the signed bill names. Such an image is pulled
by its tag, and each manifest by its own digest. The digest of the release's index does
not name it, so an image stays whole when a chart, a provider pack or the kit of the
release names it by digest, when it has no tag, and when a node, a Pod or a workload of
any region names it already (`--whole`): one reference then has one digest on every node.
Step 3 reads every kind that carries a pod spec: Deployments, StatefulSets, DaemonSets,
ReplicaSets, ReplicationControllers, Jobs, CronJobs and PodTemplates, and, where the
region serves the kind, the Revisions of Knative and the ServingRuntimes,
ClusterServingRuntimes and InferenceServices of KServe. A
follower's copy gets the platforms and the images step 3 kept whole, so the
registries of both regions hold the same digests.

A node of another platform that joins later needs the copy again. Every copy and every
`--verify-only` names the platforms a cut lacks beside the release's image. With
`--node-platforms` it ends red for a platform of the nodes that a cut lacks; the release
mechanism reads the platforms of the nodes and hands them to its copy, which brings the
missing manifests.

A follower region reads a candidate's kit at its own address: `CATALOG_URL` depends on
the region's cloud, so step 3 reads it from the follower's own
`flux-system/sovereign-variables` and hands it to its Job. A follower whose document,
nodes, Pods or workloads cannot be read stops the step by its name. The projects the copy pushes
into are those of the registry projects Job of `platform/harbor`; a missing one is
named.

No channel is read. Before it copies anything, and so before a node or a Flux source
changes, step 3 stops when `closureCopy.version` is empty or is not the
`RELEASE_RUNNING_VERSION` that `flux-system/sovereign-release` holds at that moment.
Only a delivery names another release, its own (`CANDIDATE`).

Before it copies anything, step 3 checks that its image carries the command
(`sovereign-ops closure-copy --help` lists `-capabilities`). An image that
predates it stops the step with one sentence naming the image and
what it lacks; nothing is copied or deleted, and the cutover stops at step 3.

`release-base-configmap.yaml` renders `cutover-release`, the base the release
mechanism (`files/release/`) runs its delivery from: the pod spec of the
release container and the follower Job. It carries no cutover-order label, so it
is not a step and the sequencer never selects it.
