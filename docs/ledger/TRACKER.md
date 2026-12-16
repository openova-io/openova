# OpenOva — Status Tracker

Regenerated every 15 min by `/home/openova/bin/refresh-dod-dashboard.sh`. Every `#NNNN` is a clickable GitHub link.

|  |  |
|---|---|
| Last refreshed | `2026-12-16T12:00:04Z` |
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
| [#10409](https://github.com/openova-io/openova/issues/10409) | BSS-301 Instance identity and the usage statement intake (parent side) | Other |
| [#10421](https://github.com/openova-io/openova/issues/10421) | ACC-221 Spike: RDP with a directory account checked out for the session | Other |
| [#10422](https://github.com/openova-io/openova/issues/10422) | AIP-184 Delete the charts, the bridge sidecar and their builds | Other |
| [#10426](https://github.com/openova-io/openova/issues/10426) | ACC-260 Remove the shared-secret leg of the exec proxy | Other |
| [#10429](https://github.com/openova-io/openova/issues/10429) | BSS-112 Enforcement runs on events; the HTTP doors are deleted | Other |
| [#10430](https://github.com/openova-io/openova/issues/10430) | INF-250 Image catalogue routes | Other |
| [#10433](https://github.com/openova-io/openova/issues/10433) | MIG-102 Definitions, chart skeleton, Blueprint file | Other |
| [#10446](https://github.com/openova-io/openova/issues/10446) | INF-340 Console: ownership and inventory health | Other |
| [#10449](https://github.com/openova-io/openova/issues/10449) | INF-330 Account source on by default, coverage rule; flip INF-G04 | Other |
| [#10454](https://github.com/openova-io/openova/issues/10454) | BSS-160 The platform collector meters a virtual machine Application | Other |
| [#10455](https://github.com/openova-io/openova/issues/10455) | SEC-252 A secondary region's issuers are signed by the primary | Other |
| [#10462](https://github.com/openova-io/openova/issues/10462) | INF-420 Runner SSH mode, trust on declared machines, identity rules; check INF-G | Other |
| [#10468](https://github.com/openova-io/openova/issues/10468) | PRD-701 Portal: catalogue from the documents, application form, status, sandbox  | Other |
| [#10474](https://github.com/openova-io/openova/issues/10474) | MIG-111 vmcopy: copy loop, result format, file reader, fetch | Other |
| [#10477](https://github.com/openova-io/openova/issues/10477) | AIP-244 Coordinator and problem-manager, with their rule functions | Other |
| [#10483](https://github.com/openova-io/openova/issues/10483) | INF-260 Console: Virtual machines | Other |
| [#10488](https://github.com/openova-io/openova/issues/10488) | ACC-222 Kind rdp | Other |
| [#10495](https://github.com/openova-io/openova/issues/10495) | ACC-203 Tool server for the review agents | Other |
| [#10504](https://github.com/openova-io/openova/issues/10504) | CTL-810 Delete the legacy promoter and failback templates | Other |
| [#10506](https://github.com/openova-io/openova/issues/10506) | PRD-702 Bank-admin screens: approvals, pins, delivery replay | Other |
| [#10511](https://github.com/openova-io/openova/issues/10511) | MIG-113 vSphere control and change tracking | Other |
| [#10512](https://github.com/openova-io/openova/issues/10512) | NET-140 Delete mesh establishment from the API | Other |
| [#10517](https://github.com/openova-io/openova/issues/10517) | MIG-112 Worker image and conversion | Other |
| [#10526](https://github.com/openova-io/openova/issues/10526) | BSS-302 An instance reports its usage (child side) | Other |
| [#10529](https://github.com/openova-io/openova/issues/10529) | INF-430 Scans over SSH; flip INF-G05 | Other |
| [#10533](https://github.com/openova-io/openova/issues/10533) | AIP-245 Fixer; tool propose_change; change-proposal route; change_links | Other |
| [#10550](https://github.com/openova-io/openova/issues/10550) | ACC-204 End and hold; dispositions; review screen | Other |
| [#10552](https://github.com/openova-io/openova/issues/10552) | NET-259 The console shows each Gateway's firewall state and commits the sovereig | Other |
| [#10556](https://github.com/openova-io/openova/issues/10556) | PRD-607 OpenBao: transit signing lines for an Application | Other |
| [#10560](https://github.com/openova-io/openova/issues/10560) | ACC-245 Machines as SSH targets | Other |
| [#10561](https://github.com/openova-io/openova/issues/10561) | INF-440 Runner patch task | Other |
| [#10567](https://github.com/openova-io/openova/issues/10567) | SOV-311 The central DNS provider's key and endpoint are deleted from the kit, th | Other |
| [#10576](https://github.com/openova-io/openova/issues/10576) | BSS-303 The standalone installation option is proven in CI | Other |
| [#10580](https://github.com/openova-io/openova/issues/10580) | CTL-610 Rebuild-from-Git drill | Other |
| [#10588](https://github.com/openova-io/openova/issues/10588) | MIG-121 Controller manager, SourceProvider reconciler, chart templates | Other |
| [#10591](https://github.com/openova-io/openova/issues/10591) | PRD-601 Domestic payments with detached signatures and idempotency | Other |
| [#10597](https://github.com/openova-io/openova/issues/10597) | CMP-155 Access signals on the posture hub | Other |
| [#10599](https://github.com/openova-io/openova/issues/10599) | INF-450 MaintenanceWindow, PatchPolicy and the roll-out logic | Other |
| [#10608](https://github.com/openova-io/openova/issues/10608) | BSS-125 A credited wallet settles open invoices at once | Other |
| [#10617](https://github.com/openova-io/openova/issues/10617) | ACC-211 Kind web: a recorded browser per session | Other |
| [#10624](https://github.com/openova-io/openova/issues/10624) | NET-228 Cutover branches, generator branch and stale comments | Other |
| [#10630](https://github.com/openova-io/openova/issues/10630) | PRD-703 Release the portal | Other |
| [#10633](https://github.com/openova-io/openova/issues/10633) | SOV-810 Mothership mode complete | Other |
| [#10644](https://github.com/openova-io/openova/issues/10644) | MIG-128 NetworkMap and StorageMap reconcilers | Other |
| [#10647](https://github.com/openova-io/openova/issues/10647) | PRD-602 Domestic scheduled payments and standing orders | Other |
| [#10649](https://github.com/openova-io/openova/issues/10649) | SOV-520 release-sync: closure first, then the local tag | Other |
| [#10651](https://github.com/openova-io/openova/issues/10651) | MIG-124 Landing contract on the local pack | Other |
| [#10656](https://github.com/openova-io/openova/issues/10656) | SEC-272 Image-signature rule for platform images, in audit, verified with the re | Other |
| [#10663](https://github.com/openova-io/openova/issues/10663) | SOV-420 ownership-pivot, part 2: facts and base Workspace committed, step added  | Other |
| [#10666](https://github.com/openova-io/openova/issues/10666) | NET-258 An hourly proof of WAF-1 and WAF-2 for each firewall writes its status | Other |

---

## 3. Recently merged PRs (last 36h)

| Merged | PR | Issue closed | Title |
|---|---|---|---|
| 2026-12-16T11:51 | [#10665](https://github.com/openova-io/openova/pull/10665) | #7087 | docs(ledger): plan update |
| 2026-12-16T11:29 | [#10662](https://github.com/openova-io/openova/pull/10662) | #7087 | docs(ledger): plan update |
| 2026-12-16T11:07 | [#10661](https://github.com/openova-io/openova/pull/10661) | #7087 | docs(ledger): plan update |
| 2026-12-16T11:25 | [#10660](https://github.com/openova-io/openova/pull/10660) | #10644 | fix(vm-migration): the guest-boot proof of the worker image  |
| 2026-12-16T10:45 | [#10659](https://github.com/openova-io/openova/pull/10659) | #7087 | docs(ledger): plan update |
| 2026-12-16T09:57 | [#10658](https://github.com/openova-io/openova/pull/10658) | #7087 | docs(ledger): plan update |
| 2026-12-16T11:38 | [#10657](https://github.com/openova-io/openova/pull/10657) | #10656 | feat(kyverno-policies): image-signature rule in audit, verif |
| 2026-12-16T09:40 | [#10655](https://github.com/openova-io/openova/pull/10655) | #7087 | docs(ledger): plan update |
| 2026-12-16T10:36 | [#10654](https://github.com/openova-io/openova/pull/10654) | #10651 | feat(local): the landing contract on the local pack (MIG-124 |
| 2026-12-16T09:18 | [#10650](https://github.com/openova-io/openova/pull/10650) | #7087 | docs(ledger): plan update |
| 2026-12-16T09:06 | [#10648](https://github.com/openova-io/openova/pull/10648) | #7087 | docs(ledger): plan update |
| 2026-12-16T08:39 | [#10646](https://github.com/openova-io/openova/pull/10646) | #7087 | docs(ledger): plan update |
| 2026-12-16T11:45 | [#10645](https://github.com/openova-io/openova/pull/10645) | #10644 | feat(vm-migration): network map and storage map reconcilers  |
| 2026-12-16T08:34 | [#10643](https://github.com/openova-io/openova/pull/10643) | #7087 | docs(ledger): plan update |
| 2026-12-16T08:06 | [#10642](https://github.com/openova-io/openova/pull/10642) | #7087 | docs(ledger): plan update |
| 2026-12-16T07:53 | [#10641](https://github.com/openova-io/openova/pull/10641) | #7087 | docs(ledger): plan update |
| 2026-12-16T07:37 | [#10640](https://github.com/openova-io/openova/pull/10640) | #7087 | docs(ledger): plan update |
| 2026-12-16T06:42 | [#10639](https://github.com/openova-io/openova/pull/10639) | #7087 | docs(ledger): plan update |
| 2026-12-15T10:41 | [#10638](https://github.com/openova-io/openova/pull/10638) | #7087 | docs(ledger): plan update |
| 2026-12-15T10:29 | [#10637](https://github.com/openova-io/openova/pull/10637) | #7087 | docs(ledger): plan update |
| 2026-12-15T00:45 | [#10636](https://github.com/openova-io/openova/pull/10636) | #7087 | docs(ledger): plan update |
| 2026-12-16T11:42 | [#10634](https://github.com/openova-io/openova/pull/10634) | #10633 | feat(catalyst-api): mothership mode reads its own variables  |
| 2026-12-14T23:57 | [#10632](https://github.com/openova-io/openova/pull/10632) | #7087 | docs(ledger): plan update |
| 2026-12-15T01:38 | [#10631](https://github.com/openova-io/openova/pull/10631) | #10630 | feat(fingate): release the portal in the chart with check PR |
| 2026-12-14T23:29 | [#10629](https://github.com/openova-io/openova/pull/10629) | #7087 | docs(ledger): plan update |
| 2026-12-14T23:27 | [#10628](https://github.com/openova-io/openova/pull/10628) | #7087 | docs(ledger): plan update |
| 2026-12-14T22:52 | [#10627](https://github.com/openova-io/openova/pull/10627) | #7087 | docs(ledger): plan update |
| 2026-12-14T23:18 | [#10626](https://github.com/openova-io/openova/pull/10626) | #10248 | fix(self-sovereign-cutover): the chart test checks the three |
| 2026-12-15T00:53 | [#10625](https://github.com/openova-io/openova/pull/10625) | #10624 | chore: delete the pivot branch of the placement renderer and |
| 2026-12-14T22:18 | [#10623](https://github.com/openova-io/openova/pull/10623) | #7087 | docs(ledger): plan update |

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
