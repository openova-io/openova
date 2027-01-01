# Gitea

Per-Sovereign Git server for Catalyst. Hosts the public Blueprint catalog mirror, Org-private Blueprints, and per-Environment Gitea repos.

**Status:** Accepted | **Updated:** 2026-04-27

> **Catalyst role:** Per-Sovereign supporting service in the Catalyst control plane (one Gitea per Sovereign on the management cluster). See [`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md) §2.3 and [`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md) §3.

---

## Overview

Gitea provides self-hosted Git with CI/CD capabilities:
- Internal Git repository hosting (per-Sovereign).
- Gitea Actions (runs GitHub Actions workflow files), off by default.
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
    Actions --> CNPG
    Git -->|"LFS"| SeaweedFS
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

A push mirror to a follower region forces: without a check it would replace whatever the follower holds. The Git server therefore asks the follower first (`chart/templates/mirror-hooks.yaml`). When the follower holds a commit this server lacks, nothing is pushed, and the mirror's last error and the log of the organization-controller name the ref and the commit. Bring the commit to the writer, or remove it on the follower; the follower reconcile asks for the push again at each pass (every ten minutes by default), so the mirror then resumes by itself. Which of the two is right is the sovereign-admin's to decide ([ADR-0059](../../docs/adr/0059-a-git-mirror-asks-before-it-pushes.md)).

---

## Who makes an organization

The platform alone: its account `gitea_admin` makes every organization on the Git server. Five programs act as that account: the controllers and catalyst-api, the Job `platform-repos` (the platform's own organization), the CronJob `mirror-backfill` (each organization a follower region lacks) and the hook Job `catalog-sovereign-repo-bootstrap` of bp-catalyst-platform (the catalog's organization). `admin.DISABLE_REGULAR_ORG_CREATION` (`chart/values.yaml`) refuses it to every other account. A person works in the repositories he has been given. Only a member of the group `sso.adminGroup` is an administrator of the Git server too, and Gitea does not bind an administrator by this key.

Two of them still sign in with the account's password, which they mount from the Secret `gitea-admin-secret`: the Job `platform-repos` and the CronJob `mirror-backfill`. The others hold a token in their own region (`catalyst-gitea-token`, which a hook of bp-catalyst-platform makes with that password); toward a follower region, whose Git server does not know that token, the controllers and catalyst-api use the password too. The CronJob `git-bundle` reads the repositories with the same password and makes no organization.

Every Secret that a workload of this chart uses in the kit has an entry in the exception register (`scripts/secret-guard-baselines/secret-object-register.yaml` and its copy in catalyst-api). The guard `secret-register` (`tools/guards`) reads the rendered chart and is red, naming the chart and the Secret, when an entry is missing.

---

## Gitea Actions

Gitea Actions runs workflow files written for GitHub Actions. It is the engine of the delivery pipeline of [ADR-0064](../../docs/adr/0064-the-delivery-pipeline-runs-as-gitea-actions-jobs-each-a-pod-on-kubernetes.md). One setting switches it, and it is **off by default**:

```yaml
gitea:
  gitea:
    config:
      actions:
        ENABLED: true
```

With it on, a push of this file queues the job `build`:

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
```

- **This chart installs no runner.** A job stays in the state "Waiting" until a Gitea Runner that serves its label is registered. The runner is a Blueprint of its own.
- **The chart writes the `false` into `app.ini`.** Gitea's own default is on, so leaving the key out does not switch Actions off.
- **Only `.gitea/workflows` is read** (`WORKFLOW_DIRS`). The files a mirrored GitHub repository keeps in `.github/workflows` start nothing.
- **Set it when Gitea is installed.** A repository that was made while Actions was off does not get Actions when the setting changes. Switch it on for that repository: in its settings, or with `PATCH /api/v1/repos/<owner>/<repository>` and `{"has_actions": true}`.
- **Switching it off** hides Actions and queues nothing new. The runs that exist stay in the database.
- **With follower regions**, switch it on in the writer region only: a push mirror's push into a follower counts as a push there, so the follower would queue the same jobs again.
- By default logs and artifacts lie on the `/data` volume, beside the repositories. Size `gitea.persistence.size` for them.

### Actions Runner

The runner is a Blueprint of its own, [`platform/gitea-runner`](../gitea-runner/README.md)
([ADR-0064](../../docs/adr/0064-the-delivery-pipeline-runs-as-gitea-actions-jobs-each-a-pod-on-kubernetes.md)):
each job gets a Pod of its own, and the registration token is a mounted file.

---

## Integration Points

| Integration | Purpose |
|-------------|---------|
| Flux CD | GitOps source repository |
| Catalyst console | Repository discovery, templates |
| External Secrets | Token management |
| CNPG | PostgreSQL database |
| SeaweedFS | LFS storage |

### Products that connect to the Git server

A Blueprint declares its client at the Git server in one ConfigMap (label
`git.openova.io/app-registration`), and the organization-controller registers it
in every region, once for each person of the Organization, so that one person's
grant can be ended alone: [`docs/RUNBOOKS.md`](../../docs/RUNBOOKS.md) §3.4b. A
registration the platform keeps ends in
`(<namespace>/<declaration>/<account>/<person>)`. One named `Disconnected:` keeps a
request to disconnect until every region has carried it out. An application of
neither kind is never changed by the platform. The declared scopes do not
limit the product: at the shipped version a consent gives it the person's whole
right.

### The people of an Organization

The organization-controller makes the people of each Organization
(`spec.owners`) members of its Gitea organization, in one team per kind of role,
and creates the repository `work` for their code, issues and pull requests. Who
leaves the Organization is a member of nothing. The repository of the desired
state, `catalyst-tenant`, stays closed to people. Issues and pull requests are
not copied to a second region, only the repositories are. Rights, conditions and
steps: [`docs/RUNBOOKS.md`](../../docs/RUNBOOKS.md) §3.4c.

---

## Backup

Gitea data is backed up via:
- CNPG for PostgreSQL (WAL streaming to async standby; backed up via Velero to SeaweedFS + cloud archival).
- SeaweedFS replication for LFS storage.
- Velero scheduled backups of the gitea namespace.

---

*Part of [OpenOva](https://openova.io)*
