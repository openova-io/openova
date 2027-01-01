package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/openova-io/openova/core/services/billing/packages"
	"github.com/openova-io/openova/core/services/billing/store"
)

// The checkout asks the tenant service whether the address of the order can be
// made, before it reads the customer or takes any money (BSS-604).

// ownedBy is the tenant service of an Organization that userID owns: it answers
// the member list like the real one, and everything else with next. A checkout
// that asks who owns the Organization is then judged by what these tests are
// about, not by the missing answer.
func ownedBy(userID string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/members") {
			_, _ = w.Write([]byte(`[{"user_id":"` + userID + `","role":"owner"}]`))
			return
		}
		next(w, r)
	}
}

func TestCheckout_StopsBeforeThePaymentWhenTheAddressCannotBeMade(t *testing.T) {
	const reason = `Addresses under \"works.example\" cannot be made here. Choose one of: homes.example.`
	for _, tc := range []struct {
		name       string
		answer     http.HandlerFunc
		wantStatus int
		wantText   []string
	}{
		{
			name: "the address is outside the pool",
			answer: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"subdomain":"acme","address_refusal":"` + reason + `"}`))
			},
			wantStatus: http.StatusUnprocessableEntity,
			wantText:   []string{"cannot be made here. Choose one of: homes.example.", "Nothing was charged."},
		},
		{
			name: "the order is paid",
			answer: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"subdomain":"acme","payment_refusal":"This order is already paid."}`))
			},
			wantStatus: http.StatusConflict,
			wantText:   []string{"This order is already paid. Nothing was charged now."},
		},
		{
			// Deleted in another tab since this one found it.
			name:       "the Organization does not exist any more",
			answer:     func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) },
			wantStatus: http.StatusConflict,
			wantText:   []string{"This Organization does not exist any more. Nothing was charged."},
		},
		{
			// Not the answer about an Organization: nothing could be set up.
			name:       "the answer says nothing",
			answer:     func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{}`)) },
			wantStatus: http.StatusServiceUnavailable,
			wantText:   []string{"could not be confirmed", "Nothing was charged."},
		},
		{
			name:       "the tenant service hangs up",
			answer:     func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) },
			wantStatus: http.StatusServiceUnavailable,
			wantText:   []string{"could not be confirmed", "Nothing was charged."},
		},
		{
			name: "the tenant service answers too late",
			answer: func(_ http.ResponseWriter, r *http.Request) {
				select {
				case <-r.Context().Done():
				case <-time.After(10 * time.Second):
				}
			},
			wantStatus: http.StatusServiceUnavailable,
			wantText:   []string{"could not be confirmed", "Nothing was charged."},
		},
		{
			name:       "the tenant service does not answer",
			answer:     func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) },
			wantStatus: http.StatusServiceUnavailable,
			wantText:   []string{"could not be confirmed", "Nothing was charged."},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			user := "user of: " + tc.name // of his own: the checkout counts the calls of a customer
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			tenant := httptest.NewServer(ownedBy(user, tc.answer))
			defer tenant.Close()
			bss := growBSS(t)
			defer bss.Close()
			h := &Handler{Store: store.New(db), TenantURL: tenant.URL, Packages: packages.NewClient(bss.URL, nil)}

			// No expectation is set: any statement to the store fails the request
			// with another status than the one wanted.
			rec := postCheckout(t, h, checkoutRequest{PlanID: "m", PackageSKU: "plan.m", TenantID: "org-a"}, user)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status %d, want %d; body %s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			for _, want := range tc.wantText {
				if !strings.Contains(rec.Body.String(), want) {
					t.Errorf("body %s, want it to say %q", rec.Body.String(), want)
				}
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Error(err)
			}
		})
	}
}

// TestMayBePaid_AlwaysAsks: a billing service that was given no address of the
// tenant service asks at the default one, as its owner check does; it never
// takes the payment unasked. The request is over already, so nothing is dialled.
func TestMayBePaid_AlwaysAsks(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rec := httptest.NewRecorder()
	if (&Handler{}).mayBePaid(rec, httptest.NewRequest(http.MethodPost, "/billing/checkout", nil).WithContext(ctx), &store.Order{TenantID: "org-a"}, "", nil) {
		t.Fatal("an order was let through to its payment without a question to the tenant service")
	}
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status %d, want 503; body %s", rec.Code, rec.Body.String())
	}
}

// TestMayBePaid_Passes: an order that waits for its payment, under a served
// address, goes on to the payment.
func TestMayBePaid_Passes(t *testing.T) {
	tenant := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"subdomain":"acme"}`))
	}))
	defer tenant.Close()
	rec := httptest.NewRecorder()
	h := &Handler{TenantURL: tenant.URL}
	if !h.mayBePaid(rec, httptest.NewRequest(http.MethodPost, "/billing/checkout", nil), &store.Order{TenantID: "org-a"}, "", nil) {
		t.Fatalf("the checkout was stopped: %d %s", rec.Code, rec.Body.String())
	}
}

// TestCheckout_NothingPaidWhenTheEventsAddressCannotBeRead: the tenant service
// answers whether the order may be paid and is gone when its address is read
// for the event. The event would be kept for good without the address, so
// nothing is charged and no transaction begins.
func TestCheckout_NothingPaidWhenTheEventsAddressCannotBeRead(t *testing.T) {
	const user = "user-address-lost"
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var asked atomic.Int32
	tenant := httptest.NewServer(ownedBy(user, func(w http.ResponseWriter, _ *http.Request) {
		if asked.Add(1) > 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"subdomain":"acme"}`))
	}))
	defer tenant.Close()
	h := &Handler{Store: store.New(db), TenantURL: tenant.URL, Packages: offerClient(t, readOfferTree(t))}
	expectCustomer(mock, user, "cust-a", "org-a")
	expectNoOrders(mock)

	rec := postCheckout(t, h, checkoutRequest{PlanID: "xl", TenantID: "org-a"}, user)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "Nothing was charged.") {
		t.Fatalf("status %d, want 503 and nothing charged; body %s", rec.Code, rec.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}
