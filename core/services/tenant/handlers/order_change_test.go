package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/tenant/catalog"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// changeApps is a catalog in which wordpress needs mysql and ghost is large.
const changeApps = `[
 {"id":"app-wp","slug":"wordpress","deployable":true,"dependencies":["mysql"],"cpu_milli":500},
 {"id":"app-my","slug":"mysql","deployable":true,"cpu_milli":500},
 {"id":"app-gh","slug":"ghost","deployable":true,"cpu_milli":2000},
 {"id":"app-soon","slug":"soon"}]`

const changeOffer = `{"currency":"OMR","packages":[
 {"sku":"plan.s","shape":{"vcpu":2}},{"sku":"plan.m","shape":{"vcpu":4}}],"features":[
 {"addon_sku":"addon.backup","cells":{"plan.s":{"state":"optional"},"plan.m":{"state":"optional"}}},
 {"addon_sku":"addon.dedicated-ip","cells":{"plan.m":{"state":"optional"}}}]}`

func withChangeCatalog(t *testing.T, h *Handler) *Handler {
	t.Helper()
	offer, _ := offerServer(t, http.StatusOK, changeOffer)
	apps := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(changeApps))
	}))
	t.Cleanup(apps.Close)
	h.Offer = catalog.NewOffer(offer.URL)
	h.Catalog = &catalog.Client{BaseURL: apps.URL, HTTP: apps.Client()}
	return h
}

// ownersOrg is the running Organization of user-1 on plan S, with wordpress and
// its database.
func ownersOrg() *store.Tenant {
	row := runningOrg()
	row.Apps = []string{"app-wp", "app-my"}
	return row
}

func eventTypes(p *recordingProducer) []string {
	var out []string
	for _, e := range p.published {
		out = append(out, e.Type)
	}
	return out
}

func TestOrderCheck(t *testing.T) {
	admin := map[string]any{"sub": "user-9", "role": "superadmin"}
	owner := map[string]any{"sub": "user-1", "role": "member"}
	stranger := map[string]any{"sub": "user-2", "role": "member"}
	suspended := ownersOrg()
	suspended.Status = "suspended"
	crowded := ownersOrg()
	crowded.Apps = append(crowded.Apps, "app-gh")
	for name, tc := range map[string]struct {
		row    *store.Tenant
		caller map[string]any
		body   string
		status int
		code   string
	}{
		"a larger plan":             {ownersOrg(), owner, `{"package_sku":"plan.m","change":{}}`, 200, ""},
		"an app and an add-on":      {ownersOrg(), owner, `{"package_sku":"plan.m","apps":["ghost"],"addons":["addon.dedicated-ip"],"change":{}}`, 200, ""},
		"no change":                 {suspended, owner, `{"package_sku":"plan.m","apps":["ghost"]}`, 200, ""},
		"no change, too small":      {crowded, owner, `{"package_sku":"plan.s"}`, 409, "plan capacity exceeded"},
		"another person":            {ownersOrg(), stranger, `{"package_sku":"plan.m","change":{}}`, 403, ""},
		"a sovereign-admin":         {ownersOrg(), admin, `{"package_sku":"plan.m","change":{}}`, 403, ""},
		"not running":               {suspended, owner, `{"package_sku":"plan.m","change":{}}`, 409, "organization-not-ready"},
		"an unknown plan":           {ownersOrg(), owner, `{"package_sku":"plan.xxl","change":{}}`, 422, "plan-unknown"},
		"an unknown app":            {ownersOrg(), owner, `{"package_sku":"plan.m","apps":["nope"]}`, 422, "app-unknown"},
		"an app not ready yet":      {ownersOrg(), owner, `{"package_sku":"plan.m","apps":["soon"],"change":{}}`, 422, "app-not-deployable"},
		"an add-on of another plan": {ownersOrg(), owner, `{"package_sku":"plan.s","addons":["addon.dedicated-ip"],"change":{}}`, 422, "addon-unknown"},
		"too small a plan":          {ownersOrg(), owner, `{"package_sku":"plan.s","apps":["ghost"],"change":{}}`, 409, "plan capacity exceeded"},
		"room made by a removal":    {ownersOrg(), owner, `{"package_sku":"plan.s","apps":["ghost"],"change":{"remove_apps":["wordpress","mysql"]}}`, 200, ""},
		"an app others need":        {ownersOrg(), owner, `{"package_sku":"plan.m","change":{"remove_apps":["mysql"]}}`, 422, "app-needed"},
		"kept and removed":          {ownersOrg(), owner, `{"package_sku":"plan.m","apps":["ghost"],"change":{"remove_apps":["ghost"]}}`, 422, "app-conflict"},
		"no JSON":                   {ownersOrg(), owner, `plan.m`, 400, ""},
	} {
		t.Run(name, func(t *testing.T) {
			h, db, _ := overScriptedDatabase(t, tc.row)
			withChangeCatalog(t, h)
			before := db.organization(t)
			req := httptest.NewRequest(http.MethodPost, "/tenant/orgs/org-1/order-check", strings.NewReader(tc.body))
			req.SetPathValue("id", "org-1")
			rec := httptest.NewRecorder()
			h.OrderCheck(rec, req.WithContext(middleware.WithClaims(context.Background(), tc.caller)))
			if rec.Code != tc.status || (tc.code != "" && decode(t, rec)["error"] != tc.code) {
				t.Errorf("answer = %d %s, want %d %s", rec.Code, rec.Body, tc.status, tc.code)
			}
			if got := db.organization(t); !reflect.DeepEqual(got, before) {
				t.Errorf("a question changed the record: %+v", got)
			}
		})
	}
}

// The yes names the order the record holds, so billing knows whether a paid one
// is still on its way. A first order has nothing to wait for.
func TestOrderCheck_NamesTheOrderTheOrganizationHolds(t *testing.T) {
	waiting := ownersOrg()
	waiting.Status, waiting.OrderID = statusPendingPayment, ""
	for name, tc := range map[string]struct {
		row      *store.Tenant
		launched bool
		orderID  string
	}{
		"runs":              {ownersOrg(), true, "ord-1"},
		"waits for payment": {waiting, false, ""},
	} {
		t.Run(name, func(t *testing.T) {
			h, _, _ := overScriptedDatabase(t, tc.row)
			withChangeCatalog(t, h)
			req := httptest.NewRequest(http.MethodPost, "/tenant/orgs/org-1/order-check", strings.NewReader(`{"package_sku":"plan.m"}`))
			req.SetPathValue("id", "org-1")
			rec := httptest.NewRecorder()
			h.OrderCheck(rec, req.WithContext(middleware.WithClaims(context.Background(), map[string]any{"sub": "user-1", "role": "member"})))
			got := decode(t, rec)
			if rec.Code != http.StatusOK || got["launched"] != tc.launched || got["order_id"] != tc.orderID {
				t.Errorf("answer = %d %v, want launched %v with order %q", rec.Code, got, tc.launched, tc.orderID)
			}
		})
	}
}

const changeOrder = `{"order_id":"ord-2","package_sku":"plan.m","ordered_at":"2026-11-02T09:30:00Z",
 "apps":["ghost"],"addons":["addon.dedicated-ip"],"change":{"remove_apps":["wordpress"]}}`

// A settled change order reaches the same Organization whole: plan, add-ons
// (also fewer), the app that comes and the one that goes. An app installed
// after the order was placed (mysql is not named by it) stays.
func TestInternalLaunchTenant_AChangeOrderIsAppliedWhole(t *testing.T) {
	h, db, _ := overScriptedDatabase(t, ownersOrg())
	withChangeCatalog(t, h)
	producer := &recordingProducer{}
	h.Producer = producer
	if rec := settle(h, changeOrder); rec.Code != http.StatusOK {
		t.Fatalf("answer = %d %s", rec.Code, rec.Body)
	}
	want := []string{"tenant.order_applied", "tenant.app_uninstall_requested", "tenant.app_install_requested"}
	if got := eventTypes(producer); !reflect.DeepEqual(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
	var applied events.TenantOrderAppliedPayload
	if err := json.Unmarshal(producer.published[0].Data, &applied); err != nil {
		t.Fatal(err)
	}
	if applied.PlanID != "m" || applied.PackageSKU != "plan.m" || applied.OrderID != "ord-2" ||
		!reflect.DeepEqual(applied.Addons, []string{"addon.dedicated-ip"}) ||
		!applied.OrderedAt.Equal(time.Date(2026, 11, 2, 9, 30, 0, 0, time.UTC)) {
		t.Errorf("applied = %+v", applied)
	}
	for i, slug := range map[int]string{1: "wordpress", 2: "ghost"} {
		var data map[string]any
		if err := json.Unmarshal(producer.published[i].Data, &data); err != nil {
			t.Fatal(err)
		}
		verb := map[int]string{1: "remove", 2: "install"}[i]
		if data["app_slug"] != slug || data["plan_id"] != "m" || data["idempotency_key"] != "ord-2:"+verb+":"+slug {
			t.Errorf("event %d = %v", i, data)
		}
	}
	got := db.organization(t)
	if got.PlanID != "m" || got.OrderID != "ord-2" || !reflect.DeepEqual(got.AddOns, []string{"addon.dedicated-ip"}) {
		t.Errorf("record = %+v", got)
	}

	// Billing offers the newest order again and again: nothing more happens.
	if rec := settle(h, changeOrder); rec.Code != http.StatusOK || len(producer.published) != 3 {
		t.Errorf("offered again: %d, %d events", rec.Code, len(producer.published))
	}
}

// An order whose events do not leave is not marked as applied.
func TestInternalLaunchTenant_AnOrderIsOnlyDoneWhenItsEventsLeft(t *testing.T) {
	h, db, _ := overScriptedDatabase(t, ownersOrg())
	withChangeCatalog(t, h)
	h.Producer = failingProducer{}
	if rec := settle(h, changeOrder); rec.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", rec.Code)
	}
	if got := db.organization(t); got.PlanID != "s" || got.OrderID != "ord-1" {
		t.Fatalf("the record says the order is applied: %+v", got)
	}
	producer := &recordingProducer{}
	h.Producer = producer
	if rec := settle(h, changeOrder); rec.Code != http.StatusOK || len(producer.published) != 3 {
		t.Errorf("offered again: %d, events %v", rec.Code, eventTypes(producer))
	}
	if got := db.organization(t); got.PlanID != "m" {
		t.Errorf("plan = %q, want m", got.PlanID)
	}
}

func TestPlanAppChange(t *testing.T) {
	var known []catalog.App
	if err := json.Unmarshal([]byte(changeApps), &known); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		apps                    []string
		states                  map[string]string
		ordered, gone           []string
		install, remove, result []string
		blocked                 []string
	}{
		"already there":          {apps: []string{"app-gh"}, ordered: []string{"ghost"}, result: []string{"app-gh"}},
		"with its dependency":    {ordered: []string{"wordpress"}, install: []string{"wordpress", "mysql"}, result: []string{"app-wp", "app-my"}},
		"dependency there":       {apps: []string{"mysql"}, ordered: []string{"wordpress"}, install: []string{"wordpress"}, result: []string{"app-my", "app-wp"}},
		"a request lost on way":  {apps: []string{"app-gh"}, states: map[string]string{"app-gh": "installing"}, ordered: []string{"ghost"}, install: []string{"ghost"}, result: []string{"app-gh"}},
		"on its way out":         {apps: []string{"app-gh"}, states: map[string]string{"app-gh": "uninstalling"}, ordered: []string{"ghost"}, result: []string{"app-gh"}, blocked: []string{"ghost"}},
		"gone by its old entry":  {apps: []string{"ghost"}, gone: []string{"app-gh"}, remove: []string{"ghost"}, result: []string{}},
		"gone but never there":   {gone: []string{"ghost"}},
		"needed by one ordered":  {apps: []string{"app-my"}, ordered: []string{"wordpress"}, gone: []string{"mysql"}, install: []string{"wordpress"}, result: []string{"app-wp", "app-my"}, blocked: []string{"mysql"}},
		"unknown to the catalog": {apps: []string{"old-app"}, ordered: []string{"nope"}, gone: []string{"old-app"}},
	} {
		t.Run(name, func(t *testing.T) {
			plan := planAppChange(&store.Tenant{Apps: tc.apps, AppStates: tc.states}, tc.ordered, tc.gone, known)
			var install, remove, blocked []string
			for _, in := range plan.install {
				install = append(install, in.slugs...)
			}
			for _, rm := range plan.remove {
				remove = append(remove, rm.entry)
			}
			blocked = append(append(append(blocked, plan.undeployable...), plan.leaving...), plan.needed...)
			if !reflect.DeepEqual(install, tc.install) || !reflect.DeepEqual(remove, tc.remove) ||
				strings.Join(plan.result, " ") != strings.Join(tc.result, " ") || !reflect.DeepEqual(blocked, tc.blocked) {
				t.Errorf("install %v remove %v result %v blocked %v", install, remove, plan.result, blocked)
			}
		})
	}
}
