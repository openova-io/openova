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

	"github.com/golang-jwt/jwt/v5"
	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/orgname"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// refusedAddress ends its right-to-left label in a digit: the check before the
// shared rule took it, the identity server never did.
const refusedAddress = "owner@\u0628\u0631\u064a\u062f1.example"

func storedOrder(status, email string) *store.Tenant {
	return &store.Tenant{
		ID: "t-1", Slug: "acme", Subdomain: "acme", Name: "Acme", OwnerID: "u-1", OwnerEmail: email,
		PlanID: "m", OrderID: "o-1", Apps: []string{"wordpress"}, Status: status,
	}
}

// storeOf holds order as the database does, after its first launch.
func storeOf(order *store.Tenant) *oneTenantStore { return &oneTenantStore{t: *order} }

// untouched says that the stored order is still the one given.
func untouched(orders *oneTenantStore, order *store.Tenant) bool {
	return reflect.DeepEqual(orders.t, *order)
}

var testSecret = []byte("test-only")

// sessionOf is what the auth service answers for the right code in the mailbox
// of address.
func sessionOf(secret []byte, address, typ string, ends time.Duration) *string {
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": "u-2", "email": address, "typ": typ, "exp": time.Now().Add(ends).Unix(),
	}).SignedString(secret)
	if err != nil {
		panic(err)
	}
	return &token
}

// correct sends body with the proof of the address in it.
func correct(h *Handler, orders *oneTenantStore, role string, t *store.Tenant, body string) *httptest.ResponseRecorder {
	var update orgUpdate
	if err := json.Unmarshal([]byte(body), &update); err != nil {
		panic(err)
	}
	return correctWith(h, orders, role, t, body, sessionOf(testSecret, strings.ToLower(strings.TrimSpace(*update.OwnerEmail)), "session", time.Minute))
}

func correctWith(h *Handler, orders *oneTenantStore, role string, t *store.Tenant, body string, proof *string) *httptest.ResponseRecorder {
	var update orgUpdate
	if err := json.Unmarshal([]byte(body), &update); err != nil {
		panic(err)
	}
	h.JWTSecret, update.OwnerEmailProof = testSecret, proof
	if h.BillingURL == "" {
		billing := billingSays(http.StatusOK, `{"order_id":"o-1"}`)
		defer billing.Close()
		h.BillingURL = billing.URL
		defer func() { h.BillingURL = "" }()
	}
	w := httptest.NewRecorder()
	h.correctOwner(w, httptest.NewRequest(http.MethodPut, "/organizations/t-1", nil), corrections{orders}, role, t, update)
	return w
}

// billingSays is a billing service with one answer to the question for the
// settled order.
func billingSays(code int, answer string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(code)
		_, _ = w.Write([]byte(answer))
	}))
}

// A corrected order starts again only with billing's word that it is settled,
// whatever its record says. Without it nothing changes, the address neither.
func TestCorrectOwner_ALaunchedOrderNeedsBillingsWord(t *testing.T) {
	for _, status := range []string{statusProvisioning, statusFailed} {
		for _, c := range []struct {
			billing int
			answer  string
			want    int
		}{
			{http.StatusNotFound, `{"error":"no paid order"}`, http.StatusConflict},
			{http.StatusOK, `{"order_id":" "}`, http.StatusConflict},
			{http.StatusInternalServerError, `{}`, http.StatusServiceUnavailable},
		} {
			billing := billingSays(c.billing, c.answer)
			p := &recordingProducer{}
			order := storedOrder(status, refusedAddress)
			orders := storeOf(order)
			w := correct(&Handler{Producer: p, BillingURL: billing.URL}, orders, "owner", order, `{"owner_email":"owner@acme.example"}`)
			billing.Close()
			if w.Code != c.want || !untouched(orders, order) || len(p.published) != 0 {
				t.Errorf("%s, billing says %d %s: %d %s, %d events, stored %+v; want %d and nothing changed", status, c.billing, c.answer, w.Code, w.Body, len(p.published), orders.t, c.want)
			}
		}
	}
}

// What is sent again is what the settled order bought, not what its record says
// by now; the applications have no price and stay the record's.
func TestCorrectOwner_SendsWhatWasBought(t *testing.T) {
	billing := billingSays(http.StatusOK, `{"order_id":"o-1","package_sku":"plan.s","cart":{"plan_id":"s","apps":["ghost"],"addons":[]}}`)
	defer billing.Close()
	order := storedOrder(statusFailed, refusedAddress)
	order.PlanID, order.PackageSKU, order.AddOns = "xl", "plan.xl", []string{"addon.backup"}
	p, orders := &recordingProducer{}, storeOf(order)
	if w := correct(&Handler{Producer: p, BillingURL: billing.URL}, orders, "owner", order, `{"owner_email":"owner@acme.example"}`); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	var sent events.TenantCreatedPayload
	if err := json.Unmarshal(eventsByType(p.published, "tenant.created")[0].Data, &sent); err != nil {
		t.Fatal(err)
	}
	if sent.PackageSKU != "plan.s" || len(sent.Addons) != 0 || !reflect.DeepEqual(sent.Apps, []string{"wordpress"}) || orders.t.PlanID != "s" {
		t.Errorf("sent %+v with the stored plan %q, want the plan s that was bought, no add-on and wordpress", sent, orders.t.PlanID)
	}
}

// The correction through the whole service, as TestEveryRouteStarts... asks it:
// only a launched order that is settled starts.
func TestCorrectOwner_TheRouteStartsOnlyASettledOrder(t *testing.T) {
	body, err := json.Marshal(map[string]any{"owner_email": "new@one.example", "owner_email_proof": sessionOf(testSecret, "new@one.example", "session", time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	for _, route := range []string{"/organizations/t-1", "/tenant/orgs/t-1"} {
		for _, status := range []string{statusPendingPayment, statusProvisioning, statusFailed} {
			for _, settled := range []bool{false, true} {
				db := &fakeDatabase{}
				db.put(t, "tenants", storedOrder(status, refusedAddress))
				db.put(t, "members", store.Member{ID: "m-1", TenantID: "t-1", UserID: "u-1", Email: "owner@one.example", Role: "owner"})
				service, starts := serviceOver(t, db, settled)
				code, answer := send(service, http.MethodPut, route, string(body))
				want, wantCode := 0, http.StatusOK
				if status != statusPendingPayment {
					want, wantCode = 1, http.StatusOK
					if !settled {
						want, wantCode = 0, http.StatusConflict
					}
				}
				if starts.count() != want || code != wantCode {
					t.Errorf("PUT %s, %s, settled %v: %d %s and %d starts, want %d and %d", route, status, settled, code, answer, starts.count(), wantCode, want)
				}
			}
		}
	}
}

func TestStoredOrder_WithARefusedAddressIsAnsweredWithTheSentence(t *testing.T) {
	for _, tc := range []struct {
		status, email string
		want          bool
	}{
		{statusPendingPayment, refusedAddress, true},
		{"provisioning", refusedAddress, true},
		{"failed", refusedAddress, true},
		{"active", refusedAddress, false},
		{"provisioning", "owner@acme.example", false},
		{"provisioning", "", false},
	} {
		answer, err := json.Marshal(newOrgView(storedOrder(tc.status, tc.email)))
		if err != nil {
			t.Fatal(err)
		}
		var got struct {
			Problem string `json:"owner_email_problem"`
		}
		if err := json.Unmarshal(answer, &got); err != nil {
			t.Fatal(err)
		}
		if (got.Problem != "") != tc.want {
			t.Errorf("%s %q: sentence %q, want one: %v", tc.status, tc.email, got.Problem, tc.want)
		}
		if tc.want && (!strings.Contains(got.Problem, tc.email) || !strings.Contains(got.Problem, "enter another address")) {
			t.Errorf("%s: the sentence names not the address and the way to correct it: %q", tc.status, got.Problem)
		}
	}
}

func TestCorrectOwner_SendsTheSameOrderAgainOnce(t *testing.T) {
	for _, status := range []string{statusProvisioning, statusFailed} {
		p := &recordingProducer{}
		h := &Handler{Producer: p}
		orders := storeOf(storedOrder(status, refusedAddress))

		w := correct(h, orders, "owner", storedOrder(status, refusedAddress), `{"owner_email":" Owner@Acme.example "}`)
		if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "owner_email_problem") {
			t.Fatalf("%s: %d %s", status, w.Code, w.Body)
		}
		if orders.t.OwnerEmail != "owner@acme.example" || orders.t.Status != statusProvisioning || orders.t.LaunchRun == "" {
			t.Errorf("%s: stored %+v", status, orders.t)
		}
		if orders.t.AnnounceBy != nil {
			t.Errorf("%s: the announcement is still due, and would go out a second time", status)
		}
		if !strings.Contains(w.Body.String(), `"launch_run":"`+orders.t.LaunchRun+`"`) {
			t.Errorf("%s: the answer does not name the new launch %s: %s", status, orders.t.LaunchRun, w.Body)
		}
		created := eventsByType(p.published, "tenant.created")
		if len(created) != 1 {
			t.Fatalf("%s: %d tenant.created events, want 1", status, len(created))
		}
		var sent events.TenantCreatedPayload
		if err := json.Unmarshal(created[0].Data, &sent); err != nil {
			t.Fatal(err)
		}
		if sent.OwnerEmail != "owner@acme.example" || sent.OrderID != "o-1" ||
			sent.LaunchRun != orders.t.LaunchRun || !reflect.DeepEqual(sent.Apps, []string{"wordpress"}) {
			t.Errorf("%s: sent %+v", status, sent)
		}
		_, first := cartSlugs(t, launchedCart(t, storedOrder(status, refusedAddress)))
		if slugs, keys := cartSlugs(t, p.published); !reflect.DeepEqual(slugs, []string{"wordpress"}) || keys[0] == first[0] {
			t.Errorf("%s: installs %v with the keys %v, want wordpress with another key than the first launch's %v", status, slugs, keys, first)
		}

		// A second correction that read the order before the first one won.
		w = correct(h, orders, "owner", storedOrder(status, refusedAddress), `{"owner_email":"other@acme.example"}`)
		if w.Code != http.StatusConflict || orders.t.OwnerEmail != "owner@acme.example" || len(eventsByType(p.published, "tenant.created")) != 1 {
			t.Errorf("%s: a second correction: %d, stored %q", status, w.Code, orders.t.OwnerEmail)
		}
	}
}

// launchedCart is what the first launch of order sends.
func launchedCart(t *testing.T, order *store.Tenant) []*events.Event {
	t.Helper()
	p := &recordingProducer{}
	if err := (&Handler{Producer: p}).launchTenant(context.Background(), order); err != nil {
		t.Fatal(err)
	}
	return p.published
}

// What the launch with the refused address still reports is not the end of the
// launch that followed the correction.
func TestCorrectOwner_ALateFailureOfTheFirstLaunchEndsNothing(t *testing.T) {
	orders := storeOf(storedOrder(statusProvisioning, refusedAddress))
	if w := correct(&Handler{Producer: &recordingProducer{}}, orders, "owner", storedOrder(statusProvisioning, refusedAddress), `{"owner_email":"owner@acme.example"}`); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	late := &events.Event{Type: "provision.org_create_failed", TenantID: "t-1", Data: json.RawMessage(`{"reason":"the address is refused"}`)}
	if err := onOrgCreateFailed(context.Background(), orders, late); err != nil {
		t.Fatal(err)
	}
	if orders.t.Status != statusProvisioning {
		t.Errorf("status %q, want %q", orders.t.Status, statusProvisioning)
	}
}

func TestCorrectOwner_AnOrderBeforeItsPaymentIsNotLaunched(t *testing.T) {
	p := &recordingProducer{}
	orders := storeOf(storedOrder(statusPendingPayment, refusedAddress))
	w := correct(&Handler{Producer: p}, orders, "owner", storedOrder(statusPendingPayment, refusedAddress), `{"owner_email":"owner@acme.example"}`)
	if w.Code != http.StatusOK || orders.t.Status != statusPendingPayment || orders.t.OwnerEmail != "owner@acme.example" || orders.t.LaunchRun != "" {
		t.Fatalf("%d %s, stored %+v", w.Code, w.Body, orders.t)
	}
	if len(p.published) != 0 {
		t.Errorf("an unpaid order was launched: %d events", len(p.published))
	}
}

func TestCorrectOwner_AnOrderThatCouldNotBeSentCanBeCorrectedAgain(t *testing.T) {
	for _, status := range []string{statusProvisioning, statusFailed} {
		orders := storeOf(storedOrder(status, refusedAddress))
		w := correct(&Handler{Producer: deadProducer{}}, orders, "owner", storedOrder(status, refusedAddress), `{"owner_email":"owner@acme.example"}`)
		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s: %d %s", status, w.Code, w.Body)
		}
		if orders.t.OwnerEmail != refusedAddress || orders.t.Status != statusFailed || ownerEmailProblem(&orders.t) == "" {
			t.Errorf("%s: stored %+v, want the refused address again and failed", status, orders.t)
		}
		time.Sleep(2 * time.Millisecond) // a mark of its own
		again := orders.t
		if w := correct(&Handler{Producer: &recordingProducer{}}, orders, "owner", &again, `{"owner_email":"owner@acme.example"}`); w.Code != http.StatusOK {
			t.Errorf("%s: once more: %d %s", status, w.Code, w.Body)
		}
	}
}

// takenOver takes no event; meanwhile another process has taken the
// announcement over.
type takenOver struct {
	deadProducer
	orders *oneTenantStore
}

func (p takenOver) Publish(ctx context.Context, subject string, e *events.Event) error {
	if e.Type == "tenant.created" {
		p.orders.t.AnnounceClaim++
	}
	return p.deadProducer.Publish(ctx, subject, e)
}

// The other process announces the launch with the corrected address, so the
// record keeps both.
func TestCorrectOwner_AnAnnouncementTakenOverKeepsTheAddress(t *testing.T) {
	for _, status := range []string{statusProvisioning, statusFailed} {
		orders := storeOf(storedOrder(status, refusedAddress))
		correct(&Handler{Producer: takenOver{orders: orders}}, orders, "owner", storedOrder(status, refusedAddress), `{"owner_email":"owner@acme.example"}`)
		if orders.t.AnnounceClaim != 2 {
			t.Fatalf("%s: the announcement was claimed %d times, want 2", status, orders.t.AnnounceClaim)
		}
		if orders.t.OwnerEmail != "owner@acme.example" || orders.t.Status != statusProvisioning || orders.t.AnnounceBy == nil {
			t.Errorf("%s: stored %+v, want the launch and the corrected address", status, orders.t)
		}
	}
}

func TestCorrectOwner_Refusals(t *testing.T) {
	for name, tc := range map[string]struct {
		role, stored, status, body string
		code                       int
		says                       string
	}{
		"an admin":             {"admin", refusedAddress, "failed", `{"owner_email":"a@acme.example"}`, http.StatusForbidden, "owner role"},
		"another field":        {"owner", refusedAddress, "failed", `{"owner_email":"a@acme.example","name":"B"}`, http.StatusBadRequest, "alone"},
		"a refused address":    {"owner", refusedAddress, "failed", `{"owner_email":"` + refusedAddress + `"}`, http.StatusBadRequest, orgname.NotAnAddress},
		"no address":           {"owner", refusedAddress, "failed", `{"owner_email":""}`, http.StatusBadRequest, orgname.NotAnAddress},
		"a good address":       {"owner", "o@acme.example", "failed", `{"owner_email":"a@acme.example"}`, http.StatusConflict, "no correction"},
		"a finished order":     {"owner", refusedAddress, "active", `{"owner_email":"a@acme.example"}`, http.StatusConflict, "no correction"},
		"an order that closed": {"owner", refusedAddress, "deleting", `{"owner_email":"a@acme.example"}`, http.StatusConflict, "no correction"},
	} {
		p := &recordingProducer{}
		orders := storeOf(storedOrder(tc.status, tc.stored))
		w := correct(&Handler{Producer: p}, orders, tc.role, storedOrder(tc.status, tc.stored), tc.body)
		if w.Code != tc.code || !strings.Contains(w.Body.String(), tc.says) {
			t.Errorf("%s: %d %s, want %d with %q", name, w.Code, w.Body, tc.code, tc.says)
		}
		if !untouched(orders, storedOrder(tc.status, tc.stored)) || len(p.published) != 0 {
			t.Errorf("%s: stored %+v, %d events, want no change", name, orders.t, len(p.published))
		}
	}
}

// A typing error that is still a good address belongs to somebody else, and
// the change is final: without the proof of that mailbox nothing changes.
func TestCorrectOwner_OnlyAProvenMailboxGetsTheOrder(t *testing.T) {
	const address = "owner@acme.example"
	garbled := "not a token"
	for name, proof := range map[string]*string{
		"no proof":                         nil,
		"not a token":                      &garbled,
		"the proof of another address":     sessionOf(testSecret, "ovner@acme.example", "session", time.Minute),
		"the session of the refused one":   sessionOf(testSecret, refusedAddress, "session", time.Minute),
		"a personal access token":          sessionOf(testSecret, address, "pat", time.Minute),
		"a session that ended":             sessionOf(testSecret, address, "session", -time.Minute),
		"a session signed by someone else": sessionOf([]byte("other"), address, "session", time.Minute),
	} {
		for _, status := range []string{statusPendingPayment, "provisioning", "failed"} {
			p := &recordingProducer{}
			orders := storeOf(storedOrder(status, refusedAddress))
			w := correctWith(&Handler{Producer: p}, orders, "owner", storedOrder(status, refusedAddress), `{"owner_email":"`+address+`"}`, proof)
			if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), addressNotProven) {
				t.Errorf("%s, %s: %d %s", name, status, w.Code, w.Body)
			}
			if !untouched(orders, storedOrder(status, refusedAddress)) || len(p.published) != 0 {
				t.Errorf("%s, %s: stored %+v, %d events, want no change", name, status, orders.t, len(p.published))
			}
		}
	}
}
