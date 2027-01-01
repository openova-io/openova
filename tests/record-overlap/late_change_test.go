package recordoverlap

import (
	"context"
	"testing"

	"github.com/openova-io/openova/core/services/tenant/handlers"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// A plain change through the seam arrives at the database after another process
// has closed its version and launched the order: it writes nothing any more. Its
// update names only the fields that differ, and the key of its version is one of
// them; without the key the late write would put the old status back.
func TestALateChangeOfARecordUndoesNoLaunch(t *testing.T) {
	ctx := context.Background()
	db := newDatabase(t)
	one, other := store.New(client, db), store.New(client, db)
	must(t, one.EnsureIndexes(ctx))
	clocksApart(one, other)
	b := &broker{created: map[string]int{}}
	second := &handlers.Handler{Store: other, Producer: b}
	o := newOrganization(t, one, unpaid)
	h := holdNextWrite(t, db)
	answered := make(chan struct{})
	go func() {
		defer close(answered)
		_, _ = one.Organizations(nil).Change(ctx, o.ID, store.Change{Edit: func(t *store.Tenant) error {
			t.Name = "late"
			return nil
		}})
	}()
	h.until(1)
	settle(ctx, second, o.ID)
	if b.created[o.ID] != 1 {
		t.Fatalf("launched %d times before the late write", b.created[o.ID])
	}
	h.arrive()
	<-answered
	if status := read(t, one, o.ID).Status; status != launched {
		t.Errorf("the late change left the status %q, want %q", status, launched)
	}
	for range 3 {
		settle(ctx, second, o.ID)
	}
	if n := b.created[o.ID]; n != 1 {
		t.Errorf("the order was launched %d times, want once", n)
	}
}
