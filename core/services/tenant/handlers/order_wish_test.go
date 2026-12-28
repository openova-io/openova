package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/tenant/catalog"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// wishOffer sells two plans; plan s takes a backup, plan m also an own address.
const wishOffer = `{"currency":"OMR","packages":[{"sku":"plan.s"},{"sku":"plan.m"},{"sku":"bundle.s"}],"features":[
 {"addon_sku":"addon.backup","cells":{"plan.s":{"state":"optional"},"plan.m":{"state":"optional"}}},
 {"addon_sku":"addon.dedicated-ip","cells":{"plan.m":{"state":"optional"}}}]}`

// withCatalog gives h an offer and an app catalog of one app.
func withCatalog(t *testing.T, h *Handler) *Handler {
	t.Helper()
	offer, _ := offerServer(t, http.StatusOK, wishOffer)
	apps := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[{"id":"app-wp","slug":"wordpress"}]`))
	}))
	t.Cleanup(apps.Close)
	h.Offer = catalog.NewOffer(offer.URL)
	h.Catalog = &catalog.Client{BaseURL: apps.URL, HTTP: apps.Client()}
	return h
}

func TestCheckOrderWish_WhatTheCatalogDoesNotHoldIsRefused(t *testing.T) {
	h := withCatalog(t, &Handler{})
	for name, tc := range map[string]struct {
		body createOrgRequest
		want string
	}{
		"no plan":                     {createOrgRequest{}, "plan-required"},
		"an unknown plan":             {createOrgRequest{PlanID: "xxl"}, "plan-unknown"},
		"a package that is no plan":   {createOrgRequest{PackageSKU: "bundle.s"}, "plan-unknown"},
		"two different plans":         {createOrgRequest{PlanID: "s", PackageSKU: "plan.m"}, "plan-mismatch"},
		"an unknown app":              {createOrgRequest{PlanID: "s", Apps: []string{"wordpress", "nope"}}, "app-unknown"},
		"an unknown add-on":           {createOrgRequest{PlanID: "s", AddOns: []string{"addon.nope"}}, "addon-unknown"},
		"an add-on of the other plan": {createOrgRequest{PlanID: "s", AddOns: []string{"addon.dedicated-ip"}}, "addon-unknown"},
	} {
		t.Run(name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			if h.checkOrderWish(context.Background(), rec, &tc.body) {
				t.Fatalf("accepted: %+v", tc.body)
			}
			if body := decode(t, rec); rec.Code != http.StatusUnprocessableEntity || body["error"] != tc.want {
				t.Errorf("answer = %d %v, want 422 %s", rec.Code, body, tc.want)
			}
		})
	}
}

func TestCheckOrderWish_TheWishIsKeptInItsOneForm(t *testing.T) {
	h := withCatalog(t, &Handler{})
	body := createOrgRequest{PlanID: "plan.M", Apps: []string{"app-wp", "wordpress", "sandbox"},
		AddOns: []string{"waf", "ADDON.Backup", "addon.dedicated-ip"}}
	rec := httptest.NewRecorder()
	if !h.checkOrderWish(context.Background(), rec, &body) {
		t.Fatalf("refused: %d %s", rec.Code, rec.Body)
	}
	want := createOrgRequest{PlanID: "m", PackageSKU: "plan.m", Apps: []string{"app-wp", "wordpress", "sandbox"},
		AddOns: []string{"addon.backup", "addon.dedicated-ip"}}
	if !reflect.DeepEqual(body, want) {
		t.Errorf("wish = %+v\nwant   %+v", body, want)
	}
}

func TestCheckOrderWish_ACatalogThatCannotBeReadIs502(t *testing.T) {
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	noApps := withCatalog(t, &Handler{})
	noApps.Catalog = &catalog.Client{BaseURL: down.URL, HTTP: http.DefaultClient}
	noReader := withCatalog(t, &Handler{})
	noReader.Catalog = nil
	for name, h := range map[string]*Handler{
		"no offer reader":   {},
		"offer unreachable": {Offer: catalog.NewOffer(down.URL)},
		"apps unreachable":  noApps,
		"no app reader":     noReader,
	} {
		rec := httptest.NewRecorder()
		body := createOrgRequest{PlanID: "s", Apps: []string{"wordpress"}}
		if h.checkOrderWish(context.Background(), rec, &body) || rec.Code != http.StatusBadGateway {
			t.Errorf("%s: status = %d, want 502", name, rec.Code)
		}
	}
}

// createOver sends body to the create handler as a caller with the given role
// and returns the answer and the organizations that were written.
func createOver(t *testing.T, role, body string) (*httptest.ResponseRecorder, []bson.Raw) {
	t.Helper()
	h, commands := overDatabase(t, boughtOrg())
	withCatalog(t, h)
	req := httptest.NewRequest(http.MethodPost, "/tenant/orgs", strings.NewReader(body))
	req = req.WithContext(middleware.WithClaims(req.Context(), map[string]any{"sub": "user-9", "role": role}))
	rec := httptest.NewRecorder()
	h.CreateOrg(rec, req)
	var orgs []bson.Raw
	for _, c := range commands("insert") {
		if c.Lookup("insert").StringValue() == "tenants" {
			orgs = append(orgs, c.Lookup("documents", "0").Document())
		}
	}
	return rec, orgs
}

// A new Organization waits for its order whatever the request says, and what
// the request says about an order or a payment is not stored.
func TestCreateOrg_ANewOrganizationWaitsForItsOrder(t *testing.T) {
	const body = `{"slug":"newco","name":"New","plan_id":"m","apps":["wordpress"],"addons":["addon.backup"],
	 "order_id":"ord-x","price_source":"offer:x","prepaid_amount":"99.000"}`
	rec, orgs := createOver(t, "member", body)
	if rec.Code != http.StatusCreated || len(orgs) != 1 {
		t.Fatalf("answer = %d %s, %d organizations written, want 201 and 1", rec.Code, rec.Body, len(orgs))
	}
	var row store.Tenant
	if err := bson.Unmarshal(orgs[0], &row); err != nil {
		t.Fatal(err)
	}
	if row.Status != statusPendingPayment {
		t.Errorf("status = %q, want %q", row.Status, statusPendingPayment)
	}
	if row.PlanID != "m" || row.PackageSKU != "plan.m" || !reflect.DeepEqual(row.Apps, []string{"wordpress"}) || !reflect.DeepEqual(row.AddOns, []string{"addon.backup"}) {
		t.Errorf("the wish was not kept: %+v", row)
	}
	if row.OrderID != "" || row.PriceSource != "" || row.PrepaidAmount != "" || row.OrderedAt != nil {
		t.Errorf("the request wrote an order: %+v", row)
	}
}

// A create request whose plan, app or add-on is not in the catalog writes nothing.
func TestCreateOrg_AnUnknownWishWritesNothing(t *testing.T) {
	for name, fields := range map[string]string{
		"an empty plan":     `"plan_id":""`,
		"an unknown plan":   `"plan_id":"xxl"`,
		"an unknown app":    `"plan_id":"s","apps":["nope"]`,
		"an unknown add-on": `"plan_id":"s","addons":["addon.nope"]`,
	} {
		rec, orgs := createOver(t, "member", `{"slug":"newco","name":"New",`+fields+`}`)
		if rec.Code != http.StatusUnprocessableEntity || len(orgs) != 0 {
			t.Errorf("%s: answer = %d %s, %d organizations written, want 422 and none", name, rec.Code, rec.Body, len(orgs))
		}
	}
}

// updateAs sends body as a caller with the given role to PUT /organizations/{id}.
// The superadmin is not a member of the Organization, everyone else is its owner.
func updateAs(t *testing.T, role string, row *store.Tenant, body string) (*httptest.ResponseRecorder, []bson.Raw) {
	t.Helper()
	h, commands := overDatabase(t, row)
	withCatalog(t, h)
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /organizations/{id}", h.UpdateOrg)
	caller := row.OwnerID
	if role == "superadmin" {
		caller = "admin-7"
	}
	req := httptest.NewRequest(http.MethodPut, "/organizations/org-1", strings.NewReader(body))
	req = req.WithContext(middleware.WithClaims(req.Context(), map[string]any{"sub": caller, "role": role}))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec, commands("update")
}

// Each field an order decides: a change by the owner, without an order, leaves
// the record as it was, also on a record from before the offer (no package) and
// while the order is not settled.
func TestUpdateOrg_AChangeWithoutAnOrderLeavesTheRecord(t *testing.T) {
	beforeTheOffer := boughtOrg()
	beforeTheOffer.PlanID, beforeTheOffer.PackageSKU = oldCatalogID, ""
	unsettled := boughtOrg()
	unsettled.Status = statusPendingPayment
	for rowName, row := range map[string]*store.Tenant{"bought": boughtOrg(), "before the offer": beforeTheOffer, "unsettled": unsettled} {
		for name, field := range map[string]string{
			"plan":         `"plan_id":"m"`,
			"empty plan":   `"plan_id":""`,
			"applications": `"apps":["wordpress","ghost"]`,
			"add-ons":      `"addons":["addon.backup","addon.dedicated-ip"]`,
		} {
			t.Run(rowName+", "+name, func(t *testing.T) {
				rec, updates := updateAs(t, "member", row, `{"name":"New",`+field+`}`)
				if rec.Code != http.StatusBadRequest {
					t.Errorf("status = %d %s, want 400", rec.Code, rec.Body)
				}
				if len(updates) != 0 {
					t.Errorf("the refused change reached the database: %v", updates)
				}
			})
		}
	}
}

func TestUpdateOrg_ASovereignAdminChangesThePlan(t *testing.T) {
	rec, updates := updateAs(t, "superadmin", boughtOrg(), `{"plan_id":"m"}`)
	if rec.Code != http.StatusOK || len(updates) != 1 {
		t.Fatalf("answer = %d %s, %d updates, want 200 and 1", rec.Code, rec.Body, len(updates))
	}
	want := bson.M{"name": "Acme", "org_type": "", "industry": "", "custom_domains": bson.A{}, "plan_id": "m", "package_sku": "plan.m"}
	if got := theSet(t, updates[0]); !reflect.DeepEqual(got, want) {
		t.Errorf("written = %v\nwant      %v", got, want)
	}

	rec, updates = updateAs(t, "superadmin", boughtOrg(), `{"plan_id":""}`)
	if body := decode(t, rec); rec.Code != http.StatusUnprocessableEntity || body["error"] != "plan-required" || len(updates) != 0 {
		t.Errorf("an empty plan: answer = %d %v, %d updates, want 422 plan-required and none", rec.Code, body, len(updates))
	}
}

// The settled order replaces the wish of the create request in each field.
func TestApplyLaunchCommerce_TheOrderReplacesTheWish(t *testing.T) {
	at := time.Date(2026, 11, 2, 9, 30, 0, 0, time.UTC)
	row := &store.Tenant{ID: "org-1", PlanID: "xl", PackageSKU: "plan.xl",
		Apps: []string{"wordpress", "odoo"}, AddOns: []string{"addon.backup", "addon.dedicated-ip"}}
	delta := applyLaunchCommerce(row, launchRequest{OrderID: "ord-1", PackageSKU: "plan.s",
		Apps: []string{"wordpress"}, OrderedAt: &at})
	if row.PlanID != "s" || row.PackageSKU != "plan.s" || !reflect.DeepEqual(row.Apps, []string{"wordpress"}) || len(row.AddOns) != 0 {
		t.Errorf("record = %+v, want what was ordered", row)
	}
	want := store.Commerce{PackageSKU: "plan.s", PlanID: "s", OrderID: "ord-1", OrderedAt: &at,
		ReplaceApps: []string{"wordpress"}, ReplaceAddons: []string{}}
	if !reflect.DeepEqual(delta, want) {
		t.Errorf("delta = %+v\nwant    %+v", delta, want)
	}
}

func TestLaterOrder(t *testing.T) {
	at := time.Date(2026, 11, 2, 9, 30, 0, 0, time.UTC)
	full := launchRequest{OrderID: "ord-2", PackageSKU: "plan.m", OrderedAt: &at,
		Apps: []string{"ghost"}, Addons: []string{"addon.backup", "addon.dedicated-ip"}}
	row := boughtOrg()
	after, got, ok := laterOrder(*row, full)
	want := store.Commerce{PackageSKU: "plan.m", PlanID: "m", OrderID: "ord-2", OrderedAt: &at, Addons: []string{"addon.dedicated-ip"}}
	if !ok || !reflect.DeepEqual(got, want) {
		t.Errorf("laterOrder = %+v, %v\nwant         %+v", got, ok, want)
	}
	if after.PlanID != "m" || !reflect.DeepEqual(after.AddOns, []string{"addon.backup", "addon.dedicated-ip"}) {
		t.Errorf("after the order = %+v", after)
	}
	if !reflect.DeepEqual(row, boughtOrg()) {
		t.Errorf("the record read before changed: %+v", row)
	}
	// A change order names the whole purchase: the backup goes, and the limits
	// of a former growth go with the mode it names.
	grown := boughtOrg()
	ceiling := events.GrowCeiling{}
	grown.OverageMode, grown.GrowCeiling, grown.SpendLimitMonth = "grow", &ceiling, "50"
	change := full
	change.Change, change.Addons, change.OverageMode = &orderChange{}, []string{"addon.dedicated-ip"}, "capped"
	after, got, _ = laterOrder(*grown, change)
	if !reflect.DeepEqual(got.ReplaceAddons, []string{"addon.dedicated-ip"}) || got.Addons != nil || !got.ClearGrow ||
		!reflect.DeepEqual(after.AddOns, got.ReplaceAddons) || after.GrowCeiling != nil || after.SpendLimitMonth != "" {
		t.Errorf("change order: delta = %+v\nafter = %+v", got, after)
	}
	change.Addons = nil
	if _, got, _ = laterOrder(*grown, change); got.ReplaceAddons == nil || len(got.ReplaceAddons) != 0 {
		t.Errorf("an order without add-ons replaces them with %#v, want an empty list", got.ReplaceAddons)
	}
	for name, cut := range map[string]func(*launchRequest){
		"no order":   func(r *launchRequest) { r.OrderID = "" },
		"no package": func(r *launchRequest) { r.PackageSKU = "" },
		"no time":    func(r *launchRequest) { r.OrderedAt = nil },
	} {
		body := full
		cut(&body)
		if _, d, ok := laterOrder(*row, body); ok {
			t.Errorf("%s: a later order was made of it: %+v", name, d)
		}
	}
}

// The body of the settlement as billing sends it.
func TestDecodeLaunchRequest_TheAppsAndTheTimeOfTheOrder(t *testing.T) {
	got := decodeLaunchRequest(strings.NewReader(`{"order_id":"o","package_sku":"plan.m","apps":["wordpress"],"ordered_at":"2026-11-02T09:30:00Z"}`), "org-1")
	if !reflect.DeepEqual(got.Apps, []string{"wordpress"}) || got.OrderedAt == nil || !got.OrderedAt.Equal(time.Date(2026, 11, 2, 9, 30, 0, 0, time.UTC)) {
		t.Errorf("decoded = %+v", got)
	}
}
