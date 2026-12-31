# OpenOva / Catalyst — System Design & Onboarding

> **Audience:** an incoming lead developer / CTO taking over the build via harness engineering.
> **Goal:** understand the whole system top-to-bottom — the domain model, **the GitOps engine that is the
> heart of the platform**, the control plane, the event/streaming layer, how a customer goes from click to
> running app, how a Sovereign becomes *fully independent*, and how we *prove* any of it works.
> **Read order:** this doc → [`GLOSSARY.md`](GLOSSARY.md) (terms — wins over everything) →
> [`STATUS.md`](STATUS.md) (what's actually built) → [`ARCHITECTURE.md`](ARCHITECTURE.md) →
> [`DOD.md`](DOD.md) → [`PRINCIPLES.md`](PRINCIPLES.md) → [`PROTOCOL.md`](PROTOCOL.md) → [`RUNBOOKS.md`](RUNBOOKS.md).

---

## 0. The one-paragraph mental model

**OpenOva** (the company) builds **Catalyst** (the platform). A *deployed* Catalyst is a **Sovereign** —
a self-contained, multi-region Kubernetes cloud that a partner (Omantel, National Cloud, …) runs under
their own brand, **with its own billing, its own users, its own everything.** We run one reference
Sovereign, the **mothership** (`openova`), whose *only* cross-Sovereign job is **provisioning** — it
*fires* new Sovereigns. It does **not** run their billing, hold their data, or serve their traffic. Inside
a Sovereign, customers are **Organizations**, holding **Environments**, running **Applications**, installed
from **Blueprints**. The platform is driven **declaratively**: desired state lives in **Git**, **Flux**
reconciles the cluster toward it, and **Crossplane** turns declarative claims into real cloud infra. The
endgame (Pillar 5) is **sovereignty cutover** — a Sovereign severs its last tie to us and pulls everything
from its *own* Git + registry, proven by a 10-minute egress-block self-test. **Same code in every Sovereign.**

```mermaid
graph TD
  subgraph OpenOva["OpenOva (us) — PROVISIONING ONLY"]
    MS["Mothership 'openova'<br/>fires Sovereigns (OpenTofu)"]
    GH["GitHub monorepo + ghcr.io<br/>Blueprint OCI catalog (soft tether, pre-cutover only)"]
  end
  subgraph Sov["Partner Sovereign — FULLY INDEPENDENT"]
    direction TB
    GIT["Git (Gitea) = desired state"]
    FLUX["Flux = reconciler"]
    XP["Crossplane = cloud provisioner"]
    BSS["own billing / users / data / traffic"]
    ORG["Organization → Environment → Application"]
  end
  MS -->|"POST /deployments → tofu apply → cloud"| Sov
  GH -.->|"catalog + image mirror (severed at cutover)"| GIT
  GIT --> FLUX --> ORG
  FLUX --> XP
  BSS --- ORG
```

> **Two corrections a new lead must internalise immediately:** (1) **billing is per-Sovereign** — the
> mothership never bills a partner's customers; (2) a Sovereign has **zero runtime dependency** on the
> mothership. See §4.

---

## 1. Domain model (the nouns — learn these cold)

Strict containment. Use these exact words ([`GLOSSARY.md`](GLOSSARY.md) has the banned-terms list).

```mermaid
graph LR
  S["Sovereign<br/><i>a deployed Catalyst</i>"] -->|hosts| O["Organization<br/><i>the multi-tenancy unit</i>"]
  O -->|contains| E["Environment<br/><i>envType: prod (default) / dev / staging</i>"]
  E -->|runs| A["Application<br/><i>an App Store-style card</i>"]
  B["Blueprint bp-*<br/><i>the OCI-signed installable unit</i>"] -->|installs as| A
```

| Term | Is | Backed by (runtime) |
|---|---|---|
| **Sovereign** | a deployed Catalyst (a whole multi-region cloud) | k3s clusters × 2 regions + the Catalyst control plane |
| **Organization** | the multi-tenancy unit | `Organization` CR (`orgs.openova.io`) + a dedicated vCluster on every plan (since 2026-09-10 no plan shares the bare host namespace). Since #7067 the host namespace is admitted in two scopes: the customer-scope ResourceQuota `plan-quota` (PriorityClass `NotIn [catalyst-org-platform]`) is the **purchased plan plus the synced coredns plus what every Organization is given in that scope** — the website and mail server the funnel installs for every Organization (`bp-wordpress-tenant`, `bp-stalwart-tenant`: their pods, the largest hook pod and one surge replica; `plan_quota_included.go`), so the plan's part stays as sold (M: 782m / 2584Mi requests, 5500m / 7594Mi limits), and `platform-quota` (`In [catalyst-org-platform]`, the class a namespaced Kyverno Policy stamps on every platform pod incl. Helm hooks) is vcluster-0 + the platform stack + the transient headroom (5080m / 7808Mi, 5460m / 9312Mi on every plan) — `core/controllers/organization/internal/gitops/platform_scope.go`. Before #7067 one `plan-quota` was the **purchased plan plus the vCluster control-plane overhead plus the per-Organization platform-stack overhead**, the plan term being the package HEADLINE on limits and the GUARANTEED share (headline ÷ 6 CPU, ÷ 3 memory — the National Cloud workbook's overcommit, NC-OO-Pricing.xlsx 2026-06-28) on requests: plan S 1 vCPU / 2 GiB headline over 167m / 683Mi guaranteed, M 2 / 4 over 334m / 1366Mi, L 4 / 8 over 667m / 2731Mi, XL 8 / 16 over 1334m / 5462Mi, each **+ 520m CPU / 1088Mi on requests and + 1500m / 1194Mi on limits** for the `vcluster-0` syncer (500m / 1Gi) and the synced coredns (20m / 64Mi requests, 1000m / 170Mi limits) that share the namespace, plus their 5Gi backing-store volume, and each **+ 3840m / 6064Mi on requests and + 4550m / 7168Mi on limits** for the platform stack every Organization is delivered with — `bp-keycloak` (1 / 2Gi) and its postgresql (500m / 512Mi), the `bp-newapi` pod (newapi 500m / 256Mi → 500m / 1Gi + its sandbox-bridge and metering sidecars) and its CNPG postgresql (500m / 512Mi), the `bp-openclaw` controller (250m / 512Mi), `bp-agenity` (1 / 2Gi + its creds-resync sidecar; its unsized init container takes the plan's LimitRange defaults, which stay below the app containers on every plan) and its oidc-gate (50m / 64Mi) — so neither overhead eats into what the customer bought and the customer's catalog applications consume the plan (S renders `requests.cpu: 4527m`, `limits.cpu: 7050m`). Flexi has no hard quota; the LimitRange per-container defaults are plan-only (default limit = headline / 8, default request = that ÷ 6 / ÷ 3; no `maxLimitRequestRatio`, which would reject the synced coredns — the ratios are stamped as `openova.io/plan-overcommit-cpu` / `-memory`). The split is stamped on the object as `openova.io/plan-cap` / `openova.io/vcluster-control-plane-overhead` / `openova.io/platform-stack-overhead` annotations (`openova.io/quota-formula`), and chargeback excludes both the control-plane pods and the platform-stack pods from the customer's `k8s.*` meters (`core/controllers/organization/internal/gitops/manifests.go` `vclusterControlPlaneOverhead`, `platformStack`) |
| **Environment** | an env-typed scope in an Org | `Environment` CR with an **`envType`** (`prod` is the default; `dev`/`staging` exist but are rarely used — in practice most Orgs run a single `prod`) |
| **Application** | a running deployment (App Store-style card) | `Application` CR (`apps.openova.io`) → a Flux `HelmRelease` |
| **Blueprint** | the OCI-signed installable unit | `ghcr.io/openova-io/bp-<name>:<semver>` OCI (Helm chart + `blueprint.yaml`) |

Naming: cluster `{prov}-{reg}-{bb}-{env}` · vcluster `{org}` · Environment `{org}-{envType}` (e.g.
`agwalk305-prod`) · Blueprint `bp-<name>` · Application `<purpose>`. Full table in [`ARCHITECTURE.md`](ARCHITECTURE.md) §4.

---

## 2. The 5-pillar Definition of Done (the "why" behind every acceptance row)

Done = an operator can walk a **fresh provision** through all five (full text in [`DOD.md`](DOD.md); the walk
is [`ledger/UAT.md`](ledger/UAT.md), ~286 rows):

1. **Marketplace + voucher onboarding** — customer buys/redeems → live Org.
2. **Multi-region BCP topology choice at signup** — active-active / active-hot-standby / singleton.
3. **Two CNPG clusters + region-kill failover** — kill a region; data + control survive.
4. **Per-Org Agenity workspace + `bp-openova-mcp`** — an in-Org AI agent that can `create_application`.
5. **Sovereign independence post-cutover** — the 11-step `bp-self-sovereign-cutover` + egress-block proof.

---

## 3. Repository map (the monorepo)

```mermaid
graph TD
  ROOT["openova/ (public monorepo)"]
  ROOT --> CORE["core/ — Catalyst control-plane (Go)"]
  ROOT --> PLAT["platform/ — 105 Component Blueprints<br/>(one per upstream OSS)"]
  ROOT --> PROD["products/ — 13 Composite Blueprints (OpenOva's own)"]
  ROOT --> CLUST["clusters/_template/bootstrap-kit/ — ordered install slots"]
  ROOT --> DOCS["docs/ — 7 canonical + ledger/ + adr/"]
  CORE --> CTRL["controllers/ — 7 CRD reconcilers"]
  CORE --> SVC["services/ — 11 microservices"]
  CORE --> CMDX["cmd/ — projector, k8s-ws-proxy, pdm, dns-webhook…"]
  CORE --> FE["console/ (org-console) · marketplace/ (funnel)"]
  PROD --> CAT["catalyst/ — bootstrap/api (THE brain) + bootstrap/ui (sovereign-admin UI)"]
```

**⚠️ FOUR front-end trees** — grep all four before saying "the UI can't do X":
`core/console` (`org-console`, tenant UI) · `core/marketplace` (`org-marketplace`, customer funnel) ·
`products/catalyst/console` (`catalyst-console`) · `products/catalyst/bootstrap/ui` (**the sovereign-admin
console** — apps grid, jobs, topology, cutover). Each `platform|products/<x>` is the source of **one**
Blueprint published to `ghcr.io/openova-io/bp-<name>`.

---

## 4. Independence model — mothership vs Sovereign (read this before anything scary)

**The same binaries run in every Sovereign, including the mothership — as fully independent instances.**
There is no shared runtime, no shared database, no call-home.

```mermaid
graph LR
  subgraph M["Mothership 'openova' (also a reference Sovereign)"]
    MAPI["catalyst-api (its own)"]:::c --> MDB["its own Git/DB/billing"]
    MPROV["provisioner: the ONLY cross-Sovereign role"]:::c
  end
  subgraph P["Partner Sovereign"]
    PAPI["catalyst-api (its own, identical code)"]:::c --> PDB["its own Git/DB/billing/users/data"]
  end
  MPROV ==>|"fire: POST /deployments (one-time)"| P
  MREG["our ghcr + GitHub catalog"]:::t -.->|"soft tether: catalog + image PULLS only<br/>(pre-cutover convenience)"| P
  P ==>|"CUTOVER severs the tether:<br/>local Gitea + Harbor, egress-block proof"| P
  classDef c fill:#e6f0ff,stroke:#36c;
  classDef t fill:#fff0e6,stroke:#e80,stroke-dasharray:4 3;
```

| Concern | Mothership | Partner Sovereign |
|---|---|---|
| Provisioning (fire new Sovereigns) | ✅ its job | ❌ never |
| Billing / vouchers / showback | own customers only | **own, independent** (`core/services/billing` in-cluster) |
| Users / auth / data | own | **own** (own Keycloak, own Postgres, own S3) |
| Serving traffic | own | **own** (own gateway, own DNS) |
| Runtime dependency on the other | none | **none** |
| Catalog + images | source of the public catalog | **soft tether pre-cutover** (pulls the catalog/images); **zero after cutover** |

- **Pre-cutover:** the only link is a *pull* — the Sovereign mirrors our public Blueprint catalog + images
  as a convenience. It already serves 100% of its own traffic without us. Losing the mothership at this
  stage only stops *new catalog updates*, not operation.
- **Post-cutover:** the Sovereign pulls **exclusively** from its own Gitea + Harbor. The 10-minute
  egress-block self-test (cutover step 08) *proves* it keeps reconciling green with `github.com`, `ghcr.io`,
  and `harbor.openova.io` denied. **After cutover a Sovereign is 100% self-sufficient. Full stop.**

---

## 5. The GitOps engine — Git + Flux + Crossplane (the heart of the platform)

Everything the platform does is a **declarative control loop**: the *desired* state is written to Git,
**Flux** continuously drives the cluster toward it, and **Crossplane** does the same for *cloud* resources.
Humans and the catalyst-api only ever **write desired state**; the engines converge reality to it.

```mermaid
graph TB
  subgraph Desired["DESIRED STATE (source of truth)"]
    GC["openova-catalog-sovereign<br/><i>the Blueprint catalog</i>"]
    GT["openova-org-tenants + catalyst-tenant-&lt;org&gt;<br/><i>per-Org manifests (Apps, vClusters, policies)</i>"]
  end
  subgraph GitEngine["FLUX — the reconciler (pull-based)"]
    SRC["source-controller<br/>GitRepository / HelmRepository"]
    KUST["kustomize-controller<br/>Kustomization → applies YAML"]
    HELM["helm-controller<br/>HelmRelease → installs Blueprints"]
  end
  subgraph CloudEngine["CROSSPLANE — the cloud provisioner"]
    XRD["Compositions + Claims (XRs)"]
    XPROV["provider-opentofu / provider-upjet"]
  end
  API["catalyst-api + controllers"] -->|"git commit: write Application/Org manifests"| GT
  US["our CI"] -->|"mirror"| GC
  GC --> SRC; GT --> SRC
  SRC --> KUST --> HELM --> RUN["running workloads"]
  KUST --> XRD --> XPROV -->|"declarative"| CLOUD["Huawei resources (legacy Hetzner)"]
  RUN -->|"status readback"| API
```

### 5.1 Git = the single source of truth
Post-cutover Git is the Sovereign's **own Gitea**; pre-cutover it also mirrors our GitHub catalog. Three
logical repos matter:
- **`openova-catalog-sovereign`** — the Blueprint catalog (what can be installed).
- **`openova-org-tenants`** + **`catalyst-tenant-<org>`** — the per-Org desired state (Applications,
  vCluster wiring, network policies). The catalyst-api *commits here* when an Org creates/edits an app
  ("git-back the write seams" — #3687); there is no imperative "apply" that bypasses Git.

### 5.2 Flux = the reconciler (pull, not push)
Flux runs **inside** the cluster and pulls: **`GitRepository`/`HelmRepository`** sources feed
**`Kustomization`** (raw YAML) and **`HelmRelease`** (Blueprint charts). Nothing is `kubectl apply`-ed by a
human in normal operation — you change Git, Flux converges. This is why "merged ≠ delivered": a merge only
becomes real after the pin rolls into Git and Flux reconciles it (and a fresh-prov walk proves it).

### 5.3 Crossplane = the cloud-provisioning arm (the user never sees it)
Kubernetes can't natively create a Huawei ECS server or an S3 bucket — **Crossplane** does, declaratively.
`platform/crossplane` ships **Compositions** (`compositions/`) + **Claims**; `platform/crossplane-claims`
wires them per-Sovereign. A key pattern is **adoption**: after the mothership's `tofu apply` fires a
Sovereign, `GenerateAdoptionClaims` (`provisioner/adoption.go`) reads the **OpenTofu state** and emits
Crossplane Claims that *import* that infra so it's henceforth managed declaratively (Observe-only adoption
= UAT gate **G1**). `provider-opentofu` / `provider-upjet` are the cloud drivers.

### 5.4 Two IaC layers — don't conflate them

```mermaid
graph LR
  subgraph L1["Layer 1: FIRE the Sovereign (one-time, imperative)"]
    T["mothership catalyst-api runs OpenTofu<br/>per-dep workdir on PVC → servers, VPCs, LB, DNS, S3"]
  end
  subgraph L2["Layer 2: RUN the Sovereign (continuous, declarative)"]
    X["in-Sovereign Crossplane<br/>adopts L1 state + provisions ongoing cloud resources<br/>via Compositions/Claims, reconciled by Flux from Git"]
  end
  T -->|"tofu state → adoption Claims"| X
```

Layer 1 (**OpenTofu**, run by the mothership brain) is a bounded, one-time bootstrap of the cloud
substrate. Layer 2 (**Crossplane + Flux**, running inside the Sovereign) is the steady-state, Git-driven
engine that the Sovereign owns forever.

---

## 6. Control plane (Go) — the catalyst-api, the controllers, the services

The control plane **writes desired state and reads status back**; the engines in §5 do the converging.

```mermaid
graph TB
  subgraph Brain["catalyst-api  (products/catalyst/bootstrap/api — cmd/api)"]
    PROV["provisioner (OpenTofu → cloud)"]; HAND["auth / auth_handover (session JWTs)"]
    APPS["applications / catalog (write Application CRs, edit-IaC → git commit)"]
    JAN["janitor (fail-closed orphan-sweep)"]; CUT["cutover trigger + status"]; MESH["clustermesh (region-b kubeconfig, global svc)"]
  end
  subgraph Controllers["core/controllers — CRD reconcilers (one Deployment each)"]
    OC["organization"]; EC["environment"]; AC["application"]; CC["continuum (DR)"]; UC["useraccess"]; XC["access"]
  end
  subgraph Services["core/services — microservices (all run IN each Sovereign)"]
    AUTH["auth"]; BILL["billing (own vouchers/showback)"]; CATS["catalog / catalyst-catalog"]
    DOM["domain"]; GW["gateway"]; NOTIF["notification (PIN mail)"]; TEN["tenant"]; MET["metering-sidecar"]
  end
  Brain -->|write CRs + git commit| Controllers
  Controllers -->|render desired state, read status back| FLUX["Flux (§5)"]
  Services -. events .- NATS["NATS JetStream (§7)"]
  PDM["pool-domain-manager (cmd/pdm) — .omani.* subdomains"] --> DOM
```

- **6 controllers** (`core/controllers/*`): `organization`, `environment`, `application`,
  `continuum`, `useraccess`, `access`. Each of the first five drives one CRD to `Ready` and **reads back
  the state of what it wrote** — never reporting `Ready` over orphaned bytes (#3687). `organization` and
  `application` render a `HelmRelease`, `environment` a Flux `GitRepository`, `useraccess` role bindings;
  `continuum` changes the placement and observes the `HelmRelease` of each member.
  `access` reconciles `AccessTarget`, `AccessGrant` and `AccessSession`.
- **11 microservices** (`core/services/*`): `auth`, **`billing`** (per-Sovereign BSS), `catalog` +
  `catalyst-catalog`, `domain`, `gateway`, `metering-sidecar` (showback), `notification`, `provisioning`,
  `tenant`, `shared`.
- **CRDs** are the manifests in `products/catalyst/chart/crds/`; the Go types that exist are in
  `core/controllers/pkg/apis/<kind>/v1alpha1/` (`application`, `blueprint`, `partnerclient`) and in the `api/`
  folder of `access` and `environment`. Groups: `apps.openova.io` (Application),
  `orgs.openova.io` (Organization), `catalyst.openova.io` (Blueprint), `dr.openova.io` (Continuum).

---

## 7. The streaming / event architecture (NATS JetStream + projector + SSE — CQRS)

> [ADR-0021](adr/0021-git-first-write-path-and-event-backbone.md) (C11, C12) is newer than this section and wins where they differ: Kubernetes state goes from the informers to the browser as server-sent events with no broker between, and domain events use the one stream `CATALYST_ORG`.

The control plane is **event-driven**. Services don't poll each other — they publish to and consume from
**NATS JetStream**. The read side is **CQRS**: a **projector** materialises a live view into **NATS JetStream KV**,
and the catalyst-api streams it to the console over **SSE**.

```mermaid
graph LR
  K8S["Kubernetes API<br/>(CR + Pod + HR events)"] -->|watch → publish| JS[("NATS JetStream")]
  BILL["billing"] -->|catalyst.billing.order.placed| JS
  DOM["domain"] -->|catalyst.domain.verified| JS
  PROVN["provisioning"] -->|catalyst.provision.app / .completed / .failed| JS
  AUD["all services"] -->|catalyst.audit| JS
  JS -->|"catalyst.events (durable consumer)"| PROJ["projector<br/>core/cmd/projector (N replicas)"]
  PROJ -->|materialise| JSKV[("JetStream KV<br/>read model")]
  JSKV --> API["catalyst-api"]
  API -->|"text/event-stream (SSE, ~5s)"| UI["sovereign-admin console<br/>Jobs live-tail · cutover progress · treemap"]
  JS -->|jetstream events| CONT["continuum (DR)<br/>switchover/health"]
```

- **Streams/subjects (the bus):** `catalyst.events` (K8s resource events → projector), `catalyst.billing.*`
  (e.g. `order.placed`), `catalyst.domain.*` (e.g. `verified`), `catalyst.provision.*`
  (`app`/`completed`/`failed`), `catalyst.audit`, `auth.events`.
- **Why CQRS:** the read path is kept apart from the write path: the projector fans JetStream events into
  a JetStream KV read model for the live stream (the "Live state stream re-attached — refreshing every 5s" banner on
  the Jobs/cutover pages is this pipeline). The projector may run with N replicas; catalyst-api runs with one
  (single writer, [`DOD.md`](DOD.md) §6).
- **Continuum** consumes JetStream too (`continuum/internal/events/jetstream.go`) for DR
  switchover/health signalling.

---

## 8. Provisioning lifecycle (click → running app)

Two nested flows: **(A) fire a Sovereign** (mothership, one-time), then **(B) onboard an Org** (Git-driven).

```mermaid
sequenceDiagram
  autonumber
  participant Op as Operator/Customer
  participant MS as Mothership catalyst-api
  participant TF as OpenTofu (per-dep workdir)
  participant Cloud as Huawei (legacy Hetzner)
  participant Sov as New Sovereign (Flux + Crossplane)
  participant Git as Sovereign Git

  Note over Op,Sov: (A) Fire a Sovereign — Layer-1 IaC (one-time)
  Op->>MS: POST /sovereign/api/v1/deployments (owner session)
  MS->>TF: tofu apply (servers, VPCs, LB, DNS, S3)
  TF->>Cloud: create substrate → k3s + cloud-init
  Sov->>Sov: bootstrap-kit slots converge (Flux) — §9
  MS->>Sov: GenerateAdoptionClaims (tofu state → Crossplane)
  Sov-->>MS: status=ready

  Note over Op,Sov: (B) Onboard an Org — Layer-2 IaC (declarative, forever)
  Op->>Sov: marketplace: redeem voucher → signup slug+pool → checkout
  Sov->>Git: org-controller commits Organization + tenant manifests
  Git->>Sov: Flux reconciles → vCluster + per-Org realm + Apps
  Op->>Sov: /auth/handover → /dashboard (owner session)
  Op->>Git: catalog → New instance (topology) → Application CR committed
  Git->>Sov: Flux → HelmRelease → running app
```

Canonical endpoints: create `POST /sovereign/api/v1/deployments` (owner session, **not** the handover JWT);
destroy `POST .../{id}/wipe`; record-only `DELETE .../{id}`. Never call cloud CLIs directly for shared-infra
writes. The record-only delete also ends the right of the child to call its parent (ADR-0044). The removal is noted on
the volume of the records before anything goes and is repeated, also after a restart, until the service has taken it and
the kubeconfigs and the record are gone. Answer 500: something is left, the record stays, and the parent goes on by itself.
A call for the child that is under way meanwhile (a kubeconfig, a retry) stores nothing and is refused (404 or 409). The first-boot logs stay.

---

## 9. Bootstrap-kit — the dependency DAG (not a list)

`clusters/_template/bootstrap-kit/` is applied by Flux, but the order is a **dependency graph**, not a line.
The critical edges:

```mermaid
graph TD
  cilium["01 cilium (CNI + ClusterMesh + LB-IPAM)"] --> gw["01a gateway-api"]
  cilium --> everything["everything with pods"]
  certmgr["02 cert-manager (+ issuers)"] --> tls["all TLS consumers"]
  flux["03 flux"] --> allhr["ALL HelmReleases (every slot below)"]
  crossplane["04 crossplane"] --> claims["14 crossplane-claims"]
  reflector["05 sealed-secrets / reflector"] --> secrets["cross-ns secret mirrors"]
  openbao["08 openbao (secrets)"] --> sso1["SSO + external-secrets"]
  keycloak["09 keycloak (IdP)"] --> sso2["oidc-gate + sso-bridge + all app SSO"]
  gitea["10 gitea (Git)"] --> gitops["Flux GitRepositories + cutover mirror"]
  powerdns["11 powerdns"] --> extdns["12 external-dns"] --> certdns["ACME DNS-01"]
  cnpg["16 cnpg (operator)"] --> pg["16a/b/c shared-pg + cnpg-pair"]
  harbor["19 harbor (registry)"] --> cutovertgt["cutover pivot target"]
  gw --> catplat["13 bp-catalyst-platform (the console + api)"]
  keycloak --> catplat
  openbao --> catplat
  cutover["06a bp-self-sovereign-cutover (DORMANT)"] -.->|armed, triggered later| pivot["Pillar 5"]
  catplat --> obs["20-24 observability (otel/alloy/loki/mimir/tempo)"]
```

Read it as: **cilium is the floor** (no pod networks without it); **cert-manager** gates every TLS surface;
**flux** must exist before any HelmRelease; **keycloak + openbao** gate all SSO; **cnpg** precedes the
shared-pg trio; **harbor** lands late (it's the cutover pivot target); **slot 06a is the cutover chart,
installed dormant** and triggered only for Pillar 5. Lockstep gates
(`check-bootstrap-kit-pin-sync.sh`) keep a chart's version identical across the slot, the catalog-seed, and
the generated UI.

---

## 10. Blueprint delivery (source → running cluster)

```mermaid
graph LR
  SRC["platform/&lt;x&gt; or products/&lt;x&gt;<br/>chart/ + blueprint.yaml"] -->|CI on tag| OCI["ghcr.io/openova-io/bp-x:semver (signed)"]
  OCI -->|"deploy-bot bumps pin LINES (never blanket)"| SEED["catalog-seed blueprints.yaml"]
  SEED -->|"mirror to Sovereign Gitea (daily; Harbor after cutover)"| GIT["Sovereign Git + registry"]
  GIT -->|Flux GitRepository/HelmRepository| HR["HelmRelease per Application"]
  HR --> RUN["running workload"]
  RUN -->|fresh-prov walk + screenshot| PROVE["'delivered' (merged ≠ delivered)"]
```

- **Component Blueprints** (`platform/`, ~105): one per upstream OSS. **Composite Blueprints**
  (`products/`, 13): OpenOva's own (`agenity`, `axon`, `openova-mcp`, `continuum`, `openova-flow`,
  `catalyst` umbrella).
- **Lockstep pins** are the #1 "merged-but-not-delivered" trap: a version lives in Chart.yaml,
  blueprint.yaml, the catalog-seed, the bootstrap-kit slot, and the generated UI — CI gates force them to
  move together.

---

## 11. Multi-region & DR (Pillars 2 + 3)

Two regions wired by **Cilium ClusterMesh**; Postgres is **CNPG active-hot-standby**; DR is modelled by
**Continuum** CRs (`dr.openova.io`).

```mermaid
graph TB
  subgraph A["Region A (primary)"]
    APIA["k3s apiserver"]; PGA["CNPG primary → shared-pg-*-mesh-rw"]; APPA["app pods"]
  end
  subgraph B["Region B (hot standby)"]
    APIB["k3s apiserver"]; PGB["CNPG replica → -replica-mesh"]; APPB["app pods"]
  end
  APIA <-->|"ClusterMesh — global services (service.cilium.io/global=true)"| APIB
  PGA -->|streaming replication| PGB
  CONT["Continuum CR<br/>hotStandbyRegions + cnpgPair"] --> PGA & PGB
  KILL["region-kill (Pillar 3 / G12)"] -.->|region A down| DR["control-plane-local reconciler (a Deployment, not CronJob)<br/>+ dr-promoter promote B"]
```

Gotchas (banked as hard-won memories): global `-mesh-rw` services **must mirror** across the mesh (a broken
mirror is exactly UAT row 235 / grafana); `ipBlock` NetworkPolicies never match ClusterMesh remote
identities — use `fromEndpoints`; the region-local reconciler must be a **Deployment** so it survives the kill.

---

## 12. Sovereignty cutover (Pillar 5 — the headline)

`bp-self-sovereign-cutover` (dormant at slot 06a) runs an **11-step chain** that severs all 8 mothership
tethers and proves independence with a 10-minute egress block. State lives in the
`catalyst/self-sovereign-cutover-status` ConfigMap.

```mermaid
stateDiagram-v2
  [*] --> Tethered
  Tethered --> InFlight: operator clicks "Achieve True Sovereignty"
  InFlight --> S: 01 gitea-mirror → 02 harbor-projects → 03 harbor-prewarm
  S --> P: 04 registry-pivot (node containerd → local Harbor) → 05 flux-gitrepo-patch → 06 helmrepo-patch → 07 api-env-patch
  P --> Proof: 08 egress-block-test (10-min deny github.com + ghcr.io + harbor.openova.io)
  Proof --> Final: 09 gitea-token-mint → 10 vcluster-registry-pivot → 11 crossplane-provider-pivot
  Final --> Sovereign: cutoverComplete=true (ONLY if step-08 held green)
  Sovereign --> [*]
```

**No cutover claim without the egress-block proof.** A *mid-cutover* Sovereign can't receive fixes (the
registry is pivoting) — it must re-fire. Chart: `platform/self-sovereign-cutover/chart`.

---

## 13. Identity & SSO

One Keycloak per Sovereign; every app fronted by **`oidc-gate`** (per-app OIDC proxy); client secrets kept
in lockstep by the **`sso-bridge`** reconciler (re-mints each tick, ~60s, so a stale secret never 401s).
Cross-system owner handoff = a signed **RS256 handover JWT**.

```mermaid
sequenceDiagram
  autonumber
  participant U as User
  participant MS as Mothership console
  participant Sov as Sovereign /auth/handover
  participant KC as Keycloak (sovereign realm)
  participant GATE as oidc-gate + app
  MS->>Sov: GET /auth/handover?token=[RS256 handover JWT]
  Note right of Sov: verify iss, aud=console.[fqdn], role=sovereign-admin,<br/>email_verified, one-time jti
  Sov->>KC: EnsureUser + ImpersonateToken
  Sov-->>U: 302 /dashboard + catalyst_session (tier=owner)
  U->>GATE: open grafana/gitea/…
  GATE->>KC: OIDC code flow (client secret from sso-bridge)
  KC-->>GATE: id_token → app session
```

End-user login is a **passwordless PIN** (mailed via the notification service). Handover-key rotation
gotcha: if the mothership key rotates *after* a prov, that Sovereign's injected verify-pubkey goes stale —
compare fingerprints before assuming a handover is broken.

---

## 14. The per-Org agentic layer (Pillar 4)

```mermaid
graph LR
  U["Org User"] --> AG["Agenity workspace<br/>products/agenity (per-Org StatefulSet)"]
  AG -->|Bearer = owner session JWT| MCP["bp-openova-mcp<br/>mcp.&lt;fqdn&gt;/mcp (RBAC-scoped)"]
  MCP -->|create_application, list_applications…| API["catalyst-api"]
  API -->|git commit| GIT["Sovereign Git → Flux → running app"]
  AG -->|LLM| CRED["sovereign-anthropic-credentials secret"]
```

`bp-openova-mcp` (Go, `products/openova-mcp`) lets the in-Org agent mutate the Org **within the caller's
RBAC**. The agent's Anthropic credential is seeded at prov — its expiry is a live operational dependency.

---

## 15. Harness engineering — how we prove it (this is the job)

Deliverable ≠ "PR merged." Deliverable = **"a fresh provision walked through a pillar step produced a
screenshot + non-empty wire-capture + working artifact."** The acceptance ledger is the north star.

```mermaid
graph TD
  LEDGER["docs/ledger/UAT.md — ~286 frozen rows"]
  SCHED["uat-confidence.py — Beta-Bernoulli confidence + Leitner box → the DUE work-list"]
  WALK["walk DUE rows on a LIVE Sovereign (console / kubectl / browser)"]
  STAMP["stamp ✅/❌/⚠️ with REAL evidence"]
  GUARDS["6 guards: clause-identity · table-shape · drift · walk-respects-scheduler · partition · fix-sha"]
  PR2["PR → CI green → merge"]
  LEDGER --> SCHED --> WALK --> STAMP --> GUARDS --> PR2 --> LEDGER
```

Rules that keep it honest ([`PRINCIPLES.md`](PRINCIPLES.md) + [`PROTOCOL.md`](PROTOCOL.md)): **never
fabricate a pass** (a ❌ with evidence beats a forced ✅); guards fail any green flip the scheduler didn't
mark *due* and any ✅ citing a wiped env; when a browser walk is blocked, **the runtime CR/Service state via
kubectl is authoritative**. State ledgers: [`ledger/TRUST.md`](ledger/TRUST.md),
[`ledger/TRACKER.md`](ledger/TRACKER.md), [`ledger/UAT.md`](ledger/UAT.md),
[`ledger/PATH-TO-100.md`](ledger/PATH-TO-100.md).

---

## 16. Deep-dive: the janitor (a worked "read one subsystem" example — UAT row R1)

**File:** `products/catalyst/bootstrap/api/internal/handler/janitor.go`.
- `StartJanitor()` → after 5 min, `runJanitorPass()` on a timer.
- **Fail-safe reap:** `switch status { case "failed": …; case "wiped": … }` — only those two become
  eligible; `ready`/`provisioning`/`active` match no case → **protected by default.**
- **Two safety layers:** active deployment IDs are hard-excluded (`buildActivePrefixes` → logs
  `skipped (active deployment)`); every cloud sweep is **log-only** unless `CATALYST_JANITOR_DESTRUCTIVE=true`
  (logs `would-reap`).
- **Why:** the `b9f9590b` self-reap deleted all 12 ECS nodes ~2.5 min after an ungated sweep.
- **Tests:** `janitor_reap_protection_test.go`, `janitor_wouldreap_5545_test.go`.

Every UAT row reads this way: **clause → the code that implements it → the test that guards it → the live
evidence that proves it.** That is the takeover skill.

---

## 17. Day-1 runbook for the new lead

1. **Read order:** this doc → GLOSSARY → STATUS → DOD → PRINCIPLES → PROTOCOL → RUNBOOKS.
2. **See it live:** pull a Sovereign's kubeconfig (mothership catalyst-api PVC
   `/var/lib/catalyst/kubeconfigs/<dep-id>.yaml`) → `kubectl get organizations,applications,continuums -A`,
   `flux get all -A`, `kubectl get gitrepositories,helmreleases -A`.
3. **Trace one pillar:** pick a UAT ✅ row → read clause → find code → run its test → re-verify live.
4. **Ship one change:** issue → branch → fix → PR `Refs #N` → CI green → merge → **verify the roll** (merged ≠ delivered).
5. **Fire a fresh prov** (autonomous, our infra): `POST /deployments` → converge → walk the DUE rows.

**Golden rules:** same code in every Sovereign · **Sovereigns are 100% independent (zero call-home) —
cutover proves it** · billing is per-Sovereign · Git is the source of truth, Flux + Crossplane converge ·
no NodePorts, ever · merged ≠ delivered · never fabricate a result.

---

*Companion to the canonical docs. On any conflict, [`GLOSSARY.md`](GLOSSARY.md) /
[`ARCHITECTURE.md`](ARCHITECTURE.md) / [`STATUS.md`](STATUS.md) win — fix this file.*
