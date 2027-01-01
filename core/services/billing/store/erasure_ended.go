package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// The end of the keeping time (BSS-639). An erasure keeps the records of a
// purchase and names the day on which their keeping ends; DeleteEndedRecords
// deletes them from that day on. Both compute the day with erasureEndDay. The
// report names one day for each kind, that of the last record: an older record
// of the kind goes earlier, on its own day, and the reason beside it says so.

// erasureEndedMigrations holds what an erasure deleted after its keeping time,
// one line per kind and day, and the accounts of the erased person. A user id
// stands in the accounts for the reason it stands on the customer's row.
var erasureEndedMigrations = []string{
	`CREATE TABLE IF NOT EXISTS customer_erasure_ended (
		erasure_id TEXT NOT NULL REFERENCES customer_erasures(id),
		what TEXT NOT NULL,
		deleted_on DATE NOT NULL,
		count BIGINT NOT NULL,
		PRIMARY KEY (erasure_id, what, deleted_on)
	)`,
	`CREATE TABLE IF NOT EXISTS customer_erasure_accounts (
		erasure_id TEXT NOT NULL REFERENCES customer_erasures(id),
		user_id TEXT NOT NULL,
		PRIMARY KEY (erasure_id, user_id)
	)`,
}

// ErasureEnded is one kind of record that was deleted after its keeping time.
type ErasureEnded struct {
	What      string `json:"what"`
	Count     int64  `json:"count"`
	DeletedOn string `json:"deleted_on"`
}

// ErasureAccount is one account of the erased person. Erased says whether
// billing has erased this account, ErasureID by which erasure.
type ErasureAccount struct {
	UserID    string  `json:"user_id"`
	Erased    bool    `json:"erased"`
	ErasureID *string `json:"erasure_id"`
}

// EndedRecords is what one run deleted of one kind for one erasure. It names
// no person.
type EndedRecords struct {
	ErasureID, What string
	Count           int64
}

// erasureEndDay is the SQL of the day on which a keeping time of months ends
// that counts from at: the UTC date, months later. A day the month does not
// have runs into the next one, 31 January and one month being 3 March, as
// time.AddDate has it.
func erasureEndDay(at, months string) string {
	return `((date_trunc('month', ` + at + ` AT TIME ZONE 'UTC') + make_interval(months => ` + months + `))::date
		+ (extract(day FROM ` + at + ` AT TIME ZONE 'UTC')::int - 1))`
}

// databaseToday is the UTC date by the clock of the database. A replica whose
// own clock runs ahead would delete too early, and nothing brings that back.
const databaseToday = `(now() AT TIME ZONE 'UTC')::date`

// DeleteEndedRecords deletes the records of erased customers whose keeping
// time has ended on or before today, and returns what it deleted. Today is read
// from the database in the transaction that deletes. Each customer is one
// transaction under the lock of the customer's row, which a checkout and a
// debit take too. A second run, also one at the same time on another replica,
// finds nothing left and changes nothing. A customer that fails does not stop
// the others; the next run takes it again.
func (s *Store) DeleteEndedRecords(ctx context.Context) ([]EndedRecords, error) {
	return s.deleteEndedRecords(ctx, databaseToday)
}

// deleteEndedRecords is DeleteEndedRecords for the date of a constant SQL
// expression; the tests give another day.
func (s *Store) deleteEndedRecords(ctx context.Context, today string) ([]EndedRecords, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT c.id FROM customers c
		JOIN customer_erasures e ON e.user_id = c.user_id WHERE e.billing_answer IS NOT NULL`)
	if err != nil {
		return nil, fmt.Errorf("store: ended records: list: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var customers []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("store: ended records: list: %w", err)
		}
		customers = append(customers, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: ended records: list: %w", err)
	}
	var deleted []EndedRecords
	var failed []error
	for _, id := range customers {
		d, err := s.deleteEndedOf(ctx, id, today)
		if err != nil {
			failed = append(failed, err)
			continue
		}
		deleted = append(deleted, d...)
	}
	return deleted, errors.Join(failed...)
}

func (s *Store) deleteEndedOf(ctx context.Context, customerID, todaySQL string) ([]EndedRecords, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("store: ended records: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var userID, erasureID string
	if err := tx.QueryRowContext(ctx,
		`SELECT user_id FROM customers WHERE id = $1 FOR UPDATE`, customerID).Scan(&userID); err != nil {
		return nil, fmt.Errorf("store: ended records: lock customer: %w", err)
	}
	// An account erased twice keeps its records as long as the longer time
	// says; the last erasure's report counts what goes.
	// An answer from before the daily run promised no end day for the unpaid
	// orders, so none of them goes.
	var months int
	var today string
	var unpaidStay bool
	//nolint:gosec // G202: todaySQL is databaseToday or the date of a test
	if err := tx.QueryRowContext(ctx, `SELECT (array_agg(id ORDER BY requested_at DESC, id))[1], max(keep_months), (`+todaySQL+`)::text,
		bool_or(billing_answer @> jsonb_build_object('kept', jsonb_build_array(jsonb_build_object('what', $2::text, 'until', NULL))))
		FROM customer_erasures WHERE user_id = $1 AND billing_answer IS NOT NULL`, userID, erasureUnpaidOrders).Scan(&erasureID, &months, &today, &unpaidStay); err != nil {
		return nil, fmt.Errorf("store: ended records: read erasure: %w", err)
	}
	var deleted []EndedRecords
	for _, r := range erasureRecords {
		if unpaidStay && r.what == erasureUnpaidOrders {
			continue
		}
		if r.optional {
			has, err := hasTable(ctx, tx, r.table)
			if err != nil {
				return nil, err
			}
			if !has {
				continue
			}
		}
		end := erasureEndDay(r.at, "$2::int")
		//nolint:gosec // G202: the tables and conditions are constants of this package
		query := `DELETE FROM ` + r.table + ` d WHERE d.customer_id = $1` + r.only + ` AND NOT ` + r.runs + ` AND ` + end + ` <= $3::date`
		if r.whole {
			query = `DELETE FROM ` + r.table + ` WHERE customer_id = $1 AND NOT ` + r.runs + ` AND
				(SELECT max(` + end + `) FROM ` + r.table + ` d WHERE d.customer_id = $1` + r.only + `) <= $3::date`
		}
		res, err := tx.ExecContext(ctx, query, customerID, months, today)
		if err != nil {
			return nil, fmt.Errorf("store: ended records of erasure %s: %s: %w", erasureID, r.what, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return nil, fmt.Errorf("store: ended records of erasure %s: %s: %w", erasureID, r.what, err)
		}
		if n == 0 {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO customer_erasure_ended AS t (erasure_id, what, deleted_on, count)
			VALUES ($1, $2, $3, $4) ON CONFLICT (erasure_id, what, deleted_on) DO UPDATE SET count = t.count + EXCLUDED.count`,
			erasureID, r.what, today, n); err != nil {
			return nil, fmt.Errorf("store: ended records of erasure %s: count: %w", erasureID, err)
		}
		deleted = append(deleted, EndedRecords{ErasureID: erasureID, What: r.what, Count: n})
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("store: ended records of erasure %s: commit: %w", erasureID, err)
	}
	return deleted, nil
}

// recordErasureAccounts notes which accounts the erased person has: the one
// the request names, each that holds its address, and those an earlier erasure
// of one of them found while that account still held the address.
func recordErasureAccounts(ctx context.Context, tx *sql.Tx, erasureID, userID, address string) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO customer_erasure_accounts (erasure_id, user_id)
		WITH found AS (
			SELECT $2::text AS user_id
			UNION SELECT user_id FROM customers WHERE btrim($3) <> '' AND lower(btrim(email)) = lower(btrim($3))
		)
		SELECT $1, user_id FROM found
		UNION SELECT $1, other.user_id FROM found
			JOIN customer_erasure_accounts own ON own.user_id = found.user_id
			JOIN customer_erasure_accounts other ON other.erasure_id = own.erasure_id
		ON CONFLICT DO NOTHING`, erasureID, userID, address); err != nil {
		return fmt.Errorf("store: erasure: record accounts: %w", err)
	}
	return nil
}

// readEndedAndAccounts completes a report. An erasure from before the accounts
// were noted names at least the account of its request.
func (r *ErasureReport) readEndedAndAccounts(ctx context.Context, q erasureQuerier) error {
	accounts, err := q.QueryContext(ctx, `SELECT a.user_id, (SELECT e.id FROM customer_erasures e
			WHERE e.user_id = a.user_id AND e.billing_answer IS NOT NULL ORDER BY e.requested_at DESC, e.id LIMIT 1)
		FROM (SELECT user_id FROM customer_erasure_accounts WHERE erasure_id = $1 UNION SELECT $2) a
		ORDER BY a.user_id <> $2, a.user_id`, r.ID, r.UserID)
	if err != nil {
		return fmt.Errorf("store: erasure report: accounts: %w", err)
	}
	defer func() { _ = accounts.Close() }()
	r.Accounts = []ErasureAccount{}
	for accounts.Next() {
		var a ErasureAccount
		if err := accounts.Scan(&a.UserID, &a.ErasureID); err != nil {
			return fmt.Errorf("store: erasure report: accounts: %w", err)
		}
		a.Erased = a.ErasureID != nil
		r.Accounts = append(r.Accounts, a)
	}
	if err := accounts.Err(); err != nil {
		return fmt.Errorf("store: erasure report: accounts: %w", err)
	}
	ended, err := q.QueryContext(ctx, `SELECT what, count, deleted_on::text FROM customer_erasure_ended
		WHERE erasure_id = $1 ORDER BY deleted_on, what`, r.ID)
	if err != nil {
		return fmt.Errorf("store: erasure report: ended: %w", err)
	}
	defer func() { _ = ended.Close() }()
	r.Ended = []ErasureEnded{}
	for ended.Next() {
		var e ErasureEnded
		if err := ended.Scan(&e.What, &e.Count, &e.DeletedOn); err != nil {
			return fmt.Errorf("store: erasure report: ended: %w", err)
		}
		r.Ended = append(r.Ended, e)
	}
	if err := ended.Err(); err != nil {
		return fmt.Errorf("store: erasure report: ended: %w", err)
	}
	return nil
}
