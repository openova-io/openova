# OpenOva — Status Tracker

Regenerated every 15 min by `/home/openova/bin/refresh-dod-dashboard.sh`. Every `#NNNN` is a clickable GitHub link.

|  |  |
|---|---|
| Last refreshed | `2026-12-11T07:15:04Z` |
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
| [#9793](https://github.com/openova-io/openova/issues/9793) | CLD-173 Facts for unit modules: day2_facts, the facts ConfigMap, the join token | Other |
| [#9794](https://github.com/openova-io/openova/issues/9794) | CLD-181 Hetzner pack: inventory by name prefix | Other |
| [#9797](https://github.com/openova-io/openova/issues/9797) | CMP-093 Security tab | Other |
| [#9803](https://github.com/openova-io/openova/issues/9803) | CLD-107 Command provider-identity and capability IdentityManager | Other |
| [#9804](https://github.com/openova-io/openova/issues/9804) | CLD-165 Billing engine: the cloud endpoint is a required setting | Other |
| [#9805](https://github.com/openova-io/openova/issues/9805) | PRD-208 Embeddings and rerank in the model plane: slot 42, kit key, aliases | Other |
| [#9808](https://github.com/openova-io/openova/issues/9808) | CTL-205 Initial Applications and the storefront path through the API | Other |
| [#9810](https://github.com/openova-io/openova/issues/9810) | BSS-113 Spend limit and budget are evaluated when the ledger is written | Other |
| [#9816](https://github.com/openova-io/openova/issues/9816) | SOV-230 closure-copy, the digest copy of the signed closure | Other |
| [#9820](https://github.com/openova-io/openova/issues/9820) | INF-310 Provider capability InventoryLister | Other |
| [#9823](https://github.com/openova-io/openova/issues/9823) | SEC-247 Roll-out: seven driver charts with one credential Secret each | Other |
| [#9824](https://github.com/openova-io/openova/issues/9824) | SOV-405 The parent provisions with a per-child identity | Other |
| [#9829](https://github.com/openova-io/openova/issues/9829) | SOV-340 The parent's standing loops end at hand-over | Other |
| [#9834](https://github.com/openova-io/openova/issues/9834) | CMP-152 Break-glass uses on the Clusters view | Other |
| [#9835](https://github.com/openova-io/openova/issues/9835) | SOV-152 The GitHub address pins leave first boot | Other |
| [#9838](https://github.com/openova-io/openova/issues/9838) | CMP-123 Frameworks screen | Other |
| [#9840](https://github.com/openova-io/openova/issues/9840) | CLD-183 Second provider: dedicated seal volume on control-plane nodes | Other |
| [#9847](https://github.com/openova-io/openova/issues/9847) | CMP-170 Efficiency measure | Other |
| [#9854](https://github.com/openova-io/openova/issues/9854) | SOV-410 ownership-pivot, part 1: own key, encrypted state push, plan gate | Other |
| [#9857](https://github.com/openova-io/openova/issues/9857) | BSS-131 The engine books model usage events | Other |
| [#9859](https://github.com/openova-io/openova/issues/9859) | CMP-085 Remediation requests | Other |
| [#9860](https://github.com/openova-io/openova/issues/9860) | SOV-430 Parent side of the release: release token, purge, custody scan and repor | Other |
| [#9863](https://github.com/openova-io/openova/issues/9863) | ACC-121 Intent routes for targets and grants | Other |
| [#9868](https://github.com/openova-io/openova/issues/9868) | SOV-240 The upstream-flip step; steps 5, 6, 7, 9 and 10 deleted | Other |
| [#9870](https://github.com/openova-io/openova/issues/9870) | BSS-131 The engine books model usage events | Other |
| [#9874](https://github.com/openova-io/openova/issues/9874) | CTL-195 Entitlement decisions arrive as events | Other |
| [#9879](https://github.com/openova-io/openova/issues/9879) | SOV-724 Kubernetes 1.35 with the feature gates of the agent substrate | Other |
| [#9881](https://github.com/openova-io/openova/issues/9881) | PRD-306 Transcription in the model plane: slot 85, kit key, alias | Other |
| [#9885](https://github.com/openova-io/openova/issues/9885) | FND-152 Chart bp-conformance and its slot | Other |
| [#9889](https://github.com/openova-io/openova/issues/9889) | CMP-053 Delete the old compliance pages and the old stream frames | Other |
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

---

## 3. Recently merged PRs (last 36h)

| Merged | PR | Issue closed | Title |
|---|---|---|---|
| 2026-12-11T05:49 | [#10199](https://github.com/openova-io/openova/pull/10199) | #7087 | docs(ledger): plan update |
| 2026-12-11T05:16 | [#10196](https://github.com/openova-io/openova/pull/10196) | #7087 | docs(ledger): plan update |
| 2026-12-11T04:26 | [#10195](https://github.com/openova-io/openova/pull/10195) | #7087 | docs(ledger): plan update |
| 2026-12-11T03:50 | [#10194](https://github.com/openova-io/openova/pull/10194) | #7087 | docs(ledger): plan update |
| 2026-12-11T03:35 | [#10193](https://github.com/openova-io/openova/pull/10193) | #7087 | docs(ledger): plan update |
| 2026-12-11T02:54 | [#10192](https://github.com/openova-io/openova/pull/10192) | #7087 | docs(ledger): plan update |
| 2026-12-11T02:19 | [#10191](https://github.com/openova-io/openova/pull/10191) | #7087 | docs(ledger): plan update |
| 2026-12-11T02:14 | [#10190](https://github.com/openova-io/openova/pull/10190) | #7087 | docs(ledger): plan update |
| 2026-12-11T06:28 | [#10189](https://github.com/openova-io/openova/pull/10189) | #10187 | feat(console): operations pages for incidents, an incident w |
| 2026-12-11T01:52 | [#10188](https://github.com/openova-io/openova/pull/10188) | #7087 | docs(ledger): plan update |
| 2026-12-11T01:45 | [#10186](https://github.com/openova-io/openova/pull/10186) | #7087 | docs(ledger): plan update |
| 2026-12-11T01:18 | [#10185](https://github.com/openova-io/openova/pull/10185) | #7087 | docs(ledger): plan update |
| 2026-12-11T04:44 | [#10184](https://github.com/openova-io/openova/pull/10184) | #10183 | feat(postgres): the PostgresInstance definition, bp-postgres |
| 2026-12-11T01:03 | [#10182](https://github.com/openova-io/openova/pull/10182) | #7087 | docs(ledger): plan update |
| 2026-12-11T00:50 | [#10181](https://github.com/openova-io/openova/pull/10181) | #7087 | docs(ledger): plan update |
| 2026-12-11T05:42 | [#10180](https://github.com/openova-io/openova/pull/10180) | #10179 | refactor(huawei): bp-huawei-cloud-controller carries the VPC |
| 2026-12-11T00:10 | [#10178](https://github.com/openova-io/openova/pull/10178) | #7087 | docs(ledger): plan update |
| 2026-12-10T23:46 | [#10177](https://github.com/openova-io/openova/pull/10177) | #7087 | docs(ledger): plan update |
| 2026-12-10T23:40 | [#10176](https://github.com/openova-io/openova/pull/10176) | #7087 | docs(ledger): plan update |
| 2026-12-11T03:26 | [#10175](https://github.com/openova-io/openova/pull/10175) | #10174 | refactor(agents-service-management): the correlator agent, i |
| 2026-12-10T23:23 | [#10173](https://github.com/openova-io/openova/pull/10173) | #7087 | docs(ledger): plan update |
| 2026-12-10T23:35 | [#10172](https://github.com/openova-io/openova/pull/10172) | #10171 | fix(huawei): only edge nodes are balancer members and the no |
| 2026-12-10T22:59 | [#10170](https://github.com/openova-io/openova/pull/10170) | #7087 | docs(ledger): plan update |
| 2026-12-10T20:12 | [#10169](https://github.com/openova-io/openova/pull/10169) | #7087 | docs(ledger): plan update |
| 2026-12-10T20:03 | [#10168](https://github.com/openova-io/openova/pull/10168) | #7087 | docs(ledger): plan update |
| 2026-12-10T19:25 | [#10167](https://github.com/openova-io/openova/pull/10167) | #7087 | docs(ledger): plan update |
| 2026-12-10T19:03 | [#10166](https://github.com/openova-io/openova/pull/10166) | #7087 | docs(ledger): plan update |
| 2026-12-10T18:50 | [#10165](https://github.com/openova-io/openova/pull/10165) | #7087 | docs(ledger): plan update |
| 2026-12-11T02:48 | [#10164](https://github.com/openova-io/openova/pull/10164) | #10163 | refactor(organization): delete the org-tenants Flux source;  |
| 2026-12-10T18:35 | [#10162](https://github.com/openova-io/openova/pull/10162) | #7087 | docs(ledger): plan update |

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
