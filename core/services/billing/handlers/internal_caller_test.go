package handlers

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/services/shared/middleware"
)

// askPaid is the organizations service's question about the Organization id, as
// every route of billing serves it.
func askPaid(h *Handler, id, authorization string) (code int, body string) {
	r := httptest.NewRequest(http.MethodGet, InternalPrefix+"organizations/"+id+"/paid", nil)
	r.Header.Set("Authorization", authorization)
	w := httptest.NewRecorder()
	h.Routes().ServeHTTP(w, r)
	return w.Code, strings.TrimSpace(w.Body.String())
}

// Only the organizations service learns whether an Organization has paid.
// Nobody else gets as far as the orders: the handler has no store here.
func TestInternalPaid_OnlyForTheOrganizationsService(t *testing.T) {
	const good = "Bearer " + engineToken
	organizations := fakeReviewer{user: InternalCaller}
	for name, c := range map[string]struct {
		reviewer      fakeReviewer
		none          bool
		authorization string
		code          int
	}{
		"no token":                       {reviewer: organizations, code: 401},
		"not a bearer":                   {reviewer: organizations, authorization: "Basic " + engineToken, code: 401},
		"a token the cluster refuses":    {reviewer: organizations, authorization: "Bearer other", code: 401},
		"another account":                {reviewer: fakeReviewer{user: engineAccount}, authorization: good, code: 403},
		"the same name, elsewhere":       {reviewer: fakeReviewer{user: "system:serviceaccount:default:organizations"}, authorization: good, code: 403},
		"the review cannot be made":      {reviewer: fakeReviewer{err: errors.New("away")}, authorization: good, code: 502},
		"no review in this installation": {none: true, authorization: good, code: 401},
	} {
		t.Run(name, func(t *testing.T) {
			// The debit port's own check admits this token: it opens nothing here.
			h := &Handler{WalletReviewer: fakeReviewer{user: InternalCaller}, WalletCaller: InternalCaller}
			if !c.none {
				h.InternalReviewer = c.reviewer
			}
			if code, body := askPaid(h, "acme", c.authorization); code != c.code {
				t.Errorf("answer %d %s; want %d", code, body, c.code)
			}
		})
	}
}

// A signed-in superadmin is no service: the route stays closed.
func TestInternalPaid_ASessionOpensNothing(t *testing.T) {
	h := &Handler{InternalReviewer: fakeReviewer{user: InternalCaller}}
	r := httptest.NewRequest(http.MethodGet, InternalPrefix+"organizations/acme/paid", nil)
	r = r.WithContext(middleware.WithClaims(r.Context(), map[string]any{"sub": "admin", "role": "superadmin"}))
	w := httptest.NewRecorder()
	h.Routes().ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("answer %d %s; want 401", w.Code, w.Body)
	}
}

// The two clear answers on the real orders table, and an unreadable one, which
// is neither of them. An order that only waits for its payment is not paid.
func TestInternalPaid_Answers(t *testing.T) {
	h, db, orderID := pgWallet(t, 0)
	h.InternalReviewer = fakeReviewer{user: InternalCaller}
	want := func(id string, code int, says string) {
		t.Helper()
		if got, body := askPaid(h, id, "Bearer "+engineToken); got != code || says != "" && body != says {
			t.Errorf("%s: %d %s; want %d %s", id, got, body, code, says)
		}
	}
	want("acme", http.StatusOK, `{"organization_id":"acme","paid":false}`)
	want("unknown", http.StatusOK, `{"organization_id":"unknown","paid":false}`)
	if _, err := db.Exec(`UPDATE orders SET status = 'completed' WHERE id = $1`, orderID); err != nil {
		t.Fatal(err)
	}
	want("acme", http.StatusOK, `{"organization_id":"acme","paid":true}`)
	want("unknown", http.StatusOK, `{"organization_id":"unknown","paid":false}`)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	want("acme", http.StatusInternalServerError, "")
}
