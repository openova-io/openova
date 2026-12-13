package store_test

import (
	"cmp"
	"context"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// The meter class migration and its backfill. A Sovereign this is deployed
// over holds lines written before the class existed, so the test stands a
// database at the shape BEFORE the migration, writes lines the way an older
// release wrote them, applies the migration and asserts that the backfill
// classifies every line, across more than one batch, and only once.
func TestIntegrationMeterClassBackfill(t *testing.T) {
	const schema = "meterclass_migration"
	db := openPAYGUnmigrated(t, schema)
	ctx := context.Background()
	st := store.New(db)
	if err := st.MigrateUpTo(ctx, store.MigrationMeterClass-1); err != nil {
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
	const column = `SELECT count(*) FROM information_schema.columns WHERE table_schema = $1
		AND table_name = 'usage_records' AND column_name = 'meter_class'`
	if count(column, schema) != 0 {
		t.Fatal("the shape before the change already has the meter class: the test proves nothing")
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
	// The lines of an older release: no class. More machines than one batch
	// of the backfill reads, a plan line and a SKU the kind does not name.
	const machines = 10005
	if _, err := db.ExecContext(ctx, `INSERT INTO usage_records (customer_id, source_id, resource_id, resource_kind, sku, quantity, unit, window_start, window_end, region)
		SELECT $1, $2, 'vm-' || g, 'ecs', 'ecs.x', 1, 'instance-hour', $3, $4, 'r1' FROM generate_series(1, $5::int) g`,
		custID, srcID, h0, h0.Add(time.Hour), machines); err != nil {
		t.Fatalf("the old lines: %v", err)
	}
	for _, sku := range []string{store.PlanSKUPrefix + "s", "zz.unknown"} {
		if _, err := db.ExecContext(ctx, `INSERT INTO usage_records (customer_id, source_id, resource_id, resource_kind, sku, quantity, unit, window_start, window_end, region)
			VALUES ($1, $2, 'r-1', 'x', $3, 1, 'hour', $4, $5, 'r1')`, custID, srcID, sku, h0, h0.Add(time.Hour)); err != nil {
			t.Fatalf("the old line of %s: %v", sku, err)
		}
	}
	// Every day the rollup marked is taken as built, so the migration has
	// built days to mark stale.
	if _, err := db.ExecContext(ctx, `UPDATE cost_rollup_state SET built_version = version`); err != nil {
		t.Fatal(err)
	}
	const builtDays = `SELECT count(*) FROM cost_rollup_state WHERE built_version = version`
	if count(builtDays) == 0 {
		t.Fatal("no built day before the migration: the stale mark proves nothing")
	}

	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if count(column, schema) != 1 || count(`SELECT count(*) FROM usage_records WHERE meter_class = ''`) != machines+2 {
		t.Fatal("after the migration the lines are not there without a class")
	}
	if count(`SELECT count(*) FROM pg_indexes WHERE schemaname = $1 AND indexname = 'usage_records_meter_class_unset'`, schema) != 1 {
		t.Fatal("the migration made no index over the lines without a class")
	}
	if n := count(builtDays); n != 0 {
		t.Fatalf("%d days built before the class are still read from the rollup", n)
	}

	// The classifier the program passes names classes by the kind of the
	// source; for every other kind it names none.
	classify := func(kind, sku string) string {
		if kind != store.SourceKindHuaweiProject {
			return ""
		}
		return cmp.Or(store.PlatformMeterClass(sku), map[string]string{"ecs.x": store.MeterClassComputeInstance}[sku])
	}
	n, err := st.BackfillMeterClass(ctx, classify)
	if err != nil {
		t.Fatal(err)
	}
	if n != machines+2 {
		t.Fatalf("the backfill classified %d lines, want %d", n, machines+2)
	}
	classes := map[string]int{}
	rows, err := db.QueryContext(ctx, `SELECT meter_class, count(*) FROM usage_records GROUP BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var c string
		var k int
		if err := rows.Scan(&c, &k); err != nil {
			t.Fatal(err)
		}
		classes[c] = k
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	_ = rows.Close()
	want := map[string]int{store.MeterClassComputeInstance: machines, store.MeterClassPlatformPlan: 1, store.MeterClassOther: 1}
	if len(classes) != len(want) || classes[store.MeterClassComputeInstance] != machines ||
		classes[store.MeterClassPlatformPlan] != 1 || classes[store.MeterClassOther] != 1 {
		t.Fatalf("classes after the backfill %v, want %v", classes, want)
	}
	if n, err := st.BackfillMeterClass(ctx, classify); err != nil || n != 0 {
		t.Fatalf("a second backfill classified %d lines (%v), want none", n, err)
	}

	// A replica of the release before this one still writes, without a
	// class, and the next backfill classifies its line.
	if _, err := db.ExecContext(ctx, `INSERT INTO usage_records (customer_id, source_id, resource_id, resource_kind, sku, quantity, unit, window_start, window_end, region)
		VALUES ($1, $2, 'vm-1', 'ecs', 'ecs.x', 1, 'instance-hour', $3, $4, 'r1')`, custID, srcID, h0.Add(time.Hour), h0.Add(2*time.Hour)); err != nil {
		t.Fatalf("an old replica's write after the migration: %v", err)
	}
	if n, err := st.BackfillMeterClass(ctx, classify); err != nil || n != 1 {
		t.Fatalf("the backfill after an old replica's write classified %d lines (%v), want 1", n, err)
	}

	// A writer that names no class keeps the class the line has; one that
	// names a class sets it.
	line := store.UsageRecord{CustomerID: custID, SourceID: srcID, ResourceID: "vm-1", ResourceKind: "ecs", SKU: "ecs.x",
		Quantity: "2.000000", Unit: "instance-hour", WindowStart: h0, WindowEnd: h0.Add(time.Hour), Region: "r1"}
	const classOf = `SELECT meter_class FROM usage_records WHERE resource_id = 'vm-1' AND window_start = $1 AND quantity = $2`
	classNow := func(q string) string {
		t.Helper()
		var c string
		if err := db.QueryRowContext(ctx, classOf, h0, q).Scan(&c); err != nil {
			t.Fatalf("the line at quantity %s: %v", q, err)
		}
		return c
	}
	if _, err := st.UpsertUsage(ctx, []store.UsageRecord{line}); err != nil {
		t.Fatal(err)
	}
	if c := classNow("2"); c != store.MeterClassComputeInstance {
		t.Fatalf("a write without a class left the line at %q, want it kept at %q", c, store.MeterClassComputeInstance)
	}
	line.Quantity, line.MeterClass = "3.000000", store.MeterClassStorageBlock
	if _, err := st.UpsertUsage(ctx, []store.UsageRecord{line}); err != nil {
		t.Fatal(err)
	}
	if c := classNow("3"); c != store.MeterClassStorageBlock {
		t.Fatalf("a write naming a class left the line at %q, want %q", c, store.MeterClassStorageBlock)
	}

	// A new line of the engine's own SKUs written without a class gets the
	// engine's class for it at the write, not at the next backfill.
	plan := line
	plan.ResourceID, plan.SKU, plan.MeterClass, plan.Quantity = "org-1", store.PlanSKUPrefix+"m", "", "1.000000"
	if _, err := st.UpsertUsage(ctx, []store.UsageRecord{plan}); err != nil {
		t.Fatal(err)
	}
	var planClass string
	if err := db.QueryRowContext(ctx, `SELECT meter_class FROM usage_records WHERE resource_id = 'org-1'`).Scan(&planClass); err != nil {
		t.Fatal(err)
	}
	if planClass != store.MeterClassPlatformPlan {
		t.Fatalf("a plan line written without a class stored %q, want %q", planClass, store.MeterClassPlatformPlan)
	}
}

// During a rolling upgrade a replica of the release before this one keeps
// building rollup days, with a builder that does not name the class: its
// rows carry the empty default although every line of the day is classified,
// and no usage write follows to mark the day stale. The backfill marks such
// a day stale, so the reader takes it from the ledger until the builder of
// this release has rebuilt it with the class; a day this release built stays
// built.
func TestIntegrationMeterClassBackfillMarksDaysAnOldBuilderBuilt(t *testing.T) {
	const schema = "meterclass_old_builder"
	db := openPAYGUnmigrated(t, schema)
	ctx := context.Background()
	st := store.New(db)
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	count := func(q string, args ...any) int {
		t.Helper()
		var n int
		if err := db.QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return n
	}
	// Both partial indexes cover exactly the rows without a class.
	for _, ix := range []string{"usage_records_meter_class_unset", "cost_usage_daily_meter_class_unset"} {
		if count(`SELECT count(*) FROM pg_indexes WHERE schemaname = $1 AND indexname = $2
			AND indexdef LIKE '%WHERE (meter_class = ''''::text)'`, schema, ix) != 1 {
			t.Fatalf("the migration made no index %s over the rows without a class", ix)
		}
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
	d1 := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	d2 := d1.AddDate(0, 0, 1)
	for _, d := range []time.Time{d1, d2} {
		if _, err := st.UpsertUsage(ctx, []store.UsageRecord{{CustomerID: custID, SourceID: srcID, ResourceID: "vm-1",
			ResourceKind: "ecs", SKU: "ecs.x", Quantity: "1.000000", Unit: "instance-hour", WindowStart: d,
			WindowEnd: d.Add(time.Hour), Region: "r1", MeterClass: store.MeterClassComputeInstance}}); err != nil {
			t.Fatal(err)
		}
	}
	if built := buildRollup(t, st); built != 2 {
		t.Fatalf("built %d days, want 2", built)
	}

	// The builder of the release before this one rebuilds the first day: the
	// same aggregation without the class, and the day marked built.
	for _, q := range []string{
		`DELETE FROM cost_usage_daily WHERE source_id = $1 AND day = $2`,
		`INSERT INTO cost_usage_daily (customer_id, source_id, resource_id, resource_kind, sku, unit, region, labels, day, quantity, records)
		 SELECT customer_id, source_id, resource_id, resource_kind, sku, unit, region, labels, $2::timestamptz, sum(quantity), count(*)::bigint
		   FROM usage_records WHERE source_id = $1 AND window_start >= $2::timestamptz AND window_start < $2::timestamptz + interval '1 day'
		  GROUP BY 1, 2, 3, 4, 5, 6, 7, 8`,
		`UPDATE cost_rollup_state SET built_version = version WHERE source_id = $1 AND day = $2`,
	} {
		if _, err := db.ExecContext(ctx, q, srcID, d1); err != nil {
			t.Fatalf("the old builder: %v", err)
		}
	}
	const builtWithoutClass = `SELECT count(DISTINCT r.day) FROM cost_rollup_state r
		JOIN cost_usage_daily d ON d.source_id = r.source_id AND d.day = r.day
		WHERE r.built_version = r.version AND d.meter_class = ''`
	if count(builtWithoutClass) != 1 {
		t.Fatal("the old builder left no built day without a class: the test proves nothing")
	}

	if n, err := st.BackfillMeterClass(ctx, func(string, string) string { return "" }); err != nil || n != 0 {
		t.Fatalf("the backfill classified %d lines (%v), want none", n, err)
	}
	if count(builtWithoutClass) != 0 {
		t.Fatal("a day the old builder built without a class is still read from the rollup")
	}
	parts, err := st.StaleCostRollupPartitions(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(parts) != 1 || parts[0].SourceID != srcID || !parts[0].Day.Equal(d1) {
		t.Fatalf("the backfill marked %+v stale, want only the day the old builder built", parts)
	}

	// The builder of this release rebuilds it with the class, and the next
	// backfill leaves every day built.
	if built := buildRollup(t, st); built != 1 {
		t.Fatalf("rebuilt %d days, want 1", built)
	}
	if n := count(`SELECT count(*) FROM cost_usage_daily WHERE meter_class = $1`, store.MeterClassComputeInstance); n != 2 {
		t.Fatalf("%d rollup rows carry the class after the rebuild, want 2", n)
	}
	if _, err := st.BackfillMeterClass(ctx, func(string, string) string { return "" }); err != nil {
		t.Fatal(err)
	}
	if parts, err := st.StaleCostRollupPartitions(ctx, 0); err != nil || len(parts) != 0 {
		t.Fatalf("a backfill over classified days marked %+v stale (%v), want none", parts, err)
	}
}
