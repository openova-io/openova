package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"time"
)

// migrateLock names the lock one starting copy of billing holds while it
// brings its database up to date. Every schema has its own.
const migrateLock = `hashtextextended('billing migrate ' || current_schema(), 0)`

// runMigrations runs the statements one after another while no other copy runs
// any. Two copies that start together would otherwise meet in the catalog of
// the database: it refuses the second GRANT on one table, or the second
// CREATE of one name, and that copy ends. A copy that finds the lock taken
// waits for it in the database as long as ctx allows; its own run then finds
// everything done.
//
// Each statement commits by itself, so no start holds the locks of two tables.
// All of them run on the connection that holds the lock: when it is lost, and
// the lock with it, the next statement fails and nothing runs unguarded. A
// copy that stops in the middle leaves whole statements, and the next start
// runs all of them again.
func runMigrations(ctx context.Context, db *sql.DB, statements []string) (err error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("store: migrate: connect: %w", err)
	}
	freed := false
	defer func() {
		if !freed {
			// The session may still hold the lock: the database frees it
			// with the session.
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
		_ = conn.Close()
	}()
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock(`+migrateLock+`)`); err != nil {
		return fmt.Errorf("store: migrate: wait for another copy of billing: %w", err)
	}
	for _, q := range statements {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("store: migrate: %w", err)
		}
	}
	uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := conn.QueryRowContext(uctx, `SELECT pg_advisory_unlock(`+migrateLock+`)`).Scan(&freed); err != nil {
		return fmt.Errorf("store: migrate: free the lock: %w", err)
	}
	if !freed {
		return errors.New("store: migrate: the lock was lost while the statements ran")
	}
	return nil
}
