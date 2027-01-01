# chargeback — standalone chargeback service (`bp-chargeback`)

**What it is.** A standalone application that meters cloud usage per customer,
rates it against a price book and produces statements. It owns its customers,
its Postgres database, its API and its UI. It was built from ADR-0014
(EPIC #6723). Its decision record is now
[ADR-0028](../../docs/adr/0028-commerce-and-billing.md). ADR-0014 is
superseded. The usage ledger is the measurement primitive, `Customer` is an
app-internal object, and OpenOva is one adapter among others.

**Role in Catalyst.** Application Blueprint. It runs on a Sovereign as the BSS
chargeback component, as a per-Organization Application, or on bare Kubernetes
as an operator's central instance (profile `operator-central`). It has no hard
dependency on Catalyst CRDs; the cloud collector needs only a read-only IAM
user's AK/SK per customer project.

**Canonical docs.** [`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md),
[`docs/DOD.md`](../../docs/DOD.md) §J13 (Billing & quotas),
[`docs/GLOSSARY.md`](../../docs/GLOSSARY.md). Inside this application the buyer
is a *customer*; when a customer is a synced Organization the term Organization
is used in user-facing text.

## OpenOva adapter (lane D — ADR-0014 D2 case 1)

Built into this same binary (`internal/adapter/openova`), running only when
`PROFILE=sovereign` and in-cluster Kubernetes configuration is available
(`ADAPTER_ENABLED` overrides in either direction; nothing runs without a
cluster). The `operator-central` profile never runs any of it — the engine
keeps its D5 invariant of zero Catalyst dependencies.

**Organization → Customer sync.** A dynamic-client list+watch on
`organizations.orgs.openova.io/v1` (absence of the CRD is logged once and
idled on, probing every 5 minutes). Each Organization upserts one customer:
slug = Org slug, `kind=organization`, `org_slug` set, `admin_email` from the
owner roster (`role: owner` preferred, blank-pending when the roster is
empty), `billing_mode` from `spec.billingMode` (real→real,
chargeback→chargeback, showback→showback), `plan_slug` from `spec.planSlug`
(lower-cased; empty → `s`, the org-controller's default; the Sovereign's own
`kind: internal` Organization gets none), status active. GitOps-declared
`spec.costSources[]` (see the Organization CRD,
`products/catalyst/chart/crds/organization.yaml`) become `cost_sources`
rows. Each stays pending until its read-only credential is entered in the
console or through `POST /api/v1/sources/{id}/credential`, which seals it
with `APP_ENCRYPTION_KEY` and verifies it; the adapter never reads a
Kubernetes Secret.
Deleting an Organization SUSPENDS its customer; nothing is ever deleted —
statements and the usage ledger are billing history.

**Platform collector.** Shared informers on namespaces, pods and PVCs; the
join key is the `openova.io/organization` namespace label (the same key the
sovereign-admin dashboard's `buildPodRows` uses;
`catalyst.openova.io/organization` accepted as the legacy spelling).
Event-driven with an hourly reconciliation pass (ADR-0014 D3a) and a
debounced emit for touched Organizations. Usage windows are sliced by the
same `internal/window` math as the cloud collector — hour-bounded,
idempotent per `(source, resource, sku, window_start)`:

| SKU | Unit | Quantity per hour |
|---|---|---|
| `k8s.vcpu` | vcpu-hour | sum of the pod's container CPU requests (cores) |
| `k8s.mem_gb` | gib-hour | sum of the pod's container memory requests (GiB) |
| `k8s.pvc_gb` | gb-hour | PVC capacity (GB), joined to the Organization by namespace |
| `plan.<slug>` | plan-hour | 1 while the Organization is active on plan `s`/`m`/`l`/`xl` (`flexi` = pay per use, no line); `resource_kind=plan`, labels `{name, plan}` |

Every row above lands on the Organization's `openova-org` **platform source**,
which the Organization sync puts on one of the two platform-scoped books below.
The Sovereign's own footprint (namespaces with no Organization label) lands on
the **internal** `openova-platform` source instead: no customer, never billed,
read only by the allocation report.

One `cost_source` of kind `openova-org` is auto-created per Organization;
records land on it, source kind `openova-org` (the request is the entitlement
the plan quota enforces, so the request is what is billed).

**Two platform billing shapes, never both** (DESIGN.md §2.9 / §2.9a). OrgSync
creates both books when absent, never re-creates or re-prices them, and points
each Organization's source at the one its plan calls for — re-pointing when the
plan changes between flexi and a sized plan, and never overruling a book an
operator assigned. The two books price **disjoint** SKUs, so nothing is billed
twice.

**"OpenOva plans"** — the committed plans (`s`/`m`/`l`/`xl`). OMR, divisor 8760;
annual = monthly × 12, so a plan-hour is monthly / 730:

| SKU | Unit | OMR/month | Annual | Unit price |
|---|---|---|---|---|
| `plan.s` | plan-hour | 5 | 60 | `0.00684932` |
| `plan.m` | plan-hour | 9 | 108 | `0.01232877` |
| `plan.l` | plan-hour | 16 | 192 | `0.02191781` |
| `plan.xl` | plan-hour | 30 | 360 | `0.04109589` |

`k8s.vcpu` / `k8s.mem_gb` / `k8s.pvc_gb` are deliberately unpriced here: under a
plan they are the allocation basis, not the bill.

**"Organization PAYG"** — pay per use, for the uncapped `flexi` plan, which has
no bundle to sell and carries no `plan.<slug>` line at all. Rates are derived
from the plan ladder: per unit of (1 vCPU + 2 GiB) the sized plans cost 2.50 /
2.25 / 2.00 / 1.875 OMR per month, and pay per use — which commits to nothing —
is the entry rung plus 10 %, i.e. **2.75 per unit-month**, split 2.00 per vCPU
and 0.375 per GiB. Storage is set against cost instead, ~31 % above the
0.00022831 OMR per GB-hour the cloud charges for the SSD underneath:

| SKU | Unit | OMR/month | Annual | Unit price |
|---|---|---|---|---|
| `k8s.vcpu` | vcpu-hour | 2.000 per vCPU | 24.000 | `0.00273973` |
| `k8s.mem_gb` | gib-hour | 0.375 per GiB | 4.500 | `0.00051370` |
| `k8s.pvc_gb` | gb-hour | 0.219 per GB | 2.628 | `0.00030000` |

A flexi Organization on 4 vCPU + 8 GiB around the clock pays ≈ 11 OMR/month
against 9 for the committed M plan of the same shape, and near zero while idle.
The full derivation is written onto each book's `description`, where the
operator can read it before changing a rate.

**The wallet (D6, BSS-122).** `WALLET_PROVIDER` says who owns a billed
Organization's wallet: `internal` (default — the engine's own account credit,
top-ups through a payment gateway) or `commerce` (the order service sold the
credit and the billing service holds it). With `commerce`, the gateway named
`wallet` (and the `stripe` alias) settles each issued invoice of a customer
with `kind=organization` and `billing_mode=real`: it looks up the order the
Organization came from (`spec.commerce.orderID`) and posts ONE debit of the
whole open balance to `<BILLING_HOOK_URL>/billing/metering/record`
(`core/services/billing/handlers/metering.go`) — `order_id`, a negative
micro-OMR amount, reason `usage:chargeback:<period>` and
`metadata.request_id` = the id of the wallet attempt below, billing's
`external_ref`, so a repeat of one attempt can never debit twice (billing
answers `duplicate: true` with the first ledger row). The bearer is the
pod's projected ServiceAccount token of audience `billing-wallet`
(`BILLING_HOOK_BEARER_FILE`, re-read on every call); billing reviews it and
admits only `system:serviceaccount:chargeback:chargeback`. An Organization
with no order, an order billing does not know (404) or a wallet that holds
less than the balance (409) books nothing: the invoice stays open with that
sentence and a declined audit row. Under `commerce` the engine keeps no credit
for an Organization: a payment recorded for one (by the account or statement
routes, a payment intent, the gateway confirmation or an import) is taken only
when it is allocated in full to open issued invoices of that Organization, none
above what it owes; anything else (a top-up, a part allocation) answers 409
`wallet-owned-by-commerce` and writes nothing. Such a payment keeps the method
and gateway it was recorded with; only the wallet debit's booking is labelled
`wallet`. An external customer's top-up is taken as before. The binary
refuses to start on `internal` with a URL, `commerce` without a URL or bearer file, an unknown provider, or
`commerce` with the adapter off.

**The wallet attempt and its state table (BSS-122).** The engine writes down
what it asks before it asks, holds the statement while it is asked and books
exactly what it wrote down. The attempt is a `payment_intents` row (purpose
`collection`, gateway `wallet`): the engine's existing record of a payment
request, so only `wallet_state` and `wallet_ledger_row` are added. The issue
writes its own with the actor `system`, a collection intent is its own. It is
committed BEFORE billing is called, with the exact amount (the whole open
amount at that moment), the currency and the request id (the attempt's id).
The partial unique index `payment_intents_one_open_wallet_attempt` allows ONE
open attempt (`requested`, `taken`, `mismatch`) per statement. An open
attempt is the HOLD: every writer below answers 409 `a wallet collection of
<amount> is in progress for this statement` and writes nothing. The asker
holds the attempt's row lock from the request until billing's answer is
recorded; the booking books the attempt's amount under the recorded ledger
row and sets `booked` in the payment's transaction, never reading the open
amount. An answer that disagrees with the attempt (another ledger row than
recorded, another amount than asked) books nothing, sets `mismatch`, keeps
the hold and writes `billing answered <row/amount>; the engine asked <amount>
under <request id>` to the trail for a sovereign-admin. Billing's answer
carries no amount today, so the engine relies on one request id per amount.

<!-- wallet-state-table:begin -->
<!-- generated from walletTable in internal/store/walletattempt_table_test.go; TestWalletStateTableIsTheREADME fails when this block differs -->

**The state table.** One column per state of the statement's wallet attempt (`none`: no attempt yet), one row per event. Every cell with a behaviour is one row of `walletTable` and runs as the subtest `TestIntegrationWalletAttemptTable/<state>/<event>`, through one harness: a wallet Organization's statement of 5 OMR, 1 of it paid before the wallet moved to billing, so 4 is open (for the issue, a draft of 4), its attempt brought to the column's state, the event applied, then read. A cell says what happens, then: the latest attempt's state after the event · the statement's status and open amount · payments and credit notes written · requests billing received · what the caller got (`ok`; `hold`: 409 `a wallet collection of <amount> is in progress for this statement`; `wallet`: refused, the wallet is billing's; `conflict`: 409; `invalid`: 400; `notfound`: 404) · the last trail entry the event wrote.

| event \ state | none | requested | asked | taken | booked | declined | mismatch | released |
|---|---|---|---|---|---|---|---|---|
| issue | write the attempt, ask, record, book; paid → `booked` · paid, open 0 · payments +1 · notes +0 · asked 1 · ok · trail statement.settlement.booked | cannot happen¹ | cannot happen¹ | cannot happen¹ | cannot happen¹ | cannot happen¹ | cannot happen¹ | cannot happen¹ |
| retry (issue again) | write the attempt, ask, record, book; paid → `booked` · paid, open 0 · payments +1 · notes +0 · asked 1 · ok · trail statement.settlement.booked | ask again, same id and amount; book → `booked` · paid, open 0 · payments +1 · notes +0 · asked 1 · ok · trail statement.settlement.booked | asked again under the same id: the duplicate's row; book → `booked` · paid, open 0 · payments +1 · notes +0 · asked 1 · ok · trail statement.settlement.booked | book the attempt, billing not asked → `booked` · paid, open 0 · payments +1 · notes +0 · asked 0 · ok · trail statement.settlement.booked | paid: nothing open, nothing asked → `booked` · paid, open 0 · payments +0 · notes +0 · asked 0 · invalid · trail - | a new attempt, a new request id → `booked` · paid, open 0 · payments +1 · notes +0 · asked 1 · ok · trail statement.settlement.booked | 409, nothing asked or booked → `mismatch` · issued, open 4 · payments +0 · notes +0 · asked 0 · conflict · trail - | a new attempt, a new request id → `booked` · paid, open 0 · payments +1 · notes +0 · asked 1 · ok · trail statement.settlement.booked |
| retry, the Organization's order gone | no attempt written, nothing asked → `none` · issued, open 4 · payments +0 · notes +0 · asked 0 · conflict · trail - | the first ask refused before the lookup: `declined` → `declined` · issued, open 4 · payments +0 · notes +0 · asked 1 · ok · trail statement.settlement.declined | billing was asked 2 times and can no longer find the order: `mismatch`, held → `mismatch` · issued, open 4 · payments +0 · notes +0 · asked 1 · ok · trail statement.settlement.mismatch | book the attempt, billing not asked → `booked` · paid, open 0 · payments +1 · notes +0 · asked 0 · ok · trail statement.settlement.booked | nothing open: no attempt written, nothing asked → `booked` · paid, open 0 · payments +0 · notes +0 · asked 0 · conflict · trail - | no attempt written, nothing asked → `declined` · issued, open 4 · payments +0 · notes +0 · asked 0 · conflict · trail - | 409, nothing asked or booked → `mismatch` · issued, open 4 · payments +0 · notes +0 · asked 0 · conflict · trail - | no attempt written, nothing asked → `released` · issued, open 4 · payments +0 · notes +0 · asked 0 · conflict · trail - |
| collection intent | write the attempt, ask, record, book; paid → `booked` · paid, open 0 · payments +1 · notes +0 · asked 1 · ok · trail statement.settlement.booked | ask again, same id and amount; book → `booked` · paid, open 0 · payments +1 · notes +0 · asked 1 · ok · trail statement.settlement.booked | asked again under the same id: the duplicate's row; book → `booked` · paid, open 0 · payments +1 · notes +0 · asked 1 · ok · trail statement.settlement.booked | book the attempt, billing not asked → `booked` · paid, open 0 · payments +1 · notes +0 · asked 0 · ok · trail statement.settlement.booked | 409, nothing to collect → `booked` · paid, open 0 · payments +0 · notes +0 · asked 0 · conflict · trail - | a new attempt, a new request id → `booked` · paid, open 0 · payments +1 · notes +0 · asked 1 · ok · trail statement.settlement.booked | 409, nothing asked or booked → `mismatch` · issued, open 4 · payments +0 · notes +0 · asked 0 · conflict · trail - | a new attempt, a new request id → `booked` · paid, open 0 · payments +1 · notes +0 · asked 1 · ok · trail statement.settlement.booked |
| billing: settled | cannot happen² | `taken` with its row → `taken` · issued, open 4 · payments +0 · notes +0 · asked 0 · ok · trail - | `taken` with its row → `taken` · issued, open 4 · payments +0 · notes +0 · asked 0 · ok · trail - | a late answer, same row: stays `taken` → `taken` · issued, open 4 · payments +0 · notes +0 · asked 0 · ok · trail - | cannot happen² | cannot happen² | cannot happen² | cannot happen² |
| billing: declined after the request lookup | cannot happen² | `declined`, the hold ends → `declined` · issued, open 4 · payments +0 · notes +0 · asked 0 · ok · trail statement.settlement.declined | billing looked the request up and refused: `declined`, the hold ends → `declined` · issued, open 4 · payments +0 · notes +0 · asked 0 · ok · trail statement.settlement.declined | contradicts the take: `mismatch` → `mismatch` · issued, open 4 · payments +0 · notes +0 · asked 0 · ok · trail statement.settlement.mismatch | cannot happen² | cannot happen² | cannot happen² | cannot happen² |
| billing: refused before the request lookup | cannot happen² | the first ask refused before the lookup: nothing taken, `declined` → `declined` · issued, open 4 · payments +0 · notes +0 · asked 0 · ok · trail statement.settlement.declined | a second ask refused before the lookup proves nothing: `mismatch`, held → `mismatch` · issued, open 4 · payments +0 · notes +0 · asked 0 · ok · trail statement.settlement.mismatch | contradicts the take: `mismatch` → `mismatch` · issued, open 4 · payments +0 · notes +0 · asked 0 · ok · trail statement.settlement.mismatch | cannot happen² | cannot happen² | cannot happen² | cannot happen² |
| billing: duplicate, agreeing | cannot happen² | `taken` with its row → `taken` · issued, open 4 · payments +0 · notes +0 · asked 0 · ok · trail - | `taken` with its row → `taken` · issued, open 4 · payments +0 · notes +0 · asked 0 · ok · trail - | a late answer, same row: stays `taken` → `taken` · issued, open 4 · payments +0 · notes +0 · asked 0 · ok · trail - | cannot happen² | cannot happen² | cannot happen² | cannot happen² |
| billing: duplicate, another row, the same amount | cannot happen² | `taken` under the row billing names (nothing recorded to disagree with) → `taken` · issued, open 4 · payments +0 · notes +0 · asked 0 · ok · trail - | `taken` under the row billing names (nothing recorded to disagree with) → `taken` · issued, open 4 · payments +0 · notes +0 · asked 0 · ok · trail - | `mismatch`, nothing booked, the trail names both → `mismatch` · issued, open 4 · payments +0 · notes +0 · asked 0 · ok · trail statement.settlement.mismatch | cannot happen² | cannot happen² | cannot happen² | cannot happen² |
| billing: settled without a ledger row | cannot happen² | a take without a ledger row is no answer: stays `requested`, held → `requested` · issued, open 4 · payments +0 · notes +0 · asked 0 · ok · trail statement.hook.error | a take without a ledger row is no answer: stays `requested`, held → `requested` · issued, open 4 · payments +0 · notes +0 · asked 0 · ok · trail statement.hook.error | a take without a ledger row is no answer: stays `taken`, held → `taken` · issued, open 4 · payments +0 · notes +0 · asked 0 · ok · trail statement.hook.error | cannot happen² | cannot happen² | cannot happen² | cannot happen² |
| billing: settled under a manual payment's reference, then the booking | cannot happen² | a manual reference is no ledger row: `taken`, then booked beside it; paid → `booked` · paid, open 0 · payments +1 · notes +0 · asked 0 · ok · trail statement.settlement.booked | a manual reference is no ledger row: `taken`, then booked beside it; paid → `booked` · paid, open 0 · payments +1 · notes +0 · asked 0 · ok · trail statement.settlement.booked | a late answer, same row: stays `taken`, then booked beside the manual payment; paid → `booked` · paid, open 0 · payments +1 · notes +0 · asked 0 · ok · trail statement.settlement.booked | cannot happen² | cannot happen² | cannot happen² | cannot happen² |
| billing: error or timeout | cannot happen² | stays `requested`, held → `requested` · issued, open 4 · payments +0 · notes +0 · asked 0 · ok · trail statement.hook.error | stays `requested`, held → `requested` · issued, open 4 · payments +0 · notes +0 · asked 0 · ok · trail statement.hook.error | stays `taken`, held → `taken` · issued, open 4 · payments +0 · notes +0 · asked 0 · ok · trail statement.hook.error | cannot happen² | cannot happen² | cannot happen² | cannot happen² |
| the booking | cannot happen³ | cannot happen³ | cannot happen³ | the attempt's amount under its row; `booked` → `booked` · paid, open 0 · payments +1 · notes +0 · asked 0 · ok · trail statement.settlement.booked | cannot happen³ | cannot happen³ | cannot happen³ | cannot happen³ |
| the booking's database error | cannot happen³ | cannot happen³ | cannot happen³ | nothing of it stays; stays `taken`, held → `taken` · issued, open 4 · payments +0 · notes +0 · asked 0 · conflict · trail statement.settlement.error | cannot happen³ | cannot happen³ | cannot happen³ | cannot happen³ |
| sovereign-admin: book the mismatch under a ledger row | 409: no attempt in mismatch, nothing written → `none` · issued, open 4 · payments +0 · notes +0 · asked 0 · conflict · trail - | 409: only a mismatch is resolved, nothing written → `requested` · issued, open 4 · payments +0 · notes +0 · asked 0 · conflict · trail - | 409: only a mismatch is resolved, nothing written → `requested` · issued, open 4 · payments +0 · notes +0 · asked 0 · conflict · trail - | 409: only a mismatch is resolved, nothing written → `taken` · issued, open 4 · payments +0 · notes +0 · asked 0 · conflict · trail - | 409: no attempt in mismatch, nothing written → `booked` · paid, open 0 · payments +0 · notes +0 · asked 0 · conflict · trail - | 409: no attempt in mismatch, nothing written → `declined` · issued, open 4 · payments +0 · notes +0 · asked 0 · conflict · trail - | the row booked as one wallet payment; paid; the hold ends → `booked` · paid, open 0 · payments +1 · notes +0 · asked 0 · ok · trail statement.settlement.booked | 409: no attempt in mismatch, nothing written → `released` · issued, open 4 · payments +0 · notes +0 · asked 0 · conflict · trail - |
| sovereign-admin: release the mismatch | 409: no attempt in mismatch, nothing written → `none` · issued, open 4 · payments +0 · notes +0 · asked 0 · conflict · trail - | 409: only a mismatch is resolved, nothing written → `requested` · issued, open 4 · payments +0 · notes +0 · asked 0 · conflict · trail - | 409: only a mismatch is resolved, nothing written → `requested` · issued, open 4 · payments +0 · notes +0 · asked 0 · conflict · trail - | 409: only a mismatch is resolved, nothing written → `taken` · issued, open 4 · payments +0 · notes +0 · asked 0 · conflict · trail - | 409: no attempt in mismatch, nothing written → `booked` · paid, open 0 · payments +0 · notes +0 · asked 0 · conflict · trail - | 409: no attempt in mismatch, nothing written → `declined` · issued, open 4 · payments +0 · notes +0 · asked 0 · conflict · trail - | released, nothing booked; the hold ends → `released` · issued, open 4 · payments +0 · notes +0 · asked 0 · ok · trail statement.settlement.released | 409: no attempt in mismatch, nothing written → `released` · issued, open 4 · payments +0 · notes +0 · asked 0 · conflict · trail - |
| CreditNote | no hold: the credit note is written → `none` · issued, open 3 · payments +0 · notes +1 · asked 0 · ok · trail - | 409 the hold, nothing written → `requested` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | 409 the hold, nothing written → `requested` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | 409 the hold, nothing written → `taken` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | refused: it would leave credit in the engine → `booked` · paid, open 0 · payments +0 · notes +0 · asked 0 · wallet · trail - | no hold: the credit note is written → `declined` · issued, open 3 · payments +0 · notes +1 · asked 0 · ok · trail - | 409 the hold, nothing written → `mismatch` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | no hold: the credit note is written → `released` · issued, open 3 · payments +0 · notes +1 · asked 0 · ok · trail - |
| StatementPayment | no hold: the payment is booked → `none` · issued, open 3 · payments +1 · notes +0 · asked 0 · ok · trail - | 409 the hold, nothing written → `requested` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | 409 the hold, nothing written → `requested` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | 409 the hold, nothing written → `taken` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | refused: a paid statement is final → `booked` · paid, open 0 · payments +0 · notes +0 · asked 0 · conflict · trail - | no hold: the payment is booked → `declined` · issued, open 3 · payments +1 · notes +0 · asked 0 · ok · trail - | 409 the hold, nothing written → `mismatch` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | no hold: the payment is booked → `released` · issued, open 3 · payments +1 · notes +0 · asked 0 · ok · trail - |
| CustomerPayment | no hold: the payment is booked → `none` · issued, open 3 · payments +1 · notes +0 · asked 0 · ok · trail - | 409 the hold, nothing written → `requested` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | 409 the hold, nothing written → `requested` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | 409 the hold, nothing written → `taken` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | refused: not an open invoice → `booked` · paid, open 0 · payments +0 · notes +0 · asked 0 · wallet · trail - | no hold: the payment is booked → `declined` · issued, open 3 · payments +1 · notes +0 · asked 0 · ok · trail - | 409 the hold, nothing written → `mismatch` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | no hold: the payment is booked → `released` · issued, open 3 · payments +1 · notes +0 · asked 0 · ok · trail - |
| Allocation | no hold; refused: no credit is kept in the engine → `none` · issued, open 4 · payments +0 · notes +0 · asked 0 · wallet · trail - | 409 the hold, nothing written → `requested` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | 409 the hold, nothing written → `requested` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | 409 the hold, nothing written → `taken` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | refused: no credit is kept in the engine → `booked` · paid, open 0 · payments +0 · notes +0 · asked 0 · wallet · trail - | no hold; refused: no credit is kept in the engine → `declined` · issued, open 4 · payments +0 · notes +0 · asked 0 · wallet · trail - | 409 the hold, nothing written → `mismatch` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | no hold; refused: no credit is kept in the engine → `released` · issued, open 4 · payments +0 · notes +0 · asked 0 · wallet · trail - |
| AppliedCredit | no hold: no credit to apply → `none` · issued, open 4 · payments +0 · notes +0 · asked 0 · ok · trail - | 409 the hold, nothing written → `requested` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | 409 the hold, nothing written → `requested` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | 409 the hold, nothing written → `taken` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | refused: the invoice is paid → `booked` · paid, open 0 · payments +0 · notes +0 · asked 0 · conflict · trail - | no hold: no credit to apply → `declined` · issued, open 4 · payments +0 · notes +0 · asked 0 · ok · trail - | 409 the hold, nothing written → `mismatch` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | no hold: no credit to apply → `released` · issued, open 4 · payments +0 · notes +0 · asked 0 · ok · trail - |
| Cancel | no hold; refused: the credit note exceeds what is owed → `none` · issued, open 4 · payments +0 · notes +0 · asked 0 · wallet · trail - | 409 the hold, nothing written → `requested` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | 409 the hold, nothing written → `requested` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | 409 the hold, nothing written → `taken` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | refused: a paid statement is final → `booked` · paid, open 0 · payments +0 · notes +0 · asked 0 · conflict · trail - | no hold; refused: the credit note exceeds what is owed → `declined` · issued, open 4 · payments +0 · notes +0 · asked 0 · wallet · trail - | 409 the hold, nothing written → `mismatch` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | no hold; refused: the credit note exceeds what is owed → `released` · issued, open 4 · payments +0 · notes +0 · asked 0 · wallet · trail - |
| Void | no hold; refused: the credit note exceeds what is owed → `none` · issued, open 4 · payments +0 · notes +0 · asked 0 · wallet · trail - | 409 the hold, nothing written → `requested` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | 409 the hold, nothing written → `requested` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | 409 the hold, nothing written → `taken` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | refused: it would leave credit in the engine → `booked` · paid, open 0 · payments +0 · notes +0 · asked 0 · wallet · trail - | no hold; refused: the credit note exceeds what is owed → `declined` · issued, open 4 · payments +0 · notes +0 · asked 0 · wallet · trail - | 409 the hold, nothing written → `mismatch` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | no hold; refused: the credit note exceeds what is owed → `released` · issued, open 4 · payments +0 · notes +0 · asked 0 · wallet · trail - |
| ReRate | no hold; refused: the period is issued → `none` · issued, open 4 · payments +0 · notes +0 · asked 0 · conflict · trail - | 409 the hold, nothing written → `requested` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | 409 the hold, nothing written → `requested` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | 409 the hold, nothing written → `taken` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | refused: the period is paid → `booked` · paid, open 0 · payments +0 · notes +0 · asked 0 · conflict · trail - | no hold; refused: the period is issued → `declined` · issued, open 4 · payments +0 · notes +0 · asked 0 · conflict · trail - | 409 the hold, nothing written → `mismatch` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | no hold; refused: the period is issued → `released` · issued, open 4 · payments +0 · notes +0 · asked 0 · conflict · trail - |
| Refund | no hold; refused: the engine hands no money back → `none` · issued, open 4 · payments +0 · notes +0 · asked 0 · wallet · trail - | 409 the hold, nothing written → `requested` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | 409 the hold, nothing written → `requested` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | 409 the hold, nothing written → `taken` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | refused: the engine hands no money back → `booked` · paid, open 0 · payments +0 · notes +0 · asked 0 · wallet · trail - | no hold; refused: the engine hands no money back → `declined` · issued, open 4 · payments +0 · notes +0 · asked 0 · wallet · trail - | 409 the hold, nothing written → `mismatch` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | no hold; refused: the engine hands no money back → `released` · issued, open 4 · payments +0 · notes +0 · asked 0 · wallet · trail - |
| Dispute upheld | no hold: the dispute's credit note is written → `none` · paid, open 0 · payments +0 · notes +1 · asked 0 · ok · trail - | 409 the hold, nothing written → `requested` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | 409 the hold, nothing written → `requested` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | 409 the hold, nothing written → `taken` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | refused: nothing is open, the credit note would be 0 → `booked` · paid, open 0 · payments +0 · notes +0 · asked 0 · invalid · trail - | no hold: the dispute's credit note is written → `declined` · paid, open 0 · payments +0 · notes +1 · asked 0 · ok · trail - | 409 the hold, nothing written → `mismatch` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | no hold: the dispute's credit note is written → `released` · paid, open 0 · payments +0 · notes +1 · asked 0 · ok · trail - |
| billing system import: paid | no hold: the reported difference is booked as a payment → `none` · paid, open 0 · payments +1 · notes +0 · asked 0 · ok · trail - | 409 the hold, nothing written → `requested` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | 409 the hold, nothing written → `requested` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | 409 the hold, nothing written → `taken` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | nothing to book: the reported amount is already paid → `booked` · paid, open 0 · payments +0 · notes +0 · asked 0 · ok · trail - | no hold: the reported difference is booked as a payment → `declined` · paid, open 0 · payments +1 · notes +0 · asked 0 · ok · trail - | 409 the hold, nothing written → `mismatch` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | no hold: the reported difference is booked as a payment → `released` · paid, open 0 · payments +1 · notes +0 · asked 0 · ok · trail - |
| billing system import: cancelled | no hold: the statement is cancelled → `none` · cancelled, open 4 · payments +0 · notes +0 · asked 0 · ok · trail - | 409 the hold, nothing written → `requested` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | 409 the hold, nothing written → `requested` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | 409 the hold, nothing written → `taken` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | refused: a paid statement is final → `booked` · paid, open 0 · payments +0 · notes +0 · asked 0 · conflict · trail - | no hold: the statement is cancelled → `declined` · cancelled, open 4 · payments +0 · notes +0 · asked 0 · ok · trail - | 409 the hold, nothing written → `mismatch` · issued, open 4 · payments +0 · notes +0 · asked 0 · hold · trail - | no hold: the statement is cancelled → `released` · cancelled, open 4 · payments +0 · notes +0 · asked 0 · ok · trail - |

¹ Cannot happen: an attempt is written only for an issued statement, and a statement is issued once: no issue follows an attempt. Proven by `TestIntegrationWalletAttemptCannotHappen/issued_once`.
² Cannot happen: billing answers only the request the engine made, inside the ask, on a requested attempt under its row lock; the store records an answer only on a requested or taken attempt. Proven by `TestIntegrationWalletAttemptCannotHappen/answer_only_on_an_asked_attempt`.
³ Cannot happen: only an attempt billing has taken is booked. Proven by `TestIntegrationWalletAttemptCannotHappen/only_a_taken_attempt_is_booked`.

Two rules make the rest of the table: ONE open attempt per statement (the unique index `payment_intents_one_open_wallet_attempt` refuses a second; proven by `TestIntegrationWalletAttemptOneOpen`), and THE HOLD (every writer is refused while the attempt is requested, taken or mismatch; proven by the writer rows of those three columns).

224 cells: 61 cannot happen, 163 with a behaviour.
<!-- wallet-state-table:end -->

**RBAC the chart needs (least privilege).** The adapter is read-only against
the cluster:

| Resource | Verbs | Scope |
|---|---|---|
| `organizations.orgs.openova.io` | get, list, watch | ClusterRole (the CRD is cluster-scoped) |
| `namespaces`, `pods`, `persistentvolumeclaims` | get, list, watch | ClusterRole (Organization namespaces are discovered by label) |
| `virtualmachines.compose.openova.io` | get, list, watch | ClusterRole (virtual machine Applications in those namespaces) |
| `helmreleases.helm.toolkit.fluxcd.io` | get, list, watch | ClusterRole (which workloads of an Organization the platform runs; no usage is written until they are read) |

The bp-chargeback chart today ships a zero-RBAC ServiceAccount; the chart
change adding this ClusterRole (plus the
`ADAPTER_ENABLED` / `BILLING_HOOK_*` env wiring and the image/appVersion
roll) is the follow-up chart release — until it lands, the adapter decides
itself off in-cluster because the API calls are forbidden, and logs why.

## Standalone installation

The chart installs on a Kubernetes cluster that runs no Catalyst: the installation option `operator-central`
with the OpenOva adapter off. The engine then owns its customers, sources, price books, statements and account
credit, and talks to nothing of a Sovereign. Every value of the option is in one committed file,
[`chart/values-standalone.yaml`](chart/values-standalone.yaml); install with that file alone, after you have
replaced the values it marks "yours":

```bash
helm install chargeback products/chargeback/chart --namespace chargeback --create-namespace \
  -f products/chargeback/chart/values-standalone.yaml
```

**The engine cannot run without a secret store of the OpenBao kind.** Its master key is born in the store and
mounted from it, and its database users are issued by the store's database engine; no setting replaces either.
"No trace of the platform" therefore means that you bring your own OpenBao, at the address the file names.

**Prerequisites.** The names below are those of the release `chargeback` in the namespace `chargeback`, as
in the command above.

- OpenBao at `openova.secrets.openbaoAddress`, its server pods in the namespace
  `openova.secrets.openbaoNamespace` with the labels `app.kubernetes.io/name: openbao` and
  `component: server`, and in it:
  - Kubernetes auth at `auth/kubernetes`, accepting service-account tokens of the audience `openbao`, with
    three roles: `workload` bound to the ServiceAccount `chargeback` (read on
    `mounted/data/chargeback/sa/chargeback/app-encryption-key/*` and on
    `db/creds/chargeback.chargeback.chargeback.rw`), `secrets-birth` bound to `chargeback-secrets-birth`
    (create on `mounted/data/chargeback/*`, read on `mounted/metadata/chargeback/*`) and `db-binder` bound
    to `chargeback-openbao-db-binder` (create and update on `db/config/chargeback.chargeback-pg` and on
    `db/roles/chargeback.chargeback.chargeback.rw`);
  - a KV version 2 mount at `mounted` and the database secrets engine at `db`, which reaches the database
    on port 5432 (the chart's policy admits the OpenBao server pods there).
- The Secrets Store CSI driver with the OpenBao provider (the master key is mounted through a
  `SecretProviderClass` of provider `openbao`, role `workload`).
- CloudNativePG (`postgresql.cnpg.io/v1`) for the engine's private database (`cnpg.enabled` must stay `true`;
  there is no other way to the database), and a durable default StorageClass (never `local-path`), or
  `cnpg.cluster.storageClassName` naming one.
- Cilium for the network policies (`cilium.io/v2`) and the Gateway API with a Gateway of your own for the
  route, or `httpRoute.enabled=false` and a door of your own. The Gateway must be one Cilium serves: the
  ingress policy admits only Cilium's Gateway proxy, the reserved `ingress` entity, so a Gateway of another
  implementation is refused at the API port.
- A docker-registry Secret named `registry-credentials` in the release namespace, with credentials that can
  read `ghcr.io/openova-io/chargeback`: the image is not public. The database and Job images are public.
- A mail relay: a Secret whose keys are `SMTP_HOST`, `SMTP_PORT`, `SMTP_USER`, `SMTP_PASS` and `SMTP_FROM`.
  Without it the sign-in PIN and the invitations are only logged.

**The values in `chart/values-standalone.yaml`.** "yours" marks an example under `example.test` to replace.

| Value | Set to | Why |
|---|---|---|
| `config.profile` | `operator-central` | the option; the adapter never runs under it |
| `config.defaultOffer` | `false` | the chart's default is `true` (a Sovereign's storefront); off, nothing is published until a sovereign-admin enters an offer |
| `config.publicUrl` | yours: `https://<your hostname>` | invitation links and the Secure cookie |
| `config.operatorEmails` | yours: the sovereign-admins' addresses | who signs in as a sovereign-admin |
| `config.cloudApiEndpointTemplate` | yours: your cloud's endpoint pattern | required; the engine refuses to start without it |
| `sovereignFqdn` | empty | no Sovereign: no derived host, no storefront origin |
| `imagePullSecrets` | `registry-credentials` | yours: the Secret above; the image is not public |
| `cnpg.cluster.imageName` | `ghcr.io/cloudnative-pg/postgresql:16.4` | the public upstream image, for the database and the init container that waits for it |
| `cnpg.cluster.storageClassName` | empty | the default StorageClass; or name a durable one |
| `openova.secrets.openbaoAddress` | `http://openbao.openbao.svc.cluster.local:8200` | where the engine, the birth Job and the binder Job reach OpenBao |
| `openova.secrets.openbaoNamespace` | `openbao` | the namespace of the OpenBao server pods; the egress policy opens port 8200 to them |
| `openova.secrets.birthImage` | `docker.io/curlimages/curl:8.10.1` | the birth Job of the master key, from the public registry |
| `openova.secrets.dbBinderImage` | `docker.io/alpine/k8s:1.31.4` | the binder Job of the database users, from the public registry |
| `generatedSecrets.app-encryption-key.sharedAcrossRegions` | `false` | peer trust off: the key is born in this store only |
| `httpRoute.enabled` | `true` | the public route through your Gateway |
| `httpRoute.hostnames` | yours: your hostname | with no hostname the route renders nothing |
| `httpRoute.parentRef.name` | yours: your Gateway's name | the default `cilium-gateway` exists only on a Sovereign; without your Gateway the route is never accepted |
| `httpRoute.parentRef.namespace` | yours: your Gateway's namespace | the default `kube-system` is the Sovereign's |
| `networkPolicy.ingress.allowClusterEntity` | `false` | only the Gateway (the reserved `ingress` entity) reaches the API port; the default `true` admits every pod of the cluster for the platform console, which this cluster does not run. No other pod reaches port 8080, an in-cluster Prometheus included |
| `networkPolicy.ingress.publicReaders` | empty | the default admits the platform marketplace's billing service, which this cluster does not run |
| `forwardAuth.header` | empty | sign-in by the one-time PIN mailed through `smtp.existingSecret` |
| `forwardAuth.fromEndpointSelector.app.kubernetes.io/name` | yours: your gate's pods | read only with OIDC: set `forwardAuth.header` to the header your gate passes the verified address in, and `httpRoute.enabled=false` (the chart refuses the two together) |
| `forwardAuth.fromNamespace` | yours: your gate's namespace | read only with OIDC, as above |
| `smtp.existingSecret` | yours: the mail relay Secret | PIN and invitation mail |
| `adapter.enabled` | `false` | no ClusterRole, no Kubernetes API token in the pod, no Organizations |
| `adapter.billingHook.walletProvider` | `internal` | the engine's own account credit pays an issued statement |
| `adapter.billingHook.url` | empty | the debit at the platform's billing service needs the adapter |
| `enforcement.transport` | `none` | an entitlement decision changes only the engine's state (below) |
| `nats.url` | empty | no bus |
| `nats.credsSecret` | empty | no credentials file; on a Sovereign the engine signs in with its account of the platform's bus (`NATS_USER`, `NATS_SIGNIN_FILE`) |
| `otel.instrumentation` | empty | no OpenTelemetry Operator: no injection annotation (the Prometheus scrape annotations stay) |

**What it excludes.** The storefront (no package is published by default, and the public routes answer only
the installation's own origin), the debit port (`WALLET_PROVIDER=commerce` needs the adapter), the Git
projection and the model usage intake (the consumer of `catalyst.usage.recorded.v1` is part of the adapter).
An entitlement decision (a suspension by collections, a prepaid balance at zero, a sovereign-admin's decision)
changes the customer's status in the engine and writes the engine's audit log; it is NOT recorded in
`entitlement_decisions` (only the bus transport writes that table) and reaches nothing outside the engine.
Usage arrives from the engine's cloud collector, signed usage statements of a `bss-instance` source and
imported bill files. The render keeps label and annotation keys under `catalyst.openova.io` and
`secrets.openova.io` (the chart's and its secrets library's own names): they name no object and no API group,
and nothing on a cluster without the platform reads them.

**The checks.** `.github/workflows/build-chargeback.yaml` runs on every pull request that changes a file under
`products/chargeback/` or the workflow itself, and on `main` only when a change can change the image (not the
chart's templates, documents or `docrender/`). It runs `chart/tests/standalone-profile.sh`, which renders the
chart with `chart/values-standalone.yaml` alone, fails on any trace of the platform in the render, fails when
the ingress policy admits more than the Gateway at the API port, and fails when this table and the file name
different keys; and `TestStandalone`
(`internal/federation/standalone_integration_test.go`), which bills one customer against PostgreSQL with the
engine configured as this file configures it.

## Architecture pointers (one line each; the tables live in ADR-0014)

| Concern | Where it is decided |
|---|---|
| Composability + left-menu mapping (an application plugs into the console) | ADR-0014 D9/D9a + `Blueprint.spec.consoleUI` + Settings → Menu (PR #6724) |
| Entity types per deployment mode | ADR-0014 D2a |
| Billing source-of-truth per customer type (incl. dual-registered) | ADR-0014 D2b |
| Customer intake / import without duplication | ADR-0014 D8a |
| Collection modes (event-driven vs pulled change log vs sampled) | ADR-0014 D3a |
| Profiles `sovereign` / `operator-central` | ADR-0014 D10 |

## Lanes

| Lane | Content | Status |
|---|---|---|
| A (this directory) | Go service: domain + migrations, API, PIN auth, cloud collector (Huawei Cloud Stack Online / Kom4DC), rating, statements, image | shipped |
| B | React + TypeScript UI built into `ui/dist` and embedded by this binary | shipped |
| D | OpenOva adapter (`Customer ← Organization` sync, platform collector, billing hook) | shipped |

## Layout

```
products/chargeback/
├── cmd/chargeback/main.go        entry point: config → migrate → collector → HTTP
├── internal/
│   ├── adapter/openova/          OpenOva adapter (lane D): Organization → Customer sync,
│   │                             platform collector (pods/PVCs → k8s.* usage), billing hook (D6)
│   ├── api/                      /api/v1 handlers, session + PIN auth, authorization, UI serving
│   ├── capacity/                 pools of machines: the sellable arithmetic, the binding resource, the two
│   │                             walls and SKU shapes derived from SKU names (DESIGN.md §11); pure
│   ├── collector/huawei/         SDK-HMAC-SHA256 signer, gateway client, ECS/EVS/EIP/ELB/NAT listers,
│   │                             CTS change-log poller, CES sampler, kind → SKU mapping
│   ├── config/                   environment → Config
│   ├── finance/                  the finance handover (DESIGN.md §18): the double-entry emitter with its
│   │                             balance assertion, and the gateway settlement matcher; pure — no SQL, no clock
│   ├── window/                   the shared hour-slice window math both collectors bill by
│   ├── crypto/                   envelope encryption (AES-256-GCM, per-secret DEK wrapped by APP_ENCRYPTION_KEY)
│   ├── mail/                     SMTP sender, or log sender when SMTP_HOST is unset
│   ├── metrics/                  dependency-free Prometheus text registry
│   ├── rating/                   price book CSV import, exact decimal math, statement run
│   ├── store/                    Postgres store: embedded migrations, scoped queries
│   └── testdb/                   integration-test database helper
├── ui/embed.go + ui/dist/        embedded front-end (placeholder until lane B lands)
├── Containerfile                 multi-stage, distroless static, uid 65532, read-only rootfs
└── Makefile                      build / vet / test / integration / image / dev-db
```

## Domain

`customers` · `customer_users` · `cost_sources` · `credentials` (secret
envelope-encrypted, never returned by the API, never logged) ·
`resource_inventory` · `usage_records` (append-only facts, idempotent on
`(source, resource, sku, window_start)`) · `price_books` · `price_items` ·
`statements` · `rated_lines` · `invites` · `audit_log` · `sessions` · `pins` ·
`account_mappings` (the operator's chart of accounts) · `finance_periods` +
`finance_journal_lines` (a closed month and the journal it was closed on) ·
`finance_reconciliations` + `finance_reconciliation_lines` (DESIGN.md §18).
Migrations are Go-embedded and applied at startup (`store.Migrate`), tracked in
`schema_migrations`.

Compared with the build spec, `price_items` carries one extra nullable column,
`annual_price`, so that changing a price book's `annual_divisor` recomputes the
derived unit prices instead of silently leaving them stale.

## SKUs (Huawei, allocation-based, hourly)

| SKU | Unit | Quantity per hour |
|---|---|---|
| `ecs.<flavor_name>` | instance-hour | 1 (labels: status, flavor, vcpus, ram_mb) |
| `evs.ssd.gb` / `evs.hdd.gb` | gb-hour | volume size (SSD/GP/ESSD → ssd; SAS/SATA → hdd) |
| `eip` | hour | 1 |
| `eip.bandwidth_mbps` | mbps-hour | reserved bandwidth size (see below) |
| `eip.traffic_gb` | gb | outbound GB in the hour, for a traffic-billed address |
| `elb` | hour | 1 |
| `nat.<spec>` | hour | 1 |
| `ecs.cpu_util` | pct-hour-avg | hourly CES average (informational, never rated) |
| `eip.traffic_gb.observed` | gb-hour-out | outbound GB of a bandwidth-billed address (informational, never rated) |

An address bills **either** its reservation **or** its traffic, never both
(DESIGN.md §8.2). The charge mode is read from the address's bandwidth object:
a traffic-billed address emits no `eip.bandwidth_mbps` at all, and several
addresses sharing one pipe emit it once against the pipe (kind `bandwidth`,
keyed by the bandwidth id) rather than once each. An address whose gateway
reports no charge mode keeps billing its reserved size exactly as before.
`eip.traffic_gb` ships **unpriced** — no traffic price is invented here, so it
appears as unpriced usage until the operator enters the rate their contract
carries.

`unit_price = annual_price / annual_divisor` (default 8760). Stopped ECS
instances are rated per `price_books.bill_stopped`: `compute` (billed like
running), `storage-only` (no instance charge while stopped), `none` (neither the
instance nor the volumes attached to it while stopped).

## Collector

Every `COLLECT_INTERVAL` (15m) per verified source: list ECS, EVS, EIP (with the
VPC bandwidths that carry each address's billing shape, and one resource per
shared pipe), ELB and NAT (paginated, 15s per call), upsert `resource_inventory` (first_seen /
last_seen / deleted_at, status and flavor transitions in `attrs`), then recompute
usage for every touched UTC hour since the previous tick. Each record is one
contiguous single-status interval inside one hour, so a re-run over the same
hour updates the same row. The first pass backfills from the customer's
`start_date` (at most 31 days).

Every `CTS_POLL_INTERVAL` (5m): read `cts` traces (`trace_type=system`) and
apply `create*` / `delete*` / `resize*` / `stop*` / `start*` operations as exact
boundaries and transitions of the affected resource, then recompute the hours
from the event; `raw_ref` carries the trace id.

Hourly: `ces` `cpu_util` per ECS → `ecs.cpu_util`, and `ces` `SYS.VPC`
`up_stream` (outbound traffic, `filter=sum`, dimensioned by `bandwidth_id`) per
Elastic IP or shared pipe → `eip.traffic_gb` when the cloud bills that address
by traffic, `eip.traffic_gb.observed` when it bills the reservation.

Verification (activation): one signed `GET ecs /v1/{pid}/cloudservers/detail?limit=1`.
`2xx` ⇒ verified; `401`/`403` ⇒ failed with the gateway error code
(`APIGW.0301`, `EPS.0003`, …) in `last_error`; `404 APIGW.0101` ⇒ failed, API not
published.

**Per-source isolation.** Every tick walks the collectable sources one by one,
each step recover-guarded: one source's failure (gateway error, store error,
even a panic) marks only that source — `last_error` set, per-source exponential
backoff (≤ 6h) — and the loop continues with the next source. The tick result is
`ok` when every source succeeded and `partial` otherwise
(`chargeback_collect_ticks_total{step,result}`); per-source outcomes are counted
in `chargeback_collect_sources_total{step,result="ok|error|skipped"}`. A
credential that cannot be decrypted with the current `APP_ENCRYPTION_KEY` flips
its source to `failed` immediately and is **not retried every tick** — the
source rejoins collection only after a new credential is entered via
`POST /sources/{id}/credential`.

## API (`/api/v1`, JSON, cookie `cb_session` HttpOnly SameSite=Lax)

**Sign-in.** On a Sovereign the identity arrives from the SSO gate
(oauth2-proxy → Keycloak) on `TRUSTED_FORWARD_AUTH_HEADER` (`X-Forwarded-Email`),
with the user's directory groups on `TRUSTED_FORWARD_GROUPS_HEADER`
(`X-Forwarded-Groups`); standalone, a one-time PIN mailed to the address
(`POST /auth/pin/request` → `POST /auth/pin/verify` → `cb_session` cookie).
Either way the session's bindings are resolved on **every** request.

**Access (DESIGN.md §10).** Two scope kinds — `sovereign` and
`customer:<id>` — ten permissions, six roles that are fixed permission
bundles: `sovereign-admin` (everything), `billing-operator` (rating,
customers, issuing, collecting, capacity, audit — no settings, no access changes),
`finance-viewer` (read + export only), `customer-owner` (own costs and
invoices, top-up, own users / PO reference / tax registration),
**Access (DESIGN.md §10, §11.5).** Three scope kinds — `sovereign`,
`partner:<id>` and `customer:<id>` — eleven permissions, eight roles that are
fixed permission bundles: `sovereign-admin` (everything), `billing-operator`
(rating, customers, partners, issuing, collecting, audit — no settings, no
access changes), `finance-viewer` (read + export only), `partner-owner` (its
customers' costs and statements, its own account and margin, its retail rule
and its users), `partner-viewer` (those reads only), `customer-owner` (own
costs and invoices, top-up, own users / PO reference / tax registration),
`customer-billing` (own costs, top-up), `customer-viewer` (own costs). A
binding comes from `OPERATOR_EMAILS` (implicit `sovereign-admin`), from
`role_bindings` (the access API, the customer's Users tab, the customer's
`admin_email`, the partner's Users tab, the partner's `contact_email`, the
Organization sync), or from a directory group mapped in
`group_role_mappings`. A partner binding expands to the customers assigned to
that partner plus the partner's own party. A Sovereign permission covers every customer; a
customer permission covers that customer only. Other customers' ids answer
`404`; a missing permission answers `403` naming it. `customer_users` remains
as a view for older readers; the legacy `role` key on `/auth/me`
(`operator` / `customer-admin` / `customer-viewer`) still describes the
highest-power binding.

| Area | Endpoints |
|---|---|
| Auth | `POST /auth/pin/request` · `POST /auth/pin/verify` · `POST /auth/logout` · `GET /auth/me` = `GET /me` (email, `role`, `roles[]`, `permissions{scope: [...]}`, `scopes[]`) |
| Access (`settings.manage`) | `GET /access/roles` (any principal) · `GET/POST /access/bindings` · `DELETE /access/bindings/{id}` · `GET/PUT /access/group-mappings` — every change audited `access.binding` / `access.mapping` |
| Customers | `GET/POST /customers` (no price book — see below) · `POST /customers/import` (multipart CSV, raw CSV or JSON array) · `GET/PATCH /customers/{id}` · `POST /customers/{id}/organization-identity {decision: continue\|close, candidate}` (whose record it is, DESIGN.md §4.2) · `POST /customers/{id}/invite` · `GET/POST /customers/{id}/users` · `DELETE /customers/{id}/users/{email}` · `GET /customers/{id}/audit` |
| Invites (public by token) | `GET /invites/{token}` · `POST /invites/{token}/activate` |
| Sources | `GET /sources[?internal=true]` (operator-wide) · `GET/POST /customers/{id}/sources` · `GET/PATCH /customers/{id}/sources/{sid}` · `GET/PATCH /sources/{id}` (region, project_id, scope_token, domain_id, **price_book_id**) · `POST /sources/{id}/credential` (rotate + verify) · `POST /sources/{id}/verify` · `DELETE /sources/{id}` |
| Usage | `GET /customers/{id}/usage?from&to&group_by=sku\|resource\|day` · `GET /customers/{id}/inventory` |
| Model usage events (`metering.read` at the Sovereign or a partner) | `GET /usage-events/{id}?source=` (one event of `catalyst.usage.recorded.v1`: each measure booked — with its SKU, quantity in its unit (`1k-token` for tokens, `request` for `llm.<alias>.requests`, `second` for `llm.<alias>.audio_seconds`) and hour — or held with its reason; `unpriced_skus` are the booked SKUs the source's book has no item for) · `GET /usage-events?reason&limit` (the events with a held part, newest first, and the sentence of every reason). Each event is booked once by its source and id; an event the engine cannot book is held, never dropped or booked at zero, and booked by the hourly re-book once what it lacked arrives |
| Price books | `GET/POST /pricebooks` (**`scope`**: cloud \| platform) · `GET /pricebooks/template.csv` · `GET/PUT /pricebooks/{id}` · `GET /pricebooks/{id}/coverage` · `PUT /pricebooks/{id}/items` · `POST /pricebooks/{id}/import` · **`PUT /pricebooks/{id}/public`** `{public}` (`rating.manage`; one public book at a time — a second is `409`, a platform book `400`) |
| Public calculator (**unauthenticated**, rate-limited, DESIGN.md §12) | `GET /public/catalog` (the designated public list book + the catalog plans + the pay-per-use rates + regions + tax rate; every entry carries its product `family`, `service`, `display_name` and, where the SKU name says so, `vcpu` / `memory_gb` / `deployment` / `size` — the facts the `/estimate` service catalogue and its configurators are built from) · `POST /public/estimates` (`?preview=1` prices without saving) · `GET /public/estimates/{id}` (the shareable link). List prices only — never a negotiated book, a discount or a partner rate; no session is read and no cookie is set |
| Leads | `GET /leads[?limit]` (`customers.manage`) — the estimates a prospect left an address on, newest first |
| Price books | `GET/POST /pricebooks` (**`scope`**: cloud \| platform) · `GET /pricebooks/template.csv` · `GET/PUT /pricebooks/{id}` · `GET /pricebooks/{id}/coverage` · `PUT /pricebooks/{id}/items` · `POST /pricebooks/{id}/import` · items carry the rating shapes of DESIGN.md §15 — `tier_mode` (`graduated` \| `all_units`) + `tiers[{up_to, price}]`, `allowance` and `allowance_rollover` — on `POST /pricebooks/{id}/items` and `PATCH /pricebooks/{id}/items/{sku}`; an out-of-order ladder is refused with the reason |
| Partners (`partners.manage`; a partner owner holds `partner.self.manage` on its own) | `GET/POST /partners` · `GET/PATCH/DELETE /partners/{id}` (the delete is refused, naming what still depends on the partner) · `GET/POST /partners/tiers` · `PUT /partners/tiers/{id}/discounts` · `DELETE /partners/tiers/{id}` (refused while a partner is on the tier) · `PUT /partners/{id}/retail-rule` (re-derives; the response lists the below-buy lines) · `GET /partners/{id}/retail-book` · `GET /partners/{id}/customers` · `GET /partners/{id}/statements` · `GET /partners/{id}/margin?period=` · `GET /partners/{id}/account` · `GET/POST /partners/{id}/users` · `DELETE /partners/{id}/users/{email}` · `PATCH /customers/{id} {partner_id}` |
| Statements | `POST /statements/run {period, customer_id?}` · `GET /statements[?period&customer_id]` · `GET /customers/{id}/statements` · `GET /statements/{id}` · `GET /statements/{id}.csv` · **`GET /statements/{id}.pdf`** (the invoice as a document, `Content-Disposition: attachment; filename="<invoice number>.pdf"`; 503 with no renderer configured) · `POST /statements/{id}/issue` |
| Customer self-service (DESIGN.md §16; writes need `account.topup` on the customer — an owner or a billing user — or `billing.collect`) | `GET/POST /customers/{id}/payment-methods` · `POST /customers/{id}/payment-methods/{mid}/confirm` · `DELETE /customers/{id}/payment-methods/{mid}` · `GET/DELETE /payment-methods/{id}` — the card is entered on the GATEWAY's page; what is stored is brand, last four, expiry and the gateway's token id, and the token reaches no wire (`json:"-"`) and no audit entry. `POST /statements/{id}/disputes {reason, lines?}` · `GET /statements/{id}/disputes` · `GET /customers/{id}/disputes` · `GET /disputes/{id}` · **`POST /disputes/{id}/resolve {outcome: upheld\|rejected, note}`** (`billing.collect`) — upheld issues a credit note for the disputed amount through the §9.3 machinery, rejected clears the flag. Audited `payment_method.*` / `dispute.*` |
| Statements | `POST /statements/run {period, customer_id?}` · `GET /statements[?period&customer_id]` · `GET /customers/{id}/statements` · `GET /statements/{id}` · `GET /statements/{id}.csv` · `POST /statements/{id}/issue` |
| Contracts (DESIGN.md §15; writes `customers.manage`, reads `metering.read` at the scope, SLA credits `billing.issue`, every write audited `contract.*`) | `GET/POST /contracts[?customer_id&status]` · `GET /contracts/renewals[?on=YYYY-MM-DD]` (the notice window) · `GET/PATCH/DELETE /contracts/{id}` · `PUT /contracts/{id}/items` (committed-use and allowance lines; the list sent is the whole list) · `POST /contracts/{id}/sla-credit {statement_id, pct, measured_availability, reason}` (a real credit note, numbered and posted to the ledger) · `GET /customers/{id}/contracts` |
| Operator | `GET /overview` |
| Finance handover (DESIGN.md §18; reads need `audit.read` **and** `metering.read` at the Sovereign, writes `settings.manage`, every write audited `finance.*`) | `GET /finance/journal?period=YYYY-MM[&format=csv]` (double-entry lines against the operator's account codes, the totals and the balance check; a CLOSED period is served from the journal the close froze, so it exports byte-identically for ever) · `POST /finance/journal/export {period}` (queues the same journal as a TMF-shaped `journal` document on the commercial outbox, delivered like the bills) · `GET/PUT /finance/accounts {mappings:[{key, account_code, description}]}` (the chart of accounts; an unknown key is refused by name) · `GET /finance/periods` · `GET /finance/periods/{period}` (status, what blocks a close named row by row, and the balance check as a figure) · `POST /finance/periods/{period}/close` (409 naming every draft statement and open dispute; 422 if the journal does not balance; on success the period is stamped and its journal frozen) · `POST /finance/periods/{period}/reopen {reason}` (reason required, audited) · `POST /finance/reconciliation[?gateway=&from=&to=]` (a settlement file as multipart `file` or a `text/csv` body, or a fetch through `settle.Gateway.Settlements`; four buckets, nothing auto-corrected) · `GET /finance/reconciliations` · `GET /finance/reconciliation/{id}` |
| Capacity (DESIGN.md §11; reads `metering.read` at the Sovereign, writes `capacity.manage`, every write audited `capacity.*`) | `GET /capacity/overview[?region=]` (regions → zones → pools with their per-machine vector, the class split, sellable, the binding resource, the two walls and the order-by date, the basket headroom, `unplaced_skus`, `unshaped_skus`, `unmapped_regions`) · `GET/POST /capacity/regions` · `DELETE /capacity/regions/{id}` · `POST /capacity/regions/{id}/zones` · `DELETE /capacity/zones/{id}` · `GET/POST /capacity/zones/{id}/pools` · `PUT/DELETE /capacity/pools/{id}` · `GET /capacity/pools/{id}/headroom?basket=sku:units,…` · `GET /capacity/shapes` · `PUT /capacity/shapes/{sku} {resources}` · `GET/PUT /capacity/placements {pool_id, sku, class}` · `GET /capacity/resources` · `PUT /capacity/resources/{resource} {label, unit}` |
| Tax + e-invoicing (DESIGN.md §17; reads `metering.read`, writes `settings.manage`, every write audited `tax.rule.*` / `tax.category.*`) | `GET/POST /tax/rules` · `PUT/DELETE /tax/rules/{id}` — a rule is (country, region, category, kind, rate, validity, note); a kind other than `standard` must carry rate 0, and a second rule for the same country+region+category starting on the same date is `409`. `GET /tax/categories` · `PUT /tax/categories {sku, category}` · `DELETE /tax/categories/{sku}` — `sku` is an exact SKU or a prefix ending in `*` (`evs.*`). A customer's tax block is `PATCH /customers/{id}` (`customers.manage`): `tax_country`, `tax_region`, `tax_business`, `tax_registration_number`, `tax_exempt(+reason)`, `tax_rate`, and the certificate `tax_exemption_number` / `tax_exemption_expires_on` / `tax_exemption_scan_ref`. **`GET /statements/{id}/einvoice`** (the structured UBL-shaped document + its state) · **`GET /statements/{id}/einvoice.xml`** (the signed archival copy) — both follow reading the statement |
| Cost centres (DESIGN.md §19; reads `metering.read` at the scope — a customer owner reads its own — writes `customers.manage`, every write audited `costcentre.*`) | `GET/POST /customers/{id}/cost-centres` · `PUT/DELETE /cost-centres/{id}` · `GET /customers/{id}/cost-centres/rules` · `PUT /customers/{id}/cost-centres/rules {cost_centre_id\|code, tag_key, tag_value, priority?}` (one tag value names one centre, so re-pointing a value EDITS its rule) · `DELETE /cost-centres/rules/{id}` · `GET /customers/{id}/cost-centres/resources` · `PUT/DELETE /customers/{id}/cost-centres/resources/{resource_id}` (the per-resource override, which beats every rule) · **`GET /customers/{id}/cost-centres/report?period=YYYY-MM`** (`source: statement` = the invoice's own frozen figures with `agrees` stating the identity; `source: usage` = a period not rated yet) · `GET /customers/{id}/cost-centres/report.csv?period=` |
| Ops (root) | `GET /healthz` · `GET /readyz` · `GET /metrics` |

**Capacity** (DESIGN.md §11, founder direction 2026-09-13). Console menu
group **Plan → Capacity**. A region holds availability zones; a zone holds
**POOLS**, and a pool is a named set of identical machines: a machine count
and a **per-machine vector** of resources, with a `reserve` and an
`overcommit_ratio` **per resource** (vCPU may run 4:1 while the RAM in the
same chassis runs 1:1), plus a procurement `lead_time_days`. Resource kinds
are **data**, never an enum, so two vCPU pools coexist in one zone. A **SHAPE**
says how much of each resource one unit of a SKU consumes
(`ecs.m7n.2xlarge.8` is 8 vCPU and 64 GiB, read from the flavour name); a
**PLACEMENT** says a SKU sells out of a pool at a **class** — `guaranteed`,
`burstable` or `spot` — and the class lives there, not on the SKU, because
the same shape sold guaranteed and sold spot is two SKUs at two prices.

Consumption is never entered: it is the latest complete hour of the usage
ledger read through the shapes onto the pools the placements name, split by
class. Per pool, per resource: `usable = machines × per_machine − reserve`
and `sellable = G + (usable − G) × ratio` — **not** `usable × ratio − G`,
because guaranteed capacity consumes PHYSICAL capacity and only what
physically remains is multiplied, so every guaranteed unit sold removes
`ratio ×` of oversubscribed room. **Spot is excluded from admission
accounting on both sides**: it never refuses another class, and when the room
it runs in shrinks this product says HOW MUCH must be freed while the
platform decides WHICH instances. The **binding resource** is the one with
the least room as a fraction of what it could sell — a pool can be RAM-bound
with a third of its vCPU **stranded** — and free room is ONE **basket**
headroom over a named mix, never a per-SKU maximum. The trend view splits
history and projection by class and reports two walls, the **soft** one where
the pool reaches `sellable` and the **hard** one where guaranteed alone
reaches `usable`, each minus the lead time to give the **order-by date** —
the date that matters, since an alert on the wall itself fires too late by
exactly the time it takes to procure. A metered SKU with no shape is listed
under `unshaped_skus`; one no pool takes is listed per zone under
`unplaced_skus`; a metered region the admin has not added is
`unmapped_regions`. None of them is summed away, because usage counted
against nothing would otherwise read as spare capacity.
**Partners — resellers and agents** (DESIGN.md §11, founder direction
2026-09-11). ONE list price per SKU, two independent discount steps off it,
both decided by the one discount engine and its combination rule: the
customer's discounts give the **customer net** (what the end customer pays),
the partner's **tier** gives the **partner buy** (what the partner pays us),
and **margin = net − buy** is derived per line and never entered — there is
no markup typed per SKU anywhere. `bill_to = partner` (resell) invoices the
partner a **wholesale** statement of its customers' lines at the buy price
and prices its customers from a **derived retail book** materialised from its
retail rule (read-only, re-derived on a list, tier or rule change, warning on
any line below buy); `bill_to = customer` (agent) invoices the end customer
at our books and credits the partner a **commission** statement — `net − buy`
— as a ledger credit on its account. A partner is a PARTY: it owns one
`customers` row (`party_kind = partner`) and so has a balance, invoices,
payments and collections through the existing ledger. A third scope kind,
`partner:<id>`, expands to the partner's customers plus its party; the roles
are `partner-owner` and `partner-viewer`. One `POST /statements/run` writes
the customer statements and the partner statements together.

**Customer self-service** (DESIGN.md §16). Three things a paying customer
does without the operator. **Download the invoice** — the existing document
route, put on the statement view and on every row of the customer's invoice
list, landing under its invoice number. **Keep a payment method** — for a
customer collected through a gateway, `settle.Gateway` gains
`SetupMethod`/`ConfirmMethod` beside `VerifyCallback`, with
`ErrMethodSetupNotSupported` as the answer from the built-in manual gateway
(a bank transfer has no instrument to keep); the card is entered on the
gateway's own page and this product keeps the display record alone — brand,
last four, expiry, the gateway's token id — with the token unexposed by the
type and `CHECK (last4 ~ '^[0-9]{0,4}$')` on the column so a whole card
number cannot be recorded, and removal erases the token in the same
statement. **Dispute an invoice** — the statement gains `disputed_at` and
`dispute_reason`; the amount STAYS on the balance and leaves the aging
report's `overdue` figure (the invoice is still listed, marked `disputed`,
and the report and the evaluator both report a `disputed` count), until an
operator resolves it: upheld issues a credit note for the disputed amount
through the existing credit-note machinery and rejected clears the flag so
collections resume. A customer principal acts on its own customer only —
another customer's id is `404`.
**Contracts and commercial terms** (DESIGN.md §15, founder direction
2026-09-11). Console menu **Configure → Contracts**. A price-book item can
now carry an **allowance** (N units of the SKU included per billing period;
the excess at the item price, lapsing unless it says `rollover`), **volume
tiers** in the two industry modes — `graduated`, each band at its own price,
and `all_units`, the whole volume at the band the total reaches — and a
contract can carry **committed use** (a quantity for a term at a negotiated
rate; the committed quantity at that rate, the excess at list). A
**contract** holds the term, the auto-renewal and its notice period, a
monthly **minimum commitment** whose shortfall is invoiced as a named
`true-up` line, and its committed-use and allowance lines. **SLA credits**
(`POST /contracts/{id}/sla-credit`) go through the existing credit-note
machinery — same numbering, same allocation, same ledger entry — with the
percentage and the measured availability recorded on the note. **Renewal**
adds a step to the daily collections evaluator (`contracts_renewed` /
`contracts_expired`), not a scheduler of its own. All of it is computed in
`internal/rating` in one stated order — allowance, tiers, commitments,
discounts, true-up, tax — and then handed to the same discount engine and the
same partner waterfall, whose margin-is-buy-times-markup invariant is pinned
on a tiered line.

**Cost centres** (DESIGN.md §19, founder direction 2026-09-11). Console tab
**Customer → Cost centres**, and `/my/cost-centres` in the customer lens. A
cost centre is a **LABEL on one customer's spend — not a sub-account**: there
is no parent column, no ledger, no invoice and no users of its own, and it
enters the price waterfall at no point. Usage is attributed by the tag data
the collector ALREADY records (`labels.tags`, the same field the `tag:<key>`
explorer dimension reads): a **rule** maps one tag value onto one centre, a
**per-resource override** beats every rule, and everything neither names goes
to the visible `(unassigned)` bucket — never dropped, never spread over the
named centres. Two rules on different tag keys are ordered by `priority`
(then key, then value), so the answer never depends on row order.

`cost_centre` is a first-class explorer dimension, so
`GET /cost/explore?group_by=cost_centre`, the CSV export, the drill-in and a
**cost-centres section** on a customer's scheduled report all work through the
one code path.

An invoice gains a **per-cost-centre breakdown** frozen on the statement by
the rating run, exactly as the per-rule tax summary is. **The invoice's own
total does not change**: the breakdown apportions the statement's OWN net,
discount and tax across the centres pro rata by the period's usage, by the
largest-remainder method (`rating.ApportionWeights`, shared with the §17.3
tax split), so `sum(net) == subtotal`, `sum(discount) == discount_total`,
`sum(tax) == tax` and `sum(total) == total` are identities rather than
rounding coincidences, and every row satisfies `list = net + discount` and
`total = net + tax`. A charge that is not usage (a §15.4 true-up) is spread by
the same weights, and each row carries the `usage` weight so the basis is
visible. Deleting a centre or a rule never touches an invoice already issued —
the column stores codes, not foreign keys. Nothing here writes money, so a
**closed period** (§18.4) stays closed by construction: the only thing that
writes a breakdown is the rating run, which a closed period already refuses.

**Two layers, one book per source** (DESIGN.md §2, founder direction
2026-09-08). Every cost source belongs to the **cloud** layer (a cloud
project: `huawei-project`, `file`) or the **platform** layer (an Organization
on this Sovereign: `openova-org`), and the price book that rates it is
assigned **to the source**, not to the customer — its `scope` must equal the
source's `layer`, or the API answers 400 `price book scope X does not match
source layer Y`. A customer's statement is the sum of its sources, each rated
by its own book, and is issued in one currency (a customer whose sources use
books of different currencies is refused with 400).
`customers.price_book_id` is deprecated: `POST|PATCH /customers` decode the
key and ignore it, and the column is never written again.

A source may be **disabled** — decommissioned: the collector skips it and it
counts as neither verified nor live, but its collected history still rates,
in the explorer and on every statement already issued from it
(`PATCH /sources/{id} {"disabled": true}`, operator-only).

**The Sovereign is not a customer.** Its own platform footprint is metered on
one internal source (`kind=openova-platform`, `internal=true`, no customer),
which every customer-facing query excludes and only `GET /allocation` reads —
as the `platform-overhead` row of that report.

Money and quantities are emitted as exact JSON numbers taken from Postgres
`numeric` columns; the service never does money math in floating point.

A customer created by the operator starts `pending`; the first successful
source verification outside the invite flow (`POST /sources/{id}/verify` or a
credential entry that verifies) activates it, with an audit entry recording
`activated via source verification` — otherwise its verified sources would
never be collected. The customer detail and the source verify/rotate responses
carry `collecting: true|false` (customer active ∧ source verified — the exact
gate the collector applies), so the UI can say why nothing flows.

**Notifications (DESIGN.md §21).** Every message the product sends is a named
**event** with a documented payload, rendered from a **template** carrying a
**locale** key, carried by a **channel**, and recorded as **one row per
delivery attempt**. Eight events, and `Send` refuses a key that is not one of
them: `auth.pin`, `customer.invite`, `statement.issued`,
`collections.reminder`, `collections.escalation`, `account.low_balance`,
`budget.threshold`, `report.scheduled`.

| Route | Permission |
|---|---|
| `GET /notifications/events` | `metering.read` — the catalogue, the channels with their availability, the templates, the locales |
| `GET /notifications/preferences` | `metering.read` — the rows, plus what each event RESOLVES to at the Sovereign scope |
| `PUT /notifications/preferences` | `settings.manage` — body `{event, enabled, channels[], locale, email?, customer_id?}` |
| `DELETE /notifications/preferences/{event}` | `settings.manage` — `?customer_id=&email=` names the scope; returns it to the default |
| `GET /notifications/deliveries` | `audit.read` — `?event=&status=&customer_id=&recipient=&limit=`; `status=problems` is failed + unavailable |
| `GET /customers/{id}/notifications/preferences` | `metering.read` on the customer (`?email=` resolves for one user) |
| `PUT /customers/{id}/notifications/preferences` | `customer.self.manage` — the path pins the customer |
| `DELETE /customers/{id}/notifications/preferences/{event}` | `customer.self.manage` |
| `GET /customers/{id}/notifications/deliveries` | `metering.read` on the customer — its own rows only |

Preferences resolve **most specific first** — this person on this customer,
then this person Sovereign-wide, then this customer, then the Sovereign
default, then the event's own default, which for every shipped event is *send*.
A **mandatory** notice (an invoice, a dunning reminder, the sign-in code, the
activation link) can be switched off by nobody: the write is refused with a
message saying why, the resolver ignores a disabling row however it got there,
and its channels are a floor a preference may add to and never remove from.

**Email** is the implemented channel. **SMS is declared and has no transport** —
Omantel's gateway specification has not been provided, so there is no endpoint,
credential shape or payload to implement against. It refuses at send time with
that reason, records the refusal as `unavailable`, and is never retried; the
console shows the reason verbatim. Nothing stubs a send.

A failed delivery is **visible**: three bounded attempts with a doubling
backoff (a permanent failure is not retried at all), a `failed` row the console
opens on, a `chargeback_notifications_total{event,channel,status}` counter, and
an error naming the event and the recipient.

Customer import CSV columns: `slug,name,admin_email,region,project_ids(;-separated),price_book,billing_mode,start_date`.
`price_book` names the **cloud** book the row's projects are rated by — it is
assigned to each imported source, and a platform book there is rejected for
that row.
Price book CSV columns: `sku,unit,annual_price,description` (template at
`/api/v1/pricebooks/template.csv`; a `unit_price` column may be given instead of
`annual_price`).

## Configuration (environment)

| Variable | Default | Meaning |
|---|---|---|
| `DATABASE_URL` | `postgres://chargeback:chargeback@localhost:5432/chargeback?sslmode=disable` | Postgres DSN; with `DATABASE_OPENBAO_ROLE` set it names only the server and the database, and one with a user or a password stops the start |
| `DATABASE_OPENBAO_ROLE` | unset | the dynamic role of the OpenBao database engine, `<namespace>.<service account>.<database>.<mode>` (SEC-300): every connection logs in as a user OpenBao issues at `db/creds/<role>`, read with the projected token `/var/run/secrets/openova-token/token` (role `workload`, audience `openbao`) and replaced at half the shorter of its lease and that token; the chart sets it. Unset ⇒ `DATABASE_URL` carries its own credentials (a run off a Sovereign) |
| `OPENBAO_ADDR` | unset | OpenBao's address, read when `DATABASE_OPENBAO_ROLE` is set; the chart sets `http://openbao.openbao.svc.cluster.local:8200` |
| `APP_ENCRYPTION_KEY` | required | base64 of 32 random bytes; wraps every stored secret (`make key`). Read only when the file `/var/run/secrets/openova/app-encryption-key` does not exist; when it exists the key is the file, and an empty file stops the start (SEC-246) |
| `OPERATOR_EMAILS` | empty | comma-separated operator sign-ins |
| `PUBLIC_URL` | `http://localhost:8080` | used in invite links and to mark the cookie Secure |
| `SMTP_HOST/PORT/USER/PASS/FROM` | unset | PIN + invite mail; unset ⇒ logged at info level (development mode) |
| `CLOUD_API_ENDPOINT_TEMPLATE` | required, no default | the cloud's endpoint pattern, an https URL of a host alone with two `%s` (service, region), such as `https://%s.%s.<API domain>`; absent, empty or another shape stops the start. Kit slot 13f builds it from the Sovereign's variable `CLOUD_API_DOMAIN`. Chart: `config.cloudApiEndpointTemplate` |
| `CLOUD_API_INSECURE_TLS` | `false` | `true` skips the check of the endpoint's certificate, only for an on-premises CA outside the image's trust store, as the installation says (slot 13f: the variable `CLOUD_API_INSECURE_TLS`). Chart: `config.cloudApiInsecureTls` |
| `COLLECT_INTERVAL` / `CTS_POLL_INTERVAL` / `CES_INTERVAL` | `15m` / `5m` / `1h` | collector cadences |
| `COLLECTOR_ENABLED` | `true` | set `false` on API-only replicas |
| `COST_ROLLUP_ENABLED` | `true` | the daily cost rollup (DESIGN.md §20): the aggregated usage ledger the explorer and the Overview read. `false` is the kill switch for BOTH halves — nothing is built and no window is served from the rollup, so every read rates over the hourly `usage_records` (DESIGN.md §20.8 measures what that costs). The answers are identical either way, and no money is cached either way: a price change is always immediate |
| `COST_ROLLUP_INTERVAL` | `1m` | how often the builder rebuilds the `(source, day)` partitions a usage write has marked. A stale partition is served live, so a stopped builder costs a slower page and never a wrong figure |
| `PACKAGE_INCLUDED_LINES` | `true` | a 0.000 line per boolean feature a package INCLUDES on every statement of an Organization on a plan (DESIGN.md §22.2), so the invoice shows the value the package carries. `false` keeps the included features on the published document and the console only — the statement carries no 0.000 lines for them; add-on lines, allowances, caps and the level / access rows (which never produce a line) are unaffected. Chart: `config.packageIncludedLines` |
| `PROFILE` | `sovereign` | `sovereign` or `operator-central`; surfaced in `/auth/me` and `/overview` |
| `ADAPTER_ENABLED` | auto | OpenOva adapter override: unset = on when `PROFILE=sovereign` AND in-cluster Kubernetes configuration exists; `true`/`false` force it |
| `WALLET_PROVIDER` | `internal` | who owns a billed Organization's wallet: `internal` (the engine's account credit) or `commerce` (the billing service's order wallet pays each issued invoice, DESIGN.md §9.2); any other value, `commerce` without `BILLING_HOOK_URL` or `BILLING_HOOK_BEARER_FILE`, or `commerce` with the adapter off stops the start. Chart: `adapter.billingHook.walletProvider`; slot 13f sets `commerce` |
| `BILLING_HOOK_URL` | unset | billing service base URL of the wallet debit port; required with `commerce`, refused with `internal`. Chart: `adapter.billingHook.url` |
| `BILLING_HOOK_BEARER_FILE` | unset | file holding the bearer of the wallet debit — the projected ServiceAccount token of audience `billing-wallet` the chart mounts at `/var/run/secrets/billing-wallet/token` under `commerce`; re-read on every call. Named without TOKEN/KEY/SECRET for the Kyverno `secret-not-in-env` policy |
| `TRUSTED_FORWARD_AUTH_HEADER` | unset | the request header carrying the identity the Sovereign's SSO gate verified (`X-Forwarded-Email`); unset = the header is ignored entirely. Only safe when the gate owns the public hostname — the chart refuses `forwardAuth.header` together with `httpRoute.enabled` |
| `TRUSTED_FORWARD_GROUPS_HEADER` | `X-Forwarded-Groups` | the header carrying the identity's directory groups (comma-separated), each looked up in `group_role_mappings` (DESIGN.md §10). Honoured only while `TRUSTED_FORWARD_AUTH_HEADER` is set |
| `PUBLIC_CALCULATOR_ORIGINS` | empty | comma-separated origins allowed to call `/api/v1/public/*` cross-origin and to frame `/estimate` (the marketplace, a partner site); empty = same origin only and the page cannot be framed, `*` = any. Every other path keeps `X-Frame-Options: DENY` |
| `PUBLIC_CALCULATOR_RATE_PER_MINUTE` | `60` | per-client-address budget on the public calculator routes (token bucket, one minute's burst); beyond it the route answers `429` with `Retry-After` |
| `NOTIFICATION_RETENTION_DAYS` | `180` | how long the notification DELIVERY LOG is kept (DESIGN.md §21.6) — one row per delivery attempt, which is what answers "was the customer told". Long enough by default that "did they get the August invoice" is answerable in December; `0` keeps it for ever. Purged by the hourly housekeeping pass. How long that record may be held is the operator's own data-retention decision, which is why it is configuration — the retry ladder deliberately is NOT, so no deployment can turn a failed delivery into an unbounded loop |
| `EINVOICE_PROFILE` | unset | the e-invoicing profile (DESIGN.md §17): unset = **OFF** — nothing is built at issue, the two e-invoice routes answer 404, and issuing behaves exactly as it did. `oman` builds, validates, signs and archives a UBL-shaped e-invoice with a base64 TLV QR payload at issue, and refuses an issue that cannot yield a compliant one with every problem listed |
| `EINVOICE_SIGNER_PATH` | unset | file holding the PEM signing key — the Secret the chart mounts. RSA, ECDSA or Ed25519; PKCS#8, PKCS#1 or SEC1. Wins over `EINVOICE_SIGNING_KEY`. Named without PASSWORD/TOKEN/KEY/SECRET anywhere in it, per the Sovereign's Kyverno `secret-not-in-env` policy — that match is on a SUBSTRING, so a `_FILE` suffix does not rescue a name containing KEY (`EINVOICE_SIGNING_KEY_FILE` is read as a deprecated alias for one release). With a profile configured and NO key, issuing is refused with a message naming this variable — never a half-signed invoice. The key is never logged, never returned by any endpoint and never archived; what is archived is the document and its SHA-256 hash |
| `EINVOICE_SIGNING_KEY` | unset | the literal PEM, for a local run where no file is mounted |
| `EINVOICE_SIGNER_ID` | unset | a NAME for the signing key, recorded on the document so a rotation is traceable. Never key material |
| `NATS_URL` | unset | the platform's bus (BSS-090). An event is a row of `event_outbox` written in the transaction of the state change it reports; the relay publishes the rows in the order written, with `Nats-Msg-Id` = the row's id (also the CloudEvents id), and marks a row published only after the bus acknowledged it. Connected only when the adapter is on as well; unset or adapter off ⇒ no connection and no relay. A bus that is down fails no request: the events wait in the table. Chart: `nats.url`; the Sovereign slot sets `nats://nats-jetstream.nats-system.svc.cluster.local:4222` |
| `NATS_CREDS_FILE` | unset | path of a NATS credentials file; the chart mounts the Secret `nats.credsSecret` at `/var/run/secrets/nats/nats.creds`, for a bus of your own. Unset ⇒ no credentials file |
| `NATS_USER`, `NATS_SIGNIN_FILE` | unset | the account of the engine on the platform's bus and the file with its password, which the chart mounts from the secret store. The file is read at every connection, so a new password needs no new setting. Both unset ⇒ the client does not sign in |
| `EVENT_SOURCE` | `chargeback` | the CloudEvents `source` of every event the engine sends; the chart sets `chargeback/<sovereignFqdn>` |
| `ENFORCEMENT_TRANSPORT` | `events` | how an entitlement decision (suspend, resume, overage-stop, overage-resume) reaches the platform (DESIGN.md §9.6, BSS-112). Every decision is a row of `entitlement_decisions` with an identifier (a ULID) and a sequence that rises with each decision about the same Organization. `events`: the row and its event `catalyst.entitlement.decision.v1` are written in one transaction and the relay publishes it; only while the bus is on (the adapter on and `NATS_URL` set), else nothing is enforced at the platform. catalyst-api commits the decision with the trailer `Decision-Id` and stamps the Organization with `catalyst.openova.io/decision-id`; the org sync marks the decision applied (`applied_at`) when it reads that decision's own id in the annotation, marks an earlier decision a later one of another id overtook superseded (`superseded_at`, `superseded_by`), never applied, tells the operator once of a decision neither applied nor superseded after 15 minutes, and `GET /api/v1/customers/{id}/suspensions` lists the decisions with `applied_at`, `superseded_at` and `superseded_by`. `none`: nothing is enforced at the platform. Any other value stops the engine at start; the engine calls no API of the Sovereign. A retry of a decision carries the identifier and the sequence of the first attempt. Chart: `enforcement.transport` |
| `LISTEN_ADDR` | `:8080` | |

## Development

```
make test                        # go vet + unit tests (no database needed)
make dev-db                      # local Postgres in a container, for tests: no disk syncs
make integration                 # unit + integration tests against CHARGEBACK_TEST_DATABASE_URL, one package at a time
make key                         # fresh APP_ENCRYPTION_KEY
APP_ENCRYPTION_KEY=... OPERATOR_EMAILS=you@example.com make run
make image                       # container image (build context = this directory)
```

Integration tests share one database and truncate it between tests, which is
why `make integration` passes `-p 1`.

## Synthetic history (showcase)

`cmd/seed-history` fills the database with a deterministic three-month trading
history — 1 June to 1 September 2026, hourly — for six showcase customers, so
the console can be demonstrated with a past instead of a blank explorer. Three
buy National Cloud resources (`file` sources on the National Cloud list) and
three are Organizations of this Sovereign on catalog plans (`openova-org`
sources on "OpenOva plans"):

| Customer | Layer | Story |
|---|---|---|
| Gulf Retail Group | cloud | steady e-commerce; worker pool 6 → 10 ECS on a weekly rhythm, EIP bandwidth on a daily traffic curve, a 14–16 July promo, EVS 2 → 3.5 TB, a bandwidth anomaly on 22 August, 1,800 OMR budget |
| Muscat Health Systems | cloud | migration: 4 × `m7n.2xlarge.8` replaced over 15–17 July by 8 × `m7n.xlarge.8` (both generations overlap), 6 TB SSD, 10 % off the new compute from 1 August |
| Dhofar Logistics | cloud | bursty batch: 2 base servers plus 6–14 more between 02:00 and 06:00 daily; joined 20 June, left 25 August |
| Nizwa Fintech | platform | growth: plan S → M (1 July) → L (10 August); pods 12 → 40 vCPU-hours; PVC 200 → 900 GB |
| Sohar Ports Analytics | platform | plan M throughout, nightly ETL peaks, suspended 18–24 July (no pods, plan still billed) |
| Salalah Tourism Board | platform | plan XL June–July, downgraded to M in August |

Plus a global 5 % "launch" campaign for June. Every one of the six is
decommissioned before the window closes — usage stops, resources are marked
deleted, the customer goes `suspended` and the reason is written to its audit
trail — so **from 2 September only the real data is there** and they read as
having been moved off or shut down. What carries the series across that join is
the landlord backfill described below.

Everything the API can express goes through the API as the operator, so the
product's own validation, auditing and upsert rules apply. The usage ledger,
the inventory and the backdating of created/issued timestamps have no endpoint
(the collectors write them), so those go through the same `internal/store` the
collectors use — which is why `--dsn` is required.

**Marking and removal.** Customers and sources are named `demo-*`, discounts
and budgets `demo: *`, and every usage record and inventory row carries
`{"synthetic":"true"}`. `--purge` removes exactly those rows — measured against
a control: a real customer named `acmewalk307`, a real discount literally named
`demo` and a real budget named `demonstration cap` all survive it. The source
name is a selector in its own right, not merely a label: the landlord backfill
hangs off a REAL customer, so a purge that reached sources only through the
customer slug would strand three months of synthetic rows on a live ledger.
Price books are never removed: `"National Cloud list 2026"` and `"OpenOva
plans"` are shared with real customers and are never created over, re-priced or
deleted. Nor does a purge reverse `--neutralise-reservations` (the landlord
section below): the real `eip.bandwidth_mbps` rows it removed were never
billable, and they are not put back.

```bash
# Preview the plan and the totals — no service, no database, nothing written.
go run ./cmd/seed-history --dry-run

# Seed hw307. Reach the app and its database without exposing either: the
# DSN is read from the cluster at run time and never written down.
kubectl -n chargeback port-forward svc/chargeback 18080:8080 &
kubectl -n chargeback port-forward svc/chargeback-pg-rw 15432:5432 &
DSN="$(kubectl -n chargeback get secret chargeback-db-dsn \
         -o jsonpath='{.data.DATABASE_URL}' | base64 -d \
       | sed 's#@[^/]*/#@127.0.0.1:15432/#')"

go run ./cmd/seed-history \
  --base-url http://127.0.0.1:18080 \
  --forward-auth-email <an address in OPERATOR_EMAILS> \
  --dsn "$DSN"

# Remove everything it created, and nothing else.
go run ./cmd/seed-history --purge --dsn "$DSN"
```

Flags: `--base-url`, `--forward-auth-email` (header name from
`TRUSTED_FORWARD_AUTH_HEADER`) or `--session-cookie`, `--dsn`, `--from`,
`--to` (exclusive), `--seed` (default 2026 — the same seed always produces the
same bytes), `--dry-run`, `--purge`, `--only <slug>`,
`--landlord <slug>` (default `hw307-omani-works`, empty disables),
`--landlord-until <RFC3339>` (default: discovered from the ledger),
`--neutralise-reservations` (default on; see the landlord section below) and
`--cloud-book <name or id>` (default: resolved, see below).

### Which rate card the showcase is priced from

The command **borrows a rate card, it does not mint one**. Minting was a
defect: on hw307 it created `"National Cloud list 2026"` with nine rates while
the operator's own `"National Cloud 2026 list"` — 134 items — was already
there. One word apart, and not equivalent: `nat.1` was `0.11322489` against the
operator's `0.06037935`, `bill_stopped` `compute` against `none`, and several
rates differed in the last digits because the two cards were derived
independently. The showcase was priced from one card and the real customer
beside it from the other, so the demo was not comparing like with like.

Resolution order, logged with the reason on every run:

1. `--cloud-book <name or id>` — the operator overrides everything.
2. **The card the landlord's own cloud source is billed on.** The principled
   default: the showcase exists to be compared against the Sovereign's real
   usage, so it must carry the same rates.
3. The one cloud-scope book whose name reads as a National Cloud card. Two
   such cards is ambiguous and the run stops rather than guess.
4. A card an earlier `seed-history` run made — reused, never duplicated.
5. Only if none of those resolve: create
   `"Showcase cloud rates (seed-history)"`, a name no operator would mistake
   for their own.

`"OpenOva plans"` is unchanged: the platform book is still the product's own
`EnsurePlanBook`.

**Repairing a database that already has the duplicate.** When a card an earlier
run made is still there and a different one resolves, the run re-points every
showcase cloud source and customer onto the resolved card, **drops the showcase
statements rated on the old one** so they are regenerated, and then removes the
duplicate. The delete is refused — loudly, and the book left in place — if any
source, any customer or any issued statement still uses it, and only a card
this tool is known to have made is ever a candidate. `--purge` is unchanged: it
never removes an operator's book.

Because the showcase moves onto the operator's rates, **its historical figures
shift**, and the run says so in as many words. Measured on the scratch database
that reproduced the hw307 state: three sources re-pointed, eighteen statements
dropped and re-rated, the duplicate removed, and Gulf Retail's June moved from
1,414.14 to 1,376.19 OMR.

Re-running is safe: usage upserts on `(source, resource, sku, window_start)`,
customers and sources are matched by slug and name, and an already-issued
statement is left alone by the product itself. Measured: a second run changed
no row count and no metered quantity.

The generators live in `internal/synth` and are pure — no HTTP, no SQL — so
the patterns, the scaling events, the migration, the spike and the plan
switches are unit-tested directly, including that the 22 August spike is
flagged by the product's own `internal/anomaly` rule at z ≥ 3.

### The landlord backfill — continuity across the join

The six customers above were, at first, the only history there was, and the
overview chart said so in two ways the founder caught immediately: 1 September
was an **empty bucket** (the showcase stops at midnight on the 1st, the real
collection on hw307 begins at 10:21:09 on the 2nd), and the series **jumped**
from about 150 OMR a day of showcase customers straight to about 594 OMR a day
of real usage in an entirely different service mix, as though the platform had
sprung into existence fully formed. (About 494 of those 594 OMR turned out,
on 10 September, to be a reservation the cloud never billed — see *Traffic,
not reservation* below.)

`--landlord <slug>` closes both. It gives the Sovereign's own landlord
customer — a REAL customer, `hw307-omani-works` by default — a synthetic past
that grows into the shape its real usage actually has, and stops one hour
before the first real record:

| SKU | at the start (1 June) | 1 July | 1 August | measured end state |
|---|---|---|---|---|
| `ecs.m7n.2xlarge.8` | 6 | 8 | 10 | 10 × 1 instance-hour |
| `ecs.m7n.xlarge.8` | 2 | 2 | 2 | 2 × 1 instance-hour |
| `eip` | 4 | 5 | 6 | 6 × 1 hour |
| `eip.traffic_gb` | 4 addresses on the daily curve | 5 | 6 | 6 × outbound GB in the hour, ~0.1 GB per address per hour on average (a gauge — same curve, not the same number) |
| `evs.ssd.gb` | 70 volumes, 1,400 GB | — grows — | — grows — | 102 volumes, 2,281 GB |
| `nat.1` | 2 | 2 | 2 | 2 × 1 hour |
| `elb` | 2 | 2 | 2 | 2 × 1 hour |

That end state prices at **102.23 OMR a day** at the rates in `internal/synth`
against **99.69** for a real day of the same shape on the operator's card
without the reservation line (594.09 − 494.40, see below), a seam 2.55 % wide.
`TestLandlordSeamMatchesTheMeasuredRealDay` fails if it ever opens past 3 %.
The whole 2.54 OMR of it is `nat.1`: the walked August book priced it at
0.11322489 an hour and the operator's own card at 0.06037935 — the same gap as
before, 0.43 % of a 594-OMR day and 2.5 % of a 100-OMR one, which is why the
tolerance moved from 2 % to 3 % while the slack in OMR shrank from 9.3 to
0.45. The test also requires the day *minus its NAT line* to sit under the
measured figure, so nothing but `nat.1` can hide inside the tolerance. On a
live Sovereign that gap does not exist at all, because the command prices the
backfill from the operator's card. `eip.traffic_gb` is on both sides of the
seam and priced on neither: it is the one SKU the test allows to be unpriced,
until the operator enters a traffic rate.

**Reservations do not move.** An instance-hour, an address's hourly fee, a NAT
gateway, a load balancer and each volume's size are billed for existing, so
each is constant per resource per hour and steps only when a resource is
added. The only total that drifts is storage, and it drifts because volumes
are created, not because a size wobbles. Jittering any of them would make the
data contradict the billing model it exists to illustrate; the tests pin it.

**Traffic, not reservation (10 September).** Until 0.1.26 the collector could
not read an Elastic IP's charge mode and billed every address its reserved
size, `eip.bandwidth_mbps` × hours — 3 × 300 + 3 × 100 = 1,200 Mbps, about
494 OMR a day — and the backfill mirrored that. Then the collector read each
address's bandwidth object: **all six** of the landlord's billable addresses
are `bandwidth_charge_mode = traffic`, `bandwidth_share_type = PER`. The cloud
bills their **outbound gigabytes** and reserves no pipe at all, so the 494 OMR
band was a charge the cloud never made, drawn through the whole showcase with
a cliff at the hour the new collector stopped writing it. The first hourly
`eip.traffic_gb` samples (10 September, 08:00–10:00Z) read 0.013–0.175 GB per
address per hour, about 0.1 on average, roughly 2.4 GB across all six in three
hours.

So each address now meters `eip.traffic_gb` (unit `gb`) and no reservation.
The hourly volume follows a daily curve in Oman local time — about 0.03 GB
through the night, 0.12 across the working day, a 0.20 peak at 20:00 — at
70 % on Friday and Saturday, jittered ±30 % per (seed, address, hour), with the
three 300-Mbps addresses carrying twice the volume of the 100-Mbps ones and
the six weights averaging to exactly 1. Measured on the generated week of
8 August: 96.5 GB across six addresses against 6 × 0.1 × 168 = 100.8 (4 % off,
pinned at 25 %), ratio 2.00, smallest hour 0.0098 GB — never zero, never
negative. The inventory row says what the collector's does, `bandwidth_mbps`
kept and `bandwidth_charge_mode` / `bandwidth_share_type` added, so a reader
comparing it with the real rows sees the same shape. Convergence for a gauge
means the same *shape* at the cut — six addresses on the same curve — not the
same number; `TestLandlordEndStateMatchesTheMeasuredShape` checks count and
unit exactly and the quantity within the jitter band.

**Neutralising the reservations the cloud never billed.** The real ledger
still held every `eip.bandwidth_mbps` row the old collector wrote for those
addresses. `--neutralise-reservations` (on by default, part of the landlord
step, so `--only landlord` runs it alone) deletes them: for every
**non-synthetic** address of the landlord whose inventory says
`bandwidth_charge_mode = traffic`, its `eip.bandwidth_mbps` usage rows go, the
count and the window removed are logged, and one entry on the landlord's audit
trail (`eip.reservation.neutralise`) records what was removed and why. It
refuses to touch an address on charge mode `bandwidth` (the cloud really does
reserve that pipe) or with no charge mode at all (an older gateway; it keeps
billing exactly as the collector does), and it never reaches the `eip` or
`eip.traffic_gb` rows, another customer's addresses, or a synthetic row. A pass
that finds nothing writes nothing, so a nightly re-run stacks no audit entries.
`TestNeutraliseRemovesOnlyTrafficBilledReservations` walks all of that against
a real schema. The neutralisation is a correction of the real ledger and is
**not reversed by `--purge`**: the rows were never billable, and the audit
entry carries no synthetic mark, so both survive a purge — the same test runs
one to prove it. A statement the operator issued over those hours is a
financial record and stands.

Where it writes, and what it refuses to write:

- **The customer is never created or edited.** It is found by slug and read.
  If there is no such customer the backfill is skipped with a log line, not
  forced. Measured: the customer row is byte-identical after a run.
- **No statements.** Usage and inventory only — the landlord's statements are
  the operator's business, and issuing one over invented data would put a bill
  in front of somebody.
- **Its own source**, `demo-<slug>-history`, carrying the same price book as
  the customer's real cloud source (looked up; the run fails naming what it
  found if there is not exactly one). Same customer means the explorer grouped
  by customer draws ONE continuous series; a separate source means `--purge`
  removes exactly the backfill.
- **Resources are handed over alive.** A machine still metering in the last
  hour did not go away, so it gets no `deleted_at` — unlike every showcase
  resource, which is decommissioned before its window closes.

The cut is discovered, not assumed: the earliest non-synthetic
`usage_records.window_start` for that customer, truncated to the hour.
`--landlord-until <RFC3339>` overrides it; `--landlord ''` disables the
backfill; `--only landlord` runs it alone.

Measured end to end on a scratch Postgres (the `chargeback-e2e` workflow's
shape, with control rows for the real half), under the reservation model the
backfill mirrored at the time: the daily series had **no empty day** across
all 98 days from 1 June to 6 September, and the landlord's last synthetic day
and first full real day were both 596.63 OMR — a 0.00 % seam. A purge then
removed 545,274 synthetic usage rows, 257 inventory rows and 7 sources while
leaving the landlord customer, its real source and all 14,300 real rows in
place. Under the traffic model the row and resource counts are unchanged (each
address still emits two lines an hour, the traffic meter in place of the
reservation); the seam at the new measured day is held by the unit test above
and has not yet been re-measured end to end on hw307.

## What an erasure keeps, and until when

The erasure of a person (`internal/store/erasure.go`) keeps the records of a
purchase and names in its answer the day on which their keeping ends.
`internal/store/erasure_ended.go` ends it. The chart's CronJob
`<fullname>-erase-ended` runs it once a day for the whole installation, as
`chargeback erase-ended` (`cmd/chargeback/eraseended.go`): the same image and
database role, no server, no master key. Values: `eraseEnded`.

- **A closed customer of the person:** its invoices, credit notes, payments,
  payment requests, account entries and the records handed to the finance system
  are deleted together, on the day the last of them ends, with the name and tax
  data on the customer's row. The booking and reconciliation lines lose the name
  and the references; their amounts stay, so a closed period stays balanced. A
  customer with a draft, or with use that no issued invoice holds, waits for that
  invoice first: it needs the name and tax data. The turnover of a period that was
  never closed is computed from the account entries and shrinks with them.
- **A customer that is still served:** no end day; its records go once it is
  closed and their keeping time is over, together with its contact, payment
  methods and access rights. Once somebody else is its contact, the
  records are no longer the person's and stay.
- **A document of another customer that names the person:** stays; on its own end
  day the address in it becomes `erased:<erasure id>`. An electronic invoice is
  left as it was signed, because another text would not match its hash and
  signature; the answer names it without an end day and says why.

The run finds the address through the salted digest of the request, which goes
with its last use. "Today" is the UTC date of the database's clock, read in the
transaction that deletes. Each erasure is one transaction: a second run, also one at the
same time, changes nothing, and a run takes everything that ended before it, so a
missed or failed day is made up. The table `erasure_ended` and the
log name the erasure, the kind and the count, never the person. A failed run is a
failed Job. An erasure answered before the migration that adds this has no end day here: its
records do not go by themselves although its answer names a day, and each run logs
how many such erasures there are.

## Operational notes

- The binary is static, runs as uid 65532 with a read-only root filesystem, and
  writes nothing to disk. State is the Postgres database (CNPG on a Sovereign).
- Rotating `APP_ENCRYPTION_KEY` requires re-wrapping the per-secret DEKs; until
  then sources whose credential cannot be opened report the failure on
  `POST /sources/{id}/verify` and are skipped by the collector.
- Multi-region: the service is stateless; run it against the DR-paired database
  and scale API replicas with `COLLECTOR_ENABLED=false` so only one collector
  runs per database.
- No NodePort anywhere: the chart (follow-up) exposes the service through the
  gateway HTTPRoute like every other Blueprint.
- The chart passes the Sovereign's Kyverno compliance set (`bp-kyverno-policies`)
  by rendering each policy's own accepted shape: `prometheus.io/scrape` pod
  annotations pointing at `GET /metrics` on the `http` port, the
  `instrumentation.opentelemetry.io/inject-go` annotation naming the
  Sovereign's `opentelemetry/default` Instrumentation CR (never paired with
  `otel-go-auto-target-exe`, so nothing is injected), a hostname
  `topologySpreadConstraints` entry (`ScheduleAnyway`), requests + limits on
  the CNPG instance, and no secret-shaped env name carrying a literal value.
  `chart/tests/kyverno-policies.sh` renders the chart and runs the full policy
  set against it with the kyverno CLI on every PR.
