# Valkey

Redis-compatible in-memory cache. **Application Blueprint** (see [`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md) §4.1 — Data services).

> **Important: Valkey is NOT a Catalyst control-plane component.** The Catalyst control plane uses NATS JetStream KV for its own pub/sub + KV needs (see [`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md) §5 and [`docs/GLOSSARY.md`](../../docs/GLOSSARY.md) — `event-spine`). Valkey is purely an Application-tier cache for Apps that want Redis-compatible caching. The same upstream technology can serve in multiple categories (per [`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md) §3 — Tech stack by layer) — Valkey is on the Application side of that split.

**What this Blueprint runs:** one server in one region, without a replica and without failover. The sections below on more than one server, on several regions and on REPLICAOF describe what Valkey itself can do (see [`docs/SRE.md`](../../docs/SRE.md) §2.5); the chart sets up none of it.

**Status:** Accepted | **Updated:** 2026-04-27

---

## Overview

Valkey provides in-memory caching for sessions, rate limiting, and ephemeral data with multi-region replication support.

As an OSS support provider, OpenOva requires truly open-source components:
- **Redis OSS**: RSALv2 + SSPL license (since March 2024) - not open source
- **Dragonfly**: BSL 1.1 license - not open source
- **Valkey**: BSD-3 license - truly open source

---

## Why Valkey

| Factor | Valkey |
|--------|--------|
| **License** | BSD-3 (truly open source) |
| **Governance** | Linux Foundation |
| **Backing** | AWS, Google, Oracle, Ericsson, Snap |
| **Origin** | Fork of Redis 7.2.4 |
| **Compatibility** | 100% Redis API compatible |
| **DR Strategy** | REPLICAOF (same as Redis) |

---

## Architecture

### Single Region

```mermaid
flowchart TB
    subgraph Cluster["Valkey Cluster"]
        VK1[Valkey 1]
        VK2[Valkey 2]
        VK3[Valkey 3]
    end

    App[Applications] --> VK1
    App --> VK2
    App --> VK3
```

### Multi-Region DR

```mermaid
flowchart TB
    subgraph Region1["Region 1 (Primary)"]
        VK1[Valkey Primary]
    end

    subgraph Region2["Region 2 (DR)"]
        VK2[Valkey Replica]
    end

    VK1 -->|"REPLICAOF"| VK2
    App1[Apps R1] --> VK1
    App2[Apps R2] --> VK2
```

---

## DR Strategy: REPLICAOF

Valkey supports Redis REPLICAOF for async replication:

```bash
# On DR region Valkey
REPLICAOF valkey.<env>.<sovereign-domain> 6379

# Promote DR to primary (failover)
REPLICAOF NO ONE
```

| Aspect | Value |
|--------|-------|
| Replication | Asynchronous |
| Lag | Milliseconds to seconds |
| Consistency | Eventual |
| Failover | Manual promotion |

---

## Configuration

### Primary Region

```yaml
apiVersion: apps/v1
kind: StatefulSet
metadata:
  name: valkey
  namespace: databases
spec:
  replicas: 1
  template:
    spec:
      containers:
        - name: valkey
          image: valkey/valkey:8-alpine
          args:
            - --requirepass
            - $(VALKEY_PASSWORD)
            - --maxmemory
            - 2gb
          ports:
            - containerPort: 6379
          env:
            - name: VALKEY_PASSWORD
              valueFrom:
                secretKeyRef:
                  name: valkey-credentials
                  key: password
```

### DR Region (Replica)

```yaml
apiVersion: apps/v1
kind: StatefulSet
metadata:
  name: valkey
  namespace: databases
spec:
  replicas: 1
  template:
    spec:
      containers:
        - name: valkey
          image: valkey/valkey:8-alpine
          args:
            - --requirepass
            - $(VALKEY_PASSWORD)
            - --maxmemory
            - 2gb
            - --replicaof
            - valkey.<env>.<sovereign-domain>
            - "6379"
            - --masterauth
            - $(MASTER_PASSWORD)
```

---

## Network posture (who may reach 6379)

Since chart **1.1.5** (#5487) the rendered NetworkPolicy scopes ingress to the
declared consumers instead of admitting the whole cluster:

| Source | Admitted on 6379 | Why |
|--------|------------------|-----|
| ns `org-services` | yes | the `auth`, `gateway` and `notification` Deployments read `VALKEY_ADDR` |
| ns `newapi` | yes | `REDIS_CONN_STRING` + the slot-17 `keyspaces[]` Context |
| ns `notification` | yes | the quota counters of the notice service (ADR-0044) |
| Pods in ns `valkey` labelled `valkey-client: "true"` | yes | upstream client-label seam |
| valkey's own Pods | yes | primary ↔ replica replication |
| everything else | no | — |

The lever is `valkey.networkPolicy.allowExternal: false`. Leaving it at the
upstream default (`true`) renders an ingress rule with **no `from:`**, which in
Kubernetes admits every Pod in the cluster and — because policies are unioned —
also cancels bp-plane-isolation's `valkey-default-deny`. `tests/networkpolicy-ingress-scope.sh`
fails the build if that regresses.

Password auth remains **off** by default (TBD-V12 #2003): bp-newapi's default
connection string is passwordless, so isolation is carried by the network
policy above. An operator enabling `valkey.auth.enabled: true` must also set
`orgServices.valkey.auth.enabled: true` on bp-catalyst-platform so the auth +
gateway Deployments consume the mirrored password (#5487).

Adding a consumer means editing **both** `valkey.networkPolicy.extraIngress`
here and the `valkey` component's `allowIngressFrom` list in
`platform/plane-isolation/chart/values.yaml`.

---

## Use Cases

| Use Case | TTL | Eviction | DR Needed |
|----------|-----|----------|-----------|
| Session cache | 24h | LRU | Yes |
| Rate limiting | 1m | Fixed | No (local) |
| API cache | 5m | LRU | Optional |
| Feature flags | 1m | LRU | Yes |

---

## Monitoring

| Metric | Description |
|--------|-------------|
| `valkey_connected_replicas` | Number of connected replicas |
| `valkey_replication_lag` | Replication lag in bytes |
| `valkey_used_memory` | Memory usage |
| `valkey_commands_processed_total` | Total commands processed |

---

## Migration from Redis/Dragonfly

Valkey is a drop-in replacement:

1. **No application changes** - Same Redis protocol
2. **Same client libraries** - Redis clients work unchanged
3. **Same commands** - Full Redis command compatibility
4. **Same REPLICAOF** - Identical DR pattern

---

*Part of [OpenOva](https://openova.io)*
