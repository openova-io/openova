package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/chargeback/internal/config"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// fakeModules is a ModuleSource with fixed facts, or a read that fails.
type fakeModules struct {
	f   ModuleFacts
	err error
}

func (s fakeModules) ModuleFacts(context.Context) (ModuleFacts, error) { return s.f, s.err }

// allModulesOn is a written setting that names every module.
var allModulesOn = fakeModules{f: ModuleFacts{Setting: append([]string{}, store.Modules...)}}

// alwaysOn is the named list of the route groups that belong to no module:
// the commerce ring, sign-in and the engine's own endpoints. A route outside
// every module group and outside this list fails TestModuleGuard_EveryRoute.
var alwaysOn = []string{
	// The engine itself and the console.
	"/", "/healthz", "/readyz", "/metrics", "/api/",
	// Sign-in, the session and the roles.
	"/api/v1/auth", "/api/v1/me", "/api/v1/invites", "/api/v1/access", "/api/v1/views",
	// The storefront and its leads.
	"/api/v1/public", "/api/v1/leads",
	// Customers, their sources, usage and costs.
	"/api/v1/customers", "/api/v1/sources", "/api/v1/resources", "/api/v1/resources.csv", "/api/v1/cost-centres",
	"/api/v1/allocation", "/api/v1/overview", "/api/v1/cost", "/api/v1/budgets", "/api/v1/anomalies", "/api/v1/recommendations", "/api/v1/reports",
	"/api/v1/usage-events", "/api/v1/instances",
	// Rating: price books, packages, discounts, tax and currencies.
	"/api/v1/pricebooks", "/api/v1/features", "/api/v1/feature-groups", "/api/v1/icons", "/api/v1/discounts", "/api/v1/tax", "/api/v1/currencies",
	// Statements, payments and collections, and their settings.
	"/api/v1/statements", "/api/v1/payments", "/api/v1/credit-notes", "/api/v1/collections", "/api/v1/gateways", "/api/v1/payment-methods",
	"/api/v1/disputes", "/api/v1/billing-settings", "/api/v1/notifications",
}

var wildcard = regexp.MustCompile(`\{[^}]*\}`)

// route is one registered pattern as a request: its method (GET when the
// pattern names none) and a path with every wildcard filled.
func route(pattern string) (method, path string) {
	method, path = http.MethodGet, pattern
	if m, p, ok := strings.Cut(pattern, " "); ok {
		method, path = m, p
	}
	return method, wildcard.ReplaceAllString(path, "w1")
}

// alwaysOnGroup is the entry of alwaysOn that holds path, "" for none.
func alwaysOnGroup(path string) string {
	segs := strings.Split(strings.Trim(path, "/"), "/")
	for _, g := range alwaysOn {
		if g == "/" || g == "/api/" {
			if path == g {
				return g
			}
			continue
		}
		if groupHolds(strings.Split(strings.Trim(g, "/"), "/"), segs) {
			return g
		}
	}
	return ""
}

func quiet(t *testing.T) {
	t.Helper()
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
}

func serve(h http.Handler, sess *store.Session, method, path string) (int, moduleRefusal) {
	req := httptest.NewRequest(method, path, strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	if sess != nil {
		req = req.WithContext(withSession(req.Context(), *sess))
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var body moduleRefusal
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	return rec.Code, body
}

func sovereignDeps(src ModuleSource) Deps {
	return Deps{Config: config.Config{PublicURL: "http://localhost:8080", Profile: "sovereign"}, Modules: src}
}

// The engine's real router, walked: every route belongs to a module or to the
// named always-on list; with its module off every route of a module answers
// the module's refusal, with it on none does; and every module has routes, so
// a group that matches nothing is caught.
func TestModuleGuard_EveryRoute(t *testing.T) {
	quiet(t)
	_, table := build(sovereignDeps(allModulesOn))
	perModule, used := map[string]int{}, map[string]bool{}
	for _, p := range table.patterns {
		method, path := route(p)
		m := moduleOfPath(path)
		if m == "" {
			g := alwaysOnGroup(path)
			if g == "" {
				t.Errorf("route %q belongs to no module and is not in the always-on list", p)
			}
			used[g] = true
			continue
		}
		perModule[m]++
		off := []string{}
		for _, o := range store.Modules {
			if o != m {
				off = append(off, o)
			}
		}
		offH, _ := build(sovereignDeps(fakeModules{f: ModuleFacts{Setting: off}}))
		code, body := serve(offH, nil, method, path)
		want := "The " + moduleText[m].label + " module is off because it is switched off in the module setting. A sovereign-admin turns it on under Billing settings."
		if code != http.StatusNotFound || body.Code != moduleDisabled || body.Module != m || body.Error != want {
			t.Errorf("%s with %s off: %d %+v, want 404 with the module's refusal", p, m, code, body)
		}
		onH, _ := build(sovereignDeps(fakeModules{f: ModuleFacts{Setting: []string{m}}}))
		if _, body := serve(onH, nil, method, path); body.Code == moduleDisabled {
			t.Errorf("%s with %s on is refused: %+v", p, m, body)
		}
	}
	for _, m := range store.Modules {
		if perModule[m] == 0 {
			t.Errorf("module %s guards no route of the engine", m)
		}
	}
	for _, g := range alwaysOn {
		if !used[g] {
			t.Errorf("always-on entry %s holds no route: the list names only what exists", g)
		}
	}
	// The routes of a module that sit under an always-on group are the
	// module's: each is registered, and each is guarded.
	registered := map[string]bool{}
	for _, p := range table.patterns {
		registered[p] = true
	}
	for p, m := range map[string]string{
		"GET /api/v1/customers/{id}/contracts":     store.ModuleContracts,
		"GET /api/v1/customers/{id}/skus":          store.ModuleContracts,
		"GET /api/v1/statements/{id}/einvoice":     store.ModuleEInvoice,
		"GET /api/v1/statements/{id}/einvoice.xml": store.ModuleEInvoice,
	} {
		if _, path := route(p); !registered[p] || moduleOfPath(path) != m {
			t.Errorf("%s: registered %v, module %q; want a route of %s", p, registered[p], moduleOfPath(path), m)
		}
	}
	// A route added later inside a group is covered with no new line.
	for path, m := range map[string]string{"/api/v1/capacity/not-yet-a-route": store.ModuleCapacity, "/api/v1/statements/w1/einvoice/next": store.ModuleEInvoice, "/api/v1/customers/w1/contracts/x": store.ModuleContracts} {
		h, _ := build(sovereignDeps(fakeModules{f: ModuleFacts{Setting: []string{}}}))
		if code, body := serve(h, nil, http.MethodPost, path); code != http.StatusNotFound || body.Module != m {
			t.Errorf("%s with every module off: %d %+v, want the refusal of %s", path, code, body, m)
		}
	}
}

// The ONE table of the guard: six modules times the setting (on, off, absent
// on a fresh Sovereign of kind sovereign with no data, malformed) times the
// callers. Each cell is "served" (the request reaches the route) or the exact
// refusal; every caller gets the same cell, on every route of the module.
func TestModuleGuard_Table(t *testing.T) {
	quiet(t)
	a, p := "11111111-1111-1111-1111-111111111111", "99999999-9999-9999-9999-999999999999"
	sov := func(role string) *store.Session {
		return &store.Session{Email: role + "@nc.example", Role: role, Roles: []store.RoleBinding{{Role: role, ScopeKind: store.ScopeKindSovereign}}}
	}
	cust := func(role string) *store.Session {
		return &store.Session{Email: role + "@a.example", Role: role, CustomerID: &a, Roles: []store.RoleBinding{{Role: role, ScopeKind: store.ScopeKindCustomer, CustomerID: &a}}}
	}
	part := func(role string) *store.Session {
		return &store.Session{Email: role + "@p.example", Role: role, Roles: []store.RoleBinding{{Role: role, ScopeKind: store.ScopeKindPartner, PartnerID: &p, Customers: []string{a}}}}
	}
	callers := map[string]*store.Session{
		"no session":       nil,
		"sovereign-admin":  sov(store.RoleSovereignAdmin),
		"billing-operator": sov(store.RoleBillingOperator),
		"finance-viewer":   sov(store.RoleFinanceViewer),
		"customer-owner":   cust(store.RoleCustomerOwner),
		"customer-billing": cust(store.RoleCustomerBilling),
		"customer-viewer":  cust(store.RoleCustomerViewer),
		"partner-owner":    part(store.RolePartnerOwner),
		"partner-viewer":   part(store.RolePartnerViewer),
	}
	settings := map[string]ModuleFacts{
		"absent":    {Evidence: map[string]bool{}},
		"malformed": {Setting: []string{store.ModuleCapacity, "billing"}},
	}
	const turnOn = " A sovereign-admin turns it on under Billing settings."
	const resave = ` module is refused because the module setting is malformed: it names "billing", which is not a module. A sovereign-admin saves the module switches again under Billing settings.`
	cells := []struct{ module, setting, want string }{
		{"partners", "on", "served"},
		{"partners", "off", "The Partners module is off because it is switched off in the module setting." + turnOn},
		{"partners", "absent", "The Partners module is off by default because this Sovereign has no partners, partner tiers or partner entries in the audit trail." + turnOn},
		{"partners", "malformed", "The Partners" + resave},
		{"capacity", "on", "served"},
		{"capacity", "off", "The Capacity module is off because it is switched off in the module setting." + turnOn},
		{"capacity", "absent", "The Capacity module is off by default because this Sovereign has no capacity regions, resource classes, hand-entered shapes or capacity entries in the audit trail." + turnOn},
		{"capacity", "malformed", "The Capacity" + resave},
		{"contracts", "on", "served"},
		{"contracts", "off", "The Contracts module is off because it is switched off in the module setting." + turnOn},
		{"contracts", "absent", "The Contracts module is off by default because this Sovereign has no contracts or contract entries in the audit trail." + turnOn},
		{"contracts", "malformed", "The Contracts" + resave},
		{"finance", "on", "served"},
		{"finance", "off", "The Finance module is off because it is switched off in the module setting." + turnOn},
		{"finance", "absent", "The Finance module is off by default because this Sovereign has no closed periods, reconciliations, an edited account map or finance entries in the audit trail." + turnOn},
		{"finance", "malformed", "The Finance" + resave},
		{"einvoice", "on", "served"},
		{"einvoice", "off", "The E-invoicing module is off because it is switched off in the module setting." + turnOn},
		{"einvoice", "absent", "The E-invoicing module is off by default because this Sovereign has no e-invoice documents or e-invoice entries in the audit trail." + turnOn},
		{"einvoice", "malformed", "The E-invoicing" + resave},
		{"external-billing", "on", "served"},
		{"external-billing", "off", "The External billing system module is off because it is switched off in the module setting." + turnOn},
		{"external-billing", "absent", "The External billing system module is off by default because this Sovereign has no documents in the commercial outbox or commercial entries in the audit trail." + turnOn},
		{"external-billing", "malformed", "The External billing system" + resave},
	}
	if len(cells) != len(store.Modules)*4 {
		t.Fatalf("the table has %d cells, want %d", len(cells), len(store.Modules)*4)
	}
	_, table := build(sovereignDeps(allModulesOn))
	for _, c := range cells {
		f, ok := settings[c.setting]
		switch c.setting {
		case "on":
			f, ok = ModuleFacts{Setting: []string{c.module}}, true
		case "off":
			f, ok = ModuleFacts{Setting: []string{}}, true
		}
		if !ok {
			t.Fatalf("no setting %q", c.setting)
		}
		h, _ := build(sovereignDeps(fakeModules{f: f}))
		routes := 0
		for _, pat := range table.patterns {
			method, path := route(pat)
			if moduleOfPath(path) != c.module {
				continue
			}
			routes++
			for who, sess := range callers {
				code, body := serve(h, sess, method, path)
				got := "served"
				if body.Code == moduleDisabled {
					got = body.Error
					if code != http.StatusNotFound || body.Module != c.module {
						t.Errorf("%s %s, %s, %s: %d %+v, want 404 naming %s", c.module, c.setting, pat, who, code, body, c.module)
					}
				}
				if got != c.want {
					t.Errorf("%s %s, %s, %s:\n got %q\nwant %q", c.module, c.setting, pat, who, got, c.want)
				}
			}
		}
		if routes == 0 {
			t.Errorf("%s has no route", c.module)
		}
	}
}

// The computed default of a setting that was never written, every
// combination of its three inputs per module: the installation's kind, the
// provider's own setting that uses the module (an e-invoicing profile for
// einvoice, an external commercial provider for external-billing; none for
// the other four) and the installation's data of the module.
func TestModuleDefault_EveryCombination(t *testing.T) {
	reason := map[string]string{
		"central":  "on by default because this installation is operator-central",
		"profile":  `on by default because the e-invoicing profile "oman" is configured`,
		"external": "on by default because the commercial provider is the operator's own billing system",
	}
	for _, central := range []bool{false, true} {
		for _, own := range []bool{false, true} {
			for _, data := range []bool{false, true} {
				c := config.Config{Profile: "sovereign"}
				if central {
					c.Profile = "operator-central"
				}
				f := ModuleFacts{Evidence: map[string]bool{}}
				if own {
					c.EInvoiceProfile, f.External = "oman", true
				}
				for _, m := range store.Modules {
					f.Evidence[m] = data
				}
				v := decideModules(f, nil, c)
				for _, m := range store.Modules {
					want := "off by default because this Sovereign has no " + moduleText[m].data
					switch {
					case central:
						want = reason["central"]
					case own && m == store.ModuleEInvoice:
						want = reason["profile"]
					case own && m == store.ModuleExternalBilling:
						want = reason["external"]
					case data:
						want = "on by default because this Sovereign has " + moduleText[m].data
					}
					s := v.state(m)
					if s.Reason != want || s.Enabled != strings.HasPrefix(want, "on ") || s.Source != moduleFromDefault {
						t.Errorf("central=%v own=%v data=%v %s: %+v, want %q", central, own, data, m, s, want)
					}
				}
			}
		}
	}
	// Data of one module turns on that module and no other.
	v := decideModules(ModuleFacts{Evidence: map[string]bool{store.ModuleContracts: true}}, nil, config.Config{Profile: "sovereign"})
	if got := v.enabled(); !reflect.DeepEqual(got, []string{store.ModuleContracts}) {
		t.Fatalf("contract data alone: %v, want [contracts]", got)
	}
}

// GET /api/v1/me carries the enabled list (never absent, never null), the
// refusal of every module that is off, and the sentence of a setting that is
// malformed or could not be read, in which case the list is empty.
func TestMe_Modules(t *testing.T) {
	quiet(t)
	admin := &store.Session{Email: "ops@nc.example", Role: store.RoleSovereignAdmin, Roles: []store.RoleBinding{{Role: store.RoleSovereignAdmin, ScopeKind: store.ScopeKindSovereign}}}
	for _, c := range []struct {
		name    string
		src     fakeModules
		enabled []string
		off     int
		err     string
	}{
		{"two switched on", fakeModules{f: ModuleFacts{Setting: []string{store.ModuleFinance, store.ModuleCapacity}}}, []string{"capacity", "finance"}, 4, ""},
		{"never written, no data", fakeModules{f: ModuleFacts{Evidence: map[string]bool{}}}, []string{}, 6, ""},
		{"malformed", fakeModules{f: ModuleFacts{Setting: []string{"billing"}}}, []string{}, 6, `The module setting is malformed: it names "billing", which is not a module, so every provider module is refused until a sovereign-admin saves the module switches again under Billing settings.`},
		{"unreadable", fakeModules{err: errors.New("connection refused")}, []string{}, 6, "The module setting could not be read, so every provider module is refused. Try again; if it persists, the engine's database needs attention."},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, _ := build(sovereignDeps(c.src))
			req := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
			req = req.WithContext(withSession(req.Context(), *admin))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			var me struct {
				Modules  *[]string         `json:"modules"`
				Refusals map[string]string `json:"module_refusals"`
				Error    string            `json:"modules_error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &me); err != nil || rec.Code != http.StatusOK {
				t.Fatalf("GET /api/v1/me: %d %s (%v)", rec.Code, rec.Body, err)
			}
			if me.Modules == nil || !reflect.DeepEqual(*me.Modules, c.enabled) || len(me.Refusals) != c.off || me.Error != c.err {
				t.Fatalf("modules %v, %d refusals, error %q; want %v, %d, %q", me.Modules, len(me.Refusals), me.Error, c.enabled, c.off, c.err)
			}
			for m, s := range me.Refusals {
				if !strings.HasPrefix(s, "The "+moduleText[m].label+" module is ") {
					t.Errorf("refusal of %s does not name it: %q", m, s)
				}
			}
		})
	}
}
