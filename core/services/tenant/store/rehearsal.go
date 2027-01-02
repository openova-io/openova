package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/lib/pq"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// Rehearsal makes the move of the Organizations from the documents into the
// tables and takes it back, every time (docs/adr/0049, step 5). It tells
// beforehand whether the move will succeed on this installation, and how long
// it takes. It is a dry run inside one transaction: nothing of it is ever
// committed, so neither a row nor a table stays, also when the process dies in
// the middle.
//
// The service starts it at each start, after it is ready, and never waits for
// it. What keeps it from holding the service back:
//   - one connection of its own, and no lock on anything the service uses: it
//     only reads the documents;
//   - an end: rehearsalLimit for all of it, a limit for each statement and for
//     each wait for a lock, and the server ends a transaction whose client is
//     gone or silent;
//   - a bounded memory: it holds one batch of documents at a time.
type Rehearsal struct {
	documents *mongo.Database
	open      func() (*sql.DB, error)
	pause     time.Duration // before the second attempt to reach the database

	mu     sync.Mutex
	report RehearsalReport
}

const (
	// rehearsalLimit ends a rehearsal. The move itself must end within the time
	// that the service has for its start, so one that takes longer than this
	// has given its answer.
	rehearsalLimit = 10 * time.Minute

	// connects is how often the database is tried, and firstConnectPause the
	// first pause of a rehearsal; each later one is twice as long: about two
	// and a half minutes in all.
	connects          = 6
	firstConnectPause = 5 * time.Second
)

// limits are the settings of the transaction. The first two hold while it waits
// for its turn; limitsAfterwards replaces them.
var (
	limits = map[string]string{
		"lock_timeout":                        "60s",
		"statement_timeout":                   "90s",
		"idle_in_transaction_session_timeout": "60s",
		"client_connection_check_interval":    "5s",
	}
	limitsAfterwards = map[string]string{
		"lock_timeout":      "5s",
		"statement_timeout": "60s",
	}
)

// NewRehearsal is a rehearsal for the documents in the database dbName. open
// opens the database of the tables; nil says that this installation has none.
func NewRehearsal(client *mongo.Client, dbName string, open func() (*sql.DB, error)) *Rehearsal {
	r := &Rehearsal{documents: client.Database(dbName), open: open, pause: firstConnectPause}
	r.report = RehearsalReport{StoreInUse: StoreDocuments, Result: RehearsalNotRun, Findings: []MoveFinding{},
		Reason: "The rehearsal begins when the service is ready."}
	if open == nil {
		r.report.Reason = "This installation gives the service no database for the Organizations, so there is nothing to move them into."
	}
	return r
}

// nothingLeft says that the Organizations have moved: the service works on the
// tables, and there is nothing to rehearse.
func (r *Rehearsal) nothingLeft() {
	r.open = nil
	r.report.StoreInUse, r.report.StoreMarked = StoreTables, StoreTables
	r.report.Reason = "The Organizations were moved into the tables, and the service works on them. There is nothing left to rehearse."
}

// Report is the state of the last rehearsal.
func (r *Rehearsal) Report() RehearsalReport {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.report
}

func (r *Rehearsal) show(report RehearsalReport) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.report = report
}

// Run makes one rehearsal and returns when it is over. It has no error to give:
// the report says how it ended.
func (r *Rehearsal) Run(ctx context.Context) {
	if r.open == nil {
		slog.Info("the move of the organizations is not rehearsed", "reason", r.Report().Reason, "store_in_use", r.Report().StoreInUse)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, rehearsalLimit)
	defer cancel()

	report := RehearsalReport{StoreInUse: StoreDocuments, Result: RehearsalRunning, Findings: []MoveFinding{}}
	began := time.Now()
	report.StartedAt = stamp(began)
	r.show(report)

	defer func() {
		// The service goes on whatever happens here.
		if fault := recover(); fault != nil {
			report.Result, report.Reason = RehearsalNotFinished, "The rehearsal met a fault of its own program."
			slog.Error("the rehearsal of the move of the organizations panicked", "kind", fmt.Sprintf("%T", fault))
		}
		report.EndedAt = stamp(time.Now())
		r.show(report)
		level := slog.LevelInfo
		if report.Result != RehearsalWouldSucceed {
			level = slog.LevelWarn
		}
		report.log("the rehearsal of the move of the organizations", level)
	}()

	err := r.attempt(ctx, &report)
	switch {
	case err != nil:
		report.Result, report.Reason = RehearsalNotFinished, reasonOf(ctx, "rehearsal", err)
	case report.Result != RehearsalRunning: // it says itself why there was nothing to rehearse
	case report.stops():
		report.Result, report.Reason = RehearsalWouldFail, "The findings that stop the move must be settled before it."
	default:
		report.Result = RehearsalWouldSucceed
	}
}

func stamp(t time.Time) *time.Time {
	t = t.UTC().Truncate(time.Millisecond)
	return &t
}

// attempt reaches the database and runs the transaction.
func (r *Rehearsal) attempt(ctx context.Context, report *RehearsalReport) error {
	db, err := reach(ctx, r.pause, r.open)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()

	// A context that ends before the rollback ends the transaction as well, and
	// the server does it when the connection breaks. There is no commit here.
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if err := set(ctx, tx, limits); err != nil {
		return err
	}
	// The second lock is the one that the move holds alone: neither begins
	// while the other runs. A start shares it and is not held back.
	for _, lock := range []string{oneAtATime, theChoice} {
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
	began := time.Now()
	defer func() { report.DurationSeconds = time.Since(began).Round(time.Millisecond).Seconds() }()

	moved, err := isMoved(ctx, tx)
	if err != nil {
		return err
	}
	report.StoreMarked = StoreDocuments
	if moved {
		report.StoreMarked = StoreTables
		report.Result = RehearsalNotRun
		report.Reason = "The Organizations were moved into the tables after this process had chosen the documents. Restart the service: each start takes the store that the marker names."
		return nil
	}
	if err := makeTables(ctx, tx); err != nil {
		return fmt.Errorf("%w: %w", errNoTables, err)
	}
	filled, err := hasRows(ctx, tx)
	if err != nil {
		return err
	}
	if filled {
		report.Result = RehearsalWouldFail
		report.Reason = "The tables hold records already, and no marker says that a move put them there."
		return nil
	}
	return (&move{tx: tx, organizations: r.documents.Collection("tenants"), members: r.documents.Collection("members"), report: report}).run(ctx)
}

// reach opens the database and waits for its first answer. Only this is tried
// again: the database may come up after the service.
func reach(ctx context.Context, pause time.Duration, open func() (*sql.DB, error)) (db *sql.DB, err error) {
	err = tryAgain(ctx, pause, func() (err error) {
		db, err = answering(ctx, open)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errNotReached, err)
	}
	return db, nil
}

// answering opens the database and returns it once it has answered.
func answering(ctx context.Context, open func() (*sql.DB, error)) (*sql.DB, error) {
	db, err := open()
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

// tryAgain asks the database until it answers, connects times at most, with a
// pause that doubles. A settled answer is the last one. It is not boot.Until,
// which logs the service as not ready and quotes the error: the service is ready
// beside a rehearsal, and a rehearsal quotes no error (reasonOf).
func tryAgain(ctx context.Context, pause time.Duration, ask func() error) error {
	for attempt := 1; ; attempt++ {
		err := ask()
		if err == nil || settled(err) || attempt == connects || ctx.Err() != nil {
			return err
		}
		select {
		case <-ctx.Done():
		case <-time.After(pause):
		}
		pause *= 2
	}
}

func set(ctx context.Context, tx *sql.Tx, settings map[string]string) error {
	for name, value := range settings {
		if _, err := tx.ExecContext(ctx, `SELECT set_config($1, $2, true)`, name, value); err != nil {
			return err
		}
	}
	return nil
}

var (
	errAnother    = errors.New("store: another rehearsal, a move or the making of the tables is under way")
	errNotReached = errors.New("store: the database of the organizations was not reached")
	errNoTables   = errors.New("store: the tables of the organizations were not made")
)

func code(err error) pq.ErrorCode {
	var said *pq.Error
	if errors.As(err, &said) {
		return said.Code
	}
	return ""
}

// reasonOf puts an error into words that quote nothing of it but the name that
// the database has for its kind: its text can hold a value of a record.
func reasonOf(ctx context.Context, what string, err error) string {
	kind := ""
	if c := code(err); c != "" {
		kind = " (" + string(c) + " " + c.Name() + ")"
	}
	switch {
	case ctx.Err() != nil:
		return "The time for the " + what + " was over before its end."
	case errors.Is(err, errAnother):
		return "Another rehearsal or move was under way."
	case errors.Is(err, errFindings):
		return "The findings that stop the move must be settled before it."
	case errors.Is(err, errRowsThere):
		return "The tables hold records already, and no marker says that a move put them there."
	case errors.Is(err, ErrEmptyDatabase):
		return "The Organizations have moved already, and this database does not hold them."
	case errors.Is(err, errNotReached):
		return "The database for the Organizations was not reached" + kind + "."
	case errors.Is(err, errUnknownMarker):
		return "The marker of the move is not in the form this release knows."
	case errors.Is(err, errNoTables):
		return "The tables could not be made" + kind + "."
	case errors.Is(err, errCutShort):
		return "The documents were not read to their end."
	case kind != "":
		return "A database ended the " + what + kind + "."
	}
	return "The documents or the database for the Organizations stopped answering."
}

// log writes each finding with its ids as a line, and the end as the last one.
func (r *RehearsalReport) log(what string, level slog.Level) {
	found := make([]string, 0, len(r.Findings))
	for _, f := range r.Findings {
		found = append(found, fmt.Sprintf("%s.%s=%d", f.Table, f.Kind, f.Count))
		slog.Info(what+" found", "kind", f.Kind, "table", f.Table,
			"stops_the_move", f.StopsTheMove, "means", f.Means, "count", f.Count, "records", f.Records)
	}
	slices.Sort(found)
	slog.Log(context.Background(), level, what+" ended",
		"result", r.Result, "reason", r.Reason, "store_in_use", r.StoreInUse, "store_marked", r.StoreMarked,
		"duration_seconds", r.DurationSeconds, "organizations", r.Organizations, "members", r.Members, "findings", found)
}
