package recordoverlap

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	provisions "github.com/openova-io/openova/core/services/provisioning/store"
)

const oneOrder = "order-1"

// newProvisions is the provision store of an empty database, with its indexes.
func newProvisions(t *testing.T) (*provisions.Store, string) {
	t.Helper()
	dbName := newDatabase(t)
	st := provisions.New(client, dbName)
	must(t, st.EnsureProvisionIndexes(t.Context()))
	return st, dbName
}

func firstLaunch(tenantID, orderID string) *provisions.Provision {
	return &provisions.Provision{TenantID: tenantID, OrderID: orderID, Status: "provisioning"}
}

func wantRows(t *testing.T, st *provisions.Store, tenantID string, want int) {
	t.Helper()
	rows, err := st.ListProvisionsByTenant(t.Context(), tenantID)
	must(t, err)
	if len(rows) != want {
		t.Fatalf("%d rows, want %d", len(rows), want)
	}
}

// One order, asked for twice in the same moment, gets one row.
func TestOneOrderAskedForTwiceAtOnceGetsOneProvision(t *testing.T) {
	st, _ := newProvisions(t)
	var twice, none int
	for i := range rounds {
		tenantID := "org-" + time.Now().Format("150405.000000000")
		var won atomic.Int32
		ask := func() {
			switch err := st.CreateProvisionIfAbsent(context.Background(), firstLaunch(tenantID, oneOrder)); {
			case err == nil:
				won.Add(1)
			case !errors.Is(err, provisions.ErrProvisionExists):
				t.Errorf("round %d: %v", i, err)
			}
		}
		atOnce(ask, ask)
		rows, err := st.ListProvisionsByTenant(t.Context(), tenantID)
		must(t, err)
		if won.Load() > 1 || len(rows) > 1 {
			twice++
		}
		if won.Load() == 0 || len(rows) == 0 {
			none++
		}
	}
	if twice+none != 0 {
		t.Errorf("of %d rounds, one order got two provisions in %d and none in %d", rounds, twice, none)
	}
}

// The row of an ended launch still refuses the order that comes again.
func TestOneOrderAskedForAfterItsEndGetsNoSecondProvision(t *testing.T) {
	for _, end := range []string{"completed", "failed"} {
		t.Run(end, func(t *testing.T) {
			st, _ := newProvisions(t)
			p := firstLaunch("org", oneOrder)
			must(t, st.CreateProvisionIfAbsent(t.Context(), p))
			p.Status = end
			ended, err := st.EndProvision(t.Context(), p.ID, p)
			must(t, err)
			if !ended {
				t.Fatal("the row did not end")
			}
			if err := st.CreateProvisionIfAbsent(t.Context(), firstLaunch("org", oneOrder)); !errors.Is(err, provisions.ErrProvisionExists) {
				t.Errorf("the second insert answered %v", err)
			}
			wantRows(t, st, "org", 1)
			// The next order, and the same order launched again, are new launches.
			next := firstLaunch("org", "order-2")
			must(t, st.CreateProvisionIfAbsent(t.Context(), next))
			next.Status = "completed"
			_, err = st.EndProvision(t.Context(), next.ID, next)
			must(t, err)
			again := firstLaunch("org", oneOrder)
			again.LaunchRun = "1766700000001"
			must(t, st.CreateProvisionIfAbsent(t.Context(), again))
			wantRows(t, st, "org", 3)
		})
	}
}

// A workflow that died with its Pod gives its launch back.
func TestAnAbandonedProvisionGivesItsLaunchBack(t *testing.T) {
	st, dbName := newProvisions(t)
	p := firstLaunch("org", oneOrder)
	must(t, st.CreateProvisionIfAbsent(t.Context(), p))
	_, err := client.Database(dbName).Collection("provisions").UpdateOne(t.Context(),
		bson.D{{Key: "_id", Value: p.ID}},
		bson.D{{Key: "$set", Value: bson.D{{Key: "updated_at", Value: time.Now().Add(-2 * time.Hour)}}}})
	must(t, err)
	reaped, err := st.ReapStaleInFlightProvision(t.Context(), "org", time.Hour)
	must(t, err)
	if reaped != 1 {
		t.Fatalf("%d rows cleared, want 1", reaped)
	}
	must(t, st.CreateProvisionIfAbsent(t.Context(), firstLaunch("org", oneOrder)))
	wantRows(t, st, "org", 2)
}

// Rows from before the key do not stop the index, nor do refusals, which have
// none: several of them stand beside each other.
func TestTheIndexIsMadeOverRowsWithoutAKey(t *testing.T) {
	dbName := newDatabase(t)
	st := provisions.New(client, dbName)
	for range 2 {
		p := firstLaunch("org", oneOrder)
		p.Status = "completed"
		must(t, st.CreateProvision(t.Context(), p))
	}
	must(t, st.EnsureProvisionIndexes(t.Context()))
	must(t, st.EnsureProvisionIndexes(t.Context()))
	refused := firstLaunch("org", oneOrder)
	refused.Status, refused.Refused = "failed", true
	must(t, st.CreateProvision(t.Context(), refused))
	wantRows(t, st, "org", 3)
}
