package store_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/store"
	"github.com/openova-io/openova/products/chargeback/internal/testdb"
)

// importKeys is n ledger records of one source, each its own key.
func importKeys(customerID, sourceID string, n int) []store.UsageRecord {
	at := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	out := make([]store.UsageRecord, 0, n)
	for i := range n {
		out = append(out, store.UsageRecord{
			CustomerID: customerID, SourceID: sourceID,
			ResourceID: fmt.Sprintf("vm-%03d", i), ResourceKind: "ecs", SKU: "focus.vm.a",
			Quantity: "1", Unit: "hour", WindowStart: at, WindowEnd: at.Add(time.Hour),
		})
	}
	return out
}

// An import that cannot get its source within store.ImportLockWait is
// refused with store.ErrBusy and writes nothing; the hold is per source, so
// an import into another source goes on meanwhile, and once the hold ends
// the same import goes through.
func TestIntegrationImportUsageWaitsForTheSourceWithinItsBound(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	cust := mkCustomer(t, st, "focus")
	held, other := mkSource(t, st, cust.ID, "held"), mkSource(t, st, cust.ID, "other")

	// A running import into held, as the store takes it.
	tx, err := st.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1, hashtext($2))`, store.UsageImportLockKey, held.ID); err != nil {
		t.Fatal(err)
	}

	if n, err := st.ImportUsage(ctx, other.ID, importKeys(cust.ID, other.ID, 10)); err != nil || n != 10 {
		t.Fatalf("an import into another source while held is taken = %d %v; want 10 written", n, err)
	}
	began := time.Now()
	_, err = st.ImportUsage(ctx, held.ID, importKeys(cust.ID, held.ID, 10))
	waited := time.Since(began)
	if !errors.Is(err, store.ErrBusy) {
		t.Fatalf("an import into a held source = %v; want store.ErrBusy", err)
	}
	if waited < store.ImportLockWait-250*time.Millisecond || waited > store.ImportLockWait+10*time.Second {
		t.Fatalf("the refused import waited %s; want about %s", waited, store.ImportLockWait)
	}
	if n, err := st.UsageCount(ctx, held.ID); err != nil || n != 0 {
		t.Fatalf("a refused import left %d rows (%v); want 0", n, err)
	}

	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if n, err := st.ImportUsage(ctx, held.ID, importKeys(cust.ID, held.ID, 10)); err != nil || n != 10 {
		t.Fatalf("the import after the hold ended = %d %v; want 10 written", n, err)
	}
}

// An import writes into the one source it names: a record of another source
// refuses the whole call and nothing is written.
func TestIntegrationImportUsageRefusesARecordOfAnotherSource(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	cust := mkCustomer(t, st, "focus")
	a, b := mkSource(t, st, cust.ID, "pa"), mkSource(t, st, cust.ID, "pb")
	recs := append(importKeys(cust.ID, a.ID, 3), importKeys(cust.ID, b.ID, 1)...)
	if _, err := st.ImportUsage(ctx, a.ID, recs); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("an import holding a record of another source = %v; want store.ErrInvalid", err)
	}
	for _, s := range []string{a.ID, b.ID} {
		if n, err := st.UsageCount(ctx, s); err != nil || n != 0 {
			t.Fatalf("the refused import left %d rows in %s (%v); want 0", n, s, err)
		}
	}
}
