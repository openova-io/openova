package store_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/outbox"
	"github.com/openova-io/openova/core/services/shared/outbox/outboxtest"
	"github.com/openova-io/openova/core/services/tenant/store"
	"github.com/openova-io/openova/core/services/tenant/store/storetest"
)

// tables is a store on a schema of its own.
func tables(t *testing.T) (*store.Tables, *sql.DB) {
	t.Helper()
	db := storetest.Pool(t, storetest.Database(t))
	s := store.NewTables(db)
	must(t, s.CreateSchema(t.Context()))
	return s, db
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func run(t *testing.T, db *sql.DB, statement string, args ...any) {
	t.Helper()
	_, err := db.ExecContext(t.Context(), statement, args...)
	must(t, err)
}

// column is the first column of what the query finds.
func column(t *testing.T, db *sql.DB, query string, args ...any) []string {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), query, args...)
	must(t, err)
	defer func() { _ = rows.Close() }()
	var found []string
	for rows.Next() {
		var one string
		must(t, rows.Scan(&one))
		found = append(found, one)
	}
	must(t, rows.Err())
	return found
}

func expect(t *testing.T, what string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s: %+v, want %+v", what, got, want)
	}
}

func organization(t *testing.T, s *store.Tables, status string) *store.Tenant {
	t.Helper()
	o := &store.Tenant{Slug: "example", Name: "Example", OwnerID: "owner-1", OwnerEmail: "first@example.com", Status: status}
	must(t, s.CreateOwned(t.Context(), o))
	return o
}

func rename(ctx context.Context, s *store.Tables, id, name string) error {
	_, err := s.Change(ctx, id, store.Change{Edit: func(o *store.Tenant) error { o.Name = name; return nil }})
	return err
}

func event(ctx context.Context, out store.Events, eventType string, o *store.Tenant) error {
	e, err := events.NewEvent(eventType, "tenant-service", o.ID, map[string]any{
		"tenant_id": o.ID, "status": o.Status, "launch_run": o.LaunchRun, "version": o.Version, "apps": o.Apps})
	if err != nil {
		return err
	}
	return out.Publish(ctx, "org.tenant.events", e)
}

func TestTheTablesPassTheTestsOfEveryStore(t *testing.T) {
	storetest.Run(t, func(t *testing.T) storetest.Subject {
		s, db := tables(t)
		return storetest.Subject{
			Organizations: s.Organizations(nil),
			SetClock:      s.SetClock,
			Pause:         func() { time.Sleep(3 * time.Millisecond) },
			Sent: func(t *testing.T) []string {
				var types []string
				for _, subject := range column(t, db, `SELECT subject FROM event_outbox ORDER BY created_at`) {
					types = append(types, strings.TrimPrefix(subject, "catalyst."))
				}
				return types
			},
		}
	})
}

// Every copy of the service makes the schema at its start, all at the same
// moment, and again beside the records of a running one.
func TestTheSchemaIsMadeByAllAtOnce(t *testing.T) {
	for range 10 {
		address := storetest.Database(t)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for range 6 {
			db := storetest.Pool(t, address)
			must(t, db.PingContext(t.Context()))
			wg.Go(func() {
				<-start
				if err := store.NewTables(db).CreateSchema(t.Context()); err != nil {
					t.Error(err)
				}
			})
		}
		close(start)
		wg.Wait()
		s := store.NewTables(storetest.Pool(t, address))
		o := organization(t, s, "active")
		must(t, s.CreateSchema(t.Context()))
		got, err := s.GetTenant(t.Context(), o.ID)
		must(t, err)
		if got == nil || got.Name != o.Name {
			t.Fatalf("after the schema was made again: %+v", got)
		}
	}
}

// A creation that is stopped between its two writes: the database refuses the
// second one, or the connection ends there as it does with its process.
func TestACreationThatIsStoppedHalfWayLeavesNothing(t *testing.T) {
	for name, c := range map[string]struct {
		stop string
		want error
	}{
		"the owner is refused":  {`RAISE EXCEPTION 'no'`, nil},
		"the connection breaks": {`PERFORM pg_terminate_backend(pg_backend_pid())`, store.ErrAnotherChange},
	} {
		t.Run(name, func(t *testing.T) {
			s, db := tables(t)
			run(t, db, `CREATE FUNCTION stop() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN `+c.stop+`; RETURN NEW; END $$`)
			run(t, db, `CREATE TRIGGER stop AFTER INSERT ON organization_members FOR EACH ROW EXECUTE FUNCTION stop()`)
			o := &store.Tenant{Slug: "example", Name: "Example", OwnerID: "owner-1", Status: "pending_payment"}
			if err := s.CreateOwned(t.Context(), o); err == nil || c.want != nil && !errors.Is(err, c.want) {
				t.Errorf("the stopped creation answered %v, want %v", err, c.want)
			}
			for _, table := range []string{"organizations", "organization_members", "event_outbox"} {
				expect(t, "the rows in "+table, column(t, db, `SELECT count(*) FROM `+table), []string{"0"})
			}
			run(t, db, `DROP TRIGGER stop ON organization_members`)
			must(t, s.CreateOwned(t.Context(), o))
			expect(t, "the Organizations", column(t, db, `SELECT id FROM organizations`), []string{o.ID})
			expect(t, "their owners", column(t, db, `SELECT organization_id FROM organization_members`), []string{o.ID})
		})
	}
}

// An older record can hold several open invitations; from here on one mail
// address has one.
func TestInvitations(t *testing.T) {
	s, db := tables(t)
	o := organization(t, s, "active")
	invite := func(m store.Member) (*store.Member, error) {
		m.TenantID = o.ID
		return &m, s.AddMember(t.Context(), &m)
	}
	for i, mail := range []string{"a@example.com", "b@example.com", "c@example.com"} {
		if _, err := invite(store.Member{Email: mail, Role: "viewer", JoinedAt: time.Unix(int64(i), 0)}); err != nil {
			t.Fatalf("open invitation %d: %v", i, err)
		}
	}
	open := func() []string {
		return column(t, db, `SELECT email || ' ' || role FROM organization_members WHERE user_id = '' ORDER BY lower(email)`)
	}
	_, err := invite(store.Member{Email: "B@Example.com", Role: "admin"})
	must(t, err)
	expect(t, "the open ones after a second invitation", open(), []string{"a@example.com viewer", "B@Example.com admin", "c@example.com viewer"})
	role, err := s.GetMemberRole(t.Context(), o.ID, "")
	must(t, err)
	expect(t, "the role of nobody", role, "")

	// The invited one comes: his invitation is his membership.
	was := column(t, db, `SELECT id FROM organization_members WHERE email = 'a@example.com'`)
	m, err := invite(store.Member{Email: "a@example.com", UserID: "user-2", Role: "viewer"})
	must(t, err)
	expect(t, "the row of the invited one", []string{m.ID}, was)

	again, err := invite(store.Member{Email: "a@example.com", UserID: "user-2", Role: "viewer"})
	must(t, err)
	expect(t, "the same call again", again.ID, m.ID)
	if _, err := invite(store.Member{UserID: "user-2", Role: "admin"}); !errors.Is(err, store.ErrAlreadyMember) {
		t.Errorf("the same person in another role: %v, want ErrAlreadyMember", err)
	}
	expect(t, "his role", column(t, db, `SELECT role FROM organization_members WHERE user_id = 'user-2'`), []string{"viewer"})
	if err := s.AddMember(t.Context(), &store.Member{TenantID: "nobody", UserID: "user-2", Role: "viewer"}); !errors.Is(err, store.ErrTenantNotFound) {
		t.Errorf("a member of no Organization: %v, want ErrTenantNotFound", err)
	}

	for range 50 { // the same address, from two processes
		run(t, db, `DELETE FROM organization_members WHERE email <> ''`)
		both(t, func() error { _, err := invite(store.Member{Email: "d@example.com", Role: "viewer"}); return err },
			func() error { _, err := invite(store.Member{Email: "D@example.com", Role: "viewer"}); return err })
		if n := len(open()); n != 1 {
			t.Fatalf("two invitations at once left %d", n)
		}
	}
}

// both runs two calls at the same moment.
func both(t *testing.T, calls ...func() error) {
	t.Helper()
	var wg sync.WaitGroup
	start := make(chan struct{})
	for _, call := range calls {
		wg.Go(func() {
			<-start
			if err := call(); err != nil {
				t.Error(err)
			}
		})
	}
	close(start)
	wg.Wait()
}

// The events of an Organization that is gone: the published ones go with it,
// the one that says so stays until it is out.
func TestARemovedOrganizationKeepsItsWaitingEvent(t *testing.T) {
	s, db := tables(t)
	other := organization(t, s, "active")
	o := organization(t, s, "active")
	for _, one := range []*store.Tenant{other, o} {
		must(t, event(t.Context(), s.Events(), "tenant.created", one))
	}
	run(t, db, `UPDATE event_outbox SET published_at = now()`)
	_, err := s.Change(t.Context(), o.ID, store.Change{
		Edit: func(o *store.Tenant) error { o.Status = "deleted"; return nil },
		Announce: func(ctx context.Context, out store.Events, o *store.Tenant) error {
			return event(ctx, out, "tenant.deleted", o)
		},
	})
	must(t, err)
	removed, err := s.Remove(t.Context(), o.ID)
	must(t, err)
	expect(t, "removed", removed, true)
	expect(t, "the events", column(t, db, `SELECT subject || ' ' || ce_subject FROM event_outbox ORDER BY created_at`),
		[]string{"catalyst.tenant.created " + other.ID, "catalyst.tenant.deleted " + o.ID})
	expect(t, "the members", column(t, db, `SELECT organization_id FROM organization_members`), []string{other.ID})
}

// While one process holds an Organization, nobody else waits but a change of
// the same one, and that not for ever.
func TestOnlyAChangeOfTheSameOrganizationWaits(t *testing.T) {
	s, db := tables(t)
	o, other := organization(t, s, "active"), organization(t, s, "active")
	hold := func() *sql.Tx {
		tx, err := db.BeginTx(t.Context(), nil)
		must(t, err)
		_, err = tx.ExecContext(t.Context(), `SELECT 1 FROM organizations WHERE id = $1 FOR UPDATE`, o.ID)
		must(t, err)
		return tx
	}
	holder := hold()
	soon, cancel := context.WithTimeout(t.Context(), 700*time.Millisecond)
	defer cancel()
	must(t, rename(soon, s, other.ID, "Another"))
	if got, err := s.GetTenant(soon, o.ID); err != nil || got == nil {
		t.Errorf("the read answered %v, %v", got, err)
	}
	if _, _, err := s.ListAllTenants(soon, 0, 10); err != nil {
		t.Errorf("the list answered %v", err)
	}
	err := rename(soon, s, o.ID, "Never")
	if !errors.Is(err, store.ErrAnotherChange) || !errors.Is(err, store.ErrStillChanging) || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("the change answered %v, want that another one still runs", err)
	}
	must(t, holder.Rollback())
	got, err := s.GetTenant(t.Context(), o.ID)
	must(t, err)
	expect(t, "the name after it", got.Name, "Example")

	// The holder takes longer than one attempt waits: the change runs again.
	holder = hold()
	freed := time.AfterFunc(2500*time.Millisecond, func() { _ = holder.Rollback() })
	defer freed.Stop()
	must(t, rename(t.Context(), s, o.ID, "Second attempt"))
	got, err = s.GetTenant(t.Context(), o.ID)
	must(t, err)
	expect(t, "the name after the second attempt", got.Name, "Second attempt")
	expect(t, "the number of its writes", got.Version, o.Version+1)

	// The holder does not end at all, and the caller would wait for ever.
	holder = hold()
	began := time.Now()
	if err := rename(t.Context(), s, o.ID, "Never"); !errors.Is(err, store.ErrStillChanging) || time.Since(began) > 14*time.Second {
		t.Errorf("after %v the change answered %v", time.Since(began), err)
	}
	must(t, holder.Rollback())

	// The caller has gone before: nothing is written, and he is told so.
	ended, end := context.WithCancel(t.Context())
	end()
	if err := rename(ended, s, o.ID, "Never"); !errors.Is(err, store.ErrAnotherChange) {
		t.Errorf("a change of a caller that is gone: %v", err)
	}
}

// What a later release wrote into a record stays there.
func TestAnUnknownFieldStays(t *testing.T) {
	s, db := tables(t)
	o := organization(t, s, "pending_payment")
	run(t, db, `UPDATE organizations SET data = data || '{"later": {"a": [{"$numberLong": "1"}, "b"], "at": {"$date": {"$numberLong": "1893456000000"}}}}'`)
	later := column(t, db, `SELECT data->>'later' FROM organizations`)
	must(t, rename(t.Context(), s, o.ID, "Another"))
	_, err := store.Launch(t.Context(), s, o.ID, "pending_payment", launchStatuses, store.Commerce{OrderID: "o-1"},
		func(context.Context, *store.Tenant) error { return nil })
	must(t, err)
	expect(t, "the field", column(t, db, `SELECT data->>'later' FROM organizations`), later)
}

var launchStatuses = store.LaunchStatuses{Unpaid: "pending_payment", Launched: "provisioning", Failed: "failed"}

// The choices for an application hold any value. One that the table cannot
// hold as it is is refused, never changed or dropped.
func TestTheValuesOfAnApplication(t *testing.T) {
	s, _ := tables(t)
	o := organization(t, s, "active")
	set := func(value any) error {
		_, err := s.Change(t.Context(), o.ID, store.Change{Edit: func(o *store.Tenant) error {
			o.AppConfigs = map[string]map[string]any{"app": {"value": value}}
			return nil
		}})
		return err
	}
	kept := func() any {
		got, err := s.GetTenant(t.Context(), o.ID)
		must(t, err)
		return got.AppConfigs["app"]["value"]
	}
	for _, c := range []struct{ value, want any }{
		{"text <&> \u00e4 \\u0041 \"", "text <&> \u00e4 \\u0041 \""}, {"", ""}, {true, true}, {nil, nil},
		{2, int32(2)}, {int64(1) << 60, int64(1) << 60}, {1.0, 1.0}, {0.1, 0.1}, {1e300, 1e300},
		{[]any{"a", 1.5, nil}, bson.A{"a", 1.5, nil}}, {[]any{}, bson.A{}},
		{map[string]any{"a": map[string]any{"b.c": "d"}}, bson.D{{Key: "a", Value: bson.D{{Key: "b.c", Value: "d"}}}}},
	} {
		must(t, set(c.value))
		expect(t, "the value", kept(), c.want)
	}
	must(t, set("before"))
	for name, value := range map[string]any{
		"a text with a zero byte":       "a\x00b",
		"a document that means a value": map[string]any{"$numberLong": "1"},
	} {
		if err := set(value); err == nil || errors.Is(err, store.ErrAnotherChange) {
			t.Errorf("%s: %v, want it refused", name, err)
		}
		expect(t, name, kept(), "before")
	}
}

// broker keeps what the relay sends.
type broker map[string][]byte

func (b broker) PublishRaw(_ context.Context, subject, _ string, body []byte) error {
	b[subject] = body
	return nil
}

// Every event that the service sends leaves the outbox in the form that its
// readers know (docs/contracts/C3-event-subjects.yaml).
func TestTheEventsLeaveInTheFormOfTheContract(t *testing.T) {
	s, db := tables(t)
	o := organization(t, s, "active")
	sent := broker{}
	relay := &outbox.Relay{Store: outbox.NewTable(db), Publisher: sent, Source: "tenant-service"}
	for _, eventType := range []string{"tenant.created", "tenant.deleted", "tenant.app_install_requested", "tenant.app_uninstall_requested", "tenant.order_applied"} {
		subject := "catalyst." + eventType
		var example events.Event
		must(t, outboxtest.Example(t, subject).Subscribe(t.Context(), func(e *events.Event) error { example = *e; return nil }))
		e, err := events.NewEvent(eventType, "tenant-service", o.ID, example.Data)
		must(t, err)
		must(t, s.Events().Publish(t.Context(), "org.tenant.events", e))
		n, err := relay.Sweep(t.Context())
		must(t, err)
		expect(t, "the events of a sweep", n, 1)

		var got events.Event
		must(t, json.Unmarshal(sent[subject], &got))
		if got.ID != e.ID || got.ID == "" || got.Type != eventType || got.TenantID != o.ID || got.Source != example.Source || got.Timestamp.IsZero() {
			t.Errorf("%s left as %s", eventType, sent[subject])
		}
		var is, want any
		must(t, json.Unmarshal(got.Data, &is))
		must(t, json.Unmarshal(example.Data, &want))
		expect(t, eventType, is, want)
	}
}

// What a change tells another service it tells after its commit, and a change
// that does not stand tells nobody.
func TestWhatIsDoneAfterTheWrite(t *testing.T) {
	s, _ := tables(t)
	o := organization(t, s, "active")
	var told []string
	change := func(name string, fail error) error {
		_, err := s.Change(t.Context(), o.ID, store.Change{
			Edit: func(o *store.Tenant) error { o.Name = name; return nil },
			Announce: func(ctx context.Context, out store.Events, _ *store.Tenant) error {
				store.AfterWrite(ctx, out, func(ctx context.Context) {
					got, err := s.GetTenant(ctx, o.ID)
					must(t, err)
					must(t, rename(ctx, s, o.ID, "by the other service")) // the Organization is free
					told = append(told, got.Name)
				})
				return fail
			},
		})
		return err
	}
	if err := change("refused", errors.New("no")); !errors.Is(err, store.ErrNotAnnounced) || len(told) != 0 {
		t.Errorf("a refused change answered %v and told %v", err, told)
	}
	must(t, change("written", nil))
	expect(t, "told", told, []string{"written"})

	// Nobody can wait for himself.
	_, err := s.Change(t.Context(), o.ID, store.Change{
		Edit: func(*store.Tenant) error { return nil },
		Announce: func(ctx context.Context, _ store.Events, _ *store.Tenant) error {
			return rename(ctx, s, o.ID, "inside")
		},
	})
	if !errors.Is(err, store.ErrNotAnnounced) {
		t.Errorf("a change inside another one: %v", err)
	}
	if !slices.Equal(told, []string{"written"}) {
		t.Errorf("told %v", told)
	}
}
