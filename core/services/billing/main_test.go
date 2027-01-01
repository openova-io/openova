package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/services/billing/handlers"
	"github.com/openova-io/openova/core/services/billing/store"
	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/middleware"
)

// The debit port's bearer is a ServiceAccount token, not a session JWT: the
// session check must let POST /billing/metering/record through to the
// handler (which runs the TokenReview) and keep guarding every other path.
func TestBillingHandler_DebitPortBypassesTheSessionCheck(t *testing.T) {
	reached := ""
	routes := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = r.Method + " " + r.URL.Path
		w.WriteHeader(http.StatusTeapot)
	})
	h := billingHandler(routes, middleware.JWTAuth([]byte("session-secret"), nil))
	cases := []struct {
		method, path string
		code         int
		reached      string
	}{
		{http.MethodPost, "/billing/metering/record", http.StatusTeapot, "POST /billing/metering/record"},
		{http.MethodGet, "/billing/metering/record", http.StatusUnauthorized, ""},
		{http.MethodPost, "/billing/checkout", http.StatusUnauthorized, ""},
		{http.MethodPost, "/billing/quote", http.StatusTeapot, "POST /billing/quote"},
		// The bearer of the internal routes is a ServiceAccount token too.
		{http.MethodGet, "/billing/internal/organizations/acme/paid", http.StatusTeapot, "GET /billing/internal/organizations/acme/paid"},
		{http.MethodGet, "/billing/internal", http.StatusUnauthorized, ""},
		{http.MethodGet, "/billing/tenants/acme/paid-order", http.StatusUnauthorized, ""},
	}
	for _, c := range cases {
		reached = ""
		r := httptest.NewRequest(c.method, c.path, strings.NewReader("{}"))
		r.Header.Set("Authorization", "Bearer eyJhbGciOiJSUzI1NiJ9.service-account.token")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != c.code || reached != c.reached {
			t.Errorf("%s %s: %d, reached %q; want %d, reached %q", c.method, c.path, w.Code, reached, c.code, c.reached)
		}
	}
}

// The internal prefix is no way around the session check: whatever stands
// behind it, billing's real routes run the caller check or serve nothing.
func TestBillingHandler_TheInternalPrefixOpensNoOtherRoute(t *testing.T) {
	h := billingHandler((&handlers.Handler{}).Routes(), middleware.JWTAuth([]byte("session-secret"), nil))
	for _, path := range []string{
		"/billing/internal/organizations/acme/paid",
		"/billing/internal/anything",
		"/billing/internal/../admin/orders",
		"/billing/internal/%2e%2e/admin/orders",
		"/billing/internal%2F..%2Fadmin/orders",
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		moved := w.Code/100 == 3 && w.Header().Get("Location") == "/billing/admin/orders"
		if w.Code != http.StatusUnauthorized && w.Code != http.StatusNotFound && !moved {
			t.Errorf("%s: %d %s", path, w.Code, w.Body)
		}
	}
}

// TestNewOutboxRelay_Wiring: the relay main starts reads billing's store and
// publishes on billing's NATS connection, and its source names the Sovereign.
func TestNewOutboxRelay_Wiring(t *testing.T) {
	st := store.New(nil)
	nc := &events.NATSConn{}
	for fqdn, want := range map[string]string{
		"t1.omani.works": "billing/t1.omani.works",
		"":               "billing",
		"  ":             "billing",
	} {
		r, err := newOutboxRelay(st, nc, fqdn)
		if err != nil {
			t.Fatalf("newOutboxRelay(%q): %v", fqdn, err)
		}
		if r.Store != st {
			t.Errorf("fqdn %q: relay store is not billing's store", fqdn)
		}
		if r.Publisher != nc {
			t.Errorf("fqdn %q: relay publisher is %v, want billing's NATS connection", fqdn, r.Publisher)
		}
		if r.Source != want {
			t.Errorf("fqdn %q: source %q, want %q", fqdn, r.Source, want)
		}
	}
}

// TestNewOutboxRelay_RefusesMissingParts: with no store or no NATS
// connection main refuses to start instead of committing events nobody sends.
func TestNewOutboxRelay_RefusesMissingParts(t *testing.T) {
	if r, err := newOutboxRelay(store.New(nil), nil, "t1.omani.works"); err == nil || r != nil {
		t.Errorf("no NATS connection: relay %v, err %v; want a refusal", r, err)
	}
	var nilStore *store.Store
	if r, err := newOutboxRelay(nilStore, &events.NATSConn{}, "t1.omani.works"); err == nil || r != nil {
		t.Errorf("no store: relay %v, err %v; want a refusal", r, err)
	}
}

// Without a running consumer every erasure waits for billing's answer for ever,
// so main must start each of the two consumers of an erasure.
func TestMain_StartsTheErasureConsumers(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	consumer, started := map[string]string{}, map[string]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt: // name := &handlers.Type{...}
			if u, ok := n.Rhs[0].(*ast.UnaryExpr); ok {
				if lit, ok := u.X.(*ast.CompositeLit); ok {
					if typ, ok := lit.Type.(*ast.SelectorExpr); ok {
						consumer[n.Lhs[0].(*ast.Ident).Name] = typ.Sel.Name
					}
				}
			}
		case *ast.GoStmt: // go func() { ... name.Start(...) ... }()
			ast.Inspect(n, func(n ast.Node) bool {
				if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == "Start" {
					if x, ok := sel.X.(*ast.Ident); ok {
						started[consumer[x.Name]] = true
					}
				}
				return true
			})
		}
		return true
	})
	for _, want := range []string{"ErasureRequestConsumer", "ErasureConsumer"} {
		if !started[want] {
			t.Errorf("main.go does not start handlers.%s; it starts %v", want, started)
		}
	}
}
