// Package store — integration tests for the voucher (promo code) lifecycle.
//
// Closes ticket #147 — "[L] test: integration test — voucher issuance via API
// — issue → redeem → Org created path".
//
// Why a real Postgres rather than sqlmock: per docs/INVIOLABLE-PRINCIPLES.md
// principle #2, "no mocks where the test would otherwise verify real
// behavior". The voucher path is concentrated in
// store.RedeemPromoCode which runs a real transaction (BEGIN, SELECT FOR
// UPDATE on promo_codes, COUNT lookup on promo_redemptions, INSERT, UPDATE,
// INSERT into credit_ledger, COMMIT). Mocking the SQL layer means we test
// the literal query strings — not whether the transactional invariants
// (one-redemption-per-customer, redemption cap, soft-deleted codes
// rejected) actually hold under concurrent contention. That distinction
// has bitten this codebase before (#93: counter incremented before order
// was committed), so the integration test runs against a real Postgres.
//
// The test is gated on BILLING_TEST_PG_URL — a connection string to a
// throwaway Postgres. CI populates it via the `postgres` service container
// (.github/workflows/test-billing-integration.yaml). When unset, the test
// is skipped (NOT mocked).
//
// "Org created path": the voucher mechanic produces credit; checkout then
// settles an Order from credit; Order completion publishes tenant.created
// over the event bus, and the tenant service consumes that to call
// CreateTenant. The Org-creation tail is owned by tenant-service tests
// (consumer_test.go covers the consumer side). This test asserts the
// money-side invariant: credits land, balance reflects them, and the same
// code cannot be double-redeemed nor used past its cap — which is what
// gates whether the tenant-create event ever fires.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	_ "github.com/lib/pq"
)

// integrationDB returns the BILLING_TEST_PG_URL from env, or skips the test
// when absent. We hand back the URL (not a *sql.DB) because every test wants
// its own connection pool with a per-test search_path baked into the
// connection string — sharing a *sql.DB across schemas means goroutines pick
// up arbitrary connections that don't see the test's schema.
func integrationPGURL(t *testing.T) string {
	t.Helper()
	url := os.Getenv("BILLING_TEST_PG_URL")
	if url == "" {
		t.Skip("BILLING_TEST_PG_URL not set — skipping integration test (CI provides it via postgres service container)")
	}
	return url
}

// freshSchema creates an isolated schema, then opens a *sql.DB whose
// connection string sets `search_path=<schema>` via PG's `options=-c` —
// every connection in the pool inherits the schema setting, so goroutines
// in concurrency tests don't accidentally run their queries against the
// public schema.
func freshSchema(t *testing.T) (*Store, *sql.DB, func()) {
	t.Helper()
	baseURL := integrationPGURL(t)

	// Open a "control" connection on the base URL to create the schema.
	ctrl, err := sql.Open("postgres", baseURL)
	if err != nil {
		t.Fatalf("open pg ctrl: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := ctrl.PingContext(ctx); err != nil {
		t.Fatalf("ping pg: %v", err)
	}
	defer ctrl.Close()

	schema := fmt.Sprintf("voucher_it_%d", time.Now().UnixNano())
	if _, err := ctrl.ExecContext(ctx, fmt.Sprintf("CREATE SCHEMA %q", schema)); err != nil {
		t.Fatalf("create schema: %v", err)
	}

	// Build the per-test URL with search_path baked in. lib/pq supports the
	// libpq `options` parameter via the URL query string.
	sep := "?"
	if contains(baseURL, "?") {
		sep = "&"
	}
	scopedURL := fmt.Sprintf("%s%soptions=-c%%20search_path=%s", baseURL, sep, schema)
	db, err := sql.Open("postgres", scopedURL)
	if err != nil {
		t.Fatalf("open scoped pg: %v", err)
	}
	if err := db.PingContext(ctx); err != nil {
		t.Fatalf("ping scoped: %v", err)
	}

	s := New(db)
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	cleanup := func() {
		db.Close()
		ctrl2, err := sql.Open("postgres", baseURL)
		if err == nil {
			_, _ = ctrl2.ExecContext(context.Background(), fmt.Sprintf("DROP SCHEMA %q CASCADE", schema))
			ctrl2.Close()
		}
	}
	return s, db, cleanup
}

func mkCustomer(t *testing.T, s *Store, id string) *Customer {
	t.Helper()
	c := &Customer{
		UserID:   "user-" + id,
		TenantID: "tenant-" + id,
		Email:    id + "@example.com",
	}
	if err := s.CreateCustomer(context.Background(), c); err != nil {
		t.Fatalf("create customer %s: %v", id, err)
	}
	return c
}

func mkPromo(t *testing.T, s *Store, code string, credit, maxRedemptions int) {
	t.Helper()
	p := &PromoCode{
		Code:        code,
		CreditOMR:   credit,
		Description: "integration test " + code,
		// #5223 (UAT row 72) — every fixture voucher carries a plan tier so
		// the round-trip assertions below cover the new column end-to-end.
		PlanTier:       "m",
		Active:         true,
		MaxRedemptions: maxRedemptions,
	}
	if err := s.UpsertPromoCode(context.Background(), p); err != nil {
		t.Fatalf("upsert promo %s: %v", code, err)
	}
}

// TestVoucherLifecycle_IssueRedeemAndCreditApplied is the canonical happy
// path: admin issues a voucher, customer redeems it, credit lands in the
// ledger, and the balance is exactly the voucher value. Asserting the
// balance closes the loop with the checkout flow — Checkout() reads
// GetCreditBalanceMicroOMR() to settle orders from credit, so a redeemed voucher
// directly funds the next Order (which on completion publishes
// tenant.created and produces an Org).
func TestVoucherLifecycle_IssueRedeemAndCreditApplied(t *testing.T) {
	// integration: real Postgres via BILLING_TEST_PG_URL

	s, _, cleanup := freshSchema(t)
	defer cleanup()

	ctx := context.Background()
	cust := mkCustomer(t, s, "alpha")
	mkPromo(t, s, "WELCOME50", 50, 0) // 50 OMR, unlimited redemptions

	// 1. Admin's voucher visible in the listing.
	listed, err := s.ListPromoCodes(ctx)
	if err != nil {
		t.Fatalf("list promos: %v", err)
	}
	found := false
	for _, p := range listed {
		if p.Code == "WELCOME50" {
			found = true
			if p.CreditOMR != 50 || !p.Active {
				t.Errorf("listed promo wrong: %+v", p)
			}
			// #5223 (UAT row 72) — plan_tier persists through upsert + list.
			if p.PlanTier != "m" {
				t.Errorf("listed promo plan_tier: got %q, want %q", p.PlanTier, "m")
			}
		}
	}
	if !found {
		t.Fatalf("WELCOME50 not in ListPromoCodes output")
	}

	// 2. Pre-redemption balance is zero.
	bal, err := s.GetCreditBalanceMicroOMR(ctx, cust.ID)
	if err != nil {
		t.Fatalf("get balance: %v", err)
	}
	if bal != 0 {
		t.Fatalf("expected pre-redemption balance 0, got %d", bal)
	}

	// 3. Customer redeems voucher.
	credit, err := s.RedeemPromoCode(ctx, cust.ID, "WELCOME50")
	if err != nil {
		t.Fatalf("redeem: %v", err)
	}
	if credit != 50 {
		t.Errorf("expected credit=50, got %d", credit)
	}

	// 4. Balance is now 50 OMR (50000000 micro-OMR).
	bal, err = s.GetCreditBalanceMicroOMR(ctx, cust.ID)
	if err != nil {
		t.Fatalf("get balance post-redeem: %v", err)
	}
	if bal != 50000000 {
		t.Errorf("expected balance=50000000 (50 OMR) after redemption, got %d", bal)
	}

	// 5. Credit ledger has the right entry.
	entries, err := s.ListCreditEntries(ctx, cust.ID, 10)
	if err != nil {
		t.Fatalf("list credit: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 credit entry, got %d", len(entries))
	}
	if entries[0].AmountOMR != 50 || entries[0].Reason != "promo:WELCOME50" {
		t.Errorf("credit entry wrong: %+v", entries[0])
	}

	// 6. promo_codes.times_redeemed incremented to 1.
	p, err := s.GetPromoCode(ctx, "WELCOME50")
	if err != nil {
		t.Fatalf("get promo: %v", err)
	}
	if p.TimesRedeemed != 1 {
		t.Errorf("expected times_redeemed=1, got %d", p.TimesRedeemed)
	}
	// #5223 (UAT row 72) — plan_tier survives the single-row read too.
	if p.PlanTier != "m" {
		t.Errorf("GetPromoCode plan_tier: got %q, want %q", p.PlanTier, "m")
	}
}

// TestVoucherLifecycle_DoubleRedemptionBlocked verifies the per-customer
// redemption guard. Two consecutive RedeemPromoCode calls by the same
// customer must produce credit ONCE.
func TestVoucherLifecycle_DoubleRedemptionBlocked(t *testing.T) {
	// integration: real Postgres via BILLING_TEST_PG_URL

	s, _, cleanup := freshSchema(t)
	defer cleanup()

	ctx := context.Background()
	cust := mkCustomer(t, s, "beta")
	mkPromo(t, s, "ONCE", 25, 0)

	if _, err := s.RedeemPromoCode(ctx, cust.ID, "ONCE"); err != nil {
		t.Fatalf("first redeem: %v", err)
	}
	_, err := s.RedeemPromoCode(ctx, cust.ID, "ONCE")
	if err == nil {
		t.Fatal("expected second redemption to fail, got nil")
	}
	if !contains(err.Error(), "already redeemed") {
		t.Errorf("error should mention already-redeemed, got %q", err.Error())
	}
	bal, _ := s.GetCreditBalanceMicroOMR(ctx, cust.ID)
	if bal != 25000000 {
		t.Errorf("balance after double-attempt should be 25000000 (25 OMR, single grant), got %d", bal)
	}
}

// TestVoucherLifecycle_RedemptionCapEnforcedUnderConcurrency exercises the
// FOR UPDATE locking path in RedeemPromoCode. We issue a voucher with a cap
// of N and fire 2N customers at it concurrently — exactly N must succeed.
func TestVoucherLifecycle_RedemptionCapEnforcedUnderConcurrency(t *testing.T) {
	// integration: real Postgres via BILLING_TEST_PG_URL

	s, _, cleanup := freshSchema(t)
	defer cleanup()

	ctx := context.Background()
	const cap = 5
	const customers = 12
	mkPromo(t, s, "LIMITED", 10, cap)

	custs := make([]*Customer, customers)
	for i := 0; i < customers; i++ {
		custs[i] = mkCustomer(t, s, fmt.Sprintf("cap%d", i))
	}

	var wg sync.WaitGroup
	results := make(chan error, customers)
	for i := 0; i < customers; i++ {
		wg.Add(1)
		go func(c *Customer) {
			defer wg.Done()
			_, err := s.RedeemPromoCode(ctx, c.ID, "LIMITED")
			results <- err
		}(custs[i])
	}
	wg.Wait()
	close(results)

	successes := 0
	for err := range results {
		if err == nil {
			successes++
		}
	}
	if successes != cap {
		t.Errorf("redemption cap violated under concurrency: expected %d successful redemptions, got %d", cap, successes)
	}

	p, _ := s.GetPromoCode(ctx, "LIMITED")
	if p.TimesRedeemed != cap {
		t.Errorf("times_redeemed wrong post-concurrent-redeem: expected %d, got %d", cap, p.TimesRedeemed)
	}
}

// TestVoucherLifecycle_SoftDeletedCodeRejected — once admin retires a
// voucher, subsequent redemption attempts must fail with "not found"
// (NOT a more specific tombstone-leaking error per #91).
func TestVoucherLifecycle_SoftDeletedCodeRejected(t *testing.T) {
	// integration: real Postgres via BILLING_TEST_PG_URL

	s, _, cleanup := freshSchema(t)
	defer cleanup()

	ctx := context.Background()
	cust := mkCustomer(t, s, "gamma")
	mkPromo(t, s, "RETIRED", 30, 0)

	if err := s.DeletePromoCode(ctx, "RETIRED", "first@example.test"); err != nil {
		t.Fatalf("delete promo: %v", err)
	}

	_, err := s.RedeemPromoCode(ctx, cust.ID, "RETIRED")
	if err == nil {
		t.Fatal("expected error redeeming soft-deleted promo")
	}
	if !contains(err.Error(), "not found") {
		t.Errorf("expected 'not found' error per #91 (no tombstone leak), got %q", err.Error())
	}

	// And it should not appear in admin listings.
	listed, _ := s.ListPromoCodes(ctx)
	for _, p := range listed {
		if p.Code == "RETIRED" {
			t.Error("soft-deleted promo should not be in ListPromoCodes")
		}
	}
}

// TestVoucherLifecycle_RevokedStaysInVoucherList — the operator's voucher
// list keeps a revoked voucher with the person and the time (BSS-608). A
// second revoke changes neither, and issuing the code again clears both.
func TestVoucherLifecycle_RevokedStaysInVoucherList(t *testing.T) {
	// integration: real Postgres via BILLING_TEST_PG_URL

	s, _, cleanup := freshSchema(t)
	defer cleanup()

	ctx := context.Background()
	mkPromo(t, s, "RETIRED", 30, 0)
	mkPromo(t, s, "LIVE", 30, 0)
	read := func() map[string]PromoCode {
		t.Helper()
		list, err := s.ListPromoCodesWithRevoked(ctx)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		out := map[string]PromoCode{}
		for _, p := range list {
			out[p.Code] = p
		}
		if len(out) != 2 {
			t.Fatalf("list: got %d vouchers, want RETIRED and LIVE: %+v", len(out), list)
		}
		return out
	}

	if err := s.DeletePromoCode(ctx, "RETIRED", "first@example.test"); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	first := read()["RETIRED"]
	if first.DeletedAt == nil || first.RevokedBy != "first@example.test" {
		t.Fatalf("revoked voucher: got time %v, person %q", first.DeletedAt, first.RevokedBy)
	}
	if live := read()["LIVE"]; live.DeletedAt != nil || live.RevokedBy != "" {
		t.Fatalf("live voucher: got time %v, person %q, want neither", live.DeletedAt, live.RevokedBy)
	}

	if err := s.DeletePromoCode(ctx, "RETIRED", "second@example.test"); err != sql.ErrNoRows {
		t.Fatalf("second revoke: got %v, want sql.ErrNoRows", err)
	}
	if again := read()["RETIRED"]; again.RevokedBy != first.RevokedBy || !again.DeletedAt.Equal(*first.DeletedAt) {
		t.Fatalf("second revoke changed the record: %+v", again)
	}

	mkPromo(t, s, "RETIRED", 30, 0)
	if back := read()["RETIRED"]; back.DeletedAt != nil || back.RevokedBy != "" {
		t.Fatalf("issued again: got time %v, person %q, want neither", back.DeletedAt, back.RevokedBy)
	}
}

// TestVoucherLifecycle_InactiveCodeRejected — admin can deactivate a code
// without deleting it; redemptions must fail with a distinct error so the
// admin UI can show "this is paused, not retired".
func TestVoucherLifecycle_InactiveCodeRejected(t *testing.T) {
	// integration: real Postgres via BILLING_TEST_PG_URL

	s, _, cleanup := freshSchema(t)
	defer cleanup()

	ctx := context.Background()
	cust := mkCustomer(t, s, "delta")
	// Upsert with active=false.
	p := &PromoCode{Code: "PAUSED", CreditOMR: 20, Active: false}
	if err := s.UpsertPromoCode(ctx, p); err != nil {
		t.Fatalf("upsert: %v", err)
	}

	_, err := s.RedeemPromoCode(ctx, cust.ID, "PAUSED")
	if err == nil {
		t.Fatal("expected error redeeming inactive promo")
	}
	if !contains(err.Error(), "not active") {
		t.Errorf("expected 'not active' error, got %q", err.Error())
	}
}

// TestVoucherLifecycle_DifferentCustomersIndependent — issuing one voucher
// to two distinct customers redeems for both.
func TestVoucherLifecycle_DifferentCustomersIndependent(t *testing.T) {
	// integration: real Postgres via BILLING_TEST_PG_URL

	s, _, cleanup := freshSchema(t)
	defer cleanup()

	ctx := context.Background()
	cust1 := mkCustomer(t, s, "epsilon1")
	cust2 := mkCustomer(t, s, "epsilon2")
	mkPromo(t, s, "TWO", 15, 0)

	for _, c := range []*Customer{cust1, cust2} {
		credit, err := s.RedeemPromoCode(ctx, c.ID, "TWO")
		if err != nil {
			t.Fatalf("redeem for %s: %v", c.UserID, err)
		}
		if credit != 15 {
			t.Errorf("credit wrong for %s: %d", c.UserID, credit)
		}
		bal, _ := s.GetCreditBalanceMicroOMR(ctx, c.ID)
		if bal != 15000000 {
			t.Errorf("balance wrong for %s: %d", c.UserID, bal)
		}
	}

	p, _ := s.GetPromoCode(ctx, "TWO")
	if p.TimesRedeemed != 2 {
		t.Errorf("times_redeemed wrong after two customers: %d", p.TimesRedeemed)
	}
}

// TestVoucherLifecycle_OrgPathPrerequisitesMet asserts the post-redemption
// state that the rest of the Org-creation chain depends on:
//   - Customer exists with TenantID set (the future Org's stable identifier)
//   - Credit balance > 0 (Checkout settles from the credit balance and
//     produces a 'paid' Order — which is what fires tenant.created downstream)
//
// This is the precondition the integration claim "voucher → Org created" hangs
// on. The Org row itself is in the tenant service's database (separate
// service); tenant_test.go (consumer_test.go) covers the event handler side.
func TestVoucherLifecycle_OrgPathPrerequisitesMet(t *testing.T) {
	// integration: real Postgres via BILLING_TEST_PG_URL

	s, _, cleanup := freshSchema(t)
	defer cleanup()

	ctx := context.Background()
	cust := mkCustomer(t, s, "zeta")
	mkPromo(t, s, "ORGSEED", 100, 0)

	if _, err := s.RedeemPromoCode(ctx, cust.ID, "ORGSEED"); err != nil {
		t.Fatalf("redeem: %v", err)
	}

	// Precondition 1: customer's TenantID is the slug-stable Org pointer.
	got, err := s.GetCustomerByUserID(ctx, cust.UserID)
	if err != nil || got == nil {
		t.Fatalf("get customer: %v (got=%+v)", err, got)
	}
	if got.TenantID == "" {
		t.Errorf("customer TenantID empty — Org-creation chain has no target")
	}

	// Precondition 2: balance covers the cheapest plan (Checkout settles
	// from it). 100 OMR is enough for any seed plan.
	bal, _ := s.GetCreditBalanceMicroOMR(ctx, cust.ID)
	if bal < MicroPerOMR {
		t.Errorf("balance must be > 0 to fund the Org-creating Order, got %d", bal)
	}
}

// TestCreditOnlyCheckout_ExactDebitLeavesFraction: a voucher of 11 OMR (a
// whole-unit row) pays an order of 10.500 (plan M 9.000 + backup 1.500). The
// debit is exact, so the balance left is 0.500 (500000 micro-OMR), and the
// ledger row of the debit carries -10500000 in amount_micro_omr and 0 in
// amount_omr; the grant row keeps its whole-unit 11.
func TestCreditOnlyCheckout_ExactDebitLeavesFraction(t *testing.T) {
	// integration: real Postgres via BILLING_TEST_PG_URL
	s, _, cleanup := freshSchema(t)
	defer cleanup()

	ctx := context.Background()
	cust := mkCustomer(t, s, "eta")
	mkPromo(t, s, "ELEVEN", 11, 0)
	if _, err := s.RedeemPromoCode(ctx, cust.ID, "ELEVEN"); err != nil {
		t.Fatalf("redeem: %v", err)
	}

	order := &Order{CustomerID: cust.ID, TenantID: cust.TenantID, PlanID: "m",
		AmountOMR: 11, AmountBaisa: 10500, Status: "completed", PriceSource: "offer:0"}
	if _, err := s.CreditOnlyCheckout(ctx, order, nil); err != nil {
		t.Fatalf("CreditOnlyCheckout: %v", err)
	}

	bal, err := s.GetCreditBalanceMicroOMR(ctx, cust.ID)
	if err != nil {
		t.Fatalf("balance: %v", err)
	}
	if bal != 500000 {
		t.Errorf("balance after 10.500 from 11: got %d micro-OMR, want 500000 (0.500)", bal)
	}

	entries, err := s.ListCreditEntries(ctx, cust.ID, 10)
	if err != nil {
		t.Fatalf("list credit: %v", err)
	}
	var debit, grant *CreditEntry
	for i := range entries {
		switch entries[i].Reason {
		case "order-payment":
			debit = &entries[i]
		case "promo:ELEVEN":
			grant = &entries[i]
		}
	}
	if len(entries) != 2 || debit == nil || grant == nil {
		t.Fatalf("want one grant and one debit row, got %+v", entries)
	}
	if debit.AmountOMR != 0 || debit.AmountMicroOMR != -10500000 || debit.OrderID != order.ID {
		t.Errorf("debit row: got %+v, want amount_omr 0, amount_micro_omr -10500000, order_id %s", *debit, order.ID)
	}
	if grant.AmountOMR != 11 || grant.AmountMicroOMR != 0 {
		t.Errorf("grant row: got %+v, want amount_omr 11, amount_micro_omr 0", *grant)
	}
}

// grantCredit writes a whole-unit credit row, as an admin top-up does.
func grantCredit(t *testing.T, db *sql.DB, customerID string, omr int) {
	t.Helper()
	if _, err := db.ExecContext(context.Background(),
		`INSERT INTO credit_ledger (customer_id, amount_omr, reason) VALUES ($1, $2, 'test-top-up')`,
		customerID, omr); err != nil {
		t.Fatalf("grant credit: %v", err)
	}
}

// countRows runs a COUNT(*) query with the given arguments.
func countRows(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatalf("count %q: %v", query, err)
	}
	return n
}

// assertWalletInvariant holds after every checkout, refused or paid: the
// balance is never below zero, the customer has a voucher credit row exactly
// when it has the voucher's redemption row, and the voucher's counter equals
// its redemption rows.
func assertWalletInvariant(t *testing.T, s *Store, db *sql.DB, customerID, code string) {
	t.Helper()
	bal, err := s.GetCreditBalanceMicroOMR(context.Background(), customerID)
	if err != nil {
		t.Fatalf("balance: %v", err)
	}
	if bal < 0 {
		t.Errorf("balance below zero: %d micro-OMR", bal)
	}
	credits := countRows(t, db, `SELECT COUNT(*) FROM credit_ledger WHERE customer_id = $1 AND reason = $2`, customerID, "promo:"+code)
	redeemed := countRows(t, db, `SELECT COUNT(*) FROM promo_redemptions WHERE customer_id = $1 AND code = $2`, customerID, code)
	if credits != redeemed {
		t.Errorf("voucher %s: %d credit rows but %d redemption rows", code, credits, redeemed)
	}
	p, err := s.GetPromoCode(context.Background(), code)
	if err != nil {
		t.Fatalf("get promo %s: %v", code, err)
	}
	if all := countRows(t, db, `SELECT COUNT(*) FROM promo_redemptions WHERE code = $1`, code); p.TimesRedeemed != all {
		t.Errorf("voucher %s: times_redeemed %d but %d redemption rows", code, p.TimesRedeemed, all)
	}
}

// TestCreditOnlyCheckout_ShortWithVoucher_RollsBackRedemption: a wallet of
// 1.000 and a voucher of 10.000 do not pay an XL checkout of 13.990. The
// checkout returns the exact shortfall, 2.990, and the one transaction rolls
// back: no order, no debit, the voucher not redeemed, the balance still 1.000.
// The voucher stays usable: after a top-up the same checkout with the same
// voucher is paid.
func TestCreditOnlyCheckout_ShortWithVoucher_RollsBackRedemption(t *testing.T) {
	// integration: real Postgres via BILLING_TEST_PG_URL
	s, db, cleanup := freshSchema(t)
	defer cleanup()

	ctx := context.Background()
	cust := mkCustomer(t, s, "theta")
	mkPromo(t, s, "TENOFF", 10, 1)
	grantCredit(t, db, cust.ID, 1)

	xl := func() *Order {
		return &Order{CustomerID: cust.ID, TenantID: cust.TenantID, PlanID: "xl",
			AmountBaisa: 13990, Status: "completed", PriceSource: "offer:0", PromoCode: "TENOFF"}
	}
	_, err := s.CreditOnlyCheckout(ctx, xl(), nil)
	var short *InsufficientCreditError
	if !errors.As(err, &short) || short.MissingMicro != 2990000 {
		t.Fatalf("want *InsufficientCreditError missing 2990000 (2.990), got %v", err)
	}
	assertWalletInvariant(t, s, db, cust.ID, "TENOFF")
	if bal, _ := s.GetCreditBalanceMicroOMR(ctx, cust.ID); bal != 1000000 {
		t.Errorf("balance after the refused checkout: got %d, want 1000000 (1.000)", bal)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM promo_redemptions WHERE code = 'TENOFF'`); n != 0 {
		t.Errorf("voucher redeemed by a refused checkout: %d redemption rows", n)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM orders WHERE customer_id = $1`, cust.ID); n != 0 {
		t.Errorf("refused checkout wrote %d orders", n)
	}

	grantCredit(t, db, cust.ID, 3)
	after, err := s.CreditOnlyCheckout(ctx, xl(), nil)
	if err != nil {
		t.Fatalf("checkout after top-up, same voucher: %v", err)
	}
	if after != 10000 {
		t.Errorf("balance after: got %d, want 10000 (4.000 + 10.000 - 13.990)", after)
	}
	assertWalletInvariant(t, s, db, cust.ID, "TENOFF")
}

// TestCreditOnlyCheckout_EnoughWithVoucher_OneOrderOneDebit: with enough
// credit the same checkout writes one order and one exact debit, and redeems
// the voucher once; the balance returned is the balance in the database.
func TestCreditOnlyCheckout_EnoughWithVoucher_OneOrderOneDebit(t *testing.T) {
	// integration: real Postgres via BILLING_TEST_PG_URL
	s, db, cleanup := freshSchema(t)
	defer cleanup()

	ctx := context.Background()
	cust := mkCustomer(t, s, "iota")
	mkPromo(t, s, "TENOFF", 10, 1)
	grantCredit(t, db, cust.ID, 5)

	order := &Order{CustomerID: cust.ID, TenantID: cust.TenantID, PlanID: "xl",
		AmountBaisa: 13990, Status: "completed", PriceSource: "offer:0", PromoCode: "TENOFF"}
	after, err := s.CreditOnlyCheckout(ctx, order, nil)
	if err != nil {
		t.Fatalf("CreditOnlyCheckout: %v", err)
	}
	assertWalletInvariant(t, s, db, cust.ID, "TENOFF")
	if bal, _ := s.GetCreditBalanceMicroOMR(ctx, cust.ID); bal != 1010000 || after != bal {
		t.Errorf("balance: database %d, returned %d, want 1010000 (5.000 + 10.000 - 13.990)", bal, after)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM orders WHERE customer_id = $1`, cust.ID); n != 1 {
		t.Errorf("orders: got %d, want 1", n)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM credit_ledger WHERE customer_id = $1 AND reason = 'order-payment' AND order_id = $2 AND amount_micro_omr = -13990000`, cust.ID, order.ID); n != 1 {
		t.Errorf("debit rows of 13.990 against the order: got %d, want 1", n)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM promo_redemptions WHERE customer_id = $1 AND code = 'TENOFF'`, cust.ID); n != 1 {
		t.Errorf("redemptions: got %d, want 1", n)
	}
}

// TestCreditOnlyCheckout_TwoCheckoutsOneBalance_SecondShortUnderTheLock: a
// balance of 20.000 pays one checkout of 13.990, not two. Two checkouts of the
// same customer at once are judged one after the other under the customer
// lock: one is paid, the other is short by exactly 7.980, and the balance
// ends at 6.010, never below zero.
func TestCreditOnlyCheckout_TwoCheckoutsOneBalance_SecondShortUnderTheLock(t *testing.T) {
	// integration: real Postgres via BILLING_TEST_PG_URL
	s, db, cleanup := freshSchema(t)
	defer cleanup()

	ctx := context.Background()
	cust := mkCustomer(t, s, "kappa")
	grantCredit(t, db, cust.ID, 20)

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = s.CreditOnlyCheckout(ctx, &Order{CustomerID: cust.ID, TenantID: fmt.Sprintf("tenant-kappa-%d", i),
				PlanID: "xl", AmountBaisa: 13990, Status: "completed", PriceSource: "offer:0"}, nil)
		}(i)
	}
	wg.Wait()

	paid, short := 0, 0
	for _, err := range errs {
		var ic *InsufficientCreditError
		switch {
		case err == nil:
			paid++
		case errors.As(err, &ic) && ic.MissingMicro == 7980000:
			short++
		default:
			t.Errorf("unexpected checkout result: %v", err)
		}
	}
	if paid != 1 || short != 1 {
		t.Fatalf("want one paid and one short by 7980000, got paid %d short %d (%v)", paid, short, errs)
	}
	if bal, _ := s.GetCreditBalanceMicroOMR(ctx, cust.ID); bal != 6010000 {
		t.Errorf("balance: got %d, want 6010000 (20.000 - 13.990)", bal)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM orders WHERE customer_id = $1`, cust.ID); n != 1 {
		t.Errorf("orders: got %d, want 1", n)
	}
}

// contains is strings.Contains without the import, kept inline so this file
// stays minimal-deps.
func contains(haystack, needle string) bool {
	return len(haystack) >= len(needle) && (haystack == needle || indexOf(haystack, needle) >= 0)
}

func indexOf(s, substr string) int {
	for i := 0; i+len(substr) <= len(s); i++ {
		if s[i:i+len(substr)] == substr {
			return i
		}
	}
	return -1
}
