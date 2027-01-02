package recordoverlap

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/openova-io/openova/core/services/shared/boot"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// behind opens the PostgreSQL database in which the document database of the
// tests keeps its collections.
func behind() (*sql.DB, error) { return sql.Open("postgres", os.Getenv(dsnVariable)) }

// move is the move of this installation, turned on.
func (s *stage) move() store.Move {
	sixTries := boot.Wait{First: time.Millisecond, Longest: time.Millisecond, Budget: 5 * time.Millisecond}
	return store.Move{Client: client, Name: s.name, Tables: s.open, Documents: behind, Begin: true, Wait: sixTries}
}

// refusals is how many of the old tables refuse every write.
func (s *stage) refusals() int {
	s.t.Helper()
	return s.number(`SELECT count(*) FROM pg_trigger WHERE tgname = 'organizations_have_moved' AND tgenabled = 'O'
		AND tgrelid IN (SELECT oid FROM pg_class WHERE relnamespace = to_regnamespace('` + s.name + `'))`)
}

func (s *stage) marked() bool {
	s.t.Helper()
	return s.number(`SELECT count(*) FROM pg_class WHERE relnamespace = current_schema()::regnamespace AND relname = 'organizations_moved'`) == 1 &&
		s.number(`SELECT count(*) FROM organizations_moved`) == 1
}

// inTables are the Organizations as the next start of the service sees them.
func (s *stage) inTables() store.Organizations {
	s.t.Helper()
	u := s.start(s.open)
	if u.Name() != store.StoreTables {
		s.t.Fatalf("the next start works on the %s", u.Name())
	}
	return u.Organizations(u.Events())
}

// records are the Organizations with their members as a caller gets them.
func (s *stage) records(from store.Organizations, ids ...string) string {
	s.t.Helper()
	var all []any
	for _, id := range ids {
		o, err := from.GetTenant(s.t.Context(), id)
		must(s.t, err)
		if o != nil {
			o.CreatedAt, o.UpdatedAt = o.CreatedAt.UTC(), o.UpdatedAt.UTC()
		}
		members, err := from.ListMembers(s.t.Context(), id)
		must(s.t, err)
		byID := map[string]store.Member{}
		for _, m := range members {
			m.JoinedAt = m.JoinedAt.UTC()
			byID[m.ID] = m
		}
		all = append(all, o, byID)
	}
	said, err := json.Marshal(all)
	must(s.t, err)
	return string(said)
}

// staysOnTheDocuments fails unless the move was taken back whole: the documents
// take changes and the next start works on them.
func (s *stage) staysOnTheDocuments() {
	s.t.Helper()
	if n := s.refusals(); n != 0 || s.marked() {
		s.t.Errorf("%d old tables refuse writes, the marker is there: %v; want neither", n, s.marked())
	}
	u := s.start(s.open)
	if inDocuments, inTables := s.order(u, fmt.Sprintf("later-%d", dbSeq.Add(1))); !inDocuments || inTables {
		s.t.Errorf("after the move was taken back a record lies in the documents: %v, in the tables: %v", inDocuments, inTables)
	}
}

func TestTheMoveCopiesEverythingAndEachLaterStartWorksOnTheTables(t *testing.T) {
	s := newStage(t)
	var ids []string
	for i := range 120 { // more than one batch of each
		ids = append(ids, fmt.Sprintf("org-%d", i))
		s.organization(ids[i], 2)
	}
	records := s.records(s.store, ids...)

	off := s.move()
	off.Begin = false
	must(t, off.Run(t.Context()))
	s.staysOnTheDocuments()
	before := s.documents()

	for range 3 { // the same move again changes nothing
		must(t, s.move().Run(t.Context()))
		if n := s.refusals(); n != 2 || !s.marked() {
			t.Fatalf("%d old tables refuse writes, the marker is there: %v", n, s.marked())
		}
		if got := s.records(s.inTables(), ids...); got != records {
			t.Fatal("the tables hold other records than the documents")
		}
		if n := s.number(`SELECT count(*) FROM organization_members`); n != 361 {
			t.Errorf("%d members, want 361", n)
		}
	}
	if inDocuments, inTables := s.order(s.start(s.open), "after"); inDocuments || !inTables {
		t.Errorf("a new record lies in the documents: %v, in the tables: %v", inDocuments, inTables)
	}
	must(t, s.move().Run(t.Context()))
	if s.number(`SELECT count(*) FROM organizations WHERE slug = 'after'`) != 1 {
		t.Error("the move of a later start touched the tables in use")
	}
	if !reflect.DeepEqual(s.documents(), before) {
		t.Error("the move changed a document")
	}
}

// An installation that never had an Organization gets the same refusal: a write
// of an older process would make the collections otherwise.
func TestAnEmptyInstallationMovesToo(t *testing.T) {
	s := newStage(t)
	must(t, client.Database(s.name).Drop(t.Context())) // not one collection
	must(t, s.move().Run(t.Context()))
	s.inTables()
	if err := s.store.CreateOwned(t.Context(), &store.Tenant{Slug: "late", OwnerID: "o"}); !store.SaysMoved(err) {
		t.Errorf("a write on the documents after the move: %v", err)
	}
}

// Every way to write on the old store is refused with a sentence, whoever tries
// it: a process that chose the documents before, and the database itself.
func TestTheOldStoreRefusesEveryWrite(t *testing.T) {
	s := newStage(t)
	s.organization("org-1", 2)
	invited := &store.Member{TenantID: "org-1", Email: "invited@example.com", Role: "viewer"}
	must(t, s.store.AddMember(t.Context(), invited))
	older := s.start(s.open)
	must(t, s.move().Run(t.Context()))
	before := s.documents()

	o := older.Organizations(older.Events())
	member, second := s.memberID("org-1", "user-0"), s.memberID("org-1", "user-1")
	for name, write := range map[string]func(ctx context.Context) error{
		"create": func(ctx context.Context) error { return o.CreateOwned(ctx, &store.Tenant{Slug: "new", OwnerID: "o"}) },
		"add member": func(ctx context.Context) error {
			return o.AddMember(ctx, &store.Member{TenantID: "org-1", UserID: "x"})
		},
		"remove member": func(ctx context.Context) error {
			return o.RemoveMemberByID(ctx, "org-1", second)
		},
		"withdraw an invitation": func(ctx context.Context) error {
			return o.RemoveMemberByID(ctx, "org-1", invited.ID)
		},
		"take an invitation": func(ctx context.Context) error {
			return o.BindInvitation(ctx, "org-1", invited.ID, "user-9")
		},
		"another role": func(ctx context.Context) error {
			return o.SetMemberRole(ctx, "org-1", member, "user-0@example.com", "admin")
		},
		"application": func(ctx context.Context) error {
			_, err := o.ApplyAppReady(ctx, "org-1", "app", time.Now())
			return err
		},
		"replace": func(ctx context.Context) error {
			_, err := s.docs.Collection("tenants").ReplaceOne(ctx, bson.D{{Key: "_id", Value: "org-1"}}, bson.D{{Key: "slug", Value: "x"}})
			return err
		},
		"find and update": func(ctx context.Context) error {
			return s.docs.Collection("members").FindOneAndUpdate(ctx, bson.D{{Key: "_id", Value: member}},
				bson.D{{Key: "$set", Value: bson.D{{Key: "role", Value: "owner"}}}}).Err()
		},
		"delete": func(ctx context.Context) error {
			_, err := s.docs.Collection("tenants").DeleteMany(ctx, bson.D{})
			return err
		},
		"many": func(ctx context.Context) error {
			_, err := s.docs.Collection("members").InsertMany(ctx, []any{bson.D{{Key: "_id", Value: "a"}}, bson.D{{Key: "_id", Value: "b"}}},
				options.InsertMany().SetOrdered(false))
			return err
		},
	} {
		if err := write(t.Context()); !store.SaysMoved(err) {
			t.Errorf("%s: %v, want the sentence that the Organizations have moved", name, err)
		}
	}

	db, err := behind()
	must(t, err)
	defer func() { _ = db.Close() }()
	rows, err := db.Query(`SELECT quote_ident($1) || '.' || quote_ident(_jsonb->>'table') FROM `+s.name+`._ferretdb_database_metadata
		WHERE _jsonb->>'_id' IN ('tenants', 'members')`, s.name) // #nosec G202 -- a name that the test made
	must(t, err)
	var tables []string
	for rows.Next() {
		var table string
		must(t, rows.Scan(&table))
		tables = append(tables, table)
	}
	must(t, rows.Err())
	if len(tables) != 2 {
		t.Fatalf("the old tables are %q", tables)
	}
	for _, table := range tables {
		for _, statement := range []string{`INSERT INTO %s VALUES ('{}')`, `UPDATE %s SET _jsonb = '{}'`, `DELETE FROM %s`, `TRUNCATE %s`} {
			if _, err := db.Exec(fmt.Sprintf(statement, table)); !store.SaysMoved(err) {
				t.Errorf("%s on %s: %v", statement, table, err)
			}
		}
	}
	if !reflect.DeepEqual(s.documents(), before) {
		t.Error("a refused write changed a document")
	}
}

// A process that is refused learns it, once, and can end.
func TestARefusedWriteTellsTheProcess(t *testing.T) {
	s := newStage(t)
	s.organization("org-1", 0)
	var told atomic.Int32
	older, err := mongo.Connect(options.Client().ApplyURI(documentsURI).SetMonitor(store.WhenMoved(func() { told.Add(1) })))
	must(t, err)
	defer func() { _ = older.Disconnect(context.Background()) }()
	o := store.New(older, s.name).Organizations(&sentTypes{})
	must(t, o.AddMember(t.Context(), &store.Member{TenantID: "org-1", UserID: "before"}))
	if told.Load() != 0 {
		t.Fatal("a write that was taken is called refused")
	}
	must(t, s.move().Run(t.Context()))
	for range 3 {
		if err := o.AddMember(t.Context(), &store.Member{TenantID: "org-1", UserID: "after"}); !store.SaysMoved(err) {
			t.Errorf("the write is answered with %v", err)
		}
	}
	if n := told.Load(); n != 1 {
		t.Errorf("the process was told %d times, want once", n)
	}
}

// Processes that chose the documents go on writing while the move runs. What
// one of them was told is written lies in the tables, and every later write is
// refused: nothing is taken and lost.
func TestNoWriteThatWasTakenIsLostByTheMove(t *testing.T) {
	// The writers are other processes, so they share no connection with the move.
	others, err := mongo.Connect(options.Client().ApplyURI(documentsURI).SetMaxPoolSize(200))
	must(t, err)
	defer func() { _ = others.Disconnect(context.Background()) }()
	for round := range 5 {
		s := newStage(t)
		const organizations = 30
		for i := range organizations {
			s.organization(fmt.Sprintf("org-%d", i), 1)
		}
		ctx, cancel := context.WithCancel(context.Background())
		var mu sync.Mutex
		added, removed := map[string]string{}, map[string]string{} // user to Organization
		var refused atomic.Int32
		var writers sync.WaitGroup
		number := 12
		if round%4 == 3 {
			number = 150 // more than the document database has connections
		}
		for w := range number {
			older := store.New(others, s.name).Organizations(&sentTypes{})
			writers.Go(func() {
				for i := 0; ctx.Err() == nil; i++ {
					id, user := fmt.Sprintf("org-%d", (w*7+i)%organizations), fmt.Sprintf("late-%d-%d", w, i)
					m := &store.Member{TenantID: id, UserID: user, Role: "member"}
					err := older.AddMember(context.Background(), m)
					if err == nil {
						mu.Lock()
						added[user] = id
						mu.Unlock()
						if i%3 == 0 {
							if err = older.RemoveMemberByID(context.Background(), id, m.ID); err == nil {
								mu.Lock()
								delete(added, user)
								removed[user] = id
								mu.Unlock()
							}
						}
					}
					if err != nil {
						if !store.SaysMoved(err) && !strings.Contains(err.Error(), "are being moved") {
							t.Errorf("a write is answered with %v", err)
						}
						refused.Add(1)
					}
				}
			})
		}
		time.Sleep(time.Duration(50+round*70) * time.Millisecond)
		// Each waiting write holds a connection of the document database, and the
		// copy needs one too.
		limited, end := context.WithTimeout(t.Context(), time.Minute)
		err := s.move().Run(limited)
		end()
		time.Sleep(50 * time.Millisecond)
		cancel()
		writers.Wait()
		must(t, err)
		if !s.marked() {
			t.Fatal("the move did not come to its end beside the writers")
		}
		now := s.inTables()
		is := func(user, id string) bool {
			role, err := now.GetMemberRole(t.Context(), id, user)
			must(t, err)
			return role != ""
		}
		for user, id := range added {
			if !is(user, id) {
				t.Errorf("round %d: %s was added to %s and is not in the tables", round, user, id)
			}
		}
		for user, id := range removed {
			if is(user, id) {
				t.Errorf("round %d: %s was removed from %s and is in the tables", round, user, id)
			}
		}
		if refused.Load() == 0 || len(added) == 0 || len(removed) == 0 {
			t.Errorf("round %d: %d added, %d removed, %d refused: the writers did not meet the move", round, len(added), len(removed), refused.Load())
		}
	}
}

// Two copies of the service that start at the same moment make one move.
func TestTwoMovesAtOnceAreOne(t *testing.T) {
	for range 10 {
		s := newStage(t)
		for i := range 20 {
			s.organization(fmt.Sprintf("org-%d", i), 3)
		}
		errs := make([]error, 3)
		var runs []func()
		for i := range errs {
			runs = append(runs, func() { errs[i] = s.move().Run(context.Background()) })
		}
		atOnce(runs...)
		must(t, errors.Join(errs...))
		s.inTables()
		if o, m := s.number(`SELECT count(*) FROM organizations`), s.number(`SELECT count(*) FROM organization_members`); o != 20 || m != 80 {
			t.Errorf("%d organizations and %d members, want 20 and 80", o, m)
		}
		if !s.signed() {
			t.Error("the move has ended without its sign")
		}
	}
}

// plantAtTheCommit plants a fault that comes with the commit of the marker: the
// refusal of the old tables is committed by then.
func (s *stage) plantAtTheCommit(body string) {
	s.t.Helper()
	s.tables()
	s.run(`CREATE FUNCTION plant_commit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN ` + body + ` RETURN NULL; END $$`)
	s.run(`CREATE CONSTRAINT TRIGGER planted AFTER INSERT ON organizations_moved DEFERRABLE INITIALLY DEFERRED
		FOR EACH ROW EXECUTE FUNCTION plant_commit()`)
}

// The move can stop at every point. Before its first commit it leaves nothing,
// and the documents go on. After it no store takes changes until a later start
// has brought the move to its end, also where the move is turned off again.
func TestAMoveThatStopsIsTakenBackOrFinished(t *testing.T) {
	for name, c := range map[string]struct {
		plant, repair func(s *stage)
		half          bool
	}{
		"while it copies": {func(s *stage) {
			s.onInsertOf("organization_members", `RAISE EXCEPTION 'planted' USING ERRCODE = '53100';`)
		},
			func(s *stage) { s.run(`DROP TRIGGER planted ON organization_members`) }, false},
		"at a difference": {func(s *stage) {
			s.onInsertOf("organizations", `IF NEW.id = 'org-1' THEN NEW.owner_id := 'else'; END IF; RETURN NEW;`)
		}, func(s *stage) { s.run(`DROP TRIGGER planted ON organizations`) }, false},
		"at its marker": {func(s *stage) { s.onInsertOf("organizations_moved", `RAISE EXCEPTION 'planted';`) },
			func(s *stage) { s.run(`DROP TRIGGER planted ON organizations_moved`) }, false},
		"rows without a marker": {func(s *stage) {
			s.tables()
			s.run(`INSERT INTO organizations (id, slug, owner_id, status, created_at, updated_at, data)
				VALUES ('there', 'there', 'o', 'active', now(), now(), '{}')`)
		}, func(s *stage) { s.run(`DELETE FROM organizations`) }, false},
		"between the two commits": {func(s *stage) { s.plantAtTheCommit(`RAISE EXCEPTION 'planted';`) },
			func(s *stage) { s.run(`DROP TRIGGER planted ON organizations_moved`) }, true},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStage(t)
			for i := range 3 {
				s.organization(fmt.Sprintf("org-%d", i), 2)
			}
			ids := []string{"org-0", "org-1", "org-2"}
			c.plant(s)
			for range 2 { // and again, with the fault still there
				err := s.move().Run(t.Context())
				if s.marked() {
					t.Fatal("the marker is there")
				}
				if c.half {
					if !errors.Is(err, store.ErrHalfMoved) {
						t.Fatalf("the move says %v, want ErrHalfMoved", err)
					}
					if n := s.refusals(); n != 2 || s.signed() {
						t.Errorf("%d old tables refuse writes, want both; signed: %v, want it unsigned", n, s.signed())
					}
					if err := s.store.AddMember(t.Context(), &store.Member{TenantID: "org-1", UserID: "x"}); !store.SaysMoved(err) {
						t.Errorf("a write between the two stores: %v", err)
					}
					continue
				}
				must(t, err)
				s.staysOnTheDocuments()
			}
			records := s.records(s.store, ids...)
			c.repair(s)
			again := s.move()
			again.Begin = !c.half // a begun move ends also when it is turned off
			must(t, again.Run(t.Context()))
			if got := s.records(s.inTables(), ids...); got != records {
				t.Error("the tables hold other records than the documents")
			}
		})
	}
}

// sleeps is true while a commit, or anything else, stands in a planted sleep.
const sleeps = `EXISTS (SELECT 1 FROM pg_stat_activity WHERE wait_event = 'PgSleep' AND query %s 'COMMIT%%')`

// A process that is killed in the middle of the copy, or between the two
// commits: the next start brings the move to its end.
func TestAKilledMoveIsFinishedByTheNextStart(t *testing.T) {
	for name, c := range map[string]struct {
		plant func(s *stage)
		stand string
		half  bool
	}{
		"in the copy":             {func(s *stage) { s.stuck() }, `SELECT ` + stands, false},
		"between the two commits": {func(s *stage) { s.plantAtTheCommit(`PERFORM pg_sleep(50);`) }, `SELECT ` + fmt.Sprintf(sleeps, "ILIKE"), true},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStage(t)
			s.organization("org-1", 2)
			records := s.records(s.store, "org-1")
			c.plant(s)
			cmd := s.childThat("move")
			must(t, cmd.Start())
			s.waitFor("the move stands", c.stand, 30*time.Second)
			must(t, cmd.Process.Kill())
			_ = cmd.Wait()
			s.waitFor("its transaction is over", strings.Replace(c.stand, "SELECT ", "SELECT NOT ", 1), 30*time.Second)
			if s.marked() {
				t.Fatal("the marker is there")
			}
			if c.half {
				s.run(`DROP TRIGGER planted ON organizations_moved`)
				if n := s.refusals(); n != 2 || s.signed() {
					t.Fatalf("%d old tables refuse writes, want both; signed: %v, want it unsigned", n, s.signed())
				}
			} else {
				s.run(`DROP TRIGGER planted ON organization_members`)
				s.waitFor("the old tables are free", `SELECT NOT EXISTS (SELECT 1 FROM pg_locks WHERE mode = 'ShareRowExclusiveLock'
					AND relation IN (SELECT oid FROM pg_class WHERE relnamespace = to_regnamespace('`+s.name+`')))`, 30*time.Second)
				must(t, s.store.AddMember(t.Context(), &store.Member{TenantID: "org-1", UserID: "meanwhile"}))
				records = s.records(s.store, "org-1")
			}
			must(t, s.move().Run(t.Context()))
			if got := s.records(s.inTables(), "org-1"); got != records {
				t.Error("the tables hold other records than the documents")
			}
		})
	}
}

// The transaction that holds the writes back can be lost while the copy runs.
// The documents take changes again then, so the copy must not become the store.
func TestAMoveThatLosesTheOldTablesIsTakenBack(t *testing.T) {
	s := newStage(t)
	s.organization("org-1", 1)
	s.onInsertOf("organization_members", `PERFORM pg_sleep(1); RETURN NEW;`)
	ended := make(chan error, 1)
	go func() { ended <- s.move().Run(context.Background()) }()
	s.waitFor("the move stands", `SELECT `+stands, 20*time.Second)
	if n := s.number(`SELECT count(pg_terminate_backend(pid)) FROM pg_locks WHERE locktype = 'advisory' AND mode = 'ExclusiveLock' AND granted
		AND (classid::bigint << 32) | objid::bigint = hashtextextended('organizations are moving ` + s.name + `', 0)`); n != 1 {
		t.Fatalf("%d connections hold the writes back, want 1", n)
	}
	must(t, s.store.AddMember(t.Context(), &store.Member{TenantID: "org-1", UserID: "meanwhile"}))
	must(t, <-ended)
	s.staysOnTheDocuments()
}

// A start that meets the move waits and takes the tables.
func TestAStartDuringTheMoveTakesItsResult(t *testing.T) {
	s := newStage(t)
	s.organization("org-1", 1)
	s.onInsertOf("organization_members", `PERFORM pg_sleep(1.5); RETURN NEW;`)
	ended := make(chan error, 1)
	go func() { ended <- s.move().Run(context.Background()) }()
	s.waitFor("the move stands", `SELECT `+stands, 20*time.Second)
	s.inTables()
	must(t, <-ended)
}

// A write that meets the move is refused at once and says that it may come
// again. Reading goes on, and a move that ends without a result opens the
// documents again.
func TestAWriteDuringTheMoveIsRefusedAtOnce(t *testing.T) {
	s := newStage(t)
	s.organization("org-1", 1)
	s.onInsertOf("organization_members", `PERFORM pg_sleep(3); RAISE EXCEPTION 'planted';`)
	ended := make(chan error, 1)
	go func() { ended <- s.move().Run(context.Background()) }()
	s.waitFor("the move stands", `SELECT `+stands, 20*time.Second)
	began := time.Now()
	err := s.store.AddMember(t.Context(), &store.Member{TenantID: "org-1", UserID: "meanwhile"})
	if err == nil || !strings.Contains(err.Error(), "are being moved") || store.SaysMoved(err) {
		t.Errorf("a write during the move is answered with %v", err)
	}
	members, err := s.store.ListMembers(t.Context(), "org-1")
	if err != nil || len(members) != 2 {
		t.Errorf("%d members are read during the move, want 2: %v", len(members), err)
	}
	if d := time.Since(began); d > 2*time.Second {
		t.Errorf("the write and the reading took %v", d)
	}
	must(t, <-ended)
	s.staysOnTheDocuments()
}

// The move does not begin while a rehearsal runs, nor a rehearsal while the move
// runs: they share the lock of the store.
func TestTheMoveAndARehearsalExcludeEachOther(t *testing.T) {
	waits := `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE locktype = 'advisory' AND NOT granted
		AND database = (SELECT oid FROM pg_database WHERE datname = current_database()))`
	const lock = `(hashtextextended('organizations store ' || current_schema(), 0))`
	for name, c := range map[string]struct {
		hold string
		run  func(s *stage, ctx context.Context)
	}{
		"a move":      {`SELECT pg_advisory_xact_lock_shared` + lock, func(s *stage, ctx context.Context) { _ = s.move().Run(ctx) }},
		"a rehearsal": {`SELECT pg_advisory_xact_lock` + lock, func(s *stage, ctx context.Context) { s.rehearse(ctx) }},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStage(t)
			s.organization("org-1", 1)
			s.tables()
			other, err := s.db.Begin()
			must(t, err)
			defer func() { _ = other.Rollback() }()
			_, err = other.Exec(c.hold)
			must(t, err)
			var wg sync.WaitGroup
			wg.Go(func() { c.run(s, context.Background()) })
			s.waitFor(name+" waits for the other", waits, 8*time.Second)
			// Nothing of the old store is held while it waits.
			must(t, s.store.AddMember(t.Context(), &store.Member{TenantID: "org-1", UserID: "meanwhile"}))
			must(t, other.Rollback())
			wg.Wait()
		})
	}
}

// A connection that is taken out of the configuration after the move ends the
// start and names the value. Before the move it is no fault.
func TestATakenOutConnectionEndsTheStart(t *testing.T) {
	s := newStage(t)
	without := s.move()
	without.Tables = nil
	must(t, without.Run(t.Context())) // also where the document database is empty
	s.organization("org-1", 1)
	must(t, without.Run(t.Context()))
	must(t, s.move().Run(t.Context()))
	err := without.Run(t.Context())
	if !errors.Is(err, store.ErrTakenOut) || !strings.Contains(err.Error(), "orgPostgres.externalHost") {
		t.Errorf("the start says %v", err)
	}
}

// A database that does not answer is no answer, before and after the move. One
// that answers late is waited for.
func TestADatabaseThatDoesNotAnswerEndsTheStart(t *testing.T) {
	s := newStage(t)
	s.organization("org-1", 1)
	nobody := func() (*sql.DB, error) {
		return sql.Open("postgres", "postgres://x:x@127.0.0.1:1/x?sslmode=disable")
	}
	silent, err := net.Listen("tcp", "127.0.0.1:0") // takes connections and says nothing
	must(t, err)
	defer func() { _ = silent.Close() }()
	quiet, err := mongo.Connect(options.Client().ApplyURI("mongodb://" + silent.Addr().String()))
	must(t, err)
	defer func() { _ = quiet.Disconnect(context.Background()) }()
	hears := func() (*sql.DB, error) {
		return sql.Open("postgres", "postgres://x:x@"+silent.Addr().String()+"/x?sslmode=disable&connect_timeout=1")
	}
	var waiting sync.WaitGroup
	for name, change := range map[string]func(m *store.Move){
		"no tables":                  func(m *store.Move) { m.Tables = nobody },
		"no old tables":              func(m *store.Move) { m.Documents = nobody },
		"no old tables, turned off":  func(m *store.Move) { m.Documents, m.Begin = nobody, false },
		"no old tables, taken out":   func(m *store.Move) { m.Documents, m.Tables = nobody, nil },
		"silent tables":              func(m *store.Move) { m.Tables = hears },
		"silent old tables":          func(m *store.Move) { m.Documents = hears },
		"a silent document database": func(m *store.Move) { m.Client = quiet },
	} {
		m := s.move()
		change(&m)
		waiting.Go(func() {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			if err := m.Run(ctx); err == nil {
				t.Errorf("%s: the service would start", name)
			}
		})
	}
	waiting.Wait()
	s.staysOnTheDocuments()

	asked := map[string]int{}
	late := func(name string, open func() (*sql.DB, error)) func() (*sql.DB, error) {
		return func() (*sql.DB, error) {
			if asked[name]++; asked[name] <= 3 {
				return nobody()
			}
			return open()
		}
	}
	m := s.move()
	m.Tables, m.Documents = late("tables", s.open), late("documents", behind)
	must(t, m.Run(t.Context()))
	s.inTables()

	// The tables are the store now: that the old database is gone holds nothing
	// back, and that the new one is gone ends the start as before.
	m = s.move()
	m.Documents = nobody
	must(t, m.Run(t.Context()))
	m.Tables = nobody
	if m.Run(t.Context()) == nil {
		t.Error("after the move the service would start without its store")
	}
}

// A person with two rows in one Organization keeps one: the owner's, otherwise
// the newest. The move reads the rows in the order of their ids, which says
// nothing about their age.
func TestTwoRowsOfAPersonBecomeTheOwnersOrTheNewest(t *testing.T) {
	type rows struct {
		roles []string // the oldest first
		keeps int
	}
	for i, c := range slices.Repeat([]rows{
		{[]string{"viewer", "admin"}, 1},
		{[]string{"admin", "viewer"}, 1},
		{[]string{"admin", "owner"}, 1},
		{[]string{"owner", "admin"}, 0},
		{[]string{"member", "viewer"}, 1},
		{[]string{"admin", "viewer", "member"}, 2},
		{[]string{"viewer", "owner", "admin"}, 1},
		{[]string{"viewer", "admin", "owner"}, 2},
	}, 2) {
		newestRead := i >= 8 // the newest has the first id
		place := func(i int) int {
			if newestRead {
				return len(c.roles) - 1 - i
			}
			return i
		}
		for _, apart := range []int{0, 600} { // in one batch, and in two
			if apart > 0 && len(c.roles) < 3 {
				continue // three rows replace the kept one and keep it
			}
			t.Run(fmt.Sprintf("%s, newest read first %v, %d apart", strings.Join(c.roles, " "), newestRead, apart), func(t *testing.T) {
				var log bytes.Buffer
				old := slog.Default()
				slog.SetDefault(slog.New(slog.NewJSONHandler(&log, nil)))
				defer slog.SetDefault(old)
				s := newStage(t)
				s.organization("org-1", 0)
				s.organization("org-2", 1)
				row := func(id, user, role string, at int) bson.D {
					return bson.D{{Key: "_id", Value: id}, {Key: "tenant_id", Value: "org-1"}, {Key: "user_id", Value: user},
						{Key: "email", Value: id + "@example.com"}, {Key: "role", Value: role}, {Key: "joined_at", Value: bson.DateTime(1000 + at)}}
				}
				for i, role := range c.roles {
					s.insert("members", row(fmt.Sprintf("%d-same", place(i)), "same", role, i))
					var between []any
					for j := range apart {
						between = append(between, row(fmt.Sprintf("%d-z-%d", place(i), j), fmt.Sprintf("other-%d-%d", i, j), "member", 0))
					}
					if between != nil {
						_, err := s.docs.Collection("members").InsertMany(t.Context(), between)
						must(t, err)
					}
				}
				report := s.rehearse(t.Context())
				isResult(t, report, store.RehearsalWouldSucceed)
				if merged := int64(len(c.roles) - 1); report.Members.Merged != merged || report.Members.Failed != 0 {
					t.Errorf("the sums are %+v, want %d merged", report.Members, merged)
				}
				must(t, s.move().Run(t.Context()))
				now := s.inTables()
				members, err := now.ListMembers(t.Context(), "org-1")
				must(t, err)
				var of []store.Member
				for _, m := range members {
					if m.UserID == "same" {
						of = append(of, m)
					}
				}
				id := fmt.Sprintf("%d-same", place(c.keeps))
				if len(of) != 1 || of[0].ID != id || of[0].Role != c.roles[c.keeps] || of[0].Email != id+"@example.com" ||
					of[0].JoinedAt.UnixMilli() != int64(1000+c.keeps) {
					t.Errorf("the rows are %+v, want the one of %s whole", of, id)
				}
				if !strings.Contains(log.String(), "second_row_of_a_person") || !strings.Contains(log.String(), `"merged":`) {
					t.Errorf("the log does not count the merge: %s", log.String())
				}
				must(t, now.RemoveMemberByID(t.Context(), "org-1", id))
				if role, err := now.GetMemberRole(t.Context(), "org-1", "same"); err != nil || role != "" {
					t.Errorf("after the removal the person is %q, %v", role, err)
				}
			})
		}
	}
}

// The documents of an Organization that ends after the move are erased as well,
// and no others. Nothing is erased while the documents are the store.
func TestTheOldDocumentsOfAnEndedOrganizationAreErased(t *testing.T) {
	s := newStage(t)
	for _, id := range []string{"stays", "deleted", "gone"} {
		s.organization(id, 2)
	}
	s.insert("members", bson.D{{Key: "_id", Value: "orphan"}, {Key: "tenant_id", Value: "nobody"}, {Key: "user_id", Value: "u"},
		{Key: "role", Value: "member"}, {Key: "joined_at", Value: bson.DateTime(1)}})
	old := store.OldDocuments{Name: s.name, Tables: s.open, Documents: behind}
	erase := func(organizations, members int64) {
		t.Helper()
		got, err := old.Erase(t.Context())
		must(t, err)
		if got != (store.Erased{Organizations: organizations, Members: members}) {
			t.Errorf("erased %+v, want %d organizations and %d members", got, organizations, members)
		}
	}
	before := s.documents()
	erase(0, 0)
	s.tables()
	erase(0, 0)
	if !reflect.DeepEqual(s.documents(), before) {
		t.Fatal("documents are gone while they are the store")
	}

	must(t, s.move().Run(t.Context()))
	erase(0, 1) // the orphan, which was not copied
	s.run(`UPDATE organizations SET status = 'deleted' WHERE id = 'deleted'`)
	s.run(`DELETE FROM organization_members WHERE organization_id = 'gone'`)
	s.run(`DELETE FROM organizations WHERE id = 'gone'`)
	must(t, s.inTables().RemoveMemberByID(t.Context(), "stays", s.memberID("stays", "user-1")))
	erase(2, 3+1) // the members of the one that is gone, and the one who was removed
	erase(0, 0)
	if err := s.docs.Collection("tenants").FindOne(t.Context(), bson.D{{Key: "_id", Value: "stays"}}).Err(); err != nil {
		t.Errorf("the document of the Organization that stands: %v", err)
	}
	if _, err := s.docs.Collection("tenants").DeleteMany(t.Context(), bson.D{}); !store.SaysMoved(err) {
		t.Errorf("after the cleanup a write is answered with %v", err)
	}
}

// A refusal that is missing after the move is put back by the next start.
func TestAMissingRefusalIsPutBack(t *testing.T) {
	s := newStage(t)
	s.organization("org-1", 1)
	must(t, s.move().Run(t.Context()))
	s.refusalsOff()
	must(t, s.move().Run(t.Context()))
	if n := s.refusals(); n != 2 {
		t.Errorf("%d old tables refuse writes, want both", n)
	}
}
