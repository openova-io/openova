package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/products/fingate/internal/consent"
	"github.com/openova-io/openova/products/fingate/internal/store"
)

// PaymentStore is a store of consents that keeps payments too.
type PaymentStore interface {
	store.Store
	store.Payments
}

// RunPayments runs every test of the payments port against stores made by open.
func RunPayments(t *testing.T, open func(t *testing.T, now func() time.Time) PaymentStore) {
	t0 := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
	ctx := context.Background()
	setup := func(t *testing.T, consents ...string) PaymentStore {
		t.Helper()
		s := open(t, func() time.Time { return t0 })
		for _, id := range consents {
			if _, err := s.Create(ctx, store.Consent{ID: id, Family: consent.Payment, ClientID: "acme-pay.wallet",
				Request: []byte(`{"Data":{"Initiation":{}},"Risk":{}}`)}); err != nil {
				t.Fatal(err)
			}
		}
		return s
	}
	record := func(key, hash, resource string, at time.Time) store.Idempotency {
		return store.Idempotency{ClientID: "acme-pay.wallet", Operation: "pdp", Key: key, Hash: hash, Resource: resource,
			CreatedAt: at, ExpiresAt: at.Add(24 * time.Hour)}
	}
	payment := func(id, consentID string) store.Payment {
		return store.Payment{ID: id, ConsentID: consentID, ClientID: "acme-pay.wallet", Status: store.PaymentPending,
			StatusAt: t0, CreatedAt: t0}
	}
	same := func(t *testing.T, got, want store.Idempotency) {
		t.Helper()
		if got.ClientID != want.ClientID || got.Operation != want.Operation || got.Key != want.Key || got.Hash != want.Hash ||
			got.Resource != want.Resource || !got.CreatedAt.Equal(want.CreatedAt) || !got.ExpiresAt.Equal(want.ExpiresAt) {
			t.Fatalf("record %+v, want %+v", got, want)
		}
	}
	key := func(t *testing.T, s PaymentStore, k string) (store.Idempotency, bool) {
		t.Helper()
		rec, ok, err := s.Key(ctx, "acme-pay.wallet", "pdp", k)
		if err != nil {
			t.Fatal(err)
		}
		return rec, ok
	}
	paymentOf := func(t *testing.T, s PaymentStore, id string) (store.Payment, bool) {
		t.Helper()
		p, ok, err := s.Payment(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return p, ok
	}

	t.Run("ReserveOnceUnderConcurrency", func(t *testing.T) {
		s := setup(t)
		const n = 16
		var (
			wg    sync.WaitGroup
			mu    sync.Mutex
			fresh []string
			held  = map[string]bool{}
			errs  []error
		)
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				rec, ok, err := s.Reserve(ctx, record("k1", "h1", fmt.Sprintf("r-%02d", i), t0))
				mu.Lock()
				defer mu.Unlock()
				if err != nil {
					errs = append(errs, err)
					return
				}
				if ok {
					fresh = append(fresh, rec.Resource)
				}
				held[rec.Resource] = true
			}()
		}
		wg.Wait()
		if len(errs) != 0 || len(fresh) != 1 || len(held) != 1 || !held[fresh[0]] {
			t.Fatalf("errors %v, fresh %v, held %v: want one fresh record that every call returns", errs, fresh, held)
		}
		got, ok := key(t, s, "k1")
		if !ok || got.Resource != fresh[0] {
			t.Fatalf("stored %+v %v, want the resource %s", got, ok, fresh[0])
		}
	})
	t.Run("ReserveKeepsTheLiveRecord", func(t *testing.T) {
		s := setup(t)
		first := record("k1", "h1", "r-1", t0)
		if got, ok, err := s.Reserve(ctx, first); err != nil || !ok {
			t.Fatalf("first: %+v %v %v", got, ok, err)
		}
		late := record("k1", "h2", "r-2", first.ExpiresAt.Add(-time.Microsecond))
		got, ok, err := s.Reserve(ctx, late)
		if err != nil || ok {
			t.Fatalf("a call before the expiry took the key: %v %v", ok, err)
		}
		same(t, got, first)
		if other, ok, err := s.Reserve(ctx, store.Idempotency{ClientID: "other.app", Operation: "pdp", Key: "k1", Hash: "h3",
			Resource: "r-3", CreatedAt: t0, ExpiresAt: first.ExpiresAt}); err != nil || !ok || other.Resource != "r-3" {
			t.Fatalf("another client's key: %+v %v %v", other, ok, err)
		}
		over := record("k1", "h2", "r-2", first.ExpiresAt)
		got, ok, err = s.Reserve(ctx, over)
		if err != nil || !ok {
			t.Fatalf("a call at the expiry did not take the key: %v %v", ok, err)
		}
		same(t, got, over)
		stored, _ := key(t, s, "k1")
		same(t, stored, over)
		if _, _, err := s.Reserve(ctx, store.Idempotency{ClientID: "acme-pay.wallet", Operation: "pdp", Key: "k2", Resource: "r", CreatedAt: t0,
			ExpiresAt: first.ExpiresAt}); err == nil {
			t.Fatal("a record without a hash was stored")
		}
		if _, ok := key(t, s, "k2"); ok {
			t.Fatal("the refused record is stored")
		}
	})
	t.Run("AddPaymentOncePerConsent", func(t *testing.T) {
		s := setup(t, "c1", "c2")
		first := record("k1", "h1", "p1", t0)
		got, ok, err := s.AddPayment(ctx, first, payment("p1", "c1"))
		if err != nil || !ok {
			t.Fatalf("first: %+v %v %v", got, ok, err)
		}
		same(t, got, first)
		p, ok := paymentOf(t, s, "p1")
		if !ok || p.ConsentID != "c1" || p.ClientID != "acme-pay.wallet" || p.Status != store.PaymentPending || p.LedgerID != "" || !p.CreatedAt.Equal(t0) {
			t.Fatalf("stored %+v %v", p, ok)
		}
		// The same key again: the first record answers and nothing is written.
		got, ok, err = s.AddPayment(ctx, record("k1", "h1", "p1b", t0.Add(time.Minute)), payment("p1b", "c1"))
		if err != nil || ok {
			t.Fatalf("repeat: %v %v", ok, err)
		}
		same(t, got, first)
		if _, ok := paymentOf(t, s, "p1b"); ok {
			t.Fatal("a repeated key stored a second payment")
		}
		// Another key on the paid consent: refused with the payment that holds it, and its record is not written.
		_, _, err = s.AddPayment(ctx, record("k2", "h2", "p2", t0), payment("p2", "c1"))
		var refusal *store.PaidError
		if !errors.Is(err, store.ErrPaid) || !errors.As(err, &refusal) || refusal.ConsentID != "c1" || refusal.PaymentID != "p1" {
			t.Fatalf("a second payment of c1: %v, want ErrPaid naming p1", err)
		}
		if _, ok := key(t, s, "k2"); ok {
			t.Fatal("the refused payment left its key")
		}
		if _, ok := paymentOf(t, s, "p2"); ok {
			t.Fatal("the refused payment is stored")
		}
		// The expired key taken over for the paid consent: refused, and the first record stays.
		if _, _, err := s.AddPayment(ctx, record("k1", "h9", "p9", first.ExpiresAt), payment("p9", "c1")); !errors.Is(err, store.ErrPaid) {
			t.Fatalf("a takeover payment of c1: %v, want ErrPaid", err)
		}
		stored, _ := key(t, s, "k1")
		same(t, stored, first)
		// A consent that does not exist.
		if _, _, err := s.AddPayment(ctx, record("k3", "h3", "p3", t0), payment("p3", "nope")); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("a payment of no consent: %v, want ErrNotFound", err)
		}
		if _, ok := key(t, s, "k3"); ok {
			t.Fatal("the payment of no consent left its key")
		}
		// A payment that is not the record's resource.
		if _, _, err := s.AddPayment(ctx, record("k4", "h4", "p4", t0), payment("p5", "c2")); err == nil {
			t.Fatal("a payment that is not the key's resource was stored")
		}
		// The same key for c2 from many calls at once: one payment.
		const n = 8
		var (
			wg    sync.WaitGroup
			mu    sync.Mutex
			fresh []string
			held  = map[string]bool{}
			errs  []error
		)
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				id := fmt.Sprintf("q-%d", i)
				rec, ok, err := s.AddPayment(ctx, record("k5", "h5", id, t0), payment(id, "c2"))
				mu.Lock()
				defer mu.Unlock()
				if err != nil {
					errs = append(errs, err)
					return
				}
				if ok {
					fresh = append(fresh, rec.Resource)
				}
				held[rec.Resource] = true
			}()
		}
		wg.Wait()
		if len(errs) != 0 || len(fresh) != 1 || len(held) != 1 || !held[fresh[0]] {
			t.Fatalf("errors %v, fresh %v, held %v: want one payment that every call returns", errs, fresh, held)
		}
		var paid []string
		for i := range n {
			if _, found := paymentOf(t, s, fmt.Sprintf("q-%d", i)); found {
				paid = append(paid, fmt.Sprintf("q-%d", i))
			}
		}
		if len(paid) != 1 || paid[0] != fresh[0] {
			t.Fatalf("stored payments of c2 %v, want only %s", paid, fresh[0])
		}
	})
	t.Run("SetPaymentWritesTheLedgerIdentifierOnce", func(t *testing.T) {
		s := setup(t, "c1")
		if _, _, err := s.AddPayment(ctx, record("k1", "h1", "p1", t0), payment("p1", "c1")); err != nil {
			t.Fatal(err)
		}
		at := t0.Add(time.Second)
		got, err := s.SetPayment(ctx, store.Payment{ID: "p1", LedgerID: "pay-000001", Status: store.PaymentAccepted, StatusAt: at})
		if err != nil || got.LedgerID != "pay-000001" || got.Status != store.PaymentAccepted || !got.StatusAt.Equal(at) || got.ConsentID != "c1" {
			t.Fatalf("set: %+v %v", got, err)
		}
		if _, err := s.SetPayment(ctx, store.Payment{ID: "p1", LedgerID: "pay-000002", Status: store.PaymentSettled, StatusAt: at}); err == nil {
			t.Fatal("a second ledger identifier was written")
		}
		if _, err := s.SetPayment(ctx, store.Payment{ID: "p1", LedgerID: "pay-000001", Status: "lost", StatusAt: at}); err == nil {
			t.Fatal("an unknown status was written")
		}
		p, _ := paymentOf(t, s, "p1")
		if p.LedgerID != "pay-000001" || p.Status != store.PaymentAccepted {
			t.Fatalf("after the refusals: %+v", p)
		}
		later := at.Add(time.Hour)
		if got, err := s.SetPayment(ctx, store.Payment{ID: "p1", LedgerID: "pay-000001", Status: store.PaymentSettled, StatusReason: "booked", StatusAt: later}); err != nil ||
			got.Status != store.PaymentSettled || got.StatusReason != "booked" || !got.StatusAt.Equal(later) {
			t.Fatalf("settle: %+v %v", got, err)
		}
		if _, err := s.SetPayment(ctx, store.Payment{ID: "nope", Status: store.PaymentPending, StatusAt: at}); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("an unknown payment: %v, want ErrNotFound", err)
		}
		if p, ok, err := s.Payment(ctx, "nope"); err != nil || ok {
			t.Fatalf("read an unknown payment: %+v %v %v", p, ok, err)
		}
	})
	t.Run("SetPaymentNeverLeavesAFinalStatus", func(t *testing.T) {
		s := setup(t, "c1", "c2")
		at := t0.Add(time.Second)
		for _, id := range []string{"p1", "p2"} {
			c := map[string]string{"p1": "c1", "p2": "c2"}[id]
			if _, _, err := s.AddPayment(ctx, record("k-"+id, "h-"+id, id, t0), payment(id, c)); err != nil {
				t.Fatal(err)
			}
		}
		// Two writers read p1 while it is accepted; the first settles it, the stale one still writes accepted.
		if _, err := s.SetPayment(ctx, store.Payment{ID: "p1", LedgerID: "pay-000001", Status: store.PaymentAccepted, StatusAt: at}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.SetPayment(ctx, store.Payment{ID: "p1", LedgerID: "pay-000001", Status: store.PaymentSettled, StatusReason: "booked", StatusAt: at}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.SetPayment(ctx, store.Payment{ID: "p2", LedgerID: "pay-000002", Status: store.PaymentRejected, StatusReason: "no funds", StatusAt: at}); err != nil {
			t.Fatal(err)
		}
		later := at.Add(time.Minute)
		for _, w := range []struct{ id, ledger, status string }{
			{"p1", "pay-000001", store.PaymentAccepted}, // the stale writer
			{"p1", "pay-000001", store.PaymentPending},
			{"p1", "pay-000001", store.PaymentRejected},
			{"p2", "pay-000002", store.PaymentSettled},
			{"p2", "pay-000002", store.PaymentPending},
		} {
			if _, err := s.SetPayment(ctx, store.Payment{ID: w.id, LedgerID: w.ledger, Status: w.status, StatusReason: "moved", StatusAt: later}); !errors.Is(err, store.ErrFinal) {
				t.Fatalf("%s to %s: %v, want ErrFinal", w.id, w.status, err)
			}
		}
		if p, _ := paymentOf(t, s, "p1"); p.Status != store.PaymentSettled || p.StatusReason != "booked" || !p.StatusAt.Equal(at) {
			t.Fatalf("p1 after the refusals: %+v", p)
		}
		if p, _ := paymentOf(t, s, "p2"); p.Status != store.PaymentRejected || p.StatusReason != "no funds" || !p.StatusAt.Equal(at) {
			t.Fatalf("p2 after the refusals: %+v", p)
		}
		// The same final status again is a read of what the ledger already said: it is written.
		if got, err := s.SetPayment(ctx, store.Payment{ID: "p1", LedgerID: "pay-000001", Status: store.PaymentSettled, StatusReason: "booked", StatusAt: later}); err != nil ||
			got.Status != store.PaymentSettled || !got.StatusAt.Equal(later) {
			t.Fatalf("settled again: %+v %v", got, err)
		}
	})
	recurring := func(id string, at time.Time) store.Payment {
		return store.Payment{ID: id, ConsentID: "c1", ClientID: "acme-pay.wallet", Status: store.PaymentPending, StatusAt: at, CreatedAt: at,
			Amount: "10.50", Currency: "GBP", Request: json.RawMessage(`{"Data":{"ConsentId":"c1"},"Risk":{}}`)}
	}
	allowAll := func(consent.State, []store.Payment) error { return nil }
	t.Run("AddRecurringReadsThePriorPaymentsAndKeepsTheKey", func(t *testing.T) {
		s := setup(t, "c1")
		var states []consent.State
		if _, fresh, err := s.AddRecurring(ctx, record("k1", "h1", "v1", t0), recurring("v1", t0), func(st consent.State, _ []store.Payment) error {
			states = append(states, st)
			return nil
		}); err != nil || !fresh {
			t.Fatalf("first: %v %v", fresh, err)
		}
		if _, err := s.Authorise(ctx, "c1", "cust-1", []string{"acc-1"}); err != nil {
			t.Fatal(err)
		}
		var seen []string
		at := t0.Add(time.Minute)
		if _, fresh, err := s.AddRecurring(ctx, record("k2", "h2", "v2", at), recurring("v2", at), func(st consent.State, prior []store.Payment) error {
			states = append(states, st)
			for _, p := range prior {
				seen = append(seen, p.ID+" "+p.Amount+" "+p.Currency)
			}
			return nil
		}); err != nil || !fresh {
			t.Fatalf("second: %v %v", fresh, err)
		}
		if len(seen) != 1 || seen[0] != "v1 10.50 GBP" {
			t.Fatalf("the second payment saw %v, want [v1 10.50 GBP]", seen)
		}
		// allow reads the state of the consent as stored at the time of the write.
		if !slices.Equal(states, []consent.State{consent.Awaiting, consent.Authorised}) {
			t.Fatalf("allow saw the states %v, want [awaiting authorised]", states)
		}
		// The same key again returns the first record and never calls allow.
		got, fresh, err := s.AddRecurring(ctx, record("k1", "h1", "v9", at), recurring("v9", at), func(consent.State, []store.Payment) error {
			t.Fatal("allow called for a held key")
			return nil
		})
		if err != nil || fresh || got.Resource != "v1" {
			t.Fatalf("repeat: %+v %v %v, want the record of v1", got, fresh, err)
		}
		p, ok := paymentOf(t, s, "v2")
		if !ok || !p.Recurring || p.Amount != "10.50" || p.Currency != "GBP" || string(p.Request) != `{"Data":{"ConsentId":"c1"},"Risk":{}}` {
			t.Fatalf("stored %+v %v", p, ok)
		}
		if _, ok := paymentOf(t, s, "v9"); ok {
			t.Fatal("the repeat stored a payment")
		}
		// A recurring payment is not the one payment of the consent.
		if _, fresh, err := s.AddPayment(ctx, record("k3", "h3", "p1", at), payment("p1", "c1")); err != nil || !fresh {
			t.Fatalf("a single payment next to recurring ones: %v %v", fresh, err)
		}
		if p, _ := paymentOf(t, s, "p1"); p.Recurring {
			t.Fatalf("the single payment reads as recurring: %+v", p)
		}
	})
	t.Run("AddRecurringRefusedWritesNothing", func(t *testing.T) {
		s := setup(t, "c1")
		over := errors.New("over the limit")
		if _, _, err := s.AddRecurring(ctx, record("k1", "h1", "v1", t0), recurring("v1", t0), func(consent.State, []store.Payment) error { return over }); !errors.Is(err, over) || err.Error() != over.Error() {
			t.Fatalf("refused: %v, want the error of allow as it is", err)
		}
		if _, ok := paymentOf(t, s, "v1"); ok {
			t.Fatal("a refused payment was stored")
		}
		if _, ok := key(t, s, "k1"); ok {
			t.Fatal("a refused payment kept its key")
		}
		if _, _, err := s.AddRecurring(ctx, record("k2", "h2", "v2", t0), store.Payment{ID: "v2", ConsentID: "c9", ClientID: "acme-pay.wallet",
			Status: store.PaymentPending, StatusAt: t0, CreatedAt: t0, Amount: "1", Currency: "GBP", Request: json.RawMessage(`{}`)}, allowAll); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("unknown consent: %v, want ErrNotFound", err)
		}
		bad := recurring("v3", t0)
		bad.Amount = ""
		if _, _, err := s.AddRecurring(ctx, record("k3", "h3", "v3", t0), bad, allowAll); err == nil {
			t.Fatal("a recurring payment without an amount was stored")
		}
	})
	t.Run("AddRecurringChecksOneAtATime", func(t *testing.T) {
		s := setup(t, "c1")
		const n, limit = 12, 3
		var (
			wg   sync.WaitGroup
			mu   sync.Mutex
			made int
			errs []error
		)
		full := errors.New("full")
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				id := fmt.Sprintf("v%02d", i)
				_, fresh, err := s.AddRecurring(ctx, record("k-"+id, "h", id, t0), recurring(id, t0), func(_ consent.State, prior []store.Payment) error {
					if len(prior) >= limit {
						return full
					}
					return nil
				})
				mu.Lock()
				defer mu.Unlock()
				switch {
				case errors.Is(err, full):
				case err != nil:
					errs = append(errs, err)
				case fresh:
					made++
				}
			}()
		}
		wg.Wait()
		if len(errs) != 0 || made != limit {
			t.Fatalf("errors %v, %d payments made, want exactly %d", errs, made, limit)
		}
	})
}
