package recordoverlap

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/tenant/store"
	"github.com/openova-io/openova/core/services/tenant/store/storetest"
)

var (
	errRefused     = errors.New("no")
	launchStatuses = store.LaunchStatuses{Unpaid: "pending_payment", Launched: "provisioning", Failed: "failed"}
	allStatuses    = []string{"pending_payment", "provisioning", "active", "failed", "suspended", "deleted"}
)

type side struct {
	o     store.Organizations
	id    string
	look  *store.Tenant
	marks []string
	sent  func() []string
	// whose says which sequence made an Organization: its id differs in the two
	// stores.
	whose map[string]int64
}

func (s *side) mark(run string) int {
	if run == "" {
		return 0
	}
	i := slices.Index(s.marks, run)
	if i < 0 {
		s.marks = append(s.marks, run)
		i = len(s.marks) - 1
	}
	return i + 1
}

func nameOf(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, store.ErrTenantNotFound):
		return "notfound"
	case errors.Is(err, store.ErrNotAnnounced):
		return "notannounced"
	case errors.Is(err, store.ErrCartNotSent):
		return "cart"
	case err == errRefused:
		return "no"
	case errors.Is(err, errRefused):
		return "wrapped no"
	}
	return "other: " + err.Error()
}

func publish(ctx context.Context, out store.Events, typ string, o *store.Tenant) error {
	e, err := events.NewEvent(typ, "tenant-service", o.ID, map[string]any{"status": o.Status, "plan": o.PlanID, "order": o.OrderID, "version": o.Version, "apps": o.Apps})
	if err != nil {
		return err
	}
	return out.Publish(ctx, "org.tenant.events", e)
}

// randomStep is one random step, the same for both stores.
func randomStep(r *rand.Rand) (string, func(ctx context.Context, s *side) string) {
	app := []string{"app-1", "app-2", "app-3"}[r.Intn(3)]
	from := allStatuses[r.Intn(4)]
	fail := r.Intn(4) == 0
	day := time.Date(2030, 1, 1+r.Intn(4), 0, 0, 0, 0, time.UTC)
	ord := fmt.Sprintf("o-%d", r.Intn(4))
	runIdx := r.Intn(3)
	com := store.Commerce{OrderID: ord, PlanID: []string{"", "m", "l"}[r.Intn(3)], PackageSKU: []string{"", "plan.m"}[r.Intn(2)], Addons: []string{"addon." + ord},
		OverageMode: []string{"", "grow", "capped"}[r.Intn(3)], ClearGrow: r.Intn(2) == 0, PrepaidAmount: []string{"", "5.990"}[r.Intn(2)]}
	if com.OverageMode == "grow" {
		com.GrowCeiling = &events.GrowCeiling{VCPU: 4}
		com.SpendLimitMonth = "25.000"
	}
	if r.Intn(2) == 0 {
		com.Cart = &store.Cart{Apps: []string{app, "app-9"}, AddOns: []string{"x"}, Topology: []string{"", "active-hot-standby"}[r.Intn(2)]}
		if r.Intn(3) == 0 {
			com.Cart.Apps = nil
		}
		com.OrderedAt = &day
	}
	sendMode := r.Intn(4) // 0 refuse, 1 cart, else ok
	send := func(s *side) store.Announce {
		return func(ctx context.Context, o *store.Tenant) error {
			if sendMode == 0 {
				return errRefused
			}
			if err := publish(ctx, s.o.Events(), "tenant.created", o); err != nil {
				return err
			}
			if sendMode == 1 {
				return fmt.Errorf("%w: x", store.ErrCartNotSent)
			}
			return nil
		}
	}
	say := func(s *side, o *store.Tenant, err error) string {
		if o == nil {
			return "nil " + nameOf(err)
		}
		return fmt.Sprintf("%s run%d due%v %s v%d", o.Status, s.mark(o.LaunchRun), o.AnnounceBy != nil, nameOf(err), o.Version)
	}
	run := func(s *side) string {
		all := append([]string{""}, s.marks...)
		return all[max(0, len(all)-1-runIdx)]
	}
	status := allStatuses[r.Intn(len(allStatuses))]
	switch k := r.Intn(21); k {
	case 0, 1:
		return "launch " + from, func(ctx context.Context, s *side) string {
			o, err := store.Launch(ctx, s.o.Launches(), s.id, from, launchStatuses, com, send(s))
			return say(s, o, err)
		}
	case 2, 3:
		return "finish", func(ctx context.Context, s *side) string {
			o, err := store.FinishLaunch(ctx, s.o.Launches(), s.id, launchStatuses, com, send(s))
			return say(s, o, err)
		}
	case 4:
		reason := ""
		if r.Intn(2) == 1 {
			reason = "no room"
		}
		return "ended", func(ctx context.Context, s *side) string {
			ok, err := store.LaunchEnded(ctx, s.o.Launches(), s.id, run(s), status, reason, "provisioning", "pending_payment", "failed")
			return fmt.Sprint(ok, nameOf(err))
		}
	case 5, 6:
		return "given up", func(ctx context.Context, s *side) string {
			st, err := store.LaunchGivenUp(ctx, s.o.Launches(), s.id, run(s), "late", launchStatuses)
			return st + nameOf(err)
		}
	case 7, 8:
		return fmt.Sprintf("install %s fail %v", app, fail), func(ctx context.Context, s *side) string {
			var n int64
			o, err := s.o.Change(ctx, s.id, store.Change{
				Edit: func(o *store.Tenant) error { n = o.BeginAppRequest("installing", app); return nil },
				Announce: func(ctx context.Context, out store.Events, o *store.Tenant) error {
					if fail {
						return errRefused
					}
					return publish(ctx, out, "tenant.app_install_requested", o)
				},
				TakeBack: func(o *store.Tenant) { o.TakeBackAppRequest(n) },
				Taken:    func(o *store.Tenant) { o.AppRequestTaken(n) },
			})
			return say(s, o, err)
		}
	case 9:
		return "edit " + status + " " + app, func(ctx context.Context, s *side) string {
			o, err := s.o.Change(ctx, s.id, store.Change{Edit: func(o *store.Tenant) error {
				if fail {
					o.Name = "never"
					return errRefused
				}
				o.Status, o.Name = status, o.Name+"+"
				o.AppConfigs = map[string]map[string]any{"postgres": {"active_hot_standby": true, "n": day.Day()}, app: {"a": []any{"b", app}}}
				return nil
			}})
			return say(s, o, err)
		}
	case 10:
		return "outcome", func(ctx context.Context, s *side) string {
			o, err := s.o.Change(ctx, s.id, store.Change{Edit: func(o *store.Tenant) error {
				n := o.AppRequests[app]
				if len(o.AppRequestEnded(n, []store.AppOutcome{store.AppReady, store.AppRemoved, store.AppFailed}[runIdx], app)) == 0 {
					return errRefused
				}
				o.TellAppResult(store.AppResult{ID: fmt.Sprint(app, n), Outcome: "ready"})
				return nil
			}})
			return say(s, o, err)
		}
	case 11, 12:
		return "app event", func(ctx context.Context, s *side) string {
			f := []func(context.Context, string, string, time.Time, ...store.AppResult) (bool, error){s.o.ApplyAppReady, s.o.ApplyAppRemoved, s.o.ApplyAppFailed}[runIdx]
			ok, err := f(ctx, s.id, app, day, store.AppResult{ID: ord, AppID: app})
			return fmt.Sprint(ok, nameOf(err))
		}
	case 13:
		return "take up", func(ctx context.Context, s *side) string {
			owner := "owner-1"
			if rec, _ := s.o.GetTenant(ctx, s.id); rec == nil || rec.Status != "pending_payment" {
				return "the handler does not ask" // the documents leave an owner row without an Organization here
			}
			ok, err := s.o.TakeUp(ctx, &store.Tenant{ID: s.id, Slug: "example", OwnerID: owner, Name: "Again", PlanID: "l", OwnerEmail: "again@example.com", Status: "pending_payment", CreatedAt: day}, "pending_payment")
			return fmt.Sprint(ok, nameOf(err))
		}
	case 14:
		since := time.Date(2400, 1, 1, 0, 0, 0, 0, time.UTC)
		if fail {
			since = time.Now().Add(-time.Hour)
		}
		return "end order", func(ctx context.Context, s *side) string {
			ok, err := s.o.EndOrder(ctx, s.id, "pending_payment", since)
			return fmt.Sprint(ok, nameOf(err))
		}
	case 15:
		return "remove", func(ctx context.Context, s *side) string {
			ok, err := s.o.Remove(ctx, s.id)
			return fmt.Sprint(ok, nameOf(err))
		}
	case 16:
		return "fail deletion", func(ctx context.Context, s *side) string {
			ok, err := s.o.FailDeletion(ctx, s.id, "busy")
			return fmt.Sprint(ok, nameOf(err))
		}
	case 17:
		stale := fail
		return fmt.Sprintf("correct owner stale %v", stale), func(ctx context.Context, s *side) string {
			if !stale || s.look == nil {
				s.look, _ = s.o.GetTenant(ctx, s.id)
			}
			if s.look == nil {
				return "none"
			}
			o, err := s.o.CorrectOwner(ctx, s.look, ord+"@example.com", com, launchStatuses, send(s))
			return say(s, o, err)
		}
	case 18:
		user := fmt.Sprintf("user-%d", runIdx)
		return "members " + user, func(ctx context.Context, s *side) string {
			role, err := s.o.GetMemberRole(ctx, s.id, user)
			if role == "" {
				return role + nameOf(err) + nameOf(s.o.AddMember(ctx, &store.Member{TenantID: s.id, UserID: user, Role: "viewer", Email: user + "@example.com"}))
			}
			m := s.member(ctx, func(m store.Member) bool { return m.UserID == user })
			if fail {
				return role + nameOf(s.o.SetMemberRole(ctx, s.id, m.ID, m.Email, "admin"))
			}
			return role + nameOf(s.o.RemoveMemberByID(ctx, s.id, m.ID))
		}
	case 20:
		user, role := fmt.Sprintf("user-%d", runIdx), strings.Fields("member viewer admin")[runIdx]
		return "invitation " + user, func(ctx context.Context, s *side) string {
			m := s.member(ctx, func(m store.Member) bool { return m.UserID == "" })
			switch {
			case m.ID == "":
				return "invite " + nameOf(s.o.AddMember(ctx, &store.Member{TenantID: s.id, Role: role, Email: "invited@example.com"}))
			case fail:
				return "withdraw " + nameOf(s.o.RemoveMemberByID(ctx, s.id, m.ID))
			}
			return "bind " + nameOf(s.o.BindInvitation(ctx, s.id, m.ID, user))
		}
	case 19:
		return "all members", func(ctx context.Context, s *side) string {
			n, ok, err := s.o.DeleteMembersByTenant(ctx, s.id)
			return fmt.Sprint(n, ok, nameOf(err))
		}
	}
	return "paid change", func(ctx context.Context, s *side) string {
		o, err := s.o.Change(ctx, s.id, store.Change{Edit: func(o *store.Tenant) error {
			switch {
			case runIdx == 0 && o.PendingOrder == nil && !slices.Contains(o.WithdrawnOrders, ord):
				o.PendingOrder = &store.PendingOrder{OrderID: ord, Bought: com, AskedAt: day}
			case runIdx == 1 && o.PendingOrder != nil:
				o.OrderEnded(o.PendingOrder.OrderID, map[bool]string{true: "no room"}[fail], day.AddDate(1, 0, 0))
			case o.PendingOrder != nil:
				o.WithdrawOrder(o.PendingOrder.OrderID)
			default:
				return errRefused
			}
			return nil
		}})
		return say(s, o, err)
	}
}

// member is the first member row that is, the empty one for none.
func (s *side) member(ctx context.Context, is func(store.Member) bool) store.Member {
	all, err := s.o.ListMembers(ctx, s.id)
	if i := slices.IndexFunc(all, is); err == nil && i >= 0 {
		return all[i]
	}
	return store.Member{}
}

func (s *side) state(ctx context.Context, t *testing.T) string {
	o, err := s.o.GetTenant(ctx, s.id)
	if err != nil {
		return "READ " + err.Error()
	}
	ms, err := s.o.ListMembers(ctx, s.id)
	if err != nil {
		return "MEMBERS " + err.Error()
	}
	var who []string
	for _, m := range ms {
		who = append(who, m.UserID+"/"+m.Email+"/"+m.Role)
	}
	// What an erasure reads: one person's rows and every open invitation, in no
	// stated order.
	rows, err := s.o.MembershipsAndInvitations(ctx, "user-1")
	if err != nil {
		return "ERASABLE " + err.Error()
	}
	var erasable []string
	for _, m := range rows {
		if m.TenantID == s.id {
			erasable = append(erasable, "erasable "+m.UserID+"/"+m.Email+"/"+m.Role)
		}
	}
	slices.Sort(erasable)
	who = append(who, erasable...)
	// The members and the invitations are compared in their order: the first row of an address decides
	// which role its person gets.
	open, err := s.o.InvitationsOf(ctx, "invited@example.com")
	if err != nil {
		return "INVITATIONS " + err.Error()
	}
	var waiting []string
	for _, m := range open {
		waiting = append(waiting, fmt.Sprintf("%d/%s", s.whose[m.TenantID], m.Role))
	}
	text := "none"
	if o != nil {
		var b strings.Builder
		due, run := o.AnnounceBy != nil, s.mark(o.LaunchRun)
		o.ID, o.AnnounceBy, o.LaunchRun, o.VersionKey, o.CreatedAt, o.UpdatedAt = "", nil, "", "", time.Time{}, time.Time{}
		for _, u := range o.AppUndos {
			for i := range u {
				u[i].Until = time.Time{}
			}
		}
		fmt.Fprintf(&b, "due %v run %d", due, run)
		var cart store.Cart
		if o.PendingOrder != nil && o.PendingOrder.Bought.Cart != nil {
			cart, o.PendingOrder.Bought.Cart = *o.PendingOrder.Bought.Cart, nil
		}
		var ceiling *events.GrowCeiling
		if o.PendingOrder != nil {
			ceiling, o.PendingOrder.Bought.GrowCeiling = o.PendingOrder.Bought.GrowCeiling, nil
		}
		v := reflect.ValueOf(*o)
		for i := range v.NumField() {
			if f := v.Type().Field(i); f.IsExported() {
				x := v.Field(i)
				for x.Kind() == reflect.Pointer && !x.IsNil() {
					x = x.Elem()
				}
				fmt.Fprintf(&b, "\n    %s=%+v", f.Name, x)
				if f.Name == "PendingOrder" && o.PendingOrder != nil {
					fmt.Fprintf(&b, " ceiling %+v cart %+v at %v", ceiling, cart, o.PendingOrder.Bought.OrderedAt)
				}
			}
		}
		text = b.String()
	}
	return text + "\n  members " + strings.Join(who, " ") + "\n  invitations " + strings.Join(waiting, " ") + "\n  events " + strings.Join(s.sent(), " ")
}

// The same random steps, one after the other, on both stores: every answer, the
// whole record, the members and the open invitations in their order, and the
// events are the same. What the steps leave
// in the documents would move: a rehearsal finds nothing that stops it.
func TestTheSameRandomStepsInBothStores(t *testing.T) {
	var steps, wrong atomic.Int64
	kinds := sync.Map{}
	var wg sync.WaitGroup
	seeds := make(chan int64)
	for range 8 {
		name := newDatabase(t)
		pool := storetest.Pool(t, storetest.Database(t))
		old, tables := store.New(client, name), store.NewTables(pool)
		must(t, tables.CreateSchema(t.Context()))
		broker := &sentTypes{}
		var ahead atomic.Int64
		clock := func() time.Time { return time.Now().Add(time.Duration(ahead.Load())) }
		old.SetClock(clock)
		// The tables write their own times with it, so it stays the machine's for them except when overdue is asked.
		tables.SetClock(clock)
		into := storetest.Database(t)
		wg.Go(func() {
			defer func() {
				r := store.NewRehearsal(client, name, func() (*sql.DB, error) { return sql.Open("postgres", into) })
				r.Run(t.Context())
				if report := r.Report(); report.Result != store.RehearsalWouldSucceed || report.Organizations.Copied == 0 {
					t.Errorf("the rehearsal of what the steps left: %+v", report)
				}
			}()
			whose := map[string]int64{}
			for seed := range seeds {
				ctx := t.Context()
				r := rand.New(rand.NewSource(seed)) // #nosec G404 -- the same seed gives the same steps again
				broker.mu.Lock()
				broker.types = nil
				broker.mu.Unlock()
				a := &side{whose: whose, o: old.Organizations(broker), sent: func() []string { broker.mu.Lock(); defer broker.mu.Unlock(); return slices.Clone(broker.types) }}
				b := &side{whose: whose, o: tables.Organizations(nil)}
				b.sent = func() (types []string) {
					rows, err := pool.Query(`SELECT subject FROM event_outbox WHERE ce_subject=$1 ORDER BY created_at`, b.id)
					if err != nil {
						return []string{err.Error()}
					}
					defer func() { _ = rows.Close() }()
					for rows.Next() {
						var x string
						_ = rows.Scan(&x)
						types = append(types, strings.TrimPrefix(x, "catalyst."))
					}
					return types
				}
				first := allStatuses[r.Intn(len(allStatuses))]
				if r.Intn(2) == 0 {
					first = "pending_payment"
				}
				for _, s := range []*side{a, b} {
					o := &store.Tenant{Slug: "example", Name: "Example", OwnerID: "owner-1", OwnerEmail: "first@example.com", Status: first, Apps: []string{"app-1"}}
					if err := s.o.CreateOwned(ctx, o); err != nil {
						t.Error(err)
						return
					}
					s.id = o.ID
					whose[o.ID] = seed
				}
				time.Sleep(2 * time.Millisecond) // the documents keep milliseconds: no two rows are of one moment
				trace := []string{"start " + first}
				for range 14 {
					if r.Intn(2) == 0 {
						ahead.Add(int64(store.AnnounceLimit))
					}
					what, do := randomStep(r)
					// A mark from the clock of this test that runs ahead: the documents refuse every later launch.
					if len(a.marks) > 0 && slices.Max(a.marks) > fmt.Sprintf("%013d", time.Now().UnixMilli()) {
						break
					}
					x, y := do(ctx, a), do(ctx, b)
					steps.Add(1)
					if strings.HasPrefix(what, "install") && y == "nil notannounced" {
						for range 2 { // the documents have written the change and its undoing; the tables nothing
							if _, err := b.o.Change(ctx, b.id, store.Change{Edit: func(*store.Tenant) error { return nil }}); err != nil {
								t.Error(err)
							}
						}
					}
					kinds.Store(strings.Fields(what)[0]+" "+strings.Fields(x + " -")[0], true)
					trace = append(trace, what+" -> "+x)
					one, two := a.state(ctx, t), b.state(ctx, t)
					if x != y || one != two {
						if wrong.Add(1) <= 12 {
							t.Errorf("seed %d\n %s\n documents: %s\n tables:    %s\n%s", seed, strings.Join(trace, "\n "), x, y, differingLines(one, two))
						}
						break
					}
					time.Sleep(2 * time.Millisecond)
				}
			}
		})
	}
	for seed := int64(1); seed <= 1500; seed++ {
		seeds <- seed
	}
	close(seeds)
	wg.Wait()
	n := 0
	kinds.Range(func(any, any) bool { n++; return true })
	t.Logf("%d steps, %d different kinds of answer, %d sequences differ", steps.Load(), n, wrong.Load())
}

func differingLines(a, b string) string {
	x, y := strings.Split(a, "\n"), strings.Split(b, "\n")
	var d []string
	for i := range max(len(x), len(y)) {
		p, q := "", ""
		if i < len(x) {
			p = x[i]
		}
		if i < len(y) {
			q = y[i]
		}
		if p != q {
			d = append(d, "  documents "+p+"\n  tables    "+q)
		}
	}
	return strings.Join(d, "\n")
}
