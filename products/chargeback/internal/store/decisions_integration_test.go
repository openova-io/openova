package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/store"
	"github.com/openova-io/openova/products/chargeback/internal/testdb"
)

// decisionClock is the present the decision tests give the store: a fixed
// UTC instant, so no sequence depends on the day, the hour or the zone the
// test runs in.
var decisionClock = time.Date(2026, 11, 20, 9, 30, 0, 0, time.UTC)

// decisionOrg opens a store on decisionClock with the Organization customer
// slug; it returns the store and the customer's id.
func decisionOrg(t *testing.T, slug string) (*store.Store, string) {
	t.Helper()
	st := testdb.Open(t)
	st.SetClock(func() time.Time { return decisionClock })
	c, err := st.CreateCustomer(context.Background(), store.CustomerInput{Slug: slug, Name: slug, AdminEmail: "ap@" + slug + ".example", Kind: "organization", OrgSlug: slug})
	if err != nil {
		t.Fatal(err)
	}
	return st, c.ID
}

// countRows counts the rows of table (entitlement_decisions or event_outbox).
func countRows(t *testing.T, st *store.Store, table string) int {
	t.Helper()
	var n int
	if err := st.DB().QueryRowContext(context.Background(), `SELECT count(*) FROM `+table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// record is RecordDecision that fails the test on an error.
func record(t *testing.T, st *store.Store, slug, decision, reason string, until *time.Time, publish bool) (string, int64) {
	t.Helper()
	id, seq, err := st.RecordDecision(context.Background(), slug, decision, reason, until, publish)
	if err != nil {
		t.Fatalf("RecordDecision(%s, %s, publish %v): %v", slug, decision, publish, err)
	}
	return id, seq
}

// With publish the decision and its event are written together: one row of
// each, the event's id is the decision's id, its CloudEvents subject is the
// Organization and its payload the decision. Without publish the decision is
// written and no event at all.
func TestIntegrationRecordDecision_PublishWritesTheDecisionAndItsEventTogether(t *testing.T) {
	until := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for _, publish := range []bool{true, false} {
		t.Run(fmt.Sprintf("publish=%v", publish), func(t *testing.T) {
			st, customerID := decisionOrg(t, "acme")
			id, seq := record(t, st, " Acme ", store.DecisionOverageStop, "spend limit 50.000 reached", &until, publish)
			if seq != decisionClock.UnixMilli() {
				t.Fatalf("the first sequence = %d, want the clock in milliseconds %d", seq, decisionClock.UnixMilli())
			}
			got, err := st.DecisionsOf(context.Background(), "acme")
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != 1 || got[0].ID != id || got[0].Sequence != seq || got[0].CustomerID != customerID || got[0].OrgSlug != "acme" ||
				got[0].Decision != store.DecisionOverageStop || got[0].Reason != "spend limit 50.000 reached" || got[0].Until == nil || !got[0].Until.Equal(until) ||
				!got[0].CreatedAt.Equal(decisionClock) || got[0].AppliedAt != nil {
				t.Fatalf("decisions = %+v; want the one overage-stop %s, sequence %d, of customer %s", got, id, seq, customerID)
			}
			if publish {
				if n := countRows(t, st, "event_outbox"); n != 1 {
					t.Fatalf("event_outbox holds %d rows, want 1", n)
				}
				ev, err := st.EventByID(context.Background(), id)
				if err != nil {
					t.Fatalf("no event with the decision's id %s: %v", id, err)
				}
				want := store.DecisionEvent{DecisionID: id, Sequence: seq, Organization: "acme", Decision: "overage-stop", Reason: "spend limit 50.000 reached", Until: "2026-12-01T00:00:00Z"}
				var payload store.DecisionEvent
				dec := json.NewDecoder(strings.NewReader(string(ev.Payload)))
				dec.DisallowUnknownFields()
				if err := dec.Decode(&payload); err != nil || payload != want || ev.Subject != store.EntitlementDecisionSubject || ev.CESubject != "acme" {
					t.Fatalf("event %s %s %s (%v); want subject %s, CloudEvents subject acme, payload %+v", ev.Subject, ev.CESubject, ev.Payload, err, store.EntitlementDecisionSubject, want)
				}
			} else if n := countRows(t, st, "event_outbox"); n != 0 {
				t.Fatalf("event_outbox holds %d rows without publish, want 0", n)
			}
		})
	}
}

// The five cells of the order table, on the side of the engine that sends.
// A receiver applies a decision only when its sequence is above the last one
// the Organization carries (the other side of this table is
// products/catalyst/bootstrap/api/internal/handler/org_decision_order_table_test.go).
func TestIntegrationRecordDecision_OrderTable(t *testing.T) {
	ctx := context.Background()
	cells := []struct {
		name string
		run  func(t *testing.T, st *store.Store)
	}{
		{"the same decision delivered twice: one decision and one event, the repeat carries the same identifier and sequence", func(t *testing.T, st *store.Store) {
			for _, publish := range []bool{true, false} {
				slug := map[bool]string{true: "acme", false: "beta"}[publish]
				id1, seq1 := record(t, st, slug, store.DecisionSuspend, "invoice 7 is overdue", nil, publish)
				id2, seq2 := record(t, st, slug, store.DecisionSuspend, "invoice 7 is overdue", nil, publish)
				if id2 != id1 || seq2 != seq1 {
					t.Fatalf("publish %v: the repeat is %s %d, want the first %s %d", publish, id2, seq2, id1, seq1)
				}
			}
			if d, e := countRows(t, st, "entitlement_decisions"), countRows(t, st, "event_outbox"); d != 2 || e != 1 {
				t.Fatalf("%d decisions and %d events; want 2 decisions (one per Organization) and 1 event (the published one)", d, e)
			}
		}},
		{"two decisions out of order: the engine never numbers a decision below the newest of its Organization", func(t *testing.T, st *store.Store) {
			var last int64
			for i, d := range []string{store.DecisionSuspend, store.DecisionResume, store.DecisionSuspend, store.DecisionResume} {
				_, seq := record(t, st, "acme", d, "", nil, true)
				if seq <= last {
					t.Fatalf("decision %d (%s) has sequence %d, not above the newest %d", i, d, seq, last)
				}
				last = seq
			}
			got, err := st.DecisionsOf(ctx, "acme")
			if err != nil || len(got) != 4 || got[0].Decision != store.DecisionSuspend || got[3].Decision != store.DecisionResume || got[3].Sequence != last {
				t.Fatalf("decisions %+v %v; want the four in the order recorded", got, err)
			}
		}},
		{"a gap in the sequence: a later clock numbers the decision by the clock, a clock that stepped back by the newest plus one", func(t *testing.T, st *store.Store) {
			_, first := record(t, st, "acme", store.DecisionSuspend, "", nil, true)
			later := decisionClock.Add(time.Hour)
			st.SetClock(func() time.Time { return later })
			_, second := record(t, st, "acme", store.DecisionResume, "", nil, true)
			if second != later.UnixMilli() || second-first != int64(time.Hour/time.Millisecond) {
				t.Fatalf("the sequence an hour later = %d, want %d (a gap of an hour in milliseconds after %d)", second, later.UnixMilli(), first)
			}
			st.SetClock(func() time.Time { return decisionClock.Add(-time.Hour) })
			if _, third := record(t, st, "acme", store.DecisionSuspend, "", nil, true); third != second+1 {
				t.Fatalf("the sequence on a clock that stepped back = %d, want %d", third, second+1)
			}
		}},
		{"a retry after a timeout whose first attempt arrived: the retry is the first decision again, with its reason", func(t *testing.T, st *store.Store) {
			until := decisionClock.Add(10 * 24 * time.Hour)
			id1, seq1 := record(t, st, "acme", store.DecisionOverageStop, "limit reached: 50.000", &until, false)
			// The evaluator retries an hour later with a new reason and the
			// same until (with nanoseconds the event does not carry).
			st.SetClock(func() time.Time { return decisionClock.Add(time.Hour) })
			again := until.Add(400 * time.Microsecond)
			if id2, seq2 := record(t, st, "acme", store.DecisionOverageStop, "limit reached: 51.000", &again, false); id2 != id1 || seq2 != seq1 {
				t.Fatalf("the retry is %s %d, want the first attempt %s %d", id2, seq2, id1, seq1)
			}
			// Another until is another decision; so is the same decision
			// recorded for the other transport.
			other := until.Add(24 * time.Hour)
			if id3, _ := record(t, st, "acme", store.DecisionOverageStop, "limit reached", &other, false); id3 == id1 {
				t.Fatal("an overage stop to another instant repeated the first decision")
			}
			id4, _ := record(t, st, "acme", store.DecisionOverageStop, "limit reached", &other, true)
			if id5, _ := record(t, st, "acme", store.DecisionOverageStop, "limit reached", &other, false); id5 == id4 {
				t.Fatal("a decision recorded for HTTP repeated a published one: it would be published and sent")
			}
			got, err := st.DecisionsOf(ctx, "acme")
			if err != nil || len(got) != 4 || got[0].Reason != "limit reached: 50.000" {
				t.Fatalf("decisions %+v %v; want four, the first with the reason of the first attempt", got, err)
			}
			if n := countRows(t, st, "event_outbox"); n != 1 {
				t.Fatalf("event_outbox holds %d rows, want 1 (the one published decision)", n)
			}
		}},
		{"two replicas deciding at once: the database numbers them one after the other in the transaction that writes them", func(t *testing.T, st *store.Store) {
			const n = 12
			var wg sync.WaitGroup
			seqs, ids, errs := make([]int64, n), make([]string, n), make([]error, n)
			start := make(chan struct{})
			for i := 0; i < n; i++ {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					<-start
					until := decisionClock.Add(time.Duration(i+1) * time.Hour)
					ids[i], seqs[i], errs[i] = st.RecordDecision(ctx, "acme", store.DecisionOverageStop, "limit", &until, true)
				}(i)
			}
			close(start)
			wg.Wait()
			seen := map[int64]bool{}
			for i := 0; i < n; i++ {
				if errs[i] != nil {
					t.Fatalf("replica %d: %v", i, errs[i])
				}
				if seqs[i] < decisionClock.UnixMilli() || seqs[i] >= decisionClock.UnixMilli()+n || seen[seqs[i]] {
					t.Fatalf("replica %d got sequence %d: not one of %d distinct numbers from %d", i, seqs[i], n, decisionClock.UnixMilli())
				}
				seen[seqs[i]] = true
			}
			// The same decision from every replica at once is one decision.
			same := make([]string, n)
			for i := 0; i < n; i++ {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					same[i], _, errs[i] = st.RecordDecision(ctx, "beta", store.DecisionSuspend, "overdue", nil, true)
				}(i)
			}
			wg.Wait()
			for i := 0; i < n; i++ {
				if errs[i] != nil || same[i] != same[0] {
					t.Fatalf("replica %d: %s %v; want the one decision %s", i, same[i], errs[i], same[0])
				}
			}
			if d, e := countRows(t, st, "entitlement_decisions"), countRows(t, st, "event_outbox"); d != n+1 || e != n+1 {
				t.Fatalf("%d decisions and %d events; want %d of each", d, e, n+1)
			}
		}},
	}
	for _, c := range cells {
		t.Run(c.name, func(t *testing.T) {
			st, _ := decisionOrg(t, "acme")
			if _, err := st.CreateCustomer(ctx, store.CustomerInput{Slug: "beta", Name: "Beta", AdminEmail: "ap@beta.example", Kind: "organization", OrgSlug: "beta"}); err != nil {
				t.Fatal(err)
			}
			c.run(t, st)
		})
	}
}

// A decision the engine cannot order or deliver is refused and writes
// nothing: an unknown decision, a name that is no Organization slug, an
// overage stop without until, until on another decision, an Organization no
// customer bills.
func TestIntegrationRecordDecision_RefusesWhatItCannotOrder(t *testing.T) {
	st, _ := decisionOrg(t, "acme")
	until := decisionClock.Add(time.Hour)
	cases := []struct {
		slug, decision string
		until          *time.Time
		want           error
	}{
		{"acme", "plan-change", nil, store.ErrInvalid},
		{"acme", "Suspend", nil, store.ErrInvalid},
		{"ac", store.DecisionSuspend, nil, store.ErrInvalid},
		{"acme_corp", store.DecisionSuspend, nil, store.ErrInvalid},
		{"", store.DecisionResume, nil, store.ErrInvalid},
		{"acme", store.DecisionOverageStop, nil, store.ErrInvalid},
		{"acme", store.DecisionSuspend, &until, store.ErrInvalid},
		{"acme", store.DecisionOverageResume, &until, store.ErrInvalid},
		{"nobody", store.DecisionSuspend, nil, store.ErrNotFound},
	}
	for _, c := range cases {
		if _, _, err := st.RecordDecision(context.Background(), c.slug, c.decision, "r", c.until, true); !errors.Is(err, c.want) {
			t.Errorf("RecordDecision(%q, %q, until %v) = %v, want %v", c.slug, c.decision, c.until != nil, err, c.want)
		}
	}
	if d, e := countRows(t, st, "entitlement_decisions"), countRows(t, st, "event_outbox"); d != 0 || e != 0 {
		t.Fatalf("a refused decision wrote %d decisions and %d events", d, e)
	}
}

// The customer of a decision is the one whose Organization slug is the
// decision's (an explicit org_slug before a customer slug that stands in for
// it); the reason is kept to 512 characters.
func TestIntegrationRecordDecision_CustomerAndReason(t *testing.T) {
	st, orgCustomer := decisionOrg(t, "gamma-org")
	ctx := context.Background()
	// epsilon is the customer slug of one customer with no Organization slug
	// (created first) and the Organization slug of another: the second takes
	// the decision. delta has no Organization slug and stands in by its own.
	var ids []string
	for _, in := range []store.CustomerInput{
		{Slug: "epsilon", Name: "Epsilon", AdminEmail: "ap@epsilon.example", Kind: "organization"},
		{Slug: "zeta-co", Name: "Zeta", AdminEmail: "ap@zeta.example", Kind: "organization", OrgSlug: "epsilon"},
		{Slug: "delta", Name: "Delta", AdminEmail: "ap@delta.example", Kind: "organization"},
	} {
		c, err := st.CreateCustomer(ctx, in)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, c.ID)
	}
	record(t, st, "epsilon", store.DecisionResume, "", nil, true)
	if got, err := st.DecisionsOf(ctx, "epsilon"); err != nil || len(got) != 1 || got[0].CustomerID != ids[1] {
		t.Fatalf("the decision about epsilon: %+v %v; want it on customer %s, whose Organization slug it is", got, err, ids[1])
	}
	long := strings.Repeat("é", 600)
	id, _ := record(t, st, "GAMMA-ORG", store.DecisionSuspend, long, nil, true)
	got, err := st.DecisionsOf(ctx, "gamma-org")
	if err != nil || len(got) != 1 || got[0].ID != id || got[0].CustomerID != orgCustomer || got[0].Reason != strings.Repeat("é", 512) {
		t.Fatalf("decisions %+v %v; want one of customer %s with the first 512 characters of the reason", got, err, orgCustomer)
	}
	record(t, st, "delta", store.DecisionSuspend, "", nil, false)
	if got, err := st.DecisionsOf(ctx, "delta"); err != nil || len(got) != 1 || got[0].Reason != "" || got[0].CustomerID != ids[2] {
		t.Fatalf("the decision about delta: %+v %v", got, err)
	}
}
