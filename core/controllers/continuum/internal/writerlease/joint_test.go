package writerlease

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/regionfile"
)

// The orders of events in which a region confirmed writes that the other one
// then overwrote. Both databases are judged, not only the one that wrote first.
func TestJoint_ACutLinkLeavesOneWriter(t *testing.T) {
	for _, c := range []struct {
		name         string
		auto, crAuto bool
		db           string
		do           func(w *jw)
	}{
		{"the lease moved away from the database, the group opted in to promote on loss, the link is cut", false, true, "fsn", func(w *jw) {
			w.moveWriter("hel")
			w.run(30)
			w.person = false
			w.cutLink(true)
			w.run(120)
		}},
		{"automatic promotion, a writer move to the database's region is under way, the link is cut", true, false, "hel", func(w *jw) {
			w.moveWriter("hel")
			w.cutLink(true)
			w.run(120)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newTally()
			w := newJoint(t, c.name, c.auto, c.crAuto, c.db, 0, 1, s)
			w.boot()
			c.do(w)
			w.finish("")
			fmt.Printf("%s: rows lost %d, ticks with two writers %d\n", c.name, s.lostLive+s.lostDown+s.lostPinned, s.dual)
			if s.lostLive+s.lostDown+s.lostPinned > 0 || s.dual > 0 || s.stuck > 0 {
				t.Errorf("%s", s)
			}
		})
	}
}

// What can happen to two regions. An event that would change nothing is false,
// and the order it is in is not run.
var jointEvents = []struct {
	name string
	do   func(w *jw) bool
}{
	{"link", func(w *jw) bool { w.cutLink(!w.cut[[2]string{"fsn", "hel"}]); return true }}, // cut, or whole again
	{"lose-fsn", func(w *jw) bool { return w.lose("fsn") }},
	{"lose-hel", func(w *jw) bool { return w.lose("hel") }},
	{"back", func(w *jw) bool {
		was := false
		for _, r := range w.regions {
			if was = was || w.down[r] || w.wcut[r]; w.down[r] {
				w.setDown(r, false)
			}
			w.wcut[r] = false
		}
		return was
	}},
	{"expire", func(w *jw) bool { // the holder cannot renew any more
		h := w.holder()
		if h != "" {
			w.wcut[h] = true
			w.ev("witness cut from %s", h)
		}
		return h != ""
	}},
	{"primary", func(w *jw) bool { // a person moves the Primary
		h := w.holder()
		if h == "" {
			return false
		}
		objs, _ := regionfile.Parse(w.app[h].files[regionfile.AppPath(h, "wp")])
		for _, o := range objs {
			if o.GetKind() == "Continuum" {
				d, _, _ := unstructured.NestedString(o.Object, "spec", "desiredPrimaryRegion")
				return w.desire(other(d))
			}
		}
		return false
	}},
	{"promote", func(w *jw) bool { // a person moves the Git writer, or names a survivor on its own Git
		if h := w.holder(); h != "" {
			return w.moveWriter(other(h))
		}
		for _, r := range w.regions {
			if !w.down[r] && !w.wcut[r] {
				w.git[r].Put(regionRepo, ValuePath(fqdn), RenderValue(Value{Region: r}))
				w.ev("a person names %s the writer on its own Git", r)
				return true
			}
		}
		return false
	}},
}

func (w *jw) lose(r string) bool {
	if w.down["fsn"] || w.down["hel"] {
		return false
	}
	w.setDown(r, true)
	return true
}

// Every order of up to four events: no confirmed row is ever lost, whichever
// region confirmed it, and the two regions never confirm in the same moment.
// Each order runs with events that follow at once and with events that follow
// after a lost region counts as lost.
//
// All of them take about an hour of processor time, so a run takes every order of
// up to two events and a fixed part of the longer ones, another part in each
// mode. CONTINUUM_ORDERS=all takes all.
func TestJoint_EveryOrderOfEvents(t *testing.T) {
	every := []int{1, 1, 1, 11, 151} // by length; no multiple of the number of events
	all := os.Getenv("CONTINUUM_ORDERS") == "all"
	if all {
		every = []int{1, 1, 1, 1, 1}
	}
	var orders [][]int
	for from := [][]int{nil}; len(from[0]) < len(every)-1; {
		var next [][]int
		for _, o := range from {
			for e := range jointEvents {
				next = append(next, append(slices.Clone(o), e))
			}
		}
		orders, from = append(orders, next...), next
	}
	const chunk = 40
	for nth, mode := range []struct {
		name         string
		auto, crAuto bool
		db           string
	}{{"nobody promotes by itself", false, false, "fsn"}, {"the writer is promoted by itself", true, false, "fsn"}, {"the group is opted in", false, true, "fsn"},
		{"both, the database beside the default writer region", true, true, "hel"}} {
		var run [][]int
		for i, o := range orders {
			if i%every[len(o)] == nth%every[len(o)] {
				run = append(run, o)
			}
		}
		for at := 0; at < len(run); at += chunk {
			t.Run(fmt.Sprintf("%s/%d", mode.name, at), func(t *testing.T) {
				t.Parallel()
				for i, o := range run[at:min(at+chunk, len(run))] {
					for g, gap := range []int{2, 38} {
						if !all && len(o) > 2 && i%2 != g {
							continue
						}
						jointOrder(t, mode.auto, mode.crAuto, mode.db, o, gap)
					}
				}
			})
		}
	}
}

func jointOrder(t *testing.T, auto, crAuto bool, db string, order []int, gap int) {
	t.Helper()
	var names []string
	for _, e := range order {
		names = append(names, jointEvents[e].name)
	}
	s := newTally()
	w := newJoint(t, fmt.Sprintf("%s, %d ticks apart:", strings.Join(names, " > "), gap), auto, crAuto, db, 0, 1, s)
	w.person, w.heal = false, 100
	w.boot()
	for _, e := range order {
		if !jointEvents[e].do(w) {
			return
		}
		w.run(gap)
	}
	w.finish("")
	if s.dual+s.lostLive+s.lostDown+s.lostPinned+s.stuck > 0 {
		t.Errorf("%s", s)
	} else if s.longWait > 0 {
		t.Logf("%s", s)
	}
}

// The region of the database is lost while the lease is in the other region, and
// a person names that one the Primary: it takes over without a token. If the lost
// region had gone on alone before, it does not, and says why.
func TestJoint_APersonMovesThePrimaryOutOfALostRegion(t *testing.T) {
	for _, alone := range []bool{false, true} {
		t.Run(fmt.Sprintf("it went on alone before: %t", alone), func(t *testing.T) {
			s := newTally()
			w := newJoint(t, "", alone, false, "fsn", 0, 1, s)
			w.person = false
			w.boot()
			if alone {
				w.cutLink(true)
				w.run(45)
				w.wcut["fsn"] = true // the lease goes to hel by itself
				w.run(45)
				w.setDown("fsn", true)
				w.cutLink(false)
				w.wcut["fsn"] = false
			} else {
				w.moveWriter("hel")
				w.run(30)
				w.setDown("fsn", true)
			}
			w.run(40)
			if h := w.holder(); h != "hel" || w.db["hel"].running {
				t.Fatalf("before the change: lease %q, hel runs %t", h, w.db["hel"].running)
			}
			w.desire("hel")
			w.run(60)
			if w.db["hel"].running == alone {
				t.Errorf("hel runs: %t", w.db["hel"].running)
			}
			if m := w.message("hel"); alone != strings.Contains(m, "fsn may have confirmed writes that hel does not have") {
				t.Errorf("the Continuum says %q", m)
			}
			w.finish("hel")
			if s.dual+s.lostLive+s.lostDown+s.lostPinned+s.stuck > 0 {
				t.Errorf("%s", s)
			}
		})
	}
}
