# billing — the marketplace's order / checkout service

`org-billing` is the Organization service behind `POST /billing/checkout`
(and its `/billing/purchase` alias): it prices the cart, redeems a voucher,
settles the order from credit or opens a Stripe Checkout Session, records
the order row and the subscription, and emits `order.placed`. It also owns
vouchers (`/billing/vouchers/*`), the credit balance, Stripe webhooks, the
NewAPI metering ledger and the settlement-launch reconciler (#6242).

One Go module (`go test ./...` from this directory); `handlers/` is the HTTP
surface, `store/` the PostgreSQL store and migrations, `packages/` the BSS
price-book client. Deployed by `products/catalyst/chart/templates/org-services/billing.yaml`
into namespace `org-services`, Service `billing:8085`; the gateway
(`core/services/gateway`) exposes it under `/api/billing/*`.

## Pricing — where the money on an order comes from (#6971)

An order has exactly ONE price source, recorded on the row
(`orders.price_source`) and returned on the response, so the receipt and the
later reconciliation with BSS can be matched line by line.

### The authoritative document

When the checkout body carries a `package_sku` (`plan.m` — the SME storefront
chose a package on the S/M/L/XL comparison table), the order is priced from
the **Catalyst BSS public price book**:

    GET <CHARGEBACK_PUBLIC_URL>/api/v1/public/packages

the same public, sessionless document the storefront rendered the table from
(`core/marketplace/src/lib/packages.ts`). `packages/` fetches it, validates
the contract and caches it for 60 s. Money in the document is a string at the
currency's minor unit (`"9.000"`, OMR, three decimals); it is parsed with
integer arithmetic into baisa — no float ever touches a price, and a string
that is not exactly representable (`"1.5001"`) is refused.

| Line | Priced from |
|---|---|
| plan | the package's `price_month` |
| `addon.*` SKU, cell `optional` on this package | that cell's `price_month` |
| `addon.*` SKU, cell `included` on this package | 0 — the line is kept and marked `redundant` (not an error) |
| `addon.*` SKU, cell `not_offered` / no cell / SKU unknown to the book | **refused, HTTP 422** naming the add-on and the package |
| catalog add-on id (anything not `addon.*`) | `/catalog/addons` `price_omr`, as before |
| BCP topology `active-hot-standby` | billing's own surcharge (`activeHotStandbyPriceOMR`, #5104) |

`price_source` is then `bss:<price_book>@<prices_as_of>`
(`bss:OpenOva plans@2026-09-11`) and `package_sku` is stored on the order.

### The fallback — and what is NOT a fallback

- **No `package_sku` on the request** (the legacy plan deck, older clients):
  the price book decides; there is one price list. While it publishes
  packages the order is **refused, HTTP 409 `package-required`**. Only while
  it publishes none (BSS answers 404, the state of a fresh Sovereign before
  its first Organization, or lists no package) is the order priced from the
  catalog as before — plan from `/catalog/plans` (`price_omr`; an unknown
  plan is a 400), add-ons from `/catalog/addons`, the topology surcharge.
  `price_source = catalog`. A price book that cannot be read is a 503.
- **`package_sku` present but the price book publishes no package**: the
  package is not in the price book, **HTTP 422**.
- **`package_sku` present but the price book cannot be read** — BSS down, an
  answer other than 200 or 404, a body that is not the contract, a currency other than OMR, or
  `CHARGEBACK_PUBLIC_URL` set empty: **HTTP 503 `prices unavailable`**. The
  order is never silently priced from the catalog instead; the cached copy is
  not served past its TTL either, so a dead BSS is visible within a minute.

### Answers

| Case | Status | Body |
|---|---|---|
| priced | 200 | checkout response + `price_source`, `package_sku`, `plan_amount_baisa`, `lines[{sku,name,amount_baisa,redundant}]`, `topology_amount_baisa`, `amount_baisa`, `amount_omr` |
| add-on not offered on the package / unknown add-on / unknown package | 422 | `{"error": "...names both...", "addon_sku": "...", "package_sku": "..."}` |
| no `package_sku` while the price book publishes packages | 409 | `{"error": "package-required"}` |
| price book unreadable, or BSS pricing off and the request carries `package_sku` | 503 | `{"error": "prices unavailable — ..."}` |
| catalog unreachable / unknown plan (catalog path) | 400 | `{"error": "failed to compute order total: ..."}` |
| overage fields break a rule (see "Overage mode" below) | 400 | `{"error": "<sentence>"}` |

Pricing runs BEFORE the voucher is redeemed and before any row is written, so
a 409, a 422 or a 503 burns no redemption slot and leaves no order behind.

### `POST /billing/quote`

Prices the same body without creating anything. Public (no JWT; listed in
`main.go` `publicBillingPaths` and the gateway route table) because the
marketplace `/review` page renders its total before the customer signs in.
`/review` and `/checkout` take every figure from this answer
(`core/marketplace/src/lib/quote.ts`) and sum no money themselves — the
table, the review, the checkout and the receipt therefore show one number.

### Amounts on the row

`orders.amount_baisa` is the exact total. `orders.amount_omr` predates
sub-OMR prices; a BSS total can be fractional (plan M 9.000 + backup 1.500 =
10.500), so that whole-OMR view is rounded UP (`pricedOrder.WholeOMR`).

The credit ledger is exact. A row's value is `amount_omr × 1000000 +
amount_micro_omr` (millionths of one unit); a customer's balance is the sum
over the customer's rows (`Store.GetCreditBalanceMicroOMR`). Voucher grants
still write whole units into `amount_omr`. A checkout settled from credit
(`Store.CreditOnlyCheckout`, `Store.SpendCredit`) writes `amount_omr = 0` and
`amount_micro_omr = -(amount_baisa × 1000)`: an order of 10.500 against a
balance of 11 leaves 0.500. The checkout compares the order total with the
exact balance and sends an order the balance does not cover to Stripe, so a
checkout never takes the balance below zero. Rows written before this rule
(whole-unit debits) are not rewritten.

`GET /billing/balance` returns `credit_micro` (the exact balance, an
integer), `credit_baisa` (it divided by 1000, rounded down) and `credit_omr`
(it divided by 1000000, rounded down); each entry's `amount_baisa` and
`amount_omr` are the row's value rounded down the same way. The checkout
response's `credit_balance` is the whole-OMR view of what is left, rounded
down.

### The debit port — `POST /billing/metering/record` (BSS-124)

The engine (bp-chargeback) settles an invoice by debiting the wallet; this
route is the only way it does so (ADR-0028 B4).

- **Caller.** Only the engine. The bearer is its projected ServiceAccount
  token with audience `billing-wallet`. Billing judges it with one
  `TokenReview` (`handlers/tokenreview.go`, standard library only; the pod's
  own token and the cluster CA come from the projected volume
  `kube-api-access` in `billing.yaml`, the right to create a TokenReview from
  `billing-tokenreview-rbac.yaml`) and admits only the account `WALLET_CALLER`.
  No session token is accepted: `main.go` serves this path outside the session
  JWT check.
- **Request.** `{"order_id", "amount_micro_omr", "reason", "metadata":
  {"request_id"}}`. `order_id` is `orders.id` of the order that created the
  Organization; the wallet is that order's customer. `amount_micro_omr` is
  less than zero. `request_id` is the idempotency key (`external_ref`).
  `customer_id`, `amount_omr` and `metadata.tenant_id` are not read.
- **Rule.** `Store.DebitWallet` locks the customer's row (`SELECT … FOR
  UPDATE`), so two debits of one wallet are judged one after the other. A
  `request_id` seen before in this customer's rows is answered with the
  existing row and nothing is debited again. A `request_id` that only another
  customer's row holds is refused (409) and nothing is debited: the unique
  index on `external_ref` is over all customers. A debit the balance does not
  cover is refused whole: there is no partial debit and no overdraft; the
  wallet may reach zero, not below.

| Status | Body |
|---|---|
| 200 | `{"ledger_entry_id", "balance_after_omr", "balance_after_micro_omr", "duplicate": false}`; `duplicate: true` for a `request_id` seen before |
| 400 | `{"error": "<text>"}`: invalid body, no `order_id`, no `request_id`, no `reason`, an amount that is not negative |
| 401 | `{"error": "unauthenticated"}`: no bearer, or the TokenReview rejects it |
| 403 | `{"error": "forbidden"}`: a valid token of another account |
| 404 | `{"error": "unknown-order"}`: no order has this identifier |
| 409 | `{"error": "insufficient-funds", "balance_micro_omr": <n>}`: nothing was debited |
| 409 | `{"error": "request-id-conflict"}`: another customer's row holds this `request_id` (unique across the Sovereign); nothing was debited, and neither that customer nor its row is named |
| 500 | `{"error": "failed to debit the wallet"}`: the database failed; nothing was debited |
| 502 | `{"error": "token-review-failed"}`: the TokenReview call itself failed |

The NATS metering consumer does not use this route; it books through
`Store.RecordUsage`.

### Overage mode — capped or grow

A package is a prepaid minimum commitment. Each order chooses what happens
beyond it (founder model, 2026-10-10):

- **`capped`** (default) — nothing is billed beyond the package.
- **`grow`** — the Organization's quota is raised to a ceiling, and usage above
  the package allowance is billed in arrears at the package's pay-per-use
  overage rates. Nothing extra is charged upfront.

`POST /billing/quote` and `POST /billing/checkout` accept three optional
fields, all only on a package order:

| Field | Shape | Rule |
|---|---|---|
| `overage_mode` | `"capped"` \| `"grow"` | empty = capped; anything else → 400 |
| `grow_ceiling` | `{vcpu, memory_gb, disk_gb, bandwidth_mbps}` numbers | only with grow; a value omitted or 0 is the package's grow ceiling |
| `spend_limit_month` | money string, e.g. `"25.000"` | only with grow; more than zero, at most 3 decimals |

They are checked against the price book document:

- grow, a ceiling or a spend limit on an order without `package_sku` → 400
  "grow mode needs a package";
- grow on a package whose document has no `grow` block → 400 ("the M package
  does not offer grow mode");
- each ceiling value must be at least the package headline (`includes`) and at
  most the package's grow ceiling → 400 naming the dimension, the value and
  the range. A headline the document does not state leaves only the upper
  bound;
- DR `active-hot-standby` on a package whose `dr_topology` cell is
  `grow_only` (S/M/L): allowed in grow mode at 0 upfront (the standby's
  resources are billed as overage), refused with 422 in capped mode. XL
  includes it at 0 as before; a v1 document keeps billing's surcharge.

The quote (and the checkout response) echoes `overage_mode` (always),
`grow_ceiling` (the resolved ceiling, all four values, omitted when capped),
`spend_limit_month` (omitted when unset) and `overage_rates` — the chosen
package's `grow.overage_rates` as `{key, sku, unit, price_month}`, echoed in
both modes when the package offers grow, so the storefront can show what grow
would cost.

The order row persists `overage_mode` (TEXT, default `'capped'` — the backfill
for every older row), `grow_ceiling` (JSONB, NULL when capped) and
`spend_limit_month` (TEXT, NULL when unset). `order.placed` carries the same
three keys. The settlement launch body hands them to core/services/tenant:
`overage_mode` on every package order (so `capped` is explicit), the other two
only in grow mode; the Organization CR receives them as
`spec.commerce.overageMode` / `growCeiling` / `spendLimitMonth`.

### Prepaid amount — what the checkout collected for the package

A package is paid for in advance, and the checkout collects the first one.
On a package order the row persists `prepaid_baisa` (BIGINT, default 0 — the
backfill for every older row): the package's `price_month` plus every
non-redundant BSS `addon.*` line, never the topology surcharge (billing's own
figure) and never a catalog add-on, and never more than `amount_baisa`. M
4.490 with backup 1.500 is 5.990. `order.placed` and the settlement launch
body carry it as `prepaid_amount`, a money string at exactly three decimals
(`"5.990"`, omitted when zero); core/services/tenant persists it (the settled
order wins over a create-time value) and emits it on `tenant.created`; the
Organization CR receives it as `spec.commerce.prepaidAmount`. BSS credits it
on the Organization's first statement, so the package the checkout collected
is never charged twice.

### Configuration

| Env | Default | Source |
|---|---|---|
| `CHARGEBACK_PUBLIC_URL` | `http://chargeback.chargeback.svc.cluster.local:8080` — the Sovereign placement of bp-chargeback (bootstrap-kit slot 13f: release `chargeback`, namespace `chargeback`, `service.port` 8080) | chart value `orgServices.billing.chargebackPublicURL` |
| `CATALOG_URL` | `http://catalog.org-services.svc.cluster.local:8082` | `org-services-config` ConfigMap |
| `WALLET_CALLER` | `system:serviceaccount:chargeback:chargeback` — the engine, bootstrap-kit slot 13f | unset in the chart: the default is the engine |

The price-book client reads with a 5 s timeout and caches one document for
60 s per pod.
