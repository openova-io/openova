package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/provisioning/store"
	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/outbox/outboxtest"
)

const (
	placedSubject = "catalyst.billing.order.placed"
	placedOrg     = "org-0001"
	placedOrder   = "order-0001"
)

// olderPlaced is the event as billing wrote it before it named the order's
// number order_id: it can still wait in the stream.
func olderPlaced(t *testing.T) outboxtest.Wire {
	t.Helper()
	var e events.Event
	if err := json.Unmarshal(outboxtest.Example(t, placedSubject), &e); err != nil {
		t.Fatal(err)
	}
	var data map[string]any
	if err := json.Unmarshal(e.Data, &data); err != nil {
		t.Fatal(err)
	}
	if data["order_id"] != data["id"] {
		t.Fatalf("the event names the order %v and %v", data["order_id"], data["id"])
	}
	delete(data, "order_id")
	var err error
	if e.Data, err = json.Marshal(data); err != nil {
		t.Fatal(err)
	}
	out, err := json.Marshal(&e)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func deliverPlaced(t *testing.T, h *Handler, event outboxtest.Wire) {
	t.Helper()
	if err := h.StartConsumer(context.Background(), event); err != nil {
		t.Fatalf("delivery: %v", err)
	}
}

func provisionsOf(t *testing.T, h *Handler, orgID string) []store.Provision {
	t.Helper()
	rows, err := h.Provisions.ListProvisionsByTenant(context.Background(), orgID)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

// The event billing sends, delivered a second time after its launch has ended,
// starts nothing: one row, one workflow, and with it one message that the
// Organization is ready. So does the event of a billing that is older.
func TestThePlacedOrderDeliveredTwiceHasOneLaunch(t *testing.T) {
	for name, event := range map[string]outboxtest.Wire{
		"as billing sends it":      outboxtest.Example(t, placedSubject),
		"as an older billing sent": olderPlaced(t),
	} {
		for _, end := range []string{"completed", "failed"} {
			t.Run(name+", "+end, func(t *testing.T) {
				h, _, pub := apiHarness(t, http.StatusCreated, `{}`)
				deliverPlaced(t, h, event)
				rows := provisionsOf(t, h, placedOrg)
				if len(rows) != 1 || rows[0].OrderID != placedOrder {
					t.Fatalf("rows after the first delivery: %+v, want one of %s", rows, placedOrder)
				}
				p := rows[0]
				p.Status = end
				if ended, err := h.Provisions.EndProvision(context.Background(), p.ID, &p); err != nil || !ended {
					t.Fatalf("the row did not end: %v %v", ended, err)
				}
				deliverPlaced(t, h, event)
				if rows, started := len(provisionsOf(t, h, placedOrg)), countType(pub, "provision.started"); rows != 1 || started != 1 {
					t.Errorf("%d rows and %d workflows after the second delivery, want one of each", rows, started)
				}
			})
		}
	}
}

// The checkout page starts the order itself. The event that comes when that
// launch has ended finds it under the same number.
func TestThePlacedOrderAfterTheCustomersOwnStartStartsNothing(t *testing.T) {
	h, _, pub := apiHarness(t, http.StatusCreated, `{}`)
	p, err := h.startProvisioning(context.Background(), placedOrg, placedOrder, "plan-m", nil, "acme", "")
	if err != nil {
		t.Fatal(err)
	}
	p.Status = "completed"
	if ended, err := h.Provisions.EndProvision(context.Background(), p.ID, p); err != nil || !ended {
		t.Fatalf("the row did not end: %v %v", ended, err)
	}
	deliverPlaced(t, h, outboxtest.Example(t, placedSubject))
	if rows, started := len(provisionsOf(t, h, placedOrg)), countType(pub, "provision.started"); rows != 1 || started != 1 {
		t.Errorf("%d rows and %d workflows, want one of each", rows, started)
	}
}

// The message system was away for a month and the customer's page is long
// closed: the first delivery starts what nothing else has started, beside what
// the Organization had before.
func TestThePlacedOrderThatArrivesLateIsLaunched(t *testing.T) {
	var example events.Event
	if err := json.Unmarshal(outboxtest.Example(t, placedSubject), &example); err != nil {
		t.Fatal(err)
	}
	example.Timestamp = time.Now().Add(-30 * 24 * time.Hour)
	late, err := json.Marshal(&example)
	if err != nil {
		t.Fatal(err)
	}
	for name, before := range map[string]*store.Provision{
		"the first of its Organization": nil,
		"after another order":           {TenantID: placedOrg, OrderID: "order-0000", Status: "completed"},
		"after an abandoned launch":     {TenantID: placedOrg, Status: "failed"},
	} {
		t.Run(name, func(t *testing.T) {
			h, _, pub := apiHarness(t, http.StatusCreated, `{}`)
			want := 1
			if before != nil {
				row := *before
				if err := h.Provisions.CreateProvision(context.Background(), &row); err != nil {
					t.Fatal(err)
				}
				want++
			}
			deliverPlaced(t, h, late)
			if rows, started := len(provisionsOf(t, h, placedOrg)), countType(pub, "provision.started"); rows != want || started != 1 {
				t.Errorf("%d rows and %d workflows, want %d and 1", rows, started, want)
			}
		})
	}
}

// An earlier version of this service left the order's number out of the row. A
// ready row without one that began after the order was placed is its launch; one
// that began before is another order's.
func TestThePlacedOrderAfterALaunchWithoutItsNumber(t *testing.T) {
	var example events.Event
	if err := json.Unmarshal(outboxtest.Example(t, placedSubject), &example); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		began time.Duration
		want  int
	}{
		"begun after the order":  {time.Second, 0},
		"begun before the order": {-time.Second, 1},
	} {
		t.Run(name, func(t *testing.T) {
			h, _, pub := apiHarness(t, http.StatusCreated, `{}`)
			h.Provisions.(*memProvisions).rows = []store.Provision{{
				ID: "p-old", TenantID: placedOrg, Status: "completed", CreatedAt: example.Timestamp.Add(c.began),
			}}
			deliverPlaced(t, h, outboxtest.Example(t, placedSubject))
			if started := countType(pub, "provision.started"); started != c.want {
				t.Errorf("%d workflows started, want %d", started, c.want)
			}
		})
	}
}
