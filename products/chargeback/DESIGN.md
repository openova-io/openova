# Chargeback — cost-analysis design (cloud-provider-grade)

**Status:** target design, 2026-09-07. Supersedes the "lean statement" UI shipped
under EPIC #6723 lanes A/B. The chart install path stays in
[`chart/DESIGN.md`](chart/DESIGN.md); ADR-0014 decisions are unchanged.

## 0. What the founder saw on hw307 (2026-09-07) and why

| Complaint | Measured cause |
|---|---|
| Overview shows `0 0 0 0 0` | Wire mismatch between lanes. The API sends `customers`, `last_period`, `sources`; the page reads `customers_by_status` and `rated_total_last_period`, which never existed. `/api/v1/overview` on hw307 returns active=1, total=2780.011998 — the screen renders none of it. No test crossed the lane boundary. |
| Customer page is a flat statement | The page is tabs over raw tables (SKU/quantity/unit). There is no cost anywhere outside a monthly statement: usage is rated only when a period is run, so no screen can answer "what is this costing me today". |
| No cost analysis, no charts | One SVG bar chart of *quantity per day* exists. There is no cost time series, no grouping, no filtering, no comparison, no forecast, no top-N, no per-resource cost. |
| Almost nothing has CRUD | Missing: customer delete, price-book delete/clone/item edit/delete/export, discount edit/delete/global, source edit, draft statement delete, budgets, saved views, allocation settings. |
| Allocation is hardcoded and not editable | The basis (vCPU-h + GiB-h + GB-h with equal weights) is a constant in `store/allocation.go`; the page shows shares with no currency, no pool, no margin, and nothing to edit. On hw307 100% is platform-overhead (no Organization besides the Sovereign's own yet), so it reads as a meaningless table. |

Data on hw307 at the time: 72,098 usage records, 13 SKUs, 6 resource kinds live
(ecs 12, evs 102, eip 6, elb 2, nat 2, vpc 2) plus 14,097 pod resource ids,
one customer, one price book (134 items), three draft statements. The k8s.*
SKUs are unpriced by design (platform consumption is allocated, not rated).

## 1. Capability matrix — AWS Cost Explorer · GCP Billing · Azure Cost Management vs this app

Legend: ✅ have · ◐ partial · ❌ missing. "Target" = this design.

| Capability | AWS | GCP | Azure | Had | Target |
|---|---|---|---|---|---|
| Cost over time (daily / monthly) | ✅ | ✅ | ✅ | ❌ | ✅ `cost/explore` |
| Group by service · account · region · SKU · resource · tag | ✅ | ✅ | ✅ | ❌ | ✅ kind · customer · source · region · sku · resource · tier · namespace |
| Include / exclude filters per dimension | ✅ | ✅ | ✅ | ❌ | ✅ |
| Chart types: stacked bar · line · area · donut · ranked bars | ✅ | ✅ | ✅ | ◐ (1 bar) | ✅ dependency-free SVG set |
| Table under the chart with totals, share %, Δ vs previous period | ✅ | ✅ | ✅ | ❌ | ✅ |
| Previous-period comparison | ✅ | ✅ | ✅ | ❌ | ✅ always computed |
| Forecast to month end | ✅ | ✅ | ✅ | ❌ | ✅ run-rate → run-rate + trend → weekday-seasonal by history, per-day projection, with confidence |
| Top-N with "Other" bucket | ✅ | ✅ | ✅ | ❌ | ✅ |
| MTD / last month / MoM KPIs | ✅ | ✅ | ✅ | ❌ | ✅ |
| Per-resource cost, ranking, drill-in | ✅ (resource level) | ✅ | ✅ | ❌ | ✅ `resources` + detail |
| Budgets with thresholds + alerts | ✅ | ✅ | ✅ | ❌ | ✅ CRUD + evaluation on ledger write + mail |
| Anomaly detection with root-cause drivers | ✅ | ✅ (alerts) | ✅ | ❌ | ✅ z-score on daily series, drivers by SKU/resource |
| Rightsizing / idle / unattached recommendations | ✅ Compute Optimizer, Trusted Advisor | ✅ Recommender | ✅ Advisor | ❌ | ✅ stopped ECS · unattached EVS · unbound EIP · low CPU · unpriced SKUs · stale sources |
| Credits / discounts shown separately from list price | ✅ | ✅ | ✅ | ◐ (statement only) | ✅ waterfall list → discount → net → tax |
| Rate card (price list) browse + per-account pricing | ✅ Price List API | ✅ SKU catalog | ✅ | ◐ | ✅ full CRUD, clone per account, coverage of SKUs in use |
| Saved reports / views | ✅ | ✅ | ✅ | ❌ | ✅ |
| CSV export of any view | ✅ CUR | ✅ BigQuery export | ✅ | ◐ (statements) | ✅ explore + resources + price books |
| Invoices / statements with line detail | ✅ Bills | ✅ Invoices | ✅ | ✅ | ✅ redesigned, printable |
| Cost allocation of shared spend to Organizations | ✅ split charges | ❌ | ✅ allocation rules | ◐ | ✅ editable weights, overhead policy, pool, money + margin |
| Multi-Organization scope (operator vs customer) | ✅ | ✅ | ✅ | ✅ | ✅ every endpoint scope-filtered |
| One reporting currency with stored exchange rates | ✅ | ✅ | ✅ | ❌ (`mixed_currency` flag, unconverted sums) | ✅ `currency_rates` + `cost_base`, unconverted listed never summed (§3.10) |

## 2. The ownership model — two layers that never meet in billing

Founder direction, 2026-09-08. Everything this application meters belongs to
exactly one of two layers, and the two are priced independently:

| | **Cloud layer** | **Platform layer** |
|---|---|---|
| A source is | a cloud project — kind `huawei-project` (and `file` for imports) | an Organization on this Sovereign — kind `openova-org` |
| Distinguishers | enterprise project, tag filter, resource scope (`scope_token`) | the Organization slug |
| Its resource kinds are | cloud SKUs (`ecs.*`, `evs.*`, `eip*`, …) | platform SKUs (`plan.<slug>`, and `k8s.vcpu` / `k8s.mem_gb` / `k8s.pvc_gb` only if sold per use) |
| Priced by | a **cloud** price book | a **platform** price book (the "OpenOva plans" book) |

Three rules follow, and they are enforced in the schema, not by convention:

1. **A customer owns one or more sources.** A source belongs to one layer,
   derived from its kind (`cost_sources.layer`, a generated column).
2. **A price book is assigned per SOURCE, not per customer**
   (`cost_sources.price_book_id`), and the book's `scope` must equal the
   source's `layer`. A customer's statement is the sum of its sources, each
   rated by its own book. `customers.price_book_id` survives only as a
   deprecated column (§4.1).
3. **Coverage and "unpriced" are computed per book from the usage of the
   sources assigned to it** — so a platform meter can never appear under a
   cloud book, which is exactly what the hw307 screenshot showed before this
   change.

### 2.0a The Sovereign is not a customer

The Sovereign's own platform footprint — its control plane, gitea, harbor,
keycloak, openbao, shared-pg, every namespace with no Organization label —
is recorded on **one internal source**: kind `openova-platform`,
`internal = true`, `customer_id NULL`. It has no customer row, no plan, and
no price book, and every customer-facing query excludes it
(`CostQuery.IncludeInternal` is the single opt-in, used only by Allocation).

Before this change `internal/adapter/openova/orgsync.go` synced the
Sovereign's own Organization (`spec.kind = internal`) as a customer and the
platform collector attached the cluster-wide overhead to it. On hw307 that
made the landlord "Omantel" a customer holding two Huawei sources **and** an
`openova-org` source whose `k8s.*` rows read "unpriced" under the National
Cloud cloud book — the mixing the founder rejected. OrgSync now skips the
internal Organization entirely, ensures the internal source instead, and
retires the customer an earlier version created (§4.1). The landlord's
Huawei project stays a plain customer with cloud sources and nothing else.

**What the platform runs for an Organization is not the customer's usage.**
Beside the Applications the customer ordered, the Organization's own host
namespace holds what the platform delivers to every Organization: the vCluster
with its volume, `bp-keycloak` with its database, `bp-agenity` with the gate in
front of it, the agent runtime `bp-kagent` with its database and, where they
still run, the retired `bp-newapi` and `bp-openclaw`. The org-controller admits
them in a quota of their own (`platform_scope.go`), so that they never eat into
the plan, and the platform collector keeps them off the `k8s.*` meters.

Which side a pod or volume is on is read from the HelmReleases of the
namespace, the platform's own records, and never from a label or a name on the
workload (`platform_releases.go`, `TestBillReadsThePlatformsReleases`):

1. An agent pod is the customer's (`app.kubernetes.io/component: agent-pod`),
   although the agent workspace starts it. The plan's quota and the bill read
   that from one text, `core/controllers/pkg/platformscope`, of which
   `internal/adapter/openova/platformscope` is the byte-for-byte copy
   (`TestSharedDefinitionIsOneText`); this module imports nothing of the
   platform's.
2. Everything the vCluster syncer carries down is the customer's, under any
   name and from any virtual namespace. The one exception is the vCluster's own
   DNS server: its pod must match image and size the platform wrote into the
   vCluster's release, and at most two count at one time (it and its successor).
3. Everything else belongs to the release whose `status.inventory` holds the
   object that owns it. A release is the platform's by its chart and the source
   of that chart (`platformCharts`), whatever the release is called. A chart the
   platform gives as an Application (the agent workspace) counts for one
   Application of the namespace, the oldest; a second one, and any other chart
   ordered as an Application (its release carries the Application's name in the
   label `catalyst.openova.io/app`), is the customer's
   (`TestEveryReleaseThePlatformGives`, `TestOrderedReleaseIsTheCustomers`).
4. An inventory holds no Helm hook, nothing made at run time and nothing before
   the first install ends. For those the owner's name is compared with the
   names of all releases of the namespace and their objects; the longest wins,
   an equal length is the customer's.
5. What no record explains is the customer's.

The collector reads the releases before the first pod. While it cannot, it
writes no usage and stamps no source, logs an error and counts
`chargeback_platform_releases_unread_total`; the hours of the wait are metered
afterwards (up to the 31 days of the backfill). A release that arrives or
changes later replays its namespace, and a workload that turns out to be the
platform's leaves the meters. All this decides what becomes a usage record; the
price waterfall behind it does not know the difference.

One part of the purchased website is the platform's: the local
standbys it adds to a database over two regions (ADR-0054). The chart marks
that CNPG cluster with `openova.io/platform-standbys: "true"`, and
`addedStandby` meters its primary alone, one instance and one volume per
region; when the role moves, the hour splits at the change
(`TestAddedStandbysAreNotMetered`). The chart caps what it adds at three
instances per region; a database ordered with three or more carries no such
label and is metered whole.
On the platform-overhead line everything IS counted, so that it reconciles to
the cloud total.

### 2.0b Allocation is a report, not billing

`Allocation` reads the two layers read-only and never writes a bill:

- **pool** = the rated cloud cost of the chosen **landlord customer's** cloud
  sources (`allocation_settings.sovereign_customer_id` keeps its wire name);
- **shares** = each Organization customer's platform-source usage;
- **overhead** = the internal source's usage, as the `platform-overhead` row
  (no customer id; it is labelled `Platform overhead`).

It must keep working after this change, and
`TestIntegrationInternalSourceIsInvisibleToCustomersButCountedByAllocation`
pins both halves: the internal source never reaches an explorer, a summary or
a statement, and it is exactly the overhead row of the report.

### 2.1 Information architecture

Operator (sovereign-admin lens):

```
Analyse    Overview · Cost explorer · Resources · Anomalies · Recommendations
Plan       Capacity                                                  (§11)
Bill       Statements · Budgets · Reports
Configure  Customers · Price books · Discounts · Allocation
```

Customer lens (`/my/…`): Overview · Cost explorer · Resources · Statements · Budgets · Reports · Sources.

Partner lens (`/partner/…`, §13.5): My customers · Cost explorer · Resources · Anomalies · Recommendations · Statements · Account · Margin · Retail prices · Users. The Analyse pages are the operator's own, over the partner's customers.

Every page is a real route (deep-linkable) and every list is sortable, filterable
and exportable. Every number on a screen comes from an endpoint in §3; nothing is
computed client-side except display formatting.

### 2.2 Overview
KPI strip: month-to-date cost · forecast month end (with method + confidence) ·
last month · MoM Δ% · average daily (30d) · live resources · active customers ·
unpriced SKUs (warning). Daily cost stacked by kind for the last 30 days with the
forecast tail dashed. Cost by customer (donut + ranked table). Cost by service
kind (ranked bars). Budgets strip (actual vs amount, forecast marker). Latest
anomalies. Recent statements. Collector health (sources verified/failed, last
collected).

### 2.3 Cost explorer
Controls: date presets (7d · 30d · MTD · last month · 3M · 6M · YTD · custom),
granularity (hourly for windows ≤ 14 days · daily · monthly; hourly falls back
to daily when the window grows), group by, include/exclude filter chips per
dimension, metric (cost | usage), chart type (stacked bar · line · area), top-N,
compare with (previous period · same period last month · same period last year ·
custom from/to), save view, export CSV. Chart + table (group · current · compare
window · Δ% · share · resources) with a totals row; the compare column is headed
by the window it sums. Clicking a group row adds it as a filter and re-groups one
level down (kind → sku → resource); clicking a day bar with nothing to drill zooms
to that day at hourly grain.

### 2.4 Resources
Inventory joined with cost in the window: kind, name, region, customer, status
(live / stopped / deleted), first/last seen, cost, cost sparkline. Filters and
free text. Drill-in shows daily cost, SKU lines, attributes, transitions.

### 2.5 Customer detail
Header KPIs (MTD, forecast, last month, open drafts). Tabs: Overview (trend + by
kind + top resources) · Cost explorer (scoped) · Resources · Statements ·
Discounts (CRUD) · Budgets (CRUD) · Sources (CRUD incl. scope token, the
layer badge and the per-source price book) · Users · Settings (edit every
field except the price book; delete) · Audit.

**Disabling a source.** `cost_sources.status` gains `disabled`: a
decommissioned source. The collector's listing skips it, it counts as
neither a verified source nor live estate, and the Sources tab badges it and
offers Disable / Enable (`PATCH /sources/{id} {"disabled": true|false}`,
operator-only). Its history is billing data and is untouched: it still rates,
still appears in the explorer, and still stands on every statement already
issued from it. Enabling returns it to `verified` when it had been verified
before and to `pending` otherwise; verifying a disabled source is refused
(409) until it is enabled, and neither the Organization sync nor the platform
collector may re-enable one. The internal platform source cannot be disabled.

**Creating a customer lands on the Sources tab with the add-source modal
open** (`/customers/{id}?tab=sources&add=1`): a customer is defined by where
its cost comes from, and the price book is chosen there, one per source. The
customers list shows a **Sources** column counting by layer ("1 cloud ·
1 platform") in place of the old single price-book column.

### 2.6 Price books
List with **scope** (cloud | platform, with a filter above the table),
currency, items, the **sources** assigned to the book, and coverage % of the
SKUs those sources use. New price book asks for the scope; the detail header
shows it.
Detail: settings (edit), searchable inline item table (add / edit / delete / bulk
save), import CSV with preview, export CSV, clone (per-account pricing), delete
(refused while any SOURCE is assigned — the 409 names the sources and their
customers), and the coverage card **"SKUs in use by the sources assigned to
this book"**, which lists those sources.

Under a platform book that prices none of the `k8s.*` meters, those meters
are reported as **not sold per use** — the plan covers them and they are the
allocation basis — never as "unpriced", and the page says so in one line
instead of offering "Add rate". The explorer and the summary carry the same
split: `unpriced` for a genuine gap, `not_sold_per_use` for the basis meters.

Below the list, a **Currencies** card (§3.10): the reporting currency (read-only —
it is `allocation_settings.currency`, changed on the Allocation page) and the
table of exchange rates (code, per base, one unit in the reporting currency,
source, updated) with inline add / edit / delete. The overview and the explorer
show a warning naming every currency in use that has no rate, with the records
and cost left out, and link here.

### 2.7 Discounts
All discounts in one place: scope (customer or all customers), kind, value, SKU
scope, campaign window, active. Create / edit / delete / toggle. Preview panel
shows the effect on the current MTD.

### 2.8 Budgets
Create / edit / delete. Scope (all or one customer), monthly amount **in the
reporting currency** (the form shows it read-only; §3.5), thresholds,
notification emails. Status bars: actual (converted), forecast marker,
thresholds crossed.

### 2.9 Allocation
A **report over the two layers, never billing** (§2.0b). Settings editor:
basis weights (vCPU-h, GiB-h, GB-h), overhead policy (keep as a separate
line, or distribute across Organizations), cost pool (the **landlord
customer's** rated cloud cost for the window — its cloud sources are the pool
— or a manual amount). Result table in
currency: allocated cloud cost, rated revenue, margin, margin %. Chart of the split.

**Plan revenue.** What an Organization actually pays is its catalog plan
(S 2.490 · M 4.490 · L 7.990 · XL 13.990 OMR/month, Flexi 0 = pay per use —
the engine's default offer, `internal/offer/default-offer.json` (§22.12), which
`internal/store/planbook.go` reads; the default commerce offer catalyst-api
serves before one is published, `core/controllers/pkg/offer/default-offer.json`,
prices the same four packages, and `TestPlanBookItemsAreTheDefaultOffer` reads
that file and holds the two equal, because the engine imports nothing from
Catalyst).
The plans are bundles whose per-resource split is not identifiable (M = 2×S,
L = 4×S, XL = 8×S), so no per-vCPU rate is invented: the platform collector
meters the plan itself as one `plan.<slug>` record per hour slice (unit
`plan-hour`, quantity 1 for a full hour, `resource_kind=plan`, labels
`{name: "<Plan> plan", plan: <slug>}`) on the Organization's `openova-org`
source — the source the plans book is assigned to — only while the
Organization is active and on a plan other than flexi,
starting at the customer's `start_date` or, absent one, the first sync. OrgSync
reads `spec.planSlug` (lower-cased; empty → `s`, the org-controller's default;
the Sovereign's own Organization gets none) into `customers.plan_slug`, and
owns the **"OpenOva plans"** price book: OMR, divisor 8760, `plan.s` 60/yr,
`plan.m` 108, `plan.l` 192, `plan.xl` 360 as annual prices, so
`unit_price = annual / 8760 = monthly / 730` per plan-hour; created once when
absent with `scope = platform`, assigned to every Organization's
`openova-org` SOURCE whose plan calls for it, never re-created, re-priced or
re-assigned over an operator's choice. `k8s.vcpu` /
`k8s.mem_gb` / `k8s.pvc_gb` stay unpriced in that book — under a plan they are
the allocation basis above, not the bill, and a bundle has no identifiable
per-resource split, so any per-vCPU rate under the plans book would be
invented. An Organization on **flexi** is billed the other way round; that is
§2.9a. `rated_revenue` needs no new arithmetic: it is the Explore total per
Organization customer, and the plan line is part of it. Statements group the
line under "Subscription plan" (`KindLabel("plan")`, `serviceOfSKU("plan.m")`).

### 2.9a Pay per use — the two platform billing shapes

Founder direction 2026-09-10 (EPIC #6867): *"How will the payg flexi users get
measured and charged"*. There are **two** platform billing shapes, and an
Organization is on exactly one of them — which is what makes double charging
structurally impossible rather than merely avoided.

> **Flexi is retired (0.1.65, §22.11).** Grow mode on any package is pay as
> you go above a commitment, so nothing sells flexi any more: an
> Organization still on `spec.planSlug: flexi` is mapped to **S in grow
> mode** on reconcile — by the organization-controller (the S quota with the
> grow ceiling) and by the adapter (customer plan `s`, `overageMode: grow`,
> the Source moved back to the plans book). The table below describes the
> two shapes as they were; the pay-per-use book stays for the history rated
> on it.

| | Committed plan (`s` / `m` / `l` / `xl`) | Pay per use (`flexi`) |
|---|---|---|
| What the Organization buys | a fixed shape, enforced by a ResourceQuota (the National Cloud packages, NC-OO-Pricing.xlsx 2026-06-28: S 1 vCPU / 2 GiB, M 2/4, L 4/8, XL 8/16 as the headline LIMIT, over a guaranteed REQUEST of headline ÷ 6 CPU / ÷ 3 memory — S 167m / 683Mi, M 334m / 1366Mi, L 667m / 2731Mi, XL 1334m / 5462Mi; the namespace quota is that plan term **plus** the vCluster control-plane overhead — 520m / 1088Mi requests, 1500m / 1194Mi limits — **plus** the per-Organization platform-stack overhead — 3840m / 6064Mi requests, 4550m / 7168Mi limits on every plan — so neither eats the plan (S renders `requests.cpu: 4527m`, `limits.cpu: 7050m`), §2.0a) | nothing fixed: `planQuotaTable` gives flexi no CPU/memory ceiling and Burstable QoS |
| What the collector emits | one `plan.<slug>` record per hour **plus** the `k8s.*` meters | the `k8s.*` meters only — `billablePlan` returns "" for flexi, so there is no plan line to emit |
| Which book rates its source | **"OpenOva plans"** | **"Organization PAYG"** |
| What that book prices | `plan.s` / `plan.m` / `plan.l` / `plan.xl` — the meters are deliberately unpriced | `k8s.vcpu` / `k8s.mem_gb` / `k8s.pvc_gb` — no plan line is priced |
| What the bill is | the flat monthly plan, whatever it ran | exactly what it ran; zero while idle |

The two books price **disjoint** SKU sets (`TestPlanAndPAYGBooksAreDisjoint`),
and a source carries exactly ONE book, so a sized Organization can never be
charged per vCPU on top of its plan and a flexi Organization can never be
charged a plan line it does not have.
`TestIntegrationSizedAndFlexiAreNeverDoubleCharged` proves both directions in
money over a full 7-day window.

**Before this change a flexi Organization was billed nothing at all**: it got
no plan line by design, and its meters were unpriced under the only book the
sync ever assigned. The "Organization PAYG" book existed on a Sovereign but at
`scope = 'cloud'`, which is the wrong scope for `k8s.*` SKUs and made it
**unassignable** — `SetSourcePriceBook` refuses a book whose scope is not the
source's layer, so nothing could ever be pointed at it.

**Rate derivation** (`internal/store/paygbook.go`, and written onto the book's
own `description` so an operator can read it before changing a rate). The
sized plans are S 5 · M 9 · L 16 · XL 30 OMR/month for 2 / 4 / 8 / 16 vCPU with
2 GiB per vCPU. Per **unit** of (1 vCPU + 2 GiB) per month that is:

| Plan | units | OMR/month | OMR per unit-month |
|---|---|---|---|
| S | 2 | 5 | 2.500 |
| M | 4 | 9 | 2.250 |
| L | 8 | 16 | 2.000 |
| XL | 16 | 30 | 1.875 |

— a volume ladder: the larger the commitment, the cheaper the unit. Pay per
use commits to **nothing** (the Organization can scale to zero and stop paying
that hour), so it must not undercut the cheapest thing an Organization can
commit to, or nobody would ever take a plan. It is therefore the ENTRY
commitment plus 10 %: **2.50 × 1.1 = 2.75 OMR per unit-month**, which sits
above every rung of the ladder. (That was the ladder of 2026-09-10. The
engine's default offer, §22.12, prices the packages at 2.490 / 4.490 / 7.990 /
13.990 for 1 / 2 / 4 / 8 units, 2.490 / 2.245 / 1.998 / 1.749 per unit-month;
the 2.75 rate is kept, and `TestPAYGUnitRateSplit` holds it at least 10 %
above the entry rung of that offer and above every rung.) That splits across
what a unit is made of:

| SKU | OMR/month | Annual (× 12) | Unit price (÷ 8760) | Why |
|---|---|---|---|---|
| `k8s.vcpu` | 2.000 per vCPU | 24.000 | `0.00273973` per vcpu-hour | the compute share of the 2.75 unit |
| `k8s.mem_gb` | 0.375 per GiB | 4.500 | `0.00051370` per gib-hour | 2.75 − 2.00 = 0.75 over the 2 GiB a unit carries |
| `k8s.pvc_gb` | 0.219 per GB | 2.628 | `0.00030000` per gb-hour (exact) | not from the ladder — no plan bundles storage; set ~31 % above the 0.00022831 OMR per GB-hour the cloud charges for the SSD underneath |

`2.00 + 2 × 0.375 = 2.75` is asserted by `TestPAYGUnitRateSplit`, so the split
and the ladder cannot drift apart. Conversion uses the book's own divisor
(annual ÷ 8760 = monthly ÷ 730), so an operator who changes the divisor
recomputes both platform books alike.

**Sanity check.** A flexi Organization holding 4 vCPU + 8 GiB around the clock
pays 730 × (4 × 0.00273973 + 8 × 0.00051370) ≈ **11.00 OMR/month**, against
**9** for the committed M plan of the same shape — the no-commitment premium —
and near **zero** when it is idle.

**Assignment.** `OrgSync` ensures BOTH books on every Organization sync and
points the Organization's `openova-org` source at the one `BookForPlan` names:
the plans book for `s`/`m`/`l`/`xl` (and for an unknown or absent plan, which
keeps the pre-existing fallback rather than inferring pay-per-use), the
pay-per-use book for `flexi`. A source already on the OTHER managed book is
**re-pointed** — that is how a plan change between flexi and a sized plan
reaches the bill. A source on any other book was put there by an operator (a
negotiated clone) and is never touched.

**Migration.** The last entry of `migrations` — appended at the END, because
migrations are positional and an entry inserted mid-list is silently skipped
on an already-migrated database — adds `price_books.description`, moves
"Organization PAYG" to `scope = platform` (only while nothing cloud-shaped is
assigned to it), backfills both books' descriptions where the operator has
written none, and replaces the shipped placeholder rates (`k8s.vcpu`
0.02589041 per vcpu-hour = 18.90 OMR per vCPU-month, an order of magnitude
out) with the derived ones — but ONLY while the book rates no source at all, so
a book that has ever billed anyone is left exactly as it is. Its SQL is built
from `PAYGBookItems()` rather than restating the numbers, so a migrated
Sovereign and a fresh one cannot end up with two different books.

### 2.10 Statements
A statement is the sum of the customer's sources, each rated by its own book,
and is issued in **one** currency. A run for a customer whose sources are
assigned books of different currencies is **refused with 400** naming both
("… a statement is issued in one currency — assign books of one currency");
in an all-customer run that customer carries the message in its own result
and every other customer is still rated.

Filters (period, customer, status). Run period. Statement view: waterfall (list
→ discounts → net → tax → total), lines grouped by service kind with per-source
breakdown, printable, CSV. The Issue confirm carries a checked-by-default
"Email the statement to the customer" box (§3.9).

### 2.11 Reports
Scheduled plain-text cost reports, the way a cloud console mails a cost report
on a schedule. KPIs (schedules, sent last 30 days, failures, next due); table
(name, scope, cadence in words, recipients, sections, next run, last sent,
active) with Create / Edit (name, scope, cadence, weekday or day-of-month,
hour UTC, recipients, section checkboxes, active), Delete, Preview (the exact
text the next send mails, in a `<pre>`), Send now, and a deliveries log per
schedule. Customer lens `/my/reports`: a customer-admin manages schedules for
its own customer only; a viewer reads and previews.

### 2.11 Discount combination rule
Founder direction 2026-09-08 (EPIC #6867): *"why don't we provide a
stack/aggregation function selection?"* Until then every percent discount was
computed against the untouched base and **summed** — a 10 % campaign for all
customers plus a 20 % SKU discount took 30 % off that SKU — which reads as a
surprise on a bill. The rule is now an operator setting, read at statement run
time and printed on the statement.

**Setting.** `billing_settings` is a single-row table (`id = 1`,
`discount_rule TEXT NOT NULL DEFAULT 'most-specific'`, `updated_at`); the
migration seeds the row and a wiped row reads as the defaults. `GET|PUT
/api/v1/billing-settings` `{discount_rule}`, operator-only, 400 naming the
accepted values on an unknown rule, audited as `billing.settings` with the
previous value. The Discounts page carries a "Combination rule" card at the
top: a segmented control over the four rules, a one-line explanation, a live
example computed client-side by `ui/src/lib/discountRule.ts` (the same
arithmetic as the engine, unit-tested against the engine's fixture), Save.

**The four rules** decide, **per SKU** (a discount applies to a meter; the
lines of one meter share every applicable discount), what happens when more
than one percent discount applies:

| rule | per line | 10 % global + 20 % on A, list 100 (A 50, B 50) |
|---|---|---|
| `most-specific` (default) | the one percent with the narrowest scope wins — a SKU discount beats a whole-bill one; at the same scope the higher percent wins | A 20 % (10) + B 10 % (5) = **15** |
| `highest` | the highest percent wins regardless of scope (scope is the tie-break) | A 20 % (10) + B 10 % (5) = **15**; with a 30 % global instead: 30 on both = **30**, where most-specific gives A 20 % (10) + B 30 % (15) = **25** |
| `stack` | every applicable percent is summed against the untouched base — what every statement did before this section | A 30 % (15) + B 10 % (5) = **20** |
| `compound` | percents multiply: 10 % then 20 % is 1 − 0.9 × 0.8 = 28 % | A 28 % (14) + B 10 % (5) = **19** |

Scope means SKU-scoped vs whole-bill only. The customer dimension does not
enter — a customer's own discount and an all-customer campaign both already
apply to that customer's statement — and a tie at the same scope goes to the
higher percent, so a customer never loses on a tie. **Fixed amounts** come off
what remains after the percentages, in every rule, clamped so the bill never
goes below zero (a 100 credit on the 15-off example above takes the remaining
85). Money stays exact (`big.Rat`); the per-discount breakdown is rounded once.

**Stackable.** A per-discount boolean (`discounts.stackable`, default false;
the "Stackable" checkbox column on the Discounts page saves inline via
`PATCH /discounts/{id} {stackable}`; create/PUT accept it). Under
`most-specific` and `highest` a stackable discount is **added on top of the
winner** instead of competing with it — the campaign on top of the contract:
with the 20 % on A stackable, A takes 10 % + 20 % = 15 and the bill 20. Under
`stack` and `compound` the flag changes nothing. Stackable discounts never
win; if every candidate on a line is stackable they simply add.

**On the statement.** `statements.discount_rule` (wire key `discount_rule`)
records the rule in force when the run wrote the statement, so an issued bill
states which rule produced its numbers; the migration backfills `stack` on
statements that carry a discount breakdown, because summing is what produced
them. Changing the setting never rewrites an issued statement — the next run
states the new rule. Each `discount_detail` entry carries `stackable` when
set, and a discount that matched the bill but lost on every line it matched
under `most-specific` / `highest` is still on the bill with `amount` 0 and
`superseded_by` = the winner's id, so the statement view shows "not applied:
superseded by <name>" rather than a discount that silently vanished. The
statement view names the rule next to the discount block.

**Tests.** `internal/rating/discount_test.go` pins every number in the table
above plus the stackable and fixed-after-percent cases;
`internal/store/billing_settings_integration_test.go` the setting round-trip,
the `stackable` column and the rule recorded on a real run;
`internal/api/billing_settings_test.go` the endpoints' validation, scope and
audit; `ui/src/lib/discountRule.test.ts` the client-side example.

## 3. API contracts (all under `/api/v1`, JSON, scope-filtered)

Dates are `YYYY-MM-DD`, windows are half-open `[from, to)`. Money is a decimal
number in the **reporting currency** (§3.10) on every cost surface — explore,
summary, resources, anomalies, recommendations, budgets, allocation, reports —
and in the customer's price-book currency on statements and price books, which
are never converted. `customer` query values are customer ids, and every one
of them is INTERSECTED with the caller's scope server-side: a customer role
sees its own customer, a partner role its partner's customers (§13.5), the
operator whichever it asked for. Naming a customer outside the scope returns
an empty document, never someone else's rows.

### 3.1 `GET /cost/explore` · `GET /customers/{id}/cost/explore`
Params: `from`, `to`, `granularity=hour|day|month` (`hour` only for windows of at
most 14 days — 336 buckets; every grain is capped at 400 buckets),
`group_by=none|customer|source|kind|sku|region|resource|tier|namespace|enterprise_project|tag:<key>`,
`metric=cost|usage` (usage requires `group_by=sku` or a single `sku` filter),
include filters `customer|kind|sku|region|source|resource|tier|namespace|enterprise_project|tag:<key>=a,b`,
exclude filters `exclude_<dim>=a,b`, `limit` (top-N groups, default 10, 0 = all),
`compare_from`/`compare_to` (`YYYY-MM-DD`, half-open, both or neither — the window
`previous` and `delta_pct` are measured against; it may be any length and may
overlap the window; omitted = the same-length window immediately before `from`).
Buckets are `YYYY-MM-DDTHH` (hour, UTC), `YYYY-MM-DD` (day) or `YYYY-MM` (month).

**Tags and enterprise project** (the AWS cost-allocation-tag / Azure tag
dimension). `tag:<key>` is a dynamic dimension over the resource tags the
collectors store in `labels.tags`: the Huawei ECS/EVS/EIP/ELB/RDS-family
tags (all three wire shapes — `["k=v"]`, `[{key,value}]`, `{k: v}` — folded
into one map, keys case-sensitive, ≤50 tags, keys ≤128 chars), and on the
Sovereign's own cluster the pod/PVC labels `app.kubernetes.io/name|instance|component`
and `openova.io/application`, exposed as `tag:app|instance|component|application`
— which is cost per Application. Records without the key group as
`(untagged)`, and `(untagged)` is a legal filter value. The key must match
`^[A-Za-z0-9_.:/@-]{1,128}$` (400 naming the rule otherwise) and is bound as a
SQL parameter, never interpolated; the colon may be URL-encoded.
`enterprise_project` is a static dimension over `labels.enterprise_project`
(`(none)` when absent). `GET /cost/dimensions` additionally returns `tag_keys`
(the distinct keys in the window, scoped and filtered like the explorer) and,
when `group_by` or a filter names a tag, that tag's values under
`dimensions["tag:<key>"]`.

```json
{
  "from": "2026-09-01", "to": "2026-09-08", "granularity": "day",
  "group_by": "kind", "metric": "cost", "currency": "OMR",
  "buckets": ["2026-09-01", "…"],
  "groups": [{ "key": "ecs", "label": "ECS", "total": 421.1, "previous": 398.0,
               "delta_pct": 5.8, "share": 0.52, "resources": 12, "values": [60.1, "…"] }],
  "other": { "total": 3.2, "values": ["…"] },
  "total": { "current": 810.4, "previous": 790.2, "delta_pct": 2.6, "resources": 126 },
  "totals_by_bucket": [115.7, "…"],
  "unpriced": [{ "sku": "k8s.vcpu", "unit": "vcpu-hour", "quantity": 1118.4, "resources": 14097 }],
  "unconverted": [{ "currency": "USD", "records": 168, "cost": 84.0 }],
  "mixed_currency": true,
  "forecast": { "month_end": 2712.5, "run_rate_daily": 92.1, "trend_daily": 0.8,
                "method": "weekday-seasonal", "days_observed": 21, "days_in_month": 30,
                "confidence": "medium",
                "projection": [{ "day": "2026-09-22", "cost": 98.4 }, "…"],
                "weekday_factors": { "Mon": 1.17, "Tue": 1.17, "Wed": 1.17, "Thu": 1.17,
                                     "Fri": 1.17, "Sat": 0.58, "Sun": 0.58 } },
  "compare": { "from": "2026-08-25", "to": "2026-09-01", "label": "previous period" }
}
```
`forecast` is present only when the window is the current calendar month at day
granularity. `previous` is the same-length window immediately before `from`.

`currency` is always the reporting currency (§3.10); every group, bucket and
total is the exact rational sum of converted record costs rounded once to six
decimals. `unconverted` lists, per price-book currency that has no exchange
rate, the priced records the window holds in it and their cost **in that
currency** — none of it is in any total. `mixed_currency` is true exactly when
`unconverted` is non-empty (it no longer means "several book currencies were
summed": nothing is ever summed across currencies).

The forecast method follows how much of the month is complete
(`internal/rating/forecast.go`; every value is a float estimate, never billed):

| complete days | `method` | each remaining day *d* (k = 1 today, 2 tomorrow, …) |
|---|---|---|
| < 7 | `run-rate-Nd` | mean of the N days |
| 7 – 13 | `run-rate-7d+trend` | max(0, rr7 + slope × (3 + k)) |
| ≥ 14 | `weekday-seasonal` | max(0, (mean₂₈ + slope × ((W−1)/2 + k)) × factor(weekday d)) |

rr7 = mean of the last 7 complete days; mean₂₈ = mean of the last W = min(28, n)
days; slope = least-squares cost change per day (fitted on cost ÷ weekday factor
for the seasonal method, so the weekly shape never reads as a trend); factor(w)
= mean cost on weekday w ÷ overall mean, 1 for a weekday seen fewer than twice.
The slope is applied from the centre of the averaging window because a
window's mean is the fitted line's value at its midpoint. `projection` lists the
exact per-day values summed into `month_end` (today first), so the chart tail
reconciles with the KPI; `weekday_factors` is present only for
`weekday-seasonal`. Confidence: `high` needs ≥ 14 days and a last-week
coefficient of variation < 0.15; `medium` ≥ 7 days; `low` otherwise — and
always `low` when the last week's CV ≥ 0.5.

`compare` is the window every `previous` (and so every `delta_pct`) was summed
over: `label` is `previous period` for the automatic same-length window
immediately before `from`, `custom` when `compare_from`/`compare_to` were given.
The CSV export (`/cost/export.csv`) stays one row per bucket; a custom compare
window is appended to the file name (`cost-<group>-<from>-<to>-vs-<cf>-<ct>.csv`).
Stopped-instance policy of the customer's price book applies exactly as in rating.

### 3.2 `GET /cost/summary` · `GET /customers/{id}/cost/summary`
The overview payload: `currency` (the reporting currency), `mixed_currency`,
`unconverted[{currency,records,cost}]` (the month-to-date list; the 30-day
series' when the month has none), `mtd{cost,from,to,days}`,
`forecast{month_end,run_rate_daily,trend_daily,method,days_observed,days_in_month,confidence,projection[{day,cost}],weekday_factors?}`
(same object as §3.1),
`last_month{period,cost}`, `prev_mtd{cost}` (same day count last month),
`mom_delta_pct`, `avg_daily_30d`, `resources_live`, `unpriced_skus`,
`customers{active,pending,suspended}`, `sources{verified,failed,pending}`,
`last_collected_at`, `daily[{day,cost}]` (30 days), `by_customer[{id,name,slug,cost,share}]`,
`by_kind[{key,label,cost,share}]`, `budgets[…status rows]`, `anomalies[…]`,
`statements{draft,issued,latest[…]}`. `GET /overview` returns the same document.

The global blocks belong to `GET /cost/summary` alone. On
`GET /customers/{id}/cost/summary` — the operator's customer page as much as a
customer principal's own — `sources` counts and `statements` lists only that
customer's, and `customers` is `{}`; the explorer blocks are already
customer-filtered. (The hw307 walk found the operator's customer page carrying
every customer's statements and every source's status.)

### 3.3 `GET /cost/export.csv`
Same params as explore; one row per (bucket, group).

### 3.4 `GET /resources` · `GET /customers/{id}/resources`
Params: `from`, `to`, `kind`, `region`, `status=live|stopped|deleted|all`, `q`,
`sort=cost|name|kind|first_seen|last_seen`, `order`, `limit`, `offset`.
Returns `rows[{source_id,resource_id,kind,name,region,customer_id,customer_name,
status,first_seen,last_seen,deleted_at,cost,currency,unconverted?,lines[{sku,unit,quantity,cost}]}]`,
`total`, `sum_cost`, `currency`, `mixed_currency`. `cost` and `currency` are the
reporting currency; a row whose book currency has no rate carries `cost` 0 and
`unconverted: true`, and `mixed_currency` says whether any row of the filtered
set is like that. `GET /resources/{source_id}/{resource_id}` adds `daily[]`,
`attrs`, `transitions`, `records_recent[]`.

### 3.5 Budgets
`GET|POST /budgets`, `GET|PUT|DELETE /budgets/{id}`, `GET /budgets/{id}/status?period=YYYY-MM`,
`GET /customers/{id}/budgets`. Budget: `{id,name,customer_id|null,amount,currency,
period:"monthly",thresholds:[50,80,100],notify_emails:[…],active}`. Status:
`{actual,forecast,pct_actual,pct_forecast,status:ok|warning|exceeded|unknown,
status_reason,thresholds:[{pct,crossed,alerted_at}]}`. `unknown` is a total that
leaves rows out (a usage SKU without a rate, a currency without an exchange
rate) and that its known part does not already exceed; `status_reason` says
which rows. The evaluator runs when the ledger is written: a customer is
evaluated one minute after its first usage write (two writes in that minute
give one evaluation), every customer at start and once a day. It records a
crossing once per threshold per period (`budget_alerts`), writes an audit entry
and mails `notify_emails`. The spend limits (§22.11) are evaluated in the same
pass.

A budget's `amount` is in the **reporting currency** (§3.10): `actual` is the
explorer's converted month total, so the cap must be in the same unit. `currency`
defaults to the reporting currency and any other value is refused with 400
naming it (`currency must be the reporting currency (OMR)…`).

### 3.6 `GET /anomalies` · `GET /customers/{id}/anomalies`
Params `from`, `to`. Daily cost per (customer, kind) is compared with the trailing
14-day mean/σ; a day is flagged when `z ≥ 3`, `actual ≥ 1.3 × mean` and the
absolute impact is at least 1 currency unit. Rows carry `drivers[]` — the SKUs and
resources whose Δ explains the spike.

Shipped shape (`internal/anomaly`, `internal/store/anomalies.go`, `internal/api/anomalies.go`):
the baseline needs ≥ 5 prior days with data (absent days are unknown, not zero);
σ = 0 makes z infinite, so `score` is capped at 99 (JSON cannot carry Inf); `actual`
is the ledger's exact day total, `expected`/`impact`/`score` are statistics. A driver's
`delta` is the day's cost minus the mean daily cost of the 7 calendar days before it,
per SKU and per resource, top 5 by |Δ|, zero deltas dropped. Default window = last
30 days; the summary block is the last 7 days, top 5 by impact.

### 3.7 `GET /recommendations` · `GET /customers/{id}/recommendations`
Rows `{type,severity,customer_id,customer_name,resource_id,resource_name,kind,title,detail,
monthly_saving,currency,evidence}`, `total_monthly_saving`, `currency` (the
reporting currency) and `unconverted[{currency,records,cost}]`. A saving is
computed from the customer's book rates and converted with the book currency's
exchange rate (§3.10); when the book currency has no rate the row keeps its
book currency, carries `evidence.unconverted = true`, is left out of
`total_monthly_saving` and is summed under `unconverted`. Types:
`stopped-instance-billed`, `unattached-volume`, `unbound-eip`, `low-cpu-utilisation`
(7-day mean < 10 % → one flavor step down), `unpriced-sku`, `stale-source`,
`no-price-book`. Savings = rate × 730 h.

Shipped rules (`internal/recommend`, inputs from `internal/store/recommendations.go`):
resource savings reuse the collector's `SKUsFor` (ECS `ecs.<flavor>`, EVS
`evs.<class>.gb × size_gb`, EIP `eip + eip.bandwidth_mbps × bandwidth_mbps`), exact
rational money. `stopped-instance-billed` fires only under `bill_stopped = compute` and
only when the flavor is priced (otherwise nothing is billed). `unbound-eip` uses
`attrs.status = DOWN` as the signal — Huawei reports an EIP bound to no port as DOWN —
and carries it as `evidence.status`. `low-cpu-utilisation` needs ≥ 48 hourly samples;
when the smaller SKU is not on the rate card the saving is half the current rate with
`evidence.estimate = true`. `unpriced-sku` covers customers that HAVE a book (a bookless
customer gets one `no-price-book` row instead) and never the `ecs.cpu_util` metric.
`stale-source` reasons: `failed`, `error`, `never-collected`, `stale` (> 2 h); sources of
non-active customers are dormant, not stale. Rows sort by `monthly_saving` desc, then
severity, type, id; ids are `type:customer:resource` / `type:customer:sku` /
`type:source` / `type:customer`.

### 3.8 CRUD gaps closed
- `DELETE /customers/{id}` — 409 while issued statements exist.
- `POST /customers/{id}/organization-identity {decision: continue|close, candidate}` —
  the sovereign-admin's answer for a record the synchronisation could not
  decide (§4.2); 409 when `candidate` is no longer the Organization shown.
- `POST|PATCH /customers[/{id}]` accept `plan_slug` (`s|m|l|xl|flexi|""`,
  case-folded); every customer read carries it. A PATCH on an Organization
  customer is 400 — its plan is read from the Organization CR (§2.8).
- `DELETE /pricebooks/{id}` (409 while assigned) · `POST /pricebooks/{id}/clone {name}` ·
  `PATCH|DELETE /pricebooks/{id}/items/{sku}` · `GET /pricebooks/{id}/export.csv` ·
  `GET /pricebooks/{id}/coverage`.
- `GET|POST /discounts` (global list; `customer_id` null = all customers) ·
  `GET|PUT|DELETE /discounts/{id}`; existing customer-scoped routes kept.
- **Sources carry the price book (§2).** `GET /sources` is the operator-wide
  directory (every source with `layer`, `price_book_id`, `price_book_name`,
  `internal` and its customer; `?internal=true` adds the Sovereign's own
  internal source). `GET|PATCH /sources/{id}` and
  `GET|PATCH /customers/{id}/sources/{sid}` read and edit one source:
  `region`, `project_id`, `scope_token`, `domain_id`, `price_book_id`.
  A book whose `scope` is not the source's `layer` is **400**
  `price book scope <X> does not match source layer <Y>`, and nothing else in
  the patch is applied; an unknown book id is 400, not 500; `""` clears the
  book. A customer-admin may still change `scope_token` only. The internal
  source is never edited through the API (400).
  `POST /customers/{id}/sources` accepts `price_book_id` alongside the kind,
  and offers **cloud kinds only** (`huawei-project`, `file`) — platform
  sources are created by the Organization sync.
- `POST /pricebooks` accepts `scope` (`cloud` | `platform`, default cloud);
  `GET /pricebooks` and `GET /pricebooks/{id}` return it. `PUT` may change it
  only while no source is assigned (409 otherwise).
  `GET /pricebooks/{id}/coverage` returns `scope`, the assigned `sources`
  (`{source_id, customer_id, customer_name, customer_slug, label, kind,
  layer}`), the distinct `customers`, `skus_in_use` (each with
  `not_sold_per_use`), `coverage_pct`, `unpriced_count` and `not_sold_count`.
  `DELETE /pricebooks/{id}` is 409 while any SOURCE is assigned, with
  `details.sources` and `details.customers`.
- **`POST|PATCH /customers` no longer accept a price book.** The
  `price_book_id` key is still decoded and **ignored** with a log line — never
  an error, so an older client is not broken — and `customers.price_book_id`
  is never written again (§4.1). Every customer read carries
  `cloud_source_count` and `platform_source_count`.
- `POST /statements/run` answers **400** when one customer's sources are
  assigned books of different currencies (§2.10).
- The explorer and summary documents carry `not_sold_per_use[]` beside
  `unpriced` / `unpriced_skus` (§2.6).
- `GET /statements` — the operator list, newest period first. `period=YYYY-MM`
  narrows to one period and `customer_id=<id>` (alias `customer`) to one
  customer; both may be given. An id no customer has answers an empty list,
  not 404 — the filter selected nothing. Customer principals always get their
  own list, whatever they ask for.
- `DELETE /statements/{id}` — drafts only.
- `GET|PUT /allocation/settings` — `{weights{vcpu,mem_gib,pvc_gb},overhead_policy:
  separate|distribute,pool:sovereign-cost|manual,manual_amount,currency,
  sovereign_customer_id}`; `currency` is the **reporting currency** of the whole
  service (§3.10; the field keeps its name and place). `GET /allocation` returns
  rows with `allocated_cost`, `rated_revenue`, `margin`, `margin_pct` (all in the
  reporting currency), plus `pool`, `totals` and `unconverted[…]` — priced
  usage the pool or revenue query could not convert.
- `GET|POST /views`, `DELETE /views/{id}` — saved explorer views per user.

### 3.9 Scheduled reports + statement mail
`GET|POST /reports/schedules`, `GET|PUT|DELETE /reports/schedules/{id}`,
`POST /reports/schedules/{id}/send` → `{sent_to, subject, window_from, window_to, delivery}`,
`GET /reports/schedules/{id}/preview` → `{subject, body, window_from, window_to, recipients}`,
`GET /reports/schedules/{id}/deliveries`, `GET /customers/{id}/reports/schedules`.
Schedule: `{id, name, customer_id|null, cadence: daily|weekly|monthly, day_of_week
(0=Sun..6, weekly), day_of_month (1..28, monthly), hour_utc, recipients[≤20],
sections ⊆ {summary, services, customers, budgets, anomalies, recommendations},
active, last_sent_at, next_at, sent_30d, failed_30d, last_error}`. Reads follow
the session scope; the operator writes any schedule, a customer-admin only its
own customer's (customer_id forced server-side), a viewer none.

The window a send covers is implied by the cadence at send time: daily =
yesterday, weekly = the last 7 complete days, monthly = the previous calendar
month; today is never included. `internal/report` builds the document from the
same store calls the explorer, budgets, anomalies and recommendations endpoints
use (never HTTP) and renders it as ≤ 78-column plain text: window label
("1–7 Sep 2026"), total vs the previous period, month to date + forecast,
top 5 services (cost, share, Δ), top 5 customers (operator scope only), budget
standings, anomaly count + biggest, recommendation count + total saving, unpriced
SKUs, console link. A golden test pins the text. The scheduler polls every
5 minutes (first poll one minute after start); `ClaimReportRun` is a
compare-and-set on `next_at`, so two replicas never mail one due instant twice.
Every attempt is a `report_deliveries` row; a failure records `ok=false, error`
and still advances `next_at` (no retry storm); audit `report.sent` /
`report.failed`.

`POST /statements/{id}/issue` takes an optional `{notify: bool}` (default
true). On the draft → issued transition only — issuing stays idempotent — the
customer's `admin_email` and every `customer_users` admin receive a plain-text
statement summary (period, list → discount → net → tax → total, largest lines,
link `PUBLIC_URL/statements/<id>`); audit `statement.notified {recipients}`.
A re-issue never mails again.

### 3.10 Currency rates — `GET /currencies`, `GET|PUT|DELETE /currencies/{code}`
Operator-only. Price books carry a currency and customers' books may differ;
like a cloud console, every cost surface reports in **one reporting currency**
with stored exchange rates. The reporting currency is
`allocation_settings.currency` (the field keeps its name; PUT
`/allocation/settings` changes it).

`GET /currencies` → `{reporting_currency, rates:[{code, per_base, source,
updated_at}]}`. `PUT /currencies/{code} {per_base}` (optional `source`, default
`manual`) creates or replaces a rate; `code` must be three letters (400
otherwise), `per_base` a number > 0 (400), and the reporting currency itself is
refused with 400 `reporting currency …: its rate is 1 by definition`. `GET
/currencies/{code}` reads one rate (the reporting currency answers `per_base` 1,
`source: reporting`); `DELETE` removes one (404 when absent). Every write is
audited as `currency.rate` `{code, per_base | deleted, previous_per_base?,
source}`.

`per_base` is how many units of `code` **one unit of the reporting currency**
buys: 1 OMR = 2.6 USD → `USD 2.6`. The priced ledger (`store/cost.go`
`costBaseSQL`) carries, next to `cost` in the book currency,

    cost_base = cost / per_base(book currency)      per_base(reporting) = 1

and every reader — explorer, summary, resources, anomalies, budgets (`actual`),
allocation (pool, revenue), reports — sums `cost_base` and reports `currency =
<reporting>`. Recommendation savings are converted the same way on the Go side
(`store.ToBase`). A record whose book currency has no rate has `cost_base NULL`:
it is **left out of every total** and counted, per currency, in the document's
`unconverted[{currency, records, cost}]` list (cost in that currency), with
`mixed_currency = true`. Nothing is ever summed across currencies. Changing the
reporting currency does not rewrite the stored rates — they are relative to the
new one from that moment, and the former reporting currency is unconverted until
a rate for it is entered.

**Statements are not converted.** A statement is issued in the customer's
price-book currency — that is the bill the customer pays — so `statements`
and `rated_lines` keep the book currency and the explorer ↔ statement
reconciliation holds record for record within one book. Price books keep
their own currency too.

## 4. Data model additions (migrations 6+)

```
budgets(id, name, customer_id NULL, amount numeric, currency, period, thresholds int[],
        notify_emails text[], active, created_at, updated_at)
budget_alerts(id, budget_id, period, threshold, actual numeric, at)   UNIQUE(budget_id, period, threshold)
allocation_settings(id=1, weights jsonb, overhead_policy, pool, manual_amount, currency,
        sovereign_customer_id NULL, updated_at)
saved_views(id, owner_email, name, page, params jsonb, created_at)
discounts.customer_id → NULLABLE (global campaigns)
INDEX usage_records (window_start, sku); INDEX usage_records (customer_id, resource_kind, window_start)
report_schedules(id, name, customer_id NULL, cadence, day_of_week NULL, day_of_month NULL, hour_utc,
        recipients text[], sections text[], active, last_sent_at, next_at, created_at, updated_at)
report_deliveries(id, schedule_id, sent_at, window_from date, window_to date, recipients text[],
        subject, ok, error)
currency_rates(code TEXT PK CHECK '^[A-Z]{3}$', per_base NUMERIC(20,10) CHECK (> 0),
        source TEXT DEFAULT 'manual', updated_at)        -- allocation_settings.currency is the reporting currency

-- Two-layer ownership (§2), one migration:
cost_sources.layer      TEXT NOT NULL GENERATED ALWAYS AS
                        (CASE WHEN kind IN ('huawei-project','file') THEN 'cloud' ELSE 'platform' END) STORED
                        CHECK (layer IN ('cloud','platform'))
cost_sources.price_book_id UUID NULL REFERENCES price_books(id)
cost_sources.internal   BOOLEAN NOT NULL DEFAULT false
cost_sources.customer_id → NULLABLE          -- the internal source has no customer
cost_sources.kind       += 'openova-platform'
CHECK ((internal AND customer_id IS NULL AND kind = 'openova-platform')
       OR (NOT internal AND customer_id IS NOT NULL))
UNIQUE INDEX (kind, region, project_id) WHERE customer_id IS NULL   -- one internal source per slug
usage_records.customer_id → NULLABLE          -- the internal source's rows carry none
price_books.scope       TEXT NOT NULL DEFAULT 'cloud' CHECK (scope IN ('cloud','platform'))

-- Capacity (§11), one migration appended last:
capacity_regions(id, code UNIQUE lower-case, name, cloud_source_kind IN ('huawei-project','file'), created_at)
capacity_zones(id, region_id → regions CASCADE, code lower-case, name, is_default, created_at)   UNIQUE(region_id, code)
        UNIQUE INDEX (region_id) WHERE is_default                       -- one default zone per region
capacity_pools(id, zone_id → zones CASCADE, family CHECK IN (the seven families), total NUMERIC(20,6) >= 0,
        reserved NUMERIC(20,6) >= 0, source DEFAULT 'manual', note, updated_by, updated_at)   UNIQUE(zone_id, family)
capacity_pool_history(id, pool_id → pools CASCADE, total, source, note, changed_by, changed_at)
sku_footprints(sku, family CHECK, amount NUMERIC(20,6) > 0, source DEFAULT 'manual', updated_at)   PK(sku, family)
        -- seeded from the National Cloud list (capacity.Seed), source = 'seed'
sku_caps(zone_id → zones CASCADE, sku, total NUMERIC(20,6) >= 0, updated_by, updated_at)   PK(zone_id, sku)
```

### 4.1 Migrating the customer-level price book

One migration (`store.MigrationTwoLayerSources`), schema and data in one
transaction, idempotent, and pinned end to end by
`TestIntegrationTwoLayerMigrationMovesBooksOntoSources`, which stands a
database at the PREVIOUS shape, writes the rows the old model wrote, applies
the migration and asserts every clause:

1. The plans book (`EnsurePlanBook`'s name) becomes `scope = platform`; every
   other book is `cloud`.
2. `customers.price_book_id` is **copied onto each of that customer's sources
   whose layer matches the book's scope** — a platform book therefore never
   lands on a cloud source, which stays bookless rather than mis-rated.
3. Platform sources still without a book get the plans book.
4. The customer row whose Organization is the Sovereign's own (found by the
   `openova-org` source carrying `tier: platform-overhead` usage — the way
   OrgSync identifies it) becomes `kind = 'external'`, `org_slug NULL`,
   `plan_slug ''`; its `openova-org` source becomes `kind='openova-platform'`,
   `internal = true`, `customer_id = NULL`, and its usage rows lose their
   customer. Its cloud sources stay with it: the landlord is a plain customer.
5. `customers.price_book_id` is **kept as a deprecated column**: the API stops
   writing it and the UI stops showing it, and the JSON key stays for
   compatibility. Nothing reads it for rating any more.

At runtime the same conversion happens on the first sync of the internal
Organization (`OrgSync.syncInternalOrganization` →
`RetireOrganizationCustomer`), for a database that had not yet collected
overhead usage when the migration ran.

Cost is computed at query time by joining `usage_records` to the customer's
price book — no rollup table, no second source of truth, and a price change is
visible immediately. Measured shape on hw307 (72 k rows, 42 MB) aggregates in
tens of milliseconds; the two indexes above keep month-scale windows there.

### 4.2 Whose record an Organization's customer is

An Organization's name is free again once the Organization is deleted, so the
name says nothing about whose billing record a customer is. The record carries
the Organization's own identity: `org_tenant_id` (its `openova.io/tenant-id`
label, which survives a restore and a failover) and `org_uid` (its object
uid). `Customer.CompareOrganization` is the one rule, asked by the Organization
sync, the hourly usage, the model usage and everything that acts on an
Organization for money (spend limit, wallet, collections). The first row that
applies answers:

| What is known | Answer |
|---|---|
| the uid is equal | same, also after its tenant-id label was corrected |
| both have a tenant id | equal: same; different: another Organization |
| the uid differs and the record's Organization was seen deleted | another |
| the uid differs, no tenant id to compare, no deletion seen | undecided |
| the record is from before this rule | same; undecided when it already bills an Organization and the live one was created after it |

- **Same**: the record continues; an identity it lacks is written once.
- **Another**: in one transaction the old record is closed (slug
  `<slug>-closed-<id>`, `org_former_slug`, `org_closed_at`, no Organization,
  sources disabled, open spending stops and undelivered decisions ended) and
  keeps its usage, prices, balance and invoices. The new Organization gets an
  empty record, and nothing from before its creation (`org_since`) is billed.
  A record made by an import that took an Organization's identity is closed
  the same way.
- **Undecided**: neither continued nor closed. Nothing is billed to it and
  nothing acts on the Organization; Customers and the customer's page show
  "needs a decision" with the two answers of §3.8. After "a new Organization"
  the next sync (hourly at the latest) creates the empty record. The usage
  collector reaches 31 days back, so an answer within that time loses nothing.
  A suspension or resumption asked for meanwhile is recorded as refused, never
  as done, and can be repeated after the answer; the automatic ones (overdue
  invoices, an empty or refilled wallet) wait and are done after it.

A closed record belongs to no Organization again: a PATCH of `org_slug` on it
is refused.

## 5. Charts

A dependency-free SVG chart set in `ui/src/components/charts/` — stacked bars,
line (with dashed forecast segment), area, donut, ranked horizontal bars,
sparkline, waterfall, progress bar — sharing one 12-colour palette, a hover
tooltip, a legend, and a `formatMoney` axis. No chart renders an empty frame:
absence of data is stated in words, never drawn as zero.

## 6. Verification standard

- Go unit tests on every computation (forecast, anomaly scoring, recommendation
  rules, allocation with weights/overhead policies, discount waterfall) with
  discriminating cases (a mutant that swaps two passes must fail).
- Integration tests against Postgres for every new query, including scope leaks
  (customer A cannot read B's cost) and the explore ↔ statement reconciliation:
  explore total for a period == statement subtotal for that period.
- A **wire-contract test**: the Go overview/explore handlers write a golden JSON
  fixture; the UI's parsing tests read that fixture — the class of bug that
  produced the zeros cannot recur silently.
- UI: vitest on data mappers; a rendered walk on hw307 with screenshots for
  every page in §2, recorded in `docs/ledger/UAT.md`.

## 7. Synthetic history for showcases

Everything above describes surfaces that are only convincing against data with
a past. A freshly provisioned Sovereign has none: the explorer draws one
bucket, the anomaly detector has no baseline to judge against, no budget has
ever crossed a threshold and the statements list is empty. `cmd/seed-history`
(EPIC #6867, founder direction 2026-09-08) manufactures that past —
1 June to 1 September 2026 at hourly granularity, for six customers who are
all decommissioned before the window closes, so **the real data from
2 September stands alone** and the showcase customers read as having been
moved off, deleted or decommissioned. §7.1 covers the second half of the job:
giving the Sovereign's own landlord customer a past that converges on its real
present, so the series joins the two instead of jumping between them.

**Where it writes.** Through the product's own surfaces wherever they exist —
`POST /customers`, sources, price books, discounts, budgets, `POST /contracts`
and `PUT /contracts/{id}/items`, `POST /statements/run`,
`POST /statements/{id}/issue` with `notify:false` — so
every invariant, validation and audit entry is the product's own rather than
this tool's imitation of it. Three things have no endpoint, because the
collectors write them and nothing else does: the usage ledger, the resource
inventory, and the `created_at` / `issued_at` timestamps that make the history
read as history. Those go through `internal/store` — `UpsertUsage`,
`UpsertInventory`, `SetInventoryBounds` — which is the same code path the
Huawei and platform collectors take. That is why the command needs a `--dsn`
as well as a `--base-url`, and it is the same split
`tests/e2e/chargeback/seed.sh` already uses.

**Determinism.** Every quantity is a function of `(seed, customer, resource,
hour)` alone, hashed with FNV-1a into a PCG stream — never of generation order
and never of the window asked for. Two runs with the same seed produce
identical bytes; a run over a narrower window agrees with the wider one on
every shared hour. That is what makes the command idempotent rather than
merely re-runnable: usage upserts on `(source, resource, sku, window_start)`,
so a second pass rewrites the same rows with the same values. Measured on a
full local run: a re-run changed no row count and no metered quantity across
291,343 records.

**Marking.** Customers and sources are named `demo-*`, discounts and budgets
`demo: *`, and every usage record and inventory row carries
`{"synthetic":"true"}` in its labels. `--purge` deletes exactly what those
selectors match — five of them, the fifth being the source NAME, which is the
only one that can reach the landlord backfill of §7.1 (it hangs off a real
customer). Two findings from building it, both now covered by the purge:
`audit_log.customer_id` carries **no foreign key**, so deleting a customer does
not cascade to its audit trail and left 111 orphaned rows behind; and the audit
log is append-only by design, so writing the decommission note unconditionally
stacked a second copy on every re-run. The selectors are pinned by test against
real names taken from live databases — a customer named `acmewalk307`, a
discount named `demo`, a budget named `demonstration cap` — none of which the
purge may touch. Price books are never purged at all: `"National Cloud list
2026"` priced the real August 2026 statement on hw307, and a showcase must
never move a real rate.

**Rates.** The cloud rate card is **resolved, never minted** (§7.2). The eight
hourly rates in `internal/synth` are only the fallback used when a card has to
be created; they reproduce to the last decimal the ones the hw307 book rated
the real August statement with (`docs/sessions/2026-08-31/chargeback-walk/
statement-2026-08.csv`), and a test pins them. The plan SKUs are priced by the
product's own `store.EnsurePlanBook`, so a showcase Organization is billed at
exactly the platform's rate, and the `k8s.*` meters stay unpriced — an
Organization's bill is its plan and nothing else, which §2.8 requires and a
test asserts.

**What the scenario demonstrates.** A worker pool scaling 6 → 10 on a weekly
rhythm; a three-day migration in which two ECS generations overlap; a promo
weekend; a bandwidth anomaly on 22 August that the product's own
`internal/anomaly` rule flags at z = 12.25 through `GET /anomalies`; a 1,800
OMR budget that reaches 50 % in June, 80 % in July and 100 % in August; plan
upgrades and a downgrade, each splitting the switch day into exactly 24
plan-hours; a suspended Organization that pays its plan and meters nothing
else; and eighteen statements issued on the first of the following month.

**Three contracts, so the Contracts module demonstrates itself.** The seeder
made customers, sources, price books and three months of usage, but no
agreement, and the founder opened the only contract on hw307 to an almost
blank page (2026-10-04: *"is this a proper example?"*). A module whose only
record on a fresh environment is empty demonstrates nothing, so three of the
six showcase customers now carry one agreement each, created by name through
the contracts API before their statements are run and therefore **rating
those statements**: **Gulf Retail Group** — a twelve-month framework
agreement, auto-renewing with 60 days' notice, eight `ecs.m7n.xlarge.8`
committed at 30 % off (5,952 instance-hours; June and July sit under the head,
August's 6,734 pays the excess at list), 1 TB of SSD and a 10 Mbps pipe as
allowances, and a 1,500 OMR floor the shaped months fall under, so the
true-up line appears; **Dhofar Logistics** — storage-led, 4 TB of SSD at a
committed *price* of 0.00018 per GB-hour, a 4 Mbps allowance that carries
over, 90 days' notice and **no** auto-renewal, so it is the one the
renewals-due list will name; **Nizwa Fintech** — a **spend commitment**
(§15.3a) of 20 OMR a month for 15 % off the whole bill, with no header
minimum, so every plan month (5 / 9 / 16 OMR) is trued up to the 20 and the
discount shows beside the true-up. Between them the three carry every kind of
line the engine rates, which `TestShowcaseContractsCoverEveryKind` pins. Each
starts 2026-01-01 for twelve months; `synth.Contract.Term` pulls the start
back to the first month of a `--from` that precedes it and lengthens the term
past a `--to` that outruns it, so the agreement is active for every month
generated whatever window is asked for. The contract is matched by name on a
re-run and written to only when something differs from the scenario — the API
audits every write, and identical terms re-sent on every run would stack an
entry each time; `TestShowcaseContractsAreSeededRatedAndPurged` holds that a
second run leaves `updated_at` and the audit count where they were, that
August's compute rates 5,952 at the committed price and the rest at list, and
that `--purge` removes the three with the rest of the showcase.

One deliberate tension is recorded rather than hidden. The founder asked for
each cloud customer to bill 1,500–4,000 OMR a month *and* for the 1,800 OMR
budget to reach 80 % in July and 100 % in August. Those cannot both hold in
June: 1,500 is 83 % of 1,800, so any June inside the band already crosses the
80 % threshold and flattens the escalation the budget exists to show. The
escalation wins; Gulf Retail's June is 1,418 OMR, 5 % under the band, and the
test that checks the band names that month as the exception and why.

### 7.1 The landlord backfill — continuity across the join

Six invented customers and nothing else left two visible defects in the very
chart the showcase exists to fill (founder, 2026-09-10, looking at the hw307
overview): *"step 1st is empty and the actual usage was already there from the
beginning, you failed to show the continuity"*. Both were real.

**The hole.** The showcase window ends at midnight on 1 September; the real
collection on hw307 begins at **2026-09-02 10:21:09Z**, when the Sovereign was
provisioned. Nothing was written for 1 September or the morning of the 2nd, so
the daily series carried an empty bucket in the middle.

**The jump.** The Sovereign's own landlord customer had no past at all, so the
series stepped from ~150 OMR a day of showcase customers to ~594 OMR a day of
real usage in a different service mix, from one bucket to the next. (About
494 of those 594 OMR were, it turned out on 10 September, a reservation the
cloud never billed — see *Traffic, not reservation* below.) Six
customers appearing and vanishing against a platform with no history reads as
"nothing existed, then everything appeared" — the opposite of the story.

The fix is a synthetic past for the landlord that **converges on its real
present**, so the join is invisible rather than merely covered. The end state
(`synth.LandlordEndState`) is the measured shape of that customer's real
cloud-layer usage sampled on 5 September 2026, its Elastic-IP billing shape
re-read on 10 September — 10 `m7n.2xlarge.8` and 2 `m7n.xlarge.8`, six
Elastic IPs billed by outbound traffic (§8.2), 102 volumes totalling 2,281 GB,
two NAT gateways, two load balancers — and the backfill grows into exactly that
across two steps (1 July, 1 August) and a storage ramp, then stops at the hour
boundary before the first real record. Priced on the National Cloud list the
final full day is 102.23 OMR against 99.69 for a real day of that shape on the
operator's card without the reservation line: a seam 2.55 % wide, the whole of
it the known `nat.1` rate gap (2.54 OMR a day), pinned by test at 3 % with a
second check that the day *minus* its NAT line sits under the measured figure.

**Reservations do not move; traffic does.** An instance-hour, an address's
hourly fee, a NAT gateway, a load balancer and each volume's size are billed
for existing, so each is constant per resource per hour and steps only when a
resource is added. Only the storage TOTAL drifts, and only because volumes are
created (a 32-step staircase tracking a straight line from 1,400 to 2,281 GB).
Jittering any of them would make the data contradict the billing model it is
there to explain; the tests in `internal/synth/landlord_test.go` hold the
line.

**Traffic, not reservation (10 September).** The first revision of the
backfill mirrored what the pre-0.1.26 collector had recorded: every address
billing its reserved size, `eip.bandwidth_mbps` × hours — 3 × 300 + 3 × 100 =
1,200 Mbps, about 494 OMR a day, 83 % of the bill. That collector could not
read the charge mode (§8.2). The 0.1.26 one does, and on hw307 **all six** of
the landlord's billable addresses are `bandwidth_charge_mode = traffic`,
`bandwidth_share_type = PER`: the cloud bills their outbound gigabytes and
reserves no pipe. The 494 OMR was therefore a charge the cloud never made, and
the backfill had drawn it as a band through the whole showcase with a cliff at
the hour the new collector stopped writing it. The first hourly `eip.traffic_gb`
samples (10 September, 08:00–10:00Z) read 0.013–0.175 GB per address per hour,
about 0.1 on average, roughly 2.4 GB across the six in three hours.

Each address now meters `eip.traffic_gb` (unit `gb`) and no reservation. The
hourly volume is a gauge on a daily profile in Oman local time — about 0.03 GB
through the night, 0.12 across the working day, a 0.20 peak at 20:00 — at 70 %
on Friday and Saturday, jittered ±30 % per (seed, address, hour), the three
300-Mbps addresses carrying twice the 100-Mbps ones with the six weights
averaging to exactly 1, so the roster's total is the profile times six.
Measured on the generated week of 8 August: 96.5 GB across six addresses
against 6 × 0.1 × 168 = 100.8 (4 % off, pinned at 25 %), a big/small ratio of
2.00, and a smallest hour of 0.0098 GB — the curve's floor is a night hour on a
small address on a weekend at the bottom of the jitter band, never zero. The
inventory row keeps `bandwidth_mbps` and adds `bandwidth_charge_mode` and
`bandwidth_share_type`, so it reads like the collector's. Convergence for a
gauge is the same *shape* at the cut, not the same number: the end-state test
checks the traffic line's count and unit exactly and its quantity within the
jitter band, and every reservation exactly. `eip.traffic_gb` stays unpriced,
as §8.2 requires; it sits on both sides of the seam and adds to neither.

**Neutralising the reservations the cloud never billed.** Correcting the
backfill left the real ledger holding every `eip.bandwidth_mbps` row the old
collector wrote for those addresses. `seed-history --neutralise-reservations`
(on by default, part of the landlord step, so `--only landlord` runs it alone)
removes them: for every non-synthetic address of the landlord whose inventory
says `bandwidth_charge_mode = traffic`, the `eip.bandwidth_mbps` usage rows are
deleted, the count and the window removed are logged, and one entry on the
landlord's audit trail (`eip.reservation.neutralise`) says what went and why.
Every clause of the selection is a refusal: an address on charge mode
`bandwidth` really reserves its pipe and keeps every row; an address with no
charge mode — an older gateway that does not publish the bandwidths API — is
left exactly as it is, for the same reason the collector keeps billing it; the
`eip` fee and the `eip.traffic_gb` meter are the cloud's real charges and stay;
another customer's addresses and any synthetic row are out of reach. A pass
that finds nothing writes nothing, so a nightly re-run stacks no entries. The
neutralisation is a correction of the real ledger and is deliberately **not
reversed by `--purge`**: the rows were never billable, and the audit entry
carries no synthetic mark, so both survive a purge.
`TestNeutraliseRemovesOnlyTrafficBilledReservations` runs the three charge
modes, a synthetic address, a second customer, a second pass and a purge
against the real schema. A statement the operator issued over those hours is a
financial record and stands.

**What it refuses to write.** The landlord is a REAL customer, and three rules
follow, each one a rule about not writing: the customer is found and read but
never created, patched, suspended, audited or backdated (measured: its row is
byte-identical after a run); no statement is ever run or issued for it, because
issuing one would put a bill in front of somebody over invented data; and its
rows go on their OWN source, `demo-<slug>-history`, carrying the same price
book as the customer's real cloud source so both halves of the series are rated
identically. Same customer means the explorer grouped by customer draws one
continuous series; separate source means a purge removes exactly the backfill.
A resource still metering in the last hour is handed over **alive** — no
`deleted_at`, because it did not go away, the real collection took it over.

Hanging the backfill off a real customer also exposed a gap in the purge. Its
source step reached sources only through `customers.slug LIKE 'demo-_%'`, which
by construction can never match the landlord: the labelled usage and inventory
rows would have gone, and the `demo-hw307-omani-works-history` source itself
would have stayed behind forever — an orphan `demo-` source on a live customer,
counted in its source directory and its verified-source count.
`synth.SQLSourcePredicate` (`project_id LIKE 'demo-_%'`, paired with
`NOT internal` so the Sovereign's own platform source stays out of reach) is
the second door, pinned by test against real project ids taken from live
databases.

The cut is **discovered, never assumed**: the earliest non-synthetic
`usage_records.window_start` for that customer, truncated to the hour. A row
written at or after it would double-bill an hour the collector already owns.
`--landlord-until` overrides the discovery for a dry run or a database whose
ledger cannot answer; `--landlord ''` disables the backfill entirely.

Measured end to end against a scratch Postgres with control rows standing in
for the real half, under the reservation model the backfill mirrored at the
time: 98 daily buckets from 1 June to 6 September, **not one of them empty**,
and the landlord's last synthetic day and first full real day both 594.09 OMR
— a 0.00 % seam. A purge then removed 545,274 synthetic usage rows, 257
inventory rows, 7 sources and 6 customers while leaving the landlord, its real
source and all 14,300 real rows untouched. Under the traffic model the row and
resource counts are unchanged — each address still emits two lines an hour,
the meter in place of the reservation — and the seam at the new measured day
is held by the unit test; it has not yet been re-measured end to end on hw307.

### 7.2 Borrow a rate card, never mint one

The same look at hw307 found a second defect, and a worse one, because it moved
money rather than a chart. `seed-history` **created** a cloud book,
`"National Cloud list 2026"`, with the nine rates in `internal/synth`. The
operator's own card was already there, called `"National Cloud 2026 list"`,
with 134 items. One word apart, and not equivalent:

| | seeded card | operator's card |
|---|---|---|
| `nat.1` | 0.11322489 /hour | 0.06037935 /hour |
| `bill_stopped` | `compute` | `none` |
| items | 9 | 134 |

So the three showcase cloud customers were rated from one card and the real
customer beside them in the same console from another. A console whose whole
purpose is comparison was not comparing like with like, and the difference was
nearly double on the biggest of the fixed-fee SKUs.

The rule is now **borrow, never mint**, and the resolution order says what to
borrow (`cmd/seed-history/book.go`): `--cloud-book`, then the card the LANDLORD
is billed on — the principled default, since the whole point is to read the
showcase against the Sovereign's own usage — then the one cloud book whose name
reads as a National Cloud card (two is ambiguous and stops the run rather than
guessing), then a card an earlier run made, and only then a new
`"Showcase cloud rates (seed-history)"`, named so nobody has to guess whose it
is. Every run logs which rule answered and why.

Resolving the right card fixes tomorrow. hw307 also needed yesterday moved, so
a run repairs what an earlier one left: showcase cloud sources and customers
are re-pointed onto the resolved card, the showcase statements rated on the old
card are **dropped and regenerated** — a bill nothing can reproduce is worse
than no bill, and these are synthetic bills for customers that never existed —
and the duplicate is then removed. Three guards stand in front of that delete,
and each one leaves the book in place and says so: a source still assigned, a
customer still referencing it, or an ISSUED statement whose lines came through
a source on it. Only a card this tool is known to have made is ever a
candidate, whatever anything is called; the product's own
`DELETE /pricebooks/{id}` refuses on assigned sources as well, so the last word
belongs to the product rather than to this command. `--purge` is untouched: it
has never removed a price book and still does not.

Because the figures move, the run says so rather than letting a reader assume
the database changed under them. Measured on a scratch database that
reproduced the hw307 state exactly: the landlord's card resolved by rule (b),
three showcase sources re-pointed, eighteen statements dropped and re-rated,
the duplicate removed, and Gulf Retail's June moved 1,414.14 → 1,376.19 OMR.
The landlord backfill's own figures are read back from the explorer scoped to
its source, so the summary reports the product's number at the operator's
rates and never this command's arithmetic at the fallback ones — which is how
the seam above closed from 0.43 % to 0.00 %.

## 8. True metered billing — in-place resizes and the Elastic-IP meter

Two things were being billed on a shape rather than on what happened. Both
are corrected here, and both go through the one piece of window math the
service already had (`internal/window`) rather than a second copy of it.

### 8.1 A pod resized in place was billed at whichever size the emit saw

The platform collector tracked a pod's requested vCPU and memory as two
fields and every informer update overwrote them. There was no transition
boundary, so an hour was billed entirely at whatever value happened to be in
the map when the hour was emitted. With eviction-based autoscaling that is
accidentally correct — the pod is recreated under a new UID, so it is a new
resource with its own life — but Kubernetes in-place vertical scaling keeps
the UID, which is exactly what a Vertical Pod Autoscaler does on a recent
cluster. A pod that doubled at half past the hour billed the whole hour at
one of the two sizes, and which one depended on the emit schedule.

The cloud collector never had this problem: an ECS resize is a
`window.Transition` and `window.HourSlices` splits the hour at it, so a
resize is billed half at the old flavour and half at the new. The fix gives
the tracked pod the same thing. The size is encoded into the transition's
`Flavor` field as a token (`cpu=0.5,mem=1`), which is what lets the platform
collector reuse the cloud collector's math **unchanged** — to that math, a
pod growing from 500m to 1 CPU is an instance changing flavour. `EmitOrg`
then asks for the size in force per slice instead of reading the tracked
fields.

Three properties are pinned by test: a pod whose requests double at 30
minutes past the hour bills 0.25 + 0.5 vCPU-hours, which at 0.030000 per
vCPU-hour is 0.022500 and not the 0.030000 or 0.015000 the old code produced;
a pod recreated by eviction still bills as two lifecycles, one per UID; and a
workload that never resizes emits **byte-identical** records, compared
against the pre-change code path (an empty transition list) over the
serialised batch rather than a spot check. PVCs go through the same
mechanism, since a volume expansion is the same class of change.

A restart of the service loses the in-memory transitions and re-seeds each
tracked resource at its current size, which is the pre-change behaviour for
the hour in progress and no worse than it.

### 8.2 An Elastic IP was billed on a reservation it may never have made

`eip.bandwidth_mbps` — `bandwidth_size` × hours — is correct for a
fixed-bandwidth address, and it is why bandwidth dominates the bill on this
Sovereign. It was applied to every address, because the lister never read the
charge mode. Two shapes were therefore billed wrongly:

- an address the cloud bills **by traffic** reserves no pipe at all, so the
  charge was one the cloud never made;
- several addresses on **one shared pipe** each report the whole pipe's size,
  so the same reservation was billed once per address. Not happening on
  hw307 today — every `bandwidth_name` there is distinct — and nothing would
  have detected it if it started.

The billing shape lives on the bandwidth object, not on the address, so
`ListEIP` now joins `GET vpc /v1/{pid}/bandwidths` to the publicips listing
and stores `bandwidth_id`, `bandwidth_charge_mode` and `bandwidth_share_type`
as attributes. A shared (`WHOLE`) pipe also becomes a resource of its own,
kind `bandwidth`, keyed by the bandwidth id — registered in the lister
registry through the new `also` field so the deletion sweep and the "nothing
listed" check still derive from one list, which is what stops a released pipe
billing forever.

Billing is then either/or, driven off the captured mode:

| shape | hourly address fee | reservation | traffic |
|---|---|---|---|
| bandwidth-billed, dedicated pipe | yes | `eip.bandwidth_mbps` × size | — |
| traffic-billed | yes | — | `eip.traffic_gb` |
| on a shared pipe | yes | on the pipe's own resource, **once** | on the pipe |
| charge mode not reported | yes | `eip.bandwidth_mbps` × size | — |

The last row is deliberate. An older gateway that does not publish the
bandwidths API reports no charge mode, and every address there keeps billing
its reservation exactly as before — under-billing an address because its
shape is unknown would be as wrong as over-billing one. A bandwidths call
that fails for any *other* reason (a rejected credential, a 500) fails the
whole kind instead, because reading that as "this project has no bandwidths"
would mark every shared pipe deleted and silently stop billing it.

**The meter.** `eip.traffic_gb`, unit `gb`, one record per hour, written by
the same `SampleCES` path that already writes `ecs.cpu_util`. It reads CES
`SYS.VPC` / **`up_stream`** — Huawei's *Outbound Traffic* — dimensioned by
`bandwidth_id`, `period=3600`, `filter=sum`. Outbound is the direction the
cloud charges for (inbound is free), so it is the only one read. The
dimension is the bandwidth rather than the address because that is the object
the cloud meters: a dedicated pipe is exactly one address, and a shared pipe
is metered once for all of them — the same "count the pipe once" rule the
reservation follows.

`up_stream` is **not** a cumulative counter. Each raw point is the number of
bytes that left during its own one-minute interval, so the hour is the SUM of
the points inside it and no delta between readings is taken; `filter=sum`
asks for exactly that and the answer is divided by 10⁹ — decimal gigabytes,
because network traffic is sold per 10⁹ bytes and using 2³⁰ would
under-report every hour by about 7 %. A gateway that answers with only an
`average` is reporting the mean of those per-minute totals, and the hour is
that mean × the 60 raw intervals in the period. Both conversions are stated
in the code because reading a mean as a total under-reports by a factor of 60
on the one meter charged per gigabyte.

**The measurement is not always a meter.** The same outbound traffic on a
*reservation*-billed address is something the cloud charges nothing for, so
it is written under a separate SKU, `eip.traffic_gb.observed`, which is a
metric and never rated — the `ecs.cpu_util` precedent. That separation is
what keeps "either the reservation or the traffic, never both" true even
after a rate is added for the meter: a rate on `eip.traffic_gb` can only ever
reach addresses the cloud really bills by traffic. The list of such metrics
now lives once, in `internal/store/metric_skus.go`, rendered both as Go data
and as the SQL tuple every aggregate filters on; it used to be four
hand-written copies of one literal across the cost CTE, the rating aggregate,
the overview aggregate and the boundary-recompute delete, and adding a second
metric to three of those four would have left it billable in the fourth.

**Rates.** `eip.traffic_gb` ships **unpriced**. No National Cloud traffic
price is invented here, and the product already reports unpriced usage
honestly — the SKU will appear in the unpriced-SKU recommendation until the
operator enters the rate their contract actually carries. Until then a
traffic-billed address rates to its hourly address fee alone. That is a
smaller number than the wrong one it used to produce, and it is visible
rather than silent.

### 8.3 The oversized-reservation recommendation

The rule engine could only flag an address bound to nothing. On a Sovereign
where reserved bandwidth is about forty times compute, the larger money is in
pipes that *are* in use and are far wider than anything that crosses them.
`oversized-bandwidth` reports a reservation whose reserved size exceeds the
busiest hour observed over the window by at least a factor of four, and names
the size to drop to.

It sizes against the **peak** hour, not the mean: a pipe has to carry the
busy hour, and a suggestion sitting on the average is an outage waiting for
the next one. The peak hour's gigabytes convert to an average throughput at
1 GB/h = 2.222 Mbps, that is doubled for headroom, and the result is rounded
**up** to a size an operator can actually buy (1, 2, 5, 10, 20, 50, 100, 200,
300, 500, 1000, 2000 Mbps). Two days of hourly samples are required before
any of it is trusted, the same bar the CPU rule uses. A traffic-billed
address is skipped — it already pays only for what it moved — and for a
shared pipe the row is the pipe, since that is where the reservation and the
fix both are. The saving is `rate(eip.bandwidth_mbps) × (reserved −
suggested) × 730 h`, exact rational money rounded once, like every other
saving; with no rate on the card the row still names both sizes and carries
`unpriced: true` rather than inventing a price to make the number look big.

Measured against the shape hw307 actually has — a 300 Mbps pipe whose busiest
hour moved 1.2 GB (2.67 Mbps) — the rule suggests 10 Mbps and, at the
National Cloud list rate of 0.005 per Mbps-hour, a saving of 1,058.500 OMR a
month for that one address.

---

## 8. Post-paid invoicing and the commercial model (founder direction 2026-09-10)

> *"in many cases omantel corporate customers are charged through invoicing and
> they are being paid by the customer post paid approach through raising POs
> etc. so where do these types of customers fall into. And when it comes to the
> SME cloud customers at the end we need to get integrated with the omantel
> payment gateway instead of stripe, where do those customers fall under?"*

They fell nowhere, and the reason is worth stating plainly.

### 8.1 Why the three billing modes were retired

`billing_mode` was one column with three values — `showback`, `chargeback`,
`real` — and it was answering three different questions at once:

- Is anything collected at all? (`showback` said no.)
- When is it paid? (nothing said.)
- How does the money move? (`chargeback` implied internally, `real` implied
  Stripe, and neither said so.)

Three labels over three orthogonal questions cannot cover the cases. A
corporate customer invoiced on thirty-day terms against a purchase order is
*real* money, but it is neither Stripe nor an internal recharge — under the old
model it had to be filed as `real` and then collected by hand outside the
product. An SME that must pay through Omantel's gateway was `real` too, but
`real` meant Stripe by construction, because the one place money moved was a
Stripe-backed hook wired to that value. The labels could not be extended
either: a fourth mode would have been a fourth label over the same three
questions.

So the three questions are now three fields, and the answer to "where do those
customers fall" is a coordinate rather than a label.

### 8.2 The four fields

| Field | Values | Meaning |
|---|---|---|
| `charging` | `billed` · `informational` | Is anything collected? `informational` is what showback meant: statements exist for visibility and nothing is ever collected. |
| `payment_model` | `prepaid` · `postpaid` | `prepaid` settles an invoice from the customer's balance at issue, and service depends on that balance. `postpaid` leaves the invoice due on terms, net of any credit the customer chooses to apply. |
| `payment_method` | `gateway` · `transfer` · `internal` | How the money moves. `gateway` = a pluggable payment gateway collects. `transfer` = bank transfer against the invoice and its purchase order, recorded by the operator. `internal` = a cost-centre recharge; no external money. |
| `gateway_name` | e.g. `stripe` | Which gateway collects. Only when `payment_method = gateway`. |

Plus the terms an invoice needs: `po_reference` (the customer's standing
purchase order) and `payment_terms_days` (net terms, default 30; `0` is due on
receipt).

**Account credit is universal, not a property of `prepaid`.** A postpaid
customer may top up as well, and later choose to pay some invoices out of that
balance. `payment_model` says only what happens *at issue* — whether the
invoice is settled from the balance and service depends on it, or left due on
terms. The top-up flow and the allocation of credit across invoices are a
separate lane; §8.6 describes the shape this one leaves for it.

The last three fields are meaningful **only when `charging = billed`**. That is
not a convention: the store validates the whole combination and the database
carries a `CHECK` that refuses an informational customer with a payment model,
a billed one without a method, a gateway customer with no gateway name, and a
non-gateway customer that carries one. Every refusal names the field.

The founder's two customers now have coordinates:

| Customer | charging | payment_model | payment_method | gateway_name |
|---|---|---|---|---|
| Omantel corporate, invoiced against a PO on terms | `billed` | `postpaid` | `transfer` | — |
| Omantel SME on Omantel's gateway | `billed` | `prepaid` | `gateway` | `omantel` |
| The same SME today, on Stripe | `billed` | `prepaid` | `gateway` | `stripe` |
| An internal department recharged | `billed` | `postpaid` | `internal` | — |
| A customer shown its cost and never billed | `informational` | — | — | — |

### 8.3 The migration, and `billing_mode` as a derived column

The migration maps the retired trio exactly:

| `billing_mode` | `charging` | `payment_model` | `payment_method` | `gateway_name` |
|---|---|---|---|---|
| `showback` | `informational` | NULL | NULL | `''` |
| `chargeback` | `billed` | `postpaid` | `internal` | `''` |
| `real` | `billed` | `prepaid` | `gateway` | `stripe` |

`billing_mode` is **kept as a DEPRECATED column**, derived from the four fields
on every write — `informational` → `showback`, billed + `internal` →
`chargeback`, anything else → `real` — so a reader written against it, and the
wire key it reads, keep working unchanged. It is never written directly by the
API: `POST /customers` and `PATCH /customers/{id}` decode `billing_mode` and
ignore it with a log line, exactly as they already do for the deprecated
`price_book_id`. The UI neither shows it nor sends it.

The same mapping is available in Go as `store.CommercialFromBillingMode`, and
`store.CustomerInput` / `CustomerPatch` route a legacy `BillingMode` through
it. That is how the **CSV importer** (whose documented columns include
`billing_mode`) and the **Organization sync** keep working with no change of
their own: OrgSync still reads `spec.billingMode` from the Organization CR and
still compares against the derived column, so the CR stays authoritative over
the coarse mode while a finer operator choice inside it — Stripe gateway versus
bank transfer — is left alone.

The derivation is deliberately lossy in one direction: a billed customer paying
by **transfer** also derives `real`. That is the case the three labels could not
express, which is the whole point; nothing downstream may use `billing_mode` to
decide whether to take money (§8.7).

### 8.4 A statement becomes an invoice

An issued statement now carries what an invoice must carry:

- **`invoice_number`** — assigned at issue, gapless per calendar year, unique
  across the table, formatted `<prefix>-<year>-<00001>`. The prefix is the
  billing setting `invoice_prefix` (default `INV`); changing it changes the
  *next* number only, because the ones already assigned are on documents the
  customer holds.
- **`po_reference`** — copied from the customer at issue, editable on the draft
  before then (`PATCH /statements/{id}`), frozen afterwards.
- **`payment_terms_days`** — the customer's terms, overridable per statement
  before issue.
- **`due_at`** — the issue date plus the terms, computed at issue.

**Gaplessness is a transaction property, not a counter.** The number is taken
inside the *same* transaction that flips the status, from a one-row-per-year
`invoice_sequences` table via `INSERT … ON CONFLICT DO UPDATE … RETURNING`.
That takes the year row's lock, so a concurrent issue blocks until this
transaction commits — which makes the sequence unique *and* leaves no hole when
a transaction rolls back. Measured: twelve concurrent issues produce 1…12 with
no duplicate and no gap.

### 8.5 The lifecycle

Legal transitions, enforced in the store rather than only in the UI:

| From | May become |
|---|---|
| `draft` | `issued`, `cancelled` |
| `issued` | `sent`, `paid`, `cancelled` |
| `sent` | `paid`, `overdue` |
| `overdue` | `paid` |
| `paid` | — final |
| `cancelled` | — final |

Anything else is refused with `ErrConflict` (HTTP 409) and a message that says
what the statement is now and what it could become instead. A **sent** invoice
is deliberately not cancellable: the customer holds it, and the correction for
that is a credit note, not a status flip.

**Overdue is DERIVED, never stored.** A statement is overdue when its stored
status is `sent`, its `due_at` has passed, and money is still outstanding. It is
computed on every read as `effective_status`, so it is true of the clock rather
than of the last sweep — there is no sweeper, no cron, and no window in which
the ledger is wrong. The stored `status` keeps its own name and meaning, and a
reader written before invoicing falls back to it.

### 8.6 Payments, the balance, and the seam for account credit

A payment is a **row of its own**. It belongs to the CUSTOMER and carries its
own amount, date, method, reference and status; it is *linked* to the invoice
it was recorded against rather than being a column on that invoice:

    payments(id, customer_id, statement_id NULL, amount, paid_at,
             method, reference, status, gateway, recorded_by, recorded_at)

`POST /statements/{id}/payments` creates one such row and links it to that
invoice, which is why `statement_id` is nullable: unallocated credit is a
payment with no invoice yet, and allocating one payment across several invoices
is an allocation table over these same rows. **This lane always sets the link
and builds neither the top-up flow nor allocation** — it leaves the shape so
that a later lane can add both without changing the wire.

- `paid_total` is the sum of the **received** payments linked to the statement
  and `balance` is `total − paid_total`, both computed on read with exact
  rational arithmetic — never float, never stored, so they cannot drift from
  the ledger they are read out of. A `pending` or `failed` payment is recorded
  and settles nothing.
- A **part payment** leaves the status unchanged and carries the balance; the
  payment that brings the balance to zero flips the statement to `paid` and
  stamps `paid_at` with the day that money arrived.
- **Overpayment is refused** (409, naming the outstanding amount). A customer
  who sent too much needs a credit note, not a bigger invoice.
- Both of those are judged **at the currency's minor unit** — three decimals
  for OMR and the other dinars / the rial, two for everything else — because
  money is added at six decimals but moves at the unit. An invoice of
  14.856782 part-paid by 10.000 leaves 4.856782, which no transfer carries:
  the 4.857 the dialog prefills is the settlement (paid, balance 0 — never
  negative), while half a unit or more over (4.858) is the overpayment that
  is refused. The arithmetic underneath stays exact; only the two decisions
  round.
- A **reference is unique per customer**, so a gateway that delivers the same
  confirmation twice books one payment.

### 8.7 The payment-gateway seam

`internal/settle` is the one place that knows how money is collected.

    type Gateway interface {
        RequestSettlement(ctx, Request) (Result, error)
        ConfirmSettlement(ctx, Confirmation) (Payment, error)
    }

**What an implementer must supply — the whole contract:**

1. `RequestSettlement(ctx, Request) (Result, error)`. Called once, on the
   draft → issued edge, for a customer whose `gateway_name` this
   implementation is registered under. `Request` carries the statement and the
   customer; the amount to collect is `Request.Statement.Total` in
   `Request.Statement.Currency`. Answer a `Result` whose `Outcome` is
   `settled` (money moved during the call), `pending` (the gateway will confirm
   later — set `PayURL` when the payer completes it on a hosted page), or
   `not-applicable` (nothing this gateway collects). It **must be idempotent on
   `Request.Statement.ID`**: issuing is idempotent, so a re-issue repeats the
   call and must not take money twice.
2. `ConfirmSettlement(ctx, Confirmation) (Payment, error)`. Called when the
   gateway — or the operator, for a transfer — says money arrived. Validate and
   normalise it into the `Payment` to record: exact amount, the day it arrived,
   the method, the reference that proves it, and its status.
   `settle.Normalise` does the standard checks. It records nothing itself: the
   caller books the payment through the store, which owns the lifecycle,
   refuses overpayment and carries a part-paid balance.
3. One line of wiring in `cmd/chargeback`:
   `settlement.Register("omantel", omantel.New(cfg))` — and the customers that
   gateway serves get `charging=billed`, `payment_method=gateway`,
   `gateway_name=omantel`. Nothing else in the product changes.

A gateway never touches the database, never decides whether a customer is
billable, and never writes a statement's status. Money in, normalised facts
out.

**Routing.** The registry resolves per customer: `charging != billed` → nothing
collects (not an error — an informational customer settles nowhere by design);
`payment_method` of `transfer` or `internal` → the built-in `settle.Manual`
gateway, which collects nothing and reports what to expect next; `gateway` →
the implementation registered under `gateway_name`, or an audited error when
this deployment has none, never a silent success.

**Stripe today.** The existing ADR-0014 D6 billing hook
(`internal/adapter/openova.BillingHook`) is registered under the name `stripe`
and is unchanged in behaviour: the same metering post to the platform billing
service, the same idempotency on the statement id, the same `duplicate=true`
handling. What changed is only *who calls it*. It now fires on exactly
**`kind = organization` AND `charging = billed` AND `payment_method = gateway`
AND `gateway_name = stripe`** — the four-field replacement for the old
`billing_mode = real`, and strictly narrower than it was, because a billed
customer paying by **transfer** also derives `real` and must never be debited.

The `kind = organization` guard is **load-bearing and stays**: the metering
payload's `customer_id` is the Organization slug, which is the only identifier
the platform billing service knows. An external customer has no billing account
there, so posting for one would be a debit against nothing.

**What is deliberately not modelled.** Omantel's gateway API, endpoints and
credentials are not specified in this repository, and inventing their shape
would be a guess dressed as an integration. What is specified is the seam it
plugs into and the two methods it must answer.

### 8.8 API

Operator-only, every transition audited:

| Route | Does |
|---|---|
| `PATCH /statements/{id}` | `{po_reference, payment_terms_days}` on a DRAFT; frozen once issued (409). |
| `POST /statements/{id}/send` | `issued → sent`. `{"notify": true}` also emails the invoice; the default is **false**, because an operator marking what they already sent should not put a second copy in the customer's inbox. |
| `POST /statements/{id}/payments` | `{amount, paid_at, reference}`. Goes through the customer's gateway `ConfirmSettlement` first, then the store creates the payment row and links it to this invoice. Part payment carries the balance; overpayment is 409. |
| `POST /statements/{id}/cancel` | `{reason}`; `draft` / `issued` → `cancelled`. |
| `GET /statements/{id}/payments` | The payment history, inside the session's scope — a customer may read what it has paid. |

The statement document carries `invoice_number`, `po_reference`,
`payment_terms_days`, `due_at`, `sent_at`, `paid_at`, `cancelled_at`,
`cancel_reason`, `paid_total`, `balance`, `effective_status` and `payments`.
Every one is additive and absent from a statement that never had it, so a
reader written against the pre-invoicing document keeps working. `status` keeps
its name and its meaning.

Customer create and patch accept `charging`, `payment_model`, `payment_method`,
`gateway_name`, `po_reference` and `payment_terms_days`; the customer document
carries them alongside the derived `billing_mode`.

`PUT /billing-settings` gains `invoice_prefix` — absent leaves the stored prefix
alone, so a client that only knows about the discount rule cannot reset it.

### 8.9 UI

- **Customer settings** ask the three questions as three labelled controls with
  one line under each saying what it means, and reveal the terms
  (purchase-order reference, payment terms) for a customer paid by transfer or
  internal recharge, or the gateway picker for one paid through a gateway.
  Switching charging off hides and clears what then has no meaning.
- **The customers directory** shows the position compactly — "prepaid · Stripe",
  "postpaid · transfer", "internal recharge", "informational" — with the terms
  underneath where they apply. The mode word is gone.
- **The statements list** filters over the whole lifecycle including the derived
  `overdue`, and shows the invoice number, the due date with "due in 12 days" /
  "9 days overdue", and the balance. Two KPIs answer the two questions an
  operator has: how much is overdue, and how much is outstanding.
- **The statement view** shows the invoice block (number, purchase order, terms,
  due date, paid of total), the payment history — a pending payment is listed
  and marked as settling nothing — and the actions the lifecycle allows from
  where it is: Mark sent, Record payment, Cancel invoice.

### 8.10 WHO invoices — the internal and external systems of record

Omantel already runs invoicing, payment and collections. So does any operator
of that size. This product must not become a second system of record beside
theirs: two systems numbering invoices for the same customer, two ledgers of
what was paid, and a reconciliation problem nobody asked for.

What this product is unambiguously good at is **mediation and rating**:
collecting usage, pricing it, and producing a rated bill. Invoicing, payment,
collections and the customer account belong to whichever system is the system
of record for the Sovereign.

That is one Sovereign-level setting, `billing_settings.commercial_provider`:

| | `internal` (default) | `external` |
|---|---|---|
| Numbers the invoice | this product, gapless per year (§8.4) | the operator's billing system; **we never number one** |
| Sends it to the customer | `POST /statements/{id}/send` | theirs |
| Records payments | our ledger (§8.6) | theirs, reported to us |
| Cancels it | `POST /statements/{id}/cancel` | theirs |
| We hold | `invoice_number` | `external_invoice_ref` |

`internal` is the default, so an upgraded Sovereign behaves exactly as it did
and everything in §8.1–§8.9 applies unchanged.

Both sit behind one interface, `commercial.InvoiceProvider` — Issue, Send,
RecordPayment, Cancel — so the API handlers do not branch on the setting and
neither does the UI.

**In external mode**, `POST /statements/{id}/issue` flips the statement to
issued and, in the SAME transaction, writes the rated bill to an **outbox**.
It assigns no invoice number and calls nothing. `send`, `payments` and
`cancel` answer **409, "owned by the external billing system"**, and the
customer's commercial fields and terms are read-only in the API and the UI
with a one-line note saying so. The one commercial field that stays writable
is `external_account_id`: it is how a rated bill is attributed over there, and
only we know which of our customers is which.

#### The outbox, and why the export is not synchronous

Rating and issuing must never wait on, or fail because of, a system in someone
else's estate. So issuing writes two rows in one transaction — the statement,
and a `commercial_outbox` entry carrying the document, `attempts`,
`next_attempt_at`, `delivered_at` and `last_error` — and returns. A delivery
loop drains it afterwards:

- **At-least-once**, keyed on `idempotency_key` (the statement id, unique per
  document type). The same document may reach the far end more than once, and
  the Exporter's contract is to make that one bill — by writing to a name
  derived from the key, or by sending the key as the receiver's idempotency
  header.
- **Exponential backoff**, one minute doubling to an hour, so a billing system
  down for an afternoon costs a delay and nothing else.
- A non-empty `externalRef` from the Exporter is stored on the statement as
  `external_invoice_ref`; the inbound webhook may also name it later, for a
  billing system that answers asynchronously.
- `GET /commercial/outbox` lists what is queued and why anything is stuck
  (`last_error`, `attempts`); `POST /commercial/outbox/{id}/retry` makes one
  row due now and pushes it immediately. A delivered row is refused rather
  than sent twice.

An export that cannot be delivered right now is therefore a row an operator
can see — never a bill that was silently not raised.

#### What an Exporter implementer must supply

    type Exporter interface {
        Deliver(ctx context.Context, doc InvoiceDocument) (externalRef string, err error)
    }

One method. Take the document, get it to the billing system, answer with the
reference that system will know it by (or `""` when it answers later), and
return an error if you could not — the row is retried and nothing is lost. The
transport is entirely the implementer's: a file the operator's own job
collects, an HTTP POST to a TMF678 endpoint, a message on a queue.

**`csvfile` is the one that ships.** It writes one CSV per bill into
`COMMERCIAL_EXPORT_DIR`, named by the reference derived from the idempotency
key — `2026-05-omantel-corp-1a2b3c4d.csv` — so a redelivery overwrites its own
file rather than duplicating the bill. Getting the file to the billing system
(SFTP, a mounted share, a pickup job) is the operator's concern and
deliberately not this product's.

#### The document, and the TM Forum shapes

The exported document is aimed at the TM Forum Open APIs, and the field names
follow **TMF678 (Customer Bill)** where a field exists there:

| TMF | Used for |
|---|---|
| **TMF678** Customer Bill | the bill itself: `id`, `billNo` (empty — theirs to assign), `billDate`, `billingPeriod`, `paymentDueDate`, `state`, `taxExcludedAmount`, `taxIncludedAmount`, `taxAmount`, `amountDue`, `remainingAmount` |
| **TMF635** Usage Management | the rated detail inside it: `ratedProductUsage[]` with `productRef`, `usageQuantity`, `unitOfMeasure`, `ratingUnitPrice`, `taxExcludedRatingAmount` |
| **TMF666** Account | `billingAccount.id` — the customer's `external_account_id` |
| **TMF676** Payment | what comes back on the import: amount, date, reference |

Anything with no TMF equivalent is namespaced `@openova…` — the idempotency
key, the purchase-order reference, the payment terms, the resource count, the
source reference — so a strict consumer can drop those without losing a
required field. Every money value is an exact decimal, never a float and never
a formatted number.

#### The import

    POST /commercial/import/invoice-status
    X-Signature: sha256=<hex HMAC-SHA256 of the raw body, COMMERCIAL_IMPORT_SECRET>

    { "external_ref": "2026-05-omantel-corp-1a2b3c4d",
      "state": "paid", "paid_amount": 1000.100000,
      "paid_at": "2026-06-19", "reference": "BANK-88213" }

In external mode this is the ONLY thing that moves a statement after issue.
The signature is verified over the raw bytes BEFORE the body is decoded, in
constant time; no secret configured means 503, never an unauthenticated write
into a billing ledger. In internal mode the import is refused with 409 — we
are the system of record there, and a second writer on the same ledger is
exactly what this design avoids.

`state` takes the billing system's own vocabulary (`sent`, `validated`,
`settled`, `partiallyPaid`, `void`, …) and maps onto `sent`, `paid` or
`cancelled`. `overdue` maps to `sent` deliberately: overdue is derived here
from the due date and the outstanding balance (§8.5), and storing it would put
two sources of truth on one fact. `paid_amount` is CUMULATIVE, and the
difference against what we already hold is booked as a payment — so the
payment ledger stays the single place a balance comes from, and a repeated
import books nothing twice.

## 9. Account, credit notes, collections and tax — the console

The account surfaces follow the §8.9 pattern: every figure the server sends is
shown with the word that says what it means, and every write is an explicit
action with its consequence spelled out.

- **The customers directory** gains a `Balance` column read from the customer
  document's accounting-signed `balance`: owed in red with "owes" under it,
  credit in green with "in credit", "settled" at zero, and a dash — never 0 —
  when the document did not carry one.
- **Customer → Account** (first tab after Overview) shows Balance, Credit
  available, Owed and Overdue from `GET /customers/{id}/account`, then the
  ledger newest first (date, type, reference linking to the invoice, debit,
  credit, running balance — `aria-label="Account ledger"`), with where each
  payment went under its line. `Top up` records a transfer or internal recharge
  as credit on account (`POST /customers/{id}/payments`, no allocations); a
  gateway customer also gets `Checkout with <gateway>` (`POST
  …/payment-intents`, purpose checkout) and a Checkouts table of its intents;
  `Apply credit` is a confirm that applies the available credit to the open
  invoices oldest-first — explicit, never implicit. Credit notes and platform
  suspensions (with the platform's refusal when there was one) are listed
  below; each absence is one sentence.
- **Customer → Settings** adds the account-credit switches (auto-apply credit;
  suspend at zero for a prepaid wallet) and the tax block (exempt with a
  required reason, a rate override typed as a percentage and sent as a
  fraction, the registration number) on the same only-what-changed PATCH.
- **The statement view** of an issued invoice shows the tax line from
  `tax_snapshot` (the rate and both registrations, or the exemption), a
  `Credited` line, the credit notes it carries, the allocations applied from
  the account, and a `Credit note` action whose dialog refuses more than the
  total less the notes already issued — the server's rule, seen before the
  round trip.
- **Bill → Collections** is the aging report per customer (`aria-label="Aging"`:
  the five buckets, total owed, overdue, oldest due, credit available, a
  suspended badge), a strip of Total owed / Overdue / Customers overdue /
  Suspended, `Run collections now` behind a confirm that reports the pass, and
  per-row `Suspend` / `Resume` with a reason. A row expands to the customer's
  open invoices.

  **The enforcement path (§9.6, EPIC #6867).** A suspension — a collections
  escalation, a prepaid balance at zero, an operator's `Suspend`, or the
  external billing system's command (§9.1) — is recorded here first and then
  executed at the platform, in that order, by `collections.Enforcer`
  (`internal/collections/enforce.go`). The platform half runs on events
  (`internal/platform`, BSS-112): chargeback records the decision in
  `entitlement_decisions` with a per-Organization sequence and publishes
  `entitlement.decision.v1` on the bus. catalyst-api consumes it, commits
  `spec.suspended` (or the overage stop) onto the Organization in the fleet
  repository with the trailer `Decision-Id`, and stamps the Organization with
  the annotation `catalyst.openova.io/decision-id`; the org-controller honours
  the flag by parking the per-Org Flux Kustomizations and surfacing a
  `Suspended` condition, so nothing new reconciles for that Organization until
  the flag is cleared. chargeback calls no API of the Sovereign: the four
  internal HTTP routes it used to POST are deleted. The org sync reads the
  annotation back and marks applied (`applied_at`) only the decision whose
  id the Organization carries. An earlier decision of the same Organization
  that a later one of another id overtook (an owner's suspend or resume, or a
  plan change) is never applied: it is marked superseded (`superseded_at`,
  and `superseded_by` = the carried id) and owes no notice. A decision
  neither applied nor superseded 15 minutes after it was recorded is told to
  the operator once (`notified_at`, kept from the members' answer), and
  `GET /api/v1/customers/{id}/suspensions` lists the decisions, newest first,
  with `applied_at`, `superseded_at` and `superseded_by`.
  `ENFORCEMENT_TRANSPORT` accepts `events` (the default)
  or `none`; with `none` the Enforcer is a `Nop`: the customer still flips
  here and the audit entry says the platform was not called. The platform's
  refusal, when there is one, is kept verbatim on the suspension record and
  shown on the customer's Account tab.
- **Configure → Billing** edits the invoice and credit-note prefixes, the
  Sovereign's tax rate (as a percentage), registration number, legal name and
  address, and the collections schedule — reminder days as a comma list read
  back in words, escalation days and action — through one `PUT
  /billing-settings` that carries the saved discount rule plus only what
  changed.

## 10. Access model — who signs in, and what a role lets them do (founder requirement 2026-09-10)

The founder's question was exact: *how will customers log in, and how is
their role-based access defined — scopes and roles*. Before this section the
answer was three hard-coded roles (`operator`, `customer-admin`,
`customer-viewer`), a `customer_users` table binding an email to one customer,
and `requireOperator` in front of every write. That could not say "this
person runs billing but may not change settings", "this auditor reads
everything and changes nothing", or "this customer's finance contact may top
up the account but not manage its users". It now can, with two scope kinds,
ten permissions and six roles — and nothing else: there is no per-user
permission and no custom role.

### 10.1 Scopes

| Scope key | Meaning |
|---|---|
| `sovereign` | The whole Sovereign: every customer, every setting. |
| `partner:<id>` | The customers assigned to one partner, plus its own party (§13.5). |
| `customer:<id>` | One customer. |

A permission held at the Sovereign scope holds on every customer; a
permission held on a customer holds there and nowhere else — never at the
Sovereign, never on another customer; a permission held on a partner holds on
the customers that partner expands to. Every handler asks the one question
`access.Has(bindings, permission, customerID)` (`internal/access`), with
`customerID == ""` meaning the Sovereign scope. The routes that read ACROSS
customers ask `requireCrossCustomer` instead, which is that same question at
the Sovereign plus `access.HasAnyPartner` — see §13.5.

### 10.2 Permissions

| Permission | Grants |
|---|---|
| `metering.read` | Every read surface: usage, cost, resources, statements, the account, budgets, reports, sources, price books, settings documents. At the Sovereign scope it spans all customers. |
| `rating.manage` | Price books and their items, discounts and campaigns, currency rates. |
| `customers.manage` | Create, edit, invite, import and delete customers; their sources (region, project, price book, disable), budgets and report schedules — for ANY customer. Implies `customer.self.manage` on every customer. |
| `billing.issue` | Run, issue, edit (PO / terms of a draft), send, cancel and delete statements; issue credit notes; retry the commercial outbox. |
| `billing.collect` | Record, allocate and refund payments on the customer's behalf, apply credit, run collections, suspend and resume at the platform. |
| `account.topup` | Ask the gateway to collect a top-up for the customer's OWN account (a checkout). Nothing is booked until the gateway confirms — this is the one money write a customer may make. |
| `settings.manage` | Billing settings, allocation settings, and access itself: role bindings and directory group mappings. |
| `audit.read` | Audit trails. A Sovereign permission: a customer does not read its own trail. |
| `customer.self.manage` | The customer-scoped subset of `customers.manage` an owner holds on its own customer: its users, its sources' credentials and scope token, its PO reference and tax registration number. |
| `capacity.manage` | Capacity (§11): regions, zones, pool totals, SKU footprints and caps. A Sovereign permission; capacity reads ride on `metering.read` at the Sovereign, so a customer never sees capacity at all. |

### 10.3 Roles — fixed bundles

| Role | Scope kind | Permissions |
|---|---|---|
| `sovereign-admin` | sovereign | all ten |
| `billing-operator` | sovereign | `metering.read`, `rating.manage`, `customers.manage`, `billing.issue`, `billing.collect`, `audit.read`, `capacity.manage` |
| `finance-viewer` | sovereign | `metering.read`, `audit.read` — read and export only |
| `customer-owner` | customer | `metering.read`, `account.topup`, `customer.self.manage` |
| `customer-billing` | customer | `metering.read`, `account.topup` |
| `customer-viewer` | customer | `metering.read` |

The discriminating decisions: a `billing-operator` runs everything about
billing but cannot change a setting or grant a role; a `finance-viewer` opens
every page and every CSV and changes nothing; a `customer-owner` manages its
own users, PO reference and tax registration and may top up, but cannot
record a payment, apply credit, issue, or suspend — those stay
`billing.collect` / `billing.issue`, never customer-side; a `customer-billing`
tops up but manages nobody; a `customer-viewer` reads.

`access.Matrix` (`internal/access/access.go`) is the whole policy;
`TestMatrixEveryRoleEveryPermission` pins every cell, at both scope kinds.

### 10.4 Where a binding comes from

A **binding** is (subject, role, scope). A session holds the UNION of:

1. **Configuration** — every address in `OPERATOR_EMAILS` holds an implicit
   `sovereign-admin` binding (source `config`). Not a row, not revocable
   through the API; it is the bootstrap identity of a Sovereign.
2. **Explicit bindings** — `role_bindings(id, subject_email, role, scope_kind,
   customer_id, granted_by, granted_at)`, unique per (email, role, scope,
   customer). Granted through `POST /api/v1/access/bindings`, through the
   customer's Users tab (`POST /customers/{id}/users`), by the customer's
   `admin_email` (the `customers_owner_binding` trigger keeps every
   `admin_email` a `customer-owner` of its customer), and by the Organization
   sync (§10.6). `customer_users` — the pre-binding table — is now a VIEW over
   the customer-scoped bindings with its old columns (`role` reads `admin`
   for an owner and `viewer` for everything else), so an older reader is
   unchanged.
3. **Directory groups** — `group_role_mappings(group_name, role, scope_kind,
   customer_id)`. When the SSO gate forwards the identity
   (`TRUSTED_FORWARD_AUTH_HEADER`, `X-Forwarded-Email`) it also forwards the
   user's groups (`TRUSTED_FORWARD_GROUPS_HEADER`, default
   `X-Forwarded-Groups`, comma-separated); each named group adds the roles
   mapped to it, with source `group:<name>`. The groups header is trusted
   under exactly the same conditions as the identity header and is inert
   without it — a deployment that has not opted into the gate cannot be
   handed a role by naming a group.

Bindings are resolved on EVERY request — for a cookie session and for a
gate identity alike — never read back from what was stored at sign-in. A
revoked binding takes effect at the principal's next request; a granted one
needs no re-login; a principal left with no binding is unauthenticated (401),
so the API never invents access. The PIN flow mails a code only to an address
that resolves to at least one binding (groups cannot be known there).

### 10.5 What the session carries — `GET /api/v1/me`

```json
{
  "email": "owner@acme.example",
  "role": "customer-admin",
  "customer_id": "…",
  "roles": [{ "role": "customer-owner", "scope_kind": "customer", "customer_id": "…", "customer_name": "Acme", "source": "binding" }],
  "permissions": { "customer:…": ["account.topup", "customer.self.manage", "metering.read"] },
  "scopes": ["customer:…"],
  "customer": { "id": "…", "slug": "acme", "name": "Acme", "status": "active", "billing_mode": "chargeback", "payment_method": "gateway", "gateway_name": "stripe" },
  "expires_at": "…", "profile": "sovereign", "version": "…"
}
```

`role` and `customer_id` are the legacy pair and describe the highest-power
binding in the old vocabulary (`sovereign-admin` → `operator`,
`customer-owner` → `customer-admin`, `customer-viewer` unchanged; the three
new roles are reported as themselves because no old name means the same
thing), so `seed-history` and any reader written against the old document
keep working. `roles`, `permissions` and `scopes` are additive. The console
hides and shows by `permissions` alone. `GET /api/v1/auth/me` is the same
document.

### 10.6 The Organization sync

When an Organization CR is created or updated, `OrgSync.SyncOrganization`
upserts a `customer-owner` binding for the Organization's owner (the first
`spec.owners[]` entry with `role: owner`, else the first entry — the same
field it reads for `admin_email`) on the Organization's customer, granted by
`org-sync`. The sync only ever ADDS: a previous owner, and anyone the
operator granted, keeps access until it is revoked through the Users tab or
the access API. An Organization with no owner grants nothing; the
Sovereign's own Organization is not a customer and grants nothing.

### 10.7 The API

| Route | Permission |
|---|---|
| `GET /api/v1/access/roles` | any signed-in principal (the policy as a document, for labels) |
| `GET /api/v1/access/bindings[?email&customer_id]` | `settings.manage` — explicit rows plus the implicit `OPERATOR_EMAILS` ones, marked |
| `POST /api/v1/access/bindings {subject_email, role, customer_id?}` | `settings.manage` — 201, or 200 when already granted; audited `access.binding` op=grant |
| `DELETE /api/v1/access/bindings/{id}` | `settings.manage` — audited op=revoke; 409 on the last `sovereign-admin` when `OPERATOR_EMAILS` is empty |
| `GET /api/v1/access/group-mappings` | `settings.manage` |
| `PUT /api/v1/access/group-mappings {mappings:[{group_name, role, customer_id?}]}` | `settings.manage` — replaces the set, all or nothing; audited `access.mapping` |
| `GET /api/v1/customers/{id}/users` | `metering.read` on the customer |
| `POST /api/v1/customers/{id}/users {email, role}` | `customer.self.manage` on the customer (the owner) or `customers.manage` (the operator); `role` is a customer role or the legacy `admin` / `viewer`; the email ends up with exactly one customer role there |
| `DELETE /api/v1/customers/{id}/users/{email}` | as above; removes every customer-scoped binding of that email on the customer |

The role fixes the scope kind: a customer role without `customer_id`, or a
Sovereign role with one, is 400.

### 10.8 Handler → permission

Reads follow the session scope as before (`store.Scope`): a Sovereign
binding reads every row, a customer binding its customer's. A customer-scoped
route asked for a customer the caller holds no binding on answers 404, so
ids are not confirmed; a caller on the scope without the permission answers
403 naming the permission. `requirePermission(perm, customerID)` /
`requireSovereign(perm)` / `requireAnyPermission(customerID, perms…)` in
`internal/api/server.go` are the only gates.

| Handlers | Permission (scope) |
|---|---|
| `overview`, `explore`, `exploreCSV`, `costDimensions`, `summary`, `listResources`, `resourcesCSV`, `anomalies`, `recommendations`, `listAllSources`, `allocation`, `getAllocationSettings`, `getBillingSettings`, `listCurrencies`, `getCurrency`, `listAllDiscounts`, `getDiscount`, `priceBookCoverage`, `listOutbox` | `metering.read` (sovereign) |
| `customerUsage`, `customerInventory`, `customerExplore`, `customerExploreCSV`, `customerCostDimensions`, `customerSummary`, `customerResources`, `customerResourcesCSV`, `customerAnomalies`, `customerRecommendations`, `customerBudgets`, `customerReportSchedules`, `listSources`, `listDiscounts`, `listCustomerStatements`, `getCustomer`, `listUsers`, `getAccount`, `listCustomerPayments`, `listPaymentIntents`, `listCustomerCreditNotes`, `listSuspensions` | `metering.read` (customer) |
| `listCustomers`, `listAllStatements`, `getStatement`, `listPriceBooks`, `getPriceBook`, `exportPriceBook`, `listBudgets`, `getBudget`, `budgetStatus`, `getSource`, `getResource`, `getPayment`, `getCreditNote`, `listStatementCreditNotes`, `listStatementPayments`, `aging`, `listReportSchedules`, `getReportSchedule`, `previewReport`, `listReportDeliveries`, `listViews`, `createView`, `deleteView`, `me`, `listRoles` | signed in; rows filtered by the session scope |
| `createCustomer`, `patchCustomer` (all fields), `deleteCustomer`, `inviteCustomer`, `importCustomers`, `createBudget`, `updateBudget`, `deleteBudget`, `purgeExcluded` | `customers.manage` |
| `patchCustomer` (`po_reference`, `tax_registration_number` only), `addUser`, `deleteUser`, `createSource`, `rotateCredential`, `verifySource`, `deleteSource`, `patchSource` (`scope_token` only; the other fields need `customers.manage`) | `customer.self.manage` (customer) — or `customers.manage` |
| `createReportSchedule`, `updateReportSchedule`, `deleteReportSchedule`, `sendReportNow` | `customers.manage`, or `customer.self.manage` on the session's own customer (`customer_id` forced) |
| `createPriceBook`, `updatePriceBook`, `putPriceItems`, `addPriceItem`, `patchPriceItem`, `deletePriceItem`, `importPriceBook`, `clonePriceBook`, `deletePriceBook`, `createDiscount`, `createGlobalDiscount`, `updateDiscount`, `setDiscountActive`, `deleteDiscount`, `putCurrency`, `deleteCurrency` | `rating.manage` |
| `runStatements`, `issueStatement`, `patchStatement`, `sendStatement`, `cancelStatement`, `deleteStatement`, `createCreditNote`, `retryOutbox` | `billing.issue` |
| `recordPayment`, `recordStatementPayment`, `allocatePayment`, `refundPayment`, `applyCredit`, `runCollections`, `suspendCustomer`, `resumeCustomer` | `billing.collect` |
| `createPaymentIntent` | `account.topup` (customer) or `billing.collect` |
| `putBillingSettings`, `putAllocationSettings`, `listBindings`, `createBinding`, `deleteBinding`, `listGroupMappings`, `putGroupMappings` | `settings.manage` |
| `customerAudit` | `audit.read` (customer route; a customer principal is 403) |
| `capacityOverview`, `listCapacityRegions`, `listCapacityPools`, `listFootprints`, `listCaps` | `metering.read` (sovereign) — a customer principal is 403, never a filtered view |
| `createCapacityRegion`, `deleteCapacityRegion`, `createCapacityZone`, `deleteCapacityZone`, `putCapacityPool`, `putFootprint`, `putCap` | `capacity.manage` |
| `importInvoiceStatus`, `importPaymentStatus`, `importAccountBalance`, `importEnforcement`, `gatewayCallback`, `getInvite`, `activateInvite`, `pinRequest`, `pinVerify`, `logout` | not session-gated (HMAC, gateway signature, invite token, public) |

Every change to who holds what is audited: `access.binding` (op grant /
revoke, with the subject, role, scope and customer) and `access.mapping` (op
replace, with the resulting set); the Users tab writes both its
`customer.user.add` / `customer.user.remove` entry and the `access.binding`
one.

### 10.9 The console

`/me.permissions` is the only thing the console consults. The Sovereign lens
(any Sovereign binding) shows Analyse · Bill · Configure; **Configure →
Access** (bindings with grant and revoke, the implicit `OPERATOR_EMAILS`
rows read-only, the directory group mappings with save) is listed only with
`settings.manage`, and every other control is rendered only with its
permission — Issue / Send / Cancel / Credit note with `billing.issue`, Record
payment / Apply credit / Suspend / Resume / Run collections with
`billing.collect`, price-book and discount edits with `rating.manage`,
customer create / edit / invite / delete with `customers.manage`. The
customer lens shows Analyse (overview, explorer, resources), Bill
(statements, budgets, reports), **Account** (the ledger; `Top up` — a
checkout through the gateway — with `account.topup`) and Configure (sources,
discounts, and **Users** with `customer.self.manage`: add a user as owner /
billing / viewer, remove). A customer never sees the operator's Bill /
Configure groups.

### 10.10 Tests

`internal/access/access_test.go` pins the matrix (every role × permission ×
scope kind) and one discriminating case per role.
`internal/api/authz_roles_test.go` proves each refusal against a nil store
(the decision does not depend on data). `internal/api/access_integration_test.go`
proves the grants against Postgres: the implicit `OPERATOR_EMAILS` binding and
the `/me` shape; a directory group mapped to `finance-viewer` reads and gets
403 on every write, and is unknown without the group; a `customer-owner` tops
up its own account, manages its users and PO reference, is 404 on another
customer and 403 on the operator's money writes; a `customer-billing` tops up
and manages nobody; a `customer-viewer` is 403 on top-up; a revoked binding
ends a live cookie session at its next request; the bindings API and the
last-`sovereign-admin` guard. `internal/store/access_migration_integration_test.go`
stands a database before the migration, writes `customer_users` rows and
proves the backfill, the view, the widened sessions CHECK and the unique
indexes. `internal/adapter/openova/orgsync_access_test.go` proves the sync
grants the owner binding once and never revokes.

## 11. Capacity — pools of machines, shapes, placements and the order-by date (founder direction 2026-09-13)

The founder's original requirement, verbatim: *"capacity management for the
underlying regions — overall capacity information of underlying AZs and
regions as well for each SKU; initially static, the admin defines the
capacity; later from integrations"*. The first cut of this module answered it
with one pool per (zone, family) over a fixed seven-family list, a per-SKU
headroom column and a `sku_caps` table. That shipped, ran on hw307, and was
**wrong in three ways** — each of which is why the model below looks nothing
like it.

**1. A pool is a set of identical machines, and its capacity is a VECTOR, not
a number.** vCPU and RAM in the same server are not independently sellable.
Separate vCPU and RAM pools let the product "sell" vCPU with no RAM behind it.
Founder, verbatim: *"supply is not just simply vcpu… you may have m7n demand
pool fullfiled by a specifc server type and s7n wiht another server tyoe, so
their pools are edifferetn"*.

**2. Several pools of the SAME resource kind must coexist in one zone** —
`m7n-a` and `m7n-b`, different batches or different server types. `UNIQUE
(zone_id, family)` forbade exactly that, which is why resource kinds are now
**data** and never a CHECK constraint.

**3. Per-SKU headroom was a wrong answer, not a missing feature.** "50 L fit"
and "200 S fit" printed side by side are mutually exclusive: each silently
assumes the others sell zero. Founder: *"it can be consume with 50 L size or
60 small + 40 medium"*. Free room is now ONE basket headroom over a named mix,
with the binding resource.

### 11.1 The model — three stored things

```
capacity_regions ─ capacity_zones (one is_default per region) ─ capacity_pools
                                                                  │
capacity_resource_kinds  label + unit only; NO constraint          ├─ capacity_pool_resources
sku_shapes               (sku, resource, amount_per_unit)          └─ capacity_placements
capacity_pool_history    every size ever entered, per resource, by whom
```

**POOL** — a named set of identical machines in a zone: `machines`, a
**per-machine vector** of resources, and per resource a `reserve` and an
`overcommit_ratio`, plus a `lead_time_days`.

*Machines × a per-machine vector, not a raw total vector,* and deliberately:
it is what a pool IS. "Add two servers" is then a change to ONE field and
every resource moves together, which is the honest behaviour — you cannot buy
vCPU without the RAM in the same chassis. A raw total would let the two drift
apart silently, which is precisely the defect the family pools had.

`reserve` is redundancy and maintenance headroom in the resource's own units;
N+1 is one machine's worth, and the editor has a one-click button for it.
`overcommit_ratio` is **per (pool, resource) and never global**: vCPU may run
4:1 while the RAM in the same machines runs 1:1, or 1.5:1 with ballooning.

**SHAPE** — a SKU's vector: `(sku, resource, amount_per_unit)`. It replaces
`sku_footprints`, renamed in place so every row an operator entered survives.
Derivation from the flavour name (`capacity.Derive`) **stays, and earns its
place harder than before**: a Sovereign meters whatever flavours its customers
run, and under the pool model an unshaped SKU cannot be PLACED either, so it
would vanish from the pool it is genuinely running on. Derived, it shows up as
an unplaced SKU *that has a shape*, which the console asks the operator to
place — visible, rather than nothing at all.

**PLACEMENT** — `(sku, pool, class)`, class one of `guaranteed` | `burstable`
| `spot`. **The class lives here, not on the SKU**: the same shape sold
guaranteed and sold spot is two SKUs at two prices, both placed on the same
pool. Two things are validated, because both would otherwise read as a silent
zero: the shape must name at least one resource the pool holds, and a SKU
carries ONE class across all its placements (a SKU is one product at one
price).

**Resource kinds are DATA.** `capacity_resource_kinds` carries a label, a unit
and a display position — a description, never a constraint. There is no CHECK
on any resource key anywhere: a fixed list is what stopped two vCPU pools
coexisting. A pool that declares `gpu_cards` gets a catalogue row with the key
as its label, and the operator can name it later.

### 11.2 The arithmetic — the whole module

Per pool, per resource, in exact rationals (`internal/capacity/arithmetic.go`):

```
raw      = machines × per_machine
usable   = raw − reserve
G        = Σ guaranteed placements' consumption, AT 1:1, ALWAYS
sellable = G + (usable − G) × ratio
```

**It is NOT `usable × ratio − G`.** Guaranteed capacity consumes PHYSICAL
capacity; only what physically remains is multiplied. Every guaranteed unit
sold therefore removes `ratio ×` worth of oversubscribed room, which is what
makes the guarantee real rather than a label.
`TestSellableIsNotUsableTimesRatioMinusG` pins the two apart on a pool where
they differ (1,344 against 1,984).

- **Admission.** A guaranteed order is accepted only if it fits `usable` at
  1:1 (`GuaranteedCeiling`): never sell a guaranteed unit that is not
  physically backed. A burstable order is accepted while `G + B` is within
  `sellable`.
- **Spot is EXCLUDED from admission accounting on both sides.** It holds no
  reservation, so it appears neither in `G` nor in the nominal sold, and a
  guaranteed or burstable order is never refused on account of it. Its own
  room is `physical_free × ratio`, and when that shrinks the excess is
  `spot_reclaim`. **This product decides HOW MUCH must be freed; the platform
  decides WHICH instances** — the requirement is recorded, no eviction is
  implemented.
- **The binding resource** is the one whose remaining room is smallest **as a
  fraction of what it could sell**: 768 vCPU and 0 GiB is not a comparison of
  numbers. It is reported by name, and it is the main procurement signal — a
  pool can be RAM-bound with a third of its vCPU `stranded` and unsellable,
  and that case must render correctly rather than average away.
- **Headroom for a basket.** The operator names a mix (default: the mix
  currently selling, scaled so its largest line is one unit) and gets how many
  MORE of that basket fit, with the binding resource. **No independent per-SKU
  maxima.** Per resource, with `g`, `b`, `s` the basket's per-basket demand by
  class: `k ≤ Remaining / (b + g·ratio)`, and for a spot line
  `k ≤ (SpotRoom − S)/s`.

One identity collapses the arithmetic: `Remaining = sellable − (G + B) =
physical_free × ratio`. The nominal envelope and the physical hardware run out
at the same instant, which is why a basket's fit needs one division and why
the soft wall is also the moment the hardware is fully committed.

### 11.3 Trend, the two walls, and the date that matters

Founder: *"trend analysis reporting view is one of the key points"*.

Per pool, per resource, **split by class** — a blended line hides which class
is moving, and guaranteed growth (a hardware order) means something completely
different from spot growth (a reclaim):

- **consumption history by class**: the last hour of each complete day before
  the measured one, per class.
- **projection per class**: the explorer's own run-rate arithmetic,
  `rating.RunRate`'s least-squares trend. The store cannot import `rating`
  (which imports `store`), so the API supplies the function
  (`api.capacityGrowth`) and `TestCapacityGrowthIsTheRunRateTrend` pins it to
  `RunRate`; there is no second run rate.
- **soft wall** — the projected total reaches `sellable`: spot starts being
  reclaimed and burstable starts throttling.
  `t = Remaining / (b + g·ratio)`. Guaranteed growth pulls it in *faster than
  its own size*, because each guaranteed unit removes `ratio ×` of the
  envelope.
- **hard wall** — projected guaranteed alone reaches `usable`. Buy hardware;
  no policy avoids it. `t = GuaranteedCeiling / g`.
- **order-by date = the nearer wall − `lead_time_days`.** This is the date
  that matters. An alert keyed on the wall itself fires too late by
  construction, by exactly the time it takes to procure. It is surfaced as a
  date, per resource and per pool, and a NEGATIVE one renders as "45 days ago"
  rather than as a dash — that is the only reading that requires action today.

A wall beyond a century is reported as none: "runs out in 4,000 years" is
arithmetic, not a plan.

### 11.4 API (`/api/v1`, DESIGN.md §10.8 for the gates)

| Method and path | Body / answer |
|---|---|
| `GET /capacity/overview[?region=<code>]` | `{as_of, sources, lagging_sources, thresholds, classes[], resource_kinds[], regions[{…, zones[{…, pools[{…pool, status, binding_resource, utilisation_pct, resources_view[], placements[], basket, zone_unknown, order_by_*}], unplaced_skus[]}]}], unshaped_skus[], unmapped_regions[], summary{…}}` |
| `GET /capacity/regions` · `POST /capacity/regions` · `DELETE /capacity/regions/{id}` | as before |
| `PUT /capacity/regions/{id}` | `{code?, name?, cloud_source_kind?}` — only what is sent changes (#6946). A code change is allowed: nothing references a region by code, the code is only matched against the region a usage record carries, so a rename re-points which usage lands here from the next read. Duplicate code 409 in the schema's own sentence; audited `capacity.region` op `set` with `from` / `to` |
| `POST /capacity/regions/{id}/zones` | `{code, name, default?}` → 201. **It creates NO pools**: a pool is machines somebody bought |
| `PUT /capacity/zones/{id}` | `{code?, name?, default?}` (#6946). `default: true` moves the region's default onto this zone **in one transaction** (the current default loses it first, under the region's row lock, so the one-default-per-region index never trips); `default: false` on the default zone is **409** — *"<zone> is the default zone of <region>; a region always has a default zone, so make another zone the default instead"*. Audited `capacity.zone` op `set` with `from` / `to` |
| `DELETE /capacity/zones/{id}` | the oldest remaining zone becomes default |
| `GET /capacity/zones/{id}/pools` | `{zone, pools[], history{pool_id: [changes]}, resource_kinds[], classes[]}` |
| `POST /capacity/zones/{id}/pools` · `PUT /capacity/pools/{id}` | `{name, machines, lead_time_days, note, resources[{resource, per_machine, reserve, overcommit_ratio}]}`; audited `capacity.pool` with the whole vector `from` / `to` |
| `DELETE /capacity/pools/{id}` | takes its resources, placements and history |
| `GET /capacity/pools/{id}/headroom?basket=sku:units,…` | `{pool, basket}` — how many more of a named mix fit; without a basket, the mix currently selling |
| `GET /capacity/shapes` · `PUT /capacity/shapes/{sku}` | `{resources: {resource: amount}}` — PUT semantics; `{}` removes |
| `GET /capacity/placements` · `PUT /capacity/placements` | `{pool_id, sku, class}`; `class: null` removes |
| `GET /capacity/resources` · `PUT /capacity/resources/{resource}` | `{label, unit}` — names a kind; it never gates one |

Reads need `metering.read` at the Sovereign — a customer principal is 403,
not a filtered view: capacity is the operator's picture of the cloud, never a
customer's bill. Writes need `capacity.manage` (`sovereign-admin`,
`billing-operator`); every write is audited as `capacity.region` / `.zone` /
`.pool` / `.shape` / `.placement` / `.resource`.

### 11.5 What a zone could not attribute, by name

A SKU counted against nothing reads as spare capacity, so nothing is summed
away:

- **`unshaped_skus[]`** — metered, but no shape stored or derived says what it
  consumes.
- **`unplaced_skus[]`** per zone — it has a shape, and either no pool there
  takes it (`no-placement`) or no pool it is placed on holds one of the
  resources it consumes (`resource-unplaced`, with the resource named).
- **`unmapped_regions[]`** — usage in a region the operator has not added, or
  has added without a zone.
- **`zone_unknown`** on a pool — some of its consumption arrived with no
  availability zone on the inventory row and landed in the default zone.

When a SKU is placed on SEVERAL pools that hold the same resource, its
consumption of that resource is split **in proportion to each pool's usable
amount of it**. This product does not know which machine an instance landed on
— the platform decides that, exactly as it decides which spot instance to
reclaim — and pool size is the only weighting the operator's own data
supports. With one placement, the ordinary case, the share is 1 and the
attribution is exact.

### 11.6 Migration — this module is live on hw307

`capacityPoolsMigrationSQL` ALTERs, never recreates:

- **Pool IDs survive**, so every `capacity_pool_history` row still points at
  its pool.
- **A per-(zone, family) row becomes a single-resource pool named for its
  family**, which is exactly what it was: `machines 1`, `per_machine` = the
  total the operator entered, `reserve` = what was reserved, `ratio 1` (the
  old model had no oversubscription, so everything it counted was guaranteed
  at 1:1). Raw is unchanged to the last decimal.
- **Pools nobody ever sized are deleted** — `CreateCapacityZone` made seven
  per zone whether or not an operator wanted them, and a row at total 0 with
  no reserve, no note and no history carries nothing to lose.
- **History is kept and widened**: each row gains the resource it was about
  and the machines / per_machine / reserve / ratio behind its total.
- **Placements are seeded from the stored shapes**: every SKU whose shape
  names a migrated pool's resource is placed on it as `guaranteed`, which
  reproduces the old attribution exactly, so no zone reads empty afterwards.
- **`sku_footprints` → `sku_shapes`**, renamed in place with its family enum
  dropped.
- **`sku_caps` is RETIRED**, every row copied into the audit trail first as
  `capacity.cap` / `op: retired` with the reason. A per-SKU ceiling is
  capacity expressed a second time and **it does not compose**: two flavours
  sharing the same machines carried independent caps that never deducted from
  each other, so the caps could exceed the hardware twice over and nothing
  noticed. An operator can read back what they had entered and place the SKU
  on a pool instead.

The FIRST capacity migration is frozen verbatim in
`internal/store/capacity_legacy_migration.go` with its constants copied beside
it. It used to be generated from `internal/capacity`'s live family list, which
meant editing that list silently rewrote a migration other databases had
already applied — a fresh database and hw307 would then have diverged, and the
ALTERs above would be running against two different schemas.

### 11.7 The console — Plan → Capacity

**Four tabs, one question each** (founder direction 2026-09-20 — the single
scroll had three questions competing for one screen, and three pools were
three screens):

| tab | answers |
|---|---|
| **Pools** | how much have I got, what binds first, when do I order — **one line per pool**: machines, the classes it enforces, the binding resource, sold / sellable, the order-by date. Opening a line shows why it binds (the per-resource table with the class split, the floor, the walls), how many more fit, and what is running on it resource by resource. |
| **Placements** | which SKU sells out of which pool at which class — one table; then what is metered and counted against nothing, and what runs at a class it is not placed at, by name. |
| **Shapes** | what one unit of a SKU consumes; the metered SKUs with no shape come first. |
| **Regions & zones** | where the pools live — **one row per region** (code, name, cloud source kind, zones, pools), open to its zones. Every add and edit is a dialog from the row it belongs to: *Add zone* from the region's row with the region preselected (and selectable), *Add region* from the list header, *Edit* on every region and zone row; *Delete* keeps its confirmation (#6946). |

Above the tabs is what is true whichever tab is open: the KPIs, and a list of
what needs attention where each line names the tab that fixes it and goes there.

**Nothing is typed that can be chosen.** A SKU is a select over price-book
items ∪ metered SKUs ∪ stored shapes (`GET /capacity/skus`), grouped as metered
now / has a shape / no shape yet; a family is a select over the families those
SKUs form; a resource is a select over the kinds (with "a kind of my own" as
the way to name a new one); a class is a select over **the classes the chosen
pool enforces**, so burstable is never offered on a pool that cannot deliver
it. The mix for "how many more fit" is built line by line from the same
selects.

The honest-empty-state discipline is unchanged and extended: `unset` never
reads as `ok`, a basket that could not be measured prints its REASON rather
than a number, and a negative order-by renders as "45 days ago". Strings go
through the locale seam (`src/i18n`) as `capacity.*` catalogue keys.

### 11.8 Tests

`internal/capacity/arithmetic_test.go` pins the formula on the founder's two
worked cases — 10 × 64 vCPU / 512 GiB with N+1 held back, 40 guaranteed and 32
burstable m7n.2xlarge: **RAM binds, the pool is full, 192 physical vCPU are
stranded**; and the same pool at 1,024 GiB with RAM ballooning 1.5:1, where
**vCPU binds instead** — the binding resource moves with the ratios. Plus
`sellable ≠ usable × ratio − G`, spot excluded from admission on both sides,
the fractional binding rule, a basket that reports nothing rather than 0, and
the two walls with the order-by date.

`internal/store/capacity_integration_test.go` derives all of it end to end
from metered usage, with every control: an unshaped SKU, a SKU no pool takes,
a resource of a placed SKU no pool holds, a resource kind nobody seeded, two
pools of the same kind splitting by size, a metric that is not a meter, the
platform layer, and an unconfigured region.
`internal/store/capacity_migration_integration_test.go` stands a database at
the pre-rewrite shape and proves the entered totals, the history and the
attribution survive and that the cap is in the audit trail.
`internal/api/capacity_integration_test.go` proves the permissions, the wire
shape, the basket endpoint and the audit rows.
`ui/src/lib/capacity.test.ts` and `ui/src/pages/Capacity.render.test.tsx` pin
the rendered page against the same figures.

§11.9 is pinned by `internal/capacity/floor_test.go` (the founder's 60 / 40
case verbatim, the piecewise fit and soft wall, and that with no floor the fit
is the old single division to the unit), `classes_test.go` (class sets, class
resolution, families), `internal/store/capacity_classes_integration_test.go`
(one SKU at three classes split by tag / override / default, a family, the
reclaim proposal, the SKU options, and the migration against the shape hw307
was in) and the API test's new-route block. Rendering is not the validation of
this page: the write flows are walked in a browser against a copy of the live
database before every release.

### 11.9 Classes per pool, one SKU at three classes, and the guaranteed floor (founder direction 2026-09-20)

**A pool lists the classes it can ENFORCE** (`capacity_pools.classes`), and a
placement may only use one of those. The three classes need three different
things from the substrate, and a class nothing can enforce is a label, not a
product:

| class | what it requires | resold cloud flavour (fixed vCPU) | Kubernetes the platform operates |
|---|---|---|---|
| guaranteed | a fixed allocation | yes | yes — requests = limits |
| spot | the right to **delete** the resource, with notice | yes — the platform creates and deletes what it sells | yes — PriorityClass preemption |
| burstable | the **host** throttling at runtime | **no** — nothing would ever claw a burst back | yes — requests below limits |

Spot is a cheaper price plus a reclaim right; neither asks the host for
anything. Burstable is the only class that needs the host to arbitrate, so it
is **opted into**: a new pool enforces `{guaranteed, spot}`. Overcommit and the
floor are burstable's two numbers, so on a pool without burstable the ratio is
1 and the floor 0 — refused on a write, and ignored on a read for rows written
before the rule. A class cannot be withdrawn while placements use it; the
refusal names them.

**One SKU may sit on a pool once per class.** The placement key is
`(pool, sku, class)`: the same flavour sold guaranteed, burstable and spot is
three placements at three prices. `sku` may be a **family** (`ecs.m7n.*`); an
exact placement wins over a family and the longer family over the shorter.
Which class a RUNNING resource counts at is said by the resource
(`capacity.ResolveClass`):

1. an operator's per-resource override (`capacity_resource_classes`), else
2. its `lifecycle` tag (`lifecycle=spot`), else
3. the **most conservative class its SKU is placed at** — an untagged resource
   counted as spot would understate committed hardware; counted as guaranteed
   it can only overstate it, and an overstated wall is an early order, never an
   oversold guarantee.

A tag or override naming a class the SKU is NOT placed at still counts, at the
default, and is listed as a class mismatch rather than absorbed.

**The guaranteed floor** (`capacity_pool_resources.guaranteed_floor`) is
physical capacity burstable may never be sold into:

    held     = max(G, floor)
    envelope = (usable − held) × ratio        every burstable unit there is
    sellable = held + envelope

Without it the envelope is computed from what is sold TODAY: usable 100 at
2.5:1 with nothing guaranteed yet reads 250 burstable, burstable arrives first
and takes every physical unit, and the guarantee that comes later has nowhere
to land. A floor of 60 caps the envelope at 40 × 2.5 = 100 whatever order the
sales arrive in. Guaranteed landing inside its own floor costs burstable
nothing; past it each unit costs `ratio`, so the basket fit and the soft wall
are piecewise around the floor. Spot may run in the idle floor — it gives way
the moment a guarantee wants the room. Burstable past its envelope reads
critical even while an idle floor keeps the total looking roomy.

**What BSS does and does not do.** It accounts: what may be sold, what is
running at which class, and — when a pool holds more spot than room — HOW MUCH
must be given back and a proposal of WHICH, newest first
(`GET /capacity/pools/{id}/resources`). It deletes nothing; the platform does.
Runtime contention between classes is the substrate's job, which is exactly why
a pool only lists the classes its substrate can enforce.

API added: `DELETE /capacity/placements?pool_id=&sku=&class=`,
`GET /capacity/skus`, `GET /capacity/pools/{id}/resources`,
`PUT /capacity/resource-classes {source_id, resource_id, class|null}` — reads
`metering.read`, writes `capacity.manage`, every write audited.

Migration (`MigrationCapacityClasses`): every existing pool keeps every class
its placements already use, and gains burstable if it already overcommits;
placements keep their rows under the wider key; the floor starts at 0, which is
the arithmetic every pool had until now.

### 11.10 CRUD through the product — the sweep (#6946)

Every entity the console shows, and whether create / read / update / delete is
reachable **through the product** — an API route AND a console control that
calls it — or is refused with a sentence. ✅ = both; *API only* = the route
exists, no control calls it (verified by grepping `ui/src` for every
`api.post|put|patch|del` caller); — = no route; *refused* = a designed refusal,
with the sentence's home. Swept 2026-09-27 against `server.go`'s 255 routes.

| Entity | C | R | U | D | Refusals (sentence · where) / gaps |
|---|---|---|---|---|---|
| Customers | ✅ (+CSV import) | ✅ | ✅ PATCH; suspend / resume | ✅ | refused: "customer has N issued statement(s); issued statements are permanent records, suspend the customer instead of deleting it" · `store/customers.go`; plan of an Organization customer is read from its CR (400) · `api/customers.go` |
| Cost sources (+ credential) | ✅ | ✅ | ✅ PATCH; credential; verify; purge-excluded | ✅ | refused: the internal platform source "is maintained by the platform collector and is not edited through the API" · `api/sources.go`; verify on a disabled source / without a credential (409) |
| Customer users · partner users | ✅ | ✅ | ✅ (upsert POST, same control) | ✅ | — |
| Role bindings | ✅ | ✅ | — (revoke + grant, by design) | ✅ | refused: "this is the last sovereign-admin binding and OPERATOR_EMAILS is empty; grant another sovereign-admin first" · `api/access.go` |
| Group mappings | ✅ (replace-all PUT) | ✅ | ✅ | ✅ | — |
| Price books | ✅ (+clone, import) | ✅ | ✅ PUT; public toggle | ✅ | refused: "assigned to N source(s) of N customer(s); assign them another book first"; scope frozen while assigned; "'X' is already the public price book; withdraw it first"; a derived retail book "is read-only" · `store/pricebooks.go`, `store/estimates.go`, `api/partners.go` |
| Price-book items | ✅ | ✅ | ✅ PATCH | ✅ | refused: "sku X is already in this price book; PATCH it instead" · `api/pricebooks.go`. Bulk `PUT /pricebooks/{id}/items` is API only (the CSV import does that job) |
| Discounts | ✅ | ✅ | ✅ PUT; PATCH active | ✅ | — |
| Budgets | ✅ | ✅ | ✅ | ✅ | 400 when the currency is not the reporting currency |
| Cost centres · rules · resource overrides | ✅ | ✅ | ✅ | ✅ | — (a cost centre's delete cascades its rules and overrides) |
| Contracts (+ items, SLA credit) | ✅ | ✅ | ✅ PATCH; items PUT; SLA credit | ✅ | SLA credit refused on a closed period · `api/finance.go` |
| Partners | ✅ | ✅ | ✅ PATCH | ✅ | refused: "partner X cannot be deleted: <what still refers to it>" — end customers, statements past draft, ledger entries, derived book · `store/partners.go` (§13.9) |
| Partner tiers (+ discounts, retail rule) | ✅ | ✅ | ✅ PATCH; discounts PUT; retail rule PUT | ✅ | refused: "tier X sets the buy price of N partner(s); move them to another tier, or clear their tier, before deleting it" · `store/partners.go` |
| Capacity regions | ✅ | ✅ | ✅ **PUT (new)** | ✅ | refused: duplicate code (409, schema sentence) · `store/dberr.go` |
| Capacity zones | ✅ | ✅ | ✅ **PUT (new)** | ✅ | refused: "X is the default zone of Y; a region always has a default zone, so make another zone the default instead" · `store/capacity.go`; deleting the default promotes the oldest remaining zone |
| Capacity pools | ✅ | ✅ | ✅ | ✅ | refused: "this pool still has N SKU(s) placed as <class>: remove those placements before it stops enforcing <class>" · `store/capacity.go` |
| Capacity shapes | ✅ (PUT upsert) | ✅ | ✅ | ✅ (`{}` removes) | — |
| Capacity placements | ✅ (PUT) | ✅ | ✅ | ✅ | — |
| Capacity resource kinds | — (keys, no route) | ✅ | ✅ **Edit** on the kind's row of the *Resource kinds* table under the Shapes tab (`PUT /capacity/resources/{resource}` {label, unit}; the key is shown read-only) | — | designed: a kind is a key; its label and unit are worded, the key is never renamed |
| Resource class overrides | ✅ | ✅ | ✅ | ✅ (class null clears) | — |
| Tax rules | ✅ | ✅ | ✅ | ✅ | refused: "a rule for this country, region and category already starts on that date" · `store/tax.go` |
| Tax categories | ✅ (PUT upsert) | ✅ | ✅ | ✅ | — |
| Notification preferences (Sovereign) | ✅ (PUT) | ✅ | ✅ | ✅ (reset) | refused: "<event> is a mandatory notice and cannot be switched off" · `notify/resolve.go` |
| Notification preferences (per customer) | ✅ (PUT) | ✅ | ✅ | ✅ **Reset** on each row of the customer's own *What we send you* table, with a Confirm (`DELETE /customers/{id}/notifications/preferences/{event}`) | Reset is live only where THIS account's row decided the setting; a row the Sovereign or the catalogue decided keeps the button disabled with "nothing to reset — set at …" · `pages/Notifications.tsx` |
| Currency rates | ✅ (PUT upsert) | ✅ | ✅ | ✅ | refused (400): "reporting currency X: its rate is 1 by definition" · `api/currencies.go` |
| Saved views | ✅ | ✅ | — (delete + save, by design) | ✅ | refused: "a view named X already exists for this page" · `api/views.go` |
| Report schedules | ✅ | ✅ | ✅ PUT; send | ✅ | — |
| Allocation settings · billing settings | singleton | ✅ | ✅ PUT | singleton | 400: "credit_note_prefix must differ from invoice_prefix" · `store/billing_settings.go` |
| Finance account mappings | — (fixed key set) | ✅ | ✅ PUT | — | designed: an unknown key is refused by name · `store/ledgerexport.go` |
| Finance periods | — (derived) | ✅ | ✅ close / reopen | — | refused: "<period> cannot be closed: N draft(s)… Issue or cancel the drafts and resolve the disputes first" · `api/finance.go`; "X is already closed" / "X is not closed, so there is nothing to reopen" |
| Statements / invoices | ✅ (run) | ✅ | issue / send / cancel ✅; ✅ **Edit** in the Invoice block of a draft (`PATCH /statements/{id}` {po_reference, payment_terms_days}; terms are a select of the terms invoices are written on) | ✅ (drafts) | refused: "statement is X; only drafts can be deleted"; "a X statement cannot become Y"; PO / terms "frozen once a statement is issued; this one is X" — the Edit stays on an issued invoice, disabled, carrying that sentence; every write on a closed period · `store/statements.go`, `store/invoicing.go`, `api/finance.go` |
| Credit notes | ✅ | ✅ (in the statement and the account) | — (numbered document) | — | refused: "a draft has no invoice to credit" / "a cancelled invoice cannot be credited" / "would exceed the invoice" · `store/collections.go` |
| Payments | ✅ | ✅ | ✅ **Allocate** and **Refund** on each row of the customer's *Payments* table (Account tab, `billing.collect`): Allocate applies oldest-due-first or the invoices picked with an amount each (`POST /payments/{id}/allocate`); Refund reverses the WHOLE payment with a reason (`POST /payments/{id}/refund`) | — (ledger) | refused: "the allocations (X) exceed the unallocated Y of this payment"; "allocation of X exceeds the outstanding balance of Y"; "a pending payment settles nothing and cannot be allocated"; "the payment is fully allocated"; "only a settled payment can be refunded; this one is X" — each also disables its button with the same sentence before the round trip; there is no partial refund by design (the ledger is append-only: the original credit stays, the refund offsets it) · `store/collections.go` |
| Payment methods | ✅ | ✅ | confirm ✅ (no PUT) | ✅ | refused: "this customer's payment method cannot keep an instrument on file" · `api/selfservice.go` |
| Disputes | ✅ | ✅ | resolve ✅ | — | refused: "a draft is not an invoice; there is nothing to dispute" / "this invoice is already disputed" / "this dispute was already X" · `store/selfservice.go` |
| Estimates (public) · leads | ✅ / — (born from estimates) | ✅ | — | — | designed |
| Commercial outbox | imports are machine HMAC calls; ✅ **Export journal** from the page header, with a Confirm carrying the period select (`POST /finance/journal/export`, `audit.read` + `metering.read`) | ✅ Finance → **Outbox** (`/finance/outbox`, `GET /commercial/outbox`; *Not delivered* / *All*; status, attempts, the far end's last error verbatim) | ✅ **Retry** on each undelivered row, with a Confirm (`POST …/retry`, `billing.issue`) | — (delivered is delivered) | refused: "this document was already delivered on …" · `store/outbox.go`; a journal that does not balance is refused before it is queued (422, the difference named) · `api/finance.go`; a far-end refusal on retry lands on the row, never as a failed request |

**Gaps**: none left from this sweep — the five the 2026-09-27 pass found
(a resource kind's label / unit, the per-customer preference reset, a draft's
PO reference and payment terms, payment allocate / refund, the commercial
outbox with its retry and the journal export) are ✅ above, each through the
shared `Modal` / `Confirm` from the row or header it belongs to, gated on the
permission its route asks for, and showing the server's sentence verbatim on
refusal. The one designed absence added by the sweep: a payment is refunded
in full, never in part.

---

## 12. Public cost calculator (founder requirement 2026-09-11)

> *"we'll provide a cost calculator publicly."*

A prospect who has never signed in can price a month of the Sovereign's
services, share the result as a link, and ask us to mail it to them. It is the
shape of the AWS and Azure pricing calculators, with one rule the cloud
calculators do not have to state: **the public surface shows list prices and
nothing else**.

### 12.1 What is public, and what never is

Public — the whole of it:

| Published | Where it comes from |
|---|---|
| One **cloud list book** | the book flagged `price_books.public`, designated in `billing_settings.public_price_book_id` |
| The **catalog plans** (S / M / L / XL, monthly, vCPU, memory) | the `OpenOva plans` book (§2.8) |
| The **pay-per-use rates** (`k8s.vcpu` / `k8s.mem_gb` / `k8s.pvc_gb`) | the `Organization PAYG` book (§2.9a) |
| The Sovereign **default tax rate** | `billing_settings.tax_rate`, shown as its own line |
| The **regions** | `capacity_regions` when that table exists, else the regions the sources and usage carry |

Never, by construction rather than by filtering:

- **A negotiated book.** The catalog is assembled from exactly three books by
  id and by name. A clone made for one customer carries neither the flag nor
  the designation, and `SetPriceBookPublic` refuses a second public book
  (`409`, naming the one in force) and refuses a platform book (`400`).
- **A discount, a campaign or a partner tier.** The estimate path never reads
  `discounts` at all: `rating.PriceEstimate` calls `Rate` and `Totals`, not
  `ApplyDiscounts`. A 20 % campaign that moves an invoice moves no estimate —
  pinned by the control in `public_calculator_integration_test.go`.
- **Any customer data.** The public routes read three books, the settings row,
  the region list and the caller's own submission. Nothing else is reachable
  from them.
- **A principal.** The session middleware skips `/api/v1/public/`; a cookie
  sent there is ignored, never looked up, and no route under it sets one.

Both books the Organization sync owns are published only when they exist on
this Sovereign **and are priced in the public book's currency** — an estimate
is issued in one currency and nothing here converts money, the same rule §2.9
gives a statement.

### 12.2 One pricing function, two callers

The calculator has no arithmetic of its own. `rating.PriceEstimate` turns each
requested line into the `store.RatableUsage` aggregate a month of hourly
records would leave in the ledger — quantity × hours × months, at the six
decimals `usage_records` carries — and hands the batch to **`rating.Rate`**,
the function the statement run calls, with the book's stopped-instance policy;
the totals come from **`rating.Totals`**, taxed exactly as an invoice is taxed.

The proof is a measurement, not an assertion.
`TestIntegrationPublicCalculator` seeds 730 hourly records of one instance and
of 100 GB of SSD, runs the statement, then prices an estimate of the same
shape, and compares the **text** of every decimal on the wire (the bodies are
re-read with `json.Number`, so a float64 that happens to print the same cannot
pass):

```
invoice line ecs.s6.large.2  730.000000 × 0.10000000 = 73.000000
estimate line ecs.s6.large.2 730.000000 × 0.10000000 = 73.000000
invoice  subtotal 83.000270  tax 4.150014  total 87.150284
estimate subtotal 83.000270  tax 4.150014  total 87.150284
```

`rating.TestPriceEstimateEqualsRate` pins the same equality at the unit level
on a deliberately awkward case — an 8-decimal rate and 100.5 hours — where a
second rounding rule would show.

**Monthly, yearly and the term.** `subtotal` / `tax` / `total` cover the whole
term of every line, so a plan taken for three months counts three times.
`monthly` is the recurring month — each line divided by its months, then taxed
the way `Totals` taxes the term, so an estimate whose lines are all one month
has `monthly == total` to the digit. `yearly` is 12 × `monthly`.

### 12.3 API

Unauthenticated, rate-limited, under `/api/v1/public/`:

| Route | What it answers |
|---|---|
| `GET /public/catalog` | the priced SKUs of the public book (sku, unit, unit price, the monthly price of one unit), the plans, the pay-per-use rates, the regions, the currency, the tax rate, the book's name and `updated_at`, and the list-price notice. Every priced entry — SKU, plan and pay-per-use rate alike — also carries the **facts the page is built from**: `family` / `family_name` (Compute, Storage, Networking, Databases, Containers, Platform plans, Other services), `service` / `service_name` (`ecs` → Elastic Cloud Server, `rds-mysql` → RDS for MySQL …), `display_name` (the option label: *"General purpose · 4 vCPU · 16 GB"*), and where the name carries them `variant` / `variant_name` (ECS class, EVS media, EIP address vs bandwidth, k8s meter, GaussDB topology), `vcpu`, `memory_gb`, `deployment` (`single` / `ha`) and `size` (NAT spec, CCE node count). `404` with *"the public price list is not published yet"* when nothing is designated |
| `POST /public/estimates` | prices `{currency?, region?, lines:[{sku, quantity, hours_per_month?} \| {plan, months?}], contact_email?}` and saves it → `{id, lines, subtotal, tax, total, monthly, yearly, currency, price_book, valid_until, share_url, lead, created_at}`. `?preview=1` prices without saving (the cart's live total) |
| `GET /public/estimates/{id}` | the saved estimate — the shareable link. The address a prospect left is **never** in this document |

Defaults and limits: `hours_per_month` 730 (`rating.HoursPerMonth` = 8760 / 12,
the figure the platform books derive a monthly price from), `quantity` 1,
`months` 1. At most 200 lines; quantity in (0, 1e9]; hours in (0, 744];
months in [1, 12]; an unknown SKU is `400` naming it and the line; a plan and
an SKU on one line is `400`; `flexi` is `400` pointing at the pay-per-use
meters, because it has no plan line to sell (§2.9a). An estimate quotes its
prices for **30 days** (`valid_until`).

Rate limit: a token bucket per client address — `PUBLIC_CALCULATOR_RATE_PER_MINUTE`
(default 60) tokens a minute, one minute's burst — answering `429` with
`Retry-After` in whole seconds. Behind the Sovereign's gateway the address is
the **last** `X-Forwarded-For` hop, the one the gateway appended, which a
caller cannot forge by prepending its own; reached directly, it is the peer.
An estimate records `client_hash`, a digest of that address, never the address.

CORS: `PUBLIC_CALCULATOR_ORIGINS` (comma-separated; empty = same origin only,
`*` = any) is the allow-list for cross-origin calls and preflights.

Operator side, on the authenticated API:

| Route | Permission |
|---|---|
| `PUT /pricebooks/{id}/public` `{public}` | `rating.manage` — audited `pricebook.public`; `409` on a second public book, `400` on a platform book |
| `GET /leads[?limit]` | `customers.manage` — the estimates a prospect left an address on, newest first, with the address and the shareable link |

### 12.4 Data model

`estimatesMigrationSQL`, appended last (migrations are positional) and located
by content in `store.MigrationEstimates`:

- `price_books.public BOOLEAN NOT NULL DEFAULT false`, with a **partial unique
  index** on `(public) WHERE public` — the backstop behind the store's check,
  so a second public book cannot be written even directly.
- `price_books.updated_at`, moved by a trigger on the book **and on its items**:
  "prices as of" must change when a rate changes, not only when the header does.
- `billing_settings.public_price_book_id` — the designation, `ON DELETE SET NULL`.
- `estimates(id, price_book_id, price_book_name, price_book_updated_at,
  currency, region, payload JSONB, subtotal, tax_rate, tax, total, monthly,
  yearly, contact_email, lead, client_hash, created_at, valid_until)`, with a
  partial index on the leads. The book's **name** is copied onto the row so a
  shared estimate still says what it was priced from after the book is deleted.

An estimate belongs to nobody: no customer, no session, no cookie. `lead` is
simply "an address was left", and the proposals module reads those rows later.

The catalog's taxonomy — family, service, display name, shape — is **stored
nowhere**. `internal/api/publiccatalog.go` reads it off the SKU name on every
`GET /public/catalog`, so a re-imported list is classified the moment it is
published and a book edited by hand needs no second column kept in step. A
prefix the classifier does not know lands in *Other services* under its first
token; nothing the book prices is ever left out of the catalog.

### 12.5 The page

`/estimate` in the same React app, outside the console shell and outside
sign-in, in the shape of the AWS and Azure pricing calculators (founder,
2026-09-27: *"make it proper same as AWS, Azure etc, the product families and
choosing user friendly ways"*) — three parts, left to right:

**The service catalogue.** Product families down the left — Compute, Storage,
Networking, Databases, Containers, Platform plans, and Other services last —
each a card headed by a glyph drawn in CSS from the accent tokens (server
units, a disk, three nodes, a cylinder, a 2×2 of containers, a ring; no icon
library) and a one-line description of the family, then its services: a
friendly name (*Elastic Cloud Server*, *RDS for MySQL*, *NAT gateway*), a
one-line description, the cheapest monthly figure
the server priced for one unit (*from 11.676 OMR / month*, *per GB* where the
unit is a gigabyte) and a **Configure** button. A search box narrows the list
by name, description, family or option. No SKU is a label anywhere on this
page. Only what the published books price appears: a family with nothing
priced is not shown, and a companion storage service (`rds-storage`,
`dds-storage`, `gaussdb-storage`) is folded into the engines that ask for it,
listed on its own only when none of them is published.

**The configurator.** Choosing a service opens a modal (the console's `Modal`,
`FormRow` and `Field`; never a form stacked on the page) in which every choice
is a dropdown or a number and none is a SKU:

| Service | Asks |
|---|---|
| Elastic Cloud Server | family (general purpose / compute-optimised / memory-optimised) → size, picked from **chips** — one per size, the shape as labelled numbers (**4** vCPU · **16** GB) with its monthly figure under it, the chosen one filled with the accent → servers → usage (*Always on 730 h*, *Business hours 176 h*, *Custom hours*) → an attached disk (media + GB per server) → an Elastic IP per server with its bandwidth. One form, several lines: server, disk, address, bandwidth |
| RDS for MySQL / PostgreSQL, MongoDB, GaussDB | deployment (single node / primary + standby) → size with vCPU and GB → storage GB per database (the companion storage SKU of the same deployment) → databases → usage |
| Block storage, Backup, Images | media where there is a choice, GB, quantity, usage |
| Elastic IP | addresses, bandwidth per address, usage. NAT gateway and CCE cluster: a size dropdown (*Small … Extra large*, *Up to 50 / 100 / 200 nodes*), quantity, usage |
| Load balancer, VPC, VPC endpoint, DNS, WAF, Auto Scaling | quantity and usage |
| Kubernetes capacity | vCPU, GiB, persistent GB, usage — a line per non-zero meter |
| Platform plans | the plan with its shape and monthly price, months (1–12), Organizations |
| anything unclassified | the option (its description, or its SKU), quantity, usage |

The form shows the lines it is about to add — label, the SKU as a small mono
hint, *quantity × hours* — and refuses in the server's words (*"quantity must
be more than 0"*, *"hours must be more than 0 and at most 744"*) before the
server has to. The **region** selector sits above both columns and applies to
every item. The catalogue is BUILT from the facts the API states per entry
(§12.3); the browser never parses a SKU, so a new prefix is priceable through
the generic form before anyone has taught the page about it.

**The estimate.** First the two figures a prospect came for, in large type:
**per month** and **12 months**, tax included, as the server returned them.
Under them the estimate **by product family** — a gauge (a CSS conic ring)
of the largest family's share, a stacked bar with one segment per family in
proportion, and a legend with each family's figure and percentage, in the
chart palette's colour for that family (colour follows the family, never its
rank). Then the items grouped by service (*Compute › Elastic Cloud Server*),
each with its one-line summary (*2 × Compute-optimised · 8 vCPU · 16 GB ·
business hours*), what its lines came to — the sum of the server's own line
amounts, per month, or *for the term* when a plan runs several months — its
lines on request, **Edit** (re-opens the configurator with the item's values)
and **Remove**; then subtotal, tax on its own line and the term when it
differs from the month; then the unchanged **Share estimate** and **Send me
this estimate**. Empty, it says what to do: *Choose a service on the left to
start an estimate.* A footer names the price book and its date beside the
list-price notice.

`/estimate?embed=1` drops the page header and posts its height to the parent
on every change (`{type: 'openova-estimate-height', height}`), for the
marketplace or a partner site to frame. Framing is allowed only for the
configured origins: the page answers `Content-Security-Policy: frame-ancestors
'self' <origins>` and every other path, the console included, keeps
`X-Frame-Options: DENY`.

Configure → **Price books** carries the `Public` toggle per cloud book — a
platform book reads "with the list" instead, because the plans and
pay-per-use cards are published alongside the cloud book and never on their
own — beside a **Public catalog preview** link to `/estimate`. Configure →
**Leads** is the read-only list (received, address, per month, per year, what
they priced, region, link) under `customers.manage`.

The page is mounted ABOVE the session provider in `src/App.tsx`: `/estimate`
and `/estimate/{id}` render outside the console tree, so a visitor's browser
makes no `/auth/me` call at all and the sidebar cannot appear. The model
(`src/panels/estimate/model.ts`) holds the catalogue, the configurator's
choices and the lines they become, and the request the items make — never
money arithmetic: a total computed in the browser would be the second pricing
path §12.2 forbids, so every figure on the page comes from `?preview=1`, and
the one figure the model adds is an exact sum of the server's line amounts
(six-decimal integers, no float) so an item can show what its lines came to.

### 12.6 Tests

`internal/rating/estimate_test.go` — the estimate line equals the rated usage
line for the same SKU, quantity and hours (8-decimal rate, fractional hours),
the totals equal `Totals`, plan months, `monthly == total` for a one-month
estimate, `yearly == 12 × monthly`, and every refusal names its line.
`internal/store/estimates_integration_test.go` — the flag and the designation
move together, only one public book (store check **and** unique index), never
a platform book, the resolver's two paths, `updated_at` following header and
items, the estimate round-trip with its 30-day validity, the lead flag, and
the region fallback with and without `capacity_regions`.
`internal/api/public_calculator_test.go` — the token bucket's budget, refill
and `Retry-After`; the trusted forwarded hop; every line-validation message;
the framing and origin rules. `internal/api/publiccatalog_test.go` — the
classifier over one SKU of every shape in every family and an unknown prefix,
the size table (large = 2 … 24xlarge = 96, memory = vCPU × ratio), the wire
shape of the facts, and the whole published National Cloud list: nothing in
Other services, a shape on every instance SKU, a deployment on every database
SKU, 22 services. `internal/api/public_calculator_integration_test.go`
— the catalog carries only the public book (the negotiated clone's rate is not
in the body), estimate math equals invoice math to the digit, the discount
control, plans and pay-per-use lines, the refusals, the 30-day validity, the
shareable link, leads and their permission, the `429`, CORS and preflight, and
that no public route ever reads or sets the session cookie.
`ui/src/panels/estimate/model.test.ts` — the catalogue: families in product
order, companion storage folded into its engines, the cheapest figure per
service, search; the configurator: friendly first choices and sizes smallest
first, a server with a disk and an Elastic IP becoming four lines with the
quantities multiplied out per server, a database becoming its size plus the
storage of the same deployment, every other kind, every refusal worded as the
server words it; the estimate: a plan line carries months and never hours
(and an SKU line the reverse, which is what the API refuses), the priced
lines read back by position and summed exactly, a stale answer pricing
nothing. `ui/src/pages/Estimate.test.ts` — the embed predicate, the height
message and the share link. `ui/src/pages/EstimatePublic.render.test.tsx` —
the page renders the catalogue by family with no SKU as a label, the empty
estimate that says what to do, the tax line and the price-book footer with no
console shell and no sign-out, drops its header under `?embed=1`, and shows a
shared estimate read-only named from the catalog.
`ui/src/panels/estimate/Breakdown.render.test.tsx` — the per-family breakdown:
one bar segment per family as wide as its share in the family's colour, the
legend's figures and percentages, the gauge ring and its label, nothing until
there is something to show.
`ui/src/pages/EstimatePublic.dom.test.tsx` — the page walked in a browser
document (`happy-dom`): open the Elastic Cloud Server configurator, choose
family, size, servers, usage and a disk, add it, read the grouped item, its
lines and the server's figures; Edit re-opens the form with the item's values
and saves in place; Remove returns the empty state; a database asks for
deployment, size and storage and a plan for months, grouped under their own
headings.
## 13. Partners — resellers and agents (founder direction 2026-09-11)

A Sovereign does not only sell direct. It sells **through** partners: a
reseller that buys capacity at a wholesale price and bills its own customers,
and an agent that introduces customers we bill ourselves and earns a
commission. Both were expressible only as "another customer with a discount",
which cannot say what a partner actually is — a party that owes us money for
somebody else's usage, or that we owe money to.

### 13.1 The waterfall — one list price, two independent steps

The whole model is three lines, and everything below follows from them:

    list  −  customer discounts  →  CUSTOMER NET   what the end customer pays
    list  −  partner tier        →  PARTNER BUY    what the partner pays us
                                    MARGIN = customer net − partner buy

**There is one list price per SKU** — the Sovereign's list book, assigned to
the source as always (§2). The two reductions off it are **independent**: a
customer's negotiated discount does not change what the partner pays us, and
a partner's tier does not change what the customer is billed. **Margin is
derived per line and never entered.** There is no markup typed per SKU
anywhere in the product, because a typed markup is a second price that drifts
from the first the moment either side moves.

Both steps run through **the same discount engine** — `rating.ApplyDiscounts`
and its per-meter sibling `rating.DiscountBySKU`, under the operator's
combination rule (§2.11). A tier discount IS a discount: a row of the
`discounts` table with `tier_id` set, `customer_id` NULL and `kind =
percent`. Most-specific, highest, stack and compound decide two tier
percentages exactly as they decide two customer percentages, and the table in
§2.11 is the table for a tier. There is no second pricing path to keep in
step with the first.

Worked, to the decimal, and pinned by
`TestIntegrationPartnerWaterfallResellAndAgent`:

| | figure |
|---|---|
| list (1 unit at 100) | **100.000000** |
| customer discount 10 % | −10.000000 |
| **customer net** | **90.000000** |
| tier discount 30 % off list | −30.000000 |
| **partner buy** | **70.000000** |
| **margin** (net − buy) | **20.000000** |

Tax is charged on what the customer pays, as everywhere else: 5 % of 90 is
4.500000 and the invoice total is 94.500000.

### 13.2 The two billing models

`partners.bill_to` selects one, and it is a value in the rating run
(`billingModel`), not a conditional sprinkled through it. Both are
first-class; neither is a special case of the other.

**`partner` — RESELL.** The partner is invoiced a **wholesale statement**: every
one of its customers' lines at list, less the tier, grouped by end customer.
Its customers are rated at the partner's **derived retail book** (§13.3) for
informational showback — they are the partner's customers to bill. The
wholesale statement is a real invoice on the partner's account: issued,
numbered, due on terms, collected like any other.

**`customer` — AGENT.** We invoice the end customer ourselves, at **our own
books** — nothing about the bill changes because an agent introduced it. The
partner is credited a **commission statement**: one line per end customer,
`customer net − partner buy`, or `commission_pct × customer net` when the
partner has no tier. Issuing it posts a ledger **credit** of kind
`commission` on the partner's account: money we owe, so the balance reads in
credit. Nothing is collected on it.

**One run produces both.** `POST /statements/run` rates every customer as
before — a partner's customer additionally carrying its per-line waterfall —
and then writes each affected partner's own statement from the lines the
customer pass just froze. A partner's statement is therefore always
reconcilable to its customers' statements, line for line, and a customer
whose period is already issued still contributes to it.

### 13.3 A partner is a PARTY — it reuses the customer ledger

A partner owes money, pays it, gets credit notes, is chased by collections
and can be suspended. All of that already exists for a customer, and
duplicating it for a partner would mean two ledgers that must agree.

So each partner owns one `customers` row flagged `party_kind = 'partner'`
(`partners.party_customer_id`), created in the same transaction as the
partner and billed `postpaid` by `transfer`. The partner's balance, invoices,
payments, allocations, credit notes and aging are the ones that row already
has — **zero new ledger code**. `GET /partners/{id}/account` is the customer
account handler pointed at the party.

A party row is not a customer: `ListCustomers` and the status counts exclude
it, the rating run never rates it as one, and it can never be assigned to a
partner itself. `customers.partner_id` assigns an END customer to a partner —
one partner per customer, nullable, and clearing it makes the customer direct
again.

### 13.4 The derived retail book

Under resell the partner sets its own prices, and it must be able to do that
without hand-maintaining a rate card that has to track ours. So it states a
**rule**, and the book is **materialised from it**:

    partner_retail_rules(partner_id, base ∈ {list, buy}, markup_pct, overrides[])

Per SKU: `buy = list − tier` (through the combination engine),
`base = list | buy`, `retail = base × (1 + markup)`. The markup is the most
specific override that matches — `sku`, then `service` (the SKU's first
segment: `ecs`, `evs`, `plan`, `k8s`), then the rule's default — the same
"most specific wins" the discount engine uses.

The result is a **real `price_books` row** owned by the partner
(`partner_id`, `derived_from_rule`, `derived_from_book_id`), one per list
book its customers are priced by, so every reader that knows a price book —
rating, coverage, export — reads it unchanged. It is **read-only in the
editor**: an item write answers 409 naming what to change instead. It is
re-derived on a **list change, a tier change, a rule change, a billing-model
change and a customer assignment**, and it is removed when the partner
becomes an agent or loses its rule.

A retail price **below the partner's own buy price** is reported, in the API
response and on the console, as a `below_buy` line — never refused. Selling
at a loss is the partner's decision to make; hiding it from them is not ours.

    base = buy (70) + 5 %  → 73.50000000, no warning
    base = list (100) + 5 % → 105.00000000
    base = buy (70) − 10 % → 63.00000000, below the buy price of 70 → warned

### 13.5 The partner scope

A third scope kind joins `sovereign` and `customer:<id>`: **`partner:<id>`**.
A binding there **expands**, with the session and never stored, to the
customers assigned to that partner plus the partner's own party — so a
partner principal reads its customers' explorer, resources, statements and
accounts through the surfaces that already exist. A customer assigned to or
taken from a partner takes effect at the principal's next request.

**One predicate.** Every scoped read resolves its customers through
`store.Scope.Confine(customerID)` and filters on `customer_id = ANY(<that
set>)`. A customer principal is the one-element case of what a partner does
with several; `nil` is the operator's unfiltered read and can mean nothing
else. A customer the caller named is INTERSECTED with the scope, never
replaced by it — so a partner opening one of its own customers sees that
customer alone, and one naming a customer outside its scope is told not
found rather than quietly handed its own rows.

**The cost surfaces reach a partner.** `GET /cost/explore`,
`/cost/summary`, `/cost/export.csv`, `/cost/dimensions`, `/resources`,
`/resources.csv`, `/anomalies`, `/recommendations` and `/overview` are
cross-customer routes, guarded by `requireCrossCustomer`: a Sovereign
principal passes, and so does a partner principal holding `metering.read` at
its partner scope — the store confines every query underneath to that
partner's customers. So a reseller groups, filters, compares, forecasts and
exports ACROSS its customers exactly as the operator does, with `group_by=customer`
listing its own and no others; `/views` (saved explorer states) belongs to the
signed-in email and needs no scope at all. A customer principal is still
refused these routes (403): its lens is `/customers/{id}/…`.

What a partner does NOT get from `/cost/summary` is the Sovereign's own
counts — how many customers this Sovereign has (`customers`) and how its
sources are doing (`sources`) are the operator's picture, so both come back
empty; the cost blocks, the statements and the live-resource count are its
customers'.

Two roles, bound at that scope:

| Role | Permissions |
|---|---|
| `partner-owner` | `metering.read`, `account.topup`, `partner.self.manage` — reads its customers and its own account, edits its retail rule, manages its own users, tops up its account |
| `partner-viewer` | `metering.read` |

and two permissions join the nine:

| Permission | Grants |
|---|---|
| `partners.manage` | Create and edit partners, tiers and their discounts; assign a customer to a partner; set any partner's retail rule. Sovereign-only (`sovereign-admin`, `billing-operator`). Implies `partner.self.manage` on every partner. |
| `partner.self.manage` | The partner-scoped subset an owner holds on its OWN partner: its retail rule and its users. |

**What a partner never sees**: another partner, another partner's customers
or margin (a filter naming one returns an empty document, a path naming one a
404), the provider's list books (403 — it reads its own retail book instead),
the tier catalogue, the Sovereign-wide customer and source counts, and the
provider's own configuration pages. **What a customer never sees**: the partner
directory (403), any partner-scoped route (404), and the buy price or margin
on its own bill — `buy_total`, `margin_total` and the per-line `buy_amount`,
`list_amount` and `list_unit_price` are stripped for any principal that is
neither Sovereign nor bound to that partner. The partner it buys through
stays named on its own customer record: that is its own commercial
relationship, not a secret.

### 13.6 The API

| Route | Permission |
|---|---|
| `GET /api/v1/partners` | `metering.read` (sovereign) — a partner principal gets its own only; a customer principal 403 |
| `POST /api/v1/partners` | `partners.manage` — creates the partner AND its party, and grants the contact `partner-owner` |
| `GET /api/v1/partners/{id}` | `metering.read` (partner) |
| `PATCH /api/v1/partners/{id}` | `partners.manage` — a tier or model change re-derives the retail books |
| `DELETE /api/v1/partners/{id}` | `partners.manage` — 409 naming what still depends on it (§13.9) |
| `GET /api/v1/partners/tiers` | `metering.read` (sovereign) |
| `POST /api/v1/partners/tiers` | `partners.manage` |
| `PUT /api/v1/partners/tiers/{id}/discounts` | `partners.manage` — replaces the set; re-derives every partner on the tier |
| `DELETE /api/v1/partners/tiers/{id}` | `partners.manage` — 409 naming the partners still on it (§13.9) |
| `PUT /api/v1/partners/{id}/retail-rule` | `partner.self.manage` (partner) — re-derives; the response carries the books and the below-buy lines |
| `GET /api/v1/partners/{id}/retail-book` | `metering.read` (partner) |
| `GET /api/v1/partners/{id}/customers` | `metering.read` (partner) |
| `GET /api/v1/partners/{id}/statements` | `metering.read` (partner) — its wholesale / commission statements |
| `GET /api/v1/partners/{id}/margin?period=` | `metering.read` (partner) — per customer per service: net, buy, margin, margin % |
| `GET /api/v1/partners/{id}/account` | `metering.read` (partner) — the party's ledger |
| `GET /api/v1/partners/{id}/users` | `metering.read` (partner) |
| `POST /api/v1/partners/{id}/users` · `DELETE …/users/{email}` | `partner.self.manage` (partner) |
| `PATCH /api/v1/customers/{id}` (`partner_id`) | `partners.manage` — never `customers.manage` alone, and never the customer itself |
| `GET /api/v1/cost/explore` · `cost/summary` · `cost/export.csv` · `cost/dimensions` · `resources` · `resources.csv` · `anomalies` · `recommendations` · `overview` | `metering.read` at the Sovereign OR at a partner — the cross-customer read (§13.5). A partner's answer covers its customers and nothing else; a customer principal is 403 |

Every write is audited: `partner.create`, `partner.update`, `partner.delete`,
`partner.tier` (`op` = `create` | `discounts` | `delete`),
`partner.retail_rule`, and `access.binding` for the partner-scoped grants.

Statement documents gain `partner_id`, `party_kind`, `statement_kind`
(`customer` | `wholesale` | `commission`), `buy_total` and `margin_total`;
rated lines gain `end_customer_id`, `list_unit_price`, `list_amount`,
`buy_amount` and `net_amount`. Every key is additive — a reader written
before partners existed is unchanged, and a direct customer's statement
carries none of them.

### 13.7 The console

**Configure → Partners** lists every partner with its tier, billing model,
customer count and account balance; opens one for its customers, its
statements, its margin, its retail rule (with the derived book preview and
the below-buy warnings) and its users; and creates and edits both partners
and tiers, tier discounts included. A tier row carries **Delete**, and the
partner page **Suspend** / **Resume** and **Delete**, for `partners.manage`
only; each asks first with the consequence spelled out, and a refusal is shown
in that dialog in the server's own words (§13.9). The customer page gains a
**Partner** block: which partner this customer buys through, and the
assignment.

The **partner lens** (`/partner/…`) is the third lens beside the Sovereign's
and the customer's. When the caller's bindings are partner-scoped the menu
shows **Analyse** — My customers, and then the operator's own **Cost
explorer**, **Resources**, **Anomalies** and **Recommendations** over the
partner's customers — **Bill** (its customers' statements and its own
wholesale or commission statements), **Account** (its party), **Margin** and
**Users**, and nothing else. Those are the same components the operator
opens, on the same Sovereign-wide documents: what a lens carries is
`crossCustomer` — this lens spans more than one customer, so the `customer`
dimension is offered and the Customer column drawn — separately from
`operator`, which alone opens the provider's price books and a customer's
configuration. Every link a partner follows stays inside `/partner`. The
statement view shows the partner block — buy total, margin, margin % — to
Sovereign roles and partner roles only.

### 13.8 Tests

`internal/rating/partners_test.go` pins the engine: `DiscountBySKU` allocates
exactly the total `ApplyDiscounts` reports, per meter, under all four
combination rules; a tier obeys that same table (most-specific 20, highest
30, stack 50, compound 44 on one 100 line); the derived book's 73.5 / 105 /
63-with-a-warning; the override precedence; and that a split of a figure
across lines sums back to it exactly.
`internal/store/partners_integration_test.go` walks the waterfall against
Postgres: 100 → net 90 / buy 70 / margin 20 on the customer statement and its
line, the resell wholesale statement summing at 70 with the lines grouped by
end customer, the agent commission of 20 posted as a ledger credit that takes
the partner's balance to −20, the margin report, the derived book re-derived
on a list change (200 − 30 % + 5 % = 147) and removed when the partner
becomes an agent, the scope expansion, and that a tier discount never reaches
a customer's list or bill.
`internal/api/partners_integration_test.go` proves the routes: the documents
the console reads, the retail-rule response with its below-buy lines, the 409
on editing a derived book, a partner owner reading its own customer (200) and
another partner's (404), 403 on the provider books and the tier catalogue,
403 on every Sovereign write, a partner-viewer refused its own retail rule, a
revoked partner user out at the next request, and a customer principal
refused the partner directory with the buy price and margin stripped from its
own statement.

The cost surfaces have their own pair, on a deliberately uneven ledger — One's
customers cost 10 and 20, Two's 40, a direct customer 80, so 30 is reachable
only by seeing exactly One's two.
`internal/store/partner_cost_integration_test.go` pins the store: the partner
scope totals its own two customers and lists only them under
`group_by=customer`; a filter naming another partner's customer returns
nothing and a path naming it returns not found; naming one of its OWN returns
that one alone; the operator still sees all five and a customer principal
still only itself; and resources, the daily series and the recommendation
inputs are confined by the same predicate.
`internal/api/partner_explore_integration_test.go` walks it through HTTP: a
partner session 200 on `/cost/explore` with only its customers in the
group-by and its exact total, an empty document for a foreign `customer`
filter, 404 on a foreign path, a CSV export carrying its customers and no
others, a summary with its costs but none of the Sovereign's counts, its two
resources, a saved view of its own — with the operator's own explorer and
counts unchanged and a customer principal still 403.
`ui/src/pages/PartnerAnalyse.render.test.tsx` renders the partner lens's
explorer and resource list (the Customer group-by offered, its customers on
the page, every link inside `/partner`, no price-book link);
`ui/src/layout/Shell.test.ts` and `ui/src/lib/scope.test.ts` pin the menu and
the lens's paths.

### 13.9 Deleting a tier, deleting a partner (#6936)

Partners shipped with create and edit and no delete: a tier made by typo, or
a probe partner, stayed in every picker until somebody removed the row with
`psql`. Both can now be deleted — and both are refused while anything would
be left hanging, **with a sentence that names what is in the way**, because
every foreign key here was written to clear or cascade quietly, and quietly is
the wrong answer for a price.

**A tier** goes together with its discounts, which exist only to make it, in
one transaction. It is refused while any partner is on it:

    tier Gold sets the buy price of 2 partners (Other Co, Resell Co); move
    them to another tier, or clear their tier, before deleting it

`partners.tier_id` is `ON DELETE SET NULL`, so without the refusal those
partners would start buying at list from the next run — a price change nobody
made. Deleting an unused tier moves no buy price, so nothing is re-derived.

**A partner** goes together with what exists only for it — its retail rule,
its derived retail books, its partner-scoped users and its party (§13.3), and
with the party any DRAFT statement on it — in one transaction. It is refused
while any of these holds, and the answer lists every one that does:

| Refused while | Why | What the person does |
|---|---|---|
| end customers still buy through it | `customers.partner_id` clears itself, so they would turn direct — priced and billed by us — without anybody deciding that | make them direct, or assign them to another partner |
| a statement past draft names it: its own wholesale or commission statement, or a customer statement rated through it | the first is an invoice somebody received; the second carries its buy price and margin and is the only record of them — `statements.partner_id` would clear itself and the margin report would have nothing left to read | nothing undoes this: **suspend** the partner |
| its account holds ledger entries | the party row IS the partner's ledger (§13.3); deleting it cascades the payments, top-ups and commission credits on it | nothing undoes this: **suspend** the partner |
| one of its derived retail books is assigned to a source | the source would be left priced by nothing | assign that source another price book |

Names are spelled out up to five and counted after that. A draft is not a
record: the party's drafts go with it, and a customer's draft that named the
partner stops naming it and is re-rated as direct by the next run.

The partner's party cannot be deleted as a customer either:
`DELETE /customers/{party}` answers 409 *"that account belongs to a partner;
delete the partner, not its account"*. That sentence comes from
`mapDeleteErr` (`store/dberr.go`): on a DELETE a foreign-key violation means
"still referred to", which `mapErr` classifies as not-found — and the API then
answers 404 for a row that is right there. The three deletes here go through
it, so a reference their own checks did not count still answers 409, in a
sentence, and never 404.

The tier row, the partner row and the derived books are locked before their
dependants are counted, so an assignment racing the delete waits and is then
told the tier or partner does not exist, rather than slipping in between the
count and the delete.

`internal/api/partners_delete_integration_test.go` walks every refusal through
HTTP — one blocking condition per test, each also asserting that the OTHER
conditions are not named — then the delete going through once the condition
is cleared, with what is left in the database; 404 for an unknown and for a
malformed id; 403 naming `partners.manage` for a finance-viewer, a partner
owner and a customer owner; and the `partner.delete` / `partner.tier` audit
rows. `internal/store/partners_integration_test.go` pins the five-name cap and
that a delete takes nothing of another partner's.
`ui/src/pages/Partners.render.test.tsx` renders the controls for a manager and
their absence for a read-only role, both dialogs, and the refusal inside them.
---

**Renaming a tier** is `PATCH /partners/tiers/{id} {name?, description?}` (a
blank field is left as it was). A tier's discounts are keyed by its id, so a
rename moves no price and re-derives nothing. The console's Rename had no route
to call before this and POSTed the create, which made a second tier under the
new name and left the old one where it was.

**Re-derivation never deletes a book something is priced from.** A derived
retail book may be assigned to a source. Once the partner's last customer on
its list book goes direct the book is no longer derivable, and the
re-derivation — which runs AFTER the change that caused it has committed —
used to try to delete it, hit the source's foreign key, and answer 404 for a
PATCH that had been saved. Such a book is kept; the first re-derivation after
the source moves to another book takes it away.

**The two lists reload together.** A partner's row names its tier and a tier's
row counts its partners, so a change to either reloads both; a renamed tier
used to keep its old name on every partner's row until the page was reloaded.

## 14. Documents — the invoice the customer actually receives (EPIC #6867)

Everything above settles what a customer owes. This settles what they are
*handed*: a **PDF**. An invoice that exists only as JSON and a CSV is not an
invoice anyone can file, forward to their accountant, or attach to a payment
run, and a quote that cannot be sent as a document is not a quote.

**A separate service, not a package.** `products/chargeback/docrender` is its
own Go module, its own image and an optional sub-chart of `bp-chargeback`
(`docrender.enabled`, off by default). The split is deliberate on three
counts. Document layout is a different problem from rating — fonts, page
breaks, column metrics — and mixing it into the billing binary would put a
typesetting dependency behind every statement run. A renderer is a **pure
function** of the document it is given, so it can be stateless, hold no
credentials, reach nothing, and be restarted or scaled without a thought. And
the four document kinds are wanted by more than the invoice route: a quote
today, an e-invoice attachment's human-readable rendition next.

**No headless browser.** The PDF is drawn directly from the document JSON
with `github.com/go-pdf/fpdf`, a pure-Go library with real font metrics, so
column widths, wrapped cells and page breaks are measured rather than
guessed, the output carries a genuine text layer, and the runtime image is a
single static binary on distroless — no Chromium, no font directory, no
`/tmp` spool. An HTML rendition of the same document is served from
`html/template` files for the console to show inline.

**Money crosses the wire as decimal STRINGS.** `internal/docs` passes the
ledger's own digits through untouched — it never parses an amount, so it
cannot round or re-scale one — and the renderer formats them at the
**currency's minor unit**: three decimals for OMR and the other dinars, two
for the rest, rounded once, half away from zero. A value that has been
through a float is refused with 400 rather than silently reinterpreted, on
the same reasoning as §8.6: the arithmetic stays exact and only the final
rendering rounds.

**Which document it is follows the statement.** One that has been issued
carries an invoice number and renders as a *Tax Invoice*; a draft, or one the
operator's external billing system numbers (§8.10), has no number of ours to
print and renders as a *Statement* of the period. The seller block comes from
the statement's own **tax snapshot** (§9.4) when it has one — an operator who
renames the Sovereign must not silently rewrite a document the customer is
already holding — and only a draft falls back to the live billing settings.

**The route.** `GET /api/v1/statements/{id}.pdf`, alongside the existing
`.csv`. It is the same handler and the same scope-filtered store read as
fetching the statement, so the permission to download the document is exactly
the permission to read the statement it is made of — a customer downloads its
own invoices and gets 404 on anyone else's. With no renderer configured the
route answers **503 "document renderer not configured"** and every other
surface is untouched: an operator reading that response is told which of "not
turned on" and "broken" they are looking at.

**In-cluster only.** The renderer has no external door at all — ClusterIP,
no HTTPRoute, no Ingress, and the chart refuses any other Service type. A
default-deny NetworkPolicy admits the chargeback pods on the service port and
nothing else, and allows egress to kube-dns and nothing else; it makes no
outbound call, so there is nothing further to allow. An optional
`X-Render-Token` shared secret sits on top of that as defence in depth, never
as the perimeter. `chart/tests/kyverno-policies.sh` applies the platform's
own admission baseline at its Enforce actions and requires zero failures.

**The contract between the two modules is a committed document.** They are
separate Go modules and cannot import each other, so
`docrender/testdata/bss-invoice.json` is written by the BSS mapper's test and
rendered by the renderer's — a field renamed on either side fails one of the
two suites, rather than surfacing as a 400 on a customer's download months
later.

## 15. Contracts and commercial terms (founder direction 2026-09-11)

Two things the price books and discounts shipped so far cannot express, and
which every cloud provider sells.

A price book could only say *one rate per SKU*. It could not say "the plan
includes 50 GB of traffic", it could not say "the first 10 TiB at 0.010 and
the rest at 0.006", and it could not say "you committed to ten machines for a
year, so those ten are cheaper". Discounts could not fill the gap: a discount
takes money off a bill, and none of those three is a reduction of money — two
of them change the *quantity* being priced or the *rate per unit*, and all
three belong to an agreement with a start, an end and a signature.

So §15 adds **three rating shapes** on a price-book item and **the contract**
they hang on. The vocabulary is the industry's throughout — AWS free tiers,
tiered S3 pricing and Savings Plans; Azure included quantities, graduated
meters and reservations; Stripe's `graduated` and `volume` tier modes;
Zuora's tiered and volume pricing, minimum commitments and true-ups. Nothing
below is invented, and nothing below is a second pricing path.

### 15.1 Allowances — a quantity the plan includes

An item may carry an **allowance**: N units of that SKU included in every
billing period. Usage up to the allowance rates to **zero**; the excess rates
at the item's price. Plan M including 50 GB of `eip.traffic_gb` and 100 GB of
`object_gib` is two items with two allowances, not a discount and a note.

The allowance is **per billing period and lapses**. It does not carry over
unless the item (or the contract line) says `rollover`, and where it does the
carry-over is **one period deep and does not compound**: what last period did
not use is available this period, and then it is gone. An unbounded bank
would have to be materialised somewhere, and a bank nobody can see on a bill
is worse than no bank at all.

An allowance may come from the **plan** (the price-book item) or from the
**contract** (a `contract_items` row of kind `allowance`). They **add up**: a
negotiated 100 GB on top of a plan's 50 GB is 150 GB. A contract allowance
that silently replaced the plan's would make a customer worse off for having
negotiated.

### 15.2 Volume tiers — bands instead of one rate

An item may carry **tiers** instead of one unit price:

    [{up_to: 10240, price: 0.010}, {up_to: 102400, price: 0.008}, {up_to: null, price: 0.006}]

in **two modes**, and the mode is explicit on the item because the two are
different prices for the same volume:

| mode | what it means | 51,200 units of the ladder above |
|---|---|---|
| `graduated` (the default) | each band rates at **its own** price | 10,240 × 0.010 + 40,960 × 0.008 = **430.080000** |
| `all_units` | the **whole** volume rates at the price of the band the total reaches | 51,200 × 0.008 = **409.600000** |

Both are standard — `graduated` is Stripe's graduated tiers and AWS's tiered
storage; `all_units` is Stripe's volume tiers and Zuora's volume pricing. An
engine that picked one silently would over- or under-bill by 20.48 on that
one line with nothing on the bill to show which it had chosen, so the mode is
a column and the difference is pinned by
`TestGraduatedAndAllUnitsDifferOnTheSameVolume`.

The ladder is **validated, not repaired**: bands must ascend, the unbounded
band must be last, and no band may be priced below zero. Two bands claiming
the same volume have no single answer, and guessing one would be a pricing
bug nobody could see. A ladder that simply stops is completed by carrying its
last price upward — volume above the last bound must not rate at nothing.

### 15.3 Committed use — a quantity bought ahead at a rate

A customer commits to a quantity of a SKU for a term at a discounted rate:
ten `ecs.m7n.2xlarge.8` for twelve months at 30 % off. The **committed
quantity rates at the committed price and the excess at list**, and the
commitment is **consumed per period** — each period offers the whole
committed quantity again.

The commitment covers the **head** of the volume, not the tail: a commitment
is for baseline usage, the part you always have, so it displaces the dearest
band of a ladder rather than the cheapest. Under- and over-consumption are
both pinned by `TestCommitmentUnderAndOver`:

| the month | arithmetic | total |
|---|---|---|
| 5,000 h against 7,440 committed at 0.35 | 5,000 × 0.35 | **1,750.000000** |
| 10,000 h against the same commitment | 7,440 × 0.35 + 2,560 × 0.50 | **3,884.000000** |
| the same 10,000 h at list | 10,000 × 0.50 | 5,000.000000 |

A committed-use line carries either a **committed price** or a **discount
percentage** off list; a commitment at list is refused, because it is not a
commitment. Unused commitment is **not** invoiced by itself — the instrument
for "you will spend at least X" is the minimum commitment of §15.4 or the
spend commitment of §15.3a, both explicit on the bill rather than hidden
inside a rate.

### 15.3a Spend commitment — an amount bought ahead, for a percentage off everything

The third kind of line (founder direction 2026-10-04, looking at the hw307
contract page: *"when I want to commit on something it is showing me SKUs"*
and *"he is getting 50 % discount because he committed to pay 1,000 OMR
every month no matter he is using anything"*). A customer commits to an
**amount per period** — not a quantity of one SKU — and in return gets a
**percentage off every line** of the period. The industry sells it as a
spend commitment (AWS Savings Plans in their per-dollar form, Azure MACC,
GCP spend-based CUDs).

    contract_items(kind = 'spend', amount, discount_pct)   — no sku, no quantity

Two things happen in the engine, and both reuse what already exists:

- **the percentage is a discount.** At rating time the active contract's
  spend line is turned into one `store.Discount` — percent, whole bill,
  **stackable**, owned by the line (`discount_id` = the line's id) — and fed
  through the **same** `ApplyDiscounts` a customer discount takes
  (`rating.SpendDiscount`). It is derived from the contract on every run and
  never stored as a discount row of its own, so it cannot drift from the
  agreement's dates, status or renewal, and the statement shows it beside the
  other discounts as one more applied discount. It is stackable because a
  contractual percentage is not a campaign competing with campaigns: under the
  most-specific and highest rules it is added on top of whatever wins, against
  the untouched base.
- **the amount is a floor.** It is trued up exactly as §15.4's minimum is:
  a period whose net falls below it carries the named `true-up` line. When a
  contract carries both a header minimum and a spend line, **the floor is the
  larger of the two** (`store.Contract.MonthlyFloor`) — two promises of "at
  least this much" do not add up — and the page says which one is in force.

Pinned by `TestSpendCommitmentDiscountsThenTruesUpToTheAmount`, with
spend{1,000, 50 %}:

| list | discount | net | true-up | subtotal |
|---|---|---|---|---|
| 1,400 | 700 | 700 | **300** | **1,000.000000** |
| 2,600 | 1,300 | 1,300 | none | 1,300.000000 |
| 0 | 0 | 0 | **1,000** | **1,000.000000** |

A spend line needs an amount above zero and a percentage from 0 up to, not
including, 100; it names no SKU; a contract carries **at most one** (the
`(contract, kind, sku)` uniqueness, with no SKU on the line). The
`contract_items_kind_check` and `contract_items_sku_check` constraints are
re-stated by the migration to admit it (`MigrationContractSpend`).

### 15.4 The contract, the minimum commitment and the true-up

    contracts(id, customer_id, name, starts_on, ends_on, term_months, auto_renew,
              renewal_notice_days, minimum_commitment, currency, status, signed_at,
              po_reference, notes, renewed_at, renewal_count)
    contract_items(id, contract_id, kind, sku, unit, quantity,
                   committed_price, discount_pct, amount, rollover, notes)

`status` is `draft | active | expired | cancelled`, and only an **active**
contract covering the first day of a period rates that period. A term of N
months from `starts_on` ends the day **before** the anniversary — twelve
months from 2026-01-01 ends 2026-12-31 — so a term never overlaps its own
renewal. Where two active contracts cover the same day, the one that
**started last** is in force: that is the renegotiation.

**The minimum commitment is a monthly floor.** If the period's rated total,
**net of discounts**, falls below it, the statement carries a line:

    true-up   1 period   <shortfall>

named on the invoice and explained, and never a silent adjustment of the
totals. It brings the net subtotal to exactly the minimum, and tax is charged
on that, because a true-up is a charge for the service like any other. The
comparison is against the **net** deliberately: a discount agreed in the same
contract must not be usable to slide under the minimum the contract set.

A statement records the `contract_id` it was rated under, so an issued bill
says which agreement produced its numbers.

### 15.5 SLA credits

`POST /contracts/{id}/sla-credit` issues a credit note against a **named
statement** for an availability breach, with the percentage owed and the
availability actually measured recorded on it. The amount is that percentage
of the statement's total, which is what an availability SLA credits.

It uses **the existing credit-note machinery and adds nothing parallel**: the
same gapless `CN-<year>-<seq>` numbering, the same allocation against the
invoice with the remainder becoming credit on the account, the same
`credit_note` entry on the ledger. The only additions are three columns on
`credit_notes` — `contract_id`, `sla_pct`, `measured_availability` — so the
document says what it answers. A parallel "service credit" table would have
been a second ledger to reconcile.

### 15.6 Renewal

A contract with `auto_renew` renews for another term at its end date: the
same agreement, its window moved forward by `term_months`, `renewal_count`
incremented and `renewed_at` stamped. One without it becomes `expired`.

`renewal_notice_days` before the end date the contract appears in the
**renewals-due list** — `GET /contracts/renewals` and the Contracts page —
which is what an operator acts on. There is **no mailing and no scheduler of
its own**: the decision between renewing and expiring is a step added to the
existing daily collections evaluator (`internal/collections`), which already
walks every open invoice once a day, and it reports `contracts_renewed` and
`contracts_expired` beside its reminders. The step is idempotent — a second
pass on the same day changes nothing — so a restart cannot advance a term
twice.

### 15.7 The order of operations

One waterfall, one engine. Allowances, tiers, commitments and the true-up are
computed inside `internal/rating` and then handed to the **same**
`ApplyDiscounts` / `DiscountBySKU` the rest of the product uses, and to the
**same** partner waterfall (§13):

| | step | where |
|---|---|---|
| 1 | **allowance** — usage up to the included quantity rates to zero | `rating.ApplyTerms` |
| 2 | **tiers** — the remainder priced by the item's bands, or its flat unit price | `rating.ApplyTerms` |
| 3 | **commitment** — the committed head of the volume repriced at the committed rate | `rating.ApplyTerms` |
| 4 | **discounts** — customer discounts, the contract's **spend commitment** percentage (§15.3a, `rating.SpendDiscount`, stackable) and a partner tier, under the combination rule (§2.11) | `rating.ApplyDiscounts` |
| 5 | **true-up** — the shortfall against the monthly floor: the minimum, the spend commitment's amount, or the **larger** of the two | `rating.TrueUp` on `store.Contract.MonthlyFloor` |
| 6 | **tax** — on the net subtotal, the true-up included | `rating.TotalsWithDiscount` |

The order is **not a detail**, and `TestOrderOfOperations` pins it by
computing the plausible alternative beside it:

- *allowance before tiers.* With bands of 1.00 up to 100 units and 0.10
  above, an allowance of 100 against 200 units of usage costs **100.000000**
  under this order — the included quantity resets the ladder. Read the other
  way, where the allowance is free but still holds its place on the ladder,
  the same month costs **10.000000**. A factor of ten between two defensible
  readings; ours is the one the console states.
- *commitment on the head.* The same ladder, 200 units, 100 committed at
  0.50: **60.000000** here, against **150.000000** if the commitment took the
  tail.
- *discounts before the true-up.* A 1,000 minimum against 1,100 of lines and
  a 200 discount gives a **100.000000** true-up and a subtotal of exactly
  1,000. Computed the other way round the period would clear the minimum on
  its gross, and the discount would then take the bill to 900 — under the
  minimum the same contract agreed.

Money is exact throughout (`store.Decimal`, `math/big.Rat`), rounded once at
the edge, as everywhere else in this product.

**The shapes are per SKU per billing period, not per source.** An allowance
of 50 GB is 50 GB of the customer's month however many projects reported it,
so a SKU's whole quantity is rated at once and the amount is allocated back
across its lines in proportion to their quantity, by largest remainder, so
the lines of a SKU sum exactly to the SKU's figure. A line's `unit_price`
becomes the rate it actually paid, so quantity × unit price = amount still
reads across on the invoice. A SKU whose item carries no shape comes back
**byte for byte** — which is every item of every book written before §15.

**The partner waterfall is unchanged and must stay so.** Buy and net are both
derived from the same rated lines, so a tiered or allowance-bearing line
flows through the tier discount exactly as a flat one does. One thing did
have to change: the customer-facing price under `resell` is now applied as a
**ratio** of the book's list rate rather than by re-multiplying quantity ×
retail rate. For a line the price book alone rated the two are identical; for
a line a tier or an allowance reshaped, re-multiplying would throw the shape
away and bill the end customer for volume its plan included.
`TestPartnerMarginIsBuyTimesMarkupOnATieredLine` pins the invariant: on a
51,200-unit graduated line of 430.080000, with a 20 % tier and a retail rule
of buy + 25 %, buy is **344.064000** and margin is **86.016000** — buy ×
markup, exactly, and the customer's line still carries its tier rather than
the 640.000000 a flat rate would have produced.

### 15.8 Permissions

| surface | permission | scope |
|---|---|---|
| create / edit / delete a contract; replace its items, or add / edit / delete **one** line (`POST /contracts/{id}/items`, `PATCH` / `DELETE /contracts/{id}/items/{item}`) | `customers.manage` | Sovereign |
| read contracts, the renewals-due list, the SKUs a customer's books price (`GET /customers/{id}/skus`) | `metering.read` | at the scope — a customer principal reads **its own** contract read-only, a partner principal **its customers'**, a Sovereign principal every one |
| issue an SLA credit | `billing.issue` | Sovereign |
| edit tiers and allowances on a price-book item | `rating.manage` | Sovereign |

A contract outside the caller's scope reads as **404**, not 403, so ids of
other customers' contracts are not confirmed — the same rule as everywhere
else in §10. Every write is audited.

### 15.9 The console

**Configure → Contracts** lists every contract with its customer, term,
monthly minimum, status and renewal date, with the **renewals due** inside
their notice window called out at the top of the page. A contract opens to
its lines as a table with **Edit and Delete on every row** and three add
buttons — *Add committed use*, *Add allowance*, *Add spend commitment* — each
opening a dialog for **one** line (the console primitive of §11.10 / #6946;
the former whole-list "Edit lines" editor is gone, and the founder's
*"instead of CRUD, it says edit line"* with it). In that dialog the **SKU is
chosen, never typed**: a select over `GET /customers/{id}/skus`, the SKUs the
books on this customer's sources price; choosing one fills the unit
read-only, shows the list price, and the committed price or percentage then
shows the unit price it results in, live. Under every time-integrated
quantity — in the table and under the field as it is typed — sits its
**human reading** at the product's 730 h/month convention: `744,000 gb-hour`
reads *≈ 1,019 GB always on*, `7,440 mbps-hour` *≈ 10 Mbps always on*,
`5,952 instance-hour` *≈ 8.2 servers all month*, `744 plan-hour` *≈ 1 plan
all month*, `vcpu-hour` *≈ N vCPU always on*; a unit that is not per hour gets
no reading. The raw figure stays, because it is what the engine uses. The
page's **Monthly floor** KPI names which floor is in force — the minimum, the
spend commitment, or the larger of the two.

The **customer page gains a Contract tab**, so the agreement is where the
customer is rather than only in a directory.

A **statement** shows the true-up line named and explained, and any SLA
credit note beside the reason it was issued for.

The **price-book item editor** gains the tier ladder (mode plus bands) and the
allowance, with **the item's effective price explained in words underneath** —
"Each band rates at its own price: up to 10240 at 0.01 OMR per gb-month,
10240-102400 at 0.008 OMR per gb-month, above 102400 at 0.006 OMR per
gb-month." That sentence is produced by `rating.ExplainItem`, the same
package that does the arithmetic, so the words and the price cannot drift.

### 15.10 What a contract did — the rated periods (founder, 2026-10-04: "the contract page shows no effect")

Until 0.1.60 the contract page showed the agreement and nothing of its
effect: an operator could read that 5,952 instance-hours were committed at
30 % off and a 1,500 OMR floor applied, and not find anywhere which
statements that produced, how much of the committed head each month filled,
how much of each allowance was used, or which month was trued up and by how
much. The statement said what it was rated under; the contract did not say
what it had done.

**`GET /contracts/{id}/periods`** answers that: one row per statement rated
under the contract, newest period first, with the same read permission as
the contract (a customer principal reads its own agreement's periods, a
partner principal its customers', a Sovereign principal every one; a
contract outside the scope is a 404). Each row carries:

| field | what it is |
|---|---|
| `period`, `statement_id`, `invoice_number`, `status` | the statement, its number once issued, and its effective status (overdue included) |
| `subtotal`, `discount_total`, `total`, `net` | the statement's figures; `net` is the subtotal less the true-up — what the usage rated to after the discounts, the figure the floor was compared against |
| `true_up` | the shortfall line the period carried, `0` when it met the floor or there is none |
| `floor` | the floor in force: the figure the period was trued up to when it carried a true-up (the subtotal is that floor exactly, by construction of `rating.TrueUp`), else the contract's floor as it stands; absent when the contract has neither a minimum nor a spend commitment |
| `allowances[]` | per contract allowance line: `included` (the line's quantity), `quantity` (the period's metered total of the SKU), `used` (the smaller of the two) and `excess` (what was metered above the included quantity) |
| `commitments[]` | per committed-use line: `committed`, `delivered` (how much of the head the usage filled, after the contract's own allowance on the same SKU, which comes off first), `shortfall` (what it did not reach — never invoiced by itself, the floor is the instrument for that), `excess` (above the commitment, at list), the line's rate and `amount` (what the SKU rated to) |
| `discounts[]` | every discount that took money off the period, from the breakdown the statement froze, with `from_contract` on the spend commitment's own percentage; a superseded discount did nothing and is left out |

**Derived, not stored.** The per-SKU `Breakdown` a run reports
(`applied_terms`) is not frozen with the statement, and §15.10 adds no table
for it: a second record of what the first already determines would have to
be kept in step with it, and the day the two disagreed nobody could say which
was the bill. `rating.ContractPeriodOf` reads the contract's lines against the
statement's rated lines — the metered quantity of each SKU summed across
sources, since the shapes are per SKU per period (§15.7) — and the true-up
from the named `true-up` line. The figures are the **contract's own share**:
the plan's own allowance, where the price book carries one, sits in front of
the contract's and is the plan's; the page is what the agreement did.
Pinned by `TestContractPeriodsAcrossTwoPeriods` (August under the floor with
a true-up of 250 against a 600 floor, July above it with none) and
`TestContractPeriodWithNoFloorAndACommitmentNotFilled` (900 of 1,500 hours
delivered, 600 short, no floor and no true-up); over the wire by
`TestIntegrationContractPeriodsAPI`.

**The console.** The contract page gains a **Rated periods** card beneath the
lines: a table of period · statement (a link to it) · status · subtotal,
with the discounts it is after · floor · true-up, with the net the true-up
brought to the floor — or, when the floor was met, said so in words rather
than as a zero. Each row opens to its consumption, and the newest period is
open on arrival: every allowance and every commitment as **used / included**
with a thin bar and the share in words, what went above it, what a
commitment did not reach ("5,440 instance-hour committed but not used"),
what the SKU rated to, and the discounts that applied with the spend
commitment marked as the contract's own. Nothing on it is editable — a
period is what a run did. The empty state reads *"No statement has been
rated under this contract yet"*. The showcase's three contracts (§7) are
rated under by the seeder's statement runs, so the card is never blank on a
fresh environment.

## 16. Customer self-service — what a paying customer does without the operator (EPIC #6867)

Everything above is what the operator can do. This is what the **customer**
can do alone, and it is three things: take the invoice away, keep a payment
method on file, and say an invoice is wrong. Each of the three was, until
now, an email to the operator — which is to say, a person's afternoon.

None of the three is a new mechanism. The invoice is the existing document
route (§14); the payment method rides the existing gateway registry
(`internal/settle`); the dispute's credit note is the existing credit note
(§9.3). Anything else would have been a second way to do something this
product already does, and a second way to do money is a way to disagree with
yourself.

**Who may act.** A customer principal acts on its OWN customer, and every
handler proves it the same way: the target is read through the session's
scope before anything else happens, so another customer's id answers **404**
— not a filtered list, and not a 403 that would confirm the id exists. A
partner acts on its customers by the same route, because the scope expands to
them (§13). Reading is `metering.read`; the two customer-side writes —
saving a method and raising a dispute — are **`account.topup`**, the
permission an owner and a billing user hold and a viewer does not, which is
the same permission that lets a customer ask the gateway for a top-up.
Resolving a dispute is the operator's **`billing.collect`**.

### 16.1 Download the invoice

`GET /api/v1/statements/{id}.pdf` (§14) is put in the customer's hands: a
**Download** on the statement view and on every row of its invoice list. The
route is the same handler and the same scope-filtered store read as fetching
the statement, so the permission to download the document is exactly the
permission to read what it is made of.

The response carries `Content-Disposition: attachment; filename="<invoice
number>.pdf"`, so the file lands in the customer's downloads folder already
named after the invoice — filable, forwardable, attachable to a payment run
without being renamed first. The filename is built by `docs.Filename`, which
keeps letters, digits, dash, underscore and dot and maps everything else to a
dash: an invoice number can therefore neither escape its directory nor end
the header and start another one. Both are asserted, on real values, in
`internal/docs`.

### 16.2 A saved payment method

For a customer whose payment method is a **gateway**, `POST
/api/v1/customers/{id}/payment-methods` opens a setup through the gateway
seam. `settle.Gateway` gains the pair `SetupMethod` / `ConfirmMethod`,
added exactly as `VerifyCallback` was: on the interface, with
`ErrMethodSetupNotSupported` as the honest answer from a gateway that has no
such facility — the built-in manual gateway, because a bank transfer and an
internal recharge have no instrument to keep, and a hook that predates the
seam. The Stripe-backed billing hook implements it against the billing
service's own portal session, which is the existing surface on which that
Organization's payer adds, replaces or removes a card.

**The card is never entered here, and never held here.** The payer enters it
on the gateway's page. What this product stores is the display record and
only the display record:

| Stored | Never stored |
|---|---|
| the gateway's name | the card number |
| the gateway's **token id** for the instrument | the security code |
| brand (`visa`), last four digits, expiry month and year | the full expiry-plus-number pair |
| the customer's own label, who added it, when | any gateway secret or API key |

Two of those rules are enforced rather than described. `store.PaymentMethod`
carries the token as `json:"-"`, so it reaches no wire at all: that is how
"an operator may see that a method exists but not its token" holds, by the
type rather than by a redaction each handler has to remember. And the
`last4` column carries `CHECK (last4 ~ '^[0-9]{0,4}$')`, so a gateway
implementation that mistakenly answered with a whole card number could not
record it — the INSERT fails. The audit entries (`payment_method.setup`,
`payment_method.confirm`, `payment_method.remove`) carry the method id, the
gateway and the display triple, and never the token.

`GET /customers/{id}/payment-methods` lists what is on file; `DELETE
/customers/{id}/payment-methods/{mid}` (or `DELETE /payment-methods/{id}`)
takes one off it. Removal keeps the row — who removed what, and when, is part
of the account's history — and **erases the token in the same statement**, so
a removed method cannot be charged even by a bug.

### 16.3 Dispute an invoice

`POST /api/v1/statements/{id}/disputes {reason, lines?}` opens a dispute by
the customer on its own invoice. The statement gains `disputed_at` and
`dispute_reason`, and the dispute itself is a row with a lifecycle — reason,
amount, who raised it and when, and the outcome.

**What is disputed.** With no lines named, it is the invoice's **outstanding
balance** — what is actually being chased. With lines named, it is the share
of the invoice **total** those rated lines represent, computed as an exact
rational over their amounts and rendered at the schema's six decimals, so the
figure agreed here is the figure a credit note later carries. Either way it
is capped at what the invoice can still be credited (total less credit notes
already issued), because an upheld dispute must always be creditable. A draft
is refused — there is no invoice yet — and so is a cancelled invoice, which
nobody collects on. One open dispute per invoice, enforced by a partial
unique index.

**What a dispute does, and does not do.** The disputed amount **stays on the
balance**: a dispute is not a credit and does not move money. What stops is
**collections chasing**, and both readers of the flag say so:

- `GET /collections/aging` still lists the invoice — the operator must see it
  — and marks it `disputed` with its reason. Its amount stays in `total` and
  in the aging buckets and leaves `overdue`; the report gains `disputed` and
  `disputed_invoices` at both the report and the customer-row level, so the
  gap between the buckets and the overdue figure is named rather than
  mysterious. A disputed invoice also stops driving `oldest_days`.
- The daily evaluator (`internal/collections`) passes over it: no reminder
  stage, no escalation, no suspension flowing from it. Its report carries
  `disputed`, the count of invoices it passed over, which is what tells an
  operator why a reminder did not go out.

**Resolving it.** `POST /api/v1/disputes/{id}/resolve {outcome, note}`,
`billing.collect`:

- **upheld** — a credit note is issued for the disputed amount through
  `createCreditNoteTx`, the same function `POST /statements/{id}/credit-notes`
  calls: the same numbering, the same allocation against the invoice, the same
  ledger entry as any other credit note. The balance moves by exactly the
  disputed amount. It runs **inside the transaction that records the
  outcome**, so a dispute can never end up credited but still open, nor
  resolved without the credit the customer was promised — a retry after a
  failure finds the dispute still open and no note issued. In external
  commercial mode the invoice is the billing system's and so is any correction
  to it, so this is refused with 409 — the same refusal §9.3 makes.
- **rejected** — the flag is cleared, nothing is credited, and collections
  resume from the age the invoice then is.

Either way `disputed_at` and `dispute_reason` are cleared in the same
transaction that records the outcome, so the one flag the aging report and
the evaluator read can never be left set behind a resolved dispute. Every
step is audited: `dispute.open`, `dispute.resolve`, and the credit note's own
`statement.credit_note` carrying the dispute id.

### 16.4 The console

The customer lens (`/my/...`) gains **Payment methods** beside Account, and
its statements page is the **Invoices** page: a Download on every row, a
banner naming any invoice under dispute, and a `disputed` marker beside the
status. The payment-methods card shows brand, last four and expiry, offers
`Add a payment method` (which sends the payer to the gateway's own page) and
`Remove`, and says in as many words that the card is held by the payment
provider. A viewer sees what is on file and is offered nothing to change.

On the statement view: **Download PDF** for anyone who may read the invoice,
**Dispute** for a customer that may raise one, and — for an operator with
`billing.collect` while a dispute is open — a **Resolve** control offering
the two outcomes with the consequence of each spelled out. A disputed invoice
carries a banner with the reason, the amount and the sentence that matters:
it stays on the balance and is not chased.

## 17. Tax and e-invoicing (EPIC #6867, founder direction 2026-09-11)

Quoting, tax and the invoice document are OURS to build completely. An
operator running Catalyst BSS in internal mode **is the issuer** as far as its
tax authority is concerned, and the authority asks the ISSUER — not the
operator's billing department — for a compliant, structured, signed and
archived electronic invoice. Omantel's external billing seam (§8.10) is one
configuration of that, not the design.

What existed before this section was a single rate on billing settings, a
per-customer exemption flag and rate override, and a `tax_snapshot` frozen at
issue (§9.4). That is enough for a Sovereign selling one kind of service
inside one country and nothing else. It cannot express a rate that differs by
category, a rate that changes on a date, reverse charge, an exemption
certificate that expires, or several rates on one invoice — and each of those
is an ordinary requirement, not an edge.

**Oman is the FIRST profile, not an assumption baked into the model.** The
rule engine knows about countries, regions, categories and dates; the
e-invoicing seam is an interface with one implementation. A second authority
is a second file.

### 17.1 The rule model

```
tax_rules(id, name, country, region NULL, category, rate, kind,
          note, effective_from, effective_to NULL)
```

- `country` is ISO 3166-1 alpha-2. `region` NULL is the whole country.
- `category` empty is EVERY category; otherwise it names a category of supply.
- `kind` is `standard` | `zero_rated` | `exempt` | `reverse_charge` |
  `out_of_state`. **The kind is not derivable from the rate**: zero-rated and
  exempt are both 0 % and are different lines on a tax return; reverse charge
  is 0 % to this issuer and taxable to the buyer. Every kind but `standard`
  is refused with a non-zero rate.
- `note` is the sentence the invoice must carry when the rule applies — the
  reverse-charge wording, the exemption article, the zero-rating provision.
  It is free text because only the tax authority knows what it must say, and
  validation REFUSES a zero-rated, exempt or reverse-charge line that has
  none: a zero tax line with no explanation is the defect a tax auditor looks
  for first.
- `(country, region, category, effective_from)` is unique. Two rules starting
  on the same day for the same supply is an operator mistake the resolver
  cannot arbitrate, so the schema refuses it.

```
tax_categories(sku, category, note)
```

The tax CATEGORY of a supply, per SKU — so storage and compute can differ.
`sku` is an exact SKU (`k8s.vcpu`) **or a prefix ending in `*`** (`evs.*`),
so a whole family is categorised in one row. An exact row wins; otherwise the
LONGEST matching prefix wins, and a SKU nothing matches is the default
category (empty), which is what a rule with an empty `category` covers.

**The customer** carries its registration country (`tax_country`), an
optional `tax_region`, whether it is a REGISTERED BUSINESS (`tax_business` —
reverse charge applies to a business and never to a consumer, which a
registration number alone cannot say), its `tax_registration_number`, and the
exemption certificate behind the existing `tax_exempt` flag:
`tax_exemption_number`, `tax_exemption_expires_on`, `tax_exemption_scan_ref`.

**The Sovereign** carries `billing_settings.tax_country` beside its existing
legal name, address, registration number and default rate. Without it no
cross-border determination is made at all — a reverse-charge finding against
an unknown seller country would be a guess.

### 17.2 Resolution, in this order

At the LAST DAY OF THE PERIOD (the rule in force when the supply completed
rates the whole period; a mid-period rate change is rated by rating two
periods, never by splitting a line):

1. **The rule table.** The buyer's registration country decides; a buyer with
   no country of its own is treated as domestic. Specificity beats recency: a
   region rule beats a country-wide rule, an exact category beats the
   catch-all, and only among equally specific rules does the latest
   `effective_from` win. A rule whose kind is `reverse_charge` is INVISIBLE
   to this step — see 2.
2. **Reverse charge.** A registered business (`tax_business` AND a
   registration number) in a country that is not the issuer's, with both
   countries known: the line is taxed at zero with kind `reverse_charge` and
   the legally required note. A stored `reverse_charge` rule for that country
   supplies the id and the wording when the operator has authored one;
   otherwise a built-in determination with id `reverse-charge` and a generic
   sentence applies. This is why such a rule is excluded from step 1: without
   that exclusion a CONSUMER in the same country would be invoiced at zero —
   tax the issuer owes and never collected.
3. **The exemption certificate.** Exempt with a certificate that has NOT
   expired: zero, kind `exempt`, note quoting the reason and the certificate
   number. A certificate is valid **THROUGH the day it names** and has lapsed
   the day after — the column is a DATE, an expiry is announced as a day, and
   the comparison is made on the DAY rather than on an instant. **An EXPIRED
   certificate is not an exemption**: the resolved standard rule stands, the
   customer is charged, and an AUDIT LINE records the certificate number, its
   expiry and the date it was measured against. Falling back silently is how
   an issuer quietly carries the liability. The console marks a certificate
   expired at exactly the same boundary, so the badge and the rate an invoice
   is actually charged at can never disagree.
4. **The per-customer rate override** (`customers.tax_rate`) replaces the
   RATE and keeps the rule, with an audit line. It is never applied to a
   zero-rated, exempt or reverse-charge line — a rate on those would
   contradict the determination.

A Sovereign with NO rules and a customer with NO country reach the end of this
list holding the single default rate, which is exactly what every statement
rated before §17 was rated at. That is the regression guarantee, and it is
tested against `TotalsWithDiscount` across a spread of rates and discounts.

### 17.3 The waterfall — one waterfall, now per rule

Tax is still the LAST step: list → commercial terms (§15) → discounts →
true-up → **tax**. What changes is that tax is no longer one multiplication.

Each rated line is placed in a category, each category resolves to a rule, and
each rule taxes its OWN base. The discount is a single figure against the
whole statement and tax must be charged on what the customer actually pays
(#6862), so the discount is APPORTIONED across the rules pro rata by their
gross amounts, by the largest-remainder method. The parts therefore sum to the
discount EXACTLY — never "about" — which makes

```
sum(base) == gross − discount          sum(tax) == the statement's tax
```

identities rather than rounding coincidences. With ONE rule the arithmetic
reduces to exactly what `TotalsWithDiscount` has always done.

The per-rule result is frozen on the statement as `tax_lines`, and each rated
line carries the `tax_category` and `tax_rule_id` it was taxed under — which
is what lets an e-invoice state a tax category and a rate PER LINE. The
statement's single `tax_rate` column carries that rule's rate when one rule
applied, and the EFFECTIVE rate (tax ÷ net subtotal) when several did: the
legacy column cannot hold two rates, and leaving it at one of them, or at
zero, would be a lie. Every surface that can show the summary shows the
summary; the column is for readers written before §17.

### 17.4 What the snapshot freezes

The `tax_snapshot` (§9.4) already froze the rate, the buyer's registration and
exemption, and the seller's identity. It now also freezes:

- `lines` — the per-rule summary, **with the RULE ID of each row**, so "under
  what rule was this line zero-rated" is answerable years later against a
  rules table that has since been edited. Deleting a rule does not touch the
  invoices it rated: the frozen id is a record of what happened, not a foreign
  key that must still resolve.
- `audit` — every determination that was not the plain reading of the rule
  table: an expired certificate, a reverse-charge finding, a rate override.
  The rating run writes it to `statements.tax_audit` and the snapshot copies
  it at issue, so it survives on the draft and on the invoice alike; the run's
  own result carries it too, so the operator is told on the run that silently
  charged an exempt customer.
- `customer_country` / `seller_country` — the two countries the determination
  turned on.
- `customer_exemption_number` / `customer_exemption_expires_on` — the
  certificate as it stood at issue, INCLUDING one that had expired, which is
  the state the audit line explains.

### 17.5 The e-invoicing seam

`internal/einvoice` is one interface and one implementation:

```go
type Profile interface {
	Name() string
	Build(in Input) (Document, error)
	Validate(doc Document) []Problem
	Sign(doc Document) (Signed, error)
	Submit(ctx context.Context, s Signed) (Receipt, error)
}
```

`Input` is the statement plus the two things a statement cannot carry on its
own — who the seller is and who the buyer is beyond a name. `Build` NEVER
computes money: every amount is the decimal string the ledger settled, passed
through. `Validate` returns EVERY problem at once, so one round of fixes
clears them. `Submit` returns a receipt; a profile whose authority has
published no endpoint returns one marked not submitted WITH THE REASON, and
never invents one.

`EINVOICE_PROFILE` selects it. **Empty (the default) is OFF**: no document is
built at issue, the two e-invoice routes answer 404 on every statement, and
nothing about issuing changes.

### 17.6 The Oman profile

**Grounded, and where from.**

- **Format.** Oman's Tax Authority runs its programme as **Fawtara**. The
  notified formats are XML (**UBL 2.1**) per the **PINT OM** specification,
  and PDF/A-3. The document this profile renders is therefore UBL-shaped:
  `cbc`/`cac` element names in the UBL sequence, an `InvoiceLine` per rated
  line with its own `ClassifiedTaxCategory` and `Percent`, and a `TaxTotal`
  with one `TaxSubtotal` per rate. Kinds map onto the UN/CEFACT 5305 category
  codes — `S` standard, `Z` zero-rated, `E` exempt, `AE` reverse charge, `O`
  outside the scope of tax.
- **The QR, and its TLV tags.** The Gulf authorities specify the QR payload as
  a base64 **TLV** stream: a one-byte tag, a one-byte length that is the BYTE
  length of the value (not its character count — an Arabic seller name is
  several bytes per character), then the value's UTF-8 bytes, concatenated
  with no separator. TLV is implemented GENERICALLY (`tlv.go`); the tag table
  is a value the profile supplies. The numbering used is the five-field set
  published by **ZATCA (Saudi Arabia)** in its *Guide to Developed FATOORA
  Compliant QR Code*, which is the numbering the region's implementations
  follow:

  | Tag | Field |
  |---|---|
  | 1 | the seller's legal name |
  | 2 | the seller's VAT registration number |
  | 3 | the invoice's issue timestamp (ISO 8601, UTC) |
  | 4 | the invoice total **including** tax |
  | 5 | the tax total |

  ZATCA's own clearance extension adds tags 6–9 (XML hash, signature,
  public key, authority stamp). They are NOT emitted: they are a Saudi
  clearance artefact and Oman has published no equivalent.

**NOT grounded, and therefore what must be filled in.**

- **Oman's own tag numbering.** The OTA's QR field list is defined in the
  *Peppol Oman Architecture* document (§4 of v1.0.1), which is not published
  openly; secondary sources describe **seven** fields for a B2C simplified
  invoice without naming their tags. This profile emits the five grounded
  fields and keeps the table as the value `omanTags` in `oman.go`. **To
  complete it**: add the two further tags to `omanTags`, add their constants
  beside `TagSellerName`…`TagTaxTotal`, and add their values to the map in
  `omanQRFields`. Nothing else changes — the encoder, the renderer and the
  tests are already generic over the table.
- **The clearance channel.** Oman's model is **five-corner**: an invoice
  reaches the Tax Authority through an **OTA-accredited service provider**
  (ASP) on the Peppol network, and there is no endpoint an issuer posts to
  directly. `Submit` therefore does nothing and returns `not_submitted` with
  that reason in full. **To complete it** when an accredited provider is
  engaged: the provider's own endpoint and its authentication (which varies by
  provider — API key, OAuth 2.0 or mTLS), the Peppol participant identifier of
  both parties and the scheme it is issued under, and the document type
  identifier. All four are CONFIGURATION, not constants: none of them is
  published, and none of them is invented here. `CustomizationID` /
  `ProfileID` likewise name the specification rather than asserting a
  registered Peppol identifier.

**Mandate dates, for context**: Tax Authority Decision No. 189/2026 gives
Fawtara its legal basis; a voluntary pilot began in 2026, and issuing in the
approved electronic format becomes mandatory from 1 April 2027 for annual
supplies above OMR 5 million and from 1 October 2027 below it.

### 17.7 Signing, and the key

The signing key comes from a **mounted Secret**, is parsed once at start-up,
and is held only as a parsed key. `EINVOICE_SIGNER_PATH` names the file
(the literal `EINVOICE_SIGNING_KEY` exists only for a local run where no file
is mounted; the file wins). RSA, ECDSA and Ed25519 keys are accepted, in
PKCS#8, PKCS#1 or SEC1 PEM, and the algorithm is named on the document
(`RSA-SHA256`, `ECDSA-SHA256`, `Ed25519`) so a verifier does not have to guess
it. `EINVOICE_SIGNER_ID` names the key on the document so a rotation is
traceable — it is a NAME, never key material.

**The key is never logged, never returned by any endpoint, and never
archived.** What is archived is the document and the **SHA-256 hash of exactly
the bytes that were signed**. "Canonical" here means precisely those bytes:
the ones this renderer produced, hashed, signed and stored. It is not XML
C14N — nothing in this build canonicalises XML — and it does not need to be,
because the archive keeps the exact bytes rather than re-serialising them to
check a signature. The signature cannot cover itself, so the canonical bytes
carry no signature element; the ARCHIVAL copy is the same document with the
signature alongside it.

**No signing key configured is a VALIDATION PROBLEM**, not a surprise at
signing time: the issue is refused with a sentence naming the variable to set.
A Sovereign that believes it is issuing compliant invoices and is not is the
worst of the three outcomes.

### 17.8 The step at issue

The e-invoicing step runs when a profile is configured AND this Sovereign is
the system of record (§8.10 internal — in external mode the operator's billing
system issues the legal invoice, and a second signed copy from us would be a
second invoice).

The order is **build → validate → (issue) → build → sign → archive → submit**.
Validation runs BEFORE the status flips, because refusing afterwards would be
refusing something that already happened: the invoice number is gapless per
year and an issued statement is a document the customer holds. The first build
therefore uses a provisional number and the second, after the flip, the real
one. A validation failure answers **400 with every problem listed** — exactly
as the commercial outbox refuses a malformed export — the statement stays a
draft, the sequence is not spent, and `statement.einvoice.refused` is audited
against the customer.

After the flip a failure (a signing or a storage failure; validation has
already caught the rest) leaves the statement issued and audits
`statement.einvoice.error`; a re-POST of issue repeats the step, exactly as
the settlement request does. Success audits `statement.einvoice` with the
state, the hash, the algorithm and the key id — never the key.

The archive is `einvoice_documents`, one row per statement (a re-issue
REPLACES it rather than piling up copies of the same document): the structured
document, the signed XML, the hash, the signature, the QR payload and the
submission outcome.

### 17.9 The document the customer receives

`internal/docs` (§14) passes the frozen `tax_lines` into the renderer's
document as `tax.summary`, the notes as `tax.notes`, and the e-invoice's QR
payload as `tax.qr_payload`. The renderer draws a **tax summary block by
rate** — rate, what it was charged on, and what it produced — and encodes the
payload into a **QR symbol** it paints module by module
(`docrender/internal/qr`, a dependency-free ISO/IEC 18004 encoder). The HTML
rendition draws the same symbol as an inline SVG. The payload is the ISSUER's:
the renderer only encodes it, and a payload that fits no symbol is an error
rather than a blank square on a customer's invoice.

### 17.10 API

| Route | Gate |
|---|---|
| `GET /api/v1/tax/rules` | `metering.read` |
| `POST /api/v1/tax/rules` · `PUT /api/v1/tax/rules/{id}` · `DELETE /api/v1/tax/rules/{id}` | `settings.manage` |
| `GET /api/v1/tax/categories` | `metering.read` |
| `PUT /api/v1/tax/categories` · `DELETE /api/v1/tax/categories/{sku}` | `settings.manage` |
| `PATCH /api/v1/customers/{id}` — the tax block | `customers.manage` |
| `GET /api/v1/statements/{id}/einvoice` · `GET /api/v1/statements/{id}/einvoice.xml` | follows reading the statement |

Reading a rate is `metering.read` — a rate is not a secret, and every role
that can read a bill can see why it was taxed. Writing one is
`settings.manage`, because a tax rule changes what every future invoice
charges. Every write is audited `tax.rule.*` / `tax.category.*`.

### 17.11 The console

**Configure → Tax** carries the Sovereign's own registration and legal
identity, the rules table (country, region, category, kind, rate, validity,
note) and the categories table (SKU or prefix → category). A **customer's tax
block** carries its country, region, registered-business flag, registration
number and the exemption certificate with its expiry — shown as EXPIRED when
it has lapsed, because that is the whole point of recording the date. **A
statement** shows the tax summary by rate and the e-invoice state: built,
signed, archived, submitted, or not submitted with the reason in full.

### 17.12 Tests

- **Rating** (`internal/rating/tax_test.go`): two rates on one invoice whose
  tax is EXACTLY the sum of the per-rule amounts and whose subtotal is exactly
  the sum of the bases; reverse charge producing a zero line with its note,
  and a CONSUMER in the same country not being reverse-charged; an expired
  certificate falling back with the audit entry naming the certificate, and
  the same certificate still valid exempting; the single-rate regression
  against `TotalsWithDiscount` across five rate/discount combinations; the
  discount apportionment summing exactly over three rules and five awkward
  discounts; rule validity across a rate change.
- **Store** (`tax_integration_test.go`): the rules a console writes are the
  rules a run reads; the summary on the statement and the RULE IDS on the
  snapshot at issue; deleting a rule not changing an issued invoice; a
  customer with no profile keeping the single rate; validation and the
  unique-key conflict; category placement by exact row and longest prefix;
  the archive replacing rather than accumulating.
- **E-invoice** (`internal/einvoice/einvoice_test.go`): the QR TLV DECODED to
  five fields with the right tags (decoded, never compared against a blob);
  the byte-length rule against a multi-byte value; validation catching a
  missing registration number and naming it; a signature verifying against its
  own public key for RSA and ECDSA and FAILING over tampered bytes; the hash
  covering the canonical bytes; the archival copy carrying the signature and
  never key material; `Submit` reporting not submitted with the reason.
- **API** (`einvoice_integration_test.go`): the issue refused with the field
  named and the statement left a draft with the sequence unspent; the happy
  path archiving a signed document whose QR decodes to the issued invoice's
  own total; both read routes; no profile leaving issuing exactly as it was.
- **Renderer** (`docrender/internal/pdf/tax_test.go`,
  `docrender/internal/html/tax_test.go`): the summary as text pulled back out
  of the PDF content stream; the QR as the COUNT OF FILLED RECTANGLES matching
  the encoder's dark-module count, with a document carrying no payload as the
  control; the same in the HTML rendition as one `<rect>` per dark module; the
  committed BSS contract fixture carrying and rendering both.
---

## 18. Finance handover — the journal, the reconciliation and the close (EPIC #6867)

An operator's finance department will not accept a figure it cannot
reconcile or close. Three things answer that, and all three are standard in
every billing system:

1. a **journal** — every financial event of a period as double-entry lines
   against the operator's own account codes, balanced before it is written;
2. a **reconciliation** — the gateway's settlement against what this product
   recorded, in four buckets, correcting nothing;
3. a **period close** — the month stops moving, and what may no longer be
   done to it is enforced rather than agreed.

Nothing here rates, prices or collects. It reads what already happened — the
append-only account ledger of §9, the invoices behind it, the allocations
that applied money to them — and renders it in the vocabulary a general
ledger speaks.

The code: `internal/store/ledgerexport.go` (the schema and the event reads),
`internal/finance` (the pure emitter, the balance assertion and the
settlement matcher — no SQL, no HTTP, no clock) and `internal/api/finance.go`
(the routes).

### 18.1 Which month an event belongs to

Revenue is recognised in the month it was EARNED and cash in the month it
MOVED — the ordinary accrual split. So:

- a row tied to a statement — the invoice, a credit note, a write-off —
  takes the statement's **billing period**: an invoice for August usage
  issued on 2 September is August revenue;
- everything else — a payment, a top-up, an application of account credit, a
  refund, a settlement fee — takes the day the money moved.

Each event's own debit and credit stay together either way, so every period
balances on its own. The expression is `ledgerPeriodExpr`, one CASE in one
query, and it is the only place the rule lives.

### 18.2 The journal

**The account map.** Account codes are DATA, never strings in the emitter:
`account_mappings(key, account_code, description)`, seeded with defaults on
migration and edited with `settings.manage`. The keys are fixed — this
product books to them and to nothing else — and the codes are the operator's:

| Key | Default | What posts to it |
|---|---|---|
| `receivable` | 1100 | what customers owe |
| `cash` | 1000 | money that moved, for a transfer or an internal recharge |
| `gateway_clearing` | 1010 | money a gateway holds between collecting and settling |
| `customer_advances` | 2100 | money held on account: a top-up, and a payment beyond what it settled |
| `tax_payable` | 2200 | tax an invoice owes, one line per rule the invoice froze |
| `revenue` | 4000 | the catch-all revenue account |
| `revenue.<service>` | — | revenue of one service, added by the operator per service |
| `discounts` | 4800 | what discounts took off the list price, as contra revenue |
| `credit_notes` | 4900 | the reduction of an invoice through a credit note |
| `write_offs` | 6100 | a receivable given up on |
| `gateway_fees` | 6200 | what a gateway kept, as reconciliation discovered it |
| `commission` | 6300 | what a partner is owed on a commission statement |

`<service>` is the SKU's first segment — `ecs`, `evs`, `k8s`, `plan` — the
same split every other surface of this product groups by. A service with no
account of its own falls back to `revenue`.

**The event-to-journal table.** One row per event kind; both sides of every
one are emitted together.

| Event | Debit | Credit |
|---|---|---|
| Invoice issued | `receivable` (total), `discounts` (discount total) | `revenue.<service>` (list amount, per service), `tax_payable` (per tax rule) |
| Payment received | `cash` or `gateway_clearing` | `receivable` (what it settled this period), `customer_advances` (the remainder) |
| Top-up | `cash` or `gateway_clearing` | `customer_advances` |
| Account credit applied | `customer_advances` | `receivable` |
| Credit note | `credit_notes` (total) | `receivable` (applied), `customer_advances` (unapplied) |
| Write-off | `write_offs` (total) | `receivable` (applied), `customer_advances` (unapplied) |
| Refund | `receivable`, or `customer_advances` for a refunded top-up | `cash` or `gateway_clearing` |
| Settlement fee | `gateway_fees` | `gateway_clearing` |

Three points that are decisions rather than detail:

- **The discount is a contra line, never apportioned.** An invoice books its
  LIST revenue per service and the whole discount as one debit, because
  `total = list − discount + tax` exactly; spreading the discount across
  services would introduce a rounding remainder into a document whose whole
  purpose is that it balances.
- **A payment splits.** What it settled in its own period credits the
  receivable; what it did not is account credit, and an allocation made in a
  LATER month is that month's `advance_applied` event. That is what keeps
  each period local to itself — and a closed one stable.
- **Multi-rate tax comes from the invoice's own frozen snapshot.** The
  emitter reads `statements.tax_snapshot` for a `rules` (or `lines`) array
  and emits one `tax_payable` line per rule; a snapshot with no such array is
  one rule at the snapshot's rate. Nothing here recomputes tax. When the
  rules do not sum to the tax the invoice froze, the remainder lands on the
  last rule, so the journal balances against the INVOICE rather than against
  the snapshot.

**Traceability.** Every line carries `source_kind` and `source_id` — the
statement, payment, credit note or reconciliation run it came from — plus
the invoice or credit-note number. Any figure in the export is followed back
to the object that produced it in one step.

**The balance rule.** Total debits equal total credits, in every currency and
overall, asserted in code before anything is written. A batch that does not
balance is an **error naming the difference** (`finance.ErrUnbalanced`,
which reads as `store.ErrInvalid` so the API answers 422) and it is never
exported, never stored, and never closes a period. The refusal also names
every account key the map had no code for, because that is almost always the
cause: a key with no code posts nothing, and the batch is short by exactly
that amount.

**Getting it out.** `GET /api/v1/finance/journal?period=YYYY-MM[&format=csv]`
— JSON with the lines, the totals and the balance check, or the CSV a finance
system imports (a fixed header, exact decimal strings, nothing formatted for
a human; the same batch always renders the same bytes).
`POST /api/v1/finance/journal/export {period}` queues it as a **TMF-shaped
document on the commercial outbox** — the same at-least-once lane the bills
leave by (§8.10), so an operator receives the month's journal through the
transport it already configured. The document type is `journal` and the
idempotency key is the period and its close state, so re-exporting an
unchanged period delivers one document.

### 18.3 Gateway settlement reconciliation

A gateway takes money and, days later, pays a batch into the bank with its
own list of what is in it. Finance will not sign off a cash figure until
that list and the ledger agree line for line.

`POST /api/v1/finance/reconciliation[?gateway=&from=&to=]` takes the
settlement either way:

- a **file** — multipart `file`, or a raw `text/csv` body. The header is read
  in any column order and under the aliases real gateway exports use
  (`gateway_reference` / `reference` / `transaction_id`, `amount` /
  `settled_amount`, `currency`, `settled_date` / `value_date`, `fee` /
  `commission`). A row that cannot be read is an error naming the file line:
  a settlement file is a cash document, and half of one reconciled silently
  is worse than none;
- a **fetch** — through `settle.Gateway.Settlements(ctx, from, to)`, added to
  the gateway seam exactly as `VerifyCallback` and `SetupMethod` were, with
  `ErrSettlementsNotSupported` as the default. The built-in manual gateway
  answers that (a transfer settles at the bank), and the operator uploads the
  bank's statement instead.

Each settlement line is matched to a payment by **gateway reference**,
trimmed and case-folded and compared for nothing cleverer than equality. The
report is four buckets:

| Bucket | What it means |
|---|---|
| `matched` | the reference is on both sides for the same amount |
| `amount-mismatch` | the reference is on both sides for different amounts — BOTH figures are reported, and neither is believed |
| `missing-in-ledger` | the gateway settled something no payment records |
| `missing-in-settlement` | a payment is recorded the gateway has not settled |

A fifth, `duplicate`, catches a settlement file that names one gateway
reference twice: the later line is **reported** rather than matched against
the same payment again — which is how a reconciliation quietly doubles a
cash figure — and it raises neither the matched count, the settled total nor
the fee total.

**Fees** ride on the line that matched and become their own pair of journal
lines (`gateway_fees` / `gateway_clearing`) dated on the settlement day.
That is the only way a gateway's fee ever enters the books: discovered by
reconciliation, never guessed.

**Nothing is auto-corrected.** No payment is created, amended, reallocated or
re-statused by a run. `GET /api/v1/finance/reconciliation/{id}` returns the
stored run with its rows so the operator can act on it, and
`GET /api/v1/finance/reconciliations` lists the runs.

### 18.4 Period close

`POST /api/v1/finance/periods/{period}/close` (`settings.manage`):

1. **It refuses while anything in the period is still moving** — any
   statement in it that is still a draft, and any open dispute on an invoice
   in it — answering 409 and NAMING each one. A draft is a bill nobody has
   decided on and an open dispute is a figure the customer says is wrong;
   closing over either freezes a number that is still changing.
   `GET /api/v1/finance/periods/{period}` reports the same list, plus the
   balance check as a figure, BEFORE the operator presses the button.
2. **It asserts the balance** and refuses (422) if the journal does not
   balance. The balance assertion is a hard refusal, not a warning.
3. **It stamps the period closed and freezes the journal it closed on**, in
   one transaction (`finance_periods` + `finance_journal_lines`).

After that, `GET /finance/journal` for that period is served from the frozen
lines, not re-derived. That is what makes a closed period's export stable by
construction: the same period exports byte-identically however many later
events land, and a test proves it against an unrelated later-period invoice,
payment and top-up.

**What a closed period forbids.** No statement in it may be:

- **issued** — `POST /statements/{id}/issue`
- **re-run** — `POST /statements/run {period}`, the rating run
- **cancelled** — `POST /statements/{id}/cancel`
- **credited** — `POST /statements/{id}/credit-notes` and
  `POST /contracts/{id}/sla-credit`

Each answers 409 with a message saying the period is closed, **who closed it
and when**, and that reopening with a reason is the way through. The check is
one helper (`refuseClosedPeriod`) called from the existing handlers rather
than a rule buried in the store: the store records what happened, and "this
month is shut" is a policy the operator sets and lifts.

`POST /api/v1/finance/periods/{period}/reopen {reason}` (`settings.manage`)
lifts it. The reason is required, who reopened it and why are recorded on the
row, and the whole thing is audited as `finance.period.reopen` carrying the
reason and who had closed it. The frozen journal is KEPT: the reopened period
derives live again, and the lines the close asserted stay readable as what
the books said at the time.

### 18.5 Permissions

| Surface | Needs |
|---|---|
| Read the journal, the periods, the account map, the runs; export; reconcile | `audit.read` AND `metering.read`, both at the **Sovereign** |
| Close, reopen, edit the account map | `settings.manage` at the Sovereign |

Two permissions rather than one for the read, because this surface is the
whole ledger of every customer in one document: a principal that may read one
customer's costs has not thereby been given the books. In the role matrix
that makes it the **finance-viewer** bundle and everything above it; a
billing-operator reads and reconciles but closes nothing.

**A customer and a partner reach none of it.** Every route is gated at the
Sovereign scope, so a customer-scoped or partner-scoped binding is refused
(403) on every one of them — read, write and upload alike — and the tests
walk each route as a customer owner, a partner owner and an anonymous caller.

### 18.6 The console

A **Finance** group in the Sovereign lens:

- **Journal** — a period picker, the strip (total debits, total credits, the
  balance check as a FIGURE with its difference, the accounts posted to), the
  by-account summary a ledger is posted from, the lines with their account
  codes and what each traces back to, and a CSV download.
- **Reconciliation** — upload a settlement file or fetch from the gateway,
  the four buckets with counts and amounts, a bucket filter and the
  row-level view showing both figures on a mismatch, and the list of runs.
  The page says in as many words that it reports and the operator decides.
- **Period close** — the status of each month, what blocks a close named row
  by row, Close (disabled while anything blocks it, with the reason on the
  control) and Reopen with its required reason.
- **Account mapping** — the key-to-code table with what each key is for, the
  per-service revenue accounts and how to add one, and a banner naming any
  key with no code and what that costs.

### 18.7 Tests

Pure (`internal/finance`): each event type against the MAPPED accounts, an
unmapped service falling back to `revenue`, multi-rate tax emitting one
payable line per rule, a commission statement booking to `commission`, a
deliberately unbalanced mapping refused naming the difference AND the missing
account, per-currency balance, and two renders of one batch being the same
bytes. Reconciliation: the four buckets on a seeded file, a duplicate
reference reported rather than double-matched (and not counted in the matched,
settled or fee totals), fees on the matched lines only, the alias-tolerant
parser and the rubbish it refuses, and a run leaving its input payments
untouched.

Integration (`internal/api`, against Postgres): the journal balancing and
every line tracing back, the account map driving the codes, a multi-rate tax
snapshot on a real statement, the close refused by name over a draft and over
an open dispute, issue / re-run / cancel / credit all refused after the close
with who closed it, reopen audited with who and why and the same writes
allowed again afterwards, **a closed period exporting byte-identically before
and after an unrelated later-period event**, the four buckets end to end with
the fees journaled and the payments unchanged, the journal reaching the
commercial outbox once per period, and the permission matrix per route.

---

## 19. Cost centres — one customer's spend, labelled (founder direction 2026-09-11)

The need is an account HIERARCHY: a customer with several departments wants
its one invoice read by department, and wants next month's tagging to change
that reading without changing what it pays. The answer is a **cost-centre
LABEL, not sub-accounts**.

**No new entity types.** A cost centre is a DIMENSION — of exactly the same
kind as the region, the namespace or the resource tag the explorer already
groups by. It is never a party: it has no ledger, no invoice, no users, no
account, no price book and no discounts, and nothing in the price waterfall
knows it exists. The alternative — a second customers-like table with a
parent — is a second PARTY, and a second party is a second bill, a second
tax determination and a second collections track. The model stays
Sovereign → Organization: what is added is a LABEL carried by spend that
already has an owner, never a second owner for it.

The whole capability is therefore three tables, one dimension and one
apportionment, and it adds **no permission of its own**.

### 19.1 The model

```
cost_centres(id, customer_id, code, name, active, created_at, updated_at)
              UNIQUE (customer_id, code)
```

Flat by construction: **there is no parent column**, so a hierarchy cannot be
expressed even by accident. `code` is what a tag value matches and what a
report and an invoice breakdown print; it satisfies
`^[A-Za-z0-9][A-Za-z0-9_.:/@-]{0,63}$` and is unique WITHIN its customer —
two customers may both book to `ENG` and they are not the same thing. `name`
is for people.

`active` retires a label. An inactive centre **keeps every figure it already
carries** — a report does not move because a label was retired — and simply
cannot be chosen for a new rule or override; attempting it is 400 naming the
centre. Deleting one is allowed and takes its rules and overrides with it;
what it does NOT touch is an invoice already issued (19.4).

```
cost_centre_rules(id, customer_id, cost_centre_id, tag_key, tag_value,
                  priority, created_at)
                  UNIQUE (customer_id, tag_key, tag_value)
```

The attribution rule: a resource tagged `tag_key = tag_value` belongs to this
cost centre. It reads the tag data the collector **already captures** — no
collector integration is invented here. Huawei returns tags in three
different shapes per service and `internal/collector/huawei/tags.go` already
folds all three into one `labels.tags` map on every usage record, which is the
same field the `tag:<key>` explorer dimension reads. A pod's own
`app.kubernetes.io/*` labels arrive by the same path.

One tag value names at most ONE centre per customer — that is what the unique
key says, and it is why re-pointing a value (`team=platform` now belongs to
engineering) EDITS that rule rather than adding a second. Two rules on
DIFFERENT keys can both match one resource; `priority` (then the key, then the
value) decides, so the answer never depends on the order rows come back in.
Lower is matched first; the default is 100.

```
cost_centre_resources(customer_id, resource_id, cost_centre_id, set_by, set_at)
                      PRIMARY KEY (customer_id, resource_id)
```

The per-resource OVERRIDE — the answer for the resource nobody tagged and for
the one tagged wrongly. It beats every rule.

### 19.2 Resolution, in this order

For one usage record:

1. **The per-resource override** on (customer, resource id).
2. **The first matching rule** by (priority, tag key, tag value), matched
   against `labels.tags`.
3. **`(unassigned)`** — the named bucket.

It is ONE SQL fragment (`costCentreJoinSQL`), a LEFT JOIN and a LATERAL with
`LIMIT 1`, so it can never multiply a usage row: adding it to a query changes
what that query may GROUP BY and changes no total the query already produced.

**Usage that matches nothing is never dropped and never spread.** It goes to
`(unassigned)`, whose parentheses put it outside the code rule so no real
cost centre can ever collide with it — the same device `(untagged)` and the
`(none)` enterprise project already use. An unattributed figure the operator
can SEE is a tagging job; an unattributed figure quietly shared out over the
named centres is a report that reconciles and is wrong.

### 19.3 It is a dimension, so everything else is free

`cost_centre` joins `costDims` beside `region`, `namespace`, `tier` and
`enterprise_project`. That is the whole integration: **group by** it, **filter**
on it, drill into it, and export it — `GET /cost/explore?group_by=cost_centre`,
`GET /cost/export.csv?group_by=cost_centre`, the customer lens of both, and a
**cost-centres section** on a scheduled report, which reads the same
`Explore` call the services section reads so the mail can never disagree with
the page. The section renders on a CUSTOMER-scoped schedule only: a code is
unique within its customer, so grouping several customers' spend by code would
add together two centres that merely share a name.

### 19.4 The invoice breakdown, and the identity it guarantees

An invoice gains a per-cost-centre breakdown, frozen on the statement by the
rating run exactly as the per-rule tax summary is (`statements.cost_centre_lines`).

**The invoice's own total does not change.** Cost centre does not enter the
waterfall — list → commercial terms (§15) → discounts → true-up → tax (§17) —
at any point. It is an attribution of an amount ALREADY COMPUTED, so the
breakdown is not a second rating run: it apportions the statement's OWN net,
discount and tax across the centres, pro rata by the period's usage under
each, by the **largest-remainder** method (§17.3's discipline, and literally
§17.3's code — `rating.ApportionWeights` is one implementation with two
callers). That makes four identities hold by construction rather than by
luck:

```
sum(net)      == statement subtotal        sum(discount) == discount total
sum(tax)      == statement tax             sum(total)    == statement total
```

and, on every row, `list == net + discount` and `total == net + tax`, so a
reader can check one line against its own columns. Apportioning NET rather
than gross is deliberate: the parts of a largest-remainder split are never
negative, so a row's net can never come out below zero — which apportioning
gross and subtracting an apportioned discount could do at a 100 % discount.

The weight itself is `costPricedExpr` — the single definition of what one
usage record costs, the one the explorer and the rating run already share, so
a breakdown and a bill can never disagree about what a record is worth. On a
partner's customer under resell (§13.2) the weights are therefore the
SOVEREIGN's list cost of the usage rather than the retail figure the lines
carry; the split is a proportion, the identities above hold exactly either
way, and list is the figure both sides of that relationship can read.

A charge that is not usage — a §15.4 true-up, a minimum commitment — raises
the statement's net and is therefore shared out by the same usage weights.
That is the standard showback treatment of an unattributable charge, and it
is STATED rather than hidden: each row carries the `usage` weight the split
used, so the basis is on the page. A period with no usage at all produces one
row under `(unassigned)`: the figure is visible, not spread over centres no
usage supports.

**Frozen.** The column stores CODES, not foreign keys — deleting a cost
centre or a rule next month does not touch the invoices they attributed, in
the same way that deleting a tax rule does not touch the invoices it rated.

### 19.5 The report

`GET /customers/{id}/cost-centres/report?period=YYYY-MM` is one document with
two provenances, and it says which:

- `source: statement` — the period has been rated, and the rows are the
  invoice's OWN frozen figures. `invoice` carries the statement's subtotal,
  tax and total and `agrees` states the identity rather than assuming it, so
  a reader is TOLD when the rows and the invoice disagree.
- `source: usage` — the period has not been rated yet. The rows carry the
  period's usage alone and every money column is zero, which is honest rather
  than a guess at a bill.

It never recomputes an invoice that already exists, which is what keeps the
report and the bill from disagreeing. `…/report.csv` is the same document as
a file, with the TOTAL row that is what a finance reader checks it by.

### 19.6 The closed period

Nothing here writes money. The only thing that writes a breakdown is the
rating run, and **a closed period already refuses the run** (§18.4) — so no
cost-centre route can make a closed month editable, and the tests walk that
rather than asserting it: after a close, editing the rules leaves the issued
invoice's breakdown exactly as it was, and a re-run answers 409 naming the
period. Configuring cost centres stays allowed while a month is shut, because
it changes no figure and refusing it would make the NEXT month unmanageable.

### 19.7 Permissions

| Surface | Needs |
|---|---|
| Read the centres, the rules, the overrides, the report and its CSV | `metering.read` at the scope |
| Create, edit and delete a centre, a rule or an override | `customers.manage` |

Reading is `metering.read` on the customer, so a **customer owner reads its
own** — which is the entire point of showback. Writing is `customers.manage`,
exactly where a customer's budgets and report schedules already sit (§10.2):
a cost centre decides how a bill is read by the people who pay it, and that is
the operator's configuration of the account rather than a self-service
setting. **No new permission is introduced.** A centre addressed by its own
id, from a principal with no binding on its customer, answers 404 — ids of
other customers are not confirmed. Every write is audited `costcentre.*`.

### 19.8 API

| Route | Gate |
|---|---|
| `GET /api/v1/customers/{id}/cost-centres` | `metering.read` (customer) |
| `POST /api/v1/customers/{id}/cost-centres` | `customers.manage` |
| `PUT /api/v1/cost-centres/{id}` · `DELETE /api/v1/cost-centres/{id}` | `customers.manage` |
| `GET /api/v1/customers/{id}/cost-centres/rules` | `metering.read` (customer) |
| `PUT /api/v1/customers/{id}/cost-centres/rules` | `customers.manage` |
| `DELETE /api/v1/cost-centres/rules/{id}` | `customers.manage` |
| `GET /api/v1/customers/{id}/cost-centres/resources` | `metering.read` (customer) |
| `PUT|DELETE /api/v1/customers/{id}/cost-centres/resources/{resource_id}` | `customers.manage` |
| `GET /api/v1/customers/{id}/cost-centres/report?period=YYYY-MM` | `metering.read` (customer) |
| `GET /api/v1/customers/{id}/cost-centres/report.csv?period=YYYY-MM` | `metering.read` (customer) |

### 19.9 The console

**A customer's Cost centres tab** (and `/my/cost-centres` in the customer
lens) carries four things and no fifth: the period read by centre with its
share, every money column and the sentence that says the rows add up to the
invoice; the centres themselves, with a line saying in as many words that a
cost centre is a label and not a sub-account; the rules, in the order a
resource is matched against them; and the per-resource overrides, each with
who set it, pinnable and clearable here. **A statement** shows the same breakdown frozen on it, with
`(unassigned)` as a visible row explaining that no rule and no override named
it. Every edit is rendered only with `customers.manage`; a customer reads the
whole page and is offered nothing on it.

### 19.10 Tests

- **Pure** (`internal/rating/costcentre_test.go`): the breakdown summing to
  the statement EXACTLY over seven awkward splits — thirds, sevenths, one
  weight ten orders of magnitude above another, a zero weight among them, no
  discount, a 100 % discount, a single centre — with every row's `list` and
  `total` checked against its own columns and no row ever negative; a period
  with no usage landing wholly in `(unassigned)`; centres with only zero
  weights putting the unsplittable figure in the bucket rather than the first
  name; the split being pro rata by USAGE; and the two boundaries of
  `ApportionWeights` that both its callers depend on.
- **Store** (`costcentre_integration_test.go`, `costcentre_test.go`): the
  resolution order — override beats rule beats bucket — with the weights
  summing to the hours collected so nothing goes missing; clearing an
  override falling back to the rule and deleting a centre falling back to the
  bucket; `priority` deciding between two keys, the answer flipping when the
  ranks flip and an equal-rank tie resolving identically on every run; the
  code rule, including that `(unassigned)` can never be claimed as a code;
  and the migration locator resolving to its own entry.
- **API** (`costcentres_integration_test.go`, against Postgres): rating a
  period before and after the centres exist and the **subtotal, discount, tax
  and total being identical**; the breakdown adding up on a split that does
  not divide; the attribution end to end with the override beating the rule;
  the explorer's `cost_centre` dimension agreeing; the report naming its
  source and the CSV's TOTAL row carrying the invoice's own total; deleting
  the rules and a centre AFTER issue leaving the issued invoice's breakdown
  unmoved; a closed period refusing the re-run and keeping its breakdown; the
  permission matrix per route for an owner, a stranger and an anonymous
  caller; and the validation — the code rule, one centre per tag value, an
  inactive centre refused by name.
- **Console** (`ui/src/lib/costcentres.test.ts`,
  `ui/src/panels/CostCentresPanel.render.test.tsx`,
  `ui/src/pages/StatementView.costcentre.test.tsx`): the form refusing what
  the server refuses; the page rendering the centres, the rules, the
  overrides and the breakdown with the unassigned bucket VISIBLE; the
  sentence that says the rows add up, and the one that says they do not when
  they do not; an unrated period read as usage; nothing editable without
  `customers.manage`; and a statement rated before §19 rendering no block at
  all.

---

## 20. The daily cost rollup — why the Overview stopped taking fifty seconds (#6926)

### 20.1 What was measured

On hw307 (`chargeback:0.1.35`), `GET /api/v1/cost/summary` — the endpoint the
**Overview page is served from** — took about fifty seconds, three runs in a row:

```
run1 http=200 time=50.892587s
run2 http=200 time=50.023432s
run3 http=200 time=49.925041s
```

The per-customer summary on the same ledger took 16.75 s, and a probe with a
25-second budget returned `000` — the client gave up first, which is what an
operator's browser and any gateway timeout also do.

`usage_records` held **742,461 rows / 450 MB**, and the table has no cost
column: cost is derived at read time by rating each row against the price book
its source is assigned to. `gatherSummary` already fans its six explorer
documents out concurrently, so parallelism was not the gap — each document was
independently rating the same large set, each through the price join and the
cost-centre LATERAL. The code carried its own measurement from when this was
fast ("~150 ms over 72k rows"), accurate about its moment and long since
overtaken: the table was ten times that row count.

This is the ordinary shape of a read path that rates on every request. It
degrades with the product's own success, so it gets worse from here.

### 20.2 What is cached, and what deliberately is not

**No money is cached.** The price book, the stopped-instance policy, the
currency rate, the reporting currency, the discount rules, the contract terms,
the cost-centre attribution, the customer's name and the source's label are
all still read at the moment the explorer runs, exactly as in §3.1. A price
change is still visible immediately, and the explorer still cannot disagree
with a statement for the same window.

What is cached is the **usage** the rating reads, aggregated to one row per

```
(UTC day, source, resource, SKU, unit, region, labels)
```

That is the part that cannot change once a day has been collected. The ledger
above is ~31k daily rows instead of ~742k hourly ones, and the arithmetic
applied to it is not a new arithmetic — it is the same expression, over fewer
rows.

Two tables, and nothing else:

```
cost_usage_daily(day, source_id, customer_id, resource_id, resource_kind,
                 sku, unit, region, labels, quantity, records)
cost_rollup_state(source_id, day, version, built_version, built_at, rows_built)
                 PRIMARY KEY (source_id, day)
```

`labels` is part of the aggregation KEY, not a column picked from one of the
rows. That single decision is what makes the aggregate safe: every expression
the explorer reads off labels — the stopped-instance branch on
`labels.status` and `labels.server_status`, the tier, the namespace, the
enterprise project, the tags — resolves for a rollup row exactly as it does for
each record behind it, because a record whose labels differ from its
neighbour's lands in its own row. An instance that stops at nine in the
morning produces two rows for that day, one waived and one charged, which is
precisely what the per-record path produces.

`records` rides along because one rollup row stands for several usage records,
and the unconverted-currency list reports how many **records** could not be
converted, not how many rows the aggregate happened to hold.

### 20.3 The unit of freshness is a partition, and the reader never touches a stale one

A **partition** is one `(source_id, day)`. It is rebuilt WHOLE — `DELETE` then
`INSERT ... SELECT` in one transaction — so it can never be observed
half-updated.

`cost_rollup_state` carries `version`, bumped on every usage write, and
`built_version`, the version the rows were built from. A partition is fresh
exactly when the two agree.

The reader (`costWindow`) asks which whole UTC days of the requested window
the state table both KNOWS and calls fresh, serves those days from
`cost_usage_daily`, and serves everything else — the part-day at each end of
the window, today, any day a late collection re-opened, and any day the state
table says nothing about — from `usage_records`. Both branches are unioned
inside one CTE (`u`) **before anything is aggregated**, so every downstream
aggregate, including `count(DISTINCT resource_id)` which is not additive, sees
one coherent relation. There is no merging of two result sets and therefore
nothing to double-count or drop at the seam.

Four rules make the seam safe, and each is pinned by a test:

1. **A rollup range is always whole UTC days.** A rollup row carries a whole
   day, so serving it for a window that starts at noon would count the
   morning. A part-day always goes to the live ledger.
2. **A day is covered only when no source of it is stale.** One marked source
   takes the whole day back to the live ledger, so a day is never assembled
   from a fresh rollup for one source and live rows for another.
3. **Absence is not emptiness.** A day the state table carries no partition
   for is served LIVE, never treated as a covered day holding nothing. That
   distinction is the difference between a slow answer and a silent zero: a
   day whose partitions were never recorded may hold usage the rollup does not
   have. A day that genuinely has no usage reads the same either way, so the
   rule costs an index probe over an empty range and buys the failure mode
   that matters.
4. **The live branch aggregates by the same expression to the same grain as
   the builder.** The live fallback is not a different code path that happens
   to agree; it is literally the aggregation the rollup caches
   (`costRollupBuildSQL` and the live branch of `usageBranches` share the
   projection, the UTC truncation, the meter filter and the GROUP BY).

That fourth rule is what makes exactness a property rather than a hope. Because
both branches produce the same rows, the rating expression applied to them
produces the same numbers, and a window served half from each is not a
different arithmetic from a window served wholly by one.

### 20.4 Invalidation is structural, not a checklist

Every path that can change a figure was enumerated before the design was
fixed. They fall into exactly two kinds.

**Usage changed — marked by a database trigger.** Four statement-level
triggers on `usage_records` (insert, update-new, update-old, delete), each
handed its transition table under the name `chg`, bump the version of every
partition the statement touched:

| Path | How it reaches the trigger |
|---|---|
| Collector upsert (`UpsertUsage`, Huawei and the platform collector) | INSERT / UPDATE |
| Late or back-dated collection landing in an older day | INSERT, marks that day only |
| Boundary recompute (`DeleteUsageInRange`) | DELETE |
| Removing a resource's records (`DeleteUsageForResources`) | DELETE |
| Detaching a source from its customer (`UPDATE usage_records SET customer_id = NULL`) | UPDATE |
| The showcase seeder and its neutralise pass | INSERT / DELETE |
| A customer or source deletion cascading into `usage_records` | DELETE |
| Anything run by hand in `psql` | whichever it is |

There is no Go-side list to keep in step, which is the point: the failure mode
of a checklist is a writer nobody remembered, and a forgotten writer here
would silently under-count a day. A trigger cannot be forgotten.

Because the triggers are STATEMENT-level, `UpsertUsage` writes in batches of
1,000 rather than one statement per record — one trigger firing per batch
instead of per row, measured in §20.8 — and de-duplicates a batch on
(source, resource, SKU, window_start), LAST occurrence winning, because
`ON CONFLICT DO UPDATE` refuses to touch the same row twice in one command.
That is what the per-record loop it replaced already did, one exec overwriting
the one before.

The migration seeds a state row for every `(source, day)` already in the
ledger, at `built_version = 0` — stale — so a database this is deployed over
keeps serving those days live until the builder has them. Nothing is ever read
from a partition that was never built.

**A price changed — no invalidation at all.** A price book edited, an item
repriced, a book assigned to a different source, a currency rate written, the
reporting currency changed, a discount or campaign altered, a contract term
changed, a cost-centre rule or per-resource override added or removed, a
customer renamed, a source's project id changed, a source disabled:
**none of these mark anything**, because none of them is stored in the rollup.
They are joined at read time from small tables, so the figure moves the moment
the change commits, with the rollup fully fresh.

(Deleting a source is not in that list: it cascades into `usage_records`, so
it is a USAGE change and the delete trigger marks it, which is the row above.)

`TestIntegrationRollupInvalidationPaths` walks six of these — a price change,
a currency-rate change, a book reassignment, a new cost-centre rule, a
per-resource override and a customer rename — and fails if any leaves a
partition marked (which would mean money had been cached) or fails to move the
figure (which would mean a cached price was being served). The rest reach the
explorer through the same read-time joins and are covered by §3's own tests.

**The race.** A usage write that lands while a partition is being built moves
the version, the build's mark refuses to take (`WHERE version = $4` matches no
row), and the partition stays stale — so the reader keeps serving that day
live and the next pass rebuilds it. The race costs a rebuild, never a wrong
figure.

**No foreign keys.** Neither rollup table references `cost_sources` or
`customers`. Deleting a source cascades into `usage_records`, and the delete
trigger fires INSIDE that cascade — a foreign key on `source_id` would make
its insert fail against a parent row the cascade has already removed. Orphan
rows are invisible to every read (the explorer inner-joins `cost_sources`) and
are swept by `PurgeOrphanCostRollup` at the start of each builder pass. The
cost of having no foreign key is that `TRUNCATE ... CASCADE` cannot reach these
two tables either, so `internal/testdb` names them explicitly.

### 20.5 Which dimensions the rollup serves

Every explorer dimension is served from the rollup at full accuracy:

| Dimension | Served from | Why it works |
|---|---|---|
| `customer`, `source`, `kind`, `sku`, `region`, `resource` | rollup | part of the aggregation key |
| `namespace`, `tier`, `enterprise_project` | rollup | read off `labels`, which is part of the key |
| `tag:<key>` | rollup | read off `labels.tags`, likewise |
| `cost_centre` | rollup | resolved at read time from the override and the tag rules over the rollup's own `customer_id`, `resource_id` and `labels` — never stored, so a rule change is immediate |

**One thing a daily rollup cannot serve: hour granularity.** An hour-grain
chart is always read from `usage_records`. That is not a degraded answer — it
is the full per-record answer, at the only grain a daily aggregate has no
information for. Hour-grain windows are short by their nature, so the live
path is fast for them.

The rest of an hour-grain REQUEST still uses the rollup: the window total, the
compare window, the resource count, the unpriced list and the unconverted list
do not depend on the bucket grain, so they ask for the day grain and are
served from the cache. Only the bucketed series itself goes to the ledger.

### 20.6 The builder

`internal/rollup.Builder` rebuilds stale partitions on a ticker
(`COST_ROLLUP_INTERVAL`, default one minute), newest day first — the recent
days are the ones the Overview reads. Each pass sweeps orphans, takes a batch
of at most 400 partitions, and drains until nothing is stale.

The reader never waits on the builder. A Sovereign whose builder is stopped,
crashed, or has not caught up after the migration rates every window over
`usage_records` instead, and gets the same answers — §20.8 measures what that
costs. The worst a broken builder can do is make a page slow.

`COST_ROLLUP_ENABLED=false` is the kill switch, and it governs the READ as
well as the build: with it off no window is served from the rollup at all. It
exists so that a suspicion about the cache can be settled in one restart
rather than a rollback. The live branch still aggregates before it rates, so
turning the cache off does not change a figure — only how long it takes.

Metrics on `/metrics`:
`chargeback_cost_rollup_partitions`,
`chargeback_cost_rollup_partitions_stale`,
`chargeback_cost_rollup_rows`,
`chargeback_cost_rollup_partitions_built_total`,
`chargeback_cost_rollup_rows_written_total`,
`chargeback_cost_rollup_rebuild_races_total`.

### 20.7 Exactness, stated precisely

Within the explorer, the rollup and the live fallback are **bit-identical**,
because they are the same aggregation followed by the same rating expression.
Both branches now aggregate before rating, where the code before #6926 rated
each record and then summed.

That change is exact whenever a book's currency is the reporting currency,
which is the single-currency case every Sovereign to date runs: the rate is 1,
`(Σqᵢ)·p / 1` and `Σ(qᵢ·p / 1)` are the same exact number, and the products
are exact because Postgres `numeric` multiplication does not round.

For a book in a converted currency the two orders differ by at most the
rounding of the division. Postgres computes `numeric` division to at least
sixteen decimal places, so each record's quotient is within 5·10⁻¹⁷ of the
exact value and a window of 742k records is within 4·10⁻¹¹ — four orders of
magnitude below the 5·10⁻⁷ that could move the sixth decimal the API reports.
The test set is deliberately multi-currency (OMR and USD at 2.6, a rate whose
quotients do not terminate) and the results are compared as the rendered
decimal STRINGS, so the assertion is on the digits the operator sees.

The independent check on all of this is `TestIntegrationExploreReconcilesWithStatement`
(§3.1's own test, unchanged): it rates a month through the rating run and
asserts the explorer's window total equals the statement's subtotal as exact
STRINGS. It still passes. A figure the explorer reports and a figure an
invoice charges are still the same figure.

### 20.8 What was measured after

Seeded to the hw307 shape — 6 customers, 30 days, hourly records — and timed
as the six documents `gatherSummary` asks for, run in sequence rather than
concurrently so the figure is work and not scheduling:

| Ledger | Rows | Six summary documents (two runs) |
|---|---|---|
| `usage_records`, rated per request | 717,120 hourly | **27.70 s** / **34.35 s** |
| `cost_usage_daily` | 29,880 daily | **1.55 s** / **1.55 s** (17.8x / 22.2x) |

Both runs are reported because the uncached figure moves with the machine and
the cached one does not: 1.551 s and 1.545 s over the same ledger.

Building the whole month took **2.77 s** / **2.92 s** for 180 partitions
(6 sources x 30 days), so the cache is warm within seconds of a restart and of
the migration.

**The honest other half.** The live branch now aggregates before it rates,
where the code before #6926 rated each record and then summed, and that
aggregation costs something when there is no rollup to save it: grouping
717,120 rows by the nine-column key takes ~1.5 s, about half of it hashing the
`labels` jsonb (~1.1 s at `work_mem = 64MB`, ~0.7 s if `labels` is dropped
from the key). Timed as five aggregates over the same 717,120 rows, the
pre-#6926 per-record shape ran in **6.86 s** and the day-aggregated shape in
**11.24 s** — so a window the rollup cannot serve is about 1.6x slower to read
than it was.

That is a deliberate trade, and it buys the exactness property in §20.7: both
branches are one aggregation, so a window served half from each cannot be a
different arithmetic. The cost falls only on windows with no fresh partition —
the seconds between a restart and the builder's first drain, and
`COST_ROLLUP_ENABLED=false`. The steady state, which is what an operator
actually loads, is the 1.55 s above.

**What it costs a WRITE.** The invalidation triggers are statement-level, so
the shape of the write matters more than the trigger does. `UpsertUsage` now
sends records in batches of 1,000 rather than one statement each: 30,000
records take **206 ms** with the triggers and **191 ms** with them disabled —
an 8% overhead. The same 30,000 as single-row upserts took **17.9 s** with the
triggers and **2.3 s** without, which is why the batch exists: one statement
per record fired one trigger per record. Ingest is now about eleven times
faster than it was before the rollup, with the invalidation no weaker — the
transition table carries every row of the statement.

The measurement is a test, not a note: `TestIntegrationSummaryAtScale` in
`internal/store`, skipped unless `CHARGEBACK_SCALE_ROWS` names a row count, so
it can be repeated on demand:

```
CHARGEBACK_SCALE_ROWS=720000 \
CHARGEBACK_TEST_DATABASE_URL=... \
go test -run SummaryAtScale -timeout 30m ./internal/store
```

### 20.9 Verification standard

- **Window split** (`costrollup_test.go`, no database): thirteen window shapes
  — part-days at either end, a hole in the middle, two holes, a window shorter
  than a day, everything stale, a state table that knows nothing, and one that
  knows only a prefix — each walked at half-hour steps asserting every instant
  falls in **exactly one** branch; rollup ranges day-aligned; adjacent fresh
  days merged into one range; the two CTE branches sharing one projection;
  hour grain never reading the rollup; the builder's GROUP BY and UTC
  truncation matching the live branch's.
- **Exactness** (`costrollup_integration_test.go`, against Postgres): a
  two-currency ledger with a part-day stopped instance, an unpriced meter, the
  internal source, tags and a tag-attributed cost centre, read through
  twenty-four cost surfaces — every explorer dimension, a usage-metric
  document, a top-N document, a filtered document, a part-day window, two
  customer-scoped documents, the dimension and tag-key pickers, allocation, the
  anomaly input, the unpriced report and price-book coverage — **twice**: once
  with nothing built and once with the rollup built, compared as JSON. A guard
  fails the test if the rollup is not in fact covering the window, so the
  comparison cannot pass by being vacuous.
- **The seam** (same file): a day re-opened in the MIDDLE of a built window, so
  nine days come from the rollup and one from the ledger, compared against the
  all-live answer; and the count of covered days asserted, so the hole is where
  the test thinks it is.
- **Vacuity** (same file): one rollup row perturbed by **one micro-unit** of
  quantity — the last digit `usage_records` carries — and the comparison must
  fail, and must fail on the window TOTAL rather than on some label.
- **Invalidation** (same file): insert, re-upsert (the collector's own
  `INSERT ... ON CONFLICT DO UPDATE`, which fires the UPDATE statement trigger
  rather than the INSERT one), update and delete each marking their own day and
  no other; the figure being right before the rebuild as well as after;
  a price change, a currency-rate change, a book reassignment, a cost-centre
  rule, a per-resource override and a customer rename all moving the answer with
  **nothing marked**; the build race leaving the partition stale; a deleted
  source neither leaking rows nor stranding a day; the kill switch returning
  identical answers; and the sampled measurements never reaching the rollup at
  all.
- **The write path** (`usage_test.go`, no database): a batch naming one
  (source, resource, SKU, window_start) twice collapsing to the LAST record;
  a different hour, a different source and the same instant written in another
  time zone each resolving correctly; order preserved.
- **The migration** (`migration_costrollup_integration_test.go`, against
  Postgres, in its own schema): a database stood at the shape BEFORE the
  migration and given a ledger the triggers could not have seen, then
  migrated — every existing (source, day) marked, marked STALE, and **no**
  rollup rows built, so nothing is ever read from a partition that was never
  built; the figure unchanged across the migration and unchanged again once
  built; the four triggers live afterwards.
- **Scale** (`costrollup_integration_test.go`, on demand): the before/after
  above.

### 20.10 One read of the priced ledger per page (#6867)

The rollup made each explorer document cheap; it did not change how many of
them a page asked for. Every `Explore` was five statements over its own copy
of the priced CTE (`WITH u AS (...), f AS (...)`) — the bucketed rows, the
compare window's rows, the unpriced SKUs, the unconverted currencies, the
resource count — each preceded by its own freshness read of
`cost_rollup_state`. The overview asks six such documents, every active
budget one more and the anomaly detector its daily series. Counted on a
copy of hw307's database (1.0 M usage rows, rollup fresh, statements logged
server-side): **98 statements per `/cost/summary`** — 41 priced CTEs, 41
freshness reads, 8 reporting-currency reads — and **1.71 s of database time**
for a page that rendered in 0.63 s of wall clock only because the six ran on
six connections. Live, that was 3–8 s alone and 6–19 s when a page fired
several such requests together.

`store.CostBatch` (`internal/store/costbatch.go`) answers every question a
request queues from **one statement per distinct filter set**, plus one
freshness read for the hull of every window asked about. Each aggregate is
one arm of a `UNION ALL` over a single `f`, which Postgres materialises once
because it is referenced more than once; each arm keeps its own window as
`window_start >= $a AND window_start < $b`. That filter is exact because `u`
is aggregated to the UTC day (the hour only for the hourly chart) and every
window the engine is asked about is whole UTC days, so a record's day lies in
[a, b) exactly when its `window_start` does — the rows an arm selects from the
hull's `u` are the rows a `u` built for [a, b) alone would hold, from the same
branch of the same split. A window that is not midnight-aligned still gets a
`u` of its own. The arms are the SELECTs the five statements were, with the
same `GROUP BY`; the pivot in Go is the code `Explore` always ran; the order
each statement relied on is restated once on the whole result. `Explore` and
`DailyCostByCustomerKind` are now a batch of one, so the explorer page shares
the mechanism; `gatherSummary` queues its six documents, the budgets lane its
month questions (`budget.Query` + `budget.StatusFromExplore`) and the
anomalies lane its series on one batch before it runs.

Measured on the same copy, the same clock, medians of five:

| Request | Statements | of which priced CTEs | DB time | Wall |
|---|---|---|---|---|
| `/cost/summary` before | 98 | 41 (+41 freshness) | 1712 ms | 628 ms |
| `/cost/summary` after | 12 | 2 (+1 freshness) | 401 ms | 381 ms |
| `/customers/{id}/cost/summary` before | 78 | 31 (+31) | 566 ms | 186 ms |
| `/customers/{id}/cost/summary` after | 8 | 1 (+1) | 37 ms | 49 ms |
| `/cost/explore` before | 12 | 5 (+5) | 177 ms | 205 ms |
| `/cost/explore` after | 3 | 1 (+1) | 123 ms | 125 ms |

The two priced CTEs of the overview are the operator's filter set (six
documents, the global budget, the anomaly series — 25 arms after the three
month-to-date documents share one unpriced list, one unconverted list and one
count) and the customer-scoped budget's. Wall clock falls less than database
time because the six connections became one backend: the shared statement
spends ~140 ms building `f` (20.6 k rows for the July–September hull) and
~10 ms per arm, most of it the collation sort `count(DISTINCT resource_id)`
needs. The remaining statements of a page are the counts, the statements list,
the budget alerts and the session.

**Verification standard.** 36 documents captured from the binary before and
after — the operator summary, the overview, every customer's summary and a
month-by-kind explore, fourteen explorer shapes (day, month, hour, top-N,
custom compare, tag group and filter, cost centre, tier, usage metric,
include and exclude filters), the dimension picker, budgets, anomalies,
allocation — compared as sorted-key JSON: **0 differences**, the request clock
`now` excepted. In the suite: `TestCostBatch*` (`costbatch_test.go`, no
database) pins which questions share a statement, the 25 arms, the hull, the
window filter on every arm of a whole-day group and its absence in an
unaligned one, and the hourly chart's separate live read;
`TestIntegrationCostBatchAnswersAsSeparateReads` compares eight documents and
the anomaly series batched against each read alone, across a re-opened day,
with the rollup on and off, and counts the statements; and
`TestIntegrationSummaryIsOneLedgerRead` (`internal/api`) pins the three
summary routes at the driver — `testdb.OpenCounted` records every statement
the service issues — to **3 ledger statements** for the overview and **2** for
the customer lens, ceiling 6.

## 21. Notification management — what the product sends, to whom, and whether it arrived

Every message this product sent was, until this section, composed at its call
site: a subject string and a body string built by whichever function happened
to need one, handed to `mail.Sender.Send`, and forgotten. Eight such sends
existed. There was no list of them, no way for a recipient to choose what it
received, no second channel, and — the one that matters commercially — **no
answer to "was the customer told"**. A dunning reminder that bounced left
nothing behind but a line in a log nobody reads.

The shape below is the ordinary one for a BSS, and it is built whole:

```
EVENT       a stable key and a documented payload      internal/notify/catalogue.go
TEMPLATE    subject and body per (event, LOCALE)       internal/notify/template.go, locale_en.go
PREFERENCE  which events reach whom, on which channel  notification_preferences, resolve.go
CHANNEL     how a message is carried                   internal/notify/channel.go
DELIVERY    ONE ROW PER ATTEMPT, with its outcome      notification_deliveries, notify.go
```

`notify.Notifier.Send` is the only way this product sends anything. Nothing
composes a subject and a body of its own any more, which is what makes the
catalogue an inventory rather than a wish.

### 21.1 The catalogue

Eight events, one per send that already existed. The catalogue does not
describe what the product *might* send one day; it is the exhaustive list of
what it *does* send, and `Send` refuses a key that is not in it.

| Key | What it is | Mandatory | Emitted by |
|---|---|---|---|
| `auth.pin` | The one-time sign-in code | yes | `internal/api/auth.go` — `POST /auth/pin/request` |
| `customer.invite` | The activation link | yes | `internal/api/customers.go` — `POST /customers/{id}/invite` |
| `statement.issued` | The invoice | yes | `internal/api/statements.go` — issue, and `POST /statements/{id}/send` |
| `collections.reminder` | One dunning stage | yes | `internal/collections/evaluator.go` — the daily pass |
| `collections.escalation` | The overdue escalation | yes | `internal/collections/evaluator.go` — the daily pass |
| `account.low_balance` | The prepaid low-balance warning | no | `internal/collections/wallet.go` — after any account change |
| `budget.threshold` | A budget threshold crossing | no | `internal/budget/evaluator.go` — the hourly pass |
| `report.scheduled` | A scheduled cost report | no | `internal/report/scheduler.go` — the five-minute poll |

A key is **stable**. It is written into preference rows and into the delivery
log; renaming one silently re-enables an event a customer switched off. Add
events; do not rename them.

Each event documents its **payload** — the fields a template may reference,
with what each one means. That is a contract, not a comment:
`TestTemplatesOnlyReferenceDeclaredFields` fails the build if a template
reaches for a field no call site supplies, which is the defect that would
otherwise ship as a blank where a figure should be.

Every event ships `default_on`. Deliberately: each was being sent
unconditionally the day before this section existed, a fresh Sovereign has no
preference rows at all, and anything else would silently stop mail that was
going out. The catalogue test refuses a default-off event for exactly that
reason.

### 21.2 What moved, and how each move is pinned

The eight call sites were moved onto the catalogue. **No message changed by
one byte**, and that is asserted rather than asserted-to:

| Moved from | Now | Pinned by |
|---|---|---|
| `api/auth.go` inline `fmt.Sprintf` | `auth.pin` | `notify` golden case + the api suite's `signIn` helper, which reads the PIN out of the mail on every integration test |
| `api/customers.go` inline `fmt.Sprintf` | `customer.invite` | `notify` golden case + `TestIntegrationMovedSendsStillGoOutAndAreRecorded` |
| `api/statements.go` `report.RenderStatement` | `statement.issued` | `notify` golden case (the document passes through verbatim) + the statement suites |
| `collections/mail.go` `reminderMail` | `collections.reminder` | `TestReminderRendersExactlyWhatTheOldRendererDid`, four day-offsets incl. the singular |
| `collections/mail.go` `escalationMail` | `collections.escalation` | `TestEscalationRendersExactlyWhatTheOldRendererDid`, both escalation actions |
| `collections/mail.go` `LowBalanceMail` | `account.low_balance` | `TestLowBalanceRendersExactlyWhatTheOldRendererDid`, both suspend-at-zero states |
| `budget/evaluator.go` `crossingMail` | `budget.threshold` | `TestCrossingRendersExactlyWhatTheOldRendererDid`, with and without a forecast |
| `report/scheduler.go` `Render` | `report.scheduled` | `notify` golden case + `TestIntegrationReportSchedulerOnceOnly`, which already read the rendered body |

Each golden expectation is **transcribed from the renderer it replaced**, not
read back out of the template it now renders. A test that took its
expectation from the template would pass on any wording at all.

What stayed at the call site is the part that is genuinely the call site's
job: reading the invoice, naming it, and formatting money and dates the way
the rest of the product formats them. What moved is the prose.

### 21.3 Templates, and the locale key

A template is a **subject and a body per (event, locale)**, as
`text/template` source over the event's declared payload. The helper set is
deliberately two functions — `plural` and `abs` — because a template that can
compute is a second place money is formatted.

The locale key is what makes a second language **additive**: `locale_ar.go`
would be one new file calling `RegisterLocale("ar", …)` with the same event
keys, and not one line of the catalogue, the notifier, a call site or the
schema changes. An event the new locale does not translate falls back to
English, and the delivery log records **the locale actually used**, so "we had
no Arabic for this one" is readable afterwards.
`TestASecondLocaleIsPurelyAdditiveAndFallsBackToEnglish` registers a test-only
tag and proves both halves.

**Only English ships.** No Arabic is written here; none has been provided, and
inventing a translation of a legally-worded dunning notice would be worse than
having none.

**The one honest limit.** Two events — `statement.issued` and
`report.scheduled` — carry a `document` field their template renders whole
(`{{.document}}`). Those two documents are built by `internal/report`: a money
waterfall, a ranked line table, a column-aligned summary and a currency's
minor unit are a renderer, not a mail template. A second locale can translate
the wrapper around them; translating the documents themselves is a change to
`internal/report`. That is stated here rather than hidden behind a template
that pretends to own text it does not.

### 21.4 Preferences — the rule, whole

```
notification_preferences(id, event_key, customer_id NULL, email, enabled,
                         channels TEXT[], locale, updated_at)
```

Four scopes live in one table, told apart by which identifying columns are
set. **The most specific row that names the recipient wins**, and specificity
is arithmetic rather than a list of cases — `rank = 2·(names a person) +
(names a customer)`:

| `customer_id` | `email` | what it is | rank |
|---|---|---|---|
| set | set | one person, on one customer | 3 |
| NULL | set | one person, Sovereign-wide | 2 |
| set | `''` | one customer's policy | 1 |
| NULL | `''` | the Sovereign default | 0 |

A row naming **you** beats a row naming only your organisation, because a
preference is a person's choice; between two rows naming you, the one that
also names the customer wins, because it is the narrower statement.

**The default for an unset preference is the event's `default_on`** — and
every shipped event is `default_on`, so a Sovereign that has never touched
this page receives exactly what it received before §21 existed.

A preference read that FAILS does not stop a send: the catalogue default
applies and the failure is logged. Falling back to "send it" is the safe
direction; falling back silently is not.

**Mandatory notices cannot be switched off.** An invoice and a dunning notice
are notices the operator is obliged to send, and the catalogue marks them.
The guarantee is enforced in **two places, deliberately**:

- the **write** path (`ValidatePreference`) refuses to store a row that would
  disable one, so an operator is told the switch would do nothing instead of
  saving one that is then ignored; and
- the **read** path (`Resolve`) ignores such a row *however it got there* — an
  import, a restored backup, a hand-written `UPDATE`. The resolver is what
  actually decides whether a customer is told it owes money, so the guarantee
  has to live there and not only at the API.

There is a back door and it is closed too: leaving a mandatory notice
*enabled* but moving it to a channel that cannot carry it would switch it off
in everything but name. A mandatory event's channels are therefore a **floor**
— a preference may add a channel and may never remove one. Both halves are
tested at the resolver, at the store and over HTTP
(`TestACustomerCannotSwitchOffAMandatoryNotice`,
`TestAMandatoryNoticeKeepsItsChannelWhenAPreferenceNamesAnotherOne`,
`TestIntegrationAMandatoryNoticeCannotBeSwitchedOffOverTheAPI`).

### 21.5 Channels — one interface, and one honest refusal

```go
type Channel interface {
    Name() string
    Available() bool
    Unavailable() string
    Send(ctx context.Context, to string, m Message) error
}
```

**EMAIL** is implemented over the existing `mail.Sender` — the only transport
this product has ever had.

**SMS is DECLARED and has NO TRANSPORT.** Omantel's gateway specification has
not been provided: there is no endpoint, no credential shape, no payload and
no delivery-receipt semantics published to this build. So the channel exists
in the interface, can be named in a preference and in the console, and
**refuses at send time with the reason** — exactly the posture §17.5 takes
when `Submit` returns `not_submitted` with `omanSubmitReason` rather than
posting an invoice at an endpoint nobody published.

Nothing here pretends to send. There is no stub returning `nil`, no queue that
swallows the message, no fabricated API. `SMSChannel.Send` returns an error
wrapping `ErrChannelUnavailable` (which wraps `ErrPermanent`, so it is never
retried — no number of attempts publishes a specification), the attempt is
recorded with status `unavailable` and the reason, and the console renders
that reason verbatim. Wiring it is **one `Channel` implementation registered
in `DefaultChannels`**, once the specification exists.

### 21.6 The delivery log

```
notification_deliveries(id, event_key, customer_id NULL, channel, recipient,
                        locale, subject, attempt, status, reason, at)
```

**One row per ATTEMPT**, not per notification. A transient SMTP failure
followed by a success is two rows, and that is the point: reading only the
last row for a (event, recipient) pair still tells you the mail took two goes.

| status | what it means |
|---|---|
| `sent` | the channel accepted it |
| `retrying` | this attempt failed and another follows |
| `failed` | this attempt failed and no more follow — **the visible one** |
| `suppressed` | a preference switched the event off for this recipient |
| `unavailable` | the channel is declared but has no transport (§21.5) |

A **suppressed** event is recorded rather than dropped silently: "we chose not
to tell them" is an answer, and an unrecorded non-send is not. The row names
the preference that decided it.

**Retry is bounded.** Three attempts by default with a doubling backoff from
250 ms; a failure wrapping `ErrPermanent` — a malformed address, a channel
with no transport — is not retried at all. The bound is in code, not in
configuration, so no deployment can turn a failed delivery into an unbounded
loop.

**A permanently failed delivery is VISIBLE, not silent.** It is a `failed` row
the console's Deliveries card opens on, a
`chargeback_notifications_total{event,channel,status}` counter, and an
`slog.Error` naming the event, the channel, the recipient and the attempt
count. The API's error names the event and the recipient too, so the caller
that owed the message knows it did not go.

Retention is `NOTIFICATION_RETENTION_DAYS`, default 180 — long enough that
"did they get the August invoice" is answerable when it is asked in December.
How long a record of what was sent to whom may be held is a data-retention
decision the operator's policy makes, not this product's, which is why it is
configuration and the retry ladder is not. Zero keeps the log for ever. The
purge runs in the hourly housekeeping pass.

A **deleted customer keeps its delivery history** (`ON DELETE SET NULL`): "was
the customer told" is a question asked after an account is closed. Its
*preference* rows do cascade away with it — they described a choice that no
longer has anyone to apply to.

### 21.7 Permissions, and the closed period

| Route | Permission |
|---|---|
| `GET /notifications/events` | `metering.read` (Sovereign) |
| `GET /notifications/preferences` | `metering.read` (Sovereign) |
| `PUT /notifications/preferences` | `settings.manage` |
| `DELETE /notifications/preferences/{event}` | `settings.manage` |
| `GET /notifications/deliveries` | `audit.read` (Sovereign) |
| `GET /customers/{id}/notifications/preferences` | `metering.read` on the customer |
| `PUT /customers/{id}/notifications/preferences` | `customer.self.manage` |
| `DELETE /customers/{id}/notifications/preferences/{event}` | `customer.self.manage` |
| `GET /customers/{id}/notifications/deliveries` | `metering.read` on the customer |

Reading the catalogue is `metering.read`: what the product sends is not a
secret, and every role that receives a notice may see which notices exist.
Writing a Sovereign-wide preference is `settings.manage` — it changes what
every customer receives. A customer's own preferences sit behind
`customer.self.manage`, the same permission its users and its PO reference sit
behind, and the Sovereign-wide `customers.manage` implies it (§10), so an
operator needs no customer-scoped binding to set one.

The **delivery log** is `audit.read` at the Sovereign — it is an audit trail
and it carries subject lines. A customer reads its own under `metering.read`,
confined by the store scope; a delivery that belongs to no customer (an
operator's sign-in code) is visible to no customer at all. On the customer
routes the **path pins the customer**: a `customer_id` in the query cannot
redirect the read, and another customer's id answers 404 rather than
confirming it exists.

**The §18 closed-period guard does not apply here, and its absence is
deliberate.** A notification writes nothing to the journal and moves no money,
so a closed period has nothing to protect against: editing a preference in
January cannot alter what December's ledger says.

### 21.8 The console

**Configure → Notifications** (Sovereign lens) answers the three questions
this product could not answer before, in that order:

- **What does it send?** The event table: title and key, group, whether it can
  be switched off, its channels, the Sovereign default and what set it, and
  **the subject a person receives** — clicking it opens the template source
  and the payload the event renders from.
- **Who gets it?** The Sovereign default per event, editable with
  `settings.manage`, **on every event**.
- **Did it arrive?** The Deliveries card, **opening on Problems** — failed and
  refused attempts first, with the reason on the row — and a tile counting
  them. `All attempts` widens it.

**The SUBJECT column shows a rendered subject, never template source.** A
column that reads `{{.subject}}` tells an operator nothing about the invoice
it stands for, and the source clipped to a column width is cut mid-expression,
which reads as a broken product. In order of truth:

- the **last subject the event really went out with**, out of the delivery
  log, with the date it went — it invents nothing, so it wins; it is offered
  only to a caller that may read the log, because a subject line is log
  content (§21.7); and
- otherwise the template rendered over the catalogue's **example payload**
  (`Event.Example`), shown behind an **Example** badge and undated, so it can
  never be read as a message somebody was sent.

Every event ships an example value for each field its subject reads, and the
two pass-through subjects — a statement and a scheduled report, whose template
is `{{.subject}}` — are held against what `internal/report` actually composes,
from the report side, since `notify` cannot import it.

**A mandatory notice is EDITABLE.** Mandatory means the notice cannot be
switched off and keeps the channel that carries it (§21.4). It has never meant
it cannot be configured — and the notices it covers are the ones that matter
commercially, the invoice and the dunning chain. So the way in is never
refused: the dialog opens on every event and refuses, in place, exactly what
the model refuses — the switch is fixed on and says why, the required channel
is checked and not removable and says why, and adding a second channel or
choosing a language is an ordinary edit the server accepts. A disabled control
is kept only where the action is genuinely impossible. The form is never more
restrictive than `ValidatePreference`, and never less.

A declared channel with no transport is a standing notice on the page,
carrying its own reason verbatim. It is not an error state to hide: it is what
an operator has to read before offering anyone that channel.

**My → Notifications** (customer lens) is the same preference editor scoped to
the customer, plus its own deliveries. An invoice and a payment reminder show
as **Always · required — cannot be switched off** and still open for the two
things an account may set on them — a second channel, and the language; a
customer *viewer* reads the page and is offered nothing at all.

### 21.9 Tests

- **The catalogue** (`notify/template_test.go`): every event well-formed, with
  a declared payload, declared channels and an English template; every
  template referencing only declared fields; every declared field read by a
  template or listed as a deliberate exception; no event shipping default-off;
  every event rendering an example subject — pinned to the exact string an
  operator reads, with no `{{`, `}}` or `<no value>` left in it — and an
  example payload that covers every field its subject reads and nothing else.
  `report/render_test.go` holds the two pass-through examples against what
  `RenderStatement` and `Render` really compose.
- **The golden set** (same file): one case per event — thirteen in all,
  covering both escalation actions, both suspend-at-zero states, a budget with
  and without a forecast, and the three day-offsets a reminder takes including
  the singular — each transcribed from the renderer it replaced. A missing
  golden case for a new event fails the suite.
- **The call sites** (`collections/notify_test.go`, `budget/notify_test.go`):
  the payload the call site builds rendered through the real notifier and
  compared against those same bytes, so the two halves cannot drift apart.
- **The notifier** (`notify/notify_test.go`): the retry ladder walked with an
  injected clock (three attempts, 100 ms then 200 ms, one log row each); a
  permanent failure not retried once; a failed delivery visible in the log and
  in the error; a suppressed event recorded; a failed preference read still
  sending; the SMS channel refusing with its reason and never being retried.
- **The preference rule** (same file): all four ranks, with a row for another
  customer and a row for another event present and correctly ignored; the
  mandatory guarantee at both the write and the read; the channel floor.
- **The store** (`store/notify_integration_test.go`, against Postgres): one row
  per scope and the upsert that keeps it that way; the resolver's single read;
  the delivery log's filters, the `problems` shorthand, the tallies, the
  retention purge; scope confinement on both tables; a deleted customer losing
  its preferences and keeping its delivery history; the migration appended and
  located by content; and the last subject per event — the newest attempt that
  carried one, a failed attempt included, an unrendered one skipped, confined
  by scope.
- **The API** (`api/notifications_integration_test.go`): the catalogue served
  with SMS declared unavailable; every event resolving to ON with no rows; a
  preference set, read back through both lenses, and deleted; the mandatory
  refusal on both routes and for the channel replacement, **and the other
  direction — a mandatory notice taking a second channel and a language, which
  is what the console may not refuse**; a row written under the API still
  ignored by the resolver; the moved sends going out and landing in the log; a
  customer reading only its own deliveries; a rendered subject per event, the
  sign-in code's real send beating its example and the statement's example
  labelled and undated.
- **The console** (`ui/src/pages/Notifications.render.test.tsx`): fifteen cases
  over the documents the Go side produces — the mandatory badge and its
  wording, the SMS reason rendered verbatim, the failure tile and the
  problems-first table, a read-only principal offered no control, the nav on
  both lenses, and the customer view where a required notice is always sent.
  Four of them hold §21.8's two halves: the Subject column carrying a rendered
  subject and no `{{`, an example labelled and a real send dated; Edit offered
  on every event with no disabled entry point; and the dialog keeping the
  switch fixed on and the required channel checked-and-locked while the second
  channel stays free.

## 22. Packages and the entitlement matrix (founder direction 2026-10-10)

The SME marketplace sells the catalog plans as hosting-style **packages** —
S, M, L, XL. Technically every feature exists for every Organization: SSL,
SSO, the web application firewall, backups, a mail server. Commercially, a
package is a **position on a ladder** (approved 2026-10-10, 0.1.61): the
larger package is visibly the better deal, and the numbers it is priced at
are the ones in the pricing workbook sent to the National Cloud team
(NC-OO-Pricing.xlsx, sheets Pricing + Packages + Inputs) — every number BSS
publishes is real, and a number the workbook does not carry is not
published. The workbook's rows, as the ladder reads them:

| Row | S | M | L | XL |
|---|---|---|---|---|
| Price per month (Target) | 2.490 | 4.490 (recommended) | 7.990 | 13.990 |
| Shape (Tier vCPU · RAM · Storage) | 1 · 2 GB · 25 GB | 2 · 4 GB · 50 GB | 4 · 8 GB · 100 GB | 8 · 16 GB · 250 GB |
| Guaranteed (headline ÷ overcommit, CPU 6×, RAM 3×) | 0.17 · 0.67 GB | 0.33 · 1.33 GB | 0.67 · 2.67 GB | 1.33 · 5.33 GB |
| Applications · Databases · Mail server · Unlimited free SSL · SSO · Standard DDoS protection · Malware scanner · 24/7 customer support | the FLOOR — on every package, never priced, no cell |
| Bandwidth (Mbps) · Disk (GB) | 50 · 25, hard cap | 100 · 50, hard cap | 250 · 100, metered | 1000 · 250, metered |
| Backup · AI SEO ready · AI website builder · Domain | Optional | Optional | Optional | Included |
| Dedicated IP address | Optional | Optional | Optional | Optional |
| Web application firewall (founder decision 2026-10-11: off the floor; the S and M add-on at 3.500 a month, the M → L gap, so M's step-up holds at 3.500 bundled = 3.500 gap) | Optional | Optional | Included | Included |
| APM · deep observability (founder decision 2026-10-11; ops, a teaser on S and M) | — (teaser) | — (teaser) | Included | Included |

BSS holds that ladder **in one place**, bills from it, and publishes it, so
the storefront's comparison table, the public calculator, the statement run
and the invoice are four readers of the same rows and cannot drift apart.

### 22.1 The model

    features(id, key, name, blurb, kind boolean|quantity|level|access,
             feature_group floor|capacity|features|access|ops|scope|resilience|service,
             unit, addon_sku, levels jsonb, teaser, sort_order)
    package_entitlements(price_book_id, plan_sku, feature_id,
                         state included|optional|not_offered,
                         included_quantity, overage metered|hard_cap|unlimited, level, note)
    package_settings(price_book_id, plan_sku, tagline, recommended, annual_months_free,
                     vcpu, memory_gb, vcpu_guaranteed, memory_gb_guaranteed, disk_gb)
    source_addons(source_id, feature_id)
    rated_lines.description

A **package** is a position on these **groups**, in this order: `capacity`,
`features` (Blueprint chart parameters we provision), `access` (platform
doors), `ops` (managed operations — console toggles and the actions we take),
`scope`, `resilience`, `service` (service levels). Platform-wide items are
the **floor**: shown once under all packages, never priced, never a cell. A
**feature** is one row, of one of four **kinds**:

- **boolean** — included / optional (an add-on with a price) / not offered;
- **quantity** — an included quantity (50 Mbps) with a `unit`, and an
  **overage policy** per cell: `metered` (the excess is billed at the
  feature's SKU, as a §22.3 allowance), `hard_cap` (nothing is billed above
  it — the platform refuses; the run reports the excess and flags the SKU
  `capped`) or `unlimited` (no allowance, nothing billed);
- **level** — an ordered list of labels on the feature (DR topology:
  `["single region", "active-passive"]`); each cell carries a `level` index,
  and an **optional** cell on a level feature means **the next level is
  purchasable** at the feature's add-on SKU. `included_from` on a level cell
  names the first package at a level above;
- **access** — a platform door (console, Gitea + IaC, the Kubernetes UI, the
  kube API and shell): included or not offered, never an add-on, never
  billed.

Every feature carries its `group`, a `teaser` flag (a not-offered cell on a
teaser feature is published as `state: "teaser"` so the storefront can say
"available on <the first package that includes it>" instead of a dash), and
keeps `key, name, blurb, unit, addon_sku, sort_order`. `addon_sku` is the SKU
that prices the feature when a package offers it as an add-on (or the next
level of a level feature) — and, for a quantity feature, the metered SKU its
included quantity is an allowance on and its excess is billed at. The key is
stable and lower-case; the matrix, the add-ons and the invoices name it, so
it cannot be renamed.

A **cell** is one feature on one package of one **price book**: the matrix
hangs off the book, per `plan.<slug>` item, because the plans book is where
the packages are priced and because a negotiated clone must be able to carry
its own packages — `ClonePriceBook` copies the cells and the settings,
deleting a book removes them. One row per (book, plan, feature); a plan with
no row for a feature reads **not offered**.

**Package settings** per (book, plan) carry what a package is besides its
cells: `tagline`, `recommended`, `annual_months_free` (the term rule) and the
**shape** — `vcpu`, `memory_gb`, their guaranteed floors
`vcpu_guaranteed` / `memory_gb_guaranteed`, and `disk_gb`. The catalog's
constants (`store.PlanShape`) are the fallback for the headline where no
settings are written; the published document reads the settings first.

The **step-up rule** is computed, never stored (`api.packagesDocument`): for
each package P with a next package N by price, `gap_month = N − P`, the
**bundled add-ons** are the features optional (or a purchasable next level)
on P and included on N (for a level, N at a level above P's), their add-on
prices on P sum to `bundled_addons_sum_month`, and `rule_holds` when that
sum is at least the gap — or when nothing is bundled, a step that makes no
such claim. It is published per package and shown on the console's Packages
tab as a check row, red where it fails.

The rules are enforced in the store, not by convention:

- a feature marked **optional** on a package **requires its add-on SKU to be
  priced in that book**; the write is refused naming the SKU and the book
  (*"backup is optional on S but its add-on SKU addon.backup is not priced in
  OpenOva plans; price addon.backup first"*). An optional feature with no
  price would be a promise the invoice cannot keep;
- a **quantity** cell is included with the quantity it includes and an
  overage policy (empty reads `metered`, which is what every cell written
  before the ladder was), or not offered — **never optional**: more of it is
  bought through its overage. A **metered** overage needs the feature's SKU
  priced in the book, or the excess would rate to nothing; a hard cap on a
  feature with no SKU is fine;
- a **level** cell's level indexes into the feature's levels; a purchasable
  next level needs a next level to exist and the add-on priced; the levels of
  a level feature may shrink only while no cell sits above the new top;
- an **access** feature refuses `optional` and carries no add-on SKU; a
  **floor** item is a boolean with no add-on and refuses every cell, and a
  feature with cells cannot move to the floor until they are removed;
- a feature is **deleted only while nothing depends on it** — no cell of any
  book, no Source that has taken it as an add-on — refused with 409 naming
  both counts and the books (`DeleteFeature`; the foreign keys RESTRICT as the
  backstop). Its kind cannot change while a package carries it, and its add-on
  SKU cannot be cleared or changed while a package offers it as optional and
  the new SKU is not priced there.

`source_addons` is the set of optional features a platform **Source** has
taken, replaced as one set by `SetSourceAddons`, which checks every key
against the Source's book and its customer's plan: an optional feature — a
boolean add-on or a purchasable next level — is taken; an **included** one
is refused as redundant (*"Unlimited free SSL is included in the M package;
there is nothing to add"*; a level at its level: *"the M package has DR
topology at active-passive and offers no level above it"*); one the package
does not offer is refused as **not offered**. The Source document carries
`addons: [...]` from then on, always present so a reader can tell "none" from
"field missing".

`rated_lines.description` is the one column the invoice needed: a 0.000 line
has to say *what* it is, and the SKU alone cannot.

### 22.2 The kinds on the bill

When a platform Source is on a plan, the plan segments of the period are
read off its own `plan.<slug>` rows (`rating.PlanSegments` — one per plan,
the longest first; a plan change inside the month gives two), each plan's
cells are loaded from the Source's book, and `rating.ApplyPackage` does the
rest, BEFORE the terms, the discounts, the true-up and the tax — the order of
operations of §15.7 is unchanged:

| kind · state | what the bill carries |
|---|---|
| **boolean, included** | a **0.000 line** per period per feature — SKU `plan.<slug>.<key>`, unit `period`, quantity 1, description *"Backup — included in XL plan"* — so the invoice shows the value the package carries. It files under the plan on the statement. **`PACKAGE_INCLUDED_LINES=false`** (chart `config.packageIncludedLines`) turns these lines off for an operator who finds them noise: the included features stay on the published document and the console, nothing else below changes |
| **boolean, optional, taken** | an **add-on line** at the add-on SKU's price for the **plan-hours** the package ran — the add-on is priced per plan-hour, in arrears (1.500 OMR/month → 18/yr → 0.00205479 per plan-hour; the package itself is a flat monthly price billed in advance since 0.1.65, §22.11) — description *"Backup — add-on to M plan"*. An add-on whose SKU the book does not price is reported as an unpriced SKU on the run, never silently billed at nothing |
| **boolean, optional, not taken** · **not offered** · **teaser** | nothing — taking a not-offered feature was refused at the Source |
| **quantity, included, metered** | an **allowance** of `included_quantity` on the feature's SKU (§22.3); the excess rates at the book's price; the breakdown reports `allowance` / `allowance_used` / `excess` |
| **quantity, included, hard_cap** | the allowance applies, the **excess is reported** in the breakdown with **`capped: true`** and **billed at nothing** — the platform should have refused it. The line is on the statement at 0 |
| **quantity, included, unlimited** | **no allowance, nothing billed**; the breakdown reports the quantity with `unlimited: true` |
| **level** | **nothing** for the level a package is at — a label is not a line, and no 0.000 line is written. The **next level**, purchasable (an optional cell) and taken by key, is an add-on line at the feature's add-on SKU per plan-hour, described *"Backups — daily · 14 days, add-on to S plan"* |
| **access** | **nothing**, ever |

A boolean add-on recorded on a Source whose package has since come to
**include** the feature is not billed twice: the included line wins and no
add-on line is written (`TestIncludedOnXLRendersZeroLineAndNoAddon`) — with
the 0.000 lines off, the rule still holds, because it is about inclusion,
not lines. Across a plan change, an included feature is named once after the
plan that ran longest, and an add-on is billed for the hours of every segment
that offered it (`TestPlanChangeInsideThePeriod`); a next-level add-on taken
on S and then M (already at that level) bills the S hours only.

Pinned: **S with backup taken** → `addon.backup` 744 plan-hour × 0.00205479 =
**1.528764**; **XL** → `plan.xl.backup` at 0.000 and no add-on line; **50 Mbps
included on S, metered, with 70 Mbps used** → 20 Mbps-hours priced for every
hour, a month of it 14,880 mbps-hours = **255.440050** at the plans book's
bandwidth rate; the same **hard-capped** → 14,880 reported in excess, `capped`,
**0.000000**; **unlimited** → **0.000000**, no allowance; the **next level of
backups on S at 1.500** → **1.528764** for 744 h; a level and a door → no
line (`internal/rating/packages_test.go`, `packages_ladder_test.go`, and the
same numbers end to end in `TestIntegrationPackagesMatrixAddonsAndBilling`).

The **not-sold-per-use rule** is per SKU since the ladder: a `k8s.*` meter a
plans-selling book does not price is the allocation basis, never "unpriced",
and the plans book may price `k8s.pvc_gb` so a package's disk overage can be
metered while `k8s.vcpu` / `k8s.mem_gb` stay the basis beside it
(`rating.Run` and `store.costNotSoldPerUseExpr`, the same rule in Go and
SQL). A pay-per-use book sells no plan, so a meter it forgot is still a
hole.

### 22.3 Quantity features ARE allowances

A quantity feature that is included is not a second mechanism beside §15.1.
`ApplyPackage` turns the included quantity into an allowance per SKU
(`Terms.Included`), and `shapeFor` adds it to the plan item's allowance and
the contract's allowance exactly as a contract allowance adds to the plan's —
one allowance path, three origins (`TestPackageAllowanceAddsToPlanAndContractAllowances`:
10 + 20 + 30 = 60). Step 1 of the order of operations then takes it off the
top of the quantity, the tiers price the rest, the breakdown reports
`allowance` / `allowance_used` / `excess` as it does for any allowance. The
overage policy rides the same shape: `Terms.Capped` keeps the allowance and
zeroes what is above it, `Terms.Unlimited` drops the allowance and zeroes
the lot.

The included quantity is a **rate** for a per-hour SKU: 50 Mbps on S for 744
plan-hours is 50 × 744 = 37,200 mbps-hours, the arithmetic a contract's
"10 Mbps pipe" already uses (`7,440 mbps-hour` on Gulf Retail's agreement).
A SKU whose unit is not per hour (a GB kept) is included once per period. It
never rolls over. For a metered excess to be billed, the SKU has to be
priced in the plans book — which is why the seeder prices `eip.bandwidth_mbps`
and `k8s.pvc_gb` there, at the National Cloud list rates, borrowed rather
than minted (§7.2), and why the store refuses a metered cell whose SKU is
not.

### 22.4 The API

| Route | Permission | What it does |
|---|---|---|
| `GET /features` · `GET /features/{id or key}` | `metering.read` at the Sovereign (a partner is refused like the provider's books) | the features in matrix order, with the `groups` |
| `POST /features` · `PATCH /features/{id}` · `DELETE /features/{id}` | `rating.manage` | create (key, name, blurb, kind, group, unit, addon_sku, levels[], teaser, sort_order, icon_id, icon_bg); edit everything but the key (`icon_id` / `icon_bg` `""` clears, §22.10); delete, `409` with `{cells, books, sources}` while depended on |
| `GET /pricebooks/{id}/packages` | the book's read guard | **the packages document** below, for the console |
| `PUT /pricebooks/{id}/packages/{plan_sku}/features/{feature}` | `rating.manage` | one cell: `{state, included_quantity?, overage?, level?, note?, addon_monthly?}`. `addon_monthly` prices the feature's add-on SKU in the book in the same write (annual = × 12, unit through the book's divisor) — for a boolean add-on and for the next level of a level feature; a quantity feature's SKU is priced per unit on the Items tab. A note, quantity, overage or level left out keeps the one that is there |
| `DELETE /pricebooks/{id}/packages/{plan_sku}/features/{feature}` | `rating.manage` | removes the cell; the package reads not offered |
| `PUT /pricebooks/{id}/packages/{plan_sku}/settings` | `rating.manage` | the package settings, whole: `{tagline, recommended, annual_months_free, vcpu, memory_gb, vcpu_guaranteed, memory_gb_guaranteed, disk_gb, icon_id, accent, badge}`; months free 0–12, every shape value a non-negative number or absent; `accent` `#RRGGBB`, `badge` at most 24 characters, `icon_id` a stored icon (§22.10) — each absent = none |
| `PUT /feature-groups/{key}` | `rating.manage` | `{icon_id}` — the group's icon (`""` clears); the group names stay the product's (§22.10) |
| `POST /icons` · `GET /icons` · `DELETE /icons/{id}` | `rating.manage` · `metering.read` · `rating.manage` | the icon store (§22.10): upload the raw bytes under their content type, list without the bytes, delete — `409` with `{features, groups, packages}` while anything shows it |
| `GET /public/icons/{id}` | none — public like the document, its own rate budget | the bytes, `Cache-Control: public, max-age=31536000, immutable`, `X-Content-Type-Options: nosniff`, a sandboxing CSP; `404` for an unknown id |
| `PUT /customers/{id}/sources/{sid}/addons` `{addons: [key…]}` | `customers.manage` on the customer, like the Source's price book | replaces the set; refusals as §22.1 |
| `PUT /customers/{id}/sources/{sid}/overage` `{overage_mode, grow_ceiling?, spend_limit_month?}` | `customers.manage` on the customer, like the add-ons | the Source's overage mode, written whole (§22.11) |
| `GET /public/packages` | none — the session middleware skips `/api/v1/public/`, CORS and the rate limit as the catalog's | the same document, `Cache-Control: public, max-age=60` |

**The packages document** is the storefront's contract, and the console reads
the identical bytes (`TestIntegrationPackagesMatrixAddonsAndBilling` compares
the two bodies). The storefront builds against exactly this:

    {"currency": "OMR", "price_book": "OpenOva plans", "prices_as_of": "2026-10-10",
     "groups": [{"key": "capacity", "name": "Capacity"}, {"key": "features", "name": "Features"},
                {"key": "access", "name": "Access"}, {"key": "ops", "name": "Managed operations"},
                {"key": "scope", "name": "Scope"}, {"key": "resilience", "name": "Resilience"},
                {"key": "service", "name": "Service level"}],
     "floor": [{"key": "ddos", "name": "Standard DDoS protection", "blurb": "…"}, {"key": "ssl", …},
               {"key": "sso", …}, {"key": "databases", …}, …],
     "packages": [{"sku": "plan.m", "name": "M", "tagline": "", "price_month": "4.490",
                   "recommended": true, "annual_months_free": 0,
                   "shape": {"vcpu": 2, "memory_gb": 4, "vcpu_guaranteed": 0.33, "memory_gb_guaranteed": 1.33, "disk_gb": 50},
                   "step_up": {"next_sku": "plan.l", "next_name": "L", "gap_month": "3.500",
                               "bundled_addon_keys": [], "bundled_addons_sum_month": "0.000", "rule_holds": true},
                   "includes": {"vcpu": 2, "memory_gb": 4, "bandwidth_mbps": 100, "disk_gb": 50}}, …],
     "features": [{"key": "backup", "name": "Backup", "blurb": "…", "group": "resilience", "kind": "boolean",
                   "addon_sku": "addon.backup", "teaser": false,
                   "cells": {"plan.s": {"state": "optional", "addon_sku": "addon.backup", "price_month": "1.500",
                                        "included_from": "plan.xl"},
                             …, "plan.xl": {"state": "included"}}},
                  {"key": "bandwidth", "name": "Bandwidth", "group": "capacity", "kind": "quantity", "unit": "Mbps",
                   "teaser": false,
                   "cells": {"plan.s": {"state": "included", "quantity": 50, "overage": "hard_cap"},
                             "plan.l": {"state": "included", "quantity": 250, "overage": "metered"}, …}},
                  {"key": "dr_topology", "name": "DR topology", "group": "resilience", "kind": "level",
                   "levels": ["single region", "active-passive"], "teaser": false,
                   "cells": {"plan.s": {"state": "included", "level": 0, "included_from": "plan.xl"}, …,
                             "plan.xl": {"state": "included", "level": 1}}},
                  {"key": "vuln_dashboard", "group": "ops", "kind": "boolean", "teaser": true,
                   "cells": {"plan.s": {"state": "teaser", "included_from": "plan.m"}, "plan.m": {"state": "included"}, …}},
                  {"key": "gitea_iac", "group": "access", "kind": "access",
                   "cells": {"plan.s": {"state": "not_offered", "included_from": "plan.m"},
                             "plan.m": {"state": "included", "note": "read"}, "plan.l": {"state": "included"}, …}}]}

Icons and branding (§22.10) are additive and every key is **omitted when
unset — never `null`, never `""`**: `groups[].icon`, `floor[].icon`,
`features[].icon` = `{"src": "/api/v1/public/icons/<sha256>", "alt": "<the
item's name>", "bg": "#RRGGBB"}` (`bg` only on a feature or floor item, and
only when set), `packages[].icon` (alt = the package's name), and
`packages[].accent` / `packages[].badge`. `src` is a **path** relative to
the origin that serves the document; a reader resolves it against the
document's URL.

A quantity feature names no `addon_sku` in the document: its SKU is the meter
of the units above what a package includes, not an add-on, and the offer
contract's `addon_sku` is an add-on (`^addon\.`). The price of such a unit is
the meter's, in the package's `grow.overage_rates`; the feature row keeps the
meter as its `addon_sku`, and the rating bills the excess at it.

A level cell with a purchasable next level carries it:
`{"state": "included", "level": 0, "next_level_addon": {"addon_sku": "addon.backup_daily", "price_month": "1.500"}}`
— a level is always something the package has, so its published state is
`included` and the add-on is the next level.

Money is a **string at the currency's minor unit** — `price_month` is the
unit price × 730 rounded **once** (`rating.MonthlyAt`), 4.490 for M, 1.500
for the backup add-on; `gap_month` and `bundled_addons_sum_month` likewise.
Shape values and quantities are **numbers**, trimmed (`0.33`, never
`0.3300`). Packages are ordered by price and features by their sort order;
every package has a cell for every feature (not offered when the book has no
row); `included_from` names the cheapest package that includes the feature
(for a level, the first package at a level above) and is omitted when none
does; `includes` is kept for the storefront that reads it today — the
shape's headline and every quantity feature the package includes, keyed
`<feature key>_<unit>` (bandwidth_mbps, disk_gb). Only features with at least
one cell in the book are published; the floor is published from the floor
group whether or not a cell exists (none can). The document is built by
`api.packagesDocument` from the book, its cells, its settings and the
features, pure, and pinned by `TestPackagesDocumentShape`.

**The public estimate** takes an add-on as an SKU line **by the month**:
`{"sku": "addon.backup", "quantity": 1, "months": 3}` — an item priced per
plan-hour is a whole month like the plan it extends, so `hours_per_month` is
refused on it and `months` is allowed (every other SKU keeps refusing
`months`). Rated quantity = quantity × 730 × months, through the same
`rating.PriceEstimate`. The estimate lines are unchanged by the ladder. The
catalog's **plan deck** (`GET /public/catalog`, `plans[]`) names a plan's
shape from the package settings where they are written and from the
catalog's constants otherwise, so the deck and the package table on the
same page say the same vCPU.

### 22.5 The console

**Price book → Packages tab** (the book page's two-tab strip, Items and
Packages; Items is the default and unchanged): the book's plan items as
columns — each headed by its price per month, its tagline, its shape (the
headline with the guaranteed floors in small type under it), a
**Recommended** badge from the settings and a **Settings** button that opens
the package-settings modal (tagline, recommended, months free on an annual
term, the five shape fields) — a **Step-up check** row under the header
(*"gap 7.000 · bundled add-ons 10.000 OMR ✓"*, or red *"✗ raise add-on
prices"*; *"top package"* on the last), then the features as rows **grouped
under their group heading** in the document's order, each cell a chip in its
kind's words: *Included*; *+ 1.500 OMR / month* with *included from XL* under
it; *50 Mbps* with *hard cap* / *metered* / *unlimited* under it; a level's
label with *active-passive + 8.000 OMR / month* under it when the next level
is purchasable; *from M* on a teaser (a dashed chip); *Not offered*. Clicking
a cell opens the cell modal **for its kind**: a boolean's three states and
add-on price; a quantity's quantity and overage select; a level's level
select, the "next level purchasable" tick and its price; an access door's
open or not; a note on every kind; *Remove cell*. **Add feature** and **Add
floor item** open the feature modal (key, name, blurb, group, kind, unit,
add-on SKU, levels one per line, teaser, sort order — a floor item is a
boolean with no kind, add-on or teaser to choose); every row has **Edit** and
**Delete**, the delete refused with the server's sentence naming what still
depends on the feature. The **floor items** are a strip under the matrix,
each with its own Edit and Delete, never a row. Every feature the Sovereign
has is shown, including one not yet in this book, which reads not offered on
each package and says so. No form sits on the page; every write is a modal
from the row, the cell or the column (#6946).

**Icons and branding** (§22.10): each feature row and floor item shows its
icon on its tile before the name, each group heading its icon and an
**Icon** button (the group-icon modal), each column its accent as a top
border, its badge as a chip in the accent and its icon beside the name;
nothing is drawn where nothing is set. The feature modal and the package
settings modal carry the **icon field** — a preview, **Upload** (a file input
whose file is POSTed raw to `/icons`, refused before sending when it is not
an SVG / PNG / WebP or is over 64 KiB), **Choose existing** (a grid of
`GET /icons` inside the same modal) and **Remove** — and the colour inputs
(the feature's icon background; the package's accent) and the badge text.

**Customer → Sources tab**: an **Add-ons** column on every platform source —
the keys taken as chips, *none* otherwise — and **Manage add-ons**, which opens
a modal listing what the customer's package offers as a paid add-on (read
from the Source's own book's packages document): the optional boolean
features and the purchasable next levels, with their price and the *included
from XL* hint, the taken ones ticked, a *Taking: Backup (+ 1.500 OMR / month)*
summary, and a warning for an add-on taken earlier that the package no
longer offers. A customer on no sized package is told so. A cloud source
shows no control.

**Statement view**: the included 0.000 lines carry a `plan.<slug>.` SKU and
file under *Subscription plan*; the add-on lines under *Package add-ons*;
both show their description under the SKU, exactly as the true-up shows its
explanation.

### 22.6 The public calculator

The **Platform plans** family of `/estimate` is the **package comparison
table** when the Sovereign publishes packages (`GET /public/packages`;
without it the family stays the plain row it was): S / M / L / XL as columns
with the price per month, the tagline, the shape with *"x guaranteed"* in
small type, the **Recommended** badge from the document and a *Choose*
button; then the rows **grouped like the storefront** — ✓ Included, a tick
box with *+ 1.500 OMR / month* and *included from XL* on an optional feature,
a quantity with *hard cap* or *more billed per use* under it, a level's label
(and a tick with its price where the next level is purchasable), ✓ / — on an
access door, *from M* on a teaser, — where not offered; the **floor** once
as a strip under the table. When the add-ons ticked under a package are all
included on the next package and are worth the step, the **step-up hint**
appears in that column — *"L includes all of this for 7.000 OMR more"* — with
a button that chooses the next package instead (the ticks it does not include
stay). **Choosing a package adds its plan line at once; the add-ons ticked
under it add their add-on lines**, by the month like the plan. Edit opens the
plan configurator, which carries the same add-on tick boxes beside months and
Organizations. The page merges the packages document onto the catalog
(`PublicCatalog.packages`); the model (`addonLines`) drops a ticked feature
the chosen package includes, so moving an item from M to XL drops the backup
line by itself. The estimate lines are unchanged. The other families are
untouched. The table draws the document's icons, tiles, accents and badges
(§22.10) exactly as the console does, every `src` resolved against the
document's URL; an item without an icon draws no box.

The document is read **from the browser**, cross-origin: the storefront is `https://marketplace.<fqdn>` and the API is `https://chargeback.<fqdn>`, so the public routes must answer the storefront's `Origin` or the fetch is blocked and the storefront silently falls back to the catalog deck — which is exactly what hw307 showed on 2026-10-10 with 0.1.57: the document was live, the table never rendered. Since 0.1.58 the chart always adds the Sovereign's own storefront origin to `PUBLIC_CALCULATOR_ORIGINS` (`chargeback.publicOrigins` in `_helpers.tpl`, after the operator's `publicCalculator.origins`), and the render contract pins it. The storefront fetch is a simple GET (`mode: cors`, `credentials: omit`, `Accept` only), so no preflight is involved; `OPTIONS /api/v1/public/` is answered all the same.

### 22.7 The seeder

`cmd/seed-history` writes the ladder onto the showcase plans book, through
the API and idempotently (`ensurePackages`, the rows in
`internal/synth/packages.go` — every number from the workbook, and the four
add-on prices that are **derived** from the step-up rule rather than read
from a cell are flagged *"derived from the step-up rule; confirm"* in the
seeder's source comment and here, **never on the cell**: a cell note is
published with the document (§22.4) and would reach the storefront, which
at 0.1.61 it did; since 0.1.62 the seeder writes these cells with no note
and its integration test fails on any published note that says "confirm"
or "to be decided"):

- the five add-on SKUs priced as plan-hour items — backup 1.500, AI SEO
  2.000, AI website builder 2.000, domain 0.500 a month (so that L → XL, gap
  6.000, holds: 1.5 + 2 + 2 + 0.5 = 6.000; S → M and M → L bundle nothing
  and hold), and the dedicated IP at the rate card's **Elastic IP list, 250
  OMR a year** (20.833 a month, discount 0 — cost-based; the remark *"EIP
  list price; discount to be decided"* is the seeder's and this section's,
  not a cell note) — merged, an item the
  operator priced is never re-priced; the two meters, `eip.bandwidth_mbps`
  and `k8s.pvc_gb`, at the National Cloud list rates (150.38 and 2.00 a year
  per unit);
- the **four plan prices converged to the workbook's Target** — 2.490 /
  4.490 / 7.990 / 13.990 a month, annual = × 12. This is the one re-pricing
  the command does: the product creates the plans book at the catalog's
  constants (S 5 · M 9 · L 16 · XL 30 before #7909; since then the default
  offer's own 2.490 / 4.490 / 7.990 / 13.990, §22.12), the approved ladder is priced at the sheet,
  and the derived add-ons hold only against those gaps. Written only where
  a price differs, logged when it is, and **not restored by `--purge`** —
  the plans are the product's. Aligning the catalog's own seed is a
  follow-up outside this module;
- the **28 features** by key (created, or brought back to the ladder when
  they differ, else left alone): the **eight floor items** the sheet marks
  Included everywhere — applications, databases, mail, ssl, sso, ddos,
  malware_scanner, support — which lose any cell an earlier baseline
  gave them and move to the floor; since 2026-10-11 the web application
  firewall (`waf`, group features, `addon.waf` at 3.500 a month, sort order
  7) is optional on S and M and included on L and XL, and APM (`apm`, ops,
  a teaser, sort order 15) is included on L and XL — a feature's
  `synth.Feature.SortOrder` pins its sort order where it is not its place; **capacity** bandwidth 50 / 100 / 250 /
  1000 Mbps and disk 25 / 50 / 100 / 250 GB, metered on all four since
  §22.11 (the customer's capped or grow mode decides); **features** AI SEO and AI website builder, optional
  on S / M / L and included on XL; **access** console click-install on all,
  Gitea + IaC from M (*"read"* on M), the advanced Kubernetes UI from L, the
  kube API / shell (Guacamole) + PAM on XL; **ops** the vulnerability
  dashboard (S teases it) from M, compliance / SRE checks (S and M tease)
  from L, audit log · uptime reports and cost explorer · anomaly alerts from
  M, automated patching from L, proactive maintenance · auto-remediation on
  XL; **scope** domain optional on S / M / L and included on XL, the
  dedicated IP optional on all four; **resilience** backup optional on
  S / M / L and included on XL, and the DR topology as a level — single
  region on S / M / L, active-passive on XL, no add-on. The blurbs carry no
  number the workbook does not;
- each package's **settings** — the shape and the guaranteed floors from the
  sheet, M recommended, no tagline, no annual term rule — written whole when
  anything differs;
- every cell written only when it differs (a not-offered cell is written,
  so the matrix is complete: 18 features × 4 = 72 cells). A second run
  writes nothing, which `TestShowcasePackagesAreSeededBilledAndPurged`
  holds on the audit log and on `updated_at` of the cells and the settings;
  a converged earlier baseline is `TestLadderConvergesTheEarlierBaseline`;
- the **icons and branding** (§22.10) from
  `internal/offer/icons/manifest.json`: the 32 vendored SVGs uploaded
  where BSS does not hold them (content-addressed, so a second run uploads
  nothing), every one of the 27 features and floor items given its icon and
  a tile colour per group (in the feature's create or PATCH), the seven
  groups their icon, and the four packages an accent ramp — S `#93C5FD`,
  M `#3B82F6`, L `#1D4ED8`, XL `#1E3A8A` — with the badge *Most popular* on
  M, the recommended one (in the settings, written whole). The same
  manifest drives `scripts/apply-package-icons.py`, which brands a running
  BSS through its API (`--base`, `--email` for the trusted header,
  `--dry-run`), writing only what differs.

**Nizwa Fintech**'s platform Source takes the **backup** add-on (optional on
S, M and L, which are its showcase plans), so each of its showcase statements
carries the add-on line beside the plan's included 0.000 lines (three on M:
the vulnerability dashboard, the audit log, the cost explorer) and its
hard-capped disk at 0. `--purge` removes the cells, the settings, the add-on
and meter rates and the features it made — a feature an operator's other
book still carries, or a real Source has taken, stays
(`TestPurgeKeepsAFeatureAnotherBookStillCarries`); the plans themselves are
the product's and stay priced, at the workbook's prices. It removes the
group icons that name a vendored icon, then every vendored icon nothing
still shows — a feature an operator kept keeps its icon.

### 22.8 Tests

`internal/rating/packages_test.go` — the plan segments read off a Source's
rows; S with backup taken priced for its plan-hours and named; XL rendering
the 0.000 line and never the add-on; 50 Mbps included with 70 used leaving 20
per hour and 14,880 a month, through `ApplyTerms`; the package allowance
adding to the plan's and the contract's; a plan change inside the period; the
unpriced add-on reported; `MonthlyAt` rounding once at the minor unit.
`internal/rating/packages_ladder_test.go` — the hard cap billing 0 with the
excess reported and flagged; unlimited billing 0 with no allowance; a level
and a door billing nothing; the next level of backups billing 1.528764 for
744 h and the S hours only across a plan change; the included lines turned
off leaving the add-on, the allowance and the cap alone.
`internal/api/packages_test.go` — the published document's shape: the groups
in order, the floor apart, packages by price with settings, shape and the
step-up holding on one gap and failing on the other, money strings, each
kind's cell, `included_from`, the teaser, `includes` and the trimming of
numbers. `internal/api/packages_integration_test.go` — features created in
every kind, refused on a duplicate key, a quantity without a unit, a bad key,
a level with one label, a door with an add-on, a floor item with one, an
unknown group; every cell rule of §22.1; the add-on priced by the cell write;
the settings route and its refusals; the console and public documents byte
for byte the same with their cache headers; the Source's add-ons taken and
refused as redundant, not offered, or a level with nothing above; the July
bill with the plan line, the add-on line, the included 0.000 line, the
metered bandwidth allowance and the hard-capped disk at nothing, the vCPU
meter still the basis, to the digit; the feature in use refused on delete
and allowed once free; the clone carrying the matrix and the settings; who
may; the public estimate pricing an add-on by the month and refusing hours on
it. `cmd/seed-history/packages_integration_test.go` — §22.7: the ladder
exactly, the sheet's prices and shapes on the document, the step-up holding
on every gap, the idempotent second run, Nizwa's bill, the purge, the
earlier baseline converged. `ui/src/lib/packages.test.ts` — every pure rule
the pages draw by: the cell words per kind, the grouping, the shape, the
step-up check and hint, the add-ons offered and the lines they become.
`ui/src/pages/PriceBookEdit.packages.render.test.tsx` — the columns with
shape and badge, the step-up row green and red, the rows grouped under their
headings, every kind of chip, the feature not yet in the book, the floor
strip, the tab strip; the level, quantity and feature editors rendered.
`ui/src/components/PackagesPanel.cell.dom.test.tsx` — a quantity cell and a
level cell saved from the panel, the PUT bodies pinned.
`ui/src/panels/SourcesPanel.addons.render.test.tsx` — the Add-ons column and
the modal. `ui/src/pages/EstimatePublic.packages.dom.test.tsx` — the
comparison table walked: the grouped rows and every kind of cell, the floor,
the step-up hint appearing when the ticked add-ons are worth the step and
choosing the next package, choosing M with Backup ticked producing the two
lines and the request by the month, Edit re-opening the configurator with
the add-on ticked, XL offering no backup tick. The icon tests are listed in
§22.10.

### 22.9 The hand-over — what the adapter reads off the Organization (0.1.59, #6971 item 8)

The storefront sells a package and its add-ons; the billing order records
them; the Organization that is created from the order carries them in an
OPTIONAL `spec.commerce` block (`products/catalyst/chart/crds/organization.yaml`):

| Field | Meaning | What BSS does with it |
|---|---|---|
| `spec.commerce.packageSKU` | the package chosen on the comparison table, `plan.m` | consistency check against `spec.planSlug`; the plan itself when `spec.planSlug` is absent |
| `spec.commerce.addons[]` | the BSS add-on SKUs bought with it, `addon.backup` — BSS SKUs only, the emitters filter out catalog add-on ids | the Source's add-on set, by feature key |
| `spec.commerce.priceSource` | `catalog` or `bss:<price_book>@<prices_as_of>` | provenance, logged |
| `spec.commerce.orderID` | the billing order row | provenance, logged |

The OpenOva adapter (`internal/adapter/openova/orgsync.go`, PROFILE=sovereign)
reads the block on every Organization sync, tolerantly: an absent block, a
block that is not a map, a field of the wrong type — each reads as "nothing to
attach", never as an error. The block is absent on the sovereign-admin door
(no order) and on every Organization that predates the field, and the
organization-controller does not reconcile it. No new entity type: these are
optional fields on the Organization, read by the adapter that already mirrors
the Organization into its customer and platform Source.

**Add-ons.** Each SKU in `addons[]` is mapped to the feature whose `addon_sku`
equals it (§22.1, `Feature.AddonSKU`, one `ListFeatures` per sync that carries
add-ons). The resolved feature keys become the platform Source's add-on set
through `SetSourceAddons` — the same write the console's
`PUT /customers/{id}/sources/{sid}/addons` makes, with the same refusals — and
ONLY when the resolved set differs from the Source's current `addons`, so a
resync is idempotent and writes nothing when nothing changed. It runs after
the Source is on its book and the customer on its plan, which is what every
key is checked against.

The rule that keeps the console authoritative: **an Organization whose block
is absent, or whose `addons` is absent or empty, drives nothing — the add-ons
a sovereign-admin set by hand stay exactly as they are.** Only an explicit,
non-empty `spec.commerce.addons` replaces the set. An order whose SKUs are all
unknown applies nothing for the same reason. The one exception is an order that
changed the purchase of an Organization that exists (the annotation
`catalyst.openova.io/ordered-at`): it says the whole purchase, so its empty list
takes the add-ons off and they are billed no longer.

Nothing here fails the sync; the customer and its Source have already synced
and the bill must not hinge on an add-on:

- a SKU no feature carries → WARN naming the Organization, the SKU and the
  order; skipped, the rest applied;
- a key the store refuses — the package INCLUDES the feature already
  (redundant), does not OFFER it, or the Source has no book yet → WARN with the
  store's own sentence (`backup is included in the XL package; there is nothing
  to add`), the Organization, the SKUs and the order. The store's write is
  all-or-nothing, so the Source keeps the add-ons it had; the hourly resync
  tries again once the matrix or the plan has been put right.

**Package and plan.** `spec.planSlug` stays the source of the plan
(`Customer.PlanSlug`): the controller renders the quota from it and the bill
must follow the same number. When `packageSKU` is present and
`store.PlanSKU(planSlug)` differs from it, the adapter WARNs once per sync
(Organization, plan slug, package SKU) and changes nothing. When
`spec.planSlug` is absent and `packageSKU` is a package — `plan.<slug>` where
the slug is a catalog plan that produces a plan line (`store.ValidPlanSlug` and
`store.PlanBillable`; flexi has no package) — the plan is taken from the
package, so an Organization the storefront created with only the commerce
block still bills what it bought. Anything else keeps the controller's default
`s`, and the mismatch WARN says so.

**Provenance.** Neither the customer nor the Source has a free field for an
order, and no column is added for one: `priceSource` and `orderID` are logged
at Info when the customer first appears and when its add-ons are attached, and
left there.

Tests: `internal/adapter/openova/orgsync_test.go` (`TestReadOrgCommerce`,
`TestSyncOrganizationAttachesAddonsFromOrder`,
`TestSyncOrganizationRefusedAddonIsLoggedNotFatal`,
`TestSyncOrganizationUnknownAddonSKUIsSkipped`,
`TestSyncOrganizationAbsentCommerceLeavesHandSetAddons`,
`TestSyncOrganizationPackageSKUMismatchWarnsAndKeepsPlanSlug`,
`TestSyncOrganizationPackageSKUAloneSetsThePlan`) against the in-memory fake,
which mirrors `SetSourceAddons`' refusals; `adapter_integration_test.go`
`TestIntegrationCommerceAddonsAgainstStore` on real SQL — the `source_addons`
row written once, a resync leaving its `taken_at` untouched, the XL refusal
not failing the sync.

### 22.10 Icons and branding (founder direction 2026-10-10, 0.1.63)

The storefront's package table shows a logo or an icon beside every feature,
floor item, group and package, a coloured tile under a feature's icon, an
accent and a badge on a package's column — and **none of it is hardcoded in
the storefront**. BSS defines every visual and publishes it through the
packages document; the storefront, the public calculator and the console
render what the document names.

    icons(id text PK = lower-case hex SHA-256 of the bytes, content_type, bytes bytea, created_at)
    features.icon_id → icons, features.icon_bg "#RRGGBB"
    feature_group_settings(key PK, icon_id → icons)
    package_settings.icon_id → icons, .accent "#RRGGBB", .badge ≤ 24 characters

**Content-addressed.** An icon's id is the hash of its bytes, so the same
file always lands on the same id, an upload is idempotent (`201` the first
time, `200` after, nothing written) and a URL never changes meaning — which
is what lets the public GET say `immutable` for a year. Every reference is a
foreign key that RESTRICTs, and `DeleteIcon` refuses first with `409`
naming how many features, groups and packages still show the icon. An
unknown `icon_id` on any write is `400` (*"there is no icon …; upload it
first"*), never a broken image on the storefront.

**The gate** (`store.ValidateIcon`). At most 64 KiB (`413` above it at the
route). `image/png` and `image/webp` must start with their own magic bytes
(`\x89PNG…`, `RIFF….WEBP`). `image/svg+xml` must be UTF-8 and parse as XML
with one `<svg>` root, and is refused for a `<!DOCTYPE` or `<!ENTITY` (the
entity-expansion and external-entity doors), a processing instruction other
than the XML declaration, a `<script>` or `<foreignObject>` anywhere, any
`on*` attribute, any `href` / `xlink:href` that does not start with `#`, and
any `javascript:` value. Any other content type is `415`.

**Served public** at `GET /api/v1/public/icons/{id}` — under the
`/api/v1/public/` prefix the session middleware skips, the OIDC gate lets
through and the CNP admits, with the document's CORS — and with
`Content-Type` as stored, `Cache-Control: public, max-age=31536000,
immutable`, `ETag`, `X-Content-Type-Options: nosniff`,
`Content-Security-Policy: default-src 'none'; style-src 'unsafe-inline';
sandbox` (an SVG opened directly runs nothing) and
`Cross-Origin-Resource-Policy: cross-origin`. The route charges its **own**
per-address budget, ten times the calculator's: one storefront page loads
every icon of the table at once, and must not spend the budget the document
and the estimates need.

**In the document**: see §22.4 — `icon` on groups, floor items, features and
packages, `accent` and `badge` on packages, every key omitted when unset.
`alt` is the item's own name; `bg` only on a feature or floor item. The
console and the storefront resolve `src` against the document's URL
(`ui/src/lib/icons.ts` `resolveIconSrc`).

**Writes**: a feature's icon and tile ride on `POST` / `PATCH /features`
(`""` clears); a group's on `PUT /feature-groups/{key}`; a package's icon,
accent and badge on its settings, written whole (left out = none). Colours
are stored upper-case. A clone of the book carries the package branding
with the rest of its settings.

**Seed data**: the SVGs under `internal/offer/icons/` (moved from
`cmd/seed-history/icons/` by #7909: the default offer names them, §22.12) — brand logos from
Simple Icons (CC0: `gitea`, `kubernetes`; Let's Encrypt and Keycloak are NOT
vendored, their Simple Icons entries are CC-BY-NC-4.0 and a custom trademark
licence) and generic icons from Lucide (ISC, some MIT via Feather), each
named with its source in `icons/LICENSES.md`. Lucide's `currentColor`
renders black inside an `<img>`, so the vendored copies draw in the mid-tone `#475569`, which reads on a light and a dark page alike (every feature also has a light tile);
the Simple Icons copies carry the brand colour as `fill`.
`icons/manifest.json` maps every feature, group and package (§22.7).

Tests: `internal/store/icons_test.go` (`TestValidateIcon` — every refusal
above and the shapes that pass, `TestIconIDAndColour`);
`internal/api/icons_integration_test.go`
(`TestIntegrationIconsUploadServeReferenceAndPublish` — the upload twice,
one row and one audit entry, the size cap, `415`, every SVG refusal, an
in-document `#id` accepted, a PNG declared and refused as WebP and an SVG as
PNG, who may, the public GET's headers without a session, `404` for an
unknown or malformed id, the list with its references, an unknown icon and a
malformed colour refused on a feature, a group and a package, a long badge
refused, the console and public documents byte for byte the same with the
icons present where set and absent where not, the delete refused with the
counts, then allowed once every reference is cleared;
`TestIntegrationPublicIconCORSAndBudget` — the storefront origin answered, an
unlisted one not, the icon budget spent at twenty while the document still
answers); `internal/api/packages_test.go` `TestPackagesDocumentShape` (a
group, a floor item, a feature with a tile, a package with icon, accent and
badge; the keys absent everywhere else, never `null` or `""`);
`cmd/seed-history/icons_test.go` `TestShowcaseIconsPassTheValidator` (each
vendored SVG passes the gate, carries no `currentColor`, is named in
LICENSES.md; the manifest covers every feature, group and package, the
badge on the recommended one only) and the seeder integration test (32
icons, 27 features with an icon and a tile, 7 groups, the accent ramp, the
badge on M, nothing written on a second run, the purge removing them);
`ui/src/lib/icons.test.ts`; `ui/src/panels/estimate/Packages.icons.render.test.tsx`
(the calculator draws each icon from the API's origin, the tile, the accent
border and the badge, and nothing from an unbranded document);
`ui/src/components/PackagesPanel.icons.dom.test.tsx` (the tab shows every
icon, tile, accent and badge and nothing where unset; a stored icon and a
tile picked and PATCHed; an upload POSTed raw under its type, a GIF refused
before sending, Remove; the settings saved whole with icon, accent and
badge; a malformed accent refused; a group's icon set from its heading).

### 22.11 Capped or grow — the commitment and the usage above it (founder direction 2026-10-10, 0.1.64; prepaid, flat, the spend stop and the disk cap 0.1.65)

A package is a **prepaid monthly commitment** — S 2.490, M 4.490, L 7.990,
XL 13.990 OMR **a month**, whatever the month's length — and its shape —
vCPU, memory, disk, bandwidth — is an **allowance** consumed first (§22.3,
§15.1). The package is billed **in advance**, one period ahead; what happens
at the allowance is the **customer's** choice, per subscription — per
platform Source — and no longer a property of a cell:

| Mode | The quota | Above the allowance |
|---|---|---|
| **`capped`** (the default) | the package headline (§2.0a): limits.cpu / limits.memory, and the **application disk** (the in-vCluster `app-storage` quota, below) | **nothing is billed**: every quantity feature reads as a hard cap whatever its cell's overage says; the excess is reported `capped` and billed at 0 (§22.2) |
| **`grow`** | raised to a **ceiling** (limits.cpu / limits.memory and the application disk; requests stay the guaranteed share) | billed **in arrears** at the package's **overage rates**, at most up to the monthly **spend limit**, which **stops** the usage above the package when reached |

The package says only **whether grow is allowed**, its **ceiling** and its two
**compute rates** (`package_settings`). The cell's `overage` (`metered` /
`hard_cap` / `unlimited`) is kept for compatibility: an `unlimited` cell stays
unlimited in both modes; `metered` and `hard_cap` are decided by the mode.
**"Flexi" is retired**: grow on any package IS pay as you go above a
commitment. An Organization still on `spec.planSlug: flexi` is mapped to
**S in grow mode on reconcile** — the organization-controller renders the S
quota with the grow ceiling, and the adapter (`readOrg`) syncs the customer
as plan `s` with `overageMode: grow` (unless the order states a mode), so the
Source moves from the "Organization PAYG" book back to the plans book
(`assignPlatformBook` re-points a source on the other managed book) and is
rated as S grow from then on. Nothing sells or rates flexi any more; the
pay-per-use book stays ensured for the history rated on it
(`TestSyncMapsTheRetiredFlexiPlanToSGrow`, `TestReadOrgMapsTheRetiredFlexiPlanToSGrow`).

**The rates** (founder pricing sheet 2026-10-10). Pay per use is the package's
own unit price plus 10 % (§2.9a's rule, now per package), a unit being 1 vCPU
+ 2 GB, split into a vCPU part and a GB part:

| Package | unit price | × 1.1 | `overage_vcpu_month` | `overage_mem_gb_month` | ceiling (default and maximum) |
|---|---|---|---|---|---|
| S | 2.490 / 1 | 2.739 | 1.992 | 0.374 | XL shape: 8 vCPU · 16 GB · 250 GB · 1000 Mbps |
| M | 4.490 / 2 = 2.245 | 2.470 | 1.796 | 0.337 | XL shape |
| L | 7.990 / 4 = 1.998 | 2.197 | 1.598 | 0.300 | XL shape |
| XL | 13.990 / 8 = 1.749 | 1.924 | 1.399 | 0.263 | **twice** the XL shape: 16 · 32 · 500 · 2000 (otherwise XL could not grow) |

Disk and bandwidth above the allowance are **flat** on every package — the
book's `k8s.pvc_gb` at 0.423 a GB-year (0.035 a month) and `eip.bandwidth_mbps`
at 15.038 a Mbps-year (1.253 a month). **The step-up rule for growth**: each
package's overage unit stays above the next package's own unit price (S 2.740
> M 2.245, M 2.470 > L 1.998, L 2.198 > XL 1.749), so growing past a package is
never cheaper than stepping up (`synth.TestGrowOverageRatesStayAboveTheNextPackage`).

**Why the compute rates live on the package and not in the book.** On a book
that sells plans the `k8s.vcpu` / `k8s.mem_gb` request meters are the
allocation basis (§22.2, `costNotSoldPerUseExpr`): pricing those SKUs in the
plans book would bill every package's request meter per hour on top of its
plan. A per-package SKU would need four more items and four allowance paths.
Two numbers on `package_settings` are rated by the one function that needs
them (`rating.GrowOverage`), converted exactly as every book item is (annual =
monthly × 12, unit = annual ÷ the book's divisor, rounded to 8), and the plans
book keeps pricing no request meter — `apply-grow-model.py` warns if one is.

**What is measured.** A package's vCPU and memory headline is a **limit** (the
ResourceQuota's `limits.*` term), so what grow bills above it is measured in
the same unit: the collector writes two **limit meters** —
`k8s.vcpu_limit` (vcpu-hour) and `k8s.mem_gb_limit` (gib-hour), the CPU and
memory **limits** of the Organization's own pods (a container with no limit
counts its request), hour by hour, on the same slices as the request meters,
**only for an Organization on a sized package** (`billablePlan`), never for
the control plane, the platform stack or the Sovereign's own footprint. The
request meters are unchanged: they stay the allocation basis and the
pay-per-use bill. The limit meters are a measurement, never a sale: the rating
run takes them out before pricing (no book prices them), the explorer reads
them as not sold per use. Then, per period:

    allowance = Σ over the plan segments of headline × plan-hours
    excess    = max(0, limit-hours − allowance)
    line      = excess × (overage_month × 12 ÷ divisor)       at the rate of the longest segment's package

Disk and bandwidth use the one allowance path they always had (§22.3): grow
meters their excess at the book's price; capped reports it and bills 0.

**The package is prepaid, at a flat monthly price** (founder model
2026-10-10, 0.1.65; `rating.Commitment`, `internal/rating/commitment.go`).
The collector still writes one `plan.<slug>` record per plan-hour while the
customer is active: those rows are the RECORD of which package ran when, not
the bill. On a book that sells plans, the plan-hours leave the rows `Rate`
prices; the statement issued for period N carries:

| Line | When | Quantity × unit price |
|---|---|---|
| `plan.<slug>` **in advance** for N+1 — *"M package — November 2026, billed in advance"* | the Source was on a package in the last hour of N, its customer is active when N is rated, the Source is not disabled | 1 `month` × the **flat monthly price** = the book's annual price ÷ 12 (M 53.88 ÷ 12 = 4.490) — never hours × an hourly rate, so a 31-day and a 28-day month both bill M at exactly 4.490 |
| `plan.<slug>` for N itself, **not paid in advance** — the Source's first period, a period resumed after a suspension, or the first statement of a Source rated before 0.1.65 | each plan span of N | one package for the whole of N: 1 `month` × the flat price, *"M package — October 2026 (not billed in advance)"*; otherwise per span `hour` × (monthly ÷ the hours of N, rounded to 8) |
| `plan.<slug>` **upgrade** — *"Upgrade M → L — 16 to 31 December 2026, 384 of 744 hours at the 3.500 monthly difference"* | N was paid in advance and the Source moved to a dearer package inside N | the hours on the dearer package × (the monthly **difference** ÷ the hours of N, rounded to 8) |
| `checkout.credit` — *"Paid at checkout — 4.490 OMR for the M package, credited"* | a checkout collected an amount: the first order's (`spec.commerce.prepaidAmount`) from the Source's first period on, a later order's (`source_payments`) from the period it was recorded in on, until the amount is used up | 1 `period` × −(what is left of that amount), at most the package and add-on lines of the Source on the statement; the rest is carried to the next statement, so nothing is charged twice and nothing is dropped |
| the usage above the package for N — `k8s.vcpu`, `k8s.mem_gb`, `k8s.pvc_gb`, `eip.bandwidth_mbps` | grow | in arrears, as below |

The rules, in order: the plan **paid** for N is the advance line an earlier
statement wrote for it (`rated_lines.service_period_start = N`, any status
but cancelled; `store.PrepaidFor`). Walking N's plan spans in time order
(`store.PlanTimeline` — consecutive plan-hours of one package, a mid-hour
change splits at the instant, a gap starts a new span), a span is billed
only for what it costs **above** what is already paid: `max(0, monthly(span)
− paid) × hours ÷ hours(N)`, and the paid figure becomes the larger of the
two. So:

- an **upgrade** takes effect at once and bills the **difference only**,
  prorated **by the hour** for what is left of N; up, down and up again
  inside N bills the second upgrade nothing (the higher package was paid);
- a **downgrade** takes effect at the **next period start** — the gym model:
  nothing refunded, nothing billed for N, N+1 billed in advance at the
  lower package; for grow, the hours on the lower package keep the paid
  package's headline as their allowance (`GrowInput.Committed`);
- a **cancellation** stops at the period end: N was paid, nothing is
  refunded, and a customer suspended or cancelled when N is rated gets no
  advance line;
- a **suspended** Source has no plan-hours at the end of N, so no advance
  line; resumed inside N+1, N+1 was not paid in advance and its statement
  bills the hours it ran, prorated, and N+2 in advance.

**Proration is by the HOUR**, everywhere it happens (the first period, a
resumed period, an upgrade): the monthly price over the hours of that month
(744 in October, 720 in November, 672 in February) is the unit price,
rounded to 8 decimals like every unit price in BSS, and the plan-hours are
the quantity; the amount is quantity × unit price at 6. The flat lines are
never hourly. The grow allowances stay hourly: headline × the plan-hours of
the period.

**One period per statement** still holds for usage: statement N rates the
usage records whose window lies in N, and nothing else. The advance line is
the one line that pays for another period, and it says so twice — in its
description and in `service_period_start` / `service_period_end`
(`rated_lines`, new columns, also on the API) — which is how the next
statement finds it. The true-up, the contract floor, the partner waterfall,
the tax and the e-invoice read it as one more line of statement N.

The **explorer** (§20) shows the same package as an **accrual**: a plan-hour
costs the flat monthly price over the hours of ITS month (`costPricedExpr`,
for the catalog packages `plan.s` … `plan.xl` only), so a whole month of
plan-hours sums to exactly 4.490 for M. The statement bills the package as a
commitment one period ahead, so the explorer and a statement meet over whole
months, not on one statement.

**Transition**: a Source rated before 0.1.65 has no advance line for the
period in which this version first rates it, so its next statement bills
that period at the flat price ("not billed in advance") AND the following
period in advance — two packages on one statement, once; from then on, one.

**The spend limit stops the usage, it does not give it away**
(`spend_limit_month`, grow only; `internal/spendlimit`). Every hour the
spend-limit evaluator rates the current period so far for each customer
with a spend-limited grow Source — through `rating.AccruedOverage`, the
statement's own pipeline up to the allowances — and when a Source's usage
above its package reaches the limit:

1. it records the stop once per (Source, period) in `spend_stops` (an insert
   no second replica or overlapping tick can repeat), with the instant, the
   accrued figure and the limit;
2. it holds the Organization at its **package headline** (capped) until the
   **next period start**: an overage-stop decision with `until` and `reason`,
   on the same event path as suspension (§9.6, `platform.OverageClient`) —
   catalyst-api commits `spec.overageStoppedUntil` onto the Organization in
   the fleet repository with the trailer `Decision-Id`, and the
   org-controller renders the ResourceQuota limits and the `app-storage`
   quota at the package headline while now is before it, annotated
   `openova.io/overage-stopped-until`, and requeues itself at that instant,
   so grow returns at the period start even if nothing else happens. This
   is how `spec.commerce` flows today turned around: the order reaches the
   CR through billing → the Organization-record service → provisioning; a BSS decision reaches it
   over the bus, as every other decision of BSS does. A failed call is recorded
   (`last_error`) and retried every tick;
3. it tells the customer: `overage.spend_limit_reached` (§21, mandatory,
   e-mail to the customer's admin), an audit entry, and the Source document
   carries `overage_stopped_until`, which the console's Overage column shows
   (*"… · spend limit 25 OMR / month · limit reached — held at the package
   until 2026-11-01"*).

At the next period start the stop is lifted (`overage-resume`, which clears
the two fields; `cleared_at`). A customer who raises the limit above what
has accrued, or leaves grow, is lifted at once, and the period may stop again
at the new limit.

**On the statement the usage above the package is billed exactly up to the
limit** (`rating.ClipToSpendLimit`): the overage lines are taken in a fixed
order — vCPU, memory, disk, bandwidth — and the line that crosses the limit
is billed only for the part that fits under it (its amount the remainder; a
compute line's quantity that remainder over its unit price, to 6 decimals);
every line after it is billed at 0. **The hour that crosses the limit is
billed at most up to the limit**, and the usage measured after the stop — the
minutes between the evaluator's tick and the quota landing — is never
billed. Each line says what it billed (*"…; billed up to the 3 OMR spend
limit: 0.482639 of 0.718555"*); **no negative line is written** (the
`overage.spend_limit` line of 0.1.64 is gone). The package and its add-ons
are always billed.

**The disk is capped in Capped mode, and only the customer's application
disk.** The per-Organization platform stack — bp-keycloak and its
PostgreSQL, bp-newapi and its CNPG cluster, bp-openclaw, bp-agenity — and
the vCluster's own `data-vcluster-0` volume are HOST objects in the host
`<slug>` namespace, installed by HelmReleases without a kubeConfig. The
customer's Applications are installed INSIDE the Org vCluster (the apps
Flux Kustomization carries `spec.kubeConfig` and `targetNamespace: <slug>`).
So the cap is a ResourceQuota `app-storage` the org-controller renders into
the apps tree (`vcluster/apps/storagequota.yaml`), applied inside the
vCluster in the Applications' namespace: `requests.storage` = the package
disk in capped mode (S 25Gi, M 50Gi, L 100Gi, XL 250Gi), the ceiling disk in
grow (`spec.commerce.growCeiling.diskGB`, default and top the XL disk, twice
it on XL, clamped to [headline, top]), the headline while the spend limit
holds. The host `plan-quota` still carries no `requests.storage`, so the
Organization's own databases are never refused. A customer with kube-API
access could create a second namespace inside the vCluster that this quota
does not cover; BSS still meters every PVC of the Organization
(`k8s.pvc_gb`). Pinned by the rendered-manifest tests in
`core/controllers/organization/internal/gitops`.

**The checkout's prepaid amount.** Billing computes, on a package order, what
the checkout collected for the package and its BSS add-ons (the package's
`price_month` + each non-redundant `addon.*` line, never the topology
surcharge, at most the order total) and hands it over as
`spec.commerce.prepaidAmount` (billing → `order.placed` / the settlement
launch body `prepaid_amount` → the Organization-record service → provisioning); the adapter records it
on the platform Source (`cost_sources.prepaid_amount`, `attachPrepaid`, only
when it differs) and the Source's first statement credits it. An order that
changes the purchase of an Organization that exists replaces the block and
carries the annotation `catalyst.openova.io/ordered-at`; its amount is one row
of `source_payments` (one per order, written once) and leaves the first order's
amount alone. The block names the newest order only, so the annotation
`catalyst.openova.io/order-payments` lists what every order paid, and the
adapter records each of them: no payment is lost when two orders come while the
application is away. The invoices stay with the order the Organization was
created from (`catalyst.openova.io/accepted-order`): who places a change pays
that change, not the later invoices. The statement of the period the row was written in credits it: the
period the new package starts in, also when the order was placed in the last
minutes of the period before.

**A checkout's amount comes back whole.** A checkout collects a full month of
the plan and its add-ons, also when the month was paid in advance already, so
one statement can hold less than was collected. `rating.CheckoutCredits`
credits the payments in the order they were made, against the package lines and
the add-on lines of the Source after the negotiated terms, never against usage
above the package. What a statement has no lines for is carried to the next
one, until the payment is used up. The credited sum is read off the earlier
statements (a cancelled one credited nothing), so rating a period again gives
the same credits, and no balance is stored beside them. Example: M is paid in
advance for November; on 5 November the Organization orders M with the backup
add-on and pays 5.990. November's statement bills December's M (4.490) and 720
hours of the add-on (1.479449) and credits 5.969449; the 0.020551 left is
credited in December. A Source whose first statement was rated before this
model and credited no checkout is not credited for its first order later.

**The DR topology.** XL includes active-passive (level 1). On S, M and L the
`dr_topology` cell is **optional and grow-only** at "single region": the
active-passive topology comes **only with grow mode**, at **no upfront price**
— the standby region's pods are the Organization's pods, so their limits are
on the limit meters and billed as overage. A grow-only cell is never an
add-on (`SetSourceAddons` refuses it: *"DR topology comes with grow mode on
the M package and is billed as usage; there is nothing to add — choose grow
instead"*), and never bundled by the step-up rule.

    package_settings.grow_allowed, grow_ceiling_vcpu / _memory_gb / _disk_gb / _bandwidth_mbps,
                     overage_vcpu_month, overage_mem_gb_month
    package_entitlements.grow_only   (CHECK: only on an optional cell)
    cost_sources.overage_mode capped|grow (default capped), grow_ceiling_vcpu / _memory_gb /
                 _disk_gb / _bandwidth_mbps, spend_limit_month   (CHECK: ceiling and limit in grow only)
    cost_sources.prepaid_amount                                   (0.1.65; CHECK > 0)
    rated_lines.service_period_start / service_period_end         (0.1.65; the period a line pays for)
    spend_stops(source_id, period_start, stopped_at, until, accrued, spend_limit,
                applied_at, notified_at, cleared_at, last_error)  (0.1.65)

**The rules** (`store.PutPackageSettings`, `store.PutEntitlement`,
`store.SetSourceOverage`): grow allowed needs the four ceilings and both
rates above zero, each ceiling at least the package's own shape (bandwidth:
its bandwidth cell); a grow-only cell is optional, on a boolean or a level
feature (a level needs a next level), and needs no add-on SKU; a Source's
grow needs its book, a sized package whose settings allow grow, and a ceiling
per dimension between the package headline and the package's ceiling — a
dimension left out takes the package's ceiling, and the stored ceiling is
resolved; capped refuses a ceiling or a spend limit and clears both.

**The document** (§22.4) gains, omitted when unset:

    "packages": [{"sku": "plan.m", …,
                  "grow": {"allowed": true,
                           "ceiling": {"vcpu": 8, "memory_gb": 16, "disk_gb": 250, "bandwidth_mbps": 1000},
                           "overage_rates": [{"key": "vcpu", "sku": "k8s.vcpu", "unit": "vCPU", "price_month": "1.796"},
                                             {"key": "memory", "sku": "k8s.mem_gb", "unit": "GB", "price_month": "0.337"},
                                             {"key": "disk", "sku": "k8s.pvc_gb", "unit": "GB", "price_month": "0.035"},
                                             {"key": "bandwidth", "sku": "eip.bandwidth_mbps", "unit": "Mbps", "price_month": "1.253"}]}}],
    "features": [{"key": "dr_topology", …,
                  "cells": {"plan.s": {"state": "optional", "included_from": "plan.xl", "level": 0, "grow_only": true}, …,
                            "plan.xl": {"state": "included", "level": 1}}}]

`price_month` is the unit price × 730 rounded once (`rating.MonthlyAt`), read
from the package's rate and the book's items, never a constant. A
grow-only cell carries no `addon_sku` and no `price_month`. The package
settings route takes `grow_allowed`, `grow_ceiling_vcpu`,
`grow_ceiling_memory_gb`, `grow_ceiling_disk_gb`, `grow_ceiling_bandwidth_mbps`,
`overage_vcpu_month`, `overage_mem_gb_month` — written whole like the rest, so
the console's settings modal and `apply-package-icons.py` re-send them; the
cell route takes `grow_only`.

**The order and the hand-over.** The storefront sends `overage_mode`
(`capped` by default, also when absent), and in grow `grow_ceiling` and
`spend_limit_month`, on `POST /billing/quote` and `/billing/checkout`; billing
validates them against the document (grow on a package without `grow` → 400,
a ceiling outside [headline, the package's ceiling] → 400, active-passive on
S/M/L only with grow, at 0 upfront), echoes them with the chosen package's
`overage_rates`, persists them on the order and hands them over:
`spec.commerce.overageMode`, `spec.commerce.growCeiling{vcpu, memoryGB,
diskGB, bandwidthMbps}`, `spec.commerce.spendLimitMonth`,
`spec.commerce.prepaidAmount`. The organization-controller raises the
ResourceQuota's `limits.cpu` / `limits.memory` plan term to the ceiling in
grow (default: the XL headline, twice it on XL; clamped to [headline, that
ceiling]) and the in-vCluster `app-storage` quota to the ceiling disk,
annotates `openova.io/overage-mode`, and holds both at the headline while
`spec.overageStoppedUntil` is in the future; the host quota renders no
storage cap in either mode (the platform stack's volumes share the host
namespace). The adapter
(`attachOverage`) sets the Source's mode from the block through
`SetSourceOverage`, only when it differs, a refusal a WARN; a block that
names no mode drives nothing, so a mode set by hand on the console stays.

**The console.** Customer → Sources: an **Overage** column (*capped*, or
*grow · up to 4 vCPU / 16 GB / 250 GB disk / 1000 Mbps · usage capped at 25
OMR / month*) and **Change**, the Overage modal (capped / grow, the package's
rates, a ceiling per dimension with its range, the spend limit), refused
before sending outside the range. Price book → Packages: the settings modal
carries **Grow allowed**, the four ceilings and the two rates; the cell modal
of a level or boolean feature a **grow mode only** tick; the chip reads *In
grow mode* (boolean) or the level with *active-passive in grow mode, billed as
usage* under it.

**Worked example** — three months of one Organization on M in grow, to the
digit (`internal/api/prepaid_integration_test.go`,
`TestIntegrationPrepaidPackageWorkedExample`). Unit prices are monthly × 12
÷ 8760 rounded to 8 (vCPU 1.796 → 0.00246027, GB 0.337 → 0.00046164, disk
0.423 a GB-year → 0.00004829); proration is the monthly figure over the
hours of the month, rounded to 8.

*Month 1 — October (744 h).* The M package is ordered on **10 October**; the
checkout collects **4.490** (`spec.commerce.prepaidAmount: "4.490"`). The
Organization runs within its package (2 vCPU / 4 GB of limits, 30 GB of
disk). The statement for October:

| Line | arithmetic | amount |
|---|---|---|
| `plan.m` *M package — 10 to 31 October 2026, 528 of 744 hours* | 528 h × (4.490 ÷ 744 = 0.00603495) | 3.186454 |
| `plan.m` *M package — November 2026, billed in advance* | 1 month × 4.490 | 4.490000 |
| `checkout.credit` *Paid at checkout — 4.490 OMR for the M package, credited* | −4.490, at most the 7.676454 of package and add-on lines | −4.490000 |
| `k8s.pvc_gb` | 15,840 gb-h used (30 × 528) − 26,400 allowed (50 × 528) → no excess | 0.000000 |
| **subtotal** | | **3.186454** |

*Month 2 — November (720 h), growing:* 3 vCPU / 6 GB of limits all month
(1 vCPU and 2 GB above the headline), 70 GB of disk (20 above the 50).
November was paid on October's statement, so the statement for November
carries December in advance and November's usage above the package:

| Line | arithmetic | amount |
|---|---|---|
| `plan.m` *M package — December 2026, billed in advance* | 1 month × 4.490 | 4.490000 |
| `k8s.vcpu` | 2,160 − 2 × 720 = 720 vcpu-h × 0.00246027 | 1.771394 |
| `k8s.mem_gb` | 4,320 − 4 × 720 = 1,440 gib-h × 0.00046164 | 0.664762 |
| `k8s.pvc_gb` | 50,400 − 50 × 720 = 14,400 gb-h × 0.00004829 | 0.695376 |
| **subtotal** | | **7.621532** |

With a spend limit of 3.000 the usage above the package (3.131532) would
have reached it on 28 November — the evaluator holds the Organization at M
until 1 December — and the statement bills it up to 3.000: vCPU 1.771394,
memory 0.664762, disk 0.563844 of 0.695376 → 7.490000.

*Month 3 — December (744 h):* the same usage, and an **upgrade to L on 16
December**. December was paid at M; the difference is billed for the 384
hours left, and January in advance at L. L's headline (4 / 8 / 100) absorbs
the usage — the allowances 2 × 360 + 4 × 384 = 2,256 vcpu-h ≥ 2,232 used,
4 × 360 + 8 × 384 = 4,512 gib-h ≥ 4,464, 50 × 360 + 100 × 384 = 56,400
gb-h ≥ 52,080:

| Line | arithmetic | amount |
|---|---|---|
| `plan.l` *Upgrade M → L — 16 to 31 December 2026, 384 of 744 hours at the 3.500 monthly difference* | 384 h × (3.500 ÷ 744 = 0.00470430) | 1.806451 |
| `plan.l` *L package — January 2027, billed in advance* | 1 month × 7.990 | 7.990000 |
| usage above the package | none | 0.000000 |
| **subtotal** | | **9.796451** |

Had the Organization moved DOWN to S on 16 December instead, December's
statement would carry nothing for December (paid at M, no refund; the S
hours keep M's allowance) and January in advance at S, 2.490.

The same October usage in **capped** mode: the package lines alone, no
compute line, the disk excess reported and billed 0.

**Seeder and script.** `cmd/seed-history` writes all of it onto the showcase
plans book (grow on every package at the table above, every quantity cell
metered, the DR cells on S/M/L grow-only, the disk and bandwidth meters at
0.423 / 15.038 a year where not priced yet); `scripts/apply-grow-model.py`
(stdlib) applies the same to a running BSS through its API (`--base`,
`--email`, `--dry-run`), writing only what differs.

Tests: `internal/rating/commitment_test.go` (the flat monthly price, the
first statement and its checkout credit, a steady month, an upgrade, up-down-
up, a downgrade, a cancellation, a suspension and a resumption, a whole
month not paid in advance in February, an unpriced plan);
`internal/rating/checkout_credit_test.go` (the credit covers the add-ons and
carries the rest; over the statements every payment is credited once and
whole);
`internal/rating/grow_test.go` (the mode over the cell, grow-only never
an add-on, the limits above the headline at the package rate to the digit,
capped billing no compute, a plan change, an unpriced rate, the paid
package's allowance across a downgrade, the spend limit billed exactly up to
the limit with no negative line); `internal/spendlimit/
evaluator_integration_test.go` (the stop recorded once, applied through the
platform door until the next period start, the notice, the Source document,
an early lift on a raised limit, the lift at the period start);
`internal/api/prepaid_integration_test.go` (the worked example above);
`internal/store/commitment_internal_test.go`;
`internal/api/packages_grow_test.go` (the grow block byte for byte, omitted
where not allowed, XL's doubled ceiling, the grow-only cells, nothing
bundled); `internal/api/grow_integration_test.go` (the settings and cell
refusals, the document, the overage route's refusals and the resolved
ceiling, the grow-only DR refused as an add-on, October billed in grow —
4.490 flat + November in advance 4.490 + 3.235916 of usage = 12.215916 —
under a 3.000 spend limit 11.980000, and capped 8.980000, to the digit);
`internal/adapter/openova/orgsync_overage_test.go`,
`orgsync_prepaid_test.go`, `orgsync_payg_test.go` and
`collector_limits_test.go`;
`internal/synth/grow_test.go`; `cmd/seed-history/packages_integration_test.go`;
`ui/src/panels/SourcesPanel.overage.dom.test.tsx`,
`ui/src/components/PackagesPanel.cell.dom.test.tsx`,
`ui/src/lib/packages.grow.test.ts`.

### 22.12 The default offer — what a fresh Sovereign publishes (#7909)

**Why.** Until #7909 the offer was data only. The package ladder, its prices,
the matrix, the settings, grow mode and the icons existed as rows a script or a
person had typed into one installation's database, and nothing in the chart, a
Job or the start-up path wrote them. A wipe took them away: on a fresh
two-region Sovereign (15 Nov 2026) the engine held 0 price books, 0 features
and 0 cells, `GET /api/v1/public/packages` answered `404 "no packages are
published yet"`, and the storefront fell back to an old built-in plan deck. The
plans book itself appears only with the first customer Organization (§2.8), and
then at the engine's built-in prices, which were S 5 · M 9 · L 16 · XL 30 while
the published ladder is 2.490 · 4.490 · 7.990 · 13.990.

**What ships.** `internal/offer/default-offer.json`, embedded in the binary
with the icons it names (`internal/offer/icons/`, moved from
`cmd/seed-history/icons/`):

- `document` — the offer exactly as `GET /api/v1/public/packages` published it
  on 20 October 2026, without its date: 4 packages, the 8 floor items, the 7
  groups, 19 features with a cell on every package (76), the package settings
  (shape, guaranteed floors, recommended, badge, accent), grow mode (ceilings
  and overage rates) and every icon, named by file. Prices and texts are those
  of the day; nothing in it names a customer, a person or an installation
  (`TestDefaultOfferNamesNoInstallationOrPerson`).
- `price_items` — the plans book's 12 items of the same day, annual prices
  exact: the four plans, the six add-ons (backup 18, waf 42, ai_seo 24,
  ai_builder 24, domain 6, dedicated_ip 250 a year) and the two meters
  (`eip.bandwidth_mbps` 15.038, `k8s.pvc_gb` 0.423 a year). The document's
  monthly figures round from these; it cannot carry them itself (250 a year is
  20.833 a month, which × 12 is not 250).

**One plan price list.** `store.PlanBookItems` — what `EnsurePlanBook` creates
the plans book with when the Organization sync gets there first — reads the
four plan items from the file. The old constants are gone. The catalog
service's `seedPlanRows` seeds the same four in baisa, and
`TestPlanBookItemsAreTheDefaultOffer` reads that source and holds the two
equal. The pay-per-use rates (§2.9a) keep their values; their test now holds
them at least 10 % above the entry rung of the offer.

**Written once.** `store.EnsureDefaultOffer`, called by `cmd/chargeback` after
the migrations and before the API or the adapter start, when `DEFAULT_OFFER`
is on (the default for the sovereign profile; chart value
`config.defaultOffer`, default `true`):

1. Under a session advisory lock (two replicas: the second waits and reads the
   first one's decision), read the one row of `default_offer`.
2. `applied` or `skipped`: nothing. That decision is final — no restart and no
   upgrade writes the offer again, whatever the book holds by then and
   whatever a newer release's file says.
3. No row: if the database carries an offer — any feature, or any cell or
   package setting on the plans book — record `skipped` with the reason and
   write nothing. A plans book with only its plan items carries none.
4. Otherwise record `started`, then write through the store's own rules: the
   plans book (created when absent), the price items it does not price yet (a
   price already there stays; a plan priced differently is logged), the icons,
   each group's icon, the features in document order, every cell as the
   console would enter it (a teaser is a not-offered cell; a level cell with a
   next level for sale is optional; grow-only stays grow-only), then each
   package's settings. Record `applied` and one audit entry
   (`default_offer.applied`, actor `system:default-offer`).
5. A start that dies after `started` leaves it; the next start finishes the
   same writes, each an upsert of the engine's own rows. A failure stops the
   process like a failed migration.

**Tests.** `internal/offer/offer_test.go` (the file parses with its counts;
`Parse` refuses a package that is not a priced plan, an icon that is not a
file, an add-on nobody prices, an unknown field; no name of a person or an
installation). `internal/store/planbook_offer_test.go` (the plan items are
the offer's and the catalog's). `internal/store/defaultoffer_integration_test.go`
(a fresh database gets the whole offer; a restart writes nothing; a
sovereign-admin's edits — a price, a cell, a name, a tagline, a removed
feature — survive a restart AND an upgrade whose file differs; a configured
book is skipped, finally; a book with only its plans is filled and keeps its
price; a start that died is finished; two replicas write it once).
`internal/api/defaultoffer_integration_test.go` (404 before, then the public
document equals the file's, field for field, icons by content address).
`internal/config` (on by default for sovereign, off for operator-central).
`chart/tests/render-contract.sh` (`DEFAULT_OFFER` rendered `"true"`, and
`"false"` when turned off).

**Two regions.** The engine is primary-only (slot 13f), while the gate in front
of `chargeback.<fqdn>` runs in every region. `multiRegion` (slot 13f, from the
same variables as slot 13d) publishes the Service to ClusterMesh and admits
the peer region's gate; slot 13e's `services.chargeback` renders the same-name
stub in the follower region. `tests/e2e/bootstrap-kit`
`TestBootstrapKit_ChargebackServedFromEveryRegion` renders both legs both ways.
