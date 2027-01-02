package recordoverlap

import (
	"database/sql"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/services/shared/boot"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// endsWith closes what open opens when the test ends. A service on the tables
// keeps its connections as long as its process lives, and here every start
// shares the process, and the server's limit, with all later tests.
func endsWith(t *testing.T, open func() (*sql.DB, error)) func() (*sql.DB, error) {
	if open == nil {
		return nil
	}
	return func() (*sql.DB, error) {
		db, err := open()
		if err == nil {
			t.Cleanup(func() { _ = db.Close() })
		}
		return db, err
	}
}

func (s *stage) start(open func() (*sql.DB, error)) *store.InUse {
	s.t.Helper()
	u, err := store.ChooseStore(s.t.Context(), client, s.name, &sentTypes{}, endsWith(s.t, open), boot.Wait{})
	must(s.t, err)
	return u
}

// order lets the store in use take an Organization, and says where it lies.
func (s *stage) order(u *store.InUse, slug string) (inDocuments, inTables bool) {
	s.t.Helper()
	o := &store.Tenant{Slug: slug, Subdomain: slug, Name: slug, OwnerID: "owner", Status: "active"}
	must(s.t, u.Organizations(u.Events()).CreateOwned(s.t.Context(), o))
	there, err := s.written.GetTenant(s.t.Context(), o.ID)
	must(s.t, err)
	return there != nil, s.number(relations) > 0 && s.number(`SELECT count(*) FROM organizations WHERE slug = '`+slug+`'`) == 1
}

// Without a marker the service switches no store: not without a database, not
// with an empty one, and not with the tables made.
func TestWithoutAMarkerTheServiceStaysOnTheDocuments(t *testing.T) {
	for name, prepare := range map[string]func(s *stage) func() (*sql.DB, error){
		"no database":       func(*stage) func() (*sql.DB, error) { return nil },
		"an empty database": func(s *stage) func() (*sql.DB, error) { return s.open },
		"tables, no marker": func(s *stage) func() (*sql.DB, error) { s.tables(); return s.open },
	} {
		t.Run(name, func(t *testing.T) {
			s := newStage(t)
			u := s.start(prepare(s))
			if u.Name() != store.StoreDocuments {
				t.Errorf("the store in use is %s", u.Name())
			}
			if inDocuments, inTables := s.order(u, "example"); !inDocuments || inTables {
				t.Errorf("the record lies in the documents: %v, in the tables: %v", inDocuments, inTables)
			}
			u.SendEvents(t.Context(), nil) // nothing waits, and it returns
			if s.number(`SELECT count(*) FROM information_schema.tables WHERE table_schema = current_schema() AND table_name = 'organizations_moved'`) == 1 &&
				s.number(`SELECT count(*) FROM organizations_moved`) != 0 {
				t.Error("the start wrote a marker")
			}
		})
	}
}

// The choice holds as long as the process. A marker that appears beside it is
// shown, and the next start takes it.
func TestAMarkerThatAppearsIsTakenByTheNextStart(t *testing.T) {
	s := newStage(t)
	running := s.start(s.open)
	s.tables()
	s.run(`INSERT INTO organizations_moved (moved_at) VALUES (now())`)
	if inDocuments, inTables := s.order(running, "before"); !inDocuments || inTables {
		t.Errorf("the running process wrote into the documents: %v, the tables: %v", inDocuments, inTables)
	}
	running.Rehearsal().Run(t.Context())
	report := running.Rehearsal().Report()
	if report.Result != store.RehearsalNotRun || report.StoreInUse != store.StoreDocuments || report.StoreMarked != store.StoreTables ||
		!strings.Contains(report.Reason, "Restart the service") {
		t.Errorf("the report is %+v", report)
	}

	next := s.start(s.open)
	if next.Name() != store.StoreTables {
		t.Fatalf("the next start works on the %s", next.Name())
	}
	if inDocuments, inTables := s.order(next, "after"); inDocuments || !inTables {
		t.Errorf("the next start wrote into the documents: %v, the tables: %v", inDocuments, inTables)
	}
}
