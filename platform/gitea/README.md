# Gitea

Per-Sovereign Git server for Catalyst. Hosts the public Blueprint catalog mirror, Org-private Blueprints, and per-Environment Gitea repos.

**Status:** Accepted | **Updated:** 2026-04-27

> **Catalyst role:** Per-Sovereign supporting service in the Catalyst control plane (one Gitea per Sovereign on the management cluster). See [`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md) §2.3 and [`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md) §3.

---

## Overview

Gitea provides self-hosted Git with CI/CD capabilities:
- Internal Git repository hosting (per-Sovereign).
- Gitea Actions (GitHub Actions compatible).
- HA via intra-cluster replicas (not cross-region mirror — see Multi-Region section below).
- CNPG PostgreSQL backend.

---

## Architecture

```mermaid
flowchart TB
    subgraph Gitea["Gitea"]
        Web[Web UI]
        Git[Git Server]
        Actions[Gitea Actions]
    end

    subgraph Backend["Backend"]
        CNPG[CNPG Postgres]
        SeaweedFS[SeaweedFS Storage]
    end

    subgraph Integrations
        Flux[Flux CD]
        Console[Catalyst console]
    end

    Web --> CNPG
    Git --> CNPG
    Actions --> SeaweedFS
    Flux -->|"Clone"| Git
    Console -->|"Discover"| Git
```

---

## Multi-Region Strategy

Catalyst runs **one Gitea per Sovereign** on the management cluster. Cross-region resilience comes from intra-cluster HA (multiple replicas + CNPG primary-replica), not cross-region bidirectional mirror.

```mermaid
flowchart TB
    subgraph Mgt["Management cluster (per Sovereign)"]
        G[Gitea — N replicas, HA]
        PG[CNPG primary]
        PGR[CNPG read-replica]
        G --> PG
        PG -.->|"WAL streaming"| PGR
    end

    subgraph Region1["Workload region 1"]
        F1[Per-vcluster Flux]
    end

    subgraph Region2["Workload region 2"]
        F2[Per-vcluster Flux]
    end

    G --> F1
    G --> F2
```

**Why not cross-region bidirectional mirror?**
- Single source of truth simplifies the merge story (the Sovereign-wide Catalyst console writes once, all Flux instances pull from one place).
- Bidirectional mirror would create write-conflict semantics that complicate EnvironmentPolicy enforcement (which requires PR approvals to be authoritative on the destination repo).
- Workload region failures don't affect Gitea — Flux is read-mostly during outages and the management cluster is the primary failure domain to harden.

If the Sovereign needs Gitea continuity across a full management-cluster failure, the relevant pattern is a DR replica of the management cluster — not Gitea mirroring inside one Sovereign.

---

## Configuration

### Gitea Deployment

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: gitea
  namespace: gitea
spec:
  replicas: 1
  template:
    spec:
      containers:
        - name: gitea
          image: gitea/gitea:<pinned-version>
          env:
            - name: GITEA__database__DB_TYPE
              value: postgres
            - name: GITEA__database__HOST
              value: gitea-postgres-rw.databases.svc:5432
            - name: GITEA__storage__STORAGE_TYPE
              value: seaweedfs
            - name: GITEA__storage__SEAWEEDFS_ENDPOINT
              value: seaweedfs.storage.svc:8333
```

### Mirror Configuration

```yaml
# app.ini
[mirror]
ENABLED = true
DISABLE_NEW_PULL = false
DISABLE_NEW_PUSH = false
DEFAULT_INTERVAL = 1m
```

A push mirror to a follower region forces: without a check it would replace whatever the follower holds. The Git server therefore asks the follower first (`chart/templates/mirror-hooks.yaml`). When the follower holds a commit this server lacks, nothing is pushed, and the mirror's last error and the log of the organization-controller name the ref and the commit. Bring the commit to the writer, or remove it on the follower; the follower reconcile asks for the push again at each pass (every ten minutes by default), so the mirror then resumes by itself.

---

## Who makes an organization

The platform alone: its account `gitea_admin` makes every organization on the Git server. Five programs act as that account: the controllers and catalyst-api, the Job `platform-repos` (the platform's own organization), the CronJob `mirror-backfill` (each organization a follower region lacks) and the hook Job `catalog-sovereign-repo-bootstrap` of bp-catalyst-platform (the catalog's organization). `admin.DISABLE_REGULAR_ORG_CREATION` (`chart/values.yaml`) refuses it to every other account. A person works in the repositories he has been given. Only a member of the group `sso.adminGroup` is an administrator of the Git server too, and Gitea does not bind an administrator by this key.

Two of them still sign in with the account's password, which they mount from the Secret `gitea-admin-secret`: the Job `platform-repos` and the CronJob `mirror-backfill`. The others hold a token in their own region (`catalyst-gitea-token`, which a hook of bp-catalyst-platform makes with that password); toward a follower region, whose Git server does not know that token, the controllers and catalyst-api use the password too. The CronJob `git-bundle` reads the repositories with the same password and makes no organization.

Every Secret that a workload of this chart uses in the kit has an entry in the exception register (`scripts/secret-guard-baselines/secret-object-register.yaml` and its copy in catalyst-api). The guard `secret-register` (`tools/guards`) reads the rendered chart and is red, naming the chart and the Secret, when an entry is missing.

---

## Gitea Actions

GitHub Actions compatible CI/CD:

```yaml
# .gitea/workflows/ci.yaml
name: CI
on:
  push:
    branches: [main]

jobs:
  build:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - name: Build
        run: make build
      - name: Test
        run: make test
```

### Actions Runner

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: gitea-runner
  namespace: gitea
spec:
  replicas: 2
  template:
    spec:
      containers:
        - name: runner
          image: gitea/act_runner:latest
          env:
            - name: GITEA_INSTANCE_URL
              value: https://gitea.<location-code>.<sovereign-domain>
            - name: GITEA_RUNNER_REGISTRATION_TOKEN
              valueFrom:
                secretKeyRef:
                  name: gitea-runner-token
                  key: token
```

---

## Integration Points

| Integration | Purpose |
|-------------|---------|
| Flux CD | GitOps source repository |
| Catalyst console | Repository discovery, templates |
| External Secrets | Token management |
| CNPG | PostgreSQL database |
| SeaweedFS | LFS and Actions storage |

### Products that connect to the Git server

A Blueprint declares its client at the Git server in one ConfigMap (label
`git.openova.io/app-registration`), and the organization-controller registers it
in every region: [`docs/RUNBOOKS.md`](../../docs/RUNBOOKS.md) §3.4b. A registration
the platform keeps ends in `(<namespace>/<declaration>/<account>)`. An application
without that ending is never changed by the platform. The declared scopes do not
limit the product: at the shipped version a consent gives it the person's whole
right.

---

## Backup

Gitea data is backed up via:
- CNPG for PostgreSQL (WAL streaming to async standby; backed up via Velero to SeaweedFS + cloud archival).
- SeaweedFS replication for LFS/Actions storage.
- Velero scheduled backups of the gitea namespace.

---

*Part of [OpenOva](https://openova.io)*
