package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/openova-io/openova/core/services/billing/store"
)

// GET /billing/balance reads the balance exactly: credit_micro is the exact
// balance, credit_baisa and credit_omr are it rounded down; each entry's
// amount is the row's whole units plus its micro-OMR amount, rounded down.
func TestGetBalance_ExactMicroAndRoundedDownViews(t *testing.T) {
	type entryView struct {
		AmountOMR   *int64 `json:"amount_omr"`
		AmountBaisa *int64 `json:"amount_baisa"`
		Reason      string `json:"reason"`
	}
	type balanceView struct {
		CreditOMR   *int64      `json:"credit_omr"`
		CreditBaisa *int64      `json:"credit_baisa"`
		CreditMicro *int64      `json:"credit_micro"`
		Entries     []entryView `json:"entries"`
	}
	for _, c := range []struct {
		name                      string
		micro, wantOMR, wantBaisa int64
	}{
		{"0.500 left after 10.500 from 11", 500000, 0, 500},
		{"whole units unchanged", 11000000, 11, 11000},
		{"below zero rounds down", -234, -1, -1},
	} {
		t.Run(c.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatalf("sqlmock: %v", err)
			}
			defer func() { _ = db.Close() }()
			h := &Handler{Store: store.New(db)}

			expectCustomer(mock, "user-bal", "cust-bal", "org-bal")
			mock.ExpectQuery(regexp.QuoteMeta(
				"SELECT currency, CAST(SUM(amount_omr) AS BIGINT) * 1000000",
			)).WithArgs("cust-bal").
				WillReturnRows(sqlmock.NewRows([]string{"currency", "balance"}).AddRow("OMR", c.micro).AddRow("USD", int64(7000000)))
			mock.ExpectQuery(regexp.QuoteMeta(
				"SELECT id, amount_omr, amount_micro_omr, currency, reason, COALESCE(order_id, ''), created_at",
			)).WithArgs("cust-bal", 20).
				WillReturnRows(sqlmock.NewRows([]string{"id", "amount_omr", "amount_micro_omr", "currency", "reason", "order_id", "created_at"}).
					AddRow("row-debit", 0, int64(-10500000), "OMR", "order-payment", "order-m", time.Now()).
					AddRow("row-grant", 11, int64(0), "OMR", "promo:ELEVEN", "", time.Now()))

			r := withCustomerClaims(httptest.NewRequest(http.MethodGet, "/billing/balance", nil), "user-bal", "ops@t99.omani.works")
			rec := httptest.NewRecorder()
			h.GetBalance(rec, r)
			if rec.Code != http.StatusOK {
				t.Fatalf("want 200, got %d (body=%s)", rec.Code, rec.Body.String())
			}
			var got balanceView
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatalf("decode: %v (%s)", err, rec.Body.String())
			}
			if got.CreditMicro == nil || *got.CreditMicro != c.micro {
				t.Errorf("credit_micro: got %s, want %d", rec.Body.String(), c.micro)
			}
			if got.CreditBaisa == nil || *got.CreditBaisa != c.wantBaisa {
				t.Errorf("credit_baisa: got %s, want %d", rec.Body.String(), c.wantBaisa)
			}
			if got.CreditOMR == nil || *got.CreditOMR != c.wantOMR {
				t.Errorf("credit_omr: got %s, want %d", rec.Body.String(), c.wantOMR)
			}
			if len(got.Entries) != 2 {
				t.Fatalf("entries: got %s, want 2 rows", rec.Body.String())
			}
			debit, grant := got.Entries[0], got.Entries[1]
			if debit.Reason != "order-payment" || debit.AmountBaisa == nil || *debit.AmountBaisa != -10500 ||
				debit.AmountOMR == nil || *debit.AmountOMR != -11 {
				t.Errorf("debit entry: got %s, want amount_baisa -10500, amount_omr -11", rec.Body.String())
			}
			if grant.Reason != "promo:ELEVEN" || grant.AmountBaisa == nil || *grant.AmountBaisa != 11000 ||
				grant.AmountOMR == nil || *grant.AmountOMR != 11 {
				t.Errorf("grant entry: got %s, want amount_baisa 11000, amount_omr 11", rec.Body.String())
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unexpected store interactions: %v", err)
			}
		})
	}
}
