package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/fingate/internal/sandbox"
)

const cbpii = "/open-banking/v4.0/cbpii"

func cofCall(t *testing.T, f *fixture, p evParty, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := f.request(t, method, cbpii+path, p.tok, body)
	if p.uri != nil {
		req.TLS.PeerCertificates[0].URIs = []*url.URL{p.uri}
	}
	if body != "" {
		req.Header.Set(SignatureHeader, p.sign(body))
	}
	return f.serve(req)
}

func cofDebtor() map[string]any {
	return map[string]any{"SchemeName": "UK.OBIE.SortCodeAccountNumber", "Identification": "08080021325698", "Name": "Alice", "SecondaryIdentification": "roll-1"}
}

func cofTerms(t *testing.T, now time.Time, edit func(data, debtor map[string]any)) string {
	t.Helper()
	d := cofDebtor()
	data := map[string]any{"DebtorAccount": d, "ExpirationDateTime": now.Add(24 * time.Hour).Format(time.RFC3339Nano)}
	if edit != nil {
		edit(data, d)
	}
	return vrpJSON(t, map[string]any{"Data": data})
}

func cofConfirmBody(t *testing.T, id, amount, currency, reference string) string {
	t.Helper()
	return vrpJSON(t, map[string]any{"Data": map[string]any{"ConsentId": id, "Reference": reference,
		"InstructedAmount": map[string]any{"Amount": amount, "Currency": currency}}})
}

// cofCreate makes a funds confirmation consent of the party and, when account is set, authorises it for it.
func cofCreate(t *testing.T, f *fixture, p evParty, customer, account string) string {
	t.Helper()
	w := cofCall(t, f, p, http.MethodPost, "/funds-confirmation-consents", cofTerms(t, *f.now, nil))
	if w.Code != http.StatusCreated {
		t.Fatalf("create a funds confirmation consent: %d %s", w.Code, w.Body)
	}
	id := vrpField(t, w, "ConsentId")
	if account != "" {
		if _, err := f.store.Authorise(context.Background(), id, customer, []string{account}); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

// cofCustomer is the customer's token of the wallet, or of the other partner, for the consent id.
func cofCustomer(t *testing.T, f *fixture, of evParty, id string) evParty {
	t.Helper()
	claims := map[string]any{"scope": evScope, "openbanking_intent_id": id}
	if of.uri != nil {
		claims["client_id"] = evOther
	}
	return evParty{tok: mint(t, *f.now, claims), uri: of.uri, sign: of.sign}
}

func cofConfirm(t *testing.T, f *fixture, p evParty, id, amount string) *httptest.ResponseRecorder {
	t.Helper()
	return cofCall(t, f, cofCustomer(t, f, p, id), http.MethodPost, "/funds-confirmations", cofConfirmBody(t, id, amount, "GBP", "ref-1"))
}

// The answer says whether the consent's own account holds the amount, never its balance.
func TestCOFAnswersForTheConsentsAccountWithoutItsBalance(t *testing.T) {
	f, wallet, _ := newVRPOn(t, sandbox.New())
	alice := cofCreate(t, f, wallet, "cust-0001", debtor)
	bob := cofCreate(t, f, wallet, "cust-0002", "acc-0002-01")
	rows := []struct {
		name, id, amount string
		want             bool
	}{
		{"alice 2000.00", alice, "2000.00", true},
		{"alice 2443.20", alice, "2443.20", true},
		{"alice 2443.21", alice, "2443.21", false},
		{"bob 2000.00", bob, "2000.00", false},
		{"bob 1000.00", bob, "1000.00", true},
	}
	for _, r := range rows {
		w := cofConfirm(t, f, wallet, r.id, r.amount)
		var doc struct{ Data map[string]any }
		if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil || w.Code != http.StatusCreated {
			t.Fatalf("%s: %d %s", r.name, w.Code, w.Body)
		}
		if got, _ := doc.Data["FundsAvailable"].(bool); got != r.want || doc.Data["ConsentId"] != r.id || len(doc.Data) != 6 {
			t.Errorf("%s: %s, want available %v in 6 fields", r.name, w.Body, r.want)
		}
		for _, balance := range []string{"2443.2", "1284.01"} {
			if strings.Contains(w.Body.String(), balance) && !strings.Contains(r.amount, balance) {
				t.Errorf("%s: the answer shows a balance: %s", r.name, w.Body)
			}
		}
	}
}

// Every operation answers a consent of another partner, and a consent of another kind, byte for
// byte as it answers an identifier that names nothing.
func TestCOFAnotherClientOrFamilyAnswersAsUnknown(t *testing.T) {
	f, wallet, other := newVRPOn(t, sandbox.New())
	theirs := cofCreate(t, f, other, "cust-0002", "acc-0002-01")
	family := vrpCreate(t, f, wallet, "key-family", vrpTerms(t, *f.now, nil), "cust-0001", debtor)
	for _, id := range []string{theirs, family} {
		unknown := vrpUnknown(id)
		for _, method := range []string{http.MethodGet, http.MethodDelete} {
			vrpAsUnknown(t, method+" "+id, cofCall(t, f, wallet, method, "/funds-confirmation-consents/"+id, ""),
				cofCall(t, f, wallet, method, "/funds-confirmation-consents/"+unknown, ""), id, unknown)
		}
		vrpAsUnknown(t, "confirm "+id, cofConfirm(t, f, wallet, id, "1.00"), cofConfirm(t, f, wallet, unknown, "1.00"), id, unknown)
	}
	if w := cofConfirm(t, f, other, theirs, "1.00"); w.Code != http.StatusCreated {
		t.Errorf("the other partner's consent after the calls: %d %s", w.Code, w.Body)
	}
	if s := vrpStatus(t, f, wallet, family); s != "AUTH" {
		t.Errorf("the VRP consent became %q", s)
	}
}

func TestCOFConsentTermsRefusedInOrder(t *testing.T) {
	f, wallet, _ := newVRPOn(t, sandbox.New())
	now := *f.now
	at := func(d time.Duration) string { return now.Add(d).Format(time.RFC3339Nano) }
	rows := []struct {
		name string
		edit func(data, debtor map[string]any)
		code int
		want string
	}{
		{"no scheme before no account", func(_, d map[string]any) { d["SchemeName"] = ""; d["Identification"] = "" }, http.StatusBadRequest, "is not a scheme"},
		{"a scheme of 41 characters", func(_, d map[string]any) { d["SchemeName"] = strings.Repeat("s", 41) }, http.StatusBadRequest, "is not a scheme"},
		{"no account before the expiry", func(data, d map[string]any) { d["Identification"] = ""; data["ExpirationDateTime"] = at(0) }, http.StatusBadRequest, "is not an account"},
		{"an account of 257 characters", func(_, d map[string]any) { d["Identification"] = strings.Repeat("1", 257) }, http.StatusBadRequest, "is not an account"},
		{"expiring now", func(data, _ map[string]any) { data["ExpirationDateTime"] = at(0) }, http.StatusBadRequest, "is not in the future"},
		{"expiring a second after now", func(data, _ map[string]any) { data["ExpirationDateTime"] = at(time.Second) }, http.StatusCreated, ""},
		{"the longest scheme and account", func(_, d map[string]any) {
			d["SchemeName"] = strings.Repeat("s", 40)
			d["Identification"] = strings.Repeat("1", 256)
		}, http.StatusCreated, ""},
		{"no ExpirationDateTime", func(data, _ map[string]any) { delete(data, "ExpirationDateTime") }, http.StatusCreated, ""},
		{"no Name", func(_, d map[string]any) { delete(d, "Name") }, http.StatusCreated, ""},
		{"no SecondaryIdentification", func(_, d map[string]any) { delete(d, "SecondaryIdentification") }, http.StatusCreated, ""},
	}
	for _, r := range rows {
		w := cofCall(t, f, wallet, http.MethodPost, "/funds-confirmation-consents", cofTerms(t, now, r.edit))
		vrpWant(t, r.name, w, r.code, r.want)
		if r.code != http.StatusCreated {
			continue
		}
		id := vrpField(t, w, "ConsentId")
		vrpWant(t, r.name+": read", cofCall(t, f, wallet, http.MethodGet, "/funds-confirmation-consents/"+id, ""), http.StatusOK, id)
		if _, err := f.store.Authorise(context.Background(), id, "cust-0001", []string{debtor}); err != nil {
			t.Fatal(err)
		}
		vrpWant(t, r.name+": confirm", cofConfirm(t, f, wallet, id, "1.00"), http.StatusCreated, id)
	}
}

func TestCOFConfirmationRefusedInOrder(t *testing.T) {
	f, wallet, _ := newVRPOn(t, sandbox.New())
	id := cofCreate(t, f, wallet, "cust-0001", debtor)
	waiting := cofCreate(t, f, wallet, "", "")
	rows := []struct {
		name, token, consent, amount, currency, reference string
		code                                              int
		want                                              string
	}{
		{"another consent before the amount", id, waiting, "x", "GBP", "", http.StatusBadRequest, "is not the consent"},
		{"amount before reference", id, id, "x", "GBP", "", http.StatusBadRequest, "is not an amount and a currency"},
		{"currency before reference", id, id, "1.00", "gb", "", http.StatusBadRequest, "is not an amount and a currency"},
		{"no reference", id, id, "1.00", "GBP", "", http.StatusBadRequest, "is not a reference"},
		{"a reference of 36 characters", id, id, "1.00", "GBP", strings.Repeat("r", 36), http.StatusBadRequest, "is not a reference"},
		{"a reference of 35 characters", id, id, "1.00", "GBP", strings.Repeat("r", 35), http.StatusCreated, ""},
		{"an awaiting consent", waiting, waiting, "1.00", "GBP", "ref-1", http.StatusForbidden, ""},
	}
	for _, r := range rows {
		w := cofCall(t, f, cofCustomer(t, f, wallet, r.token), http.MethodPost, "/funds-confirmations", cofConfirmBody(t, r.consent, r.amount, r.currency, r.reference))
		vrpWant(t, r.name, w, r.code, r.want)
	}
}

func TestCOFConsentLifecycle(t *testing.T) {
	f, wallet, _ := newVRPOn(t, sandbox.New())
	id := cofCreate(t, f, wallet, "cust-0001", debtor)
	path := "/funds-confirmation-consents/" + id
	vrpWant(t, "read", cofCall(t, f, wallet, http.MethodGet, path, ""), http.StatusOK, id)
	if w := cofCall(t, f, wallet, http.MethodDelete, path, ""); w.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	vrpWant(t, "read a deleted consent", cofCall(t, f, wallet, http.MethodGet, path, ""), http.StatusOK, id)
	vrpWant(t, "delete again", cofCall(t, f, wallet, http.MethodDelete, path, ""), http.StatusBadRequest, "cannot be deleted")
	vrpWant(t, "confirm under a deleted consent", cofConfirm(t, f, wallet, id, "1.00"), http.StatusForbidden, "")
}

// Without its store or ledger the server answers that the operations are not configured, unsigned.
func TestCOFWithoutStoreOrLedgerIsNotConfigured(t *testing.T) {
	for _, drop := range []string{"store", "ledger"} {
		f, wallet, _ := newVRPOn(t, sandbox.New())
		id := cofCreate(t, f, wallet, "cust-0001", debtor)
		switch drop {
		case "store":
			f.srv.cfg.Store = nil
		case "ledger":
			f.srv.cfg.Ledger = nil
		}
		calls := map[string]*httptest.ResponseRecorder{
			"create":  cofCall(t, f, wallet, http.MethodPost, "/funds-confirmation-consents", cofTerms(t, *f.now, nil)),
			"read":    cofCall(t, f, wallet, http.MethodGet, "/funds-confirmation-consents/"+id, ""),
			"confirm": cofConfirm(t, f, wallet, id, "1.00"),
		}
		for name, w := range calls {
			if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "not configured") || w.Header().Get(SignatureHeader) != "" {
				t.Errorf("%s without its %s: %d %s", name, drop, w.Code, w.Body)
			}
		}
		vrpWant(t, fmt.Sprintf("no token without its %s", drop), cofCall(t, f, evParty{sign: wallet.sign}, http.MethodGet, "/funds-confirmation-consents/"+id, ""), http.StatusUnauthorized, "")
	}
}
