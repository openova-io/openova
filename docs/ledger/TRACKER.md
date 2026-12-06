# OpenOva — Status Tracker

Regenerated every 15 min by `/home/openova/bin/refresh-dod-dashboard.sh`. Every `#NNNN` is a clickable GitHub link.

|  |  |
|---|---|
| Last refreshed | `2026-12-06T02:00:05Z` |
| Deploy cron (#799) | ✓ deploy-cron healthy (image-reroll last ran 6m ago) |
| Open issues | 100 |
| Open DoD gates | 0 / 41 |
| Open TBD-* regressions | 0 |
| DoD completion | <img alt="DONE" src="https://img.shields.io/badge/-DONE-2ea043?style=flat-square" /> 41 / 41 = 100% |

**Legend:** <img alt="DONE" src="https://img.shields.io/badge/-DONE-2ea043?style=flat-square" /> done · <img alt="WAITING_PROV" src="https://img.shields.io/badge/-WAITING__PROV-bf8700?style=flat-square" /> fix shipped, awaits prov · <img alt="OPEN" src="https://img.shields.io/badge/-OPEN-cf222e?style=flat-square" /> open · <img alt="DEFERRED" src="https://img.shields.io/badge/-DEFERRED-6e7781?style=flat-square" /> deferred

---

## 1. Customer journey (founder's success criterion)

| # | Step | Status | Blocking issue |
|---|---|---|---|
| 1 | Operator issues voucher | <img alt="DONE" src="https://img.shields.io/badge/-DONE-2ea043?style=flat-square" /> | — |
| 2 | Email arrives in recipient inbox | <img alt="WAITING_PROV" src="https://img.shields.io/badge/-WAITING__PROV-bf8700?style=flat-square" /> | [#1741](https://github.com/openova-io/openova/issues/1741) → blocked by [#1793](https://github.com/openova-io/openova/issues/1793) |
| 3 | Recipient hits redeem landing | <img alt="DONE" src="https://img.shields.io/badge/-DONE-2ea043?style=flat-square" /> | — |
| 4 | Recipient creates org + checkout | <img alt="DONE" src="https://img.shields.io/badge/-DONE-2ea043?style=flat-square" /> | — |
| 5 | tenant.created → Organization CR | <img alt="DONE" src="https://img.shields.io/badge/-DONE-2ea043?style=flat-square" /> | [#1900](https://github.com/openova-io/openova/issues/1900) closed |
| 6 | Organization CR exists | <img alt="DONE" src="https://img.shields.io/badge/-DONE-2ea043?style=flat-square" /> | — |
| 7 | vCluster + Keycloak + Gitea materialize | <img alt="WAITING_PROV" src="https://img.shields.io/badge/-WAITING__PROV-bf8700?style=flat-square" /> | [#1906](https://github.com/openova-io/openova/issues/1906) [#1901](https://github.com/openova-io/openova/issues/1901) closed; t32 verifies |
| 8 | Tenant subdomain HTTPS responds | <img alt="WAITING_PROV" src="https://img.shields.io/badge/-WAITING__PROV-bf8700?style=flat-square" /> | [#1907](https://github.com/openova-io/openova/issues/1907) closed; t32 verifies |

t32 (live now): `console.t32.omani.works` returns HTTP 200 + envoy. Handover fired 2026-05-19T05:05:24Z.

---

## 2. Open-issue blocking graph

**All 100 open issues** grouped by where they sit in the convergence sequence. Each chain runs left-to-right; chains stack vertically.

> 💡 GitHub strips click handlers from rendered mermaid for security — every node label below has a 1:1 entry in the **clickable index** that follows the diagram.

```mermaid
flowchart LR
  classDef epic fill:#1f6feb,stroke:#0d419d,color:#fff,stroke-width:3px
  classDef open  fill:#cf222e,stroke:#a40e26,color:#fff,stroke-width:2px
  classDef wait  fill:#bf8700,stroke:#9a6700,color:#fff,stroke-width:2px
  classDef done  fill:#2ea043,stroke:#1a7f37,color:#fff,stroke-width:2px
  classDef defer fill:#6e7781,stroke:#4f555c,color:#fff,stroke-width:2px

  %% === EPIC: Customer Journey (voucher → tenant → WordPress) ===
  E_CJ(("Customer Journey")):::epic
  E_CJ --> I1793["#1793 SMTP creds missing"]:::wait
  I1793 --> I1741["#1741 Voucher email in 60s"]:::open
  I1741 --> D1842["#1842 D28 Voucher UI + email"]:::wait
  E_CJ --> I1723["#1723 WordPress install"]:::open
  E_CJ --> I1724["#1724 Gitea /git/refs/heads"]:::open
  I1723 --> D1829["#1829 D29 Zero-touch tenant"]:::wait
  I1724 --> D1829

  %% === EPIC: Multi-region Sovereign ===
  E_MR(("Multi-region")):::epic
  E_MR --> I1904["#1904 Fan-out regression"]:::wait
  I1904 --> D1808["#1808 D5 /cloud 3 regions"]:::wait
  I1904 --> D1817["#1817 D16 L1/L2 fan-out"]:::wait
  I1904 --> D1820["#1820 D19 Apps/Cloud counter"]:::open
  I1904 --> D1821["#1821 D20 Jobs region filter"]:::open

  %% === EPIC: Auth & SSO ===
  E_AUTH(("Auth & SSO")):::epic
  E_AUTH --> I1905["#1905 auth.fqdn hijack"]:::open
  I1905 --> D1807["#1807 D4 Keycloak PIN-login"]:::open

  %% === EPIC: Sandbox runtime + audit trail ===
  E_SBX(("Sandbox")):::epic
  E_SBX --> I1899["#1899 Gitea mirror lag"]:::open
  I1899 --> D1747["#1747 D11 Sandbox E2E"]:::wait
  E_SBX --> I1776["#1776 NATS publisher"]:::open
  I1776 --> D1835["#1835 D35 NATS round-trip"]:::wait

  %% === EPIC: Data plane (CNPG + LLM) ===
  E_DATA(("Data plane")):::epic
  E_DATA --> D1831["#1831 D31 CNPG active-hot-standby"]:::open
  E_DATA --> D1834["#1834 D34 newapi LLM gateway"]:::open

  %% === EPIC: SME billing (gateway 503 + purchase) ===
  E_SME(("SME billing")):::epic
  E_SME --> I1748["#1748 C9 voucher list 503"]:::open
  E_SME --> I1749["#1749 C10 voucher issue 503"]:::open
  E_SME --> I1750["#1750 C15 purchase 404"]:::open

  %% === EPIC: Observability + cosmetic ===
  E_OBS(("Observability")):::epic
  E_OBS --> I1728["#1728 E4 Treemap coverage"]:::open
  E_OBS --> I1734["#1734 G5 Hubble inter-region"]:::open
  E_OBS --> I1882["#1882 A28 kubeconfig 409"]:::open

  %% === EPIC: Parked (post-MVP) ===
  E_PARK(("Parked post-MVP")):::epic
  E_PARK --> I1726["#1726 D12 Anthropic OAuth"]:::defer
  E_PARK --> I1727["#1727 D13 anti-abuse"]:::defer
  E_PARK --> I1741b["#1741 Voucher IMAP write-cov"]:::defer

  %% === EPIC: Deferred architectural ===
  E_DEF(("Deferred arch")):::epic
  E_DEF --> D1841["#1841 A6 Provider-mix"]:::defer

  %% === EPIC: Completed today (2026-05-19) ===
  E_DONE(("Completed today")):::epic
  E_DONE --> C1806["#1806 D3 PIN-login ✓"]:::done
  E_DONE --> C1815["#1815 D14 re-login ✓"]:::done
  E_DONE --> C1827["#1827 D26 CSP fonts ✓"]:::done
  E_DONE --> C1773["#1773 D0 redirect ✓"]:::done
  E_DONE --> C1795["#1795 C4-fup toggle ✓"]:::done
  E_DONE --> C1880["#1880 t27 timeout ✓"]:::done

  %% === EPIC: t31 TLS chain VICTORY (2026-05-18/19) ===
  E_TLS(("t31 TLS VICTORY")):::epic
  E_TLS --> P1888["PR #1888 cilium-gw"]:::done
  E_TLS --> P1889["PR #1889 sovereign-tls"]:::done
  E_TLS --> P1892["PR #1892 listeners"]:::done
  E_TLS --> P1894["PR #1894 IaC eval"]:::done
  E_TLS --> P1898["PR #1898 8-annot cap"]:::done

  %% === EPIC: Wave 34 PRs merged today ===
  E_W34(("Wave 34 PRs")):::epic
  E_W34 --> P1903["PR #1903 RBAC"]:::done
  E_W34 --> P1909["PR #1909 HTTPRoute"]:::done
  E_W34 --> P1910["PR #1910 Gitea path"]:::done
  E_W34 --> P1911["PR #1911 NP NS"]:::done
  E_W34 --> P1912["PR #1912 CNP 6443"]:::done
  E_W34 --> P1913["PR #1913 parent_domains"]:::done
  E_W34 --> P1914["PR #1914 SMTP code"]:::done
  E_W34 --> P1915["PR #1915 SMTP chart"]:::done
  E_W34 --> P1916["PR #1916 Gitea mirror"]:::done
  E_W34 --> P1918["PR #1918 NATS scaffold"]:::done
  E_W34 --> P1919["PR #1919 sme-gw CNP"]:::done

  %% --- Click-through to GitHub issues ---
  click I1793 "https://github.com/openova-io/openova/issues/1793" "Open #1793"
  click I1741 "https://github.com/openova-io/openova/issues/1741" "Open #1741"
  click D1842 "https://github.com/openova-io/openova/issues/1842" "Open #1842"
  click I1904 "https://github.com/openova-io/openova/issues/1904" "Open #1904"
  click D1808 "https://github.com/openova-io/openova/issues/1808" "Open #1808"
  click D1817 "https://github.com/openova-io/openova/issues/1817" "Open #1817"
  click D1820 "https://github.com/openova-io/openova/issues/1820" "Open #1820"
  click D1821 "https://github.com/openova-io/openova/issues/1821" "Open #1821"
  click I1723 "https://github.com/openova-io/openova/issues/1723" "Open #1723"
  click I1724 "https://github.com/openova-io/openova/issues/1724" "Open #1724"
  click D1829 "https://github.com/openova-io/openova/issues/1829" "Open #1829"
  click I1905 "https://github.com/openova-io/openova/issues/1905" "Open #1905"
  click D1807 "https://github.com/openova-io/openova/issues/1807" "Open #1807"
  click I1899 "https://github.com/openova-io/openova/issues/1899" "Open #1899"
  click D1747 "https://github.com/openova-io/openova/issues/1747" "Open #1747"
  click I1776 "https://github.com/openova-io/openova/issues/1776" "Open #1776"
  click D1835 "https://github.com/openova-io/openova/issues/1835" "Open #1835"
  click D1831 "https://github.com/openova-io/openova/issues/1831" "Open #1831"
  click D1834 "https://github.com/openova-io/openova/issues/1834" "Open #1834"
  click I1748 "https://github.com/openova-io/openova/issues/1748" "Open #1748"
  click I1749 "https://github.com/openova-io/openova/issues/1749" "Open #1749"
  click I1750 "https://github.com/openova-io/openova/issues/1750" "Open #1750"
  click I1726 "https://github.com/openova-io/openova/issues/1726" "Open #1726"
  click I1727 "https://github.com/openova-io/openova/issues/1727" "Open #1727"
  click I1728 "https://github.com/openova-io/openova/issues/1728" "Open #1728"
  click I1734 "https://github.com/openova-io/openova/issues/1734" "Open #1734"
  click I1741b "https://github.com/openova-io/openova/issues/1741" "Open #1741"
  click I1882 "https://github.com/openova-io/openova/issues/1882" "Open #1882"
  click D1841 "https://github.com/openova-io/openova/issues/1841" "Open #1841"
```

### 🔗 Clickable issue index (mirror of every node above)

**Voucher email:** [#1793](https://github.com/openova-io/openova/issues/1793) SMTP creds → [#1741](https://github.com/openova-io/openova/issues/1741) email reach → [#1842](https://github.com/openova-io/openova/issues/1842) D28 issuance UI

**Multi-region fan-out:** [#1904](https://github.com/openova-io/openova/issues/1904) regression → [#1808](https://github.com/openova-io/openova/issues/1808) D5 cloud · [#1817](https://github.com/openova-io/openova/issues/1817) D16 L1/L2 · [#1820](https://github.com/openova-io/openova/issues/1820) D19 Apps/Cloud counter · [#1821](https://github.com/openova-io/openova/issues/1821) D20 Jobs filter

**D29 customer journey:** [#1723](https://github.com/openova-io/openova/issues/1723) WordPress install · [#1724](https://github.com/openova-io/openova/issues/1724) Gitea path → [#1829](https://github.com/openova-io/openova/issues/1829) D29 zero-touch

**Keycloak SSO:** [#1905](https://github.com/openova-io/openova/issues/1905) auth.fqdn hijack → [#1807](https://github.com/openova-io/openova/issues/1807) D4 PIN-login flow

**Sandbox runtime:** [#1899](https://github.com/openova-io/openova/issues/1899) Gitea mirror lag → [#1747](https://github.com/openova-io/openova/issues/1747) D11 Sandbox E2E

**NATS audit:** [#1776](https://github.com/openova-io/openova/issues/1776) sandbox.requested publisher → [#1835](https://github.com/openova-io/openova/issues/1835) D35 round-trip

**CNPG / newapi:** [#1831](https://github.com/openova-io/openova/issues/1831) D31 active-hot-standby · [#1834](https://github.com/openova-io/openova/issues/1834) D34 newapi LLM gateway

**SME gateway bugs (t32):** [#1748](https://github.com/openova-io/openova/issues/1748) C9 list · [#1749](https://github.com/openova-io/openova/issues/1749) C10 issue · [#1750](https://github.com/openova-io/openova/issues/1750) C15 purchase

**TBDs needing re-walk:** [#1726](https://github.com/openova-io/openova/issues/1726) D12 Anthropic OAuth · [#1727](https://github.com/openova-io/openova/issues/1727) D13 anti-abuse · [#1728](https://github.com/openova-io/openova/issues/1728) E4 treemap · [#1734](https://github.com/openova-io/openova/issues/1734) G5 Hubble · [#1741](https://github.com/openova-io/openova/issues/1741) voucher IMAP · [#1882](https://github.com/openova-io/openova/issues/1882) A28 kubeconfig 409

**Deferred:** [#1841](https://github.com/openova-io/openova/issues/1841) A6 provider-mix canonical

**🟢 Recently completed (clickable):** [#1806](https://github.com/openova-io/openova/issues/1806) D3 PIN-login · [#1815](https://github.com/openova-io/openova/issues/1815) D14 re-login · [#1827](https://github.com/openova-io/openova/issues/1827) D26 CSP fonts · [#1773](https://github.com/openova-io/openova/issues/1773) D0 redirect · [#1795](https://github.com/openova-io/openova/issues/1795) C4-fup toggle · [#1880](https://github.com/openova-io/openova/issues/1880) t27 timeout

**🟢 t31 TLS chain VICTORY (2026-05-18/19):** [PR #1888](https://github.com/openova-io/openova/pull/1888) cilium-gw · [PR #1889](https://github.com/openova-io/openova/pull/1889) sovereign-tls · [PR #1890](https://github.com/openova-io/openova/pull/1890) bake-time secrets · [PR #1892](https://github.com/openova-io/openova/pull/1892) listener wildcards · [PR #1893](https://github.com/openova-io/openova/pull/1893) UserAccess seed · [PR #1894](https://github.com/openova-io/openova/pull/1894) IaC eval fix · [PR #1898](https://github.com/openova-io/openova/pull/1898) 8-annot cap

**🟢 Today's merged PRs (Wave 34, 2026-05-19):** [PR #1903](https://github.com/openova-io/openova/pull/1903) RBAC · [PR #1909](https://github.com/openova-io/openova/pull/1909) HTTPRoute · [PR #1910](https://github.com/openova-io/openova/pull/1910) Gitea path · [PR #1911](https://github.com/openova-io/openova/pull/1911) NP NS · [PR #1912](https://github.com/openova-io/openova/pull/1912) CNP 6443 · [PR #1913](https://github.com/openova-io/openova/pull/1913) parent_domains · [PR #1914](https://github.com/openova-io/openova/pull/1914) SMTP code · [PR #1915](https://github.com/openova-io/openova/pull/1915) SMTP chart · [PR #1916](https://github.com/openova-io/openova/pull/1916) Gitea mirror · [PR #1918](https://github.com/openova-io/openova/pull/1918) NATS scaffold · [PR #1919](https://github.com/openova-io/openova/pull/1919) sme-gateway CNP · [PR #1921](https://github.com/openova-io/openova/pull/1921) newapi DB DSN

**Concurrency cap (2026-05-19 06:59 founder ask):** max 3 parallel sub-agents. Existing 6 complete gracefully; future dispatches respect cap.

### All 100 open items (clickable table)

| # | Title | Bucket |
|---|---|---|
| [#9392](https://github.com/openova-io/openova/issues/9392) | CLD-168 The catalyst API no longer copies the postgres hub Secrets that External | Other |
| [#9394](https://github.com/openova-io/openova/issues/9394) | FND-037 Retire the shell verifier | Other |
| [#9396](https://github.com/openova-io/openova/issues/9396) | AIP-320 Model access for a Sovereign that holds no login: backend kind upstream  | Other |
| [#9399](https://github.com/openova-io/openova/issues/9399) | FND-166 Retire the ledger tooling | Other |
| [#9408](https://github.com/openova-io/openova/issues/9408) | CTL-122 Organization intent path, its Kustomization and its account | Other |
| [#9411](https://github.com/openova-io/openova/issues/9411) | CTL-032 Remove kubectl and helm from the API image | Other |
| [#9426](https://github.com/openova-io/openova/issues/9426) | AIP-141 bp-model-gateway: kit slots 81a and 81, Blueprint file and catalogue ent | Other |
| [#9427](https://github.com/openova-io/openova/issues/9427) | CLD-124 Remove the legacy credential aliases | Other |
| [#9428](https://github.com/openova-io/openova/issues/9428) | SEC-231 Roll-out: platform/postgres | Other |
| [#9430](https://github.com/openova-io/openova/issues/9430) | SEC-213 First Application proof: WordPress runs with its database password injec | Other |
| [#9432](https://github.com/openova-io/openova/issues/9432) | BSS-102 catalyst-api commits and serves the offer | Other |
| [#9433](https://github.com/openova-io/openova/issues/9433) | SEC-213 First Application proof: WordPress runs with its database password injec | Other |
| [#9446](https://github.com/openova-io/openova/issues/9446) | CMP-092 Configuration audit, secrets in images, risky roles, benchmark | Other |
| [#9447](https://github.com/openova-io/openova/issues/9447) | SOV-225 The release builder, and the root origin check | Other |
| [#9451](https://github.com/openova-io/openova/issues/9451) | SEC-214 Marketplace Organization path, single-cluster databases: credentials inj | Other |
| [#9453](https://github.com/openova-io/openova/issues/9453) | CTL-620 Flux upgrade to the 2.10 line | Other |
| [#9455](https://github.com/openova-io/openova/issues/9455) | SEC-115 SECURITY.md section 5 rewritten to the built state | Other |
| [#9463](https://github.com/openova-io/openova/issues/9463) | CTL-132 Ten-minute safety interval | Other |
| [#9467](https://github.com/openova-io/openova/issues/9467) | CTL-132 Ten-minute safety interval | Other |
| [#9468](https://github.com/openova-io/openova/issues/9468) | CTL-162 Batch A: Application intent from Git | Other |
| [#9472](https://github.com/openova-io/openova/issues/9472) | SEC-233 Roll-out: platform/gitea | Other |
| [#9477](https://github.com/openova-io/openova/issues/9477) | CMP-121 Framework mappings, native benchmarks and per-framework scores | Other |
| [#9478](https://github.com/openova-io/openova/issues/9478) | SOV-210 Hand-over scenario, part 1: fixture parent and bootstrap on the hermetic | Other |
| [#9480](https://github.com/openova-io/openova/issues/9480) | SEC-234 Roll-out: platform/harbor | Other |
| [#9488](https://github.com/openova-io/openova/issues/9488) | CMP-114 Stability, certificate and delivery checks | Other |
| [#9489](https://github.com/openova-io/openova/issues/9489) | SOV-723 Kubernetes 1.34 on every cloud and in the local pack | Other |
| [#9491](https://github.com/openova-io/openova/issues/9491) | NET-131 Mesh layer from Git with the shared authority | Other |
| [#9497](https://github.com/openova-io/openova/issues/9497) | CTL-174 Platform placement is committed, not patched | Other |
| [#9498](https://github.com/openova-io/openova/issues/9498) | CTL-180 Batch B1: Organization record from Git | Other |
| [#9499](https://github.com/openova-io/openova/issues/9499) | CTL-250 Retire giteapr and the iac repository; guard for Git writers | Other |
| [#9500](https://github.com/openova-io/openova/issues/9500) | CTL-360 Live-query hook and removal of the first-rank polls | Other |
| [#9501](https://github.com/openova-io/openova/issues/9501) | SEC-342 Upstream pods to injection: Gitea | Other |
| [#9502](https://github.com/openova-io/openova/issues/9502) | SEC-343 Upstream pods to injection: Harbor | Other |
| [#9510](https://github.com/openova-io/openova/issues/9510) | AIP-159 The workspace Pod passes the baseline pod-security level | Other |
| [#9513](https://github.com/openova-io/openova/issues/9513) | CTL-224 Batch D3: ad-hoc schedules from Git | Other |
| [#9521](https://github.com/openova-io/openova/issues/9521) | CTL-190 Batch B2: suspend, resume and overage by commit | Other |
| [#9528](https://github.com/openova-io/openova/issues/9528) | CTL-260 Controllers' Git writes onto the library | Other |
| [#9533](https://github.com/openova-io/openova/issues/9533) | NET-127 Mesh and encryption evidence without exec | Other |
| [#9535](https://github.com/openova-io/openova/issues/9535) | NET-161 Audit run and flow report | Other |
| [#9537](https://github.com/openova-io/openova/issues/9537) | CTL-126 One robot per Organization as committer | Other |
| [#9540](https://github.com/openova-io/openova/issues/9540) | CTL-182 Batch B3: Environment objects from Git | Other |
| [#9547](https://github.com/openova-io/openova/issues/9547) | FND-209 The ruler evaluates every declared objective | Other |
| [#9552](https://github.com/openova-io/openova/issues/9552) | CTL-176 Remove lookup from the platform Application templates | Other |
| [#9557](https://github.com/openova-io/openova/issues/9557) | SEC-290 Database engine: mount, binder, static and dynamic roles | Other |
| [#9558](https://github.com/openova-io/openova/issues/9558) | SOV-330 The pool-domain manager is used only when a parent allocates a child | Other |
| [#9562](https://github.com/openova-io/openova/issues/9562) | NET-162 Allow rules and enforcement, ring 1 (observability and scanners) | Other |
| [#9568](https://github.com/openova-io/openova/issues/9568) | NET-132 Mesh authentication mode cluster | Other |
| [#9574](https://github.com/openova-io/openova/issues/9574) | NET-324 First boot on a managed cluster: the platform installs and owns Cilium | Other |
| [#9577](https://github.com/openova-io/openova/issues/9577) | CMP-052 Posture hub: Overview, Workload, Readiness | Other |
| [#9581](https://github.com/openova-io/openova/issues/9581) | INF-170 Console: Machines | Other |
| [#9584](https://github.com/openova-io/openova/issues/9584) | CTL-210 Batch C: access grants from Git | Other |
| [#9590](https://github.com/openova-io/openova/issues/9590) | CTL-372 Second-rank polls: resources pages | Other |
| [#9595](https://github.com/openova-io/openova/issues/9595) | NET-163 Allow rules and enforcement, ring 2 (platform services) | Other |
| [#9596](https://github.com/openova-io/openova/issues/9596) | SEC-300 Dynamic database users for one first-party service | Other |
| [#9598](https://github.com/openova-io/openova/issues/9598) | INF-175 Browser specifications for the machine pages; check INF-G12 | Other |
| [#9603](https://github.com/openova-io/openova/issues/9603) | CTL-374 Second-rank polls: networking page | Other |
| [#9610](https://github.com/openova-io/openova/issues/9610) | CTL-376 Second-rank polls: architecture, readiness chip, cloud-list panes | Other |
| [#9619](https://github.com/openova-io/openova/issues/9619) | SEC-164 The seal key is not left on a node's system disk | Other |
| [#9620](https://github.com/openova-io/openova/issues/9620) | CTL-370 Second-rank polls: Application detail pages | Other |
| [#9622](https://github.com/openova-io/openova/issues/9622) | CTL-370 Second-rank polls: Application detail pages | Other |
| [#9624](https://github.com/openova-io/openova/issues/9624) | NET-325 Public entry on a managed cluster: a load balancer on host ports, no Nod | Other |
| [#9634](https://github.com/openova-io/openova/issues/9634) | CMP-101 Runtime detections by push: side-car to NATS, consumer, view | Other |
| [#9639](https://github.com/openova-io/openova/issues/9639) | FND-065 A workflow started by hand signs every pinned image and chart with the r | Other |
| [#9642](https://github.com/openova-io/openova/issues/9642) | CLD-171 State in the bucket, encrypted; ProviderConfig cloud | Other |
| [#9644](https://github.com/openova-io/openova/issues/9644) | CTL-178 Lock stage applications to deny | Other |
| [#9646](https://github.com/openova-io/openova/issues/9646) | CTL-202 DNS records as a step of the organization-controller | Other |
| [#9650](https://github.com/openova-io/openova/issues/9650) | SOV-212 Hand-over scenario, part 2: parent stub, hand-over run and assertions | Other |
| [#9655](https://github.com/openova-io/openova/issues/9655) | CLD-144 Provider overlays replace provider-named flags | Other |
| [#9662](https://github.com/openova-io/openova/issues/9662) | NET-164 Allow rules and enforcement, ring 3 (identity, data, edge helpers) | Other |
| [#9669](https://github.com/openova-io/openova/issues/9669) | BSS-090 The engine's bus client and outbox | Other |
| [#9672](https://github.com/openova-io/openova/issues/9672) | CTL-203 Identity clients as a step of the organization-controller | Other |
| [#9675](https://github.com/openova-io/openova/issues/9675) | ACC-104 Session kind and reconciler, kind pod, and the exec certificate scoped t | Other |
| [#9676](https://github.com/openova-io/openova/issues/9676) | SEC-197 The hand-over inputs Secret | Other |
| [#9689](https://github.com/openova-io/openova/issues/9689) | CLD-172 The ClusterProviderConfig cloud and the provisioning engine read the Ope | Other |
| [#9690](https://github.com/openova-io/openova/issues/9690) | FND-144 The train publishes the release | Other |
| [#9693](https://github.com/openova-io/openova/issues/9693) | SEC-291 Database engine across regions | Other |
| [#9698](https://github.com/openova-io/openova/issues/9698) | BSS-106 The engine publishes the offer and catalyst-api commits it | Other |
| [#9708](https://github.com/openova-io/openova/issues/9708) | CLD-145 Give live Sovereigns their provider-pack Kustomization | Other |
| [#9710](https://github.com/openova-io/openova/issues/9710) | CMP-150 Regions and producers: the Clusters view | Other |
| [#9715](https://github.com/openova-io/openova/issues/9715) | PRD-212 Allow file for namespace model-serving | Other |
| [#9717](https://github.com/openova-io/openova/issues/9717) | CMP-098 Sensor to the current line | Other |
| [#9718](https://github.com/openova-io/openova/issues/9718) | NET-327 Bootstrap kit profile for a managed cluster | Other |
| [#9721](https://github.com/openova-io/openova/issues/9721) | CLD-088 local pack: profile, adapter, overlay (first files-only proof) | Other |
| [#9723](https://github.com/openova-io/openova/issues/9723) | CLD-088 local pack: profile, adapter, overlay (first files-only proof) | Other |
| [#9729](https://github.com/openova-io/openova/issues/9729) | SEC-229 The hand-over identity may write the cloud values into each reader's pre | Other |
| [#9735](https://github.com/openova-io/openova/issues/9735) | CLD-162 The Huawei module and adapter take installation values as inputs | Other |
| [#9739](https://github.com/openova-io/openova/issues/9739) | CTL-410 Application controller on controller-runtime | Other |
| [#9740](https://github.com/openova-io/openova/issues/9740) | SOV-510 The catalogue is the verified kit artifact | Other |
| [#9744](https://github.com/openova-io/openova/issues/9744) | ACC-108 Admission and the session fence | Other |
| [#9747](https://github.com/openova-io/openova/issues/9747) | CMP-082 Decisions screen and the request dialogs | Other |
| [#9749](https://github.com/openova-io/openova/issues/9749) | CTL-204 Console certificate as a step of the organization-controller | Other |
| [#9755](https://github.com/openova-io/openova/issues/9755) | BSS-111 Decisions are recorded with an identifier and a sequence, and can be pub | Other |
| [#9756](https://github.com/openova-io/openova/issues/9756) | CLD-143 One Velero chart | Other |
| [#9757](https://github.com/openova-io/openova/issues/9757) | NET-165 Allow rules and enforcement, ring 4 (kernel) | Other |
| [#9773](https://github.com/openova-io/openova/issues/9773) | BSS-150 Provider modules follow a setting | Other |
| [#9774](https://github.com/openova-io/openova/issues/9774) | CLD-163 Installation literals leave shared charts and scripts | Other |
| [#9780](https://github.com/openova-io/openova/issues/9780) | CLD-146 Hetzner values leave the shared network slot; storage driver name from t | Other |
| [#9781](https://github.com/openova-io/openova/issues/9781) | CMP-072 Mode change from the screen | Other |
| [#9783](https://github.com/openova-io/openova/issues/9783) | ACC-107 Broker, tunnel and client page: a pod session from the browser | Other |
| [#9789](https://github.com/openova-io/openova/issues/9789) | CTL-415 Identity values reach every Application of a customer Organization | Other |

---

## 3. Recently merged PRs (last 36h)

| Merged | PR | Issue closed | Title |
|---|---|---|---|
| 2026-12-06T00:50 | [#9788](https://github.com/openova-io/openova/pull/9788) | #7087 | docs(ledger): plan update |
| 2026-12-06T00:09 | [#9786](https://github.com/openova-io/openova/pull/9786) | #7087 | docs(ledger): plan update |
| 2026-12-06T00:37 | [#9785](https://github.com/openova-io/openova/pull/9785) | #9517 | refactor(kit): each provider pack carries its own sovereign- |
| 2026-12-05T23:59 | [#9784](https://github.com/openova-io/openova/pull/9784) | #7087 | docs(ledger): plan update |
| 2026-12-05T23:53 | [#9782](https://github.com/openova-io/openova/pull/9782) | #7087 | docs(ledger): plan update |
| 2026-12-05T23:10 | [#9779](https://github.com/openova-io/openova/pull/9779) | #7087 | docs(ledger): plan update |
| 2026-12-05T23:54 | [#9778](https://github.com/openova-io/openova/pull/9778) | fix(api): the Phase-1 watcher judges the kit only after its  |  |
| 2026-12-05T23:46 | [#9777](https://github.com/openova-io/openova/pull/9777) | #9774 | refactor(crossplane): the adoption Composition and the cloud |
| 2026-12-05T21:56 | [#9776](https://github.com/openova-io/openova/pull/9776) | #7087 | docs(ledger): plan update |
| 2026-12-05T22:55 | [#9775](https://github.com/openova-io/openova/pull/9775) | #9773 | feat(chargeback): the six provider modules follow one settin |
| 2026-12-05T21:29 | [#9772](https://github.com/openova-io/openova/pull/9772) | #7087 | docs(ledger): plan update |
| 2026-12-05T21:33 | [#9771](https://github.com/openova-io/openova/pull/9771) | #9651 | fix(cutover): the carve-out that admits the cutover's Jobs i |
| 2026-12-05T19:37 | [#9770](https://github.com/openova-io/openova/pull/9770) | #7087 | docs(ledger): plan update |
| 2026-12-05T19:32 | [#9769](https://github.com/openova-io/openova/pull/9769) | #7087 | docs(ledger): plan update |
| 2026-12-05T19:26 | [#9768](https://github.com/openova-io/openova/pull/9768) | #7087 | docs(ledger): plan update |
| 2026-12-05T19:17 | [#9767](https://github.com/openova-io/openova/pull/9767) | #7087 | docs(ledger): plan update |
| 2026-12-05T15:20 | [#9766](https://github.com/openova-io/openova/pull/9766) | #7067 | refactor(controllers): the application-controller runs on co |
| 2026-12-06T01:56 | [#9765](https://github.com/openova-io/openova/pull/9765) | #9756 | refactor(kit): one Velero chart for every cloud, the checksu |
| 2026-12-05T22:50 | [#9764](https://github.com/openova-io/openova/pull/9764) | #9744 | feat(access): the admission policy of the session pods and t |
| 2026-12-05T12:58 | [#9763](https://github.com/openova-io/openova/pull/9763) | #9755 | feat(chargeback): every entitlement decision is recorded wit |
| 2026-12-05T12:25 | [#9762](https://github.com/openova-io/openova/pull/9762) | #7087 | docs(ledger): plan update |
| 2026-12-05T21:18 | [#9761](https://github.com/openova-io/openova/pull/9761) | #9757 | feat(network-policies): the allow files of ring 4, the kerne |
| 2026-12-05T12:04 | [#9760](https://github.com/openova-io/openova/pull/9760) | #7087 | docs(ledger): plan update |
| 2026-12-05T11:55 | [#9759](https://github.com/openova-io/openova/pull/9759) | #7087 | docs(ledger): plan update |
| 2026-12-05T18:24 | [#9758](https://github.com/openova-io/openova/pull/9758) | #9733 | fix(helm): a second build of a chart's dependencies in the s |
| 2026-12-05T11:39 | [#9754](https://github.com/openova-io/openova/pull/9754) | #7087 | docs(ledger): plan update |
| 2026-12-05T21:09 | [#9753](https://github.com/openova-io/openova/pull/9753) | #9735 | refactor(huawei): the module and the adapter take installati |
| 2026-12-05T23:58 | [#9752](https://github.com/openova-io/openova/pull/9752) | #9740 | refactor(catalogue): the catalogue of a Sovereign is the kit |
| 2026-12-05T11:12 | [#9751](https://github.com/openova-io/openova/pull/9751) | #9747 | feat(console): the Decisions screen of the posture hub and t |
| 2026-12-05T10:51 | [#9750](https://github.com/openova-io/openova/pull/9750) | #9749 | refactor(tls): the console certificate of an Organization is |

---

## 4. Theater-incident log

Caught "fix shipped but actually broken" events + the validation principle that emerged:

| When | Broken PR | Caught by | Resolving PR | Principle codified |
|---|---|---|---|---|
| 2026-05-18 23:19Z | PR [#1875](https://github.com/openova-io/openova/pull/1875) — HR.dependsOn -> Kustomization silently ignored | t27 empirical walk | PR [#1879](https://github.com/openova-io/openova/pull/1879) | **#14** HR.dependsOn cross-kind |
| 2026-05-19 01:08Z | PR [#1892](https://github.com/openova-io/openova/pull/1892) — Python jsonencode != tofu HCL | t29 `tofu plan` failure | PR [#1894](https://github.com/openova-io/openova/pull/1894) | **#15** validate IaC with the IaC evaluator |
| 2026-05-19 02:00Z | PR [#1889](https://github.com/openova-io/openova/pull/1889) — 10 annotations on Gateway, CRD cap 8 | t30 SSA dry-run reject | PR [#1898](https://github.com/openova-io/openova/pull/1898) | (#15 applied) |

**Pattern**: every theater event was caught by an empirical fresh-prov walk, never by static review.

---

## 5. Resources

- [INVIOLABLE-PRINCIPLES](https://github.com/openova-io/openova/blob/main/docs/INVIOLABLE-PRINCIPLES.md) — 15 principles
- Manual refresh: `bash /home/openova/bin/refresh-dod-dashboard.sh`
- Cron: every 15 minutes
