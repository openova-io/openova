// Package storetest is the one set of tests that every store behind
// store.Organizations passes (docs/adr/0049, step 4). The document store runs
// it in tests/record-overlap, where its database is, and the PostgreSQL store
// in the package store. What only one of them promises is tested beside it.
package storetest

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// Subject is one empty store under test.
type Subject struct {
	store.Organizations
	// Sent are the types of the events that are on their way to the broker, the
	// oldest first.
	Sent func(t *testing.T) []string
	// SetClock gives the store another clock, before its first use.
	SetClock func(now func() time.Time)
	// Pause lets the time of the machine go on by some milliseconds.
	Pause func()
}

const (
	unpaid   = "pending_payment"
	launched = "provisioning"
	failed   = "failed"
	active   = "active"
	deleted  = "deleted"

	owner = "owner-1"
	app   = "app-1"
)

var (
	statuses   = store.LaunchStatuses{Unpaid: unpaid, Launched: launched, Failed: failed}
	errRefused = errors.New("refused")
	errBroker  = errors.New("the broker does not answer")
)

// Run runs the set; open opens an empty store for one test.
func Run(t *testing.T, open func(t *testing.T) Subject) {
	for _, c := range []struct {
		name string
		test func(t *testing.T, s Subject)
	}{
		{"a new Organization has its owner", newOrganizationHasItsOwner},
		{"every field of a record comes back", everyFieldComesBack},
		{"a change", aChange},
		{"a change that is refused", aRefusedChange},
		{"the events of a change", theEventsOfAChange},
		{"an order is taken up", anOrderIsTakenUp},
		{"an order ends", anOrderEnds},
		{"an Organization is removed", anOrganizationIsRemoved},
		{"a deletion fails", aDeletionFails},
		{"an event about an application", anAppEvent},
		{"members", members},
		{"invitations", invitations},
		{"the order of the rows", theOrderOfTheRows},
		{"the team of an Organization that ends", theTeamEnds},
		{"the team is held", theTeamIsHeld},
		{"a launch", aLaunch},
		{"a launch that is not announced", aLaunchNotAnnounced},
		{"a launch without all its applications", aLaunchWithoutItsCart},
		{"a launch again", aLaunchAgain},
		{"a launch that is given up", aLaunchGivenUp},
		{"the owner's address is corrected", theOwnerIsCorrected},
		{"the lists", theLists},
		{"what is not there", whatIsNotThere},
		{"two changes at once", twoChangesAtOnce},
	} {
		t.Run(c.name, func(t *testing.T) { c.test(t, open(t)) })
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func is[T comparable](t *testing.T, what string, got, want T) {
	t.Helper()
	if got != want {
		t.Errorf("%s: %v, want %v", what, got, want)
	}
}

func same(t *testing.T, what string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s: %+v, want %+v", what, got, want)
	}
}

// create stores an Organization of owner with this name and status.
func create(t *testing.T, s Subject, slug, status string) *store.Tenant {
	t.Helper()
	o := &store.Tenant{Slug: slug, Subdomain: slug, Name: "Example " + slug, OwnerID: owner, OwnerEmail: "first@example.com", PlanID: "s", Status: status}
	must(t, s.CreateOwned(t.Context(), o))
	return o
}

func read(t *testing.T, s Subject, id string) *store.Tenant {
	t.Helper()
	o, err := s.GetTenant(t.Context(), id)
	must(t, err)
	if o == nil {
		t.Fatalf("the Organization %s is gone", id)
	}
	return o
}

// edit is a change without events.
func edit(t *testing.T, s Subject, id string, with func(*store.Tenant)) *store.Tenant {
	t.Helper()
	o, err := s.Change(t.Context(), id, store.Change{Edit: func(o *store.Tenant) error { with(o); return nil }})
	must(t, err)
	return o
}

// said is what the events of these tests say about the Organization.
func said(o *store.Tenant) map[string]string {
	return map[string]string{"tenant_id": o.ID, "status": o.Status}
}

func publish(ctx context.Context, out store.Events, e *events.Event, err error) error {
	if err != nil {
		return err
	}
	return out.Publish(ctx, "org.tenant.events", e)
}

// announce sends the events of a launch as the service does.
func announce(s Subject) store.Announce {
	return func(ctx context.Context, o *store.Tenant) error {
		e, err := events.NewEvent("tenant.created", "tenant-service", o.ID, said(o))
		return publish(ctx, s.Events(), e, err)
	}
}

func noBroker(context.Context, *store.Tenant) error { return errBroker }

func newOrganizationHasItsOwner(t *testing.T, s Subject) {
	before := time.Now().Add(-time.Second)
	o := create(t, s, "example", unpaid)
	if o.ID == "" {
		t.Fatal("the new Organization has no id")
	}
	got := read(t, s, o.ID)
	is(t, "the name", got.Slug, "example")
	is(t, "the address", got.Subdomain, "example")
	is(t, "the status", got.Status, unpaid)
	if got.CreatedAt.Before(before) || !got.CreatedAt.Equal(got.UpdatedAt) || got.CreatedAt.Location() != time.UTC {
		t.Errorf("created %v, changed %v", got.CreatedAt, got.UpdatedAt)
	}
	if got.Apps == nil || got.AddOns == nil || got.CustomDomains == nil {
		t.Errorf("an empty list came back as none: %+v", got)
	}
	role, err := s.GetMemberRole(t.Context(), o.ID, owner)
	must(t, err)
	is(t, "the owner's role", role, store.RoleOwner)
	same(t, "the events", s.Sent(t), []string(nil))
}

// fill gives every field a value that is not its zero.
func fill(t *testing.T, v reflect.Value, name string) {
	t.Helper()
	switch {
	case v.Type() == reflect.TypeFor[time.Time]():
		v.Set(reflect.ValueOf(time.Date(2100, 1, 2, 3, 4, 5, 678e6, time.UTC)))
	case v.Kind() == reflect.Struct:
		for i := range v.NumField() {
			f := v.Type().Field(i)
			if f.IsExported() {
				fill(t, v.Field(i), name+"."+f.Name)
			} else if f.Name != "lostRequest" {
				t.Errorf("%s.%s is in no store: its name is not exported", name, f.Name)
			}
		}
	case v.Kind() == reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fill(t, v.Elem(), name)
	case v.Kind() == reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		fill(t, v.Index(0), name)
	case v.Kind() == reflect.Map:
		one := reflect.New(v.Type().Elem()).Elem()
		fill(t, one, name)
		v.Set(reflect.MakeMap(v.Type()))
		v.SetMapIndex(reflect.ValueOf("key").Convert(v.Type().Key()), one)
	case v.Kind() == reflect.Interface:
		v.Set(reflect.ValueOf("any " + name))
	case v.Kind() == reflect.String:
		v.SetString(name)
	case v.Kind() == reflect.Bool:
		v.SetBool(true)
	case v.CanInt():
		v.SetInt(7)
	case v.CanFloat():
		v.SetFloat(1.5)
	default:
		t.Errorf("%s is a %s: say here how it is filled", name, v.Type())
	}
}

// whole is a record with a value in every field.
func whole(t *testing.T) *store.Tenant {
	t.Helper()
	o := &store.Tenant{}
	fill(t, reflect.ValueOf(o).Elem(), "Tenant")
	o.Subdomain = o.Slug          // always the same
	o.LaunchRun = "1893456000000" // a number, of this width
	o.Status, o.OwnerID = unpaid, owner
	return o
}

// A field that is added to the record and not to a store makes this red.
func everyFieldComesBack(t *testing.T, s Subject) {
	o := whole(t)
	must(t, s.CreateOwned(t.Context(), o))
	o.CreatedAt, o.UpdatedAt = o.CreatedAt.Truncate(time.Millisecond), o.UpdatedAt.Truncate(time.Millisecond)
	sameRecord(t, "created", read(t, s, o.ID), o)

	// A change of one field leaves every other one alone.
	changed := edit(t, s, o.ID, func(o *store.Tenant) { o.Name = "New name" })
	got := read(t, s, o.ID)
	sameRecord(t, "changed and read", got, changed)
	if got.Version <= o.Version || got.UpdatedAt.Before(o.UpdatedAt) {
		t.Errorf("version %d after %d, changed %v after %v", got.Version, o.Version, got.UpdatedAt, o.UpdatedAt)
	}
	got.Name, got.Version, got.VersionKey, got.UpdatedAt = o.Name, o.Version, o.VersionKey, o.UpdatedAt
	sameRecord(t, "changed", got, o)

	// Emptied, a field is empty: what it held does not come back.
	empty := edit(t, s, o.ID, func(o *store.Tenant) {
		*o = store.Tenant{ID: o.ID, Slug: o.Slug, Subdomain: o.Slug, Status: active, OwnerID: owner,
			Apps: []string{}, AddOns: []string{}, CustomDomains: []string{}, CreatedAt: o.CreatedAt, Version: o.Version}
	})
	sameRecord(t, "emptied", read(t, s, o.ID), empty)
	is(t, "the emptied name", empty.Name, "")
	is(t, "the emptied order", empty.PendingOrder == nil && empty.AppStates == nil && empty.OrderID == "", true)
}

// sameRecord compares two records by field. A written time is kept to the
// millisecond, and a change may return it as it was given.
func sameRecord(t *testing.T, what string, got, want *store.Tenant) {
	t.Helper()
	one, other := *got, *want
	one.UpdatedAt, other.UpdatedAt = one.UpdatedAt.Truncate(time.Millisecond), other.UpdatedAt.Truncate(time.Millisecond)
	g, w := reflect.ValueOf(one), reflect.ValueOf(other)
	for i := range g.NumField() {
		f := g.Type().Field(i)
		if f.IsExported() && !reflect.DeepEqual(g.Field(i).Interface(), w.Field(i).Interface()) {
			t.Errorf("%s: %s is %+v, want %+v", what, f.Name, g.Field(i), w.Field(i))
		}
	}
}

func aChange(t *testing.T, s Subject) {
	o := create(t, s, "example", active)
	got := edit(t, s, o.ID, func(o *store.Tenant) {
		o.Name, o.Apps = "New name", append(o.Apps, app)
		o.AppStates = map[string]string{app: "installing"}
	})
	is(t, "the name", got.Name, "New name")
	first := got.Version // the number of a request for an application follows from it
	sameRecord(t, "what Change returned", read(t, s, o.ID), got)
	got = edit(t, s, o.ID, func(o *store.Tenant) { delete(o.AppStates, app) })
	is(t, "the states", len(got.AppStates), 0)
	if first <= o.Version || got.Version <= first {
		t.Errorf("the versions are %d, %d and %d", o.Version, first, got.Version)
	}
	same(t, "the applications", got.Apps, []string{app})

	_, err := s.Change(t.Context(), "nobody", store.Change{Edit: func(*store.Tenant) error { return nil }})
	if !errors.Is(err, store.ErrTenantNotFound) {
		t.Errorf("a change of no Organization: %v, want ErrTenantNotFound", err)
	}
}

func aRefusedChange(t *testing.T, s Subject) {
	o := create(t, s, "example", active)
	before := read(t, s, o.ID)
	got, err := s.Change(t.Context(), o.ID, store.Change{
		Edit: func(o *store.Tenant) error { o.Name = "never"; return errRefused },
		Announce: func(context.Context, store.Events, *store.Tenant) error {
			t.Error("the events of a refused change went out")
			return nil
		},
	})
	if got != nil || err != errRefused { // it comes back as it is
		t.Errorf("a refused change = %v, %v", got, err)
	}
	sameRecord(t, "after the refusal", read(t, s, o.ID), before)
}

// install asks for the application app as the service does it.
func install(s Subject, id string, send func(ctx context.Context, out store.Events, written *store.Tenant) error) (*store.Tenant, error) {
	n := int64(0)
	return s.Change(context.Background(), id, store.Change{
		Edit:     func(o *store.Tenant) error { n = o.BeginAppRequest("installing", app); return nil },
		Announce: send,
		TakeBack: func(o *store.Tenant) { o.TakeBackAppRequest(n) },
		Taken:    func(o *store.Tenant) { o.AppRequestTaken(n) },
	})
}

func theEventsOfAChange(t *testing.T, s Subject) {
	o := create(t, s, "example", active)
	got, err := install(s, o.ID, func(ctx context.Context, out store.Events, written *store.Tenant) error {
		if written.AppStates[app] != "installing" {
			t.Errorf("the events are sent for %+v", written)
		}
		e, err := events.NewEvent("tenant.app_install_requested", "tenant-service", o.ID, said(written))
		return publish(ctx, out, e, err)
	})
	must(t, err)
	is(t, "the state", got.AppStates[app], "installing")
	same(t, "the events", s.Sent(t), []string{"tenant.app_install_requested"})
	stored := read(t, s, o.ID)
	is(t, "the undos of a request that went out", len(stored.AppUndos), 0)
	is(t, "the request on the record", stored.AppRequests[app], got.AppRequests[app])

	// Without its events the change does not stand.
	other := create(t, s, "other", active)
	for name, send := range map[string]func(context.Context, store.Events, *store.Tenant) error{
		"the broker refuses": func(context.Context, store.Events, *store.Tenant) error { return errBroker },
		"an unknown event": func(ctx context.Context, out store.Events, written *store.Tenant) error {
			e, err := events.NewEvent("tenant.created", "tenant-service", written.ID, said(written))
			if err == nil {
				e.Type = "tenant.changed"
			}
			return publish(ctx, out, e, err)
		},
	} {
		got, err := install(s, other.ID, send)
		if got != nil || !errors.Is(err, store.ErrNotAnnounced) {
			t.Errorf("%s: %v, %v; want ErrNotAnnounced", name, got, err)
		}
		left := read(t, s, other.ID)
		if len(left.Apps)+len(left.AppStates)+len(left.AppUndos) != 0 {
			t.Errorf("%s: the record keeps %v, %v, %v", name, left.Apps, left.AppStates, left.AppUndos)
		}
	}
	is(t, "the number of events", len(s.Sent(t)), 1)
}

func anOrderIsTakenUp(t *testing.T, s Subject) {
	o := create(t, s, "example", unpaid)
	first := read(t, s, o.ID)
	again := &store.Tenant{ID: o.ID, Slug: "example", Subdomain: "example", OwnerID: owner, Status: unpaid,
		Name: "Ordered again", PlanID: "m", Apps: []string{app}, CreatedAt: first.CreatedAt}
	taken, err := s.TakeUp(t.Context(), again, unpaid)
	must(t, err)
	is(t, "taken up", taken, true)
	got := read(t, s, o.ID)
	is(t, "the plan", got.PlanID, "m")
	is(t, "the former order's address", got.OwnerEmail, "")
	is(t, "the creation", got.CreatedAt.Equal(first.CreatedAt), true)
	if got.Version <= first.Version {
		t.Errorf("version %d after %d", got.Version, first.Version)
	}

	// An order that waits at the unpaid status again keeps its marks.
	run := &store.Tenant{Slug: "marked", OwnerID: owner, Status: unpaid, LaunchRun: "1893456000000", LaunchGivenUp: true, FailureReason: "no room"}
	must(t, s.CreateOwned(t.Context(), run))
	taken, err = s.TakeUp(t.Context(), &store.Tenant{ID: run.ID, Slug: "marked", OwnerID: owner, Status: unpaid, CreatedAt: run.CreatedAt}, unpaid)
	must(t, err)
	got = read(t, s, run.ID)
	if !taken || got.LaunchRun != run.LaunchRun || !got.LaunchGivenUp || got.FailureReason != "no room" {
		t.Errorf("taken %v, marks %q, %v, %q", taken, got.LaunchRun, got.LaunchGivenUp, got.FailureReason)
	}

	// A missing owner row is written again, by nobody but the creator.
	removeMember(t, s, o.ID, owner)
	stranger := *again
	stranger.ID, stranger.OwnerID = o.ID, "stranger"
	refused(t, s, "another owner", &stranger)
	taken, err = s.TakeUp(t.Context(), again, unpaid)
	must(t, err)
	role, err := s.GetMemberRole(t.Context(), o.ID, owner)
	must(t, err)
	if !taken || role != store.RoleOwner {
		t.Errorf("taken %v, the creator's role is %q", taken, role)
	}

	// Another role there by now, or paid meanwhile.
	removeMember(t, s, o.ID, owner)
	must(t, s.AddMember(t.Context(), &store.Member{TenantID: o.ID, UserID: owner, Role: "viewer"}))
	refused(t, s, "another role", again)
	paid := create(t, s, "paid", launched)
	refused(t, s, "paid meanwhile", &store.Tenant{ID: paid.ID, Slug: "paid", OwnerID: owner, Status: unpaid})
}

func refused(t *testing.T, s Subject, what string, o *store.Tenant) {
	t.Helper()
	before := read(t, s, o.ID)
	given := *o
	taken, err := s.TakeUp(t.Context(), &given, unpaid)
	must(t, err)
	is(t, what+": taken up", taken, false)
	sameRecord(t, what, read(t, s, o.ID), before)
}

func gone(t *testing.T, s Subject, id string) {
	t.Helper()
	o, err := s.GetTenant(t.Context(), id)
	must(t, err)
	left, err := s.ListMembers(t.Context(), id)
	must(t, err)
	if o != nil || len(left) != 0 {
		t.Errorf("%s is left with %v and %v", id, o, left)
	}
}

func anOrderEnds(t *testing.T, s Subject) {
	later := time.Now().Add(time.Hour)
	for what, o := range map[string]*store.Tenant{
		"launched":          {Status: launched},
		"given up":          {Status: unpaid, LaunchGivenUp: true},
		"with a mark":       {Status: unpaid, LaunchRun: "1893456000000"},
		"failed once":       {Status: unpaid, FailureReason: "no room"},
		"changed meanwhile": {Status: unpaid},
	} {
		o.Slug, o.OwnerID = "example", owner
		must(t, s.CreateOwned(t.Context(), o))
		since := later
		if what == "changed meanwhile" {
			since = time.Now().Add(-time.Hour)
		}
		ended, err := s.EndOrder(t.Context(), o.ID, unpaid, since)
		must(t, err)
		is(t, what+": ended", ended, false)
		read(t, s, o.ID)
	}
	o := create(t, s, "example", unpaid)
	for _, want := range []bool{true, false} { // the second one finds nothing
		ended, err := s.EndOrder(t.Context(), o.ID, unpaid, later)
		must(t, err)
		is(t, "ended", ended, want)
	}
	gone(t, s, o.ID)
}

func anOrganizationIsRemoved(t *testing.T, s Subject) {
	o := create(t, s, "example", active)
	removed, err := s.Remove(t.Context(), o.ID)
	must(t, err)
	is(t, "a running one is removed", removed, false)
	n, applied, err := s.DeleteMembersByTenant(t.Context(), o.ID)
	must(t, err)
	is(t, "members of a running one", n, 0)
	is(t, "applied to a running one", applied, false)

	_, err = s.Change(t.Context(), o.ID, store.Change{
		Edit: func(o *store.Tenant) error { o.Status, o.LaunchGivenUp = deleted, true; return nil },
		Announce: func(ctx context.Context, out store.Events, written *store.Tenant) error {
			e, err := events.NewEvent("tenant.deleted", "tenant-service", written.ID, said(written))
			return publish(ctx, out, e, err)
		},
	})
	must(t, err)
	is(t, "a deleted one waits for a launch", read(t, s, o.ID).LaunchGivenUp, false)
	n, applied, err = s.DeleteMembersByTenant(t.Context(), o.ID)
	must(t, err)
	is(t, "members of a deleted one", n, 1)
	is(t, "applied to a deleted one", applied, true)
	for range 2 { // a repeated event succeeds
		removed, err = s.Remove(t.Context(), o.ID)
		must(t, err)
		is(t, "removed", removed, true)
	}
	n, applied, err = s.DeleteMembersByTenant(t.Context(), o.ID)
	must(t, err)
	is(t, "members of one that is gone", n, 0)
	is(t, "applied to one that is gone", applied, true)
	gone(t, s, o.ID)
	same(t, "the events", s.Sent(t), []string{"tenant.deleted"})
}

func aDeletionFails(t *testing.T, s Subject) {
	o := create(t, s, "example", active)
	said, err := s.FailDeletion(t.Context(), o.ID, "no")
	must(t, err)
	is(t, "said of a running one", said, false)
	edit(t, s, o.ID, func(o *store.Tenant) { o.Status = deleted })
	said, err = s.FailDeletion(t.Context(), o.ID, "A volume is still in use.")
	must(t, err)
	got := read(t, s, o.ID)
	if !said || got.Status != "deletion_failed" || got.StatusMessage != "A volume is still in use." {
		t.Errorf("said %v: %q, %q", said, got.Status, got.StatusMessage)
	}
}

func anAppEvent(t *testing.T, s Subject) {
	o := create(t, s, "example", active)
	edit(t, s, o.ID, func(o *store.Tenant) { o.BeginAppRequest("installing", app, "app-2") })
	at := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	apply := func(what string, want bool, with func(context.Context, string, string, time.Time, ...store.AppResult) (bool, error), at time.Time, tell ...store.AppResult) *store.Tenant {
		t.Helper()
		applied, err := with(t.Context(), o.ID, app, at, tell...)
		must(t, err)
		is(t, what+": applied", applied, want)
		return read(t, s, o.ID)
	}
	result := store.AppResult{ID: "r-1", Outcome: "ready", AppID: app}
	got := apply("ready", true, s.ApplyAppReady, at, result)
	same(t, "the results to tell", got.AppResults, []store.AppResult{result})
	same(t, "the applications", got.Apps, []string{app, "app-2"})
	same(t, "the states", got.AppStates, map[string]string{"app-2": "installing"})
	is(t, "the undos", len(got.AppUndos), 1)

	apply("the same time again", false, s.ApplyAppRemoved, at, result)
	got = apply("earlier", false, s.ApplyAppFailed, at.Add(-time.Second), result)
	is(t, "the results after it", len(got.AppResults), 1)
	got = apply("failed", true, s.ApplyAppFailed, at.Add(time.Second))
	is(t, "the state", got.AppStates[app], "failed")
	got = apply("removed", true, s.ApplyAppRemoved, at.Add(2*time.Second), store.AppResult{ID: "r-2", Outcome: "removed"}, store.AppResult{ID: "r-3", Outcome: "removed"})
	same(t, "the applications that are left", got.Apps, []string{"app-2"})
	is(t, "the results in the end", len(got.AppResults), 3)

	applied, err := s.ApplyAppReady(t.Context(), "nobody", app, at)
	must(t, err)
	is(t, "applied to no Organization", applied, false)
}

func members(t *testing.T, s Subject) {
	o := create(t, s, "example", active)
	m := &store.Member{TenantID: o.ID, UserID: "user-2", Email: "second@example.com", Role: "admin"}
	must(t, s.AddMember(t.Context(), m))
	if m.ID == "" || m.JoinedAt.IsZero() {
		t.Errorf("the new member is %+v", m)
	}
	all, err := s.ListMembers(t.Context(), o.ID)
	must(t, err)
	if len(all) != 2 {
		t.Fatalf("the members are %+v", all)
	}
	i := slices.IndexFunc(all, func(one store.Member) bool { return one.UserID == "user-2" })
	m.JoinedAt = m.JoinedAt.Truncate(time.Millisecond)
	all[i].JoinedAt = all[i].JoinedAt.Truncate(time.Millisecond)
	same(t, "the member", all[i], *m)

	// A row takes another role and another address, and a row goes, by its id.
	must(t, s.SetMemberRole(t.Context(), o.ID, m.ID, "other@example.com", "viewer"))
	got := row(t, s, o.ID, m.ID)
	is(t, "the other role", got.Role, "viewer")
	is(t, "the other address", got.Email, "other@example.com")
	is(t, "whose the row is", got.UserID, "user-2")
	other := create(t, s, "other", active)
	if err := s.SetMemberRole(t.Context(), other.ID, m.ID, "other@example.com", "admin"); err == nil {
		t.Error("a row takes its role from another Organization")
	}
	must(t, s.RemoveMemberByID(t.Context(), other.ID, m.ID))
	is(t, "the role after another Organization's removal", row(t, s, o.ID, m.ID).Role, "viewer")
	for range 2 { // one that is gone is no error
		must(t, s.RemoveMemberByID(t.Context(), o.ID, m.ID))
	}
	role, err := s.GetMemberRole(t.Context(), o.ID, "user-2")
	must(t, err)
	is(t, "the role of a former member", role, "")
	if err := s.SetMemberRole(t.Context(), o.ID, m.ID, m.Email, "admin"); err == nil {
		t.Error("the removed row takes a role")
	}
	is(t, "the rows in the end", len(rows(t, s, o.ID)), 1)
}

func rows(t *testing.T, s Subject, id string) []store.Member {
	t.Helper()
	all, err := s.ListMembers(t.Context(), id)
	must(t, err)
	return all
}

// row is the member row with that id.
func row(t *testing.T, s Subject, tenantID, id string) store.Member {
	t.Helper()
	all := rows(t, s, tenantID)
	i := slices.IndexFunc(all, func(m store.Member) bool { return m.ID == id })
	if i < 0 {
		t.Fatalf("%s has no member row %s: %+v", tenantID, id, all)
	}
	return all[i]
}

// removeMember removes the person's row.
func removeMember(t *testing.T, s Subject, tenantID, userID string) {
	t.Helper()
	for _, m := range rows(t, s, tenantID) {
		if m.UserID == userID {
			must(t, s.RemoveMemberByID(t.Context(), tenantID, m.ID))
			return
		}
	}
	t.Fatalf("%s has no member %s", tenantID, userID)
}

const invitedAddress = "invited@example.com"

func invite(t *testing.T, s Subject, tenantID, email string) *store.Member {
	t.Helper()
	m := &store.Member{TenantID: tenantID, Email: email, Role: "member"}
	must(t, s.AddMember(t.Context(), m))
	return m
}

func open(t *testing.T, s Subject, email string) (ids []string) {
	t.Helper()
	all, err := s.InvitationsOf(t.Context(), email)
	must(t, err)
	for _, m := range all {
		ids = append(ids, m.ID)
	}
	slices.Sort(ids)
	return ids
}

// invitations: a row without a person waits for the one who signs in with its
// address, in every Organization, and becomes that person's once.
func invitations(t *testing.T, s Subject) {
	one, two := create(t, s, "one", active), create(t, s, "two", active)
	first, second := invite(t, s, one.ID, invitedAddress), invite(t, s, two.ID, invitedAddress)
	invite(t, s, one.ID, "somebody@example.com")
	both := []string{first.ID, second.ID}
	slices.Sort(both)
	same(t, "the invitations of an address", open(t, s, invitedAddress), both)
	same(t, "the invitations of no address", open(t, s, ""), []string(nil))
	// The Kelvin sign is a "k" in lower case, and the address another person's.
	invite(t, s, two.ID, "\u212aim@example.com")
	same(t, "the invitations of kim", open(t, s, "kim@example.com"), []string(nil))

	must(t, s.BindInvitation(t.Context(), one.ID, first.ID, "user-2"))
	role, err := s.GetMemberRole(t.Context(), one.ID, "user-2")
	must(t, err)
	is(t, "the role of the invited one", role, "member")
	same(t, "the invitations that wait", open(t, s, invitedAddress), []string{second.ID})
	must(t, s.BindInvitation(t.Context(), one.ID, first.ID, "user-3")) // it has its person
	is(t, "whose the row is", row(t, s, one.ID, first.ID).UserID, "user-2")
	must(t, s.BindInvitation(t.Context(), one.ID, second.ID, "user-3")) // not of that Organization
	is(t, "whose the other row is", row(t, s, two.ID, second.ID).UserID, "")

	// An erasure reads the rows of one person and everybody's invitations.
	erasable, err := s.MembershipsAndInvitations(t.Context(), "user-2")
	must(t, err)
	var ids []string
	for _, m := range erasable {
		if m.UserID != "" && m.UserID != "user-2" {
			t.Errorf("the row of %s is another person's", m.UserID)
		}
		ids = append(ids, m.ID)
	}
	if len(ids) != 4 || !slices.Contains(ids, first.ID) || !slices.Contains(ids, second.ID) {
		t.Errorf("the rows of a person and the invitations: %q, want the person's one and the three that wait", ids)
	}

	// Who is in the Organization keeps that row and takes no second one.
	again := invite(t, s, one.ID, "user-2-again@example.com")
	must(t, s.BindInvitation(t.Context(), one.ID, again.ID, "user-2"))
	is(t, "whose the second row is", row(t, s, one.ID, again.ID).UserID, "")

	must(t, s.RemoveMemberByID(t.Context(), two.ID, second.ID))
	must(t, s.BindInvitation(t.Context(), two.ID, second.ID, "user-2"))
	role, err = s.GetMemberRole(t.Context(), two.ID, "user-2")
	must(t, err)
	is(t, "the role from a withdrawn invitation", role, "")
}

// theOrderOfTheRows: where the first row decides something for a person, both
// stores say which one is the first, however the rows were written.
func theOrderOfTheRows(t *testing.T, s Subject) {
	var organizations []string
	for i := range 6 {
		o := &store.Tenant{Slug: fmt.Sprintf("same-%d", i), Name: "The same name", OwnerID: owner, Status: active}
		must(t, s.CreateOwned(t.Context(), o))
		organizations = append(organizations, o.ID)
	}
	slices.Sort(organizations)
	all, err := s.ListTenantsByOwner(t.Context(), owner)
	must(t, err)
	var got []string
	for _, o := range all {
		got = append(got, o.ID)
	}
	same(t, "the Organizations of one name", got, organizations)

	// Written in neither order, and two are of one moment.
	at := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	add := func(organization, email, id string, hour int) {
		must(t, s.AddMember(t.Context(), &store.Member{ID: id, TenantID: organization, Email: email, Role: "member",
			JoinedAt: at.Add(time.Duration(hour) * time.Hour)}))
	}
	ids := func(rows []store.Member, err error) (ids []string) {
		must(t, err)
		for _, m := range rows {
			if m.UserID == "" {
				ids = append(ids, m.ID)
			}
		}
		return ids
	}
	for i, row := range []struct {
		id   string
		hour int
	}{{"row-3", 2}, {"row-1", 1}, {"row-4", 3}, {"row-2", 1}} {
		add(organizations[i], invitedAddress, row.id, row.hour)
		add(organizations[5], row.id+"@example.com", "team-"+row.id, row.hour)
	}
	same(t, "the invitations of an address", ids(s.InvitationsOf(t.Context(), invitedAddress)), []string{"row-4", "row-3", "row-2", "row-1"})
	same(t, "the rows of an Organization", ids(s.ListMembers(t.Context(), organizations[5])),
		[]string{"team-row-1", "team-row-2", "team-row-3", "team-row-4"})
}

// theTeamEnds: an invitation and a team row never outlive their Organization,
// and nothing writes one for an Organization that is gone.
func theTeamEnds(t *testing.T, s Subject) {
	o, stays := create(t, s, "example", active), create(t, s, "stays", active)
	waiting := invite(t, s, o.ID, invitedAddress)
	kept := invite(t, s, stays.ID, invitedAddress)
	must(t, s.AddMember(t.Context(), &store.Member{TenantID: o.ID, UserID: "user-2", Email: "second@example.com", Role: "admin"}))
	edit(t, s, o.ID, func(o *store.Tenant) { o.Status = deleted })
	n, applied, err := s.DeleteMembersByTenant(t.Context(), o.ID)
	must(t, err)
	if n != 3 || !applied {
		t.Errorf("%d rows of a deleted Organization went, applied %v; want its owner, its member and its invitation", n, applied)
	}
	same(t, "the invitations after the deletion", open(t, s, invitedAddress), []string{kept.ID})

	// An invitation that was on its way while the Organization ended.
	late := invite(t, s, o.ID, invitedAddress)
	removed, err := s.Remove(t.Context(), o.ID)
	must(t, err)
	is(t, "removed", removed, true)
	gone(t, s, o.ID)
	same(t, "the invitations after the end", open(t, s, invitedAddress), []string{kept.ID})
	for _, id := range []string{waiting.ID, late.ID} {
		must(t, s.BindInvitation(t.Context(), o.ID, id, "user-3"))
		must(t, s.RemoveMemberByID(t.Context(), o.ID, id))
		if err := s.SetMemberRole(t.Context(), o.ID, id, invitedAddress, "admin"); err == nil {
			t.Error("a row of an Organization that is gone takes a role")
		}
	}
	for _, m := range []store.Member{{Email: invitedAddress, Role: "admin"}, {UserID: "user-3", Role: "admin"}} {
		m.TenantID = o.ID
		if err := s.AddMember(t.Context(), &m); !errors.Is(err, store.ErrTenantNotFound) {
			t.Errorf("a row for an Organization that is gone: %v, want ErrTenantNotFound", err)
		}
	}
	gone(t, s, o.ID)
	same(t, "the invitations in the end", open(t, s, invitedAddress), []string{kept.ID})
	is(t, "the team beside it", len(rows(t, s, stays.ID)), 2)
}

// theTeamIsHeld: one change of a team at a time, and the changes of the
// Organization and of another team do not wait for it.
func theTeamIsHeld(t *testing.T, s Subject) {
	o, other := create(t, s, "example", active), create(t, s, "other", active)
	release, err := s.LockTeam(t.Context(), o.ID)
	must(t, err)
	wait, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if _, err := s.LockTeam(wait, o.ID); !errors.Is(err, store.ErrStillChanging) {
		t.Errorf("a second change of the team: %v, want ErrStillChanging", err)
	}
	edit(t, s, o.ID, func(o *store.Tenant) { o.Name = "New" })
	invite(t, s, o.ID, invitedAddress) // a row is written by the one who holds the team
	beside, err := s.LockTeam(t.Context(), other.ID)
	must(t, err)
	beside()
	release()
	release, err = s.LockTeam(t.Context(), o.ID)
	must(t, err)
	release()
}

func purchase(order string) store.Commerce {
	at := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	return store.Commerce{OrderID: order, PlanID: "m", PackageSKU: "plan.m", OverageMode: "grow",
		GrowCeiling: &events.GrowCeiling{VCPU: 4}, PrepaidAmount: "5.990", OrderedAt: &at,
		Cart: &store.Cart{Apps: []string{app}, AddOns: []string{"addon.backup"}}}
}

func aLaunch(t *testing.T, s Subject) {
	o := create(t, s, "example", unpaid)
	edit(t, s, o.ID, func(o *store.Tenant) {
		o.SpendLimitMonth = "25.000"
		o.AppConfigs = map[string]map[string]any{"postgres": {"active_hot_standby": true, "replicas": "2"}}
	})
	got, err := store.Launch(t.Context(), s.Launches(), o.ID, unpaid, statuses, purchase("o-1"), announce(s))
	must(t, err)
	if got == nil {
		t.Fatal("the order was not launched")
	}
	stored := read(t, s, o.ID)
	is(t, "the status", stored.Status, launched)
	is(t, "the order", stored.OrderID, "o-1")
	is(t, "the plan", stored.PlanID, "m")
	is(t, "a spend limit that the order does not have", stored.SpendLimitMonth, "")
	is(t, "the ceiling", stored.GrowCeiling.VCPU, 4)
	same(t, "the applications", stored.Apps, []string{app})
	same(t, "the add-ons", stored.AddOns, []string{"addon.backup"})
	same(t, "the app configs", stored.AppConfigs, map[string]map[string]any{"postgres": {"replicas": "2"}})
	is(t, "the mark of the first launch", stored.LaunchRun, "")
	is(t, "announced", stored.AnnounceBy == nil, true)

	got, err = store.Launch(t.Context(), s.Launches(), o.ID, unpaid, statuses, purchase("o-1"), announce(s))
	must(t, err)
	is(t, "launched twice", got != nil, false)
	got, err = store.FinishLaunch(t.Context(), s.Launches(), o.ID, statuses, purchase("o-1"), announce(s))
	must(t, err)
	is(t, "announced twice", got != nil, false)
	same(t, "the events", s.Sent(t), []string{"tenant.created"})

	// Without a cart the order adds to what the record has.
	old := create(t, s, "older", unpaid)
	edit(t, s, old.ID, func(o *store.Tenant) { o.AddOns, o.Apps = []string{"a"}, []string{app} })
	_, err = store.Launch(t.Context(), s.Launches(), old.ID, unpaid, statuses, store.Commerce{Addons: []string{"a", "b"}}, announce(s))
	must(t, err)
	stored = read(t, s, old.ID)
	same(t, "the add-ons", stored.AddOns, []string{"a", "b"})
	same(t, "the applications", stored.Apps, []string{app})

	for _, c := range []struct {
		run  string
		from []string
		want bool
	}{{"1893456000000", []string{launched}, false}, {"", []string{failed, launched}, true}, {"", []string{launched}, false}} {
		ended, err := store.LaunchEnded(t.Context(), s.Launches(), o.ID, c.run, active, "", c.from...)
		must(t, err)
		is(t, fmt.Sprintf("the launch %q from %v ended", c.run, c.from), ended, c.want)
	}
	is(t, "the status in the end", read(t, s, o.ID).Status, active)
}

func aLaunchNotAnnounced(t *testing.T, s Subject) {
	o := create(t, s, "example", unpaid)
	if _, err := store.Launch(t.Context(), s.Launches(), o.ID, unpaid, statuses, purchase("o-1"), noBroker); !errors.Is(err, errBroker) {
		t.Errorf("the launch answered %v, want the broker's error", err)
	}
	got := read(t, s, o.ID)
	if got.Status != unpaid || got.AnnounceBy != nil || got.FailureReason == "" {
		t.Errorf("the record says %q, due %v, %q", got.Status, got.AnnounceBy, got.FailureReason)
	}
	same(t, "the events", s.Sent(t), []string(nil))
	got, err := store.Launch(t.Context(), s.Launches(), o.ID, unpaid, statuses, purchase("o-1"), announce(s))
	must(t, err)
	if got == nil {
		t.Fatal("the next attempt does not launch it")
	}
	is(t, "the reason after it", read(t, s, o.ID).FailureReason, "")
	same(t, "the events after it", s.Sent(t), []string{"tenant.created"})
}

// aLaunchWithoutItsCart also is a launch whose process ended before all of it
// was sent: both are taken over by a later offer of the order.
func aLaunchWithoutItsCart(t *testing.T, s Subject) {
	now := time.Now()
	s.SetClock(func() time.Time { return now })
	o := create(t, s, "example", unpaid)
	got, err := store.Launch(t.Context(), s.Launches(), o.ID, unpaid, statuses, purchase("o-1"), func(ctx context.Context, o *store.Tenant) error {
		return errors.Join(store.ErrCartNotSent, announce(s)(ctx, o))
	})
	if got == nil || !errors.Is(err, store.ErrCartNotSent) {
		t.Fatalf("the launch answered %v, %v", got, err)
	}
	stored := read(t, s, o.ID)
	if stored.Status != launched || stored.AnnounceBy == nil {
		t.Fatalf("the record says %q, due %v", stored.Status, stored.AnnounceBy)
	}
	for _, step := range []struct {
		after time.Duration
		want  bool
	}{{0, false}, {store.AnnounceLimit - time.Second, false}, {time.Second, true}, {store.AnnounceLimit, false}} {
		now = now.Add(step.after)
		got, err := store.FinishLaunch(t.Context(), s.Launches(), o.ID, statuses, purchase("o-2"), announce(s))
		must(t, err)
		is(t, fmt.Sprintf("taken over after %v more", step.after), got != nil, step.want)
	}
	stored = read(t, s, o.ID)
	is(t, "the order", stored.OrderID, "o-2")
	is(t, "announced", stored.AnnounceBy == nil, true)
	same(t, "the events", s.Sent(t), []string{"tenant.created", "tenant.created"})
}

func aLaunchAgain(t *testing.T, s Subject) {
	o := create(t, s, "example", failed)
	marks := []string{""}
	for range 2 {
		got, err := store.Launch(t.Context(), s.Launches(), o.ID, failed, statuses, purchase("o-1"), announce(s))
		must(t, err)
		if got == nil {
			t.Fatal("it was not launched again")
		}
		mark := read(t, s, o.ID).LaunchRun
		is(t, "the mark its events carry", got.LaunchRun, mark)
		if last := marks[len(marks)-1]; mark <= last {
			t.Errorf("the mark %q comes after %q", mark, last)
		}
		// What an earlier launch still says ends nothing.
		ended, err := store.LaunchEnded(t.Context(), s.Launches(), o.ID, marks[len(marks)-1], active, "", launched)
		must(t, err)
		is(t, "ended by an earlier launch", ended, false)
		marks = append(marks, mark)
		ended, err = store.LaunchEnded(t.Context(), s.Launches(), o.ID, mark, failed, "no room", launched)
		must(t, err)
		is(t, "ended", ended, true)
		is(t, "the reason", read(t, s, o.ID).FailureReason, "no room")
		s.Pause() // the documents take the mark from the clock
	}
}

func aLaunchGivenUp(t *testing.T, s Subject) {
	o := create(t, s, "example", unpaid)
	for _, want := range []string{unpaid, unpaid} {
		status, err := store.LaunchGivenUp(t.Context(), s.Launches(), o.ID, "", "too late", statuses)
		must(t, err)
		is(t, "the status", status, want)
	}
	got := read(t, s, o.ID)
	is(t, "given up", got.LaunchGivenUp, true)
	launchedNow, err := store.Launch(t.Context(), s.Launches(), o.ID, unpaid, statuses, purchase("o-1"), announce(s))
	must(t, err)
	if launchedNow == nil || launchedNow.LaunchRun == "" {
		t.Fatalf("the launch after it is %+v, want one with a mark", launchedNow)
	}
	is(t, "given up after its launch", read(t, s, o.ID).LaunchGivenUp, false)
	status, err := store.LaunchGivenUp(t.Context(), s.Launches(), o.ID, "", "too late", statuses)
	must(t, err)
	is(t, "the status by an earlier launch", status, "")
	status, err = store.LaunchGivenUp(t.Context(), s.Launches(), o.ID, launchedNow.LaunchRun, "too late", statuses)
	must(t, err)
	is(t, "the status by this launch", status, failed)
}

func theOwnerIsCorrected(t *testing.T, s Subject) {
	o := create(t, s, "example", unpaid)
	first := read(t, s, o.ID)
	got, err := s.CorrectOwner(t.Context(), first, "second@example.com", store.Commerce{}, statuses, announce(s))
	must(t, err)
	if got == nil || got.OwnerEmail != "second@example.com" || got.Status != unpaid {
		t.Fatalf("the corrected order is %+v", got)
	}
	got, err = s.CorrectOwner(t.Context(), first, "third@example.com", store.Commerce{}, statuses, announce(s))
	must(t, err)
	is(t, "corrected from an older look", got != nil, false)
	same(t, "the events of an unpaid one", s.Sent(t), []string(nil))

	edit(t, s, o.ID, func(o *store.Tenant) { o.Status = failed })
	stopped := read(t, s, o.ID)
	if _, err := s.CorrectOwner(t.Context(), stopped, "third@example.com", purchase("o-1"), statuses, noBroker); !errors.Is(err, store.ErrNotAnnounced) {
		t.Errorf("the correction without a broker: %v, want ErrNotAnnounced", err)
	}
	stored := read(t, s, o.ID)
	is(t, "the address after it", stored.OwnerEmail, "second@example.com")
	is(t, "the status after it", stored.Status, failed)
	s.Pause()

	got, err = s.CorrectOwner(t.Context(), stored, "third@example.com", purchase("o-1"), statuses, announce(s))
	must(t, err)
	stored = read(t, s, o.ID)
	if got == nil || stored.OwnerEmail != "third@example.com" || stored.Status != launched || stored.LaunchRun == "" || stored.AnnounceBy != nil {
		t.Errorf("the corrected order is %+v", stored)
	}
	same(t, "the events", s.Sent(t), []string{"tenant.created"})
}

func slugs(all []store.Tenant) string {
	names := make([]string, 0, len(all))
	for _, o := range all {
		names = append(names, o.Slug)
	}
	return strings.Join(names, " ")
}

func theLists(t *testing.T, s Subject) {
	for _, slug := range []string{"cherry", "apple", "berry"} {
		create(t, s, slug, active)
		s.Pause() // the order of the creation is a time
	}
	over := create(t, s, "over", deleted)
	guest := &store.Tenant{Slug: "guest", Name: "Example guest", OwnerID: "somebody", Status: active}
	must(t, s.CreateOwned(t.Context(), guest))
	must(t, s.AddMember(t.Context(), &store.Member{TenantID: guest.ID, UserID: owner, Role: "viewer"}))

	of := func(what string, want string, all []store.Tenant, err error) {
		t.Helper()
		must(t, err)
		is(t, what, slugs(all), want)
	}
	all, err := s.ListTenantsByOwner(t.Context(), owner)
	of("a member of", "apple berry cherry guest", all, err)
	all, err = s.ListOwnedOrganizations(t.Context(), owner)
	slices.SortFunc(all, func(a, b store.Tenant) int { return strings.Compare(a.Slug, b.Slug) })
	of("the owner of", "apple berry cherry", all, err)
	all, err = s.TenantsBySlug(t.Context(), "over")
	of("by name", "over", all, err)
	all, err = s.TenantsBySlug(t.Context(), "free")
	of("a free name", "", all, err)
	all, err = s.SearchTenants(t.Context(), "ERRY")
	of("the search", "berry cherry", all, err)
	all, err = s.SearchTenants(t.Context(), "example app")
	of("the search in a name", "apple", all, err)

	all, total, err := s.ListAllTenants(t.Context(), 3, 2)
	of("the last page", "apple cherry", all, err)
	is(t, "how many there are", total, 5)
	all, _, err = s.ListAllTenants(t.Context(), 0, 0)
	must(t, err)
	is(t, "all of them", len(all), 5)
	all, total, err = s.ListAllTenants(t.Context(), 10, 5)
	of("a page after the last", "", all, err)
	is(t, "how many there are", total, 5)
	is(t, "the deleted one is read", read(t, s, over.ID).Status, deleted)
}

func whatIsNotThere(t *testing.T, s Subject) {
	o, err := s.GetTenant(t.Context(), "nobody")
	must(t, err)
	is(t, "the record of nobody", o == nil, true)
	role, err := s.GetMemberRole(t.Context(), "nobody", owner)
	must(t, err)
	is(t, "the role in none", role, "")
	all, err := s.ListMembers(t.Context(), "nobody")
	must(t, err)
	is(t, "its members", len(all), 0)
	said, err := s.FailDeletion(t.Context(), "nobody", "no")
	must(t, err)
	is(t, "said of nobody", said, false)
	status, err := store.LaunchGivenUp(t.Context(), s.Launches(), "nobody", "", "no", statuses)
	must(t, err)
	is(t, "the status of nobody", status, "")
	got, err := store.Launch(t.Context(), s.Launches(), "nobody", unpaid, statuses, purchase("o-1"), announce(s))
	must(t, err)
	is(t, "nobody is launched", got != nil, false)
	same(t, "the events", s.Sent(t), []string(nil))
}

func twoChangesAtOnce(t *testing.T, s Subject) {
	for range 20 {
		o := create(t, s, "example", active)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range 4 {
			wg.Go(func() {
				<-start
				_, err := s.Change(t.Context(), o.ID, store.Change{Edit: func(o *store.Tenant) error {
					o.Apps = append(o.Apps, fmt.Sprintf("app-%d", i))
					return nil
				}})
				if err != nil {
					t.Error(err)
				}
			})
		}
		close(start)
		wg.Wait()
		if got := read(t, s, o.ID); len(got.Apps) != 4 {
			t.Errorf("of four changes at once stay %v", got.Apps)
		}
	}
}
