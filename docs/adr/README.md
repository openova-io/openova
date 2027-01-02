# Architecture Decision Records (ADRs)

This directory holds **immutable** records of significant architectural decisions for the OpenOva platform.

Format: lightweight ADR (Status / Context / Decision / Consequences / Shipped-via). Once Accepted, an ADR is never edited in place. A later decision gets a new ADR. A correction to an accepted ADR is one header line added above its body; the body is not edited.

## Index

| ADR | Title | Status |
|---|---|---|
| [0001](0001-catalyst-control-plane-architecture.md) | Catalyst control-plane architecture | Accepted |
| [0002](0002-post-handover-sovereignty-cutover.md) | Post-handover sovereignty cutover (8-tether pivot) | Accepted |
| [0003](0003-rbac-newapi-user-create-hook.md) | RBAC `newapi` user-create hook | Accepted; superseded by [0030](0030-model-plane.md) |
| [0004](0004-cnpg-sync-replication.md) | CNPG Pillar 3 synchronous replication (remote_apply over ClusterMesh) | Accepted |
| [0009](0009-per-org-iac-repo-bootstrap.md) | Per-Organization IaC repo bootstrap on Org creation | Accepted; superseded by [0021](0021-git-first-write-path-and-event-backbone.md) |
| [0010](0010-reusable-shareable-backing-services.md) | Reusable, shareable backing-services model (declarative, no controller/Crossplane) | Accepted |
| [0011](0011-opentofu-crossplane-adoption-seam.md) | OpenTofu→Crossplane adoption seam (provider-opentofu Workspace, Observe-first) | Accepted |
| [0012](0012-dragonfly-p2p-registry-cutover.md) | Dragonfly P2P registry distribution + cloud-agnostic cutover (kills the kom4dc hairpin + the bastion proxy-cache) | Accepted |
| [0013](0013-cross-org-denial-shape.md) | Cross-Organization denial shape: 403 on assertion, not-found on lookup (MCP `create_application` vs `get_application`) | Accepted |
| [0014](0014-chargeback-usage-ledger-and-split-deployment.md) | Chargeback: usage ledger as the measurement primitive (not Crossplane), `bp-chargeback` multi-tenant application with split deployment (Sovereign BSS · per-Org · central National Cloud instance) | Proposed; superseded by [0028](0028-commerce-and-billing.md) |
| [0015](0015-region-symmetric-gitops-and-native-topology-transitions.md) | Region-symmetric GitOps delivery, one topology contract, native topology transitions (replaces the imperative switchover sequencer) | Accepted |
| [0016](0016-cloud-abstraction-contract.md) | Cloud abstraction contract: provider port, module contract version 1, cloud profile, provider packs, Workspace hand-over | Accepted |
| [0018](0018-secrets-and-trust.md) | Secrets and trust: credentials injected from OpenBao and never Secret objects, four tiers, the seal-provider contract, the state key, producer identities, one image verifier at admission | Accepted |
| [0019](0019-zones-are-namespaces-and-an-edge-pool.md) | Zones are namespaces and an edge pool: platform planes are host namespaces, a vCluster is the boundary of an Organization only, the zone trial and its withdrawal; closes the numbers 0005 to 0008 | Accepted |
| [0020](0020-service-model-classes-and-capability-contracts.md) | Service model: classes, lifecycle, capability contracts, one catalogue source, function tests and kit rings | Accepted |
| [0021](0021-git-first-write-path-and-event-backbone.md) | Control plane: Git-first write path, one commit library, the intent lock in audit mode, push from Git to Flux, one event stream | Accepted |
| [0022](0022-foundation-gate-release-train-and-execution-protocol.md) | Foundation gate, release train, stability register and execution protocol (supersedes the gate wiring of ADR-0015 decision D9) | Accepted |
| [0023](0023-sandbox-withdrawn.md) | Sandbox withdrawn; the per-Organization agent workspace and the tool server replace it | Accepted |
| [0024](0024-primary-substrate.md) | The primary substrate moved on 2026-05-22: a Huawei Cloud Stack installation is the primary substrate; Hetzner stays an unproven second provider until it is proven again or retired | Accepted |
| [0025](0025-organization-vcluster-tier-gate-added-and-removed.md) | The per-Organization vCluster tier gate, added 2026-06-25 and removed 2026-09-10 | Accepted |
| [0026](0026-nodeport-ban-and-the-gateway-serving-model.md) | NodePort ban and the gateway serving model: no Service carries a node port on any provider or cluster class; public entries are host ports behind a load balancer | Accepted |
| [0027](0027-region-loss-contract.md) | Region-loss contract: recovery point and recovery time per data class, a follower Git server with its own database fed by a push mirror, promotion of the writer by one commit fenced by the lease-witness Worker | Accepted; superseded in part by [0059](0059-a-git-mirror-asks-before-it-pushes.md) and [0063](0063-the-recovery-times-after-a-region-loss-are-a-check-of-their-own.md) |
| [0028](0028-commerce-and-billing.md) | Commerce and billing: one billing product with two installation options, one owner per money entity, one plan source | Accepted |
| [0029](0029-compliance-plane.md) | Compliance plane: one read model, one model object in Git, policy mode and waivers by commit | Accepted |
| [0030](0030-model-plane.md) | Model plane: one gateway, one model contract, a simulation back end, agent tokens and metered usage | Accepted |
| [0031](0031-infrastructure-plane.md) | Infrastructure plane: the nodes of the platform first, a virtual machine is an Application, an inventory of machines, one Job per target | Accepted |
| [0032](0032-vm-migration-is-a-platform-product.md) | Migration is a platform product: brownfield virtual-machine migration is the optional Blueprint `bp-vm-migration`, with its own kinds, the vendor disk library as the read path and the unit module of the provider pack as the target writer | Accepted |
| [0033](0033-access-plane.md) | Access plane: one Blueprint with three kinds, a fenced pod per session, credentials through the mount, sealed recordings, review by rules | Accepted |
| [0034](0034-later-products-ai-hub-and-open-banking.md) | Later products: the AI hub and open banking, written fresh as Blueprints of their own on the model gateway, Keycloak and the Git write path | Accepted |
| [0035](0035-observability-pipeline.md) | Observability: one collector with three pipelines per cluster, alerts from the ruler of the metric store as one event each on the bus, service-level objectives as rule objects in Git that every region applies | Accepted |
| [0036](0036-backup-and-restore.md) | Backup and restore: etcd, the platform databases, Git and OpenBao, each copied by its own mechanism to the bucket of the Sovereign on a stated schedule, with a restore drill for each that is a gate check | Accepted |
| [0037](0037-managed-cluster-class-on-the-reference-cloud.md) | Managed cluster class on the reference cloud: Cilium owned by the platform replaces the network plug-in of the managed Kubernetes service, for the workloads of an Organization in one region, with no node port | Accepted |
| [0038](0038-firewall-mechanism.md) | Firewall mechanism: Coraza in the Envoy of Cilium through a listener the platform writes, the native firewall as the second implementation, and the packages of epic NET-250 | Accepted |
| [0039](0039-environment-objects-one-writer.md) | Environment objects have one writer: Flux applies them from files that the API of the Sovereign commits; CTL-182 moves the two writers of today and CTL-213 moves their lock stage to deny | Accepted |
| [0040](0040-one-recorded-exception-to-the-one-kernel-component-rule.md) | One recorded exception to the one-kernel-component rule of ADR-0022: the first candidate after rc/20261128T193956Z-2a14ae1 may carry the four kernel moves of the coding phase, once, proven by a fresh install; the cut reads the exception from the record | Accepted |
| [0041](0041-product-events-on-an-own-jetstream-instance.md) | A product's events run on its own instance of the NATS JetStream Blueprint, with its credential as a mounted file. No Kafka and no Strimzi Blueprint; no temporary broker in a product's chart. | Accepted |
| [0042](0042-no-graph-database-in-the-catalog.md) | No graph database and no graph extension is a catalog item. A product keeps its graph in PostgreSQL; until its move is proven it may carry Neo4j Community inside its own chart under fixed conditions. | Accepted; superseded in part by [0052](0052-the-film-product-is-installed-on-postgresql-only.md) |
| [0043](0043-a-public-udp-port-of-a-product.md) | How a product gets a public UDP port: declared in its card, admitted by the platform, served on a host port by one pod in an edge namespace, and opened on the balancer of each cloud. | Accepted |
| [0044](0044-notification-service-of-a-parent-sovereign.md) | One notification service with one request shape in every Sovereign, which a parent Sovereign also offers to the Sovereigns it created: channels as adapters, a child proves itself with a token of its own cluster, the sender is on a delegated subdomain, and staying on the parent after the hand-over is a recorded choice. | Proposed |
| [0045](0045-sign-in-codes-of-a-child-with-its-own-mail-server.md) | A child Sovereign keeps `MAIL_MODE` `local` also where its parent offers its notification service, and its API sends the sign-in codes for mailboxes outside its own mail server to the parent itself. | Accepted |
| [0046](0046-a-node-never-changes-its-own-packages.md) | A node of a running cluster never changes its own packages: the first boot masks the package timers and one DaemonSet holds the periodic settings at 0 on every node. New machines take their packages from the machine image and the node content; standing nodes are patched one drained node at a time, by the Plan `node-packages` of the upgrade controller. Replaces one consequence of ADR-0031. | Accepted |
| [0047](0047-late-handover-of-an-install-that-converged-after-its-budget.md) | An install that converges after its time is handed over by its parent without a hand: every counted release Ready, the regions linked and the storage durable on two looks in a row, never after a wipe was asked for; one switch stops the loop, and whether the cutover follows is a setting of each request. | Accepted |
| [0048](0048-the-registry-of-a-multi-region-sovereign-is-region-local.md) | Each region of a multi-region Sovereign keeps its own registry: its own database, session store and storage path. One registry name in every region resolves to the region's own gateway, for Pods through CoreDNS and for nodes through a hosts entry, always by the load balancer address. New installations only, by one value fixed at installation | Accepted; superseded in part by [0086](0086-the-registry-of-an-added-region-is-filled-from-the-writer-region.md) |
| [0049](0049-organization-records-change-in-one-postgresql-transaction.md) | Organizations and their members move from the document store to PostgreSQL tables on the same cluster. Every change is one transaction that holds the row, creation and removal write their records together, and events leave through an outbox: FerretDB 1.24 tests a filter and writes in two steps, so two changes at the same moment undo each other | Accepted |
| [0050](0050-a-new-installation-has-a-firewall-in-front-of-its-gateway.md) | A new installation has a web application firewall in front of its shared gateway in every region, from the kit: Coraza in the gateway's own proxy, the sign-in host blocks from the first day, all other hosts are watched first, and the bodies sent to the registry and Git are not read. The default comes on only after a proof on an installation. Changes ADR-0038 WF6 for new installations | Accepted |
| [0051](0051-an-organizations-agents-run-as-pods-of-their-own.md) | An Organization's agents may run as Pods of their own beside kagent, inside the customer's plan, under five conditions: a label that counts them as the customer's, a separate spawner with rights on Pods alone, an admission policy of the platform that fails closed, no token and no Secret with a named network, and a ceiling the platform enforces. Off until all five are built. | Accepted |
| [0052](0052-the-film-product-is-installed-on-postgresql-only.md) | The film product is installed on PostgreSQL only: the temporary graph database that ADR-0042 allowed inside its chart is not used, and no exception is left. | Accepted |
| [0053](0053-the-backup-key-of-a-products-database-reaches-the-database-operator-alone.md) | A Blueprint orders the bucket for the backup of the database it brings (`requires[].backupOf`). The key lies in a tier of the store no Pod reads and reaches one Secret for the backup section of that database. The record lists who else can read that Secret, and that the key of a cloud bucket stays valid until the bucket is emptied. Adds the databases of products to ADR-0036 | Accepted |
| [0054](0054-paired-database-write-confirmation.md) | A paired database confirms a write when the other region and one more instance of its own region hold it on disk; Continuum takes the demand for a lost region back by the recorded loss. Replaces that point of 0004 | Accepted |
| [0055](0055-agent-models-of-a-new-sovereign-answer-from-its-parent.md) | The agent models of a new Sovereign answer from the model gateway of its parent, by a virtual key issued at the creation. One kit key of the parent, `MODEL_PLANE_OFFER`, opens the route and issues the keys together | Accepted |
| [0056](0056-storefront-sign-in-codes-through-the-parent.md) | The storefront's sign-in code leaves the way the console's code does: auth hands it to the Sovereign's own catalyst-api, which sends it with the one sender of sign-in codes. auth has no mail login and no composer, and there is no second try after a refusal | Accepted |
| [0057](0057-a-recording-is-removed-when-its-keeping-time-has-ended.md) | The access controller removes a recording when its keeping time and its lock have ended, and an entry without personal data stays. The platform offers no way to remove a recording earlier, so a request for erasure is answered with the date and needs no route. Adds to ADR-0033 A12 | Accepted |
| [0059](0059-a-git-mirror-asks-before-it-pushes.md) | A Git mirror asks before it pushes: a follower region that holds a commit the writer lacks is left as it is and named as a fault, and the sovereign-admin decides which copy is right. | Accepted |
| [0060](0060-the-cutover-ends-without-an-act-of-the-owner.md) | No step of the cutover waits for the owner: the Sovereign takes over the cloud key it was created with, and the parent erases its copies. After the cutover the Sovereign replaces that key by itself where the cloud allows it; otherwise, and always for a key that is shared with other installations, a notice in the console asks the owner at a convenient time. | Accepted |
| [0061](0061-a-sovereign-may-stand-complete-before-its-parent-lets-go.md) | A create request may ask that the Sovereign stands complete for up to 24 hours before its parent lets go; the hold is recorded state that nobody moves. The release gate judges the clusters during the hold and the end of the cutover as an owner, and writes one record. | Accepted |
| [0062](0062-a-shared-database-confirms-a-write-in-both-regions.md) | A shared database confirms a write in both regions while its peer follows (`peerStandby`, commit level `on`), and goes on alone once the peer region is lost or its database no longer follows for 300 seconds. Supersedes ADR-0004 in part, for `bp-postgres` | Accepted |
| [0063](0063-the-recovery-times-after-a-region-loss-are-a-check-of-their-own.md) | The recovery times after the loss of a region are gate check CTL-G13, judged from the record of a loss drill; the required check CTL-G10 keeps the clauses that can be read on a Sovereign that lost nothing. The clock runs from the last write the lost region confirmed to the first one the survivor confirms, on the survivor's clock. | Accepted |
| [0064](0064-the-delivery-pipeline-runs-as-gitea-actions-jobs-each-a-pod-on-kubernetes.md) | The delivery pipeline is written in Git and run by Gitea Actions; every job is a Pod of its own on Kubernetes, started for the job and gone after it, and waiting jobs make the cluster add nodes and give them back. The pipeline has a cluster of its own; only tests that start a cluster inside a job get a node of their own. GitHub stays the home for now and a small relay carries pull requests in and results out; one verdict, `ci-gate`, stays. Knative Serving and a queue-length scaler are weighed and not taken. | Accepted |
| [0065](0065-the-storefront-has-its-own-allowance-at-the-parent.md) | The storefront's sign-in codes have a limit of their own at the parent's notification service, for the same caller: an optional header names the share, from a closed set. Adds to 0056 | Accepted |
| [0066](0066-a-node-pool-of-the-reference-cloud-with-bounds-is-a-scaling-group.md) | A node pool of the reference cloud may have a smallest and a largest size. Such a pool is a scaling group: the module writes the bounds, the node autoscaler alone writes the number between them. A pool without bounds stays a fixed number of instances. Amends ADR-0016 in that point | Accepted |
| [0067](0067-jupyterlab-and-mlflow-become-blueprints-one-notebook-server-per-person-one-tracking-server-per-organization.md) | JupyterLab and MLflow become Blueprints. A notebook server belongs to one person and is one Application: one Pod, no hub and no right to create Pods. A tracking server belongs to one Organization and keeps its runs in PostgreSQL and their files in SeaweedFS. Both sign people in at the Organization's realm through a gate in their own Pod. JupyterHub, Kubeflow Notebooks, Aim, ClearML and Weights & Biases are weighed and not taken. | Accepted |
| [0068](0068-node-pool-bounds-autoscaler-writes-the-count.md) | A node pool may carry bounds: the commit writes them, and the region's node autoscaler alone writes the count between them. A pool without bounds keeps the count its commit sets. AWS offers it first, by a scaling group per pool. | Accepted |
| [0069](0069-every-organization-has-a-realm-of-its-own-kept-by-the-organization-controller.md) | Every Organization has a Keycloak realm of its own, where only the people of its roster can sign in to what it bought. The organization-controller alone makes, repairs and removes it and calls it Ready only after reading the whole of it back; the SSO bridge registers applications there with a client of that one realm and no longer holds the administrator's password. | Accepted |
| [0070](0070-an-applications-release-runs-as-the-account-of-its-namespace.md) | A parameter that the Blueprint's schema does not name is refused with its name, an Organization installs listed Blueprints only, and the release of an Application runs as the account `catalyst-release`, which may write into its own namespace alone. A standing Application gets the account at the next pass of the controller; a standing unnamed value stays while unchanged and its status names it. | Accepted |
| [0071](0071-each-server-keeps-its-etcd-snapshots-in-its-own-folder.md) | Each control-plane server uploads its etcd snapshots to its own folder `etcd/<region>/<node>/`, so that K3s counts the five newest of each server and never removes another's; the snapshots of a server that is gone are removed after 30 days, never the region's last usable copy | Accepted |
| [0074](0074-a-node-pool-with-bounds-leaves-nothing-that-lasts-in-the-cloud.md) | A node pool with bounds leaves nothing that lasts in the cloud: a wipe is finished only when the cloud listed no scaling group and no scaling configuration of the deployment, and the machines of such a pool join with a token that ends. Amends 0066 in decisions 3 and 6 | Accepted |
| [0075](0075-a-pool-with-bounds-drains-its-machines-and-a-wipe-ends-them.md) | The node autoscaler alone ends a machine of a pool with bounds: a smaller largest size drains its machines one after the other, and the pool is removed when its nodes are gone. Two commits that add or remove such pools at the same time cannot both land. A wipe on AWS ends the machines and the groups of every pool before the destroy. Amends 0068 in part | Accepted |
| [0076](0076-a-given-machine-joins-as-a-worker-with-a-secret-that-ends.md) | A machine the Sovereign did not create joins as a worker under an object of its own, `MachineWorker`, ordered in Git: the runner reads the machine first and refuses before any change, the machine joins with a secret made for it alone that ends within a day, it takes only workloads that ask for it, and its removal leaves nothing of the cluster on it. Until a part of the platform makes such a secret, the join is refused | Accepted |
| [0077](0077-which-finding-of-the-image-scan-stops-a-build.md) | A finding of the image scan stops a build when it is HIGH or CRITICAL and a repaired version exists. Every platform is scanned before anything is signed; an exception is an entry in Git that names its reason and its author and ends after 30 days at most | Accepted |
| [0078](0078-the-rules-for-an-applications-release-hold-for-every-way-it-is-written.md) | The rules for an Application's release hold for every way it is written: an admission rule asks for the release account in every namespace of an Organization, an Application committed by hand is judged like one from the console, a parameter of the platform's list counts when the platform's record has it, and the product for moving virtual machines takes its cluster-wide kinds from a Blueprint of the platform. Adds to 0070 | Accepted |
| [0079](0079-each-region-makes-the-tokens-its-machines-join-with.md) | Each region makes the tokens its machines join with, and every one ends within a day: one controller with an account of its own keeps one token for the node pools with bounds, renewed eleven hours before its end, and makes one for each enrolled machine, taken back when its Node is there. An admission rule holds that account to such tokens alone. Amends 0066, 0068, 0074 and 0076 in part | Accepted |
| [0080](0080-the-work-folder-of-an-installation-holds-no-cloud-key.md) | The files an installation leaves on the parent hold no key of a cloud: each OpenTofu command gets the keys by its environment, the saved plan is removed after its run, and the state is encrypted with a key that the parent's secret store keeps until the last folder goes. Without the secret store no OpenTofu command starts, also not in a wipe; a wipe after the end of the work asks for the keys again or uses the parent's own access. A release with SEC-657 is installed first on every Sovereign still to be handed over | Accepted |
| [0083](0083-the-platform-orders-the-backup-of-every-database-of-an-organization.md) | The platform orders the backup of every database of an Organization by itself: with the Application whose Blueprint names one, at the next update of one that is installed already, and for the database of the Organization's agent runtime. Where a Sovereign offers no object storage the Application runs without a backup and the log says so. The guard's list of databases without a backup is empty. Amends 0053 in the last sentence of point 7 and the first consequence | Accepted |
| [0084](0084-a-cluster-encrypts-in-one-way-and-ipsec-stands-in-for-wireguard.md) | A cluster encrypts the traffic between its machines in one way: WireGuard where the kernel has it, IPsec where it has not, none only for one machine alone | Accepted |
| [0085](0085-an-application-is-judged-by-the-settings-its-own-blueprint-version-offers.md) | An Application takes the settings its Blueprint names and no other, and is judged by the version it names: the installation keeps what each accepted version offers in the Blueprint's status. A version whose settings are not known is refused, never judged by another; what runs already goes on, with a condition that names the setting. Adds to 0078 | Accepted |
| [0086](0086-the-registry-of-an-added-region-is-filled-from-the-writer-region.md) | A region added after the hand-over always has its own registry. It begins empty: the region pulls from the writer region until `release-sync` has copied the running release from there and read it back by digest; then its nodes and Pods are led to their own. Supersedes a part of 0048 | Accepted |

> **Numbering note:** numbers 0005–0008 were reserved for records that were never written (see the ADR-0009 header). They are never used. Record 0019, allocated below, closes them.

## Allocated numbers

No record picks its own number. This table is the allocation of the numbers 0016 to 0038: the number, what the record decides, and the work package of `docs/ledger/plan.yaml` that writes it. A record is in the index above once it exists.

| Number | Record | Written by |
|---|---|---|
| 0016 | Cloud abstraction contract | CLD-070 |
| 0017 | Sovereign lifecycle: born-local bootstrap, hand-over, upstream contract, release payload and upgrade | SOV-620 |
| 0018 | Secrets and trust: injection, seal, supply-chain verification | SEC-006 |
| 0019 | Network and zones: platform planes are host namespaces; a vCluster is the boundary of an Organization only; the zone trial and its withdrawal. Closes the reserved numbers 0005 to 0008 | NET-050 |
| 0020 | Service model: classes and capability contracts | SVC-010 |
| 0021 | Control plane: Git-first write path, admission lock, events | CTL-060 |
| 0022 | Foundation gate, release train, stability register and execution protocol | FND-106 |
| 0023 | Sandbox withdrawn | FND-106 |
| 0024 | The primary substrate moved on 2026-05-22; status of the earlier substrate | CLD-071 |
| 0025 | The per-Organization vCluster tier gate, added and removed | FND-106 |
| 0026 | NodePort ban and the gateway serving model | NET-052 |
| 0027 | Region-loss contract: recovery point and recovery time per data class | CTL-800 |
| 0028 | Commerce and billing | BSS-010 |
| 0029 | Compliance plane | CMP-005 |
| 0030 | Model plane | AIP-060 |
| 0031 | Infrastructure plane | INF-070 |
| 0032 | Migration is a platform product | MIG-010 |
| 0033 | Access plane | ACC-060 |
| 0034 | Later products | PRD-020 |
| 0035 | Observability: one telemetry pipeline, alert events, declared objectives | FND-202 |
| 0036 | Backup and restore | FND-181 |
| 0037 | Managed cluster class on the reference cloud | NET-321 |
| 0038 | Firewall mechanism | NET-251 |

A later number is allocated in the plan. The next free number is the field `adr_next` of `docs/ledger/plan.yaml`. A work package of type `decision` carries its number in the field `adr`; FND-106 carries 22 there and also writes 0023 and 0025.

## Header lines of records from 0016 on

A record from 0016 on begins, directly under its title, with plain lines of the form `Field: value`, one field on a line, so that a tool can read them.

- `Status:` is required. Its value is `Proposed` or `Accepted`.
- `Supersedes: ADR-NNNN` names a record that the new one replaces. When only a part is replaced, text after the number says which part.
- `Unfreezes: <entry id>` names an entry of the stability register (`docs/ledger/stability.yaml`, which package FND-040 adds) whose frozen paths the decision allows to change.
- `Retires-Check: <check id>` names a gate check of `docs/ledger/gates.yaml` that the decision removes.
- `Allows-Kernel-Moves-After: rc/<id>` names the newest release candidate before one transition that may carry more than one kernel move, against the rule of ADR-0022 that allows one. At most one such line in a record.
- `Allows-Kernel-Move: <component> (<from> -> <to>)` names one kernel move of that transition, exactly as `scripts/release-candidate.sh cut` prints it; one line for each component that moved. The cut asks `tools/guards/cmd/kernel-exception`, which allows it only when exactly one accepted record names that candidate and exactly the components that moved, each with its versions (ADR-0040).
- `Supersedes:`, `Unfreezes:` and `Retires-Check:` are optional and may repeat, one on a line. The two kernel lines are optional and go together. Other fields, such as `Date:`, may follow.

A tool matches these lines exactly, at the start of a line. Records 0001 to 0015 are older than this form and are not changed to it. None of them carries an `Unfreezes:` or a `Retires-Check:` line, so none of them permits a change to a frozen path or the removal of a gate check.

## When to write an ADR

- A cross-Blueprint contract changes (e.g. event-spine schema, control-plane CRD versioning rule).
- A user-global Inviolable Principle gets a new clause.
- A Multi-Region DoD invariant is introduced or revised.
- A Blueprint-catalog default flips in a way that changes operator-visible behavior on fresh prov.

When unsure: file the ADR. Cheap to write, expensive to be wrong about.

## See also

- `docs/PRINCIPLES.md` — the 15 Inviolable Principles + anti-pattern catalog
- `docs/ARCHITECTURE.md` — current architecture (latest synthesis of all ADRs)
- `docs/DOD.md` — the 5-Pillar + Multi-Region DoD that ADRs preserve
