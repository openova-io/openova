package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/tenant/catalog"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// offerDoc is a committed offer as billing serves it on GET /billing/offer:
// two plan packages and one package that is not a plan.
const offerDoc = `{"currency":"OMR","packages":[
 {"sku":"plan.s","name":"S","price_month":"2.490","shape":{"vcpu":2,"memory_gb":4,"disk_gb":50}},
 {"sku":"plan.m","name":"M","price_month":"4.490","shape":{"vcpu":4,"memory_gb":8,"disk_gb":100}},
 {"sku":"bundle.s","name":"not a plan","shape":{"vcpu":64}}
]}`

// oldCatalogID is the plan_id of an Organization bought before 13 December:
// the storefront sent the catalog service's plan id, not a plan of the offer.
const oldCatalogID = "6650f0c1a2b3c4d5e6f70809"

// offerServer serves body with status on /billing/offer and counts the reads.
func offerServer(t *testing.T, status int, body string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/billing/offer" {
			http.NotFound(w, r)
			return
		}
		hits.Add(1)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// threeCores is an install of one app needing 3 vCPU: over plan s (2 vCPU),
// within plan m (4 vCPU).
func threeCores() ([]string, map[string]*catalog.App, []catalog.App) {
	apps := []catalog.App{{ID: "app-wp", Slug: "wordpress", CpuMilli: 3000, RamMB: 1024, DiskGB: 10, Deployable: true}}
	return []string{"app-wp"}, map[string]*catalog.App{"app-wp": &apps[0]}, apps
}

// oneCore is an install of one app needing 1 vCPU: within plan s.
func oneCore() ([]string, map[string]*catalog.App, []catalog.App) {
	apps := []catalog.App{{ID: "app-blog", Slug: "ghost", CpuMilli: 1000, RamMB: 512, DiskGB: 5, Deployable: true}}
	return []string{"app-blog"}, map[string]*catalog.App{"app-blog": &apps[0]}, apps
}

func decode(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("response is not JSON: %v (%q)", err, rec.Body.String())
	}
	return out
}

// A plan slug resolves against the offer and its package's shape caps the
// install: over capacity answers 409 with the upgrade suggestion, as before.
// A stored "plan.m" resolves as "m".
func TestPlanAllows_SlugResolvesAndTheCapApplies(t *testing.T) {
	srv, _ := offerServer(t, http.StatusOK, offerDoc)
	h := &Handler{Offer: catalog.NewOffer(srv.URL)}
	toDeploy, byID, apps := threeCores()

	rec := httptest.NewRecorder()
	if h.planAllows(context.Background(), rec, "s", "", nil, toDeploy, byID, apps) {
		t.Fatalf("plan s (2 vCPU) allowed an install of 3 vCPU")
	}
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", rec.Code)
	}
	body := decode(t, rec)
	if body["error"] != "plan capacity exceeded" || body["upgrade_suggestion"] != "m" {
		t.Fatalf("body = %v, want plan capacity exceeded with upgrade_suggestion m", body)
	}

	for _, stored := range []string{"M", "plan.m"} {
		rec = httptest.NewRecorder()
		if !h.planAllows(context.Background(), rec, stored, "", nil, toDeploy, byID, apps) {
			t.Fatalf("plan %q (4 vCPU) refused an install of 3 vCPU: %d %s", stored, rec.Code, rec.Body.String())
		}
	}
}

// An Organization bought before 13 December holds the old catalog id in
// plan_id and its plan in package_sku: the package_sku is the authority, so it
// installs within the cap of plan s and is refused over it.
func TestPlanAllows_AnOldCatalogIDIsCappedByThePackageSKU(t *testing.T) {
	srv, _ := offerServer(t, http.StatusOK, offerDoc)
	h := &Handler{Offer: catalog.NewOffer(srv.URL)}

	toDeploy, byID, apps := oneCore()
	rec := httptest.NewRecorder()
	if !h.planAllows(context.Background(), rec, oldCatalogID, "plan.s", nil, toDeploy, byID, apps) {
		t.Fatalf("plan_id %q with package_sku plan.s refused an install of 1 vCPU: %d %s", oldCatalogID, rec.Code, rec.Body.String())
	}

	toDeploy, byID, apps = threeCores()
	rec = httptest.NewRecorder()
	if h.planAllows(context.Background(), rec, oldCatalogID, "plan.s", nil, toDeploy, byID, apps) {
		t.Fatalf("plan_id %q with package_sku plan.s (2 vCPU) allowed an install of 3 vCPU", oldCatalogID)
	}
	if body := decode(t, rec); rec.Code != http.StatusConflict || body["error"] != "plan capacity exceeded" {
		t.Fatalf("status = %d, body = %v, want 409 plan capacity exceeded", rec.Code, body)
	}
}

// The package_sku wins over a different plan of the offer in plan_id.
func TestPlanAllows_ThePackageSKUWinsOverPlanID(t *testing.T) {
	srv, _ := offerServer(t, http.StatusOK, offerDoc)
	h := &Handler{Offer: catalog.NewOffer(srv.URL)}
	toDeploy, byID, apps := threeCores()

	rec := httptest.NewRecorder()
	if h.planAllows(context.Background(), rec, "m", "plan.s", nil, toDeploy, byID, apps) {
		t.Fatalf("plan_id m with package_sku plan.s allowed 3 vCPU: plan_id won over the package_sku")
	}
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", rec.Code)
	}

	rec = httptest.NewRecorder()
	if !h.planAllows(context.Background(), rec, "s", "plan.m", nil, toDeploy, byID, apps) {
		t.Fatalf("plan_id s with package_sku plan.m refused 3 vCPU: %d %s", rec.Code, rec.Body.String())
	}
}

// An old catalog id with no package_sku is refused with 409 plan-unknown, and
// the message names the way out.
func TestPlanAllows_AnOldCatalogIDWithoutPackageSKUNamesTheWayOut(t *testing.T) {
	srv, _ := offerServer(t, http.StatusOK, offerDoc)
	h := &Handler{Offer: catalog.NewOffer(srv.URL)}
	toDeploy, byID, apps := oneCore()

	rec := httptest.NewRecorder()
	if h.planAllows(context.Background(), rec, oldCatalogID, "", nil, toDeploy, byID, apps) {
		t.Fatalf("plan_id %q without package_sku installed", oldCatalogID)
	}
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", rec.Code)
	}
	body := decode(t, rec)
	want := "The plan of this organization is not a plan of the offer; an order or a sovereign-admin sets a plan of the offer."
	if body["error"] != "plan-unknown" || body["message"] != want {
		t.Fatalf("body = %v, want plan-unknown with the message %q", body, want)
	}
}

// A row whose plan is not a plan package of the offer is refused with 409
// plan-unknown, never treated as no limit: an old catalog id, a malformed
// slug, the sku of a package that is not a plan, and a row whose only value
// is a package_sku that is not a plan.
func TestPlanAllows_AnUnknownPlanIsRefused(t *testing.T) {
	srv, _ := offerServer(t, http.StatusOK, offerDoc)
	h := &Handler{Offer: catalog.NewOffer(srv.URL)}
	toDeploy, byID, apps := threeCores()

	for _, row := range []struct{ planID, sku string }{
		{oldCatalogID, ""},
		{"plan-s", ""},
		{"bundle.s", ""},
		{"", "bundle.s"},
		{oldCatalogID, "bundle.s"},
	} {
		rec := httptest.NewRecorder()
		if h.planAllows(context.Background(), rec, row.planID, row.sku, nil, toDeploy, byID, apps) {
			t.Fatalf("plan_id %q package_sku %q is not in the offer and the install went on", row.planID, row.sku)
		}
		if rec.Code != http.StatusConflict {
			t.Fatalf("plan_id %q package_sku %q: status = %d, want 409", row.planID, row.sku, rec.Code)
		}
		if body := decode(t, rec); body["error"] != "plan-unknown" {
			t.Fatalf("plan_id %q package_sku %q: body = %v, want error plan-unknown", row.planID, row.sku, body)
		}
	}
}

// An offer that cannot be read answers 502 and the install does not go on.
func TestPlanAllows_AnUnreachableOfferIs502(t *testing.T) {
	down, _ := offerServer(t, http.StatusServiceUnavailable, `{"error":"offer-unavailable"}`)
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	toDeploy, byID, apps := threeCores()

	for name, h := range map[string]*Handler{
		"offer 503":           {Offer: catalog.NewOffer(down.URL)},
		"billing unreachable": {Offer: catalog.NewOffer(closed.URL)},
		"no offer reader":     {},
	} {
		rec := httptest.NewRecorder()
		if h.planAllows(context.Background(), rec, oldCatalogID, "plan.s", nil, toDeploy, byID, apps) {
			t.Fatalf("%s: the install went on without the offer", name)
		}
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("%s: status = %d, want 502", name, rec.Code)
		}
	}
}

// A row with an empty plan_id AND an empty package_sku is the internal
// Organization: no cap, and the offer is not read.
func TestPlanAllows_AnEmptyPlanHasNoCap(t *testing.T) {
	srv, hits := offerServer(t, http.StatusOK, offerDoc)
	h := &Handler{Offer: catalog.NewOffer(srv.URL)}
	toDeploy, byID, apps := threeCores()

	rec := httptest.NewRecorder()
	if !h.planAllows(context.Background(), rec, "  ", " ", nil, toDeploy, byID, apps) {
		t.Fatalf("an empty plan refused the install: %d %s", rec.Code, rec.Body.String())
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("an empty plan read the offer %d times, want 0", n)
	}
}

// The writers of the plan field store the slug: a package sku becomes its
// slug, and the value is trimmed and lower-cased.
func TestPlanSlug_TheStoredFormIsTheSlug(t *testing.T) {
	for in, want := range map[string]string{
		"m":         "m",
		" M ":       "m",
		"plan.XL":   "xl",
		"":          "",
		"catalogid": "catalogid",
	} {
		if got := planSlug(in); got != want {
			t.Errorf("planSlug(%q) = %q, want %q", in, got, want)
		}
	}
}

func ptr(s string) *string { return &s }

// asRole is the context of a signed-in caller with the given role.
func asRole(role string) context.Context {
	return middleware.WithClaims(context.Background(), map[string]any{"sub": "user-9", "role": role})
}

// PUT /organizations/{id} by a sovereign-admin stores a plan of the offer as
// its slug, its sku as the package, and the other fields of the body.
func TestApplyOrgUpdate_APlanOfTheOfferIsStoredAsItsSlug(t *testing.T) {
	srv, _ := offerServer(t, http.StatusOK, offerDoc)
	h := &Handler{Offer: catalog.NewOffer(srv.URL)}

	for in, want := range map[string]string{"plan.M": "m", "s": "s"} {
		row := &store.Tenant{Name: "Old", PlanID: oldCatalogID}
		rec := httptest.NewRecorder()
		if !h.applyOrgUpdate(asRole("superadmin"), rec, row, orgUpdate{Name: ptr("New"), PlanID: ptr(in)}) {
			t.Fatalf("plan_id %q of the offer was refused: %d %s", in, rec.Code, rec.Body.String())
		}
		if row.PlanID != want || row.PackageSKU != "plan."+want || row.Name != "New" {
			t.Fatalf("plan_id %q: record = {Name:%q PlanID:%q PackageSKU:%q}, want {Name:New PlanID:%q}", in, row.Name, row.PlanID, row.PackageSKU, want)
		}
	}
}

// PUT /organizations/{id} with a plan_id that is not a plan of the offer
// answers 422 plan-unknown, and the record UpdateOrg would write is left as
// stored: no field of the body is applied.
func TestApplyOrgUpdate_AnUnknownPlanIs422AndNothingIsWritten(t *testing.T) {
	srv, _ := offerServer(t, http.StatusOK, offerDoc)
	h := &Handler{Offer: catalog.NewOffer(srv.URL)}

	for _, in := range []string{oldCatalogID, "bundle.s", "xxl"} {
		row := &store.Tenant{Name: "Old", PlanID: "s"}
		before := *row
		rec := httptest.NewRecorder()
		if h.applyOrgUpdate(asRole("superadmin"), rec, row, orgUpdate{Name: ptr("New"), PlanID: ptr(in)}) {
			t.Fatalf("plan_id %q is not a plan of the offer and the update went on", in)
		}
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("plan_id %q: status = %d, want 422", in, rec.Code)
		}
		if body := decode(t, rec); body["error"] != "plan-unknown" {
			t.Fatalf("plan_id %q: body = %v, want error plan-unknown", in, body)
		}
		if !reflect.DeepEqual(*row, before) {
			t.Fatalf("plan_id %q: the record changed on a refusal: %+v", in, *row)
		}
	}
}

// PUT /organizations/{id} with a plan_id while the offer cannot be read
// answers 502, and the record is left as stored.
func TestApplyOrgUpdate_AnUnreachableOfferIs502AndNothingIsWritten(t *testing.T) {
	down, _ := offerServer(t, http.StatusServiceUnavailable, `{"error":"offer-unavailable"}`)
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()

	for name, h := range map[string]*Handler{
		"offer 503":           {Offer: catalog.NewOffer(down.URL)},
		"billing unreachable": {Offer: catalog.NewOffer(closed.URL)},
		"no offer reader":     {},
	} {
		row := &store.Tenant{Name: "Old", PlanID: oldCatalogID}
		before := *row
		rec := httptest.NewRecorder()
		if h.applyOrgUpdate(asRole("superadmin"), rec, row, orgUpdate{Name: ptr("New"), PlanID: ptr("s")}) {
			t.Fatalf("%s: the update went on without the offer", name)
		}
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("%s: status = %d, want 502", name, rec.Code)
		}
		if !reflect.DeepEqual(*row, before) {
			t.Fatalf("%s: the record changed on a refusal: %+v", name, *row)
		}
	}
}
