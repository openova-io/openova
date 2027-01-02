package transition

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

// The writer's region a is lost and answers again at each step of the move away
// from it, whose target the sovereign-admin declares, or which goes home by
// itself. Its Flux is late or not, and a demotion there is interrupted or not. A
// member that is not promoted yet gets the token of a's demotion.
func TestReturned_AtEachStepOfALossMove(t *testing.T) {
	for _, regions := range [][]string{{"a", "b"}, {"a", "b", "c"}} {
		for _, declared := range []bool{false, true} {
			for _, interrupted := range []bool{false, true} {
				t.Run(fmt.Sprintf("%v, b declared %t, a demotion interrupted %t", regions, declared, interrupted), func(t *testing.T) {
					t.Parallel()
					var all []order
					for _, plain := range []bool{true, false} {
						for up := 3; up <= 34; up++ {
							for _, lateFor := range []int{0, 1, 3, 8} {
								o := order{regions: regions, plain: plain, evs: []event{{2, "down", "a"}, {2, "late", "a"}}}
								if declared {
									o.evs = append(o.evs, event{2, "desire", "b"})
								}
								if interrupted {
									o.evs = append(o.evs, event{2, "interrupt", "a"})
								}
								o.evs = append(o.evs, event{up, "up", "a"}, event{up + lateFor, "ontime", "a"})
								all = append(all, o)
							}
						}
					}
					orders(t, some(all, 3))
				})
			}
		}
	}
}

// The move away from the lost region a is replaced by a planned one: the group is
// sent on to c, or called back. a answers again at each step of that move.
func TestReturned_AtEachStepOfAMoveThatReplacesALossMove(t *testing.T) {
	for _, tc := range []struct {
		regions []string
		to      string
	}{{[]string{"a", "b", "c"}, "c"}, {[]string{"a", "b", "c"}, "a"}, {[]string{"a", "b"}, "a"}} {
		for _, interrupted := range []bool{false, true} {
			t.Run(fmt.Sprintf("%v, sent to %s, a demotion interrupted %t", tc.regions, tc.to, interrupted), func(t *testing.T) {
				t.Parallel()
				var all []order
				for on := 13; on <= 24; on++ {
					for up := 0; up <= 24; up++ {
						for _, lateFor := range []int{0, 7} {
							o := order{regions: tc.regions, plain: (on+up)%2 == 0, evs: []event{{1, "desire", "b"}, {2, "down", "a"}, {2, "late", "a"}}}
							if interrupted {
								o.evs = append(o.evs, event{2, "interrupt", "a"})
							}
							o.evs = append(o.evs, event{on, "desire", tc.to}, event{on + up, "up", "a"}, event{on + up + lateFor, "ontime", "a"})
							all = append(all, o)
						}
					}
				}
				orders(t, some(all, 3))
			})
		}
	}
}

// The region a is lost, b takes over the first database, a returns, and then one
// answer of a is missed. The silence of a is counted anew: 10 seconds of it are
// no loss, so no other database is promoted in b without the token of a.
func TestReturned_OneMissedAnswerIsNoLoss(t *testing.T) {
	for _, up := range []int{17, 18} {
		t.Run(fmt.Sprintf("back at %d, a runs its primary still", up), func(t *testing.T) {
			orders(t, []order{{regions: []string{"a", "b"}, plain: true, reboot: true, evs: []event{
				{2, "down", "a"}, {2, "late", "a"}, {up, "up", "a"}, {up + 1, "down", "a"}, {up + 2, "up", "a"}, {up + 23, "ontime", "a"}}}})
		})
		t.Run(fmt.Sprintf("back at %d, a has published its token", up), func(t *testing.T) {
			orders(t, []order{{regions: []string{"a", "b"}, reboot: true, evs: []event{
				{2, "down", "a"}, {2, "late", "a"}, {up, "up", "a"}, {up, "ontime", "a"}, {up + 8, "down", "a"}, {up + 9, "up", "a"}}}})
		})
	}
	for _, three := range []bool{false, true} {
		for _, to := range []string{"", "c"} {
			t.Run(fmt.Sprintf("at each step, three databases %t, sent on to %q", three, to), func(t *testing.T) {
				t.Parallel()
				var all []order
				for _, reboot := range []bool{true, false} {
					for _, plain := range []bool{true, false} {
						for up := 15; up <= 21; up++ {
							for miss := up + 1; miss <= up+16; miss++ {
								for _, lateFor := range []int{0, 30} {
									o := order{regions: []string{"a", "b"}, plain: plain, reboot: reboot, three: three, evs: []event{
										{2, "down", "a"}, {2, "late", "a"}, {up, "up", "a"}}}
									if to != "" {
										o.regions = []string{"a", "b", "c"}
										o.evs = append(o.evs, event{up, "desire", to})
									}
									if lateFor == 0 {
										o.evs = append(o.evs, event{up, "ontime", "a"})
									}
									o.evs = append(o.evs, event{miss, "down", "a"}, event{miss + 1, "up", "a"})
									if lateFor > 0 {
										o.evs = append(o.evs, event{up + lateFor, "ontime", "a"})
									}
									all = append(all, o)
								}
							}
						}
					}
				}
				orders(t, some(all, 5))
			})
		}
	}
}

// Two orders of the long random run that ended without a writer, until a person
// came: the new primary was named with a token that its database refuses.
func TestReturned_TheTokenIsTheNewestOne(t *testing.T) {
	abc := []string{"a", "b", "c"}
	t.Run("a region that used its token is promoted again without one", func(t *testing.T) {
		orders(t, []order{{regions: abc, plain: true, moved: true, evs: []event{
			{1, "down", "b"}, {2, "down", "a"}, {17, "up", "a"}, {19, "desire", "b"}, {33, "down", "a"}, {48, "up", "a"}, {48, "up", "b"}}}})
	})
	t.Run("Flux applies an older file after the token was read", func(t *testing.T) {
		orders(t, []order{{regions: abc, plain: true, moved: true, evs: []event{
			{1, "desire", "a"}, {12, "desire", "b"}, {14, "down", "a"}, {18, "desire", "a"}, {30, "down", "b"}, {41, "late", "a"},
			{48, "desire", "b"}, {49, "up", "a"}, {53, "down", "a"}, {54, "up", "a"}, {72, "up", "b"}, {75, "ontime", "a"}}}})
	})
}

// randomOrder is a sequence of losses, returns and changes of the Primary with
// Flux late now and then. One region is silent at a time, of three also two. A
// region that returned is silent again now and then for one to three ticks.
func randomOrder(rnd *rand.Rand, regions []string) order {
	o := order{regions: regions, plain: rnd.Intn(2) == 0, moved: rnd.Intn(2) == 0, three: rnd.Intn(3) == 0, reboot: rnd.Intn(2) == 0}
	at, down, late := 1, map[string]bool{}, map[string]bool{}
	some := func(in map[string]bool) string {
		for _, r := range regions {
			if in[r] {
				return r
			}
		}
		return ""
	}
	for range 4 + rnd.Intn(8) {
		r := regions[rnd.Intn(len(regions))]
		switch k := rnd.Intn(10); {
		case k < 3 && len(down) < len(regions)-1:
			if !down[r] {
				o.evs, down[r] = append(o.evs, event{at, "down", r}), true
			}
		case k < 6 && len(down) > 0:
			r = some(down)
			o.evs = append(o.evs, event{at, "up", r})
			delete(down, r)
			if rnd.Intn(2) == 0 {
				miss := at + 1 + rnd.Intn(12)
				at = miss + 1 + rnd.Intn(3)
				o.evs = append(o.evs, event{miss, "down", r}, event{at, "up", r})
			}
		case k == 6 && len(late) == 0:
			o.evs, late[r] = append(o.evs, event{at, "late", r}), true
		case k == 7 && len(late) > 0:
			r = some(late)
			o.evs = append(o.evs, event{at, "ontime", r})
			delete(late, r)
		default:
			o.evs = append(o.evs, event{at, "desire", r})
		}
		at += 1 + rnd.Intn(18)
	}
	for _, r := range regions {
		if down[r] {
			o.evs = append(o.evs, event{at, "up", r})
		}
		if late[r] {
			o.evs = append(o.evs, event{at + 3, "ontime", r})
		}
	}
	for i := 1; i < len(o.evs); i++ { // in the order of time
		for j := i; j > 0 && o.evs[j].at < o.evs[j-1].at; j-- {
			o.evs[j], o.evs[j-1] = o.evs[j-1], o.evs[j]
		}
	}
	return o
}

// Many orders of loss, return and change of the Primary: no promotion is
// committed beside a primary that answers or without the token of a last writer
// that is not lost by then, and each order ends with exactly one writer.
func TestReturned_RandomOrders(t *testing.T) {
	for _, regions := range [][]string{{"a", "b"}, {"a", "b", "c"}} {
		t.Run(strings.Join(regions, ""), func(t *testing.T) {
			t.Parallel()
			rnd := rand.New(rand.NewSource(randomSeed)) //nolint:gosec // a fixed list of test cases, no secret
			all := make([]order, 0, randomOrders)
			for range randomOrders {
				all = append(all, randomOrder(rnd, regions))
			}
			orders(t, all)
		})
	}
}
