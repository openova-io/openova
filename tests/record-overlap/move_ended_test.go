package recordoverlap

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/tenant/store"
	"github.com/openova-io/openova/core/services/tenant/store/storetest"
)

// signed says whether the old tables carry the sign that the move has ended.
func (s *stage) signed() bool {
	s.t.Helper()
	return s.number(`SELECT count(*) FROM pg_proc WHERE proname = 'organizations_have_moved'
		AND pronamespace = to_regnamespace('`+s.name+`') AND obj_description(oid, 'pg_proc') LIKE 'the move has ended%'`) == 1
}

// unsigned is an installation that moved with a release that wrote no sign.
func (s *stage) unsigned() {
	s.t.Helper()
	s.run(`COMMENT ON FUNCTION "` + s.name + `".organizations_have_moved() IS NULL`)
}

// oldTable is the table in which the document database keeps a collection.
func (s *stage) oldTable(collection string) string {
	s.t.Helper()
	var table string
	must(s.t, s.db.QueryRow(`SELECT _jsonb->>'table' FROM "`+s.name+`"._ferretdb_database_metadata WHERE _jsonb->>'_id' = $1`, collection).Scan(&table))
	return `"` + s.name + `"."` + table + `"`
}

// refusalsOff switches the refusal off on both old tables.
func (s *stage) refusalsOff() {
	s.t.Helper()
	for _, collection := range []string{"tenants", "members"} {
		s.run(`ALTER TABLE ` + s.oldTable(collection) + ` DISABLE TRIGGER organizations_have_moved`)
	}
	if n := s.refusals(); n != 0 {
		s.t.Fatalf("%d refuse", n)
	}
}

// withEmptyDatabase is the same installation with another, empty database in its
// configuration.
func (s *stage) withEmptyDatabase() *stage {
	s.t.Helper()
	other := *s
	other.address = storetest.Database(s.t)
	other.db = storetest.Pool(s.t, other.address)
	return &other
}

// refusesToCopy fails unless each of several starts at once ends with the
// sentence about the empty database, the move turned off and on, and leaves
// nothing in it.
func (s *stage) refusesToCopy() {
	s.t.Helper()
	before := s.documents()
	for _, begin := range []bool{false, true} {
		m := s.move()
		m.Begin = begin
		errs := make([]error, 3)
		var runs []func()
		for i := range errs {
			runs = append(runs, func() { errs[i] = m.Run(context.Background()) })
		}
		atOnce(runs...)
		for _, err := range errs {
			if !errors.Is(err, store.ErrEmptyDatabase) || errors.Is(err, store.ErrHalfMoved) {
				s.t.Errorf("turned on: %v, the start says %v, want ErrEmptyDatabase", begin, err)
			}
		}
	}
	if n := s.number(relations); n != 0 {
		s.t.Errorf("%d relations were left in the empty database", n)
	}
	if !reflect.DeepEqual(s.documents(), before) {
		s.t.Error("an old document was changed")
	}
}

// After the move the installation gets another, empty database. The old
// documents know a removed member and miss a new one, so they are not copied
// again. With its own database back, the installation goes on.
func TestAnEmptyDatabaseAfterTheMoveIsNeverFilledFromTheOldDocuments(t *testing.T) {
	s := newStage(t)
	s.organization("org-1", 2)
	must(t, s.move().Run(t.Context()))
	now := s.inTables()
	must(t, now.AddMember(t.Context(), &store.Member{TenantID: "org-1", UserID: "after-the-move", Role: "member"}))
	must(t, now.RemoveMember(t.Context(), "org-1", "user-1", func(string) error { return nil }))
	records := s.records(now, "org-1")

	other := s.withEmptyDatabase()
	other.refusesToCopy()

	// Also when somebody switched the refusal off: the documents are not the
	// store again, with a database and without one.
	s.refusalsOff()
	other.refusesToCopy()
	without := other.move()
	without.Tables = nil
	if err := without.Run(t.Context()); !errors.Is(err, store.ErrTakenOut) {
		t.Errorf("without a connection the start says %v, want ErrTakenOut", err)
	}

	must(t, s.move().Run(t.Context()))
	if got := s.records(s.inTables(), "org-1"); got != records {
		t.Error("the installation's own database holds other records than before")
	}
	if n := s.refusals(); n != 2 || !s.signed() {
		t.Errorf("%d old tables refuse writes, signed: %v", n, s.signed())
	}
}

// An installation that moved with a release that wrote no sign gets it at its
// next start.
func TestAStartAfterTheMoveWritesAMissingSign(t *testing.T) {
	s := newStage(t)
	s.organization("org-1", 1)
	must(t, s.move().Run(t.Context()))
	s.unsigned()
	off := s.move()
	off.Begin = false
	must(t, off.Run(t.Context()))
	if !s.signed() {
		t.Fatal("the sign is missing")
	}
	s.withEmptyDatabase().refusesToCopy()
}

// A process that is killed after the commit of the marker and before the sign:
// the next start writes the sign and copies nothing.
func TestAMoveThatIsKilledBeforeItsSignIsSignedByTheNextStart(t *testing.T) {
	s := newStage(t)
	s.organization("org-1", 2)
	s.plantAtTheCommit(`PERFORM pg_sleep(3);`)
	cmd := s.childThat("move")
	must(t, cmd.Start())
	s.waitFor("the move stands between its commits", `SELECT EXISTS (SELECT 1 FROM pg_trigger WHERE tgname = 'organizations_have_moved'
		AND tgrelid = to_regclass('`+s.oldTable("members")+`'))`, 30*time.Second)
	if s.signed() {
		t.Error("the sign is there before the marker")
	}
	db, err := behind()
	must(t, err)
	defer func() { _ = db.Close() }()
	hold, err := db.Begin()
	must(t, err)
	_, err = hold.Exec(`LOCK TABLE ` + s.oldTable("members") + ` IN SHARE MODE`)
	must(t, err)
	waits := `EXISTS (SELECT 1 FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND query LIKE 'LOCK TABLE%' AND query LIKE '%` + s.name + `"%')`
	s.waitFor("the sign waits for the old tables", `SELECT `+waits, 30*time.Second)
	if !s.marked() {
		t.Error("the sign is asked for before the marker")
	}
	must(t, cmd.Process.Kill())
	_ = cmd.Wait()
	must(t, hold.Rollback())
	s.waitFor("the killed process holds nothing", `SELECT NOT EXISTS (SELECT 1 FROM pg_locks
		WHERE relation = to_regclass('`+s.oldTable("members")+`'))`, 30*time.Second)
	if !s.marked() || s.signed() {
		t.Fatalf("marker %v, sign %v; want the marker alone", s.marked(), s.signed())
	}

	now := s.inTables()
	must(t, now.AddMember(t.Context(), &store.Member{TenantID: "org-1", UserID: "later", Role: "member"}))
	records := s.records(now, "org-1")
	off := s.move()
	off.Begin = false
	must(t, off.Run(t.Context()))
	if !s.signed() {
		t.Error("the next start did not write the sign")
	}
	if got := s.records(s.inTables(), "org-1"); got != records {
		t.Error("the next start changed the records")
	}
	s.withEmptyDatabase().refusesToCopy()
}
