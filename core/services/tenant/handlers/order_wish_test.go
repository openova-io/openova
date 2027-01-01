package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/tenant/catalog"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// wishOffer sells two plans; plan s takes a backup, plan m also an own address.
const wishOffer = `{"currency":"OMR","packages":[{"sku":"plan.s"},{"sku":"plan.m"},{"sku":"bundle.s"}],"features":[
 {"addon_sku":"addon.backup","cells":{"plan.s":{"state":"optional"},"plan.m":{"state":"optional"}}},
 {"addon_sku":"addon.dedicated-ip","cells":{"plan.m":{"state":"optional"}}}]}`

// soldOffer reads wishOffer.
func soldOffer(t *testing.T) *catalog.Offer {
	t.Helper()
	offer, _ := offerServer(t, http.StatusOK, wishOffer)
	return catalog.NewOffer(offer.URL)
}

func TestCheckOrderWish_WhatTheOfferDoesNotHoldIsRefused(t *testing.T) {
	h := &Handler{Offer: soldOffer(t)}
	for name, tc := range map[string]struct {
		body createOrgRequest
		want string
	}{
		"no plan":                     {createOrgRequest{}, "plan-required"},
		"an unknown plan":             {createOrgRequest{PlanID: "xxl"}, "plan-unknown"},
		"a package that is no plan":   {createOrgRequest{PackageSKU: "bundle.s"}, "plan-unknown"},
		"two different plans":         {createOrgRequest{PlanID: "s", PackageSKU: "plan.m"}, "plan-mismatch"},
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
	h := &Handler{Offer: soldOffer(t)}
	for _, body := range []createOrgRequest{
		{PlanID: "plan.M", AddOns: []string{"waf", "ADDON.Backup", "addon.dedicated-ip"}},
		{PackageSKU: " PLAN.m ", AddOns: []string{"addon.backup", "addon.dedicated-ip", "addon.backup"}},
	} {
		rec := httptest.NewRecorder()
		if !h.checkOrderWish(context.Background(), rec, &body) {
			t.Fatalf("refused: %d %s", rec.Code, rec.Body)
		}
		want := createOrgRequest{PlanID: "m", PackageSKU: "plan.m", AddOns: []string{"addon.backup", "addon.dedicated-ip"}}
		if !reflect.DeepEqual(body, want) {
			t.Errorf("wish = %+v\nwant   %+v", body, want)
		}
	}
}

func TestCheckOrderWish_AnOfferThatCannotBeReadIs502(t *testing.T) {
	for name, h := range map[string]*Handler{
		"no offer reader":   {},
		"offer unreachable": {Offer: catalog.NewOffer("http://127.0.0.1:1")},
	} {
		rec := httptest.NewRecorder()
		if h.checkOrderWish(context.Background(), rec, &createOrgRequest{PlanID: "s"}) || rec.Code != http.StatusBadGateway {
			t.Errorf("%s: status = %d, want 502", name, rec.Code)
		}
	}
}

// as sends a request as the user with the platform role.
func as(t *testing.T, h *Handler, user, role, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req = req.WithContext(middleware.WithClaims(context.Background(), map[string]any{"sub": user, "role": role}))
	req.Header.Set("Authorization", "Bearer the-caller")
	rec := httptest.NewRecorder()
	h.Routes().ServeHTTP(rec, req)
	return rec
}

// theOrg is the one stored Organization.
func theOrg(t *testing.T, db *fakeDatabase) store.Tenant {
	t.Helper()
	docs := db.all("tenants")
	if len(docs) != 1 {
		t.Fatalf("%d Organizations are stored, want one", len(docs))
	}
	raw, err := bson.Marshal(docs[0])
	if err != nil {
		t.Fatal(err)
	}
	var org store.Tenant
	if err := bson.Unmarshal(raw, &org); err != nil {
		t.Fatal(err)
	}
	return org
}

// A new Organization waits for its order whatever the request says, also of a
// sovereign-admin, and what the request says about an order or a payment is not
// stored. What it gets is what the settled order says: a plan, an application
// or an add-on only the browser named is gone, and the order told twice is one
// Organization with one set.
func TestANewOrganizationGetsWhatItsOrderSays(t *testing.T) {
	const wish = `{"slug":"newco","name":"New","plan_id":"m","apps":["wordpress","ghost"],"addons":["addon.backup","addon.dedicated-ip"],
	 "order_id":"ord-x","price_source":"offer:x","prepaid_amount":"99.000","status":"active","ordered_at":"2026-11-02T09:30:00Z"}`
	for _, role := range []string{"member", "superadmin"} {
		db := &fakeDatabase{}
		h, starts := handlerOver(t, db, true)
		h.Offer = soldOffer(t)
		if rec := as(t, h, "u-9", role, http.MethodPost, "/organizations", wish); rec.Code != http.StatusCreated {
			t.Fatalf("%s: %d %s", role, rec.Code, rec.Body)
		}
		org := theOrg(t, db)
		if org.Status != statusPendingPayment || org.PlanID != "m" || org.PackageSKU != "plan.m" || len(org.Apps) != 2 || len(org.AddOns) != 2 {
			t.Errorf("%s: the wish was not kept: %+v", role, org)
		}
		if org.OrderID != "" || org.PriceSource != "" || org.PrepaidAmount != "" || starts.count() != 0 {
			t.Errorf("%s: the request wrote an order: %+v", role, org)
		}

		const order = `{"order_id":"ord-1","package_sku":"plan.s","price_source":"offer:1","prepaid_amount":"2.490","addons":["addon.backup"],
		 "cart":{"plan_id":"s","apps":["wordpress"],"addons":["addon.backup"]}}`
		for range 2 {
			if rec := as(t, h, "", "", http.MethodPost, "/tenant/internal/tenants/"+org.ID+"/launch", order); rec.Code != http.StatusOK {
				t.Fatalf("%s: the settlement: %d %s", role, rec.Code, rec.Body)
			}
		}
		org = theOrg(t, db)
		if org.PlanID != "s" || org.PackageSKU != "plan.s" || org.OrderID != "ord-1" || org.PrepaidAmount != "2.490" ||
			!reflect.DeepEqual(org.Apps, []string{"wordpress"}) || !reflect.DeepEqual(org.AddOns, []string{"addon.backup"}) {
			t.Errorf("%s: the Organization holds %+v, want what was ordered", role, org)
		}
		if starts.count() != 1 {
			t.Errorf("%s: %d starts of an order told twice, want one", role, starts.count())
		}
	}
}

// A create request whose plan, application or add-on is not offered writes nothing.
func TestCreateOrg_AnUnknownWishWritesNothing(t *testing.T) {
	for name, fields := range map[string]string{
		"no plan":           `"apps":[]`,
		"an empty plan":     `"plan_id":""`,
		"an unknown plan":   `"plan_id":"xxl"`,
		"an unknown app":    `"plan_id":"s","apps":["nope"]`,
		"an unknown add-on": `"plan_id":"s","addons":["addon.nope"]`,
	} {
		db := &fakeDatabase{}
		h, _ := handlerOver(t, db, true)
		h.Offer = soldOffer(t)
		rec := as(t, h, "u-9", "member", http.MethodPost, "/organizations", `{"slug":"newco","name":"New",`+fields+`}`)
		if rec.Code != http.StatusUnprocessableEntity || len(db.all("tenants")) != 0 {
			t.Errorf("%s: answer = %d %s, %d organizations written, want 422 and none", name, rec.Code, rec.Body, len(db.all("tenants")))
		}
	}
}

// Each field an order decides: a change by the owner, without an order, leaves
// the record as it was, also on a record from before the offer (no package) and
// while the order is not settled.
func TestUpdateOrg_AChangeWithoutAnOrderLeavesTheRecord(t *testing.T) {
	beforeTheOffer := acme(statusActive)
	beforeTheOffer.PlanID, beforeTheOffer.PackageSKU = oldCatalogID, ""
	for rowName, row := range map[string]store.Tenant{
		"running": acme(statusActive), "before the offer": beforeTheOffer, "unsettled": acme(statusPendingPayment),
	} {
		for name, field := range map[string]string{
			"plan":         `"plan_id":"m"`,
			"empty plan":   `"plan_id":""`,
			"applications": `"apps":["app-blog","app-wp"]`,
			"add-ons":      `"addons":["addon.backup"]`,
		} {
			t.Run(rowName+", "+name, func(t *testing.T) {
				db := &fakeDatabase{}
				putWithMembers(t, db, row)
				h, _ := handlerOver(t, db, true)
				before := theOrg(t, db)
				rec := as(t, h, "u-1", "member", http.MethodPut, "/organizations/t-1", `{"name":"New",`+field+`}`)
				if rec.Code != http.StatusBadRequest || !reflect.DeepEqual(theOrg(t, db), before) {
					t.Errorf("answer %d %s, record %+v; want 400 and no change", rec.Code, rec.Body, theOrg(t, db))
				}
			})
		}
	}
}

// A sovereign-admin sets a plan of the offer, without being a member; the
// record holds it as its slug and its sku, and nothing else of it changes.
func TestUpdateOrg_ASovereignAdminSetsThePlan(t *testing.T) {
	for _, tc := range []struct {
		user, role, plan, status string
		want                     int
		code                     string
	}{
		{"admin-7", "superadmin", "m", statusActive, http.StatusOK, ""},
		{"admin-7", "superadmin", "plan.M", statusActive, http.StatusOK, ""},
		{"admin-7", "superadmin", "", statusActive, http.StatusUnprocessableEntity, "plan-required"},
		{"admin-7", "superadmin", "xxl", statusActive, http.StatusUnprocessableEntity, "plan-unknown"},
		{"admin-7", "superadmin", "m", statusDeleted, http.StatusConflict, ""},
		{"admin-7", "member", "m", statusActive, http.StatusForbidden, ""},
	} {
		t.Run(tc.role+" "+tc.plan+" "+tc.status, func(t *testing.T) {
			db := &fakeDatabase{}
			putWithMembers(t, db, acme(tc.status))
			h, _ := handlerOver(t, db, true)
			body, _ := json.Marshal(map[string]string{"plan_id": tc.plan})
			rec := as(t, h, tc.user, tc.role, http.MethodPut, "/organizations/t-1", string(body))
			if rec.Code != tc.want || tc.code != "" && decode(t, rec)["error"] != tc.code {
				t.Fatalf("answer %d %s, want %d %s", rec.Code, rec.Body, tc.want, tc.code)
			}
			want := acme(tc.status)
			if tc.want == http.StatusOK {
				want.PlanID, want.PackageSKU = "m", "plan.m"
			}
			if org := theOrg(t, db); org.PlanID != want.PlanID || org.PackageSKU != want.PackageSKU ||
				!reflect.DeepEqual(org.Apps, want.Apps) || org.Status != want.Status || org.Name != want.Name {
				t.Errorf("record = %+v, want %+v", org, want)
			}
		})
	}
	// Without a plan in the body a sovereign-admin is an ordinary caller.
	db := &fakeDatabase{}
	putWithMembers(t, db, acme(statusActive))
	h, _ := handlerOver(t, db, true)
	if rec := as(t, h, "admin-7", "superadmin", http.MethodPut, "/organizations/t-1", `{"name":"New"}`); rec.Code != http.StatusForbidden {
		t.Errorf("a name of a stranger's Organization: %d, want 403", rec.Code)
	}
}
