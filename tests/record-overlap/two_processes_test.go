package recordoverlap

import (
	"context"
	"testing"

	"github.com/openova-io/openova/core/services/tenant/store"
)

// Two processes of the service run side by side for a moment when a Pod is
// deleted by force, when its node is cut off, or while a release replaces it.
// Each has its own locks, so only the database stands between them. Two stores
// on one database are those two processes.
func twoProcesses(t *testing.T) (a, b *store.Store) {
	t.Helper()
	db := newDatabase(t)
	a, b = store.New(client, db), store.New(client, db)
	must(t, a.EnsureIndexes(context.Background()))
	must(t, b.EnsureIndexes(context.Background()))
	return a, b
}

func TestTwoProcessesLaunchOnce(t *testing.T) {
	one, other := twoProcesses(t)
	for name, c := range map[string]struct{ from, runA, runB string }{
		"first launch": {unpaid, "", ""},
		"launch again": {failed, "2030-01-01T00:00:00Z", "2030-01-01T00:00:01Z"},
	} {
		t.Run(name, func(t *testing.T) {
			both, none := 0, 0
			for range rounds {
				o := newOrganization(t, one, c.from)
				var a, b bool
				atOnce(launch(t, one, o.ID, c.from, c.runA, &a), launch(t, other, o.ID, c.from, c.runB, &b))
				if a && b {
					both++
				}
				if !a && !b {
					none++
				}
			}
			t.Logf("%d rounds: both processes won in %d, nobody won in %d", rounds, both, none)
			if both+none > 0 {
				t.Errorf("of %d rounds, both processes won the launch in %d and none in %d; want one winner each time", rounds, both, none)
			}
		})
	}
}

func TestAReplacementInAnotherProcessNeverUndoesTheLaunch(t *testing.T) {
	one, other := twoProcesses(t)
	undone, lost := 0, 0
	for range rounds {
		o := newOrganization(t, one, unpaid)
		replacement := *o
		replacement.Name = replacedBy
		var won, replaced bool
		atOnce(launch(t, one, o.ID, unpaid, "", &won), func() {
			var err error
			if replaced, err = other.ReplaceUnpaidTenant(context.Background(), &replacement, unpaid); err != nil {
				t.Error(err)
			}
		})
		got := read(t, one, o.ID)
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

func TestTheEndOfALaunchInAnotherProcessNeverEndsTheNextOne(t *testing.T) {
	one, other := twoProcesses(t)
	wrong := 0
	for range rounds {
		o := newOrganization(t, one, launched)
		var won, ended bool
		atOnce(launch(t, one, o.ID, launched, "2030-01-01T00:00:00Z", &won), func() {
			var err error
			if ended, err = other.EndLaunch(context.Background(), o.ID, launched, "", active, ""); err != nil {
				t.Error(err)
			}
		})
		if status := read(t, one, o.ID).Status; won == ended || won != (status == launched) {
			wrong++
		}
	}
	t.Logf("%d rounds: both won or the record says another winner in %d", rounds, wrong)
	if wrong > 0 {
		t.Errorf("of %d rounds, %d had two winners or a record of the loser", rounds, wrong)
	}
}
