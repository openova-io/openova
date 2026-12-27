package recordoverlap

import (
	"context"
	"testing"

	"github.com/openova-io/openova/core/services/tenant/store"
)

const (
	unpaid     = "pending_payment"
	launched   = "provisioning"
	failed     = "failed"
	active     = "active"
	paidApp    = "paid"
	unpaidApp  = "unpaid"
	replacedBy = "replaced"
)

func newOrganization(t *testing.T, s *store.Store, status string) *store.Tenant {
	t.Helper()
	o := &store.Tenant{Slug: "example", OwnerID: "owner", Status: status, Apps: []string{unpaidApp}}
	must(t, s.CreateTenant(context.Background(), o))
	return o
}

func read(t *testing.T, s *store.Store, id string) *store.Tenant {
	t.Helper()
	o, err := s.GetTenant(context.Background(), id)
	must(t, err)
	if o == nil {
		t.Fatalf("the Organization %s is gone", id)
	}
	return o
}

// launch starts the paid order and tells whether this caller was the first.
func launch(t *testing.T, s *store.Store, id, from, run string, won *bool) func() {
	return func() {
		o, err := s.LaunchTenant(context.Background(), id, from, launched, run,
			store.Commerce{OrderID: "order-1", Cart: &store.Cart{Apps: []string{paidApp}}})
		if err != nil {
			t.Error(err)
		}
		*won = o != nil
	}
}

// Two settlements of one order, or two administrators, launch one time.
func TestTwoLaunchesAtOnceLaunchOnce(t *testing.T) {
	s := store.New(client, newDatabase(t))
	for name, c := range map[string]struct{ from, runA, runB string }{
		"first launch": {unpaid, "", ""},
		"launch again": {failed, "2030-01-01T00:00:00Z", "2030-01-01T00:00:01Z"},
	} {
		t.Run(name, func(t *testing.T) {
			both, none := 0, 0
			for range rounds {
				o := newOrganization(t, s, c.from)
				var a, b bool
				atOnce(launch(t, s, o.ID, c.from, c.runA, &a), launch(t, s, o.ID, c.from, c.runB, &b))
				if a && b {
					both++
				}
				if !a && !b {
					none++
				}
			}
			t.Logf("%d rounds: both won in %d, nobody won in %d", rounds, both, none)
			if both+none > 0 {
				t.Errorf("of %d rounds, both launches won in %d and none in %d; want one winner each time", rounds, both, none)
			}
		})
	}
}

// A customer changes the unpaid order in the moment its payment settles.
// Whichever comes first, a launch that won stays: the Organization is launched
// with what was paid.
func TestReplacingAnUnpaidOrderNeverUndoesItsLaunch(t *testing.T) {
	s := store.New(client, newDatabase(t))
	undone, lost := 0, 0
	for range rounds {
		o := newOrganization(t, s, unpaid)
		replacement := *o
		replacement.Name = replacedBy
		var won, replaced bool
		atOnce(launch(t, s, o.ID, unpaid, "", &won), func() {
			var err error
			if replaced, err = s.ReplaceUnpaidTenant(context.Background(), &replacement, unpaid); err != nil {
				t.Error(err)
			}
		})
		got := read(t, s, o.ID)
		if !won || got.Status != launched || len(got.Apps) != 1 || got.Apps[0] != paidApp {
			undone++
		}
		if replaced != (got.Name == replacedBy) {
			lost++
		}
	}
	t.Logf("%d rounds: the launch was undone in %d, the replacement was answered wrongly in %d", rounds, undone, lost)
	if undone+lost > 0 {
		t.Errorf("of %d rounds, the launch was undone in %d and the replacement answered wrongly in %d", rounds, undone, lost)
	}
}

// The end of a launch and a launch again meet: a launch that won is not ended
// by the news about the one before it.
func TestTheEndOfALaunchNeverEndsTheNextOne(t *testing.T) {
	s := store.New(client, newDatabase(t))
	wrong := 0
	for range rounds {
		o := newOrganization(t, s, launched)
		var won, ended bool
		atOnce(launch(t, s, o.ID, launched, "2030-01-01T00:00:00Z", &won), func() {
			var err error
			if ended, err = s.EndLaunch(context.Background(), o.ID, launched, "", active, ""); err != nil {
				t.Error(err)
			}
		})
		if status := read(t, s, o.ID).Status; won == ended || won != (status == launched) {
			wrong++
		}
	}
	t.Logf("%d rounds: both won or the record says another winner in %d", rounds, wrong)
	if wrong > 0 {
		t.Errorf("of %d rounds, %d had two winners or a record of the loser", rounds, wrong)
	}
}
