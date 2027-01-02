package handlers

// Tests for POST /billing/metering/record, the debit port (BSS-124).
//
// The sqlmock tests run everywhere: the caller check (401, 403, 502), the
// body rules (400) and the mapping of the store's answers (404, 409, 200).
// The Postgres tests prove the ledger itself — no row on a refusal, one row
// on a retry, and two concurrent debits that together exceed the balance
// giving one 200 and one 409. They need BILLING_TEST_PG_URL, which
// .github/workflows/test-billing-integration.yaml sets (a postgres service
// container), the same gate as store/voucher_integration_test.go.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/golang-jwt/jwt/v5"

	"github.com/openova-io/openova/core/services/billing/store"
	"github.com/openova-io/openova/core/services/shared/middleware"
)

const (
	testOrderID   = "7c1d2f0e-5a3b-4c6d-9e8f-0a1b2c3d4e5f"
	engineToken   = "engine-projected-token"
	engineAccount = DefaultWalletCaller
)

// fakeReviewer stands in for the TokenReview: it names the account of one
// known token, rejects every other token, or fails as the API call would.
type fakeReviewer struct {
	user string
	err  error
}

func (f fakeReviewer) Review(_ context.Context, token string) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	if token != engineToken {
		return "", fmt.Errorf("%w: unknown token", ErrTokenRejected)
	}
	return f.user, nil
}

func engineHandler(s *store.Store) *Handler {
	return &Handler{Store: s, WalletReviewer: fakeReviewer{user: engineAccount}, WalletCaller: engineAccount}
}

func debitBody(orderID string, micro int64, requestID string) string {
	return fmt.Sprintf(`{"order_id": %q, "amount_micro_omr": %d, "reason": "usage:chargeback:2026-12", "metadata": {"request_id": %q, "tenant_id": "ignored"}}`,
		orderID, micro, requestID)
}

func postDebit(t *testing.T, h *Handler, bearer, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/billing/metering/record", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		r.Header.Set("Authorization", "Bearer "+bearer)
	}
	w := httptest.NewRecorder()
	h.RecordMetering(w, r)
	return w
}

func wantStatusBody(t *testing.T, w *httptest.ResponseRecorder, status int, body string) {
	t.Helper()
	if w.Code != status || strings.TrimSpace(w.Body.String()) != body {
		t.Fatalf("got %d %s, want %d %s", w.Code, strings.TrimSpace(w.Body.String()), status, body)
	}
}

// The caller check runs before the body is read: no store is reached.
func TestRecordMetering_CallerCheck(t *testing.T) {
	cases := []struct {
		name   string
		h      *Handler
		bearer string
		status int
		body   string
	}{
		{"no bearer", engineHandler(nil), "", 401, `{"error":"unauthenticated"}`},
		{"token the review rejects", engineHandler(nil), "someone-else", 401, `{"error":"unauthenticated"}`},
		{"no reviewer wired", &Handler{WalletCaller: engineAccount}, engineToken, 401, `{"error":"unauthenticated"}`},
		{"valid token of another account", &Handler{WalletReviewer: fakeReviewer{user: "system:serviceaccount:org-services:auth"}, WalletCaller: engineAccount},
			engineToken, 403, `{"error":"forbidden"}`},
		{"review call failed", &Handler{WalletReviewer: fakeReviewer{err: errors.New("dial tcp: refused")}, WalletCaller: engineAccount},
			engineToken, 502, `{"error":"token-review-failed"}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			wantStatusBody(t, postDebit(t, c.h, c.bearer, debitBody(testOrderID, -1000, "req-1")), c.status, c.body)
		})
	}
}

// withSuperadmin attaches a superadmin JWT-claims context to a request — the
// same shape middleware.JWTAuth installs in production (vouchers_test.go uses
// it too).
func withSuperadmin(r *http.Request) *http.Request {
	return r.WithContext(middleware.WithClaims(r.Context(), jwt.MapClaims{"sub": "operator-1", "role": "superadmin"}))
}

// The session check is no second way in: a superadmin session without the
// engine's token is refused.
func TestRecordMetering_SuperadminSessionRefused(t *testing.T) {
	h := engineHandler(nil)
	r := withSuperadmin(httptest.NewRequest(http.MethodPost, "/billing/metering/record", strings.NewReader(debitBody(testOrderID, -1000, "req-1"))))
	r.Header.Set("Authorization", "Bearer a-session-jwt")
	w := httptest.NewRecorder()
	h.RecordMetering(w, r)
	wantStatusBody(t, w, 401, `{"error":"unauthenticated"}`)
}

func TestRecordMetering_BodyRules(t *testing.T) {
	cases := []struct{ name, body, msg string }{
		{"malformed JSON", `{not json`, "invalid JSON body"},
		{"no request_id", debitBody(testOrderID, -1000, ""), "metadata.request_id is required for idempotency"},
		{"customer_id in place of order_id", `{"customer_id": "user-uuid-1", "amount_micro_omr": -1000, "reason": "r", "metadata": {"request_id": "req-1"}}`,
			"order_id is required"},
		{"no reason", `{"order_id": "` + testOrderID + `", "amount_micro_omr": -1000, "metadata": {"request_id": "req-1"}}`, "reason is required"},
		{"zero amount", debitBody(testOrderID, 0, "req-1"), "amount must be negative (usage spend); top-ups go through /billing/checkout"},
		{"positive amount", debitBody(testOrderID, 100, "req-1"), "amount must be negative (usage spend); top-ups go through /billing/checkout"},
		{"amount_omr only", `{"order_id": "` + testOrderID + `", "amount_omr": -1.5, "reason": "r", "metadata": {"request_id": "req-1"}}`,
			"amount must be negative (usage spend); top-ups go through /billing/checkout"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			want, _ := json.Marshal(map[string]string{"error": c.msg})
			wantStatusBody(t, postDebit(t, engineHandler(nil), engineToken, c.body), 400, string(want))
		})
	}
}

// sqlmock collapses every run of white space to one space before it matches,
// so qLock is the whole locking statement up to its end: deleting the row
// lock clause fails every test that expects it. qSeen requires the lookup to
// be scoped to the customer.
var (
	qLock    = regexp.QuoteMeta("SELECT c.id FROM orders o JOIN customers c ON c.id = o.customer_id WHERE o.id = $1 FOR UPDATE OF c") + "$"
	qBalance = regexp.QuoteMeta("SELECT COALESCE(CAST(SUM(amount_omr) AS BIGINT) * 1000000")
	qSeen    = "^" + regexp.QuoteMeta("SELECT id FROM credit_ledger WHERE external_ref = $1 AND customer_id = $2") + "$"
	qInsert  = regexp.QuoteMeta("INSERT INTO credit_ledger (customer_id, amount_omr, amount_micro_omr, reason, order_id, external_ref)")
)

func mockHandler(t *testing.T) (*Handler, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return engineHandler(store.New(db)), mock
}

func TestRecordMetering_UnknownOrder404(t *testing.T) {
	h, mock := mockHandler(t)
	mock.ExpectBegin()
	mock.ExpectQuery(qLock).WithArgs(testOrderID).WillReturnError(sql.ErrNoRows)
	mock.ExpectRollback()
	wantStatusBody(t, postDebit(t, h, engineToken, debitBody(testOrderID, -1000, "req-1")), 404, `{"error":"unknown-order"}`)
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// An identifier that is not a UUID names no order; Postgres is not asked.
func TestRecordMetering_NonUUIDOrder404(t *testing.T) {
	h, mock := mockHandler(t)
	wantStatusBody(t, postDebit(t, h, engineToken, debitBody("acme", -1000, "req-1")), 404, `{"error":"unknown-order"}`)
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Balance 3.000000, debit 4.490000: 409 with the balance, no INSERT, rolled back.
func TestRecordMetering_InsufficientFunds409(t *testing.T) {
	h, mock := mockHandler(t)
	mock.ExpectBegin()
	mock.ExpectQuery(qLock).WithArgs(testOrderID).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("cust-1"))
	mock.ExpectQuery(qBalance).WithArgs("cust-1", "OMR").WillReturnRows(sqlmock.NewRows([]string{"sum"}).AddRow(int64(3000000)))
	mock.ExpectQuery(qSeen).WithArgs("req-1", "cust-1").WillReturnError(sql.ErrNoRows)
	mock.ExpectRollback()
	wantStatusBody(t, postDebit(t, h, engineToken, debitBody(testOrderID, -4490000, "req-1")), 409,
		`{"error":"insufficient-funds","balance_micro_omr":3000000}`)
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Balance 18.990000, debit 4.490000: one row for the order, 14.500000 left.
func TestRecordMetering_Debit200(t *testing.T) {
	h, mock := mockHandler(t)
	mock.ExpectBegin()
	mock.ExpectQuery(qLock).WithArgs(testOrderID).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("cust-1"))
	mock.ExpectQuery(qBalance).WithArgs("cust-1", "OMR").WillReturnRows(sqlmock.NewRows([]string{"sum"}).AddRow(int64(18990000)))
	mock.ExpectQuery(qSeen).WithArgs("req-1", "cust-1").WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery(qInsert).WithArgs("cust-1", int64(-4490000), "usage:chargeback:2026-12", testOrderID, "req-1").
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("ledger-1"))
	mock.ExpectCommit()
	wantStatusBody(t, postDebit(t, h, engineToken, debitBody(testOrderID, -4490000, "req-1")), 200,
		`{"ledger_entry_id":"ledger-1","balance_after_omr":14,"balance_after_micro_omr":14500000,"duplicate":false}`)
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A request_id seen before: 200 duplicate, the existing row, no INSERT, even
// though the balance would not cover the amount again.
func TestRecordMetering_Duplicate200(t *testing.T) {
	h, mock := mockHandler(t)
	mock.ExpectBegin()
	mock.ExpectQuery(qLock).WithArgs(testOrderID).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("cust-1"))
	mock.ExpectQuery(qBalance).WithArgs("cust-1", "OMR").WillReturnRows(sqlmock.NewRows([]string{"sum"}).AddRow(int64(14500000)))
	mock.ExpectQuery(qSeen).WithArgs("req-1", "cust-1").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("ledger-1"))
	mock.ExpectRollback()
	wantStatusBody(t, postDebit(t, h, engineToken, debitBody(testOrderID, -20000000, "req-1")), 200,
		`{"ledger_entry_id":"ledger-1","balance_after_omr":14,"balance_after_micro_omr":14500000,"duplicate":true}`)
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Two customers share a request_id. The first is debited. The second
// customer's lookup asks for its own rows only, so the first customer's row is
// not its duplicate; its insert then conflicts on the unique index over
// external_ref alone and writes no row. The answer is 409 request-id-conflict:
// rolled back, so the second wallet is not debited, and neither the first
// customer nor its ledger id is named.
func TestDebitWallet_RequestIDOfAnotherCustomer(t *testing.T) {
	const orderB = "8d2e3f1a-6b4c-4d7e-8f9a-1b2c3d4e5f60"
	h, mock := mockHandler(t)
	mock.ExpectBegin()
	mock.ExpectQuery(qLock).WithArgs(testOrderID).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("cust-1"))
	mock.ExpectQuery(qBalance).WithArgs("cust-1", "OMR").WillReturnRows(sqlmock.NewRows([]string{"sum"}).AddRow(int64(10000000)))
	mock.ExpectQuery(qSeen).WithArgs("req-1", "cust-1").WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery(qInsert).WithArgs("cust-1", int64(-1000000), "usage:chargeback:2026-12", testOrderID, "req-1").
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("ledger-1"))
	mock.ExpectCommit()
	mock.ExpectBegin()
	mock.ExpectQuery(qLock).WithArgs(orderB).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("cust-2"))
	mock.ExpectQuery(qBalance).WithArgs("cust-2", "OMR").WillReturnRows(sqlmock.NewRows([]string{"sum"}).AddRow(int64(10000000)))
	mock.ExpectQuery(qSeen).WithArgs("req-1", "cust-2").WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery(qInsert).WithArgs("cust-2", int64(-1000000), "usage:chargeback:2026-12", orderB, "req-1").
		WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery(qSeen).WithArgs("req-1", "cust-2").WillReturnError(sql.ErrNoRows)
	mock.ExpectRollback()
	wantStatusBody(t, postDebit(t, h, engineToken, debitBody(testOrderID, -1000000, "req-1")), 200,
		`{"ledger_entry_id":"ledger-1","balance_after_omr":9,"balance_after_micro_omr":9000000,"duplicate":false}`)
	wantStatusBody(t, postDebit(t, h, engineToken, debitBody(orderB, -1000000, "req-1")), 409,
		`{"error":"request-id-conflict"}`)
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// ---- Postgres ----

// pgWallet opens a fresh schema on BILLING_TEST_PG_URL, migrates it, and
// seeds one customer, one order of that customer and a credit of creditMicro.
func pgWallet(t *testing.T, creditMicro int64) (*Handler, *sql.DB, string) {
	t.Helper()
	base := os.Getenv("BILLING_TEST_PG_URL")
	if base == "" {
		t.Skip("BILLING_TEST_PG_URL not set — skipping Postgres test (CI provides it via postgres service container)")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	ctrl, err := sql.Open("postgres", base)
	if err != nil {
		t.Fatalf("open pg: %v", err)
	}
	defer func() { _ = ctrl.Close() }()
	schema := fmt.Sprintf("debit_it_%d", time.Now().UnixNano())
	if _, err := ctrl.ExecContext(ctx, fmt.Sprintf("CREATE SCHEMA %q", schema)); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	sep := "?"
	if strings.Contains(base, "?") {
		sep = "&"
	}
	db, err := sql.Open("postgres", fmt.Sprintf("%s%soptions=-c%%20search_path=%s", base, sep, schema))
	if err != nil {
		t.Fatalf("open scoped pg: %v", err)
	}
	t.Cleanup(func() {
		_ = db.Close()
		if c, err := sql.Open("postgres", base); err == nil {
			_, _ = c.ExecContext(context.Background(), fmt.Sprintf("DROP SCHEMA %q CASCADE", schema))
			_ = c.Close()
		}
	})
	s := store.New(db)
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return engineHandler(s), db, seedWallet(t, s, db, schema, creditMicro)
}

// seedWallet adds one customer, one order of that customer and a credit of
// creditMicro, and returns the order's id.
func seedWallet(t *testing.T, s *store.Store, db *sql.DB, name string, creditMicro int64) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cust := &store.Customer{UserID: "user-" + name, TenantID: "acme", Email: name + "@example.com"}
	if err := s.CreateCustomer(ctx, cust); err != nil {
		t.Fatalf("create customer: %v", err)
	}
	var orderID string
	if err := db.QueryRowContext(ctx,
		`INSERT INTO orders (customer_id, tenant_id, plan_id, amount_omr) VALUES ($1, 'acme', 'm', 0) RETURNING id`, cust.ID,
	).Scan(&orderID); err != nil {
		t.Fatalf("create order: %v", err)
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO credit_ledger (customer_id, amount_omr, amount_micro_omr, reason) VALUES ($1, 0, $2, 'test-credit')`, cust.ID, creditMicro,
	); err != nil {
		t.Fatalf("credit: %v", err)
	}
	return orderID
}

// debitRows counts the rows the debit port wrote for the order.
func debitRows(t *testing.T, db *sql.DB, orderID string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM credit_ledger WHERE order_id = $1`, orderID).Scan(&n); err != nil {
		t.Fatalf("count rows: %v", err)
	}
	return n
}

func TestDebitPortPG_UnknownOrder404(t *testing.T) {
	h, db, orderID := pgWallet(t, 10000000)
	wantStatusBody(t, postDebit(t, h, engineToken, debitBody(testOrderID, -1000, "req-unknown")), 404, `{"error":"unknown-order"}`)
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM credit_ledger WHERE external_ref = 'req-unknown'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("rows for the refused request: %d (%v), want 0", n, err)
	}
	if got := debitRows(t, db, orderID); got != 0 {
		t.Fatalf("rows for the seeded order: %d, want 0", got)
	}
}

func TestDebitPortPG_InsufficientFunds409NoRow(t *testing.T) {
	h, db, orderID := pgWallet(t, 3000000)
	wantStatusBody(t, postDebit(t, h, engineToken, debitBody(orderID, -4490000, "req-short")), 409,
		`{"error":"insufficient-funds","balance_micro_omr":3000000}`)
	if got := debitRows(t, db, orderID); got != 0 {
		t.Fatalf("rows after a refused debit: %d, want 0", got)
	}
	// The exact balance is covered: the wallet may reach zero, not below.
	exact := postDebit(t, h, engineToken, debitBody(orderID, -3000000, "req-exact"))
	wantStatusBody(t, exact, 200,
		`{"ledger_entry_id":"`+ledgerID(t, db, "req-exact")+`","balance_after_omr":0,"balance_after_micro_omr":0,"duplicate":false}`)
}

func TestDebitPortPG_Duplicate200OneRow(t *testing.T) {
	h, db, orderID := pgWallet(t, 18990000)
	first := postDebit(t, h, engineToken, debitBody(orderID, -4490000, "stmt-1"))
	id := ledgerID(t, db, "stmt-1")
	wantStatusBody(t, first, 200, `{"ledger_entry_id":"`+id+`","balance_after_omr":14,"balance_after_micro_omr":14500000,"duplicate":false}`)
	wantStatusBody(t, postDebit(t, h, engineToken, debitBody(orderID, -4490000, "stmt-1")), 200,
		`{"ledger_entry_id":"`+id+`","balance_after_omr":14,"balance_after_micro_omr":14500000,"duplicate":true}`)
	if got := debitRows(t, db, orderID); got != 1 {
		t.Fatalf("rows after a retried debit: %d, want 1", got)
	}
}

// Two customers share a request_id. The first is debited once and its retry
// is its duplicate. The second is not answered with the first's row: the
// unique index credit_ledger_external_ref_uniq is on external_ref alone (a
// request id is unique across the Sovereign), so the second gets no row with
// that key; it is refused with 409 request-id-conflict, its balance unchanged.
func TestDebitPortPG_RequestIDSharedByTwoCustomers(t *testing.T) {
	h, db, orderA := pgWallet(t, 10000000)
	orderB := seedWallet(t, h.Store, db, "second-"+orderA, 10000000)
	first := postDebit(t, h, engineToken, debitBody(orderA, -1000000, "stmt-shared"))
	idA := ledgerID(t, db, "stmt-shared")
	wantStatusBody(t, first, 200, `{"ledger_entry_id":"`+idA+`","balance_after_omr":9,"balance_after_micro_omr":9000000,"duplicate":false}`)
	second := postDebit(t, h, engineToken, debitBody(orderB, -1000000, "stmt-shared"))
	if strings.Contains(second.Body.String(), idA) {
		t.Fatalf("the second customer was answered with the first customer's row: %s", second.Body.String())
	}
	wantStatusBody(t, second, 409, `{"error":"request-id-conflict"}`)
	wantStatusBody(t, postDebit(t, h, engineToken, debitBody(orderA, -1000000, "stmt-shared")), 200,
		`{"ledger_entry_id":"`+idA+`","balance_after_omr":9,"balance_after_micro_omr":9000000,"duplicate":true}`)
	if a, b := debitRows(t, db, orderA), debitRows(t, db, orderB); a != 1 || b != 0 {
		t.Fatalf("rows: first customer %d, second customer %d, want 1 and 0", a, b)
	}
	bal, err := h.Store.GetCreditBalanceMicroOMR(context.Background(), customerOf(t, db, orderB))
	if err != nil || bal != 10000000 {
		t.Fatalf("second customer's balance %d (%v), want 10000000", bal, err)
	}
}

// Two debits of 6.000000 against 10.000000 at the same moment: one 200 and one
// 409, one row, 4.000000 left. "The same moment" is made certain: the test
// holds a SHARE lock on credit_ledger (reads go on, inserts wait) until both
// debits wait on a lock, then releases it. A port without the row lock has
// by then read 10 in both requests and writes both rows, so it fails here.
func TestDebitPortPG_ConcurrentDebitsOne200One409(t *testing.T) {
	h, db, orderID := pgWallet(t, 10000000)
	ctx := context.Background()
	hold, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = hold.Rollback() }()
	if _, err := hold.ExecContext(ctx, `LOCK TABLE credit_ledger IN SHARE MODE`); err != nil {
		t.Fatalf("lock credit_ledger: %v", err)
	}
	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i] = postDebit(t, h, engineToken, debitBody(orderID, -6000000, fmt.Sprintf("stmt-%d", i))).Code
		}(i)
	}
	waitForDebitsOnALock(t, db, 2)
	if err := hold.Rollback(); err != nil {
		t.Fatalf("release credit_ledger: %v", err)
	}
	wg.Wait()
	oneEach := (codes[0] == 200 && codes[1] == 409) || (codes[0] == 409 && codes[1] == 200)
	if !oneEach {
		t.Fatalf("statuses %v, want one 200 and one 409", codes)
	}
	if got := debitRows(t, db, orderID); got != 1 {
		t.Fatalf("rows %d, want 1", got)
	}
	bal, err := h.Store.GetCreditBalanceMicroOMR(ctx, customerOf(t, db, orderID))
	if err != nil || bal != 4000000 {
		t.Fatalf("balance %d (%v), want 4000000", bal, err)
	}
}

// waitForDebitsOnALock returns once want sessions of this database wait on a
// lock inside DebitWallet (its row lock or its insert), and fails after 10 s.
func waitForDebitsOnALock(t *testing.T, db *sql.DB, want int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var n int
		if err := db.QueryRow(`SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND pid <> pg_backend_pid() AND wait_event_type = 'Lock'
			  AND (query LIKE '%FOR UPDATE OF c%' OR query LIKE '%order_id, external_ref)%')`).Scan(&n); err != nil {
			t.Fatalf("read pg_stat_activity: %v", err)
		}
		if n >= want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d debits wait on a lock after 10 s, want %d", n, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func ledgerID(t *testing.T, db *sql.DB, requestID string) string {
	t.Helper()
	var id string
	if err := db.QueryRow(`SELECT id FROM credit_ledger WHERE external_ref = $1`, requestID).Scan(&id); err != nil {
		t.Fatalf("ledger row of %s: %v", requestID, err)
	}
	return id
}

func customerOf(t *testing.T, db *sql.DB, orderID string) string {
	t.Helper()
	var id string
	if err := db.QueryRow(`SELECT customer_id FROM orders WHERE id = $1`, orderID).Scan(&id); err != nil {
		t.Fatalf("customer of %s: %v", orderID, err)
	}
	return id
}
