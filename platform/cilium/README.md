# Cilium

Unified CNI + Service Mesh for Kubernetes with eBPF. Per-host-cluster infrastructure (see [`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md) §3.1) — installed on every host cluster Catalyst manages, before any other workload (CNI must come first).

**Status:** Accepted | **Updated:** 2026-04-27

---

## Overview

Cilium provides both Container Network Interface (CNI) and Service Mesh capabilities in a single, unified solution. It replaces Flannel, kube-proxy, and eliminates the need for a separate service mesh like Istio.

```mermaid
flowchart TB
    subgraph Node["Kubernetes Node"]
        subgraph Cilium["Cilium"]
            Agent[Cilium Agent]
            eBPF[eBPF Programs]
            Hubble[Hubble]
            Envoy[Envoy Proxy<br/>L7 only]
        end

        subgraph Pods["Application Pods"]
            subgraph Pod1["Pod A"]
                App1[Application]
                OTel1[OTel Agent]
            end
            subgraph Pod2["Pod B"]
                App2[Application]
                OTel2[OTel Agent]
            end
        end
    end

    subgraph Observability["Observability"]
        Collector[OTel Collector]
        Grafana[Grafana Stack]
    end

    Agent --> eBPF
    eBPF -->|"L3/L4"| Pod1
    eBPF -->|"L3/L4"| Pod2
    Envoy -->|"L7 when needed"| Pod1
    Envoy -->|"L7 when needed"| Pod2

    OTel1 --> Collector
    OTel2 --> Collector
    Hubble --> Grafana
    Collector --> Grafana
```

---

## Why Cilium?

### CNI Comparison

| Feature | Flannel | Cilium |
|---------|---------|--------|
| Basic networking | Yes | Yes |
| Network policies | No | Yes (L3-L7) |
| Observability | No | Yes (Hubble) |
| kube-proxy replacement | No | Yes |
| eBPF performance | No | Yes |
| Service mesh | No | Yes (built-in) |
| L2 LoadBalancer | No | Yes |
| Gateway API | No | Yes |

### Service Mesh Comparison

| Feature | Istio | Cilium Service Mesh |
|---------|-------|---------------------|
| mTLS | Envoy/ztunnel | eBPF + WireGuard |
| L7 Policies | Envoy | CiliumEnvoyConfig |
| Network Policies | Via CNI | Native (eBPF) |
| Resource Overhead | Medium-High | Low |
| Observability | Envoy metrics | Hubble + OTel |
| CNI Integration | Separate | Unified |
| Complexity | High | Medium |

### Key Finding: OTel Independence

OpenTelemetry auto-instrumentation is **independent** of the service mesh:

| Component | Provides |
|-----------|----------|
| **OpenTelemetry** | SQL queries, HTTP calls, application traces |
| **Service Mesh** | mTLS encryption, L7 routing, network policies |

Cilium provides mesh features without sacrificing observability - OTel handles application tracing regardless of mesh choice.

---

## Features

### CNI Features

| Feature | Purpose |
|---------|---------|
| kubeProxyReplacement | Replace kube-proxy with eBPF |
| hubble | Network observability |
| hubble.relay | Metrics export to Grafana |
| gatewayAPI | Gateway API for ingress |
| encryption | WireGuard between nodes; IPsec in the cluster of a given machine whose kernel has no WireGuard |
| envoy | L7 traffic management |
| l2announcements | L2 LoadBalancer for bare-metal |

### Service Mesh Capabilities

| Capability | How Cilium Provides It |
|------------|------------------------|
| Encryption between nodes | WireGuard or IPsec (transparent, no workload mTLS) |
| L7 Policies | CiliumEnvoyConfig + Network Policies |
| Traffic Management | Gateway API (HTTPRoute, GRPCRoute) |
| Observability | Hubble metrics, flows, traces |
| Circuit Breaker | CiliumEnvoyConfig outlier detection |
| Retries | HTTPRoute retry policies |

---

## Configuration

### Helm Values

```yaml
# values.yaml
kubeProxyReplacement: true
k8sServiceHost: ${API_SERVER_IP}
k8sServicePort: 6443

# Service Mesh features
authentication:
  mutual:
    spire:
      enabled: false  # Using Cilium native

encryption:
  enabled: true
  type: wireguard

# The first boot of a given machine without WireGuard writes instead:
#   encryption: {enabled: true, type: ipsec, nodeEncryption: false}
# One way per cluster. templates/node-encryption.yaml refuses IPsec together
# with a cluster mesh or with nodeEncryption.

# ⚠️ `encryption.nodeEncryption: true` (set in chart/values.yaml) does NOT mean
# every node encrypts host-namespace traffic. The agent applies a per-node
# opt-out from `--node-encryption-opt-out-labels`, default
# `node-role.kubernetes.io/control-plane`, and on k3s every server node carries
# that label — so each region's control-plane node reports
# `NodeEncryption: OptedOut` while cilium-config still reads encrypt-node=true.
# The exclusion is upstream-deliberate (a rotated WireGuard public key would
# otherwise be published over a connection encrypted with the key being
# replaced). Posture + what it costs: docs/SECURITY.md §2.1. Fleet gate:
# scripts/check-live-node-encryption.sh (#5637).

# L7 proxy
envoy:
  enabled: true

# Hubble observability
hubble:
  enabled: true
  relay:
    enabled: true
  ui:
    enabled: true
  metrics:
    enabled:
      - dns
      - drop
      - tcp
      - flow
      - icmp

# Gateway API
gatewayAPI:
  enabled: true

# L2 LoadBalancer (optional)
l2announcements:
  enabled: true
```

---

## Network Policies

### mTLS (Mutual TLS)

```yaml
apiVersion: cilium.io/v2
kind: CiliumNetworkPolicy
metadata:
  name: require-mtls
spec:
  endpointSelector:
    matchLabels:
      app: my-service
  ingress:
    - fromEndpoints:
        - matchLabels:
            app: allowed-client
      authentication:
        mode: required
```

### L7 HTTP Policies

```yaml
apiVersion: cilium.io/v2
kind: CiliumNetworkPolicy
metadata:
  name: http-policy
spec:
  endpointSelector:
    matchLabels:
      app: api-service
  ingress:
    - fromEndpoints:
        - matchLabels:
            app: frontend
      toPorts:
        - ports:
            - port: "8080"
              protocol: TCP
          rules:
            http:
              - method: GET
                path: "/api/v1/.*"
              - method: POST
                path: "/api/v1/users"
```

---

## Gateway API

Cilium replaces traditional ingress controllers with Gateway API:

```yaml
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: cilium-gateway
spec:
  gatewayClassName: cilium
  listeners:
    - name: https
      port: 443
      protocol: HTTPS
      tls:
        mode: Terminate
        certificateRefs:
          - name: tls-secret
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: app-route
spec:
  parentRefs:
    - name: cilium-gateway
  hostnames:
    - "app.example.com"
  rules:
    - matches:
        - path:
            type: PathPrefix
            value: /api
      backendRefs:
        - name: api-service
          port: 8080
      timeouts:
        request: 30s
      retry:
        attempts: 3
        backoff: 100ms
```

### HTTP/2 and long streams

Every TLS listener offers HTTP/2, then HTTP/1.1 (`cilium.gatewayAPI.enableAlpn`),
and the client chooses. The connection to the backend is a separate one: it stays
HTTP/1.1 unless the Blueprint asks for HTTP/2. WebSockets keep working: the
gateway does not offer WebSocket over HTTP/2, so a browser opens a second
connection with HTTP/1.1 for them.

What a Blueprint sets for a stream that stays open (gRPC in both directions,
server-sent events, a WebSocket):

| Need | Setting |
|---|---|
| gRPC or HTTP/2 up to the backend | A `GRPCRoute`, or an `HTTPRoute` to a Service port with `appProtocol: kubernetes.io/h2c` |
| No limit on the total length | Leave `timeouts` out of the `HTTPRoute` rule of the stream; `timeouts.request` ends the stream at that age |
| No cut while the stream is silent | Send a message of the application more often than the idle time, for example every 30 seconds. An HTTP/2 PING does not count: Envoy counts bytes of the stream |

The idle time is `cilium.envoy.streamIdleTimeoutDurationSeconds`, 3600 seconds
here (upstream 300). It holds for the whole gateway: Cilium 1.20.4 translates the
`timeouts` of an `HTTPRoute` to a total time only and has no idle time per route.
A client must reconnect in any case, because a stream also ends when the proxy or
the backend restarts. Where the listener of the web application firewall
(`waf-coraza`) stands in front of the gateway, a client speaks to that listener:
it offers HTTP/2 and HTTP/1.1 too, and has the same idle time and TCP keepalive.
`tests/waf/front` fails when its idle time is not the value set here, so change
both together. The firewall reads a request body to its end before it passes it
on, except on a host with `requestBody: pass` and for gRPC, which mode `block`
refuses unless the object allows it (`requestBody` in the definition
`WebApplicationFirewall`).

That listener needs the filter file which the DaemonSet `coraza-filter`
(`catalystOverlay.corazaFilter`) writes on each edge node. Envoy refuses the
whole listener when the file is missing or damaged, whatever `failureMode` says:
`open` covers a filter that crashes while it runs and nothing else. So the
listener goes only to an edge node that a second DaemonSet, `coraza-filter-node`,
has labelled `catalyst.openova.io/coraza-filter=placed`. Never switch
`corazaFilter.enabled` off while the firewall is on. Switching it on and off, and
what a sovereign-admin sees: section 16 of
[`docs/RUNBOOKS.md`](../../docs/RUNBOOKS.md).

`cilium-operator` reads these settings at its start, so
`cilium.operator.rollOutPods` restarts it when they change. Neither the proxy nor
the agent restarts. The changed listener reaches the running proxy, which closes
the connections of the old listener within its drain time: clients reconnect once.

`chart/tests/gateway-http2-clients.sh` fails when one of these settings is lost.

### `gateway-api-controller-watchdog` (#6255)

`cilium-operator` decides **once, at process start**, whether to run its
Gateway-API controller. Upstream v1.19.3
(`operator/pkg/gateway-api/cell.go:135`) bounds CRD discovery at a hardcoded
`30*time.Second`; there is no flag behind it, so `operator.extraArgs` cannot
widen it. On expiry it logs `Required GatewayAPI resources are not found` and
returns `{Enabled: false}, nil` — a **nil error** — so the hive cell succeeds,
the operator stays alive and healthy on `/healthz`, and the controller is never
registered for the process lifetime.

Measured on hw296: region `me-east-215-b-1` returned `Invoked
duration=30.024306733s` after `dial tcp 10.179.1.83:6443: connect: connection
refused`, while region `me-east-215-a` on the **same chart and version** returned
in `16.84419141s` and worked. Region B then published 6 of the console Gateway's
10 listeners and stopped reconciling it; because the console EIP pool spans both
regions, every per-Org customer door answered on exactly 50% of fresh TCP
connections.

The slot-01 `dependsOn: bp-gateway-api` edge (#2614) is still correct but only
orders the **first** install — it cannot help an operator Pod restarting into a
cold apiserver on node reboot, eviction, OOM or region-kill recovery. So this
chart ships a region-local `gateway-api-controller-watchdog` Deployment that:

- waits **unbounded**, with capped backoff, for the local apiserver to answer and
  the `gateway.networking.k8s.io` CRDs to reach `Established`;
- then compares, live, `metadata.generation` against the Accepted condition's
  `observedGeneration` on `GatewayClass/cilium` and on every Gateway of that
  class, plus `len(spec.listeners)` against `len(status.listeners)` — stale
  status written by a dead operator instance cannot satisfy either;
- deletes the local `cilium-operator` Pod after `failureThreshold` consecutive
  failing passes, subject to `restartCooldownSeconds`;
- scores an unreachable apiserver as `UNKNOWN`, never counting it toward the
  threshold — restarting during an outage would only re-run the race.

`Programmed` is deliberately **not** asserted: under the §854 hostPort /
Local-ETP model both regions legitimately report
`Programmed=False / AddressNotAssigned`.

Knobs live under `catalystOverlay.gatewayApiWatchdog` (default **on**; renders
only when `cilium.gatewayAPI.enabled` is true). Guard:
`chart/tests/6255-gateway-api-controller-watchdog-slow-apiserver.sh`.

---

## Resilience Patterns

### Circuit Breaker Tiers

| Service Tier | consecutiveErrors | baseEjectionTime | maxEjectionPercent |
|--------------|-------------------|------------------|-------------------|
| Critical | 3 | 30s | 50% |
| Standard | 5 | 30s | 50% |
| Background | 10 | 60s | 75% |

### Standard Service Circuit Breaker

```yaml
apiVersion: cilium.io/v2
kind: CiliumEnvoyConfig
metadata:
  name: service-circuit-breaker
spec:
  services:
    - name: my-service
      namespace: default
  resources:
    - "@type": type.googleapis.com/envoy.config.cluster.v3.Cluster
      name: my-service
      connect_timeout: 5s
      circuit_breakers:
        thresholds:
          - priority: DEFAULT
            max_connections: 100
            max_pending_requests: 100
            max_requests: 1000
            max_retries: 3
      outlier_detection:
        consecutive_5xx: 5
        interval: 10s
        base_ejection_time: 30s
        max_ejection_percent: 50
```

### Critical Service (Database Proxy)

```yaml
apiVersion: cilium.io/v2
kind: CiliumEnvoyConfig
metadata:
  name: db-proxy-circuit-breaker
spec:
  services:
    - name: db-proxy
      namespace: default
  resources:
    - "@type": type.googleapis.com/envoy.config.cluster.v3.Cluster
      name: db-proxy
      connect_timeout: 3s
      circuit_breakers:
        thresholds:
          - priority: DEFAULT
            max_connections: 50
            max_pending_requests: 50
            max_retries: 2
      outlier_detection:
        consecutive_5xx: 3
        interval: 5s
        base_ejection_time: 30s
        max_ejection_percent: 50
```

### Timeout Configuration

```yaml
apiVersion: cilium.io/v2
kind: CiliumEnvoyConfig
metadata:
  name: service-timeouts
spec:
  services:
    - name: my-service
      namespace: default
  resources:
    - "@type": type.googleapis.com/envoy.config.route.v3.RouteConfiguration
      name: my-service-routes
      virtual_hosts:
        - name: my-service
          domains: ["*"]
          routes:
            - match:
                prefix: "/"
              route:
                cluster: my-service
                timeout: 30s
```

---

## Health Probes

| Probe Type | Purpose | Failure Action |
|------------|---------|----------------|
| Startup | Wait for initialization | Block traffic |
| Readiness | Can accept traffic | Remove from LB |
| Liveness | Process healthy | Restart pod |

### Standard Configuration

```yaml
startupProbe:
  httpGet:
    path: /health
    port: 8080
  initialDelaySeconds: 10
  periodSeconds: 5
  failureThreshold: 30

readinessProbe:
  httpGet:
    path: /health/ready
    port: 8080
  periodSeconds: 10
  failureThreshold: 3

livenessProbe:
  httpGet:
    path: /health/live
    port: 8080
  periodSeconds: 20
  failureThreshold: 3
```

---

## SLO-Based Alerting

| SLI | Target | Alert Threshold |
|-----|--------|-----------------|
| Availability | 99.9% | <99.5% for 5m |
| Latency (p95) | <500ms | >1s for 5m |
| Error Rate | <0.1% | >1% for 5m |

---

## LoadBalancer Options

```mermaid
flowchart TB
    subgraph Options["LoadBalancer Options"]
        subgraph CloudLB["Cloud LB (Recommended)"]
            HuaweiELB[Huawei ELB]
            OtherLB[other cloud provider LB]
        end

        subgraph PdnsLB["PowerDNS lua-records (Free)"]
            PDNS[PowerDNS authoritative + ifurlup/pickclosest]
            ExternalDNS[ExternalDNS]
        end

        subgraph CiliumLB["Cilium L2 (Single Subnet)"]
            L2[L2 Announcements]
        end
    end

    CloudLB -->|"Best for cloud"| Service[K8s Service]
    PdnsLB -->|"Best for multi-region"| Service
    CiliumLB -->|"Best for single node"| Service
```

| Option | Cost | Multi-Region | Use Case |
|--------|------|--------------|----------|
| Cloud LB | Paid | Via PowerDNS lua-records | Production |
| PowerDNS lua-records | Free | Native | Cost-sensitive |
| Cilium L2 | Free | No | Single subnet/dev |

---

## OpenTelemetry Integration

OTel is configured independently of Cilium:

```yaml
apiVersion: opentelemetry.io/v1alpha1
kind: Instrumentation
metadata:
  name: auto-instrumentation
  namespace: opentelemetry
spec:
  exporter:
    endpoint: http://collector.opentelemetry.svc:4317
  propagators:
    - tracecontext
    - baggage
  sampler:
    type: parentbased_traceidratio
    argument: "1.0"
  java:
    image: ghcr.io/open-telemetry/opentelemetry-operator/autoinstrumentation-java:latest
  python:
    image: ghcr.io/open-telemetry/opentelemetry-operator/autoinstrumentation-python:latest
  nodejs:
    image: ghcr.io/open-telemetry/opentelemetry-operator/autoinstrumentation-nodejs:latest
```

Pods opt-in via annotation:

```yaml
metadata:
  annotations:
    instrumentation.opentelemetry.io/inject-java: "true"
```

---

## What a flow record holds

Hubble keeps who spoke to whom, on which port, the policy verdict, drops and DNS
queries. The proxy writes no record of an HTTP request
(`envoy.log.accessLogEnabled: false`), and if a request ever becomes a record,
every header value, the query and a password in the address are taken out
(`hubble.redact`). The relay asks its caller for a certificate, and the policy
`baseline-hubble-relay` of bp-network-policies lets only the Hubble page reach it.

## Observability Stack

| Source | Provides |
|--------|----------|
| **Hubble (Cilium)** | Network flows, DNS queries, policy verdicts, dropped packets. No HTTP requests: see "What a flow record holds" |
| **OpenTelemetry** | Application traces, SQL queries, HTTP client calls, custom spans |
| **Grafana Stack** | Loki (logs), Mimir (metrics), Tempo (traces), dashboards |

---

## Migration from Istio

If migrating from Istio:

1. **Install Cilium** with service mesh features
2. **Remove Istio sidecars** (if using sidecar mode)
3. **Convert VirtualService** → HTTPRoute
4. **Convert DestinationRule** → CiliumNetworkPolicy + CiliumEnvoyConfig
5. **Verify OTel** continues working (it's independent)

---

## Consequences

**Positive:**
- Unified CNI + service mesh (single component)
- Advanced network policies (L3-L7)
- Network observability via Hubble
- eBPF performance
- kube-proxy replacement
- L2 LoadBalancer option
- Native Kubernetes Gateway API support
- Lower resource overhead than Istio

**Negative:**
- More complex than Flannel
- eBPF kernel requirements (5.10+)
- Less mature than Istio for some features
- CiliumEnvoyConfig less intuitive than VirtualService

---

## ClusterMesh — multi-region peering

ClusterMesh peers Cilium clusters into a single L7-visible service mesh
across regions. Per ADR-0001 §9 ClusterMesh is the canonical inter-region
transport for OpenOva Sovereigns; replication / failover traffic
(EPIC-6 #1101) flows over the private mesh, never public TLS.

The chart's default `values.yaml` keeps ClusterMesh off (`useAPIServer:
false`, and a `ClusterIP` Service whenever the mesh API server runs). The
bootstrap-kit slot `clusters/_template/bootstrap-kit/01-cilium.yaml` sets only
the peer identity:

- `spec.values.cilium.cluster.name` — peer name, from `CLUSTER_MESH_NAME`
- `spec.values.cilium.cluster.id` — peer ID (1..255, unique per mesh), from `CLUSTER_MESH_ID`

The mesh itself comes from Git (NET-131): ConfigMap
`flux-system/cilium-mesh-values`
(`clusters/_template/sovereign-tls/cilium-mesh-values.yaml`), which the slot
reads through `spec.valuesFrom`. The slot sets no `clustermesh` key inline,
because inline values override `valuesFrom`. First boot sets three keys only
on a Sovereign with more than one region: `CILIUM_MESH_ENABLED`,
`CILIUM_MESH_PEERS_JSON` (one item per other region, `{name, port, ips}`,
from the provider module's network registry) and `CILIUM_MESH_AUTH_MODE`.
Every mesh certificate comes from the cert-manager ClusterIssuer
`sovereign-mesh-ca`; KVStoreMesh dials each peer at the host alias
`<name>.mesh.cilium.io` of its `ips`, on the peer's `clustermesh-proxy` host
port. **Never** a `NodePort` (forbidden platform-wide; see
[`docs/SECURITY.md`](../../docs/SECURITY.md) §854). catalyst-api only reads
the mesh; it writes no mesh object.

The cluster.id allocation across the OpenOva fleet is tracked in
[`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md) §8.7 (ClusterMesh ID
assignment). Every PR that adds a new peer MUST also claim a row in that
registry in the same commit.

---

*Part of [OpenOva](https://openova.io)*
