package handlers

// change_withdrawn_test.go: a paid change is either in force or paid back.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/tenant/store"
)

const withdrawOrd2 = "/tenant/internal/tenants/t-1/orders/ord-2/withdraw"

// withdrawn asks for the change of ord-2 back; want is the status of the answer.
// The question that only looks says the same and changes nothing.
func withdrawn(t *testing.T, h *Handler, db *fakeDatabase, want int, says string) {
	t.Helper()
	before := theOrg(t, db)
	code, look := send(h.Routes(), http.MethodGet, withdrawOrd2, "")
	if after := theOrg(t, db); code != http.StatusOK || strings.Contains(look, `"withdraws":true`) != (want == http.StatusOK) ||
		!strings.Contains(look, says) || (after.PendingOrder == nil) != (before.PendingOrder == nil) || len(after.WithdrawnOrders) != len(before.WithdrawnOrders) {
		t.Errorf("the look = %d %s, record %+v", code, look, after)
	}
	if code, answer := send(h.Routes(), http.MethodPost, withdrawOrd2, ""); code != want || !strings.Contains(answer, says) {
		t.Errorf("answer = %d %s, want %d with %q", code, answer, want, says)
	}
}

// The change failed and is paid back: the Organization goes on as it was. Nothing
// that comes late brings the change: no outcome and no offer. The next one is
// taken.
func TestAFailedChangeIsWithdrawnForGood(t *testing.T) {
	h, db, sent := changeService(t, ownersOrg())
	offered(t, h, "applying")
	orderEnds(t, h, "ord-2", "the reason")
	withdrawn(t, h, db, http.StatusOK, "the reason")
	withdrawn(t, h, db, http.StatusOK, statusActive) // a repeat

	orderEnds(t, h, "ord-2", "")
	if code, answer := offerOrder(t, h, ord2); code != http.StatusServiceUnavailable || answer["order_id"] != nil || len(sent.published) != 3 {
		t.Errorf("offered late: %d %v, %d events", code, answer, len(sent.published))
	}
	org := theOrg(t, db)
	if org.Status != statusActive || org.PaidBack || org.PlanID != "s" || org.OrderID != "ord-1" || org.PendingOrder != nil {
		t.Errorf("record = %+v, want the Organization as it was", org)
	}
	next := strings.NewReplacer("ord-2", "ord-3", "11-02", "11-03").Replace(ord2)
	if code, answer := offerOrder(t, h, next); code != http.StatusOK || answer["change"] != "applying" {
		t.Errorf("the next order: %d %v", code, answer)
	}
}

// Whatever may still succeed is not withdrawn.
func TestAChangeThatMayStillSucceedIsNotWithdrawn(t *testing.T) {
	edit := func(t *testing.T, h *Handler, change func(*store.Tenant)) {
		t.Helper()
		if _, err := h.organizations().Change(t.Context(), "t-1", store.Change{Edit: func(o *store.Tenant) error {
			change(o)
			return nil
		}}); err != nil {
			t.Fatal(err)
		}
	}
	h, db, _ := changeService(t, ownersOrg())
	offered(t, h, "applying")
	withdrawn(t, h, db, http.StatusConflict, "being tried")

	h, db, sent := changeService(t, ownersOrg())
	withdrawn(t, h, db, http.StatusConflict, "not tried yet")

	// Its hand-over breaks off: provisioning may have the purchase.
	h.Producer = &failsAt{n: 1}
	offerOrder(t, h, ord2)
	withdrawn(t, h, db, http.StatusConflict, "being tried")
	// The next try fails, and the one that broke off may still succeed.
	h.Producer = sent
	offered(t, h, "applying")
	withdrawn(t, h, db, http.StatusConflict, "being tried")
	orderEnds(t, h, "ord-2", "the reason")
	withdrawn(t, h, db, http.StatusConflict, "being tried")
	// A later try breaks off as well.
	edit(t, h, func(o *store.Tenant) { o.PendingOrder.Doubt = nil })
	wentOut(t, h, orderRetryAfter)
	h.Producer = failingProducer{}
	offerOrder(t, h, ord2)
	withdrawn(t, h, db, http.StatusConflict, "being tried")
	// After this time provisioning writes neither of them.
	edit(t, h, func(o *store.Tenant) {
		long := time.Now().Add(-orderOutcomeWait)
		o.PendingOrder.Doubt = &long
	})
	withdrawn(t, h, db, http.StatusOK, "the reason")
}

func TestAChangeInForceIsNotWithdrawn(t *testing.T) {
	h, db, _ := changeService(t, ownersOrg())
	offered(t, h, "applying")
	orderEnds(t, h, "ord-2", "")
	withdrawn(t, h, db, http.StatusConflict, "has the change")
	if org := theOrg(t, db); org.OrderID != "ord-2" || len(org.WithdrawnOrders) > 0 {
		t.Errorf("record = %+v", org)
	}

	// A start wrote the purchase onto the record while the change was pending.
	h, db, _ = changeService(t, ownersOrg())
	offered(t, h, "applying")
	if _, err := h.organizations().Change(t.Context(), "t-1", store.Change{Edit: func(o *store.Tenant) error {
		o.ApplyPurchase(o.PendingOrder.Bought)
		return nil
	}}); err != nil {
		t.Fatal(err)
	}
	orderEnds(t, h, "ord-2", "the reason")
	withdrawn(t, h, db, http.StatusConflict, "has the change")
}

// Of a deleted Organization any change may go back; without a record nobody
// knows.
func TestAChangeOfAnOrganizationThatIsGone(t *testing.T) {
	h, db, _ := changeService(t, on(statusDeleted, nil))
	withdrawn(t, h, db, http.StatusOK, statusDeleted)
	if code, answer := send(h.Routes(), http.MethodPost, strings.Replace(withdrawOrd2, "t-1", "t-9", 1), ""); code != http.StatusNotFound || !strings.Contains(answer, "tenant not found") {
		t.Errorf("no record: %d %s", code, answer)
	}
}

// setTheStatus is the sovereign-admin's deletion of the Organization, or its return.
func setTheStatus(t *testing.T, h *Handler, status string) {
	t.Helper()
	if _, err := h.organizations().Change(t.Context(), "t-1", store.Change{Edit: func(o *store.Tenant) error {
		o.Status = status
		return nil
	}}); err != nil {
		t.Fatal(err)
	}
}

// Billing pays a change back when an offer of it is answered "deleted". Set back,
// the Organization never gets that change and takes the next one.
func TestAChangeAnsweredDeletedIsWithdrawnForGood(t *testing.T) {
	deleted := func(t *testing.T, h *Handler, db *fakeDatabase) {
		t.Helper()
		if code, answer := offerOrder(t, h, ord2); code != http.StatusOK || answer["status"] != statusDeleted || answer["order_id"] != nil {
			t.Fatalf("the offer after the deletion: %d %v", code, answer)
		}
		if org := theOrg(t, db); org.PendingOrder != nil || org.Status != statusDeleted {
			t.Errorf("the record when billing heard it: %+v", org)
		}
		setTheStatus(t, h, statusActive)
	}
	started := func(t *testing.T) (*Handler, *fakeDatabase) {
		t.Helper()
		h, db, _ := changeService(t, ownersOrg())
		offered(t, h, "applying")
		setTheStatus(t, h, statusDeleted)
		deleted(t, h, db)
		return h, db
	}
	next := strings.NewReplacer("ord-2", "ord-3", "11-02", "11-03").Replace(ord2)

	t.Run("the next one is charged and applied", func(t *testing.T) {
		h, db := started(t)
		if code, answer := offerOrder(t, h, next); code != http.StatusOK || answer["change"] != "applying" {
			t.Errorf("the next order: %d %v", code, answer)
		}
		orderEnds(t, h, "ord-3", "")
		if org := theOrg(t, db); org.OrderID != "ord-3" {
			t.Errorf("the record names %q, want ord-3", org.OrderID)
		}
	})
	t.Run("a late success of it changes nothing", func(t *testing.T) {
		h, db := started(t)
		orderEnds(t, h, "ord-2", "")
		if code, answer := offerOrder(t, h, ord2); code != http.StatusServiceUnavailable {
			t.Errorf("offered late: %d %v", code, answer)
		}
		if org := theOrg(t, db); org.OrderID != "ord-1" || org.PlanID != "s" || org.PendingOrder != nil {
			t.Errorf("record = %+v, want it without the change that was paid back", org)
		}
	})
	t.Run("deleted while it is offered", func(t *testing.T) {
		h, db, sent := changeService(t, ownersOrg())
		h.Producer = &deletesMeanwhile{db, sent}
		deleted(t, h, db)
	})
	t.Run("nothing is said when it is not written", func(t *testing.T) {
		h, _, _ := changeService(t, on(statusActive, nil))
		if written, err := h.withdrawOfDeleted(t.Context(), "t-1", "ord-2"); !errors.Is(err, errChangeNotThere) {
			t.Errorf("set back meanwhile: %+v, %v", written, err)
		}
	})
}

// deletesMeanwhile: the Organization is deleted while the order is handed over.
type deletesMeanwhile struct {
	db *fakeDatabase
	*recordingProducer
}

func (p *deletesMeanwhile) Publish(ctx context.Context, topic string, e *events.Event) error {
	p.db.set("tenants", "t-1", "status", statusDeleted)
	return p.recordingProducer.Publish(ctx, topic, e)
}

// The owner's own record says that his paid change is not in force yet: which
// one and since when. Why it failed is the sovereign-admin's to read.
func TestTheRecordSaysWhichChangeIsPending(t *testing.T) {
	h, db, _ := changeService(t, ownersOrg())
	offered(t, h, "applying")
	orderEnds(t, h, "ord-2", "the reason")
	org := theOrg(t, db)
	raw, err := json.Marshal(org)
	if err != nil {
		t.Fatal(err)
	}
	var said struct {
		Pending map[string]any `json:"pending_order"`
	}
	if err := json.Unmarshal(raw, &said); err != nil {
		t.Fatal(err)
	}
	bought := org.PendingOrder.Bought
	if said.Pending["order_id"] != "ord-2" || bought.PackageSKU == "" || said.Pending["package_sku"] != bought.PackageSKU ||
		said.Pending["ordered_at"] != bought.OrderedAt.Format(time.RFC3339Nano) || strings.Contains(string(raw), "the reason") {
		t.Errorf("the record says %s", raw)
	}
}
