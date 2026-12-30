package storetest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/products/fingate/internal/consent"
	"github.com/openova-io/openova/products/fingate/internal/store"
)

// OutboxStore is a store of consents and payments that keeps the outbox of their events too.
type OutboxStore interface {
	store.Store
	store.Payments
	store.Outbox
}

// The two partner clients of the outbox tests.
const (
	clientA = "acme-pay.wallet"
	clientB = "other-pay.wallet"
)

// RunOutbox runs every test of the outbox port against stores made by open. Each row of the
// table of states and events of the outbox names the subtest that covers it.
func RunOutbox(t *testing.T, open func(t *testing.T, now func() time.Time) OutboxStore) {
	t0 := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
	ctx := context.Background()
	// clock is the time of one store; set moves it.
	type clock struct {
		mu  sync.Mutex
		now time.Time
	}
	setup := func(t *testing.T) (OutboxStore, func(time.Duration)) {
		t.Helper()
		c := &clock{now: t0}
		s := open(t, func() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now })
		return s, func(d time.Duration) { c.mu.Lock(); defer c.mu.Unlock(); c.now = t0.Add(d) }
	}
	create := func(t *testing.T, s OutboxStore, id string, f consent.Family, clientID string) {
		t.Helper()
		if _, err := s.Create(ctx, store.Consent{ID: id, Family: f, ClientID: clientID, Request: []byte(`{}`)}); err != nil {
			t.Fatal(err)
		}
	}
	// authorised creates and authorises one account-access consent per id: one event each.
	authorised := func(t *testing.T, s OutboxStore, clientID string, ids ...string) {
		t.Helper()
		for _, id := range ids {
			create(t, s, id, consent.AccountAccess, clientID)
			if _, err := s.Authorise(ctx, id, "cust-1", []string{"acc-1"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	poll := func(t *testing.T, s OutboxStore, clientID string, ack []string, setErrs map[string]string, max int) ([]store.Event, bool) {
		t.Helper()
		got, more, err := s.Poll(ctx, clientID, ack, setErrs, max)
		if err != nil {
			t.Fatal(err)
		}
		return got, more
	}
	// events returns every unpublished event of the client.
	events := func(t *testing.T, s OutboxStore, clientID string) []store.Event {
		t.Helper()
		got, _ := poll(t, s, clientID, nil, nil, store.PollLimit)
		return got
	}
	rids := func(got []store.Event) []string {
		out := make([]string, 0, len(got))
		for _, e := range got {
			out = append(out, e.RID)
		}
		return out
	}
	subscribe := func(t *testing.T, s OutboxStore, clientID, id, callback string) {
		t.Helper()
		if _, err := s.Subscribe(ctx, store.Subscription{ID: id, ClientID: clientID, CallbackURL: callback, Version: "4.0"}); err != nil {
			t.Fatal(err)
		}
	}
	claim := func(t *testing.T, s OutboxStore, max int) []store.Delivery {
		t.Helper()
		ds, err := s.Claim(ctx, time.Minute, max)
		if err != nil {
			t.Fatal(err)
		}
		return ds
	}
	claimed := func(ds []store.Delivery) []string {
		out := make([]string, 0, len(ds))
		for _, d := range ds {
			out = append(out, d.Event.RID)
		}
		return out
	}
	payment := func(id, consentID string) store.Payment {
		return store.Payment{ID: id, ConsentID: consentID, ClientID: clientA, Status: store.PaymentPending, StatusAt: t0, CreatedAt: t0}
	}
	record := func(key, resource string) store.Idempotency {
		return store.Idempotency{ClientID: clientA, Operation: "pdp", Key: key, Hash: "h-" + key, Resource: resource,
			CreatedAt: t0, ExpiresAt: t0.Add(24 * time.Hour)}
	}
	callback := "https://tpp.example/open-banking/v4.0"

	t.Run("ConsentEvents", func(t *testing.T) {
		s, _ := setup(t)
		create(t, s, "aa1", consent.AccountAccess, clientA)
		create(t, s, "p1", consent.Payment, clientA)
		create(t, s, "f1", consent.FundsConfirmation, clientA)
		create(t, s, "v1", consent.VRP, clientA)
		if got := events(t, s, clientA); len(got) != 0 {
			t.Fatalf("the creation of a consent appended %d events, want none", len(got))
		}
		for _, id := range []string{"aa1", "p1", "f1", "v1"} {
			if _, err := s.Authorise(ctx, id, "cust-1", []string{"acc-1"}); err != nil {
				t.Fatal(err)
			}
		}
		create(t, s, "aa2", consent.AccountAccess, clientA)
		if _, err := s.Apply(ctx, "aa2", consent.Reject, consent.Customer, "declined"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Apply(ctx, "aa1", consent.Revoke, consent.ThirdParty, "deleted"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Apply(ctx, "p1", consent.Consume, consent.System, "paid"); err != nil {
			t.Fatal(err)
		}
		got := events(t, s, clientA)
		want := []struct{ rid, rty string }{
			{"aa1", store.RTYAccountAccessConsent}, {"p1", store.RTYPaymentConsent}, {"f1", store.RTYFundsConfirmationConsent},
			{"v1", store.RTYVRPConsent}, {"aa2", store.RTYAccountAccessConsent}, {"aa1", store.RTYAccountAccessConsent},
			{"p1", store.RTYPaymentConsent},
		}
		if len(got) != len(want) {
			t.Fatalf("events %v, want %d", rids(got), len(want))
		}
		jtis := map[string]bool{}
		for i, e := range got {
			if e.RID != want[i].rid || e.RTY != want[i].rty || e.Type != store.EventResourceUpdate || e.ClientID != clientA ||
				!e.CreatedAt.Equal(t0) || !e.PublishedAt.IsZero() || e.JTI == "" || jtis[e.JTI] {
				t.Fatalf("event %d is %+v, want %s %s of %s at %s with a new jti", i, e, want[i].rid, want[i].rty, clientA, t0)
			}
			jtis[e.JTI] = true
		}
		if got := events(t, s, clientB); len(got) != 0 {
			t.Fatalf("another client reads %d events of %s", len(got), clientA)
		}
	})

	t.Run("ExpiryOnReadAppendsOnce", func(t *testing.T) {
		s, set := setup(t)
		if _, err := s.Create(ctx, store.Consent{ID: "aa1", Family: consent.AccountAccess, ClientID: clientA,
			Request: []byte(`{}`), ExpiresAt: t0.Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Authorise(ctx, "aa1", "cust-1", nil); err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.Get(ctx, "aa1"); err != nil {
			t.Fatal(err)
		}
		if got := rids(events(t, s, clientA)); len(got) != 1 {
			t.Fatalf("a read before the expiry appended events: %v", got)
		}
		set(2 * time.Hour)
		var wg sync.WaitGroup
		errs := make(chan error, 8)
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				c, _, err := s.Get(ctx, "aa1")
				if err == nil && c.State != consent.Expired {
					err = fmt.Errorf("a read saw the consent %s", c.State)
				}
				errs <- err
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		got := events(t, s, clientA)
		if len(got) != 2 || !got[1].CreatedAt.Equal(t0.Add(2*time.Hour)) {
			t.Fatalf("events %+v, want the authorisation and one expiry at %s", got, t0.Add(2*time.Hour))
		}
	})

	t.Run("RefusedTransitionAppendsNothing", func(t *testing.T) {
		s, _ := setup(t)
		create(t, s, "aa1", consent.AccountAccess, clientA)
		if _, err := s.Apply(ctx, "aa1", consent.Revoke, consent.ThirdParty, "deleted"); err == nil {
			t.Fatal("an awaiting consent was revoked")
		}
		if _, err := s.Authorise(ctx, "aa1", "cust-1", nil); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Apply(ctx, "aa1", consent.Consume, consent.System, "paid"); err == nil {
			t.Fatal("an account-access consent was consumed")
		}
		if _, err := s.Authorise(ctx, "aa1", "cust-2", nil); err == nil {
			t.Fatal("an authorised consent was authorised again")
		}
		if _, err := s.Apply(ctx, "nope", consent.Revoke, consent.ThirdParty, "deleted"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("revoke of an unknown consent: %v, want ErrNotFound", err)
		}
		if got := rids(events(t, s, clientA)); !slices.Equal(got, []string{"aa1"}) {
			t.Fatalf("events %v, want the one authorisation", got)
		}
	})

	t.Run("PaymentStatusEvents", func(t *testing.T) {
		s, _ := setup(t)
		create(t, s, "c1", consent.Payment, clientA)
		if _, _, err := s.AddPayment(ctx, record("k1", "pay1"), payment("pay1", "c1")); err != nil {
			t.Fatal(err)
		}
		if got := events(t, s, clientA); len(got) != 0 {
			t.Fatalf("the creation of a payment appended %d events, want none", len(got))
		}
		set := func(status string) error {
			_, err := s.SetPayment(ctx, store.Payment{ID: "pay1", LedgerID: "pay-000001", Status: status, StatusAt: t0})
			return err
		}
		for _, step := range []struct {
			status string
			fails  error
			events int
		}{
			{store.PaymentPending, nil, 0},
			{store.PaymentAccepted, nil, 1},
			{store.PaymentAccepted, nil, 1},
			{store.PaymentSettled, nil, 2},
			{store.PaymentRejected, store.ErrFinal, 2},
			{store.PaymentSettled, nil, 2},
		} {
			if err := set(step.status); !errors.Is(err, step.fails) {
				t.Fatalf("status %s: %v, want %v", step.status, err, step.fails)
			}
			got := events(t, s, clientA)
			if len(got) != step.events {
				t.Fatalf("after the status %s: %d events, want %d", step.status, len(got), step.events)
			}
			for _, e := range got {
				if e.RID != "pay1" || e.RTY != store.RTYPayment || e.ClientID != clientA {
					t.Fatalf("event %+v, want pay1 %s of %s", e, store.RTYPayment, clientA)
				}
			}
		}
	})
	t.Run("RecurringPaymentStatusEvents", func(t *testing.T) {
		s, _ := setup(t)
		create(t, s, "v1", consent.VRP, clientA)
		recurring := func(id string) store.Payment {
			p := payment(id, "v1")
			p.Amount, p.Currency, p.Request = "10.00", "GBP", []byte(`{}`)
			return p
		}
		refused := errors.New("over the limit")
		if _, _, err := s.AddRecurring(ctx, record("k0", "vp0"), recurring("vp0"), func(consent.State, []store.Payment) error { return refused }); !errors.Is(err, refused) {
			t.Fatalf("refused: %v", err)
		}
		if _, _, err := s.AddRecurring(ctx, record("k1", "vp1"), recurring("vp1"), func(consent.State, []store.Payment) error { return nil }); err != nil {
			t.Fatal(err)
		}
		if got := events(t, s, clientA); len(got) != 0 {
			t.Fatalf("a refused and a made recurring payment appended %d events, want none", len(got))
		}
		for i, status := range []string{store.PaymentPending, store.PaymentAccepted, store.PaymentSettled} {
			if _, err := s.SetPayment(ctx, store.Payment{ID: "vp1", LedgerID: "pay-000001", Status: status, StatusAt: t0}); err != nil {
				t.Fatalf("status %s: %v", status, err)
			}
			got := events(t, s, clientA)
			if len(got) != i {
				t.Fatalf("after the status %s: %d events, want %d", status, len(got), i)
			}
			for _, e := range got {
				if e.RID != "vp1" || e.RTY != store.RTYVRPPayment || e.ClientID != clientA {
					t.Fatalf("event %+v, want vp1 %s of %s", e, store.RTYVRPPayment, clientA)
				}
			}
		}
	})

	t.Run("DeliveryOnlyWithACallback", func(t *testing.T) {
		s, _ := setup(t)
		authorised(t, s, clientA, "c1")
		subscribe(t, s, clientA, "s1", "")
		authorised(t, s, clientA, "c2")
		if _, err := s.ChangeSubscription(ctx, store.Subscription{ID: "s1", ClientID: clientA, CallbackURL: callback, Version: "4.0"}); err != nil {
			t.Fatal(err)
		}
		if ds := claim(t, s, 10); len(ds) != 0 {
			t.Fatalf("events appended without a callback address were pushed: %v", claimed(ds))
		}
		authorised(t, s, clientA, "c3")
		ds := claim(t, s, 10)
		if len(ds) != 1 || ds[0].Event.RID != "c3" || ds[0].CallbackURL != callback || ds[0].Attempt != 0 || ds[0].Lease == "" ||
			ds[0].Event.ClientID != clientA || ds[0].Event.JTI == "" {
			t.Fatalf("claimed %+v, want the one delivery of c3 to %s", ds, callback)
		}
		if got := rids(events(t, s, clientA)); !slices.Equal(got, []string{"c1", "c2", "c3"}) {
			t.Fatalf("events %v, want all three still unpublished", got)
		}
	})

	t.Run("ClaimLeases", func(t *testing.T) {
		s, set := setup(t)
		if _, err := s.Claim(ctx, 0, 1); err == nil {
			t.Fatal("a claim without a lease was accepted")
		}
		if _, err := s.Claim(ctx, time.Minute, 0); err == nil {
			t.Fatal("a claim of no delivery was accepted")
		}
		subscribe(t, s, clientA, "s1", callback)
		authorised(t, s, clientA, "c1", "c2", "c3")
		first := claim(t, s, 2)
		if got := claimed(first); !slices.Equal(got, []string{"c1", "c2"}) || first[0].Lease != first[1].Lease || first[0].ID >= first[1].ID {
			t.Fatalf("claimed %+v, want c1 and c2 under one lease", first)
		}
		if got := claimed(claim(t, s, 10)); !slices.Equal(got, []string{"c3"}) {
			t.Fatalf("claimed %v, want c3 only", got)
		}
		set(time.Minute - time.Second)
		if got := claimed(claim(t, s, 10)); len(got) != 0 {
			t.Fatalf("claimed %v before the leases ended", got)
		}
		set(time.Minute)
		again := claim(t, s, 10)
		if got := claimed(again); !slices.Equal(got, []string{"c1", "c2", "c3"}) || again[0].Lease == first[0].Lease {
			t.Fatalf("claimed %+v when the leases ended, want all three under a new lease", again)
		}
	})

	t.Run("StaleLease", func(t *testing.T) {
		s, set := setup(t)
		subscribe(t, s, clientA, "s1", callback)
		authorised(t, s, clientA, "c1")
		d1 := claim(t, s, 1)[0]
		for _, d := range []store.Delivery{
			{ID: d1.ID, Lease: ""}, {ID: d1.ID, Lease: "other"}, {ID: 0, Lease: d1.Lease}, {ID: d1.ID + 100, Lease: d1.Lease},
		} {
			if err := s.Delivered(ctx, d, 200); !errors.Is(err, store.ErrStale) {
				t.Fatalf("delivered by %+v: %v, want ErrStale", d, err)
			}
			if err := s.Failed(ctx, d, 500, time.Minute); !errors.Is(err, store.ErrStale) {
				t.Fatalf("failed by %+v: %v, want ErrStale", d, err)
			}
		}
		set(time.Minute)
		d2 := claim(t, s, 1)[0]
		if d2.ID != d1.ID || d2.Lease == d1.Lease || d2.Attempt != 0 {
			t.Fatalf("claimed again %+v, want delivery %d under a new lease with no failure counted", d2, d1.ID)
		}
		if err := s.Delivered(ctx, d1, 200); !errors.Is(err, store.ErrStale) {
			t.Fatalf("delivered by the lost lease: %v, want ErrStale", err)
		}
		if err := s.Failed(ctx, d1, 500, time.Minute); !errors.Is(err, store.ErrStale) {
			t.Fatalf("failed by the lost lease: %v, want ErrStale", err)
		}
		if err := s.Delivered(ctx, d2, 202); err != nil {
			t.Fatal(err)
		}
		if got := events(t, s, clientA); len(got) != 0 {
			t.Fatalf("the delivered event is still unpublished: %v", rids(got))
		}
	})

	t.Run("DeliveredIsFinal", func(t *testing.T) {
		s, set := setup(t)
		subscribe(t, s, clientA, "s1", callback)
		authorised(t, s, clientA, "c1", "c2")
		ds := claim(t, s, 10)
		if err := s.Delivered(ctx, ds[0], 200); err != nil {
			t.Fatal(err)
		}
		if err := s.Delivered(ctx, ds[0], 200); !errors.Is(err, store.ErrStale) {
			t.Fatalf("delivered twice: %v, want ErrStale", err)
		}
		if err := s.Failed(ctx, ds[0], 500, time.Minute); !errors.Is(err, store.ErrStale) {
			t.Fatalf("a delivered delivery failed: %v, want ErrStale", err)
		}
		set(time.Hour)
		if got := claimed(claim(t, s, 10)); !slices.Equal(got, []string{"c2"}) {
			t.Fatalf("claimed %v, want only the undelivered c2", got)
		}
		if got := rids(events(t, s, clientA)); !slices.Equal(got, []string{"c2"}) {
			t.Fatalf("unpublished events %v, want c2 only", got)
		}
	})

	t.Run("FailedBacksOff", func(t *testing.T) {
		s, set := setup(t)
		subscribe(t, s, clientA, "s1", callback)
		authorised(t, s, clientA, "c1")
		d := claim(t, s, 1)[0]
		if err := s.Failed(ctx, d, 503, 5*time.Minute); err != nil {
			t.Fatal(err)
		}
		if err := s.Failed(ctx, d, 503, 5*time.Minute); !errors.Is(err, store.ErrStale) {
			t.Fatalf("a failure written twice by one lease: %v, want ErrStale", err)
		}
		if got := claimed(claim(t, s, 1)); len(got) != 0 {
			t.Fatalf("claimed %v at once after a failure", got)
		}
		set(5*time.Minute - time.Second)
		if got := claimed(claim(t, s, 1)); len(got) != 0 {
			t.Fatalf("claimed %v before the wait ended", got)
		}
		set(5 * time.Minute)
		again := claim(t, s, 1)
		if len(again) != 1 || again[0].ID != d.ID || again[0].Attempt != 1 {
			t.Fatalf("claimed %+v after the wait, want delivery %d with one failure", again, d.ID)
		}
		if err := s.Failed(ctx, again[0], 0, 0); err != nil {
			t.Fatal(err)
		}
		set(48 * time.Hour)
		if got := claimed(claim(t, s, 1)); len(got) != 0 {
			t.Fatalf("a dead delivery was claimed: %v", got)
		}
		if got := rids(events(t, s, clientA)); !slices.Equal(got, []string{"c1"}) {
			t.Fatalf("the event of a dead delivery is published: %v", got)
		}
	})

	t.Run("PollAcks", func(t *testing.T) {
		s, _ := setup(t)
		subscribe(t, s, clientA, "s1", callback)
		authorised(t, s, clientA, "a1", "a2", "a3", "a4")
		authorised(t, s, clientB, "b1")
		for _, max := range []int{-1, store.PollLimit + 1} {
			if _, _, err := s.Poll(ctx, clientA, nil, nil, max); err == nil {
				t.Fatalf("a poll of %d events was accepted", max)
			}
		}
		if got, more := poll(t, s, clientA, nil, nil, 0); len(got) != 0 || !more {
			t.Fatalf("a poll of no events returned %v and more %v, want none and more true", rids(got), more)
		}
		if got, more := poll(t, s, clientA, nil, nil, 2); !slices.Equal(rids(got), []string{"a1", "a2"}) || !more {
			t.Fatalf("a poll of two returned %v and more %v, want a1 a2 and more true", rids(got), more)
		}
		all, more := poll(t, s, clientA, nil, nil, store.PollLimit)
		if !slices.Equal(rids(all), []string{"a1", "a2", "a3", "a4"}) || more {
			t.Fatalf("a poll returned %v and more %v, want all four and more false", rids(all), more)
		}
		b := events(t, s, clientB)
		if !slices.Equal(rids(b), []string{"b1"}) {
			t.Fatalf("events of %s: %v", clientB, rids(b))
		}
		// Own ack and own error publish; another client's identifier and an unknown one are
		// ignored; maxEvents 0 acknowledges only.
		got, more := poll(t, s, clientA, []string{all[0].JTI, b[0].JTI, "unknown"}, map[string]string{all[1].JTI: "jwtIss", b[0].JTI: "jwtIss"}, 0)
		if len(got) != 0 || !more {
			t.Fatalf("an acknowledging poll of no events returned %v and more %v", rids(got), more)
		}
		if got := rids(events(t, s, clientA)); !slices.Equal(got, []string{"a3", "a4"}) {
			t.Fatalf("events after the acknowledgement %v, want a3 a4", got)
		}
		if got := events(t, s, clientB); len(got) != 1 || got[0] != b[0] {
			t.Fatalf("another client's acknowledgement changed %s's event: %+v", clientB, got)
		}
		if got := claimed(claim(t, s, 10)); !slices.Equal(got, []string{"a3", "a4"}) {
			t.Fatalf("claimed %v, want the deliveries of the unacknowledged a3 a4 only", got)
		}
		if got, _ := poll(t, s, clientA, []string{all[0].JTI}, nil, store.PollLimit); !slices.Equal(rids(got), []string{"a3", "a4"}) {
			t.Fatalf("a second acknowledgement of a1 returned %v", rids(got))
		}
		if got, more := poll(t, s, clientA, []string{all[2].JTI}, map[string]string{all[3].JTI: "jwtSig"}, store.PollLimit); len(got) != 0 || more {
			t.Fatalf("after acknowledging everything a poll returned %v and more %v", rids(got), more)
		}
	})

	t.Run("CallbackRemovedCancels", func(t *testing.T) {
		s, set := setup(t)
		subscribe(t, s, clientA, "s1", callback)
		authorised(t, s, clientA, "c1", "c2")
		change := func(cb string) {
			t.Helper()
			if _, err := s.ChangeSubscription(ctx, store.Subscription{ID: "s1", ClientID: clientA, CallbackURL: cb, Version: "4.0"}); err != nil {
				t.Fatal(err)
			}
		}
		change(callback + "/v2")
		ds := claim(t, s, 10)
		if !slices.Equal(claimed(ds), []string{"c1", "c2"}) || ds[0].CallbackURL != callback+"/v2" {
			t.Fatalf("after a change of the address claimed %+v, want c1 c2 to the new address", ds)
		}
		set(time.Minute)
		change("")
		if got := claimed(claim(t, s, 10)); len(got) != 0 {
			t.Fatalf("claimed %v without a callback address", got)
		}
		change(callback)
		if got := claimed(claim(t, s, 10)); len(got) != 0 {
			t.Fatalf("cancelled deliveries were claimed again: %v", got)
		}
		if err := s.Delivered(ctx, ds[0], 200); !errors.Is(err, store.ErrStale) {
			t.Fatalf("a cancelled delivery was delivered: %v, want ErrStale", err)
		}
		authorised(t, s, clientA, "c3")
		if got := claimed(claim(t, s, 10)); !slices.Equal(got, []string{"c3"}) {
			t.Fatalf("claimed %v, want the new c3", got)
		}
	})

	t.Run("UnsubscribeCancels", func(t *testing.T) {
		s, set := setup(t)
		subscribe(t, s, clientA, "s1", callback)
		subscribe(t, s, clientB, "s2", callback)
		authorised(t, s, clientA, "c1", "c2")
		authorised(t, s, clientB, "b1")
		ds := claim(t, s, 10)
		if err := s.Failed(ctx, ds[0], 500, 0); err != nil {
			t.Fatal(err)
		}
		if err := s.Unsubscribe(ctx, clientA, "s1"); err != nil {
			t.Fatal(err)
		}
		subscribe(t, s, clientA, "s3", callback)
		set(time.Hour)
		if got := claimed(claim(t, s, 10)); !slices.Equal(got, []string{"b1"}) {
			t.Fatalf("claimed %v, want only %s's b1", got, clientB)
		}
		authorised(t, s, clientA, "c3")
		if got := claimed(claim(t, s, 10)); !slices.Equal(got, []string{"c3"}) {
			t.Fatalf("claimed %v, want the new c3", got)
		}
	})

	t.Run("Subscriptions", func(t *testing.T) {
		s, set := setup(t)
		for _, bad := range []store.Subscription{
			{ClientID: clientA, Version: "4.0"}, {ID: "s0", Version: "4.0"}, {ID: "s0", ClientID: clientA},
		} {
			if _, err := s.Subscribe(ctx, bad); err == nil || errors.Is(err, store.ErrSubscribed) {
				t.Fatalf("subscribe %+v: %v, want a refusal", bad, err)
			}
		}
		want := store.Subscription{ID: "s-a", ClientID: clientA, CallbackURL: callback, EventTypes: []string{store.EventResourceUpdate}, Version: "4.0"}
		got, err := s.Subscribe(ctx, want)
		want.CreatedAt = t0
		if err != nil || !sameSubscription(got, want) {
			t.Fatalf("subscribed %+v, %v, want %+v", got, err, want)
		}
		if list, err := s.Subscriptions(ctx, clientA); err != nil || len(list) != 1 || !sameSubscription(list[0], want) {
			t.Fatalf("subscriptions %+v, %v, want %+v", list, err, want)
		}
		if list, err := s.Subscriptions(ctx, clientB); err != nil || len(list) != 0 {
			t.Fatalf("subscriptions of %s: %+v, %v, want none", clientB, list, err)
		}
		if _, err := s.Subscribe(ctx, store.Subscription{ID: "s-a", ClientID: clientB, Version: "4.0"}); err == nil || errors.Is(err, store.ErrSubscribed) {
			t.Fatalf("a second subscription with the identifier s-a: %v, want a refusal that is not ErrSubscribed", err)
		}
		subscribe(t, s, clientB, "s-b", "")
		for _, other := range []store.Subscription{
			{ID: "s-a", ClientID: clientB, Version: "4.1"}, {ID: "nope", ClientID: clientA, Version: "4.1"},
		} {
			if _, err := s.ChangeSubscription(ctx, other); !errors.Is(err, store.ErrNoSubscription) {
				t.Fatalf("change %+v: %v, want ErrNoSubscription", other, err)
			}
		}
		if _, err := s.ChangeSubscription(ctx, store.Subscription{ID: "s-a", ClientID: clientA}); err == nil || errors.Is(err, store.ErrNoSubscription) {
			t.Fatalf("a change without a version: %v, want a refusal", err)
		}
		set(time.Hour)
		changed := store.Subscription{ID: "s-a", ClientID: clientA, CallbackURL: callback + "/v2", Version: "4.1", CreatedAt: t0}
		if got, err := s.ChangeSubscription(ctx, changed); err != nil || !sameSubscription(got, changed) {
			t.Fatalf("changed %+v, %v, want %+v", got, err, changed)
		}
		if list, err := s.Subscriptions(ctx, clientA); err != nil || len(list) != 1 || !sameSubscription(list[0], changed) {
			t.Fatalf("subscriptions %+v, %v, want %+v", list, err, changed)
		}
		for _, bad := range [][2]string{{clientB, "s-a"}, {clientA, "nope"}} {
			if err := s.Unsubscribe(ctx, bad[0], bad[1]); !errors.Is(err, store.ErrNoSubscription) {
				t.Fatalf("unsubscribe %v: %v, want ErrNoSubscription", bad, err)
			}
		}
		if err := s.Unsubscribe(ctx, clientA, "s-a"); err != nil {
			t.Fatal(err)
		}
		if list, err := s.Subscriptions(ctx, clientA); err != nil || len(list) != 0 {
			t.Fatalf("subscriptions after the deletion %+v, %v", list, err)
		}
		if err := s.Unsubscribe(ctx, clientA, "s-a"); !errors.Is(err, store.ErrNoSubscription) {
			t.Fatalf("a second deletion: %v, want ErrNoSubscription", err)
		}
		if list, err := s.Subscriptions(ctx, clientB); err != nil || len(list) != 1 || list[0].ID != "s-b" {
			t.Fatalf("subscriptions of %s: %+v, %v", clientB, list, err)
		}
	})

	t.Run("TwoRelaysClaimOnce", func(t *testing.T) {
		s, _ := setup(t)
		subscribe(t, s, clientA, "s1", callback)
		var ids []string
		for i := range 24 {
			ids = append(ids, fmt.Sprintf("c%02d", i))
		}
		authorised(t, s, clientA, ids...)
		var (
			wg   sync.WaitGroup
			mu   sync.Mutex
			seen = map[int64]int{}
			errs []error
		)
		for range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					ds, err := s.Claim(ctx, time.Minute, 3)
					mu.Lock()
					if err != nil {
						errs = append(errs, err)
					}
					for _, d := range ds {
						seen[d.ID]++
					}
					mu.Unlock()
					if err != nil || len(ds) == 0 {
						return
					}
				}
			}()
		}
		wg.Wait()
		if len(errs) != 0 {
			t.Fatal(errs)
		}
		if len(seen) != len(ids) {
			t.Fatalf("%d deliveries claimed, want %d", len(seen), len(ids))
		}
		for id, n := range seen {
			if n != 1 {
				t.Fatalf("delivery %d claimed %d times", id, n)
			}
		}
	})

	t.Run("ConcurrentSetPaymentAppendsOnce", func(t *testing.T) {
		s, _ := setup(t)
		create(t, s, "c1", consent.Payment, clientA)
		if _, _, err := s.AddPayment(ctx, record("k1", "pay1"), payment("pay1", "c1")); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		errs := make(chan error, 8)
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := s.SetPayment(ctx, store.Payment{ID: "pay1", LedgerID: "pay-000001", Status: store.PaymentAccepted, StatusAt: t0})
				errs <- err
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		if got := events(t, s, clientA); len(got) != 1 || got[0].RID != "pay1" {
			t.Fatalf("events %v, want the one change to accepted", rids(got))
		}
	})

	t.Run("SubscribeOnce", func(t *testing.T) {
		s, _ := setup(t)
		var (
			wg         sync.WaitGroup
			mu         sync.Mutex
			ok, twice  int
			unexpected []error
		)
		for i := range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := s.Subscribe(ctx, store.Subscription{ID: fmt.Sprintf("s%d", i), ClientID: clientA, CallbackURL: callback, Version: "4.0"})
				mu.Lock()
				defer mu.Unlock()
				switch {
				case err == nil:
					ok++
				case errors.Is(err, store.ErrSubscribed):
					twice++
				default:
					unexpected = append(unexpected, err)
				}
			}()
		}
		wg.Wait()
		if ok != 1 || twice != 7 || len(unexpected) != 0 {
			t.Fatalf("%d subscribed, %d refused as subscribed, other errors %v; want 1 and 7", ok, twice, unexpected)
		}
		if list, err := s.Subscriptions(ctx, clientA); err != nil || len(list) != 1 {
			t.Fatalf("subscriptions %+v, %v, want one", list, err)
		}
	})
}

func sameSubscription(a, b store.Subscription) bool {
	return a.ID == b.ID && a.ClientID == b.ClientID && a.CallbackURL == b.CallbackURL && slices.Equal(a.EventTypes, b.EventTypes) &&
		a.Version == b.Version && a.CreatedAt.Equal(b.CreatedAt)
}
