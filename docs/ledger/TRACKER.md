# OpenOva — Status Tracker

Regenerated every 15 min by `/home/openova/bin/refresh-dod-dashboard.sh`. Every `#NNNN` is a clickable GitHub link.

|  |  |
|---|---|
| Last refreshed | `2026-12-18T06:15:03Z` |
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
| [#10669](https://github.com/openova-io/openova/issues/10669) | ACC-212 Sign-in fill for web targets | Other |
| [#10673](https://github.com/openova-io/openova/issues/10673) | INF-455 Run routes; check INF-G06 | Other |
| [#10677](https://github.com/openova-io/openova/issues/10677) | MIG-120 Package landing: the landing Workspace in Go | Other |
| [#10680](https://github.com/openova-io/openova/issues/10680) | SOV-250 registry-pivot only removes the origin endpoint | Other |
| [#10682](https://github.com/openova-io/openova/issues/10682) | PRD-605 Outbox relay and the events operations | Other |
| [#10683](https://github.com/openova-io/openova/issues/10683) | SEC-273 Image verification denies; check SEC-G14 | Other |
| [#10690](https://github.com/openova-io/openova/issues/10690) | MIG-122 Plan validation | Other |
| [#10699](https://github.com/openova-io/openova/issues/10699) | SEC-274 Delete the second image verifier: kit slot 32 and platform/sigstore | Other |
| [#10715](https://github.com/openova-io/openova/issues/10715) | SEC-224 Roll-out: products/catalyst | Other |
| [#10721](https://github.com/openova-io/openova/issues/10721) | SOV-530 Offline bundle load | Other |
| [#10725](https://github.com/openova-io/openova/issues/10725) | ACC-205 Frame tool for the review agents | Other |
| [#10728](https://github.com/openova-io/openova/issues/10728) | INF-510 TestScope, scope rules, generated egress and kill handling | Other |
| [#10731](https://github.com/openova-io/openova/issues/10731) | SEC-275 The image-signature rule moves to the newer policy kind | Other |
| [#10737](https://github.com/openova-io/openova/issues/10737) | INF-490 Policy intent routes and screens | Other |
| [#10745](https://github.com/openova-io/openova/issues/10745) | INF-480 Hardening remediation | Other |
| [#10748](https://github.com/openova-io/openova/issues/10748) | INF-465 Adoption of discovered machines | Other |
| [#10755](https://github.com/openova-io/openova/issues/10755) | SEC-248 Census limit lowered after the chart roll-out | Other |
| [#10758](https://github.com/openova-io/openova/issues/10758) | SOV-720 Kubernetes upgrade by system-upgrade-controller | Other |
| [#10764](https://github.com/openova-io/openova/issues/10764) | INF-910 Windows Server 2022 and later over SSH: facts, pending-update report, pa | Other |
| [#10767](https://github.com/openova-io/openova/issues/10767) | PRD-603 Funds confirmation and variable recurring payments | Other |
| [#10774](https://github.com/openova-io/openova/issues/10774) | SOV-435 parent-release: key revocation, access revocation, release call, custody | Other |
| [#10776](https://github.com/openova-io/openova/issues/10776) | INF-515 Kill route; check INF-G07 | Other |
| [#10779](https://github.com/openova-io/openova/issues/10779) | ACC-213 Graphical database tool | Other |
| [#10783](https://github.com/openova-io/openova/issues/10783) | SEC-207 Fence the legacy cluster-wide store | Other |
| [#10788](https://github.com/openova-io/openova/issues/10788) | INF-930 Source type hypervisor | Other |
| [#10791](https://github.com/openova-io/openova/issues/10791) | NET-328 Console: the cluster class is a choice, and features follow its capabili | Other |
| [#10792](https://github.com/openova-io/openova/issues/10792) | SOV-440 The offline-key restore drill | Other |
| [#10795](https://github.com/openova-io/openova/issues/10795) | SOV-765 Ring switches by commit | Other |
| [#10797](https://github.com/openova-io/openova/issues/10797) | SOV-440 The offline-key restore drill | Other |
| [#10799](https://github.com/openova-io/openova/issues/10799) | CMP-069 Engine to the 1.20 line | Other |
| [#10802](https://github.com/openova-io/openova/issues/10802) | FND-136 The conformance pack restarts a node and judges what comes back | Other |
| [#10807](https://github.com/openova-io/openova/issues/10807) | SOV-147 Duplicate keys leave the variables ConfigMap of first boot | Other |
| [#10808](https://github.com/openova-io/openova/issues/10808) | SOV-740 Maintenance window on the base Workspace | Other |
| [#10814](https://github.com/openova-io/openova/issues/10814) | ACC-250 Regional brokers | Other |
| [#10820](https://github.com/openova-io/openova/issues/10820) | INF-470 VirtualMachineSnapshot and pre-patch snapshots | Other |
| [#10824](https://github.com/openova-io/openova/issues/10824) | SEC-238 Delete the cross-region Secret copies of the API | Other |
| [#10825](https://github.com/openova-io/openova/issues/10825) | MIG-123 Migration reconciler: prepare, initial copy, synchronisation | Other |
| [#10827](https://github.com/openova-io/openova/issues/10827) | ACC-240 Platform nodes as SSH targets, without the static key | Other |
| [#10828](https://github.com/openova-io/openova/issues/10828) | SOV-270 The proof exercises certificate, mail, Organization and inbound | Other |
| [#10837](https://github.com/openova-io/openova/issues/10837) | CMP-068 Pod security: enforce baseline on Organization namespaces | Other |
| [#10843](https://github.com/openova-io/openova/issues/10843) | INF-460 Enrolment of discovered machines | Other |
| [#10844](https://github.com/openova-io/openova/issues/10844) | INF-910 Windows Server 2022 and later over SSH: facts, pending-update report, pa | Other |
| [#10845](https://github.com/openova-io/openova/issues/10845) | MIG-123 Migration reconciler: prepare, initial copy, synchronisation | Other |
| [#10851](https://github.com/openova-io/openova/issues/10851) | SEC-262 External Secrets to 0.16.2 and every manifest to the v1 API | Other |
| [#10867](https://github.com/openova-io/openova/issues/10867) | SEC-170 Existing clusters: tokens, etcd encryption, seal migration, salt | Other |
| [#10868](https://github.com/openova-io/openova/issues/10868) | SOV-437 The provisioner's access rule is moved and emptied at hand-over | Other |
| [#10870](https://github.com/openova-io/openova/issues/10870) | SOV-730 Cloud credential rotation on schedule and on request | Other |
| [#10873](https://github.com/openova-io/openova/issues/10873) | SOV-710 Node scaling by Git commit | Other |
| [#10875](https://github.com/openova-io/openova/issues/10875) | SOV-436 No static SSH key on a Sovereign's nodes | Other |
| [#10882](https://github.com/openova-io/openova/issues/10882) | SOV-450 Read-only adoption and the parent's post-hand-over hooks are deleted | Other |
| [#10886](https://github.com/openova-io/openova/issues/10886) | INF-530 Rules of engagement and provider terms in the runbook | Other |
| [#10890](https://github.com/openova-io/openova/issues/10890) | INF-520 Agent tool and approval screens | Other |
| [#10902](https://github.com/openova-io/openova/issues/10902) | INF-520 Agent tool and approval screens | Other |
| [#10903](https://github.com/openova-io/openova/issues/10903) | INF-920 Windows before 2022 over HTTPS remote management with a rotated password | Other |
| [#10904](https://github.com/openova-io/openova/issues/10904) | MIG-129 Hooks, events, and the helper sub-commands of cutover | Other |
| [#10914](https://github.com/openova-io/openova/issues/10914) | PRD-604 Release payments, funds confirmation and recurring payments | Other |

---

## 3. Recently merged PRs (last 36h)

| Merged | PR | Issue closed | Title |
|---|---|---|---|
| 2026-12-18T05:31 | [#10923](https://github.com/openova-io/openova/pull/10923) | #7087 | docs(ledger): plan update |
| 2026-12-18T05:26 | [#10922](https://github.com/openova-io/openova/pull/10922) | #10817 | fix(kit): slot 52 reads the writer region with the fallback  |
| 2026-12-18T03:45 | [#10921](https://github.com/openova-io/openova/pull/10921) | #7087 | docs(ledger): plan update |
| 2026-12-18T01:46 | [#10920](https://github.com/openova-io/openova/pull/10920) | #10810 | fix(kyverno-policies): the model render test counts the chec |
| 2026-12-18T00:07 | [#10919](https://github.com/openova-io/openova/pull/10919) | #7087 | docs(ledger): plan update |
| 2026-12-18T00:31 | [#10918](https://github.com/openova-io/openova/pull/10918) | fix(organization): the test scheme knows the kinds Reconcile |  |
| 2026-12-18T04:03 | [#10917](https://github.com/openova-io/openova/pull/10917) | test(sovereign-ops): the dispatch test builds the list of su |  |
| 2026-12-17T21:25 | [#10916](https://github.com/openova-io/openova/pull/10916) | #7087 | docs(ledger): plan update |
| 2026-12-18T03:28 | [#10915](https://github.com/openova-io/openova/pull/10915) | #10914 | feat(fingate): release payments, funds confirmation and recu |
| 2026-12-17T20:58 | [#10913](https://github.com/openova-io/openova/pull/10913) | #7087 | docs(ledger): plan update |
| 2026-12-17T21:16 | [#10912](https://github.com/openova-io/openova/pull/10912) | fix(api): wait for the policy report before reading the by-n |  |
| 2026-12-17T20:10 | [#10911](https://github.com/openova-io/openova/pull/10911) | #7087 | docs(ledger): plan update |
| 2026-12-17T18:41 | [#10910](https://github.com/openova-io/openova/pull/10910) | #7087 | docs(ledger): plan update |
| 2026-12-18T03:23 | [#10909](https://github.com/openova-io/openova/pull/10909) | #10870 | feat(sovereign-ops): rotate the cloud credential on schedule |
| 2026-12-18T02:11 | [#10908](https://github.com/openova-io/openova/pull/10908) | #10903 | feat(machines): patch Windows before 2022 over HTTPS remote  |
| 2026-12-17T23:17 | [#10907](https://github.com/openova-io/openova/pull/10907) | #10904 | feat(vm-migration): the two migration events, registered and |
| 2026-12-17T22:38 | [#10906](https://github.com/openova-io/openova/pull/10906) | #5193 | fix(api): the handler tests answer Gitea and Hetzner inside  |
| 2026-12-18T05:35 | [#10905](https://github.com/openova-io/openova/pull/10905) | #10882 | refactor(substrate): delete the read-only adoption path and  |
| 2026-12-17T18:18 | [#10901](https://github.com/openova-io/openova/pull/10901) | #7087 | docs(ledger): plan update |
| 2026-12-18T04:27 | [#10900](https://github.com/openova-io/openova/pull/10900) | #10873 | feat(api): node scaling by Git commit (SOV-710) |
| 2026-12-17T22:35 | [#10899](https://github.com/openova-io/openova/pull/10899) | #10875 | fix(sovereign): nodes get an SSH key no one holds and the ke |
| 2026-12-17T19:12 | [#10898](https://github.com/openova-io/openova/pull/10898) | #10868 | refactor(sovereign-ops): the pivot moves the bootstrap unit  |
| 2026-12-18T03:20 | [#10897](https://github.com/openova-io/openova/pull/10897) | #10890 | feat(machines): agent tool and approval screens for test run |
| 2026-12-17T17:25 | [#10896](https://github.com/openova-io/openova/pull/10896) | #7087 | docs(ledger): plan update |
| 2026-12-17T17:21 | [#10895](https://github.com/openova-io/openova/pull/10895) | #7087 | docs(ledger): plan update |
| 2026-12-17T17:14 | [#10893](https://github.com/openova-io/openova/pull/10893) | #7087 | docs(ledger): plan update |
| 2026-12-17T17:09 | [#10892](https://github.com/openova-io/openova/pull/10892) | #7087 | docs(ledger): plan update |
| 2026-12-17T18:18 | [#10891](https://github.com/openova-io/openova/pull/10891) | fix(api): the deployment record owns a copy of the Result, s |  |
| 2026-12-17T16:56 | [#10889](https://github.com/openova-io/openova/pull/10889) | #7087 | docs(ledger): plan update |
| 2026-12-17T23:40 | [#10888](https://github.com/openova-io/openova/pull/10888) | #10886 | docs(runbooks): rules of engagement and provider terms for l |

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
