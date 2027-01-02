package recordoverlap

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/openova-io/openova/core/services/shared/boot"
	"github.com/openova-io/openova/core/services/tenant/store"
	"github.com/openova-io/openova/core/services/tenant/store/storetest"
)

// stage is an installation for one rehearsal: the documents and the database
// that they would move into.
type stage struct {
	t       *testing.T
	name    string // of the document database
	docs    *mongo.Database
	store   store.Organizations
	written *store.Store // the same documents, for a record with an id of the test
	address string       // of the new database
	db      *sql.DB
}

func newStage(t *testing.T) *stage {
	t.Helper()
	name := newDatabase(t)
	address := storetest.Database(t)
	written := store.New(client, name)
	return &stage{t: t, name: name, docs: client.Database(name), written: written, store: written.Organizations(&sentTypes{}),
		address: address, db: storetest.Pool(t, address)}
}

func (s *stage) open() (*sql.DB, error) { return sql.Open("postgres", s.address) }

func (s *stage) rehearse(ctx context.Context) store.RehearsalReport {
	r := store.NewRehearsal(client, s.name, s.open)
	r.Run(ctx)
	return r.Report()
}

// organization creates one with its owner, and with members beside.
func (s *stage) organization(id string, members int) {
	s.t.Helper()
	ctx := context.Background()
	must(s.t, s.written.CreateTenant(ctx, &store.Tenant{ID: id, Slug: id, Name: "Name of " + id, OwnerID: "owner-" + id,
		OwnerEmail: id + "@example.com", Status: "active"}))
	must(s.t, s.written.AddMember(ctx, &store.Member{TenantID: id, UserID: "owner-" + id, Role: store.RoleOwner}))
	for i := range members {
		must(s.t, s.store.AddMember(ctx, &store.Member{TenantID: id, UserID: fmt.Sprintf("user-%d", i),
			Email: fmt.Sprintf("user-%d@example.com", i), Role: "member"}))
	}
}

// tables makes the tables beforehand, so that a fault can be planted in them.
func (s *stage) tables() {
	s.t.Helper()
	must(s.t, store.NewTables(s.db).CreateSchema(context.Background()))
}

func (s *stage) run(statement string) {
	s.t.Helper()
	_, err := s.db.Exec(statement)
	must(s.t, err)
}

// onInsertOf plants a trigger in front of every insert into the table.
func (s *stage) onInsertOf(table, body string) {
	s.t.Helper()
	s.tables()
	s.run(`CREATE FUNCTION plant_` + table + `() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN ` + body + ` END $$`)
	s.run(`CREATE TRIGGER planted BEFORE INSERT ON ` + table + ` FOR EACH ROW EXECUTE FUNCTION plant_` + table + `()`)
}

func (s *stage) number(query string) int {
	s.t.Helper()
	var n int
	must(s.t, s.db.QueryRow(query).Scan(&n))
	return n
}

const relations = `SELECT count(*) FROM pg_class WHERE relnamespace = current_schema()::regnamespace`

// nothingLeft fails when a rehearsal left a row behind.
func (s *stage) nothingLeft() {
	s.t.Helper()
	if s.number(relations) == 0 {
		return
	}
	for _, table := range []string{"organizations", "organization_members", "organizations_moved", "event_outbox"} {
		if n := s.number(`SELECT count(*) FROM ` + table); n != 0 {
			s.t.Errorf("%d rows are left in %s", n, table)
		}
	}
}

// documents are all documents as they are.
func (s *stage) documents() map[string]string {
	s.t.Helper()
	all := map[string]string{}
	for _, name := range []string{"tenants", "members"} {
		cursor, err := s.docs.Collection(name).Find(context.Background(), bson.D{})
		must(s.t, err)
		var docs []bson.Raw
		must(s.t, cursor.All(context.Background(), &docs))
		for _, doc := range docs {
			all[name+" "+doc.Lookup("_id").String()] = doc.String()
		}
	}
	return all
}

func (s *stage) insert(collection string, doc bson.D) {
	s.t.Helper()
	_, err := s.docs.Collection(collection).InsertOne(context.Background(), doc)
	must(s.t, err)
}

func (s *stage) change(collection, id string, update bson.D) {
	s.t.Helper()
	changed, err := s.docs.Collection(collection).UpdateOne(context.Background(), bson.D{{Key: "_id", Value: id}}, update)
	must(s.t, err)
	if changed.MatchedCount != 1 {
		s.t.Fatalf("no document %s in %s", id, collection)
	}
}

// memberID is the id of a member.
func (s *stage) memberID(organization, user string) string {
	s.t.Helper()
	members, err := s.store.ListMembers(context.Background(), organization)
	must(s.t, err)
	for _, m := range members {
		if m.UserID == user {
			return m.ID
		}
	}
	s.t.Fatalf("%s has no member %s", organization, user)
	return ""
}

func isResult(t *testing.T, r store.RehearsalReport, want string) {
	t.Helper()
	if r.Result != want || r.EndedAt == nil || r.StartedAt == nil {
		said, _ := json.Marshal(r)
		t.Fatalf("the report is %s, want %s and its times", said, want)
	}
	for name, sums := range map[string]store.MoveSums{"organizations": r.Organizations, "members": r.Members} {
		if sums.Read != sums.Copied+sums.LeftOut+sums.Merged+sums.Failed && want != store.RehearsalNotFinished {
			t.Errorf("the sums of the %s do not add up: %+v", name, sums)
		}
	}
}

func finding(r store.RehearsalReport, kind, table string) *store.MoveFinding {
	for _, f := range r.Findings {
		if f.Kind == kind && f.Table == table {
			return &f
		}
	}
	return nil
}

// The team moves whole: invitations that wait, also two of one address as an
// older record may hold them, and one that its person has taken. A person who
// already is in an Organization takes no second row of it, which the move would
// have to merge.
func TestTheInvitationsMove(t *testing.T) {
	s := newStage(t)
	s.organization("org-1", 1)
	var ids []string
	for range 2 {
		m := &store.Member{TenantID: "org-1", Email: "invited@example.com", Role: "member"}
		must(t, s.store.AddMember(t.Context(), m))
		ids = append(ids, m.ID)
	}
	s.organization("org-2", 0)
	taken := &store.Member{TenantID: "org-2", Email: "invited@example.com", Role: "admin"}
	must(t, s.store.AddMember(t.Context(), taken))
	must(t, s.store.BindInvitation(t.Context(), "org-2", taken.ID, "user-9"))
	for _, id := range ids { // the sign-in of somebody who is in org-1 already
		must(t, s.store.BindInvitation(t.Context(), "org-1", id, "user-0"))
	}
	before := s.documents()
	report := s.rehearse(t.Context())
	isResult(t, report, store.RehearsalWouldSucceed)
	if report.Members != (store.MoveSums{Read: 6, Copied: 6}) || len(report.Findings) != 0 {
		t.Errorf("the members are %+v, the findings %+v", report.Members, report.Findings)
	}
	s.nothingLeft()
	if after := s.documents(); !reflect.DeepEqual(after, before) {
		t.Errorf("the rehearsal changed the documents: %v, were %v", after, before)
	}
}

func TestARehearsalCopiesEverythingAndLeavesNothing(t *testing.T) {
	s := newStage(t)
	for i := range 120 { // more than one batch of each
		s.organization(fmt.Sprintf("org-%d", i), 2)
	}
	// What an older or a later release may have written.
	s.change("tenants", "org-1", bson.D{{Key: "$set", Value: bson.D{
		{Key: "launch_run", Value: ""},
		{Key: "of_a_later_release", Value: bson.D{{Key: "z", Value: int32(1)}, {Key: "a", Value: bson.A{int64(7), 1.5, nil, true,
			bson.D{{Key: "y", Value: "ü\"'\\{},"}, {Key: "b", Value: bson.NewObjectID()}}}}}},
	}}})
	s.change("tenants", "org-2", bson.D{{Key: "$set", Value: bson.D{{Key: "launch_run", Value: "1893456000000"}}}})
	s.change("members", s.memberID("org-3", "user-1"), bson.D{{Key: "$unset", Value: bson.D{{Key: "email", Value: ""}}}})
	before := s.documents()

	for _, made := range []bool{false, true} {
		if made {
			s.tables()
		}
		report := s.rehearse(t.Context())
		isResult(t, report, store.RehearsalWouldSucceed)
		if report.Organizations != (store.MoveSums{Read: 120, Copied: 120}) || report.Members != (store.MoveSums{Read: 360, Copied: 360}) {
			t.Errorf("the sums are %+v and %+v", report.Organizations, report.Members)
		}
		if len(report.Findings) != 0 || report.DurationSeconds <= 0 {
			t.Errorf("findings %+v, %v seconds", report.Findings, report.DurationSeconds)
		}
		if report.StoreInUse != store.StoreDocuments || report.StoreMarked != store.StoreDocuments {
			t.Errorf("in use %q, marked %q", report.StoreInUse, report.StoreMarked)
		}
		s.nothingLeft()
		if n := s.number(relations); !made && n != 0 {
			t.Errorf("the rehearsal left %d tables and indexes", n)
		}
	}
	if !reflect.DeepEqual(s.documents(), before) {
		t.Error("the rehearsal changed a document")
	}
}

// Each fault is planted alone into an installation that would move without it.
// Every one of them is named with its ids, and the copy goes on to its end.
func TestEveryPlantedDifferenceIsInTheReport(t *testing.T) {
	var log bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&log, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	const orgs, members = "organizations", "organization_members"
	// member is a document of a member as an old release may have left it.
	member := func(id string, fields ...bson.E) bson.D {
		return append(bson.D{{Key: "_id", Value: id}, {Key: "user_id", Value: "user-0"}, {Key: "email", Value: "user-0@example.com"},
			{Key: "role", Value: "viewer"}, {Key: "joined_at", Value: bson.DateTime(1)}}, fields...)
	}
	for name, c := range map[string]struct {
		plant       func(s *stage) store.MoveRecord // what is to be found
		kind, table string
		goesOn      bool // the move would not stop
	}{
		"an organization comes back changed": {func(s *stage) store.MoveRecord {
			s.onInsertOf(orgs, `IF NEW.id = 'org-1' THEN NEW.slug := 'else'; END IF; RETURN NEW;`)
			return store.MoveRecord{ID: "org-1", Fields: []string{"slug"}}
		}, "different", orgs, false},
		"a field inside its data comes back changed": {func(s *stage) store.MoveRecord {
			s.onInsertOf(orgs, `IF NEW.id = 'org-1' THEN NEW.data := jsonb_set(NEW.data, '{name}', '"else"'); END IF; RETURN NEW;`)
			return store.MoveRecord{ID: "org-1", Fields: []string{"name"}}
		}, "different", orgs, false},
		"an organization is lost": {func(s *stage) store.MoveRecord {
			s.onInsertOf(orgs, `IF NEW.id = 'org-1' THEN RETURN NULL; END IF; RETURN NEW;`)
			return store.MoveRecord{ID: "org-1"}
		}, "lost", orgs, false},
		"a row nobody wrote": {func(s *stage) store.MoveRecord {
			s.onInsertOf(orgs, `IF NEW.id = 'org-1' THEN INSERT INTO organizations (id, slug, owner_id, status, created_at, updated_at, data)
				VALUES ('more', 'more', 'o', 'deleted', now(), now(), '{}'); END IF; RETURN NEW;`)
			return store.MoveRecord{}
		}, "rows_too_many", orgs, false},
		"a field of an organization is no text": {func(s *stage) store.MoveRecord {
			s.change("tenants", "org-1", bson.D{{Key: "$set", Value: bson.D{{Key: "slug", Value: int32(7)}}}})
			return store.MoveRecord{ID: "org-1", Fields: []string{"slug"}}
		}, "refused", orgs, false},
		"a mark of a launch is no number": {func(s *stage) store.MoveRecord {
			s.change("tenants", "org-1", bson.D{{Key: "$set", Value: bson.D{{Key: "launch_run", Value: "who@example.com"}}}})
			return store.MoveRecord{ID: "org-1", Fields: []string{"launch_run"}}
		}, "refused", orgs, false},
		"the database refuses one organization": {func(s *stage) store.MoveRecord {
			s.tables()
			s.run(`ALTER TABLE organizations ADD CONSTRAINT planted CHECK (slug <> 'org-1')`)
			return store.MoveRecord{ID: "org-1"}
		}, "refused", orgs, false},
		"its members cannot follow": {func(s *stage) store.MoveRecord {
			s.change("tenants", "org-1", bson.D{{Key: "$unset", Value: bson.D{{Key: "created_at", Value: ""}}}})
			return store.MoveRecord{ID: s.memberID("org-1", "user-0"), Organization: "org-1"}
		}, "organization_not_copied", members, false},

		"a member comes back changed": {func(s *stage) store.MoveRecord {
			s.onInsertOf(members, `IF NEW.organization_id = 'org-1' AND NEW.user_id = 'user-0' THEN NEW.email := 'else@example.com';
				NEW.role := 'viewer'; END IF; RETURN NEW;`)
			return store.MoveRecord{ID: s.memberID("org-1", "user-0"), Organization: "org-1", Fields: []string{"email", "role"}}
		}, "different", members, false},
		"a member is lost": {func(s *stage) store.MoveRecord {
			s.onInsertOf(members, `IF NEW.organization_id = 'org-1' AND NEW.user_id = 'user-0' THEN RETURN NULL; END IF; RETURN NEW;`)
			return store.MoveRecord{ID: s.memberID("org-1", "user-0"), Organization: "org-1"}
		}, "lost", members, false},
		"a member has a field without a column": {func(s *stage) store.MoveRecord {
			id := s.memberID("org-1", "user-0")
			s.change("members", id, bson.D{{Key: "$set", Value: bson.D{{Key: "nickname", Value: "who@example.com"}}}})
			return store.MoveRecord{ID: id, Organization: "org-1", Fields: []string{"nickname"}}
		}, "refused", members, false},
		"a member without a time": {func(s *stage) store.MoveRecord {
			id := s.memberID("org-1", "user-0")
			s.change("members", id, bson.D{{Key: "$unset", Value: bson.D{{Key: "joined_at", Value: ""}}}})
			return store.MoveRecord{ID: id, Organization: "org-1", Fields: []string{"joined_at"}}
		}, "refused", members, false},
		"the same person twice": {func(s *stage) store.MoveRecord {
			there := s.memberID("org-1", "user-0") // asked before the person has two rows
			s.insert("members", member("second", bson.E{Key: "tenant_id", Value: "org-1"}))
			return store.MoveRecord{ID: "second", Organization: "org-1", Other: there}
		}, "second_row_of_a_person", members, true},

		"a member of an organization that is gone": {func(s *stage) store.MoveRecord {
			s.insert("members", member("orphan", bson.E{Key: "tenant_id", Value: "gone"}))
			return store.MoveRecord{ID: "orphan", Organization: "gone"}
		}, "without_organization", members, true},
		"a member that names no organization": {func(s *stage) store.MoveRecord {
			s.insert("members", member("orphan"))
			return store.MoveRecord{ID: "orphan"}
		}, "without_organization", members, true},
		"an address in the place of an id": {func(s *stage) store.MoveRecord {
			s.insert("members", member("who@example.com", bson.E{Key: "tenant_id", Value: "no such@example.com"}))
			return store.MoveRecord{ID: "(not shown)", Organization: "(not shown)"}
		}, "without_organization", members, true},
		"an organization without its owner": {func(s *stage) store.MoveRecord {
			_, err := s.docs.Collection("members").DeleteOne(context.Background(), bson.D{{Key: "_id", Value: s.memberID("org-1", "owner-org-1")}})
			must(s.t, err)
			return store.MoveRecord{Organization: "org-1"}
		}, "owner_added", members, true},
		"its creator has another role": {func(s *stage) store.MoveRecord {
			id := s.memberID("org-1", "owner-org-1")
			s.change("members", id, bson.D{{Key: "$set", Value: bson.D{{Key: "role", Value: "viewer"}}}})
			return store.MoveRecord{Organization: "org-1", Other: id}
		}, "owner_has_another_role", members, true},
	} {
		t.Run(name, func(t *testing.T) {
			log.Reset()
			s := newStage(t)
			for i := range 3 {
				s.organization(fmt.Sprintf("org-%d", i), 2)
			}
			want := c.plant(s)
			before := s.documents()

			report := s.rehearse(t.Context())
			result := store.RehearsalWouldFail
			if c.goesOn {
				result = store.RehearsalWouldSucceed
			}
			isResult(t, report, result)
			f := finding(report, c.kind, c.table)
			if f == nil {
				t.Fatalf("no finding %s in %s: %+v", c.kind, c.table, report.Findings)
			}
			if f.StopsTheMove == c.goesOn || f.Means == "" || f.Count < 1 {
				t.Errorf("the finding is %+v", f)
			}
			if c.kind != "rows_too_many" && !slices.ContainsFunc(f.Records, func(r store.MoveRecord) bool { return reflect.DeepEqual(r, want) }) {
				t.Errorf("the records are %+v, want %+v among them", f.Records, want)
			}
			if c.kind == "without_organization" && (report.Members.LeftOut != 1 || report.Members.Failed != 0) {
				t.Errorf("the sums of the members are %+v, want 1 left out", report.Members)
			}
			if c.kind == "owner_added" && report.Members.Added != 1 {
				t.Errorf("%d owners added", report.Members.Added)
			}
			if report.Organizations.Read != 3 || report.Members.Read < 8 {
				t.Errorf("the copy stopped at the finding: %+v, %+v", report.Organizations, report.Members)
			}
			s.nothingLeft()
			if !reflect.DeepEqual(s.documents(), before) {
				t.Error("the rehearsal repaired a document")
			}
			said, err := json.Marshal(report)
			must(t, err)
			for where, text := range map[string]string{"report": string(said), "log": log.String()} {
				if strings.Contains(text, "@") || strings.Contains(text, "Name of") || !strings.Contains(text, c.kind) {
					t.Errorf("the %s is %s", where, text)
				}
			}
		})
	}
}

// Many findings of one kind are counted in full and named up to a limit.
func TestManyFindingsAreCountedAndNotAllNamed(t *testing.T) {
	s := newStage(t)
	s.organization("org-1", 0)
	docs := make([]any, 250)
	for i := range docs {
		docs[i] = bson.D{{Key: "_id", Value: fmt.Sprintf("orphan-%d", i)}, {Key: "tenant_id", Value: "gone"}, {Key: "user_id", Value: "u"},
			{Key: "role", Value: "member"}, {Key: "joined_at", Value: bson.DateTime(1)}}
	}
	_, err := s.docs.Collection("members").InsertMany(t.Context(), docs)
	must(t, err)
	report := s.rehearse(t.Context())
	isResult(t, report, store.RehearsalWouldSucceed)
	if f := finding(report, "without_organization", "organization_members"); f == nil || f.Count != 250 || len(f.Records) != 100 {
		t.Errorf("the findings are %+v", report.Findings)
	}
}

func TestTheMarkerIsReadAndRowsWithoutItAreNoticed(t *testing.T) {
	s := newStage(t)
	s.organization("org-1", 1)
	s.tables()
	s.run(`INSERT INTO organizations (id, slug, owner_id, status, created_at, updated_at, data)
		VALUES ('there', 'there', 'o', 'active', now(), now(), '{}')`)
	report := s.rehearse(t.Context())
	isResult(t, report, store.RehearsalWouldFail)
	if report.Reason == "" || report.Organizations.Read != 0 {
		t.Errorf("the report is %+v", report)
	}

	s.run(`INSERT INTO organizations_moved (moved_at) VALUES (now())`)
	report = s.rehearse(t.Context())
	isResult(t, report, store.RehearsalNotRun)
	if report.StoreMarked != store.StoreTables || report.StoreInUse != store.StoreDocuments || report.Organizations.Read != 0 {
		t.Errorf("the report is %+v", report)
	}
	if n := s.number(`SELECT count(*) FROM organizations`); n != 1 {
		t.Errorf("%d organizations in the tables that are in use", n)
	}
}

// Two processes of the service can start at the same moment.
func TestRehearsalsAtOnceAllComeToTheirEnd(t *testing.T) {
	s := newStage(t)
	for i := range 20 {
		s.organization(fmt.Sprintf("org-%d", i), 3)
	}
	for range 10 {
		reports := make([]store.RehearsalReport, 3)
		var runs []func()
		for i := range reports {
			runs = append(runs, func() { reports[i] = s.rehearse(context.Background()) })
		}
		atOnce(runs...)
		for _, report := range reports {
			isResult(t, report, store.RehearsalWouldSucceed)
			if report.Organizations.Copied != 20 || report.Members.Copied != 80 {
				t.Errorf("the sums are %+v and %+v", report.Organizations, report.Members)
			}
		}
		s.nothingLeft()
	}
}

// An Organization that is created between the two reads is no difference.
func TestAChangeDuringTheRehearsalIsNoDifference(t *testing.T) {
	s := newStage(t)
	s.organization("org-1", 1)
	once := sync.OnceFunc(func() { s.organization("org-new", 2) })
	ctx := context.WithValue(t.Context(), onRead{}, func(_ context.Context, command bson.Raw) {
		if from, _ := command.Lookup("find").StringValueOK(); from == "members" {
			once()
		}
	})
	report := s.rehearse(ctx)
	isResult(t, report, store.RehearsalWouldSucceed)
	if f := finding(report, "came_while_it_ran", "organization_members"); f == nil || f.Count != 3 {
		t.Errorf("the findings are %+v", report.Findings)
	}
}

// waitFor waits until the query, a boolean, is true.
func (s *stage) waitFor(what, query string, limit time.Duration) {
	s.t.Helper()
	for end := time.Now().Add(limit); ; time.Sleep(20 * time.Millisecond) {
		var yes bool
		must(s.t, s.db.QueryRow(query).Scan(&yes))
		if yes {
			return
		}
		if time.Now().After(end) {
			s.t.Fatalf("after %s still not: %s", limit, what)
		}
	}
}

// stands is true while a rehearsal stands in the middle (stuck).
const stands = `EXISTS (SELECT 1 FROM pg_locks l JOIN pg_stat_activity a USING (pid) WHERE a.wait_event = 'PgSleep'
	AND l.relation = 'organization_members'::regclass)`

// The second one waits for its turn before it writes: two that wrote the same
// ids would wait for each other's rows, and end after the time for a row.
func TestASecondRehearsalWaitsForItsTurn(t *testing.T) {
	s := newStage(t)
	s.organization("org-1", 2)
	s.stuck()
	ctx, cancel := context.WithCancel(context.Background())
	var both sync.WaitGroup
	defer both.Wait()
	defer cancel()
	both.Go(func() { s.rehearse(ctx) })
	s.waitFor("the first stands", `SELECT `+stands, 30*time.Second)
	both.Go(func() { s.rehearse(ctx) })
	s.waitFor("the second waits for its turn", `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE locktype = 'advisory' AND NOT granted
		AND database = (SELECT oid FROM pg_database WHERE datname = current_database()))`, 4*time.Second)
}

// stuck makes every rehearsal stand in the middle: the organizations are
// written and the members are not.
func (s *stage) stuck() {
	s.t.Helper()
	s.onInsertOf("organization_members", `PERFORM pg_sleep(50); RETURN NEW;`)
}

// A rehearsal that stands holds nothing back: the service changes its records
// meanwhile. At the end of its time it is over and leaves nothing.
func TestTheServiceGoesOnBesideARehearsalThatStands(t *testing.T) {
	s := newStage(t)
	s.organization("org-1", 1)
	s.stuck()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r := store.NewRehearsal(client, s.name, s.open)
	over := make(chan struct{})
	go func() { defer close(over); r.Run(ctx) }()
	s.waitFor("the rehearsal stands", `SELECT `+stands, 20*time.Second)
	if report := r.Report(); report.Result != store.RehearsalRunning {
		t.Errorf("meanwhile the report is %+v", report)
	}

	began := time.Now()
	s.organization("org-2", 3)
	must(t, s.store.RemoveMemberByID(t.Context(), "org-1", s.memberID("org-1", "user-0")))
	if _, _, err := s.store.DeleteMembersByTenant(t.Context(), "org-2"); err != nil {
		t.Error(err)
	}
	if took := time.Since(began); took > 10*time.Second {
		t.Errorf("the changes of the service took %s beside the rehearsal", took)
	}

	cancel()
	select {
	case <-over:
	case <-time.After(20 * time.Second):
		t.Fatal("the rehearsal goes on after its time")
	}
	isResult(t, r.Report(), store.RehearsalNotFinished)
	s.waitFor("its transaction is over", `SELECT NOT `+stands, 20*time.Second)
	s.nothingLeft()
}

// Documents that do not answer end with the time of the rehearsal too.
func TestDocumentsThatDoNotAnswerEndTheRehearsal(t *testing.T) {
	s := newStage(t)
	silent, err := net.Listen("tcp", "127.0.0.1:0") // takes connections and says nothing
	must(t, err)
	defer func() { _ = silent.Close() }()
	c, err := mongo.Connect(options.Client().ApplyURI("mongodb://" + silent.Addr().String()))
	must(t, err)
	defer func() { _ = c.Disconnect(context.Background()) }()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	r := store.NewRehearsal(c, s.name, s.open)
	began := time.Now()
	r.Run(ctx)
	isResult(t, r.Report(), store.RehearsalNotFinished)
	if took := time.Since(began); took > 20*time.Second {
		t.Errorf("it took %s", took)
	}
	s.nothingLeft()
}

// childVariable makes this program a process that only rehearses or moves
// (TestMain).
const childVariable = "RECORD_OVERLAP_REHEARSE"

type childOrder struct{ Does, URI, Name, Address string }

type childAnswer struct {
	Report store.RehearsalReport
	Heap   uint64 // the most that was in use at a time
}

func asAProcess(order string) int {
	var o childOrder
	if err := json.Unmarshal([]byte(order), &o); err != nil {
		fmt.Println(err)
		return 1
	}
	c, err := mongo.Connect(options.Client().ApplyURI(o.URI))
	if err != nil {
		fmt.Println(err)
		return 1
	}
	if o.Does == "move" {
		if err := (store.Move{Client: c, Name: o.Name, Tables: func() (*sql.DB, error) { return sql.Open("postgres", o.Address) },
			Documents: behind, Begin: true, Wait: boot.DefaultWait}).Run(context.Background()); err != nil {
			fmt.Println(err)
			return 1
		}
		return 0
	}
	r := store.NewRehearsal(c, o.Name, func() (*sql.DB, error) { return sql.Open("postgres", o.Address) })
	over := make(chan struct{})
	go func() { defer close(over); r.Run(context.Background()) }()
	var most uint64
	for done := false; !done; {
		select {
		case <-over:
			done = true
		case <-time.After(20 * time.Millisecond):
		}
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		most = max(most, m.HeapAlloc)
	}
	if err := json.NewEncoder(os.Stdout).Encode(childAnswer{r.Report(), most}); err != nil {
		return 1
	}
	return 0
}

func (s *stage) child() *exec.Cmd { return s.childThat("rehearse") }

func (s *stage) childThat(does string) *exec.Cmd {
	s.t.Helper()
	order, err := json.Marshal(childOrder{does, documentsURI, s.name, s.address})
	must(s.t, err)
	self, err := os.Executable()
	must(s.t, err)
	cmd := exec.Command(self) // #nosec G204 -- this test program itself
	cmd.Env = append(os.Environ(), childVariable+"="+string(order))
	cmd.Stderr = os.Stderr
	return cmd
}

// A process that is killed in the middle leaves no row and no lock.
func TestAKilledRehearsalLeavesNoRowAndNoLock(t *testing.T) {
	s := newStage(t)
	s.organization("org-1", 2)
	s.stuck()
	cmd := s.child()
	must(t, cmd.Start())
	s.waitFor("the rehearsal stands", `SELECT `+stands, 30*time.Second)
	must(t, cmd.Process.Kill())
	_ = cmd.Wait()
	killed := time.Now()
	// The statement would go on for 50 seconds; the server notices sooner that
	// nobody waits for it.
	s.waitFor("the lock is free", `SELECT NOT `+stands, 30*time.Second)
	t.Logf("the lock was free %s after the end of the process", time.Since(killed).Round(time.Millisecond))
	s.nothingLeft()
	s.run(`DROP TRIGGER planted ON organization_members`)
	isResult(t, s.rehearse(t.Context()), store.RehearsalWouldSucceed)
}

// The documents are not loaded all at once: a store of many times the size
// that the process may use is read through.
func TestALargeStoreIsReadInParts(t *testing.T) {
	s := newStage(t)
	const number, size = 24000, 4 << 10
	filler := strings.Repeat("x", size)
	for from := 0; from < number; from += 500 {
		docs := make([]any, 500)
		for i := range docs {
			id := fmt.Sprintf("org-%d", from+i)
			docs[i] = bson.D{{Key: "_id", Value: id}, {Key: "slug", Value: id}, {Key: "owner_id", Value: "o"}, {Key: "status", Value: "deleted"},
				{Key: "created_at", Value: bson.DateTime(1)}, {Key: "updated_at", Value: bson.DateTime(1)}, {Key: "name", Value: filler}}
		}
		_, err := s.docs.Collection("tenants").InsertMany(t.Context(), docs)
		must(t, err)
	}
	out, err := s.child().Output()
	must(t, err)
	var answer childAnswer
	must(t, json.Unmarshal(out, &answer))
	isResult(t, answer.Report, store.RehearsalWouldSucceed)
	if answer.Report.Organizations.Copied != number {
		t.Errorf("the sums are %+v", answer.Report.Organizations)
	}
	t.Logf("%d documents, %d MiB, in %.1f s with at most %d MiB of heap", number, number*size>>20,
		answer.Report.DurationSeconds, answer.Heap>>20)
	if limit := uint64(32 << 20); answer.Heap > limit {
		t.Errorf("the rehearsal held %d MiB at a time, want %d at most", answer.Heap>>20, limit>>20)
	}
	s.nothingLeft()
}
