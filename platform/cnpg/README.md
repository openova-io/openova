# CNPG (CloudNative PostgreSQL)

Production-grade PostgreSQL operator. **Application Blueprint** (see [`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md) §4.1 — Data services). Used by Organizations that want managed Postgres; also the underlying engine for FerretDB (MongoDB-compatible) and Gitea metadata. Replication via WAL streaming to async standby (Application-tier choice).

**Status:** Accepted | **Updated:** 2026-04-27

---

## Overview

CloudNative PostgreSQL (CNPG) provides production-grade PostgreSQL with:
- Kubernetes-native operator
- WAL streaming for multi-region DR
- Automated backups to SeaweedFS/S3
- High availability with automatic failover

---

## Architecture

### Single Region

```mermaid
flowchart TB
    subgraph Cluster["CNPG Cluster"]
        Primary[Primary]
        Replica1[Replica 1]
        Replica2[Replica 2]
    end

    subgraph Backup["Backup"]
        SeaweedFS[SeaweedFS]
    end

    Primary -->|"WAL Stream"| Replica1
    Primary -->|"WAL Stream"| Replica2
    Primary -->|"WAL Archive"| SeaweedFS
```

### Multi-Region DR

```mermaid
flowchart TB
    subgraph Region1["Region 1 (Primary)"]
        PG1[CNPG Primary]
    end

    subgraph Region2["Region 2 (DR)"]
        PG2[CNPG Standby]
    end

    subgraph Backup["Backup"]
        SeaweedFS[SeaweedFS]
    end

    PG1 -->|"WAL Streaming"| PG2
    PG1 -->|"WAL Archive"| SeaweedFS
    PG2 -->|"WAL Restore"| SeaweedFS
```

---

## Configuration

### Cluster Definition

```yaml
apiVersion: postgresql.cnpg.io/v1
kind: Cluster
metadata:
  name: <org>-postgres
  namespace: databases
spec:
  instances: 3

  postgresql:
    parameters:
      max_connections: "200"
      shared_buffers: 256MB

  storage:
    size: 10Gi
    storageClass: <storage-class>

  # The archiver's S3 client sends a checksum only where the operation demands one:
  # some S3-compatible stores refuse every upload that carries it.
  env:
    - name: AWS_REQUEST_CHECKSUM_CALCULATION
      value: when_required
    - name: AWS_RESPONSE_CHECKSUM_VALIDATION
      value: when_required

  # An instance reads the login of the store when it starts. One that starts before the
  # Secret is there never archives, so it waits for it: kubelet mounts the volume only
  # when the Secret and the key exist. Mount a key that is not the secret itself.
  projectedVolumeTemplate:
    sources:
      - secret:
          name: seaweedfs-credentials
          items:
            - key: region
              path: archive-login/region

  backup:
    barmanObjectStore:
      destinationPath: s3://cnpg-backups/<org>
      endpointURL: http://seaweedfs.storage.svc:8333
      s3Credentials:
        accessKeyId:
          name: seaweedfs-credentials
          key: access-key
        secretAccessKey:
          name: seaweedfs-credentials
          key: secret-key
      wal:
        compression: gzip
    retentionPolicy: "30d"

  monitoring:
    enablePodMonitor: true
```

### DR Replica (Region 2)

```yaml
apiVersion: postgresql.cnpg.io/v1
kind: Cluster
metadata:
  name: <org>-postgres-dr
  namespace: databases
spec:
  instances: 1

  replica:
    enabled: true
    source: <org>-postgres

  externalClusters:
    - name: <org>-postgres
      connectionParameters:
        host: postgres.<env>.<sovereign-domain>
        user: streaming_replica
      password:
        name: pg-replica-credentials
        key: password
```

---

## Backup Strategy

Every database cluster the platform installs has a WAL archive and a daily base
backup in the Sovereign's object store, below
`database/<region>/<namespace>/<archive>/`, kept 30 days.

- **An archive belongs to one life of a database, not to its name.** The chart
  keeps the archive name of the Cluster that stands; a Cluster made new gets
  `<cluster>-<UTC time>`. The operator refuses a non-empty archive for a new data
  directory, so a fixed name would stop the archive of a database made again.
- The ConfigMap `<cluster>-archives` lists the archives of all lives of a
  database and stays when the Cluster or its release is removed.
- The admission rule `database-archive-name` refuses a change of the archive name
  of a running database, unless it does not archive and the name is a later one.
- The alerts `DatabaseArchiveFailing` and `DatabaseArchiveWaiting` report a
  database that does not archive: `docs/RUNBOOKS.md`, "A database does not archive".
- The guard `tools/guards/cmd/cnpg-backup` stops a change that leaves a database of
  the kit without its archive. It judges the kit as one region and as each of two
  regions with the database pair on, and fails when a half of a pair is missing there.
- A database that never archived takes the setting with an upgrade of its release:
  while it does not archive, its primary restarts in place. A switchover would wait
  for an upload that the old primary cannot do.
- The databases that an Organization orders are not covered yet.

### Change the database image

Name the version and its digest (`<version>@sha256:<digest>`), never a floating
tag. For a Cluster with one instance the operator deletes the Pod first and does
not pull the new image before. After the cutover the nodes take images from the
Sovereign's own registry, and that registry can stand on the database that just
stopped: then the image cannot come.

A node that holds the digest under any tag of the same repository starts it
without a pull. So before an upgrade that changes the digest, on a Sovereign that
runs, read which nodes hold it:

```
kubectl get nodes -o json | jq -r '.items[] | .metadata.name + " " + ([.status.images[].names[] | select(contains("<digest>"))] | first // "missing")'
```

(The kubelet lists its 50 largest images, so `missing` can be wrong, never the
other way.) On each node that misses it, run a Pod with the new image while the
registry still answers, then upgrade.

| Type | Schedule | Retention |
|------|----------|-----------|
| WAL Archive | Continuous | 7 days |
| Base Backup | Daily 2 AM | 30 days |
| Point-in-Time | On-demand | Per backup |

### Scheduled Backup

```yaml
apiVersion: postgresql.cnpg.io/v1
kind: ScheduledBackup
metadata:
  name: <org>-daily-backup
  namespace: databases
spec:
  schedule: "0 2 * * *"
  backupOwnerReference: self
  cluster:
    name: <org>-postgres
```

---

## Failover

### Automatic (Within Region)

CNPG automatically promotes replicas when primary fails.

The operator does this, and it also names the standby that confirms a
synchronous write. It runs with two replicas on two machines, one acting (it
holds the lease) and one ready to take over, so a lost machine does not leave
the databases without an operator. Until a region's second machine has joined,
one replica acts and the second waits for that machine; the release is Ready
with the one. The number is
`cloudnative-pg.replicaCount`: 1 in the chart, and in kit slot 16 the kit key
`CNPG_OPERATORS`, which the provider modules write as 2 for a region
with at least two machines that take workloads and as 1 for a single machine.
An installation from before the key keeps one replica until a sovereign-admin
sets it to 2 (`PUT /api/v1/sovereign/kit-keys/CNPG_OPERATORS`).

### Manual (Cross-Region)

```bash
# Promote DR cluster
kubectl cnpg promote <org>-postgres-dr -n databases
```

---

## Monitoring

| Metric | Description |
|--------|-------------|
| `cnpg_pg_replication_lag` | Replication lag in seconds |
| `cnpg_pg_database_size_bytes` | Database size |
| `cnpg_pg_stat_activity_count` | Active connections |

---

## PgBouncer Integration

Connection pooling with PgBouncer:

```yaml
apiVersion: postgresql.cnpg.io/v1
kind: Pooler
metadata:
  name: <org>-pooler
  namespace: databases
spec:
  cluster:
    name: <org>-postgres
  instances: 2
  type: rw
  pgbouncer:
    poolMode: transaction
    parameters:
      max_client_conn: "1000"
      default_pool_size: "20"
```

## Webhook caBundle integrity (G64, #4322)

The platform (`cnpg-system`) install owns the cluster-singleton admission
webhooks (`cnpg-{mutating,validating}-webhook-configuration`). Upstream CNPG
(bug [#9817](https://github.com/cloudnative-pg/cloudnative-pg/issues/9817), fix
PR #9819 unmerged) injects the **serving leaf** (`cnpg-webhook-cert` `tls.crt`,
`CA:FALSE`) into the webhook `caBundle` instead of the CA
(`cnpg-ca-secret` `ca.crt`, `CA:TRUE`), and re-asserts it on an hourly tick.
When the served leaf rotates and diverges from the stale caBundle-leaf, the
apiserver fails `x509: certificate signed by unknown authority` and **every
`postgresql.cnpg.io/v1.Cluster` create/patch is rejected cluster-wide**.

This chart fixes it durably (webhook-FULL platform install only — per-Org
webhook-LESS installs skip all of it):

- `cloudnative-pg.config.data.MANAGE_WEBHOOK_CONFIGURATIONS: "false"` — stops the
  operator injecting (corrupting) the caBundle at the source (upstream
  `operator_conf` opt-out for GitOps-managed CA injection; independent of
  serving-cert/CA generation).
- `templates/webhook-cabundle-reasserter.yaml` — the GitOps-side CA injector: a
  post-install/upgrade hook Job + a 10-minute CronJob that read
  `cnpg-ca-secret` `ca.crt` (validated `CA:TRUE`) and write it into both webhook
  configs. The CronJob self-heals any residual re-corruption within minutes.
- `webhook-gate-hook.yaml` asserts the caBundle is a **CA** (`CA:TRUE`), not
  merely non-empty.

Diagnose a recurrence:

```bash
kubectl get validatingwebhookconfiguration cnpg-validating-webhook-configuration \
  -o jsonpath='{.webhooks[0].clientConfig.caBundle}' | base64 -d \
  | openssl x509 -noout -subject -ext basicConstraints     # must be CA:TRUE / CN=cnpg-ca-secret
kubectl -n cnpg-system get cronjob,job -l catalyst.openova.io/component=webhook-cabundle-reasserter
```

---

*Part of [OpenOva](https://openova.io)*
