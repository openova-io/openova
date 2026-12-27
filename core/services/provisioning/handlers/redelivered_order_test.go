package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"

	"github.com/openova-io/openova/core/services/provisioning/store"
	"github.com/openova-io/openova/core/services/shared/events"
)

const redeliveredOrg = "org-new"

// placeOrder delivers the order.placed event of one order.
func placeOrder(t *testing.T, h *Handler, orderID string) {
	t.Helper()
	data, err := json.Marshal(orderPlacedData{TenantID: redeliveredOrg, OrderID: orderID, PlanID: "m", Subdomain: "acme"})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.handleOrderPlaced(context.Background(), &events.Event{Type: "order.placed", TenantID: redeliveredOrg, Data: data}); err != nil {
		t.Error(err)
	}
}

func rowsOf(t *testing.T, h *Handler) []store.Provision {
	t.Helper()
	rows, err := h.Provisions.ListProvisionsByTenant(context.Background(), redeliveredOrg)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

// endNewest ends the newest row, as its workflow does.
func endNewest(t *testing.T, h *Handler, status string) {
	t.Helper()
	rows := rowsOf(t, h)
	p := rows[len(rows)-1]
	p.Status = status
	if ended, err := h.Provisions.EndProvision(context.Background(), p.ID, &p); err != nil || !ended {
		t.Fatalf("the row did not end: %v %v", ended, err)
	}
}

func wantLaunches(t *testing.T, h *Handler, pub *recordingPublisher, want int) {
	t.Helper()
	if rows, started := len(rowsOf(t, h)), countType(pub, "provision.started"); rows != want || started != want {
		t.Errorf("%d rows and %d workflows, want %d of each", rows, started, want)
	}
}

// An event is delivered at least once. The order that comes again after its
// launch has ended starts nothing, whether the launch ended ready or failed.
func TestAnOrderDeliveredAgainAfterItsLaunchStartsNothing(t *testing.T) {
	for _, end := range []string{"completed", "failed"} {
		t.Run(end, func(t *testing.T) {
			h, _, pub := apiHarness(t, http.StatusCreated, `{}`)
			placeOrder(t, h, "order-1")
			endNewest(t, h, end)
			placeOrder(t, h, "order-1")
			wantLaunches(t, h, pub, 1)
		})
	}
}

// The same rule for a row that ended before rows had a key.
func TestAnOrderDeliveredAgainAfterAnOlderReadyLaunchStartsNothing(t *testing.T) {
	h, _, pub := apiHarness(t, http.StatusCreated, `{}`)
	older := &store.Provision{TenantID: redeliveredOrg, OrderID: "order-1", Status: "completed"}
	if err := h.Provisions.CreateProvision(context.Background(), older); err != nil {
		t.Fatal(err)
	}
	placeOrder(t, h, "order-1")
	if n := countType(pub, "provision.started"); n != 0 {
		t.Errorf("%d workflows started, want 0", n)
	}
}

// Both triggers of one checkout, and every repeat, at the same moment.
func TestAnOrderDeliveredManyTimesAtOnceStartsOneLaunch(t *testing.T) {
	h, _, pub := apiHarness(t, http.StatusCreated, `{}`)
	var all sync.WaitGroup
	for range 8 {
		all.Add(1)
		go func() {
			defer all.Done()
			placeOrder(t, h, "order-1")
		}()
	}
	all.Wait()
	wantLaunches(t, h, pub, 1)
}

// A workflow that died with its Pod did not end its launch. Its row is cleared
// without a key, and the order that comes again starts the launch once more.
func TestAnOrderDeliveredAgainAfterAnAbandonedLaunchStartsIt(t *testing.T) {
	h, _, pub := apiHarness(t, http.StatusCreated, `{}`)
	reaped := &store.Provision{TenantID: redeliveredOrg, OrderID: "order-1", Status: "failed"}
	if err := h.Provisions.CreateProvision(context.Background(), reaped); err != nil {
		t.Fatal(err)
	}
	placeOrder(t, h, "order-1")
	if n := countType(pub, "provision.started"); n != 1 {
		t.Errorf("%d workflows started, want 1", n)
	}
}

// Another order of the same Organization is another launch.
func TestTheNextOrderOfAnOrganizationIsLaunched(t *testing.T) {
	h, _, pub := apiHarness(t, http.StatusCreated, `{}`)
	placeOrder(t, h, "order-1")
	endNewest(t, h, "completed")
	placeOrder(t, h, "order-2")
	wantLaunches(t, h, pub, 2)
}

// Without an order id nothing tells the next launch from the last one, so an
// ended row does not stand in its way.
func TestALaunchWithoutAnOrderIDIsNotTakenForTheLastOne(t *testing.T) {
	h, _, pub := apiHarness(t, http.StatusCreated, `{}`)
	placeOrder(t, h, "")
	endNewest(t, h, "completed")
	placeOrder(t, h, "")
	wantLaunches(t, h, pub, 2)
}
