package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/lib/pq"
)

func pqArray(v []string) any {
	if v == nil {
		v = []string{}
	}
	return pq.Array(v)
}

// usageUpsertBatch is how many records go in one statement.
//
// It used to be one. Two measurements say otherwise: a round trip per record
// dominated the write, and the rollup's invalidation triggers
// (costrollup.go) are STATEMENT-level, so a statement per record fired a
// trigger per record — 30,000 single-row upserts took 17.9 s against 2.3 s
// with the triggers off. Batched, one trigger firing covers the whole chunk
// and the ingest is faster than it was before the rollup existed, with the
// invalidation no weaker: the transition table carries every row of the
// statement, so every partition the chunk touched is still marked.
const usageUpsertBatch = 1000

// usageUpsertSQL writes one BATCH: twelve arrays of equal length, unnested
// into rows. customer_id arrives as text because the internal platform
// source has no customer and an array cannot carry a typed NULL through
// lib/pq; the empty string is that NULL and NULLIF puts it back.
const usageUpsertSQL = `INSERT INTO usage_records
	(customer_id, source_id, resource_id, resource_kind, sku, quantity, unit, window_start, window_end, region, labels, raw_ref, collected_at)
SELECT NULLIF(t.customer, '')::uuid, t.source::uuid, t.resource, t.kind, t.sku, t.quantity::numeric, t.unit,
       t.window_start, t.window_end, t.region, t.labels::jsonb, t.raw_ref, now()
  FROM unnest($1::text[], $2::text[], $3::text[], $4::text[], $5::text[], $6::text[], $7::text[],
              $8::timestamptz[], $9::timestamptz[], $10::text[], $11::text[], $12::text[])
       AS t(customer, source, resource, kind, sku, quantity, unit, window_start, window_end, region, labels, raw_ref)
ON CONFLICT (source_id, resource_id, sku, window_start) DO UPDATE SET
	quantity = EXCLUDED.quantity, unit = EXCLUDED.unit, window_end = EXCLUDED.window_end,
	labels = EXCLUDED.labels, raw_ref = CASE WHEN EXCLUDED.raw_ref <> '' THEN EXCLUDED.raw_ref ELSE usage_records.raw_ref END,
	collected_at = now()`

// dedupeUsage keeps one record per (source, resource, sku, window_start),
// the LAST occurrence winning — exactly what a loop of single-row upserts
// did, and required now that a batch is one statement: ON CONFLICT DO UPDATE
// refuses to touch the same row twice in one command. Order is otherwise
// preserved, so a batch is deterministic.
func dedupeUsage(recs []UsageRecord) []UsageRecord {
	type key struct {
		source, resource, sku string
		window                time.Time
	}
	at := make(map[key]int, len(recs))
	out := make([]UsageRecord, 0, len(recs))
	for _, r := range recs {
		k := key{r.SourceID, r.ResourceID, r.SKU, r.WindowStart.UTC()}
		if i, seen := at[k]; seen {
			out[i] = r
			continue
		}
		at[k] = len(out)
		out = append(out, r)
	}
	return out
}

// UpsertUsage writes records idempotently on (source, resource, sku,
// window_start): a re-run over the same hour updates quantity and window_end.
// The whole call is one transaction, written in batches of usageUpsertBatch.
func (s *Store) UpsertUsage(ctx context.Context, recs []UsageRecord) (int, error) {
	if len(recs) == 0 {
		return 0, nil
	}
	recs = dedupeUsage(recs)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	n := 0
	for start := 0; start < len(recs); start += usageUpsertBatch {
		end := min(start+usageUpsertBatch, len(recs))
		chunk := recs[start:end]
		size := len(chunk)
		customer := make([]string, size)
		source := make([]string, size)
		resource := make([]string, size)
		kind := make([]string, size)
		sku := make([]string, size)
		quantity := make([]string, size)
		unit := make([]string, size)
		windowStart := make([]time.Time, size)
		windowEnd := make([]time.Time, size)
		region := make([]string, size)
		labels := make([]string, size)
		rawRef := make([]string, size)
		for i, r := range chunk {
			// The internal platform source has no customer: its records
			// carry customer_id NULL (an empty CustomerID here).
			customer[i] = r.CustomerID
			source[i] = r.SourceID
			resource[i] = r.ResourceID
			kind[i] = r.ResourceKind
			sku[i] = r.SKU
			quantity[i] = string(r.Quantity)
			unit[i] = r.Unit
			windowStart[i] = r.WindowStart
			windowEnd[i] = r.WindowEnd
			region[i] = r.Region
			labels[i] = "{}"
			if len(r.Labels) > 0 {
				labels[i] = string(r.Labels)
			}
			rawRef[i] = r.RawRef
		}
		if _, err := tx.ExecContext(ctx, usageUpsertSQL,
			pq.Array(customer), pq.Array(source), pq.Array(resource), pq.Array(kind), pq.Array(sku),
			pq.Array(quantity), pq.Array(unit), pq.Array(windowStart), pq.Array(windowEnd),
			pq.Array(region), pq.Array(labels), pq.Array(rawRef)); err != nil {
			return n, mapErr(err)
		}
		n += size
	}
	if err := tx.Commit(); err != nil {
		return n, err
	}
	sources := make([]string, 0, len(recs))
	for _, r := range recs {
		sources = append(sources, r.SourceID)
	}
	s.UsageWritten(sources...)
	return n, nil
}

// DeleteUsageInRange removes a resource's records whose window starts in
// [from, to) — used before recomputing hours whose boundaries changed.
func (s *Store) DeleteUsageInRange(ctx context.Context, sourceID, resourceID string, from, to time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM usage_records WHERE source_id = $1 AND resource_id = $2 AND window_start >= $3 AND window_start < $4 AND `+metricSKUFilter,
		sourceID, resourceID, from, to)
	if err != nil {
		return 0, mapErr(err)
	}
	return s.usageDeleted(sourceID, res)
}

// usageDeleted reports the rows a usage delete removed and, when it removed
// any, tells the hook: a correction that lowers the total is a ledger write
// too (a lifted limit, a budget back under its threshold).
func (s *Store) usageDeleted(sourceID string, res sql.Result) (int64, error) {
	n, err := res.RowsAffected()
	if err == nil && n > 0 {
		s.UsageWritten(sourceID)
	}
	return n, err
}

// SourceCustomers maps each of the given Sources to its customer, "" for a
// Source assigned to none. A Source that does not exist is absent.
func (s *Store) SourceCustomers(ctx context.Context, sourceIDs []string) (map[string]string, error) {
	out := make(map[string]string, len(sourceIDs))
	if len(sourceIDs) == 0 {
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id::text, COALESCE(customer_id::text, '') FROM cost_sources WHERE id::text = ANY($1)`, pq.Array(sourceIDs))
	if err != nil {
		return nil, mapErr(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id, customer string
		if err := rows.Scan(&id, &customer); err != nil {
			return nil, mapErr(err)
		}
		out[id] = customer
	}
	return out, mapErr(rows.Err())
}

// UsageQuery selects a period and grouping.
type UsageQuery struct {
	From, To time.Time
	GroupBy  string // sku | resource | day
}

// QueryUsage aggregates a customer's usage.
func (s *Store) QueryUsage(ctx context.Context, scope Scope, customerID string, q UsageQuery) ([]UsageRow, error) {
	if !scope.Allows(customerID) {
		return nil, ErrNotFound
	}
	var sqlText string
	switch q.GroupBy {
	case "resource":
		sqlText = `SELECT u.resource_id, u.sku, u.unit, sum(u.quantity)::text, 1, u.resource_kind,
			COALESCE((SELECT i.name FROM resource_inventory i WHERE i.source_id = u.source_id AND i.resource_id = u.resource_id), '')
			FROM usage_records u WHERE u.customer_id = $1 AND u.window_start >= $2 AND u.window_start < $3
			GROUP BY u.resource_id, u.sku, u.unit, u.resource_kind, u.source_id ORDER BY u.resource_kind, u.resource_id, u.sku`
	case "day":
		sqlText = `SELECT to_char(date_trunc('day', u.window_start AT TIME ZONE 'UTC'), 'YYYY-MM-DD'), u.sku, u.unit, sum(u.quantity)::text, count(DISTINCT u.resource_id), '', ''
			FROM usage_records u WHERE u.customer_id = $1 AND u.window_start >= $2 AND u.window_start < $3
			GROUP BY 1, u.sku, u.unit ORDER BY 1, u.sku`
	default:
		sqlText = `SELECT u.sku, u.sku, u.unit, sum(u.quantity)::text, count(DISTINCT u.resource_id), '', ''
			FROM usage_records u WHERE u.customer_id = $1 AND u.window_start >= $2 AND u.window_start < $3
			GROUP BY u.sku, u.unit ORDER BY u.sku`
	}
	rows, err := s.db.QueryContext(ctx, sqlText, customerID, q.From, q.To)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	out := []UsageRow{}
	for rows.Next() {
		var r UsageRow
		var qty string
		if err := rows.Scan(&r.Key, &r.SKU, &r.Unit, &qty, &r.ResourceCount, &r.ResourceKind, &r.ResourceName); err != nil {
			return nil, err
		}
		r.Quantity = Decimal(qty)
		out = append(out, r)
	}
	return out, rows.Err()
}

// RatableUsage is one (source, sku, unit) aggregate with the stopped-hours
// split the rating step needs for the bill_stopped policy.
type RatableUsage struct {
	SourceID        string
	SKU             string
	Unit            string
	ResourceKind    string
	Quantity        Decimal // total
	StoppedQuantity Decimal // portion labelled as a stopped instance (or a volume attached to one)
	ResourceCount   int
}

// UsageForRating aggregates a customer's records in [from, to) per source and
// SKU, splitting out the stopped-instance share, so the rating run can price
// each source's rows with THAT source's book (DESIGN.md §2). The sampled
// measurements (metric_skus.go) are metrics, not meters: they are excluded
// here so a run never reports one as an "unpriced SKU" — the explorer
// excludes them the same way (#6867), and the two must agree. The internal
// platform source is never a customer's and is never rated.
func (s *Store) UsageForRating(ctx context.Context, customerID string, from, to time.Time) ([]RatableUsage, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT u.source_id, u.sku, u.unit, u.resource_kind, sum(u.quantity)::text,
		COALESCE(sum(u.quantity) FILTER (WHERE upper(COALESCE(u.labels->>'status','')) IN ('SHUTOFF','STOPPED','SHUTDOWN')
			OR upper(COALESCE(u.labels->>'server_status','')) IN ('SHUTOFF','STOPPED','SHUTDOWN')), 0)::text,
		count(DISTINCT u.resource_id)
		FROM usage_records u JOIN cost_sources s ON s.id = u.source_id AND NOT s.internal
		WHERE u.customer_id = $1 AND u.window_start >= $2 AND u.window_start < $3 AND u.`+metricSKUFilter+`
		GROUP BY u.source_id, u.sku, u.unit, u.resource_kind ORDER BY u.source_id, u.sku`, customerID, from, to)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	out := []RatableUsage{}
	for rows.Next() {
		var r RatableUsage
		var q, sq string
		if err := rows.Scan(&r.SourceID, &r.SKU, &r.Unit, &r.ResourceKind, &q, &sq, &r.ResourceCount); err != nil {
			return nil, err
		}
		r.Quantity, r.StoppedQuantity = Decimal(q), Decimal(sq)
		out = append(out, r)
	}
	return out, rows.Err()
}

// UsageSummary is a top-level total for the operator overview.
type UsageSummary struct {
	SKU           string  `json:"sku"`
	Unit          string  `json:"unit"`
	Quantity      Decimal `json:"quantity"`
	CustomerCount int     `json:"customer_count"`
}

// UsageSince aggregates all customers' usage since a time (overview); the
// Sovereign's own footprint on the internal source is not a customer's.
func (s *Store) UsageSince(ctx context.Context, since time.Time, limit int) ([]UsageSummary, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.QueryContext(ctx, `SELECT u.sku, u.unit, sum(u.quantity)::text, count(DISTINCT u.customer_id)
		FROM usage_records u JOIN cost_sources s ON s.id = u.source_id AND NOT s.internal
		WHERE u.window_start >= $1 AND u.`+metricSKUFilter+` GROUP BY u.sku, u.unit ORDER BY sum(u.quantity) DESC LIMIT $2`, since, limit)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	out := []UsageSummary{}
	for rows.Next() {
		var u UsageSummary
		var q string
		if err := rows.Scan(&u.SKU, &u.Unit, &q, &u.CustomerCount); err != nil {
			return nil, err
		}
		u.Quantity = Decimal(q)
		out = append(out, u)
	}
	return out, rows.Err()
}

// UsageCount returns the number of records for a source (tests/metrics).
func (s *Store) UsageCount(ctx context.Context, sourceID string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM usage_records WHERE source_id = $1`, sourceID).Scan(&n)
	return n, mapErr(err)
}

// ListUsageRecords returns raw records for a resource (tests/debugging).
func (s *Store) ListUsageRecords(ctx context.Context, sourceID, resourceID string) ([]UsageRecord, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, customer_id, source_id, resource_id, resource_kind, sku, quantity::text, unit, window_start, window_end, region, labels, raw_ref, collected_at
		FROM usage_records WHERE source_id = $1 AND resource_id = $2 ORDER BY sku, window_start`, sourceID, resourceID)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	out := []UsageRecord{}
	for rows.Next() {
		r, err := scanUsageRecord(rows)
		if err != nil {
			return nil, err
		}
		r.CollectedAt = time.Time{}
		out = append(out, r)
	}
	return out, rows.Err()
}

// scanUsageRecord reads one raw record; customer_id is NULL on the internal
// source's rows and reads as "".
func scanUsageRecord(rows *sql.Rows) (UsageRecord, error) {
	var r UsageRecord
	var q string
	var labels []byte
	var cid, rawRef sql.NullString
	if err := rows.Scan(&r.ID, &cid, &r.SourceID, &r.ResourceID, &r.ResourceKind, &r.SKU, &q, &r.Unit, &r.WindowStart, &r.WindowEnd, &r.Region, &labels, &rawRef, &r.CollectedAt); err != nil {
		return r, err
	}
	r.CustomerID = cid.String
	r.Quantity = Decimal(q)
	r.Labels = labels
	r.RawRef = rawRef.String
	r.WindowStart, r.WindowEnd, r.CollectedAt = r.WindowStart.UTC(), r.WindowEnd.UTC(), r.CollectedAt.UTC()
	return r, nil
}

// PeriodBounds turns "YYYY-MM" into [first day, first day of next month).
func PeriodBounds(period string) (time.Time, time.Time, error) {
	t, err := time.Parse("2006-01", period)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("period must be YYYY-MM: %w", err)
	}
	start := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
	return start, start.AddDate(0, 1, 0), nil
}

// DeleteUsageForResources removes every record of the given resources on one
// source (#6867 purge of scope-excluded usage). Returns the rows removed.
func (s *Store) DeleteUsageForResources(ctx context.Context, sourceID string, resourceIDs []string) (int64, error) {
	if len(resourceIDs) == 0 {
		return 0, nil
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM usage_records WHERE source_id = $1 AND resource_id = ANY($2)`, sourceID, pq.Array(resourceIDs))
	if err != nil {
		return 0, mapErr(err)
	}
	return s.usageDeleted(sourceID, res)
}
