package migrations

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"sort"
)

// lockID is the advisory lock every replica takes before it looks at the
// schema: two replicas that start together apply each step once.
const lockID int64 = 0x6e6f7469636573 // "notices"

// Apply brings the database to the newest step. All missing steps run in one
// transaction, so a step that fails leaves the schema as it was.
func Apply(ctx context.Context, db *sql.DB) error {
	return apply(ctx, db, Files)
}

func apply(ctx context.Context, db *sql.DB, files fs.FS) error {
	names, err := fs.Glob(files, "*.sql")
	if err != nil {
		return fmt.Errorf("migrations: list: %w", err)
	}
	sort.Strings(names)

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("migrations: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // no effect after Commit

	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, lockID); err != nil {
		return fmt.Errorf("migrations: lock: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_steps (
		name       text        PRIMARY KEY,
		applied_at timestamptz NOT NULL DEFAULT now()
	)`); err != nil {
		return fmt.Errorf("migrations: schema_steps: %w", err)
	}
	for _, name := range names {
		var done bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM schema_steps WHERE name = $1)`, name).Scan(&done); err != nil {
			return fmt.Errorf("migrations: read %s: %w", name, err)
		}
		if done {
			continue
		}
		step, err := fs.ReadFile(files, name)
		if err != nil {
			return fmt.Errorf("migrations: open %s: %w", name, err)
		}
		if _, err := tx.ExecContext(ctx, string(step)); err != nil {
			return fmt.Errorf("migrations: apply %s: %w", name, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_steps (name) VALUES ($1)`, name); err != nil {
			return fmt.Errorf("migrations: record %s: %w", name, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("migrations: commit: %w", err)
	}
	return nil
}
