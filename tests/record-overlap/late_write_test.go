package recordoverlap

import (
	"context"
	"errors"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/tenant/handlers"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// clocksApart gives the processes clocks that agree on nothing: one is an hour
// behind, the other an hour ahead, and a minute, more than any limit, passes on
// it between two looks.
func clocksApart(behind, ahead *store.Store) {
	behind.SetClock(func() time.Time { return time.Now().Add(-time.Hour) })
	var looks atomic.Int64
	ahead.SetClock(func() time.Time {
		return time.Now().Add(time.Hour + time.Duration(looks.Add(1))*time.Minute)
	})
}

// heldWrite holds the next change of an Organization's record of the database
// db inside PostgreSQL, before it touches the row: the document database has
// read the record and checked the condition, its write is on the way.
type heldWrite struct {
	t    *testing.T
	conn *pgx.Conn
}

func holdNextWrite(t *testing.T, db string) *heldWrite {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, os.Getenv(dsnVariable))
	must(t, err)
	t.Cleanup(func() { _ = conn.Close(ctx) }) // the end of the session frees the lock
	h := &heldWrite{t: t, conn: conn}
	schema := pgx.Identifier{db}.Sanitize()
	var table string
	must(t, conn.QueryRow(ctx, `SELECT tablename FROM pg_tables WHERE schemaname = $1 AND tablename LIKE 'tenants\_%'`, db).Scan(&table))
	for _, q := range []string{
		`SELECT pg_advisory_lock(628)`,
		`CREATE SEQUENCE ` + schema + `.writes`,
		`CREATE FUNCTION ` + schema + `.hold() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
			IF nextval('` + schema + `.writes') = 1 THEN PERFORM pg_advisory_xact_lock(628); END IF;
			RETURN NULL; END $$`,
		`CREATE TRIGGER hold BEFORE UPDATE ON ` + pgx.Identifier{db, table}.Sanitize() +
			` FOR EACH STATEMENT EXECUTE FUNCTION ` + schema + `.hold()`,
	} {
		_, err := conn.Exec(ctx, q)
		must(t, err)
	}
	return h
}

// until waits until so many writes are held.
func (h *heldWrite) until(held int) {
	h.t.Helper()
	for range 500 {
		var n int
		must(h.t, h.conn.QueryRow(context.Background(),
			`SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND objid = 628 AND NOT granted`).Scan(&n))
		if n == held {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.t.Fatalf("never %d held writes", held)
}

// arrive lets the held write go on and returns when its statement has ended.
func (h *heldWrite) arrive() {
	h.t.Helper()
	h.until(1)
	ctx := context.Background()
	var writer int32
	must(h.t, h.conn.QueryRow(ctx, `SELECT pid FROM pg_locks WHERE locktype = 'advisory' AND objid = 628 AND NOT granted`).Scan(&writer))
	_, err := h.conn.Exec(ctx, `SELECT pg_advisory_unlock(628)`)
	must(h.t, err)
	for range 500 {
		var busy bool
		must(h.t, h.conn.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE pid = $1 AND state <> 'idle')`, writer).Scan(&busy))
		if !busy {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.t.Fatal("the late write never ended")
}

// A process writes the launch of a paid order, and the write hangs in the
// database. Another process, whose clock says that all limits are over, launches
// the order, and the Organization gets ready. Then the first write arrives. The
// order was launched once.
func TestALateWriteLaunchesNothing(t *testing.T) {
	ctx := context.Background()
	db := newDatabase(t)
	one, other := store.New(client, db), store.New(client, db)
	must(t, one.EnsureIndexes(ctx))
	clocksApart(one, other)
	b := &broker{created: map[string]int{}}
	first, second := &handlers.Handler{Store: one, Producer: b}, &handlers.Handler{Store: other, Producer: b}
	o := newOrganization(t, one, unpaid)
	h := holdNextWrite(t, db)

	answered := make(chan struct{})
	go func() {
		defer close(answered)
		settle(ctx, first, o.ID)
	}()
	h.until(1)
	settle(ctx, second, o.ID)
	done, err := other.EndLaunch(ctx, o.ID, launched, "", active, "")
	must(t, err)
	if !done || b.created[o.ID] != 1 {
		t.Fatalf("the other process launched it %d times, ready %v, want once and ready", b.created[o.ID], done)
	}
	h.arrive()
	<-answered

	if status := read(t, one, o.ID).Status; status != active {
		t.Errorf("the late write left the status %q, want %q", status, active)
	}
	for range 3 { // billing offers the order again and again
		settle(ctx, first, o.ID)
		settle(ctx, second, o.ID)
	}
	if n := b.created[o.ID]; n != 1 {
		t.Errorf("the order was launched %d times, want once", n)
	}

	// What closes the late version is no Organization, and goes with its own.
	if all, total, err := one.ListAllTenants(ctx, 0, 10); err != nil || total != 1 || len(all) != 1 {
		t.Errorf("listed %d of %d Organizations, %v, want the one", len(all), total, err)
	}
	// While it runs it keeps them: the late write may still come.
	rows := client.Database(db).Collection("tenants")
	if removed, err := one.DeleteTenant(ctx, o.ID); err != nil || removed {
		t.Errorf("a running Organization was removed: %v, %v", removed, err)
	}
	kept, err := rows.CountDocuments(ctx, bson.D{{Key: "closed_for", Value: o.ID}})
	must(t, err)
	if kept != 1 {
		t.Errorf("a running Organization has %d closed versions, want 1", kept)
	}
	_, err = one.UpdateTenant(ctx, o.ID, func(o *store.Tenant) error { o.Status = "deleted"; return nil })
	must(t, err)
	if removed, err := one.DeleteTenant(ctx, o.ID); err != nil || !removed {
		t.Errorf("a deleted Organization was not removed: %v, %v", removed, err)
	}
	left, err := rows.CountDocuments(ctx, bson.D{})
	must(t, err)
	if left != 0 {
		t.Errorf("%d rows are left of a deleted Organization", left)
	}
}

// A change that refuses to write leaves the closed version known: the next one
// does not run into it.
func TestARefusedChangeAfterAnEndedOne(t *testing.T) {
	ctx := context.Background()
	db := newDatabase(t)
	one, other := store.New(client, db), store.New(client, db)
	must(t, one.EnsureIndexes(ctx))
	clocksApart(one, other)
	o := newOrganization(t, one, unpaid)
	_, err := client.Database(db).Collection("tenant_changes").InsertOne(ctx,
		bson.D{{Key: "_id", Value: o.ID + "|1"}, {Key: "tenant_id", Value: o.ID}, {Key: "n", Value: int64(1)}, {Key: "at", Value: time.Now()}})
	must(t, err)
	refused := errors.New("refused")
	if _, err := other.UpdateTenant(ctx, o.ID, func(*store.Tenant) error { return refused }); !errors.Is(err, refused) {
		t.Fatalf("the change ended with %v", err)
	}
	var won bool
	launch(t, other, o.ID, unpaid, "", &won)()
	if !won {
		t.Error("the launch after it was not written")
	}
}

// slowBroker takes nothing, after `meanwhile` has happened.
type slowBroker struct{ meanwhile func() }

func (b slowBroker) Publish(context.Context, string, *events.Event) error {
	b.meanwhile()
	return errors.New("no broker")
}
func (slowBroker) Close() {}

// A process announces a launch so slowly that another one, by its own clock,
// takes the announcement over and gets it out. That the first one's failed then
// takes nothing back: the order would be launched once more.
func TestALateAnnouncerTakesNothingBack(t *testing.T) {
	ctx := context.Background()
	one, other := twoProcesses(t)
	clocksApart(one, other)
	b := &broker{created: map[string]int{}}
	second := &handlers.Handler{Store: other, Producer: b}
	o := givenUp(t, one)
	settle(ctx, &handlers.Handler{Store: one, Producer: slowBroker{func() {
		settle(ctx, second, o.ID) // sees the announcement missing
		settle(ctx, second, o.ID) // takes it over
	}}}, o.ID)
	mark := read(t, one, o.ID).LaunchRun
	settle(ctx, second, o.ID)
	o = read(t, one, o.ID)
	if o.Status != launched || o.LaunchRun != mark || b.created[o.ID] != 1 {
		t.Errorf("status %q, mark %q after %q, announced %d times, want %q, one mark, once",
			o.Status, o.LaunchRun, mark, b.created[o.ID], launched)
	}
}

// The same while the other process still announces: the launch is its own.
func TestALateAnnouncerLeavesTheLaunchToWhoTookItOver(t *testing.T) {
	ctx := context.Background()
	one, other := twoProcesses(t)
	clocksApart(one, other)
	o := newOrganization(t, one, unpaid)
	l, err := one.LaunchTenant(ctx, o.ID, unpaid, launched, "", store.Commerce{})
	must(t, err)
	var taken *store.Tenant
	for range 2 {
		taken, err = other.TakeOverAnnouncement(ctx, o.ID, launched, store.Commerce{})
		must(t, err)
	}
	if taken == nil {
		t.Fatal("the announcement was not taken over")
	}
	if back, err := one.TakeBackLaunch(ctx, l, unpaid, "no broker"); err != nil || back {
		t.Errorf("the first announcer took the launch back: %v, %v", back, err)
	}
	if back, err := other.TakeBackLaunch(ctx, taken, unpaid, "no broker"); err != nil || !back {
		t.Errorf("who has the announcement did not take the launch back: %v, %v", back, err)
	}
}
