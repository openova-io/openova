# Harbor

Container registry with vulnerability scanning. Per-host-cluster infrastructure (see [`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md) §3.5) — every host cluster runs a Harbor instance for Catalyst component images, mirrored Blueprint OCI artifacts, and customer images.

**Status:** Accepted | **Updated:** 2026-04-27

---

## Overview

**Harbor is mandatory** on every host cluster. Each host cluster runs its own Harbor instance that mirrors from upstream sources (`ghcr.io/openova-io/...` for Catalyst components and Blueprint OCI artifacts; the customer's own CI for application images). Local Harbor = fast Pod pulls, no cross-region traffic on every image pull, air-gap ready.

```mermaid
flowchart TB
    subgraph Upstream["Upstream OCI sources"]
        GHCR[ghcr.io/openova-io/* — Catalyst + Blueprints]
        CustCI[Customer CI — Application images]
    end

    subgraph Cluster1["Host cluster A (kom4dc me-east-215-a)"]
        H1[Harbor — local mirror]
        T1[Trivy Scanner]
        Pods1[Pods pull locally]
    end

    subgraph Cluster2["Host cluster B (kom4dc me-east-215-b)"]
        H2[Harbor — local mirror]
        T2[Trivy Scanner]
        Pods2[Pods pull locally]
    end

    GHCR -.->|"pull mirror"| H1
    CustCI -.->|"push"| H1
    GHCR -.->|"pull mirror"| H2
    CustCI -.->|"push"| H2
    H1 --> T1
    H2 --> T2
    H1 --> Pods1
    H2 --> Pods2
```

---

## Why Mandatory?

| Requirement | Harbor (per host cluster) | External Registry |
|-------------|---------------------------|-------------------|
| Local pulls (no cross-region traffic) | ✅ Each cluster's Pods pull from local Harbor | ❌ Pods pull cross-region |
| Vulnerability scanning | ✅ Trivy integrated | ⚠️ Depends on provider |
| Air-gap support | ✅ Self-hosted | ❌ |
| RBAC | ✅ Full control | ⚠️ Provider-specific |
| Audit logging | ✅ Complete | ⚠️ Limited |
| No external dependency at runtime | ✅ Once mirrored | ❌ |

---

## Features

| Feature | Support |
|---------|---------|
| Image storage | OCI-compliant |
| Vulnerability scanning | Trivy integration |
| Image signing | Cosign/Notary |
| Replication | Push/pull between regions |
| RBAC | Project-based access |
| Quotas | Per-project storage limits |
| Garbage collection | Automatic cleanup |

---

## Per-host-cluster mirroring (NOT primary-replica)

Catalyst's agreed model is **one Harbor per host cluster**, each independently pulling from upstream OCI sources. There is no Harbor-to-Harbor replication primary/replica.

```mermaid
sequenceDiagram
    participant CI as CI / Upstream OCI
    participant H1 as Harbor (cluster A)
    participant T1 as Trivy (cluster A)
    participant H2 as Harbor (cluster B)
    participant T2 as Trivy (cluster B)
    participant Pods as Pods

    CI->>H1: pull-mirror sync (configured per project)
    H1->>T1: scan on ingest
    CI->>H2: pull-mirror sync (independent of H1)
    H2->>T2: scan on ingest
    Pods->>H1: pull (cluster A Pods)
    Pods->>H2: pull (cluster B Pods)
```

**Why pull-mirror, not Harbor-to-Harbor replication:**
- Single source of truth = upstream (`ghcr.io/openova-io/...` or customer CI), not a "primary Harbor".
- Each cluster is its own failure domain — primary-replica drift between Harbors would be one more thing to fail.
- Air-gap path is the same shape: a one-time mirror import vs ongoing primary-pushed replication.

**Benefits:**
- Images available locally in each cluster.
- Survives any cluster (including the management cluster) going down — workload clusters keep pulling locally.
- Faster pulls (no cross-region traffic per Pod start).

---

## Storage Backend Options

| Backend | Use Case | Notes |
|---------|----------|-------|
| PVC (`type: filesystem`) | Dev / single-node | Default render — no S3 wiring |
| Cloud-native S3 | Production Sovereigns | Huawei OBS (kom4dc — current substrate) / AWS S3 / GCP / Azure (Hetzner Object Storage / contabo — legacy) |

### Recommended: Cloud-native S3 (per ADR-0001 §13)

S3-aware apps (Harbor is one) write DIRECTLY to the cloud-provider's
native S3 endpoint. SeaweedFS is reserved as a POSIX→S3 buffer for
legacy POSIX-only writers and is NOT in the minimal Sovereign set.

```mermaid
flowchart LR
    Harbor[Harbor] -->|"S3 API (HTTPS)"| OBS[Huawei OBS<br/>obs.me-east-215.kom4dc.nationalcloud.om]
```

---

## Configuration

### Helm Values (per-Sovereign overlay shape — issue #383 / #425)

```yaml
gateway:
  host: registry.<sovereign-fqdn>

# Vendor-agnostic Object Storage seam — populated via Flux valuesFrom
# against the canonical flux-system/object-storage Sealed Secret.
objectStorage:
  enabled: true
  credentialsSecretName: harbor-objectstorage-credentials
  s3:
    accessKey: ""   # populated by Flux valuesFrom
    secretKey: ""   # populated by Flux valuesFrom

harbor:
  persistence:
    imageChartStorage:
      type: s3
      s3:
        # bucket / region / regionendpoint also populated by Flux valuesFrom
        existingSecret: harbor-objectstorage-credentials
        v4auth: true
        secure: true

trivy:
  enabled: true

database:
  type: internal  # or external for CNPG

redis:
  type: internal  # upstream's key; the image is Valkey

core:
  secretName: harbor-core-secret
```

The chart renders `harbor-objectstorage-credentials` itself. A Secret supplied by
hand under `existingSecret` holds the keys `REGISTRY_STORAGE_S3_ACCESSKEY`,
`REGISTRY_STORAGE_S3_SECRETKEY` and `REGISTRY_STORAGE_S3_REGION` (the region of the
bucket). Harbor's own database archives to the same object store with this
Secret and mounts the region key, so **without that key the database does not
start**, and the registry with it: the Pod of `harbor-pg` stays in
`ContainerCreating` or `Init` with the event `FailedMount`. Add the key before an
upgrade; when it comes later, the Pod starts by itself.

### Multi-region: a registry of its own in each region (ADR-0048)

Each region of a multi-region Sovereign runs a Harbor with its own database,
its own session store and its own object storage. Nothing replicates between
them: the cutover's pre-warm and `release-sync` fill each region's registry.

| Store | First region | Every further region |
|---|---|---|
| Postgres | database `registry` on `shared-pg` | own cluster `harbor-pg` in the namespace `harbor` |
| Object storage | the bucket of its cloud, from the root | the bucket of its cloud, under `regions/<region label>` |
| Valkey (sessions, job queue, blob-descriptor cache; upstream's key is `redis`) | `redis.type: internal` | `redis.type: internal` |

`registry.<sovereign-fqdn>` is one name in every region and leads to the
region's own registry. With `crossRegion.regionLocal: true` the chart keeps:

- a CoreDNS entry for the Pods (`templates/registry-name-pin.yaml`);
- one line in `/etc/hosts` of each node, because a node does not ask CoreDNS
  (`templates/registry-node-pin-daemonset.yaml`).

Both use the load balancer address of the gateway's Service. Its ClusterIP
answers only on a node that carries the gateway. From outside the name answers
the writer region. A network policy that admits the registry by its name also
needs the entities `host` and `remote-node` on TCP 443.

Slot 19 sets `crossRegion.regionLocal` from `SOVEREIGN_REGISTRY_PER_REGION`,
which is fixed at installation. **Do not set it on an existing installation:**
the Jobs that create projects, robots and the login of `release-sync` do not
run again when only the database changes.

**Installations without that value** keep the shared layout (#5406): both
registries use the database `shared-pg-mesh-rw.shared-data` and the session
store `harbor-redis-mesh.harbor`, a Cilium ClusterMesh global Service with
identity-based CiliumNetworkPolicies (`crossRegion.enabled`), and both follow a
switchover of the active region. This is only correct where both regions write
one bucket. Across two clouds each region has its own bucket, and an artifact
stored in one region answers `MANIFEST_UNKNOWN` in the other.

A **single-region** Sovereign has none of this: no global Service, no policy,
no pin, `redis.type: internal`.

### Multi-region: one registry token key per Sovereign (#7908)

Harbor's core signs every registry token with one RSA key and drops a presented
token that this key does not verify; the request is then anonymous, and a push
is refused (`unauthorized ... action: push`). A push is many requests on several
connections. In the shared layout `registry.<sovereign-fqdn>` sends them to both
regions, so both regions must hold the same key. With a registry of its own in
each region the key is copied in the same way.

The core reads the key pair from `harbor/harbor-token-key`
(`harbor.core.secretName`). Left to itself, the upstream chart generates a new
key into `harbor-core` on every render: a different key per region, and a new
one at every upgrade.

- In the primary region, and on a single-region Sovereign, cert-manager issues
  `harbor-token-key` from a self-signed Issuer
  (`templates/token-key-certificate.yaml`), with `rotationPolicy: Never`, so a
  renewal keeps the key.
- A follower region (`crossRegion.role: secondary`, from
  `SOVEREIGN_REGION_ROLE`) issues nothing. The parent's cross-region
  orchestrator copies the primary's Secret to it
  (`products/catalyst/bootstrap/api/internal/crossregion`, `CopiedSecrets`) in
  the same early phase that delivers the follower's database Secret, so its
  core never starts with a key of its own.
- The core reads the key once, when its pod starts (a subPath mount).
  bp-reloader rolls `harbor-core` in either region when `harbor-token-key`
  changes: its pod template carries
  `secret.reloader.stakater.com/reload: harbor-token-key`
  (`harbor.core.podAnnotations`).

Check: both regions' `harbor-token-key` have the same `tls.crt` fingerprint.
The first upgrade to this layout gives each region a new key once (as every
upgrade did before): a pull or push that holds a token of the old key is
refused, and its next attempt fetches a token of the new one. On a two-region
Sovereign installed before this layout, the follower's core waits after that
upgrade until the parent's next pass has copied the key (its steady-state
heal runs every 5 minutes).

### No single Pod on the pull path (SOV-138)

After the sovereignty cutover every node pulls its images only from this
registry, through three components: the front (`harbor-nginx`), the core
(`harbor-core`) and the registry (`harbor-registry` with `registryctl`). When
one of them runs a single Pod, the drain of its node (kured's reboot of a
patched kernel) takes the pull path away for the whole region: the
replacement Pod, and every other Pod moved off that node whose image its new
node does not hold, can pull only through the component that is gone.
Measured on a fresh two-region install: the drained node ran the single front
and was the only node that held its image; 14 of the 21 Pods moved off it
waited on the front.

- `harbor.nginx`, `harbor.core` and `harbor.registry` run `replicas: 2`, spread
  by `kubernetes.io/hostname` (`maxSkew: 1`, `whenUnsatisfiable:
  DoNotSchedule`, `nodeTaintsPolicy: Honor`, so a cordoned node does not count
  and a region of two schedulable nodes still places the replacement). The
  upstream chart adds each component's own `labelSelector`.
- `templates/pull-path-disruption-budgets.yaml` renders a PodDisruptionBudget
  per component, named like its Deployment, `minAvailable: 1`,
  `unhealthyPodEvictionPolicy: AlwaysAllow`, with the upstream selector
  (`release`, `app`, `component`). A drain evicts one copy and waits while the
  other is not Ready; a copy that is not Ready is evicted without waiting. A
  component at one copy gets no budget, because a budget of `minAvailable: 1`
  at one copy refuses every eviction (`scripts/check-budgets-allow-drain.py`).
- Two registry copies need storage they share. Slot 19 sets
  `persistence.imageChartStorage.type: s3`, and the registry mounts no volume
  claim. A render that keeps `type: filesystem` on a ReadWriteOnce claim sets
  `harbor.registry.replicas: 1`.
- The cluster DNS is on the same path (the components and every caller of the
  registry resolve through it); bp-kured holds k3s's CoreDNS at two copies with
  a budget of its own (`platform/kured/chart/templates/coredns-availability.yaml`).
- Kept single: Harbor's session store (Valkey, named `harbor-redis`), one StatefulSet with a ReadWriteOnce volume in
  the primary region that the other region reaches over the mesh (#5406); two
  unreplicated copies would split the sessions. `harbor-jobservice` and
  `harbor-portal` are not on the pull path and keep one copy.
- Cost, by the requests in `values.yaml`: 64 MiB (nginx), 256 MiB (core) and
  320 MiB (registry and registryctl) more per region.

Guarded by `tests/pull-path-availability.sh`.

### Proxy-cache integrity check (SOV-162)

A pull-through (proxy cache) project can hold a cached image index that answers
200 while a child it references answers `manifest unknown` (404), or a child's
config blob answers 404, although the upstream registry serves both. Every pull
of that image then fails, on every node that pulls it, until the cached
artifact is deleted; the next pull then fetches the image whole.

Why Harbor does not recover by itself (pinned upstream Harbor v2.16.0, chart
goharbor/harbor-helm 1.20.0; source at
<https://github.com/goharbor/harbor/tree/v2.16.0>):

- A pull by digest is served from the registry's own storage as soon as
  Harbor's database lists the artifact (`src/controller/proxy/controller.go`
  lines 172-180, `src/controller/proxy/local.go` lines 57-67); storage is not
  asked, and there is no fallback to upstream. A blob is served locally when
  storage answers that it exists (`local.go` lines 88-90). So a manifest or
  blob that storage has lost while the database still lists it stays broken.
- An index pulled by tag is served for 7 days from the cache of manifest lists
  (`controller.go` line 47, lines 199-224), whatever is left in storage, so the
  index keeps answering 200.
- Not the cause in this version: retention and the untagged clean-up of
  garbage collection. Every pull-through project gets a retention policy at
  creation (keep what was pulled in the last 7 days, daily;
  `src/server/v2.0/handler/project.go` lines 68 and 249-258,
  `src/pkg/retention/policy/models.go` lines 141-184), and garbage collection
  may delete untagged artifacts (`src/jobservice/job/impl/gc/garbage_collection.go`
  lines 557-600). Both list artifacts with the default filter, which leaves out
  a child that an index references (`src/pkg/artifact/dao/dao.go` lines 63-68;
  retention lists through the API, `src/pkg/clients/core/image.go` lines 24-32),
  and deleting a referenced child is refused (`src/controller/artifact/controller.go`
  lines 372-388). Neither removes a child while its tagged index stays. This
  chart sets no retention rule for a pull-through project, and the garbage
  collection it can schedule (below, SOV-623) never deletes untagged artifacts.

The check, `templates/proxy-cache-integrity.yaml` (values
`proxyCacheIntegrity`, on by default): the CronJob
`<release>-proxy-cache-integrity` runs one pass on `schedule` (default
`17 * * * *`, hourly; one pass at a time). A pass lists the projects with a
`registry_id` (pull-through) and, for every tagged artifact there that is an
image index, reads each referenced child manifest and its config blob through
harbor-core's `/v2` with a pull token of the admin account, the path every
pull takes.

- A 404 is a miss. The pass deletes that cached index (and a missed child that
  is still listed because it carries its own tag), writes a Kubernetes Event
  `ProxyCacheArtifactHealed` (type Warning) on the CronJob that names the
  index, its tags and what was missing, and adds one to
  `harbor_proxy_cache_integrity_healed_total`.
- Any other answer, or none, is a failed read: nothing is deleted for that
  index, `harbor_proxy_cache_integrity_read_failures_total` grows, and the
  pass's Job ends failed.
- A hosted project (no `registry_id`) is never listed, read or changed. Untagged
  indexes and single-platform images are not read.
- Metrics (Prometheus text): `harbor_proxy_cache_integrity_healed_total`,
  `..._missing_total`, `..._read_failures_total`, `..._indexes_checked`,
  `..._children_checked`, `..._last_pass_ok`,
  `..._last_pass_timestamp_seconds`. Each pass adds its counts to the totals in
  the ConfigMap `<release>-proxy-cache-integrity-metrics` (key `metrics.txt`)
  and writes it with server-side apply; when the earlier totals cannot be read
  (any error but NotFound) the pass leaves the ConfigMap as it is and its Job
  ends failed. The pass creates that ConfigMap; the
  chart does not render it, so an upgrade never resets the totals. The
  Deployment of the same name (busybox httpd) serves it on `metricsPort` (9090)
  at `/metrics.txt`, announced by the `prometheus.io/*` pod annotations; until
  the first pass the path answers 404. Under the default deny of
  bp-plane-isolation a scraper in another namespace needs an ingress allow to
  port 9090 of this pod; it belongs with the scraper's configuration. The check
  itself needs no network rule: it reaches harbor-core in its own namespace and
  the API server, which the namespace's policies allow.
- The CronJob's ServiceAccount may only create Events, create ConfigMaps, and
  read and patch the counters ConfigMap, in the release namespace.

On a two-region Sovereign both regions run the check against one database; a
deletion the other region already made answers 404 and counts nothing. Test:
`tests/proxy-cache-integrity.sh` runs the rendered script against stand-ins for
harbor-core and kubectl.

### Upgrade of an installed registry (INF-638)

An installation with Harbor 2.14 goes to 2.16.0 in one step: upstream supports
the direct step from 2.14.0 on. The first new core that starts migrates the
database (`schema_migrations` from 171 to 190). Projects, robots, rules and
artifact records stay; the images themselves lie in the object store and are not
touched. **The step is one way.** Upstream has no migration back, and an old core
does not start on the new schema (`no migration found for version 190`).

What the chart does before Helm changes anything (`templates/upgrade-guard.yaml`,
pre-upgrade hooks, only when the running version differs):

1. It asks CloudNativePG for one Backup of the registry's database and waits
   until its own status says `completed`. In every other case the upgrade ends
   there and the old release runs on: the backup failed (seen at once, the
   reason is in the Backup's `status.error`), it was not done within
   `upgradeBackup.timeoutSeconds`, or the database has no archive (then the
   render names the Cluster). The object is `<release>-before-<version>-r<revision>`
   with the label `catalyst.openova.io/before-harbor`. An attempt within 24 hours
   uses a completed one again, because the attempt before may have migrated the
   schema; an older one is left alone and a new one is made. Backups that failed
   stay as objects: delete them by that label when the cause is repaired.
2. It runs the new image of the session store once, on the node of the running
   store. Harbor opens a session for every request, so while the one store Pod is
   replaced the registry answers 503, also to pulls. After the cutover the nodes
   pull only from this registry; a node without the new image could not fetch it
   then. If the store's Pod moves to another node in just that moment, the fault
   is still possible: load the image on that node by hand.
3. Last, it writes the **record of the way back**: a ConfigMap in the registry's
   namespace with the name of the Backup. Its data name the Backup, the Cluster
   and the two versions. Its own `metadata.creationTimestamp` is the time to
   restore to: the backup had ended and no new core had started. It stays after a
   failed upgrade, and a second attempt does not touch it:
   `kubectl -n harbor get configmap -l catalyst.openova.io/before-harbor`.

An upgrade is seen by clients: **pulls and pushes answer 503 until the new store
is up**; a kubelet tries a pull again by itself. The store starts empty, in a
directory of its own on the same volume
(`persistence.persistentVolumeClaim.redis.subPath: valkey`): every signed-in
person signs in again, and a job that was queued is gone. The schedules (clean-up
by retention, garbage collection) are in the database; the job service puts the
missing ones back when it starts. Should it have started before the new store,
restart `harbor-jobservice` once.

**A green release does not say that the migration went well.** Kit slot 19
upgrades with `disableWait: true` and ignores a failed function test. Once the
hooks have passed, Helm hands over the new objects and the HelmRelease is Ready;
neither Helm nor Flux rolls back or tries again when the new core then fails. Look yourself:
`kubectl -n harbor rollout status deployment/harbor-core`, and the HelmRelease's
condition `TestSuccess`. While the new core fails, the old copies of
`harbor-core` stay, because a roll removes none before a new one is Ready; one
that restarts on the migrated schema does not come up again. What the new core
says in its log decides:

- The database was not reached: repair that. The kubelet starts the core again by
  itself, and it goes on with the migration.
- `Dirty database version N. Fix and force version.`: a migration failed half-way
  (`schema_migrations.dirty = true`). No start repairs that: take the way back.

Do not go back with `helm rollback` alone once the schema is migrated: old cores
stop with the message above.

**The way back is a restore to the recorded time.** It loses what the registry's
database recorded after it (projects, robots, rules, pushes), every session and
every queued job. The images of later pushes stay in the object store without a
record. After the cutover this registry is the only source of images and charts, so nothing
below may pull from it while it is down: steps 1 to 4 run while what is
left of the registry still answers, and step 6 takes the old chart from the
cluster. These steps have not been rehearsed on an installation.

1. Hold the release: `flux suspend helmrelease bp-harbor -n flux-system`. (A plain
   `kubectl patch` of `spec.suspend` is undone when Flux applies the kit again.)
2. See that these images are on the nodes (`crictl images` on the node; the
   kubelet removes unused ones only when the disk is nearly full):
   - on the node of `harbor-redis-0`: the old `redis-photon`;
   - on the nodes that ran them before the upgrade: the old `harbor-core`,
     `harbor-jobservice`, `registry-photon`, `harbor-registryctl`,
     `harbor-portal` and `nginx-photon`. One node that has them all is enough:
     cordon the others until the registry serves again.
   - on the node of the database's Pod: the PostgreSQL image and CloudNativePG's
     own. They are there, since that Pod runs from them.

   Fetch a missing one now while the registry still answers, or carry it over from
   another node or a machine with outside access (`ctr -n k8s.io images export`
   and `import`).
3. Create a second CloudNativePG Cluster from the backup, in the namespace of the
   first and never over it: the shared database holds other applications too. The
   recovery needs its target. **Without `recoveryTarget` it replays the archive to
   its end, the migration included.**

   ```yaml
   apiVersion: postgresql.cnpg.io/v1
   kind: Cluster
   metadata:
     name: harbor-before
     namespace: <namespace in the record>
   spec:
     instances: 1
     imageName: <spec.imageName of the Cluster in the record>
     storage: {size: <at least that Cluster's>}
     affinity:
       # The node of the running database's Pod: it holds both images.
       nodeSelector: {kubernetes.io/hostname: <node>}
     bootstrap:
       recovery:
         backup: {name: <backup in the record>}
         recoveryTarget:
           targetTime: "<metadata.creationTimestamp of the record>"
   ```

   PostgreSQL ends with `recovery ended before configured recovery target was
   reached` when the archive does not reach that time yet: run
   `select pg_switch_wal()` on the writing Cluster, wait for the segment, create
   the second Cluster again. If the archive has a gap after the backup, restore to
   the end of the backup itself: in place of `targetTime`,
   `targetImmediate: true` and `backupID: <status.backupId of the Backup>`.
4. In its Pod, check `select * from schema_migrations` in the database `registry`:
   171 and not dirty. If it says more, the record is of a later attempt: take the
   record before it. Then dump it: `pg_dump --format=custom registry`.
5. Scale `harbor-core` and `harbor-jobservice` to 0, in both regions of a shared
   database. From here on the registry is down. Load the dump on the writing
   Cluster with `pg_restore --clean --if-exists --create -d postgres`: that
   replaces the database `registry` as a whole, so nothing of the newer schema stays.
6. Go back to the revision that Helm keeps in the cluster, not to a chart from the
   registry: `helm history harbor -n flux-system` (Flux keeps the release in the
   HelmRelease's namespace), take the last revision with the old APP VERSION, then
   `helm rollback harbor <revision> -n flux-system`. The old store finds its own
   directory and starts.
7. When the registry serves again, set the old chart version of `bp-harbor` in the
   installation's Git repository, then
   `flux resume helmrelease bp-harbor -n flux-system`. Resumed earlier, Flux goes
   forward to the new version again. Uncordon the nodes.
8. Take the label `catalyst.openova.io/before-harbor` off the Backup, so that the
   next upgrade makes a new one, and delete the second Cluster.

**Two regions on one database** (the shared layout; two regions with a registry
each upgrade independently). Each region's release upgrades by itself, and the
first new core that starts, in either region, migrates for both: a lock in the
database lets one migrate, a second waits and finds the work done. So each region
takes a backup before its own upgrade, the first region of `shared-pg`, the second
of the follower `shared-pg-replica`, and the way back uses **the earlier of the two
records**: the later one may already hold the migration. Until the other region has
its new version too, its old cores go on with the connections they have, but one
that restarts does not come up: let both regions take the release at the same time.
A region that has no Cluster yet, because its database pair is not switched on, is
refused with both names: switch the pair on first. When Flux has used up its tries
by then, `flux reconcile helmrelease bp-harbor -n flux-system --reset` starts again.

`platform/harbor/tests/upgrade-filled-registry.sh` proves an upgrade on a real
registry: `fill` before it, `verify` after it.

### Pull-mirror policy

```json
{
  "name": "ghcr-openova-mirror",
  "src_registry": {
    "type": "harbor",
    "url": "https://ghcr.io",
    "credential": {
      "access_key": "",
      "access_secret": ""
    }
  },
  "trigger": {
    "type": "scheduled",
    "trigger_settings": {
      "cron": "0 */6 * * *"
    }
  },
  "filters": [
    {
      "type": "name",
      "value": "openova-io/**"
    }
  ],
  "enabled": true
}
```

---


## Retention and garbage collection (SOV-623)

`templates/registry-retention-cronjob.yaml` (values `registryRetention`, **off by
default**) keeps Harbor's own retention rules as desired state: the CronJob
`<release>-registry-retention` runs `sovereign-ops registry-retention`, which
writes only a difference and reads it back. A second run changes nothing; a rule
without an algorithm is repaired, and one removed by hand returns within the
hour. Harbor's scheduler then runs the retention at 01:00 UTC.

- **Kept:** what a release's bill of materials names, the tags in `keepTags`,
  every artifact without a tag, what was pulled in the last 90 or pushed in the
  last 30 days, and the 20 newest builds of each repository (signatures and
  attestations take no place). Repositories in `excludeRepositories` are never
  touched.
- **Never governed:** a pull-through project. The render refuses one by its
  declaration or name, the command by its upstream registry in Harbor, before it
  writes anything.
- **An image in use can be deleted.** Harbor does not know the digests that run.
  One that no release's bill names goes, also while it runs, when it was pushed
  over 30 days ago, last pulled over 90 days ago and is not among the newest 20
  builds. A deleted tag does not come back.
- **A failed run leaves no old list behind.** Harbor would go on deleting by the
  last rules it holds, so a run that fails or is cut removes the rules this
  command wrote; the next good run writes them again.
- **The garbage collection is its own switch**, `registryRetention.collection`,
  off by default and not switched on by the retention. A registry's proxy cache is
  never touched, and the collection cannot keep to that: it works on the whole
  registry and also frees unreferenced layers inside the proxy caches. Without
  it, the layers of deleted images stay on the disk.
- **Before switching on:** set `harbor.registry.upload_purging` to `enabled: true`,
  `age: 24h`, `dryrun: false` (the registry then removes uploads unfinished for a
  day), name `projects` and `releaseBills`, make a dry run of the retention in
  Harbor and compare it with the digests and chart versions that run.
- **Switching off** (`enabled: false`) removes the rules this command wrote, and
  the collection schedule if it had set one, by a Job before the upgrade; if that
  Job fails, so does the upgrade. Rules without this command's mark stay. A
  project taken out of `projects` loses its rules with the next run. The Job
  cannot do it for a suspended CronJob, an uninstalled release or a Harbor that does
  not answer: delete the rules in Harbor then. A run that starts and ends
  between that Job and the removal of the CronJob writes them again: look once
  after switching off.

Test: `chart/tests/registry-retention.sh`.

## Security Scanning

### Trivy Integration

| Scan Type | Trigger |
|-----------|---------|
| On push | Automatic when image pushed |
| Scheduled | Daily full scan |
| Manual | On-demand via UI/API |

### Scan Policy

| Severity | Action |
|----------|--------|
| Critical | Block pull |
| High | Allow (configurable) |
| Medium | Allow |
| Low | Allow |

---

## Kyverno Policies

### Require Harbor Images

```yaml
apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: require-harbor-images
spec:
  validationFailureAction: Enforce
  rules:
    - name: require-harbor-registry
      match:
        any:
          - resources:
              kinds:
                - Pod
      validate:
        message: "Images must be pulled from Harbor registry"
        pattern:
          spec:
            containers:
              - image: "harbor.<location-code>.<sovereign-domain>/*"
```

---

## Resource Requirements

| Component | CPU | Memory |
|-----------|-----|--------|
| Harbor Core | 0.5 | 512Mi |
| Registry | 0.5 | 512Mi |
| Database | 0.5 | 512Mi |
| Valkey | 0.25 | 256Mi |
| Trivy | 0.5 | 1Gi |
| **Total** | **2.25** | **2.75Gi** |

---

## Backup Strategy

The registry's database (projects, robots, rules, configuration, artifact
records) is backed up by CloudNativePG to the Sovereign's object store: the
write-ahead log all the time and a base backup every day, kept 30 days
(`templates/_cnpg-backup.tpl`; on the shared database
`platform/postgres/chart/templates/backup.yaml`), and one more before every
upgrade of Harbor (above). The images lie in the object store itself.

---

## Consequences

**Positive:**
- Complete control over image lifecycle.
- Built-in vulnerability scanning (Trivy on ingest).
- Per-cluster mirror = no cross-region pull traffic; each cluster is an independent failure domain.
- Air-gap ready (one-time import works the same way as ongoing pull-mirror).
- Audit trail for compliance.

**Negative:**
- Resource overhead (~3GB RAM)
- Operational responsibility
- Backup requirements (the database: CloudNativePG; the images: the object store)

---

*Part of [OpenOva](https://openova.io)*
