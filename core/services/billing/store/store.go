package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	_ "github.com/lib/pq"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/outbox"
)

// ---------------------------------------------------------------------------
// Types
// ---------------------------------------------------------------------------

// Customer represents a billing customer: the wallet owner the credit ledger
// is keyed on. StripeCustomerID is read from an older database's column and
// is never written any more; it stays empty for every new customer.
type Customer struct {
	ID               string    `json:"id"`
	UserID           string    `json:"user_id"`
	TenantID         string    `json:"tenant_id"`
	StripeCustomerID string    `json:"stripe_customer_id,omitempty"`
	Email            string    `json:"email"`
	CreatedAt        time.Time `json:"created_at"`
}

// Order represents a checkout order.
//
// Amounts: AmountBaisa is the canonical money value in the smallest currency
// unit (baisa, 1/1000 OMR). AmountOMR is the whole-OMR view kept for legacy
// API consumers (Console/Admin/Marketplace clients) that still expect OMR
// integers. Do NOT use AmountOMR for money math — it is rounded; the exact
// value is AmountBaisa. See store.BaisaToOMR / store.OMRToBaisa for safe
// conversion. StripeSessionID is only read from orders an older card path
// left behind; nothing writes it any more.
type Order struct {
	ID         string          `json:"id"`
	CustomerID string          `json:"customer_id"`
	TenantID   string          `json:"tenant_id"`
	PlanID     string          `json:"plan_id"`
	Apps       json.RawMessage `json:"apps"`
	Addons     json.RawMessage `json:"addons"`
	// Topology is the billed BCP topology ("single-region" |
	// "active-hot-standby") — a priced order dimension, persisted so
	// the order and BSS views show what the surcharge bought (#5104 facet B).
	Topology        string    `json:"topology"`
	AmountOMR       int       `json:"amount_omr"`
	AmountBaisa     int64     `json:"amount_baisa"`
	Status          string    `json:"status"`
	StripeSessionID string    `json:"stripe_session_id,omitempty"`
	CreatedAt       time.Time `json:"created_at"`

	// PromoCode is the voucher applied at checkout, if any. Stored in the
	// orders row (not the promo_redemptions table) so the value survives
	// soft-deletion of the promo — admin views need to show which code was
	// used even after the admin retired the promo. See #91.
	PromoCode string `json:"promo_code,omitempty"`
	// PromoDeleted is populated on read by joining promo_codes.deleted_at;
	// the admin UI shows a "deleted" badge next to the code so historical
	// redemptions remain auditable without any stale reference appearing
	// "active". See #91.
	PromoDeleted bool `json:"promo_deleted,omitempty"`

	// AppliedOrder is, for an order that comes after a first one, the order the
	// Organization's record held at the check ("" when it names none). Not a
	// column: CreditOnlyCheckout compares it with the newest paid order.
	AppliedOrder *string `json:"-"`

	// #6971 — where the money on this order came from, so the receipt and
	// the later reconciliation with BSS match line by line.
	//
	// PriceSource is "offer:<version>" of the committed offer priced from
	// (older rows: the column's backfill); OfferVersion is that number (0 on
	// older rows), PackageSKU the chosen package, AddonLines the JSON array
	// of priced OrderLine.
	PriceSource  string          `json:"price_source,omitempty"`
	OfferVersion int64           `json:"offer_version,omitempty"`
	PackageSKU   string          `json:"package_sku,omitempty"`
	AddonLines   json.RawMessage `json:"addon_lines,omitempty"`

	// Overage (founder model 2026-10-10). A package is a prepaid minimum
	// commitment; OverageMode is "capped" (nothing billed beyond the package —
	// the default, and every row that predates the column) or "grow" (the
	// Organization's quota is raised to GrowCeiling and usage above the
	// package allowance is billed in arrears). GrowCeiling is the RESOLVED
	// ceiling as a JSON object {vcpu, memory_gb, disk_gb, bandwidth_mbps},
	// NULL when capped. SpendLimitMonth is the optional monthly overage spend
	// limit as a money string ("25.000"), NULL when unset.
	OverageMode     string          `json:"overage_mode,omitempty"`
	GrowCeiling     json.RawMessage `json:"grow_ceiling,omitempty"`
	SpendLimitMonth string          `json:"spend_limit_month,omitempty"`

	// PrepaidBaisa is what the checkout collected for the PACKAGE and its
	// add-on lines (#6971): the package's price plus the non-redundant
	// addon.* lines, never the topology price, and never more than
	// AmountBaisa. 0 on every row that predates the column. Handed to the
	// Organization as
	// spec.commerce.prepaidAmount; BSS credits it on the first statement.
	PrepaidBaisa int64 `json:"prepaid_baisa,omitempty"`

	// LaunchWaits: the order is paid, its launch was offered, and its
	// Organization is not launched. Set by ListRecentOrders only.
	LaunchWaits bool `json:"launch_waits,omitempty"`
	// ChangeFailure is why an order that waits and changes a running
	// Organization is not in force. Set by ListRecentOrders only.
	ChangeFailure string `json:"change_failure,omitempty"`
	// Currency is the one of the order's amounts. Set by ListRecentOrders only.
	Currency string `json:"currency,omitempty"`
	// DeletedAfterLaunch: the order is paid and its Organization was deleted
	// after its launch. No money moves by itself; a person decides.
	DeletedAfterLaunch bool `json:"deleted_after_launch,omitempty"`
	// PayingBack: its pay-back began and the money has not moved yet.
	PayingBack bool `json:"paying_back,omitempty"`

	// Setup is what the order.placed event carries beside the order. It is no
	// column and no answer: only CreditOnlyCheckout reads it.
	Setup OrderSetup `json:"-"`
	// Change is set on an order that changes an Organization that runs: a JSON
	// object {"remove_apps": [slug, ...]} naming the applications the customer
	// gave up. NULL on every other order, and on every row that predates it.
	Change json.RawMessage `json:"change,omitempty"`
}

// Overage modes an order carries.
const (
	OverageModeCapped = "capped"
	OverageModeGrow   = "grow"
)

// orderOverageMode defaults an empty OverageMode to capped.
func orderOverageMode(s string) string {
	if s == "" {
		return OverageModeCapped
	}
	return s
}

// nullableJSON turns a scanned nullable JSONB column into its Order field:
// NULL (or JSON null) is no ceiling.
func nullableJSON(b []byte) json.RawMessage {
	if len(b) == 0 || string(b) == "null" {
		return nil
	}
	return json.RawMessage(append([]byte(nil), b...))
}

// nilIfEmptyJSON maps an empty JSON column value to SQL NULL.
func nilIfEmptyJSON(b json.RawMessage) any {
	if len(b) == 0 || string(b) == "null" {
		return nil
	}
	return []byte(b)
}

// errNoPriceSource refuses an order row with no price source: every order
// is priced from the committed offer.
var errNoPriceSource = errors.New("price_source is required: every order is priced from the committed offer")

// OrderLine is one priced add-on on an order, persisted as JSONB in
// orders.addon_lines and returned on the checkout / quote responses.
type OrderLine struct {
	// SKU is the offer's add-on SKU ("addon.backup").
	SKU  string `json:"sku"`
	Name string `json:"name"`
	// AmountBaisa is the monthly price in baisa (1/1000 OMR).
	AmountBaisa int64 `json:"amount_baisa"`
	// Redundant marks an add-on the chosen package already includes: kept at
	// 0 so the receipt shows what was ticked; never an error.
	Redundant bool `json:"redundant,omitempty"`
}

// orderPriceSource refuses an empty PriceSource.
func orderPriceSource(s string) error {
	if strings.TrimSpace(s) == "" {
		return errNoPriceSource
	}
	return nil
}

// orderAddonLines defaults nil AddonLines to an empty JSON array.
func orderAddonLines(b json.RawMessage) json.RawMessage {
	if len(b) == 0 {
		return json.RawMessage(`[]`)
	}
	return b
}

// BaisaToOMR converts an integer baisa amount (1/1000 OMR) into a float OMR
// value suitable for UI rendering at the API boundary. The returned value has
// millibaisa precision (3 decimals) which matches the smallest unit of OMR.
func BaisaToOMR(baisa int64) float64 {
	return float64(baisa) / 1000.0
}

// OMRToBaisa converts a whole-OMR integer into baisa. Intended for migrating
// legacy integer-OMR order totals into the baisa column.
func OMRToBaisa(omr int) int64 {
	return int64(omr) * 1000
}

// RevenueSummary holds aggregate billing metrics.
type RevenueSummary struct {
	TotalMRR            int `json:"total_mrr"`
	TotalCustomers      int `json:"total_customers"`
	NewThisMonth        int `json:"new_this_month"`
	ActiveSubscriptions int `json:"active_subscriptions"`
}

// Settings stores admin-configured billing configuration: the publishable
// Stripe key and the time of the last change. No payment-provider credential
// is kept in the database. There is a single row with id = 1.
type Settings struct {
	StripePublicKey string    `json:"stripe_public_key,omitempty"`
	UpdatedAt       time.Time `json:"updated_at"`
}

// PromoCode grants a credit amount to the customer when redeemed.
//
// Soft-delete semantics (#91): DeletedAt is non-null when an admin retired the
// code; RevokedBy names the admin who did. Retired codes:
//   - Are excluded from ListPromoCodes output, and stay in the operator's
//     voucher list (ListPromoCodesWithRevoked)
//   - Cannot be redeemed (RedeemPromoCode returns "promo code not found")
//   - Still resolve by GetPromoCode only if the caller explicitly asks — the
//     public surface treats them as absent
//   - Remain the foreign-key target for past promo_redemptions + orders so
//     historical analytics and admin order views stay intact
type PromoCode struct {
	Code string `json:"code"`
	// CreditOMR is the credit in whole units of Currency, whichever that is.
	CreditOMR   int    `json:"credit_omr"`
	Description string `json:"description"`
	// Currency is the one of the credit. Empty on a write: the one the code
	// has, CreditCurrency for a new code.
	Currency string `json:"currency"`
	// PlanTier is the catalog plan slug (e.g. "s"/"m"/"l"/"xl" — see
	// core/services/catalog store.Plan.Slug) this voucher targets.
	// #5223 (UAT row 72): surfaced on the BSS Vouchers issuance form +
	// list. Empty string = credit-only voucher, usable with any plan.
	// Informational for the operator today — checkout does NOT enforce
	// plan matching (the granted credit is fungible at checkout).
	PlanTier       string     `json:"plan_tier,omitempty"`
	Active         bool       `json:"active"`
	MaxRedemptions int        `json:"max_redemptions"`
	TimesRedeemed  int        `json:"times_redeemed"`
	CreatedAt      time.Time  `json:"created_at"`
	DeletedAt      *time.Time `json:"deleted_at,omitempty"`
	// RevokedBy is the person who retired the code: the email of their
	// verified token, or its subject where the token carries no email.
	// Empty while the code is live, and on a code retired before the
	// person was recorded.
	RevokedBy string `json:"revoked_by,omitempty"`
}

// CreditLedger tracks credit transactions per customer.
// Positive amount = grant, negative = spend.
type CreditLedger struct {
	ID         string    `json:"id"`
	CustomerID string    `json:"customer_id"`
	AmountOMR  int       `json:"amount_omr"`
	Reason     string    `json:"reason"`
	OrderID    string    `json:"order_id,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

// ---------------------------------------------------------------------------
// Store
// ---------------------------------------------------------------------------

// Store provides CRUD operations against a PostgreSQL database.
type Store struct {
	db *sql.DB
}

// New creates a Store backed by the given database connection.
func New(db *sql.DB) *Store {
	return &Store{db: db}
}

// Migrate creates tables if they do not exist.
func (s *Store) Migrate(ctx context.Context) error {
	queries := []string{
		`CREATE TABLE IF NOT EXISTS customers (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			user_id TEXT UNIQUE NOT NULL,
			tenant_id TEXT NOT NULL,
			stripe_customer_id TEXT UNIQUE,
			email TEXT NOT NULL,
			created_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`,
		// The card subscription and the second invoice system are gone: the
		// subscriptions, invoices and stripe_webhook_events tables of an older
		// database stay where they are, but nothing creates, reads or writes
		// them any more. The order is the record of what was bought.
		`CREATE TABLE IF NOT EXISTS orders (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			customer_id UUID NOT NULL REFERENCES customers(id),
			tenant_id TEXT NOT NULL,
			plan_id TEXT NOT NULL,
			apps JSONB NOT NULL DEFAULT '[]',
			addons JSONB NOT NULL DEFAULT '[]',
			amount_omr INT NOT NULL,
			amount_baisa BIGINT NOT NULL DEFAULT 0,
			status TEXT NOT NULL DEFAULT 'pending',
			stripe_session_id TEXT,
			created_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`,
		// Backfill for databases that predate the amount_baisa column.
		`ALTER TABLE orders ADD COLUMN IF NOT EXISTS amount_baisa BIGINT NOT NULL DEFAULT 0`,
		`UPDATE orders SET amount_baisa = amount_omr * 1000 WHERE amount_baisa = 0 AND amount_omr > 0`,
		// #91 — record which promo code (if any) was applied to this order so
		// the admin order list can show it even after the promo is retired.
		// The column is nullable because most orders have no promo.
		`ALTER TABLE orders ADD COLUMN IF NOT EXISTS promo_code TEXT`,
		`ALTER TABLE orders ADD COLUMN IF NOT EXISTS topology TEXT NOT NULL DEFAULT 'single-region'`,
		// #6971 — price provenance. Every row that predates these columns was
		// priced from the catalog, so the default is the truthful backfill.
		`ALTER TABLE orders ADD COLUMN IF NOT EXISTS price_source TEXT NOT NULL DEFAULT 'catalog'`,
		`ALTER TABLE orders ADD COLUMN IF NOT EXISTS package_sku TEXT`,
		`ALTER TABLE orders ADD COLUMN IF NOT EXISTS addon_lines JSONB NOT NULL DEFAULT '[]'`,
		// The committed offer's version the order was priced at; 0 on every
		// row written before orders were priced from the offer.
		`ALTER TABLE orders ADD COLUMN IF NOT EXISTS offer_version BIGINT NOT NULL DEFAULT 0`,
		// Overage mode (founder model 2026-10-10). Every row that predates the
		// column was sold capped, so the default is the truthful backfill; the
		// grow ceiling and the spend limit are NULL unless the order set them.
		`ALTER TABLE orders ADD COLUMN IF NOT EXISTS overage_mode TEXT NOT NULL DEFAULT 'capped'`,
		`ALTER TABLE orders ADD COLUMN IF NOT EXISTS grow_ceiling JSONB`,
		`ALTER TABLE orders ADD COLUMN IF NOT EXISTS spend_limit_month TEXT`,
		// #6971 — what the checkout collected for the package and its BSS
		// add-ons, handed over so BSS credits it on the first statement.
		// Every older row collected nothing BSS can credit: 0 is truthful.
		`ALTER TABLE orders ADD COLUMN IF NOT EXISTS prepaid_baisa BIGINT NOT NULL DEFAULT 0`,
		// The change an order makes to an Organization that runs. Every older
		// row was placed for a new one: NULL is truthful.
		`ALTER TABLE orders ADD COLUMN IF NOT EXISTS org_change JSONB`,
		`CREATE TABLE IF NOT EXISTS settings (
			id INT PRIMARY KEY DEFAULT 1,
			stripe_public_key TEXT NOT NULL DEFAULT '',
			updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			CONSTRAINT settings_single_row CHECK (id = 1)
		)`,
		// The payment-provider credentials leave the database: a row
		// written before held them in two plain columns. Their values are
		// not moved anywhere; nothing in the service reads them since the
		// card checkout was removed.
		`ALTER TABLE settings DROP COLUMN IF EXISTS stripe_secret_key, DROP COLUMN IF EXISTS stripe_webhook_secret`,
		`INSERT INTO settings (id) VALUES (1) ON CONFLICT (id) DO NOTHING`,
		`CREATE TABLE IF NOT EXISTS promo_codes (
			code TEXT PRIMARY KEY,
			credit_omr INT NOT NULL,
			description TEXT NOT NULL DEFAULT '',
			active BOOLEAN NOT NULL DEFAULT true,
			max_redemptions INT NOT NULL DEFAULT 0,
			times_redeemed INT NOT NULL DEFAULT 0,
			created_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`,
		// #91 — soft-delete column. A non-null deleted_at means the admin
		// retired the code; the row stays for FK integrity (promo_redemptions
		// + orders.promo_code both reference it) but the code is rejected by
		// RedeemPromoCode.
		`ALTER TABLE promo_codes ADD COLUMN IF NOT EXISTS deleted_at TIMESTAMPTZ`,
		// BSS-608 — the person who retired the code, beside the time. Empty
		// = live, or retired before this column existed.
		`ALTER TABLE promo_codes ADD COLUMN IF NOT EXISTS revoked_by TEXT NOT NULL DEFAULT ''`,
		// #5223 (UAT row 72) — plan-tier targeting. The BSS Vouchers
		// issuance form carries a plan tier (catalog plan slug); persisted
		// here so the voucher list can render it. Empty = credit-only.
		`ALTER TABLE promo_codes ADD COLUMN IF NOT EXISTS plan_tier TEXT NOT NULL DEFAULT ''`,
		`CREATE TABLE IF NOT EXISTS credit_ledger (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			customer_id UUID NOT NULL REFERENCES customers(id),
			amount_omr INT NOT NULL,
			reason TEXT NOT NULL,
			order_id TEXT,
			created_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`,
		// Status column for the credit ledger — when a tenant is deleted we
		// flip its entries to 'tenant_deleted' rather than purging them,
		// preserving the audit trail for financial reporting. New entries
		// default to 'active'. See issue #94.
		`ALTER TABLE credit_ledger ADD COLUMN IF NOT EXISTS status TEXT NOT NULL DEFAULT 'active'`,
		// #798 — NewAPI metering integration. Per-LLM-request charges land
		// here at sub-baisa precision. amount_micro_omr is the canonical
		// signed amount in micro-OMR (1 OMR = 1,000,000 micro-OMR; 1 baisa
		// = 1,000 micro-OMR). Existing whole-OMR rows continue to carry 0
		// in this column and are summed via amount_omr * 1,000,000 in
		// GetCreditBalanceMicroOMR. external_ref is the deduplication key
		// (NewAPI request_id) — UNIQUE so at-least-once redelivery from
		// the NATS metering subscriber AND a retry of the synchronous
		// HTTP handler both converge to a single ledger row. metadata
		// JSONB carries the full envelope (model, tokens_used, latency_ms,
		// tenant_id, completed_at) for downstream analytics without
		// requiring a separate audit table. Per ADR-0001 §6 + #795
		// [Q-mine-4], this ledger is authoritative; NewAPI's own ledger is
		// an in-flight cache only.
		`ALTER TABLE credit_ledger ADD COLUMN IF NOT EXISTS amount_micro_omr BIGINT NOT NULL DEFAULT 0`,
		`ALTER TABLE credit_ledger ADD COLUMN IF NOT EXISTS external_ref TEXT`,
		`ALTER TABLE credit_ledger ADD COLUMN IF NOT EXISTS metadata JSONB`,
		`CREATE UNIQUE INDEX IF NOT EXISTS credit_ledger_external_ref_uniq
		   ON credit_ledger (external_ref)
		   WHERE external_ref IS NOT NULL`,
		`CREATE TABLE IF NOT EXISTS promo_redemptions (
			customer_id UUID NOT NULL REFERENCES customers(id),
			code TEXT NOT NULL REFERENCES promo_codes(code),
			created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			PRIMARY KEY (customer_id, code)
		)`,
		checkoutKeysTable,
		deletedOrganizationsTable,
		samePurchaseJudgedColumn,
		refuseUnjudgedRepeat,
	}
	// The event outbox: an event is written in the transaction of the change it
	// reports and published by the relay after the commit.
	queries = append(queries, outbox.Statements()...)
	queries = append(queries, payBackMigrations...) // the triggers of the erasure stand on its table
	queries = append(queries, erasureMigrations...)
	queries = append(queries, erasureEndedMigrations...)
	queries = append(queries, awaitingLaunchMigrations...)
	queries = append(queries, creditCurrencyMigrations...)

	return runMigrations(ctx, s.db, queries)
}

// ---------------------------------------------------------------------------
// Customers
// ---------------------------------------------------------------------------

// CreateCustomer inserts a new customer record, or gives back the one that a
// request arriving at the same moment has just inserted for this user. A record
// that names no Organization yet takes the one of c; one that does keeps it. The
// card-processor customer id column is not written: there is no card payment.
func (s *Store) CreateCustomer(ctx context.Context, c *Customer) error {
	err := s.db.QueryRowContext(ctx,
		`INSERT INTO customers (user_id, tenant_id, email)
		 VALUES ($1, $2, $3)
		 ON CONFLICT (user_id) DO UPDATE SET tenant_id = COALESCE(NULLIF(customers.tenant_id, ''), EXCLUDED.tenant_id)
		 RETURNING id, created_at`,
		c.UserID, c.TenantID, c.Email,
	).Scan(&c.ID, &c.CreatedAt)
	if err != nil {
		return fmt.Errorf("store: create customer: %w", err)
	}
	return nil
}

// GetCustomerByUserID returns a customer by their user ID.
func (s *Store) GetCustomerByUserID(ctx context.Context, userID string) (*Customer, error) {
	var c Customer
	var stripeID sql.NullString
	err := s.db.QueryRowContext(ctx,
		`SELECT id, user_id, tenant_id, stripe_customer_id, email, created_at
		 FROM customers WHERE user_id = $1`, userID,
	).Scan(&c.ID, &c.UserID, &c.TenantID, &stripeID, &c.Email, &c.CreatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: get customer by user_id %s: %w", userID, err)
	}
	c.StripeCustomerID = stripeID.String
	return &c, nil
}

// ---------------------------------------------------------------------------
// Orders
// ---------------------------------------------------------------------------

// CreateOrder inserts a new order record.
//
// Callers should set both AmountOMR (legacy int OMR) and AmountBaisa (the
// canonical value). If only AmountOMR is set, AmountBaisa is auto-derived as
// AmountOMR * 1000. PriceSource is required (errNoPriceSource).
func (s *Store) CreateOrder(ctx context.Context, o *Order) error {
	if err := orderPriceSource(o.PriceSource); err != nil {
		return fmt.Errorf("store: create order: %w", err)
	}
	if o.Apps == nil {
		o.Apps = json.RawMessage(`[]`)
	}
	if o.Addons == nil {
		o.Addons = json.RawMessage(`[]`)
	}
	if o.AmountBaisa == 0 && o.AmountOMR > 0 {
		o.AmountBaisa = OMRToBaisa(o.AmountOMR)
	}
	o.AddonLines = orderAddonLines(o.AddonLines)
	o.OverageMode = orderOverageMode(o.OverageMode)
	err := s.db.QueryRowContext(ctx,
		`INSERT INTO orders (customer_id, tenant_id, plan_id, apps, addons, topology, amount_omr, amount_baisa, status, stripe_session_id, promo_code, package_sku, price_source, addon_lines, overage_mode, grow_ceiling, spend_limit_month, prepaid_baisa, offer_version, org_change)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20)
		 RETURNING id, created_at`,
		o.CustomerID, o.TenantID, o.PlanID, o.Apps, o.Addons, orderTopology(o.Topology), o.AmountOMR, o.AmountBaisa, o.Status, nilIfEmpty(o.StripeSessionID), nilIfEmpty(o.PromoCode),
		nilIfEmpty(o.PackageSKU), o.PriceSource, o.AddonLines,
		o.OverageMode, nilIfEmptyJSON(o.GrowCeiling), nilIfEmpty(o.SpendLimitMonth), o.PrepaidBaisa, o.OfferVersion, nilIfEmptyJSON(o.Change),
	).Scan(&o.ID, &o.CreatedAt)
	if err != nil {
		return fmt.Errorf("store: create order: %w", err)
	}
	return nil
}

// GetOrder returns an order by ID.
//
// #91 — joins promo_codes to surface the code used plus whether it has since
// been soft-deleted, so the admin order detail view can render a "deleted"
// badge without needing a second round-trip.
func (s *Store) GetOrder(ctx context.Context, id string) (*Order, error) {
	var o Order
	var sessionID sql.NullString
	var promoCode sql.NullString
	var promoDeletedAt sql.NullTime
	var packageSKU, spendLimit sql.NullString
	var growCeiling, change []byte
	err := s.db.QueryRowContext(ctx,
		`SELECT o.id, o.customer_id, o.tenant_id, o.plan_id, o.apps, o.addons, o.topology,
		        o.amount_omr, o.amount_baisa, o.status, o.stripe_session_id, o.created_at,
		        o.promo_code, pc.deleted_at, o.package_sku, o.price_source, o.addon_lines,
		        o.overage_mode, o.grow_ceiling, o.spend_limit_month, o.prepaid_baisa, o.offer_version, o.org_change
		   FROM orders o
		   LEFT JOIN promo_codes pc ON pc.code = o.promo_code
		  WHERE o.id = $1`, id,
	).Scan(&o.ID, &o.CustomerID, &o.TenantID, &o.PlanID, &o.Apps, &o.Addons, &o.Topology,
		&o.AmountOMR, &o.AmountBaisa, &o.Status, &sessionID, &o.CreatedAt,
		&promoCode, &promoDeletedAt, &packageSKU, &o.PriceSource, &o.AddonLines,
		&o.OverageMode, &growCeiling, &spendLimit, &o.PrepaidBaisa, &o.OfferVersion, &change)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: get order %s: %w", id, err)
	}
	o.StripeSessionID = sessionID.String
	o.PromoCode = promoCode.String
	o.PromoDeleted = promoDeletedAt.Valid
	o.PackageSKU = packageSKU.String
	o.SpendLimitMonth = spendLimit.String
	o.GrowCeiling, o.Change = nullableJSON(growCeiling), nullableJSON(change)
	return &o, nil
}

// ListRecentOrders returns the 50 most recent orders and, however old, every
// paid one whose Organization still waits for its launch or was deleted after it,
// or that is being paid back.
//
// #91 — LEFT JOINs promo_codes so callers see both the promo code used and
// whether it has been soft-deleted, without a per-row extra query.
func (s *Store) ListRecentOrders(ctx context.Context) ([]Order, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT o.id, o.customer_id, o.tenant_id, o.plan_id, o.apps, o.addons, o.topology,
		        o.amount_omr, o.amount_baisa, o.status, o.stripe_session_id, o.created_at,
		        o.promo_code, pc.deleted_at, o.package_sku, o.price_source, o.addon_lines,
		        o.overage_mode, o.grow_ceiling, o.spend_limit_month, o.prepaid_baisa, o.offer_version, o.org_change,
		        `+seenWaiting+`, `+seenEnded+`, `+payingBack+`, `+changeFailure+`, o.currency
		   FROM orders o
		   LEFT JOIN promo_codes pc ON pc.code = o.promo_code
		  WHERE o.id IN (SELECT id FROM orders ORDER BY created_at DESC LIMIT 50)
		     OR `+seenWaiting+` OR `+seenEnded+` OR `+payingBack+`
		  ORDER BY o.created_at DESC`,
	)
	if err != nil {
		return nil, fmt.Errorf("store: list recent orders: %w", err)
	}
	defer rows.Close()

	var orders []Order
	for rows.Next() {
		var o Order
		var sessionID sql.NullString
		var promoCode sql.NullString
		var promoDeletedAt sql.NullTime
		var packageSKU, spendLimit sql.NullString
		var growCeiling, change []byte
		if err := rows.Scan(&o.ID, &o.CustomerID, &o.TenantID, &o.PlanID, &o.Apps, &o.Addons, &o.Topology,
			&o.AmountOMR, &o.AmountBaisa, &o.Status, &sessionID, &o.CreatedAt,
			&promoCode, &promoDeletedAt, &packageSKU, &o.PriceSource, &o.AddonLines,
			&o.OverageMode, &growCeiling, &spendLimit, &o.PrepaidBaisa, &o.OfferVersion, &change, &o.LaunchWaits, &o.DeletedAfterLaunch, &o.PayingBack, &o.ChangeFailure, &o.Currency); err != nil {
			return nil, fmt.Errorf("store: scan order: %w", err)
		}
		o.StripeSessionID = sessionID.String
		o.PromoCode = promoCode.String
		o.PromoDeleted = promoDeletedAt.Valid
		o.PackageSKU = packageSKU.String
		o.SpendLimitMonth = spendLimit.String
		o.GrowCeiling, o.Change = nullableJSON(growCeiling), nullableJSON(change)
		orders = append(orders, o)
	}
	if orders == nil {
		orders = []Order{}
	}
	return orders, rows.Err()
}

// ListOrdersAwaitingLaunch returns the open orders (awaiting_launch.go): paid,
// with an Organization, and neither running nor (being) paid back. No age closes one.
//
// #6242. This is the durable record the settlement-launch reconciler sweeps.
// The `orders` row is written inside the same transaction that spends the
// customer's credit (CreditOnlyCheckout), so a row in `completed` is proof
// the customer PAID.
//
// Deliberately NOT joined against tenant status: billing owns no tenant table.
// The launch endpoint is itself the authority: it launches only from
// `pending_payment` and says for everything else what the Organization is.
//
// The orders not offered for the longest time come first, so that ones that
// cannot be launched never keep the others out of a full batch.
func (s *Store) ListOrdersAwaitingLaunch(ctx context.Context, limit int) ([]Order, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT o.id, o.customer_id, o.tenant_id, o.plan_id, o.apps, o.addons, o.topology,
		        o.amount_omr, o.amount_baisa, o.status, o.stripe_session_id, o.created_at,
		        o.promo_code, pc.deleted_at, o.package_sku, o.price_source, o.addon_lines,
		        o.overage_mode, o.grow_ceiling, o.spend_limit_month, o.prepaid_baisa, o.offer_version, o.org_change
		   FROM orders o
		   LEFT JOIN promo_codes pc ON pc.code = o.promo_code
		  WHERE `+offered+`
		  ORDER BY o.launch_tried_at ASC NULLS FIRST, o.created_at DESC LIMIT $1`, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("store: list orders awaiting launch: %w", err)
	}
	defer rows.Close()

	var orders []Order
	for rows.Next() {
		var o Order
		var sessionID sql.NullString
		var promoCode sql.NullString
		var promoDeletedAt sql.NullTime
		var packageSKU, spendLimit sql.NullString
		var growCeiling, change []byte
		if err := rows.Scan(&o.ID, &o.CustomerID, &o.TenantID, &o.PlanID, &o.Apps, &o.Addons, &o.Topology,
			&o.AmountOMR, &o.AmountBaisa, &o.Status, &sessionID, &o.CreatedAt,
			&promoCode, &promoDeletedAt, &packageSKU, &o.PriceSource, &o.AddonLines,
			&o.OverageMode, &growCeiling, &spendLimit, &o.PrepaidBaisa, &o.OfferVersion, &change); err != nil {
			return nil, fmt.Errorf("store: scan order awaiting launch: %w", err)
		}
		o.StripeSessionID = sessionID.String
		o.PromoCode = promoCode.String
		o.PromoDeleted = promoDeletedAt.Valid
		o.PackageSKU = packageSKU.String
		o.SpendLimitMonth = spendLimit.String
		o.GrowCeiling, o.Change = nullableJSON(growCeiling), nullableJSON(change)
		orders = append(orders, o)
	}
	if orders == nil {
		orders = []Order{}
	}
	return orders, rows.Err()
}

// ---------------------------------------------------------------------------
// Organization deletion
// ---------------------------------------------------------------------------

// MarkCreditLedgerTenantDeleted flips every credit-ledger entry belonging to
// the tenant's customers to status='tenant_deleted'. Entries stay in the
// table so financial reporting can still trace historical grants/spends; the
// balance query (GetCreditBalanceMicroOMR) continues to sum the rows
// irrespective of status, matching the audit-preserve intent of issue #94.
//
// Returns the number of rows updated.
func (s *Store) MarkCreditLedgerTenantDeleted(ctx context.Context, tenantID string) (int64, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE credit_ledger
		 SET status = 'tenant_deleted'
		 WHERE customer_id IN (SELECT id FROM customers WHERE tenant_id = $1)
		   AND status <> 'tenant_deleted'`, tenantID,
	)
	if err != nil {
		return 0, fmt.Errorf("store: mark credit ledger tenant_deleted for %s: %w", tenantID, err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// ---------------------------------------------------------------------------
// Revenue Summary
// ---------------------------------------------------------------------------

// GetRevenueSummary returns aggregate billing metrics, read from the orders:
// the order is the record of what was bought, there is no subscription row.
// A failed read is an error, never a zero.
func (s *Store) GetRevenueSummary(ctx context.Context) (*RevenueSummary, error) {
	var rs RevenueSummary

	// Total MRR: sum of amount_omr over the completed orders in CreditCurrency,
	// the one currency this figure is shown in.
	err := s.db.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(amount_omr), 0) FROM orders WHERE status = 'completed' AND currency = $1`, CreditCurrency,
	).Scan(&rs.TotalMRR)
	if err != nil {
		return nil, fmt.Errorf("store: revenue summary mrr: %w", err)
	}

	// Total customers.
	err = s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM customers`,
	).Scan(&rs.TotalCustomers)
	if err != nil {
		return nil, fmt.Errorf("store: revenue summary customers: %w", err)
	}

	// New customers this month.
	err = s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM customers
		 WHERE created_at >= date_trunc('month', now())`,
	).Scan(&rs.NewThisMonth)
	if err != nil {
		return nil, fmt.Errorf("store: revenue summary new this month: %w", err)
	}

	// Active subscriptions: the Organizations with a completed order.
	err = s.db.QueryRowContext(ctx,
		`SELECT COUNT(DISTINCT tenant_id) FROM orders WHERE status = 'completed'`,
	).Scan(&rs.ActiveSubscriptions)
	if err != nil {
		return nil, fmt.Errorf("store: revenue summary active subs: %w", err)
	}

	return &rs, nil
}

// ---------------------------------------------------------------------------
// Settings
// ---------------------------------------------------------------------------

// GetSettings returns the singleton billing settings row.
func (s *Store) GetSettings(ctx context.Context) (*Settings, error) {
	var st Settings
	err := s.db.QueryRowContext(ctx,
		`SELECT stripe_public_key, updated_at
		 FROM settings WHERE id = 1`,
	).Scan(&st.StripePublicKey, &st.UpdatedAt)
	if err == sql.ErrNoRows {
		return &Settings{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: get settings: %w", err)
	}
	return &st, nil
}

// UpdateSettings overwrites the settings row with the given values.
// An empty publishable key clears it.
func (s *Store) UpdateSettings(ctx context.Context, st *Settings) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE settings
		 SET stripe_public_key = $1,
		     updated_at = now()
		 WHERE id = 1`,
		st.StripePublicKey,
	)
	if err != nil {
		return fmt.Errorf("store: update settings: %w", err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Promo Codes
// ---------------------------------------------------------------------------

// GetPromoCode returns a live promo code by code string, or nil if not found
// OR soft-deleted. The operator's view of retired codes is
// ListPromoCodesWithRevoked.
// #91: filtering `deleted_at IS NULL` here means every non-admin lookup
// (redemption, checkout UI, public Stripe coupons) ignores tombstones.
func (s *Store) GetPromoCode(ctx context.Context, code string) (*PromoCode, error) {
	var p PromoCode
	var deletedAt sql.NullTime
	err := s.db.QueryRowContext(ctx,
		`SELECT code, credit_omr, currency, description, plan_tier, active, max_redemptions, times_redeemed, created_at, deleted_at
		 FROM promo_codes WHERE code = $1 AND deleted_at IS NULL`, code,
	).Scan(&p.Code, &p.CreditOMR, &p.Currency, &p.Description, &p.PlanTier, &p.Active, &p.MaxRedemptions, &p.TimesRedeemed, &p.CreatedAt, &deletedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: get promo %s: %w", code, err)
	}
	if deletedAt.Valid {
		t := deletedAt.Time
		p.DeletedAt = &t
	}
	return &p, nil
}

// UpsertPromoCode creates or updates a promo code.
//
// #91 — an upsert of an existing (code, deleted_at IS NOT NULL) row
// resurrects the promo by clearing deleted_at and revoked_by. This matches the admin mental
// model: "creating" a code that already exists should be idempotent and
// un-delete the tombstone rather than silently failing because of the PK.
//
// An empty p.Currency keeps the currency the code has: a form that does not
// know of it changes an amount, never its currency. p is set to what is stored.
func (s *Store) UpsertPromoCode(ctx context.Context, p *PromoCode) error {
	err := s.db.QueryRowContext(ctx,
		`INSERT INTO promo_codes (code, credit_omr, description, plan_tier, active, max_redemptions, currency)
		 VALUES ($1, $2, $3, $4, $5, $6, COALESCE(NULLIF($7, ''), $8))
		 ON CONFLICT (code) DO UPDATE
		 SET credit_omr = EXCLUDED.credit_omr,
		     description = EXCLUDED.description,
		     plan_tier = EXCLUDED.plan_tier,
		     active = EXCLUDED.active,
		     max_redemptions = EXCLUDED.max_redemptions,
		     currency = COALESCE(NULLIF($7, ''), promo_codes.currency),
		     deleted_at = NULL,
		     revoked_by = ''
		 RETURNING currency`,
		p.Code, p.CreditOMR, p.Description, p.PlanTier, p.Active, p.MaxRedemptions, p.Currency, CreditCurrency,
	).Scan(&p.Currency)
	if err != nil {
		return fmt.Errorf("store: upsert promo %s: %w", p.Code, err)
	}
	// The stored row is live now. Callers echo p, whose fields may come from
	// a request body.
	p.DeletedAt, p.RevokedBy = nil, ""
	return nil
}

// ListPromoCodes returns all live promo codes (soft-deleted rows excluded).
// #91 — the admin promo list has no state column, so including tombstones
// here would produce a UI where "delete" appears to do nothing.
func (s *Store) ListPromoCodes(ctx context.Context) ([]PromoCode, error) {
	return s.queryPromoCodes(ctx, `SELECT code, credit_omr, currency, description, plan_tier, active, max_redemptions, times_redeemed, created_at, deleted_at, revoked_by
		 FROM promo_codes WHERE deleted_at IS NULL ORDER BY created_at DESC`)
}

// ListPromoCodesWithRevoked returns every promo code, the retired ones with
// the time (DeletedAt) and the person (RevokedBy). It is the operator's
// voucher list, which shows the state of each row (BSS-608).
func (s *Store) ListPromoCodesWithRevoked(ctx context.Context) ([]PromoCode, error) {
	return s.queryPromoCodes(ctx, `SELECT code, credit_omr, currency, description, plan_tier, active, max_redemptions, times_redeemed, created_at, deleted_at, revoked_by
		 FROM promo_codes ORDER BY created_at DESC`)
}

func (s *Store) queryPromoCodes(ctx context.Context, query string) ([]PromoCode, error) {
	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("store: list promos: %w", err)
	}
	defer rows.Close()
	var out []PromoCode
	for rows.Next() {
		var p PromoCode
		var deletedAt sql.NullTime
		if err := rows.Scan(&p.Code, &p.CreditOMR, &p.Currency, &p.Description, &p.PlanTier, &p.Active, &p.MaxRedemptions, &p.TimesRedeemed, &p.CreatedAt, &deletedAt, &p.RevokedBy); err != nil {
			return nil, err
		}
		if deletedAt.Valid {
			t := deletedAt.Time
			p.DeletedAt = &t
		}
		out = append(out, p)
	}
	if out == nil {
		out = []PromoCode{}
	}
	return out, rows.Err()
}

// DeletePromoCode soft-deletes a promo code (#91).
//
// Historically this was a hard DELETE that also purged promo_redemptions
// rows — which destroyed the audit trail of which customers had already
// used the code. Retiring a promo should not retroactively erase customer
// history or break financial reporting.
//
// After this change:
//   - The promo_codes row stays. deleted_at is set to now() and active is
//     flipped to false (defence-in-depth: any code path that checks
//     `active` without checking `deleted_at` still treats it as dead).
//     revoked_by names the person, in the same statement as the time.
//   - promo_redemptions rows are untouched — historical usage remains
//     visible and the FK stays intact.
//   - orders.promo_code values still resolve against this row, which is how
//     the admin order list renders a "deleted" badge on old orders.
//   - A future UpsertPromoCode with the same code will resurrect the row.
//
// Returns sql.ErrNoRows when no matching live code exists — matches the
// previous caller contract so handlers keep returning 404 correctly.
func (s *Store) DeletePromoCode(ctx context.Context, code, revokedBy string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE promo_codes SET deleted_at = now(), active = false, revoked_by = $2
		 WHERE code = $1 AND deleted_at IS NULL`, code, revokedBy,
	)
	if err != nil {
		return fmt.Errorf("store: soft-delete promo %s: %w", code, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: soft-delete promo %s rows affected: %w", code, err)
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// PromoCodeError is a voucher the customer cannot redeem: unknown or
// soft-deleted, inactive, at its redemption limit, or already redeemed by this
// customer. Error returns the reason alone; the checkout answers it as
// "invalid promo code: <reason>". A database failure is never a PromoCodeError.
type PromoCodeError struct{ Reason string }

func (e *PromoCodeError) Error() string { return e.Reason }

// RedeemPromoCode applies a promo code to a customer in a transaction of its
// own, recording the redemption and adding credit to the ledger. Returns the
// credit amount granted, or 0 with an error (*PromoCodeError when the code
// cannot be redeemed). A checkout does not call it: CreditOnlyCheckout redeems
// the order's voucher inside the checkout transaction, so a refused checkout
// leaves the voucher unredeemed. The wallet-credited event is written in the
// same transaction (insertWalletCreditedTx): the credit and its event land
// together or not at all.
func (s *Store) RedeemPromoCode(ctx context.Context, customerID, code string) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("store: begin redeem tx: %w", err)
	}
	defer tx.Rollback()

	// The customer before the voucher, as CreditOnlyCheckout and the pay-back
	// lock them.
	if _, err := tx.ExecContext(ctx, `SELECT 1 FROM customers WHERE id = $1 FOR UPDATE`, customerID); err != nil {
		return 0, fmt.Errorf("store: redeem: lock customer: %w", err)
	}
	credit, currency, err := redeemPromoTx(ctx, tx, customerID, code)
	if err != nil {
		return 0, err
	}
	if credit > 0 {
		balance, err := walletBalance(ctx, tx, customerID, currency)
		if err != nil {
			return 0, fmt.Errorf("store: redeem: %w", err)
		}
		if err := insertWalletCreditedTx(ctx, tx, customerID, credit, currency, balance); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("store: commit redeem: %w", err)
	}
	return credit, nil
}

// redeemPromoTx records one redemption of code by customerID inside tx. It
// locks the promo_codes row, so the redemption cap holds under concurrency;
// refuses with a *PromoCodeError; then writes the redemption row, the counter
// and the credit row, which the database writes in the voucher's currency
// (creditCurrencyMigrations). Nothing is final until the caller commits tx: a
// caller that rolls back leaves the voucher unredeemed and its credit unwritten.
func redeemPromoTx(ctx context.Context, tx *sql.Tx, customerID, code string) (credit int, currency string, err error) {
	var maxRedemptions, timesRedeemed int
	var active bool
	var deletedAt sql.NullTime
	err = tx.QueryRowContext(ctx,
		`SELECT credit_omr, currency, active, max_redemptions, times_redeemed, deleted_at
		 FROM promo_codes WHERE code = $1 FOR UPDATE`, code,
	).Scan(&credit, &currency, &active, &maxRedemptions, &timesRedeemed, &deletedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", &PromoCodeError{Reason: "promo code not found"}
	}
	if err != nil {
		return 0, "", fmt.Errorf("store: lock promo: %w", err)
	}
	// #91 — soft-deleted codes are indistinguishable from non-existent ones at
	// the API level. Do not leak the tombstone via a more specific error.
	if deletedAt.Valid {
		return 0, "", &PromoCodeError{Reason: "promo code not found"}
	}
	if !active {
		return 0, "", &PromoCodeError{Reason: "promo code is not active"}
	}
	if maxRedemptions > 0 && timesRedeemed >= maxRedemptions {
		return 0, "", &PromoCodeError{Reason: "promo code has reached its redemption limit"}
	}

	// Check customer has not already redeemed this code.
	var already int
	err = tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM promo_redemptions WHERE customer_id = $1 AND code = $2`,
		customerID, code,
	).Scan(&already)
	if err != nil {
		return 0, "", fmt.Errorf("store: check redemption: %w", err)
	}
	if already > 0 {
		return 0, "", &PromoCodeError{Reason: "promo code already redeemed by this customer"}
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO promo_redemptions (customer_id, code) VALUES ($1, $2)`,
		customerID, code,
	); err != nil {
		return 0, "", fmt.Errorf("store: record redemption: %w", err)
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE promo_codes SET times_redeemed = times_redeemed + 1 WHERE code = $1`,
		code,
	); err != nil {
		return 0, "", fmt.Errorf("store: increment redemptions: %w", err)
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO credit_ledger (customer_id, amount_omr, reason) VALUES ($1, $2, $3)`,
		customerID, credit, "promo:"+code,
	); err != nil {
		return 0, "", fmt.Errorf("store: add credit: %w", err)
	}
	return credit, currency, nil
}

// ---------------------------------------------------------------------------
// Credit Ledger
// ---------------------------------------------------------------------------

// MicroPerOMR and MicroPerBaisa are the factors between the ledger's exact
// unit (amount_micro_omr, millionths of one unit) and the whole and baisa
// views of it.
const (
	MicroPerOMR   int64 = 1000000
	MicroPerBaisa int64 = 1000
)

// FloorDiv divides a by b (b > 0) and rounds DOWN, also for a negative a:
// FloorDiv(-1, 1000) is -1, where Go's a/b gives 0. The whole and baisa
// views of an exact balance are rounded down, so a view never shows more
// than the customer has.
func FloorDiv(a, b int64) int64 {
	q := a / b
	if a%b != 0 && a < 0 {
		q--
	}
	return q
}

// GetCreditBalanceMicroOMR returns the balance of a customer in CreditCurrency
// exactly, in micro-OMR (1 OMR = 1,000,000 micro-OMR): SUM(amount_omr) *
// 1,000,000 + SUM(amount_micro_omr) over the customer's rows in that currency;
// CreditBalances answers for every currency. Whole-unit rows (voucher
// grants, checkouts before exact amounts) count through amount_omr; checkout
// debits and metering rows carry their exact amount in amount_micro_omr. The
// checkout compares the order total with this figure, and GET
// /billing/balance reports it. Negative balances are permitted (post-paid
// Organization tier may be charged before top-up).
//
// The CAST(... AS BIGINT) wrapper is required because Postgres returns
// SUM(int) * integer + SUM(bigint) as `numeric`, which lib/pq presents as a
// `[]uint8` decimal string that does not Scan directly into int64.
func (s *Store) GetCreditBalanceMicroOMR(ctx context.Context, customerID string) (int64, error) {
	var balance sql.NullInt64
	err := s.db.QueryRowContext(ctx,
		`SELECT COALESCE(CAST(SUM(amount_omr) AS BIGINT) * 1000000
		                + CAST(SUM(amount_micro_omr) AS BIGINT), 0)
		 FROM credit_ledger WHERE customer_id = $1 AND currency = $2`,
		customerID, CreditCurrency,
	).Scan(&balance)
	if err != nil {
		return 0, fmt.Errorf("store: credit balance micro: %w", err)
	}
	return balance.Int64, nil
}

// CreditEntry is a single row of the credit ledger. A row carries its amount
// in AmountOMR (whole units) or in AmountMicroOMR (exact), or both: its value
// is AmountOMR * MicroPerOMR + AmountMicroOMR.
type CreditEntry struct {
	ID             string    `json:"id"`
	AmountOMR      int       `json:"amount_omr"`
	AmountMicroOMR int64     `json:"amount_micro_omr"`
	Currency       string    `json:"currency"` // of both amounts, whatever their names say
	Reason         string    `json:"reason"`
	OrderID        string    `json:"order_id,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
}

// Micro is the exact value of the row in millionths of its currency.
func (e CreditEntry) Micro() int64 {
	return int64(e.AmountOMR)*MicroPerOMR + e.AmountMicroOMR
}

// ListCreditEntries returns the most recent credit ledger entries of a customer,
// each in its own currency, the history of CreditBalances.
func (s *Store) ListCreditEntries(ctx context.Context, customerID string, limit int) ([]CreditEntry, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, amount_omr, amount_micro_omr, currency, reason, COALESCE(order_id, ''), created_at
		 FROM credit_ledger WHERE customer_id = $1
		 ORDER BY created_at DESC LIMIT $2`,
		customerID, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("store: list credit entries: %w", err)
	}
	defer rows.Close()

	entries := []CreditEntry{}
	for rows.Next() {
		var e CreditEntry
		if err := rows.Scan(&e.ID, &e.AmountOMR, &e.AmountMicroOMR, &e.Currency, &e.Reason, &e.OrderID, &e.CreatedAt); err != nil {
			return nil, fmt.Errorf("store: scan credit entry: %w", err)
		}
		entries = append(entries, e)
	}
	return entries, nil
}

// ErrInsufficientFunds is returned by DebitWallet, and unwrapped from
// CreditOnlyCheckout's *InsufficientCreditError, when the amount would take
// the wallet below zero. Nothing is written: there is no partial debit.
var ErrInsufficientFunds = errors.New("store: insufficient funds")

// InsufficientCreditError: CreditOnlyCheckout found the balance, read under the
// customer row lock after the order's voucher was redeemed in the same
// transaction, MissingMicro short of the total. The transaction rolls back:
// no order, no debit, and the voucher is not redeemed.
type InsufficientCreditError struct{ MissingMicro int64 }

func (e *InsufficientCreditError) Error() string {
	return fmt.Sprintf("store: insufficient credit: %d micro-OMR missing", e.MissingMicro)
}
func (e *InsufficientCreditError) Unwrap() error { return ErrInsufficientFunds }

// ErrOrderAlreadyPaid is returned by CreditOnlyCheckout when the order's
// tenant has a paid order. One tenant is one order in the storefront; a second
// one would take the customer's money and start nothing. The transaction rolls
// back: no order, no debit, and the voucher is not redeemed.
var ErrOrderAlreadyPaid = errors.New("store: the tenant has a paid order")

// refuseSecondPaymentTx returns ErrOrderAlreadyPaid when the tenant has a paid
// order. The caller holds lockOrganizationOrders, so two checkouts of one tenant
// are judged one after the other, also when they come from two customers; the
// read is a statement of its own, so the second sees what the first committed.
// An order without a tenant is not judged. A checkout with a key was refused
// before this by refuseSamePurchase, which names the order.
func refuseSecondPaymentTx(ctx context.Context, tx *sql.Tx, tenantID string) error {
	if tenantID == "" {
		return nil
	}
	var paid bool
	if err := tx.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM orders WHERE tenant_id = $1 AND status = 'completed')`, tenantID,
	).Scan(&paid); err != nil {
		return fmt.Errorf("store: credit-only read the tenant's orders: %w", err)
	}
	if paid {
		return ErrOrderAlreadyPaid
	}
	return nil
}

// ErrUnknownOrder is returned by DebitWallet when no order has the identifier.
var ErrUnknownOrder = errors.New("store: unknown order")

// ErrRequestIDInUse is returned by DebitWallet when another customer's row
// holds the external_ref. The unique index credit_ledger_external_ref_uniq is
// on external_ref alone (see Migrate), so this wallet cannot get a row with
// that key: nothing is debited, and the other customer's row is never
// answered as this wallet's duplicate.
var ErrRequestIDInUse = errors.New("store: request_id is held by another customer's ledger row")

// orderIDPattern is the text form of orders.id (a UUID). Any other string
// names no order, and is answered without asking Postgres to cast it.
var orderIDPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// qWalletRequest finds a request in one customer's rows ($1 external_ref,
// $2 customer_id).
const qWalletRequest = `SELECT id FROM credit_ledger WHERE external_ref = $1 AND customer_id = $2`

// DebitWallet debits the wallet of the customer that placed orderID: the debit
// port of the engine (POST /billing/metering/record). In one transaction it
// locks that customer's row (SELECT ... FOR UPDATE), so two debits of one
// wallet are judged one after the other; returns the existing row when
// externalRef was seen in this customer's rows (duplicate = true, nothing
// debited again); returns ErrRequestIDInUse when only another customer's row
// holds externalRef (nothing debited); returns
// ErrInsufficientFunds when balance + amountMicro < 0, with the current
// balance as balanceAfterMicro and nothing written; and otherwise inserts one
// credit_ledger row (amount_omr 0, amount_micro_omr = amountMicro,
// order_id = orderID, external_ref = externalRef). amountMicro must be
// negative, in CreditCurrency: the engine settles no invoice in another one.
// ErrUnknownOrder when no order has the identifier.
func (s *Store) DebitWallet(ctx context.Context, orderID string, amountMicro int64, reason, externalRef string) (ledgerID string, balanceAfterMicro int64, duplicate bool, err error) {
	if amountMicro >= 0 {
		return "", 0, false, fmt.Errorf("store: debit wallet: amount must be negative, got %d", amountMicro)
	}
	if reason == "" || externalRef == "" {
		return "", 0, false, fmt.Errorf("store: debit wallet: reason and external_ref are required")
	}
	if !orderIDPattern.MatchString(orderID) {
		return "", 0, false, ErrUnknownOrder
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", 0, false, fmt.Errorf("store: debit wallet: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var customerID string
	err = tx.QueryRowContext(ctx,
		`SELECT c.id FROM orders o JOIN customers c ON c.id = o.customer_id
		 WHERE o.id = $1 FOR UPDATE OF c`,
		orderID,
	).Scan(&customerID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, false, ErrUnknownOrder
	}
	if err != nil {
		return "", 0, false, fmt.Errorf("store: debit wallet: lock customer: %w", err)
	}

	balance, err := walletBalance(ctx, tx, customerID, CreditCurrency)
	if err != nil {
		return "", 0, false, err
	}

	// The request is looked up in the locked customer's rows only: a row of
	// another customer with the same external_ref is not this wallet's
	// duplicate.
	err = tx.QueryRowContext(ctx, qWalletRequest, externalRef, customerID).Scan(&ledgerID)
	if err == nil {
		return ledgerID, balance, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", 0, false, fmt.Errorf("store: debit wallet: find request: %w", err)
	}

	// balance < 0 is checked on its own: a wallet already below zero (rows
	// written before this rule) covers nothing, and balance + amountMicro
	// must not be computed where it could overflow.
	if balance < 0 || balance+amountMicro < 0 {
		return "", balance, false, ErrInsufficientFunds
	}

	// ON CONFLICT DO NOTHING gives no row when a row with this external_ref
	// exists. The index it relies on is on external_ref alone. In this
	// service DebitWallet writes it, which looks the request up under the row
	// lock above, and pay_back.go with a prefix no engine request has, so
	// that row is another customer's:
	// ErrRequestIDInUse. A row of this customer's committed in the meantime
	// by a writer outside this service is still answered as a duplicate.
	// Either way this transaction writes nothing.
	err = tx.QueryRowContext(ctx,
		`INSERT INTO credit_ledger (customer_id, amount_omr, amount_micro_omr, reason, order_id, external_ref)
		 VALUES ($1, 0, $2, $3, $4, $5)
		 ON CONFLICT (external_ref) WHERE external_ref IS NOT NULL DO NOTHING
		 RETURNING id`,
		customerID, amountMicro, reason, orderID, externalRef,
	).Scan(&ledgerID)
	if errors.Is(err, sql.ErrNoRows) {
		err := tx.QueryRowContext(ctx, qWalletRequest, externalRef, customerID).Scan(&ledgerID)
		if errors.Is(err, sql.ErrNoRows) {
			return "", 0, false, ErrRequestIDInUse
		}
		if err != nil {
			return "", 0, false, fmt.Errorf("store: debit wallet: find request: %w", err)
		}
		return ledgerID, balance, true, nil
	}
	if err != nil {
		return "", 0, false, fmt.Errorf("store: debit wallet: insert: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return "", 0, false, fmt.Errorf("store: debit wallet: commit: %w", err)
	}
	return ledgerID, balance + amountMicro, false, nil
}

// walletBalance is what the customer holds in currency, inside a transaction.
func walletBalance(ctx context.Context, tx *sql.Tx, customerID, currency string) (int64, error) {
	var bal sql.NullInt64
	err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(CAST(SUM(amount_omr) AS BIGINT) * 1000000
		                + CAST(SUM(amount_micro_omr) AS BIGINT), 0)
		 FROM credit_ledger WHERE customer_id = $1 AND currency = $2`,
		customerID, currency,
	).Scan(&bal)
	if err != nil {
		return 0, fmt.Errorf("store: wallet balance: %w", err)
	}
	return bal.Int64, nil
}

// SpendCredit records a negative credit entry against a customer, tied to an
// order, for the exact amount: amount_omr 0 and amount_micro_omr
// -(amountBaisa * 1000).
func (s *Store) SpendCredit(ctx context.Context, customerID, orderID string, amountBaisa int64) error {
	if amountBaisa <= 0 {
		return nil
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO credit_ledger (customer_id, amount_omr, amount_micro_omr, reason, order_id)
		 VALUES ($1, 0, $2, $3, $4)`,
		customerID, -amountBaisa*MicroPerBaisa, "order-payment", orderID,
	)
	if err != nil {
		return fmt.Errorf("store: spend credit: %w", err)
	}
	return nil
}

// CreditOnlyCheckout is the whole credit-settled checkout, in ONE transaction:
// it locks the customer row; redeems order.PromoCode when set (redemption row,
// counter, credit row); reads the balance; then either writes the order and,
// for a non-zero total, the exact debit, and commits, or returns
// *InsufficientCreditError and rolls back. A refused checkout therefore leaves
// nothing behind: no order, no debit, and the voucher not redeemed, because
// the database undoes the redemption with the rest. A voucher that cannot be
// redeemed returns *PromoCodeError, and a tenant that has a paid order
// ErrOrderAlreadyPaid, also with nothing written. Either the
// order and its debit both land or neither does (#92); the order is the record
// of what was bought, and no subscription row is written. balanceAfterMicro is
// the balance after the debit, read under the lock.
//
// Credit pays an order in its own currency only (order.Setup.Currency): the
// balance is the one in that currency, and so is the debit. A voucher in another
// one cannot help to pay, so it is refused as *CreditCurrencyError, as is a
// customer who holds credit only in another one. An order that costs nothing
// takes no credit, and its voucher adds to the credit in the voucher's currency.
//
// key makes the checkout happen once (checkout_key.go): it is looked up right
// after the customer lock, before the tenant's paid order and the voucher, and
// written with the order. A repeat returns *RepeatedCheckoutError or
// ErrCheckoutKeyReused with nothing written. nil: every call is an order of its
// own.
//
// With order.Change set the order changes an Organization that runs: a second
// order of it is then wanted, and it is refused as *OrderPendingError while an
// earlier paid order is not applied or is being paid back (order_change.go).
//
// The order.placed event is written in the same transaction: an order is
// paid and announced, or neither. The relay sends the event when the bus is
// there, so a bus that is away neither fails a checkout nor loses its event.
// order.Setup is what the event carries beside the order; the caller reads it
// before the call, so nothing is asked of another service under the customer
// lock.
//
// Lock order is customer row, then the Organization (lockOrganizationOrders),
// then promo_codes row, then the outbox's lock of the Organization; no other path
// takes them the other way round.
//
// `order` is populated with the returned ID + timestamp.
//
// Amounts follow the same convention as CreateOrder: AmountBaisa is
// authoritative, AmountOMR derived. The ledger debit is exact, as in
// SpendCredit: amount_omr 0 and amount_micro_omr -(AmountBaisa * 1000), so an
// order of 10.500 takes 10.500 from the balance, not the whole-unit 11.
func (s *Store) CreditOnlyCheckout(ctx context.Context, order *Order, key *CheckoutKey) (balanceAfterMicro int64, err error) {
	if order == nil {
		return 0, fmt.Errorf("store: credit-only checkout: order is required")
	}
	if order.Apps == nil {
		order.Apps = json.RawMessage(`[]`)
	}
	if order.Addons == nil {
		order.Addons = json.RawMessage(`[]`)
	}
	if order.AmountBaisa == 0 && order.AmountOMR > 0 {
		order.AmountBaisa = OMRToBaisa(order.AmountOMR)
	}

	if err := orderPriceSource(order.PriceSource); err != nil {
		return 0, fmt.Errorf("store: credit-only checkout: %w", err)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("store: begin credit-only tx: %w", err)
	}
	defer tx.Rollback()

	// 0. Lock the customer row, redeem the voucher, then read the balance in a
	//    new statement: two checkouts of one customer are judged one after the
	//    other, the second sees the first one's voucher credit and debit, and
	//    the balance never goes below zero. Every return before Commit rolls
	//    the redemption back with the rest.
	var lockedID string
	if err := tx.QueryRowContext(ctx,
		`SELECT id FROM customers WHERE id = $1 FOR UPDATE`, order.CustomerID,
	).Scan(&lockedID); err != nil {
		return 0, fmt.Errorf("store: credit-only lock customer: %w", err)
	}
	if key != nil {
		if err := findCheckoutTx(ctx, tx, order.CustomerID, order.TenantID, key); err != nil {
			return 0, err
		}
	}
	if err := lockOrganizationOrders(ctx, tx, order.TenantID); err != nil {
		return 0, fmt.Errorf("store: credit-only checkout: %w", err)
	}
	if err := refuseOrderTx(ctx, tx, order, key); err != nil {
		return 0, err
	}
	currency := cmp.Or(order.Setup.Currency, CreditCurrency)
	total := order.AmountBaisa * MicroPerBaisa
	credit, voucherCurrency := 0, currency
	if order.PromoCode != "" {
		if credit, voucherCurrency, err = redeemPromoTx(ctx, tx, order.CustomerID, order.PromoCode); err != nil {
			var pe *PromoCodeError
			if errors.As(err, &pe) {
				return 0, pe
			}
			return 0, fmt.Errorf("store: credit-only redeem voucher: %w", err)
		}
		if total > 0 && voucherCurrency != currency {
			return 0, &CreditCurrencyError{Currency: voucherCurrency, Voucher: true}
		}
	}
	balance, err := walletBalance(ctx, tx, order.CustomerID, currency)
	if err != nil {
		return 0, fmt.Errorf("store: credit-only checkout: %w", err)
	}
	if total > balance {
		return 0, shortOfCredit(ctx, tx, order.CustomerID, balance, total-balance)
	}

	order.AddonLines = orderAddonLines(order.AddonLines)

	// 1. Persist the order.
	order.OverageMode = orderOverageMode(order.OverageMode)
	if err := tx.QueryRowContext(ctx,
		`INSERT INTO orders (customer_id, tenant_id, plan_id, apps, addons, topology, amount_omr, amount_baisa, status, stripe_session_id, promo_code, package_sku, price_source, addon_lines, overage_mode, grow_ceiling, spend_limit_month, prepaid_baisa, offer_version, org_change, currency, same_purchase_judged, launch_state)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, true, 'waits')
		 RETURNING id, created_at`,
		order.CustomerID, order.TenantID, order.PlanID, order.Apps, order.Addons,
		orderTopology(order.Topology), order.AmountOMR, order.AmountBaisa, order.Status,
		nilIfEmpty(order.StripeSessionID), nilIfEmpty(order.PromoCode),
		nilIfEmpty(order.PackageSKU), order.PriceSource, order.AddonLines,
		order.OverageMode, nilIfEmptyJSON(order.GrowCeiling), nilIfEmpty(order.SpendLimitMonth), order.PrepaidBaisa, order.OfferVersion, nilIfEmptyJSON(order.Change), currency,
	).Scan(&order.ID, &order.CreatedAt); err != nil {
		return 0, fmt.Errorf("store: credit-only create order: %w", err)
	}

	// 2. Record the credit spend against the fresh order. Zero-total orders
	//    (promo fully covers free plan + free addons) skip this step, same as
	//    SpendCredit's own no-op path.
	if order.AmountBaisa > 0 {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO credit_ledger (customer_id, amount_omr, amount_micro_omr, reason, order_id, currency)
			 VALUES ($1, 0, $2, $3, $4, $5)`,
			order.CustomerID, -order.AmountBaisa*MicroPerBaisa, "order-payment", order.ID, currency,
		); err != nil {
			return 0, fmt.Errorf("store: credit-only spend credit: %w", err)
		}
	}

	// 3. The voucher's credit reaches the engine as the wallet-credited event,
	//    written after the order so the order is one of its orderIds; the
	//    balance it reports is the balance after the debit.
	credited := balance - total
	if voucherCurrency != currency { // nothing was debited
		if credited, err = walletBalance(ctx, tx, order.CustomerID, voucherCurrency); err != nil {
			return 0, fmt.Errorf("store: credit-only checkout: %w", err)
		}
	}
	if err := insertWalletCreditedTx(ctx, tx, order.CustomerID, credit, voucherCurrency, credited); err != nil {
		return 0, err
	}

	// 4. The paid order is announced.
	if err := insertOrderPlacedTx(ctx, tx, order); err != nil {
		return 0, err
	}

	// 5. The key and the answer, in the same transaction.
	if key != nil {
		if err := keepCheckoutTx(ctx, tx, order, balance-total, key); err != nil {
			return 0, err
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("store: commit credit-only checkout: %w", err)
	}
	return balance - total, nil
}

// ---------------------------------------------------------------------------
// Event outbox
// ---------------------------------------------------------------------------

// WalletCreditedSubject is the event a credit to a customer's wallet writes
// (docs/contracts/C3-event-subjects.yaml). The engine reads it and settles the
// customer's open invoices from the wallet at once.
const WalletCreditedSubject = "catalyst.wallet.credited.v1"

// WalletCreditedCauseVoucher is the cause of a credit from a redeemed voucher,
// the only writer of the event.
const WalletCreditedCauseVoucher = "voucher"

// walletCreditedOrderLimit bounds orderIds, the schema's maxItems.
const walletCreditedOrderLimit = 50

// WalletCredited is the data of WalletCreditedSubject. OrderIDs are the
// customer's completed orders, newest first: the engine finds the customer's
// Organizations by them.
type WalletCredited struct {
	OrderIDs          []string `json:"orderIds"`
	AmountMicro       int64    `json:"amountMicro"`
	BalanceAfterMicro int64    `json:"balanceAfterMicro"`
	Cause             string   `json:"cause"`
}

// OrderPlacedSubject is the event of a paid order
// (docs/contracts/C3-event-subjects.yaml).
const OrderPlacedSubject = "catalyst.billing.order.placed"

// OrderSetup is what the order.placed event carries beside the order: the
// Organization's subdomain, without which provisioning cannot name the
// Organization's folder (#105), and the values its customer chose per app
// (#2042). Both are the tenant service's; the values are empty when it did not
// give them.
//
// Currency is the offer's, which every amount of the order is in; empty is
// CreditCurrency. The event always names it.
type OrderSetup struct {
	Currency   string
	Subdomain  string
	AppConfigs map[string]map[string]any
}

// OutboxEvent is one unpublished row of event_outbox.
type OutboxEvent = outbox.Event

// insertWalletCreditedTx writes the wallet-credited event of a credit of
// credit whole units inside tx. No credit writes no event, and neither does
// credit in another currency than CreditCurrency: the engine settles no invoice
// from it. A failed read of
// the customer's orders fails the transaction: an event with an empty order
// list after a failed read would tell the engine there is nothing to settle.
func insertWalletCreditedTx(ctx context.Context, tx *sql.Tx, customerID string, credit int, currency string, balanceAfterMicro int64) error {
	if credit <= 0 || currency != CreditCurrency {
		return nil
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT id FROM orders WHERE customer_id = $1 AND status = 'completed'
		 ORDER BY created_at DESC LIMIT $2`,
		customerID, walletCreditedOrderLimit,
	)
	if err != nil {
		return fmt.Errorf("store: wallet credited: read orders: %w", err)
	}
	defer func() { _ = rows.Close() }()
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return fmt.Errorf("store: wallet credited: scan order: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("store: wallet credited: read orders: %w", err)
	}
	payload, err := json.Marshal(WalletCredited{
		OrderIDs:          ids,
		AmountMicro:       int64(credit) * MicroPerOMR,
		BalanceAfterMicro: balanceAfterMicro,
		Cause:             WalletCreditedCauseVoucher,
	})
	if err != nil {
		return fmt.Errorf("store: wallet credited: encode: %w", err)
	}
	if _, err := outbox.InsertTx(ctx, tx, WalletCreditedSubject, payload); err != nil {
		return fmt.Errorf("store: wallet credited: write outbox: %w", err)
	}
	return nil
}

// insertOrderPlacedTx writes the order.placed event of order inside tx, behind
// every earlier event of the same Organization.
func insertOrderPlacedTx(ctx context.Context, tx *sql.Tx, order *Order) error {
	data := map[string]any{
		// The order's number under the name every event about an order uses.
		// id is the same number for a reader that is older than order_id.
		"order_id":     order.ID,
		"id":           order.ID,
		"customer_id":  order.CustomerID,
		"tenant_id":    order.TenantID,
		"plan_id":      order.PlanID,
		"apps":         order.Apps,
		"addons":       order.Addons,
		"topology":     order.Topology,
		"amount_omr":   order.AmountOMR,
		"amount_baisa": order.AmountBaisa,
		"currency":     cmp.Or(order.Setup.Currency, CreditCurrency),
		"status":       order.Status,
		"subdomain":    order.Setup.Subdomain,
		"app_configs":  nil,
		// Price provenance (#6971), so a downstream BSS hand-over can match
		// the order's lines against the offer version it was priced from.
		"price_source":  order.PriceSource,
		"offer_version": order.OfferVersion,
		"package_sku":   order.PackageSKU,
		"addon_lines":   order.AddonLines,
		// Overage: the mode, the resolved grow ceiling (null when capped) and
		// the spend limit ("" when unset).
		"overage_mode":      order.OverageMode,
		"grow_ceiling":      order.GrowCeiling,
		"spend_limit_month": order.SpendLimitMonth,
		// The change of an Organization that runs, null on every other order.
		"change": order.Change,
		// What the checkout collected for the package and its BSS add-ons,
		// "" when nothing (#6971); credited on the first BSS statement.
		"prepaid_amount": events.FormatBaisa(order.PrepaidBaisa),
	}
	payload, err := json.Marshal(data)
	if err == nil && order.Setup.AppConfigs != nil {
		data["app_configs"] = storableAppConfigs(order.ID, order.Setup.AppConfigs, outbox.MaxPayload-len(payload))
		payload, err = json.Marshal(data)
	}
	if err != nil {
		return fmt.Errorf("store: order placed: encode: %w", err)
	}
	if _, err := outbox.InsertForOrganizationTx(ctx, tx, OrderPlacedSubject, order.TenantID, payload); err != nil {
		return fmt.Errorf("store: order placed: write outbox: %w", err)
	}
	return nil
}

// ExclusiveOutbox runs one pass of the relay while no other replica runs one.
func (s *Store) ExclusiveOutbox(ctx context.Context, pass func(ctx context.Context, st outbox.Store) error) (bool, error) {
	return outbox.NewTable(s.db).ExclusiveOutbox(ctx, pass)
}

// ListDueOutbox returns at most limit unpublished outbox rows, oldest first.
func (s *Store) ListDueOutbox(ctx context.Context, limit int) ([]OutboxEvent, error) {
	return outbox.NewTable(s.db).ListDueOutbox(ctx, limit)
}

// MarkOutboxPublished records that the bus acknowledged the row.
func (s *Store) MarkOutboxPublished(ctx context.Context, id string) error {
	return outbox.NewTable(s.db).MarkOutboxPublished(ctx, id)
}

// RecordOutboxFailure counts a failed publication of the row and keeps the
// reason; the row stays due.
func (s *Store) RecordOutboxFailure(ctx context.Context, id, reason string) error {
	return outbox.NewTable(s.db).RecordOutboxFailure(ctx, id, reason)
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// orderTopology defends the orders.topology NOT NULL invariant: an empty
// struct field persists as the canonical default, never as ”.
func orderTopology(t string) string {
	if t == "" {
		return "single-region"
	}
	return t
}

func nilIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
