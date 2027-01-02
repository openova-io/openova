# bp-machine-operations

Machine operations on the machines a Sovereign runs on, starting with an
inventory of the cluster's own Nodes and with scheduled scans of them.

## Role in Catalyst

Control-plane plumbing, not an Application a User installs. The kinds of the
API group `machines.openova.io` belong to this Blueprint: they arrive with its
chart and are absent where it is not installed. They are not platform
entities. See [`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md) for the
place of a Blueprint in the model.

## What this version ships

The chart holds five custom resource definitions, in `chart/crds/`, and the
templates of the inventory and the operations controller:

| Kind | Written by | Meaning |
|---|---|---|
| `MachineSource` | chart values or Git | One place machines are read from. Type `nodes` lists the Kubernetes Nodes of the cluster. |
| `Machine` | the inventory controller only | One machine a source saw. An observation, never committed to Git. The operations controller adds `status.sbom`. |
| `ScanPolicy` | chart values or Git | Which machines are scanned, with which profiles (`inventory`, `hardening`) and on which cron schedule. |
| `HardeningBaseline` | chart values or Git | The hardening content and, per operating-system release, the profile a machine is evaluated against. |
| `MachineRun` | the operations controller only | The record of one scan: its targets, the outcome of each and the files it stored. Never committed to Git. |

The inventory controller is the binary `machine-controller` of the
catalyst-api module (`products/catalyst/bootstrap/api/cmd/machine-controller`),
built into the catalyst-api image as `/usr/local/bin/machine-controller`. Its
code is in `products/catalyst/bootstrap/api/internal/machines/`. The chart runs
it as the Deployment `machine-controller-inventory` in the release namespace:
one replica, the command
`/usr/local/bin/machine-controller --controllers=inventory`, and the service
account of the same name. Its ClusterRole reads Nodes and MachineSources,
writes Machines and the status of MachineSources, and grants no verb on
Secrets. A Role in the release namespace covers its leader-election Lease. On
port 8082, behind the Service of the same name, it answers with the version of
the SSH access key in the ConfigMap `machine-access`: the Plan `node-ssh-trust`
of `bp-system-upgrade-controller` runs on every node when that version changes.
At a second path it answers with the version of the key pair of the etcd
snapshots in the ConfigMap `etcd-snapshot-key`, for the Plan of the same name on
the control-plane nodes; the ConfigMap holds a version, never the pair.
The chart also renders the built-in source `nodes` (type `nodes`) in namespace
`catalyst-infra`.

The operations controller runs from the same image as the Deployment
`machine-controller-operations` in the release namespace: one replica, the
command `/usr/local/bin/machine-controller --controllers=operations` with the
flags of the runner image, the evidence bucket and the retention, and the
service account of the same name. Its ClusterRole reads Machines, ScanPolicies
and HardeningBaselines, writes MachineRuns, the status of Machines, of
MachineRuns and of ScanPolicies, and the `PolicyReport` objects of the group
`wgpolicyk8s.io`. Jobs and Pods it reaches only in the release namespace,
through the Role `machine-controller-operations`, which also covers its
leader-election Lease. No role grants a verb on Secrets. The Deployment mounts
the CSI volume of the SecretProviderClass `evidence-store` read-only at
`/var/run/secrets/evidence-store`, where it reads the key of the evidence
bucket; the runner Jobs mount the class `evidence-store-runner` and carry the
label `app.kubernetes.io/managed-by: machine-controller-operations`, by which
the policy `flux-managed` admits them. Every runner container requests cpu and
memory, which the policy `resource-requests` asks of a Job. They run as the
service account `mr-node`, which mounts no token and names the pull secrets of
`imagePullSecrets`; a runner Pod receives them from it. The chart also renders the default scan of the
nodes in namespace `catalyst-infra`: the HardeningBaseline `nodes` (content
`complianceascode` release `0.1.82`, the profile
`xccdf_org.ssgproject.content_profile_cis_level1_server` for Ubuntu 22.04 and
24.04) and the ScanPolicy `nodes` (every Machine of class `node`, profiles
`inventory` and `hardening`, each night at 02:00 UTC with a jitter of `2h`).

The third controller runs from the same image as the Deployment
`machine-controller-join-tokens`, with the command
`/usr/local/bin/machine-controller --controllers=join-tokens` and an account of
its own. It makes, renews and takes back the tokens that end, with which the
machines of node pools with bounds and the enrolled machines of a
`MachineWorker` join the cluster
([ADR-0079](../../docs/adr/0079-each-region-makes-the-tokens-its-machines-join-with.md)).
Its account creates and deletes Secrets in `kube-system` and reads none; the
ValidatingAdmissionPolicy `machine-join-token-scope` holds it to join tokens of
its own. How the tokens stand is in the ConfigMap `catalyst-infra/join-tokens`,
which holds no token.

## How the inventory works

- A Machine is identified by its namespace, its source and the source's own
  identifier. A Machine of class `node` is named after its Node.
- An enumeration that fails, or that cannot read every scope, marks nothing.
- After a complete enumeration, an `Active` Machine that the source did not
  list becomes `Stale`. The time since it was last seen is never the test.
- If that would mark more than `spec.stale.holdPercent` (default 20) of the
  source's active Machines, and at least `spec.stale.holdMinimum` (default 10),
  nothing is marked: `status.held` and the condition `StaleHold` are set. Set
  `spec.stale.releaseHoldFor` to `status.held.enumerationId` to apply the sweep.
- A Machine that a source lists again becomes `Active` and keeps `firstSeen`.
- A Machine that is stale for `spec.stale.retireAfter` (default `720h`)
  becomes `Retired`; after a further `spec.stale.purgeAfter` (default `2160h`)
  it is deleted.
- Each Machine carries exactly five labels, written by the controller:
  `machines.openova.io/class`, `ownership`, `os-family`, `phase` and `source`.

## How a scan runs

The operations controller is the same binary with `--controllers=operations`
(code: `products/catalyst/bootstrap/api/internal/machines/operations/`), run by
the Deployment `machine-controller-operations`.

- At each time of a ScanPolicy's `spec.schedule` (five-field cron, UTC) the
  controller creates one MachineRun. It waits for that exact time; there is no
  loop with a fixed period.
- The targets are the selected Machines of class `node` that are `Active` and
  not quarantined. A target of a scheduled run starts at its own stable offset
  inside `spec.jitter`, at most `spec.maxParallel` at a time.
- One Job of the image `machine-runner` (`products/machine-runner/`) scans a
  target on its Node, one container per profile. The Job writes no object. A
  Job without a parsable result document is `Failed` with `no-result`; a
  document that does not say `completed` is `Incomplete`, and nothing is written.
- `inventory` sets `Machine.status.sbom`. `hardening` writes the `PolicyReport`
  `machine-<machine>-hardening`: one result per rule, the worst 200 first. A
  release without a profile in the baseline is `skip`, never `pass`. A finished
  MachineRun is deleted after `--runs-retention`, which the chart sets from
  `runs.retention` (default `720h`).
- `vulnerability` (it implies `inventory`) ends the run with one match Job over
  every bill of materials the run stored. The Job runs as a user without
  rights, on no particular node and with no host mount: it fetches the
  database from `vulnerabilityDb.repository` once, runs `trivy sbom` on each
  bill of materials and stores one findings file per machine under
  `_match/<run>/`. The controller writes the `PolicyReport`
  `machine-<machine>-vulnerability`: first the rule `database-age` (`pass`
  while the database is at most 7 days old, `warn` after that), then one `fail`
  per advisory and package, worst severity first, then one `pass` per advisory
  fixed since the last report; every result names `databaseVersion`, the
  update time of the database. A Job that cannot fetch the database ends
  `Failed` with `database-unavailable`, its run ends `Failed`, and the
  previous report stays.
- At each time of `rematch.schedule` (default `30 3 * * *`, UTC) the controller
  creates one MachineRun of kind `rematch` per ScanPolicy with the profile
  `vulnerability`. It matches the newest stored bill of materials of every
  selected machine again and touches no machine.

## How patching runs

- A PatchPolicy states what it selects. Its `machineSelector` must hold at
  least one label or one expression: an empty selector is refused by the
  definition's rule and by the controller (`Ready=False`, `InvalidSpec`), and no
  run starts. To patch every machine of a namespace on purpose, select the label
  every machine carries, `machines.openova.io/class`:
  `machineSelector: {matchExpressions: [{key: machines.openova.io/class, operator: Exists}]}`.
- A policy reaches the machines of its own namespace only. `spec.namespaces` is
  honoured for a policy in `catalyst-infra`, the platform's namespace; a policy
  in any other namespace that names another namespace is refused
  (`InvalidSpec`), never narrowed.
- A machine is patched by one run at a time. Its patch Job is named from the
  machine alone (`mp-` and a hash of namespace and name), so a second run of any
  policy, ring or manual run meets `already exists`; its target waits with
  `machine-busy: patched by the run <namespace/name>` and retries each minute.
- A ring run refused before it patched anything (policy suspended or invalid)
  ends `Failed` with the reason in `status.message`. The policy does not count
  it as the ring done, starts no soak and no next ring, reports
  `Stalled=True` with `RunRefused`, and runs the same ring again once the cause
  is gone. A ring that selects no machine passes at once, with no soak.
- A window that closes during a ring lets the running machines finish and
  starts no other: the rest end `WindowClosed` and count against the ring's
  success percent. A ring cut below it is not continued: the next opening
  starts a new cycle at ring 1.

## Configuration

| Value | Default | Meaning |
|---|---|---|
| `enabled` | `false` | Switches the chart on. At `false` it renders nothing; only the definitions are installed. |
| `image` | `""` | The catalyst-api image, as a full reference. Required when `enabled` is true: the render fails while it is empty. |
| `imagePullSecrets` | `[{name: ghcr-pull}]` | The pull secrets of both controller pods and of the service account `mr-node` of the runner Jobs; `ghcr-pull` holds the login of the registry that serves the first-party images, also after the cutover. |
| `sources.nodes.enabled` | `true` | Renders the built-in source `nodes` in `catalyst-infra`. |
| `runner.image` | `""` | The machine-runner image, by digest, that the runner Jobs use. Required when `enabled` is true: the render fails while it is empty. |
| `evidence.endpoint` | `""` | The S3 endpoint of the evidence bucket, `https://host[:port]`, or `http://` for a host that ends in `.svc` or `.svc.cluster.local`. Required when `enabled` is true: the render fails while it is empty. |
| `evidence.region` | `""` | The region of the evidence endpoint. Required when `enabled` is true: the render fails while it is empty. |
| `evidence.bucket` | `machine-evidence` | The bucket that holds every file a run stores. |
| `evidence.binding` | `""` | The OpenBao path of the bucket's binding, `mounted/data/<release namespace>/shared/<name>/e<N>`. Set: the chart renders the SecretProviderClasses `evidence-store` and `evidence-store-runner`, which mount its key pair. Empty: the release namespace must hold both itself. |
| `openbao.address` | `http://openbao.openbao.svc.cluster.local:8200` | The OpenBao the CSI provider reads the binding from. |
| `runs.retention` | `720h` | How long a finished MachineRun is kept before the controller deletes it. |
| `vulnerabilityDb.repository` | `""` | The OCI repository of the vulnerability database that the match Jobs fetch; set it to the one `bp-trivy` uses. Empty: Trivy's own public repositories. Kit slot 64 sets `${LOCAL_REGISTRY_HOST}/${REGISTRY_PATH_VULN_DB}` of contract C5, the repository of slot 30. |
| `functionTest.timeoutSeconds` | `300` | The bound T of the function test: each run of its Job waits up to 60 seconds less, and a run that fails is tried again. Kit slot 64 sets its install timeout, 600. |
| `rematch.schedule` | `30 3 * * *` | When the daily rematch runs are created: five-field cron, UTC. |
| `defaults.nodeScan.enabled` | `true` | Renders the default scan of the nodes: the ScanPolicy and the HardeningBaseline `nodes` in `catalyst-infra`. |

`chart/tests/render.sh` checks what the chart renders. Run it with
`--self-test` to see that each of its rules can fail. The function test passes
when both controllers are Available and the source `catalyst-infra/nodes` is
Ready within its bound T less 60 seconds (`chart/tests/function-test-render.sh`
judges its render); Flux runs it after each install and upgrade of slot 64.
Under the kit, `machine-ops` is under default deny (slot 26), and its allow
file lets the match Jobs reach the registry host of slot 26's `registryHost`
on 443 for the vulnerability database.

## Operations

Kit slot 64 (`clusters/_template/bootstrap-kit/64-bp-machine-operations.yaml`)
installs the chart in namespace `machine-ops` and declares the namespace
`catalyst-infra`. The definitions are installed from `chart/crds/`, so the slot
sets `install.crds` and `upgrade.crds` to `CreateReplace`: only then does a
later version that adds a field reach a running Sovereign.

The evidence bucket is one Context of the platform bucket instance (kit slot
63, `bp-object-bucket`), alias `evidence`, whose Job writes the binding to
`mounted/data/machine-ops/shared/binding-evidence/e1`, the slot's `evidence.binding`.
The SecretProviderClasses `evidence-store` (OpenBao role `machine-controller`)
and `evidence-store-runner` (role `machine-runner`,
`chart/templates/secretproviderclass.yaml`) mount its keys `access-key-id` and
`secret-access-key`; the two roles of `bp-openbao` read only that binding. Until
the binding exists the pod of the operations controller and every runner Job
wait for their volume. No Secret object is made.
