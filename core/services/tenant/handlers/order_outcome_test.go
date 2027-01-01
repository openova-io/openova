package handlers

// order_outcome_test.go: a paid change is in force when provisioning says that
// the Organization's file carries it. Until then the order stays open, and a
// failed one goes out again.

import (
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// orderEnds delivers provisioning's word about an order; failure "" is a success.
func orderEnds(t *testing.T, h *Handler, order, failure string) {
	t.Helper()
	e, err := events.NewEvent("provision.order_ended", "provisioning", "t-1", events.ProvisionOrderEndedPayload{OrderID: order, Error: failure, AskedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if err := (&ConsumerHandler{Store: h.Store}).Start(t.Context(), feed{e}); err != nil {
		t.Fatal(err)
	}
}

// wentOut makes the pending order one that went out that long ago.
func wentOut(t *testing.T, h *Handler, ago time.Duration) {
	t.Helper()
	if _, err := h.organizations().Change(t.Context(), "t-1", store.Change{Edit: func(o *store.Tenant) error {
		at := time.Now().UTC().Add(-ago)
		o.PendingOrder.SentAt = &at
		return nil
	}}); err != nil {
		t.Fatal(err)
	}
}

// offered asserts billing's answer: in force names the order, else what became
// of the change.
func offered(t *testing.T, h *Handler, change string) map[string]any {
	t.Helper()
	code, answer := offerOrder(t, h, ord2)
	_, named := answer["order_id"]
	if got, _ := answer["change"].(string); code != http.StatusOK || got != change || named != (change == "") {
		t.Fatalf("answer = %d %v, want change %q", code, answer, change)
	}
	return answer
}

// A change that provisioning could not write is not on the record, keeps its
// order open with the reason, and goes out again after a pause: the purchase
// alone, never its removals and installs a second time. Then it is in force.
func TestAFailedChangeStaysOpenAndGoesOutAgain(t *testing.T) {
	h, db, sent := changeService(t, ownersOrg())
	offered(t, h, "applying")
	offered(t, h, "applying")
	if n := len(sent.published); n != 3 {
		t.Fatalf("%d events, want the 3 of one change", n)
	}
	orderEnds(t, h, "ord-2", "catalyst-api answered 403 forbidden")
	if answer := offered(t, h, "failed"); answer["reason"] != "catalyst-api answered 403 forbidden" {
		t.Errorf("answer = %v, want the reason", answer)
	}
	if org := theOrg(t, db); org.PlanID != "s" || org.OrderID != "ord-1" || !reflect.DeepEqual(org.AddOns, []string{"addon.backup"}) {
		t.Errorf("a change that failed is on the record: %+v", org)
	}
	if n := len(sent.published); n != 3 {
		t.Errorf("%d events directly after the failure, want a pause", n)
	}

	// Meanwhile the owner put wordpress back and took ghost off.
	if _, err := h.organizations().Change(t.Context(), "t-1", store.Change{Edit: func(o *store.Tenant) error {
		o.Apps, o.AppStates = []string{"app-wp", "app-my"}, nil
		return nil
	}}); err != nil {
		t.Fatal(err)
	}
	wentOut(t, h, orderRetryAfter)
	offered(t, h, "failed") // marked for a person until it is in force
	if got := eventTypes(sent)[3:]; !reflect.DeepEqual(got, []string{"tenant.order_applied"}) {
		t.Fatalf("went out again: %v, want the purchase alone", got)
	}
	orderEnds(t, h, "ord-2", "")
	offered(t, h, "")
	if org := theOrg(t, db); org.PlanID != "m" || org.OrderID != "ord-2" || org.PendingOrder != nil {
		t.Errorf("record = %+v, want the order in force", org)
	}
	// A late word about an order that is in force changes nothing.
	orderEnds(t, h, "ord-2", "late")
	offered(t, h, "")
}

// Nobody says what became of the change: it goes out again, and is marked.
func TestAChangeWithoutAnOutcomeGoesOutAgain(t *testing.T) {
	h, _, sent := changeService(t, ownersOrg())
	offered(t, h, "applying")
	wentOut(t, h, orderOutcomeWait-time.Minute)
	offered(t, h, "applying")
	if n := len(sent.published); n != 3 {
		t.Fatalf("%d events while the outcome can still come, want 3", n)
	}
	wentOut(t, h, orderOutcomeWait)
	if answer := offered(t, h, "failed"); answer["reason"] != orderWithoutOutcome {
		t.Errorf("answer = %v", answer)
	}
	if got := eventTypes(sent)[3:]; !reflect.DeepEqual(got, []string{"tenant.order_applied"}) {
		t.Errorf("went out again: %v, want the purchase alone", got)
	}
}

// A second try that does not leave is taken back to what was known before it.
func TestAnotherTryThatDoesNotLeaveIsTakenBack(t *testing.T) {
	h, db, sent := changeService(t, ownersOrg())
	offered(t, h, "applying")
	orderEnds(t, h, "ord-2", "the reason")
	wentOut(t, h, orderRetryAfter)
	h.Producer = failingProducer{}
	if code, _ := offerOrder(t, h, ord2); code != http.StatusServiceUnavailable {
		t.Errorf("answer = %d, want 503", code)
	}
	if p := theOrg(t, db).PendingOrder; p == nil || !p.Ended || p.Failure != "the reason" {
		t.Errorf("pending = %+v", p)
	}
	h.Producer = sent
	offered(t, h, "failed")
	if n := len(sent.published); n != 4 {
		t.Errorf("%d events, want the purchase once more", n)
	}
}

// One paid change after the other, and only the word about this order counts.
func TestAnotherOrderWaitsForThePendingOne(t *testing.T) {
	h, db, sent := changeService(t, ownersOrg())
	offered(t, h, "applying")
	next := strings.NewReplacer("ord-2", "ord-3", "11-02", "11-03").Replace(ord2)
	if code, answer := offerOrder(t, h, next); code != http.StatusServiceUnavailable || len(sent.published) != 3 {
		t.Errorf("the next order: %d %v, %d events", code, answer, len(sent.published))
	}
	orderEnds(t, h, "ord-3", "")
	if p := theOrg(t, db).PendingOrder; p == nil || p.OrderID != "ord-2" {
		t.Errorf("pending = %+v, want ord-2 still", p)
	}
}

// A start writes the purchase of the newest order onto the record. That is no
// proof that the change is in force: the order stays open, and the owner cannot
// buy the next one.
func TestAStartDoesNotCloseAPendingChange(t *testing.T) {
	h, db, sent := changeService(t, ownersOrg())
	offered(t, h, "applying")
	if _, err := h.organizations().Change(t.Context(), "t-1", store.Change{Edit: func(o *store.Tenant) error {
		o.ApplyPurchase(o.PendingOrder.Bought) // what LaunchTenant writes
		return nil
	}}); err != nil {
		t.Fatal(err)
	}
	offered(t, h, "applying")
	rec := as(t, h, "u-1", "member", http.MethodPost, "/tenant/orgs/t-1/order-check", `{"package_sku":"plan.open","change":{}}`)
	if rec.Code != http.StatusConflict || decode(t, rec)["error"] != "order-pending" {
		t.Errorf("the next order = %d %s, want 409 order-pending", rec.Code, rec.Body)
	}
	orderEnds(t, h, "ord-2", "the reason")
	wentOut(t, h, orderRetryAfter)
	offered(t, h, "failed")
	if n := len(sent.published); n != 4 {
		t.Errorf("%d events, want the purchase once more", n)
	}
	orderEnds(t, h, "ord-2", "")
	offered(t, h, "")
	if org := theOrg(t, db); org.OrderID != "ord-2" {
		t.Errorf("record = %+v", org)
	}
}

// outcome is provisioning's word about the try that began at asked.
func outcome(t *testing.T, h *Handler, asked time.Time, failure string) error {
	t.Helper()
	e, err := events.NewEvent("provision.order_ended", "provisioning", "t-1", events.ProvisionOrderEndedPayload{OrderID: "ord-2", Error: failure, AskedAt: asked})
	if err != nil {
		t.Fatal(err)
	}
	return (&ConsumerHandler{Store: h.Store}).onOrderEnded(t.Context(), e)
}

// The process ended after the purchase left and before the installs and
// removals did, and provisioning was quick: the order is not closed without its
// applications. Its outcome comes again until the next offer sent them.
func TestAnOutcomeWaitsUntilTheWholeOrderWentOut(t *testing.T) {
	h, db, sent := changeService(t, ownersOrg())
	h.Producer = &failsAt{n: 1}
	if code, _ := offerOrder(t, h, ord2); code != http.StatusServiceUnavailable {
		t.Fatalf("answer = %d, want 503", code)
	}
	for _, failure := range []string{"", "the reason"} {
		if err := outcome(t, h, time.Now(), failure); err == nil {
			t.Errorf("outcome %q before the applications were asked for: taken, want it again", failure)
		}
	}
	if org := theOrg(t, db); org.OrderID != "ord-1" || org.PendingOrder == nil {
		t.Fatalf("record = %+v, want the order open", org)
	}
	h.Producer = sent
	offered(t, h, "applying")
	if n := len(sent.published); n != 3 {
		t.Errorf("%d events, want the whole change", n)
	}
	if err := outcome(t, h, time.Now(), ""); err != nil {
		t.Error(err)
	}
	offered(t, h, "")
}

// The failure of an earlier try, delivered late, does not end the one that is
// under way; its success does, since the file carries the order then.
func TestALateFailureOfAnEarlierTryEndsNothing(t *testing.T) {
	h, db, _ := changeService(t, ownersOrg())
	offered(t, h, "applying")
	first := time.Now()
	orderEnds(t, h, "ord-2", "the reason")
	wentOut(t, h, orderRetryAfter)
	offered(t, h, "failed")
	if err := outcome(t, h, first, "the reason"); err != nil {
		t.Fatal(err)
	}
	if p := theOrg(t, db).PendingOrder; p == nil || p.Ended {
		t.Errorf("pending = %+v, want the second try under way", p)
	}
	if err := outcome(t, h, first, ""); err != nil {
		t.Fatal(err)
	}
	offered(t, h, "")
}
