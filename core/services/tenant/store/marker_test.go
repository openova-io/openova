package store_test

import (
	"database/sql"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/openova-io/openova/core/services/shared/boot"
	"github.com/openova-io/openova/core/services/tenant/store"
	"github.com/openova-io/openova/core/services/tenant/store/storetest"
)

const mark = `INSERT INTO organizations_moved (moved_at) VALUES (now())`

type choice struct {
	inUse *store.InUse
	err   error
}

// chosen is a start of the service on the database at address. Nobody answers
// for the documents: a start that turns to them ends with an error.
func chosen(t *testing.T, address string) choice {
	t.Helper()
	documents, err := mongo.Connect(options.Client().ApplyURI("mongodb://127.0.0.1:1").SetServerSelectionTimeout(time.Second))
	must(t, err)
	t.Cleanup(func() { _ = documents.Disconnect(t.Context()) })
	u, err := store.ChooseStore(t.Context(), documents, "tenants", nil, func() (*sql.DB, error) { return storetest.Pool(t, address), nil }, boot.DefaultWait)
	return choice{u, err}
}

func (c choice) is(t *testing.T, name string) {
	t.Helper()
	if c.err != nil || c.inUse.Name() != name {
		t.Fatalf("the choice is %+v, %v; want the %s", c.inUse, c.err, name)
	}
}

func (c choice) isRefused(t *testing.T, why string) {
	t.Helper()
	if c.inUse != nil || c.err == nil || !strings.Contains(c.err.Error(), "does not guess") || !strings.Contains(c.err.Error(), why) {
		t.Errorf("the choice is %+v, %v; want a refusal for %q", c.inUse, c.err, why)
	}
}

// With the marker the tables are the store, whoever answers for the documents,
// and nothing is left to rehearse.
func TestTheMarkerChoosesTheTables(t *testing.T) {
	address := storetest.Database(t)
	db := storetest.Pool(t, address)
	must(t, store.NewTables(db).CreateSchema(t.Context()))
	run(t, db, mark)
	c := chosen(t, address)
	c.is(t, store.StoreTables)
	c.inUse.Rehearsal().Run(t.Context())
	report := c.inUse.Rehearsal().Report()
	if report.Result != store.RehearsalNotRun || report.StoreInUse != store.StoreTables || report.StoreMarked != store.StoreTables || report.Reason == "" {
		t.Errorf("the report is %+v", report)
	}
}

// What the service does not understand about the marker is no "no".
func TestAMarkerThatIsNotUnderstoodEndsTheStart(t *testing.T) {
	for name, c := range map[string]struct{ plant, why string }{
		"another column": {`ALTER TABLE organizations_moved ADD COLUMN store text`, "not in the form"},
		"and no row":     {`DELETE FROM organizations_moved; ALTER TABLE organizations_moved ADD COLUMN store text`, "not in the form"},
		"another name":   {`ALTER TABLE organizations_moved RENAME COLUMN moved_at TO at`, "not in the form"},
		"no tables":      {`DROP TABLE organizations CASCADE`, "the tables are not there"},
		"no outbox":      {`DROP TABLE event_outbox CASCADE`, "the tables are not there"},
	} {
		t.Run(name, func(t *testing.T) {
			address := storetest.Database(t)
			db := storetest.Pool(t, address)
			must(t, store.NewTables(db).CreateSchema(t.Context()))
			run(t, db, mark)
			run(t, db, c.plant)
			chosen(t, address).isRefused(t, c.why)
		})
	}
}

// A start that meets a move waits for its end and takes what it left.
func TestAStartWaitsForTheMove(t *testing.T) {
	address := storetest.Database(t)
	db := storetest.Pool(t, address)
	must(t, store.NewTables(db).CreateSchema(t.Context()))
	move, err := db.BeginTx(t.Context(), nil)
	must(t, err)
	defer func() { _ = move.Rollback() }()
	_, err = move.ExecContext(t.Context(), `SELECT pg_advisory_xact_lock(hashtextextended('organizations store ' || current_schema(), 0))`)
	must(t, err)
	_, err = move.ExecContext(t.Context(), mark)
	must(t, err)

	took := make(chan choice, 1)
	go func() { took <- chosen(t, address) }()
	select {
	case c := <-took:
		t.Fatalf("the choice during the move is %+v, %v", c.inUse, c.err)
	case <-time.After(2 * time.Second):
	}
	must(t, move.Commit())
	(<-took).is(t, store.StoreTables)
}

// A rehearsal of another process may take minutes. It keeps no service from its
// start.
func TestAStartDoesNotWaitForARehearsal(t *testing.T) {
	address := storetest.Database(t)
	db := storetest.Pool(t, address)
	must(t, store.NewTables(db).CreateSchema(t.Context()))
	run(t, db, mark)
	rehearsal, err := db.BeginTx(t.Context(), nil)
	must(t, err)
	defer func() { _ = rehearsal.Rollback() }()
	_, err = rehearsal.ExecContext(t.Context(), `SELECT pg_advisory_xact_lock(hashtextextended('organizations schema ' || current_schema(), 0))`)
	must(t, err)
	began := time.Now()
	chosen(t, address).is(t, store.StoreTables)
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("the start took %v beside a rehearsal", took)
	}
}
