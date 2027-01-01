package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
	// first pause; each later one is twice as long: about two and a half
	// minutes in all.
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

// Database is where the tables are.
type Database struct {
	Host, Port, Name string
	// CredentialDir holds the files username and password.
	CredentialDir string
}

// Open opens the database with the login that lies in the files now: it is
// changed while the service runs. The pool has one connection.
func (d Database) Open() (*sql.DB, error) {
	var login [2]string
	for i, name := range []string{"username", "password"} {
		content, err := os.ReadFile(filepath.Join(d.CredentialDir, name)) // #nosec G304 -- the folder is the service's own configuration
		if err != nil {
			return nil, fmt.Errorf("store: the login of the database: %w", err)
		}
		login[i] = strings.TrimSpace(string(content))
	}
	address := url.URL{Scheme: "postgres", User: url.UserPassword(login[0], login[1]),
		Host: net.JoinHostPort(d.Host, d.Port), Path: "/" + d.Name,
		RawQuery: url.Values{"sslmode": {"require"}, "connect_timeout": {"10"}}.Encode()}
	return sql.Open("postgres", address.String())
}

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
		slog.Info("the move of the organizations is not rehearsed: no database for them is configured")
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
		report.log()
	}()

	err := r.attempt(ctx, &report)
	switch {
	case err != nil:
		report.Result, report.Reason = RehearsalNotFinished, reasonOf(ctx, err)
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
	db, err := r.reach(ctx)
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
	if _, err := tx.ExecContext(ctx, oneAtATime); err != nil {
		if code(err) == "55P03" {
			return errAnother
		}
		return err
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
		report.Reason = "The marker says that the Organizations were moved into the tables. This release still works on the documents."
		return nil
	}
	if err := makeTables(ctx, tx); err != nil {
		return fmt.Errorf("%w: %w", errNoTables, err)
	}
	var filled bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM organizations) OR EXISTS (SELECT 1 FROM organization_members)`).Scan(&filled); err != nil {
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
func (r *Rehearsal) reach(ctx context.Context) (*sql.DB, error) {
	pause := r.pause
	for attempt := 1; ; attempt++ {
		db, err := r.open()
		if err == nil {
			db.SetMaxOpenConns(1)
			if err = db.PingContext(ctx); err == nil {
				return db, nil
			}
			_ = db.Close()
		}
		if attempt == connects || ctx.Err() != nil {
			return nil, fmt.Errorf("%w: %w", errNotReached, err)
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

// isMoved reads the marker. A database without its table has none.
func isMoved(ctx context.Context, tx *sql.Tx) (bool, error) {
	var there bool
	err := tx.QueryRowContext(ctx, `SELECT to_regclass('organizations_moved') IS NOT NULL`).Scan(&there)
	if err != nil || !there {
		return false, err
	}
	var moved bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM organizations_moved)`).Scan(&moved)
	return moved, err
}

var (
	errAnother    = errors.New("store: another rehearsal or the making of the tables is under way")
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
func reasonOf(ctx context.Context, err error) string {
	kind := ""
	if c := code(err); c != "" {
		kind = " (" + string(c) + " " + c.Name() + ")"
	}
	switch {
	case ctx.Err() != nil:
		return "The time for the rehearsal was over before its end."
	case errors.Is(err, errAnother):
		return "Another rehearsal was under way."
	case errors.Is(err, errNotReached):
		return "The database for the Organizations was not reached" + kind + "."
	case errors.Is(err, errNoTables):
		return "The tables could not be made" + kind + "."
	case errors.Is(err, errCutShort):
		return "The documents were not read to their end."
	case kind != "":
		return "The database for the Organizations ended the rehearsal" + kind + "."
	}
	return "The documents or the database for the Organizations stopped answering."
}

// log writes each finding with its ids as a line, and the end as the last one.
func (r *RehearsalReport) log() {
	found := make([]string, 0, len(r.Findings))
	for _, f := range r.Findings {
		found = append(found, fmt.Sprintf("%s.%s=%d", f.Table, f.Kind, f.Count))
		slog.Info("the rehearsal of the move of the organizations found", "kind", f.Kind, "table", f.Table,
			"stops_the_move", f.StopsTheMove, "means", f.Means, "count", f.Count, "records", f.Records)
	}
	slices.Sort(found)
	level := slog.LevelInfo
	if r.Result != RehearsalWouldSucceed {
		level = slog.LevelWarn
	}
	slog.Log(context.Background(), level, "the rehearsal of the move of the organizations ended; nothing was changed",
		"result", r.Result, "reason", r.Reason, "store_in_use", r.StoreInUse, "store_marked", r.StoreMarked,
		"duration_seconds", r.DurationSeconds, "organizations", r.Organizations, "members", r.Members, "findings", found)
}
