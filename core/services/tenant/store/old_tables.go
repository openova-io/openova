package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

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
	gateTrigger    = "organizations_are_moving"
	refusalTrigger = "organizations_have_moved"
	// erasing is the setting under which the refusal lets a DELETE through. It is
	// set for one transaction and ends with it.
	erasing = "organizations.erasing"

	// beingMoved is what a write on the documents is told while the move runs. It
	// may come again: the move can still be taken back.
	beingMoved = "The records of the Organizations are being moved to their own database, and nothing was written: try again in a moment."
	// movedAway is what a write on the documents is told. SaysMoved finds it in
	// the answer of the document database, which hands the sentence on.
	movedAway = "The records of the Organizations have moved to their own database, and nothing was written: " +
		"this process still works on the old store and has to start again."
	// theEnd is the sign that a move has ended, kept as the comment of the
	// refusal's function. Replacing the function keeps it, and so does a backup.
	theEnd = "the move has ended: these documents are never copied again"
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

// moving is the name of the advisory lock that a move holds alone while it
// copies. Each write on the documents shares it until its transaction ends.
func (o oldTables) moving() string { return "organizations are moving " + o.schema }

// gate lets a write ask, from the commit of tx on, whether a move runs, and be
// refused at once when one does. It never waits for the move: a write that waits
// holds a connection of the document database, which has 50 for all its users,
// and 50 such writes leave none for the copy itself nor for any other service.
//
// The gate may stay when a move is taken back. The lock ends with the session
// that holds it, so also a move that is killed leaves the documents open.
func (o oldTables) gate(ctx context.Context, tx *sql.Tx) error {
	return o.trigger(ctx, tx, gateTrigger, `IF NOT pg_try_advisory_xact_lock_shared(hashtextextended(`+pq.QuoteLiteral(o.moving())+`, 0)) THEN
			RAISE EXCEPTION USING MESSAGE = `+pq.QuoteLiteral(beingMoved)+`; END IF;
		RETURN NULL;`)
}

// refuse lets both tables refuse every write from the commit of tx on. Reading
// goes on.
func (o oldTables) refuse(ctx context.Context, tx *sql.Tx) error {
	return o.trigger(ctx, tx, refusalTrigger, `IF TG_OP = 'DELETE' AND current_setting('`+erasing+`', true) = 'on' THEN RETURN NULL; END IF;
		RAISE EXCEPTION USING MESSAGE = `+pq.QuoteLiteral(movedAway)+`;`)
}

// end signs the old tables. Only after the commit of the marker: without the
// sign a refusal is that of a move which the next start brings to its end.
func (o oldTables) end(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `COMMENT ON FUNCTION `+o.name(refusalTrigger)+`() IS `+pq.QuoteLiteral(theEnd)); err != nil {
		return fmt.Errorf("store: sign the old tables after the move: %w", err)
	}
	return nil
}

// ended says whether the sign is there.
func (o oldTables) ended(ctx context.Context, q query) (signed bool, err error) {
	err = q.QueryRowContext(ctx, `SELECT coalesce(obj_description(to_regprocedure($1), 'pg_proc') = $2, false)`,
		o.name(refusalTrigger)+"()", theEnd).Scan(&signed)
	return signed, err
}

// trigger puts one in front of every statement that writes one of the two
// tables. It waits for a write that is under way. Again is no change.
func (o oldTables) trigger(ctx context.Context, tx *sql.Tx, name, body string) error {
	tables := o.both()
	if len(tables) != 2 {
		return errNoOldTables
	}
	function := o.name(name)
	statements := []string{
		`LOCK TABLE ` + strings.Join(tables, ", ") + ` IN SHARE ROW EXCLUSIVE MODE`,
		`CREATE OR REPLACE FUNCTION ` + function + `() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN ` + body + ` END $$`,
	}
	for _, table := range tables {
		statements = append(statements, `CREATE OR REPLACE TRIGGER `+name+
			` BEFORE INSERT OR UPDATE OR DELETE OR TRUNCATE ON `+table+` FOR EACH STATEMENT EXECUTE FUNCTION `+function+`()`,
			// A trigger that somebody switched off stays off when it is replaced.
			`ALTER TABLE `+table+` ENABLE TRIGGER `+name)
	}
	for _, statement := range statements {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("store: put %s on the old tables: %w", name, err)
		}
	}
	return nil
}
