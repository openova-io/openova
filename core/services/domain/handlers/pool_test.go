package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/services/shared/orgpool"
)

// A free subdomain is registered only under a domain this installation serves
// (BSS-604); before, a fixed list decided. The Handler has no store, so a
// request that gets past the domain check panics at the store.

var testPool = orgpool.New("homes.example", "rest.example")

func registerUnder(t *testing.T, tld string) (rec *httptest.ResponseRecorder, reachedStore bool) {
	t.Helper()
	h := &Handler{Pool: testPool}
	req := httptest.NewRequest(http.MethodPost, "/domain/subdomains",
		strings.NewReader(`{"tenant_id":"t-1","subdomain":"acme","tld":"`+tld+`"}`)).
		WithContext(ctxWithClaims("u-1", "superadmin"))
	rec = httptest.NewRecorder()
	defer func() { reachedStore = recover() != nil }()
	h.RegisterSubdomain(rec, req)
	return rec, false
}

func checkUnder(t *testing.T, tld string) (rec *httptest.ResponseRecorder, reachedStore bool) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/domain/check/acme/x", nil)
	req.SetPathValue("subdomain", "acme")
	req.SetPathValue("tld", tld)
	rec = httptest.NewRecorder()
	defer func() { reachedStore = recover() != nil }()
	(&Handler{Pool: testPool}).CheckAvailability(rec, req)
	return rec, false
}

func TestSubdomains_OnlyUnderThePool(t *testing.T) {
	const reason = `Addresses under "works.example" cannot be made here. Choose one of: homes.example, rest.example.`
	for name, ask := range map[string]func(*testing.T, string) (*httptest.ResponseRecorder, bool){
		"register": registerUnder, "check": checkUnder,
	} {
		t.Run(name, func(t *testing.T) {
			rec, reached := ask(t, ".works.example")
			if reached || rec.Code != http.StatusBadRequest {
				t.Fatalf("a domain outside the pool: status %d, reached the store %v; want 400 before the store", rec.Code, reached)
			}
			var got map[string]string
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if got["error"] != reason {
				t.Fatalf("error %q, want %q", got["error"], reason)
			}
			if rec, reached := ask(t, ".rest.example"); !reached {
				t.Fatalf("a served domain was refused: %d %s", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestRegisterSubdomain_NeedsADomain(t *testing.T) {
	rec, reached := registerUnder(t, "")
	if reached || rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "tld is required") {
		t.Fatalf("no domain: status %d, body %s, reached the store %v", rec.Code, rec.Body.String(), reached)
	}
}
