package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/lib/pq"
)

// oldTables are the two tables in which the document database keeps the
// Organizations and their members, seen from PostgreSQL. Only the move and the
// erasure after it look at them from this side (docs/adr/0049): the document
// database itself has no way to refuse a write for good.
//
// The refusal is a trigger on each of the two, in front of every statement that
// writes. The database keeps it, so it holds for every process, also for one of
// an older release that knows nothing of the move.
type oldTables struct {
	schema                 string // the name of the document database
	organizations, members string // "" when the document database has not made it
}

const (
	refusalTrigger = "organizations_have_moved"
	// erasing is the setting under which the refusal lets a DELETE through. It is
	// set for one transaction and ends with it.
	erasing = "organizations.erasing"

	// movedAway is what a write on the documents is told. SaysMoved finds it in
	// the answer of the document database, which hands the sentence on.
	movedAway = "The records of the Organizations have moved to their own database, and nothing was written: " +
		"this process still works on the old store and has to start again."
)

// SaysMoved says whether an answer of the document database is the refusal of a
// write after the move: the process that gets it chose its store before.
func SaysMoved(err error) bool { return err != nil && strings.Contains(err.Error(), movedAway) }

// query is what a transaction and a database have in common.
type query interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// findOldTables asks the document database's own list which table holds which
// collection. An installation whose document database was never written to has
// no list, and so no table.
func findOldTables(ctx context.Context, q query, dbName string) (oldTables, error) {
	old := oldTables{schema: dbName}
	list := old.name("_ferretdb_database_metadata")
	var there bool
	if err := q.QueryRowContext(ctx, `SELECT to_regclass($1) IS NOT NULL`, list).Scan(&there); err != nil || !there {
		return old, err
	}
	err := q.QueryRowContext(ctx, `SELECT coalesce(max(_jsonb->>'table') FILTER (WHERE _jsonb->>'_id' = 'tenants'), ''),
		coalesce(max(_jsonb->>'table') FILTER (WHERE _jsonb->>'_id' = 'members'), '') FROM `+list).Scan(&old.organizations, &old.members)
	return old, err
}

func (o oldTables) name(table string) string {
	return pq.QuoteIdentifier(o.schema) + "." + pq.QuoteIdentifier(table)
}

// both are the names of the two tables, of those that are there.
func (o oldTables) both() []string {
	var names []string
	for _, table := range []string{o.organizations, o.members} {
		if table != "" {
			names = append(names, o.name(table))
		}
	}
	return names
}

// refusing says how many of the two tables refuse every write.
func (o oldTables) refusing(ctx context.Context, q query) (n int, err error) {
	for _, table := range o.both() {
		var on bool
		if err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_trigger WHERE tgrelid = to_regclass($1)
			AND tgname = $2 AND tgenabled IN ('O', 'A'))`, table, refusalTrigger).Scan(&on); err != nil {
			return 0, err
		}
		if on {
			n++
		}
	}
	return n, nil
}

var errNoOldTables = errors.New("store: the document database does not list the tables of the organizations and the members")

// refuse lets both tables refuse every write from the commit of tx on. It waits
// for a write that is under way and holds back each later one until then;
// reading goes on. Again is no change.
func (o oldTables) refuse(ctx context.Context, tx *sql.Tx) error {
	tables := o.both()
	if len(tables) != 2 {
		return errNoOldTables
	}
	function := o.name(refusalTrigger)
	statements := []string{
		`LOCK TABLE ` + strings.Join(tables, ", ") + ` IN SHARE ROW EXCLUSIVE MODE`,
		`CREATE OR REPLACE FUNCTION ` + function + `() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
			IF TG_OP = 'DELETE' AND current_setting('` + erasing + `', true) = 'on' THEN RETURN NULL; END IF;
			RAISE EXCEPTION USING MESSAGE = ` + pq.QuoteLiteral(movedAway) + `;
		END $$`,
	}
	for _, table := range tables {
		statements = append(statements, `CREATE OR REPLACE TRIGGER `+refusalTrigger+
			` BEFORE INSERT OR UPDATE OR DELETE OR TRUNCATE ON `+table+` FOR EACH STATEMENT EXECUTE FUNCTION `+function+`()`,
			// A trigger that somebody switched off stays off when it is replaced.
			`ALTER TABLE `+table+` ENABLE TRIGGER `+refusalTrigger)
	}
	for _, statement := range statements {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("store: let the old tables refuse every write: %w", err)
		}
	}
	return nil
}

// turnAway ends, until done, the writes that wait for the refusal to be
// committed: each gets an error and wrote nothing. Every one of them holds a
// connection of the document database, which has 50 for all its users. When all
// of them wait, the copy itself can read nothing, and no other service either.
func (o oldTables) turnAway(ctx context.Context, db *sql.DB, done <-chan struct{}) {
	tick := time.NewTicker(waiterLimit)
	defer tick.Stop()
	for {
		select {
		case <-done:
			return
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		// Only writers, and not another start that waits for the same tables.
		if _, err := db.ExecContext(ctx, `SELECT pg_cancel_backend(l.pid) FROM pg_locks l JOIN pg_stat_activity a USING (pid)
			WHERE NOT l.granted AND l.mode = 'RowExclusiveLock' AND a.usename = current_user AND a.datname = current_database()
			AND l.database = a.datid AND l.relation IN (to_regclass($1), to_regclass($2))`, o.name(o.organizations), o.name(o.members)); err != nil {
			slog.Warn("the writes that wait for the move were not ended", "error", err)
		}
	}
}
