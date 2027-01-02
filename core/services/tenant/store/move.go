package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"
)

// Move makes the tables the store of the Organizations (docs/adr/0049, step 6).
// It runs before the service starts and is the only writer of the marker.
//
// It works in two transactions, one in each database, and keeps to one order:
//
//  1. alone under the lock of the store, it closes the gate of the old tables:
//     it waits for a write under way, and each later one is refused as long as
//     the move runs;
//  2. it copies and compares every record, and writes the marker beside the copy;
//  3. it lets the old tables refuse every write for good, commits that first and
//     the copy second.
//
// A stop before the first commit takes back both, and the documents stay the
// store. A stop between the two leaves a refusal without a marker: no store
// takes changes then, and the next run makes the copy again to its end. In no
// order of events do both stores take changes.
//
// After both it signs the old tables: the move has ended. From then on a database
// without the marker is not one that waits for the copy. It is the wrong one or
// an emptied one, and the old documents, which are older than what was lost, are
// never copied into it. A stop before the sign leaves the marker without it, and
// the next start writes it (keepClosed).
type Move struct {
	// Client and Name are the document database.
	Client *mongo.Client
	Name   string
	// Tables opens the database of the tables; nil says that the installation
	// gives the service none.
	Tables func() (*sql.DB, error)
	// Documents opens the PostgreSQL database in which the document database
	// keeps its collections.
	Documents func() (*sql.DB, error)
	// Begin lets a move begin. One that has passed its first commit is brought
	// to its end without it.
	Begin bool
	// Pause is the first pause between two questions to a database that does not
	// answer; 0 is that of the service.
	Pause time.Duration
}

const (
	moveLimit = 10 * time.Minute
	// closeLimit ends the look at the old tables after the move.
	closeLimit = 30 * time.Second

	// theMove is the lock that each start shares (theChoice), held alone.
	theMove = `SELECT pg_advisory_xact_lock(hashtextextended('organizations store ' || current_schema(), 0))`
)

// oldLimits are the settings of the transaction on the old tables. It is idle
// while the copy runs.
var oldLimits = map[string]string{
	"lock_timeout":                        "30s",
	"statement_timeout":                   "60s",
	"idle_in_transaction_session_timeout": "11min",
	"client_connection_check_interval":    "5s",
}

var (
	// ErrTakenOut says that the Organizations have moved and the connection to
	// their database is gone from the configuration.
	ErrTakenOut = errors.New("store: the Organizations have moved into their own database, and this installation no longer gives the service " +
		"its connection. Give the connection back in the values of the platform chart: orgPostgres.cluster.enabled true, or " +
		"orgPostgres.externalHost on a shared instance in the namespace orgPostgres.sharedNamespace")
	// ErrHalfMoved says that the old tables refuse every write and the copy has
	// not come to its end.
	ErrHalfMoved = errors.New("store: the old tables of the organizations are closed and the move has not come to its end; the next start goes on with it")
	// ErrEmptyDatabase says that the move has ended and the database that the
	// configuration names has no marker of it.
	ErrEmptyDatabase = errors.New("store: the Organizations have moved into their own database, and the database that this installation names " +
		"does not hold them: it is another one, or it was made again empty. Nothing was copied, because the old documents miss every change " +
		"since the move. Name the database that holds the Organizations in the values of the platform chart (orgPostgres.organizationsDatabase, " +
		"and the instance under orgPostgres), or restore it from its backup")

	errFindings  = errors.New("store: records do not fit into the tables as they are")
	errRowsThere = errors.New("store: the tables hold records already, and no marker says that a move put them there")
)

// Run brings the installation into a state in which the service may start. An
// error says that it must not: nobody knows then which store is true, or
// neither takes changes. A move that was taken back whole is none: the
// documents are still the store, and the log names what stopped it.
func (m Move) Run(ctx context.Context) error {
	if m.Pause == 0 {
		m.Pause = firstConnectPause
	}
	if m.Tables == nil {
		return m.withoutTables(ctx)
	}
	var tables *sql.DB
	err := tryAgain(ctx, m.Pause, func() (err error) {
		tables, err = markedTables(ctx, m.Tables)
		if err != nil {
			slog.Warn("the marker of the move was not read", "error", err)
		}
		return err
	})
	if err != nil {
		return fmt.Errorf("the database that says which store holds the Organizations gave no answer that can be used: %w", err)
	}
	if tables != nil {
		_ = tables.Close()
		m.keepClosed(ctx)
		return nil
	}

	old, err := m.openDocuments(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = old.Close() }()
	closed, err := m.closed(ctx, old)
	if err != nil {
		return err
	}
	if !closed && !m.Begin {
		slog.Info("the organizations are not moved: the move is not turned on")
		return nil
	}
	if err := tryAgain(ctx, m.Pause, func() error {
		ping, cancel := context.WithTimeout(ctx, documentsLimit)
		defer cancel()
		return m.Client.Ping(ping, nil)
	}); err != nil {
		return fmt.Errorf("the document database does not answer: %w", err)
	}

	report := &RehearsalReport{Findings: []MoveFinding{}}
	began := time.Now()
	failed := m.move(ctx, old, report)
	report.DurationSeconds = time.Since(began).Round(time.Millisecond).Seconds()
	if failed == nil {
		report.Result = "moved"
		report.log("the move of the organizations", slog.LevelInfo)
		m.keepClosed(ctx)
		return nil
	}
	report.Result, report.Reason = "not_moved", reasonOf(ctx, "move", failed)
	report.log("the move of the organizations", slog.LevelError)
	if errors.Is(failed, ErrEmptyDatabase) {
		return failed
	}

	// What it left is read and not concluded: the answer to a commit can be lost.
	look, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*closeLimit)
	defer cancel()
	switch closed, err = m.closed(look, old); {
	case err != nil:
		return fmt.Errorf("what the move left behind was not read: %w", err)
	case closed:
		return fmt.Errorf("%w: %s", ErrHalfMoved, report.Reason)
	}
	slog.Warn("the move of the organizations was taken back whole; the documents stay the store, and the next start tries it again")
	return nil
}

// withoutTables is a start without a connection to the tables. Where the
// Organizations have moved, the old tables still say so.
func (m Move) withoutTables(ctx context.Context) error {
	old, err := m.openDocuments(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = old.Close() }()
	closed, err := m.closed(ctx, old)
	if err == nil && closed {
		err = ErrTakenOut
	}
	return err
}

func (m Move) openDocuments(ctx context.Context) (*sql.DB, error) {
	db, err := reach(ctx, m.Pause, m.Documents)
	if err != nil {
		return nil, fmt.Errorf("the PostgreSQL database behind the documents does not answer, so nobody knows whether the Organizations have moved: %w", err)
	}
	return db, nil
}

// closed says whether the old tables refuse writes, or did so at the end of a
// move. It takes the locks that a move holds until its first commit, so it waits
// for one whose answer was lost.
func (m Move) closed(ctx context.Context, old *sql.DB) (bool, error) {
	tx, err := old.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := set(ctx, tx, oldLimits); err != nil {
		return false, err
	}
	tables, err := findOldTables(ctx, tx, m.Name)
	if err != nil || len(tables.both()) == 0 {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1, 0))`, tables.moving()); err != nil {
		return false, fmt.Errorf("store: wait for the end of a move: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `LOCK TABLE `+strings.Join(tables.both(), ", ")+` IN SHARE ROW EXCLUSIVE MODE`); err != nil {
		return false, fmt.Errorf("store: wait for the old tables: %w", err)
	}
	if n, err := tables.refusing(ctx, tx); err != nil || n > 0 {
		return n > 0, err
	}
	return tables.ended(ctx, tx)
}

// keepClosed signs the old tables after the move, and puts the refusal back
// where it is missing. Only a caller that knows of the marker may call it. The
// service does not wait for it: it works on the tables, whatever becomes of the
// old ones, and the next start tries it again.
func (m Move) keepClosed(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, closeLimit)
	defer cancel()
	err := func() error {
		old, err := m.Documents()
		if err != nil {
			return err
		}
		defer func() { _ = old.Close() }()
		tables, err := findOldTables(ctx, old, m.Name)
		if err != nil {
			return err
		}
		refusing, err := tables.refusing(ctx, old)
		if err != nil {
			return err
		}
		if signed, err := tables.ended(ctx, old); err != nil || signed && refusing == 2 {
			return err
		}
		if err := m.collections(ctx); err != nil {
			return err
		}
		tx, err := old.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		if tables, err = findOldTables(ctx, tx, m.Name); err != nil {
			return err
		}
		if err := tables.refuse(ctx, tx); err != nil {
			return err
		}
		if err := tables.end(ctx, tx); err != nil {
			return err
		}
		if refusing != 2 {
			slog.Warn("the old tables of the organizations took writes after the move, and refuse them again")
		}
		return tx.Commit()
	}()
	if err != nil {
		slog.Warn("the old tables of the organizations were not looked at or not signed; the service works on the new ones, and the next start tries it again", "error", err)
	}
}

// collections makes the two collections where they are missing: an installation
// that never had an Organization gets the same refusal.
func (m Move) collections(ctx context.Context) error {
	for _, name := range []string{"tenants", "members"} {
		err := m.Client.Database(m.Name).CreateCollection(ctx, name)
		var said mongo.CommandError
		if err != nil && (!errors.As(err, &said) || said.Code != 48) { // NamespaceExists
			return fmt.Errorf("store: make the collection %s: %w", name, err)
		}
	}
	return nil
}

// move runs the two transactions.
func (m Move) move(ctx context.Context, old *sql.DB, report *RehearsalReport) error {
	ctx, cancel := context.WithTimeout(ctx, moveLimit)
	defer cancel()
	if err := m.collections(ctx); err != nil {
		return err
	}
	db, err := reach(ctx, m.Pause, m.Tables)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()

	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := set(ctx, tx, limits); err != nil {
		return err
	}
	for _, lock := range []string{oneAtATime, theMove} { // in the order of a rehearsal
		if _, err := tx.ExecContext(ctx, lock); err != nil {
			if code(err) == "55P03" {
				return errAnother
			}
			return err
		}
	}
	if err := set(ctx, tx, limitsAfterwards); err != nil {
		return err
	}
	if moved, err := isMoved(ctx, tx); err != nil || moved {
		return err // moved: by another one, while this one waited
	}
	// The marker is committed before the sign and under theMove, so a sign without
	// it is no move that is just ending.
	if ended, err := (oldTables{schema: m.Name}).ended(ctx, old); err != nil {
		return err
	} else if ended {
		return ErrEmptyDatabase
	}
	if err := makeTables(ctx, tx); err != nil {
		return fmt.Errorf("%w: %w", errNoTables, err)
	}
	if filled, err := hasRows(ctx, tx); err != nil || filled {
		return errors.Join(err, errRowsThere)
	}

	if err := m.gate(ctx, old); err != nil {
		return err
	}
	refusal, err := old.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer func() { _ = refusal.Rollback() }()
	if err := set(ctx, refusal, oldLimits); err != nil {
		return err
	}
	tables, err := findOldTables(ctx, refusal, m.Name)
	if err != nil {
		return err
	}
	if _, err := refusal.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, tables.moving()); err != nil {
		return fmt.Errorf("store: wait for the writes on the old tables: %w", err)
	}

	documents := m.Client.Database(m.Name)
	if err := (&move{tx: tx, organizations: documents.Collection("tenants"), members: documents.Collection("members"),
		report: report, held: true}).run(ctx); err != nil {
		return err
	}
	if report.stops() {
		return errFindings
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO organizations_moved (moved_at) VALUES (now())`); err != nil {
		return err
	}
	if err := tables.refuse(ctx, refusal); err != nil {
		return err
	}
	if err := refusal.Commit(); err != nil {
		return err
	}
	return tx.Commit()
}

// gate puts the gate on the old tables, in a transaction of its own: a write
// passes it only once it is committed.
func (m Move) gate(ctx context.Context, old *sql.DB) error {
	tx, err := old.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := set(ctx, tx, oldLimits); err != nil {
		return err
	}
	tables, err := findOldTables(ctx, tx, m.Name)
	if err != nil {
		return err
	}
	if err := tables.gate(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

func hasRows(ctx context.Context, tx *sql.Tx) (filled bool, err error) {
	err = tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM organizations) OR EXISTS (SELECT 1 FROM organization_members)`).Scan(&filled)
	return filled, err
}
