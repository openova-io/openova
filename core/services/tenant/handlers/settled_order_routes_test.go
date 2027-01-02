package handlers

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/tenant/catalog"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// theRule is what a person reads where an order is not settled.
const theRule = "settled by a payment, a voucher or a plan that costs nothing"

// routeWalk says how the walk asks a route, and what it may do.
type routeWalk struct {
	body      string // the request while the order is settled
	unsettled string // the request while it is not, where that differs
	// starts are the records the route starts, once the order is settled. A
	// route without them starts nothing, whatever billing says.
	starts []string
	// says are the records for which the route answers theRule while the order
	// is not settled.
	says []string
}

var (
	create = routeWalk{body: `{"slug":"acme","name":"Acme","plan_id":"s"}`, says: []string{"none", statusPendingPayment}}
	update = routeWalk{body: `{"name":"Acme Two","status":"provisioning"}`}
	invite = routeWalk{body: `{"email":"new@one.example","role":"member","user_id":"u-3"}`}
	add    = routeWalk{body: `{"slug":"wordpress"}`}
	// everyLaunch are the records of an Organization that was ordered or
	// launched and does not run.
	everyLaunch = []string{statusPendingPayment, statusFailed, statusProvisioning, "never announced"}
)

// walkedRoutes are all routes of this service. A route that is missing here
// makes the walk red: whoever adds one says whether it can start an
// Organization, and the walk checks it.
var walkedRoutes = map[string]routeWalk{
	"POST /organizations":                                   create,
	"POST /tenant/orgs":                                     create,
	"PUT /organizations/{id}":                               update,
	"PUT /tenant/orgs/{id}":                                 update,
	"DELETE /organizations/{id}":                            {},
	"DELETE /tenant/orgs/{id}":                              {},
	"POST /organizations/{id}/members":                      invite,
	"POST /tenant/orgs/{id}/members":                        invite,
	"DELETE /organizations/{id}/members/{userId}":           {},
	"DELETE /tenant/orgs/{id}/members/{userId}":             {},
	"POST /organizations/{id}/apps":                         add,
	"POST /tenant/orgs/{id}/apps":                           add,
	"POST /tenant/orgs/{id}/order-check":                    {body: `{"package_sku":"plan.m","change":{"remove_apps":[]}}`},
	"DELETE /organizations/{id}/apps/{slug}":                {},
	"GET /tenant/admin/move-rehearsal":                      {},
	"DELETE /tenant/admin/tenants/{id}":                     {},
	"GET /tenant/check-slug/{slug}":                         {},
	"GET /organizations":                                    {},
	"GET /tenant/orgs":                                      {},
	"GET /organizations/{id}":                               {},
	"GET /tenant/orgs/{id}":                                 {},
	"GET /organizations/{id}/members":                       {},
	"GET /organizations/{id}/environments":                  {},
	"GET /tenant/orgs/{id}/members":                         {},
	"GET /organizations/{id}/apps/{slug}/uninstall-preview": {},
	"GET /organizations/{id}/backing-services":              {},
	"GET /organizations/{id}/app-statuses":                  {},
	"GET /tenant/internal/tenants/{id}/subdomain":           {},
	"GET /tenant/internal/tenants/{id}/close-unlaunched":    {},
	"POST /tenant/internal/tenants/{id}/close-unlaunched":   {},
	"GET /tenant/internal/tenants/{id}/app-configs":         {},
	"GET /internal/users/{id}/organizations":                {},
	"GET /tenant/admin/tenants":                             {},
	"GET /tenant/admin/tenants/{id}":                        {},
	"GET /tenant/admin/tenants/{id}/backing-services":       {},
	"/tenant/internal/":                                     {}, // the mount of the internal routes
	"POST /tenant/internal/tenants/{id}/launch": {
		body:      `{"order_id":"o-1","package_sku":"plan.s"}`,
		unsettled: `{"package_sku":"plan.s"}`,
		starts:    []string{statusPendingPayment, "never announced"},
		says:      append([]string{"none", statusActive, statusDeleted}, everyLaunch...),
	},
	"PUT /tenant/admin/tenants/{id}/status": {
		body: `{"status":"provisioning"}`, starts: everyLaunch, says: everyLaunch,
	},
	"GET /tenant/internal/tenants/{id}/orders/{order}/withdraw":  {},
	"POST /tenant/internal/tenants/{id}/orders/{order}/withdraw": {},
}

// An Organization starts only when its order is settled, whichever route asks:
// every route of the service is asked for an Organization in every state, once
// while billing says that its order is settled and once while it does not. A
// start is what the rest of the platform sees of it: tenant.created goes out, or
// the record says provisioning. The record itself names no order in any of them.
func TestEveryRouteStartsAnOrganizationOnlyForASettledOrder(t *testing.T) {
	registered := registeredRoutes(t)
	for pattern := range walkedRoutes {
		if !registered[pattern] {
			t.Errorf("%s is walked and not registered any more", pattern)
		}
	}
	for pattern := range registered {
		walk, known := walkedRoutes[pattern]
		if !known {
			t.Errorf("%s is new: add it to walkedRoutes, so that the walk sees whether it starts an Organization without a settled order", pattern)
			continue
		}
		t.Run(pattern, func(t *testing.T) {
			worked := false
			for _, record := range []string{"none", statusPendingPayment, statusFailed, statusProvisioning, "never announced", statusActive, "suspended", statusDeleted} {
				for _, settled := range []bool{false, true} {
					body := walk.body
					if !settled && walk.unsettled != "" {
						body = walk.unsettled
					}
					code, answer, started := ask(t, pattern, body, record, settled)
					worked = worked || code/100 == 2
					name := record + ", settled " + strconv.FormatBool(settled)
					if want := settled && has(walk.starts, record); started != want {
						t.Errorf("%s: started %v, want %v (%d %s)", name, started, want, code, answer)
					}
					if !settled && has(walk.says, record) && !strings.Contains(strings.ReplaceAll(answer, "settled: ", "settled "), theRule) {
						t.Errorf("%s: the answer does not say when the Organization starts: %d %s", name, code, answer)
					}
				}
			}
			// A write the walk never got through to would prove nothing.
			if !worked && !strings.HasPrefix(pattern, "GET ") && !strings.HasSuffix(pattern, "/") {
				t.Error("no request of the walk succeeded")
			}
		})
	}
}

// The way of a new customer: the order alone starts nothing, also when the
// request asks for a start in the words of the old field, and billing's
// settlement starts it once.
func TestAnOrderedOrganizationStartsAtItsSettlement(t *testing.T) {
	for _, body := range []string{
		`{"slug":"acme","name":"Acme","plan_id":"s"}`,
		`{"slug":"acme","name":"Acme","plan_id":"s","defer_launch":false}`,
		`{"slug":"acme","name":"Acme","plan_id":"s","defer_launch":true}`,
	} {
		db := &fakeDatabase{}
		service, starts := serviceOver(t, db, false)
		code, answer := send(service, http.MethodPost, "/organizations", body)
		if code != http.StatusCreated || starts.count() != 0 || len(db.statuses()) != 1 || db.statuses()[0] != statusPendingPayment {
			t.Fatalf("%s: %d %s, %d starts, records %v; want 201, no start and one record that waits", body, code, answer, starts.count(), db.statuses())
		}
		id, _ := db.docs["tenants"][0]["_id"].(string)
		for range 2 {
			if code, answer := send(service, http.MethodPost, "/tenant/internal/tenants/"+id+"/launch", `{"order_id":"o-1"}`); code != http.StatusOK {
				t.Fatalf("%s: settlement answered %d %s", body, code, answer)
			}
		}
		if starts.count() != 1 {
			t.Errorf("%s: %d starts after the settlement was told twice, want 1", body, starts.count())
		}
	}
}

func has(list []string, s string) bool {
	for _, one := range list {
		if one == s {
			return true
		}
	}
	return false
}

// acme is the Organization the requests of these tests are for.
func acme(status string) store.Tenant {
	return store.Tenant{
		ID: "t-1", Slug: "acme", Subdomain: "acme", ParentDomain: "homes.example", Name: "Acme", OwnerID: "u-1", OwnerEmail: "owner@one.example",
		PlanID: "s", PackageSKU: "plan.s", Apps: []string{"app-blog"}, AddOns: []string{}, CustomDomains: []string{}, Status: status,
	}
}

// putWithMembers stores org with its owner u-1 and the member u-2.
func putWithMembers(t *testing.T, db *fakeDatabase, org store.Tenant) {
	t.Helper()
	db.put(t, "tenants", org)
	db.put(t, "members", store.Member{ID: "m-1", TenantID: "t-1", UserID: "u-1", Email: "owner@one.example", Role: "owner"})
	db.put(t, "members", store.Member{ID: "m-2", TenantID: "t-1", UserID: "u-2", Email: "second@one.example", Role: "member"})
}

// ask sends one request for an Organization in the state `record`.
func ask(t *testing.T, pattern, body, record string, settled bool) (code int, answer string, started bool) {
	t.Helper()
	db := &fakeDatabase{}
	if record != "none" {
		org := acme(record)
		if record == "never announced" {
			past := time.Now().Add(-time.Hour)
			org.Status, org.AnnounceBy = statusProvisioning, &past
		}
		putWithMembers(t, db, org)
	}
	provisioning := func() (n int) {
		for _, s := range db.statuses() {
			if s == statusProvisioning {
				n++
			}
		}
		return n
	}
	before := provisioning()
	service, starts := serviceOver(t, db, settled)
	method, path, hasMethod := strings.Cut(pattern, " ")
	if !hasMethod {
		method, path = http.MethodPost, pattern
	}
	path = strings.NewReplacer("{id}", "t-1", "{slug}", "ghost", "{userId}", "u-2").Replace(path)
	if record == "never announced" {
		// The first request finds the announcement missing; it is taken over by
		// one that comes when its owner had his time.
		send(service, method, path, body)
		db.ahead.Store(int64(store.AnnounceLimit))
	}
	code, answer = send(service, method, path, body)
	return code, answer, starts.count() > 0 || provisioning() > before
}

func send(service http.Handler, method, path, body string) (int, string) {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req = req.WithContext(middleware.WithClaims(context.Background(), map[string]any{
		"sub": "u-1", "email": "owner@one.example", "role": "superadmin",
	}))
	req.Header.Set("Authorization", "Bearer billing")
	rec := httptest.NewRecorder()
	service.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

// serviceOver is the whole service over db, beside a platform whose billing
// says of every order whether it is settled.
func serviceOver(t *testing.T, db *fakeDatabase, settled bool) (http.Handler, *startCounter) {
	t.Helper()
	h, starts := handlerOver(t, db, settled)
	return h.Routes(), starts
}

// handlerOver is serviceOver before its routes are made.
func handlerOver(t *testing.T, db *fakeDatabase, settled bool) (*Handler, *startCounter) {
	t.Helper()
	platform := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		answer := `{}`
		switch {
		case strings.HasSuffix(r.URL.Path, "/paid-order") && !settled:
			w.WriteHeader(http.StatusNotFound)
			answer = `{"error":"no paid order"}`
		case strings.HasSuffix(r.URL.Path, "/paid-order"):
			answer = `{"order_id":"o-1","package_sku":"plan.s"}`
		case strings.HasPrefix(r.URL.Path, "/provisioning/organization-names/"):
			answer = `{"slug":"acme","taken":false}`
		case r.URL.Path == "/billing/offer":
			answer = offerDoc
		case r.URL.Path == "/catalog/apps":
			answer = `[{"id":"app-blog","slug":"ghost","deployable":true},{"id":"app-wp","slug":"wordpress","deployable":true}]`
		}
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(platform.Close)
	starts := &startCounter{}
	h := &Handler{
		invitations: newInvitationLimit(),
		Pool:        testPool, Store: storeOver(t, db), Producer: starts, InternalReviewer: billingCalls{},
		Catalog: catalog.New(platform.URL), Offer: catalog.NewOffer(platform.URL),
		ProvisioningURL: platform.URL, BillingURL: platform.URL, JWTSecret: testSecret, TeamRecord: recordThatAgrees(t),
	}
	return h, starts
}

// billingCalls takes every caller for billing.
type billingCalls struct{}

func (billingCalls) Review(context.Context, string) (string, error) { return InternalCaller, nil }

// startCounter counts the tenant.created events.
type startCounter struct {
	mu sync.Mutex
	n  int
}

func (c *startCounter) Publish(_ context.Context, _ string, e *events.Event) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e.Type == "tenant.created" {
		c.n++
	}
	return nil
}
func (c *startCounter) Close() {}

func (c *startCounter) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}

// registeredRoutes reads from the source every pattern this package registers
// with Handle or HandleFunc: http.ServeMux does not tell its patterns.
func registeredRoutes(t *testing.T) map[string]bool {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	patterns := map[string]bool{}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), e.Name(), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			fn, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || (fn.Sel.Name != "HandleFunc" && fn.Sel.Name != "Handle") || len(call.Args) != 2 {
				return true
			}
			literal, ok := call.Args[0].(*ast.BasicLit)
			if !ok {
				t.Errorf("%s registers a route whose pattern is not written out: the walk cannot see it", e.Name())
				return true
			}
			pattern, err := strconv.Unquote(literal.Value)
			if err != nil {
				t.Fatal(err)
			}
			patterns[pattern] = true
			return true
		})
	}
	if len(patterns) == 0 {
		t.Fatal("no route found: this test looks for the wrong calls")
	}
	return patterns
}
