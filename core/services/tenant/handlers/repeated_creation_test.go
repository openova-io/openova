package handlers

// repeated_creation_test.go — the Organization a customer sends twice at the
// storefront is created once, as long as nobody has paid for it.

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/golang-jwt/jwt/v5"
	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/tenant/store"
)

const cartM = `{"slug":"acme","name":"Acme","plan_id":"m","package_sku":"plan.m","apps":["wordpress"],"addons":["waf"],
	"app_configs":{"wordpress":{"title":"One"}},"defer_launch":true}`

const cartL = `{"slug":"acme","name":"Acme","plan_id":"l","package_sku":"plan.l","apps":["ghost"],"addons":[],
	"app_configs":{"ghost":{"title":"Two"}},"defer_launch":true}`

func creationHandler(t *testing.T) (*Handler, *mongoStandIn, *recordingProducer) {
	t.Helper()
	db, st := newMongoStandIn(t)
	prod := &recordingProducer{}
	return &Handler{Store: st, Producer: prod, DayTwoLocks: NewTenantLocks()}, db, prod
}

// createAs sends the storefront's POST /tenant/orgs as one customer.
func createAs(t *testing.T, h *Handler, user, body string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/tenant/orgs", bytes.NewBufferString(body))
	req = req.WithContext(middleware.WithClaims(req.Context(), jwt.MapClaims{"sub": user, "email": user + "@example.test"}))
	rec := httptest.NewRecorder()
	h.CreateOrg(rec, req)
	var out struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out.ID
}

func launch(t *testing.T, h *Handler, id, body string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/tenant/internal/tenants/"+id+"/launch", bytes.NewBufferString(body))
	req.SetPathValue("id", id)
	rec := httptest.NewRecorder()
	h.InternalLaunchTenant(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("launch: HTTP %d: %s", rec.Code, rec.Body)
	}
}

func TestRepeatedCreation_AfterALostAnswer_OneOrganization(t *testing.T) {
	h, db, _ := creationHandler(t)
	code, first := createAs(t, h, "ann", cartM)
	if code != http.StatusCreated || first == "" {
		t.Fatalf("first creation: HTTP %d, id %q", code, first)
	}
	// The answer never reached the customer, who chose another cart meanwhile.
	code, second := createAs(t, h, "ann", cartL)
	if code != http.StatusCreated || second != first {
		t.Fatalf("second creation: HTTP %d, id %q; want 201 and the same id %q", code, second, first)
	}
	orgs := db.all("tenants")
	if len(orgs) != 1 || orgs[0]["plan_id"] != "l" || !reflect.DeepEqual(orgs[0]["apps"], bson.A{"ghost"}) {
		t.Errorf("Organizations: %v; want one with the cart sent last", orgs)
	}
	if configs := toM(orgs[0]["app_configs"]); len(configs) != 2 {
		t.Errorf("app settings: %v; want those of both carts", configs)
	}
	if members := db.all("members"); len(members) != 1 {
		t.Errorf("members: %v; want the owner once", members)
	}
}

func TestRepeatedCreation_TwoAtOnce_OneOrganization(t *testing.T) {
	h, db, _ := creationHandler(t)
	ids := make([]string, 12)
	var wg sync.WaitGroup
	for i := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, ids[i] = createAs(t, h, "ann", cartM)
		}()
	}
	wg.Wait()
	for _, id := range ids {
		if id == "" || id != ids[0] {
			t.Fatalf("ids %v; want the same one for every request", ids)
		}
	}
	if orgs, members := db.all("tenants"), db.all("members"); len(orgs) != 1 || len(members) != 1 {
		t.Errorf("%d Organizations with %d members; want one with its owner", len(orgs), len(members))
	}
}

func TestRepeatedCreation_TheNameStaysTaken(t *testing.T) {
	h, db, _ := creationHandler(t)
	_, id := createAs(t, h, "ann", cartM)
	immediate := `{"slug":"acme","name":"Acme","plan_id":"m"}`
	for _, tc := range []struct{ name, user, body string }{
		{"for another customer", "bob", cartM},
		{"for a creation that launches at once", "ann", immediate},
	} {
		if code, _ := createAs(t, h, tc.user, tc.body); code != http.StatusConflict {
			t.Errorf("%s: HTTP %d, want 409", tc.name, code)
		}
	}
	launch(t, h, id, `{"order_id":"o1"}`)
	if code, _ := createAs(t, h, "ann", cartM); code != http.StatusConflict {
		t.Errorf("once it is paid: HTTP %d, want 409", code)
	}
	if orgs := db.all("tenants"); len(orgs) != 1 || orgs[0]["owner_id"] != "ann" || orgs[0]["status"] != "provisioning" {
		t.Errorf("Organizations: %v; want ann's, launched", orgs)
	}
}

// The payment of the first creation settles while the second one is under way:
// the paid Organization is not written over.
func TestRepeatedCreation_PaidInTheMeantime(t *testing.T) {
	h, db, prod := creationHandler(t)
	_, id := createAs(t, h, "ann", cartM)
	var done atomic.Bool // the hook's own write runs ahead of itself too
	db.before = func(command, _ string) {
		if command == "update" && done.CompareAndSwap(false, true) {
			launch(t, h, id, `{"order_id":"o1"}`)
		}
	}
	if code, _ := createAs(t, h, "ann", cartL); code != http.StatusConflict {
		t.Errorf("HTTP %d, want 409", code)
	}
	if org := db.all("tenants")[0]; org["status"] != "provisioning" || org["plan_id"] != "m" {
		t.Errorf("Organization %v; want the paid one, unchanged", org)
	}
	if n := len(eventsByType(prod.published, "tenant.created")); n != 1 {
		t.Errorf("%d launches, want 1", n)
	}
}

// The customer pays for one cart while another tab has put another cart into the
// same unpaid Organization: what was paid is launched.
func TestLaunch_ThePaidCartWins(t *testing.T) {
	h, db, prod := creationHandler(t)
	_, id := createAs(t, h, "ann", cartM)
	createAs(t, h, "ann", cartL)
	launch(t, h, id, `{"order_id":"o1","package_sku":"plan.m","addons":["addon.backup"],
		"cart":{"plan_id":"m","apps":["wordpress"],"addons":["waf","addon.backup"]}}`)

	org := db.all("tenants")[0]
	if org["plan_id"] != "m" || org["package_sku"] != "plan.m" ||
		!reflect.DeepEqual(org["apps"], bson.A{"wordpress"}) || !reflect.DeepEqual(org["addons"], bson.A{"waf", "addon.backup"}) {
		t.Errorf("Organization %v; want the paid cart", org)
	}
	if got := appSlugsFromInstallEvents(t, prod.published); !reflect.DeepEqual(got, []string{"wordpress"}) {
		t.Errorf("installs %v, want the paid application", got)
	}
}

// The launch reads what stands after it has won, not what it read before.
func TestLaunch_TakesTheRecordThatWasReplacedMeanwhile(t *testing.T) {
	h, db, prod := creationHandler(t)
	_, id := createAs(t, h, "ann", cartM)
	var done atomic.Bool // the hook's own write runs ahead of itself too
	db.before = func(command, _ string) {
		if command == "update" && done.CompareAndSwap(false, true) {
			createAs(t, h, "ann", cartL)
		}
	}
	launch(t, h, id, ``)
	if got := appSlugsFromInstallEvents(t, prod.published); !reflect.DeepEqual(got, []string{"ghost"}) {
		t.Errorf("installs %v, want the application of the record that was launched", got)
	}
}

func TestApplyLaunchCommerce_ACartListThatIsNotSaidStays(t *testing.T) {
	for _, tc := range []struct {
		name, cart   string
		apps, addons []string
	}{
		{"no cart", `{}`, []string{"wordpress"}, []string{"waf"}},
		{"null lists", `{"cart":{"plan_id":"m","apps":null,"addons":null}}`, []string{"wordpress"}, []string{"waf"}},
		{"empty lists say none", `{"cart":{"plan_id":"m","apps":[],"addons":[]}}`, []string{}, []string{}},
	} {
		tn := &store.Tenant{PlanID: "m", Apps: []string{"wordpress"}, AddOns: []string{"waf"}}
		applyLaunchCommerce(tn, decodeLaunchRequest(bytes.NewBufferString(tc.cart), "tid"))
		if !reflect.DeepEqual(tn.Apps, tc.apps) || !reflect.DeepEqual(tn.AddOns, tc.addons) {
			t.Errorf("%s: apps %v, add-ons %v; want %v, %v", tc.name, tn.Apps, tn.AddOns, tc.apps, tc.addons)
		}
	}
}
