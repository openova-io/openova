# ExternalDNS

DNS synchronization (registers/deletes records via the PowerDNS REST API and external cloud DNS APIs where applicable). Per-host-cluster infrastructure (see [`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md) §3.1) — runs on every host cluster, primarily on the DMZ block. PowerDNS (see [`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md)) is the authoritative server for every Sovereign zone; ExternalDNS uses the `webhook` provider (`external-dns-pdns`) to write A/AAAA/CNAME records into PowerDNS. Health-checked geo-failover lives in PowerDNS lua-records — see [`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md).

**Status:** Accepted | **Updated:** 2026-04-27

---

## Overview

ExternalDNS synchronizes the names of Kubernetes Services and HTTPRoutes with DNS providers, enabling automatic DNS record management.

**Whose names it publishes.** It reads two kinds, `Service` and `HTTPRoute` (`external-dns.sources` in `chart/values.yaml`), and an admission rule of `platform/kyverno-policies` says for each who owns a name: `route-host-ownership` for the hosts of a route, `dns-name-ownership` for the names in the annotations `external-dns.alpha.kubernetes.io/hostname` and `internal-hostname`. An Organization's names lie below its own zone, and the platform's names are stated in the platform's namespaces alone. A further source is added only together with a rule that holds its names.

---

## Architecture

```mermaid
flowchart TB
    subgraph K8s["Kubernetes"]
        GW[Gateway API]
        Svc[Services]
        ExtDNS[ExternalDNS]
    end

    subgraph DNS["DNS Providers"]
        PDNS[PowerDNS<br>(authoritative — every Sovereign zone)]
        CF[Cloudflare]
        R53[Route53]
        HDNS[Hetzner DNS]
    end

    GW --> ExtDNS
    Svc --> ExtDNS
    ExtDNS --> PDNS
    ExtDNS --> CF
    ExtDNS --> R53
    ExtDNS --> HDNS
```

---

## Supported DNS Providers

| Provider | Availability |
|----------|--------------|
| PowerDNS (webhook) | Always — authoritative for every Sovereign zone |
| Cloudflare | Always |
| Hetzner DNS | Legacy (only if the deprecated Hetzner substrate is used) |
| AWS Route53 | If AWS chosen |
| GCP Cloud DNS | If GCP chosen |
| Azure DNS | If Azure chosen |

---

## Configuration

### ExternalDNS Deployment

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: external-dns
  namespace: external-dns
spec:
  template:
    spec:
      containers:
        - name: external-dns
          image: registry.k8s.io/external-dns/external-dns:v0.14.0
          args:
            - --source=service
            - --source=gateway-httproute
            - --provider=cloudflare
            - --cloudflare-proxied
            - --txt-owner-id=openova
            - --txt-prefix=_externaldns.
          env:
            - name: CF_API_TOKEN
              valueFrom:
                secretKeyRef:
                  name: cloudflare-credentials
                  key: api-token
```

---

## PowerDNS Integration (geo + health-checked failover)

ExternalDNS writes plain A/AAAA/CNAME records into PowerDNS via the REST API. Geo-aware and health-checked failover responses are owned by PowerDNS lua-records, written by the `catalyst-dns` controller — ExternalDNS does NOT manage lua-record content.

```mermaid
flowchart LR
    subgraph Region1["Region 1"]
        App1[Application]
        ExtDNS1[ExternalDNS]
    end

    subgraph Region2["Region 2"]
        App2[Application]
        ExtDNS2[ExternalDNS]
    end

    subgraph PDNS["PowerDNS Authoritative"]
        ZoneAPI[REST API]
        Lua[lua-records (ifurlup, pickclosest)]
    end

    ExtDNS1 -->|"plain A/AAAA"| ZoneAPI
    ExtDNS2 -->|"plain A/AAAA"| ZoneAPI
    ZoneAPI --- Lua
```

See [`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md) for the lua-record patterns.

On a Sovereign of two or more regions one region writes the zones and the PowerDNS of the others holds copies of them. Only the writer region's ExternalDNS writes records; every other one runs the provider `inmemory`, which writes nothing (`external-dns.regions` in `chart/values.yaml`). A promotion moves the writer, and ExternalDNS with it.

---

## Record Types

| Source | Record Type | Example |
|--------|-------------|---------|
| Gateway | A/CNAME | `api.<domain>` |
| Service (LoadBalancer) | A | `svc.<domain>` |
| catalyst-dns (lua-record author) | LUA A | `app.<domain>` (geo + health-checked) |

---

## TXT Registry

ExternalDNS uses TXT records to track ownership:

```
_externaldns.api.<domain> TXT "heritage=external-dns,external-dns/owner=openova"
```

This prevents ExternalDNS from modifying records it doesn't own.

---

*Part of [OpenOva](https://openova.io)*
