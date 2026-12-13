package store_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/store"
	"github.com/openova-io/openova/products/chargeback/internal/testdb"
)

// Whether a stopped resource is billed reads the line's meter class, never
// the shape of its SKU. Every SKU here is one no cloud names: a machine and a
// disk of any source, and a line shaped like a cloud machine SKU whose class
// says it is not a machine. Under the book that bills nothing stopped, the
// stopped machine and disk are free; under the book that bills storage only,
// the stopped disk is billed and the stopped machine is not.
func TestIntegrationStoppedPricingReadsTheMeterClass(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	at := time.Date(2026, 10, 5, 3, 0, 0, 0, time.UTC)
	items := []store.PriceItem{
		{SKU: "vm.small", Unit: "hour", UnitPrice: "1"},
		{SKU: "vm.small.on", Unit: "hour", UnitPrice: "1"},
		{SKU: "disk.gb", Unit: "hour", UnitPrice: "1"},
		{SKU: "ecs.shaped", Unit: "hour", UnitPrice: "1"},
	}
	// The class of each line and whether its resource is stopped.
	lines := []struct {
		sku, class string
		labels     map[string]any
	}{
		{"vm.small", store.MeterClassComputeInstance, map[string]any{"status": "SHUTOFF"}},
		{"vm.small.on", store.MeterClassComputeInstance, map[string]any{"status": "ACTIVE"}},
		{"disk.gb", store.MeterClassStorageBlock, map[string]any{"server_status": "STOPPED"}},
		{"ecs.shaped", store.MeterClassOther, map[string]any{"status": "SHUTOFF"}},
	}
	for _, c := range []struct {
		policy string
		want   map[string]float64
	}{
		{"none", map[string]float64{"vm.small": 0, "vm.small.on": 1, "disk.gb": 0, "ecs.shaped": 1}},
		{"storage-only", map[string]float64{"vm.small": 0, "vm.small.on": 1, "disk.gb": 1, "ecs.shaped": 1}},
	} {
		book, err := st.CreatePriceBook(ctx, store.PriceBookInput{Name: c.policy, Currency: "OMR", AnnualDivisor: 8760, BillStopped: c.policy})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.PutPriceItems(ctx, book.ID, items, true); err != nil {
			t.Fatal(err)
		}
		cust, err := st.CreateCustomer(ctx, store.CustomerInput{Slug: "c-" + c.policy, Name: c.policy, AdminEmail: "a@" + c.policy + ".example", StartDate: "2026-10-01"})
		if err != nil {
			t.Fatal(err)
		}
		src, _, err := st.UpsertSource(ctx, cust.ID, "huawei-project", "r1", "p-"+c.policy)
		if err != nil {
			t.Fatal(err)
		}
		assignBook(t, st, src.ID, book.ID)
		recs := make([]store.UsageRecord, 0, len(lines))
		for _, l := range lines {
			lb, _ := json.Marshal(l.labels)
			recs = append(recs, store.UsageRecord{CustomerID: cust.ID, SourceID: src.ID, ResourceID: "r-" + l.sku, ResourceKind: "x", SKU: l.sku,
				MeterClass: l.class, Quantity: "1.000000", Unit: "hour", WindowStart: at, WindowEnd: at.Add(time.Hour), Region: "r1", Labels: lb})
		}
		if _, err := st.UpsertUsage(ctx, recs); err != nil {
			t.Fatal(err)
		}
		res, err := st.Explore(ctx, store.OperatorScope, store.CostQuery{From: at.Truncate(24 * time.Hour), To: at.Truncate(24*time.Hour).AddDate(0, 0, 1),
			GroupBy: "sku", Metric: "cost", CustomerID: cust.ID})
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]float64{}
		for _, g := range res.Groups {
			got[g.Key] = f(g.Total)
		}
		for sku, want := range c.want {
			if v, ok := got[sku]; !ok || !near(v, want) {
				t.Errorf("book %s: %s priced %v (present %v), want %v; all %v", c.policy, sku, v, ok, want, got)
			}
		}
	}
}
