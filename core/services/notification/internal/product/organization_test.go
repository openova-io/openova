package product

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/notification/internal/caller"
	"github.com/openova-io/openova/core/services/notification/internal/credential"
	"github.com/openova-io/openova/core/services/notification/internal/notice"
	"github.com/openova-io/openova/core/services/notification/internal/store"
)

// memory is the counters: it holds the callers that were forgotten.
type memory struct {
	fail  bool
	calls int
	ids   []string
}

func (m *memory) forget(_ context.Context, ids []string) error {
	m.calls++
	if m.fail {
		return errors.New("away")
	}
	m.ids = append(m.ids, ids...)
	slices.Sort(m.ids)
	m.ids = slices.Compact(m.ids)
	return nil
}

func register(t *testing.T, p *Postgres, c caller.Caller, name, subject string) {
	t.Helper()
	ctx := context.Background()
	if err := p.Put(ctx, c, "welcome", text(subject)); err != nil {
		t.Fatal(err)
	}
	if err := p.Rename(ctx, c, name); err != nil {
		t.Fatal(err)
	}
}

// send accepts one notice, of the caller's registered type where it has one.
func send(t *testing.T, p *Postgres, db *sql.DB, c caller.Caller) string {
	t.Helper()
	ctx := context.Background()
	id, err := store.NewID(p.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	n := store.New{
		ID: id, Caller: c, Request: notice.Request{Notice: "welcome", To: notice.Recipient{Mail: "owner@example.org"}},
		RecipientHash: []byte{9}, IdempotencyKey: id, RequestMAC: credential.MAC{KeyID: "k1", Sum: []byte{7}},
	}
	if of, err := p.Get(ctx, c, "welcome"); err == nil {
		n.TypeID = of.ID
	}
	if _, err := store.NewPostgres(db, p.clock).Accept(ctx, n); err != nil {
		t.Fatal(err)
	}
	return id
}

const everything = `SELECT (SELECT count(*) FROM product_callers) + (SELECT count(*) FROM notice_types)
	+ (SELECT count(*) FROM notices) + (SELECT count(*) FROM idempotency_keys)
	+ (SELECT count(*) FROM outbox WHERE notice_id IS NOT NULL)`

func TestADeletedOrganizationLeavesNothing(t *testing.T) {
	p, db, c := fixture(t)
	ctx := context.Background()
	web, shop, near, child := of("acme", "web"), of("acme", "shop"), of("acme-two", "web"), caller.Caller{ID: "organization/acme/x", Kind: caller.Sovereign, DisplayName: "x"}
	register(t, p, web, "Acme Web", "one")
	register(t, p, web, "Acme Web", "two") // the first version is retired
	register(t, p, near, "Near", "one")
	for _, who := range []caller.Caller{web, shop, near, child} {
		send(t, p, db, who)
	}
	deleted := c.Now()
	c.add(time.Minute)

	m := &memory{}
	for range 2 { // the event comes at least once
		if err := p.DeleteOrganization(ctx, "acme", deleted, m.forget); err != nil {
			t.Fatal(err)
		}
	}
	if types, err := p.List(ctx, web); err != nil || len(types) != 0 {
		t.Errorf("%d types are left, %v", len(types), err)
	}
	if !slices.Equal(m.ids, []string{shop.ID, web.ID}) {
		t.Errorf("counters forgotten of %v", m.ids)
	}
	if n := count(t, db, `SELECT count(*) FROM outbox WHERE notice_id IS NULL AND kind = 'event'`); n != 2 {
		t.Errorf("%d waiting events stay, want one of each notice", n)
	}
	if got, err := p.Get(ctx, near, "welcome"); err != nil || got.CallerName != "Near" {
		t.Errorf("the type of acme-two is not in use any more: %+v, %v", got, err)
	}
	// What is left belongs to the two others: a caller, a type, and for each a
	// notice, a key, a delivery and an event.
	if n := count(t, db, everything); n != 10 {
		t.Errorf("%d rows are left, want the 10 of the others", n)
	}

	// An Organization of the same name starts with nothing.
	if err := p.Put(ctx, web, "other", text("new")); err != nil {
		t.Fatal(err)
	}
	if types, err := p.List(ctx, web); err != nil || len(types) != 1 || types[0].CallerName != "acme" {
		t.Errorf("the new Organization starts with %+v, %v", types, err)
	}
}

// The event of the older Organization comes when a new one of the same name
// has already spoken, also with the very same words.
func TestALateDeletionLeavesTheNewOrganization(t *testing.T) {
	p, db, c := fixture(t)
	ctx, web, shop, stall := context.Background(), of("acme", "web"), of("acme", "shop"), of("acme", "stall")
	register(t, p, web, "Acme", "one")
	register(t, p, shop, "Older", "one")
	register(t, p, stall, "Older", "one")
	old := send(t, p, db, web)
	deleted := c.Now()
	c.add(time.Second)
	register(t, p, web, "Acme", "one")
	if err := p.Put(ctx, shop, "welcome", text("two")); err != nil {
		t.Fatal(err)
	}
	young := send(t, p, db, web)
	send(t, p, db, stall) // taken with the type of the older one

	for range 2 {
		if err := p.DeleteOrganization(ctx, "acme", deleted, (&memory{}).forget); err != nil {
			t.Fatal(err)
		}
	}
	if n := count(t, db, fmt.Sprintf(`SELECT count(*) FROM notices WHERE id = '%s'`, old)); n != 0 {
		t.Error("the older notice is still there")
	}
	if n := count(t, db, fmt.Sprintf(`SELECT count(*) FROM notices WHERE id = '%s'`, young)); n != 1 {
		t.Error("the younger notice is gone")
	}
	if got, err := p.Get(ctx, web, "welcome"); err != nil || got.CallerName != "Acme" {
		t.Errorf("what the new Organization said again: %+v, %v", got, err)
	}
	if got, err := p.Get(ctx, shop, "welcome"); err != nil || got.CallerName != "acme" {
		t.Errorf("a new type under the older name %q, %v", got.CallerName, err)
	}
	if _, err := p.Get(ctx, stall, "welcome"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a type nobody confirmed is still in use: %v", err)
	}
}

// The counters fail in the middle, first at the notices and then at the
// registry; the event comes again and all ends the same.
func TestADeletionCutInTheMiddle(t *testing.T) {
	p, db, c := fixture(t)
	ctx, web := context.Background(), of("acme", "web")
	register(t, p, web, "Acme", "one")
	for range noticesAtOnce + 1 {
		send(t, p, db, web)
	}
	before := count(t, db, everything)
	m := &memory{fail: true}
	if err := p.DeleteOrganization(ctx, "acme", c.Now(), m.forget); err == nil {
		t.Fatal("done without the counters")
	}
	if n := count(t, db, everything); n != before {
		t.Errorf("%d rows after a failed step, want all %d", n, before)
	}
	second := func(ctx context.Context, ids []string) error {
		m.fail = m.calls >= 2 // the first step passes, the next one does not
		return m.forget(ctx, ids)
	}
	if err := p.DeleteOrganization(ctx, "acme", c.Now(), second); err == nil {
		t.Fatal("done without the counters")
	}
	if n := count(t, db, `SELECT count(*) FROM notices`); n != 1 {
		t.Errorf("%d notices after the first step, want 1", n)
	}
	m.fail = false
	if err := p.DeleteOrganization(ctx, "acme", c.Now(), m.forget); err != nil {
		t.Fatal(err)
	}
	if n := count(t, db, everything); n != 0 {
		t.Errorf("%d rows are left", n)
	}
}

func TestADeletionThatNamesNothing(t *testing.T) {
	p, db, c := fixture(t)
	register(t, p, of("acme", "web"), "Acme", "one")
	c.add(time.Hour)
	for _, slug := range []string{"", "%", "acme/web", "Acme", "-acme"} {
		if err := p.DeleteOrganization(context.Background(), slug, c.Now(), (&memory{}).forget); !errors.Is(err, ErrNoOrganization) {
			t.Errorf("slug %q: %v", slug, err)
		}
	}
	if err := p.DeleteOrganization(context.Background(), "acme", time.Time{}, (&memory{}).forget); !errors.Is(err, ErrNoOrganization) {
		t.Errorf("without a time: %v", err)
	}
	if n := count(t, db, everything); n != 2 {
		t.Errorf("%d rows, want 2", n)
	}
}
