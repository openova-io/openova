package portal

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/openova-io/openova/products/fingate/internal/consent"
	"github.com/openova-io/openova/products/fingate/internal/store"
)

// The dead-letter list and its replay read the tables the relay's store writes: the list shows the
// last answer of each dead delivery (none when the partner did not answer), and a delivery whose
// event the partner acknowledged by poll is cancelled, so it leaves the list and is not replayed.
func TestStoreReadsTheRelayStoresDeadDeliveries(t *testing.T) {
	clock := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
	s, conn := adminStore(t, &clock)
	ctx := context.Background()
	relay, err := store.OpenPostgres(ctx, conn.Config().ConnString(), func() time.Time { return clock })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(relay.Close)
	const client = "acme-pay.wallet"
	if _, err := relay.Subscribe(ctx, store.Subscription{ID: "s1", ClientID: client, CallbackURL: "https://tpp.example/open-banking/v4.0", Version: "4.0"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"c1", "c2"} {
		if _, err := relay.Create(ctx, store.Consent{ID: id, Family: consent.AccountAccess, ClientID: client, Request: []byte(`{}`)}); err != nil {
			t.Fatal(err)
		}
		if _, err := relay.Authorise(ctx, id, "cust-1", []string{"acc-1"}); err != nil {
			t.Fatal(err)
		}
	}
	ds, err := relay.Claim(ctx, time.Minute, 10)
	if err != nil || len(ds) != 2 {
		t.Fatalf("claimed %+v, %v, want two deliveries", ds, err)
	}
	answered, silent := strconv.FormatInt(ds[0].ID, 10), strconv.FormatInt(ds[1].ID, 10)
	if err := relay.Failed(ctx, ds[0], 503, 0); err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(time.Minute)
	if err := relay.Failed(ctx, ds[1], 0, 0); err != nil {
		t.Fatal(err)
	}
	dead, err := s.Dead(ctx)
	if err != nil || len(dead) != 2 {
		t.Fatalf("dead %+v, %v, want two", dead, err)
	}
	if d := dead[0]; d.ID != silent || d.StatusCode != nil || !d.At.Equal(clock) {
		t.Fatalf("newest dead %+v, want %s without an answer at %s", d, silent, clock)
	}
	d := dead[1]
	if d.ID != answered || d.StatusCode == nil || *d.StatusCode != 503 || d.ClientID != client || d.Attempt != 1 ||
		d.Type != ds[0].Event.Type || d.OutboxID == "" || !d.At.Equal(clock.Add(-time.Minute)) {
		t.Fatalf("older dead %+v, want %s answered 503 after one attempt", d, answered)
	}
	if _, _, err := relay.Poll(ctx, client, []string{ds[0].Event.JTI}, nil, 0); err != nil {
		t.Fatal(err)
	}
	var se *StateError
	if err := s.Replay(ctx, answered); !errors.As(err, &se) || se.State != "cancelled" {
		t.Fatalf("replay of the acknowledged event's delivery: %v, want cancelled", err)
	}
	if dead, err := s.Dead(ctx); err != nil || len(dead) != 1 || dead[0].ID != silent {
		t.Fatalf("dead %+v, %v, want only %s", dead, err, silent)
	}
	if err := s.Replay(ctx, silent); err != nil {
		t.Fatal(err)
	}
	if got, err := relay.Claim(ctx, time.Minute, 10); err != nil || len(got) != 1 || got[0].ID != ds[1].ID {
		t.Fatalf("claimed %+v, %v, want the replayed delivery", got, err)
	}
}
