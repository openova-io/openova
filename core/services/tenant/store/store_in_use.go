package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lib/pq"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/openova-io/openova/core/services/shared/boot"
	"github.com/openova-io/openova/core/services/shared/outbox"
)

// InUse is the store that holds the Organizations of this installation, chosen
// once at the start of the service (ChooseStore). A program gets no other.
type InUse struct {
	name   string // StoreDocuments or StoreTables
	source interface {
		Organizations(out Events) Organizations
	}
	events    Events
	db        *sql.DB // nil with the documents
	rehearsal *Rehearsal
}

// ChooseStore asks the marker of the move which store holds the Organizations
// (docs/adr/0049, "The marker says which store is true, not the image"): with
// it the tables, without it the documents. open opens the database of the
// tables; nil says that the installation has none, and then nothing can have
// moved there.
//
// An answer that it does not get, or does not understand, is an error and never
// a choice: after the move the documents are an old state, and a service that
// fell back to them would take changes that nobody finds again.
//
// The choice holds as long as the process. The marker is written by the move
// (move.go), before a start of the service, and every later start reads it. A
// process that chose the documents before is refused its next write and ends
// (WhenMoved).
//
// The stores may come up after the service: w is the wait for each that it asks.
func ChooseStore(ctx context.Context, client *mongo.Client, dbName string, out Events, open func() (*sql.DB, error), w boot.Wait) (*InUse, error) {
	u := &InUse{name: StoreDocuments, events: out, rehearsal: NewRehearsal(client, dbName, open)}
	if open != nil {
		var err error
		if u.db, err = waitForMarker(ctx, w, open); err != nil {
			return nil, err
		}
	}
	if u.db != nil {
		tables := NewTables(u.db)
		u.name, u.source, u.events = StoreTables, tables, tables.Events()
		u.rehearsal.nothingLeft()
		return u, nil
	}

	if _, err := boot.Until(ctx, w, "MongoDB", func(ctx context.Context) (struct{}, error) {
		return struct{}{}, client.Ping(ctx, nil)
	}); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, documentsLimit)
	defer cancel()
	// Without its index a write that arrives late could undo a newer one, and an
	// order be launched twice: do not serve then.
	if err := PrepareDatabase(ctx, client, dbName); err != nil {
		return nil, err
	}
	u.source = New(client, dbName)
	return u, nil
}

const (
	// choiceLockWait is how long one question for the marker waits for a move
	// that is under way. It ends before boot.Until ends the attempt (10 s), so
	// that the log names the move.
	choiceLockWait = "8s"

	documentsLimit = 10 * time.Second

	// The connections of one process to the tables, of the 200 that its server
	// has for all.
	tablesConnections     = 10
	tablesIdleConnections = 3

	// theChoice is the lock between a start that reads the marker and the move
	// that writes it. A start shares it with the others; the move holds it alone
	// (pg_advisory_xact_lock), from before its first step to the commit of the
	// marker. It is not the lock of a rehearsal (oneAtATime), which may be held
	// for minutes and must not keep a service from its start.
	theChoice = `SELECT pg_advisory_xact_lock_shared(hashtextextended('organizations store ' || current_schema(), 0))`
)

var (
	errMoving        = errors.New("store: a move of the organizations is under way")
	errUnknownMarker = errors.New("store: the marker of the move (table organizations_moved) is not in the form this release knows")
	errTablesGone    = errors.New("store: the marker says that the organizations lie in the tables, and the tables are not there")
	errInPart        = errors.New("store: the connection to the database of the organizations is configured in part only")
)

// settled says of an answer about the database that it would be the same the
// next time.
func settled(err error) bool {
	return errors.Is(err, errUnknownMarker) || errors.Is(err, errTablesGone) || errors.Is(err, errInPart)
}

// until is boot.Until for a store of the Organizations. What waiting cannot
// repair (settled) ends the wait as an answer, not as a failure.
func until[T any](ctx context.Context, w boot.Wait, what string, ask func(ctx context.Context) (T, error)) (T, error) {
	var refused error
	got, err := boot.Until(ctx, w, what, func(ctx context.Context) (T, error) {
		got, err := ask(ctx)
		if settled(err) {
			refused, err = err, nil
		}
		return got, err
	})
	return got, errors.Join(refused, err)
}

// waitForMarker is markedTables for a start: the database may come up after it.
func waitForMarker(ctx context.Context, w boot.Wait, open func() (*sql.DB, error)) (*sql.DB, error) {
	db, err := until(ctx, w, "the marker of the organizations' store", func(ctx context.Context) (*sql.DB, error) { return markedTables(ctx, open) })
	if err != nil {
		return nil, fmt.Errorf("the database that says which store holds the Organizations gave no answer that can be used; "+
			"the service does not guess: %w", err)
	}
	return db, nil
}

// markedTables reads the marker and returns the open database when it is there,
// nil when it is not.
func markedTables(ctx context.Context, open func() (*sql.DB, error)) (_ *sql.DB, err error) {
	db, err := open()
	if err != nil {
		return nil, err
	}
	moved := false
	defer func() {
		if err != nil || !moved {
			_ = db.Close()
		}
	}()
	db.SetMaxOpenConns(tablesConnections)
	db.SetMaxIdleConns(tablesIdleConnections)

	// READ COMMITTED: the question after the lock sees what its last holder
	// committed.
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := set(ctx, tx, map[string]string{"lock_timeout": choiceLockWait}); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, theChoice); err != nil {
		if code(err) == "55P03" {
			return nil, errMoving
		}
		return nil, err
	}
	if moved, err = isMoved(ctx, tx); err != nil || !moved {
		return nil, err
	}
	var there bool
	if err := tx.QueryRowContext(ctx, `SELECT to_regclass('organizations') IS NOT NULL AND to_regclass('organization_members') IS NOT NULL
		AND to_regclass('event_outbox') IS NOT NULL`).Scan(&there); err != nil {
		return nil, err
	}
	if !there {
		return nil, errTablesGone
	}
	return db, nil
}

// isMoved reads the marker. A database without its table has none. A table of
// another form was made by a release that means something else by it: that is
// neither yes nor no.
func isMoved(ctx context.Context, tx *sql.Tx) (bool, error) {
	var schema bool
	var columns []string
	err := tx.QueryRowContext(ctx, `SELECT current_schema() IS NOT NULL, ARRAY(SELECT attname::text FROM pg_attribute
		WHERE attrelid = to_regclass('organizations_moved') AND attnum > 0 AND NOT attisdropped ORDER BY attname)`).Scan(&schema, pq.Array(&columns))
	switch {
	case err != nil:
		return false, err
	case !schema: // a login that may see nothing finds no marker either
		return false, errors.New("store: the login sees no schema in the database of the organizations")
	case len(columns) == 0:
		return false, nil
	case !slices.Equal(columns, []string{"moved_at", "only_row"}):
		return false, errUnknownMarker
	}
	var moved bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM organizations_moved)`).Scan(&moved)
	return moved, err
}

// Name is the store: StoreDocuments or StoreTables.
func (u *InUse) Name() string { return u.name }

// Organizations are the Organizations in this store. The documents give the
// events of their changes to out; the tables keep them beside the record.
func (u *InUse) Organizations(out Events) Organizations { return u.source.Organizations(out) }

// Events is where a handler gives the events of its changes: the broker beside
// the documents, the outbox of the tables.
func (u *InUse) Events() Events { return u.events }

// SendEvents brings the events that wait beside the records to the broker,
// until ctx ends. With the documents no event waits, and it returns at once.
func (u *InUse) SendEvents(ctx context.Context, broker outbox.Publisher) {
	if u.db == nil {
		return
	}
	(&outbox.Relay{Store: outbox.NewTable(u.db), Publisher: broker, Source: "tenant-service"}).Run(ctx)
}

// Rehearsal is the rehearsal of the move. Where the Organizations have moved,
// it says so and does nothing.
func (u *InUse) Rehearsal() *Rehearsal { return u.rehearsal }

// Database is where the tables are.
type Database struct {
	Host, Port, Name string
	// CredentialDir holds the files username and password.
	CredentialDir string
	// SSLMode is that of the connection; "" is require.
	SSLMode string
}

// Open opens the database. Each new connection takes the login that lies in the
// files at that moment: it is changed while the service runs.
func (d Database) Open() (*sql.DB, error) {
	if d.Host == "" || d.Name == "" || d.CredentialDir == "" {
		return nil, errInPart
	}
	return sql.OpenDB(d), nil
}

// Connect is driver.Connector.
func (d Database) Connect(ctx context.Context) (driver.Conn, error) {
	var login [2]string
	for i, name := range []string{"username", "password"} {
		content, err := os.ReadFile(filepath.Join(d.CredentialDir, name)) // #nosec G304 -- the folder is the service's own configuration
		if err != nil {
			return nil, fmt.Errorf("store: the login of the database: %w", err)
		}
		login[i] = strings.TrimSpace(string(content))
	}
	mode := d.SSLMode
	if mode == "" {
		mode = "require"
	}
	address := url.URL{Scheme: "postgres", User: url.UserPassword(login[0], login[1]),
		Host: net.JoinHostPort(d.Host, d.Port), Path: "/" + d.Name,
		RawQuery: url.Values{"sslmode": {mode}, "connect_timeout": {"10"}}.Encode()}
	connector, err := pq.NewConnector(address.String())
	if err != nil {
		return nil, errors.New("store: the address or the login of the database is not in a form that can be used")
	}
	return connector.Connect(ctx)
}

// Driver is driver.Connector.
func (Database) Driver() driver.Driver { return &pq.Driver{} }
