package store

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"slices"
	"sync"

	"github.com/lib/pq"
	"go.mongodb.org/mongo-driver/v2/event"
)

// OldDocuments are the documents that the move left behind for one release
// (docs/adr/0049, "The right to erasure").
type OldDocuments struct {
	Name      string                  // of the document database
	Tables    func() (*sql.DB, error) // the store
	Documents func() (*sql.DB, error) // the PostgreSQL database behind the documents
}

// Erased is how many documents went.
type Erased struct{ Organizations, Members int64 }

// Erase removes the documents of every Organization that is deleted or gone in
// the tables, and of every member who is no longer there. Without the marker it
// does nothing: the documents are the store then. Again is no change.
//
// It is the one writer that the refusal lets through, for a DELETE and only
// until its transaction ends.
func (d OldDocuments) Erase(ctx context.Context) (Erased, error) {
	var gone Erased
	db, err := markedTables(ctx, d.Tables)
	if err != nil || db == nil {
		return gone, err
	}
	defer func() { _ = db.Close() }()
	old, err := d.Documents()
	if err != nil {
		return gone, err
	}
	defer func() { _ = old.Close() }()
	tx, err := old.BeginTx(ctx, nil)
	if err != nil {
		return gone, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := set(ctx, tx, oldLimits); err != nil {
		return gone, err
	}
	if err := set(ctx, tx, map[string]string{erasing: "on"}); err != nil {
		return gone, err
	}
	tables, err := findOldTables(ctx, tx, d.Name)
	if err != nil {
		return gone, err
	}
	for _, part := range []struct {
		table, keeps, of string
		gone             *int64
	}{
		// A closed version of a record names the Organization it belongs to.
		{tables.organizations, `SELECT coalesce(array_agg(id), '{}') FROM organizations WHERE status <> 'deleted'`,
			`coalesce(_jsonb->>'closed_for', _jsonb->>'_id')`, &gone.Organizations},
		{tables.members, `SELECT coalesce(array_agg(id), '{}') FROM organization_members`, `_jsonb->>'_id'`, &gone.Members},
	} {
		if part.table == "" {
			continue
		}
		var keeps []string
		if err := db.QueryRowContext(ctx, part.keeps).Scan(pq.Array(&keeps)); err != nil {
			return Erased{}, err
		}
		result, err := tx.ExecContext(ctx, `DELETE FROM `+tables.name(part.table)+` WHERE `+part.of+` <> ALL($1)`, pq.Array(keeps)) // #nosec G202 -- a quoted name of the database's own list
		if err != nil {
			return Erased{}, fmt.Errorf("store: erase old documents: %w", err)
		}
		if *part.gone, err = result.RowsAffected(); err != nil {
			return Erased{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return Erased{}, err
	}
	return gone, nil
}

// WhenMoved calls moved once, when the document database refuses a write of
// this process because the Organizations have moved. The process chose its store
// before the move and has to start again.
func WhenMoved(moved func()) *event.CommandMonitor {
	once := sync.OnceFunc(moved)
	writes := []string{"insert", "update", "delete", "findAndModify"}
	return &event.CommandMonitor{
		Failed: func(_ context.Context, e *event.CommandFailedEvent) {
			if SaysMoved(e.Failure) {
				once()
			}
		},
		// A write can also be answered with a list of what was refused.
		Succeeded: func(_ context.Context, e *event.CommandSucceededEvent) {
			if slices.Contains(writes, e.CommandName) && bytes.Contains(e.Reply, []byte(movedAway)) {
				once()
			}
		},
	}
}
