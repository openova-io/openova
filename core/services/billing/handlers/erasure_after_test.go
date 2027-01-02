package handlers

// What an erased person's open session and the log of a voucher still say
// (BSS-641). The checkout needs BILLING_TEST_PG_URL, like metering_test.go.

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/openova-io/openova/core/services/billing/store"
)

type failingTransport struct{}

func (failingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("no route")
}

// A voucher mail that fails is logged by the voucher's code alone.
func TestIssueVoucher_TheLogOfAFailedMailNamesNoAddress(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	mock.ExpectQuery(`INSERT INTO promo_codes`).WillReturnRows(sqlmock.NewRows([]string{"currency"}).AddRow("OMR"))
	var log bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&log, nil)))
	defer slog.SetDefault(old)

	h := &Handler{Store: store.New(db), NotificationURL: "http://notification/send", NotificationClient: &http.Client{Transport: failingTransport{}}}
	w := httptest.NewRecorder()
	h.IssueVoucher(w, withSuperadmin(httptest.NewRequest(http.MethodPost, "/billing/vouchers/issue",
		strings.NewReader(`{"code":"FAILMAIL1234","credit_omr":10,"recipient_email":"Bob@example.test"}`))))
	h.emailDispatchWG.Wait()

	if w.Code != http.StatusOK || !strings.Contains(log.String(), "FAILMAIL1234") || !strings.Contains(log.String(), "no route") {
		t.Errorf("%d; the log does not say which mail failed and why: %s", w.Code, log.String())
	}
	if strings.Contains(strings.ToLower(log.String()), "bob") {
		t.Errorf("the log names the recipient: %s", log.String())
	}
}

// The session of an erased person is still open: its order and its question are
// refused in words, and no Organization is launched.
func TestCheckout_OfAnErasedPersonIsRefused(t *testing.T) {
	noCheckoutLimit(t)
	s := newKeyShop(t)
	ctx := context.Background()
	if err := s.h.Store.SetPurchaseRecordsKeepMonths(ctx, 12); err != nil {
		t.Fatal(err)
	}
	rep, err := s.h.Store.RequestErasure(ctx, s.user, "admin", store.ErasureDetails{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.h.Store.EraseCustomer(ctx, rep.ID); err != nil {
		t.Fatal(err)
	}
	for _, rec := range []*httptest.ResponseRecorder{s.post("late", xlFor("org-a")), s.post("late", question())} {
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "this account was erased") {
			t.Errorf("got %d (%s), want 409 and the reason", rec.Code, rec.Body)
		}
	}
	var rows int
	s.scan(&rows, `SELECT (SELECT count(*) FROM orders) + (SELECT count(*) FROM checkout_keys) + (SELECT count(*) FROM customers WHERE email <> '')`)
	if rows != 0 || s.launches.Load() != 0 {
		t.Errorf("%d rows and %d launches after the refusal", rows, s.launches.Load())
	}
}
