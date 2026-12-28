package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/orgname"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// refusedAddress ends its right-to-left label in a digit: the check before the
// shared rule took it, the identity server never did.
const refusedAddress = "owner@\u0628\u0631\u064a\u062f1.example"

// oneOrder is the store of one order, with the compare and set of the real one.
type oneOrder struct {
	email, status string
	writes        int
}

func (o *oneOrder) CorrectOwnerEmail(_ context.Context, _, fromEmail, toEmail, fromStatus, toStatus string) (bool, error) {
	if o.email != fromEmail || o.status != fromStatus {
		return false, nil
	}
	o.email, o.status = toEmail, toStatus
	o.writes++
	return true, nil
}

func storedOrder(status, email string) *store.Tenant {
	return &store.Tenant{
		ID: "t-1", Slug: "acme", Subdomain: "acme", Name: "Acme", OwnerID: "u-1", OwnerEmail: email,
		PlanID: "m", OrderID: "o-1", Apps: []string{"wordpress"}, Status: status,
	}
}

var testSecret = []byte("test-only")

// sessionOf is what the auth service answers for the right code in the mailbox
// of address.
func sessionOf(secret []byte, address, typ string, ends time.Duration) *string {
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": "u-2", "email": address, "typ": typ, "exp": time.Now().Add(ends).Unix(),
	}).SignedString(secret)
	if err != nil {
		panic(err)
	}
	return &token
}

// correct sends body with the proof of the address in it.
func correct(h *Handler, orders ownerCorrector, role string, t *store.Tenant, body string) *httptest.ResponseRecorder {
	var update orgUpdate
	if err := json.Unmarshal([]byte(body), &update); err != nil {
		panic(err)
	}
	return correctWith(h, orders, role, t, body, sessionOf(testSecret, strings.ToLower(strings.TrimSpace(*update.OwnerEmail)), "session", time.Minute))
}

func correctWith(h *Handler, orders ownerCorrector, role string, t *store.Tenant, body string, proof *string) *httptest.ResponseRecorder {
	var update orgUpdate
	if err := json.Unmarshal([]byte(body), &update); err != nil {
		panic(err)
	}
	h.JWTSecret, update.OwnerEmailProof = testSecret, proof
	w := httptest.NewRecorder()
	h.correctOwner(context.Background(), w, orders, role, t, update)
	return w
}

func TestStoredOrder_WithARefusedAddressIsAnsweredWithTheSentence(t *testing.T) {
	for _, tc := range []struct {
		status, email string
		want          bool
	}{
		{statusPendingPayment, refusedAddress, true},
		{"provisioning", refusedAddress, true},
		{"failed", refusedAddress, true},
		{"active", refusedAddress, false},
		{"provisioning", "owner@acme.example", false},
		{"provisioning", "", false},
	} {
		answer, err := json.Marshal(newOrgView(storedOrder(tc.status, tc.email)))
		if err != nil {
			t.Fatal(err)
		}
		var got struct {
			Problem string `json:"owner_email_problem"`
		}
		if err := json.Unmarshal(answer, &got); err != nil {
			t.Fatal(err)
		}
		if (got.Problem != "") != tc.want {
			t.Errorf("%s %q: sentence %q, want one: %v", tc.status, tc.email, got.Problem, tc.want)
		}
		if tc.want && (!strings.Contains(got.Problem, tc.email) || !strings.Contains(got.Problem, "enter another address")) {
			t.Errorf("%s: the sentence names not the address and the way to correct it: %q", tc.status, got.Problem)
		}
	}
}

func TestCorrectOwner_SendsTheSameOrderAgainOnce(t *testing.T) {
	for _, status := range []string{"provisioning", "failed"} {
		p := &recordingProducer{}
		h := &Handler{Producer: p}
		orders := &oneOrder{email: refusedAddress, status: status}

		w := correct(h, orders, "owner", storedOrder(status, refusedAddress), `{"owner_email":" Owner@Acme.example "}`)
		if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "owner_email_problem") {
			t.Fatalf("%s: %d %s", status, w.Code, w.Body)
		}
		if orders.email != "owner@acme.example" || orders.status != "provisioning" {
			t.Errorf("%s: stored %+v", status, orders)
		}
		created := eventsByType(p.published, "tenant.created")
		if len(created) != 1 {
			t.Fatalf("%s: %d tenant.created events, want 1", status, len(created))
		}
		var sent events.TenantCreatedPayload
		if err := json.Unmarshal(created[0].Data, &sent); err != nil {
			t.Fatal(err)
		}
		if sent.OwnerEmail != "owner@acme.example" || sent.OrderID != "o-1" || !sent.Corrected {
			t.Errorf("%s: sent %+v", status, sent)
		}
		installs := eventsByType(p.published, "tenant.app_install_requested")
		if len(installs) != 1 || !strings.Contains(string(installs[0].Data), `"t-1:cart-corrected:wordpress"`) {
			t.Errorf("%s: installs %v", status, installs)
		}

		// A second correction that read the order before the first one won.
		w = correct(h, orders, "owner", storedOrder(status, refusedAddress), `{"owner_email":"other@acme.example"}`)
		if w.Code != http.StatusConflict || orders.email != "owner@acme.example" || len(eventsByType(p.published, "tenant.created")) != 1 {
			t.Errorf("%s: a second correction: %d, stored %q", status, w.Code, orders.email)
		}
	}
}

func TestCorrectOwner_AnOrderBeforeItsPaymentIsNotLaunched(t *testing.T) {
	p := &recordingProducer{}
	orders := &oneOrder{email: refusedAddress, status: statusPendingPayment}
	w := correct(&Handler{Producer: p}, orders, "owner", storedOrder(statusPendingPayment, refusedAddress), `{"owner_email":"owner@acme.example"}`)
	if w.Code != http.StatusOK || orders.status != statusPendingPayment || orders.email != "owner@acme.example" {
		t.Fatalf("%d %s, stored %+v", w.Code, w.Body, orders)
	}
	if len(p.published) != 0 {
		t.Errorf("an unpaid order was launched: %d events", len(p.published))
	}
}

func TestCorrectOwner_AnOrderThatCouldNotBeSentCanBeCorrectedAgain(t *testing.T) {
	orders := &oneOrder{email: refusedAddress, status: "failed"}
	w := correct(&Handler{Producer: &failingProducer{}}, orders, "owner", storedOrder("failed", refusedAddress), `{"owner_email":"owner@acme.example"}`)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if orders.email != refusedAddress || orders.status != "failed" {
		t.Errorf("stored %+v, want the order as before", orders)
	}
}

func TestCorrectOwner_Refusals(t *testing.T) {
	for name, tc := range map[string]struct {
		role, stored, status, body string
		code                       int
		says                       string
	}{
		"an admin":             {"admin", refusedAddress, "failed", `{"owner_email":"a@acme.example"}`, http.StatusForbidden, "owner role"},
		"another field":        {"owner", refusedAddress, "failed", `{"owner_email":"a@acme.example","name":"B"}`, http.StatusBadRequest, "alone"},
		"a refused address":    {"owner", refusedAddress, "failed", `{"owner_email":"` + refusedAddress + `"}`, http.StatusBadRequest, orgname.NotAnAddress},
		"no address":           {"owner", refusedAddress, "failed", `{"owner_email":""}`, http.StatusBadRequest, orgname.NotAnAddress},
		"a good address":       {"owner", "o@acme.example", "failed", `{"owner_email":"a@acme.example"}`, http.StatusConflict, "no correction"},
		"a finished order":     {"owner", refusedAddress, "active", `{"owner_email":"a@acme.example"}`, http.StatusConflict, "no correction"},
		"an order that closed": {"owner", refusedAddress, "deleting", `{"owner_email":"a@acme.example"}`, http.StatusConflict, "no correction"},
	} {
		p := &recordingProducer{}
		orders := &oneOrder{email: tc.stored, status: tc.status}
		w := correct(&Handler{Producer: p}, orders, tc.role, storedOrder(tc.status, tc.stored), tc.body)
		if w.Code != tc.code || !strings.Contains(w.Body.String(), tc.says) {
			t.Errorf("%s: %d %s, want %d with %q", name, w.Code, w.Body, tc.code, tc.says)
		}
		if orders.writes != 0 || len(p.published) != 0 {
			t.Errorf("%s: %d writes, %d events, want none", name, orders.writes, len(p.published))
		}
	}
}

// A typing error that is still a good address belongs to somebody else, and
// the change is final: without the proof of that mailbox nothing changes.
func TestCorrectOwner_OnlyAProvenMailboxGetsTheOrder(t *testing.T) {
	const address = "owner@acme.example"
	garbled := "not a token"
	for name, proof := range map[string]*string{
		"no proof":                         nil,
		"not a token":                      &garbled,
		"the proof of another address":     sessionOf(testSecret, "ovner@acme.example", "session", time.Minute),
		"the session of the refused one":   sessionOf(testSecret, refusedAddress, "session", time.Minute),
		"a personal access token":          sessionOf(testSecret, address, "pat", time.Minute),
		"a session that ended":             sessionOf(testSecret, address, "session", -time.Minute),
		"a session signed by someone else": sessionOf([]byte("other"), address, "session", time.Minute),
	} {
		for _, status := range []string{statusPendingPayment, "provisioning", "failed"} {
			p := &recordingProducer{}
			orders := &oneOrder{email: refusedAddress, status: status}
			w := correctWith(&Handler{Producer: p}, orders, "owner", storedOrder(status, refusedAddress), `{"owner_email":"`+address+`"}`, proof)
			if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), addressNotProven) {
				t.Errorf("%s, %s: %d %s", name, status, w.Code, w.Body)
			}
			if orders.writes != 0 || len(p.published) != 0 {
				t.Errorf("%s, %s: %d writes, %d events, want none", name, status, orders.writes, len(p.published))
			}
		}
	}
}
