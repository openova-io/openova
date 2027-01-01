package handlers

// Billing answers the erasure it published itself (BSS-622). Needs
// BILLING_TEST_PG_URL, like metering_test.go.

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/openova-io/openova/core/services/billing/store"
	"github.com/openova-io/openova/core/services/shared/events"
)

func TestErasureRequest_FromTheOutboxToBillingsLineInTheReport(t *testing.T) {
	h, db, _ := pgWallet(t, 0)
	ctx := context.Background()
	var userID string
	if err := db.QueryRow(`SELECT user_id FROM customers`).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if err := h.Store.SetPurchaseRecordsKeepMonths(ctx, 84); err != nil {
		t.Fatal(err)
	}
	rep, err := h.Store.RequestErasure(ctx, userID, "admin-1", store.ErasureDetails{})
	if err != nil {
		t.Fatal(err)
	}

	requests := &ErasureRequestConsumer{Store: h.Store}
	answers := &ErasureConsumer{Store: h.Store}
	// deliver hands the outbox's rows of a subject to its consumer, twice:
	// the bus delivers at least once.
	deliver := func(subject string, handle func(context.Context, *events.Event) error) {
		t.Helper()
		due, err := h.Store.ListDueOutbox(ctx, 100)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, row := range due {
			if row.Subject != subject {
				continue
			}
			n++
			for range 2 {
				if err := handle(ctx, &events.Event{ID: row.ID, Data: row.Payload}); err != nil {
					t.Fatal(err)
				}
			}
		}
		if n == 0 {
			t.Fatalf("no %s in the outbox", subject)
		}
	}
	// None of these names an erasure: they end here, and nothing is erased.
	for _, bad := range []string{`"text"`, `{}`, `{"erasureId":"unknown","userId":"` + userID + `"}`} {
		if err := requests.handle(ctx, &events.Event{ID: "ev", Data: json.RawMessage(bad)}); err != nil {
			t.Fatalf("request %s is delivered again for ever: %v", bad, err)
		}
	}
	var email string
	if err := db.QueryRow(`SELECT email FROM customers`).Scan(&email); err != nil || email == "" {
		t.Fatalf("a request that names no erasure erased the address (%v)", err)
	}

	deliver(store.ErasureRequestedSubject, requests.handle)
	deliver(store.ErasureAnsweredSubject, answers.handle)
	if err := db.QueryRow(`SELECT email FROM customers`).Scan(&email); err != nil || email != "" {
		t.Fatalf("address after the erasure = %q, %v", email, err)
	}
	got, err := h.Store.GetErasure(ctx, rep.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range got.Services {
		if (line.Service == store.ErasureServiceBilling) != (line.Result == store.ErasureResultAnswered) {
			t.Errorf("%s stands as %s", line.Service, line.Result)
		}
		if line.Service == store.ErasureServiceBilling && (len(line.Removed) == 0 || line.Removed[0].What != "mail address" || len(line.Kept) == 0) {
			t.Errorf("billing's line = %+v", line)
		}
	}

	// The bus delivers again when the erasure fails.
	_ = db.Close()
	if err := requests.handle(ctx, &events.Event{ID: "ev", Data: json.RawMessage(`{"erasureId":"` + rep.ID + `"}`)}); err == nil {
		t.Fatal("a failed erasure was acknowledged: the request is lost")
	}
}
