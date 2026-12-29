# OpenOva — Status Tracker

Regenerated every 15 min by `/home/openova/bin/refresh-dod-dashboard.sh`. Every `#NNNN` is a clickable GitHub link.

|  |  |
|---|---|
| Last refreshed | `2026-12-29T21:00:06Z` |
| Deploy cron (#799) | ✓ deploy-cron healthy (image-reroll last ran 10m ago) |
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
| [#10926](https://github.com/openova-io/openova/issues/10926) | SOV-610 Lifecycle journey L1, zero touch, on the train | Other |
| [#10929](https://github.com/openova-io/openova/issues/10929) | PRD-606 Release events | Other |
| [#10931](https://github.com/openova-io/openova/issues/10931) | SEC-263 External Secrets to the current 2.x minor | Other |
| [#10935](https://github.com/openova-io/openova/issues/10935) | SOV-910 Decommission by the owner, outside the cluster | Other |
| [#10943](https://github.com/openova-io/openova/issues/10943) | INF-495 Hold operations on a machine under migration | Other |
| [#10950](https://github.com/openova-io/openova/issues/10950) | NET-186 DNS front end on the edge pool | Other |
| [#10952](https://github.com/openova-io/openova/issues/10952) | FND-142 The upgrade leg | Other |
| [#10966](https://github.com/openova-io/openova/issues/10966) | SOV-620 Freeze the proven lifecycle paths | Other |
| [#10971](https://github.com/openova-io/openova/issues/10971) | SOV-820 The child walk with company hosts blocked | Other |
| [#10976](https://github.com/openova-io/openova/issues/10976) | MIG-125 Cutover and landing | Other |
| [#10978](https://github.com/openova-io/openova/issues/10978) | SOV-153 The gz+b64 packing of the control-plane user data is removed | Other |
| [#10984](https://github.com/openova-io/openova/issues/10984) | SOV-970 Add a region by Git commit | Other |
| [#10996](https://github.com/openova-io/openova/issues/10996) | SOV-540 The refresh refusal and the day-two reconcilers are deleted | Other |
| [#10999](https://github.com/openova-io/openova/issues/10999) | FND-143 Release-writer commits batch at the cut | Other |
| [#11001](https://github.com/openova-io/openova/issues/11001) | SOV-920 A replacement mothership is provisioned and proven | Other |
| [#11007](https://github.com/openova-io/openova/issues/11007) | MIG-126 Rollback, acceptance, cancel, rehearsal | Other |
| [#11025](https://github.com/openova-io/openova/issues/11025) | CLD-164 Installation-literal check | Other |
| [#11030](https://github.com/openova-io/openova/issues/11030) | SOV-265 Lock stage flux to deny | Other |
| [#11031](https://github.com/openova-io/openova/issues/11031) | SOV-930 Child records and public names move to the replacement | Other |
| [#11065](https://github.com/openova-io/openova/issues/11065) | AIP-291 bp-vllm with tool-call parser, API key file and model cache on a GPU poo | Other |
| [#11066](https://github.com/openova-io/openova/issues/11066) | MIG-127 Hermetic journeys on the local pack; function test | Other |
| [#11067](https://github.com/openova-io/openova/issues/11067) | MIG-152 Console: Sources and Plans pages | Other |
| [#11071](https://github.com/openova-io/openova/issues/11071) | INF-540 Lock stage machine-ops to deny | Other |
| [#11075](https://github.com/openova-io/openova/issues/11075) | SOV-940 The Kustomize twins and the transitional keys are deleted | Other |
| [#11078](https://github.com/openova-io/openova/issues/11078) | CTL-209 Lock stage organizations to deny | Other |
| [#11081](https://github.com/openova-io/openova/issues/11081) | CTL-213 Lock stage environments to deny | Other |
| [#11083](https://github.com/openova-io/openova/issues/11083) | MIG-151 Intent routes, credentials route, route-table entries | Other |
| [#11088](https://github.com/openova-io/openova/issues/11088) | CTL-212 Lock stage access to deny | Other |
| [#11091](https://github.com/openova-io/openova/issues/11091) | CLD-147 Remove the prune protection | Other |
| [#11099](https://github.com/openova-io/openova/issues/11099) | CLD-182 Re-prove Hetzner, single region | Other |
| [#11106](https://github.com/openova-io/openova/issues/11106) | SEC-198 Remove the transitional cloud-credential Secrets | Other |
| [#11111](https://github.com/openova-io/openova/issues/11111) | CTL-264 Lock stage flux to deny | Other |
| [#11114](https://github.com/openova-io/openova/issues/11114) | CLD-212 Hard-zero directories; retire the old guard | Other |
| [#11115](https://github.com/openova-io/openova/issues/11115) | SEC-330 TLS on the OpenBao listener | Other |
| [#11125](https://github.com/openova-io/openova/issues/11125) | CLD-184 Second provider: front doors declared by the module on host ports; the v | Other |
| [#11129](https://github.com/openova-io/openova/issues/11129) | NET-166 Enforce everywhere and delete the old policy charts | Other |
| [#11131](https://github.com/openova-io/openova/issues/11131) | NET-166 Enforce everywhere and delete the old policy charts | Other |
| [#11136](https://github.com/openova-io/openova/issues/11136) | MIG-153 Console: Migrations page | Other |
| [#11142](https://github.com/openova-io/openova/issues/11142) | MIG-170 MigrationWave | Other |
| [#11145](https://github.com/openova-io/openova/issues/11145) | MIG-156 Intent round-trip check | Other |
| [#11154](https://github.com/openova-io/openova/issues/11154) | AIP-293 Delete Axon, slot 82, the credential routes and their guard entries | Other |
| [#11166](https://github.com/openova-io/openova/issues/11166) | CLD-201 AWS bootstrap module | Other |
| [#11191](https://github.com/openova-io/openova/issues/11191) | CLD-202 AWS profile, adapter and overlay | Other |
| [#11195](https://github.com/openova-io/openova/issues/11195) | CLD-203 AWS unit module nodepool and its Composition | Other |
| [#11233](https://github.com/openova-io/openova/issues/11233) | Axon: a pool of several logins, picked per run by usage (least-utilized, fill-fi | Other |
| [#11252](https://github.com/openova-io/openova/issues/11252) | A new chart turns the catalogue pin check red on every later pull request until  | Other |
| [#11255](https://github.com/openova-io/openova/issues/11255) | feat(axon): OpenAI/vLLM parity, cache-aware stateless turns, cache-affine login  | Other |
| [#11289](https://github.com/openova-io/openova/issues/11289) | CMP-154 Secrets axis: the signals of the secrets area | Other |
| [#11301](https://github.com/openova-io/openova/issues/11301) | bp-agenity: a restart of the workspace Pod loses the daemon's data | Other |
| [#11310](https://github.com/openova-io/openova/issues/11310) | bp-agenity: the sign-in screen reports a failure after a sign-in that worked, an | Other |
| [#11499](https://github.com/openova-io/openova/issues/11499) | SOV-651 Ask Flux for the retry of a stuck release instead of changing its spec | Other |

---

## 3. Recently merged PRs (last 36h)

| Merged | PR | Issue closed | Title |
|---|---|---|---|
| 2026-12-29T20:45 | [#11767](https://github.com/openova-io/openova/pull/11767) | #7087 | docs(plan): rows for five faults that the cutover of a two-r |
| 2026-12-29T19:55 | [#11764](https://github.com/openova-io/openova/pull/11764) | #7087 | fix(dns): only the zone's writer region writes records, and  |
| 2026-12-29T18:14 | [#11763](https://github.com/openova-io/openova/pull/11763) | #7087 | docs(plan): rows for a state store that holds nothing yet, t |
| 2026-12-29T17:55 | [#11762](https://github.com/openova-io/openova/pull/11762) | #7087 | fix(cutover): take the registry rules in the type Flux deliv |
| 2026-12-29T16:25 | [#11761](https://github.com/openova-io/openova/pull/11761) | #7087 | docs(plan): the tasks merged in the evening of 29 December c |
| 2026-12-29T15:55 | [#11760](https://github.com/openova-io/openova/pull/11760) | #7087 | fix(openbao): the store's Pod template carries the policy la |
| 2026-12-29T15:21 | [#11759](https://github.com/openova-io/openova/pull/11759) | #7087 | docs(plan): four rows from an install: kit values in the typ |
| 2026-12-29T14:36 | [#11758](https://github.com/openova-io/openova/pull/11758) | #7087 | docs(plan): the tasks merged in the early hours of 29 Decemb |
| 2026-12-29T14:25 | [#11757](https://github.com/openova-io/openova/pull/11757) | #7087 | docs(plan): a row for the key store's Pod template and the l |
| 2026-12-29T13:43 | [#11756](https://github.com/openova-io/openova/pull/11756) | #7087 | fix(bootstrap-kit): the shared databases do not wait on a Co |
| 2026-12-29T13:43 | [#11755](https://github.com/openova-io/openova/pull/11755) | #7087 | fix(kyverno): a slow first image pull no longer ends the fir |
| 2026-12-29T13:03 | [#11754](https://github.com/openova-io/openova/pull/11754) | #7087 | docs(plan): rows for the policy engine's first install and t |
| 2026-12-29T02:54 | [#11752](https://github.com/openova-io/openova/pull/11752) | #7087 | docs(plan): rows for a calling job the runner did not see an |
| 2026-12-29T02:18 | [#11751](https://github.com/openova-io/openova/pull/11751) | #7087 | docs(plan): rows for a wipe that the parent broke off, the o |
| 2026-12-28T22:58 | [#11750](https://github.com/openova-io/openova/pull/11750) | #7087 | docs(plan): the tasks merged in the early hours of 29 Decemb |
| 2026-12-28T22:53 | [#11749](https://github.com/openova-io/openova/pull/11749) | #7087 | docs(plan): the row for a Sovereign on one server names its  |
| 2026-12-28T22:00 | [#11748](https://github.com/openova-io/openova/pull/11748) | #7087 | docs(plan): the tasks merged in the early hours of 29 Decemb |
| 2026-12-28T21:02 | [#11747](https://github.com/openova-io/openova/pull/11747) | #7087 | docs(plan): rows for a second cloud, the cutover's proof, th |
| 2026-12-28T20:23 | [#11746](https://github.com/openova-io/openova/pull/11746) | #7087 | docs(plan): the tasks merged in the night of 28 December car |
| 2026-12-28T22:58 | [#11745](https://github.com/openova-io/openova/pull/11745) | #7087 | fix(node-content): a new content version for the first-boot  |
| 2026-12-28T21:07 | [#11744](https://github.com/openova-io/openova/pull/11744) | #7087 | fix(cutover): the cutover of a Sovereign on two clouds hands |
| 2026-12-28T19:00 | [#11743](https://github.com/openova-io/openova/pull/11743) | #7087 | docs(plan): the tasks merged on the evening of 28 December c |
| 2026-12-28T18:27 | [#11741](https://github.com/openova-io/openova/pull/11741) | #7087 | docs(plan): the tasks merged on the evening of 28 December c |
| 2026-12-28T19:47 | [#11740](https://github.com/openova-io/openova/pull/11740) | #7087 | fix(cutover): the cutover ends without an act of the owner a |
| 2026-12-28T15:37 | [#11739](https://github.com/openova-io/openova/pull/11739) | #7087 | docs(plan): rows for the replacement of the cloud key, the c |
| 2026-12-28T17:08 | [#11738](https://github.com/openova-io/openova/pull/11738) | #7087 | docs(plan): the tasks merged on the evening of 28 December c |
| 2026-12-28T17:51 | [#11737](https://github.com/openova-io/openova/pull/11737) | #7087 | fix(crossregion): the wiring between two regions converges b |
| 2026-12-28T16:18 | [#11736](https://github.com/openova-io/openova/pull/11736) | #7087 | fix(catalyst-api): a Sovereign that is a parent takes a chil |
| 2026-12-28T18:27 | [#11735](https://github.com/openova-io/openova/pull/11735) | #7087 | fix(controllers): the releases of every Organization follow  |
| 2026-12-28T17:38 | [#11734](https://github.com/openova-io/openova/pull/11734) | #7087 | fix(cutover): each region's egress hold opens that region's  |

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
