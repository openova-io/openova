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
 {"sku":"plan.s","shape":{"vcpu":2,"memory_gb":4,"disk_gb":50}},
 {"sku":"plan.m","shape":{"vcpu":4,"memory_gb":8,"disk_gb":100}},
 {"sku":"plan.wide","shape":{"vcpu":8,"memory_gb":2,"disk_gb":100}},
 {"sku":"plan.open","shape":{"vcpu":4,"memory_gb":8}}],"features":[
 {"addon_sku":"addon.backup","cells":{"plan.s":{"state":"optional"},"plan.m":{"state":"optional"}}},
 {"addon_sku":"addon.dedicated-ip","cells":{"plan.m":{"state":"optional"}}}]}`

// changeService is the tenant service over one Organization, t-1 of u-1.
func changeService(t *testing.T, org store.Tenant) (*Handler, *fakeDatabase, *recordingProducer) {
	t.Helper()
	db := &fakeDatabase{}
	putWithMembers(t, db, org)
	h, _ := handlerOver(t, db, true)
	offer, _ := offerServer(t, http.StatusOK, changeOffer)
	apps := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(changeApps))
	}))
	t.Cleanup(apps.Close)
	sent := &recordingProducer{}
	h.Offer, h.Catalog, h.Producer = catalog.NewOffer(offer.URL), catalog.New(apps.URL), sent
	return h, db, sent
}

// ownersOrg runs on plan S with wordpress and its database since order ord-1.
func ownersOrg() store.Tenant {
	org := acme(statusActive)
	org.Apps, org.AddOns = []string{"app-wp", "app-my"}, []string{"addon.backup"}
	org.OrderID = "ord-1"
	return org
}

func on(status string, edit func(*store.Tenant)) store.Tenant {
	org := ownersOrg()
	org.Status = status
	if edit != nil {
		edit(&org)
	}
	return org
}

func eventTypes(p *recordingProducer) []string {
	var out []string
	for _, e := range p.published {
		out = append(out, e.Type)
	}
	return out
}

func TestOrderCheck(t *testing.T) {
	suspended := on("suspended", nil)
	onPlan := func(slug string) store.Tenant {
		return on(statusActive, func(o *store.Tenant) { o.PlanID, o.PackageSKU = slug, "plan."+slug })
	}
	standby := on(statusActive, func(o *store.Tenant) { o.Topology = topologyStandby })
	for name, tc := range map[string]struct {
		org    store.Tenant
		user   string
		body   string
		status int
		code   string
	}{
		"a larger plan":                  {ownersOrg(), "u-1", `{"package_sku":"plan.m","change":{}}`, 200, ""},
		"an app and an add-on":           {ownersOrg(), "u-1", `{"package_sku":"plan.m","apps":["ghost"],"addons":["addon.dedicated-ip"],"change":{}}`, 200, ""},
		"a plan without a limit":         {onPlan("m"), "u-1", `{"package_sku":"plan.open","change":{}}`, 200, ""},
		"the present plan, one app less": {ownersOrg(), "u-1", `{"package_sku":"plan.s","addons":["addon.backup"],"change":{"remove_apps":["wordpress"]}}`, 200, ""},
		"the present plan, no add-on":    {ownersOrg(), "u-1", `{"package_sku":"plan.s","change":{}}`, 200, ""},
		"the present plan":               {ownersOrg(), "u-1", `{"package_sku":"plan.s","addons":["addon.backup"],"change":{}}`, 409, "plan-same"},
		"the present plan, apps by slug": {ownersOrg(), "u-1", `{"package_sku":"plan.s","apps":["wordpress"],"addons":["addon.backup"],"change":{}}`, 409, "plan-same"},
		"a smaller plan":                 {onPlan("m"), "u-1", `{"package_sku":"plan.s","change":{}}`, 409, "plan-smaller"},
		"a smaller plan, an app less":    {onPlan("m"), "u-1", `{"package_sku":"plan.s","change":{"remove_apps":["wordpress"]}}`, 409, "plan-smaller"},
		"larger here and smaller there":  {onPlan("m"), "u-1", `{"package_sku":"plan.wide","change":{}}`, 409, "plan-smaller"},
		"a limit in place of none":       {onPlan("open"), "u-1", `{"package_sku":"plan.m","change":{}}`, 409, "plan-smaller"},
		"a plan that is not sold":        {onPlan("old"), "u-1", `{"package_sku":"plan.m","change":{}}`, 409, "plan-not-comparable"},
		"no change":                      {ownersOrg(), "u-1", `{"package_sku":"plan.m"}`, 422, "change-required"},
		"a member":                       {ownersOrg(), "u-2", `{"package_sku":"plan.m","change":{}}`, 403, ""},
		"another person":                 {ownersOrg(), "u-3", `{"package_sku":"plan.m","change":{}}`, 403, ""},
		"not running":                    {suspended, "u-1", `{"package_sku":"plan.m","change":{}}`, 409, "organization-not-ready"},
		"not paid yet":                   {on(statusPendingPayment, nil), "u-1", `{"package_sku":"plan.m","change":{}}`, 409, "organization-not-ready"},
		"an unknown plan":                {ownersOrg(), "u-1", `{"package_sku":"plan.xxl","change":{}}`, 422, "plan-unknown"},
		"no plan":                        {ownersOrg(), "u-1", `{"change":{}}`, 422, "plan-required"},
		"an unknown app":                 {ownersOrg(), "u-1", `{"package_sku":"plan.m","apps":["nope"],"change":{}}`, 422, "app-unknown"},
		"an app not ready yet":           {ownersOrg(), "u-1", `{"package_sku":"plan.m","apps":["soon"],"change":{}}`, 422, "app-not-deployable"},
		"an add-on of another plan":      {ownersOrg(), "u-1", `{"package_sku":"plan.s","addons":["addon.dedicated-ip"],"change":{}}`, 422, "addon-unknown"},
		"too many apps for the plan":     {ownersOrg(), "u-1", `{"package_sku":"plan.s","apps":["ghost"],"change":{}}`, 409, "plan capacity exceeded"},
		"room made by a removal":         {ownersOrg(), "u-1", `{"package_sku":"plan.s","apps":["ghost"],"change":{"remove_apps":["wordpress","mysql"]}}`, 200, ""},
		"an app others need":             {ownersOrg(), "u-1", `{"package_sku":"plan.m","change":{"remove_apps":["mysql"]}}`, 422, "app-needed"},
		"kept and removed":               {ownersOrg(), "u-1", `{"package_sku":"plan.m","apps":["ghost"],"change":{"remove_apps":["ghost"]}}`, 422, "app-conflict"},
		"other regions":                  {ownersOrg(), "u-1", `{"package_sku":"plan.m","topology":"active-hot-standby","change":{}}`, 409, "topology-fixed"},
		"one region less":                {standby, "u-1", `{"package_sku":"plan.m","change":{}}`, 409, "topology-fixed"},
		"the standby stays":              {standby, "u-1", `{"package_sku":"plan.m","topology":"active-hot-standby","change":{}}`, 200, ""},
		"no JSON":                        {ownersOrg(), "u-1", `plan.m`, 400, ""},
	} {
		t.Run(name, func(t *testing.T) {
			h, db, sent := changeService(t, tc.org)
			before := db.all("tenants")
			rec := as(t, h, tc.user, "member", http.MethodPost, "/tenant/orgs/t-1/order-check", tc.body)
			if rec.Code != tc.status || tc.code != "" && decode(t, rec)["error"] != tc.code {
				t.Fatalf("answer = %d %s, want %d %s", rec.Code, rec.Body, tc.status, tc.code)
			}
			if !reflect.DeepEqual(db.all("tenants"), before) || len(sent.published) > 0 {
				t.Error("a question changed something")
			}
			// The yes names the order the record holds and the address.
			if got := decode(t, rec); rec.Code == http.StatusOK && (got["order_id"] != "ord-1" || got["slug"] != "acme") {
				t.Errorf("the yes = %v", got)
			}
		})
	}
}

// ord2 is a settled change order placed on 2 November.
const ord2 = `{"order_id":"ord-2","package_sku":"plan.m","ordered_at":"2026-11-02T09:30:00Z",
 "cart":{"apps":["ghost"],"addons":["addon.dedicated-ip"],"topology":""},"change":{"remove_apps":["wordpress"]}}`

// offerOrder is billing's offer of a settled order.
func offerOrder(t *testing.T, h *Handler, body string) (int, map[string]any) {
	t.Helper()
	code, answer := send(h.Routes(), http.MethodPost, "/tenant/internal/tenants/t-1/launch", body)
	got := map[string]any{}
	if err := json.Unmarshal([]byte(answer), &got); err != nil {
		t.Fatalf("answer %q: %v", answer, err)
	}
	return code, got
}

// A settled change order reaches the same Organization whole: plan, add-ons
// (also fewer), the app that comes and the one that goes. An app the order does
// not name (mysql) stays. The record names it once provisioning says that it is
// in force.
func TestAChangeOrderIsAppliedOnceAndWhole(t *testing.T) {
	h, db, sent := changeService(t, ownersOrg())
	code, answer := offerOrder(t, h, ord2)
	if code != http.StatusOK || answer["order_id"] != nil || answer["change"] != "applying" || answer["status"] != statusActive || answer["launched"] != false {
		t.Fatalf("answer = %d %v", code, answer)
	}
	want := []string{"tenant.order_applied", "tenant.app_uninstall_requested", "tenant.app_install_requested"}
	if got := eventTypes(sent); !reflect.DeepEqual(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
	var applied events.TenantOrderAppliedPayload
	if err := json.Unmarshal(sent.published[0].Data, &applied); err != nil {
		t.Fatal(err)
	}
	if applied.PlanID != "m" || applied.PackageSKU != "plan.m" || applied.OrderID != "ord-2" ||
		!reflect.DeepEqual(applied.Addons, []string{"addon.dedicated-ip"}) ||
		!applied.OrderedAt.Equal(time.Date(2026, 11, 2, 9, 30, 0, 0, time.UTC)) {
		t.Errorf("applied = %+v", applied)
	}
	for i, what := range map[int]string{1: "remove:wordpress", 2: "install:ghost"} {
		var data map[string]any
		if err := json.Unmarshal(sent.published[i].Data, &data); err != nil {
			t.Fatal(err)
		}
		key, _ := data["idempotency_key"].(string)
		if data["plan_id"] != "m" || !strings.HasPrefix(key, "ord-2:"+what+":") {
			t.Errorf("event %d = %v", i, data)
		}
	}
	if org := theOrg(t, db); org.PlanID != "s" || org.OrderID != "ord-1" {
		t.Errorf("record before the outcome = %+v", org)
	}
	orderEnds(t, h, "ord-2", "")
	org := theOrg(t, db)
	if org.PlanID != "m" || org.PackageSKU != "plan.m" || org.OrderID != "ord-2" || !reflect.DeepEqual(org.AddOns, []string{"addon.dedicated-ip"}) ||
		!reflect.DeepEqual(org.AppStates, map[string]string{"app-wp": appStateUninstalling, "app-gh": appStateInstalling}) {
		t.Errorf("record = %+v", org)
	}

	// Offered again, and an older order offered late: both are answered as being
	// there, and nothing happens a second time.
	for _, late := range []string{ord2, `{"order_id":"ord-0","package_sku":"plan.s","ordered_at":"2026-11-01T09:30:00Z","change":{}}`} {
		code, answer := offerOrder(t, h, late)
		if code != http.StatusOK || !strings.Contains(late, answer["order_id"].(string)) || len(sent.published) != 3 {
			t.Errorf("offered late: %d %v, %d events", code, answer, len(sent.published))
		}
	}
	if org := theOrg(t, db); org.PlanID != "m" || org.OrderID != "ord-2" {
		t.Errorf("record after the late offers = %+v", org)
	}
}

// failsAt fails the n-th message; the ones before it are taken.
type failsAt struct {
	recordingProducer
	n int
}

func (p *failsAt) Publish(ctx context.Context, topic string, e *events.Event) error {
	if len(p.published) == p.n {
		return failingProducer{}.Publish(ctx, topic, e)
	}
	return p.recordingProducer.Publish(ctx, topic, e)
}

// An order is on the record only when all its events have left; until then
// billing keeps offering it, and the Organization is as it was.
func TestAChangeOrderIsDoneOnlyWhenItsEventsLeft(t *testing.T) {
	for n := range 3 {
		h, db, sent := changeService(t, ownersOrg())
		h.Producer = &failsAt{n: n}
		if code, answer := offerOrder(t, h, ord2); code != http.StatusServiceUnavailable || answer["order_id"] != nil {
			t.Fatalf("event %d is not taken: %d %v, want 503", n, code, answer)
		}
		if org := theOrg(t, db); org.PlanID != "s" || org.OrderID != "ord-1" || len(org.AppStates) > 0 ||
			org.PendingOrder == nil || org.PendingOrder.SentAt != nil ||
			!reflect.DeepEqual(org.Apps, []string{"app-wp", "app-my"}) || !reflect.DeepEqual(org.AddOns, []string{"addon.backup"}) {
			t.Fatalf("event %d is not taken, and the record says: %+v", n, org)
		}
		h.Producer = sent
		code, _ := offerOrder(t, h, ord2)
		orderEnds(t, h, "ord-2", "")
		if code != http.StatusOK || len(sent.published) != 3 || theOrg(t, db).OrderID != "ord-2" {
			t.Errorf("offered again after event %d: %d, events %v", n, code, eventTypes(sent))
		}
	}
}

// What is not settled, does not say when it was placed, or has nothing to
// change is never applied, and the answer names no order.
func TestAChangeOrderThatCannotBeApplied(t *testing.T) {
	for name, tc := range map[string]struct {
		org  store.Tenant
		body string
		want int
	}{
		"deleted":             {on(statusDeleted, nil), ord2, 200},
		"not paid yet":        {on(statusPendingPayment, nil), ord2, 503},
		"no order is named":   {ownersOrg(), `{"package_sku":"plan.m","ordered_at":"2026-11-02T09:30:00Z","change":{}}`, 503},
		"no time of an order": {ownersOrg(), `{"order_id":"ord-2","package_sku":"plan.m","change":{}}`, 503},
	} {
		t.Run(name, func(t *testing.T) {
			h, db, sent := changeService(t, tc.org)
			code, answer := offerOrder(t, h, tc.body)
			if _, names := answer["order_id"]; code != tc.want || names || len(sent.published) > 0 {
				t.Errorf("answer %d %v, events %v", code, answer, eventTypes(sent))
			}
			if org := theOrg(t, db); org.PlanID != "s" || org.OrderID != "ord-1" || org.Status != tc.org.Status {
				t.Errorf("record = %+v", org)
			}
		})
	}
	t.Run("no record", func(t *testing.T) {
		h, _ := handlerOver(t, &fakeDatabase{}, true)
		if code, answer := offerOrder(t, h, ord2); code != http.StatusNotFound || answer["error"] == nil {
			t.Errorf("answer = %d %v, want 404", code, answer)
		}
	})
}

// A sovereign-admin starts a failed Organization whose newest paid order is a
// change that did not get through: the change goes out before the start.
func TestARelaunchAppliesTheNewestChangeFirst(t *testing.T) {
	h, db, sent := changeService(t, on(statusFailed, nil))
	billing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(ord2)) }))
	t.Cleanup(billing.Close)
	h.BillingURL = billing.URL
	code, answer := send(h.Routes(), http.MethodPut, "/tenant/admin/tenants/t-1/status", `{"status":"provisioning"}`)
	if code/100 != 2 {
		t.Fatalf("relaunch: %d %s", code, answer)
	}
	if got := eventTypes(sent); len(got) < 4 || got[0] != "tenant.order_applied" || len(eventsByType(sent.published, "tenant.created")) != 1 {
		t.Errorf("events = %v, want the change first and one start", got)
	}
	if org := theOrg(t, db); org.PlanID != "m" || org.OrderID != "ord-2" || org.Status != statusProvisioning {
		t.Errorf("record = %+v", org)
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
		"on its way in":          {apps: []string{"app-gh"}, states: map[string]string{"app-gh": appStateInstalling}, ordered: []string{"ghost"}, result: []string{"app-gh"}},
		"on its way out":         {apps: []string{"app-gh"}, states: map[string]string{"app-gh": appStateUninstalling}, ordered: []string{"ghost"}, result: []string{"app-gh"}, blocked: []string{"ghost"}},
		"asked to go twice":      {apps: []string{"app-gh"}, states: map[string]string{"app-gh": appStateUninstalling}, gone: []string{"ghost"}, result: []string{"app-gh"}},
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
