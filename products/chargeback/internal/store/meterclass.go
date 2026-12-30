package store

import (
	"cmp"
	"context"
	"strings"

	"github.com/lib/pq"
)

// The neutral meter classes: what a usage line measures, named the same for
// every kind of source. The collector that writes a line names its class
// (collector.Collector.ClassOf); the engine reads the class wherever a rule
// depends on what was metered, never the shape of the SKU, so a rule holds
// for every cloud a source can be.
const (
	// MeterClassComputeInstance is the running time of a virtual machine.
	MeterClassComputeInstance = "compute.instance"
	// MeterClassStorageBlock is a block volume.
	MeterClassStorageBlock = "storage.block"
	// MeterClassPlatformCompute is the platform's vCPU meters, the basis and
	// the limit.
	MeterClassPlatformCompute = "platform.compute"
	// MeterClassPlatformMemory is the platform's memory meters, the basis
	// and the limit.
	MeterClassPlatformMemory = "platform.memory"
	// MeterClassPlatformStorage is the platform's persistent volume meter.
	MeterClassPlatformStorage = "platform.storage"
	// MeterClassPlatformPlan is the hours of a platform plan.
	MeterClassPlatformPlan = "platform.plan"
	// MeterClassAIModelUse is the metered use of a model.
	MeterClassAIModelUse = "ai.tokens"
	// MeterClassOther is a SKU the class table of its kind does not name.
	MeterClassOther = "other"
)

// modelSKUPrefix prefixes the SKU of every model usage measure.
const modelSKUPrefix = "llm."

// PlatformMeterClass is the class of the SKUs the engine itself defines, the
// same under every kind of source: the platform meters, the plan hours and
// the model measures. Any other SKU is "", the class its collector names.
func PlatformMeterClass(sku string) string {
	switch sku {
	case SKUVCPU, SKUVCPULimit:
		return MeterClassPlatformCompute
	case SKUMem, SKUMemLimit:
		return MeterClassPlatformMemory
	case SKUPVC:
		return MeterClassPlatformStorage
	}
	switch {
	case strings.HasPrefix(sku, PlanSKUPrefix):
		return MeterClassPlatformPlan
	case strings.HasPrefix(sku, modelSKUPrefix):
		return MeterClassAIModelUse
	}
	return ""
}

// MigrationMeterClass is the schema version that adds the meter class to the
// usage line. Located by content: the integration test migrates a database
// to the version before it, writes lines the way an older release wrote
// them, and then applies it.
var MigrationMeterClass = func() int {
	for i, m := range migrations {
		if m == meterClassMigrationSQL {
			return i + 1
		}
	}
	return len(migrations)
}()

// meterClassMigrationSQL adds the column with the empty class, which is what
// a line written by a release before this one carries, and a partial index
// over the lines still without a class, which the backfill walks. The class
// of a line comes from the collector of its source, which only the running
// program knows, so the lines are classified by BackfillMeterClass, not
// here. Every statement may run twice, and the default lets a replica of the
// release before this one keep inserting lines during a rolling upgrade.
//
// The daily cost rollup carries the class too, since the explorer rates its
// rows by the same rule. A day built before the column existed holds the
// empty class, so every built day is marked stale here: the reader serves it
// from the classified ledger until the builder has rebuilt it. The partial
// index over the rollup rows without a class is what the backfill reads to
// find the days a builder of the release before this one built later.
const meterClassMigrationSQL = `
ALTER TABLE usage_records ADD COLUMN IF NOT EXISTS meter_class TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS usage_records_meter_class_unset ON usage_records (id) WHERE meter_class = '';
ALTER TABLE cost_usage_daily ADD COLUMN IF NOT EXISTS meter_class TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS cost_usage_daily_meter_class_unset ON cost_usage_daily (source_id, day) WHERE meter_class = '';
UPDATE cost_rollup_state SET version = version + 1 WHERE built_version = version;
`

// meterClassStaleRollupSQL marks stale every built day of the rollup that
// holds a row without a class. During a rolling upgrade a replica of the
// release before this one keeps building days, and its builder does not name
// the class, so its rows carry the empty default although every line of the
// day is classified; no usage write follows to mark such a day stale, and
// the explorer would price a stopped machine from it while the statement
// waives it. Marked stale, the day is read from the classified ledger until
// the builder of this release has rebuilt it.
const meterClassStaleRollupSQL = `UPDATE cost_rollup_state r SET version = r.version + 1
  FROM (SELECT DISTINCT source_id, day FROM cost_usage_daily WHERE meter_class = '') d
 WHERE r.source_id = d.source_id AND r.day = d.day AND r.built_version = r.version`

// meterClassBackfillBatch is how many lines one round of the backfill reads
// and writes.
const meterClassBackfillBatch = 10000

// meterClassUnsetSQL reads the next batch of lines without a class, in id
// order after the last id of the batch before, with the kind of their source.
const meterClassUnsetSQL = `SELECT u.id, s.kind, u.sku
  FROM usage_records u JOIN cost_sources s ON s.id = u.source_id
 WHERE u.meter_class = '' AND u.id > $1
 ORDER BY u.id LIMIT $2`

// meterClassSetSQL writes the classes of one batch. A line a writer
// classified in the meantime keeps its class.
const meterClassSetSQL = `UPDATE usage_records u SET meter_class = t.class
  FROM unnest($1::bigint[], $2::text[]) AS t(id, class)
 WHERE u.id = t.id AND u.meter_class = ''`

// BackfillMeterClass gives every line without a class the class classify
// names for the kind of its source and its SKU ("other" when it names none)
// and returns how many lines it classified. It walks the lines in id order,
// meterClassBackfillBatch at a time, each batch its own statement, so it
// holds no long lock. Then it marks stale every built rollup day that holds
// a row without a class (meterClassStaleRollupSQL). A second call finds
// nothing to do and costs one read of each of two empty indexes.
func (s *Store) BackfillMeterClass(ctx context.Context, classify func(sourceKind, sku string) string) (int, error) {
	total, err := s.classifyUnsetLines(ctx, classify)
	if err != nil {
		return total, err
	}
	if _, err := s.db.ExecContext(ctx, meterClassStaleRollupSQL); err != nil {
		return total, mapErr(err)
	}
	return total, nil
}

// classifyUnsetLines classifies the lines without a class, batch by batch,
// and returns how many it classified.
func (s *Store) classifyUnsetLines(ctx context.Context, classify func(sourceKind, sku string) string) (int, error) {
	total := 0
	var after int64
	for {
		ids, classes, err := s.unsetMeterClasses(ctx, after, classify)
		if err != nil {
			return total, err
		}
		if len(ids) == 0 {
			return total, nil
		}
		res, err := s.db.ExecContext(ctx, meterClassSetSQL, pq.Array(ids), pq.Array(classes))
		if err != nil {
			return total, mapErr(err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return total, err
		}
		total += int(n)
		if len(ids) < meterClassBackfillBatch {
			return total, nil
		}
		after = ids[len(ids)-1]
	}
}

// unsetMeterClasses reads one batch of lines without a class after the id
// after and classifies them.
func (s *Store) unsetMeterClasses(ctx context.Context, after int64, classify func(sourceKind, sku string) string) ([]int64, []string, error) {
	rows, err := s.db.QueryContext(ctx, meterClassUnsetSQL, after, meterClassBackfillBatch)
	if err != nil {
		return nil, nil, mapErr(err)
	}
	defer func() { _ = rows.Close() }()
	var ids []int64
	var classes []string
	for rows.Next() {
		var id int64
		var kind, sku string
		if err := rows.Scan(&id, &kind, &sku); err != nil {
			return nil, nil, err
		}
		ids = append(ids, id)
		classes = append(classes, cmp.Or(classify(kind, sku), MeterClassOther))
	}
	return ids, classes, rows.Err()
}
