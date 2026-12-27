package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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
			name:       "the tenant service does not answer",
			answer:     func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) },
			wantStatus: http.StatusServiceUnavailable,
			wantText:   []string{"could not be confirmed", "Nothing was charged."},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			tenant := httptest.NewServer(ownedBy("user-a", tc.answer))
			defer tenant.Close()
			bss := growBSS(t)
			defer bss.Close()
			prod := &capturingProducer{}
			h := &Handler{Store: store.New(db), Producer: prod, TenantURL: tenant.URL, Packages: packages.NewClient(bss.URL, nil)}

			// No expectation is set: any statement to the store fails the request
			// with another status than the one wanted.
			rec := postCheckout(t, h, checkoutRequest{PlanID: "m", PackageSKU: "plan.m", TenantID: "org-a"}, "user-a")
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

// TestMayBePaid_Passes: a served address and an Organization that was
// not ordered in the storefront go on to the payment.
func TestMayBePaid_Passes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer http.HandlerFunc
	}{
		{"a served address", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"subdomain":"acme"}`)) }},
		{"an Organization the tenant service does not hold", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tenant := httptest.NewServer(tc.answer)
			defer tenant.Close()
			rec := httptest.NewRecorder()
			h := &Handler{TenantURL: tenant.URL}
			if !h.mayBePaid(rec, httptest.NewRequest(http.MethodPost, "/billing/checkout", nil), "org-a") {
				t.Fatalf("the checkout was stopped: %d %s", rec.Code, rec.Body.String())
			}
		})
	}
}
