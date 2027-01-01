package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/openova-io/openova/core/services/billing/store"
	"github.com/openova-io/openova/core/services/shared/events"
)

// stoppableBus is a message system that can be stopped and started again. It
// keeps what it acknowledged.
type stoppableBus struct {
	fakeBus
	stopped bool
}

func (b *stoppableBus) PublishRaw(ctx context.Context, subject, msgID string, body []byte) error {
	if b.stopped {
		return errors.New("nats: no servers available for connection")
	}
	return b.fakeBus.PublishRaw(ctx, subject, msgID, body)
}

func (b *stoppableBus) on(subject string) []sentMsg {
	var out []sentMsg
	for _, m := range b.sent {
		if m.subject == subject {
			out = append(out, m)
		}
	}
	return out
}

// TestPaidOrder_IsAnnouncedAfterTheMessageSystemReturns pays an order while the
// message system is away. The customer is served, the Organization is launched,
// the event waits in the database, and it reaches the receiver once when the
// message system is back.
func TestPaidOrder_IsAnnouncedAfterTheMessageSystemReturns(t *testing.T) {
	const (
		tenantID = "tenant-paid"
		subject  = "catalyst.billing.order.placed"
	)
	db := outboxBytesSchema(t)
	ctx := context.Background()
	st := store.New(db)
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if err := st.CreateCustomer(ctx, &store.Customer{UserID: "user-paid", TenantID: tenantID, Email: "paid@example.com"}); err != nil {
		t.Fatalf("create customer: %v", err)
	}
	if err := st.UpsertPromoCode(ctx, &store.PromoCode{Code: "PAID", CreditOMR: 14, PlanTier: "xl", Active: true, MaxRedemptions: 1}); err != nil {
		t.Fatalf("voucher: %v", err)
	}

	var (
		mu       sync.Mutex
		launched []string
	)
	tenant := httptest.NewServer(ownedBy("user-paid", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/subdomain"):
			_, _ = w.Write([]byte(`{"subdomain":"paid"}`))
		case strings.HasSuffix(r.URL.Path, "/app-configs"):
			_, _ = w.Write([]byte(`{"app_configs":{"shop":{"title":"Paid"}}}`))
		case strings.HasSuffix(r.URL.Path, "/launch"):
			mu.Lock()
			launched = append(launched, r.URL.Path)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"launched":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer tenant.Close()

	bus := &stoppableBus{stopped: true}
	relay := &OutboxRelay{Store: st, Publisher: bus, Source: "billing"}
	h := &Handler{Store: st, Packages: offerClient(t, readOfferTree(t)), TenantURL: tenant.URL}

	// The message system is away and the order is paid.
	rec := postCheckout(t, h, checkoutRequest{PlanID: "xl", TenantID: tenantID, PromoCode: "PAID"}, "user-paid")
	if rec.Code != http.StatusOK {
		t.Fatalf("checkout = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var resp checkoutResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	for range 3 {
		if n, err := relay.Sweep(ctx); err == nil || n != 0 {
			t.Fatalf("Sweep while the message system is away = %d, %v; want 0 and its error", n, err)
		}
	}

	// It returns: the receiver gets the event once, however often the relay runs.
	bus.stopped = false
	for range 3 {
		if _, err := relay.Sweep(ctx); err != nil {
			t.Fatalf("Sweep after the return: %v", err)
		}
	}
	got := bus.on(subject)
	if len(got) != 1 {
		t.Fatalf("the receiver got %d order.placed events, want 1", len(got))
	}
	var ev events.Event
	if err := json.Unmarshal(got[0].body, &ev); err != nil {
		t.Fatalf("the receiver cannot read the event: %v (%s)", err, got[0].body)
	}
	if ev.Type != "order.placed" || ev.TenantID != tenantID || ev.ID == "" || ev.ID != got[0].msgID {
		t.Errorf("event type %q, Organization %q, id %q, message id %q", ev.Type, ev.TenantID, ev.ID, got[0].msgID)
	}
	var order struct {
		ID         string                    `json:"id"`
		TenantID   string                    `json:"tenant_id"`
		PlanID     string                    `json:"plan_id"`
		Status     string                    `json:"status"`
		Subdomain  string                    `json:"subdomain"`
		AppConfigs map[string]map[string]any `json:"app_configs"`
	}
	if err := json.Unmarshal(ev.Data, &order); err != nil {
		t.Fatalf("event data: %v", err)
	}
	if order.ID != resp.OrderID || order.TenantID != tenantID || order.PlanID != "xl" || order.Status != "completed" ||
		order.Subdomain != "paid" || order.AppConfigs["shop"]["title"] != "Paid" {
		t.Errorf("event data = %+v, want the order %s", order, resp.OrderID)
	}

	// The Organization is created.
	mu.Lock()
	defer mu.Unlock()
	if want := "/tenant/internal/tenants/" + tenantID + "/launch"; len(launched) != 1 || launched[0] != want {
		t.Errorf("launched %v, want once %s", launched, want)
	}
}
