# OpenOva — Status Tracker

Regenerated every 15 min by `/home/openova/bin/refresh-dod-dashboard.sh`. Every `#NNNN` is a clickable GitHub link.

|  |  |
|---|---|
| Last refreshed | `2026-12-13T12:15:04Z` |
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
| [#9894](https://github.com/openova-io/openova/issues/9894) | CTL-710 Push for the Organization console and the storefront | Other |
| [#9905](https://github.com/openova-io/openova/issues/9905) | CLD-176 Bootstrap unit provisioner-access: the provisioner's API-port rule leave | Other |
| [#9909](https://github.com/openova-io/openova/issues/9909) | SEC-292 Keycloak, Harbor, Grafana and PowerDNS-Admin log in to the shared databa | Other |
| [#9914](https://github.com/openova-io/openova/issues/9914) | CLD-174 Unit module nodepool for the local and Huawei packs, proven as plain uni | Other |
| [#9923](https://github.com/openova-io/openova/issues/9923) | CMP-131 Daily snapshot, history route and screen; the unread history bucket goes | Other |
| [#9926](https://github.com/openova-io/openova/issues/9926) | SOV-331 The planted pool-domain credential leaves a child Sovereign | Other |
| [#9934](https://github.com/openova-io/openova/issues/9934) | CLD-177 Admission rule on the module address of a Workspace | Other |
| [#9937](https://github.com/openova-io/openova/issues/9937) | AIP-285 A usage record lands in the billing engine | Other |
| [#9941](https://github.com/openova-io/openova/issues/9941) | INF-220 Unit module day2/virtualmachine for the reference and local packs | Other |
| [#9943](https://github.com/openova-io/openova/issues/9943) | BSS-132 Delete the money path of model usage in order capture | Other |
| [#9948](https://github.com/openova-io/openova/issues/9948) | CLD-175 NodePool definition with its two Compositions | Other |
| [#9953](https://github.com/openova-io/openova/issues/9953) | BSS-201 Collector interface and registry; the existing collector behind it | Other |
| [#9963](https://github.com/openova-io/openova/issues/9963) | CMP-076 Delete the parent's enforce patch | Other |
| [#9968](https://github.com/openova-io/openova/issues/9968) | PRD-307 The release train switches transcription on and declares model-transcrip | Other |
| [#9971](https://github.com/openova-io/openova/issues/9971) | BSS-133 The engine books request counts and audio seconds | Other |
| [#9976](https://github.com/openova-io/openova/issues/9976) | PRD-512 OpenBao: partner client-certificate role and its policy line | Other |
| [#9982](https://github.com/openova-io/openova/issues/9982) | CMP-113 Continuity and the Resilience screen | Other |
| [#9987](https://github.com/openova-io/openova/issues/9987) | CMP-074 Lock stage policy to deny | Other |
| [#9988](https://github.com/openova-io/openova/issues/9988) | NET-310 Cilium 1.20 | Other |
| [#9994](https://github.com/openova-io/openova/issues/9994) | BSS-202 Bill file collector (FOCUS) | Other |
| [#9997](https://github.com/openova-io/openova/issues/9997) | PRD-511 Keycloak chart option and its kit key | Other |
| [#10012](https://github.com/openova-io/openova/issues/10012) | SOV-182 The API takes its company-host fallbacks from the Sovereign's variables | Other |
| [#10014](https://github.com/openova-io/openova/issues/10014) | AIP-203 Chart platform/kagent, Blueprint file, conformance agent and check | Other |
| [#10015](https://github.com/openova-io/openova/issues/10015) | BSS-107 An engine without packages adopts the committed offer; publication outco | Other |
| [#10017](https://github.com/openova-io/openova/issues/10017) | ACC-111 Recording store: bucket, ingest, chain, manifest, signature | Other |
| [#10018](https://github.com/openova-io/openova/issues/10018) | AIP-321 A Sovereign without a model sign-in reaches its parent's gateway | Other |
| [#10036](https://github.com/openova-io/openova/issues/10036) | INF-230 VirtualMachine definition, two Compositions, catalogue format | Other |
| [#10057](https://github.com/openova-io/openova/issues/10057) | ACC-122 Console: targets, requests, approvals, sessions | Other |
| [#10058](https://github.com/openova-io/openova/issues/10058) | CMP-125 OSCAL export | Other |
| [#10064](https://github.com/openova-io/openova/issues/10064) | ACC-112 Playback, the player page and the integrity checks | Other |
| [#10067](https://github.com/openova-io/openova/issues/10067) | CMP-141 Organization view | Other |
| [#10070](https://github.com/openova-io/openova/issues/10070) | SVC-320 The postgres contract, in-cluster | Other |
| [#10089](https://github.com/openova-io/openova/issues/10089) | NET-181 Edge node pool, added beside the current entry | Other |
| [#10093](https://github.com/openova-io/openova/issues/10093) | PRD-504 Registrar | Other |
| [#10096](https://github.com/openova-io/openova/issues/10096) | SOV-260 Step 3 takes closure-copy as its body; steps 1, 2 and 8 deleted; the seq | Other |
| [#10101](https://github.com/openova-io/openova/issues/10101) | CTL-207 Delete the legacy overlay, the pipeline state and the second client | Other |
| [#10104](https://github.com/openova-io/openova/issues/10104) | AIP-226 bp-ops-records: chart, Blueprint file, slot 83, caller entry and check | Other |
| [#10116](https://github.com/openova-io/openova/issues/10116) | ACC-201 Spike: text for review, and the model's fit | Other |
| [#10120](https://github.com/openova-io/openova/issues/10120) | CLD-221 Object storage, native side: unit module day2/objectbucket and Compositi | Other |
| [#10122](https://github.com/openova-io/openova/issues/10122) | AIP-280 Traces from gateway and agent runtime to the cluster collector | Other |
| [#10128](https://github.com/openova-io/openova/issues/10128) | NET-182 Gateway listeners bind on edge nodes only | Other |
| [#10131](https://github.com/openova-io/openova/issues/10131) | BSS-104 Order capture prices from the committed offer | Other |
| [#10142](https://github.com/openova-io/openova/issues/10142) | PRD-209 Publish bp-cortex | Other |
| [#10148](https://github.com/openova-io/openova/issues/10148) | SVC-290 Native object bucket and the swap test | Other |
| [#10151](https://github.com/openova-io/openova/issues/10151) | CLD-222 PostgreSQL, native side: unit module day2/postgresinstance and Compositi | Other |
| [#10163](https://github.com/openova-io/openova/issues/10163) | CTL-208 Delete the org-tenants Flux source | Other |
| [#10171](https://github.com/openova-io/openova/issues/10171) | NET-183 Close the old entry | Other |
| [#10174](https://github.com/openova-io/openova/issues/10174) | AIP-241 Correlator: template, schema, prompt, evaluation set, and the evaluation | Other |
| [#10179](https://github.com/openova-io/openova/issues/10179) | CLD-151 Huawei plug-in chart; the route job leaves the shared network chart | Other |
| [#10183](https://github.com/openova-io/openova/issues/10183) | SVC-330 Native PostgreSQL | Other |
| [#10187](https://github.com/openova-io/openova/issues/10187) | AIP-228 Console pages: incident list, incident with timeline and actions, judgem | Other |
| [#10197](https://github.com/openova-io/openova/issues/10197) | BSS-122 On a Sovereign the engine settles invoices from the wallet | Other |
| [#10200](https://github.com/openova-io/openova/issues/10200) | ACC-131 Kind ssh with signed certificates | Other |
| [#10204](https://github.com/openova-io/openova/issues/10204) | PRD-505 Authorisation conformance workflow | Other |
| [#10207](https://github.com/openova-io/openova/issues/10207) | AIP-242 Investigator | Other |
| [#10210](https://github.com/openova-io/openova/issues/10210) | PRD-506 Gate checks for slice B1 | Other |
| [#10214](https://github.com/openova-io/openova/issues/10214) | NET-184 A load balancer per region | Other |
| [#10219](https://github.com/openova-io/openova/issues/10219) | SVC-300 Catalogue choices on the Sovereign kind and the admin screen | Other |
| [#10223](https://github.com/openova-io/openova/issues/10223) | NET-254 The Coraza filter file on every edge node, read by cilium-envoy from a r | Other |
| [#10227](https://github.com/openova-io/openova/issues/10227) | INF-240 Blueprint bp-virtual-machine; flip INF-G03 | Other |
| [#10234](https://github.com/openova-io/openova/issues/10234) | CLD-152 cloud-controller: load-balancer members and route runs follow Node event | Other |
| [#10245](https://github.com/openova-io/openova/issues/10245) | AIP-181 Remove the per-Organization gateway and the proxy shell from the funnel | Other |
| [#10247](https://github.com/openova-io/openova/issues/10247) | PRD-210 The release train installs the AI hub and declares product-ai-hub | Other |
| [#10252](https://github.com/openova-io/openova/issues/10252) | ACC-132 Kind database: PostgreSQL command-line workbench | Other |
| [#10256](https://github.com/openova-io/openova/issues/10256) | NET-171 Organization fence: two labelled exceptions for the open-banking product | Other |
| [#10263](https://github.com/openova-io/openova/issues/10263) | PRD-308 Route that stores a user-supplied credential for an Application | Other |
| [#10267](https://github.com/openova-io/openova/issues/10267) | AIP-204 The agent platform's cluster mode in the kit, and the writer of an Organ | Other |
| [#10273](https://github.com/openova-io/openova/issues/10273) | PRD-301 MCP tools for agents | Other |
| [#10297](https://github.com/openova-io/openova/issues/10297) | CMP-156 Machine reports in the read model | Other |
| [#10303](https://github.com/openova-io/openova/issues/10303) | PRD-302 Sandboxed fetch Job and the Git connector | Other |
| [#10310](https://github.com/openova-io/openova/issues/10310) | AIP-182 Delete the gateway client, per-user key issuing and the administrator-to | Other |
| [#10316](https://github.com/openova-io/openova/issues/10316) | BSS-109 The Organization console and the back office read the offer | Other |
| [#10321](https://github.com/openova-io/openova/issues/10321) | CTL-220 Batch D1: the marketplace setting from Git | Other |
| [#10325](https://github.com/openova-io/openova/issues/10325) | ACC-230 Live observation | Other |
| [#10328](https://github.com/openova-io/openova/issues/10328) | BSS-105 The storefront reads one offer | Other |
| [#10331](https://github.com/openova-io/openova/issues/10331) | BSS-170 The storefront's application list is generated | Other |
| [#10333](https://github.com/openova-io/openova/issues/10333) | AIP-243 Scribe; the Blueprint file; the evaluation check | Other |
| [#10336](https://github.com/openova-io/openova/issues/10336) | ACC-133 Organization isolation journey | Other |
| [#10339](https://github.com/openova-io/openova/issues/10339) | ACC-123 The console pod shell opens an access session | Other |
| [#10343](https://github.com/openova-io/openova/issues/10343) | NET-200 Entry failover by DNS | Other |
| [#10346](https://github.com/openova-io/openova/issues/10346) | PRD-507 Publish bp-fingate and bp-fingate-sandbox | Other |
| [#10350](https://github.com/openova-io/openova/issues/10350) | NET-256 The native firewall's unit module for the reference pack, proven as a pl | Other |
| [#10356](https://github.com/openova-io/openova/issues/10356) | PRD-305 Web connector and scheduled sync | Other |
| [#10358](https://github.com/openova-io/openova/issues/10358) | BSS-123 Delete the recurring card subscription and the second invoice system | Other |
| [#10363](https://github.com/openova-io/openova/issues/10363) | PRD-303 Chat front end with the user's identity | Other |
| [#10365](https://github.com/openova-io/openova/issues/10365) | INF-320 Sources declared and cloud-account; remaining rules; check INF-G04 | Other |
| [#10368](https://github.com/openova-io/openova/issues/10368) | BSS-203 Neutral meter class | Other |
| [#10372](https://github.com/openova-io/openova/issues/10372) | CTL-222 Batch D2: console sidebar overrides from Git | Other |
| [#10380](https://github.com/openova-io/openova/issues/10380) | MIG-101 Module skeleton and API types | Other |
| [#10383](https://github.com/openova-io/openova/issues/10383) | AIP-183 Delete kit slot 80 and what points at it | Other |
| [#10387](https://github.com/openova-io/openova/issues/10387) | AIP-190 Delete credential seeding and refresh outside Axon | Other |
| [#10391](https://github.com/openova-io/openova/issues/10391) | CTL-802 Promotion: a writer lease on the witness and a one-commit writer value | Other |
| [#10394](https://github.com/openova-io/openova/issues/10394) | AIP-185 Remove the old gateway from the umbrella chart's policies | Other |
| [#10397](https://github.com/openova-io/openova/issues/10397) | BSS-103 The organization-controller reads the committed offer | Other |
| [#10400](https://github.com/openova-io/openova/issues/10400) | ACC-140 Framework mapping as data; runbook | Other |
| [#10401](https://github.com/openova-io/openova/issues/10401) | ACC-202 Rule file, matcher, findings | Other |
| [#10402](https://github.com/openova-io/openova/issues/10402) | BSS-108 Delete plans and add-ons from the catalog service | Other |
| [#10403](https://github.com/openova-io/openova/issues/10403) | BSS-142 Payment-provider keys leave the database | Other |
| [#10404](https://github.com/openova-io/openova/issues/10404) | NET-257 The WebApplicationFirewall definition with waf-coraza and waf-native, an | Other |
| [#10405](https://github.com/openova-io/openova/issues/10405) | PRD-510 The release train installs open banking and declares product-open-bankin | Other |

---

## 3. Recently merged PRs (last 36h)

| Merged | PR | Issue closed | Title |
|---|---|---|---|
| 2026-12-13T12:10 | [#10399](https://github.com/openova-io/openova/pull/10399) | #7087 | docs(ledger): plan update |
| 2026-12-13T10:35 | [#10396](https://github.com/openova-io/openova/pull/10396) | #7087 | docs(ledger): plan update |
| 2026-12-13T11:19 | [#10395](https://github.com/openova-io/openova/pull/10395) | #10394 | refactor(catalyst-chart): remove the old gateway from the um |
| 2026-12-13T10:15 | [#10393](https://github.com/openova-io/openova/pull/10393) | #7087 | docs(ledger): plan update |
| 2026-12-13T10:17 | [#10392](https://github.com/openova-io/openova/pull/10392) | #10351 | fix(tests): a Workspace template with a placeholder name is  |
| 2026-12-13T09:26 | [#10390](https://github.com/openova-io/openova/pull/10390) | #7087 | docs(ledger): plan update |
| 2026-12-13T11:07 | [#10389](https://github.com/openova-io/openova/pull/10389) | #10387 | refactor(catalyst-api): delete credential seeding and refres |
| 2026-12-13T07:54 | [#10388](https://github.com/openova-io/openova/pull/10388) | #7087 | docs(ledger): plan update |
| 2026-12-13T07:48 | [#10386](https://github.com/openova-io/openova/pull/10386) | #7087 | docs(ledger): plan update |
| 2026-12-13T07:36 | [#10385](https://github.com/openova-io/openova/pull/10385) | #7087 | docs(ledger): plan update |
| 2026-12-13T09:58 | [#10384](https://github.com/openova-io/openova/pull/10384) | #10383 | refactor(bootstrap-kit): delete kit slot 80 and what points  |
| 2026-12-13T07:27 | [#10382](https://github.com/openova-io/openova/pull/10382) | #7087 | docs(ledger): plan update |
| 2026-12-13T09:26 | [#10381](https://github.com/openova-io/openova/pull/10381) | #10380 | feat(vm-migration): the Go module of the migration product a |
| 2026-12-13T07:12 | [#10379](https://github.com/openova-io/openova/pull/10379) | #7087 | docs(ledger): plan update |
| 2026-12-13T06:03 | [#10378](https://github.com/openova-io/openova/pull/10378) | #7087 | docs(ledger): plan update |
| 2026-12-13T05:54 | [#10377](https://github.com/openova-io/openova/pull/10377) | #7087 | docs(ledger): plan update |
| 2026-12-13T05:49 | [#10376](https://github.com/openova-io/openova/pull/10376) | #7087 | docs(ledger): plan update |
| 2026-12-13T05:37 | [#10374](https://github.com/openova-io/openova/pull/10374) | #7087 | docs(ledger): plan update |
| 2026-12-13T09:25 | [#10373](https://github.com/openova-io/openova/pull/10373) | #10372 | refactor(catalyst-api): the console sidebar overrides are a  |
| 2026-12-13T05:17 | [#10371](https://github.com/openova-io/openova/pull/10371) | #7087 | docs(ledger): plan update |
| 2026-12-13T08:15 | [#10370](https://github.com/openova-io/openova/pull/10370) | #10368 | refactor(chargeback): every usage line carries a neutral met |
| 2026-12-13T10:38 | [#10369](https://github.com/openova-io/openova/pull/10369) | #10365 | feat(machines): the sources declared and cloud-account, the  |
| 2026-12-13T05:01 | [#10367](https://github.com/openova-io/openova/pull/10367) | #7087 | docs(ledger): plan update |
| 2026-12-13T07:57 | [#10366](https://github.com/openova-io/openova/pull/10366) | #10363 | feat(librechat): chat forwards the user token to cortex (PRD |
| 2026-12-13T04:51 | [#10364](https://github.com/openova-io/openova/pull/10364) | #7087 | docs(ledger): plan update |
| 2026-12-13T04:46 | [#10362](https://github.com/openova-io/openova/pull/10362) | #7087 | docs(ledger): plan update |
| 2026-12-13T04:42 | [#10361](https://github.com/openova-io/openova/pull/10361) | #7087 | docs(ledger): plan update |
| 2026-12-13T07:39 | [#10360](https://github.com/openova-io/openova/pull/10360) | #10356 | feat(cortex): web connector and a CronJob per scheduled sour |
| 2026-12-13T06:38 | [#10359](https://github.com/openova-io/openova/pull/10359) | #10358 | refactor(billing): checkout is paid from credit only; the ca |
| 2026-12-12T16:54 | [#10357](https://github.com/openova-io/openova/pull/10357) | #7087 | docs(ledger): plan update |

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
