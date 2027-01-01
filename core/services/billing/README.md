# billing — the marketplace's order / checkout service

`org-billing` is the Organization service behind `POST /billing/checkout`
(and its `/billing/purchase` alias): it prices the cart, redeems a voucher,
settles the order from credit or opens a Stripe Checkout Session, records
the order row and the subscription, and emits `order.placed`, written to the
event outbox in the order's own transaction. It also owns
vouchers (`/billing/vouchers/*`), the credit balance, Stripe webhooks, the
billing engine's debit port and the settlement-launch reconciler (#6242).

A checkout is only for an Organization the caller is owner or admin of:
billing asks the tenant service with the caller's own bearer before it
prices or writes anything (`handlers/caller.go`). A foreign and a nonexistent
Organization both answer 403; an unreachable tenant service answers 502.

### A repeated checkout is paid once

A client delivers a checkout at least once: a double click, or a repeat after
an answer that never arrived. Billing is the idempotent receiver. The client
names the attempt in the header `Idempotency-Key` (1 to 255 visible ASCII
characters; the storefront makes one per purchase,
`core/marketplace/src/lib/checkoutAttempt.ts`), and the table `checkout_keys`
keeps the key, a fingerprint of the content and the answer, written in the same
PostgreSQL transaction as the order and its debit (`store/checkout_key.go`).

- **Same key, same content:** 200 with the first answer, byte for byte. No
  second order, debit, redemption, event or launch. Two at the same moment are
  judged one after the other under the customer's row lock.
- **Same key, other content:** 422 with the code `idempotency-key-reused`,
  nothing is written. This answer means that the key has paid an order.
- **A question** (`"asks_only": true` in the body, with the key): never pays. 422
  as above when the key has paid. An order of the caller for this Organization that
  no key answers for was paid by a billing that kept no keys: 409 `already-ordered`
  with that order. Otherwise the key is closed and the answer is
  409 with the code `order-not-placed`, and every later request under it gets
  the same, also the first one when it arrives late. A question that comes
  while the first request runs waits for it under the customer's row lock. So
  "not placed" is final and the customer can order anew without paying twice. The
  question is about the caller's own key, so it is answered also when the
  Organization is gone. The storefront asks it whenever a repeat is refused.
- **A refused or failed attempt** leaves no key: the same key may run again.
- **Another key, the same purchase:** a second tab, a second device or a browser
  whose storage was cleared has a key of its own, so the key alone does not
  recognise the repeat. Under the same customer row lock billing compares the
  request with the customer's paid orders (`store/same_purchase.go`). The same
  plan, package, applications, add-ons, topology and overage answer is the same
  purchase, whatever the Organization, the order of the lists or the voucher;
  and one Organization is ordered once, whoever of its people orders: checkouts for
  one Organization wait for each other, and the second member is shown the first
  one's order. Nothing else that person bought is read or named. Once the tenant
  service has the order as paid, its own refusal comes first: 409 "This order is
  already paid", to every member. Otherwise the answer is 409 with the code
  `already-ordered`, `order_id` and `tenant_id` of the newest such order the
  customer still has, and nothing is written. An order whose Organization is
  deleted (event `tenant.deleted`, table `deleted_organizations`) is not one he
  still has, so an older one that lives is named instead; with none left the
  purchase is a new one. The event says only that an Organization was deleted: it
  may have been restored since. So before the transaction billing asks the tenant
  service for the status of each reported Organization of the same purchase, and
  only a confirmed deletion counts; without an answer the request gets 502 and
  nothing is written. `older` lists the other such orders, newest first, for a
  client that knows of a deletion before billing does. `living` names the
  Organizations of this purchase that were reported deleted and that exist after
  all, by the tenant service's word: a client whose own list misses one of them
  does not take it for deleted, and sends `besides_order` only when the customer
  asked for one more.
- **One more on purpose:** the customer who was shown that order and wants another
  one sends its id as `besides_order`. Only the order named in `order_id` counts,
  so two such requests at once are one order more, not two. It is an order for another
  Organization: one that has its order gets no second one, also not this way.
- **Two versions side by side:** while a new release is rolled out, an instance of
  the release before the checkout key can serve beside this one. It judges no
  repeat, so the shared database does: this version marks the orders it judged
  (`orders.same_purchase_judged`), and a trigger refuses any other completed order
  for an Organization that has one, or of the same purchase within an hour. The
  older instance rolls back and answers 500, nothing is paid. An order that it
  placed itself has no key: a question about a key for that Organization is
  answered `already-ordered`, never `order-not-placed`. The older instance does not
  know `besides_order` either: one more within the hour goes through at this version.
- **Ask before creating:** `asks_only` without `tenant_id` asks whether the caller
  already ordered this purchase: 409 `already-ordered` as above, or 200
  `{"already_ordered": false}`. It needs no key, writes nothing and does not count
  as a checkout attempt. The storefront asks it before every order, also for an
  Organization that exists, and orders nothing without an answer. A repeat from a
  second device so leaves no unpaid Organization behind, and an older billing,
  which refuses the question and does not recognise a repeat, gets no order.
- A client keeps what it sent, with its key, and repeats exactly that until it
  has an answer; it never builds the order again. The storefront does so, also over a reload
  and a sign-out. At sign-out it drops the content of a voucher order, because a
  code is a bearer value, and sends a question instead.
- **Scope:** a key belongs to one customer and one Organization; the ownership
  check runs first, also for a repeat. The comparison of purchases covers all
  orders of the customer and every order of the Organization, and holds for a
  checkout without a key too.
- **What a row holds:** the customer id, the Organization id, the key, the
  fingerprint, the order id and the answer (the priced purchase and the credit
  left). No mail address and no voucher code.
- **Keeping time:** 365 days, one row per paid or closed key. The customer's next
  paid or closed key removes that customer's expired rows, and a row goes at
  once with its order or its customer (`ON DELETE CASCADE`). A request
  without the header is a repeat when the same customer sent the same content
  without a header in the last 2 minutes; a client that wants two equal orders
  at once sends two keys.

A repeat counts against the checkout rate limit like any other request.

### An order that cannot be launched is paid back

A sovereign-admin pays an order back whose launch failed for good:
`POST /billing/admin/orders/{id}/pay-back` with
`{"reason": "...", "organization": "<its name>"}`
(`handlers/pay_back.go`, `store/pay_back.go`; the action "Pay back" on the
orders page of the sovereign-admin console).

- **It deletes the Organization for good, and says so first.** `GET` on the same
  path reads at that moment what a pay-back would do: the Organization's name,
  whether it and its data are deleted, when a launch was first taken, or why the
  order is not paid back. The request carries the name the sovereign-admin typed;
  billing compares it with the name of that moment (400 when it differs).
- **An order that changes a running Organization deletes nothing.** The change is
  withdrawn instead (`POST /tenant/internal/tenants/{id}/orders/{order}/withdraw`)
  and the Organization goes on as it is, so no name is typed; the preview says
  `change` and why the last try failed (`failed_for`). The organizations service
  withdraws only a change that failed and that nothing may still bring into
  force; while it is being tried the answer is 409, and the order stays paid and
  is tried again. A withdrawn order is never applied, however late it is
  offered, and the customer can order the next change. Applications that the
  failed change already installed or removed stay that way.
- **An Organization in use is kept.** A setup is marked failed when it does not
  end in its time, and an Application may come up later. So the organizations
  service asks the cluster, through the provisioning service, before the
  confirmation and again at the closure: one ready Application is enough to
  refuse (409, with its name). A cluster that cannot be read is no answer: 503,
  and nothing begins.
- **The money goes back the way it came.** An order is paid from the credit
  account only, so the whole payment goes back there (`order-paid-back`). The
  credit of a voucher redeemed with the order goes back to the voucher
  (`voucher-returned`), which can be redeemed again. Both amounts are those of
  the ledger entries of the purchase, which the new entries name in their
  metadata (`{"reverses": [ids]}`): a price or a voucher that was changed since
  changes nothing. A voucher that is
  retired or stopped, or whose credit is partly spent on something else,
  stays redeemed, and the customer keeps the credit.
- **The Organization is closed first, then the money moves.** Billing asks the
  organizations service (`POST /tenant/internal/tenants/{id}/close-unlaunched`),
  which decides in one write on its own record. **A launch wins** while the
  Organization is active, being set up or suspended, or has a ready
  Application: it is kept, the request
  is answered 409 and the order stays paid. **After the closure the pay-back
  wins:** the Organization is deleted, what a cut setup installed is
  removed, and nothing launches or restores it. An order is paid back whole
  or not at all.
- **Once per order.** The order is the key. A repeat gets the first record and
  moves no money. 202 = begun; the sweep that offers the launches
  (`SettlementLaunchReconciler`) goes on with it, also after a crash. The order
  is offered to no launch meanwhile, and is marked "Being paid back".
- **One lock order**, the one of the checkout: the customer's row, the
  Organization's id (advisory), the voucher's row. The record is written and
  withdrawn under the customer's row, and a voucher is redeemed under it.
- **The record** is the table `order_pay_backs`, one row per order: who asked
  (the user id, or `billing` for an Organization deleted before any launch), why,
  when, when the money moved, how much, and which voucher got what. A request
  that the organizations service refused leaves no row, only a line in the log.
- **The customer** sees the returned payment in the credit account of the
  Organization console, and the order with the status `refunded`.
- **Not paid back:** an order whose Organization was launched and ran, a change
  that is in force, and an order whose ledger holds no full payment. What was charged for usage stays charged.
- **A change that was in force when its Organization was deleted, and that
  billing had not heard of yet,** is paid back once, and it stays in force if the
  Organization is set back: the Sovereign bears that cost, never the customer.
  Once billing has noted that a change is in force, nothing of it is paid back.

One Go module (`go test ./...` from this directory); `handlers/` is the HTTP
surface, `store/` the PostgreSQL store and migrations, `packages/` the
committed-offer client. Deployed by `products/catalyst/chart/templates/org-services/billing.yaml`
into namespace `org-services`, Service `billing:8085`; the gateway
(`core/services/gateway`) exposes it under `/api/billing/*`.

## Pricing — where the money on an order comes from

Every quote and every order is priced from ONE document: the **committed
commerce offer** (the ConfigMap `catalyst-system/commerce-offer`), read
without a session from catalyst-api:

    GET <COMMERCE_OFFER_URL>     (default …/api/v1/commerce/offer)

There is no other price list and no fallback: no catalog price, no price
billing holds itself. The order row records which offer priced it —
`orders.price_source` is `offer:<version>` and `orders.offer_version` the
version — and the store refuses an order written without a price source.

### The document

`packages/` fetches the offer, checks it against the contract and keeps one
copy for at most 60 s, revalidated with `If-None-Match`. A 304 renews the
copy only when its `X-Offer-Version` names the version held; any other 304 is
read again without `If-None-Match`. Waiting requests share one read, bounded by
the HTTP client's timeout (5 s by default), not by the request that started it:
a request that hangs up leaves alone and the others still get the offer. A
failed read, a timed-out one included, is answered as it is for 2 s
(`FailureHoldOff`) from the moment it returns: no request in between asks again.
Money in the offer is a string at the currency's minor unit (`"4.490"`, OMR,
three decimals); it is parsed with integer arithmetic — no float ever touches
a price. The offer may state 0 to 4 decimals (`currency_decimals`, the
contract's rule); an amount with more decimals than the offer states is
refused. The parser and the contract's own parser read the same fixtures
(`core/controllers/pkg/offer/testdata/verdicts.json`) and give the same
verdict on each.

An order names its package with `package_sku` (`plan.m`); then `package_sku`
decides, whatever `plan_id` says. An order that carries only `plan_id` is the
package `plan.<plan_id>` when the offer has that package; a `plan_id` that is
not a plan of the offer is refused with 409 `offer_package_required` ("this
plan is not in the published offer; choose a package"): nothing is written
and no payment is started.

| Line | Priced from |
|---|---|
| plan | the package's `price_month` |
| `addon.*` SKU, cell `optional` on this package | that cell's price |
| `addon.*` SKU, the `next_level_addon` of an `included` cell | that add-on's price |
| `addon.*` SKU, cell `included` on this package | 0 — the line is kept and marked `redundant` (not an error) |
| `addon.*` SKU, cell `not_offered` / no cell / a cell that states no price / SKU unknown to the offer | **refused, HTTP 422** naming the add-on and the package |
| an add-on id that is not an `addon.*` SKU | no line, no price |
| BCP topology `active-hot-standby` | the package's `dr_topology` cell (below) |

The topology `active-hot-standby` adds, from the package's `dr_topology` cell:
0 when the package's own level is `active-passive`; 0 in grow mode on a
`grow_only` cell; otherwise the price of the cell's `next_level_addon` — or 0
when the order already carries that add-on as a line, so it is never charged
twice. It is refused (422) on a `grow_only` cell in capped mode, where the
cell names no priced add-on, and when the offer says nothing about the
package's topology. The default offer prices it at 5.000 on every package
through `addon.dr-active-passive`.

A card payment sends Stripe the amount priced here (`price_data`, the
offer's currency), never a price id held elsewhere.

### `GET /billing/offer`

The copy billing prices from, byte for byte, with the content hash as `ETag`,
the version in `X-Offer-Version` and `Cache-Control: no-cache`; 304 when
`If-None-Match` names it; 503 `{"error": "offer-unavailable"}` when the offer
cannot be read. Public (no JWT), so the storefront shows the numbers the
order is charged.

### Answers

| Case | Status | Body |
|---|---|---|
| priced | 200 | checkout response + `price_source`, `package_sku`, `plan_amount_baisa`, `lines[{sku,name,amount_baisa,redundant}]`, `topology_amount_baisa`, `amount_baisa`, `amount_omr` |
| add-on not offered on the package / unknown add-on / unknown package / topology not offered | 422 | `{"error": "<sentence naming both>", "addon_sku": "...", "package_sku": "..."}` |
| the offer cannot be read (catalyst-api down, an answer other than 200 or 304, a body that is not the contract) | 503 | `{"error": "offer-unavailable"}` |
| no `package_sku`, and a `plan_id` that is not a plan of the offer | 409 | `{"error": "this plan is not in the published offer; choose a package", "code": "offer_package_required"}` |
| no `plan_id` and no `package_sku` | 400 | `{"error": "plan_id or package_sku is required"}` |
| overage fields break a rule (see "Overage mode" below) | 400 | `{"error": "<sentence>"}` |
| checkout: `expected_total_baisa` in `expected_currency` is not the total billing works out now | 409 | `{"error": "<sentence>", "code": "total-changed", "quote": <the quote of this order now>}` |
| checkout in grow mode: the total is the same, `expected_offer_version` is not the version of the offer now | 409 | the same with the code `offer-changed` |
| checkout: no `expected_total_baisa` or no `expected_currency`; in grow mode also no `expected_offer_version` | 409 | the same with the code `total-required` |
| checkout: the customer's credit, or the voucher of the order, is in another currency than the quote, and the order needs credit | 409 | `{"error": "<sentence>", "code": "credit-currency", "credit_currency": "<the currency of that credit>", "quote": <the quote of this order now>}` |

A copy past its 60 s is never used, so an offer that cannot be read is
visible within a minute. Pricing runs BEFORE the voucher is redeemed and
before any row is written, so a 400, a 422 or a 503 burns no redemption slot
and leaves no order behind.

### `POST /billing/quote`

Prices the same body without creating anything. Public (no JWT; listed in
`main.go` `publicBillingPaths` and the gateway route table) because the
marketplace `/review` page renders its total before the customer signs in.
`/review` and `/checkout` take every figure from this answer
(`core/marketplace/src/lib/quote.ts`) and sum no money themselves — the
table, the review, the checkout and the receipt therefore show one number.

### An order is taken only at the total the customer saw

`POST /billing/checkout` carries three values of the quote the page showed when
the customer pressed: `expected_total_baisa` (its `amount_baisa`),
`expected_currency` (its `currency`) and `expected_offer_version` (its
`offer_version`). Billing works the price out itself and only compares. Amount
and currency are one value: the same number in another currency is another
total. The case of the code does not matter (`omr` is `OMR`). The offer version
counts for an order in grow mode only: its usage is billed later at the rates of
the offer, which are in no total, so another version is asked again also at the
same total. When they differ, because the offer changed
after the quote, the answer is the 409 above and nothing is written: no
customer row, no order, no debit, and the voucher is not redeemed. The page
shows the total of the `quote` in the answer and the customer orders again, or
not (`core/marketplace/src/components/CheckoutStep.svelte`).

A request that names no total or no currency, or in grow mode no version, is
refused as well: what its customer saw is not known. The three fields are not
part of the content an `Idempotency-Key` stands for, and
the key is looked up first, so a repeat of a paid order gets the first answer
also after the price changed.

### Credit pays only an offer in its own currency

Each row of `credit_ledger`, `promo_codes` and `orders` states its currency. A
voucher is issued in one (`currency` of `POST /billing/vouchers/issue`; without
it a new code is in `store.CreditCurrency`, OMR, and an existing one keeps its
own), its credit is in the voucher's, and an entry that gives something back is
in the currency of the entry it reverses: the database sets both
(`store/credit_currency.go`). Rows from before the columns are in OMR.

The platform holds no exchange rate. `CreditOnlyCheckout` reads the balance in
the order's currency and debits that one alone. Billing answers 409
`credit-currency`, and nothing is written, when the voucher of the order is in
another currency, or when the customer holds no credit in the order's currency
but some in another one; every other shortfall is the 402 `insufficient-credit`
with the missing amount and its `currency`. An order with the total 0 takes no
credit and passes. A grow order is taken in OMR only: its usage is invoiced
later and the engine settles invoices from credit in OMR alone.

### Amounts on the row

`orders.amount_baisa` is the exact total. `orders.amount_omr` predates
sub-OMR prices; an offer total can be fractional (plan M 4.490 + backup
1.500 = 5.990), so that whole-OMR view is rounded UP (`pricedOrder.WholeOMR`).
`order.placed` carries both and the order's `currency`. An event without
`currency` is from a billing that took every order in OMR.

The credit ledger is exact. A row's value is `amount_omr × 1000000 +
amount_micro_omr` (millionths of one unit); a customer's balance is the sum
over the customer's rows in one currency (`Store.CreditBalances`). Voucher grants
still write whole units into `amount_omr`. A checkout settled from credit
(`Store.CreditOnlyCheckout`, `Store.SpendCredit`) writes `amount_omr = 0` and
`amount_micro_omr = -(amount_baisa × 1000)`: an order of 10.500 against a
balance of 11 leaves 0.500. The checkout compares the order total with the
exact balance and sends an order the balance does not cover to Stripe, so a
checkout never takes the balance below zero. Rows written before this rule
(whole-unit debits) are not rewritten.

`GET /billing/balance` returns under `credits` what the customer holds in each
currency: `{"currency", "credit_baisa", "credit_micro"}`. The fields beside it
are the ones in OMR alone: `credit_micro` (the exact balance, an
integer), `credit_baisa` (it divided by 1000, rounded down) and `credit_omr`
(it divided by 1000000, rounded down). The `entries` are the latest ones in every
currency; each names its `currency`, and its `amount_baisa` and `amount_omr` are
the row's value in that currency, rounded down the same way. The checkout
response's `credit_balance` is the whole-OMR view of what is left, rounded
down.

`GET /billing/tenants/{id}/paid-order` is billing's word on the order an
Organization has paid: its id and what was bought. It answers the customer who
paid and a superadmin, everybody else and an Organization without a paid order
get 404. Provisioning asks here before it launches an order on a customer's
request, the tenant service before an administrator launches one.

`GET /billing/internal/organizations/{id}/paid` answers the organizations
service alone: 200 `{"organization_id", "paid": true|false}`, and nothing else
about the order. It asks before it gives the name of an order away that waited
too long for its payment; without this answer it keeps the name. An order that is
being paid back is `"paid": true` until the money is back, because its pay-back
closes the record of the Organization first. The caller is
judged as on the debit port below, by a TokenReview, with the audience
`billing-internal` and the one account
`system:serviceaccount:org-services:organizations`; no session token opens the
route, and the gateway serves no path below `/billing/internal/` from outside.

### The debit port — `POST /billing/metering/record` (BSS-124)

The engine (bp-chargeback) settles an invoice by debiting the wallet; this
route is the only way it does so (ADR-0028 B4).

- **Caller.** Only the engine. The bearer is its projected ServiceAccount
  token with audience `billing-wallet`. Billing judges it with one
  `TokenReview` (`core/services/shared/tokenreview`, standard library only; the pod's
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

They are checked against the committed offer:

- a ceiling or a spend limit on a capped order → 400;
- grow on a package whose offer entry has no `grow` block → 400 ("the M
  package does not offer grow mode"); an order given only as `plan_id` is
  checked as its package `plan.<plan_id>`;
- each ceiling value must be at least the package headline (`includes`) and at
  most the package's grow ceiling → 400 naming the dimension, the value and
  the range. A headline the document does not state leaves only the upper
  bound;
- DR `active-hot-standby` on a package whose `dr_topology` cell is
  `grow_only`: allowed in grow mode at 0 upfront (the standby's resources are
  billed as overage); in capped mode it costs the cell's priced
  `next_level_addon`, and is refused with 422 when the cell names none.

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
non-redundant `addon.*` line, never the topology price (it is not an add-on
line), and never more than `amount_baisa`. M 4.490 with backup 1.500 is
5.990. `order.placed` and the settlement launch
body carry it as `prepaid_amount`, a money string at exactly three decimals
(`"5.990"`, omitted when zero); core/services/tenant persists it (the settled
order wins over a create-time value) and emits it on `tenant.created`; the
Organization CR receives it as `spec.commerce.prepaidAmount`. BSS credits it
on the Organization's first statement, so the package the checkout collected
is never charged twice.

### Calls to the organizations service

Billing reads an Organization's subdomain and app values and launches a paid
Organization at `/tenant/internal/...` of `core/services/tenant`. Those routes
admit only billing: each call carries billing's projected ServiceAccount token
with audience `organizations-internal` (volume `organizations-token` in
`billing.yaml`, read at every call because the kubelet renews it), and the
service judges it with a `TokenReview`.

### The erasure of a customer

A sovereign-admin erases a customer with `POST /billing/admin/erasures`
(`handlers/erasure.go`); every service erases its own rows and answers on the
bus, and `GET /billing/admin/erasures/{id}` is the report. Billing's own part
(`store/erasure_own_rows.go`) runs on the same event as the others:

- **More than the address:** the body takes, beside `user_id`, `phones` (E.164)
  and `names`, at most 10 of each. They leave as digests, and the notification
  service then finds what was sent to a number alone and the values of notices
  to others that name the person. A number or a name that becomes known later
  is added by the same call while the erasure is open; that service then owes
  its answer anew. A finished erasure answers 409.
- **Who owes an answer:** `auth`, `billing` and `organization` always;
  `chargeback` and `notification` while their Service exists in the cluster
  (`handlers/erasure_installed.go`). It is read at each request. Where the DNS
  gives no certain answer the service is awaited. An answer of a service that
  is not on the list is recorded all the same.
- **Goes:** the mail address, the stored keys of purchases, the identifiers and
  invoice links at the former card processor. A mention of the address in a
  voucher, the credit ledger, the outbox, the reason of a pay-back or as the one
  who requested an earlier erasure or a pay-back becomes `erased:<erasure id>`.
- **Stays, and the report says so:** orders, paid or not, ledger entries,
  redeemed vouchers and the invoices of the former card checkout (amount,
  period, date), each kind with the day on which the keeping time of this
  Sovereign ends for its last record; the user id, also where it is itself a mail address; the address of
  another account that has the same one. An order keeps what billing knows of its
  launch (`launch_state`, `launch_tried_at`, `launch_started_at`: a word and two
  times, nothing of a person), because it decides whether a payment goes back. An
  order that was paid back counts as a paid one.
- **Goes on its end day:** `store/erasure_ended.go` deletes the records whose
  keeping time is over. The platform chart's CronJob `billing-erase-ended` runs
  it once a day for the whole installation, as `billing erase-ended`
  (`erase_ended.go`): the same image and database login, no server. An order counts from the last ledger entry that names it,
  and the ledger goes as a whole with its newest entry, so a later debit moves
  the day. "Today" is the UTC date of the database's clock, read in the
  transaction that deletes, and a record goes at the start of its day. Each
  customer is one transaction under the lock of its row: a second
  run changes nothing. The report counts what went under `ended`, and the log
  names the erasure, the kind and the count, never the person. A
  failed run is a failed Job. The next run takes everything that ended before
  it, so a missed or failed day is made up.
- **Has no end day while the Organization runs:** a paid order, and an unpaid one
  that a ledger entry names, until billing has the event that its Organization was
  deleted (`deleted_organizations`). While such an order stands, the credit
  account and the redeemed vouchers of its customer stay too, because the next
  debit needs them. The report names these records in lines of their own. An
  order whose payment is on its way back (`order_pay_backs` without `paid_at`)
  holds the same records, also after that event; the finished record of a
  pay-back goes with its order. An
  unpaid order whose report was given without an end day keeps that promise.
- **The sign-in account:** the `auth` service (`core/services/auth/store/erasure.go`)
  deletes its row of the person, the links to an identity provider and the open
  sign-ins, ends the sessions that are still valid, and answers with the counts.
  A later sign-in with the same address makes a new account with a new id, and
  billing gives it a customer row of its own: the person buys again and sees
  nothing of the earlier customer. Writes under the former id stay refused.
  `tests/erasure-overlap` proves it over both services.
- **Accounts:** the report lists under `accounts` every account that held the
  person's address, and says for each whether it is erased. A request erases the
  one account it names.
- **Repeated or cut:** the rows, the answer and its event are one transaction. A
  repeated request sends the first answer again and changes nothing.
- **How the address is found:** in upper and lower case, with a plus part of its
  own, percent-encoded, inside JSON, and beside an apostrophe, a full stop or a
  dash. A longer address that only contains it stays. Two texts cannot be told
  from a longer address and stay as they are: a word in lower case right after
  the full stop (`p1@example.com.thanks`), and a word joined by a full stop in
  front (`Thanks.p1@example.com`).
- **Afterwards:** triggers in the database (`store/erasure_after.go`) judge each
  text that is written to those columns, whichever replica or release writes
  it, and put the same pseudonym there. They compare with `erased_addresses`,
  billing's own table: the erasure id and the digest of the address with that id
  as salt. It holds no address and no secret key, so who can read it can test an
  address he already knows; nothing deletes its rows.
- **Another account is never rewritten:** an address that a customer row holds
  now stays, also where it contains the erased one. `ann+shop@example.com` is
  read as the mailbox of the erased `ann@example.com` unless an account has it;
  the erased `ann+shop@` never touches `ann@`.
- **A late checkout:** a checkout of an erased customer is refused
  with 409 and writes nothing; a debit for an order paid before still counts.

A new table or column is judged in `erasureColumns`
(`store/erasure_own_rows_integration_test.go`); without it the test is red.

### Configuration

| Env | Default | Source |
|---|---|---|
| `COMMERCE_OFFER_URL` | `http://catalyst-api.catalyst-system.svc.cluster.local:8080/api/v1/commerce/offer` — catalyst-api's public offer route | set in `billing.yaml`; empty means the default |
| `ERASURE_OPTIONAL_SERVICES` | empty: every service is awaited | set in `billing.yaml`: `<service>=<host of its Service>,...` |
| `WALLET_CALLER` | `system:serviceaccount:chargeback:chargeback` — the engine, bootstrap-kit slot 13f | unset in the chart: the default is the engine |
| `TENANT_TOKEN_FILE` | `/var/run/secrets/openova.io/organizations/token` | unset in the chart: it mounts the token at the default |

The offer client reads with a 5 s timeout and keeps one copy for at most
60 s per pod.
