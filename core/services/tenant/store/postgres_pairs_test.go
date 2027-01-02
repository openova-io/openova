package store_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/tenant/store"
	"github.com/openova-io/openova/core/services/tenant/store/storetest"
)

// rounds is how often each pair of changes runs at the same moment.
const rounds = 300

// operation is a change of an Organization. look is the record as its caller
// saw it before.
type operation struct {
	name string
	run  func(ctx context.Context, s *store.Tables, id string, look *store.Tenant) (any, error)
}

var (
	errNo     = errors.New("no")
	farAway   = time.Date(2400, 1, 1, 0, 0, 0, 0, time.UTC)
	eventDays = time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
)

func launch(from string) func(context.Context, *store.Tables, string, *store.Tenant) (any, error) {
	return func(ctx context.Context, s *store.Tables, id string, _ *store.Tenant) (any, error) {
		return answer(store.Launch(ctx, s, id, from, launchStatuses, ordered("o-"+from), created(s)))
	}
}

func ordered(order string) store.Commerce {
	return store.Commerce{OrderID: order, PlanID: "m", PackageSKU: "plan.m", Cart: &store.Cart{Apps: []string{"app-" + order}}}
}

func created(s *store.Tables) store.Announce {
	return func(ctx context.Context, o *store.Tenant) error { return event(ctx, s.Events(), "tenant.created", o) }
}

// answer is what a launch says, without its times.
func answer(o *store.Tenant, err error) (any, error) {
	if o == nil {
		return "none", err
	}
	return o.Status + " " + o.LaunchRun, err
}

func edited(ctx context.Context, s *store.Tables, id string, edit func(*store.Tenant)) (any, error) {
	return answer(s.Change(ctx, id, store.Change{Edit: func(o *store.Tenant) error { edit(o); return nil }}))
}

func appEvent(day int, apply func(*store.Tables, context.Context, string, string, time.Time, ...store.AppResult) (bool, error)) func(context.Context, *store.Tables, string, *store.Tenant) (any, error) {
	return func(ctx context.Context, s *store.Tables, id string, _ *store.Tenant) (any, error) {
		return apply(s, ctx, id, "app-1", eventDays.AddDate(0, 0, day), store.AppResult{ID: fmt.Sprint(day), AppID: "app-1"})
	}
}

const refused = "install without a broker"

// paidChange is a change order that waits for its outcome.
func paidChange() *store.PendingOrder {
	return &store.PendingOrder{OrderID: "o-2", Bought: ordered("o-2"), AskedAt: eventDays}
}

// operations are all changes that the service makes.
var operations = []operation{
	{"edit", func(ctx context.Context, s *store.Tables, id string, _ *store.Tenant) (any, error) {
		return edited(ctx, s, id, func(o *store.Tenant) { o.Name += "+" })
	}},
	{"install", func(ctx context.Context, s *store.Tables, id string, _ *store.Tenant) (any, error) {
		n := int64(0)
		_, err := s.Change(ctx, id, store.Change{
			Edit: func(o *store.Tenant) error { n = o.BeginAppRequest("installing", "app-2"); return nil },
			Announce: func(ctx context.Context, out store.Events, o *store.Tenant) error {
				return event(ctx, out, "tenant.app_install_requested", o)
			},
			TakeBack: func(o *store.Tenant) { o.TakeBackAppRequest(n) },
			Taken:    func(o *store.Tenant) { o.AppRequestTaken(n) },
		})
		return n, err
	}},
	{refused, func(ctx context.Context, s *store.Tables, id string, _ *store.Tenant) (any, error) {
		return answer(s.Change(ctx, id, store.Change{
			Edit:     func(o *store.Tenant) error { o.BeginAppRequest("installing", "app-3"); return nil },
			Announce: func(context.Context, store.Events, *store.Tenant) error { return errNo },
		}))
	}},
	{"offer a paid change", func(ctx context.Context, s *store.Tables, id string, _ *store.Tenant) (any, error) {
		return answer(s.Change(ctx, id, store.Change{
			Edit: func(o *store.Tenant) error {
				if o.OrderID == "o-2" || slices.Contains(o.WithdrawnOrders, "o-2") {
					return errNo
				}
				o.PendingOrder = paidChange()
				return nil
			},
			Announce: func(ctx context.Context, out store.Events, o *store.Tenant) error {
				return event(ctx, out, "tenant.order_applied", o)
			},
		}))
	}},
	{"the paid change is in force", func(ctx context.Context, s *store.Tables, id string, _ *store.Tenant) (any, error) {
		return answer(s.Change(ctx, id, store.Change{Edit: func(o *store.Tenant) error {
			if !o.OrderEnded("o-2", "", eventDays) {
				return errNo
			}
			return nil
		}}))
	}},
	{"withdraw the paid change", func(ctx context.Context, s *store.Tables, id string, _ *store.Tenant) (any, error) {
		return answer(s.Change(ctx, id, store.Change{Edit: func(o *store.Tenant) error {
			if !o.OrderPending("o-2") || !o.PendingOrder.Ended {
				return errNo
			}
			o.WithdrawOrder("o-2")
			return nil
		}}))
	}},
	{"delete", func(ctx context.Context, s *store.Tables, id string, _ *store.Tenant) (any, error) {
		return answer(s.Change(ctx, id, store.Change{
			Edit: func(o *store.Tenant) error {
				if o.Status == "deleted" {
					return errNo
				}
				o.Status = "deleted"
				return nil
			},
			Announce: func(ctx context.Context, out store.Events, o *store.Tenant) error {
				return event(ctx, out, "tenant.deleted", o)
			},
		}))
	}},
	{"take up", func(ctx context.Context, s *store.Tables, id string, _ *store.Tenant) (any, error) {
		return s.TakeUp(ctx, &store.Tenant{ID: id, Slug: "example", OwnerID: "owner-1", Name: "Again", PlanID: "l", Status: "pending_payment", CreatedAt: eventDays}, "pending_payment")
	}},
	{"end the order", func(ctx context.Context, s *store.Tables, id string, _ *store.Tenant) (any, error) {
		return s.EndOrder(ctx, id, "pending_payment", farAway)
	}},
	{"remove", func(ctx context.Context, s *store.Tables, id string, _ *store.Tenant) (any, error) {
		return s.Remove(ctx, id)
	}},
	{"deletion failed", func(ctx context.Context, s *store.Tables, id string, _ *store.Tenant) (any, error) {
		return s.FailDeletion(ctx, id, "A volume is in use.")
	}},
	{"correct the owner", func(ctx context.Context, s *store.Tables, _ string, look *store.Tenant) (any, error) {
		if look == nil {
			return "none", nil
		}
		return answer(s.CorrectOwner(ctx, look, "second@example.com", ordered("o-1"), launchStatuses, created(s)))
	}},
	{"app ready", appEvent(2, (*store.Tables).ApplyAppReady)},
	{"app removed", appEvent(1, (*store.Tables).ApplyAppRemoved)},
	{"app failed", appEvent(3, (*store.Tables).ApplyAppFailed)},
	{"launch", launch("pending_payment")},
	{"launch again", launch("failed")},
	{"launch without a broker", func(ctx context.Context, s *store.Tables, id string, _ *store.Tenant) (any, error) {
		return answer(store.Launch(ctx, s, id, "pending_payment", launchStatuses, ordered("o-9"), func(context.Context, *store.Tenant) error { return errNo }))
	}},
	{"finish the launch", func(ctx context.Context, s *store.Tables, id string, _ *store.Tenant) (any, error) {
		return answer(store.FinishLaunch(ctx, s, id, launchStatuses, ordered("o-f"), created(s)))
	}},
	{"the launch ended", func(ctx context.Context, s *store.Tables, id string, _ *store.Tenant) (any, error) {
		return store.LaunchEnded(ctx, s, id, "", "active", "", "provisioning", "failed")
	}},
	{"the launch is given up", func(ctx context.Context, s *store.Tables, id string, _ *store.Tenant) (any, error) {
		return store.LaunchGivenUp(ctx, s, id, "", "too late", launchStatuses)
	}},
	{"add a member", func(ctx context.Context, s *store.Tables, id string, _ *store.Tenant) (any, error) {
		m := &store.Member{TenantID: id, Email: "third@example.com", Role: "viewer"}
		err := s.AddMember(ctx, m)
		return nil, err
	}},
	{"remove a member", func(ctx context.Context, s *store.Tables, id string, _ *store.Tenant) (any, error) {
		return nil, s.RemoveMemberByID(ctx, id, "member-"+id)
	}},
	{"give a member another role", func(ctx context.Context, s *store.Tables, id string, _ *store.Tenant) (any, error) {
		return nil, s.SetMemberRole(ctx, id, "member-"+id, "other@example.com", "admin")
	}},
	{"bind the invitation", func(ctx context.Context, s *store.Tables, id string, _ *store.Tenant) (any, error) {
		return nil, s.BindInvitation(ctx, id, "invitation-"+id, "user-3")
	}},
	{"the invited person is added", func(ctx context.Context, s *store.Tables, id string, _ *store.Tenant) (any, error) {
		return nil, s.AddMember(ctx, &store.Member{TenantID: id, UserID: "user-3", Role: "viewer"})
	}},
	{"remove all members", func(ctx context.Context, s *store.Tables, id string, _ *store.Tenant) (any, error) {
		n, applied, err := s.DeleteMembersByTenant(ctx, id)
		return fmt.Sprint(n, applied), err
	}},
}

// states are where a pair starts. Between them every operation finds one in
// which it writes.
var states = []string{"pending_payment", "not announced", "active", "a paid change failed", "failed", "deleted"}

func startIn(ctx context.Context, s *store.Tables, state string) (string, error) {
	o := &store.Tenant{Slug: "example", Name: "Example", OwnerID: "owner-1", OwnerEmail: "first@example.com", Status: state, Apps: []string{"app-1"}}
	if state == "not announced" {
		o.Status = "pending_payment"
	}
	if state == "a paid change failed" {
		o.Status, o.PendingOrder = "active", paidChange()
		o.PendingOrder.Ended, o.PendingOrder.Failure = true, "no room"
	}
	if err := s.CreateOwned(ctx, o); err != nil {
		return "", err
	}
	if state == "not announced" {
		if _, err := store.Launch(ctx, s, o.ID, "pending_payment", launchStatuses, ordered("o-1"), func(context.Context, *store.Tenant) error {
			return store.ErrCartNotSent
		}); !errors.Is(err, store.ErrCartNotSent) {
			return "", fmt.Errorf("the launch answered %w", err)
		}
	}
	return o.ID, errors.Join(
		s.AddMember(ctx, &store.Member{ID: "member-" + o.ID, TenantID: o.ID, UserID: "user-2", Role: "viewer"}),
		s.AddMember(ctx, &store.Member{ID: "invitation-" + o.ID, TenantID: o.ID, Email: "invited@example.com", Role: "viewer"}))
}

// laid is everything the database holds about the Organization, without its id
// and without the times that the clock gave.
func laid(ctx context.Context, db *sql.DB, id string) (string, error) {
	var record, members, sent []byte
	err := db.QueryRowContext(ctx, `SELECT
		(SELECT to_jsonb(o) - 'created_at' - 'updated_at' FROM organizations o WHERE id = $1),
		(SELECT jsonb_agg(jsonb_build_array(user_id, email, role) ORDER BY user_id, email) FROM organization_members WHERE organization_id = $1),
		(SELECT jsonb_agg(jsonb_build_array(subject, payload) ORDER BY created_at) FROM event_outbox WHERE ce_subject = $1)`, id).
		Scan(&record, &members, &sent)
	if err != nil {
		return "", err
	}
	var o any
	if record != nil {
		if err := json.Unmarshal(record, &o); err != nil {
			return "", err
		}
		withoutTimes(o)
	}
	text, err := json.Marshal(o)
	return fmt.Sprintf("record %s\n  members %s\n  events %s", text, members, sent), err
}

func withoutTimes(value any) {
	switch v := value.(type) {
	case map[string]any:
		delete(v, "until")
		delete(v, "announce_by")
		for _, inside := range v {
			withoutTimes(inside)
		}
	case []any:
		for _, inside := range v {
			withoutTimes(inside)
		}
	}
}

// Of every two changes of one Organization at the same moment, in two
// processes, the result is one of the two that they have one after the other:
// what each was told, the whole record, its members and its events. So none is
// lost, and none acts on what the other had changed already.
func TestEveryPairOfChangesAtOnce(t *testing.T) {
	address, err := url.Parse(storetest.Database(t))
	must(t, err)
	q := address.Query()
	q.Set("synchronous_commit", "off") // what a crash of the machine keeps is not tested here
	address.RawQuery = q.Encode()
	one, two := storetest.Pool(t, address.String()), storetest.Pool(t, address.String())
	for _, db := range []*sql.DB{one, two} {
		db.SetMaxOpenConns(25)
		db.SetMaxIdleConns(25)
	}
	// Each look at this clock comes after the time in which a launch is announced.
	var ticks atomic.Int64
	clock := func() time.Time { return eventDays.Add(time.Duration(ticks.Add(1)) * store.AnnounceLimit) }
	first, second := store.NewTables(one), store.NewTables(two)
	first.SetClock(clock)
	second.SetClock(clock)
	must(t, first.CreateSchema(t.Context()))

	// try runs a and b on a new Organization and says what comes of it.
	try := func(state string, a, b operation, order string) (string, error) {
		ctx := t.Context()
		id, err := startIn(ctx, first, state)
		if err != nil {
			return "", err
		}
		look, err := first.GetTenant(ctx, id)
		if err != nil {
			return "", err
		}
		for _, s := range []*store.Tables{first, second} { // each has seen what is not announced
			if got, err := store.FinishLaunch(ctx, s, id, launchStatuses, ordered("o-f"), created(s)); got != nil || err != nil {
				return "", fmt.Errorf("a first look finished the launch: %v, %w", got, err)
			}
		}
		told := [2]string{}
		act := func(i int, s *store.Tables, o operation) {
			said, err := o.run(ctx, s, id, look)
			told[i] = strings.ReplaceAll(fmt.Sprintf("%s: %v, %v", o.name, said, err), id, "ID")
		}
		switch order {
		case "none":
		case "a b":
			act(0, first, a)
			act(1, second, b)
		case "b a":
			act(1, second, b)
			act(0, first, a)
		default:
			var wg sync.WaitGroup
			start := make(chan struct{})
			wg.Go(func() { <-start; act(0, first, a) })
			wg.Go(func() { <-start; act(1, second, b) })
			close(start)
			wg.Wait()
		}
		left, err := laid(ctx, one, id)
		return strings.Join(told[:], "\n  ") + "\n  " + strings.ReplaceAll(left, id, "ID"), err
	}

	type job struct {
		state string
		a, b  operation
		n     int
	}
	jobs := make(chan job)
	var ran, turned, failures atomic.Int64
	wrote := sync.Map{}
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			for j := range jobs {
				ab, err1 := try(j.state, j.a, j.b, "a b")
				ba, err2 := try(j.state, j.a, j.b, "b a")
				if err := errors.Join(err1, err2); err != nil {
					t.Error(err)
					continue
				}
				for range j.n {
					got, err := try(j.state, j.a, j.b, "")
					ran.Add(1)
					switch {
					case err != nil:
						t.Error(err)
					case got == ba && ab != ba:
						turned.Add(1)
					case got != ab && failures.Add(1) <= 5:
						t.Errorf("%s and %s at once on %s:\n  %s\nwant\n  %s\nor\n  %s", j.a.name, j.b.name, j.state, got, ab, ba)
					}
				}
			}
		})
	}
	nothing := operation{"", func(context.Context, *store.Tables, string, *store.Tenant) (any, error) { return nil, nil }}
	writes := map[string]bool{}
	for _, state := range states {
		before, err := try(state, nothing, nothing, "a b")
		must(t, err)
		for _, o := range operations {
			after, err := try(state, o, nothing, "a b")
			must(t, err)
			_, was, _ := strings.Cut(before, "record ")
			_, is, _ := strings.Cut(after, "record ")
			writes[o.name+state] = was != is
			if was != is {
				wrote.Store(o.name, true)
			}
		}
	}
	pairs := 0
	for i, a := range operations {
		// A change whose event is refused is the one that writes nothing.
		if _, ok := wrote.Load(a.name); ok == (a.name == refused) {
			t.Errorf("%s writes: %v", a.name, ok)
		}
		for _, b := range operations[i:] {
			var in []string
			for _, state := range states {
				if writes[a.name+state] || writes[b.name+state] {
					in = append(in, state)
				}
			}
			for _, state := range in {
				jobs <- job{state, a, b, (rounds + len(in) - 1) / len(in)}
			}
			pairs++
		}
	}
	close(jobs)
	wg.Wait()
	t.Logf("%d pairs, %d rounds, %d of them in the other order, %d wrong", pairs, ran.Load(), turned.Load(), failures.Load())
	if turned.Load() < ran.Load()/20 && failures.Load() == 0 {
		t.Error("the two changes hardly ever met: this test proves nothing")
	}
}
