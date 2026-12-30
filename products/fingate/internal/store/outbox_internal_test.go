package store

import (
	"context"
	"testing"
	"time"

	"github.com/openova-io/openova/products/fingate/internal/consent"
)

// MemoryDeliveryState is the state of the in-memory delivery id, for the tests of package
// store_test: the port has no read of a delivery's state.
func MemoryDeliveryState(m *Memory, id int64) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.deliveries[id-1].state
}

// An acknowledgement by poll cancels the dead delivery of the event in the in-memory outbox too,
// so a replay cannot push it, and a claim skips a pending delivery of an acknowledged event. The
// states are read from the store's rows: the port has no read of a delivery's state.
func TestMemoryAckCancelsDeadDeliveries(t *testing.T) {
	t0 := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
	m := NewMemory(func() time.Time { return t0 })
	ctx := context.Background()
	const client = "acme-pay.wallet"
	if _, err := m.Subscribe(ctx, Subscription{ID: "s1", ClientID: client, CallbackURL: "https://tpp.example/open-banking/v4.0", Version: "4.0"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"c1", "c2", "c3"} {
		if _, err := m.Create(ctx, Consent{ID: id, Family: consent.AccountAccess, ClientID: client, Request: []byte(`{}`)}); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Authorise(ctx, id, "cust-1", []string{"acc-1"}); err != nil {
			t.Fatal(err)
		}
	}
	ds, err := m.Claim(ctx, time.Minute, 10)
	if err != nil || len(ds) != 3 {
		t.Fatalf("claimed %+v, %v, want three deliveries", ds, err)
	}
	for _, d := range ds {
		if err := m.Failed(ctx, d, 503, 0); err != nil {
			t.Fatal(err)
		}
	}
	// c1 acknowledged, c2 reported with an error: both reached the partner.
	if _, _, err := m.Poll(ctx, client, []string{ds[0].Event.JTI}, map[string]string{ds[1].Event.JTI: "jwtSig"}, 0); err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{deliveryCancelled, deliveryCancelled, deliveryDead} {
		if got := m.deliveries[ds[i].ID-1].state; got != want {
			t.Fatalf("the delivery of %s is %s, want %s", ds[i].Event.RID, got, want)
		}
	}
	d := &m.deliveries[ds[2].ID-1]
	m.events[d.event].ev.PublishedAt = t0
	d.state = deliveryPending
	if got, err := m.Claim(ctx, time.Minute, 10); err != nil || len(got) != 0 {
		t.Fatalf("claimed %+v, %v, want nothing of an acknowledged event", got, err)
	}
}
