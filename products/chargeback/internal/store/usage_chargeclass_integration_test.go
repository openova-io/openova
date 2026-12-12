package store_test

import (
	"context"
	"encoding/json"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/budget"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

func ccIs12[T ~string](d T) bool {
	r, ok := new(big.Rat).SetString(string(d))
	return ok && r.Cmp(big.NewRat(12, 1)) == 0
}

func ccIsZero[T ~string](d T) bool {
	r, ok := new(big.Rat).SetString(string(d))
	return !ok || r.Sign() == 0
}

// ccSumIs12 is true when the decimals add up to exactly 12.
func ccSumIs12[T ~string](ds []T) bool {
	sum := new(big.Rat)
	for _, d := range ds {
		r, ok := new(big.Rat).SetString(string(d))
		if !ok {
			return false
		}
		sum.Add(sum, r)
	}
	return sum.Cmp(big.NewRat(12, 1)) == 0
}

// ccOneLineAt12 is true for one line of vm-1's SKU at a quantity and a cost of 12.
func ccOneLineAt12(lines []store.ResourceLine) bool {
	return len(lines) == 1 && lines[0].SKU == "ecs.s6.large.2" && ccIs12(lines[0].Quantity) && ccIs12(lines[0].Cost)
}

// The resource id of a usage line is the resource's own on every line; the
// class of the charge and the billing period of the bill it arrived in are
// columns of the line. So every reader that sums or attributes usage by
// resource sees a correction and a late charge of a resource as that
// resource's, with no change of its own. Each subtest is one reader: vm-1 is
// overridden to the cost centre ENG and carries a charge of 10, a correction
// of -2 in the bill of October and a charge of 4 that October's bill brought
// late: every reader must see 12 for vm-1 (ENG 12, unassigned 0).
func TestIntegrationCorrectionsAndLateChargesReachEveryReader(t *testing.T) {
	f := ccSetup(t)
	ctx := context.Background()
	eng := f.centre(t, "ENG")
	if _, err := f.st.SetResourceCostCentre(ctx, f.cust.ID, "vm-1", store.CostCentreRef{CostCentreID: eng.ID}, "ops@nc.example"); err != nil {
		t.Fatal(err)
	}
	const bill = "2026-10-01T00:00:00Z"
	three := func(sku, unit string) []store.UsageRecord {
		line := func(qty, class, period string) store.UsageRecord {
			return store.UsageRecord{CustomerID: f.cust.ID, SourceID: f.src.ID, ResourceID: "vm-1", ResourceKind: "ecs",
				SKU: sku, Quantity: store.Decimal(qty), Unit: unit, WindowStart: f.from, WindowEnd: f.from.Add(time.Hour),
				Region: "me-east-215", Labels: json.RawMessage(`{"name":"vm-1","status":"ACTIVE"}`),
				ChargeClass: class, BillingPeriod: period}
		}
		return []store.UsageRecord{
			line("10.000000", store.ChargeClassCharge, ""),
			line("-2.000000", store.ChargeClassCorrection, bill),
			line("4.000000", store.ChargeClassCharge, bill),
		}
	}
	if n, err := f.st.UpsertUsage(ctx, three("ecs.s6.large.2", "instance-hour")); err != nil || n != 3 {
		t.Fatalf("writing the charge, its correction and its late charge: %d lines, %v", n, err)
	}

	byCentre := func(t *testing.T) {
		t.Helper()
		ex, err := f.st.Explore(ctx, store.OperatorScope, store.CostQuery{From: f.from, To: f.to, Granularity: "day",
			GroupBy: store.CostCentreDimension, Metric: "cost", CustomerID: f.cust.ID})
		if err != nil {
			t.Fatal(err)
		}
		groups := ex.Groups
		if ex.Other != nil {
			groups = append(groups, *ex.Other)
		}
		found := false
		for _, g := range groups {
			switch {
			case g.Key == "ENG" || g.Label == "ENG" || g.Key == eng.ID:
				found = ccIs12(g.Total)
			case !ccIsZero(g.Total):
				t.Fatalf("cost centre %q (%s) holds %s; all of vm-1 is ENG's: %+v", g.Key, g.Label, g.Total, groups)
			}
		}
		if !found || !ccIs12(ex.Total.Current) {
			t.Fatalf("by cost centre: want ENG 12 and a total of 12, got %+v total %s", groups, ex.Total.Current)
		}
	}

	t.Run("cost centre weights", func(t *testing.T) {
		w := f.weights(t)
		if !ccIs12(w["ENG"]) || !ccIsZero(w[store.CostCentreUnassigned]) {
			t.Fatalf("weights %v; want ENG 12 and unassigned 0", w)
		}
	})
	t.Run("cost view by cost centre", byCentre)
	t.Run("cost view by resource", func(t *testing.T) {
		ex, err := f.st.Explore(ctx, store.OperatorScope, store.CostQuery{From: f.from, To: f.to, Granularity: "day",
			GroupBy: "resource", Metric: "cost", CustomerID: f.cust.ID})
		if err != nil {
			t.Fatal(err)
		}
		if len(ex.Groups) != 1 || ex.Other != nil || !ccIs12(ex.Groups[0].Total) || ex.Groups[0].Resources != 1 {
			t.Fatalf("by resource: want one group, vm-1 at 12; got %+v other %+v", ex.Groups, ex.Other)
		}
	})
	t.Run("budget", func(t *testing.T) {
		ex, err := f.st.Explore(ctx, store.OperatorScope, budget.Query(store.Budget{CustomerID: &f.cust.ID}, f.from))
		if err != nil {
			t.Fatal(err)
		}
		if !ccIs12(ex.Total.Current) {
			t.Fatalf("the budget's month spends %s, want 12", ex.Total.Current)
		}
	})
	t.Run("rating", func(t *testing.T) {
		rows, err := f.st.UsageForRating(ctx, f.cust.ID, f.from, f.to)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || !ccIs12(rows[0].Quantity) || rows[0].ResourceCount != 1 {
			t.Fatalf("rating reads %+v; want one SKU at 12 of one resource", rows)
		}
	})
	t.Run("usage by resource", func(t *testing.T) {
		rows, err := f.st.QueryUsage(ctx, store.OperatorScope, f.cust.ID, store.UsageQuery{From: f.from, To: f.to, GroupBy: "resource"})
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || !strings.Contains(rows[0].Key, "vm-1") || !ccIs12(rows[0].Quantity) {
			t.Fatalf("usage by resource %+v; want vm-1 at 12", rows)
		}
	})
	t.Run("usage by day", func(t *testing.T) {
		rows, err := f.st.QueryUsage(ctx, store.OperatorScope, f.cust.ID, store.UsageQuery{From: f.from, To: f.to, GroupBy: "day"})
		if err != nil {
			t.Fatal(err)
		}
		var qty []store.Decimal
		for _, r := range rows {
			if r.SKU != "ecs.s6.large.2" {
				t.Fatalf("usage by day has a row of %q: %+v", r.SKU, rows)
			}
			qty = append(qty, r.Quantity)
		}
		if !ccSumIs12(qty) {
			t.Fatalf("usage by day %+v; want the days to add up to 12", rows)
		}
	})
	t.Run("usage by SKU", func(t *testing.T) {
		rows, err := f.st.QueryUsage(ctx, store.OperatorScope, f.cust.ID, store.UsageQuery{From: f.from, To: f.to})
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || rows[0].Key != "ecs.s6.large.2" || !ccIs12(rows[0].Quantity) || rows[0].ResourceCount != 1 {
			t.Fatalf("usage by SKU %+v; want one SKU at 12 of one resource", rows)
		}
	})
	t.Run("usage since", func(t *testing.T) {
		rows, err := f.st.UsageSince(ctx, f.from, 0)
		if err != nil {
			t.Fatal(err)
		}
		var vm []store.UsageSummary
		for _, r := range rows {
			if r.SKU == "ecs.s6.large.2" {
				vm = append(vm, r)
			}
		}
		if len(vm) != 1 || !ccIs12(vm[0].Quantity) || vm[0].CustomerCount != 1 {
			t.Fatalf("usage since %+v; want ecs.s6.large.2 at 12 of one customer", rows)
		}
	})
	t.Run("usage records", func(t *testing.T) {
		recs, err := f.st.ListUsageRecords(ctx, f.src.ID, "vm-1")
		if err != nil {
			t.Fatal(err)
		}
		if !ccRecordsAdd12(recs) {
			t.Fatalf("vm-1 records %+v; want them to add up to 12", recs)
		}
	})
	// The resource views list the inventory and join each resource's cost.
	if _, err := f.st.UpsertInventory(ctx, f.src.ID, []store.InventoryUpsert{{ResourceID: "vm-1", Kind: "ecs", Name: "vm-1", SeenAt: f.from}}); err != nil {
		t.Fatal(err)
	}
	t.Run("resource list", func(t *testing.T) {
		list, err := f.st.ListResources(ctx, store.OperatorScope, store.ResourceQuery{From: f.from, To: f.to, CustomerID: f.cust.ID})
		if err != nil {
			t.Fatal(err)
		}
		if len(list.Rows) != 1 || list.Rows[0].ResourceID != "vm-1" || !ccIs12(list.Rows[0].Cost) {
			t.Fatalf("resource list %+v; want vm-1 costing 12", list.Rows)
		}
		if !ccOneLineAt12(list.Rows[0].Lines) {
			t.Fatalf("resource list lines %+v; want one line at 12", list.Rows[0].Lines)
		}
	})
	t.Run("resource detail", func(t *testing.T) {
		d, err := f.st.GetResource(ctx, store.OperatorScope, f.src.ID, "vm-1", f.from, f.to)
		if err != nil {
			t.Fatal(err)
		}
		if !ccIs12(d.Cost) {
			t.Fatalf("vm-1 costs %s, want 12", d.Cost)
		}
		if !ccOneLineAt12(d.Lines) {
			t.Fatalf("vm-1 lines %+v; want one line at 12", d.Lines)
		}
		var days []store.Decimal
		for _, day := range d.Daily {
			if day.HasData {
				days = append(days, day.Cost)
			}
		}
		if !ccSumIs12(days) {
			t.Fatalf("vm-1 daily %+v; want the days to add up to 12", d.Daily)
		}
		if !ccRecordsAdd12(d.RecordsRecent) {
			t.Fatalf("vm-1 recent records %+v; want them to add up to 12", d.RecordsRecent)
		}
	})
	t.Run("cost rollup", func(t *testing.T) {
		f.st.SetCostRollupEnabled(true)
		defer f.st.SetCostRollupEnabled(false)
		parts, err := f.st.StaleCostRollupPartitions(ctx, 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(parts) == 0 {
			t.Fatal("no stale rollup partition: the test proves nothing")
		}
		for _, p := range parts {
			if _, _, err := f.st.BuildCostRollupPartition(ctx, p); err != nil {
				t.Fatal(err)
			}
		}
		byCentre(t)
	})
	// The platform meter is unpriced in the source's book: the same three
	// lines under it reach the unpriced report and the allocation.
	if n, err := f.st.UpsertUsage(ctx, three("k8s.vcpu", "vcpu-hour")); err != nil || n != 3 {
		t.Fatalf("writing the platform meter lines: %d, %v", n, err)
	}
	t.Run("unpriced usage", func(t *testing.T) {
		rows, err := f.st.UnpricedUsageByCustomer(ctx, store.OperatorScope, f.cust.ID, f.from, f.to)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || rows[0].SKU != "k8s.vcpu" || !ccIs12(rows[0].Quantity) || rows[0].Resources != 1 {
			t.Fatalf("unpriced usage %+v; want k8s.vcpu at 12 of one resource", rows)
		}
	})
	t.Run("allocation", func(t *testing.T) {
		res, err := f.st.Allocation(ctx, store.OperatorScope, f.from, f.to)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range res.Rows {
			if r.CustomerID == f.cust.ID {
				if !ccIs12(r.VCPUHours) {
					t.Fatalf("allocation basis of the customer is %s vCPU-hours, want 12", r.VCPUHours)
				}
				return
			}
		}
		t.Fatalf("no allocation row for the customer: %+v", res.Rows)
	})
}

// The migration adds the class and the billing period with defaults, so a
// line already stored keeps its key and a replica that does not know the
// columns still writes. It runs twice without change.
func TestIntegrationUsageChargeClassMigration(t *testing.T) {
	const schema = "usage_chargeclass_migration"
	db := openPAYGUnmigrated(t, schema)
	ctx := context.Background()
	st := store.New(db)
	if err := st.MigrateUpTo(ctx, store.MigrationUsageChargeClass-1); err != nil {
		t.Fatalf("migrate to the shape before the change: %v", err)
	}
	count := func(q string, args ...any) int {
		t.Helper()
		var n int
		if err := db.QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return n
	}
	const columns = `SELECT count(*) FROM information_schema.columns WHERE table_schema = $1
		AND table_name = 'usage_records' AND column_name IN ('charge_class', 'billing_period')`
	const oldKey = `SELECT count(*) FROM pg_constraint WHERE conrelid = 'usage_records'::regclass
		AND conname = 'usage_records_source_id_resource_id_sku_window_start_key'`
	if count(columns, schema) != 0 || count(oldKey) != 1 {
		t.Fatal("the shape before the change already has the columns or lacks the old key: the test proves nothing")
	}
	var custID, srcID string
	if err := db.QueryRowContext(ctx, `INSERT INTO customers (slug, name, admin_email, kind, billing_mode, status)
		VALUES ('acme', 'Acme', 'a@acme.example', 'external', 'chargeback', 'active') RETURNING id`).Scan(&custID); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `INSERT INTO cost_sources (customer_id, kind, region, project_id, layer)
		VALUES ($1, $2, 'r1', 'p1', 'cloud') RETURNING id`, custID, store.SourceKindHuaweiProject).Scan(&srcID); err != nil {
		t.Fatal(err)
	}
	h0 := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	// The write of a replica that predates the change: its upsert names the
	// key of four columns.
	const oldUpsert = `INSERT INTO usage_records (customer_id, source_id, resource_id, resource_kind, sku, quantity, unit, window_start, window_end, region)
		VALUES ($1, $2, 'vm-1', 'ecs', 'ecs.x', $3, 'instance-hour', $4, $5, 'r1')
		ON CONFLICT (source_id, resource_id, sku, window_start) DO UPDATE SET quantity = EXCLUDED.quantity`
	if _, err := db.ExecContext(ctx, oldUpsert, custID, srcID, "10", h0, h0.Add(time.Hour)); err != nil {
		t.Fatalf("the old write in the old shape: %v", err)
	}

	lineKey := func() {
		t.Helper()
		var def string
		if err := db.QueryRowContext(ctx, `SELECT pg_get_constraintdef(oid) FROM pg_constraint
			WHERE conrelid = 'usage_records'::regclass AND conname = 'usage_records_line_key'`).Scan(&def); err != nil {
			t.Fatalf("the line key: %v", err)
		}
		if def != "UNIQUE (source_id, resource_id, sku, window_start, billing_period, charge_class)" || count(oldKey) != 0 || count(columns, schema) != 2 {
			t.Fatalf("after the migration the key is %q, the old key count %d", def, count(oldKey))
		}
	}
	const lines = `SELECT count(*) FROM usage_records WHERE source_id = $1`
	for run := range 2 {
		if run == 1 {
			if _, err := db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE version = $1`, store.MigrationUsageChargeClass); err != nil {
				t.Fatal(err)
			}
		}
		if err := st.MigrateUpTo(ctx, store.MigrationUsageChargeClass); err != nil {
			t.Fatalf("migration run %d: %v", run+1, err)
		}
		lineKey()
		// The line stored before is an ordinary charge with no billing
		// period: its key is what it was.
		if count(`SELECT count(*) FROM usage_records WHERE source_id = $1 AND window_start = $2
			AND charge_class = 'charge' AND billing_period = '' AND quantity = 10`, srcID, h0) != 1 {
			t.Fatalf("migration run %d: the stored line is not a charge of no billing period", run+1)
		}
		if run == 1 {
			if n := count(lines, srcID); n != 3 {
				t.Fatalf("the second run changed the lines: %d, want 3", n)
			}
			break
		}

		// A replica that predates the change, writing a plain line: the
		// columns have defaults, so the write succeeds as a charge.
		if _, err := db.ExecContext(ctx, `INSERT INTO usage_records (customer_id, source_id, resource_id, resource_kind, sku, quantity, unit, window_start, window_end, region)
			VALUES ($1, $2, 'vm-1', 'ecs', 'ecs.x', 3, 'instance-hour', $3, $4, 'r1')`, custID, srcID, h0.Add(time.Hour), h0.Add(2*time.Hour)); err != nil {
			t.Fatalf("an old replica's plain write after the migration: %v", err)
		}
		if count(`SELECT count(*) FROM usage_records WHERE source_id = $1 AND window_start = $2 AND charge_class = 'charge' AND billing_period = ''`, srcID, h0.Add(time.Hour)) != 1 {
			t.Fatal("the old replica's line is not a charge of no billing period")
		}
		// Its upsert names a key that no longer exists: PostgreSQL refuses
		// the statement and nothing is written.
		_, err := db.ExecContext(ctx, oldUpsert, custID, srcID, "99", h0, h0.Add(time.Hour))
		if err == nil || !strings.Contains(err.Error(), "ON CONFLICT") {
			t.Fatalf("an old replica's upsert after the migration: %v; want the refusal of its conflict target", err)
		}
		if n := count(lines, srcID); n != 2 || count(`SELECT count(*) FROM usage_records WHERE quantity = 99`) != 0 {
			t.Fatalf("the refused upsert wrote: %d lines", n)
		}
		// A correction of the stored line is a line of its own, and the same
		// bill written twice books it once. Raw SQL rather than UpsertUsage:
		// the store's write names the meter class a LATER migration adds; this
		// one names the key the migration made.
		const corrUpsert = `INSERT INTO usage_records (customer_id, source_id, resource_id, resource_kind, sku, quantity, unit, window_start, window_end, region, charge_class, billing_period)
			VALUES ($1, $2, 'vm-1', 'ecs', 'ecs.x', -2, 'instance-hour', $3, $4, 'r1', $5, '2026-12-01T00:00:00Z')
			ON CONFLICT (source_id, resource_id, sku, window_start, billing_period, charge_class) DO UPDATE SET quantity = EXCLUDED.quantity`
		for range 2 {
			if _, err := db.ExecContext(ctx, corrUpsert, custID, srcID, h0, h0.Add(time.Hour), store.ChargeClassCorrection); err != nil {
				t.Fatal(err)
			}
		}
		if n := count(lines, srcID); n != 3 {
			t.Fatalf("after the correction written twice: %d lines, want 3", n)
		}
	}
}

// ccRecordsAdd12 is true when the quantities of the records add up to exactly 12.
func ccRecordsAdd12(recs []store.UsageRecord) bool {
	q := make([]store.Decimal, 0, len(recs))
	for _, r := range recs {
		q = append(q, r.Quantity)
	}
	return ccSumIs12(q)
}
